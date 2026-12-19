package bot

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/go-gl/mathgl/mgl32"
	"github.com/go-gl/mathgl/mgl64"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"

	"github.com/SuperProgrammingMaster/lodestar/internal/physics"
)

// Elytra gliding. The bot opens the elytra (StartGliding) while falling, predicts the flight with the
// vanilla elytra formula (physics.Glide) and steers with its look: pitch down to gain speed, up to
// climb. A firework rocket used while gliding pushes along the look direction for about 1.5 s.

// glideTick fills a PlayerAuthInput while gliding. Call with b.mu held.
func (b *Bot) glideTick(pk *packet.PlayerAuthInput, c Control) {
	m := &b.mv
	f := &pk.InputData
	switch m.glideFlag {
	case 1:
		// a player opens the elytra by pressing jump in the air
		f.Set(packet.InputFlagStartGliding)
		f.Set(packet.InputFlagJumpDown)
		f.Set(packet.InputFlagJumping)
		f.Set(packet.InputFlagWantUp)
		f.Set(packet.InputFlagJumpCurrentRaw)
		f.Set(packet.InputFlagJumpPressedRaw)
		m.gliding = true
	case -1:
		f.Set(packet.InputFlagStopGliding)
		m.gliding = false
	}
	m.glideFlag = 0
	if m.gliding && b.terrain.Loaded(cube.PosFromVec3(m.phys.Pos)) {
		m.phys = m.cfg.Glide(b.terrain, m.phys, float64(c.Yaw), float64(c.Pitch), time.Now().Before(m.boostUntil))
		if (m.phys.OnGround && time.Now().After(m.glideGrace)) || m.phys.InWater || m.phys.InLava {
			m.glideFlag = -1 // landed: close the elytra next tick
		}
	} else if !m.gliding {
		m.phys = m.cfg.Step(b.terrain, m.phys, physics.Input{Yaw: float64(c.Yaw)})
	}
	b.eye = vec32(m.phys.Pos.Add(mgl64.Vec3{0, EyeHeight, 0}))
	pk.Position = b.eye
	pk.Delta = vec32(m.phys.Vel)
	pk.Yaw, pk.HeadYaw, pk.Pitch = c.Yaw, c.Yaw, c.Pitch
	pk.MoveVector = mgl32.Vec2{}
	if m.phys.CollidedH {
		f.Set(packet.InputFlagHorizontalCollision)
	}
	if m.phys.CollidedV {
		f.Set(packet.InputFlagVerticalCollision)
	}
	m.prev = c
}

// GlideResult reports a flight.
type GlideResult struct {
	Landed   [3]float64 `json:"landed"`
	Distance float64    `json:"distance"` // horizontal blocks flown
	Rockets  int        `json:"rockets_used"`
	Health   float32    `json:"health"`
	Note     string     `json:"note,omitempty"`
}

// Glide flies with the elytra (worn in the chest slot) toward (x, z) and lands. Without rockets the bot
// must already be falling (off a cliff or a pillar); with rockets it can take off from flat ground (it
// jumps, opens the elytra at the top of the jump and fires a rocket) and uses more rockets from the
// inventory to climb over ridges and keep speed. It flares just above the ground to land softly.
func (b *Bot) Glide(ctx context.Context, x, z float64, rockets bool, timeout time.Duration) (GlideResult, error) {
	var res GlideResult
	b.mu.Lock()
	chest := b.items.name(b.inv.armor[1].Stack.NetworkID)
	riding := b.mv.ride.vehicle != 0
	start := b.mv.phys.Pos
	b.mu.Unlock()
	if chest != "minecraft:elytra" {
		return res, fmt.Errorf("no elytra worn (equip it: do equip item=elytra)")
	}
	if riding {
		return res, fmt.Errorf("dismount first")
	}
	if rockets && b.Count("firework_rocket") == 0 {
		return res, fmt.Errorf("no firework_rocket in the inventory")
	}
	defer func() {
		// close the elytra whatever the bot believes (the server may still be gliding it) and level the
		// look, so that a server-side glide cannot run on with a climbing pitch
		b.mu.Lock()
		if b.mv.gliding || b.mv.srvGliding {
			b.mv.glideFlag = -1
		}
		b.mv.boostUntil = time.Time{}
		b.mu.Unlock()
		b.Stop()
		b.SetLook(b.Status().Yaw, 0)
	}()
	yawTo := func(p mgl64.Vec3) float32 { return float32(math.Atan2(-(x-p[0]), z-p[2]) * 180 / math.Pi) }

	// get airborne: jump if standing, then open the elytra once falling
	st := b.Status()
	if st.OnGround && !rockets {
		return res, fmt.Errorf("standing on the ground: without rockets the elytra needs a drop. Walk or jump off a cliff or pillar (keys forward=1) and call glide while falling, or pass rockets=true to take off from flat ground")
	}
	if st.OnGround {
		if p, ok := b.takeoffBlocked(start, yawTo(start)); ok {
			return res, fmt.Errorf("no room to take off toward the target: %v blocks the climb (leaves, a slope, a roof). Move to open ground, a hilltop or a pillar top first", p)
		}
		if rockets {
			if err := b.Hold(ctx, "firework_rocket"); err != nil { // in hand before the jump: no delay at the top
				return res, err
			}
			b.mu.Lock()
			b.mv.glideGrace = time.Now().Add(2 * time.Second) // the take-off starts next to the ground
			b.mu.Unlock()
		}
		b.SetControl(Control{Jump: true, Yaw: yawTo(start), Pitch: 0}, 150*time.Millisecond)
	}
	end := time.Now().Add(timeout)
	// open the elytra once falling (as a player presses jump a moment after leaving the ground), and
	// press again if the server does not take it (its gliding flag on the bot stays off)
	falling, tries := 0, 0
	var pressed time.Time
	for {
		if time.Now().After(end) {
			return res, fmt.Errorf("never got gliding")
		}
		b.mu.Lock()
		ph, srv := b.mv.phys, b.mv.srvGliding
		switch {
		case srv:
		case ph.OnGround || ph.InWater:
			falling = 0
		case ph.Vel[1] < -0.1 || (rockets && ph.Vel[1] < 0.05):
			falling++
			need := 4
			if rockets {
				need = 1 // taking off from the ground: open at the top of the jump and fire at once
			}
			if falling >= need && (pressed.IsZero() || time.Since(pressed) > 600*time.Millisecond) {
				if tries == 4 {
					b.mv.gliding, b.mv.glideFlag = false, 0
					b.mu.Unlock()
					return res, fmt.Errorf("the server did not open the elytra (pressed jump in the air %d times; is it broken? durability 1 does not glide)", tries)
				}
				b.mv.gliding, b.mv.glideFlag = false, 1
				pressed, tries = time.Now(), tries+1
			}
		}
		b.mu.Unlock()
		if srv {
			break
		}
		if st := b.Status(); st.OnGround && !pressed.IsZero() && time.Since(pressed) > time.Second {
			return res, fmt.Errorf("landed before the elytra opened (start higher: from a pillar or a cliff)")
		}
		if !sleepCtx(ctx, 50*time.Millisecond) {
			return res, ctx.Err()
		}
	}
	lastRocket := time.Time{}
	offTicks := 0
	fire := func() bool {
		if err := b.Hold(ctx, "firework_rocket"); err != nil {
			return false
		}
		if b.UseItem(ctx, 0) != nil {
			return false
		}
		b.mu.Lock()
		b.mv.boostUntil = time.Now().Add(1500 * time.Millisecond)
		b.mu.Unlock()
		res.Rockets++
		lastRocket = time.Now()
		return true
	}
	if rockets {
		if p := b.Status().Pos; p[1]-b.groundBelow(mgl64.Vec3(p)) < 8 {
			b.SetControl(Control{Yaw: yawTo(mgl64.Vec3(p)), Pitch: -50}, 300*time.Millisecond) // climb away from the ground
			time.Sleep(60 * time.Millisecond)
			rockets = fire()
		}
		b.mu.Lock()
		b.mv.glideGrace = time.Now().Add(500 * time.Millisecond)
		b.mu.Unlock()
	}
	for {
		b.mu.Lock()
		ph, gliding, flag, srv := b.mv.phys, b.mv.gliding, b.mv.glideFlag, b.mv.srvGliding
		if srv {
			offTicks = 0
		} else {
			offTicks++
		}
		// landed: the server has kept the elytra closed for a moment (one update without the gliding flag
		// is not enough: the flight goes on server-side), or the bot is down on the ground or in water
		landed := offTicks >= 6 || (!gliding && flag == 0 && (ph.OnGround || ph.InWater))
		if landed && gliding {
			b.mv.gliding = false
		}
		b.mu.Unlock()
		if landed {
			break
		}
		if time.Now().After(end) {
			res.Note = "timed out in the air"
			break
		}
		dx, dz := x-ph.Pos[0], z-ph.Pos[2]
		dist := math.Hypot(dx, dz)
		speed := ph.Vel.Len() * 20
		ground := b.groundBelow(ph.Pos)
		height := ph.Pos[1] - ground
		// the highest ground on the way over the next ~2 seconds of flight (or to the target)
		ahead := b.terrainAhead(ph.Pos, x, z, math.Min(dist, math.Max(12, speed*2)))
		clear := ph.Pos[1] - ahead
		pitch := float32(10) // a shallow glide covers the most ground
		switch {
		case clear < 4 && rockets:
			pitch = -40 // climb over the ridge ahead
			if time.Since(lastRocket) > time.Second {
				rockets = fire()
			}
		case clear < 2:
			pitch = -25 // cannot climb over it: bleed speed so the bump does not hurt
		case ph.Vel[1] < -0.3 && height < 3-ph.Vel[1]*8:
			pitch = -15 // flare above the ground (higher the faster it sinks): trade speed for a soft landing
		case ph.Vel[1] < -0.6 && height < 24:
			pitch = -5 // sinking too fast near the ground: level out (vanilla keeps the fall distance small only while it sinks slower than 0.5 blocks a tick)
		case dist < 6:
			pitch = 30 // over the target: descend to land
		case dist < height*1.5:
			pitch = 25
		case rockets && height < 25 && time.Since(lastRocket) < 1500*time.Millisecond:
			pitch = -35 // climb under rocket power
		case speed < 12:
			pitch = 25 // too slow: dive to regain speed instead of stalling
		}
		b.SetControl(Control{Yaw: yawTo(ph.Pos), Pitch: pitch}, 300*time.Millisecond)
		if rockets && dist > math.Max(40, height*2) && time.Since(lastRocket) > 2*time.Second && (speed < 20 || height < 25) {
			rockets = fire()
		}
		if !sleepCtx(ctx, 50*time.Millisecond) {
			return res, ctx.Err()
		}
	}
	time.Sleep(300 * time.Millisecond)
	st = b.Status()
	res.Landed = st.Pos
	res.Distance = round2(math.Hypot(st.Pos[0]-start[0], st.Pos[2]-start[2]))
	res.Health = st.Health
	return res, nil
}

// takeoffBlocked looks along a rocket take-off from feet p toward yaw (about 45 degrees up, 24 blocks)
// for a block in the way, with a margin of one block around the player's body.
func (b *Bot) takeoffBlocked(p mgl64.Vec3, yaw float32) (cube.Pos, bool) {
	dir := physics.Look(float64(yaw), -45)
	for d := 1.0; d <= 24; d += 0.5 {
		c := p.Add(dir.Mul(d))
		for _, off := range []mgl64.Vec3{{0, 0.9, 0}, {0, 1.9, 0}, {0.7, 0.9, 0}, {-0.7, 0.9, 0}, {0, 0.9, 0.7}, {0, 0.9, -0.7}, {0, 2.6, 0}} {
			q := cube.PosFromVec3(c.Add(off))
			if !b.terrain.Loaded(q) {
				continue
			}
			if k, _ := b.cell(q); k == cellBlocked {
				return q, true
			}
		}
	}
	return cube.Pos{}, false
}

// terrainAhead is the highest solid ground (top of the highest block) along a 3-block-wide corridor from
// p toward (x, z) over the next dist blocks, looking 24 blocks above and below p.
func (b *Bot) terrainAhead(p mgl64.Vec3, x, z, dist float64) float64 {
	dx, dz := x-p[0], z-p[2]
	l := math.Hypot(dx, dz)
	if l < 0.01 {
		return b.groundBelow(p)
	}
	dx, dz = dx/l, dz/l
	px, pz := -dz, dx // perpendicular unit vector for corridor width
	top := p[1] - 64
	for d := 1.0; d <= dist; d += 1.5 {
		for _, lateral := range []float64{0, -1.5, 1.5} {
			cx := int(math.Floor(p[0] + dx*d + px*lateral))
			cz := int(math.Floor(p[2] + dz*d + pz*lateral))
			for y := int(p[1]) + 24; y > int(p[1])-24; y-- {
				q := cube.Pos{cx, y, cz}
				if !b.terrain.Loaded(q) {
					break
				}
				if k, _ := b.cell(q); k == cellBlocked {
					top = math.Max(top, float64(y+1))
					break
				}
			}
		}
	}
	return top
}

// groundBelow is the y of the first solid block top below p (p's y - 64 when none is known).
func (b *Bot) groundBelow(p mgl64.Vec3) float64 {
	bp := cube.PosFromVec3(p)
	for y := bp[1]; y > bp[1]-64; y-- {
		q := cube.Pos{bp[0], y, bp[2]}
		if !b.terrain.Loaded(q) {
			break
		}
		if k, _ := b.cell(q); k == cellBlocked {
			return float64(y + 1)
		}
	}
	return p[1] - 64
}
