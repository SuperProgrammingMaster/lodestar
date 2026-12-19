package bot

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/go-gl/mathgl/mgl32"
	"github.com/go-gl/mathgl/mgl64"
	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// Vehicles (boats, horses and the like, minecarts, pigs, striders, camels).
//
// BDS 1.26 simulates vehicles itself: a rider sends its inputs in PlayerAuthInput (move vector, look,
// paddle flags) with ClientPredictedVehicle set, and the server answers with CorrectPlayerMovePrediction
// of type "vehicle" carrying the vehicle's position whenever the client's guess differs. The bot keeps
// no vehicle physics of its own: it dead-reckons the vehicle from the last correction and lets the server
// pull it back, so the server's simulation drives the vehicle from the bot's keys.

type rideState struct {
	vehicle   int64  // unique ID; 0 = not riding
	runtime   uint64 // runtime ID, when the entity is known
	kind      string // entity type without namespace
	driver    bool   // the bot steers (rider link type 1), not a passenger (type 2)
	pos       mgl64.Vec3
	vel       mgl64.Vec3
	yaw       float32
	since     time.Time
	lastFix   time.Time
	fixes     int
	leaveSent time.Time
}

// RideInfo describes the vehicle the bot sits in, for the API.
type RideInfo struct {
	Vehicle string     `json:"vehicle"`
	ID      uint64     `json:"id"`
	Driver  bool       `json:"driver"` // false = passenger (cannot steer)
	Pos     [3]float64 `json:"pos"`
	Speed   float64    `json:"speed"` // blocks per second, horizontal
	For     string     `json:"for"`
}

// onActorLink handles SetActorLink for links where the bot is the rider.
func (b *Bot) onActorLink(l protocol.EntityLink) {
	if l.RiderEntityUniqueID != b.uniqueID {
		return
	}
	b.mu.Lock()
	r := &b.mv.ride
	if l.Type == protocol.EntityLinkRemove {
		was := r.kind
		riding := r.vehicle != 0
		// stand up on top of the vehicle's last spot
		if riding {
			b.mv.phys.Pos = r.pos.Add(mgl64.Vec3{0, 0.6, 0})
			b.mv.phys.Vel = mgl64.Vec3{}
			b.eye = vec32(b.mv.phys.Pos.Add(mgl64.Vec3{0, EyeHeight, 0}))
		}
		*r = rideState{}
		b.mu.Unlock()
		if riding {
			b.record(Event{Kind: KindRide, Text: "dismounted " + was})
		}
		return
	}
	a, ok := b.ents.byUniqueID(l.RiddenEntityUniqueID)
	*r = rideState{vehicle: l.RiddenEntityUniqueID, driver: l.Type == protocol.EntityLinkRider, since: time.Now(), pos: b.mv.phys.Pos}
	if ok {
		r.runtime, r.kind, r.pos, r.yaw = a.RuntimeID, ShortName(a.Type), vec64(a.Pos), a.Yaw
	}
	role := "driving"
	if !r.driver {
		role = "passenger in"
	}
	kind := r.kind
	b.mv.stopAll()
	b.mu.Unlock()
	b.record(Event{Kind: KindRide, Text: role + " " + kind})
}

// vehicleCorrected adopts a vehicle correction. Call with b.mu held.
func (m *mover) vehicleCorrected(p *packet.CorrectPlayerMovePrediction) {
	m.ride.pos = vec64(p.Position)
	m.ride.vel = vec64(p.Delta)
	m.ride.yaw = p.Rotation[1]
	m.ride.lastFix = time.Now()
	m.ride.fixes++
}

// rideTick fills a PlayerAuthInput while riding. Call with b.mu held.
func (b *Bot) rideTick(pk *packet.PlayerAuthInput, c Control) {
	m := &b.mv
	r := &m.ride
	// keep the vehicle's position current: the entity's own moves when the server sends them, otherwise
	// dead reckoning from the last correction
	// (while the bot drives, BDS sends the vehicle's moves only as these corrections)
	if a, ok := b.ents.get(r.runtime); ok && r.runtime != 0 && r.fixes == 0 {
		r.pos, r.vel, r.yaw = vec64(a.Pos), vec64(a.Vel), a.Yaw
	} else {
		r.pos = r.pos.Add(r.vel)
	}
	seat := mgl64.Vec3{0, seatHeight(r.kind), 0}
	m.phys.Pos = r.pos.Add(seat)
	m.phys.Vel = r.vel
	m.phys.OnGround = false
	b.eye = vec32(m.phys.Pos.Add(mgl64.Vec3{0, EyeHeight, 0}))

	fwd, str := clamp1(c.Forward), clamp1(c.Strafe)
	pk.Position = b.eye
	pk.Delta = vec32(r.vel)
	pk.Yaw, pk.HeadYaw, pk.Pitch = c.Yaw, c.Yaw, c.Pitch
	pk.MoveVector = mgl32.Vec2{float32(str), float32(fwd)}
	pk.RawMoveVector = pk.MoveVector
	pk.AnalogueMoveVector = pk.MoveVector
	f := &pk.InputData
	set := func(flag int, on bool) {
		if on {
			f.Set(flag)
		}
	}
	set(packet.InputFlagUp, fwd > 0)
	set(packet.InputFlagDown, fwd < 0)
	set(packet.InputFlagLeft, str > 0)
	set(packet.InputFlagRight, str < 0)
	set(packet.InputFlagJumping, c.Jump)
	set(packet.InputFlagJumpDown, c.Jump)
	set(packet.InputFlagWantUp, c.Jump)
	set(packet.InputFlagJumpCurrentRaw, c.Jump)
	set(packet.InputFlagJumpPressedRaw, c.Jump && !m.prev.Jump)
	set(packet.InputFlagJumpReleasedRaw, !c.Jump && m.prev.Jump)
	set(packet.InputFlagSneakDown, c.Sneak)
	set(packet.InputFlagSneakCurrentRaw, c.Sneak)
	set(packet.InputFlagSneakPressedRaw, c.Sneak && !m.prev.Sneak)
	if r.driver && r.vehicle != 0 {
		f.Set(packet.InputFlagClientPredictedVehicle)
		pk.ClientPredictedVehicle = protocol.Option(r.vehicle)
		pk.VehicleRotation = protocol.Option(mgl32.Vec2{0, r.yaw})
		if isBoat(r.kind) {
			// classic boat controls: forward = both paddles, left/right = the other side's paddle only
			left := fwd > 0 || str < 0  // the left paddle turns the boat right
			right := fwd > 0 || str > 0 // the right paddle turns it left
			set(packet.InputFlagPaddlingLeft, left)
			set(packet.InputFlagPaddlingRight, right)
		}
	}
	m.prev = c
}

func isBoat(kind string) bool {
	return strings.HasSuffix(kind, "boat") || strings.HasSuffix(kind, "raft")
}

// seatHeight is roughly where a rider's feet are above the vehicle's position.
func seatHeight(kind string) float64 {
	switch {
	case isBoat(kind):
		return -0.1
	case strings.Contains(kind, "minecart"):
		return 0.35
	case kind == "camel":
		return 1.6
	case kind == "pig", kind == "strider":
		return 0.6
	}
	return 0.85 // horses, donkeys, mules, llamas
}

// Riding says whether the bot sits in a vehicle.
func (b *Bot) Riding() (RideInfo, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	r := b.mv.ride
	if r.vehicle == 0 {
		return RideInfo{}, false
	}
	return RideInfo{Vehicle: r.kind, ID: r.runtime, Driver: r.driver, Pos: [3]float64(r.pos),
		Speed: math.Hypot(r.vel[0], r.vel[2]) * 20, For: time.Since(r.since).Round(time.Second).String()}, true
}

// Mount gets into / onto a vehicle or rideable mob (boat, minecart, saddled horse, ...).
func (b *Bot) Mount(ctx context.Context, target uint64) (RideInfo, error) {
	if info, ok := b.Riding(); ok {
		return info, fmt.Errorf("already riding a %s (dismount first)", info.Vehicle)
	}
	a, ok := b.Actor(target)
	if !ok {
		return RideInfo{}, fmt.Errorf("no entity %d in view", target)
	}
	mark := b.Mark()
	if err := b.InteractEntity(ctx, target); err != nil {
		return RideInfo{}, err
	}
	if _, ok := b.Wait(ctx, mark, 2*time.Second, func(e Event) bool { return e.Kind == KindRide }); !ok {
		return RideInfo{}, fmt.Errorf("the %s did not take the bot (a horse must be tamed and saddled, a pig needs a saddle, a boat or minecart must have room)", entityLabel(a))
	}
	info, _ := b.Riding()
	return info, nil
}

// Dismount gets out of the vehicle.
func (b *Bot) Dismount(ctx context.Context) error {
	info, ok := b.Riding()
	if !ok {
		return fmt.Errorf("not riding anything")
	}
	mark := b.Mark()
	b.mu.Lock()
	b.mv.ride.leaveSent = time.Now()
	pos := b.eye
	b.mu.Unlock()
	_ = b.send(&packet.Interact{ActionType: packet.InteractActionLeaveVehicle, TargetEntityRuntimeID: info.ID, Position: protocol.Option(pos)})
	if _, ok := b.Wait(ctx, mark, 2*time.Second, func(e Event) bool { return e.Kind == KindRide }); ok {
		return nil
	}
	// a player gets off by sneaking
	b.SetControl(Control{Sneak: true, Yaw: b.Status().Yaw}, 600*time.Millisecond)
	if _, ok := b.Wait(ctx, mark, 2*time.Second, func(e Event) bool { return e.Kind == KindRide }); ok {
		return nil
	}
	return fmt.Errorf("the server kept the bot in the %s", info.Vehicle)
}

// Drive steers the vehicle toward (x, z) until within rng blocks, the timeout, or the context ends.
// Boats turn with their paddles, so the bot points the boat by holding left/right until it faces the
// target; mounts (horses, ...) follow the look direction; a minecart only gets a push forward and then
// follows its rails (powered rails keep it going), so it stops where the rails end.
func (b *Bot) Drive(ctx context.Context, x, z, rng float64, timeout time.Duration) (RideInfo, error) {
	info, ok := b.Riding()
	if !ok {
		return info, fmt.Errorf("not riding anything (mount first)")
	}
	if !info.Driver {
		return info, fmt.Errorf("the bot is a passenger in the %s and cannot steer", info.Vehicle)
	}
	if rng <= 0 {
		rng = 2
	}
	defer b.Stop()
	end := time.Now().Add(timeout)
	lastProgress, best := time.Now(), math.Inf(1)
	for {
		info, ok = b.Riding()
		if !ok {
			return info, fmt.Errorf("the bot left the vehicle")
		}
		dx, dz := x-info.Pos[0], z-info.Pos[2]
		dist := math.Hypot(dx, dz)
		if dist <= rng {
			return info, nil
		}
		if dist < best-0.5 {
			best, lastProgress = dist, time.Now()
		}
		if time.Since(lastProgress) > 6*time.Second {
			return info, fmt.Errorf("the %s stopped making progress %.1f blocks from the target (blocked? out of water? off the rails?)", info.Vehicle, dist)
		}
		if time.Now().After(end) {
			return info, fmt.Errorf("timed out %.1f blocks from the target", dist)
		}
		want := float32(math.Atan2(-dx, dz) * 180 / math.Pi) // yaw toward the target
		// Basic obstacle avoidance: check 2 blocks ahead at vehicle level and steer around solid blocks.
		rad := float64(want) * math.Pi / 180
		aheadX, aheadZ := info.Pos[0]-math.Sin(rad)*2.0, info.Pos[2]+math.Cos(rad)*2.0
		aheadPos := cube.Pos{int(math.Floor(aheadX)), int(math.Floor(info.Pos[1] + 0.5)), int(math.Floor(aheadZ))}
		blockedAhead := false
		if k, _ := b.cell(aheadPos); k == cellBlocked {
			blockedAhead = true
		}
		c := Control{Yaw: want, Forward: 1}
		b.mu.Lock()
		vyaw := b.mv.ride.yaw
		b.mu.Unlock()
		if isBoat(info.Vehicle) {
			if blockedAhead {
				// Pick the clearer side (left or right 45 degrees)
				leftRad := float64(want-45) * math.Pi / 180
				leftPos := cube.Pos{int(math.Floor(info.Pos[0] - math.Sin(leftRad)*2.5)), aheadPos[1], int(math.Floor(info.Pos[2] + math.Cos(leftRad)*2.5))}
				if k, _ := b.cell(leftPos); k != cellBlocked {
					want -= 45
				} else {
					want += 45
				}
				c.Yaw = want
			}
			// a boat's yaw is 90 degrees off its heading: yaw 0 moves toward +X
			diff := angleDiff(want, vyaw-90)
			switch {
			case diff > 20:
				c.Forward, c.Strafe = 0, -1 // turn right
			case diff < -20:
				c.Forward, c.Strafe = 0, 1 // turn left
			case diff > 5:
				c.Strafe = -1
			case diff < -5:
				c.Strafe = 1
			}
		} else if blockedAhead && (info.Vehicle == "horse" || info.Vehicle == "donkey" || info.Vehicle == "mule" || info.Vehicle == "camel") {
			// If a 1-2 block step is ahead and space above is clear, jump over it; otherwise steer around.
			if k, _ := b.cell(up(aheadPos, 2)); k != cellBlocked {
				c.Jump = true
			} else {
				c.Yaw = want + 45
			}
		}
		b.SetControl(c, 300*time.Millisecond)
		if !sleepCtx(ctx, 100*time.Millisecond) {
			return info, ctx.Err()
		}
	}
}

// angleDiff is a-b in degrees, in (-180, 180].
func angleDiff(a, b float32) float32 {
	d := math.Mod(float64(a-b), 360)
	if d > 180 {
		d -= 360
	} else if d <= -180 {
		d += 360
	}
	return float32(d)
}
