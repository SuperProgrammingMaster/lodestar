package bot

import (
	"container/heap"
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/df-mc/dragonfly/server/block"
	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/item"
	"github.com/df-mc/dragonfly/server/world"
	"github.com/go-gl/mathgl/mgl64"
)

// The route planner extends walking with what a survival player does to get somewhere: open doors and
// gates, climb ladders and vines, and (when allowed) dig through natural blocks, bridge gaps and pillar
// up. Each step that changes the world is done with the normal break/place actions, so every server check
// still applies.

// RouteOptions tune what a route may do. The zero value walks, climbs and opens doors.
type RouteOptions struct {
	Dig       bool     `json:"dig"`        // break blocks in the way
	Place     bool     `json:"place"`      // bridge gaps and pillar up
	NoDoors   bool     `json:"no_doors"`   // do not open doors and fence gates
	NoClimb   bool     `json:"no_climb"`   // do not use ladders and vines
	MaxDrop   int      `json:"max_drop"`   // highest fall (default 3)
	DigCost   float64  `json:"dig_cost"`   // extra cost of breaking a block, in walked blocks (default 4)
	PlaceCost float64  `json:"place_cost"` // extra cost of placing a block (default 3)
	DigBlocks []string `json:"dig_blocks"` // also allow breaking these (by default only natural blocks are dug)
	Avoid     []string `json:"avoid"`      // never break these
	PlaceItem string   `json:"place_item"` // block to place (default: the first of cobblestone, dirt, ... the bot has)
	MaxNodes  int      `json:"max_nodes"`  // search bound (default 40000)
	Sprint    bool     `json:"sprint"`

	avoidPos map[cube.Pos]bool // blocks that failed to break during this goto
}

// naturalBlocks may be dug by a route without being listed: terrain, not builds.
var naturalBlocks = []string{
	"stone", "granite", "diorite", "andesite", "deepslate", "tuff", "calcite", "dripstone_block", "dirt", "coarse_dirt",
	"rooted_dirt", "grass_block", "grass", "podzol", "mycelium", "mud", "clay", "gravel", "sand", "red_sand", "sandstone",
	"red_sandstone", "terracotta", "netherrack", "soul_sand", "soul_soil", "basalt", "blackstone", "end_stone",
	"snow", "snow_layer", "ice", "packed_ice", "moss_block", "leaves", "_leaves", "short_grass", "tall_grass", "fern",
	"_ore", "ancient_debris", "magma", "obsidian", "nylium", "warped_wart_block", "nether_wart_block", "smooth_basalt",
	"amethyst_block", "budding_amethyst", "infested_", "sculk", "cobblestone", "mossy_cobblestone",
}

// neverDig are left alone even when DigBlocks would allow them: other people's things and dangers.
var neverDig = []string{"chest", "barrel", "furnace", "smoker", "shulker_box", "bed", "spawner", "bedrock", "door", "portal",
	"end_portal_frame", "beacon", "sign", "hopper", "dispenser", "dropper", "crafting_table", "anvil", "enchanting_table"}

func nameMatches(name string, list []string) bool {
	for _, l := range list {
		l = ShortName(strings.ToLower(l))
		if l == "" {
			continue
		}
		if name == l || (strings.HasPrefix(l, "_") && strings.HasSuffix(name, l)) || (strings.HasSuffix(l, "_") && strings.HasPrefix(name, l)) ||
			strings.Contains(name, "_"+l) && strings.HasSuffix(name, l) {
			return true
		}
	}
	return false
}

// RouteStep is one move of a route.
type RouteStep struct {
	Pos   cube.Pos   `json:"pos"`
	Move  string     `json:"move"` // start, walk, jump, drop, swim, diag, climb, door, dig, dig_down, bridge, pillar
	Break []cube.Pos `json:"break,omitempty"`
	Place *cube.Pos  `json:"place,omitempty"`
	Door  *cube.Pos  `json:"door,omitempty"` // a closed door or gate to open first
	yaw   float64    // climbing: the direction to push (towards the wall), NaN otherwise
}

func (s RouteStep) special() bool { return len(s.Break) > 0 || s.Place != nil || s.Door != nil }

type rnode struct {
	p    cube.Pos
	g, f float64
	prev *rnode
	step RouteStep
	i    int
}

type rheap []*rnode

func (h rheap) Len() int           { return len(h) }
func (h rheap) Less(i, j int) bool { return h[i].f < h[j].f }
func (h rheap) Swap(i, j int)      { h[i], h[j] = h[j], h[i]; h[i].i = i; h[j].i = j }
func (h *rheap) Push(x any)        { n := x.(*rnode); n.i = len(*h); *h = append(*h, n) }
func (h *rheap) Pop() any          { old := *h; n := old[len(old)-1]; *h = old[:len(old)-1]; return n }

func climbable(blk world.Block) bool {
	if blk == nil {
		return false
	}
	name, _ := blk.EncodeBlock()
	name = ShortName(name)
	return name == "ladder" || name == "scaffolding" || strings.Contains(name, "vine")
}

// doorAt says whether p holds a door or fence gate a hand can open, and whether it is open.
func doorAt(blk world.Block) (door, open bool) {
	switch d := blk.(type) {
	case block.WoodDoor:
		return true, d.Open
	case block.WoodFenceGate:
		return true, d.Open
	}
	return false, false
}

// routeCtx holds what one search needs.
type routeCtx struct {
	b     *Bot
	opts  RouteOptions
	tools []item.Stack
	// what the route up to the node being expanded has placed and broken (the terrain does not know yet)
	placed, broken map[cube.Pos]bool
}

// remember collects the world changes of the last steps before n.
func (rc *routeCtx) remember(n *rnode) {
	clear(rc.placed)
	clear(rc.broken)
	for i := 0; n != nil && i < 24; i, n = i+1, n.prev {
		if n.step.Place != nil {
			rc.placed[*n.step.Place] = true
		}
		for _, q := range n.step.Break {
			rc.broken[q] = true
		}
	}
}

// support is Bot.support with the route's own changes.
func (rc *routeCtx) support(p cube.Pos) bool {
	if rc.placed[p] {
		return false
	}
	if rc.placed[up(p, -1)] {
		return true
	}
	if rc.broken[up(p, -1)] {
		return false
	}
	return rc.b.support(p)
}

func (rc *routeCtx) block(p cube.Pos) world.Block {
	rid, ok := rc.b.terrain.RuntimeID(p)
	if !ok {
		return nil
	}
	blk, _ := world.BlockByRuntimeID(rid)
	return blk
}

// open says whether the body fits in p as it is (doors and gates count as open: the route opens them).
func (rc *routeCtx) open(p cube.Pos) bool {
	if rc.placed[p] {
		return false
	}
	if rc.broken[p] || rc.b.passable(p) {
		return true
	}
	blk := rc.block(p)
	if d, _ := doorAt(blk); d && !rc.opts.NoDoors {
		return true
	}
	return !rc.opts.NoClimb && climbable(blk)
}

// breakCost is the extra cost of digging p out of the way (-1 = cannot or must not).
func (rc *routeCtx) breakCost(p cube.Pos) float64 {
	if !rc.opts.Dig || rc.opts.avoidPos[p] || rc.b.terrain.IsUnknown(p) {
		return -1
	}
	blk := rc.block(p)
	if blk == nil {
		return -1
	}
	k, _ := rc.b.cell(p)
	if k == cellDanger {
		return -1
	}
	name, _ := blk.EncodeBlock()
	name = ShortName(name)
	if nameMatches(name, neverDig) || nameMatches(name, rc.opts.Avoid) {
		return -1
	}
	if !nameMatches(name, naturalBlocks) && !nameMatches(name, rc.opts.DigBlocks) {
		return -1
	}
	// opening a liquid into the tunnel: no
	for _, f := range cube.Faces() {
		if _, nb := rc.b.cell(p.Side(f)); nb != nil {
			switch nb.(type) {
			case block.Lava, block.Water:
				return -1
			}
		}
	}
	ms := rc.bestBreak(blk)
	if ms < 0 {
		return -1
	}
	return rc.opts.DigCost + float64(ms)/250
}

func (rc *routeCtx) bestBreak(blk world.Block) int64 {
	best := int64(-1)
	for _, st := range rc.tools {
		if ms, _ := rc.b.breakTimeWith(blk, st); ms >= 0 && (best < 0 || ms < best) {
			best = ms
		}
	}
	return best
}

// clear returns the cost of making p open: 0 when it already is, -1 when it cannot be.
func (rc *routeCtx) clear(p cube.Pos, breaks *[]cube.Pos) float64 {
	if rc.open(p) {
		return 0
	}
	c := rc.breakCost(p)
	if c < 0 {
		return -1
	}
	*breaks = append(*breaks, p)
	return c
}

func (rc *routeCtx) solid(p cube.Pos) bool {
	if rc.placed[p] {
		return true
	}
	if rc.broken[p] {
		return false
	}
	k, blk := rc.b.cell(p)
	return k == cellBlocked && blk != nil && !climbable(blk)
}

// FindRoute plans a route from the bot's feet to within rng of goal.
func (b *Bot) FindRoute(goal cube.Pos, rng float64, opts RouteOptions) ([]RouteStep, error) {
	if opts.MaxDrop <= 0 {
		opts.MaxDrop = 3
	}
	if opts.DigCost <= 0 {
		opts.DigCost = 4
	}
	if opts.PlaceCost <= 0 {
		opts.PlaceCost = 3
	}
	if opts.MaxNodes <= 0 {
		opts.MaxNodes = 40000
	}
	if !b.terrain.Loaded(goal) {
		return nil, fmt.Errorf("the goal %v is not loaded (too far away: the bot sees about 8 chunks); walk towards it in steps", goal)
	}
	rc := &routeCtx{b: b, opts: opts, placed: map[cube.Pos]bool{}, broken: map[cube.Pos]bool{}}
	if opts.Dig {
		rc.tools = b.inventoryStacks()
	}
	start := cube.PosFromVec3(b.Physics().Pos.Add(mgl64.Vec3{0, 0.01, 0}))
	if !b.standable(start) && !climbable(rc.block(start)) {
		for _, d := range []cube.Pos{{0, 1, 0}, {1, 0, 0}, {-1, 0, 0}, {0, 0, 1}, {0, 0, -1}, {0, -1, 0}} {
			if b.standable(start.Add(d)) {
				start = start.Add(d)
				break
			}
		}
	}
	done := func(p cube.Pos) bool {
		if rng <= 0 {
			return p == goal
		}
		return dist(p, goal) <= rng
	}
	open := &rheap{}
	nodes := map[cube.Pos]*rnode{}
	closed := map[cube.Pos]bool{}
	s := &rnode{p: start, f: dist(start, goal), step: RouteStep{Pos: start, Move: "start", yaw: math.NaN()}}
	nodes[start] = s
	heap.Push(open, s)
	best := s
	expanded := 0
	push := func(cur *rnode, st RouteStep, cost float64) {
		p := st.Pos
		if closed[p] || cost < 0 {
			return
		}
		if b.waterAt(p) {
			cost += 1.5
		}
		g := cur.g + cost
		n, ok := nodes[p]
		if ok && g >= n.g {
			return
		}
		if !ok {
			n = &rnode{p: p}
			nodes[p] = n
		}
		if math.IsNaN(st.yaw) || st.yaw == 0 && st.Move != "climb" {
			st.yaw = math.NaN()
		}
		n.g, n.f, n.prev, n.step = g, g+dist(p, goal)*1.1, cur, st
		if ok && n.i >= 0 && n.i < open.Len() && (*open)[n.i] == n {
			heap.Fix(open, n.i)
		} else {
			heap.Push(open, n)
		}
	}
	dirs := []cube.Pos{{1, 0, 0}, {-1, 0, 0}, {0, 0, 1}, {0, 0, -1}}
	diag := []cube.Pos{{1, 0, 1}, {1, 0, -1}, {-1, 0, 1}, {-1, 0, -1}}
	for open.Len() > 0 {
		cur := heap.Pop(open).(*rnode)
		cur.i = -1
		if closed[cur.p] {
			continue
		}
		closed[cur.p] = true
		if dist(cur.p, goal) < dist(best.p, goal) {
			best = cur
		}
		if done(cur.p) {
			return unwindRoute(cur), nil
		}
		if expanded++; expanded > opts.MaxNodes {
			break
		}
		p := cur.p
		inWater := b.waterAt(p)
		rc.remember(cur)
		for _, d := range dirs {
			t := p.Add(d)
			// walk (maybe through a door), or dig through
			if rc.support(t) || climbable(rc.block(t)) {
				var br []cube.Pos
				c1 := rc.clear(t, &br)
				c2 := rc.clear(up(t, 1), &br)
				if c1 >= 0 && c2 >= 0 {
					st := RouteStep{Pos: t, Move: "walk", Break: br}
					if len(br) > 0 {
						st.Move = "dig"
					}
					for _, q := range []cube.Pos{t, up(t, 1)} {
						if d, o := doorAt(rc.block(q)); d && !o {
							q := q
							st.Door, st.Move = &q, "door"
							break
						}
					}
					push(cur, st, 1+c1+c2)
					continue
				}
			}
			// jump up one block
			if rc.solid(t) && rc.support(up(t, 1)) {
				var br []cube.Pos
				c0 := rc.clear(up(p, 2), &br)
				c1 := rc.clear(up(t, 1), &br)
				c2 := rc.clear(up(t, 2), &br)
				if c0 >= 0 && c1 >= 0 && c2 >= 0 {
					mv := "jump"
					if len(br) > 0 {
						mv = "dig"
					}
					push(cur, RouteStep{Pos: up(t, 1), Move: mv, Break: br}, 2.2+c0+c1+c2)
				}
			}
			if !rc.open(t) || !rc.open(up(t, 1)) {
				continue
			}
			// drop down
			dropped := false
			for drop := 1; drop <= opts.MaxDrop; drop++ {
				q := up(t, -drop)
				if !rc.open(q) {
					break
				}
				if rc.support(q) && rc.open(up(q, 1)) {
					push(cur, RouteStep{Pos: q, Move: "drop"}, 1.2+0.6*float64(drop))
					dropped = true
					break
				}
			}
			// 1-block gap jump (parkour): jump across to p+2d when t has no floor but t2 has support
			if !dropped && !inWater && rc.support(p) && rc.open(up(p, 2)) && rc.open(up(t, 2)) {
				t2 := t.Add(d)
				if rc.support(t2) && rc.open(t2) && rc.open(up(t2, 1)) && rc.open(up(t2, 2)) {
					push(cur, RouteStep{Pos: t2, Move: "jump"}, 2.6)
				}
			}
			// bridge over a gap: place a block under t, against the block under p
			if !dropped && opts.Place && !inWater && rc.solid(up(p, -1)) && rc.open(up(t, -1)) && !b.waterAt(up(t, -1)) {
				pl := up(t, -1)
				push(cur, RouteStep{Pos: t, Move: "bridge", Place: &pl}, 1+opts.PlaceCost)
			}
		}
		for _, d := range diag {
			t := p.Add(d)
			a, c := p.Add(cube.Pos{d[0], 0, 0}), p.Add(cube.Pos{0, 0, d[2]})
			if b.standable(t) && b.passable(a) && b.passable(up(a, 1)) && b.passable(c) && b.passable(up(c, 1)) {
				push(cur, RouteStep{Pos: t, Move: "diag"}, 1.42)
			}
		}
		// climbing
		if !opts.NoClimb {
			if climbable(rc.block(p)) || climbable(rc.block(up(p, 1))) {
				if rc.open(up(p, 1)) && rc.open(up(p, 2)) {
					push(cur, RouteStep{Pos: up(p, 1), Move: "climb", yaw: b.wallYaw(p)}, 1.3)
				}
			}
			if climbable(rc.block(up(p, -1))) {
				push(cur, RouteStep{Pos: up(p, -1), Move: "climb", yaw: math.NaN()}, 1.2)
			}
		}
		// swimming up and down
		if inWater && b.standable(up(p, 1)) {
			push(cur, RouteStep{Pos: up(p, 1), Move: "swim"}, 1.5)
		}
		if b.waterAt(up(p, -1)) && b.standable(up(p, -1)) {
			push(cur, RouteStep{Pos: up(p, -1), Move: "swim"}, 1.5)
		}
		// pillar up: jump and place a block where the feet were
		if opts.Place && !inWater && rc.support(p) && !climbable(rc.block(p)) {
			var br []cube.Pos
			if c := rc.clear(up(p, 2), &br); c >= 0 {
				pl := p
				push(cur, RouteStep{Pos: up(p, 1), Move: "pillar", Place: &pl, Break: br}, 1.5+opts.PlaceCost+c)
			}
		}
		// dig down
		if opts.Dig && !inWater {
			q := up(p, -1)
			if rc.solid(q) && rc.solid(up(q, -1)) {
				if c := rc.breakCost(q); c >= 0 {
					if k, _ := b.cell(up(q, -1)); k != cellDanger {
						push(cur, RouteStep{Pos: q, Move: "dig_down", Break: []cube.Pos{q}}, 1.5+c)
					}
				}
			}
		}
	}
	why := fmt.Sprintf("no route ends within %.1f blocks of %v", rng, goal)
	if expanded > opts.MaxNodes {
		why = fmt.Sprintf("searched %d cells without finding a route within %.1f blocks of %v", opts.MaxNodes, rng, goal)
	}
	if !opts.Dig || !opts.Place {
		why += " (dig=true / place=true let the route break and build)"
	}
	return nil, &PathError{Reason: why, Closest: best.p, ClosestDist: dist(best.p, goal)}
}

func unwindRoute(n *rnode) []RouteStep {
	var out []RouteStep
	for ; n != nil; n = n.prev {
		out = append(out, n.step)
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
}

// wallYaw is the direction to push to climb the ladder or vine at p (or above it): towards its wall.
func (b *Bot) wallYaw(p cube.Pos) float64 {
	for _, q := range []cube.Pos{p, up(p, 1)} {
		rid, ok := b.terrain.RuntimeID(q)
		if !ok {
			continue
		}
		blk, _ := world.BlockByRuntimeID(rid)
		if l, ok := blk.(block.Ladder); ok {
			return yawOfFace(l.Facing.Face().Opposite())
		}
	}
	for _, f := range []cube.Face{cube.FaceNorth, cube.FaceSouth, cube.FaceWest, cube.FaceEast} {
		if !b.passable(p.Side(f)) {
			return yawOfFace(f)
		}
	}
	return math.NaN()
}

func yawOfFace(f cube.Face) float64 {
	switch f {
	case cube.FaceSouth:
		return 0
	case cube.FaceWest:
		return 90
	case cube.FaceNorth:
		return 180
	case cube.FaceEast:
		return -90
	}
	return math.NaN()
}

// inventoryStacks lists the bot's items as dragonfly stacks (and an empty hand), for picking tools.
func (b *Bot) inventoryStacks() []item.Stack {
	out := []item.Stack{{}}
	b.mu.Lock()
	main := b.inv.main
	b.mu.Unlock()
	seen := map[string]bool{}
	for _, it := range main {
		if it.Stack.Count == 0 {
			continue
		}
		name := b.items.name(it.Stack.NetworkID)
		if seen[name] {
			continue
		}
		seen[name] = true
		if st := b.stackOf(it); !st.Empty() {
			if _, ok := st.Item().(item.Tool); ok {
				out = append(out, st)
			}
		}
	}
	return out
}

// HoldBestTool takes the inventory item that breaks the block at pos fastest into the hand.
func (b *Bot) HoldBestTool(ctx context.Context, pos cube.Pos) error {
	rid, ok := b.terrain.RuntimeID(pos)
	if !ok {
		return nil
	}
	blk, _ := world.BlockByRuntimeID(rid)
	cur, _ := b.breakTime(blk)
	bestName, best := "", cur
	_, curHarvest := b.breakTime(blk)
	for _, st := range b.inventoryStacks() {
		if st.Empty() {
			continue
		}
		ms, harvest := b.breakTimeWith(blk, st)
		if ms < 0 {
			continue
		}
		if best < 0 || ms < best || (harvest && !curHarvest && ms <= best) {
			n, _ := st.Item().EncodeItem()
			bestName, best, curHarvest = n, ms, harvest
		}
	}
	if bestName == "" || bestName == b.HeldName() {
		return nil
	}
	return b.Hold(ctx, ShortName(bestName))
}

// RouteResult says where a route goto ended and what it did on the way.
type RouteResult struct {
	Reached bool       `json:"reached"`
	Pos     [3]float64 `json:"pos"`
	Broken  int        `json:"broken"`
	Placed  int        `json:"placed"`
	Doors   int        `json:"doors"`
	Replans int        `json:"replans"`
	TookMs  int64      `json:"took_ms"`
}

// placeItem picks the block a route places.
func (b *Bot) placeItem(opts RouteOptions) (string, int) {
	if opts.PlaceItem != "" {
		return ShortName(FullName(opts.PlaceItem)), b.Count(FullName(opts.PlaceItem))
	}
	for _, n := range []string{"cobblestone", "dirt", "netherrack", "cobbled_deepslate", "andesite", "diorite", "granite", "blackstone", "stone", "end_stone", "tuff", "oak_planks", "spruce_planks", "birch_planks"} {
		if c := b.Count(FullName(n)); c > 0 {
			return n, c
		}
	}
	return "", 0
}

// GotoRoute walks to within rng of goal with a route that may open doors, climb, and (with opts) dig,
// bridge and pillar. It replans after every world-changing step and whenever it gets stuck.
func (b *Bot) GotoRoute(ctx context.Context, goal cube.Pos, rng float64, opts RouteOptions, timeout time.Duration) (res RouteResult, err error) {
	start := time.Now()
	defer func() {
		f := b.Physics().Pos
		res.Pos = [3]float64{round2(f[0]), round2(f[1]), round2(f[2])}
		res.TookMs = time.Since(start).Milliseconds()
	}()
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	deadline := start.Add(timeout)
	defer b.Stop()
	opts.avoidPos = map[cube.Pos]bool{}
	reached := func() bool {
		here := cube.PosFromVec3(b.Physics().Pos.Add(mgl64.Vec3{0, 0.01, 0}))
		return (rng <= 0 && here == goal) || (rng > 0 && dist(here, goal) <= rng+0.3)
	}
	stuck := 0
	for res.Replans = 0; res.Replans < 300; res.Replans++ {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		if time.Now().After(deadline) {
			return res, fmt.Errorf("timed out after %v on the way to %v", timeout, goal)
		}
		if reached() {
			res.Reached = true
			return res, nil
		}
		route, err := b.FindRoute(goal, rng, opts)
		if err != nil {
			return res, err
		}
		if opts.Place {
			need := 0
			for _, s := range route {
				if s.Place != nil {
					need++
				}
			}
			if name, have := b.placeItem(opts); need > have {
				if name == "" {
					name = "placeable blocks"
				}
				return res, fmt.Errorf("the route needs %d blocks to place and the bot has %d %s (give place_item=, or place=false)", need, have, name)
			}
		}
		k := 1
		for k < len(route) && !route[k].special() {
			k++
		}
		if k > 1 {
			ok, err := b.walkSteps(ctx, route[1:k], opts.Sprint, deadline)
			if err != nil {
				return res, err
			}
			if !ok {
				if stuck++; stuck > 8 {
					return res, fmt.Errorf("kept getting stuck on the way to %v", goal)
				}
				continue
			}
		}
		if k >= len(route) {
			continue
		}
		st := route[k]
		if err := b.doStep(ctx, st, opts, &res); err != nil {
			if ctx.Err() != nil {
				return res, ctx.Err()
			}
			var be *stepError
			if errors.As(err, &be) && be.pos != nil {
				opts.avoidPos[*be.pos] = true
			}
			if stuck++; stuck > 8 {
				return res, fmt.Errorf("the route keeps failing: %w", err)
			}
			b.record(Event{Kind: KindPacket, Text: "route step failed: " + err.Error()})
			continue
		}
	}
	return res, fmt.Errorf("gave up after %d replans", res.Replans)
}

type stepError struct {
	pos *cube.Pos
	err error
}

func (e *stepError) Error() string { return e.err.Error() }

// doStep performs a world-changing step from the step before it.
func (b *Bot) doStep(ctx context.Context, st RouteStep, opts RouteOptions, res *RouteResult) error {
	if st.Door != nil {
		if _, err := b.UseBlock(ctx, *st.Door); err != nil {
			return &stepError{st.Door, fmt.Errorf("opening the door at %v: %w", *st.Door, err)}
		}
		res.Doors++
		sleepCtx(ctx, 250*time.Millisecond)
		return nil // the replan now walks through
	}
	// break from the top down, so nothing above falls on the bot first
	breaks := append([]cube.Pos(nil), st.Break...)
	sort.Slice(breaks, func(i, j int) bool { return breaks[i][1] > breaks[j][1] })
	for _, p := range breaks {
		if b.passable(p) {
			continue
		}
		if err := b.HoldBestTool(ctx, p); err != nil {
			return err
		}
		if _, err := b.Break(ctx, p, 0); err != nil {
			p := p
			return &stepError{&p, fmt.Errorf("digging %v: %w", p, err)}
		}
		res.Broken++
	}
	if st.Place == nil {
		if st.Move == "dig_down" {
			sleepCtx(ctx, 300*time.Millisecond)
			b.waitGround(ctx, 1500*time.Millisecond)
		}
		return nil // the replan walks into the dug space
	}
	name, _ := b.placeItem(opts)
	switch st.Move {
	case "pillar":
		if _, err := b.Pillar(ctx, 1, name); err != nil {
			return err
		}
	case "bridge":
		here := cube.PosFromVec3(b.Physics().Pos.Add(mgl64.Vec3{0, 0.01, 0}))
		d := st.Pos.Sub(here)
		dir := ""
		switch {
		case d[0] > 0:
			dir = "east"
		case d[0] < 0:
			dir = "west"
		case d[2] > 0:
			dir = "south"
		case d[2] < 0:
			dir = "north"
		}
		if dir == "" {
			return fmt.Errorf("bridge step from %v to %v", here, st.Pos)
		}
		r, err := b.Bridge(ctx, dir, 1, 1.5, name)
		if err != nil {
			return err
		}
		if r.Placed == 0 {
			return fmt.Errorf("the bridge did not place a block (%s)", r.Stop)
		}
	}
	res.Placed++
	return nil
}

// walkSteps follows plain steps; false = stuck.
func (b *Bot) walkSteps(ctx context.Context, steps []RouteStep, sprint bool, deadline time.Time) (bool, error) {
	pts := make([]mgl64.Vec3, 0, len(steps))
	yaws := make([]float64, 0, len(steps))
	for _, s := range steps {
		pts = append(pts, mgl64.Vec3{float64(s.Pos[0]) + 0.5, float64(s.Pos[1]), float64(s.Pos[2]) + 0.5})
		y := math.NaN()
		if s.Move == "climb" {
			y = s.yaw
		}
		yaws = append(yaws, y)
	}
	b.mu.Lock()
	b.mv.path, b.mv.pathYaw, b.mv.pathIdx, b.mv.pathSprint, b.mv.ctlOn, b.mv.sticky = pts, yaws, 0, sprint, false, false
	b.mu.Unlock()
	lastIdx, lastProgress := -1, time.Now()
	lastPos := b.Physics().Pos
	for {
		if !sleepCtx(ctx, 100*time.Millisecond) {
			return false, ctx.Err()
		}
		if b.Closed() {
			return false, fmt.Errorf("disconnected")
		}
		idx, active := b.pathProgress()
		if !active {
			return true, nil
		}
		pos := b.Physics().Pos
		if idx != lastIdx || pos.Sub(lastPos).Len() > 0.5 {
			lastIdx, lastProgress, lastPos = idx, time.Now(), pos
		}
		if time.Since(lastProgress) > 2500*time.Millisecond {
			b.Stop()
			return false, nil
		}
		if time.Now().After(deadline) {
			b.Stop()
			return false, fmt.Errorf("timed out")
		}
	}
}

// breakTimeWith is breakTime for a given item stack.
func (b *Bot) breakTimeWith(blk world.Block, st item.Stack) (int64, bool) {
	br, ok := blk.(block.Breakable)
	if !ok {
		return -1, false
	}
	info := br.BreakInfo()
	if info.Hardness < 0 {
		return -1, false
	}
	d := block.BreakDuration(blk, st, block.BreakContext{})
	t, ok := st.Item().(item.Tool)
	if !ok {
		t = item.ToolNone{}
	}
	return d.Milliseconds(), info.Harvestable(t)
}

// DescribeRoute renders a route compactly: "x,y,z move" per step.
func DescribeRoute(route []RouteStep) []string {
	out := make([]string, 0, len(route))
	for _, s := range route {
		line := fmt.Sprintf("%d,%d,%d %s", s.Pos[0], s.Pos[1], s.Pos[2], s.Move)
		for _, p := range s.Break {
			line += fmt.Sprintf(" break %d,%d,%d", p[0], p[1], p[2])
		}
		if s.Place != nil {
			line += fmt.Sprintf(" place %d,%d,%d", s.Place[0], s.Place[1], s.Place[2])
		}
		if s.Door != nil {
			line += fmt.Sprintf(" open %d,%d,%d", s.Door[0], s.Door[1], s.Door[2])
		}
		out = append(out, line)
	}
	return out
}
