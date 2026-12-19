package bot

import (
	"bytes"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/df-mc/dragonfly/server/block"
	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/world"
	_ "github.com/df-mc/dragonfly/server/world/biome" // registers the biomes for BiomeByID
	"github.com/df-mc/dragonfly/server/world/chunk"
	"github.com/sandertv/gophertunnel/minecraft/nbt"
	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"

	"github.com/SuperProgrammingMaster/lodestar/internal/terrain"
)

// Observation beyond blocks and entities: biomes (from the chunk payloads), block entities (signs,
// banners, beds, spawners: the NBT the server sends with chunks and in BlockActorData), weather (level
// events), an estimate of light levels, and block-change events for a watched area.

// WatchConfig selects which block changes become events of kind "block".
type WatchConfig struct {
	Radius  int      `json:"radius"`           // around the bot (0 = off)
	Blocks  []string `json:"blocks,omitempty"` // only changes from or to these (empty = any)
	States  bool     `json:"states"`           // also changes of state only (crops growing, doors opening)
	Liquids bool     `json:"liquids"`          // also flowing water and lava
	MaxRate int      `json:"max_per_s"`        // at most this many events a second (default 20)
	dropped int
}

type obsState struct {
	mu      sync.Mutex
	biomes  map[[2]int32]*chunk.Chunk
	bents   map[cube.Pos]map[string]any
	rain    bool
	thunder bool
	watch   WatchConfig
	rateAt  time.Time
	rateN   int
}

func dimRange(dim int32) cube.Range {
	switch dim {
	case 1:
		return cube.Range{0, 127}
	case 2:
		return cube.Range{0, 255}
	}
	return cube.Range{-64, 319}
}

// chunkExtras reads what follows the sub-chunks of a LevelChunk payload: biomes, the border-block byte and
// block-entity NBT.
func (b *Bot) chunkExtras(cx, cz int32, rest []byte) {
	buf := bytes.NewBuffer(rest)
	c, err := chunk.NetworkDecodeBuffer(terrain.Registry(), buf, 0, dimRange(b.dimension()))
	if err != nil {
		return
	}
	b.obs.mu.Lock()
	if b.obs.biomes == nil {
		b.obs.biomes = map[[2]int32]*chunk.Chunk{}
	}
	b.obs.biomes[[2]int32{cx, cz}] = c
	b.obs.mu.Unlock()
	if n, err := buf.ReadByte(); err == nil {
		buf.Next(int(n)) // border blocks (education edition)
		b.blockEntities(buf.Bytes())
	}
}

// blockEntities stores a run of network NBT compounds, one per block entity.
func (b *Bot) blockEntities(data []byte) {
	if len(data) == 0 {
		return
	}
	dec := nbt.NewDecoderWithEncoding(bytes.NewBuffer(data), nbt.NetworkLittleEndian)
	for i := 0; i < 4096; i++ {
		var m map[string]any
		if err := dec.Decode(&m); err != nil {
			return
		}
		b.setBlockEntity(m)
	}
}

func (b *Bot) setBlockEntity(m map[string]any) {
	x, ok1 := m["x"].(int32)
	y, ok2 := m["y"].(int32)
	z, ok3 := m["z"].(int32)
	if !ok1 || !ok2 || !ok3 {
		return
	}
	b.obs.mu.Lock()
	if b.obs.bents == nil {
		b.obs.bents = map[cube.Pos]map[string]any{}
	}
	b.obs.bents[cube.Pos{int(x), int(y), int(z)}] = m
	b.obs.mu.Unlock()
}

// observePacket handles the packets that only feed observation. It does not consume them.
func (b *Bot) observePacket(pk packet.Packet) {
	switch p := pk.(type) {
	case *packet.BlockActorData:
		m := p.NBTData
		if m == nil {
			return
		}
		m["x"], m["y"], m["z"] = p.Position[0], p.Position[1], p.Position[2]
		b.setBlockEntity(m)
	case *packet.LevelEvent:
		var text string
		b.obs.mu.Lock()
		switch p.EventType {
		case packet.LevelEventStartRaining:
			b.obs.rain, text = true, "rain"
		case packet.LevelEventStopRaining:
			b.obs.rain, text = false, "rain stopped"
		case packet.LevelEventStartThunderstorm:
			b.obs.thunder, text = true, "thunder"
		case packet.LevelEventStopThunderstorm:
			b.obs.thunder, text = false, "thunder stopped"
		}
		b.obs.mu.Unlock()
		if text != "" {
			b.record(Event{Kind: KindWeather, Text: text})
		}
	}
}

// Weather is "clear", "rain" or "thunder" as the server last announced (clear until it says otherwise).
func (b *Bot) Weather() string {
	b.obs.mu.Lock()
	defer b.obs.mu.Unlock()
	switch {
	case b.obs.thunder:
		return "thunder"
	case b.obs.rain:
		return "rain"
	}
	return "clear"
}

// Biome names the biome at pos ("" when its chunk has not arrived).
func (b *Bot) Biome(pos cube.Pos) string {
	b.obs.mu.Lock()
	c := b.obs.biomes[[2]int32{int32(pos[0] >> 4), int32(pos[2] >> 4)}]
	b.obs.mu.Unlock()
	if c == nil {
		return ""
	}
	r := c.Range()
	if pos[1] < r[0] || pos[1] > r[1] {
		return ""
	}
	id := c.Biome(uint8(pos[0]&15), int16(pos[1]), uint8(pos[2]&15))
	if bi, ok := world.BiomeByID(int(id)); ok {
		return bi.String()
	}
	return fmt.Sprintf("biome_%d", id)
}

// BlockEntity is the NBT the server sent for the block at pos (nil = none).
func (b *Bot) BlockEntity(pos cube.Pos) map[string]any {
	b.obs.mu.Lock()
	defer b.obs.mu.Unlock()
	return b.obs.bents[pos]
}

// BlockEntityView is a block entity for the API: its id, a readable summary and the raw NBT.
type BlockEntityView struct {
	Pos      [3]int         `json:"pos"`
	ID       string         `json:"id"`
	Block    string         `json:"block"`
	Distance float64        `json:"distance"`
	Text     string         `json:"text,omitempty"` // sign text (front, then back)
	Summary  string         `json:"summary,omitempty"`
	NBT      map[string]any `json:"nbt,omitempty"`
}

func (b *Bot) viewBlockEntity(pos cube.Pos, m map[string]any, raw bool) BlockEntityView {
	f := b.Feet()
	v := BlockEntityView{Pos: [3]int(pos), Block: b.Block(pos).Name,
		Distance: math.Round(float64(mgl32Dist(f, pos))*10) / 10}
	v.ID, _ = m["id"].(string)
	for _, side := range []string{"FrontText", "BackText"} {
		if t, ok := m[side].(map[string]any); ok {
			if s, _ := t["Text"].(string); strings.TrimSpace(s) != "" {
				if v.Text != "" {
					v.Text += " | "
				}
				v.Text += strings.ReplaceAll(s, "\n", " / ")
			}
		}
	}
	if s, ok := m["Text"].(string); ok && v.Text == "" {
		v.Text = s
	}
	switch {
	case m["EntityIdentifier"] != nil:
		v.Summary = fmt.Sprint("spawner of ", ShortName(fmt.Sprint(m["EntityIdentifier"])))
	case m["Patterns"] != nil:
		v.Summary = fmt.Sprintf("banner, %d patterns", lenOf(m["Patterns"]))
	case m["Items"] != nil:
		v.Summary = fmt.Sprintf("%d item stacks", lenOf(m["Items"]))
	case m["CustomName"] != nil:
		v.Summary = fmt.Sprint("named ", m["CustomName"])
	}
	if raw {
		v.NBT = m
	}
	return v
}

func lenOf(v any) int {
	if l, ok := v.([]any); ok {
		return len(l)
	}
	return 0
}

func mgl32Dist(f [3]float32, p cube.Pos) float32 {
	dx, dy, dz := float32(p[0])+0.5-f[0], float32(p[1])+0.5-f[1], float32(p[2])+0.5-f[2]
	return float32(math.Sqrt(float64(dx*dx + dy*dy + dz*dz)))
}

// BlockEntities lists the block entities within radius whose id or block name contains kind ("" = all).
func (b *Bot) BlockEntities(radius float64, kind string, raw bool) []BlockEntityView {
	f := b.Feet()
	b.obs.mu.Lock()
	type kv struct {
		p cube.Pos
		m map[string]any
	}
	var list []kv
	for p, m := range b.obs.bents {
		if float64(mgl32Dist(f, p)) <= radius {
			list = append(list, kv{p, m})
		}
	}
	b.obs.mu.Unlock()
	kind = strings.ToLower(kind)
	out := []BlockEntityView{}
	for _, e := range list {
		v := b.viewBlockEntity(e.p, e.m, raw)
		if kind != "" && !strings.Contains(strings.ToLower(v.ID), kind) && !strings.Contains(v.Block, kind) {
			continue
		}
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Distance < out[j].Distance })
	return out
}

// SetWatch changes the block-change subscription.
func (b *Bot) SetWatch(w WatchConfig) WatchConfig {
	w.Radius = max(0, min(w.Radius, 64))
	if w.MaxRate <= 0 {
		w.MaxRate = 20
	}
	b.obs.mu.Lock()
	b.obs.watch = w
	b.obs.mu.Unlock()
	return w
}

// Watch is the current block-change subscription.
func (b *Bot) Watch() WatchConfig {
	b.obs.mu.Lock()
	defer b.obs.mu.Unlock()
	return b.obs.watch
}

// blockChanged reports a block change at pos (old and new runtime IDs) if the watch wants it. It also drops
// a block entity whose block is gone.
func (b *Bot) blockChanged(pos cube.Pos, oldRID, newRID uint32) {
	if oldRID == newRID {
		return
	}
	oldName, newName := ShortName(blockNameOf(oldRID)), ShortName(blockNameOf(newRID))
	b.obs.mu.Lock()
	if _, ok := b.obs.bents[pos]; ok && oldName != newName {
		delete(b.obs.bents, pos)
	}
	w := b.obs.watch
	b.obs.mu.Unlock()
	if w.Radius <= 0 {
		return
	}
	if !w.States && oldName == newName {
		return
	}
	liquid := func(n string) bool { return strings.Contains(n, "water") || strings.Contains(n, "lava") }
	if !w.Liquids && (liquid(oldName) || liquid(newName)) {
		return
	}
	if len(w.Blocks) > 0 && !nameMatches(oldName, w.Blocks) && !nameMatches(newName, w.Blocks) {
		return
	}
	if float64(mgl32Dist(b.Feet(), pos)) > float64(w.Radius) {
		return
	}
	b.obs.mu.Lock()
	now := time.Now()
	if now.Sub(b.obs.rateAt) > time.Second {
		b.obs.rateAt, b.obs.rateN = now, 0
	}
	b.obs.rateN++
	over := b.obs.rateN > w.MaxRate
	if over {
		b.obs.watch.dropped++
	}
	b.obs.mu.Unlock()
	if over {
		return
	}
	text := oldName + " -> " + newName
	if oldName == newName {
		text = newName + " changed state"
	}
	b.record(Event{Kind: KindBlock, Text: text, Pos: [3]float32{float32(pos[0]), float32(pos[1]), float32(pos[2])}})
}

// evictObs drops biomes and block entities far from the chunk cx, cz.
func (b *Bot) evictObs(cx, cz, radius int32) {
	b.obs.mu.Lock()
	defer b.obs.mu.Unlock()
	for k := range b.obs.biomes {
		if abs32(k[0]-cx) > radius || abs32(k[1]-cz) > radius {
			delete(b.obs.biomes, k)
		}
	}
	for p := range b.obs.bents {
		if abs32(int32(p[0]>>4)-cx) > radius || abs32(int32(p[2]>>4)-cz) > radius {
			delete(b.obs.bents, p)
		}
	}
}

func (b *Bot) clearObs() {
	b.obs.mu.Lock()
	b.obs.biomes, b.obs.bents = nil, nil
	b.obs.mu.Unlock()
}

func abs32(v int32) int32 {
	if v < 0 {
		return -v
	}
	return v
}

// ---- light -----------------------------------------------------------------------------------------

// Light is an estimate of the light at a block: the client computes light itself, so the bot does the
// same from the blocks it knows (emitters and how much each block lets through).
type Light struct {
	Pos        [3]int `json:"pos"`
	Block      int    `json:"block_light"` // from torches, lava, glowstone, ...
	Sky        int    `json:"sky_light"`   // from the sky, before night darkening
	Effective  int    `json:"light"`       // what the F3 "light" would say now: max(block, sky - night)
	CanSpawn   bool   `json:"monsters_can_spawn"`
	Standable  bool   `json:"standable"`
	Estimation string `json:"note,omitempty"`
}

// lightField computes block and sky light in a box around c.
type lightField struct {
	lo, hi   cube.Pos
	nx, ny   int
	sky, blk []int8
}

func (f *lightField) idx(p cube.Pos) int {
	return ((p[0]-f.lo[0])*f.ny+(p[1]-f.lo[1]))*(f.hi[2]-f.lo[2]+1) + (p[2] - f.lo[2])
}

func (f *lightField) in(p cube.Pos) bool {
	return p[0] >= f.lo[0] && p[1] >= f.lo[1] && p[2] >= f.lo[2] && p[0] <= f.hi[0] && p[1] <= f.hi[1] && p[2] <= f.hi[2]
}

func lightFilter(blk world.Block) int {
	if blk == nil {
		return 0 // not sent: BDS leaves out the empty sub-chunks above the terrain
	}
	if d, ok := blk.(block.LightDiffuser); ok {
		return int(d.LightDiffusionLevel())
	}
	return 15
}

func lightEmission(blk world.Block) int {
	if e, ok := blk.(block.LightEmitter); ok {
		return int(e.LightEmissionLevel())
	}
	return 0
}

func (b *Bot) blockAt(p cube.Pos) world.Block {
	rid, ok := b.terrain.RuntimeID(p)
	if !ok {
		return nil
	}
	blk, _ := world.BlockByRuntimeID(rid)
	return blk
}

func (b *Bot) computeLight(c cube.Pos, r int) *lightField {
	rg := dimRange(b.dimension())
	lo := cube.Pos{c[0] - r, max(c[1]-r, rg[0]), c[2] - r}
	hi := cube.Pos{c[0] + r, min(c[1]+r, rg[1]), c[2] + r}
	f := &lightField{lo: lo, hi: hi, nx: hi[0] - lo[0] + 1, ny: hi[1] - lo[1] + 1}
	n := f.nx * f.ny * (hi[2] - lo[2] + 1)
	f.sky, f.blk = make([]int8, n), make([]int8, n)
	filter := make([]int8, n)
	var skyQ, blkQ []cube.Pos
	overworld := b.dimension() == 0
	for x := lo[0]; x <= hi[0]; x++ {
		for z := lo[2]; z <= hi[2]; z++ {
			// sky light coming in at the top of the box
			v := 0
			if overworld {
				v = 15
				for y := rg[1]; y > hi[1] && v > 0; y-- {
					p := cube.Pos{x, y, z}
					if !b.terrain.Loaded(p) {
						continue // above the loaded sub-chunks: open air
					}
					v -= lightFilter(b.blockAt(p))
				}
				v = max(v, 0)
			}
			for y := hi[1]; y >= lo[1]; y-- {
				p := cube.Pos{x, y, z}
				blk := b.blockAt(p)
				fl := lightFilter(blk)
				i := f.idx(p)
				filter[i] = int8(fl)
				v = max(0, v-fl)
				if v > 0 {
					f.sky[i] = int8(v)
					skyQ = append(skyQ, p)
				}
				if e := lightEmission(blk); e > 0 {
					f.blk[i] = int8(e)
					blkQ = append(blkQ, p)
				}
			}
		}
	}
	spread := func(vals []int8, queue []cube.Pos) {
		for len(queue) > 0 {
			p := queue[0]
			queue = queue[1:]
			v := vals[f.idx(p)]
			for _, fc := range cube.Faces() {
				nb := p.Side(fc)
				if !f.in(nb) {
					continue
				}
				j := f.idx(nb)
				nv := v - 1 - filter[j]
				if nv > vals[j] {
					vals[j] = nv
					queue = append(queue, nb)
				}
			}
		}
	}
	spread(f.sky, skyQ)
	spread(f.blk, blkQ)
	return f
}

// nightDarkening is how much the sky light drops at this time of day (0 by day, 11 at night).
func nightDarkening(t int32) int {
	t %= 24000
	switch {
	case t >= 13670 && t <= 22330:
		return 11
	case t > 12040 && t < 13670:
		return int(float64(t-12040) / (13670 - 12040) * 11)
	case t > 22330 && t < 23960:
		return int(float64(23960-t) / (23960 - 22330) * 11)
	}
	return 0
}

func (b *Bot) lightOf(f *lightField, p cube.Pos, dark int) Light {
	i := f.idx(p)
	l := Light{Pos: [3]int(p), Block: int(f.blk[i]), Sky: int(f.sky[i])}
	l.Effective = max(l.Block, l.Sky-dark)
	l.Standable = b.standable(p)
	// Bedrock: most monsters need block light 0 and an overall light of 7 or less, on a solid top
	l.CanSpawn = l.Standable && l.Block == 0 && l.Effective <= 7 && !b.waterAt(p)
	return l
}

// LightAt estimates the light at pos.
func (b *Bot) LightAt(pos cube.Pos) Light {
	f := b.computeLight(pos, 15)
	b.mu.Lock()
	t := b.dayTimeLocked()
	b.mu.Unlock()
	l := b.lightOf(f, pos, nightDarkening(t))
	l.Estimation = "computed by the bot from the blocks it knows; the game may differ by a level or two"
	return l
}

// DarkSpots lists standable cells within radius where monsters could spawn now (or at night with
// atNight), nearest first.
func (b *Bot) DarkSpots(radius int, atNight bool, limit int) []Light {
	radius = max(1, min(radius, 16))
	feet := cube.PosFromVec3(vec64(b.Feet()))
	f := b.computeLight(feet, radius+14)
	b.mu.Lock()
	t := b.dayTimeLocked()
	b.mu.Unlock()
	dark := nightDarkening(t)
	if atNight {
		dark = 11
	}
	var out []Light
	for x := -radius; x <= radius; x++ {
		for y := -radius; y <= radius; y++ {
			for z := -radius; z <= radius; z++ {
				p := feet.Add(cube.Pos{x, y, z})
				if !f.in(p) || x*x+y*y+z*z > radius*radius || !b.terrain.Loaded(p) {
					continue
				}
				if l := b.lightOf(f, p, dark); l.CanSpawn {
					out = append(out, l)
				}
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		di := dist(cube.Pos(out[i].Pos), feet)
		dj := dist(cube.Pos(out[j].Pos), feet)
		return di < dj
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

// ActorFacts are what the metadata and attributes say about an entity, for the API.
type ActorFacts struct {
	Health      float32 `json:"health,omitempty"`
	MaxHealth   float32 `json:"max_health,omitempty"`
	Hostile     bool    `json:"hostile,omitempty"`
	Baby        bool    `json:"baby,omitempty"`
	Tamed       bool    `json:"tamed,omitempty"`
	Owner       string  `json:"owner,omitempty"` // a player name, "you", or a unique id
	Sitting     bool    `json:"sitting,omitempty"`
	Angry       bool    `json:"angry,omitempty"`
	Sheared     bool    `json:"sheared,omitempty"`
	Saddled     bool    `json:"saddled,omitempty"`
	Chested     bool    `json:"chested,omitempty"`
	Charged     bool    `json:"charged,omitempty"` // a creeper about to explode / a powered creeper
	OnFire      bool    `json:"on_fire,omitempty"`
	Target      string  `json:"target,omitempty"` // who it is after: "you", a name, or an id
	TargetingMe bool    `json:"targeting_me,omitempty"`
	Variant     int32   `json:"variant,omitempty"`
}

// Facts describes an actor's state.
func (b *Bot) Facts(a Actor) ActorFacts {
	f := ActorFacts{Health: a.Health, MaxHealth: a.MaxHealth, Hostile: Hostile(a.Type), Variant: a.Variant,
		Baby: a.Flag(protocol.EntityDataFlagBaby), Tamed: a.Flag(protocol.EntityDataFlagTamed), Sitting: a.Flag(protocol.EntityDataFlagSitting),
		Angry: a.Flag(protocol.EntityDataFlagAngry), Sheared: a.Flag(protocol.EntityDataFlagSheared), Saddled: a.Flag(protocol.EntityDataFlagSaddled),
		Chested: a.Flag(protocol.EntityDataFlagChested), Charged: a.Flag(protocol.EntityDataFlagCharged) || a.Flag(protocol.EntityDataFlagPowered),
		OnFire: a.Flag(protocol.EntityDataFlagOnFire)}
	who := func(uid int64) string {
		if uid == 0 || uid == -1 {
			return ""
		}
		if uid == b.uniqueID {
			return "you"
		}
		if o, ok := b.ents.byUniqueID(uid); ok {
			if o.Name != "" {
				return o.Name
			}
			return fmt.Sprintf("%s %d", ShortName(o.Type), o.RuntimeID)
		}
		return fmt.Sprint(uid)
	}
	f.Owner, f.Target = who(a.Owner), who(a.Target)
	f.TargetingMe = f.Target == "you"
	return f
}
