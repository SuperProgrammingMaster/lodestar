package bot

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/go-gl/mathgl/mgl64"
)

// Building moves that need tick timing: pillaring (jump, place under the feet in the air) and bridging
// (sneak to the edge, place against the side of the block underfoot). Both use the normal Place, so the
// server checks reach, sight and the item like for any placement.

// PillarResult says how far a pillar got.
type PillarResult struct {
	Placed int        `json:"placed"`
	Feet   [3]float64 `json:"feet"`
}

// Pillar jumps and places a block under itself count times.
func (b *Bot) Pillar(ctx context.Context, count int, item string) (res PillarResult, err error) {
	defer func() { f := b.Physics().Pos; res.Feet = [3]float64{round2(f[0]), round2(f[1]), round2(f[2])} }()
	if item == "" {
		item = ShortName(b.HeldName())
		if item == "" {
			return res, fmt.Errorf("give item=<block> (the hand is empty)")
		}
	}
	if err := b.Hold(ctx, item); err != nil {
		return res, err
	}
	defer b.Stop()
	for res.Placed < count {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		if !b.waitGround(ctx, 1500*time.Millisecond) {
			return res, fmt.Errorf("not standing on the ground")
		}
		ph := b.Physics()
		start := cube.PosFromVec3(ph.Pos.Add(mgl64.Vec3{0, 0.01, 0}))
		if !b.passable(up(start, 2)) {
			return res, fmt.Errorf("no room to jump: %s above the head at %v", b.Block(up(start, 2)).Name, up(start, 2))
		}
		if b.Count(FullName(item)) == 0 {
			return res, fmt.Errorf("out of %s", item)
		}
		st := b.Status()
		b.SetKeys(Control{Jump: true, Yaw: st.Yaw, Pitch: 90})
		// wait until the feet are above the block to fill
		risen := false
		for i := 0; i < 14; i++ {
			if b.Physics().Pos[1] >= float64(start[1])+1.05 {
				risen = true
				break
			}
			if !sleepCtx(ctx, 50*time.Millisecond) {
				return res, ctx.Err()
			}
		}
		b.SetKeys(Control{Yaw: st.Yaw, Pitch: 90})
		if !risen {
			return res, fmt.Errorf("the jump did not lift the bot a block (ceiling? cobweb? water?)")
		}
		if _, err := b.Place(ctx, start, ""); err != nil {
			return res, fmt.Errorf("placing under the feet: %w", err)
		}
		res.Placed++
	}
	b.waitGround(ctx, 1500*time.Millisecond)
	return res, nil
}

// BridgeResult says how far a bridge got.
type BridgeResult struct {
	Placed int        `json:"placed"`
	Walked float64    `json:"walked"`
	Feet   [3]float64 `json:"feet"`
	Stop   string     `json:"stopped,omitempty"`
}

var cardinalYaw = map[string]float32{"south": 0, "west": 90, "north": 180, "east": -90, "+z": 0, "-x": 90, "-z": 180, "+x": -90}

// Bridge walks in a cardinal direction, sneaking, and places a block ahead under the feet level whenever
// the ground ends, until count blocks are placed or it walks dist blocks (0 = no limit). It stops at a
// wall.
func (b *Bot) Bridge(ctx context.Context, direction string, count int, dist float64, item string) (res BridgeResult, err error) {
	startPos := b.Physics().Pos
	defer func() {
		f := b.Physics().Pos
		res.Feet = [3]float64{round2(f[0]), round2(f[1]), round2(f[2])}
		res.Walked = round2(math.Hypot(f[0]-startPos[0], f[2]-startPos[2]))
	}()
	yaw, ok := cardinalYaw[strings.ToLower(direction)]
	if !ok {
		return res, fmt.Errorf("direction must be north, south, east or west")
	}
	r := float64(yaw) * math.Pi / 180
	dir := cube.Pos{int(math.Round(-math.Sin(r))), 0, int(math.Round(math.Cos(r)))}
	if item == "" {
		item = ShortName(b.HeldName())
		if item == "" {
			return res, fmt.Errorf("give item=<block> (the hand is empty)")
		}
	}
	if err := b.Hold(ctx, item); err != nil {
		return res, err
	}
	defer b.Stop()
	// stay on the block line: steer to the centre of the current row
	feet0 := cube.PosFromVec3(startPos.Add(mgl64.Vec3{0, 0.01, 0}))
	stuck := 0
	var last mgl64.Vec3
	for count <= 0 || res.Placed < count {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		ph := b.Physics()
		if dist > 0 && math.Hypot(ph.Pos[0]-startPos[0], ph.Pos[2]-startPos[2]) >= dist {
			res.Stop = "walked the distance"
			return res, nil
		}
		feet := cube.PosFromVec3(ph.Pos.Add(mgl64.Vec3{0, 0.01, 0}))
		col := feet // the column the bot stands on; sneaking over an edge puts the centre past it
		if b.passable(col.Sub(cube.Pos{0, 1, 0})) && !b.waterAt(col.Sub(cube.Pos{0, 1, 0})) {
			col = col.Sub(dir)
		}
		ahead := col.Add(dir)
		if !b.passable(ahead) || !b.passable(up(ahead, 1)) {
			res.Stop = fmt.Sprintf("wall: %s at %v", b.Block(ahead).Name, ahead)
			return res, nil
		}
		below := ahead.Sub(cube.Pos{0, 1, 0})
		if k, _ := b.cell(below); k == cellDanger {
			res.Stop = fmt.Sprintf("danger ahead: %s at %v", b.Block(below).Name, below)
			return res, nil
		}
		needBlock := b.passable(below) && !b.waterAt(below)
		// distance from the centre to the far edge of the column, along the direction
		along := ph.Pos[0]*float64(dir[0]) + ph.Pos[2]*float64(dir[2])
		blockEnd := float64(col[0]*dir[0] + col[2]*dir[2])
		if dir[0]+dir[2] > 0 {
			blockEnd++
		}
		if needBlock && blockEnd-along < 0.45 {
			b.SetKeys(Control{Sneak: true, Yaw: yaw, Pitch: 75})
			sleepCtx(ctx, 100*time.Millisecond)
			if b.Count(FullName(item)) == 0 {
				return res, fmt.Errorf("out of %s", item)
			}
			if _, err := b.Place(ctx, below, ""); err != nil {
				return res, fmt.Errorf("placing at %v: %w", below, err)
			}
			res.Placed++
			stuck = 0
			continue
		}
		// walk on, sneaking so the edge stops the bot; keep to the row's centre line
		strafe := 0.0
		side := mgl64.Vec3{float64(dir[2]), 0, float64(-dir[0])} // to the bot's left
		centre := mgl64.Vec3{float64(feet0[0]) + 0.5, 0, float64(feet0[2]) + 0.5}
		off := (ph.Pos.Sub(centre)).Dot(side)
		if off > 0.15 {
			strafe = -0.6
		} else if off < -0.15 {
			strafe = 0.6
		}
		b.SetKeys(Control{Forward: 1, Strafe: strafe, Sneak: true, Yaw: yaw, Pitch: 75})
		if !sleepCtx(ctx, 50*time.Millisecond) {
			return res, ctx.Err()
		}
		if ph.Pos.Sub(last).Len() < 0.005 {
			if stuck++; stuck > 40 {
				res.Stop = "stuck (not moving)"
				return res, nil
			}
		} else {
			stuck = 0
		}
		last = ph.Pos
	}
	return res, nil
}

func (b *Bot) waitGround(ctx context.Context, d time.Duration) bool {
	end := time.Now().Add(d)
	for time.Now().Before(end) {
		ph := b.Physics()
		if ph.OnGround || ph.InWater {
			return true
		}
		if !sleepCtx(ctx, 50*time.Millisecond) {
			return false
		}
	}
	return b.Physics().OnGround
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// FillResult reports how many blocks Fill or Stairs placed.
type FillResult struct {
	Placed  int        `json:"placed"`
	Skipped int        `json:"skipped,omitempty"`
	Failed  int        `json:"failed,omitempty"`
	Feet    [3]float64 `json:"feet"`
}

// Fill places item across the axis-aligned box [from, to] (up to 256 blocks). When hollow is true,
// only the outer shell (walls/floor/ceiling) is filled. The bot walks within reach of each block and
// uses normal Place so all server reach/LOS checks apply.
func (b *Bot) Fill(ctx context.Context, from, to cube.Pos, item string, hollow bool) (res FillResult, err error) {
	defer func() { f := b.Physics().Pos; res.Feet = [3]float64{round2(f[0]), round2(f[1]), round2(f[2])} }()
	if item == "" {
		item = ShortName(b.HeldName())
		if item == "" {
			return res, fmt.Errorf("give item=<block> (the hand is empty)")
		}
	}
	minX, maxX := min(from[0], to[0]), max(from[0], to[0])
	minY, maxY := min(from[1], to[1]), max(from[1], to[1])
	minZ, maxZ := min(from[2], to[2]), max(from[2], to[2])
	var targets []cube.Pos
	for y := minY; y <= maxY; y++ {
		for x := minX; x <= maxX; x++ {
			for z := minZ; z <= maxZ; z++ {
				if hollow && x > minX && x < maxX && y > minY && y < maxY && z > minZ && z < maxZ {
					continue
				}
				targets = append(targets, cube.Pos{x, y, z})
			}
		}
	}
	if len(targets) > 256 {
		return res, fmt.Errorf("box has %d blocks (max 256 per fill)", len(targets))
	}
	if err := b.Hold(ctx, item); err != nil {
		return res, err
	}
	for _, p := range targets {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		if !b.passable(p) {
			res.Skipped++
			continue
		}
		if b.Count(FullName(item)) == 0 {
			return res, fmt.Errorf("out of %s after placing %d", item, res.Placed)
		}
		// Walk closer if out of reach.
		center := mgl64.Vec3{float64(p[0]) + 0.5, float64(p[1]) + 0.5, float64(p[2]) + 0.5}
		if b.Physics().Pos.Add(mgl64.Vec3{0, EyeHeight, 0}).Sub(center).Len() > MaxReach-0.5 {
			_, _ = b.Goto(ctx, p, 3.5, false, 8*time.Second)
		}
		if _, err := b.Place(ctx, p, item); err != nil {
			res.Failed++
			continue
		}
		res.Placed++
	}
	return res, nil
}

// Stairs builds a staircase of steps blocks in a cardinal direction (north/south/east/west), going up
// (ascending=true) or down (ascending=false), starting one block ahead of the bot's feet.
func (b *Bot) Stairs(ctx context.Context, direction string, steps int, ascending bool, item string) (res FillResult, err error) {
	defer func() { f := b.Physics().Pos; res.Feet = [3]float64{round2(f[0]), round2(f[1]), round2(f[2])} }()
	yaw, ok := cardinalYaw[strings.ToLower(strings.TrimSpace(direction))]
	if !ok {
		return res, fmt.Errorf("direction must be north, south, east, or west")
	}
	if item == "" {
		item = ShortName(b.HeldName())
		if item == "" {
			return res, fmt.Errorf("give item=<block> (the hand is empty)")
		}
	}
	if err := b.Hold(ctx, item); err != nil {
		return res, err
	}
	rad := float64(yaw) * math.Pi / 180
	dx, dz := int(math.Round(-math.Sin(rad))), int(math.Round(math.Cos(rad)))
	dy := 1
	if !ascending {
		dy = -1
	}
	start := cube.PosFromVec3(b.Physics().Pos.Add(mgl64.Vec3{0, 0.01, 0}))
	for i := 1; i <= steps; i++ {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		if b.Count(FullName(item)) == 0 {
			return res, fmt.Errorf("out of %s after %d steps", item, res.Placed)
		}
		p := cube.Pos{start[0] + dx*i, start[1] + dy*(i-1), start[2] + dz*i}
		if !ascending {
			p = cube.Pos{start[0] + dx*i, start[1] - i, start[2] + dz*i}
		}
		center := mgl64.Vec3{float64(p[0]) + 0.5, float64(p[1]) + 0.5, float64(p[2]) + 0.5}
		if b.Physics().Pos.Add(mgl64.Vec3{0, EyeHeight, 0}).Sub(center).Len() > MaxReach-0.5 {
			_, _ = b.Goto(ctx, p, 3.0, false, 8*time.Second)
		}
		if !b.passable(p) {
			res.Skipped++
			continue
		}
		if _, err := b.Place(ctx, p, item); err != nil {
			res.Failed++
			continue
		}
		res.Placed++
	}
	return res, nil
}
