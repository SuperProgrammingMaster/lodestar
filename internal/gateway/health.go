package gateway

import (
	"bytes"
	"math"
	"net"
	"sync"
	"time"

	"github.com/df-mc/go-nethernet"
	"github.com/sandertv/gophertunnel/minecraft"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// Drop diagnosis (docs/gateway.md "Diagnosing drops"): what a relayed player's connection looked like before it ended. The relay feeds every
// packet to a relayHealth; a once-a-second monitor turns it into warnings (the client went quiet, the game answers slowly), a "player health"
// line every healthInterval (log file only) and the summary on the "player left" line.
const (
	// healthMsg is the message of the periodic line; the console leaves it out (NewLogHandler), the log file keeps it.
	healthMsg      = "player health"
	healthInterval = 30 * time.Second
	// pingInterval: how often the gateway sends the game a NetworkStackLatency of its own. The game answers it on its main thread, so the
	// time to the answer is network + send queue + the game's frame: a game that freezes answers late while the ICE round trip stays low.
	pingInterval = 5 * time.Second
	// pingBase marks the gateway's own ping timestamps (multiples of 1000 above it): its answers are kept from BDS, every other one is
	// relayed. Far above BDS's own timestamps; times 1000 it still fits an int64 (some game versions answer with the timestamp times 1000).
	pingBase    = int64(7_340_000_000_000_000)
	maxPending  = 16
	stallWarn   = 3 * time.Second // a client gap this long is logged when it starts and when it ends
	slowPingLog = 2 * time.Second
)

type pendingPing struct {
	ts int64
	at time.Time
}

type healthWindow struct {
	clientPkts, bdsPkts, bdsBytes, chunks int
	clientGap, bdsGap                     time.Duration
	pingMax, pingSum                      time.Duration
	pingN                                 int
}

// relayHealth follows one relayed player. All methods are safe for concurrent use: the two relay loops and the monitor share it.
type relayHealth struct {
	mu sync.Mutex

	start, clientLast, bdsLast   time.Time
	longestClientGap, longestBDS time.Duration
	stalls                       int // client gaps of stallWarn or longer
	quietSince                   time.Time
	quietLogged                  bool

	lastMove, lastLook, lastAction time.Time
	yaw, pitch                     float32
	haveLook                       bool

	chunks                   uint64
	requestedRad, grantedRad int32
	seq                      int64
	sent, answered           int
	pending                  []pendingPing
	pingMax                  time.Duration
	lastAnswer, lastSlowPing time.Time
	unmatchedAnswers         int
	w                        healthWindow
}

func newRelayHealth(now time.Time) *relayHealth {
	return &relayHealth{start: now, clientLast: now, bdsLast: now}
}

func rawID(b []byte) (uint32, bool) {
	var h packet.Header
	if err := h.Read(bytes.NewBuffer(b)); err != nil {
		return 0, false
	}
	return h.PacketID, true
}

// onClient records a packet from the client and reports whether it is the answer to one of the gateway's pings (not relayed to BDS).
func (r *relayHealth) onClient(b []byte, now time.Time) (ownPing bool) {
	id, ok := rawID(b)
	r.mu.Lock()
	defer r.mu.Unlock()
	if gap := now.Sub(r.clientLast); gap > r.w.clientGap {
		r.w.clientGap = gap
	}
	if gap := now.Sub(r.clientLast); gap > r.longestClientGap {
		r.longestClientGap = gap
	}
	if now.Sub(r.clientLast) >= stallWarn {
		r.stalls++
	}
	r.clientLast = now
	r.w.clientPkts++
	if !ok {
		return false
	}
	switch id {
	case packet.IDNetworkStackLatency:
		var p packet.NetworkStackLatency
		if decodeRaw(b, id, &p) {
			return r.answer(p.Timestamp, now)
		}
	case packet.IDPlayerAuthInput:
		var p packet.PlayerAuthInput
		if decodeRaw(b, id, &p) {
			r.input(&p, now)
		}
	case packet.IDRequestChunkRadius:
		var p packet.RequestChunkRadius
		if decodeRaw(b, id, &p) {
			r.requestedRad = p.ChunkRadius
		}
	case packet.IDInventoryTransaction, packet.IDItemStackRequest, packet.IDModalFormResponse, packet.IDInteract, packet.IDAnimate,
		packet.IDText, packet.IDCommandRequest, packet.IDContainerClose, packet.IDMobEquipment:
		r.lastAction = now
	}
	return false
}

// movementFlags: input that BDS may count as the player doing something.
var movementFlags = []int{packet.InputFlagUp, packet.InputFlagDown, packet.InputFlagLeft, packet.InputFlagRight, packet.InputFlagJumping,
	packet.InputFlagSneaking, packet.InputFlagSprinting, packet.InputFlagStartJumping}

func (r *relayHealth) input(p *packet.PlayerAuthInput, now time.Time) {
	moving := p.MoveVector.Len() > 0.01 || p.AnalogueMoveVector.Len() > 0.01
	for _, f := range movementFlags {
		if p.InputData.Load(f) {
			moving = true
		}
	}
	if moving {
		r.lastMove = now
	}
	if r.haveLook && (math.Abs(float64(p.Yaw-r.yaw)) > 0.5 || math.Abs(float64(p.Pitch-r.pitch)) > 0.5) {
		r.lastLook = now
	}
	r.yaw, r.pitch, r.haveLook = p.Yaw, p.Pitch, true
	if p.InputData.Load(packet.InputFlagPerformBlockActions) || p.InputData.Load(packet.InputFlagPerformItemInteraction) ||
		p.InputData.Load(packet.InputFlagPerformItemStackRequest) {
		r.lastAction = now
	}
}

func (r *relayHealth) answer(ts int64, now time.Time) bool {
	for i, p := range r.pending {
		if ts != p.ts && ts != p.ts*1000 && ts*1000 != p.ts {
			continue
		}
		rtt := now.Sub(p.at)
		r.pending = append(r.pending[:i], r.pending[i+1:]...)
		r.answered++
		r.lastAnswer = now
		r.pingMax = max(r.pingMax, rtt)
		r.w.pingMax = max(r.w.pingMax, rtt)
		r.w.pingSum += rtt
		r.w.pingN++
		return true
	}
	// one of ours that was already given up on (more than maxPending outstanding): still not BDS's business
	if r.ours(ts) || (ts%1000 == 0 && r.ours(ts/1000)) || (ts > 0 && ts < math.MaxInt64/1000 && r.ours(ts*1000)) {
		r.unmatchedAnswers++
		return true
	}
	return false
}

// ours reports whether v is a timestamp the gateway has sent.
func (r *relayHealth) ours(v int64) bool {
	return v > pingBase && v <= pingBase+r.seq*1000 && (v-pingBase)%1000 == 0
}

// onBDS records a packet from BDS.
func (r *relayHealth) onBDS(b []byte, now time.Time) {
	id, ok := rawID(b)
	r.mu.Lock()
	defer r.mu.Unlock()
	gap := now.Sub(r.bdsLast)
	r.w.bdsGap = max(r.w.bdsGap, gap)
	r.longestBDS = max(r.longestBDS, gap)
	r.bdsLast = now
	r.w.bdsPkts++
	r.w.bdsBytes += len(b)
	if !ok {
		return
	}
	switch id {
	case packet.IDLevelChunk, packet.IDSubChunk:
		r.chunks++
		r.w.chunks++
	case packet.IDChunkRadiusUpdated:
		var p packet.ChunkRadiusUpdated
		if decodeRaw(b, id, &p) {
			r.grantedRad = p.ChunkRadius
		}
	}
}

// nextPing returns the next ping to send to the client.
func (r *relayHealth) nextPing(now time.Time) *packet.NetworkStackLatency {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seq++
	ts := pingBase + r.seq*1000
	if len(r.pending) >= maxPending {
		r.pending = r.pending[1:]
	}
	r.pending = append(r.pending, pendingPing{ts: ts, at: now})
	r.sent++
	return &packet.NetworkStackLatency{Timestamp: ts, NeedsResponse: true}
}

// quiet reports a client gap that just reached stallWarn (started=true, once per gap) or one that just ended (ended=true).
func (r *relayHealth) quiet(now time.Time) (started bool, ended bool, gap time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	gap = now.Sub(r.clientLast)
	if gap >= stallWarn {
		if !r.quietLogged {
			r.quietLogged = true
			r.quietSince = r.clientLast
			return true, false, gap
		}
		return false, false, gap
	}
	if r.quietLogged {
		r.quietLogged = false
		return false, true, r.clientLast.Sub(r.quietSince)
	}
	return false, false, gap
}

// slowPing returns the age of the oldest unanswered ping when it is above slowPingLog and the game has answered before (a game that never
// answers is not news), at most once per healthInterval.
func (r *relayHealth) slowPing(now time.Time) time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.pending) == 0 || r.answered == 0 || now.Sub(r.lastSlowPing) < healthInterval {
		return 0
	}
	if age := now.Sub(r.pending[0].at); age > slowPingLog {
		r.lastSlowPing = now
		return age
	}
	return 0
}

func sinceOrNever(now, t time.Time) any {
	if t.IsZero() {
		return "never"
	}
	return now.Sub(t).Round(time.Second)
}

func ms(d time.Duration) time.Duration { return d.Round(time.Millisecond) }

// window returns the attributes of a "player health" line and starts the next window.
func (r *relayHealth) window(now time.Time) []any {
	r.mu.Lock()
	defer r.mu.Unlock()
	w := r.w
	r.w = healthWindow{}
	attrs := []any{
		"clientPkts", w.clientPkts, "clientGapMax", ms(w.clientGap),
		"bdsPkts", w.bdsPkts, "bdsKB", w.bdsBytes / 1024, "bdsGapMax", ms(w.bdsGap), "chunks", w.chunks,
		"moveAgo", sinceOrNever(now, r.lastMove), "lookAgo", sinceOrNever(now, r.lastLook), "actionAgo", sinceOrNever(now, r.lastAction),
	}
	if w.pingN > 0 {
		attrs = append(attrs, "gamePingAvg", ms(w.pingSum/time.Duration(w.pingN)), "gamePingMax", ms(w.pingMax))
	}
	if len(r.pending) > 0 {
		attrs = append(attrs, "gamePingWaiting", len(r.pending), "oldestWaiting", ms(now.Sub(r.pending[0].at)))
	}
	return attrs
}

// summary returns the attributes the "player left" line adds for the whole session.
func (r *relayHealth) summary(now time.Time) []any {
	r.mu.Lock()
	defer r.mu.Unlock()
	attrs := []any{
		"longestClientGap", ms(max(r.longestClientGap, now.Sub(r.clientLast))), "stalls", r.stalls, "longestBDSGap", ms(r.longestBDS),
		"moveAgo", sinceOrNever(now, r.lastMove), "lookAgo", sinceOrNever(now, r.lastLook), "actionAgo", sinceOrNever(now, r.lastAction),
		"chunks", r.chunks, "gamePings", r.answered, "gamePingsSent", r.sent, "gamePingMax", ms(r.pingMax), "lastGamePingAgo", sinceOrNever(now, r.lastAnswer),
	}
	if r.requestedRad != 0 || r.grantedRad != 0 {
		attrs = append(attrs, "chunkRadius", r.requestedRad, "chunkRadiusGranted", r.grantedRad)
	}
	return attrs
}

// connPath describes how a player is connected, without its address: the transport, the ICE candidate types of a WebRTC connection and
// whether the player's end is this PC, the local network or the internet ("relay" = through a TURN server).
func connPath(c *minecraft.Conn) (path string) {
	defer func() {
		if recover() != nil {
			path = "unknown"
		}
	}()
	switch remote := c.RemoteAddr().(type) {
	case *nethernet.Addr:
		local, _ := c.LocalAddr().(*nethernet.Addr)
		if remote.SelectedCandidate == nil {
			return "webrtc(no pair)"
		}
		rc := remote.SelectedCandidate
		lt := "?"
		if local != nil && local.SelectedCandidate != nil {
			lt = local.SelectedCandidate.Typ.String()
		}
		return "webrtc " + rc.Protocol.String() + " remote=" + rc.Typ.String() + " local=" + lt + " net=" + addrClass(net.ParseIP(rc.Address))
	case *net.UDPAddr:
		return "raknet net=" + addrClass(remote.IP)
	case nil:
		return "unknown"
	default:
		return remote.Network()
	}
}

// addrClass: "this-pc", "lan" or "internet".
func addrClass(ip net.IP) string {
	if ip == nil {
		return "unknown"
	}
	if ip.IsLoopback() {
		return "this-pc"
	}
	if addrs, err := net.InterfaceAddrs(); err == nil {
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok && n.IP.Equal(ip) {
				return "this-pc"
			}
		}
	}
	if ip.IsPrivate() || ip.IsLinkLocalUnicast() {
		return "lan"
	}
	return "internet"
}

// memoryTierName: login.ClientData.MemoryTier as gophertunnel documents Mojang's estimate.
func memoryTierName(t int) string {
	switch t {
	case 0:
		return "0(<1.5GB)"
	case 1:
		return "1(<2GB)"
	case 2:
		return "2(<4GB)"
	case 3:
		return "3(<8GB)"
	case 4:
		return "4(>8GB)"
	}
	return "unknown"
}
