package bot

import (
	"math"
	"strings"
	"sync"
	"time"

	"github.com/go-gl/mathgl/mgl32"
	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// PlayerType is the entity type the bot gives to other players (AddPlayer carries no type string).
const PlayerType = "minecraft:player"

// EyeHeight is the distance from a player's feet to its eyes. Bedrock sends player positions
// (AddPlayer, MovePlayer, our own StartGame position) at eye height.
const EyeHeight = 1.62

// Actor is another entity the server announced to this bot: a player or a mob.
type Actor struct {
	RuntimeID uint64
	UniqueID  int64
	Type      string // PlayerType for players
	Name      string
	Pos       mgl32.Vec3 // feet position
	// Vel is in blocks per tick: the server's SetActorMotion when one arrived after the last move,
	// otherwise estimated from the last two positions.
	Vel                 mgl32.Vec3
	Yaw, Pitch, HeadYaw float32 // degrees
	OnGround            bool
	Held                string    // identifier of the item in the main hand, "" for empty
	Armour              [4]string // helmet, chestplate, leggings, boots
	Effects             []int32   // active packet.Effect* ids
	HurtCount           int       // how often the server showed it taking damage
	Dead                bool
	LastHurt            time.Time
	LastSwing           time.Time
	LastMove            time.Time
	// from attributes and entity metadata
	Health, MaxHealth float32 // 0 = unknown
	Flags             int64   // protocol.EntityDataFlag* bits
	Owner, Target     int64   // unique IDs (0 = none)
	Variant           int32
	hasFlags          bool
}

// Flag reports a protocol.EntityDataFlag* bit of the actor's metadata.
func (a Actor) Flag(i uint8) bool { return a.hasFlags && a.Flags&(1<<int64(i)) != 0 }

func (a *Actor) applyMetadata(m protocol.EntityMetadata) {
	if v, ok := m[protocol.EntityDataKeyFlags].(int64); ok {
		a.Flags, a.hasFlags = v, true
	}
	if v, ok := m[protocol.EntityDataKeyOwner].(int64); ok {
		a.Owner = v
	}
	if v, ok := m[protocol.EntityDataKeyTarget].(int64); ok {
		a.Target = v
	}
	if v, ok := m[protocol.EntityDataKeyVariant].(int32); ok {
		a.Variant = v
	}
}

func (a *Actor) applyAttributes(list []protocol.Attribute) {
	for _, at := range list {
		if at.Name == "minecraft:health" {
			a.Health, a.MaxHealth = at.Value, at.Max
		}
	}
}

// IsPlayer reports whether the actor is another player.
func (a Actor) IsPlayer() bool { return a.Type == PlayerType }

// Eye is the position of the actor's eyes (feet + EyeHeight for players, the feet otherwise).
func (a Actor) Eye() mgl32.Vec3 {
	if a.IsPlayer() {
		return a.Pos.Add(mgl32.Vec3{0, EyeHeight, 0})
	}
	return a.Pos
}

// Look is the unit vector the actor looks along (Minecraft yaw/pitch: yaw 0 = +Z, pitch +90 = down).
func (a Actor) Look() mgl32.Vec3 {
	return lookVec(a.Yaw, a.Pitch)
}

func lookVec(yaw, pitch float32) mgl32.Vec3 {
	y, p := float64(mgl32.DegToRad(yaw)), float64(mgl32.DegToRad(pitch))
	return mgl32.Vec3{float32(-math.Sin(y) * math.Cos(p)), float32(-math.Sin(p)), float32(math.Cos(y) * math.Cos(p))}
}

// entities tracks the actors other than the bot itself. It only reads packets, so it can be fed
// recorded or fake packets in tests.
type entities struct {
	self      uint64
	itemNames map[int32]string

	mu       sync.Mutex
	byID     map[uint64]*Actor
	byUnique map[int64]uint64
}

func newEntities(self uint64, itemNames map[int32]string) *entities {
	return &entities{self: self, itemNames: itemNames, byID: map[uint64]*Actor{}, byUnique: map[int64]uint64{}}
}

// handle applies one packet. It returns the events worth logging (hurt, death of anyone, the bot
// included) and whether the packet is fully handled; packets about the bot itself, and RemoveActor
// (which also concerns ground items), are left to the caller as well.
func (t *entities) handle(pk packet.Packet, now time.Time) (events []Event, consumed bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	switch p := pk.(type) {
	case *packet.AddPlayer:
		a := &Actor{RuntimeID: p.EntityRuntimeID, UniqueID: p.AbilityData.EntityUniqueID, Type: PlayerType, Name: p.Username,
			Pos: p.Position.Sub(mgl32.Vec3{0, EyeHeight, 0}), Vel: p.Velocity, Yaw: p.Yaw, Pitch: p.Pitch, HeadYaw: p.HeadYaw,
			Held: t.itemName(p.HeldItem), LastMove: now}
		t.add(a)
		return nil, true
	case *packet.AddActor:
		name, _ := p.EntityMetadata[protocol.EntityDataKeyName].(string)
		a := &Actor{RuntimeID: p.EntityRuntimeID, UniqueID: p.EntityUniqueID, Type: p.EntityType, Name: name,
			Pos: p.Position, Vel: p.Velocity, Yaw: p.Yaw, Pitch: p.Pitch, HeadYaw: p.HeadYaw, LastMove: now}
		a.applyMetadata(p.EntityMetadata)
		for _, at := range p.Attributes {
			if at.Name == "minecraft:health" {
				a.Health, a.MaxHealth = at.Value, at.Max
			}
		}
		t.add(a)
		return nil, true
	case *packet.RemoveActor:
		if id, ok := t.byUnique[p.EntityUniqueID]; ok {
			delete(t.byID, id)
			delete(t.byUnique, p.EntityUniqueID)
		}
		return nil, false
	case *packet.MovePlayer:
		a := t.byID[p.EntityRuntimeID]
		if a == nil {
			return nil, p.EntityRuntimeID != t.self
		}
		pos := p.Position.Sub(mgl32.Vec3{0, EyeHeight, 0})
		teleport := p.Mode == packet.MoveModeTeleport || p.Mode == packet.MoveModeReset
		t.moved(a, pos, now, teleport)
		a.Yaw, a.Pitch, a.HeadYaw, a.OnGround = p.Yaw, p.Pitch, p.HeadYaw, p.OnGround
		if teleport {
			a.Dead = false
		}
		return nil, true
	case *packet.SetActorData:
		a := t.byID[p.EntityRuntimeID]
		if a == nil {
			return nil, false
		}
		if name, ok := p.EntityMetadata[protocol.EntityDataKeyName].(string); ok && name != "" {
			a.Name = name
		}
		a.applyMetadata(p.EntityMetadata)
		return nil, true
	case *packet.UpdateAttributes:
		a := t.byID[p.EntityRuntimeID]
		if a == nil {
			return nil, false
		}
		a.applyAttributes(p.Attributes)
		return nil, true
	case *packet.MoveActorAbsolute:
		a := t.byID[p.EntityRuntimeID]
		if a == nil {
			return nil, p.EntityRuntimeID != t.self
		}
		pos := p.Position
		if a.IsPlayer() {
			pos = pos.Sub(mgl32.Vec3{0, EyeHeight, 0})
		}
		t.moved(a, pos, now, p.Flags&packet.MoveFlagTeleport != 0)
		a.Pitch, a.HeadYaw, a.Yaw = p.Rotation[0], p.Rotation[1], p.Rotation[2]
		a.OnGround = p.Flags&packet.MoveFlagOnGround != 0
		return nil, true
	case *packet.MoveActorDelta:
		a := t.byID[p.EntityRuntimeID]
		if a == nil {
			return nil, p.EntityRuntimeID != t.self
		}
		off := float32(0)
		if a.IsPlayer() {
			off = EyeHeight
		}
		pos := a.Pos
		if v, ok := p.PositionX.Value(); ok {
			pos[0] = v
		}
		if v, ok := p.PositionY.Value(); ok {
			pos[1] = v - off
		}
		if v, ok := p.PositionZ.Value(); ok {
			pos[2] = v
		}
		t.moved(a, pos, now, false)
		if v, ok := p.RotationX.Value(); ok {
			a.Pitch = v
		}
		if v, ok := p.RotationY.Value(); ok {
			a.Yaw = v
		}
		if v, ok := p.RotationYHead.Value(); ok {
			a.HeadYaw = v
		}
		a.OnGround = p.OnGround
		return nil, true
	case *packet.SetActorMotion:
		if a := t.byID[p.EntityRuntimeID]; a != nil {
			a.Vel = p.Velocity
			return nil, true
		}
		return nil, false
	case *packet.MobEquipment:
		if a := t.byID[p.EntityRuntimeID]; a != nil {
			if p.WindowID != protocol.WindowIDOffHand {
				a.Held = t.itemName(p.NewItem)
			}
			return nil, true
		}
		return nil, p.EntityRuntimeID != t.self
	case *packet.MobArmourEquipment:
		if a := t.byID[p.EntityRuntimeID]; a != nil {
			a.Armour = [4]string{t.itemName(p.Helmet), t.itemName(p.Chestplate), t.itemName(p.Leggings), t.itemName(p.Boots)}
		}
		return nil, p.EntityRuntimeID != t.self
	case *packet.MobEffect:
		a := t.byID[p.EntityRuntimeID]
		if a == nil {
			return nil, false
		}
		a.Effects = removeEffect(a.Effects, p.EffectType)
		if p.Operation != packet.MobEffectRemove {
			a.Effects = append(a.Effects, p.EffectType)
		}
		return nil, true
	case *packet.Animate:
		if a := t.byID[p.EntityRuntimeID]; a != nil && p.ActionType == packet.AnimateActionSwingArm {
			a.LastSwing = now
		}
		return nil, p.EntityRuntimeID != t.self
	case *packet.ActorEvent:
		name := ""
		if a := t.byID[p.EntityRuntimeID]; a != nil {
			name = a.Name
			if name == "" {
				name = strings.TrimPrefix(a.Type, "minecraft:")
			}
			switch p.EventType {
			case packet.ActorEventHurt:
				a.HurtCount++
				a.LastHurt = now
			case packet.ActorEventDeath:
				a.Dead = true // cleared again when the server re-adds or teleports it (respawn)
			}
		} else if p.EntityRuntimeID != t.self {
			return nil, true
		} else {
			name = "self"
		}
		switch p.EventType {
		case packet.ActorEventHurt:
			events = append(events, Event{Kind: KindHurt, Text: name, N: int64(p.EntityRuntimeID)})
		case packet.ActorEventDeath:
			events = append(events, Event{Kind: KindDeath, Text: name, N: int64(p.EntityRuntimeID)})
		}
		return events, p.EntityRuntimeID != t.self
	}
	return nil, false
}

func (t *entities) add(a *Actor) {
	if old, ok := t.byID[a.RuntimeID]; ok {
		delete(t.byUnique, old.UniqueID)
	}
	t.byID[a.RuntimeID] = a
	t.byUnique[a.UniqueID] = a.RuntimeID
}

// moved sets a new position and estimates the velocity from the step since the last one.
func (t *entities) moved(a *Actor, pos mgl32.Vec3, now time.Time, teleport bool) {
	if teleport || a.LastMove.IsZero() {
		a.Vel = mgl32.Vec3{}
	} else {
		ticks := float32(now.Sub(a.LastMove)) / float32(50*time.Millisecond)
		if ticks < 1 {
			ticks = 1 // two updates inside one tick: they belong to the same tick
		}
		a.Vel = pos.Sub(a.Pos).Mul(1 / ticks)
	}
	a.Pos = pos
	a.LastMove = now
}

func (t *entities) itemName(it protocol.ItemInstance) string {
	if it.Stack.NetworkID == 0 || it.Stack.Count == 0 {
		return ""
	}
	return t.itemNames[it.Stack.NetworkID]
}

func removeEffect(list []int32, effect int32) []int32 {
	out := list[:0]
	for _, e := range list {
		if e != effect {
			out = append(out, e)
		}
	}
	return out
}

func (t *entities) get(id uint64) (Actor, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	a, ok := t.byID[id]
	if !ok {
		return Actor{}, false
	}
	return a.copy(), true
}

func (a *Actor) copy() Actor {
	c := *a
	c.Effects = append([]int32(nil), a.Effects...)
	return c
}

func (t *entities) list(keep func(*Actor) bool) []Actor {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []Actor
	for _, a := range t.byID {
		if keep(a) {
			out = append(out, a.copy())
		}
	}
	return out
}

// ---- Bot API -------------------------------------------------------------------------------------

// Actor returns the entity with the given runtime ID, if the server announced it and has not removed it.
func (b *Bot) Actor(id uint64) (Actor, bool) { return b.ents.get(id) }

// Actors lists every entity the bot currently knows about (players and mobs, never itself).
func (b *Bot) Actors() []Actor { return b.ents.list(func(*Actor) bool { return true }) }

// Players lists the other players the bot can see.
func (b *Bot) Players() []Actor { return b.ents.list((*Actor).isPlayerPtr) }

func (a *Actor) isPlayerPtr() bool { return a.IsPlayer() }

// NearestPlayer is the closest other player that is alive, if any.
func (b *Bot) NearestPlayer() (Actor, bool) {
	me := b.Feet()
	var best Actor
	found := false
	for _, a := range b.Players() {
		if a.Dead {
			continue
		}
		if !found || a.Pos.Sub(me).Len() < best.Pos.Sub(me).Len() {
			best, found = a, true
		}
	}
	return best, found
}

// FindActor returns the runtime ID of an announced entity of the given type whose name contains nameHas.
func (b *Bot) FindActor(entityType, nameHas string) (uint64, Actor, bool) {
	for _, a := range b.ents.list(func(a *Actor) bool { return a.Type == entityType && strings.Contains(a.Name, nameHas) }) {
		return a.RuntimeID, a, true
	}
	return 0, Actor{}, false
}

func (t *entities) byUniqueID(uid int64) (Actor, bool) {
	t.mu.Lock()
	id, ok := t.byUnique[uid]
	t.mu.Unlock()
	if !ok {
		return Actor{}, false
	}
	return t.get(id)
}
