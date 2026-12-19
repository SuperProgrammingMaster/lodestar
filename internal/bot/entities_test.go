package bot

import (
	"testing"
	"time"

	"github.com/go-gl/mathgl/mgl32"
	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

const (
	selfID  = 1
	enemyID = 7
	enemyUQ = -42
	swordID = 5
)

func newTestEntities() *entities {
	return newEntities(selfID, map[int32]string{swordID: "minecraft:diamond_sword"})
}

func addEnemy(t *testing.T, e *entities, at time.Time) {
	t.Helper()
	_, consumed := e.handle(&packet.AddPlayer{
		Username:        "Enemy",
		EntityRuntimeID: enemyID,
		Position:        mgl32.Vec3{10, -61 + EyeHeight, 0},
		Yaw:             90,
		AbilityData:     protocol.AbilityData{EntityUniqueID: enemyUQ},
	}, at)
	if !consumed {
		t.Fatal("AddPlayer of another player was not consumed")
	}
}

func near(a, b mgl32.Vec3) bool { return a.Sub(b).Len() < 1e-4 }

func TestAddPlayerStoresFeetPosition(t *testing.T) {
	e := newTestEntities()
	addEnemy(t, e, time.Now())
	a, ok := e.get(enemyID)
	if !ok {
		t.Fatal("enemy not tracked")
	}
	if !a.IsPlayer() || a.Name != "Enemy" || a.UniqueID != enemyUQ {
		t.Fatalf("wrong identity: %+v", a)
	}
	if !near(a.Pos, mgl32.Vec3{10, -61, 0}) {
		t.Fatalf("feet = %v, want eye height removed", a.Pos)
	}
	if !near(a.Eye(), mgl32.Vec3{10, -61 + EyeHeight, 0}) {
		t.Fatalf("eye = %v", a.Eye())
	}
}

func TestMovePlayerEstimatesVelocityPerTick(t *testing.T) {
	e := newTestEntities()
	t0 := time.Now()
	addEnemy(t, e, t0)
	// two ticks later the enemy is 0.5 blocks further along -X
	e.handle(&packet.MovePlayer{EntityRuntimeID: enemyID, Position: mgl32.Vec3{9.5, -61 + EyeHeight, 0}, Yaw: 90, Pitch: 10, OnGround: true}, t0.Add(100*time.Millisecond))
	a, _ := e.get(enemyID)
	if !near(a.Pos, mgl32.Vec3{9.5, -61, 0}) {
		t.Fatalf("pos = %v", a.Pos)
	}
	if !near(a.Vel, mgl32.Vec3{-0.25, 0, 0}) {
		t.Fatalf("vel = %v, want -0.25 blocks/tick on X", a.Vel)
	}
	if a.Pitch != 10 || !a.OnGround {
		t.Fatalf("rotation/ground not applied: %+v", a)
	}
	// a teleport resets the estimate instead of producing a huge velocity
	e.handle(&packet.MovePlayer{EntityRuntimeID: enemyID, Position: mgl32.Vec3{100, 0, 100}, Mode: packet.MoveModeTeleport}, t0.Add(150*time.Millisecond))
	if a, _ = e.get(enemyID); a.Vel.Len() != 0 {
		t.Fatalf("vel after teleport = %v", a.Vel)
	}
}

func TestMoveActorDeltaKeepsMissingAxes(t *testing.T) {
	e := newTestEntities()
	t0 := time.Now()
	addEnemy(t, e, t0)
	e.handle(&packet.MoveActorDelta{EntityRuntimeID: enemyID, PositionZ: protocol.Option(float32(2)), RotationY: protocol.Option(float32(45))}, t0.Add(50*time.Millisecond))
	a, _ := e.get(enemyID)
	if !near(a.Pos, mgl32.Vec3{10, -61, 2}) || a.Yaw != 45 {
		t.Fatalf("after delta: pos %v yaw %v", a.Pos, a.Yaw)
	}
}

func TestKnockbackMotionOverridesEstimate(t *testing.T) {
	e := newTestEntities()
	addEnemy(t, e, time.Now())
	if _, consumed := e.handle(&packet.SetActorMotion{EntityRuntimeID: enemyID, Velocity: mgl32.Vec3{0.4, 0.36, 0}}, time.Now()); !consumed {
		t.Fatal("motion of a tracked actor not consumed")
	}
	if a, _ := e.get(enemyID); !near(a.Vel, mgl32.Vec3{0.4, 0.36, 0}) {
		t.Fatalf("vel = %v", a.Vel)
	}
	// motion of the bot itself is left to the caller
	if _, consumed := e.handle(&packet.SetActorMotion{EntityRuntimeID: selfID}, time.Now()); consumed {
		t.Fatal("own motion was consumed")
	}
}

func TestEquipmentEffectsHurtDeathRemove(t *testing.T) {
	e := newTestEntities()
	now := time.Now()
	addEnemy(t, e, now)
	e.handle(&packet.MobEquipment{EntityRuntimeID: enemyID, NewItem: protocol.ItemInstance{Stack: protocol.ItemStack{ItemType: protocol.ItemType{NetworkID: swordID}, Count: 1}}}, now)
	e.handle(&packet.MobEffect{EntityRuntimeID: enemyID, Operation: packet.MobEffectAdd, EffectType: packet.EffectSpeed}, now)
	e.handle(&packet.Animate{EntityRuntimeID: enemyID, ActionType: packet.AnimateActionSwingArm}, now)
	events, _ := e.handle(&packet.ActorEvent{EntityRuntimeID: enemyID, EventType: packet.ActorEventHurt}, now)
	if len(events) != 1 || events[0].Kind != KindHurt || events[0].N != enemyID || events[0].Text != "Enemy" {
		t.Fatalf("hurt events = %v", events)
	}
	a, _ := e.get(enemyID)
	if a.Held != "minecraft:diamond_sword" || len(a.Effects) != 1 || a.Effects[0] != packet.EffectSpeed || a.HurtCount != 1 || a.LastSwing.IsZero() {
		t.Fatalf("state = %+v", a)
	}
	e.handle(&packet.MobEffect{EntityRuntimeID: enemyID, Operation: packet.MobEffectRemove, EffectType: packet.EffectSpeed}, now)
	if a, _ = e.get(enemyID); len(a.Effects) != 0 {
		t.Fatalf("effects after remove = %v", a.Effects)
	}

	// the bot's own hurt is reported too, but left to the caller
	events, consumed := e.handle(&packet.ActorEvent{EntityRuntimeID: selfID, EventType: packet.ActorEventHurt}, now)
	if consumed || len(events) != 1 || events[0].N != selfID {
		t.Fatalf("own hurt: consumed=%v events=%v", consumed, events)
	}

	e.handle(&packet.ActorEvent{EntityRuntimeID: enemyID, EventType: packet.ActorEventDeath}, now)
	if a, _ = e.get(enemyID); !a.Dead {
		t.Fatal("not dead after death event")
	}
	e.handle(&packet.MovePlayer{EntityRuntimeID: enemyID, Mode: packet.MoveModeTeleport}, now)
	if a, _ = e.get(enemyID); a.Dead {
		t.Fatal("still dead after respawn teleport")
	}

	e.handle(&packet.RemoveActor{EntityUniqueID: enemyUQ}, now)
	if _, ok := e.get(enemyID); ok {
		t.Fatal("enemy still tracked after RemoveActor")
	}
}

func TestLookVector(t *testing.T) {
	cases := []struct {
		yaw, pitch float32
		want       mgl32.Vec3
	}{
		{0, 0, mgl32.Vec3{0, 0, 1}},
		{90, 0, mgl32.Vec3{-1, 0, 0}},
		{-90, 0, mgl32.Vec3{1, 0, 0}},
		{0, 90, mgl32.Vec3{0, -1, 0}},
	}
	for _, c := range cases {
		if got := lookVec(c.yaw, c.pitch); !near(got, c.want) {
			t.Errorf("lookVec(%v, %v) = %v, want %v", c.yaw, c.pitch, got, c.want)
		}
	}
}
