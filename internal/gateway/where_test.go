package gateway

import (
	"bytes"
	"testing"

	"github.com/go-gl/mathgl/mgl32"
	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

func rawOf(pk packet.Packet) []byte {
	buf := &bytes.Buffer{}
	h := packet.Header{PacketID: pk.ID()}
	_ = h.Write(buf)
	pk.Marshal(protocol.NewWriter(buf, 0))
	return buf.Bytes()
}

func TestPlayerWhere(t *testing.T) {
	w := &playerWhere{dim: 0, eye: mgl32.Vec3{0, 65.62, 0}, hasPos: true}
	w.fromClient(rawOf(&packet.PlayerAuthInput{Pitch: 10, Yaw: 20, Position: mgl32.Vec3{12.5, 71.62, -3.25}, InputData: protocol.NewInputFlags(packet.InputFlagCount)}))
	p := w.player("\ud55c\uae00", "123", "ko_KR")
	if p.Pos.Sub(mgl32.Vec3{12.5, 70, -3.25}).Len() > 1e-4 || p.Dim != 0 || !p.HasPos {
		t.Fatalf("after PlayerAuthInput: %+v", p)
	}
	w.fromBDS(rawOf(&packet.ChangeDimension{Dimension: 1, Position: mgl32.Vec3{1, 101.62, 2}}))
	p = w.player("\ud55c\uae00", "123", "ko_KR")
	if p.Dim != 1 || p.Pos.Sub(mgl32.Vec3{1, 100, 2}).Len() > 1e-4 {
		t.Fatalf("after ChangeDimension: %+v", p)
	}
	w.fromClient(rawOf(&packet.Text{Message: "hi"})) // not a movement packet: ignored
	if w.player("x", "", "").Dim != 1 {
		t.Fatal("a chat packet changed the position")
	}
}
