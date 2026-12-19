package bot

import (
	"math"
	"time"

	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/go-gl/mathgl/mgl32"
	"github.com/go-gl/mathgl/mgl64"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"

	"github.com/SuperProgrammingMaster/lodestar/internal/physics"
)

// Control is what the bot presses every tick until it is changed.
type Control struct {
	Forward float64 // -1 .. 1
	Strafe  float64 // -1 (right) .. 1 (left)
	Jump    bool
	Sprint  bool
	Sneak   bool
	Yaw     float32 // degrees, 0 = +Z (south), 90 = -X (west), 180 = -Z (north), -90 = +X (east)
	Pitch   float32 // degrees, positive looks down
}

// mover is the bot's client-side movement: it predicts every tick with the shared physics package
// against the terrain the server sent and reports the result in PlayerAuthInput, like a client.
type mover struct {
	cfg         physics.Config
	phys        physics.State
	ctl         Control
	ctlOn       bool
	ctlUntil    time.Time // ctl is released at this time (zero = never)
	sticky      bool      // ctl was set with SetKeys: hand actions (break, place, use) keep it held
	path        []mgl64.Vec3
	pathYaw     []float64 // per waypoint: the direction to push when climbing to it (NaN = none)
	pathIdx     int
	pathSprint  bool
	prev        Control
	corrections int
	lastFix     time.Time
	held        int // ticks the bot stood still because the ground under it was not loaded
	ride        rideState
	gliding     bool      // elytra open (the bot's own prediction; the server corrects it)
	glideFlag   int       // 1 = send StartGliding next tick, -1 = send StopGliding
	boostUntil  time.Time // a firework rocket pushes until then
	srvGliding  bool      // the server's gliding flag on the bot's own entity
	glideGrace  time.Time // touching the ground before this does not end the glide (rocket take-off)
}

func (m *mover) busy() string {
	switch {
	case len(m.path) > 0:
		return "walking a path"
	case m.ctlOn:
		return "holding keys"
	}
	return ""
}

// stopAll lets go of every key and drops the path (keeps where the bot looks).
func (m *mover) stopAll() {
	m.ctl = Control{Yaw: m.ctl.Yaw, Pitch: m.ctl.Pitch}
	m.ctlOn, m.path, m.pathYaw, m.pathIdx, m.ctlUntil, m.sticky = false, nil, nil, 0, time.Time{}, false
}

// stopForHands is what a hand action (break, place, use, eat) does to movement: it drops a path and timed
// keys, but keys held with SetKeys stay pressed, like a player holding W while placing.
func (m *mover) stopForHands() {
	if m.sticky && m.ctlOn {
		m.path, m.pathYaw, m.pathIdx = nil, nil, 0
		return
	}
	m.stopAll()
}

// SetKeys holds c until changed or released, also while the bot breaks, places or uses things.
func (b *Bot) SetKeys(c Control) {
	b.mu.Lock()
	b.mv.ctl, b.mv.ctlOn, b.mv.path, b.mv.ctlUntil, b.mv.sticky = c, true, nil, time.Time{}, true
	b.mu.Unlock()
}

// SetControl makes the bot press c every tick (for d, or until changed when d is 0); it stops any path.
func (b *Bot) SetControl(c Control, d time.Duration) {
	b.mu.Lock()
	b.mv.ctl, b.mv.ctlOn, b.mv.path, b.mv.sticky = c, true, nil, false
	b.mv.ctlUntil = time.Time{}
	if d > 0 {
		b.mv.ctlUntil = time.Now().Add(d)
	}
	b.mu.Unlock()
}

// Stop lets go of every key and stops walking.
func (b *Bot) Stop() {
	b.mu.Lock()
	b.mv.stopAll()
	b.using = false
	b.mu.Unlock()
}

// SetLook turns the head (degrees). It holds until the next look or movement.
func (b *Bot) SetLook(yaw, pitch float32) {
	b.mu.Lock()
	b.mv.ctl.Yaw, b.mv.ctl.Pitch = normYaw(yaw), clampPitch(pitch)
	b.mu.Unlock()
}

// LookAt turns the head towards a point.
func (b *Bot) LookAt(p mgl32.Vec3) {
	yaw, pitch := Look(b.Eye(), p)
	b.SetLook(yaw, pitch)
}

func normYaw(y float32) float32 {
	for y > 180 {
		y -= 360
	}
	for y <= -180 {
		y += 360
	}
	return y
}

func clampPitch(p float32) float32 { return max(-90, min(90, p)) }

// Physics is the bot's predicted movement state.
func (b *Bot) Physics() physics.State {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.mv.phys
}

// followPath starts walking along points (feet positions, block centres). The caller waits with pathDone.
func (b *Bot) followPath(points []mgl64.Vec3, sprint bool) {
	b.mu.Lock()
	b.mv.path, b.mv.pathYaw, b.mv.pathIdx, b.mv.pathSprint, b.mv.ctlOn = points, nil, 0, sprint, false
	b.mu.Unlock()
}

// pathProgress returns the index of the waypoint being walked to and whether a path is still active.
func (b *Bot) pathProgress() (int, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.mv.pathIdx, len(b.mv.path) > 0
}

// teleported resets the movement state at a position the server put the bot at (eye height).
func (m *mover) teleported(eye mgl32.Vec3) {
	m.phys = physics.State{Pos: feetOf(eye)}
}

// corrected adopts a CorrectPlayerMovePrediction.
func (m *mover) corrected(p *packet.CorrectPlayerMovePrediction) {
	m.phys.Pos = feetOf(p.Position)
	m.phys.Vel = vec64(p.Delta)
	m.phys.OnGround = p.OnGround
	m.corrections++
	m.lastFix = time.Now()
}

// knocked adopts a SetActorMotion for the bot itself (knockback, explosions).
func (m *mover) knocked(v mgl32.Vec3) {
	m.phys.Vel = vec64(v)
	m.phys.OnGround = false
}

func feetOf(eye mgl32.Vec3) mgl64.Vec3 {
	return mgl64.Vec3{float64(eye[0]), float64(eye[1]) - EyeHeight, float64(eye[2])}
}

func vec64(v mgl32.Vec3) mgl64.Vec3 { return mgl64.Vec3{float64(v[0]), float64(v[1]), float64(v[2])} }
func vec32(v mgl64.Vec3) mgl32.Vec3 { return mgl32.Vec3{float32(v[0]), float32(v[1]), float32(v[2])} }

// pathControl steers towards the current waypoint; it advances the waypoint index when it is reached.
func (m *mover) pathControl(c *Control) {
	for m.pathIdx < len(m.path) {
		t := m.path[m.pathIdx]
		d := mgl64.Vec3{t[0] - m.phys.Pos[0], 0, t[2] - m.phys.Pos[2]}
		dy := t[1] - m.phys.Pos[1]
		last := m.pathIdx == len(m.path)-1
		tol := 0.35
		if last {
			tol = 0.25
		}
		if d.Len() < tol && dy > -0.6 && dy < 0.6 {
			m.pathIdx++
			continue
		}
		c.Yaw = float32(mgl64.RadToDeg(math.Atan2(-d[0], d[2])))
		c.Pitch = 0
		c.Forward = 1
		if d.Len() < 0.6 && dy < -0.6 {
			c.Forward = 0.3 // dropping down: no need to overshoot the edge
			if d.Len() < 0.2 {
				c.Forward = 0 // straight down (a ladder): let go
			}
		}
		climbYaw := math.NaN()
		if m.pathIdx < len(m.pathYaw) {
			climbYaw = m.pathYaw[m.pathIdx]
		}
		if !math.IsNaN(climbYaw) && dy > 0.3 && d.Len() < 0.45 {
			c.Yaw, c.Forward = float32(climbYaw), 1 // climbing: push into the wall the ladder hangs on
		}
		c.Sprint = m.pathSprint && !last && d.Len() > 1.5
		onSupport := m.phys.OnGround || m.phys.InWater || m.phys.InLava || m.phys.OnLadder
		c.Jump = (dy > 0.55 && d.Len() < 1.6 && onSupport) || (m.phys.CollidedH && onSupport)
		if m.phys.InLava && dy > -0.3 {
			c.Jump = true // climb out of lava
		} else if m.phys.InWater {
			switch {
			case dy > 0.25:
				c.Jump = true // swim up
			case dy < -0.25:
				c.Jump = false
				c.Sneak = true // dive down in deep water instead of floating
				c.Pitch = 35
			}
		}
		m.ctl.Yaw, m.ctl.Pitch = c.Yaw, c.Pitch
		return
	}
	m.path, m.pathYaw, m.pathIdx = nil, nil, 0
}

// moveTick predicts one tick of movement and fills the movement part of pk. Call with b.mu held.
func (b *Bot) moveTick(pk *packet.PlayerAuthInput) {
	m := &b.mv
	if m.ctlOn && !m.ctlUntil.IsZero() && time.Now().After(m.ctlUntil) {
		m.ctl = Control{Yaw: m.ctl.Yaw, Pitch: m.ctl.Pitch}
		m.ctlOn, m.ctlUntil = false, time.Time{}
	}
	c := m.ctl
	if !m.ctlOn {
		c = Control{Yaw: c.Yaw, Pitch: c.Pitch}
		if len(m.path) > 0 {
			m.pathControl(&c)
		}
	}

	if m.ride.vehicle != 0 {
		b.rideTick(pk, c)
		return
	}
	if m.glideFlag != 0 || m.gliding {
		b.glideTick(pk, c)
		return
	}
	// the ground below must be there before predicting, or the bot would fall through the world
	feet := m.phys.Pos
	loaded := b.terrain.Loaded(cube.PosFromVec3(feet).Sub(cube.Pos{0, 1, 0})) && b.terrain.Loaded(cube.PosFromVec3(feet))
	if !loaded {
		m.held++
		c = Control{Yaw: c.Yaw, Pitch: c.Pitch}
	} else {
		in := physics.Input{
			Forward: clamp1(c.Forward), Strafe: clamp1(c.Strafe),
			Jump: c.Jump, Sprint: c.Sprint && b.food > 6, Sneak: c.Sneak, Yaw: float64(c.Yaw),
		}
		if l := math.Hypot(in.Forward, in.Strafe); l > 1 { // diagonal keyboard input is normalised
			in.Forward, in.Strafe = in.Forward/l, in.Strafe/l
		}
		c.Forward, c.Strafe = in.Forward, in.Strafe
		m.phys = m.cfg.Step(b.terrain, m.phys, in)
	}
	b.eye = vec32(m.phys.Pos.Add(mgl64.Vec3{0, EyeHeight, 0}))

	pk.Position = b.eye
	pk.Delta = vec32(m.phys.Vel)
	pk.Yaw, pk.HeadYaw, pk.Pitch = c.Yaw, c.Yaw, c.Pitch
	pk.MoveVector = mgl32.Vec2{float32(c.Strafe), float32(c.Forward)}
	pk.RawMoveVector = pk.MoveVector
	pk.AnalogueMoveVector = pk.MoveVector
	f := &pk.InputData
	set := func(flag int, on bool) {
		if on {
			f.Set(flag)
		}
	}
	set(packet.InputFlagUp, c.Forward > 0)
	set(packet.InputFlagDown, c.Forward < 0)
	set(packet.InputFlagLeft, c.Strafe > 0)
	set(packet.InputFlagRight, c.Strafe < 0)
	set(packet.InputFlagUpLeft, c.Forward > 0 && c.Strafe > 0)
	set(packet.InputFlagUpRight, c.Forward > 0 && c.Strafe < 0)
	set(packet.InputFlagDownLeft, c.Forward < 0 && c.Strafe > 0)
	set(packet.InputFlagDownRight, c.Forward < 0 && c.Strafe < 0)
	set(packet.InputFlagJumping, c.Jump)
	set(packet.InputFlagJumpDown, c.Jump)
	set(packet.InputFlagWantUp, c.Jump)
	set(packet.InputFlagJumpCurrentRaw, c.Jump)
	set(packet.InputFlagJumpPressedRaw, c.Jump && !m.prev.Jump)
	set(packet.InputFlagJumpReleasedRaw, !c.Jump && m.prev.Jump)
	set(packet.InputFlagStartJumping, m.phys.Jumped)
	sprinting := m.phys.Sprinting
	wasSprinting := m.prev.Sprint
	set(packet.InputFlagSprintDown, c.Sprint)
	set(packet.InputFlagSprinting, sprinting)
	set(packet.InputFlagStartSprinting, sprinting && !wasSprinting)
	set(packet.InputFlagStopSprinting, !sprinting && wasSprinting)
	set(packet.InputFlagSneakDown, c.Sneak)
	set(packet.InputFlagSneaking, c.Sneak)
	set(packet.InputFlagSneakCurrentRaw, c.Sneak)
	set(packet.InputFlagSneakPressedRaw, c.Sneak && !m.prev.Sneak)
	set(packet.InputFlagSneakReleasedRaw, !c.Sneak && m.prev.Sneak)
	set(packet.InputFlagStartSneaking, c.Sneak && !m.prev.Sneak)
	set(packet.InputFlagStopSneaking, !c.Sneak && m.prev.Sneak)
	set(packet.InputFlagHorizontalCollision, m.phys.CollidedH)
	set(packet.InputFlagVerticalCollision, m.phys.CollidedV)
	m.prev = c
	m.prev.Sprint = sprinting
}

func clamp1(v float64) float64 { return max(-1, min(1, v)) }
