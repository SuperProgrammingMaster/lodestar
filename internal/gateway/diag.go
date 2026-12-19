package gateway

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/logging"
	"github.com/pion/webrtc/v4"
	"github.com/sandertv/gophertunnel/minecraft"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

const (
	diagBurstWindow = 50 * time.Millisecond
	diagTopLimit    = 5
	diagLastLimit   = 5
)

var pionInfoKeywords = []string{
	"setting new connection state",
	"disconnected",
	"failed",
	"closed",
	"abort",
	"shutdown",
	"alert",
	"close_notify",
	"padded",
	"maximum message size",
	"oversized",
}

var pionDebugKeywords = []string{
	"readloop exited",
	"association closed",
	"stats nt3timeouts",
	"stats nfastretrans",
	"stats ndatas",
	"stats nsacks",
	"stats npackets",
	"aborting association",
	"closing association",
	"writeloop ended",
	"initial rwnd",
	"decrypt failed",
	"broken packet",
	"close_notify",
	"fatal",
	"alert",
}

type pionLoggerFactory struct {
	log *slog.Logger
}

// newPionLoggerFactory returns a Pion LoggerFactory that surfaces teardown, alert, retransmission,
// and state-change logs at normal INFO/WARN/ERROR levels while filtering per-packet trace/debug noise.
func newPionLoggerFactory(log *slog.Logger) logging.LoggerFactory {
	if log == nil {
		log = slog.Default()
	}
	return &pionLoggerFactory{log: log}
}

func (f *pionLoggerFactory) NewLogger(scope string) logging.LeveledLogger {
	return &pionLogger{log: f.log, scope: scope}
}

type pionLogger struct {
	log   *slog.Logger
	scope string
}

func (l *pionLogger) Trace(string)          {}
func (l *pionLogger) Tracef(string, ...any) {}

func (l *pionLogger) Debug(msg string) {
	l.emitDebug(msg)
}

func (l *pionLogger) Debugf(format string, args ...any) {
	l.emitDebug(fmt.Sprintf(format, args...))
}

func (l *pionLogger) Info(msg string) {
	l.emitInfo(msg)
}

func (l *pionLogger) Infof(format string, args ...any) {
	l.emitInfo(fmt.Sprintf(format, args...))
}

func (l *pionLogger) Warn(msg string) {
	msg = strings.TrimSpace(msg)
	if msg == "" {
		return
	}
	if isPionICENoise(l.scope, msg) {
		l.emitDebug(msg)
		return
	}
	l.log.Warn("pion", "scope", l.scope, "detail", msg)
}

// pionICENoiseKeywords are the ICE messages every join prints on a machine with several network adapters (Tailscale/VPN, Hyper-V/WSL, Wi-Fi, IPv6
// link-local): candidate pairs that cannot work are tried and fail while the pair that does work connects a moment later. They are only worth seeing
// when debugging (-debug); a join that really fails shows up as "Setting new connection state: Failed" and as the relay's own join errors.
var pionICENoiseKeywords = []string{
	"failed to ping without candidate pairs",
	"failed to send packet",
	"failed to read from candidate",
	"failed to allocate on turn client",
}

func isPionICENoise(scope, msg string) bool {
	return scope == "ice" && containsAnyFold(msg, pionICENoiseKeywords)
}

func (l *pionLogger) Warnf(format string, args ...any) {
	l.Warn(fmt.Sprintf(format, args...))
}

func (l *pionLogger) Error(msg string) {
	msg = strings.TrimSpace(msg)
	if msg != "" {
		l.log.Error("pion", "scope", l.scope, "detail", msg)
	}
}

func (l *pionLogger) Errorf(format string, args ...any) {
	l.Error(fmt.Sprintf(format, args...))
}

func (l *pionLogger) debugNeeded() bool {
	return l.log.Enabled(context.Background(), slog.LevelDebug)
}

func (l *pionLogger) emitInfo(msg string) {
	msg = strings.TrimSpace(msg)
	if msg == "" {
		return
	}
	if isPionICENoise(l.scope, msg) {
		l.emitDebug(msg)
		return
	}
	if shouldEmitPionInfo(l.scope, msg) || l.debugNeeded() {
		l.log.Info("pion", "scope", l.scope, "detail", msg)
	}
}

func (l *pionLogger) emitDebug(msg string) {
	msg = strings.TrimSpace(msg)
	if msg == "" {
		return
	}
	if shouldEmitPionDebug(l.scope, msg) {
		l.log.Info("pion", "scope", l.scope, "detail", msg)
		return
	}
	if l.debugNeeded() {
		l.log.Debug("pion", "scope", l.scope, "detail", msg)
	}
}

func containsAnyFold(s string, patterns []string) bool {
	lower := strings.ToLower(s)
	for _, p := range patterns {
		if strings.Contains(lower, p) {
			return true
		}
	}
	return false
}

func shouldEmitPionInfo(_ string, msg string) bool {
	return containsAnyFold(msg, pionInfoKeywords)
}

func shouldEmitPionDebug(scope, msg string) bool {
	if containsAnyFold(msg, pionDebugKeywords) {
		return true
	}
	if strings.EqualFold(scope, "sctp") {
		lower := strings.ToLower(msg)
		return strings.Contains(lower, "abort") || strings.Contains(lower, "shutdown")
	}
	return false
}

// newWebRTCAPIWithDiag builds a WebRTC API configured with the filtered Pion diagnostic logger.
func newWebRTCAPIWithDiag(log *slog.Logger, configure func(*webrtc.SettingEngine) error) (*webrtc.API, error) {
	var se webrtc.SettingEngine
	se.LoggerFactory = newPionLoggerFactory(log)
	se.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	if configure != nil {
		if err := configure(&se); err != nil {
			return nil, err
		}
	}
	return webrtc.NewAPI(webrtc.WithSettingEngine(se)), nil
}

var (
	packetNamesOnce sync.Once
	packetNames     map[uint32]string
)

func buildPacketNames() map[uint32]string {
	m := make(map[uint32]string, 256)
	addPool := func(pool packet.Pool) {
		for id, factory := range pool {
			if factory == nil {
				continue
			}
			if _, exists := m[id]; exists {
				continue
			}
			pk := factory()
			if pk == nil {
				continue
			}
			t := reflect.TypeOf(pk)
			if t.Kind() == reflect.Pointer {
				t = t.Elem()
			}
			if name := t.Name(); name != "" {
				m[id] = name
			}
		}
	}
	addPool(packet.NewServerPool())
	addPool(packet.NewClientPool())
	return m
}

func packetName(id uint32) string {
	packetNamesOnce.Do(func() {
		packetNames = buildPacketNames()
	})
	if name, ok := packetNames[id]; ok {
		return fmt.Sprintf("%s(%d)", name, id)
	}
	return fmt.Sprintf("ID_%d", id)
}

func packetIDFromRaw(raw []byte) (uint32, bool) {
	var h packet.Header
	err := h.Read(bytes.NewReader(raw))
	return h.PacketID, err == nil
}

type pktSample struct {
	id   uint32
	size int
	at   time.Time
}

type dirDiag struct {
	bytes       uint64
	counts      map[uint32]uint64
	sizes       map[uint32]uint64
	maxPktBytes int
	maxPktID    uint32
	winStart    time.Time
	winPkts     int
	winBytes    int
	maxWinPkts  int
	maxWinBytes int
	ring        [6]pktSample
	ringNext    int
	ringCount   int
}

func (d *dirDiag) record(raw []byte, now time.Time) {
	n := len(raw)
	d.bytes += uint64(n)
	if d.winStart.IsZero() || now.Sub(d.winStart) >= diagBurstWindow {
		d.winStart = now
		d.winPkts = 0
		d.winBytes = 0
	}
	d.winPkts++
	d.winBytes += n
	if d.winPkts > d.maxWinPkts {
		d.maxWinPkts = d.winPkts
	}
	if d.winBytes > d.maxWinBytes {
		d.maxWinBytes = d.winBytes
	}

	id, ok := packetIDFromRaw(raw)
	if !ok {
		return
	}
	if d.counts == nil {
		d.counts = make(map[uint32]uint64, 16)
		d.sizes = make(map[uint32]uint64, 16)
	}
	d.counts[id]++
	d.sizes[id] += uint64(n)
	if n > d.maxPktBytes {
		d.maxPktBytes = n
		d.maxPktID = id
	}
	d.ring[d.ringNext] = pktSample{id: id, size: n, at: now}
	d.ringNext = (d.ringNext + 1) % len(d.ring)
	if d.ringCount < len(d.ring) {
		d.ringCount++
	}
}

func (d *dirDiag) maxPacketText() string {
	if len(d.counts) == 0 {
		return ""
	}
	return fmt.Sprintf("%s=%dB", packetName(d.maxPktID), d.maxPktBytes)
}

func (d *dirDiag) maxBurstText() string {
	if d.maxWinPkts == 0 {
		return ""
	}
	return fmt.Sprintf("%dpkts/%s", d.maxWinPkts, formatBytesCompact(uint64(d.maxWinBytes)))
}

func (d *dirDiag) topPacketsText() string {
	if len(d.counts) == 0 {
		return ""
	}
	type entry struct {
		id    uint32
		count uint64
		bytes uint64
	}
	items := make([]entry, 0, len(d.counts))
	for id, cnt := range d.counts {
		items = append(items, entry{id: id, count: cnt, bytes: d.sizes[id]})
	}
	slices.SortFunc(items, func(a, b entry) int {
		if c := cmp.Compare(b.count, a.count); c != 0 {
			return c
		}
		return cmp.Compare(a.id, b.id)
	})
	if len(items) > diagTopLimit {
		items = items[:diagTopLimit]
	}
	parts := make([]string, len(items))
	for i, it := range items {
		parts[i] = fmt.Sprintf("%s=%d/%s", packetName(it.id), it.count, formatBytesCompact(it.bytes))
	}
	return strings.Join(parts, ", ")
}

func (d *dirDiag) lastPacketsText(now time.Time) string {
	if d.ringCount == 0 {
		return ""
	}
	take := min(d.ringCount, diagLastLimit)
	parts := make([]string, 0, take)
	for k := d.ringCount - take; k < d.ringCount; k++ {
		idx := (d.ringNext - d.ringCount + k + len(d.ring)) % len(d.ring)
		s := d.ring[idx]
		age := now.Sub(s.at).Round(time.Millisecond).Milliseconds()
		if age < 0 {
			age = 0
		}
		ageStr := "0ms"
		if age > 0 {
			ageStr = fmt.Sprintf("-%dms", age)
		}
		parts = append(parts, fmt.Sprintf("%s:%dB@%s", packetName(s.id), s.size, ageStr))
	}
	return strings.Join(parts, ", ")
}

// relayDiag records packet counts, byte volumes, 50 ms burst peaks, and recent samples for one relayed session.
type relayDiag struct {
	mu     sync.Mutex
	bds    dirDiag
	client dirDiag
}

type relayDiagSummary struct {
	ClientBytes uint64
	BDSBytes    uint64
	BDSMaxPkt   string
	BDSMax50ms  string
	BDSTop      string
	ClientTop   string
	BDSLast     string
	ClientLast  string
}

func newRelayDiag() *relayDiag {
	return &relayDiag{
		bds: dirDiag{
			counts: make(map[uint32]uint64, 32),
			sizes:  make(map[uint32]uint64, 32),
		},
		client: dirDiag{
			counts: make(map[uint32]uint64, 16),
			sizes:  make(map[uint32]uint64, 16),
		},
	}
}

func (d *relayDiag) recordBDS(raw []byte, now time.Time) {
	d.mu.Lock()
	d.bds.record(raw, now)
	d.mu.Unlock()
}

func (d *relayDiag) recordClient(raw []byte, now time.Time) {
	d.mu.Lock()
	d.client.record(raw, now)
	d.mu.Unlock()
}

func (d *relayDiag) snapshot(now time.Time) relayDiagSummary {
	d.mu.Lock()
	defer d.mu.Unlock()
	return relayDiagSummary{
		ClientBytes: d.client.bytes,
		BDSBytes:    d.bds.bytes,
		BDSMaxPkt:   d.bds.maxPacketText(),
		BDSMax50ms:  d.bds.maxBurstText(),
		BDSTop:      d.bds.topPacketsText(),
		ClientTop:   d.client.topPacketsText(),
		BDSLast:     d.bds.lastPacketsText(now),
		ClientLast:  d.client.lastPacketsText(now),
	}
}

func formatBytesCompact(n uint64) string {
	switch {
	case n < 1024:
		return fmt.Sprintf("%dB", n)
	case n < 10*1024:
		return fmt.Sprintf("%.1fKB", float64(n)/1024)
	case n < 1024*1024:
		return fmt.Sprintf("%dKB", n/1024)
	default:
		return fmt.Sprintf("%.1fMB", float64(n)/(1024*1024))
	}
}

func safeConnLatency(c *minecraft.Conn) (lat time.Duration) {
	if c == nil {
		return 0
	}
	defer func() {
		if recover() != nil {
			lat = 0
		}
	}()
	return c.Latency()
}
