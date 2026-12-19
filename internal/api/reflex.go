package api

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/go-gl/mathgl/mgl32"

	"github.com/SuperProgrammingMaster/lodestar/internal/bot"
)

// Reflexes are standing behaviours that run at bot speed, between and (when urgent) instead of the
// agent's actions: the agent is seconds away, a creeper is not. Each one that fires writes an event of
// kind "reflex"; an action it interrupts fails with "interrupted by the <name> reflex". The agent turns
// them on and off and tunes them with POST /bots/{name}/reflexes.

type reflexConfig struct {
	AutoEat         bool    `json:"auto_eat"`          // eat when food <= eat_below (or health is low and food < 20)
	EatBelow        int     `json:"eat_below"`         // food level, 0-20
	FleeCreepers    bool    `json:"flee_creepers"`     // run from a creeper closer than flee_radius
	FleeRadius      float64 `json:"flee_radius"`       // blocks
	FleeBelowHealth float64 `json:"flee_below_health"` // run from hostile mobs when health is at or below this (0 = never)
	FightBack       bool    `json:"fight_back"`        // hit back a hostile mob that hurt the bot
	FightHits       int     `json:"fight_hits"`        // at most this many hits per fight
	EscapeLava      bool    `json:"escape_lava"`       // jump/sprint out of lava or fire
	AvoidDrowning   bool    `json:"avoid_drowning"`    // swim up when underwater air <= air_below
	AirBelow        int     `json:"air_below"`         // air ticks (0-300, default 60 = 3 s)
	AutoShield      bool    `json:"auto_shield"`       // raise shield when hurt or skeleton/creeper threatens
}

func defaultReflexes() reflexConfig {
	return reflexConfig{
		AutoEat: true, EatBelow: 14, FleeCreepers: true, FleeRadius: 5,
		FleeBelowHealth: 6, FightBack: true, FightHits: 8,
		EscapeLava: true, AvoidDrowning: true, AirBelow: 60, AutoShield: true,
	}
}

type reflexState struct {
	mu             sync.Mutex
	cfg            reflexConfig
	rules          []*ReflexRule
	activePriority int    // priority of currently executing reflex (lower = higher priority); -1 = none
	preempt        string // the last reflex that interrupted an action
	preemptAt      time.Time
	next           map[string]time.Time // a reflex does not fire again before this
	fired          map[string]int
}

func (r *reflexState) config() reflexConfig {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cfg
}

// preemptedSince names the reflex that interrupted an action started at t ("" = none).
func (r *reflexState) preemptedSince(t time.Time) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.preempt != "" && !r.preemptAt.Before(t) {
		return r.preempt
	}
	return ""
}

func (r *reflexState) ready(name string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return time.Now().After(r.next[name])
}

func (r *reflexState) cool(name string, d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.next == nil {
		r.next = map[string]time.Time{}
	}
	r.next[name] = time.Now().Add(d)
}

func (s *Server) getReflexes(w http.ResponseWriter, r *http.Request) {
	e, _, err := s.entry(r.PathValue("name"))
	if e == nil {
		s.fail(w, err, http.StatusNotFound)
		return
	}
	e.reflex.mu.Lock()
	rules := make([]*ReflexRule, 0, len(e.reflex.rules))
	for _, rule := range e.reflex.rules {
		cp := *rule
		rules = append(rules, &cp)
	}
	out := map[string]any{"config": e.reflex.cfg, "rules": rules, "fired": e.reflex.fired}
	e.reflex.mu.Unlock()
	writeJSON(w, http.StatusOK, out)
}

// setReflexes changes only the fields given; "all":false turns every reflex off, "defaults":true resets.
func (s *Server) setReflexes(w http.ResponseWriter, r *http.Request) {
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
	e.reflex.mu.Lock()
	cfg := e.reflex.cfg
	if p.boolean("defaults") {
		cfg = defaultReflexes()
	}
	if p.has("all") {
		on := p.boolean("all")
		cfg.AutoEat, cfg.FleeCreepers, cfg.FightBack = on, on, on
		cfg.EscapeLava, cfg.AvoidDrowning, cfg.AutoShield = on, on, on
		if !on {
			cfg.FleeBelowHealth = 0
		} else if cfg.FleeBelowHealth == 0 {
			cfg.FleeBelowHealth = 6
		}
	}
	// the JSON field names; the values go through the struct so the types are checked
	raw, _ := json.Marshal(cfg)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	for k := range m {
		if p.has(k) {
			switch m[k].(type) {
			case bool:
				m[k] = p.boolean(k)
			default:
				f, err := p.num(k, 0)
				if err != nil {
					e.reflex.mu.Unlock()
					s.fail(w, err, http.StatusBadRequest)
					return
				}
				m[k] = f
			}
		}
	}
	raw, _ = json.Marshal(m)
	_ = json.Unmarshal(raw, &cfg)
	cfg.EatBelow = max(0, min(cfg.EatBelow, 19))
	cfg.FleeRadius = math.Max(1, math.Min(cfg.FleeRadius, 16))
	cfg.FightHits = max(1, min(cfg.FightHits, 30))
	cfg.AirBelow = max(0, min(cfg.AirBelow, 280))
	e.reflex.cfg = cfg
	e.reflex.mu.Unlock()
	s.saveBotReflexes(e)
	s.audit(e.name, "reflexes", p, cfg, nil, 0)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": cfg})
}

// reflexCandidate represents a triggered reflex competing in PriorityArbiter on one tick.
type reflexCandidate struct {
	name       string
	priority   int
	urgent     bool
	cooldown   time.Duration
	why        string
	fn         actFn
	customRule *ReflexRule
}

// reflexLoop watches one bot connection until it closes.
func (s *Server) reflexLoop(e *entry, b *bot.Bot) {
	t := time.NewTicker(100 * time.Millisecond)
	defer t.Stop()
	mark := b.Mark()
	for {
		select {
		case <-b.Done():
			return
		case <-t.C:
		}
		hurt := false
		for _, ev := range b.Since(mark) {
			if ev.Kind == bot.KindHurt && ev.N == int64(b.RuntimeID()) {
				hurt = true
			}
			if ev.Kind == bot.KindDied {
				st := b.Status()
				s.recordDeathPOI(e.name, st.Dimension, b.Feet(), ev.Text)
			}
		}
		mark = b.Mark()
		st := b.Status()
		if st.Dead || st.GameMode == "spectator" || st.GameMode == "creative" {
			continue
		}
		cfg := e.reflex.config()
		me := b.Feet()

		var best *reflexCandidate
		consider := func(c reflexCandidate) {
			if best == nil || c.priority < best.priority {
				cp := c
				best = &cp
			}
		}

		// Builtin reflexes with priority tiers:
		// 5: escape_lava, 10: avoid_drowning, 15: flee_creeper, 18: urgent_eat,
		// 20: auto_shield, 25: flee (low hp), 35: fight_back, 45: eat (non-urgent)
		if cfg.EscapeLava && (st.InLava || st.OnFire) && e.reflex.ready("escape_lava") {
			why := "in lava"
			if !st.InLava {
				why = "on fire"
			}
			consider(reflexCandidate{name: "escape_lava", priority: 5, urgent: true, cooldown: 1500 * time.Millisecond, why: why, fn: escapeLava()})
		}
		if cfg.AvoidDrowning && st.InWater && st.Air > 0 && st.Air <= cfg.AirBelow && e.reflex.ready("avoid_drowning") {
			consider(reflexCandidate{name: "avoid_drowning", priority: 10, urgent: true, cooldown: 1500 * time.Millisecond, why: fmt.Sprintf("air %d <= %d underwater", st.Air, cfg.AirBelow), fn: swimUp()})
		}
		if cfg.FleeCreepers && e.reflex.ready("flee_creeper") {
			if c, d, ok := nearest(b, me, func(a bot.Actor) bool { return bot.ShortName(a.Type) == "creeper" }); ok && d <= cfg.FleeRadius {
				consider(reflexCandidate{name: "flee_creeper", priority: 15, urgent: true, cooldown: 600 * time.Millisecond, why: fmt.Sprintf("creeper %d is %.1f blocks away", c.RuntimeID, d), fn: fleeFrom(c.RuntimeID, cfg.FleeRadius+3)})
			}
		}
		if cfg.AutoShield && b.HasShield() && e.reflex.ready("auto_shield") {
			if c, d, ok := nearest(b, me, func(a bot.Actor) bool {
				t := bot.ShortName(a.Type)
				return (t == "skeleton" || t == "stray" || t == "pillager" || t == "bogged") || (hurt && bot.Hostile(a.Type))
			}); ok && d <= 10 {
				cid, cname, cdist := c.RuntimeID, bot.ShortName(c.Type), d
				consider(reflexCandidate{
					name: "auto_shield", priority: 20, urgent: true, cooldown: 2500 * time.Millisecond,
					why: fmt.Sprintf("blocking %s %d (%.1f blocks)", cname, cid, cdist),
					fn: func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
						return map[string]any{"blocked": cid}, b.ShieldBlock(ctx, cid, 900)
					},
				})
			}
		}
		if cfg.FleeBelowHealth > 0 && float64(st.Health) <= cfg.FleeBelowHealth && e.reflex.ready("flee") {
			if c, d, ok := nearest(b, me, func(a bot.Actor) bool { return bot.Hostile(a.Type) }); ok && d <= 8 {
				consider(reflexCandidate{name: "flee", priority: 25, urgent: true, cooldown: 800 * time.Millisecond, why: fmt.Sprintf("health %.0f and %s %.1f blocks away", st.Health, bot.ShortName(c.Type), d), fn: fleeFrom(c.RuntimeID, 12)})
			}
		}
		if cfg.FightBack && hurt && e.reflex.ready("fight_back") {
			if c, d, ok := nearest(b, me, func(a bot.Actor) bool {
				return bot.Hostile(a.Type) && bot.ShortName(a.Type) != "creeper"
			}); ok && d <= 4.5 {
				consider(reflexCandidate{name: "fight_back", priority: 35, urgent: true, cooldown: 1500 * time.Millisecond, why: fmt.Sprintf("hurt; %s %d is %.1f blocks away", bot.ShortName(c.Type), c.RuntimeID, d), fn: fight(c.RuntimeID, cfg.FightHits)})
			}
		}
		if cfg.AutoEat && e.reflex.ready("eat") && st.Food < 20 && (int(st.Food) <= cfg.EatBelow || st.Health <= 10) {
			food := b.BestFood(st.Food <= 6)
			if food == "" {
				e.reflex.cool("eat", 30*time.Second)
			} else {
				urgent := st.Food <= 6 || st.Health <= 6
				prio := 45
				if urgent {
					prio = 18
				}
				consider(reflexCandidate{
					name: "eat", priority: prio, urgent: urgent, cooldown: 3 * time.Second,
					why: fmt.Sprintf("food %.0f, health %.0f: eating %s", st.Food, st.Health, food),
					fn: func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
						prev := b.Status().HeldSlot
						defer b.Select(prev)
						f, err := b.Eat(ctx, food)
						return map[string]float32{"food": f}, err
					},
				})
			}
		}

		// Custom AI-managed ReflexRules (evaluated in priority order)
		e.reflex.mu.Lock()
		rules := append([]*ReflexRule(nil), e.reflex.rules...)
		e.reflex.mu.Unlock()
		if len(rules) > 0 {
			snap := buildReflexSnapshot(b, st, hurt)
			for _, rule := range rules {
				if !rule.Enabled {
					continue
				}
				// Already have a higher-priority candidate; skip lower-priority rules
				if best != nil && rule.Priority >= best.priority {
					break
				}
				rKey := "rule:" + rule.ID
				if !e.reflex.ready(rKey) {
					continue
				}
				matched, err := rule.matches(&snap)
				if err != nil {
					e.reflex.mu.Lock()
					rule.LastError = err.Error()
					e.reflex.mu.Unlock()
					e.reflex.cool(rKey, 5*time.Second)
					continue
				}
				if matched {
					why := rule.Description
					if why == "" {
						why = "custom rule " + rule.ID
					}
					consider(reflexCandidate{
						name:       rKey,
						priority:   rule.Priority,
						urgent:     rule.Urgent,
						cooldown:   time.Duration(rule.CooldownMs) * time.Millisecond,
						why:        why,
						fn:         s.buildRuleAction(rule, &snap),
						customRule: rule,
					})
					break
				}
			}
		}

		if best != nil {
			e.reflex.cool(best.name, best.cooldown)
			if best.customRule != nil {
				e.reflex.mu.Lock()
				best.customRule.Fired++
				best.customRule.LastFired = time.Now().Format(time.RFC3339)
				best.customRule.LastError = ""
				e.reflex.mu.Unlock()
			}
			s.firePriority(e, b, best.name, best.priority, best.urgent, best.why, best.fn)
		}
	}
}

// fire runs a reflex action at default priority 50 (kept for internal compatibility).
func (s *Server) fire(e *entry, b *bot.Bot, name string, urgent bool, why string, f actFn) {
	s.firePriority(e, b, name, 50, urgent, why, f)
}

// firePriority runs a reflex action with PriorityArbiter preemption:
// - Non-urgent reflexes only run when the bot is idle.
// - Urgent reflexes preempt normal Layer 1 actions AND lower-priority reflexes (higher priority number).
func (s *Server) firePriority(e *entry, b *bot.Bot, name string, priority int, urgent bool, why string, f actFn) {
	e.mu.Lock()
	busy, by, cancel := e.actName != "", e.actBy, e.cancel
	e.mu.Unlock()
	if strings.HasPrefix(by, "reflex:") {
		e.reflex.mu.Lock()
		activePrio := e.reflex.activePriority
		e.reflex.mu.Unlock()
		if !urgent || activePrio < 0 || priority >= activePrio {
			return
		}
		// Higher-priority urgent reflex preempts a lower-priority reflex
		e.reflex.mu.Lock()
		e.reflex.preempt, e.reflex.preemptAt = name, time.Now()
		e.reflex.mu.Unlock()
		if cancel != nil {
			cancel()
		}
	} else if busy {
		if !urgent {
			return
		}
		e.reflex.mu.Lock()
		e.reflex.preempt, e.reflex.preemptAt = name, time.Now()
		e.reflex.mu.Unlock()
		if cancel != nil {
			cancel()
		}
	}
	e.reflex.mu.Lock()
	if e.reflex.fired == nil {
		e.reflex.fired = map[string]int{}
	}
	e.reflex.fired[name]++
	e.reflex.activePriority = priority
	e.reflex.mu.Unlock()
	defer func() {
		e.reflex.mu.Lock()
		e.reflex.activePriority = -1
		e.reflex.mu.Unlock()
	}()
	ctx, done := context.WithTimeout(context.Background(), 10*time.Second)
	defer done()
	v, err := s.runAction(ctx, e, b, name, f, params{"why": why}, "reflex:"+name, true)
	text := name + ": " + why
	if err != nil {
		text += " -> " + err.Error()
	} else if v != nil {
		raw, _ := json.Marshal(v)
		text += " -> " + string(raw)
	}
	b.Note(bot.KindReflex, text)
}

func nearest(b *bot.Bot, me mgl32.Vec3, keep func(bot.Actor) bool) (bot.Actor, float64, bool) {
	var best bot.Actor
	bd, found := math.MaxFloat64, false
	for _, a := range b.Actors() {
		if a.Dead || a.IsPlayer() || !keep(a) {
			continue
		}
		if d := float64(a.Pos.Sub(me).Len()); d < bd {
			best, bd, found = a, d, true
		}
	}
	return best, bd, found
}

// fleeFrom sprints away from an entity until it is dist blocks away (at most 4 s), steering around
// walls, drops and lava.
func fleeFrom(id uint64, dist float64) actFn {
	return func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
		defer b.Stop()
		end := time.Now().Add(4 * time.Second)
		for time.Now().Before(end) {
			a, ok := b.Actor(id)
			if !ok || a.Dead {
				break
			}
			me := b.Feet()
			away := me.Sub(a.Pos)
			if float64(away.Len()) >= dist {
				break
			}
			yaw := float32(math.Atan2(-float64(away[0]), float64(away[2])) * 180 / math.Pi)
			yaw, ok = b.SafeHeading(yaw)
			ph := b.Physics()
			b.SetControl(bot.Control{Forward: 1, Sprint: true, Jump: ph.CollidedH || ph.InWater, Yaw: yaw}, 0)
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(100 * time.Millisecond):
			}
		}
		f := b.Feet()
		return map[string]any{"pos": [3]float64{float64(f[0]), float64(f[1]), float64(f[2])}}, nil
	}
}

// fight hits a mob until it is dead, out of reach, or hits run out; it steps in when the mob is just
// out of reach.
func fight(id uint64, hits int) actFn {
	return func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
		defer b.Stop()
		n := 0
		prev := b.Status().HeldSlot
		defer b.Select(prev)
		_ = b.HoldBestWeapon(ctx)
		for n < hits {
			a, ok := b.Actor(id)
			if !ok || a.Dead {
				return map[string]any{"hits": n, "target": "dead or gone"}, nil
			}
			r := b.ReachTo(a)
			if r > 6 {
				return map[string]any{"hits": n, "target": "got away"}, nil
			}
			if r > bot.AttackReach-0.3 {
				d := a.Pos.Sub(b.Feet())
				yaw := float32(math.Atan2(-float64(d[0]), float64(d[2])) * 180 / math.Pi)
				b.SetControl(bot.Control{Forward: 1, Yaw: yaw, Jump: b.Physics().CollidedH}, 300*time.Millisecond)
				select {
				case <-ctx.Done():
					return map[string]any{"hits": n}, ctx.Err()
				case <-time.After(150 * time.Millisecond):
				}
				continue
			}
			if err := b.Attack(ctx, id); err != nil {
				return map[string]any{"hits": n}, err
			}
			n++
			select {
			case <-ctx.Done():
				return map[string]any{"hits": n}, ctx.Err()
			case <-time.After(600 * time.Millisecond): // full attack cooldown of a sword
			}
		}
		return map[string]any{"hits": n}, nil
	}
}

// escapeLava jumps and moves toward a safe heading until out of lava (up to 3 s).
func escapeLava() actFn {
	return func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
		defer b.Stop()
		end := time.Now().Add(3 * time.Second)
		yaw := b.Status().Yaw
		for time.Now().Before(end) {
			st := b.Status()
			if !st.InLava && !st.OnFire {
				break
			}
			if safe, ok := b.SafeHeading(yaw); ok {
				yaw = safe
			} else {
				yaw += 45
			}
			b.SetControl(bot.Control{Forward: 1, Jump: true, Sprint: true, Yaw: yaw}, 250*time.Millisecond)
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(100 * time.Millisecond):
			}
		}
		st := b.Status()
		return map[string]any{"in_lava": st.InLava, "on_fire": st.OnFire, "pos": st.Pos}, nil
	}
}

// swimUp holds Jump to surface until out of water or air recovers (up to 4 s).
func swimUp() actFn {
	return func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
		defer b.Stop()
		end := time.Now().Add(4 * time.Second)
		for time.Now().Before(end) {
			st := b.Status()
			if !st.InWater || st.Air >= 250 {
				break
			}
			b.SetControl(bot.Control{Jump: true, Yaw: st.Yaw, Pitch: -45}, 250*time.Millisecond)
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(100 * time.Millisecond):
			}
		}
		st := b.Status()
		return map[string]any{"in_water": st.InWater, "air": st.Air, "pos": st.Pos}, nil
	}
}
