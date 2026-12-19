package bot

import (
	"container/heap"
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/df-mc/dragonfly/server/block"
	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/world"
)

// The pathfinder walks, jumps up one block, drops down at most three, swims, and never breaks or
// places blocks: to get through walls or up cliffs the caller mines or builds itself.

type cellKind int

const (
	cellBlocked cellKind = iota
	cellPassable
	cellDanger // hurts or traps: lava, fire, cactus, magma, berry bushes, powder snow, cobwebs
)

func (b *Bot) cell(p cube.Pos) (cellKind, world.Block) {
	rid, ok := b.terrain.RuntimeID(p)
	if !ok {
		return cellBlocked, nil
	}
	blk, _ := world.BlockByRuntimeID(rid)
	switch blk.(type) {
	case block.Lava, block.Fire, block.Cactus, block.Cobweb:
		return cellDanger, blk
	}
	name, _ := blk.EncodeBlock()
	switch ShortName(name) {
	case "lava", "flowing_lava", "fire", "soul_fire", "cactus", "magma", "sweet_berry_bush", "powder_snow", "web", "cobweb", "wither_rose", "campfire", "soul_campfire":
		return cellDanger, blk
	}
	if b.terrain.IsUnknown(p) {
		return cellBlocked, blk
	}
	for _, bb := range collisionBoxes(blk, p, b.terrain) {
		if bb.Max()[1]-bb.Min()[1] > 0.2 || bb.Max()[1] > 0.2 {
			return cellBlocked, blk
		}
	}
	return cellPassable, blk
}

func (b *Bot) passable(p cube.Pos) bool {
	k, _ := b.cell(p)
	return k == cellPassable
}

func isWater(blk world.Block) bool {
	_, ok := blk.(block.Water)
	return ok
}

// support reports whether a player can stand with its feet in p (on top of p-1, or swimming in p).
func (b *Bot) support(p cube.Pos) bool {
	_, at := b.cell(p)
	if at != nil && (isWater(at) || climbable(at)) {
		return true
	}
	below := p.Sub(cube.Pos{0, 1, 0})
	k, blk := b.cell(below)
	if blk == nil || k == cellDanger {
		return false
	}
	if k == cellBlocked {
		// fences and walls are 1.5 high: standing on them puts the feet above p
		for _, bb := range collisionBoxes(blk, below, b.terrain) {
			if bb.Max()[1] > 1.01 {
				return false
			}
		}
		return true
	}
	return isWater(blk)
}

func (b *Bot) standable(p cube.Pos) bool {
	return b.passable(p) && b.passable(p.Add(cube.Pos{0, 1, 0})) && b.support(p)
}

type node struct {
	p    cube.Pos
	g, f float64
	prev *node
	i    int
}

type nodeHeap []*node

func (h nodeHeap) Len() int            { return len(h) }
func (h nodeHeap) Less(i, j int) bool  { return h[i].f < h[j].f }
func (h nodeHeap) Swap(i, j int)       { h[i], h[j] = h[j], h[i]; h[i].i = i; h[j].i = j }
func (h *nodeHeap) Push(x any)         { n := x.(*node); n.i = len(*h); *h = append(*h, n) }
func (h *nodeHeap) Pop() any           { old := *h; n := old[len(old)-1]; *h = old[:len(old)-1]; return n }
func dist(a, b cube.Pos) float64       { return a.Vec3().Sub(b.Vec3()).Len() }
func horiz(a, b cube.Pos) float64      { return math.Hypot(float64(a[0]-b[0]), float64(a[2]-b[2])) }
func up(p cube.Pos, n int) cube.Pos    { return p.Add(cube.Pos{0, n, 0}) }
func (b *Bot) waterAt(p cube.Pos) bool { _, blk := b.cell(p); return blk != nil && isWater(blk) }

// FindPath searches a walkable path from the bot's feet to a cell within rng blocks of goal
// (rng 0 = exactly goal). maxNodes bounds the search.
func (b *Bot) FindPath(goal cube.Pos, rng float64, maxNodes int) ([]cube.Pos, error) {
	start := cube.PosFromVec3(b.Physics().Pos)
	if !b.terrain.Loaded(goal) {
		return nil, fmt.Errorf("the goal %v is not loaded (too far away: the bot sees about 8 chunks); walk towards it in steps", goal)
	}
	if maxNodes <= 0 {
		maxNodes = 40000
	}
	if !b.standable(start) {
		// standing on a slab edge, in a hole, mid-jump: start from the best neighbour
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
	open := &nodeHeap{}
	nodes := map[cube.Pos]*node{}
	closed := map[cube.Pos]bool{}
	s := &node{p: start, f: dist(start, goal)}
	nodes[start] = s
	heap.Push(open, s)
	best := s
	expanded := 0
	dirs := []cube.Pos{{1, 0, 0}, {-1, 0, 0}, {0, 0, 1}, {0, 0, -1}}
	diag := []cube.Pos{{1, 0, 1}, {1, 0, -1}, {-1, 0, 1}, {-1, 0, -1}}
	push := func(cur *node, p cube.Pos, cost float64) {
		if closed[p] {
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
			n = &node{p: p}
			nodes[p] = n
		}
		n.g, n.f, n.prev = g, g+dist(p, goal)*1.1, cur
		if ok && n.i >= 0 && n.i < open.Len() && (*open)[n.i] == n {
			heap.Fix(open, n.i)
		} else {
			heap.Push(open, n)
		}
	}
	for open.Len() > 0 {
		cur := heap.Pop(open).(*node)
		cur.i = -1
		if closed[cur.p] {
			continue
		}
		closed[cur.p] = true
		if dist(cur.p, goal) < dist(best.p, goal) {
			best = cur
		}
		if done(cur.p) {
			return b.unwind(cur), nil
		}
		expanded++
		if expanded > maxNodes {
			break
		}
		p := cur.p
		for _, d := range dirs {
			t := p.Add(d)
			switch {
			case b.standable(t):
				push(cur, t, 1)
			case b.standable(up(t, 1)) && b.passable(up(p, 2)):
				push(cur, up(t, 1), 2.2) // jump up one block
			case b.passable(t) && b.passable(up(t, 1)):
				for drop := 1; drop <= 3; drop++ {
					q := up(t, -drop)
					if !b.passable(q) {
						break
					}
					if b.standable(q) {
						push(cur, q, 1.2+0.6*float64(drop))
						break
					}
				}
			}
		}
		for _, d := range diag {
			t := p.Add(d)
			a, c := p.Add(cube.Pos{d[0], 0, 0}), p.Add(cube.Pos{0, 0, d[2]})
			if b.standable(t) && b.passable(a) && b.passable(up(a, 1)) && b.passable(c) && b.passable(up(c, 1)) {
				push(cur, t, 1.42)
			}
		}
		// swim straight up / sink in water
		if b.waterAt(p) && b.standable(up(p, 1)) {
			push(cur, up(p, 1), 1.5)
		}
		if b.waterAt(up(p, -1)) && b.standable(up(p, -1)) {
			push(cur, up(p, -1), 1.5)
		}
	}
	why := fmt.Sprintf("no walkable path ends within %.1f blocks of %v", rng, goal)
	if expanded > maxNodes {
		why = fmt.Sprintf("searched %d cells without finding a standing spot within %.1f blocks of %v", maxNodes, rng, goal)
	}
	return nil, &PathError{Reason: why, Closest: best.p, ClosestDist: dist(best.p, goal)}
}

// PathError is returned when no path reaches the goal; Closest is the nearest reachable cell.
type PathError struct {
	Reason      string
	Closest     cube.Pos
	ClosestDist float64
}

func (e *PathError) Error() string {
	return fmt.Sprintf("%s; the closest reachable standing spot is %v, %.1f blocks from the goal (try a larger range, go there, or mine/build a way)", e.Reason, e.Closest, e.ClosestDist)
}

func (b *Bot) unwind(n *node) []cube.Pos {
	var out []cube.Pos
	for ; n != nil; n = n.prev {
		out = append(out, n.p)
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
}

// GotoResult says where a goto ended.
type GotoResult struct {
	Reached bool       `json:"reached"`
	Pos     [3]float64 `json:"pos"`
	Steps   int        `json:"steps"`
	Replans int        `json:"replans"`
	TookMs  int64      `json:"took_ms"`
}

// Goto walks to within rng blocks of goal (rng 0 = onto the goal block): a route that opens doors and
// climbs but neither digs nor builds (GotoRoute for that), replanning when it gets stuck.
func (b *Bot) Goto(ctx context.Context, goal cube.Pos, rng float64, sprint bool, timeout time.Duration) (GotoResult, error) {
	r, err := b.GotoRoute(ctx, goal, rng, RouteOptions{Sprint: sprint}, timeout)
	return GotoResult{Reached: r.Reached, Pos: r.Pos, Replans: r.Replans, TookMs: r.TookMs}, err
}

// DescribePath renders a path compactly for the API.
func DescribePath(path []cube.Pos) string {
	parts := make([]string, 0, len(path))
	for _, p := range path {
		parts = append(parts, fmt.Sprintf("%d,%d,%d", p[0], p[1], p[2]))
	}
	return strings.Join(parts, " ")
}
