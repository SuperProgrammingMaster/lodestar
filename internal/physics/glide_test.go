package physics

import (
	"testing"

	"github.com/go-gl/mathgl/mgl64"
)

// A glide from rest, looking slightly down toward +Z, picks up forward speed and sinks far slower than a
// free fall; a firework boost pushes it to about 1.5 blocks a tick along the look.
func TestGlide(t *testing.T) {
	w := flatWorld{}
	s := State{Pos: mgl64.Vec3{0.5, 200, 0.5}}
	free := s
	for i := 0; i < 100; i++ {
		s = Vanilla.Glide(w, s, 0, 10, false)
		free = Vanilla.Step(w, free, Input{})
	}
	if s.Pos[2] < 40 {
		t.Fatalf("glided only %.1f blocks forward in 5 s", s.Pos[2])
	}
	if drop, freeDrop := 200-s.Pos[1], 200-free.Pos[1]; drop > freeDrop/2 {
		t.Fatalf("glide dropped %.1f blocks, free fall %.1f", drop, freeDrop)
	}
	b := State{Pos: mgl64.Vec3{0.5, 200, 0.5}}
	for i := 0; i < 30; i++ {
		b = Vanilla.Glide(w, b, 0, 0, true)
	}
	if v := b.Vel.Len(); v < 1.3 || v > 1.8 {
		t.Fatalf("boosted speed %.2f blocks/tick, want about 1.5", v)
	}
}
