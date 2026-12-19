package gateway

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	nethernet "github.com/df-mc/go-nethernet"
	"github.com/df-mc/go-xsapi/v2/mpsd"
	"github.com/df-mc/go-xsapi/v2/presence"
	"github.com/google/uuid"
	"github.com/lactyy2/pia"
	"github.com/lactyy2/pia/signaling/messaging"
	"github.com/pion/webrtc/v4"
	"github.com/sandertv/gophertunnel/minecraft"
	"github.com/sandertv/gophertunnel/minecraft/auth"
	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/login"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
	"github.com/sandertv/gophertunnel/minecraft/resource"
)

const (
	// pendingTimeout: how long a connection opened to BDS may wait for its client to arrive (it downloads the resource packs first).
	pendingTimeout = 10 * time.Minute
	// handshakeTimeout: the spawn handshake of a client that is already there.
	handshakeTimeout = 40 * time.Second
	// silenceTimeout: a relayed client that sends nothing for this long is gone.
	silenceTimeout = 30 * time.Second
	// nethernetConnTimeout / nethernetNegotiationTimeout: mobile WebRTC ICE/DTLS handshakes often exceed go-nethernet's 5 s default.
	nethernetConnTimeout        = 20 * time.Second
	nethernetNegotiationTimeout = 20 * time.Second
	// probeReleaseWait: minimum gap after the one-time startup BDS pack-probe closes before the same
	// player dials BDS fresh, so BDS finishes releasing the player identity.
	probeReleaseWait = 600 * time.Millisecond
	// relayFlushMaxPackets / relayFlushMaxBytes: flush buffered BDS->client packets early so no
	// single 50ms Minecraft batch exceeds Bedrock's per-batch packet limit (~812) or grows huge.
	relayFlushMaxPackets = 128
	relayFlushMaxBytes   = 128 * 1024
)

func applyNetherNetTimeouts(cfg *nethernet.ListenConfig) {
	cfg.ConnContext = func(parent context.Context, _ *nethernet.Conn) (context.Context, context.CancelFunc) {
		return context.WithTimeout(parent, nethernetConnTimeout)
	}
	cfg.NegotiationContext = func(parent context.Context) (context.Context, context.CancelFunc) {
		return context.WithTimeout(parent, nethernetNegotiationTimeout)
	}
}

// DefaultVersion is the game version advertised in the friends list: the version of the BDS in bds/. Clients may hide worlds
// of another version, so it is pinned explicitly here.
const DefaultVersion = "1.26.70"

// DefaultWorldName is the name friends see in their friends tab.
const DefaultWorldName = "AI가 야생하는 거 구경하기"

// Config of the gateway.
type Config struct {
	TokenCache string
	// BDSAddr is the address of the Bedrock server the players are relayed to (its server-port, e.g. 127.0.0.1:19134). Empty = only publish the
	// session (players that join are told the server is not ready); useful to test the friends tab before BDS is configured for the relay.
	BDSAddr string
	// BDSTransport is how BDS is reached: TransportNetherNet (default since BDS 1.26.70, which has no RakNet: HTTP signaling on the TCP server-port) or TransportRakNet (BDS
	// older than 1.26.70 with `transport=raknet`, UDP server-port). See bds.go.
	BDSTransport string
	WorldName    string
	// MaxPlayers is the real player limit enforced by the gateway (BDS max-players must be at least as high).
	MaxPlayers int
	// DisplayMax is the maximum the friends list shows (default 10).
	DisplayMax int
	// BasePlayers is the player count the friends list shows for an empty world (default 3).
	BasePlayers int
	Version     string
	Protocol    int
	Setting     pia.BroadcastSetting
	// PublicAddr, when set (e.g. ":19150"), also accepts RakNet connections there - for a tunnel such as playit.gg that makes the server
	// reachable by address. Players are authenticated (Xbox login) exactly like friends-tab players and relayed to BDS, so BDS itself never
	// needs to be exposed.
	PublicAddr string
	// LANAddr, when set (e.g. ":19132"), accepts authenticated RakNet connections on the standard port, but drops all UDP packets whose remote
	// address is not a private LAN / loopback IP (lan.go). Devices on the home Wi-Fi see the server in the LAN worlds list while internet
	// scanners on a forwarded port 19132 get no response.
	LANAddr string
	// ICEPorts, when both are set, restricts the local UDP ports WebRTC (friends-tab joins) uses to this range, so a server's firewall only
	// needs that range open.
	ICEPortMin, ICEPortMax uint16
	// ICEUDPPort, when set (and no ICEPortMin/Max range), makes every friends-tab WebRTC connection use this one local UDP port through a mux
	// (icesettings.go), so the firewall and the router's NAT see one stable endpoint. 0 = a random port per connection.
	ICEUDPPort uint16
	// ICEIPv6 also offers IPv6 candidates to friends-tab players (default: IPv4 only).
	ICEIPv6 bool
	// HideIP restricts the friends-tab (WebRTC) connection to relayed candidates so that joiners never see this machine's IP address.
	// EXPERIMENTAL: with Microsoft's TURN servers the ICE handshake timed out for every client (2026-10-09), so it is off by default.
	HideIP bool
	// OnChatCommand, when set, gets every chat line a player sends that starts with "!" (e.g. "!ai"). It runs
	// on the relay goroutine, so it must not block; returning true keeps the line out of the public chat.
	OnChatCommand func(p ChatPlayer, message string) bool
	// CaptureItemRequests, when set, is a file that gets every item stack request real players send (with
	// the answers and the screens BDS opens), to learn the request forms of workstation screens.
	CaptureItemRequests string
	// IdentityFile keeps the ids BDS sees for every account (pin.go); default: identities.json next to the token cache.
	IdentityFile string
	Log          *slog.Logger
}

func (c *Config) defaults() {
	if c.BDSTransport == "" {
		c.BDSTransport = TransportNetherNet
	}
	if c.TokenCache == "" {
		c.TokenCache = DefaultTokenCache
	}
	if c.WorldName == "" {
		c.WorldName = DefaultWorldName
	}
	if c.MaxPlayers == 0 {
		c.MaxPlayers = 30
	}
	if c.DisplayMax == 0 {
		c.DisplayMax = 10
	}
	if c.BasePlayers == 0 {
		c.BasePlayers = 3
	}
	if c.IdentityFile == "" {
		c.IdentityFile = filepath.Join(filepath.Dir(c.TokenCache), "identities.json")
	}
	if c.Version == "" {
		c.Version = DefaultVersion
	}
	if c.Protocol == 0 {
		c.Protocol = protocol.CurrentProtocol
	}
	if c.Setting == 0 {
		c.Setting = pia.BroadcastSettingFriendsOfFriends
	}
	if c.Log == nil {
		c.Log = slog.Default()
	}
}

// pendingConn tracks a joining client between FetchResourcePacks and handleWithTransport. When resource packs are deferred,
// conn and claim remain nil until the client finishes downloading the packs and handleWithTransport dials BDS fresh.
type pendingConn struct {
	conn      *minecraft.Conn
	claim     *xuidClaim
	id        login.IdentityData
	forwarded login.ClientData
	dialedAt  time.Time
	closedAt  time.Time
	seq       uint64
}

// host is one run of the gateway (one signaling connection, one published session).
type host struct {
	cfg  Config
	log  *slog.Logger
	info WorldInfo
	sess *mpsd.Session

	mu            sync.Mutex
	nonces        map[string]string // xuid -> nonce handed to that player
	players       int
	pending       map[string]pendingConn // xuid -> pending join entry between FetchResourcePacks and handleWithTransport
	pendingSeq    uint64
	bdsPacksKnown bool
	bdsPacks      []*resource.Pack
	denied        map[string]string // xuid -> reason, set when the join was refused before BDS was dialled
	active        map[string]func() // xuid -> ends that player's relay (a rejoin must not meet its own old session in BDS)
	xuids         *xuidBook         // identity -> xuid of the relayed players, filled into the player lists BDS sends (fillXUIDs)

	pins *pinnedIDs

	capture *requestCapture // nil unless cfg.CaptureItemRequests

	pushMu sync.Mutex
}

// Serve publishes the session and relays players until ctx ends or a connection breaks (the caller restarts it).
func Serve(ctx context.Context, acc *Account, cfg Config) error {
	cfg.defaults()
	h := &host{cfg: cfg, log: cfg.Log, nonces: map[string]string{}, pending: map[string]pendingConn{}, denied: map[string]string{}, active: map[string]func(){},
		xuids: newXUIDBook()}
	h.pins = newPinnedIDs(cfg.IdentityFile, cfg.Log)
	if c, err := newRequestCapture(cfg.CaptureItemRequests); err != nil {
		cfg.Log.Warn("cannot open the item request capture file", "err", err)
	} else {
		h.capture = c
	}
	// Before anything can bring a player in: ask BDS for its packs, so that no player's own name has to (see primePacks).
	h.primePacks(ctx)
	xbl := acc.Client
	go h.keepPresence(ctx, xbl.Presence())

	src, err := ServiceTokenSource(ctx, xbl)
	if err != nil {
		return fmt.Errorf("service token: %w", err)
	}
	// A vanilla host advertises the id its signaling connection listens on; joiners send their WebRTC offers there.
	networkID := rand.Reader
	var raw [8]byte
	if _, err := networkID.Read(raw[:]); err != nil {
		return err
	}
	nid := binary.BigEndian.Uint64(raw[:]) >> 1
	msg, err := messaging.Dialer{NetworkID: strconv.FormatUint(nid, 10), IgnoreDeliveryNotification: true, Log: h.log}.DialContext(ctx, src)
	if err != nil {
		return fmt.Errorf("connect to the messaging service: %w", err)
	}
	defer msg.Close()

	user := xbl.UserInfo()
	h.info = WorldInfo{
		HostName:    user.GamerTag,
		OwnerXUID:   user.XUID,
		WorldName:   cfg.WorldName,
		Version:     cfg.Version,
		Protocol:    cfg.Protocol,
		MaxPlayers:  cfg.DisplayMax,
		BasePlayers: cfg.BasePlayers,
		Setting:     cfg.Setting,
		NetherNet:   nid,
		PmsgID:      msg.PlayerMessagingID().String(),
	}
	custom, err := h.info.CustomProperties(nil)
	if err != nil {
		return err
	}
	ref := mpsd.SessionReference{ServiceConfigID: auth.ServiceConfigID, TemplateName: "MinecraftLobby", Name: uuid.NewString()}
	sess, err := xbl.MPSD().Publish(ctx, ref, mpsd.PublishConfig{
		CustomProperties: custom,
		JoinRestriction:  cfg.Setting.JoinRestriction(),
		ReadRestriction:  cfg.Setting.ReadRestriction(),
	})
	if err != nil {
		return fmt.Errorf("publish the session: %w", err)
	}
	h.sess = sess
	defer sess.Close()
	sess.Handle(handlerFunc(h.onSessionChange))
	h.log.Info("session published", "world", cfg.WorldName, "host", user.GamerTag, "xuid", user.XUID, "setting", cfg.Setting,
		"netherNetId", nid, "pmsgId", h.info.PmsgID, "relay", cfg.BDSAddr != "")

	lc := minecraft.ListenConfig{
		MaximumPlayers:       cfg.MaxPlayers,
		TexturePacksRequired: true,
		ResourcePackDelivery: minecraft.ResourcePackDeliveryConfig{ChunkSize: 256 * 1024, ChunkSendDelay: 25 * time.Millisecond},
		FetchResourcePacks:   h.packsFor(true),
		ErrorLog:             h.log,
	}
	nn := minecraft.NetherNet{Log: h.log}
	applyNetherNetTimeouts(&nn.ListenConfig)
	signalingOf := func(m *messaging.Conn) nethernet.Signaling { return m }
	if cfg.HideIP {
		nn.ListenConfig.ICEGatherPolicy = webrtc.ICETransportPolicyRelay
	}
	api, closer, err := newFriendsAPI(h.log, cfg)
	if err != nil {
		return fmt.Errorf("ICE settings: %w", err)
	}
	if closer != nil {
		defer closer.Close()
		h.log.Info("friends-tab WebRTC connections share one UDP port", "port", cfg.ICEUDPPort)
	}
	nn.ListenConfig.API = api
	// listenOn puts the friends-tab listener on a signaling connection. The UDP port the WebRTC connections share (api) is made once above and
	// outlives every signaling connection: the players already in keep using it.
	listenOn := func(m *messaging.Conn) (*friendsLink, error) {
		n := nn
		n.Signaling = signalingOf(m)
		l, err := lc.ListenNetwork(n, "")
		if err != nil {
			return nil, err
		}
		return &friendsLink{
			l:     l,
			lost:  m.Context().Done(),
			cause: func() error { return context.Cause(m.Context()) },
			close: func() { _ = m.Close() },
			pmsg:  m.PlayerMessagingID().String(),
		}, nil
	}
	first, err := listenOn(msg)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	// Xbox closes the signaling connection from its side now and then (12-18 23:50 "Signaling server instance is shutting down", 12-19 00:30
	// "Closing connection"). Everybody used to be dropped: returning from Serve closes the UDP port the connections share. The players in
	// are not tied to the signaling, so it is dialled again here under the same network id and only new joiners wait for it.
	reconnect := func(ctx context.Context) (*friendsLink, error) {
		var last error
		wait := signalingRetryWait
		for i := 0; i < signalingRetries; i, wait = i+1, wait*2 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(wait):
			}
			dctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			m, err := messaging.Dialer{NetworkID: strconv.FormatUint(nid, 10), IgnoreDeliveryNotification: true, Log: h.log}.DialContext(dctx, src)
			cancel()
			if err != nil {
				last = err
				h.log.Warn("signaling reconnect failed", "attempt", i+1, "of", signalingRetries, "error", err)
				continue
			}
			link, err := listenOn(m)
			if err != nil {
				_ = m.Close()
				last = err
				h.log.Warn("signaling reconnect: could not listen", "attempt", i+1, "of", signalingRetries, "error", err)
				continue
			}
			h.mu.Lock()
			moved := h.info.PmsgID != link.pmsg
			h.info.PmsgID = link.pmsg
			h.mu.Unlock()
			if moved {
				go h.push() // the session names the messaging id of the connection that answers joiners
			}
			h.log.Info("signaling reconnected", "attempt", i+1, "pmsgId", link.pmsg, "pmsgIdChanged", moved)
			return link, nil
		}
		return nil, last
	}

	stopDirect, err := h.startDirect(ctx)
	if err != nil {
		return err
	}
	defer stopDirect()

	return h.serveFriends(ctx, first, reconnect, sess.Context().Done())
}

// startDirect starts the direct-address listeners that need no Xbox session (LAN-only and the optional
// public one). Each address serves Bedrock 1.26.70+ NetherNet (HTTP /v1/join on TCP + WebRTC on UDP)
// alongside RakNet (UDP) as a fallback for older clients. Joiners are still Xbox-authenticated by their
// login. The returned func closes them.
func (h *host) startDirect(ctx context.Context) (func(), error) {
	var closers []func()
	closeAll := func() {
		for _, c := range closers {
			c()
		}
	}
	newDirectConfig := func() minecraft.ListenConfig {
		return minecraft.ListenConfig{
			MaximumPlayers:       h.cfg.MaxPlayers,
			StatusProvider:       minecraft.NewStatusProvider(h.cfg.WorldName, "lodestar"),
			TexturePacksRequired: true,
			ResourcePackDelivery: minecraft.ResourcePackDeliveryConfig{ChunkSize: 256 * 1024, ChunkSendDelay: 25 * time.Millisecond},
			FetchResourcePacks:   h.packsFor(false), // no session, so no nonce; the Xbox login is still verified
			ErrorLog:             h.log,
		}
	}
	serveListener := func(l *minecraft.Listener, transport string) {
		closers = append(closers, func() { _ = l.Close() })
		go func() {
			<-ctx.Done()
			_ = l.Close()
		}()
		go func() {
			for {
				c, err := l.Accept()
				if err != nil {
					return
				}
				go h.handleWithTransport(ctx, l, c.(*minecraft.Conn), false, transport)
			}
		}()
	}

	if h.cfg.PublicAddr != "" {
		pubNN := newDirectConfig()
		pnl, err := pubNN.ListenNetwork(directNetherNet{log: h.log, lanOnly: false}, h.cfg.PublicAddr)
		if err != nil {
			closeAll()
			return nil, fmt.Errorf("listen NetherNet on %s: %w", h.cfg.PublicAddr, err)
		}
		h.log.Info("public NetherNet listener (HTTP /v1/join + WebRTC)", "addr", h.cfg.PublicAddr)
		serveListener(pnl, "public-nethernet")

		pubRak := newDirectConfig()
		pl, err := pubRak.Listen("raknet", h.cfg.PublicAddr)
		if err != nil {
			h.log.Warn("could not start public RakNet fallback listener", "addr", h.cfg.PublicAddr, "error", err)
		} else {
			h.log.Info("public RakNet listener", "addr", h.cfg.PublicAddr)
			serveListener(pl, "public-raknet")
		}
	}

	if h.cfg.LANAddr != "" {
		lanNN := newDirectConfig()
		lnl, err := lanNN.ListenNetwork(directNetherNet{log: h.log, lanOnly: true}, h.cfg.LANAddr)
		if err != nil {
			h.log.Warn("could not start LAN NetherNet listener", "addr", h.cfg.LANAddr, "error", err)
		} else {
			h.log.Info("LAN NetherNet listener (HTTP /v1/join + WebRTC, private IPs only)", "addr", h.cfg.LANAddr)
			serveListener(lnl, "lan-nethernet")
		}

		lanRak := newDirectConfig()
		ll, err := lanRak.ListenNetwork(lanRakNet{log: h.log}, h.cfg.LANAddr)
		if err != nil {
			h.log.Warn("could not start LAN RakNet listener (if BDS still holds 19132, restart BDS)", "addr", h.cfg.LANAddr, "error", err)
		} else {
			h.log.Info("LAN RakNet listener (private IPs only)", "addr", h.cfg.LANAddr)
			serveListener(ll, "lan-raknet")
		}
	}

	return closeAll, nil
}

// ServeLocal relays players that join over the LAN (and the public RakNet address, if set) without
// publishing anything to Xbox: no login of an alt account is needed. It returns when ctx ends.
func ServeLocal(ctx context.Context, cfg Config) error {
	cfg.defaults()
	h := &host{cfg: cfg, log: cfg.Log, nonces: map[string]string{}, pending: map[string]pendingConn{}, denied: map[string]string{}, active: map[string]func(){},
		xuids: newXUIDBook()}
	h.pins = newPinnedIDs(cfg.IdentityFile, cfg.Log)
	if c, err := newRequestCapture(cfg.CaptureItemRequests); err != nil {
		cfg.Log.Warn("cannot open the item request capture file", "err", err)
	} else {
		h.capture = c
	}
	h.primePacks(ctx)
	stop, err := h.startDirect(ctx)
	if err != nil {
		return err
	}
	defer stop()
	<-ctx.Done()
	return nil
}

// friendsLink is the friends-tab listener together with the signaling connection it runs on.
type friendsLink struct {
	l     *minecraft.Listener
	lost  <-chan struct{} // closed when the signaling connection ends
	cause func() error    // why it ended, nil while it is up
	close func()          // closes the signaling connection
	pmsg  string          // player messaging id of the connection
}

const (
	signalingRetries   = 5
	signalingRetryWait = 3 * time.Second // doubles after every failed attempt: 3, 6, 12, 24, 48 s
)

// serveFriends hands the friends-tab players to the relay. When the signaling connection is lost it asks redial for a new one and goes on; the
// players accepted before keep their relays (they run on ctx, not on the link). It returns when ctx ends, the session is gone, or redial gives up.
func (h *host) serveFriends(ctx context.Context, link *friendsLink, redial func(context.Context) (*friendsLink, error), sessDone <-chan struct{}) error {
	defer func() {
		_ = link.l.Close()
		link.close()
	}()
	for {
		stop := make(chan struct{})
		go func(link *friendsLink) {
			select {
			case <-ctx.Done():
			case <-link.lost:
				h.log.Warn("signaling connection closed", "cause", link.cause())
			case <-sessDone:
				h.log.Warn("session closed")
			case <-stop:
				return
			}
			_ = link.l.Close()
		}(link)
		var acceptErr error
		for {
			c, err := link.l.Accept()
			if err != nil {
				acceptErr = err
				break
			}
			go h.handleWithTransport(ctx, link.l, c.(*minecraft.Conn), true, "friends-nethernet")
		}
		close(stop)
		if ctx.Err() != nil {
			return nil
		}
		select {
		case <-sessDone:
			return fmt.Errorf("accept: %w", acceptErr)
		default:
		}
		cause := link.cause()
		if cause == nil {
			return fmt.Errorf("accept: %w", acceptErr)
		}
		h.log.Warn("signaling lost, dialling it again: the players already in stay", "cause", cause)
		link.close()
		next, err := redial(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("signaling lost: %w (reconnect: %v)", cause, err)
		}
		link = next
	}
}

// keepPresence repeats the "playing Minecraft" presence: it expires on the Xbox side unless it is refreshed (the server names the interval in
// X-Heartbeat-After), and an offline account does not show its joinable world in the friends tab.
func (h *host) keepPresence(ctx context.Context, p *presence.Client) {
	for {
		wait := 3 * time.Minute
		rctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		res, err := p.Update(rctx, presence.TitleRequest{State: presence.StateActive})
		cancel()
		if err != nil {
			h.log.Warn("presence update failed", "error", err)
			wait = 30 * time.Second
		} else if res.HeartbeatAfter > 0 {
			wait = res.HeartbeatAfter * 3 / 4
		}
		h.log.Debug("presence refreshed", "next", wait)
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

type handlerFunc func(*mpsd.Session)

func (f handlerFunc) HandleSessionChange(s *mpsd.Session) { f(s) }

// onSessionChange is the nonce handshake: every player that joined the session gets a nonce written into the session's custom properties
// (`nonces[<xuid>]`); the player copies it into its login data and we compare it when the NetherNet connection arrives.
func (h *host) onSessionChange(s *mpsd.Session) {
	changed := false
	h.mu.Lock()
	for _, m := range s.Members() {
		if m.Constants == nil || m.Constants.System == nil {
			continue
		}
		xuid := m.Constants.System.XUID
		if xuid == "" || xuid == h.info.OwnerXUID {
			continue
		}
		if _, ok := h.nonces[xuid]; !ok {
			h.nonces[xuid] = newNonce()
			changed = true
			h.log.Info("player joined the session", "xuid", xuid)
		}
	}
	h.mu.Unlock()
	if changed {
		go h.push()
	}
}

// push writes the current nonces and player count into the session.
func (h *host) push() {
	if h.sess == nil {
		return // no published session (the relay tests)
	}
	h.pushMu.Lock()
	defer h.pushMu.Unlock()
	h.mu.Lock()
	info := h.info
	info.Players = h.players
	nonces := make(map[string]string, len(h.nonces))
	for k, v := range h.nonces {
		nonces[k] = v
	}
	h.mu.Unlock()
	custom, err := info.CustomProperties(nonces)
	if err != nil {
		h.log.Error("encode session properties", "error", err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := h.sess.SetCustomProperties(ctx, custom); err != nil {
		h.log.Error("update session properties", "error", err)
	}
}

func newNonce() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// packsFor returns the FetchResourcePacks hook of a listener; nonceRequired is true for the friends-tab (NetherNet) listener.
func (h *host) packsFor(nonceRequired bool) func(login.IdentityData, login.ClientData, []*resource.Pack) []*resource.Pack {
	return func(id login.IdentityData, cd login.ClientData, current []*resource.Pack) []*resource.Pack {
		return h.fetchPacks(nonceRequired, id, cd, current)
	}
}

// fetchPacks runs while a client is joining: it checks the nonce and returns the resource packs to offer. When any resource packs must be
// downloaded, dialing BDS is deferred until after the client finishes downloading (using the once-probed BDS pack list), so BDS does not accumulate
// stale world/entity packets while a mobile client downloads for tens of seconds.
func (h *host) fetchPacks(nonceRequired bool, id login.IdentityData, cd login.ClientData, current []*resource.Pack) []*resource.Pack {
	h.mu.Lock()
	want, ok := h.nonces[id.XUID]
	known := h.bdsPacksKnown
	cached := h.bdsPacks
	h.mu.Unlock()
	if nonceRequired && (!ok || cd.Nonce == "" || cd.Nonce != want) {
		h.deny(id.XUID, "not in the session (nonce mismatch)")
		return current
	}
	if h.cfg.BDSAddr == "" {
		h.deny(id.XUID, "gateway runs without a relay")
		return current
	}
	forwarded := h.pins.apply(id, cd)
	h.log.Info("login ids", "player", id.DisplayName, "xuid", id.XUID, "clientSelf", cd.SelfSignedID, "clientOffline", cd.PlatformOfflineID,
		"clientOnline", cd.PlatformOnlineID != "", "deviceOS", cd.DeviceOS, "deviceModel", cd.DeviceModel, "gameVersion", cd.GameVersion, "bdsSelf", forwarded.SelfSignedID)

	storePending := func(pc pendingConn) {
		h.mu.Lock()
		h.pendingSeq++
		pc.seq = h.pendingSeq
		if old, ok := h.pending[id.XUID]; ok {
			if old.conn != nil {
				closeServer(old.conn)
			}
			if old.claim != nil {
				old.claim.release()
			}
		}
		h.pending[id.XUID] = pc
		h.mu.Unlock()
		// A client that gives up while it downloads the packs never reaches handle(): clean up its pending entry (and any open BDS conn).
		time.AfterFunc(pendingTimeout, func() {
			h.mu.Lock()
			cur, exists := h.pending[id.XUID]
			stale := exists && cur.seq == pc.seq
			if stale {
				delete(h.pending, id.XUID)
			}
			h.mu.Unlock()
			if stale {
				if pc.conn != nil {
					bdsCause := context.Cause(pc.conn.Context())
					attrs := []any{"player", id.DisplayName, "xuid", id.XUID, "waited", pendingTimeout}
					if bdsCause != nil {
						attrs = append(attrs, "bdsCause", bdsCause.Error())
					}
					h.log.Warn("the player never finished joining, closing its connection to BDS", attrs...)
					closeServer(pc.conn)
				} else {
					h.log.Warn("the player never finished downloading resource packs", "player", id.DisplayName, "xuid", id.XUID, "waited", pendingTimeout)
				}
				if pc.claim != nil {
					pc.claim.release()
				}
			}
		})
	}

	if known {
		offered := cached
		storePending(pendingConn{id: id, forwarded: forwarded, dialedAt: time.Now()})
		return offered
	}

	h.endRelay(id.XUID)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	// BDS announces the newcomer to the players that are in while the newcomer is still joining: the XUID must be known by then (see xuidBook).
	claim := h.xuids.claim(id.Identity, id.XUID)
	srv, err := DialBDS(ctx, h.cfg.BDSTransport, h.cfg.BDSAddr, minecraft.Dialer{
		IdentityData:        id,
		ClientData:          forwarded,
		KeepXBLIdentityData: true,
		ErrorLog:            h.log.With("side", "bds", "player", id.DisplayName, "xuid", id.XUID),
	})
	if err != nil {
		claim.release()
		h.log.Error("dial BDS", "player", id.DisplayName, "error", err)
		h.deny(id.XUID, "the game server is not reachable")
		return current
	}
	bdsPacks := append([]*resource.Pack(nil), srv.ResourcePacks()...)
	offered := bdsPacks
	h.mu.Lock()
	h.bdsPacks = bdsPacks
	h.bdsPacksKnown = true
	h.mu.Unlock()

	if len(offered) == 0 {
		storePending(pendingConn{conn: srv, claim: claim, id: id, forwarded: forwarded, dialedAt: time.Now()})
		return offered
	}

	closeServer(srv)
	claim.release()
	now := time.Now()
	h.log.Info("cached BDS resource pack list; deferring BDS dial until pack download completes",
		"player", id.DisplayName, "bdsPacks", len(bdsPacks), "offered", len(offered))
	storePending(pendingConn{id: id, forwarded: forwarded, dialedAt: now, closedAt: now})
	return offered
}

// The stand-in that asks BDS for its resource packs when the gateway starts. It is nobody's account and is not written to the identity file.
const (
	packCheckName     = "GatewayPackCheck"
	packCheckXUID     = "2535400000000000"
	packCheckIdentity = "00000000-0000-4000-8000-7cc000000000"
	// packCheckTimeout covers downloading the whole pack (about 15 s for 36 MB).
	packCheckTimeout = 60 * time.Second
)

// primedPacks keeps the pack list per BDS address across the automatic restarts of Serve (cmd/tcc-gateway restarts it when the signaling
// connection to Xbox is closed, which Xbox does now and then). A restart then does not log the stand-in in again: that took 13-16 s with a 36 MB
// pack, on top of the restart itself, with everybody already gone. A new pack needs a gateway restart, as it always did.
var primedPacks = struct {
	sync.Mutex
	byAddr map[string][]*resource.Pack
}{byAddr: map[string][]*resource.Pack{}}

// primePacks fills the pack list fetchPacks offers, before any player can join. Without it every player who joined before the first list was
// known logged in to BDS twice under their own name, once only to read the packs: the others saw them join, leave and join again. When BDS
// cannot be reached the list stays unknown and fetchPacks asks with the first player, as before.
func (h *host) primePacks(ctx context.Context) {
	if h.cfg.BDSAddr == "" {
		return
	}
	primedPacks.Lock()
	kept, again := primedPacks.byAddr[h.cfg.BDSAddr]
	primedPacks.Unlock()
	if again {
		h.mu.Lock()
		h.bdsPacks = kept
		h.bdsPacksKnown = true
		h.mu.Unlock()
		h.log.Info("kept the BDS resource packs from before the restart", "bdsPacks", len(kept))
		return
	}
	dctx, cancel := context.WithTimeout(ctx, packCheckTimeout)
	defer cancel()
	start := time.Now()
	srv, err := DialBDS(dctx, h.cfg.BDSTransport, h.cfg.BDSAddr, minecraft.Dialer{
		IdentityData:        login.IdentityData{DisplayName: packCheckName, XUID: packCheckXUID, Identity: packCheckIdentity},
		KeepXBLIdentityData: true,
		ErrorLog:            h.log.With("side", "bds", "player", packCheckName),
	})
	if err != nil {
		h.log.Warn("could not check the BDS resource packs at start, the first player to join will", "error", err)
		return
	}
	packs := append([]*resource.Pack(nil), srv.ResourcePacks()...)
	closeServer(srv)
	primedPacks.Lock()
	primedPacks.byAddr[h.cfg.BDSAddr] = packs
	primedPacks.Unlock()
	h.mu.Lock()
	h.bdsPacks = packs
	h.bdsPacksKnown = true
	h.mu.Unlock()
	h.log.Info("checked the BDS resource packs at start", "bdsPacks", len(packs), "took", time.Since(start).Round(time.Millisecond))
}

// endRelay closes the relay a player still has (they came back before the old connection was noticed as gone). BDS refuses a second login of the
// same identity and loads the record only after the old session saved it, so the old one must be gone before the new one is dialled.
func (h *host) endRelay(xuid string) {
	if xuid == "" {
		return
	}
	h.mu.Lock()
	end := h.active[xuid]
	h.mu.Unlock()
	if end == nil {
		return
	}
	h.log.Info("closing the previous session of a returning player", "xuid", xuid)
	end()
	time.Sleep(500 * time.Millisecond) // BDS saves the player when it sees the disconnect
}

// xuidOf returns the XUID of a player relayed by this gateway, "" for anybody else.
func (h *host) xuidOf(identity uuid.UUID) string { return h.xuids.lookup(identity) }

func (h *host) deny(xuid, reason string) {
	h.mu.Lock()
	h.denied[xuid] = reason
	h.mu.Unlock()
}

type relayEnd struct {
	side   string // "client", "bds", "watchdog", "replaced", "shutdown"
	reason string // "disconnect", "read_error", "write_error", "silence_timeout", "rejoin_replaced", "gateway_shutdown"
	err    error
}

func relayErrorReason(err error) string {
	var dc minecraft.DisconnectError
	if errors.As(err, &dc) {
		return "disconnect"
	}
	return "read_error"
}

func isUnexpectedClientEnd(ended relayEnd, clientCause error) bool {
	if ended.side == "bds" || ended.side == "watchdog" || ended.reason == "write_error" {
		return true
	}
	for _, e := range []error{ended.err, clientCause} {
		if e == nil {
			continue
		}
		s := strings.ToLower(e.Error())
		if strings.Contains(s, "nethernet:") || strings.Contains(s, "ice") || strings.Contains(s, "dtls") || strings.Contains(s, "sctp") || strings.Contains(s, "timeout") {
			return true
		}
	}
	return false
}

// handle relays one player: spawn handshake on both sides, then forward packets until either side ends. friendsTab is true for the NetherNet
// (friends tab) listener: only those players are candidates for a friend request.
func (h *host) handle(ctx context.Context, l *minecraft.Listener, client *minecraft.Conn, friendsTab bool) {
	tr := "raknet"
	if friendsTab {
		tr = "friends-nethernet"
	}
	h.handleWithTransport(ctx, l, client, friendsTab, tr)
}

func (h *host) handleWithTransport(ctx context.Context, l *minecraft.Listener, client *minecraft.Conn, friendsTab bool, transport string) {
	defer client.Close()
	id := client.IdentityData()
	cd := client.ClientData()
	deviceOS := cd.DeviceOS
	gameVer := cd.GameVersion
	log := h.log.With("player", id.DisplayName, "xuid", id.XUID)

	h.mu.Lock()
	p, havePending := h.pending[id.XUID]
	delete(h.pending, id.XUID)
	reason := h.denied[id.XUID]
	delete(h.denied, id.XUID)
	h.mu.Unlock()
	if !havePending {
		if reason == "" {
			reason = "the game server is not reachable"
		}
		log.Warn("join refused", "reason", reason, "transport", transport, "deviceOS", deviceOS, "gameVersion", gameVer)
		_ = l.Disconnect(client, reason)
		return
	}
	var packWait time.Duration
	if !p.dialedAt.IsZero() {
		packWait = time.Since(p.dialedAt).Round(time.Millisecond)
	}
	srv := p.conn
	claim := p.claim
	if srv == nil {
		if !p.closedAt.IsZero() {
			if rem := probeReleaseWait - time.Since(p.closedAt); rem > 0 {
				select {
				case <-time.After(rem):
				case <-ctx.Done():
					return
				case <-client.Context().Done():
					return
				}
			}
		}
		if ctx.Err() != nil || client.Context().Err() != nil {
			return
		}
		h.endRelay(id.XUID)
		if ctx.Err() != nil || client.Context().Err() != nil {
			return
		}
		dialID := p.id
		if dialID.XUID == "" && dialID.DisplayName == "" {
			dialID = id
		}
		forwarded := p.forwarded
		if forwarded.SelfSignedID == "" {
			forwarded = h.pins.apply(dialID, cd)
		}
		claim = h.xuids.claim(dialID.Identity, dialID.XUID)
		dctx, dcancel := context.WithTimeout(ctx, 20*time.Second)
		var err error
		srv, err = DialBDS(dctx, h.cfg.BDSTransport, h.cfg.BDSAddr, minecraft.Dialer{
			IdentityData:        dialID,
			ClientData:          forwarded,
			KeepXBLIdentityData: true,
			ErrorLog:            h.log.With("side", "bds", "player", dialID.DisplayName, "xuid", dialID.XUID),
			// The client already has the packs (from this gateway, the list cached by fetchPacks). Downloading them from BDS again on
			// every join kept the client waiting on its loading screen: about 15 s with a 36 MB pack (2026-12-16).
			DownloadResourcePack: func(uuid.UUID, string, int, int) bool { return false },
		})
		dcancel()
		if err != nil {
			claim.release()
			log.Error("dial BDS", "error", err, "transport", transport, "deviceOS", deviceOS, "gameVersion", gameVer, "packWait", packWait)
			_ = l.Disconnect(client, "the game server is not reachable")
			return
		}
	}
	var once sync.Once
	var replaced atomic.Bool
	end := func() { once.Do(func() { closeServer(srv) }) }
	defer end()
	defer func() {
		if claim != nil {
			claim.release()
		}
	}()
	h.mu.Lock()
	h.active[id.XUID] = func() {
		replaced.Store(true)
		end()
		_ = client.Close()
	}
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.active, id.XUID)
		h.mu.Unlock()
	}()

	gd := srv.GameData()
	var wg sync.WaitGroup
	var startErr, spawnErr error
	wg.Add(2)
	go func() { defer wg.Done(); startErr = client.StartGame(gd) }()
	go func() {
		defer wg.Done()
		if spawnErr = srv.DoSpawn(); spawnErr == nil {
			spawnErr = finishLoading(srv)
		}
	}()
	// a client that vanishes during the handshake must not hold the slot: closing both ends makes the two calls return
	handshake := time.AfterFunc(handshakeTimeout, func() {
		log.Warn("spawn handshake timed out, closing", "transport", transport, "deviceOS", deviceOS, "gameVersion", gameVer)
		end()
		_ = client.Close()
	})
	wg.Wait()
	handshake.Stop()
	if err := errors.Join(startErr, spawnErr); err != nil {
		attrs := []any{"error", err, "transport", transport, "deviceOS", deviceOS, "gameVersion", gameVer}
		if c := context.Cause(client.Context()); c != nil {
			attrs = append(attrs, "clientCause", c.Error())
		}
		if c := context.Cause(srv.Context()); c != nil {
			attrs = append(attrs, "bdsCause", c.Error())
		}
		log.Error("spawn handshake", attrs...)
		return
	}
	path := connPath(client)
	log.Info("player relayed", "transport", transport, "deviceOS", deviceOS, "gameVersion", gameVer, "packWait", packWait, "path", path,
		"latency", safeConnLatency(client).Round(time.Millisecond), "deviceModel", cd.DeviceModel, "memoryTier", memoryTierName(cd.MemoryTier),
		"maxViewDistance", cd.MaxViewDistance, "graphicsMode", cd.GraphicsMode, "uiProfile", cd.UIProfile, "inputMode", cd.CurrentInputMode,
		"guiScale", cd.GUIScale, "platformType", cd.PlatformType)
	h.mu.Lock()
	h.players++
	h.mu.Unlock()
	go h.push()

	relayedAt := time.Now()
	var lastRead atomic.Int64
	lastRead.Store(relayedAt.UnixNano())
	var watchdogFired atomic.Bool
	var clientPkts, bdsPkts atomic.Uint64
	diag := newRelayDiag()
	health := newRelayHealth(relayedAt)
	// connAlive: whether the client's connection itself (WebRTC / RakNet) was still up when the relay ended. A client that stopped sending
	// while its connection stayed up is a game that froze; one whose connection went down too lost its network or was closed.
	var aliveOnce sync.Once
	var connAlive bool
	markAlive := func() { aliveOnce.Do(func() { connAlive = client.Context().Err() == nil }) }
	var ended relayEnd
	defer func() {
		h.mu.Lock()
		h.players--
		h.mu.Unlock()
		go h.push()

		markAlive()
		now := time.Now()
		snap := diag.snapshot(now)
		lat := safeConnLatency(client)
		clientCause := context.Cause(client.Context())
		bdsCause := context.Cause(srv.Context())
		errStr := ""
		if ended.err != nil {
			errStr = ended.err.Error()
		}
		attrs := []any{
			"transport", transport,
			"deviceOS", deviceOS,
			"gameVersion", gameVer,
			"duration", now.Sub(relayedAt).Round(time.Millisecond),
			"side", ended.side,
			"reason", ended.reason,
			"connAlive", connAlive,
			"path", path,
			"lastClientPacketAgo", now.Sub(time.Unix(0, lastRead.Load())).Round(time.Millisecond),
			"clientPackets", clientPkts.Load(),
			"bdsPackets", bdsPkts.Load(),
			"clientBytes", snap.ClientBytes,
			"bdsBytes", snap.BDSBytes,
		}
		if lat > 0 {
			attrs = append(attrs, "latency", lat.Round(time.Millisecond))
		}
		attrs = append(attrs, health.summary(now)...)
		if snap.BDSMaxPkt != "" {
			attrs = append(attrs, "bdsMaxPkt", snap.BDSMaxPkt)
		}
		if snap.BDSMax50ms != "" {
			attrs = append(attrs, "bdsMax50ms", snap.BDSMax50ms)
		}
		if snap.BDSTop != "" {
			attrs = append(attrs, "bdsTop", snap.BDSTop)
		}
		if snap.ClientTop != "" {
			attrs = append(attrs, "clientTop", snap.ClientTop)
		}
		if snap.BDSLast != "" {
			attrs = append(attrs, "bdsLast", snap.BDSLast)
		}
		if snap.ClientLast != "" {
			attrs = append(attrs, "clientLast", snap.ClientLast)
		}
		if errStr != "" {
			attrs = append(attrs, "error", errStr)
		}
		if clientCause != nil && (errStr == "" || !strings.Contains(errStr, clientCause.Error())) {
			attrs = append(attrs, "clientCause", clientCause.Error())
		}
		if bdsCause != nil && (errStr == "" || !strings.Contains(errStr, bdsCause.Error())) {
			attrs = append(attrs, "bdsCause", bdsCause.Error())
		}
		if isUnexpectedClientEnd(ended, clientCause) {
			log.Warn("player left", attrs...)
		} else {
			log.Info("player left", attrs...)
		}
	}()

	done := make(chan relayEnd, 3)
	// A real client sends its input about 20 times a second. One that went silent without a disconnect (a dropped mobile connection, a tunnel
	// that lost its peer) would stay in BDS as a player that does not move: end it after a while. The same once-a-second monitor pings the
	// game, logs a client that goes quiet and writes the periodic "player health" line (health.go).
	watchdog := time.NewTicker(time.Second)
	defer watchdog.Stop()
	stopWatch := make(chan struct{})
	defer close(stopWatch)
	go func() {
		lastPing, lastHealth := relayedAt, relayedAt
		for {
			select {
			case <-stopWatch:
				return
			case <-watchdog.C:
			}
			now := time.Now()
			if now.Sub(time.Unix(0, lastRead.Load())) > silenceTimeout {
				watchdogFired.Store(true)
				markAlive()
				log.Warn("no packet from the client, ending the relay", "silent", silenceTimeout, "transport", transport, "deviceOS", deviceOS,
					"connAlive", connAlive, "latency", safeConnLatency(client).Round(time.Millisecond))
				done <- relayEnd{side: "watchdog", reason: "silence_timeout", err: fmt.Errorf("no packet from client for %s", silenceTimeout)}
				end()
				_ = client.Close()
				return
			}
			switch started, resumed, gap := health.quiet(now); {
			case started:
				log.Warn("the client stopped sending", "for", gap.Round(100*time.Millisecond), "connAlive", client.Context().Err() == nil,
					"latency", safeConnLatency(client).Round(time.Millisecond))
			case resumed:
				log.Warn("the client is sending again", "wasQuiet", gap.Round(100*time.Millisecond), "latency", safeConnLatency(client).Round(time.Millisecond))
			}
			if age := health.slowPing(now); age > 0 {
				log.Warn("the game answers slowly", "waiting", age.Round(100*time.Millisecond), "latency", safeConnLatency(client).Round(time.Millisecond))
			}
			if now.Sub(lastPing) >= pingInterval {
				lastPing = now
				_ = client.WritePacket(health.nextPing(now))
			}
			if now.Sub(lastHealth) >= healthInterval {
				lastHealth = now
				log.Info(healthMsg, append([]any{"latency", safeConnLatency(client).Round(time.Millisecond), "up", now.Sub(relayedAt).Round(time.Second)},
					health.window(now)...)...)
			}
		}
	}()
	// The packets are passed on as raw bytes, never decoded and encoded again: ReadPacket drops every packet its decoder does not read
	// exactly (only an error in the log). Reported 2026-10-24: through the relay the admin could not drop items, break or place blocks while
	// commands worked; a direct join could. Both connections speak the same protocol and BDS chose every id, so nothing needs rewriting.
	where := &playerWhere{dim: srv.GameData().Dimension, eye: srv.GameData().PlayerPosition, hasPos: true}
	go func() {
		var loading initialLoading
		for {
			b, err := client.ReadBytes()
			if err != nil {
				done <- relayEnd{side: "client", reason: relayErrorReason(err), err: err}
				return
			}
			clientPkts.Add(1)
			now := time.Now()
			lastRead.Store(now.UnixNano())
			diag.recordClient(b, now)
			h.capture.record(id.DisplayName, "client", b)
			if health.onClient(b, now) {
				continue // the answer to the gateway's own ping
			}
			if loading.drop(b) {
				continue // finishLoading already sent it
			}
			if h.cfg.OnChatCommand != nil {
				where.fromClient(b)
				if len(b) > 1 && b[0] == packet.IDText {
					var t packet.Text
					if decodeRaw(b, packet.IDText, &t) && strings.HasPrefix(strings.TrimSpace(t.Message), "!") &&
						h.cfg.OnChatCommand(where.player(id.DisplayName, id.XUID, client.ClientData().LanguageCode), strings.TrimSpace(t.Message)) {
						continue
					}
				}
			}
			if _, err := srv.Write(b); err != nil {
				done <- relayEnd{side: "bds", reason: "write_error", err: err}
				return
			}
		}
	}()
	go func() {
		var (
			batchPkts  int
			batchBytes int
			lastFlush  = time.Now()
		)
		for {
			b, err := srv.ReadBytes()
			if err != nil {
				var dc minecraft.DisconnectError
				if errors.As(err, &dc) {
					_ = l.Disconnect(client, dc.Error())
				}
				done <- relayEnd{side: "bds", reason: relayErrorReason(err), err: err}
				return
			}
			now := time.Now()
			bdsPkts.Add(1)
			diag.recordBDS(b, now)
			h.capture.record(id.DisplayName, "bds", b)
			health.onBDS(b, now)
			if h.cfg.OnChatCommand != nil {
				where.fromBDS(b)
			}
			if now.Sub(lastFlush) >= 50*time.Millisecond {
				batchPkts, batchBytes = 0, 0
				lastFlush = now
			}
			pk, ok, err := fillXUIDs(b, h.xuidOf)
			if err != nil {
				log.Warn("a player list could not be read, its XUIDs stay empty", "error", err)
			}
			if ok {
				if err := client.WritePacket(pk); err != nil {
					done <- relayEnd{side: "client", reason: "write_error", err: err}
					return
				}
			} else if _, err := client.Write(b); err != nil {
				done <- relayEnd{side: "client", reason: "write_error", err: err}
				return
			}
			batchPkts++
			batchBytes += len(b)
			if batchPkts >= relayFlushMaxPackets || batchBytes >= relayFlushMaxBytes {
				if err := client.Flush(); err != nil {
					done <- relayEnd{side: "client", reason: "write_error", err: err}
					return
				}
				batchPkts, batchBytes = 0, 0
				lastFlush = time.Now()
			}
		}
	}()
	select {
	case ended = <-done:
	case <-ctx.Done():
		ended = relayEnd{side: "shutdown", reason: "gateway_shutdown", err: context.Cause(ctx)}
	}
	if replaced.Load() {
		ended.side = "replaced"
		ended.reason = "rejoin_replaced"
	} else if watchdogFired.Load() && ended.side != "watchdog" {
		ended.side = "watchdog"
		ended.reason = "silence_timeout"
	}
}

// Friends lists the people the account follows / is followed by (used to verify that the alt account has friends before a test).
func Friends(ctx context.Context, acc *Account) ([]string, error) {
	users, err := acc.Client.Social().Friends(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, u := range users {
		out = append(out, fmt.Sprintf("%s (%s)", u.GamerTag, u.XUID))
	}
	return out, nil
}

var _ net.Conn = (*minecraft.Conn)(nil)

// Activities returns what the session directory shows for the account's own activity handles (is our session published and how is it flagged).
func Activities(ctx context.Context, acc *Account) ([]mpsd.ActivityHandle, error) {
	return acc.Client.MPSD().ActivitiesForUsers(ctx, auth.ServiceConfigID, []string{acc.Client.UserInfo().XUID})
}
