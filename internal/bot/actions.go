package bot

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/df-mc/dragonfly/server/block"
	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/item"
	"github.com/df-mc/dragonfly/server/world"
	"github.com/go-gl/mathgl/mgl32"
	"github.com/go-gl/mathgl/mgl64"
	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// Look returns the yaw and pitch (degrees) that point the eyes at the point to.
func Look(eye, to mgl32.Vec3) (yaw, pitch float32) {
	d := to.Sub(eye)
	yaw = float32(mgl64.RadToDeg(math.Atan2(-float64(d.X()), float64(d.Z()))))
	pitch = float32(mgl64.RadToDeg(-math.Atan2(float64(d.Y()), math.Hypot(float64(d.X()), float64(d.Z())))))
	return yaw, pitch
}

// heldStack converts the held item to a dragonfly stack (with its enchantments) for break times.
func (b *Bot) heldStack() item.Stack {
	_, it := b.heldItem()
	return b.stackOf(it)
}

// stackOf converts an inventory item to a dragonfly stack (with its enchantments).
func (b *Bot) stackOf(it protocol.ItemInstance) item.Stack {
	if it.Stack.Count == 0 {
		return item.Stack{}
	}
	wi, ok := world.ItemByName(b.items.name(it.Stack.NetworkID), int16(it.Stack.MetadataValue))
	if !ok {
		return item.Stack{}
	}
	s := item.NewStack(wi, 1)
	if list, ok := it.Stack.NBTData["ench"].([]any); ok {
		for _, e := range list {
			m, ok := e.(map[string]any)
			if !ok {
				continue
			}
			if t, ok := item.EnchantmentByID(toInt(m["id"])); ok {
				s = s.WithEnchantments(item.NewEnchantment(t, toInt(m["lvl"])))
			}
		}
	}
	return s
}

// breakTime is how long breaking blk takes with the held item right now (ms, -1 = cannot be broken)
// and whether it drops something with that item.
func (b *Bot) breakTime(blk world.Block) (int64, bool) {
	br, ok := blk.(block.Breakable)
	if !ok {
		return -1, false
	}
	info := br.BreakInfo()
	if info.Hardness < 0 {
		return -1, false
	}
	st := b.heldStack()
	b.mu.Lock()
	ctx := block.BreakContext{Airborne: !b.mv.phys.OnGround && !b.mv.phys.InWater}
	if e, ok := b.effects[packet.EffectHaste]; ok {
		ctx.HasteLevel = int(e.Amplifier) + 1
	}
	if e, ok := b.effects[packet.EffectConduitPower]; ok {
		ctx.ConduitPowerLevel = int(e.Amplifier) + 1
	}
	if e, ok := b.effects[packet.EffectMiningFatigue]; ok {
		ctx.MiningFatigueLevel = int(e.Amplifier) + 1
	}
	eye := b.eye
	b.mu.Unlock()
	if _, ok := b.terrain.Block(cube.PosFromVec3(vec64(eye))).(block.Water); ok {
		ctx.Underwater = true
	}
	d := block.BreakDuration(blk, st, ctx)
	t, ok := st.Item().(item.Tool)
	if !ok {
		t = item.ToolNone{}
	}
	return d.Milliseconds(), info.Harvestable(t)
}

// faceToward picks the face of the block at pos that points most towards the eye.
func faceToward(pos cube.Pos, eye mgl32.Vec3) cube.Face {
	c := mgl32.Vec3{float32(pos[0]) + 0.5, float32(pos[1]) + 0.5, float32(pos[2]) + 0.5}
	d := eye.Sub(c)
	ax, ay, az := abs(d[0]), abs(d[1]), abs(d[2])
	switch {
	case ay >= ax && ay >= az:
		if d[1] > 0 {
			return cube.FaceUp
		}
		return cube.FaceDown
	case ax >= az:
		if d[0] > 0 {
			return cube.FaceEast
		}
		return cube.FaceWest
	default:
		if d[2] > 0 {
			return cube.FaceSouth
		}
		return cube.FaceNorth
	}
}

func abs(v float32) float32 {
	if v < 0 {
		return -v
	}
	return v
}

// facePoint is the centre of a face of the block at pos.
func facePoint(pos cube.Pos, f cube.Face) mgl32.Vec3 {
	c := mgl32.Vec3{float32(pos[0]) + 0.5, float32(pos[1]) + 0.5, float32(pos[2]) + 0.5}
	o := f.Opposite()
	_ = o
	n := cube.Pos{}.Side(f)
	return c.Add(mgl32.Vec3{float32(n[0]) * 0.5, float32(n[1]) * 0.5, float32(n[2]) * 0.5})
}

// BreakResult says what a break did.
type BreakResult struct {
	Block   string `json:"block"`
	Pos     [3]int `json:"pos"`
	TookMs  int64  `json:"took_ms"`
	Harvest bool   `json:"harvestable"` // false: the block breaks but drops nothing with this tool
	Now     string `json:"now"`         // the block at the position afterwards
}

// Break mines the block at pos with the held item, the way a client with server-authoritative block
// breaking does: it looks at the block, starts breaking, keeps breaking every tick for the block's
// break time and then reports the destruction. holdMs overrides the computed time (for blocks this bot
// does not know). The bot stands still while it mines.
func (b *Bot) Break(ctx context.Context, pos cube.Pos, holdMs int64) (BreakResult, error) {
	res := BreakResult{Pos: [3]int(pos)}
	rid, loaded := b.terrain.RuntimeID(pos)
	if !loaded {
		return res, fmt.Errorf("block %v is not loaded", pos)
	}
	blk, _ := world.BlockByRuntimeID(rid)
	name, _ := blk.EncodeBlock()
	res.Block = ShortName(name)
	if _, ok := blk.(block.Air); ok {
		return res, fmt.Errorf("there is no block at %v (air)", pos)
	}
	if _, ok := blk.(world.Liquid); ok {
		return res, fmt.Errorf("%s cannot be mined (use a bucket)", res.Block)
	}
	eye := b.Eye()
	center := mgl32.Vec3{float32(pos[0]) + 0.5, float32(pos[1]) + 0.5, float32(pos[2]) + 0.5}
	if d := center.Sub(eye).Len(); d > MaxReach+0.5 {
		return res, fmt.Errorf("block %v is %.1f blocks away, reach is %.1f: walk closer first (goto with range)", pos, d, MaxReach)
	}
	dur, harvest := b.breakTime(blk)
	res.Harvest = harvest
	if b.terrain.IsUnknown(pos) {
		dur = 4000
	}
	if holdMs > 0 {
		dur = holdMs
	}
	if dur < 0 {
		return res, fmt.Errorf("%s cannot be broken in survival", res.Block)
	}
	face, aimAt, err := b.aim(pos, MaxReach)
	if err != nil {
		return res, err
	}
	b.mu.Lock()
	b.mv.stopForHands()
	b.mu.Unlock()
	b.LookAt(aimAt)
	time.Sleep(60 * time.Millisecond) // one tick so the server sees us looking at it
	pp := protoPos(pos)
	start := time.Now()
	b.queueBlock(protocol.PlayerBlockAction{Action: protocol.PlayerActionStartBreak, BlockPos: pp, Face: int32(face)})
	deadline := start.Add(time.Duration(dur)*time.Millisecond + 50*time.Millisecond)
	tick := 0
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			b.queueBlock(protocol.PlayerBlockAction{Action: protocol.PlayerActionAbortBreak, BlockPos: pp, Face: int32(face)})
			return res, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
		tick++
		b.queueBlock(protocol.PlayerBlockAction{Action: protocol.PlayerActionContinueDestroyBlock, BlockPos: pp, Face: int32(face)})
		if tick%4 == 0 {
			b.mu.Lock()
			b.swingNext = true
			b.mu.Unlock()
		}
	}
	b.queueBlock(protocol.PlayerBlockAction{Action: protocol.PlayerActionPredictDestroyBlock, BlockPos: pp, Face: int32(face)})
	b.queueBlock(protocol.PlayerBlockAction{Action: protocol.PlayerActionStopBreak, BlockPos: pp, Face: int32(face)})
	// the server answers with an UpdateBlock: air when it accepted the break, the old block when not
	wait := time.Now().Add(1500 * time.Millisecond)
	for time.Now().Before(wait) {
		if now, _ := b.terrain.RuntimeID(pos); now != rid {
			res.TookMs = time.Since(start).Milliseconds()
			res.Now = ShortName(blockNameOf(now))
			return res, nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	res.TookMs = time.Since(start).Milliseconds()
	res.Now = res.Block
	return res, fmt.Errorf("the server did not accept breaking %s at %v (still there after %dms; was the break time right? try hold_ms)", res.Block, pos, res.TookMs)
}

func (b *Bot) queueBlock(a protocol.PlayerBlockAction) {
	b.mu.Lock()
	b.blockq = append(b.blockq, a)
	b.mu.Unlock()
}

// PlaceResult says what a place did.
type PlaceResult struct {
	Placed  string `json:"placed"`
	Pos     [3]int `json:"pos"`
	Against [3]int `json:"against"`
	Face    string `json:"face"`
}

var faceNames = []string{"down", "up", "north", "south", "west", "east"}

// Place puts the held block (or the named item, which it takes into the hand first) at pos by clicking
// a face of a solid neighbour, like a player does. pos must be air or another replaceable block, within
// reach, and not inside the bot.
func (b *Bot) Place(ctx context.Context, pos cube.Pos, itemName string) (PlaceResult, error) {
	res := PlaceResult{Pos: [3]int(pos)}
	if itemName != "" {
		if err := b.Hold(ctx, itemName); err != nil {
			return res, err
		}
		time.Sleep(60 * time.Millisecond)
	}
	slot, held := b.heldItem()
	if held.Stack.Count == 0 {
		return res, fmt.Errorf("the hand is empty: pass item=<block name> or select a slot with a block")
	}
	_ = b.items.name(held.Stack.NetworkID)
	rid, loaded := b.terrain.RuntimeID(pos)
	if !loaded {
		return res, fmt.Errorf("block %v is not loaded", pos)
	}
	cur, _ := world.BlockByRuntimeID(rid)
	if !replaceable(cur) {
		n, _ := cur.EncodeBlock()
		return res, fmt.Errorf("%v is already %s: break it first", pos, ShortName(n))
	}
	// not inside the bot's own body
	f := b.Physics().Pos
	body := cube.Box(f[0]-0.3, f[1], f[2]-0.3, f[0]+0.3, f[1]+1.8, f[2]+0.3)
	if body.IntersectsWith(cube.Box(float64(pos[0]), float64(pos[1]), float64(pos[2]), float64(pos[0]+1), float64(pos[1]+1), float64(pos[2]+1))) {
		return res, fmt.Errorf("%v is where the bot stands: move or jump first (to pillar up: jump, then place below the feet while in the air)", pos)
	}
	for _, a := range b.Players() {
		pb := cube.Box(float64(a.Pos[0])-0.3, float64(a.Pos[1]), float64(a.Pos[2])-0.3, float64(a.Pos[0])+0.3, float64(a.Pos[1])+1.8, float64(a.Pos[2])+0.3)
		if pb.IntersectsWith(cube.Box(float64(pos[0]), float64(pos[1]), float64(pos[2]), float64(pos[0]+1), float64(pos[1]+1), float64(pos[2]+1))) {
			return res, fmt.Errorf("%s is standing at %v", a.Name, pos)
		}
	}
	// a solid neighbour to click: below first, then the sides, then above
	eye := b.Eye()
	var against cube.Pos
	var face cube.Face
	found := false
	for _, f := range []cube.Face{cube.FaceDown, cube.FaceNorth, cube.FaceSouth, cube.FaceWest, cube.FaceEast, cube.FaceUp} {
		n := pos.Side(f)
		nrid, ok := b.terrain.RuntimeID(n)
		if !ok {
			continue
		}
		nb, _ := world.BlockByRuntimeID(nrid)
		if len(collisionBoxes(nb, n, b.terrain)) == 0 || replaceable(nb) {
			continue
		}
		cf := f.Opposite() // the face of the neighbour that touches pos
		if facePoint(n, cf).Sub(eye).Len() > MaxReach+0.5 {
			continue
		}
		if _, _, hit := b.obstacle(eye, facePoint(n, cf), n, pos); hit {
			continue // that face cannot be seen from here
		}
		against, face, found = n, cf, true
		break
	}
	if !found {
		if (mgl32.Vec3{float32(pos[0]) + 0.5, float32(pos[1]) + 0.5, float32(pos[2]) + 0.5}).Sub(eye).Len() > MaxReach {
			return res, fmt.Errorf("%v is out of reach: walk closer first", pos)
		}
		return res, fmt.Errorf("no solid neighbour of %v has a face the bot can see from here (blocks are placed against a neighbour): move, or place a support block first", pos)
	}
	res.Against, res.Face = [3]int(against), faceNames[face]
	click := facePoint(against, face)
	b.mu.Lock()
	b.mv.stopForHands()
	b.mu.Unlock()
	b.LookAt(click)
	time.Sleep(60 * time.Millisecond)
	net, _ := b.terrain.NetworkID(against)
	rel := click.Sub(mgl32.Vec3{float32(against[0]), float32(against[1]), float32(against[2])})
	if err := b.send(&packet.InventoryTransaction{TransactionData: &protocol.UseItemTransactionData{
		ActionType:       protocol.UseItemActionClickBlock,
		TriggerType:      protocol.TriggerTypePlayerInput,
		BlockPosition:    protoPos(against),
		BlockFace:        int32(face),
		HotBarSlot:       int32(slot),
		HeldItem:         held,
		Position:         b.Eye(),
		ClickedPosition:  rel,
		BlockRuntimeID:   net,
		ClientPrediction: protocol.ClientPredictionSuccess,
	}}); err != nil {
		return res, err
	}
	b.mu.Lock()
	b.swingNext = true
	b.mu.Unlock()
	wait := time.Now().Add(1500 * time.Millisecond)
	for time.Now().Before(wait) {
		if now, _ := b.terrain.RuntimeID(pos); now != rid {
			res.Placed = ShortName(blockNameOf(now))
			return res, nil
		}
		select {
		case <-ctx.Done():
			return res, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	return res, fmt.Errorf("the server did not place %s at %v (is it a block item? is something in the way?)", res.Placed, pos)
}

// UseBlock right-clicks the block at pos with the held item: opens chests, furnaces, crafting tables,
// doors, trapdoors, gates, beds (sleep), buttons and levers; also uses items on blocks (hoe on dirt,
// flint and steel, bucket on water, bone meal). It returns the container that opened, if any.
func (b *Bot) UseBlock(ctx context.Context, pos cube.Pos) (string, error) {
	rid, loaded := b.terrain.RuntimeID(pos)
	if !loaded {
		return "", fmt.Errorf("block %v is not loaded", pos)
	}
	eye := b.Eye()
	face, click, err := b.aim(pos, MaxReach+0.5)
	if err != nil {
		return "", err
	}
	target := ShortName(blockNameOf(rid))
	if _, h := b.heldItem(); h.Stack.Count > 0 && !interactive(target) {
		hn := b.items.name(h.Stack.NetworkID)
		if it, ok := world.ItemByName(hn, int16(h.Stack.MetadataValue)); ok {
			if _, isBlock := it.(world.Block); isBlock {
				return "", fmt.Errorf("%s has nothing to open or use, and with %s in hand the click would place it next to %v: use place for that, or hold something else", target, ShortName(hn), pos)
			}
		}
	}
	b.mu.Lock()
	b.mv.stopForHands()
	b.mu.Unlock()
	b.LookAt(click)
	time.Sleep(60 * time.Millisecond)
	slot, held := b.heldItem()
	net, _ := b.terrain.NetworkID(pos)
	mark := b.Mark()
	if err := b.send(&packet.InventoryTransaction{TransactionData: &protocol.UseItemTransactionData{
		ActionType:       protocol.UseItemActionClickBlock,
		TriggerType:      protocol.TriggerTypePlayerInput,
		BlockPosition:    protoPos(pos),
		BlockFace:        int32(face),
		HotBarSlot:       int32(slot),
		HeldItem:         held,
		Position:         eye,
		ClickedPosition:  click.Sub(mgl32.Vec3{float32(pos[0]), float32(pos[1]), float32(pos[2])}),
		BlockRuntimeID:   net,
		ClientPrediction: protocol.ClientPredictionSuccess,
	}}); err != nil {
		return "", err
	}
	_ = rid
	if e, ok := b.Wait(ctx, mark, 1200*time.Millisecond, func(e Event) bool { return e.Kind == KindContainer }); ok {
		return e.Text, nil
	}
	return "", nil
}

// targetBox approximates an entity's hitbox (players and most mobs: 0.6 wide, 1.8 high).
func targetBox(a Actor) cube.BBox {
	w, h := 0.3, 1.8
	switch ShortName(a.Type) {
	case "chicken", "rabbit", "silverfish", "endermite", "bee", "parrot", "bat", "cod", "salmon", "tropicalfish", "pufferfish":
		w, h = 0.25, 0.7
	case "cow", "mooshroom", "pig", "sheep", "goat", "wolf", "fox", "cat", "ocelot", "llama", "panda":
		w, h = 0.45, 1.3
	case "horse", "donkey", "mule", "camel", "spider", "cave_spider", "ravager", "polar_bear":
		w, h = 0.7, 1.4
	case "enderman":
		w, h = 0.3, 2.9
	case "iron_golem":
		w, h = 0.7, 2.7
	case "slime", "magma_cube":
		w, h = 0.5, 1.0
	}
	p := a.Pos
	return cube.Box(float64(p[0])-w, float64(p[1]), float64(p[2])-w, float64(p[0])+w, float64(p[1])+h, float64(p[2])+w)
}

func distToBox(p mgl64.Vec3, bb cube.BBox) float64 {
	q := mgl64.Vec3{
		math.Max(bb.Min()[0], math.Min(p[0], bb.Max()[0])),
		math.Max(bb.Min()[1], math.Min(p[1], bb.Max()[1])),
		math.Max(bb.Min()[2], math.Min(p[2], bb.Max()[2])),
	}
	return q.Sub(p).Len()
}

// Attack hits the entity once with the held item: a look, an arm swing and the attack transaction,
// what a client sends for one left click. Bedrock has no attack cooldown, but the target is immune for
// half a second after a hit, so hitting faster than every 0.5 s does nothing.
func (b *Bot) Attack(ctx context.Context, target uint64) error {
	a, ok := b.Actor(target)
	if !ok {
		return fmt.Errorf("no entity %d in view (list them with entities)", target)
	}
	eye := b.Eye()
	bb := targetBox(a)
	if d := distToBox(vec64(eye), bb); d > AttackReach {
		return fmt.Errorf("%s is %.1f blocks away, attack reach is %.1f: walk closer first", entityLabel(a), d, AttackReach)
	}
	c := bb.Min().Add(bb.Max()).Mul(0.5)
	if bp, name, hit := b.obstacle(eye, vec32(c)); hit {
		if _, _, hit2 := b.obstacle(eye, vec32(c.Add(mgl64.Vec3{0, 0.6, 0}))); hit2 {
			return fmt.Errorf("%s is behind %s at %v: no clear swing", entityLabel(a), name, bp)
		}
		c = c.Add(mgl64.Vec3{0, 0.6, 0}) // the head is visible
	}
	b.LookAt(vec32(c))
	time.Sleep(50 * time.Millisecond)
	slot, held := b.heldItem()
	_ = b.conn.WritePacket(&packet.Animate{ActionType: packet.AnimateActionSwingArm, EntityRuntimeID: b.runtimeID})
	return b.send(&packet.InventoryTransaction{TransactionData: &protocol.UseItemOnEntityTransactionData{
		TargetEntityRuntimeID: target,
		ActionType:            protocol.UseItemOnEntityActionAttack,
		HotBarSlot:            int32(slot),
		HeldItem:              held,
		Position:              b.Eye(),
		ClickedPosition:       vec32(c).Sub(a.Pos),
	}})
}

// AttackCrit performs a jump-fall critical hit on target when on the ground and not in water,
// falling back to a normal Attack otherwise.
func (b *Bot) AttackCrit(ctx context.Context, target uint64) error {
	ph := b.Physics()
	if ph.OnGround && !ph.InWater && !ph.InLava {
		st := b.Status()
		b.SetControl(Control{Jump: true, Yaw: st.Yaw, Pitch: st.Pitch}, 120*time.Millisecond)
		// Wait briefly until the bot is falling (peak of jump -> downward velocity triggers a crit).
		for i := 0; i < 8; i++ {
			if !sleepCtx(ctx, 40*time.Millisecond) {
				return ctx.Err()
			}
			if b.Physics().Vel[1] < -0.05 {
				break
			}
		}
	}
	return b.Attack(ctx, target)
}

// HasShield reports whether the bot has a shield in offhand or the currently held hand.
func (b *Bot) HasShield() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.inv.offhand.Stack.Count > 0 && b.items.name(b.inv.offhand.Stack.NetworkID) == "minecraft:shield" {
		return true
	}
	held := b.inv.main[b.heldSlot]
	return held.Stack.Count > 0 && b.items.name(held.Stack.NetworkID) == "minecraft:shield"
}

// ShieldBlock raises the shield (sneaking activates the shield in Bedrock Edition) for durationMs
// milliseconds, optionally facing a target entity ID (0 = keep current yaw).
func (b *Bot) ShieldBlock(ctx context.Context, target uint64, durationMs int) error {
	if !b.HasShield() {
		// Try equipping a shield to offhand if one is in the inventory.
		if err := b.Equip(ctx, "shield", true); err != nil {
			return fmt.Errorf("no shield equipped or in inventory")
		}
	}
	if durationMs <= 0 {
		durationMs = 1000
	}
	if durationMs > 5000 {
		durationMs = 5000
	}
	yaw := b.Status().Yaw
	if target != 0 {
		if a, ok := b.Actor(target); ok {
			d := a.Pos.Sub(b.Feet())
			yaw = float32(math.Atan2(-float64(d[0]), float64(d[2])) * 180 / math.Pi)
		}
	}
	defer b.Stop()
	b.SetControl(Control{Sneak: true, Yaw: yaw}, time.Duration(durationMs)*time.Millisecond)
	if !sleepCtx(ctx, time.Duration(durationMs)*time.Millisecond) {
		return ctx.Err()
	}
	return nil
}

// Shoot aims a bow or crossbow at target with ballistic gravity drop and velocity lead prediction,
// then draws and fires it.
func (b *Bot) Shoot(ctx context.Context, target uint64, chargeMs int) error {
	a, ok := b.Actor(target)
	if !ok || a.Dead {
		return fmt.Errorf("no entity %d in view", target)
	}
	held := ShortName(b.HeldName())
	if held != "bow" && held != "crossbow" {
		if err := b.Hold(ctx, "bow"); err != nil {
			if err2 := b.Hold(ctx, "crossbow"); err2 != nil {
				return fmt.Errorf("no bow or crossbow in the inventory")
			}
			held = "crossbow"
		} else {
			held = "bow"
		}
		sleepCtx(ctx, 60*time.Millisecond)
	}
	if chargeMs <= 0 {
		if held == "crossbow" {
			chargeMs = 1300
		} else {
			chargeMs = 1050 // full bow draw (~1.0s)
		}
	}
	eye := b.Eye()
	aim := leadAim(eye, a.Pos.Add(mgl32.Vec3{0, 0.9, 0}), a.Vel)
	b.LookAt(aim)
	sleepCtx(ctx, 60*time.Millisecond)
	return b.UseItem(ctx, chargeMs)
}

// leadAim computes an aim point for a fully charged bow/crossbow (~3.0 blocks/tick = 60 blocks/s,
// gravity ~0.05 blocks/tick^2) accounting for target velocity and ballistic drop.
func leadAim(eye, targetPos, targetVel mgl32.Vec3) mgl32.Vec3 {
	d := targetPos.Sub(eye)
	horiz := math.Hypot(float64(d[0]), float64(d[2]))
	// Arrow speed ~3.0 blocks/tick at full charge.
	ticks := horiz / 3.0
	pred := mgl32.Vec3{
		targetPos[0] + targetVel[0]*float32(ticks),
		targetPos[1] + targetVel[1]*float32(ticks),
		targetPos[2] + targetVel[2]*float32(ticks),
	}
	// Gravity compensation: 0.5 * g * t^2 with g = 0.05 blocks/tick^2 (slightly damped by drag).
	drop := float32(0.025 * ticks * ticks)
	pred[1] += drop
	return pred
}

// InteractEntity right-clicks an entity with the held item: feed or breed animals, shear sheep, milk
// cows, trade with villagers, mount horses/boats/minecarts, name tags.
func (b *Bot) InteractEntity(ctx context.Context, target uint64) error {
	a, ok := b.Actor(target)
	if !ok {
		return fmt.Errorf("no entity %d in view", target)
	}
	eye := b.Eye()
	bb := targetBox(a)
	if d := distToBox(vec64(eye), bb); d > MaxReach {
		return fmt.Errorf("%s is %.1f blocks away: walk closer first", entityLabel(a), d)
	}
	c := bb.Min().Add(bb.Max()).Mul(0.5)
	b.LookAt(vec32(c))
	time.Sleep(50 * time.Millisecond)
	slot, held := b.heldItem()
	return b.send(&packet.InventoryTransaction{TransactionData: &protocol.UseItemOnEntityTransactionData{
		TargetEntityRuntimeID: target,
		ActionType:            protocol.UseItemOnEntityActionInteract,
		HotBarSlot:            int32(slot),
		HeldItem:              held,
		Position:              eye,
		ClickedPosition:       vec32(c).Sub(a.Pos),
	}})
}

func entityLabel(a Actor) string {
	if a.Name != "" {
		return a.Name
	}
	return ShortName(a.Type)
}

// UseItem right-clicks into the air with the held item (throw a snowball/ender pearl, drink, fill a
// bucket is UseBlock). holdMs > 0 keeps the button down that long and then lets go, which eats food,
// draws and shoots a bow, or blocks with a shield.
func (b *Bot) UseItem(ctx context.Context, holdMs int) error {
	slot, held := b.heldItem()
	if held.Stack.Count == 0 {
		return fmt.Errorf("the hand is empty")
	}
	if err := b.send(&packet.InventoryTransaction{TransactionData: &protocol.UseItemTransactionData{
		ActionType:       protocol.UseItemActionClickAir,
		TriggerType:      protocol.TriggerTypePlayerInput,
		HotBarSlot:       int32(slot),
		HeldItem:         held,
		Position:         b.Eye(),
		ClientPrediction: protocol.ClientPredictionSuccess,
	}}); err != nil {
		return err
	}
	if holdMs <= 0 {
		return nil
	}
	b.mu.Lock()
	b.using, b.startUse = true, true
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		b.using = false
		b.mu.Unlock()
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(time.Duration(holdMs) * time.Millisecond):
	}
	_, held = b.heldItem()
	return b.send(&packet.InventoryTransaction{TransactionData: &protocol.ReleaseItemTransactionData{
		ActionType:   protocol.ReleaseItemActionRelease,
		HotBarSlot:   int32(slot),
		HeldItem:     held,
		HeadPosition: b.Eye(),
	}})
}

// Eat eats the named food (or the held item when food is ""): it takes it into the hand, holds the use
// button for the eating time and reports the food level afterwards.
func (b *Bot) Eat(ctx context.Context, food string) (float32, error) {
	if food != "" {
		if err := b.Hold(ctx, food); err != nil {
			return 0, err
		}
		time.Sleep(60 * time.Millisecond)
	}
	slot, held := b.heldItem()
	if held.Stack.Count == 0 {
		return 0, fmt.Errorf("nothing in the hand to eat")
	}
	b.mu.Lock()
	before := b.food
	b.mu.Unlock()
	if before >= 20 && !isAlwaysEdible(b.items.name(held.Stack.NetworkID)) {
		return before, fmt.Errorf("the bot is not hungry (food 20/20)")
	}
	b.mu.Lock()
	b.mv.stopForHands()
	b.mu.Unlock()
	mark := b.Mark()
	if err := b.send(&packet.InventoryTransaction{TransactionData: &protocol.UseItemTransactionData{
		ActionType:       protocol.UseItemActionClickAir,
		TriggerType:      protocol.TriggerTypePlayerInput,
		HotBarSlot:       int32(slot),
		HeldItem:         held,
		Position:         b.Eye(),
		ClientPrediction: protocol.ClientPredictionSuccess,
	}}); err != nil {
		return 0, err
	}
	b.mu.Lock()
	b.using, b.startUse = true, true
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		b.using = false
		b.mu.Unlock()
	}()
	if _, ok := b.Wait(ctx, mark, 2200*time.Millisecond, func(e Event) bool { return e.Kind == KindHunger }); !ok {
		// a client finishes eating itself after 32 ticks and says so
		_, held = b.heldItem()
		_ = b.send(&packet.InventoryTransaction{TransactionData: &protocol.ReleaseItemTransactionData{
			ActionType: protocol.ReleaseItemActionConsume, HotBarSlot: int32(slot), HeldItem: held, HeadPosition: b.Eye(),
		}})
		b.Wait(ctx, mark, 1000*time.Millisecond, func(e Event) bool { return e.Kind == KindHunger })
	}
	b.mu.Lock()
	after := b.food
	b.mu.Unlock()
	if after <= before {
		return after, fmt.Errorf("food stayed at %.0f: the server did not let the bot eat %s", after, ShortName(b.items.name(held.Stack.NetworkID)))
	}
	return after, nil
}

func isAlwaysEdible(name string) bool {
	switch ShortName(name) {
	case "golden_apple", "enchanted_golden_apple", "chorus_fruit", "honey_bottle", "potion", "milk_bucket", "suspicious_stew":
		return true
	}
	return false
}

// interactive says whether right-clicking the block does something by itself (opens, toggles, uses).
func interactive(name string) bool {
	for _, k := range []string{"chest", "barrel", "furnace", "smoker", "crafting_table", "door", "fence_gate", "lever", "button",
		"bed", "anvil", "enchanting_table", "brewing_stand", "hopper", "dispenser", "dropper", "shulker_box", "loom",
		"stonecutter", "grindstone", "cartography_table", "smithing_table", "lectern", "noteblock", "repeater", "comparator",
		"daylight_detector", "cake", "bell", "beacon", "composter", "jukebox", "respawn_anchor", "cauldron", "flower_pot",
		"campfire", "sign", "crafter", "beehive", "bee_nest", "chiseled_bookshelf", "decorated_pot", "vault", "trial_spawner"} {
		if strings.Contains(name, k) {
			return true
		}
	}
	return false
}

// ReachTo is the distance from the bot's eyes to an entity's hitbox, the measure attack reach uses.
func (b *Bot) ReachTo(a Actor) float64 {
	return distToBox(vec64(b.Eye()), targetBox(a))
}
