package physics

import (
	"math"
	"testing"

	"github.com/df-mc/dragonfly/server/block"
	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/world"
	"github.com/go-gl/mathgl/mgl64"

	"github.com/SuperProgrammingMaster/lodestar/internal/terrain"
)

// flatWorld is a test world: stone at y < 0, air above, plus extra blocks.
type flatWorld map[cube.Pos]world.Block

func (w flatWorld) Block(pos cube.Pos) world.Block {
	if b, ok := w[pos]; ok {
		return b
	}
	if pos[1] < 0 {
		return block.Stone{}
	}
	return block.Air{}
}

func init() { terrain.Registry() }

func run(w World, s State, in Input, ticks int) State {
	for i := 0; i < ticks; i++ {
		s = Vanilla.Step(w, s, in)
	}
	return s
}

func standing() State { return State{Pos: mgl64.Vec3{0.5, 0, 0.5}, OnGround: true} }

func horizontal(v mgl64.Vec3) float64 { return math.Hypot(v[0], v[2]) }

func TestWalkAndSprintSpeed(t *testing.T) {
	w := flatWorld{}
	walk := run(w, standing(), Input{Forward: 1}, 40)
	// vanilla walking ≈ 4.317 m/s = 0.216 blocks/tick; the velocity after friction is a bit lower
	moved := Vanilla.Step(w, walk, Input{Forward: 1})
	if d := moved.Pos.Sub(walk.Pos); math.Abs(horizontal(d)-0.216) > 0.01 || d[2] <= 0 {
		t.Fatalf("walk step = %v (%.4f/tick), want ≈0.216 along +Z", d, horizontal(d))
	}
	sprint := run(w, standing(), Input{Forward: 1, Sprint: true}, 40)
	moved = Vanilla.Step(w, sprint, Input{Forward: 1, Sprint: true})
	if d := horizontal(moved.Pos.Sub(sprint.Pos)); math.Abs(d-0.2806) > 0.01 {
		t.Fatalf("sprint step = %.4f/tick, want ≈0.281 (5.612 m/s)", d)
	}
	if !moved.OnGround || moved.Pos[1] != 0 {
		t.Fatalf("left the ground walking on flat stone: %+v", moved)
	}
	// yaw 90 walks toward -X
	side := run(w, standing(), Input{Forward: 1, Yaw: 90}, 10)
	if side.Pos[0] >= 0.5 || math.Abs(side.Pos[2]-0.5) > 1e-9 {
		t.Fatalf("yaw 90 moved to %v, want -X", side.Pos)
	}
}

func TestSprintIsSticky(t *testing.T) {
	w := flatWorld{}
	s := run(w, standing(), Input{Forward: 1, Sprint: true}, 20)
	s = run(w, s, Input{Forward: 1}, 5)
	if !s.Sprinting {
		t.Fatal("releasing the sprint key stopped the sprint")
	}
	s = run(w, s, Input{}, 1)
	s = run(w, s, Input{Forward: 1}, 5)
	if s.Sprinting {
		t.Fatal("a w-tap did not stop the sprint")
	}
}

func TestJumpArc(t *testing.T) {
	w := flatWorld{}
	s := Vanilla.Step(w, standing(), Input{Jump: true})
	if !s.Jumped {
		t.Fatal("no jump on the ground")
	}
	peak, ticks := s.Pos[1], 1
	for !s.OnGround && ticks < 40 {
		s = Vanilla.Step(w, s, Input{})
		peak = max(peak, s.Pos[1])
		ticks++
	}
	// vanilla: ≈1.2522 blocks high, 12 ticks in the air
	if math.Abs(peak-1.2522) > 0.01 || ticks != 12 {
		t.Fatalf("jump peak %.4f after %d ticks airborne, want ≈1.2522 and 12", peak, ticks)
	}
}

func TestWallStopsAndStepUp(t *testing.T) {
	// a wall at z=3
	w := flatWorld{}
	for x := -2; x <= 2; x++ {
		w[cube.Pos{x, 0, 3}] = block.Stone{}
		w[cube.Pos{x, 1, 3}] = block.Stone{}
	}
	s := run(w, standing(), Input{Forward: 1}, 40)
	if math.Abs(s.Pos[2]-2.7) > 1e-6 || !s.CollidedH {
		t.Fatalf("against the wall at %v (collided %v), want z=2.7", s.Pos, s.CollidedH)
	}

	// a slab (0.5 high) is stepped onto, a full block (1.0) is not
	slab := flatWorld{cube.Pos{0, 0, 2}: block.Slab{Block: block.Stone{}}}
	s = run(slab, standing(), Input{Forward: 1}, 30)
	if s.Pos[2] < 3 || math.Abs(s.Pos[1]-0.5) > 1e-6 && s.Pos[2] < 3.3 {
		t.Fatalf("did not step over the slab: %v", s.Pos)
	}
	full := flatWorld{cube.Pos{0, 0, 2}: block.Stone{}}
	s = run(full, standing(), Input{Forward: 1}, 30)
	if s.Pos[2] > 1.71 || s.Pos[1] != 0 {
		t.Fatalf("walked onto a full block without jumping: %v", s.Pos)
	}
	// jumping while walking gets on top of it
	s = run(full, standing(), Input{Forward: 1, Jump: true}, 30)
	if s.Pos[1] < 1 && s.Pos[2] < 3 {
		t.Fatalf("could not jump onto a full block: %v", s.Pos)
	}
}

func TestFallAndLand(t *testing.T) {
	w := flatWorld{}
	s := State{Pos: mgl64.Vec3{0.5, 5, 0.5}}
	maxFall := 0.0
	for i := 0; i < 60 && !s.OnGround; i++ {
		s = Vanilla.Step(w, s, Input{})
		maxFall = max(maxFall, s.Landed)
	}
	if !s.OnGround || s.Pos[1] != 0 {
		t.Fatalf("did not land: %+v", s)
	}
	if math.Abs(maxFall-5) > 0.01 {
		t.Fatalf("fall distance at landing %.3f, want 5", maxFall)
	}
}

func TestCobwebAndWaterSlow(t *testing.T) {
	web := flatWorld{}
	for z := 0; z < 10; z++ {
		web[cube.Pos{0, 0, z}] = block.Cobweb{}
		web[cube.Pos{0, 1, z}] = block.Cobweb{}
	}
	s := run(web, standing(), Input{Forward: 1}, 20)
	if s.Pos[2]-0.5 > 0.6 || !s.InWeb {
		t.Fatalf("cobweb: moved %.3f in 20 ticks (inWeb %v), want a crawl", s.Pos[2]-0.5, s.InWeb)
	}
	water := flatWorld{}
	for y := -5; y < 3; y++ {
		water[cube.Pos{0, y, 0}] = block.Water{Depth: 8, Still: true}
	}
	s = run(water, State{Pos: mgl64.Vec3{0.5, 1, 0.5}}, Input{}, 10)
	if !s.InWater || s.Pos[1] < -1 {
		t.Fatalf("water: at %v after 10 ticks (inWater %v), want a slow sink", s.Pos, s.InWater)
	}
	up := run(water, State{Pos: mgl64.Vec3{0.5, -3, 0.5}}, Input{Jump: true}, 20)
	if up.Pos[1] <= -3 {
		t.Fatalf("holding jump in water did not swim up: %v", up.Pos)
	}
}

func TestClimbOutOfPool(t *testing.T) {
	// a 1-deep pool at y=-1 from z=0 to z=3, the floor continues at y=0 behind it
	w := flatWorld{}
	for x := -2; x <= 2; x++ {
		for z := 0; z <= 3; z++ {
			w[cube.Pos{x, -1, z}] = block.Water{Depth: 8, Still: true}
		}
	}
	s := run(w, State{Pos: mgl64.Vec3{0.5, -1, 0.5}}, Input{Forward: 1, Jump: true}, 80)
	if s.Pos[2] < 5 || s.Pos[1] != 0 {
		t.Fatalf("did not walk out of the pool: %v", s.Pos)
	}
}

func TestKnockbackVelocityIsUsed(t *testing.T) {
	s := standing()
	s.Vel = mgl64.Vec3{0.4, 0.4, 0}
	s.OnGround = false
	s = Vanilla.Step(flatWorld{}, s, Input{})
	if s.Pos[0] <= 0.5 || s.Pos[1] <= 0 {
		t.Fatalf("knockback velocity not applied: %v", s.Pos)
	}
}
