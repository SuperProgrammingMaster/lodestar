package api

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/go-gl/mathgl/mgl32"

	"github.com/SuperProgrammingMaster/lodestar/internal/bot"
)

// ContainerRecord remembers the contents of a container (chest, barrel, shulker, etc.)
// at a specific coordinate after any bot opens or interacts with it.
type ContainerRecord struct {
	Key       string         `json:"key"`
	Dim       string         `json:"dim"`
	Pos       [3]int         `json:"pos"`
	Type      string         `json:"type"`
	Items     map[string]int `json:"items"`
	UpdatedAt string         `json:"updated_at"`
	UpdatedBy string         `json:"updated_by"`
}

// POIRecord remembers a named Point of Interest (base, bed, portal, mine, village, death, etc.).
type POIRecord struct {
	Name      string `json:"name"`
	Tag       string `json:"tag,omitempty"`
	Dim       string `json:"dim"`
	Pos       [3]int `json:"pos"`
	Note      string `json:"note,omitempty"`
	UpdatedAt string `json:"updated_at"`
	UpdatedBy string `json:"updated_by"`
}

// ProtectedZone marks a 3D box where bots must not break or place blocks unless explicitly overridden.
type ProtectedZone struct {
	Name      string `json:"name"`
	Dim       string `json:"dim"`
	Min       [3]int `json:"min"`
	Max       [3]int `json:"max"`
	Note      string `json:"note,omitempty"`
	UpdatedAt string `json:"updated_at"`
	UpdatedBy string `json:"updated_by"`
}

func (z *ProtectedZone) contains(dim string, pos cube.Pos) bool {
	if z.Dim != "" && dim != "" && !strings.EqualFold(z.Dim, dim) {
		return false
	}
	return pos[0] >= z.Min[0] && pos[0] <= z.Max[0] &&
		pos[1] >= z.Min[1] && pos[1] <= z.Max[1] &&
		pos[2] >= z.Min[2] && pos[2] <= z.Max[2]
}

type worldMemory struct {
	mu         sync.RWMutex
	Containers map[string]*ContainerRecord `json:"containers"`
	POIs       map[string]*POIRecord       `json:"pois"`
	Zones      map[string]*ProtectedZone   `json:"zones"`
}

func newWorldMemory() *worldMemory {
	return &worldMemory{
		Containers: map[string]*ContainerRecord{},
		POIs:       map[string]*POIRecord{},
		Zones:      map[string]*ProtectedZone{},
	}
}

func containerKey(dim string, pos cube.Pos) string {
	if dim == "" {
		dim = "overworld"
	}
	return fmt.Sprintf("%s:%d,%d,%d", strings.ToLower(dim), pos[0], pos[1], pos[2])
}

func (s *Server) memoryFile() string {
	return filepath.Join(s.stateDir(), "memory.json")
}

func (s *Server) loadMemory() {
	raw, err := os.ReadFile(s.memoryFile())
	if err != nil {
		return
	}
	var loaded worldMemory
	if err := json.Unmarshal(raw, &loaded); err != nil {
		s.log.Warn("invalid memory.json", "error", err)
		return
	}
	s.mem.mu.Lock()
	defer s.mem.mu.Unlock()
	if loaded.Containers != nil {
		s.mem.Containers = loaded.Containers
	}
	if loaded.POIs != nil {
		s.mem.POIs = loaded.POIs
	}
	if loaded.Zones != nil {
		s.mem.Zones = loaded.Zones
	}
}

func (s *Server) saveMemory() {
	s.mem.mu.RLock()
	b, err := json.MarshalIndent(s.mem, "", "  ")
	s.mem.mu.RUnlock()
	if err != nil {
		return
	}
	if err := os.MkdirAll(s.stateDir(), 0o755); err != nil {
		return
	}
	_ = os.WriteFile(s.memoryFile(), b, 0o644)
}

// recordContainer indexes a container's contents into persistent ContainerMemory.
func (s *Server) recordContainer(botName, dim string, pos cube.Pos, ctype string, items []bot.ItemView) {
	if dim == "" {
		dim = "overworld"
	}
	totals := map[string]int{}
	for _, it := range items {
		if it.Name != "" && it.Count > 0 {
			totals[bot.ShortName(it.Name)] += it.Count
		}
	}
	key := containerKey(dim, pos)
	rec := &ContainerRecord{
		Key:       key,
		Dim:       dim,
		Pos:       [3]int{pos[0], pos[1], pos[2]},
		Type:      ctype,
		Items:     totals,
		UpdatedAt: time.Now().Format(time.RFC3339),
		UpdatedBy: botName,
	}
	s.mem.mu.Lock()
	s.mem.Containers[key] = rec
	s.mem.mu.Unlock()
	s.saveMemory()
}

func (e *entry) refreshContainerMemory(b *bot.Bot) {
	if e.srv == nil || b == nil {
		return
	}
	e.mu.Lock()
	pos := e.openContPos
	e.mu.Unlock()
	if pos == nil {
		return
	}
	if cont := b.Inventory().Container; cont != nil {
		e.srv.recordContainer(e.name, b.Status().Dimension, *pos, cont.Type, cont.Items)
	}
}

// recordDeathPOI automatically saves the bot's last death location.
func (s *Server) recordDeathPOI(botName, dim string, pos mgl32.Vec3, msg string) {
	if dim == "" {
		dim = "overworld"
	}
	p := [3]int{int(math.Floor(float64(pos[0]))), int(math.Floor(float64(pos[1]))), int(math.Floor(float64(pos[2])))}
	name := "last_death_" + strings.ToLower(botName)
	s.mem.mu.Lock()
	s.mem.POIs[name] = &POIRecord{
		Name:      name,
		Tag:       "death",
		Dim:       dim,
		Pos:       p,
		Note:      msg,
		UpdatedAt: time.Now().Format(time.RFC3339),
		UpdatedBy: botName,
	}
	s.mem.mu.Unlock()
	s.saveMemory()
}

// checkProtectedZone returns the name of the protected zone containing pos, or "".
func (s *Server) checkProtectedZone(dim string, pos cube.Pos) string {
	s.mem.mu.RLock()
	defer s.mem.mu.RUnlock()
	for _, z := range s.mem.Zones {
		if z.contains(dim, pos) {
			return z.Name
		}
	}
	return ""
}

// checkProtectedBox checks if any corner/overlap of [p1, p2] intersects a protected zone.
func (s *Server) checkProtectedBox(dim string, p1, p2 cube.Pos) string {
	minX, maxX := min(p1[0], p2[0]), max(p1[0], p2[0])
	minY, maxY := min(p1[1], p2[1]), max(p1[1], p2[1])
	minZ, maxZ := min(p1[2], p2[2]), max(p1[2], p2[2])
	s.mem.mu.RLock()
	defer s.mem.mu.RUnlock()
	for _, z := range s.mem.Zones {
		if z.Dim != "" && dim != "" && !strings.EqualFold(z.Dim, dim) {
			continue
		}
		if minX <= z.Max[0] && maxX >= z.Min[0] &&
			minY <= z.Max[1] && maxY >= z.Min[1] &&
			minZ <= z.Max[2] && maxZ >= z.Min[2] {
			return z.Name
		}
	}
	return ""
}

// findContainersWithItem returns remembered containers in dim within maxRadius holding item, nearest first.
func (s *Server) findContainersWithItem(dim, item string, from mgl32.Vec3, maxRadius float64) []*ContainerRecord {
	want := bot.ShortName(item)
	type scored struct {
		rec  *ContainerRecord
		dist float64
	}
	var list []scored
	s.mem.mu.RLock()
	for _, c := range s.mem.Containers {
		if dim != "" && !strings.EqualFold(c.Dim, dim) {
			continue
		}
		if want != "" && c.Items[want] <= 0 {
			continue
		}
		dx := float64(c.Pos[0]) + 0.5 - float64(from[0])
		dy := float64(c.Pos[1]) + 0.5 - float64(from[1])
		dz := float64(c.Pos[2]) + 0.5 - float64(from[2])
		d := math.Sqrt(dx*dx + dy*dy + dz*dz)
		if maxRadius > 0 && d > maxRadius {
			continue
		}
		cp := *c
		list = append(list, scored{rec: &cp, dist: d})
	}
	s.mem.mu.RUnlock()
	sort.Slice(list, func(i, j int) bool { return list[i].dist < list[j].dist })
	out := make([]*ContainerRecord, 0, len(list))
	for _, sc := range list {
		out = append(out, sc.rec)
	}
	return out
}

// ---- HTTP handlers ---------------------------------------------------------------------------------

func (s *Server) getMemoryHTTP(w http.ResponseWriter, r *http.Request) {
	s.mem.mu.RLock()
	out := map[string]any{
		"containers": s.mem.Containers,
		"pois":       s.mem.POIs,
		"zones":      s.mem.Zones,
	}
	s.mem.mu.RUnlock()
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) readContainers(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
	item := p.str("item")
	dim := p.str("dim")
	if dim == "" {
		dim = b.Status().Dimension
	}
	radius, err := p.num("radius", 0)
	if err != nil {
		return nil, err
	}
	return s.findContainersWithItem(dim, item, b.Feet(), radius), nil
}

func (s *Server) readPOIs(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
	tag := strings.ToLower(p.str("tag"))
	dim := p.str("dim")
	me := b.Feet()
	type poiOut struct {
		*POIRecord
		Distance float64 `json:"distance"`
	}
	var out []poiOut
	s.mem.mu.RLock()
	for _, poi := range s.mem.POIs {
		if tag != "" && !strings.EqualFold(poi.Tag, tag) {
			continue
		}
		if dim != "" && !strings.EqualFold(poi.Dim, dim) {
			continue
		}
		dx := float64(poi.Pos[0]) - float64(me[0])
		dy := float64(poi.Pos[1]) - float64(me[1])
		dz := float64(poi.Pos[2]) - float64(me[2])
		cp := *poi
		out = append(out, poiOut{POIRecord: &cp, Distance: round1(math.Sqrt(dx*dx + dy*dy + dz*dz))})
	}
	s.mem.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Distance < out[j].Distance })
	if out == nil {
		out = []poiOut{}
	}
	return out, nil
}

func (s *Server) setPOIHTTP(w http.ResponseWriter, r *http.Request) {
	e, b, err := s.entry(r.PathValue("name"))
	if e == nil {
		s.fail(w, err, http.StatusNotFound)
		return
	}
	p, err := readParams(r)
	if err != nil {
		s.fail(w, err, http.StatusBadRequest)
		return
	}
	poiName := strings.TrimSpace(p.str("name"))
	if poiName == "" {
		s.fail(w, bad("give name=<poi_name>"), http.StatusBadRequest)
		return
	}
	var pos cube.Pos
	dim := p.str("dim")
	if p.has("x") || p.has("y") || p.has("z") {
		pos, err = p.pos("")
		if err != nil {
			s.fail(w, err, http.StatusBadRequest)
			return
		}
	} else if b != nil {
		f := b.Feet()
		pos = cube.PosFromVec3([3]float64{float64(f[0]), float64(f[1]) + 0.01, float64(f[2])})
	}
	if dim == "" {
		if b != nil {
			dim = b.Status().Dimension
		} else {
			dim = "overworld"
		}
	}
	rec := &POIRecord{
		Name:      poiName,
		Tag:       strings.TrimSpace(p.str("tag")),
		Dim:       dim,
		Pos:       [3]int{pos[0], pos[1], pos[2]},
		Note:      strings.TrimSpace(p.str("note")),
		UpdatedAt: time.Now().Format(time.RFC3339),
		UpdatedBy: e.name,
	}
	s.mem.mu.Lock()
	s.mem.POIs[poiName] = rec
	s.mem.mu.Unlock()
	s.saveMemory()
	s.audit(e.name, "poi_set", p, rec, nil, 0)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": rec})
}

func (s *Server) delPOIHTTP(w http.ResponseWriter, r *http.Request) {
	e, _, err := s.entry(r.PathValue("name"))
	if e == nil {
		s.fail(w, err, http.StatusNotFound)
		return
	}
	p, err := readParams(r)
	if err != nil {
		s.fail(w, err, http.StatusBadRequest)
		return
	}
	poiName := strings.TrimSpace(p.str("name"))
	if poiName == "" {
		s.fail(w, bad("give name=<poi_name>"), http.StatusBadRequest)
		return
	}
	s.mem.mu.Lock()
	_, exists := s.mem.POIs[poiName]
	delete(s.mem.POIs, poiName)
	s.mem.mu.Unlock()
	if !exists {
		s.fail(w, &apiError{http.StatusNotFound, fmt.Sprintf("no POI %q", poiName)}, http.StatusNotFound)
		return
	}
	s.saveMemory()
	s.audit(e.name, "poi_del", p, map[string]string{"deleted": poiName}, nil, 0)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": map[string]string{"deleted": poiName}})
}

func (s *Server) readZones(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
	s.mem.mu.RLock()
	out := make([]*ProtectedZone, 0, len(s.mem.Zones))
	for _, z := range s.mem.Zones {
		cp := *z
		out = append(out, &cp)
	}
	s.mem.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (s *Server) addZoneHTTP(w http.ResponseWriter, r *http.Request) {
	e, b, err := s.entry(r.PathValue("name"))
	if e == nil {
		s.fail(w, err, http.StatusNotFound)
		return
	}
	p, err := readParams(r)
	if err != nil {
		s.fail(w, err, http.StatusBadRequest)
		return
	}
	zname := strings.TrimSpace(p.str("name"))
	if zname == "" {
		s.fail(w, bad("give name=<zone_name>"), http.StatusBadRequest)
		return
	}
	p1, err := cornerPos(p, "1")
	if err != nil {
		s.fail(w, err, http.StatusBadRequest)
		return
	}
	p2, err := cornerPos(p, "2")
	if err != nil {
		s.fail(w, err, http.StatusBadRequest)
		return
	}
	dim := p.str("dim")
	if dim == "" {
		if b != nil {
			dim = b.Status().Dimension
		} else {
			dim = "overworld"
		}
	}
	z := &ProtectedZone{
		Name:      zname,
		Dim:       dim,
		Min:       [3]int{min(p1[0], p2[0]), min(p1[1], p2[1]), min(p1[2], p2[2])},
		Max:       [3]int{max(p1[0], p2[0]), max(p1[1], p2[1]), max(p1[2], p2[2])},
		Note:      strings.TrimSpace(p.str("note")),
		UpdatedAt: time.Now().Format(time.RFC3339),
		UpdatedBy: e.name,
	}
	s.mem.mu.Lock()
	s.mem.Zones[zname] = z
	s.mem.mu.Unlock()
	s.saveMemory()
	s.audit(e.name, "zone_add", p, z, nil, 0)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": z})
}

func (s *Server) delZoneHTTP(w http.ResponseWriter, r *http.Request) {
	e, _, err := s.entry(r.PathValue("name"))
	if e == nil {
		s.fail(w, err, http.StatusNotFound)
		return
	}
	p, err := readParams(r)
	if err != nil {
		s.fail(w, err, http.StatusBadRequest)
		return
	}
	zname := strings.TrimSpace(p.str("name"))
	if zname == "" {
		s.fail(w, bad("give name=<zone_name>"), http.StatusBadRequest)
		return
	}
	s.mem.mu.Lock()
	_, exists := s.mem.Zones[zname]
	delete(s.mem.Zones, zname)
	s.mem.mu.Unlock()
	if !exists {
		s.fail(w, &apiError{http.StatusNotFound, fmt.Sprintf("no protected zone %q", zname)}, http.StatusNotFound)
		return
	}
	s.saveMemory()
	s.audit(e.name, "zone_del", p, map[string]string{"deleted": zname}, nil, 0)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": map[string]string{"deleted": zname}})
}

// readDigest returns a compact, token-budgeted snapshot tailored for coding agents (Claude Code / Gemini).
func (s *Server) readDigest(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
	st := b.Status()
	me := b.Feet()
	inv := b.Inventory()

	// Compact threats within 16 blocks
	var threats []string
	for _, a := range b.Actors() {
		if a.Dead || a.IsPlayer() || !bot.Hostile(a.Type) {
			continue
		}
		d := float64(a.Pos.Sub(me).Len())
		if d <= 16 {
			threats = append(threats, fmt.Sprintf("%s#%d@%.1fm", bot.ShortName(a.Type), a.RuntimeID, d))
		}
	}
	if len(threats) > 6 {
		threats = threats[:6]
	}

	// Compact inventory summary (top 12 items sorted by count desc)
	type kv struct {
		k string
		v int
	}
	var items []kv
	for k, v := range inv.Totals {
		items = append(items, kv{k, v})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].v != items[j].v {
			return items[i].v > items[j].v
		}
		return items[i].k < items[j].k
	})
	topItems := make([]string, 0, min(12, len(items)))
	for i := 0; i < len(items) && i < 12; i++ {
		topItems = append(topItems, fmt.Sprintf("%s:%d", items[i].k, items[i].v))
	}

	// Closest 3 POIs in current dimension
	var pois []string
	s.mem.mu.RLock()
	type poiDist struct {
		name string
		tag  string
		pos  [3]int
		dist float64
	}
	var pd []poiDist
	for _, poi := range s.mem.POIs {
		if !strings.EqualFold(poi.Dim, st.Dimension) {
			continue
		}
		dx := float64(poi.Pos[0]) - float64(me[0])
		dy := float64(poi.Pos[1]) - float64(me[1])
		dz := float64(poi.Pos[2]) - float64(me[2])
		pd = append(pd, poiDist{poi.Name, poi.Tag, poi.Pos, math.Sqrt(dx*dx + dy*dy + dz*dz)})
	}
	contCount := 0
	for _, c := range s.mem.Containers {
		if strings.EqualFold(c.Dim, st.Dimension) {
			contCount++
		}
	}
	s.mem.mu.RUnlock()
	sort.Slice(pd, func(i, j int) bool { return pd[i].dist < pd[j].dist })
	for i := 0; i < len(pd) && i < 3; i++ {
		pois = append(pois, fmt.Sprintf("%s(%d,%d,%d,%.0fm)", pd[i].name, pd[i].pos[0], pd[i].pos[1], pd[i].pos[2], pd[i].dist))
	}

	// Recent high-signal events (up to 6)
	evs := b.Since(0)
	var recentEvs []string
	for i := len(evs) - 1; i >= 0 && len(recentEvs) < 6; i-- {
		ev := evs[i]
		switch ev.Kind {
		case bot.KindChat, bot.KindHurt, bot.KindDied, bot.KindReflex, bot.KindScript:
			recentEvs = append(recentEvs, fmt.Sprintf("[%s] %s", ev.Kind, ev.Text))
		}
	}

	e.mu.Lock()
	act, actBy := e.actName, e.actBy
	var scriptID string
	if e.script != nil {
		scriptID = e.script.ID
	}
	e.mu.Unlock()

	e.reflex.mu.Lock()
	customRulesCount := len(e.reflex.rules)
	e.reflex.mu.Unlock()

	out := map[string]any{
		"bot": map[string]any{
			"name":      e.name,
			"pos":       [3]int{int(math.Floor(float64(me[0]))), int(math.Floor(float64(me[1]))), int(math.Floor(float64(me[2])))},
			"dim":       st.Dimension,
			"hp":        st.Health,
			"food":      st.Food,
			"air":       st.Air,
			"night":     st.IsNight,
			"time":      st.TimeOfDay,
			"held":      bot.ShortName(b.HeldName()),
			"action":    act,
			"act_by":    actBy,
			"script":    scriptID,
			"chat_lang": s.cfg.ChatLanguage,
		},
		"inv": map[string]any{
			"free_slots": inv.FreeSlots,
			"top":        topItems,
		},
		"threats":               threats,
		"nearby_pois":           pois,
		"remembered_containers": contCount,
		"custom_reflex_rules":   customRulesCount,
		"recent_events":         recentEvs,
	}
	if g := s.activeGoalForBot(e.name); g != nil {
		out["active_goal"] = g
	}
	if warn := e.stallWarning(); warn != "" {
		out["replan_warning"] = warn
	}
	return out, nil
}
