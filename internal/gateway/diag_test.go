package gateway

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

func makeRawPacket(t *testing.T, id uint32, totalLen int) []byte {
	t.Helper()
	var buf bytes.Buffer
	h := packet.Header{PacketID: id}
	if err := h.Write(&buf); err != nil {
		t.Fatal(err)
	}
	if pad := totalLen - buf.Len(); pad > 0 {
		buf.Write(make([]byte, pad))
	}
	return buf.Bytes()
}

func TestPacketNameLookup(t *testing.T) {
	if got := packetName(packet.IDText); got != "Text(9)" {
		t.Fatalf("packetName(IDText) = %q, want Text(9)", got)
	}
	if got := packetName(packet.IDMoveActorAbsolute); got != "MoveActorAbsolute(18)" {
		t.Fatalf("packetName(IDMoveActorAbsolute) = %q, want MoveActorAbsolute(18)", got)
	}
	if got := packetName(99999); got != "ID_99999" {
		t.Fatalf("packetName(99999) = %q, want ID_99999", got)
	}
}

func TestRelayDiagSummary(t *testing.T) {
	d := newRelayDiag()
	t0 := time.Unix(1_700_000_000, 0)

	// First 50ms window: 1 Text(9) + 3 MoveActorAbsolute(18) + 1 client PlayerAuthInput(144).
	d.recordBDS(makeRawPacket(t, packet.IDText, 40), t0)
	d.recordBDS(makeRawPacket(t, packet.IDMoveActorAbsolute, 42), t0.Add(10*time.Millisecond))
	d.recordBDS(makeRawPacket(t, packet.IDMoveActorAbsolute, 42), t0.Add(20*time.Millisecond))
	d.recordBDS(makeRawPacket(t, packet.IDMoveActorAbsolute, 42), t0.Add(30*time.Millisecond))
	d.recordClient(makeRawPacket(t, packet.IDPlayerAuthInput, 64), t0.Add(15*time.Millisecond))

	// Second 50ms window (> 50ms later): 1 large LevelChunk(58) + 1 SetTitle(88).
	t1 := t0.Add(70 * time.Millisecond)
	d.recordBDS(makeRawPacket(t, packet.IDLevelChunk, 4821), t1)
	d.recordBDS(makeRawPacket(t, packet.IDSetTitle, 100), t1.Add(12*time.Millisecond))
	d.recordClient(makeRawPacket(t, packet.IDText, 24), t1.Add(15*time.Millisecond))

	// Third packet in second window makes second window 3 pkts / 4963B vs first window 4 pkts / 166B.
	// MoveActorAbsolute still leads total count (3), followed by LevelChunk/SetTitle/Text (1 each).
	snap := d.snapshot(t1.Add(22 * time.Millisecond))

	wantBDSBytes := uint64(40 + 42*3 + 4821 + 100)
	if snap.BDSBytes != wantBDSBytes {
		t.Fatalf("BDSBytes = %d, want %d", snap.BDSBytes, wantBDSBytes)
	}
	wantClientBytes := uint64(64 + 24)
	if snap.ClientBytes != wantClientBytes {
		t.Fatalf("ClientBytes = %d, want %d", snap.ClientBytes, wantClientBytes)
	}
	if !strings.HasPrefix(snap.BDSTop, "MoveActorAbsolute(18)=3/") {
		t.Fatalf("BDSTop = %q, expected MoveActorAbsolute(18)=3/... first", snap.BDSTop)
	}
	if snap.BDSMaxPkt != "LevelChunk(58)=4821B" {
		t.Fatalf("BDSMaxPkt = %q, want LevelChunk(58)=4821B", snap.BDSMaxPkt)
	}
	// First window has 4 pkts, second window has 2 pkts, so maxWinPkts = 4 / maxWinBytes = 4921 (updated per window packet count vs bytes).
	if !strings.HasPrefix(snap.BDSMax50ms, "4pkts/") {
		t.Fatalf("BDSMax50ms = %q, want prefix 4pkts/", snap.BDSMax50ms)
	}
	// Last 5 BDS packets chronologically: 3x MoveActorAbsolute, LevelChunk, SetTitle (first Text(9) dropped by 5-item cap).
	wantLast := "MoveActorAbsolute(18):42B@-82ms, MoveActorAbsolute(18):42B@-72ms, MoveActorAbsolute(18):42B@-62ms, LevelChunk(58):4821B@-22ms, SetTitle(88):100B@-10ms"
	if snap.BDSLast != wantLast {
		t.Fatalf("BDSLast = %q\nwant      %q", snap.BDSLast, wantLast)
	}
	if !strings.Contains(snap.ClientLast, "PlayerAuthInput(144):64B") || !strings.Contains(snap.ClientLast, "Text(9):24B") {
		t.Fatalf("ClientLast = %q, expected both client packets", snap.ClientLast)
	}
}

func TestPionLoggerFilter(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	f := newPionLoggerFactory(logger)
	sctpLog := f.NewLogger("sctp")
	dtlsLog := f.NewLogger("dtls")

	sctpLog.Error("fatal init error")
	sctpLog.Warn("failed to serialize chunk")
	sctpLog.Debug("readLoop exited EOF")
	sctpLog.Debug("stats nT3Timeouts : 2")
	dtlsLog.Debug("decrypt failed: bad mac")
	sctpLog.Debug("aborting association: test")

	// Noisy debug/trace/non-state info must be suppressed at INFO level.
	sctpLog.Trace("trace spam")
	sctpLog.Debug("sending SACK: TSN 42")
	sctpLog.Info("routine setup step")

	out := buf.String()
	for _, want := range []string{
		"level=ERROR",
		"fatal init error",
		"level=WARN",
		"failed to serialize chunk",
		"readLoop exited EOF",
		"stats nT3Timeouts : 2",
		"decrypt failed: bad mac",
		"aborting association: test",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %q in filtered log output:\n%s", want, out)
		}
	}
	for _, unwanted := range []string{"trace spam", "sending SACK", "routine setup step"} {
		if strings.Contains(out, unwanted) {
			t.Fatalf("unexpected noisy message %q in log output:\n%s", unwanted, out)
		}
	}
}

func TestNewWebRTCAPIWithDiag(t *testing.T) {
	api, err := newWebRTCAPIWithDiag(nil, nil)
	if err != nil {
		t.Fatalf("newWebRTCAPIWithDiag(nil, nil) returned error: %v", err)
	}
	if api == nil {
		t.Fatal("newWebRTCAPIWithDiag returned nil API")
	}
}

func TestPionICENoiseIsNotAWarning(t *testing.T) {
	for _, msg := range []string{
		"Failed to ping without candidate pairs. Connection is not possible yet.",
		"Failed to send packet: write udp 100.68.19.31:55791->172.29.208.1:63744: wsasendto: A socket operation was attempted to an unreachable network.",
		"Failed to read from candidate udp6 host [fe80::1%Wi-Fi]:50550: i/o timeout",
		"failed to allocate on TURN client 20.202.43.102:3478 all retransmissions failed for x",
	} {
		if !isPionICENoise("ice", msg) {
			t.Errorf("%q should be treated as noise", msg)
		}
	}
	for _, msg := range []string{"Setting new connection state: Failed", "Setting new connection state: Connected"} {
		if isPionICENoise("ice", msg) {
			t.Errorf("%q must stay visible", msg)
		}
	}
	if isPionICENoise("sctp", "Failed to send packet") {
		t.Error("only the ice scope is filtered")
	}
}
