package gateway

import (
	"bytes"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-gl/mathgl/mgl32"
	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

func authInput(move mgl32.Vec2, yaw float32) *packet.PlayerAuthInput {
	pk := &packet.PlayerAuthInput{InputMode: packet.InputModeMouse, PlayMode: packet.PlayModeNormal, InteractionModel: packet.InteractionModelClassic,
		InputData: protocol.NewInputFlags(packet.InputFlagCount), MoveVector: move, Yaw: yaw, HeadYaw: yaw}
	pk.InputData.Set(packet.InputFlagVerticalCollision)
	return pk
}

// The gateway's ping is answered by the game and that answer must not reach BDS; BDS's own pings and answers pass untouched.
func TestHealthPingAnswersAreKeptFromBDS(t *testing.T) {
	t0 := time.Unix(1000, 0)
	h := newRelayHealth(t0)
	p1 := h.nextPing(t0)
	p2 := h.nextPing(t0.Add(time.Second))
	if !p1.NeedsResponse || p1.Timestamp == p2.Timestamp {
		t.Fatalf("pings %+v %+v", p1, p2)
	}
	if !h.onClient(encodeRaw(t, &packet.NetworkStackLatency{Timestamp: p2.Timestamp}), t0.Add(1300*time.Millisecond)) {
		t.Fatal("the answer to the gateway's ping was relayed")
	}
	// some game versions answer with the timestamp times 1000
	if !h.onClient(encodeRaw(t, &packet.NetworkStackLatency{Timestamp: p1.Timestamp * 1000}), t0.Add(2*time.Second)) {
		t.Fatal("the answer times 1000 was relayed")
	}
	if h.onClient(encodeRaw(t, &packet.NetworkStackLatency{Timestamp: 1_733_000_000_123}), t0.Add(2*time.Second)) {
		t.Fatal("an answer to BDS was kept back")
	}
	if h.onClient(encodeRaw(t, &packet.NetworkStackLatency{Timestamp: pingBase + 99*1000}), t0.Add(2*time.Second)) {
		t.Fatal("a timestamp the gateway never sent was kept back")
	}
	if h.answered != 2 || h.pingMax != 2*time.Second || len(h.pending) != 0 {
		t.Fatalf("answered=%d pingMax=%s pending=%d", h.answered, h.pingMax, len(h.pending))
	}
	line := attrText(h.window(t0.Add(3 * time.Second)))
	if !strings.Contains(line, "gamePingMax=2s") || !strings.Contains(line, "gamePingAvg=1.15s") {
		t.Fatalf("health line %s", line)
	}
}

// Pings the game never answers are forgotten after maxPending, and a late answer to a forgotten one is still kept from BDS.
func TestHealthPendingPingsAreBounded(t *testing.T) {
	t0 := time.Unix(1000, 0)
	h := newRelayHealth(t0)
	first := h.nextPing(t0)
	for i := range maxPending + 4 {
		h.nextPing(t0.Add(time.Duration(i+1) * time.Second))
	}
	if len(h.pending) != maxPending {
		t.Fatalf("%d pending", len(h.pending))
	}
	if !h.onClient(encodeRaw(t, &packet.NetworkStackLatency{Timestamp: first.Timestamp}), t0.Add(time.Minute)) {
		t.Fatal("a late answer to a forgotten ping was relayed")
	}
	if h.answered != 0 || h.unmatchedAnswers != 1 {
		t.Fatalf("answered=%d unmatched=%d", h.answered, h.unmatchedAnswers)
	}
}

// moveAgo / lookAgo / actionAgo: when the player last pressed a movement key, turned the view or did something; BDS's idle kick
// (player-idle-timeout) is about these.
func TestHealthTracksInput(t *testing.T) {
	t0 := time.Unix(1000, 0)
	h := newRelayHealth(t0)
	h.onClient(encodeRaw(t, authInput(mgl32.Vec2{}, 10)), t0.Add(time.Second))
	h.onClient(encodeRaw(t, authInput(mgl32.Vec2{0, 1}, 10)), t0.Add(2*time.Second))
	h.onClient(encodeRaw(t, authInput(mgl32.Vec2{}, 40)), t0.Add(3*time.Second))
	h.onClient(encodeRaw(t, &packet.ModalFormResponse{FormID: 3}), t0.Add(4*time.Second))
	h.onClient(encodeRaw(t, &packet.RequestChunkRadius{ChunkRadius: 12, MaxChunkRadius: 12}), t0.Add(5*time.Second))
	h.onBDS(encodeRaw(t, &packet.ChunkRadiusUpdated{ChunkRadius: 10}), t0.Add(5*time.Second))
	h.onBDS(encodeRaw(t, &packet.LevelChunk{}), t0.Add(5*time.Second))
	got := attrText(h.summary(t0.Add(10 * time.Second)))
	for _, want := range []string{"moveAgo=8s", "lookAgo=7s", "actionAgo=6s", "chunkRadius=12", "chunkRadiusGranted=10", "chunks=1"} {
		if !strings.Contains(got, want) {
			t.Errorf("summary lacks %s: %s", want, got)
		}
	}
	if fresh := attrText(newRelayHealth(t0).summary(t0)); !strings.Contains(fresh, "moveAgo=never") {
		t.Errorf("a player that never moved: %s", fresh)
	}
}

// A client gap is reported once when it reaches stallWarn and once when the client is back, and counted as a stall.
func TestHealthQuietClient(t *testing.T) {
	t0 := time.Unix(1000, 0)
	h := newRelayHealth(t0)
	if s, e, _ := h.quiet(t0.Add(time.Second)); s || e {
		t.Fatal("1 s is not quiet")
	}
	if s, _, gap := h.quiet(t0.Add(4 * time.Second)); !s || gap != 4*time.Second {
		t.Fatalf("not reported at 4 s (gap %s)", gap)
	}
	if s, e, _ := h.quiet(t0.Add(5 * time.Second)); s || e {
		t.Fatal("reported twice")
	}
	h.onClient(encodeRaw(t, authInput(mgl32.Vec2{}, 0)), t0.Add(6*time.Second))
	if _, e, gap := h.quiet(t0.Add(6500 * time.Millisecond)); !e || gap != 6*time.Second {
		t.Fatalf("end not reported (gap %s)", gap)
	}
	if h.stalls != 1 || h.longestClientGap != 6*time.Second {
		t.Fatalf("stalls=%d longest=%s", h.stalls, h.longestClientGap)
	}
}

func TestAddrClass(t *testing.T) {
	for ip, want := range map[string]string{"127.0.0.1": "this-pc", "192.168.0.7": "lan", "10.1.2.3": "lan", "8.8.8.8": "internet", "": "unknown"} {
		if got := addrClass(net.ParseIP(ip)); got != want {
			t.Errorf("%q: %s, want %s", ip, got, want)
		}
	}
}

// The periodic health lines go to the log file only; everything else goes to both.
func TestLogHandlerKeepsHealthOffTheConsole(t *testing.T) {
	var console, file bytes.Buffer
	log := slog.New(NewLogHandler(&console, &file, slog.LevelInfo)).With("player", "P")
	log.Info(healthMsg, "latency", time.Millisecond)
	log.Warn("player left", "side", "client")
	log.Debug("hidden")
	if strings.Contains(console.String(), healthMsg) || !strings.Contains(console.String(), "player left") {
		t.Fatalf("console:\n%s", console.String())
	}
	if !strings.Contains(file.String(), healthMsg) || !strings.Contains(file.String(), "player left") || !strings.Contains(file.String(), "player=P") {
		t.Fatalf("file:\n%s", file.String())
	}
	if strings.Contains(file.String(), "hidden") {
		t.Fatal("debug line written at info level")
	}
}

func TestOpenLogFileKeepsTheNewest(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"gateway_20261201_100000.log", "gateway_20261202_100000.log", "gateway_20261203_090000.log", "other.txt"} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	f, err := OpenLogFile(dir, time.Date(2026, 12, 3, 10, 0, 0, 0, time.Local), 2)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	left, _ := filepath.Glob(filepath.Join(dir, "*"))
	var names []string
	for _, p := range left {
		names = append(names, filepath.Base(p))
	}
	if strings.Join(names, ",") != "gateway_20261203_090000.log,gateway_20261203_100000.log,other.txt" {
		t.Fatalf("left %v", names)
	}
}

func attrText(attrs []any) string {
	var b bytes.Buffer
	slog.New(slog.NewTextHandler(&b, nil)).Info("x", attrs...)
	return b.String()
}
