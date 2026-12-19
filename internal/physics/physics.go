// Package physics is the movement of a Minecraft player for one tick: input → acceleration, friction,
// gravity, jumping, step-up, block collision, water/lava/cobweb/ladder. It is the code both the bot
// (client-side prediction for PlayerAuthInput on BDS) and the simulator (dragonfly players with
// SetExternalMovement) move with, so a policy sees the same movement in training and on the server.
//
// The rules follow the vanilla player (the Java movement code Bedrock's is modelled on); the
// constants that matter are in Config so they can be tuned against BDS (tests/e2e).
package physics

import (
	"math"

	"github.com/df-mc/dragonfly/server/block"
	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/world"
	"github.com/go-gl/mathgl/mgl64"
)

// World is where the player moves: dragonfly's world.Tx and the bot's terrain.Terrain both are one.
type World interface {
	Block(cube.Pos) world.Block
}

// Config holds the movement constants.
type Config struct {
	Width, Height, SneakHeight float64
	StepHeight                 float64
	Gravity, VerticalDrag      float64 // vy = (vy - Gravity) * VerticalDrag
	AirDrag                    float64 // horizontal velocity kept per tick in the air (0.91)
	DefaultSlip                float64 // block slipperiness (0.6; ice 0.98)
	MoveSpeed                  float64 // movement speed attribute (0.1)
	SprintMul, SneakMul        float64
	AirAccel, SprintAirAccel   float64
	JumpVel, SprintJumpBoost   float64
	JumpDelay                  int // ticks between jumps while holding jump
}

// Vanilla is the default player movement.
var Vanilla = Config{
	Width: 0.6, Height: 1.8, SneakHeight: 1.5,
	StepHeight: 0.6,
	Gravity:    0.08, VerticalDrag: 0.98,
	AirDrag: 0.91, DefaultSlip: 0.6,
	MoveSpeed: 0.1, SprintMul: 1.3, SneakMul: 0.3,
	AirAccel: 0.02, SprintAirAccel: 0.026,
	JumpVel: 0.42, SprintJumpBoost: 0.2,
	JumpDelay: 10,
}

// Input is what the player presses during one tick.
type Input struct {
	Forward float64 // -1 (back) .. 1 (forward)
	Strafe  float64 // -1 (right) .. 1 (left), Bedrock MoveVector.X
	Jump    bool
	Sprint  bool
	Sneak   bool
	// UsingItem: eating or drawing a bow. Movement input is scaled to 0.2 and sprinting stops (vanilla).
	UsingItem bool
	Yaw       float64 // degrees, 0 = +Z, 90 = -X
	// SpeedLevel / JumpLevel are the amplifier+1 of active Speed / Jump Boost effects (0 = none).
	SpeedLevel, JumpLevel int
}

// State is the player's movement state carried from tick to tick.
type State struct {
	Pos       mgl64.Vec3 // feet
	Vel       mgl64.Vec3 // blocks per tick
	OnGround  bool
	Sprinting bool
	Sneaking  bool
	// Collisions of the last tick.
	CollidedH, CollidedV bool
	InWater, InLava      bool
	InWeb, OnLadder      bool
	FallDistance         float64
	// Landed is the fall distance of a landing that happened this tick (0 otherwise).
	Landed    float64
	JumpTicks int
	// Jumped is true for the tick a jump started (PlayerAuthInput's StartJumping).
	Jumped bool
}

// BBox is the player's collision box at feet position pos.
func (c Config) BBox(pos mgl64.Vec3, sneaking bool) cube.BBox {
	h := c.Height
	if sneaking {
		h = c.SneakHeight
	}
	w := c.Width / 2
	return cube.Box(pos[0]-w, pos[1], pos[2]-w, pos[0]+w, pos[1]+h, pos[2]+w)
}

// Step advances the player by one tick.
func (c Config) Step(w World, s State, in Input) State {
	s.Jumped = false
	s.Sneaking = in.Sneak
	// sprinting is sticky (vanilla, and BDS's server-side movement): pressing sprint starts it, and it
	// lasts until the player stops moving forward, sneaks or runs into a wall, not until the key is
	// released. Stopping a sprint (a "w-tap") means releasing forward for a tick.
	switch {
	case in.Forward <= 0 || in.Sneak || s.CollidedH || in.UsingItem:
		s.Sprinting = false
	case in.Sprint:
		s.Sprinting = true
	}
	if s.JumpTicks > 0 {
		s.JumpTicks--
	}

	box := c.BBox(s.Pos, s.Sneaking)
	s.InWater, s.InLava, s.InWeb, s.OnLadder = c.touching(w, box)

	forward, strafe := in.Forward*0.98, in.Strafe*0.98
	if s.Sneaking {
		forward, strafe = forward*c.SneakMul, strafe*c.SneakMul
	}
	if in.UsingItem {
		forward, strafe = forward*0.2, strafe*0.2
	}

	// jumping
	if in.Jump {
		switch {
		case s.InWater || s.InLava:
			s.Vel[1] += 0.04
		case s.OnGround && s.JumpTicks == 0:
			s.Vel[1] = c.JumpVel + 0.1*float64(in.JumpLevel)
			if s.Sprinting {
				yaw := mgl64.DegToRad(in.Yaw)
				s.Vel[0] -= math.Sin(yaw) * c.SprintJumpBoost
				s.Vel[2] += math.Cos(yaw) * c.SprintJumpBoost
			}
			s.JumpTicks = c.JumpDelay
			s.Jumped = true
		}
	} else {
		s.JumpTicks = 0
	}

	switch {
	case s.InWater, s.InLava:
		drag := 0.8
		if !s.InWater {
			drag = 0.5
		}
		y0 := s.Pos[1]
		c.moveRelative(&s, strafe, forward, 0.02, in.Yaw)
		c.move(w, &s)
		s.Vel = mgl64.Vec3{s.Vel[0] * drag, s.Vel[1]*drag - 0.02, s.Vel[2] * drag}
		// pushing against a wall with room above lifts the player out of the liquid (vanilla)
		if s.CollidedH && c.free(w, c.BBox(s.Pos, s.Sneaking).Translate(mgl64.Vec3{s.Vel[0], s.Vel[1] + 0.6 - s.Pos[1] + y0, s.Vel[2]})) {
			s.Vel[1] = 0.3
		}
	default:
		friction := c.AirDrag
		if s.OnGround {
			friction = c.slip(w, s.Pos) * c.AirDrag
		}
		accel := c.AirAccel
		if s.Sprinting {
			accel = c.SprintAirAccel
		}
		if s.OnGround {
			speed := c.MoveSpeed * (1 + 0.2*float64(in.SpeedLevel))
			if s.Sprinting {
				speed *= c.SprintMul
			}
			accel = speed * (0.16277136 / (friction * friction * friction))
		}
		c.moveRelative(&s, strafe, forward, accel, in.Yaw)
		if s.OnLadder {
			s.Vel[0] = mgl64.Clamp(s.Vel[0], -0.15, 0.15)
			s.Vel[2] = mgl64.Clamp(s.Vel[2], -0.15, 0.15)
			s.FallDistance = 0
			if s.Vel[1] < -0.15 {
				s.Vel[1] = -0.15
			}
			if s.Sneaking && s.Vel[1] < 0 {
				s.Vel[1] = 0
			}
		}
		c.move(w, &s)
		if s.OnLadder && s.CollidedH {
			s.Vel[1] = 0.2
		}
		s.Vel[1] = (s.Vel[1] - c.Gravity) * c.VerticalDrag
		s.Vel[0] *= friction
		s.Vel[2] *= friction
	}
	if math.Abs(s.Vel[0]) < 0.003 {
		s.Vel[0] = 0
	}
	if math.Abs(s.Vel[1]) < 0.003 {
		s.Vel[1] = 0
	}
	if math.Abs(s.Vel[2]) < 0.003 {
		s.Vel[2] = 0
	}
	return s
}

// moveRelative adds input acceleration in the direction the player faces.
func (c Config) moveRelative(s *State, strafe, forward, accel, yawDeg float64) {
	d := strafe*strafe + forward*forward
	if d < 1e-4 {
		return
	}
	d = math.Sqrt(d)
	if d < 1 {
		d = 1
	}
	d = accel / d
	strafe, forward = strafe*d, forward*d
	yaw := mgl64.DegToRad(yawDeg)
	sin, cos := math.Sin(yaw), math.Cos(yaw)
	s.Vel[0] += strafe*cos - forward*sin
	s.Vel[2] += forward*cos + strafe*sin
}

// move applies the velocity with block collision and step-up, and updates the collision flags.
func (c Config) move(w World, s *State) {
	d := s.Vel
	if s.InWeb {
		d = mgl64.Vec3{d[0] * 0.25, d[1] * 0.05, d[2] * 0.25}
		s.Vel = mgl64.Vec3{}
	}
	box := c.BBox(s.Pos, s.Sneaking)
	if s.Sneaking && s.OnGround && d[1] <= 0 {
		d[0], d[2] = c.backOffEdge(w, box, d[0], d[2])
	}
	boxes := c.nearby(w, box.Extend(d))

	dx, dy, dz := d[0], d[1], d[2]
	moved := box
	for _, b := range boxes {
		dy = moved.YOffset(b, dy)
	}
	moved = moved.Translate(mgl64.Vec3{0, dy, 0})
	for _, b := range boxes {
		dx = moved.XOffset(b, dx)
	}
	moved = moved.Translate(mgl64.Vec3{dx, 0, 0})
	for _, b := range boxes {
		dz = moved.ZOffset(b, dz)
	}
	moved = moved.Translate(mgl64.Vec3{0, 0, dz})

	onGroundAfter := d[1] != dy && d[1] < 0
	// step up a block edge when walking into it on the ground
	if c.StepHeight > 0 && (s.OnGround || onGroundAfter) && (d[0] != dx || d[2] != dz) {
		sx, sy, sz := d[0], c.StepHeight, d[2]
		stepBoxes := c.nearby(w, box.Extend(mgl64.Vec3{sx, sy, sz}))
		up := box
		for _, b := range stepBoxes {
			sy = up.YOffset(b, sy)
		}
		up = up.Translate(mgl64.Vec3{0, sy, 0})
		for _, b := range stepBoxes {
			sx = up.XOffset(b, sx)
		}
		up = up.Translate(mgl64.Vec3{sx, 0, 0})
		for _, b := range stepBoxes {
			sz = up.ZOffset(b, sz)
		}
		up = up.Translate(mgl64.Vec3{0, 0, sz})
		down := -sy
		for _, b := range stepBoxes {
			down = up.YOffset(b, down)
		}
		up = up.Translate(mgl64.Vec3{0, down, 0})
		if sx*sx+sz*sz > dx*dx+dz*dz {
			dx, dy, dz = sx, sy+down, sz
			moved = up
		}
	}

	s.Pos = mgl64.Vec3{moved.Min()[0] + c.Width/2, moved.Min()[1], moved.Min()[2] + c.Width/2}
	s.CollidedH = d[0] != dx || d[2] != dz
	s.CollidedV = d[1] != dy
	s.OnGround = s.CollidedV && d[1] < 0
	s.Landed = 0
	if s.OnGround {
		if s.FallDistance > 0 || dy < 0 {
			s.Landed = s.FallDistance - dy // what fall damage is computed from (vanilla: distance - 3)
		}
		s.FallDistance = 0
	} else if dy < 0 {
		s.FallDistance -= dy
	}
	if d[0] != dx {
		s.Vel[0] = 0
	}
	if d[2] != dz {
		s.Vel[2] = 0
	}
	if s.CollidedV {
		s.Vel[1] = 0
	}
}

// nearby returns the collision boxes (in world coordinates) of all blocks overlapping area.
func (c Config) nearby(w World, area cube.BBox) []cube.BBox {
	min, max := area.Min(), area.Max()
	var out []cube.BBox
	for x := int(math.Floor(min[0])); x <= int(math.Floor(max[0])); x++ {
		for z := int(math.Floor(min[2])); z <= int(math.Floor(max[2])); z++ {
			// one block lower: fences and walls are 1.5 high
			for y := int(math.Floor(min[1])) - 1; y <= int(math.Floor(max[1])); y++ {
				pos := cube.Pos{x, y, z}
				b := w.Block(pos)
				if _, ok := b.(block.Air); ok {
					continue
				}
				if !solidForMovement(b) {
					continue
				}
				for _, bb := range b.Model().BBox(pos, w) {
					out = append(out, bb.Translate(pos.Vec3()))
				}
			}
		}
	}
	return out
}

// free reports whether box overlaps no collision box and no liquid.
// backOffEdge is vanilla's sneaking edge guard: a sneaking player on the ground does not walk off a ledge
// higher than a step; the horizontal move shrinks until there is ground under the box.
func (c Config) backOffEdge(w World, box cube.BBox, dx, dz float64) (float64, float64) {
	const st = 0.05
	over := func(x, z float64) bool {
		return len(c.nearby(w, box.Translate(mgl64.Vec3{x, -c.StepHeight, z}))) == 0 ||
			c.freeOfBlocks(w, box.Translate(mgl64.Vec3{x, -c.StepHeight, z}))
	}
	shrink := func(v float64) float64 {
		switch {
		case math.Abs(v) < st:
			return 0
		case v > 0:
			return v - st
		default:
			return v + st
		}
	}
	for dx != 0 && over(dx, 0) {
		dx = shrink(dx)
	}
	for dz != 0 && over(0, dz) {
		dz = shrink(dz)
	}
	for dx != 0 && dz != 0 && over(dx, dz) {
		dx, dz = shrink(dx), shrink(dz)
	}
	return dx, dz
}

// freeOfBlocks reports whether no block box intersects box (liquids do not count).
func (c Config) freeOfBlocks(w World, box cube.BBox) bool {
	for _, bb := range c.nearby(w, box) {
		if bb.IntersectsWith(box) {
			return false
		}
	}
	return true
}

func (c Config) free(w World, box cube.BBox) bool {
	for _, bb := range c.nearby(w, box) {
		if bb.IntersectsWith(box) {
			return false
		}
	}
	water, lava, _, _ := c.touching(w, box)
	return !water && !lava
}

// solidForMovement excludes blocks a player moves through although dragonfly gives them a box for
// other purposes (none known yet; liquids and cobwebs have no boxes).
func solidForMovement(world.Block) bool { return true }

// touching reports the special blocks the player's box overlaps.
func (c Config) touching(w World, box cube.BBox) (water, lava, web, ladder bool) {
	inner := box.Grow(-0.001)
	min, max := inner.Min(), inner.Max()
	for x := int(math.Floor(min[0])); x <= int(math.Floor(max[0])); x++ {
		for y := int(math.Floor(min[1])); y <= int(math.Floor(max[1])); y++ {
			for z := int(math.Floor(min[2])); z <= int(math.Floor(max[2])); z++ {
				switch b := w.Block(cube.Pos{x, y, z}).(type) {
				case block.Water:
					// the water surface is below the block top for flowing water
					top := float64(y) + 1 - liquidGap(b.Depth)
					if min[1] < top {
						water = true
					}
				case block.Lava:
					top := float64(y) + 1 - liquidGap(b.Depth)
					if min[1] < top {
						lava = true
					}
				case block.Cobweb:
					web = true
				case block.Ladder, block.Vines:
					ladder = true
				}
			}
		}
	}
	return
}

func liquidGap(depth int) float64 {
	if depth >= 8 || depth <= 0 {
		return 1.0 / 9
	}
	return float64(8-depth+1) / 9
}

// slip is the slipperiness of the block under the player's feet.
func (c Config) slip(w World, pos mgl64.Vec3) float64 {
	under := cube.Pos{int(math.Floor(pos[0])), int(math.Floor(pos[1] - 0.5)), int(math.Floor(pos[2]))}
	if f, ok := w.Block(under).(block.Frictional); ok {
		return f.Friction()
	}
	return c.DefaultSlip
}
