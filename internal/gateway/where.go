package gateway

import (
	"bytes"
	"encoding/binary"
	"math"
	"sync"

	"github.com/go-gl/mathgl/mgl32"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// ChatPlayer is the player who sent a "!" chat line, as the gateway sees them.
type ChatPlayer struct {
	Name string
	XUID string
	// Lang is the game language the player's client runs in, e.g. "ko_KR" or "en_US".
	Lang string
	// Pos is the player's feet position from their last movement packet and Dim their dimension (0 overworld,
	// 1 nether, 2 the end), starting from where the player spawned.
	Pos    mgl32.Vec3
	Dim    int32
	HasPos bool
}

// playerWhere follows one relayed player's position (their PlayerAuthInput) and dimension (the server's
// ChangeDimension), so a command can find a player whose name the BDS console cannot spell (the console
// reads bytes, so a gamertag in Hangul cannot be typed into it).
type playerWhere struct {
	mu     sync.Mutex
	eye    mgl32.Vec3
	dim    int32
	hasPos bool
}

// fromClient reads the position out of a raw PlayerAuthInput (pitch, yaw, then the eye position).
func (w *playerWhere) fromClient(b []byte) {
	if len(b) < 2+20 || b[0] != 0x90 || b[1] != 0x01 { // varuint32 header 144 = PlayerAuthInput, sub-clients 0
		return
	}
	p := b[2+8:]
	f := func(i int) float32 { return math.Float32frombits(binary.LittleEndian.Uint32(p[i*4:])) }
	pos := mgl32.Vec3{f(0), f(1), f(2)}
	for _, v := range pos {
		if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
			return
		}
	}
	w.mu.Lock()
	w.eye, w.hasPos = pos, true
	w.mu.Unlock()
}

// fromBDS notes a dimension change sent to the player.
func (w *playerWhere) fromBDS(b []byte) {
	if len(b) < 2 || b[0] != packet.IDChangeDimension {
		return
	}
	var cd packet.ChangeDimension
	if !decodeRaw(bytes.Clone(b), packet.IDChangeDimension, &cd) {
		return
	}
	w.mu.Lock()
	w.dim = cd.Dimension
	w.eye, w.hasPos = cd.Position, true
	w.mu.Unlock()
}

func (w *playerWhere) player(name, xuid, lang string) ChatPlayer {
	w.mu.Lock()
	defer w.mu.Unlock()
	return ChatPlayer{Name: name, XUID: xuid, Lang: lang, Pos: w.eye.Sub(mgl32.Vec3{0, 1.62, 0}), Dim: w.dim, HasPos: w.hasPos}
}
