package bot

import (
	"fmt"
	"sort"

	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/world"
	"github.com/go-gl/mathgl/mgl32"
	"github.com/go-gl/mathgl/mgl64"
)

// obstacle returns the first block (other than the ones in skip) whose collision box lies on the
// straight line from a to b: what a player's crosshair would hit first. Like the vanilla client, the bot
// cannot mine, use or attack through walls; the server does not check this, so the bot does.
func (b *Bot) obstacle(from, to mgl32.Vec3, skip ...cube.Pos) (cube.Pos, string, bool) {
	d := to.Sub(from)
	n := int(d.Len()/0.05) + 1
	for i := 1; i < n; i++ { // the end point itself lies on the target's face, so it is left out
		p := from.Add(d.Mul(float32(i) / float32(n)))
		bp := cube.PosFromVec3(mgl64.Vec3{float64(p[0]), float64(p[1]), float64(p[2])})
		skipped := false
		for _, s := range skip {
			if bp == s {
				skipped = true
				break
			}
		}
		if skipped {
			continue
		}
		rid, ok := b.terrain.RuntimeID(bp)
		if !ok {
			continue
		}
		blk, _ := world.BlockByRuntimeID(rid)
		hit := false
		for _, bb := range collisionBoxes(blk, bp, b.terrain) {
			if bb.Translate(bp.Vec3()).Grow(0.001).Vec3Within(mgl64.Vec3{float64(p[0]), float64(p[1]), float64(p[2])}) {
				hit = true
				break
			}
		}
		if hit {
			return bp, ShortName(blockNameOf(rid)), true
		}
	}
	return cube.Pos{}, "", false
}

// aim picks a point on target's surface the bot can see and reach: the face centres first, nearest first,
// then points near their corners. It reports the nearest block in the way when every point is hidden.
func (b *Bot) aim(target cube.Pos, reach float64) (cube.Face, mgl32.Vec3, error) {
	eye := b.Eye()
	type cand struct {
		f  cube.Face
		pt mgl32.Vec3
		d  float32
	}
	var cands []cand
	for _, f := range cube.Faces() {
		c := facePoint(target, f)
		// points on the face: centre and four inset corners
		pts := []mgl32.Vec3{c}
		var u, v mgl32.Vec3
		switch f.Axis() {
		case cube.Y:
			u, v = mgl32.Vec3{0.35, 0, 0}, mgl32.Vec3{0, 0, 0.35}
		case cube.X:
			u, v = mgl32.Vec3{0, 0.35, 0}, mgl32.Vec3{0, 0, 0.35}
		default:
			u, v = mgl32.Vec3{0.35, 0, 0}, mgl32.Vec3{0, 0.35, 0}
		}
		pts = append(pts, c.Add(u).Add(v), c.Add(u).Sub(v), c.Sub(u).Add(v), c.Sub(u).Sub(v))
		for i, p := range pts {
			// a face is only visible from its own side
			n := cube.Pos{}.Side(f)
			if eye.Sub(p).Dot(mgl32.Vec3{float32(n[0]), float32(n[1]), float32(n[2])}) <= 0 {
				continue
			}
			cands = append(cands, cand{f, p, p.Sub(eye).Len() + float32(i)*0.01})
		}
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].d < cands[j].d })
	var blocker string
	var blockerPos cube.Pos
	inReach := false
	for _, c := range cands {
		if float64(c.pt.Sub(eye).Len()) > reach {
			continue
		}
		inReach = true
		if bp, name, hit := b.obstacle(eye, c.pt, target); hit {
			if blocker == "" {
				blocker, blockerPos = name, bp
			}
			continue
		}
		return c.f, c.pt, nil
	}
	if !inReach {
		return 0, mgl32.Vec3{}, fmt.Errorf("block %v is out of reach (%.1f): walk closer first (goto with range)", target, reach)
	}
	return 0, mgl32.Vec3{}, fmt.Errorf("%v cannot be seen from here: %s at %v is in the way (mine that first or move)", target, blocker, blockerPos)
}

// firstHider is the block in the way of the nearest face centre of target.
func (b *Bot) firstHider(target cube.Pos) (cube.Pos, string, bool) {
	eye := b.Eye()
	best := float32(1e9)
	var bp cube.Pos
	var name string
	found := false
	for _, f := range cube.Faces() {
		p := facePoint(target, f)
		if d := p.Sub(eye).Len(); d < best {
			if q, n, hit := b.obstacle(eye, p, target); hit {
				best, bp, name, found = d, q, n, true
			}
		}
	}
	return bp, name, found
}
