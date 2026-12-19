package bot

import (
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/df-mc/dragonfly/server/block"
	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/world"
	"github.com/go-gl/mathgl/mgl32"
	"github.com/sandertv/gophertunnel/minecraft/protocol"
)

func blockPos(p protocol.BlockPos) cube.Pos { return cube.Pos{int(p[0]), int(p[1]), int(p[2])} }
func protoPos(p cube.Pos) protocol.BlockPos {
	return protocol.BlockPos{int32(p[0]), int32(p[1]), int32(p[2])}
}

// blockNameOf returns the identifier of a dragonfly runtime ID ("minecraft:oak_log").
func blockNameOf(rid uint32) string {
	b, ok := world.BlockByRuntimeID(rid)
	if !ok {
		return "minecraft:unknown"
	}
	name, _ := b.EncodeBlock()
	return name
}

// BlockInfo describes one block.
type BlockInfo struct {
	Pos        [3]int         `json:"pos"`
	Name       string         `json:"name"`
	Properties map[string]any `json:"properties,omitempty"`
	Loaded     bool           `json:"loaded"`
	Solid      bool           `json:"solid"`                // has a collision box
	Liquid     bool           `json:"liquid"`               // water or lava
	Unknown    bool           `json:"unknown"`              // the server's ID is newer than this bot's block table (treated as solid)
	BreakMs    int64          `json:"break_ms"`             // with the held item, -1 = unbreakable
	Harvest    bool           `json:"harvestable"`          // drops itself/its item with the held item
	Distance   float64        `json:"distance"`             // from the bot's eyes to the block centre
	Reachable  bool           `json:"reachable"`            // within reach and in sight: break/use work from where the bot stands
	BlockedBy  string         `json:"blocked_by,omitempty"` // within reach, but this block hides it ("name at x,y,z")
	Replacable bool           `json:"replaceable"`          // a block can be placed into it
}

// Block describes the block at pos.
func (b *Bot) Block(pos cube.Pos) BlockInfo {
	rid, loaded := b.terrain.RuntimeID(pos)
	info := BlockInfo{Pos: [3]int(pos), Loaded: loaded}
	blk, ok := world.BlockByRuntimeID(rid)
	if !ok {
		blk = block.Stone{}
	}
	name, props := blk.EncodeBlock()
	info.Name = ShortName(name)
	if len(props) > 0 {
		info.Properties = props
	}
	info.Unknown = b.terrain.IsUnknown(pos)
	if info.Unknown {
		info.Name = "unknown"
	}
	info.Solid = len(collisionBoxes(blk, pos, b.terrain)) > 0
	_, info.Liquid = blk.(world.Liquid)
	info.Replacable = replaceable(blk)
	center := mgl32.Vec3{float32(pos[0]) + 0.5, float32(pos[1]) + 0.5, float32(pos[2]) + 0.5}
	info.Distance = math.Round(float64(center.Sub(b.Eye()).Len())*100) / 100
	if info.Distance <= MaxReach+0.5 && !info.Replacable && loaded {
		if _, _, err := b.aim(pos, MaxReach); err == nil {
			info.Reachable = true
		} else if bp, n, hit := b.firstHider(pos); hit {
			info.BlockedBy = fmt.Sprintf("%s at %d,%d,%d", n, bp[0], bp[1], bp[2])
		}
	} else if info.Replacable {
		info.Reachable = info.Distance <= MaxReach+0.5
	}
	d, harvest := b.breakTime(blk)
	info.BreakMs, info.Harvest = d, harvest
	return info
}

func collisionBoxes(blk world.Block, pos cube.Pos, src world.BlockSource) []cube.BBox {
	return blk.Model().BBox(pos, src)
}

// replaceable reports whether placing a block into blk is allowed (air, liquids, grass and the like).
func replaceable(blk world.Block) bool {
	if r, ok := blk.(block.Replaceable); ok {
		return r.ReplaceableBy(block.Stone{})
	}
	switch blk.(type) {
	case block.Air, block.Water, block.Lava:
		return true
	}
	name, _ := blk.EncodeBlock()
	switch ShortName(name) {
	case "air", "short_grass", "tall_grass", "fern", "large_fern", "dead_bush", "snow_layer", "vine", "seagrass", "fire", "soul_fire", "structure_void", "light_block":
		return true
	}
	return false
}

// MaxReach is how far (eye to target) the bot interacts with blocks. A survival player reaches about
// 5 blocks in Bedrock; the bot stays a little under so the server never doubts it.
const MaxReach = 4.5

// AttackReach is the entity attack range (eye to the target's hitbox).
const AttackReach = 3.0

// Find returns the positions of loaded blocks whose name contains query (e.g. "log", "iron_ore",
// "minecraft:crafting_table"), nearest first, within radius blocks of the bot.
func (b *Bot) Find(query string, radius, limit int) []BlockInfo {
	q := ShortName(strings.ToLower(strings.TrimSpace(query)))
	if radius <= 0 {
		radius = 32
	}
	radius = min(radius, 96)
	vr := min(radius, 40) // vertical reach of the search
	if limit <= 0 {
		limit = 10
	}
	feet := cube.PosFromVec3(vec64(b.Feet()))
	exact := strings.HasPrefix(query, "=")
	q = strings.TrimPrefix(q, "=")
	names := map[uint32]bool{}
	match := func(rid uint32) bool {
		if v, ok := names[rid]; ok {
			return v
		}
		n := ShortName(blockNameOf(rid))
		ok := strings.Contains(n, q)
		if exact {
			ok = n == q
		}
		names[rid] = ok
		return ok
	}
	type hit struct {
		p cube.Pos
		d int
	}
	var hits []hit
	for dx := -radius; dx <= radius; dx++ {
		for dz := -radius; dz <= radius; dz++ {
			for dy := -vr; dy <= vr; dy++ {
				p := feet.Add(cube.Pos{dx, dy, dz})
				rid, ok := b.terrain.RuntimeID(p)
				if !ok || !match(rid) {
					continue
				}
				hits = append(hits, hit{p, dx*dx + dy*dy + dz*dz})
			}
		}
	}
	sort.Slice(hits, func(i, j int) bool { return hits[i].d < hits[j].d })
	out := []BlockInfo{}
	for i := 0; i < len(hits) && i < limit; i++ {
		out = append(out, b.Block(hits[i].p))
	}
	return out
}

// Region lists the blocks in the box from min to max (inclusive, at most 32768 blocks) as a palette of
// names and, per y layer from bottom to top, rows of palette letters: one row per z (north to south),
// one character per x (west to east). '.' is air, '?' not loaded.
type Region struct {
	Min     [3]int            `json:"min"`
	Max     [3]int            `json:"max"`
	Palette map[string]string `json:"palette"` // letter -> block name
	Layers  []RegionLayer     `json:"layers"`
	Note    string            `json:"note"`
}

type RegionLayer struct {
	Y    int      `json:"y"`
	Rows []string `json:"rows"`
}

const regionLetters = "#ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789@$%&*+=~^"

func (b *Bot) Region(lo, hi cube.Pos) (Region, error) {
	for i := 0; i < 3; i++ {
		if lo[i] > hi[i] {
			lo[i], hi[i] = hi[i], lo[i]
		}
	}
	vol := (hi[0] - lo[0] + 1) * (hi[1] - lo[1] + 1) * (hi[2] - lo[2] + 1)
	if vol > 32768 {
		return Region{}, fmt.Errorf("region has %d blocks, at most 32768", vol)
	}
	r := Region{Min: [3]int(lo), Max: [3]int(hi), Palette: map[string]string{".": "air", "?": "not loaded"},
		Note: "layers bottom to top; each row is one z from min to max (north to south), each character one x from min to max (west to east)"}
	letter := map[string]byte{}
	next := 0
	for y := lo[1]; y <= hi[1]; y++ {
		layer := RegionLayer{Y: y}
		for z := lo[2]; z <= hi[2]; z++ {
			row := make([]byte, 0, hi[0]-lo[0]+1)
			for x := lo[0]; x <= hi[0]; x++ {
				rid, ok := b.terrain.RuntimeID(cube.Pos{x, y, z})
				if !ok {
					row = append(row, '?')
					continue
				}
				n := ShortName(blockNameOf(rid))
				if n == "air" {
					row = append(row, '.')
					continue
				}
				c, ok := letter[n]
				if !ok {
					if next < len(regionLetters) {
						c = regionLetters[next]
						next++
					} else {
						c = '!'
					}
					letter[n] = c
					if c != '!' {
						r.Palette[string(c)] = n
					} else {
						r.Palette["!"] = "other blocks (too many kinds)"
					}
				}
				row = append(row, c)
			}
			layer.Rows = append(layer.Rows, string(row))
		}
		r.Layers = append(r.Layers, layer)
	}
	return r, nil
}

// Surface is a top-down map around the bot: for each column the highest non-air block at or below
// the bot's head + up. Rows are z (north to south), columns x (west to east); the bot is at the centre.
type Surface struct {
	Center  [3]int            `json:"center"`
	Radius  int               `json:"radius"`
	Rows    []string          `json:"rows"`
	Heights []string          `json:"heights"` // per row, space-separated height of the top block relative to the bot's feet ("?" not loaded)
	Palette map[string]string `json:"palette"`
}

func (b *Bot) Surface(radius, up int) Surface {
	if radius <= 0 || radius > 32 {
		radius = 8
	}
	if up <= 0 {
		up = 8
	}
	c := cube.PosFromVec3(vec64(b.Feet()))
	s := Surface{Center: [3]int(c), Radius: radius, Palette: map[string]string{"@": "the bot", "?": "not loaded", " ": "nothing found"}}
	letter := map[string]byte{}
	next := 0
	for z := c[2] - radius; z <= c[2]+radius; z++ {
		row := make([]byte, 0, 2*radius+1)
		hs := make([]string, 0, 2*radius+1)
		for x := c[0] - radius; x <= c[0]+radius; x++ {
			if x == c[0] && z == c[2] {
				row = append(row, '@')
				hs = append(hs, "0")
				continue
			}
			ch, h := byte('?'), -999
			for y := c[1] + up; y >= c[1]-32; y-- {
				rid, ok := b.terrain.RuntimeID(cube.Pos{x, y, z})
				if !ok {
					continue
				}
				ch = ' '
				n := ShortName(blockNameOf(rid))
				if n == "air" {
					continue
				}
				l, ok := letter[n]
				if !ok {
					l = '!'
					if next < len(regionLetters) {
						l = regionLetters[next]
						next++
					}
					letter[n] = l
					s.Palette[string(l)] = n
				}
				ch, h = l, y
				break
			}
			row = append(row, ch)
			if h == -999 {
				hs = append(hs, "?")
			} else {
				hs = append(hs, fmt.Sprintf("%+d", h-c[1]+1))
			}
		}
		s.Rows = append(s.Rows, string(row))
		s.Heights = append(s.Heights, strings.Join(hs, " "))
	}
	return s
}

var enchantNames = map[int]string{
	0: "protection", 1: "fire_protection", 2: "feather_falling", 3: "blast_protection", 4: "projectile_protection", 5: "thorns",
	6: "respiration", 7: "depth_strider", 8: "aqua_affinity", 9: "sharpness", 10: "smite", 11: "bane_of_arthropods", 12: "knockback",
	13: "fire_aspect", 14: "looting", 15: "efficiency", 16: "silk_touch", 17: "unbreaking", 18: "fortune", 19: "power", 20: "punch",
	21: "flame", 22: "infinity", 23: "luck_of_the_sea", 24: "lure", 25: "frost_walker", 26: "mending", 27: "binding", 28: "vanishing",
	29: "impaling", 30: "riptide", 31: "loyalty", 32: "channeling", 33: "multishot", 34: "piercing", 35: "quick_charge", 36: "soul_speed",
	37: "swift_sneak", 38: "wind_burst", 39: "density", 40: "breach",
}

func enchantName(id int) string {
	if n, ok := enchantNames[id]; ok {
		return n
	}
	return fmt.Sprintf("enchant_%d", id)
}
