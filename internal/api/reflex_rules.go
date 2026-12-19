package api

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/dop251/goja"
	"github.com/go-gl/mathgl/mgl32"

	"github.com/SuperProgrammingMaster/lodestar/internal/bot"
)

var reflexIDRE = regexp.MustCompile(`^[a-z0-9_]{1,40}$`)

const (
	minReflexCooldownMs = 200
	defaultReflexCoolMs = 2000
	reflexWhenTimeout   = 15 * time.Millisecond
	reflexActionTimeout = 5 * time.Second
	maxReflexRules      = 64
)

// ReflexCondition is a zero-overhead declarative trigger evaluated every 100 ms tick.
// All non-nil fields are ANDed together.
type ReflexCondition struct {
	HealthLTE     *float64 `json:"health_lte,omitempty"`
	FoodLTE       *float64 `json:"food_lte,omitempty"`
	AirLTE        *int     `json:"air_lte,omitempty"`
	InLava        *bool    `json:"in_lava,omitempty"`
	InWater       *bool    `json:"in_water,omitempty"`
	OnFire        *bool    `json:"on_fire,omitempty"`
	IsNight       *bool    `json:"is_night,omitempty"`
	Hurt          *bool    `json:"hurt,omitempty"`
	Dimension     string   `json:"dimension,omitempty"`
	HostileWithin *float64 `json:"hostile_within,omitempty"`
	MobType       string   `json:"mob_type,omitempty"`
	MobWithin     *float64 `json:"mob_within,omitempty"`
	HasItem       string   `json:"has_item,omitempty"`
	MissingItem   string   `json:"missing_item,omitempty"`
}

// ReflexRule is an AI-managed reflex rule stored per bot and persisted to disk.
// Lower Priority number means higher precedence (0-19 survival, 20-49 combat, 50-79 maintenance, 80-100 low).
type ReflexRule struct {
	ID          string           `json:"id"`
	Enabled     bool             `json:"enabled"`
	Priority    int              `json:"priority"`
	Urgent      bool             `json:"urgent"`
	Locked      bool             `json:"locked,omitempty"`
	CooldownMs  int              `json:"cooldown_ms"`
	Description string           `json:"description,omitempty"`
	When        *ReflexCondition `json:"when,omitempty"`
	WhenJS      string           `json:"when_js,omitempty"`
	Action      string           `json:"action,omitempty"`
	Params      map[string]any   `json:"params,omitempty"`
	ActionJS    string           `json:"action_js,omitempty"`

	Fired     int    `json:"fired,omitempty"`
	LastFired string `json:"last_fired,omitempty"`
	LastError string `json:"last_error,omitempty"`

	whenProg   *goja.Program
	actionProg *goja.Program
}

type reflexSnapshot struct {
	st      bot.Status
	me      mgl32.Vec3
	hurt    bool
	actors  []bot.Actor
	inv     map[string]int
	nearest map[string]float64
	hostile float64
}

func buildReflexSnapshot(b *bot.Bot, st bot.Status, hurt bool) reflexSnapshot {
	me := b.Feet()
	actors := b.Actors()
	near := map[string]float64{}
	hostileDist := math.MaxFloat64
	for _, a := range actors {
		if a.Dead || a.IsPlayer() {
			continue
		}
		d := float64(a.Pos.Sub(me).Len())
		sn := bot.ShortName(a.Type)
		if prev, ok := near[sn]; !ok || d < prev {
			near[sn] = d
		}
		if bot.Hostile(a.Type) && d < hostileDist {
			hostileDist = d
		}
	}
	return reflexSnapshot{
		st:      st,
		me:      me,
		hurt:    hurt,
		actors:  actors,
		inv:     b.Inventory().Totals,
		nearest: near,
		hostile: hostileDist,
	}
}

func (c *ReflexCondition) matches(snap *reflexSnapshot) bool {
	if c == nil {
		return true
	}
	if c.HealthLTE != nil && float64(snap.st.Health) > *c.HealthLTE {
		return false
	}
	if c.FoodLTE != nil && float64(snap.st.Food) > *c.FoodLTE {
		return false
	}
	if c.AirLTE != nil && (snap.st.Air <= 0 || snap.st.Air > *c.AirLTE) {
		return false
	}
	if c.InLava != nil && snap.st.InLava != *c.InLava {
		return false
	}
	if c.InWater != nil && snap.st.InWater != *c.InWater {
		return false
	}
	if c.OnFire != nil && snap.st.OnFire != *c.OnFire {
		return false
	}
	if c.IsNight != nil && snap.st.IsNight != *c.IsNight {
		return false
	}
	if c.Hurt != nil && snap.hurt != *c.Hurt {
		return false
	}
	if c.Dimension != "" && !strings.EqualFold(snap.st.Dimension, c.Dimension) {
		return false
	}
	if c.HostileWithin != nil && snap.hostile > *c.HostileWithin {
		return false
	}
	if c.MobType != "" {
		want := bot.ShortName(c.MobType)
		d, ok := snap.nearest[want]
		if !ok {
			return false
		}
		limit := 16.0
		if c.MobWithin != nil {
			limit = *c.MobWithin
		}
		if d > limit {
			return false
		}
	} else if c.MobWithin != nil {
		found := false
		for _, d := range snap.nearest {
			if d <= *c.MobWithin {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	if c.HasItem != "" {
		want := bot.ShortName(c.HasItem)
		if snap.inv[want] <= 0 {
			return false
		}
	}
	if c.MissingItem != "" {
		want := bot.ShortName(c.MissingItem)
		if snap.inv[want] > 0 {
			return false
		}
	}
	return true
}

func (rule *ReflexRule) compile() error {
	if !reflexIDRE.MatchString(rule.ID) {
		return bad("rule id must be 1-40 lowercase letters, digits or _")
	}
	if rule.When == nil && strings.TrimSpace(rule.WhenJS) == "" {
		return bad("rule %q needs either 'when' (declarative condition) or 'when_js'", rule.ID)
	}
	if strings.TrimSpace(rule.Action) == "" && strings.TrimSpace(rule.ActionJS) == "" {
		return bad("rule %q needs either 'action' or 'action_js'", rule.ID)
	}
	if rule.Priority < 0 {
		rule.Priority = 0
	} else if rule.Priority > 100 {
		rule.Priority = 100
	}
	if rule.CooldownMs == 0 {
		rule.CooldownMs = defaultReflexCoolMs
	} else if rule.CooldownMs < minReflexCooldownMs {
		rule.CooldownMs = minReflexCooldownMs
	}
	if strings.TrimSpace(rule.WhenJS) != "" {
		p, err := goja.Compile("reflex_when_"+rule.ID, "(function(st){ return Boolean("+rule.WhenJS+"); })", false)
		if err != nil {
			return bad("when_js syntax error: %v", err)
		}
		rule.whenProg = p
	} else {
		rule.whenProg = nil
	}
	if strings.TrimSpace(rule.ActionJS) != "" {
		p, err := goja.Compile("reflex_action_"+rule.ID, wrapScript(rule.ActionJS), false)
		if err != nil {
			return bad("action_js syntax error: %v", err)
		}
		rule.actionProg = p
	} else {
		rule.actionProg = nil
	}
	if rule.Action != "" && !isBuiltinReflexAction(rule.Action) {
		if _, ok := actionTable[rule.Action]; !ok {
			return bad("unknown reflex action %q", rule.Action)
		}
	}
	return nil
}

func isBuiltinReflexAction(name string) bool {
	switch name {
	case "escape_lava", "swim_up", "flee_creeper", "flee_hostile", "auto_shield", "fight_back", "eat_best_food":
		return true
	}
	return false
}

func (rule *ReflexRule) evalWhenJS(snap *reflexSnapshot) (bool, error) {
	if rule.whenProg == nil {
		return true, nil
	}
	vm := goja.New()
	done := make(chan struct{})
	timer := time.AfterFunc(reflexWhenTimeout, func() {
		vm.Interrupt("reflex when_js timeout (15ms)")
	})
	defer func() {
		timer.Stop()
		close(done)
	}()
	fnVal, err := vm.RunProgram(rule.whenProg)
	if err != nil {
		return false, err
	}
	fn, ok := goja.AssertFunction(fnVal)
	if !ok {
		return false, fmt.Errorf("when_js did not compile to a function")
	}
	stObj := map[string]any{
		"health":         float64(snap.st.Health),
		"food":           float64(snap.st.Food),
		"air":            snap.st.Air,
		"in_lava":        snap.st.InLava,
		"in_water":       snap.st.InWater,
		"on_fire":        snap.st.OnFire,
		"is_night":       snap.st.IsNight,
		"hurt":           snap.hurt,
		"dimension":      snap.st.Dimension,
		"pos":            []float64{float64(snap.me[0]), float64(snap.me[1]), float64(snap.me[2])},
		"hostile_within": snap.hostile,
		"mobs":           snap.nearest,
		"items":          snap.inv,
	}
	res, err := fn(goja.Undefined(), vm.ToValue(stObj))
	if err != nil {
		return false, err
	}
	return res.ToBoolean(), nil
}

func (rule *ReflexRule) matches(snap *reflexSnapshot) (bool, error) {
	if !rule.Enabled {
		return false, nil
	}
	if !rule.When.matches(snap) {
		return false, nil
	}
	if rule.whenProg != nil {
		return rule.evalWhenJS(snap)
	}
	return true, nil
}

func (s *Server) buildRuleAction(rule *ReflexRule, snap *reflexSnapshot) actFn {
	if rule.actionProg != nil {
		prog := rule.actionProg
		ruleID := rule.ID
		return func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			rctx, cancel := context.WithTimeout(ctx, reflexActionTimeout)
			defer cancel()
			vm := goja.New()
			vm.SetFieldNameMapper(goja.TagFieldNameMapper("json", true))
			stopWatch := make(chan struct{})
			go func() {
				select {
				case <-rctx.Done():
					vm.Interrupt(rctx.Err())
				case <-stopWatch:
				}
			}()
			run := &scriptRun{ID: "rfx_" + ruleID, Name: ruleID, Started: time.Now(), status: "running", cancel: cancel, done: make(chan struct{})}
			env := &scriptEnv{s: s, e: e, run: run, vm: vm, ctx: rctx}
			_ = env.install(rule.Params)
			// Override bot.do/bot.try in reflex ActionJS to execute directly without deadlocking on e.act,
			// because the reflex action already holds e.act.
			if botObj := vm.Get("bot"); botObj != nil {
				if o := botObj.ToObject(vm); o != nil {
					_ = o.Set("do", func(name string, pv goja.Value) goja.Value {
						fn, ok := actionTable[name]
						if !ok {
							env.throw(fmt.Errorf("no action %q", name))
						}
						v, err := fn(rctx, b, e, env.params(pv))
						if err != nil {
							env.throw(err)
						}
						return env.value(v)
					})
					_ = o.Set("try", func(name string, pv goja.Value) goja.Value {
						fn, ok := actionTable[name]
						if !ok {
							return env.value(map[string]any{"ok": false, "error": fmt.Sprintf("no action %q", name)})
						}
						v, err := fn(rctx, b, e, env.params(pv))
						out := map[string]any{"ok": err == nil, "result": v}
						if err != nil {
							out["error"] = err.Error()
						}
						return env.value(out)
					})
				}
			}
			res, err := vm.RunProgram(prog)
			close(stopWatch)
			if err != nil {
				return nil, fmt.Errorf("reflex %s action_js: %s", ruleID, scriptError(err))
			}
			if res != nil && !goja.IsUndefined(res) && !goja.IsNull(res) {
				return plainJSON(res.Export()), nil
			}
			return map[string]any{"rule": ruleID, "ran": true}, nil
		}
	}

	switch rule.Action {
	case "escape_lava":
		return escapeLava()
	case "swim_up":
		return swimUp()
	case "flee_creeper":
		radius := 8.0
		if v, ok := numFromMap(rule.Params, "dist"); ok {
			radius = v
		}
		return func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			c, _, ok := nearest(b, b.Feet(), func(a bot.Actor) bool { return bot.ShortName(a.Type) == "creeper" })
			if !ok {
				return map[string]string{"status": "no creeper"}, nil
			}
			return fleeFrom(c.RuntimeID, radius)(ctx, b, e, p)
		}
	case "flee_hostile":
		radius := 12.0
		if v, ok := numFromMap(rule.Params, "dist"); ok {
			radius = v
		}
		return func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			c, _, ok := nearest(b, b.Feet(), func(a bot.Actor) bool { return bot.Hostile(a.Type) })
			if !ok {
				return map[string]string{"status": "no hostile"}, nil
			}
			return fleeFrom(c.RuntimeID, radius)(ctx, b, e, p)
		}
	case "auto_shield":
		ms := 900
		if v, ok := numFromMap(rule.Params, "duration_ms"); ok {
			ms = int(v)
		}
		return func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			c, _, ok := nearest(b, b.Feet(), func(a bot.Actor) bool { return bot.Hostile(a.Type) })
			var id uint64
			if ok {
				id = c.RuntimeID
			}
			return map[string]any{"blocked": id}, b.ShieldBlock(ctx, id, ms)
		}
	case "fight_back":
		hits := 6
		if v, ok := numFromMap(rule.Params, "hits"); ok {
			hits = int(v)
		}
		return func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			c, _, ok := nearest(b, b.Feet(), func(a bot.Actor) bool { return bot.Hostile(a.Type) && bot.ShortName(a.Type) != "creeper" })
			if !ok {
				return map[string]string{"status": "no hostile"}, nil
			}
			return fight(c.RuntimeID, hits)(ctx, b, e, p)
		}
	case "eat_best_food":
		return func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			food := b.BestFood(b.Status().Food <= 6)
			if food == "" {
				return nil, fmt.Errorf("no food in inventory")
			}
			prev := b.Status().HeldSlot
			defer b.Select(prev)
			f, err := b.Eat(ctx, food)
			return map[string]float32{"food": f}, err
		}
	default:
		fn := actionTable[rule.Action]
		rp := params{}
		for k, v := range rule.Params {
			rp[k] = v
		}
		return func(ctx context.Context, b *bot.Bot, e *entry, _ params) (any, error) {
			if fn == nil {
				return nil, fmt.Errorf("unknown action %q", rule.Action)
			}
			return fn(ctx, b, e, rp)
		}
	}
}

func numFromMap(m map[string]any, key string) (float64, bool) {
	if m == nil {
		return 0, false
	}
	switch v := m[key].(type) {
	case float64:
		return v, true
	case int:
		return float64(v), true
	case json.Number:
		f, err := v.Float64()
		return f, err == nil
	}
	return 0, false
}

// ---- persistence -----------------------------------------------------------------------------------

func (s *Server) reflexFile(botName string) string {
	return filepath.Join(s.stateDir(), "reflexes_"+strings.ToLower(botName)+".json")
}

type persistedReflexes struct {
	Config reflexConfig  `json:"config"`
	Rules  []*ReflexRule `json:"rules"`
}

func (s *Server) loadBotReflexes(e *entry) {
	raw, err := os.ReadFile(s.reflexFile(e.name))
	if err != nil {
		return
	}
	var pr persistedReflexes
	if err := json.Unmarshal(raw, &pr); err != nil {
		s.log.Warn("invalid reflex state file", "bot", e.name, "error", err)
		return
	}
	e.reflex.mu.Lock()
	defer e.reflex.mu.Unlock()
	e.reflex.cfg = pr.Config
	e.reflex.rules = nil
	for _, r := range pr.Rules {
		if r == nil {
			continue
		}
		if err := r.compile(); err != nil {
			s.log.Warn("skipping invalid persisted reflex rule", "bot", e.name, "id", r.ID, "error", err)
			continue
		}
		e.reflex.rules = append(e.reflex.rules, r)
	}
	sortReflexRules(e.reflex.rules)
}

func (s *Server) saveBotReflexes(e *entry) {
	e.reflex.mu.Lock()
	pr := persistedReflexes{
		Config: e.reflex.cfg,
		Rules:  make([]*ReflexRule, 0, len(e.reflex.rules)),
	}
	for _, r := range e.reflex.rules {
		cp := *r
		cp.whenProg, cp.actionProg = nil, nil
		pr.Rules = append(pr.Rules, &cp)
	}
	e.reflex.mu.Unlock()

	if err := os.MkdirAll(s.stateDir(), 0o755); err != nil {
		return
	}
	b, err := json.MarshalIndent(pr, "", "  ")
	if err != nil {
		return
	}
	_ = os.WriteFile(s.reflexFile(e.name), b, 0o644)
}

func sortReflexRules(rules []*ReflexRule) {
	sort.SliceStable(rules, func(i, j int) bool {
		if rules[i].Priority != rules[j].Priority {
			return rules[i].Priority < rules[j].Priority
		}
		return rules[i].ID < rules[j].ID
	})
}

// ---- HTTP & CLI-friendly CRUD handlers -------------------------------------------------------------

func (s *Server) listReflexRules(w http.ResponseWriter, r *http.Request) {
	e, _, err := s.entry(r.PathValue("name"))
	if e == nil {
		s.fail(w, err, http.StatusNotFound)
		return
	}
	e.reflex.mu.Lock()
	out := make([]*ReflexRule, 0, len(e.reflex.rules))
	for _, rule := range e.reflex.rules {
		cp := *rule
		out = append(out, &cp)
	}
	e.reflex.mu.Unlock()
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) upsertReflexRule(w http.ResponseWriter, r *http.Request) {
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
	rule, err := parseReflexRuleFromParams(p, nil)
	if err != nil {
		s.fail(w, err, http.StatusBadRequest)
		return
	}
	if err := rule.compile(); err != nil {
		s.fail(w, err, http.StatusBadRequest)
		return
	}
	e.reflex.mu.Lock()
	replaced := false
	for i, existing := range e.reflex.rules {
		if existing.ID == rule.ID {
			rule.Fired = existing.Fired
			rule.LastFired = existing.LastFired
			e.reflex.rules[i] = rule
			replaced = true
			break
		}
	}
	if !replaced {
		if len(e.reflex.rules) >= maxReflexRules {
			e.reflex.mu.Unlock()
			s.fail(w, bad("at most %d reflex rules per bot", maxReflexRules), http.StatusBadRequest)
			return
		}
		e.reflex.rules = append(e.reflex.rules, rule)
	}
	sortReflexRules(e.reflex.rules)
	e.reflex.mu.Unlock()
	s.saveBotReflexes(e)
	s.audit(e.name, "reflex_add", p, rule, nil, 0)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": map[string]any{"rule": rule, "updated": replaced}})
}

func (s *Server) editReflexRule(w http.ResponseWriter, r *http.Request) {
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
	id := r.PathValue("id")
	if id == "" {
		id = p.str("id")
	}
	if id == "" {
		s.fail(w, bad("give id=<rule_id>"), http.StatusBadRequest)
		return
	}
	e.reflex.mu.Lock()
	var idx = -1
	for i, existing := range e.reflex.rules {
		if existing.ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		e.reflex.mu.Unlock()
		s.fail(w, &apiError{http.StatusNotFound, fmt.Sprintf("no reflex rule %q", id)}, http.StatusNotFound)
		return
	}
	cp := *e.reflex.rules[idx]
	e.reflex.mu.Unlock()

	updated, err := parseReflexRuleFromParams(p, &cp)
	if err != nil {
		s.fail(w, err, http.StatusBadRequest)
		return
	}
	updated.ID = id
	if err := updated.compile(); err != nil {
		s.fail(w, err, http.StatusBadRequest)
		return
	}
	e.reflex.mu.Lock()
	for i, existing := range e.reflex.rules {
		if existing.ID == id {
			e.reflex.rules[i] = updated
			break
		}
	}
	sortReflexRules(e.reflex.rules)
	e.reflex.mu.Unlock()
	s.saveBotReflexes(e)
	s.audit(e.name, "reflex_edit", p, updated, nil, 0)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": updated})
}

func (s *Server) deleteReflexRule(w http.ResponseWriter, r *http.Request) {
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
	id := r.PathValue("id")
	if id == "" {
		id = p.str("id")
	}
	if id == "" {
		s.fail(w, bad("give id=<rule_id>"), http.StatusBadRequest)
		return
	}
	force := p.boolean("force")
	e.reflex.mu.Lock()
	idx := -1
	for i, existing := range e.reflex.rules {
		if existing.ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		e.reflex.mu.Unlock()
		s.fail(w, &apiError{http.StatusNotFound, fmt.Sprintf("no reflex rule %q", id)}, http.StatusNotFound)
		return
	}
	if e.reflex.rules[idx].Locked && !force {
		e.reflex.mu.Unlock()
		s.fail(w, &apiError{http.StatusConflict, fmt.Sprintf("reflex rule %q is locked (pass force=true to delete)", id)}, http.StatusConflict)
		return
	}
	e.reflex.rules = append(e.reflex.rules[:idx], e.reflex.rules[idx+1:]...)
	e.reflex.mu.Unlock()
	s.saveBotReflexes(e)
	s.audit(e.name, "reflex_del", p, map[string]string{"deleted": id}, nil, 0)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": map[string]string{"deleted": id}})
}

func parseReflexRuleFromParams(p params, base *ReflexRule) (*ReflexRule, error) {
	var rule ReflexRule
	if base != nil {
		rule = *base
	} else {
		rule.Enabled = true
		rule.Priority = 30
		rule.CooldownMs = defaultReflexCoolMs
	}
	if p.has("id") {
		rule.ID = strings.TrimSpace(p.str("id"))
	}
	if p.has("enabled") {
		rule.Enabled = p.boolean("enabled")
	}
	if p.has("priority") {
		v, err := p.int("priority", rule.Priority)
		if err != nil {
			return nil, err
		}
		rule.Priority = v
	}
	if p.has("urgent") {
		rule.Urgent = p.boolean("urgent")
	}
	if p.has("locked") {
		rule.Locked = p.boolean("locked")
	}
	if p.has("cooldown_ms") {
		v, err := p.int("cooldown_ms", rule.CooldownMs)
		if err != nil {
			return nil, err
		}
		rule.CooldownMs = v
	}
	if p.has("description") {
		rule.Description = strings.TrimSpace(p.str("description"))
	}
	if p.has("when") {
		var raw []byte
		switch v := p["when"].(type) {
		case string:
			raw = []byte(v)
		default:
			raw, _ = json.Marshal(v)
		}
		if len(strings.TrimSpace(string(raw))) == 0 || string(raw) == "null" {
			rule.When = nil
		} else {
			var cond ReflexCondition
			if err := json.Unmarshal(raw, &cond); err != nil {
				return nil, bad("invalid 'when' condition: %v", err)
			}
			rule.When = &cond
		}
	}
	if p.has("when_js") {
		rule.WhenJS = p.str("when_js")
	}
	if p.has("action") {
		rule.Action = strings.TrimSpace(p.str("action"))
	}
	if p.has("action_js") {
		rule.ActionJS = p.str("action_js")
	}
	if p.has("params") {
		var raw []byte
		switch v := p["params"].(type) {
		case string:
			raw = []byte(v)
		default:
			raw, _ = json.Marshal(v)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			return nil, bad("invalid 'params' object: %v", err)
		}
		rule.Params = m
	}
	return &rule, nil
}

func f64ptr(v float64) *float64 { return &v }

// survivalReflexPresets returns curated starter survival reflex rules that a coding agent
// can install in one command (`do reflex_presets`).
func survivalReflexPresets() []*ReflexRule {
	return []*ReflexRule{
		{
			ID:          "nether_ghast_shield",
			Enabled:     true,
			Priority:    14,
			Urgent:      true,
			CooldownMs:  1500,
			Description: "Raise shield automatically when a ghast is within 24 blocks in the Nether",
			When: &ReflexCondition{
				Dimension: "nether",
				MobType:   "ghast",
				MobWithin: f64ptr(24),
				HasItem:   "shield",
			},
			Action: "auto_shield",
			Params: map[string]any{"duration_ms": 1100},
		},
		{
			ID:          "auto_torch_dark",
			Enabled:     true,
			Priority:    65,
			Urgent:      false,
			CooldownMs:  12000,
			Description: "Place a torch at feet when light level is very dark (<4) underground or at night",
			When: &ReflexCondition{
				HasItem: "torch",
			},
			WhenJS:   "st.pos[1] < 55 || st.is_night",
			ActionJS: "var s = bot.status(); var x = Math.floor(s.pos[0]), y = Math.floor(s.pos[1]), z = Math.floor(s.pos[2]); var l = bot.light({x:x,y:y,z:z}); if (l && l.block < 4 && l.sky < 4) { return bot.try('place', {x:x,y:y,z:z,item:'torch'}); } return {skipped:true, light:l};",
		},
		{
			ID:          "low_food_warn",
			Enabled:     true,
			Priority:    75,
			Urgent:      false,
			CooldownMs:  30000,
			Description: "Alert in chat when food is <=6 and common food items are absent",
			When: &ReflexCondition{
				FoodLTE: f64ptr(6),
			},
			WhenJS:   "!(st.items.cooked_beef||st.items.cooked_porkchop||st.items.cooked_chicken||st.items.cooked_mutton||st.items.bread||st.items.baked_potato||st.items.apple||st.items.golden_carrot)",
			ActionJS: "try { bot.chat('Food critically low (<=6) and no food in inventory.'); } catch(e) {} return {warned:true};",
		},
	}
}

func (s *Server) installReflexPresets(w http.ResponseWriter, r *http.Request) {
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
	overwrite := p.boolean("overwrite")
	presets := survivalReflexPresets()
	installed := []string{}
	skipped := []string{}

	e.reflex.mu.Lock()
	for _, pr := range presets {
		if err := pr.compile(); err != nil {
			e.reflex.mu.Unlock()
			s.fail(w, err, http.StatusInternalServerError)
			return
		}
		foundIdx := -1
		for i, existing := range e.reflex.rules {
			if existing.ID == pr.ID {
				foundIdx = i
				break
			}
		}
		if foundIdx >= 0 {
			if !overwrite {
				skipped = append(skipped, pr.ID)
				continue
			}
			pr.Fired = e.reflex.rules[foundIdx].Fired
			pr.LastFired = e.reflex.rules[foundIdx].LastFired
			e.reflex.rules[foundIdx] = pr
			installed = append(installed, pr.ID)
			continue
		}
		if len(e.reflex.rules) >= maxReflexRules {
			skipped = append(skipped, pr.ID)
			continue
		}
		e.reflex.rules = append(e.reflex.rules, pr)
		installed = append(installed, pr.ID)
	}
	sortReflexRules(e.reflex.rules)
	total := len(e.reflex.rules)
	e.reflex.mu.Unlock()

	s.saveBotReflexes(e)
	res := map[string]any{"installed": installed, "skipped": skipped, "total_rules": total}
	s.audit(e.name, "reflex_presets", p, res, nil, 0)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": res})
}
