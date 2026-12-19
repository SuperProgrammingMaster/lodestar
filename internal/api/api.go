// Package api is the local HTTP interface a coding agent uses to play with bots: JSON in, JSON out,
// on a loopback address only. docs/AGENT_GUIDE.md describes every endpoint; GET / lists them.
//
// Body actions (moving, mining, placing, crafting, ...) of one bot run one at a time: a second one while
// the first runs gets 409 busy, POST /bots/{name}/stop cancels the running one. Reading state never waits.
// Every action is appended to an audit log (logs/agent/actions_<date>.jsonl) so the owner can see what
// the agent did.
package api

import (
	"context"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/google/uuid"

	"github.com/SuperProgrammingMaster/lodestar/internal/bot"
)

// Config of the API server.
type Config struct {
	Addr      string // loopback only, e.g. 127.0.0.1:19280
	BDSTarget string // what bots dial, e.g. http://127.0.0.1:19144
	AuditDir  string // folder of the action log (empty = none)
	Log       *slog.Logger
	// ChatInterval is the shortest time between two chat lines of one bot; PlanInterval between two plan lines.
	ChatInterval, PlanInterval time.Duration
	MaxBots                    int
	// Shutdown, when set, is called by POST /admin/shutdown carrying AdminToken (lodestar stop). The token
	// is in data/admin.token for the person running the server, not for the agent.
	Shutdown   func()
	AdminToken string
	// ChatLanguage is the language the players chat in ("en", "ko", ...). The agent sees it in GET /
	// and in every state, so it can talk to the players in their language; plan lines get a prefix in it.
	ChatLanguage string
	// ScriptDir holds the saved scripts (default data/scripts).
	ScriptDir string
	// StateDir holds persistent reflexes, world memory, skill metrics, and goals (default data/state).
	StateDir string
}

// planPrefixes start a plan line in chat, by ChatLanguage.
var planPrefixes = map[string]string{"en": "[Plan]", "ko": "[\uacc4\ud68d]", "ja": "[\u8a08\u753b]"}

func (s *Server) planPrefix() string {
	if p, ok := planPrefixes[s.cfg.ChatLanguage]; ok {
		return p
	}
	return planPrefixes["en"]
}

// Server serves the API and owns the bots.
type Server struct {
	cfg    Config
	log    *slog.Logger
	mu     sync.Mutex
	bots   map[string]*entry
	mem    *worldMemory
	skills *skillStore
	goals  *goalStore

	auditMu sync.Mutex
}

func (s *Server) stateDir() string {
	if s.cfg.StateDir != "" {
		return s.cfg.StateDir
	}
	return filepath.Join("data", "state")
}

type entry struct {
	name    string
	srv     *Server
	mu      sync.Mutex
	b       *bot.Bot
	keep    bool // reconnect when the connection drops
	conning bool
	lastErr string

	act      chan struct{} // one body action at a time (a semaphore, so a script can wait for it)
	actName  string
	actBy    string // "" = the agent over HTTP, "script:<id>", "reflex:<name>"
	actStart time.Time
	cancel   context.CancelFunc

	script  *scriptRun   // the running script (owns the bot's actions), nil = none
	scripts []*scriptRun // the last finished scripts, newest last

	reflex reflexState
	replan replanTracker

	openContPos *cube.Pos // coordinate of the currently open container for ContainerMemory auto-indexing

	chatMu   sync.Mutex
	lastChat time.Time
	lastPlan time.Time
	plan     string
	planAt   time.Time
}

// New makes the server; Serve runs it.
func New(cfg Config) *Server {
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.ChatInterval == 0 {
		cfg.ChatInterval = 1500 * time.Millisecond
	}
	if cfg.PlanInterval == 0 {
		cfg.PlanInterval = 8 * time.Second
	}
	if cfg.MaxBots == 0 {
		cfg.MaxBots = 4
	}
	if cfg.ChatLanguage == "" {
		cfg.ChatLanguage = "en"
	}
	s := &Server{
		cfg:    cfg,
		log:    cfg.Log,
		bots:   map[string]*entry{},
		mem:    newWorldMemory(),
		skills: newSkillStore(),
		goals:  newGoalStore(),
	}
	s.loadMemory()
	s.loadSkillsMeta()
	s.loadGoals()
	return s
}

// Serve listens until ctx ends.
func (s *Server) Serve(ctx context.Context) error {
	host, _, err := net.SplitHostPort(s.cfg.Addr)
	if err != nil {
		return err
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("the API must listen on a loopback address (127.0.0.1), not %q: anyone who reaches it controls the bots", s.cfg.Addr)
	}
	srv := &http.Server{Addr: s.cfg.Addr, Handler: s.routes(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
		s.mu.Lock()
		for _, e := range s.bots {
			e.mu.Lock()
			e.keep = false
			if e.b != nil {
				_ = e.b.Close()
			}
			e.mu.Unlock()
		}
		s.mu.Unlock()
	}()
	s.log.Info("agent API listening", "addr", "http://"+s.cfg.Addr)
	err = srv.ListenAndServe()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

var nameRE = regexp.MustCompile(`^[A-Za-z0-9_]{3,16}$`)

// ids derives stable login ids from the bot name, so BDS finds the same player record (inventory,
// position, spawn point) every time the bot joins.
func ids(name string) (identity, self, device string) {
	h := func(salt string) uuid.UUID {
		return uuid.NewHash(sha1.New(), uuid.NameSpaceOID, []byte("agentcraft/"+salt+"/"+strings.ToLower(name)), 5)
	}
	return h("identity").String(), h("self").String(), h("device").String()
}

// Connect adds a bot (or reconnects a known one) and waits until it spawned.
// BotPose is a lightweight snapshot of a connected bot's position, orientation, and block solidity
// used by the spectator follow-camera.
type BotPose struct {
	Name      string
	Pos       [3]float64
	Yaw       float32
	Pitch     float32
	Dimension string
	IsSolid   func(x, y, z int) bool
}

// BotPose returns the current pose of the named bot (or the first connected bot if name is empty).
func (s *Server) BotPose(name string) (BotPose, bool) {
	s.mu.Lock()
	var target *entry
	if name != "" {
		target = s.bots[name]
	} else {
		names := make([]string, 0, len(s.bots))
		for n := range s.bots {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			e := s.bots[n]
			e.mu.Lock()
			ok := e.b != nil
			e.mu.Unlock()
			if ok {
				target = e
				break
			}
		}
	}
	s.mu.Unlock()
	if target == nil {
		return BotPose{}, false
	}
	target.mu.Lock()
	b := target.b
	target.mu.Unlock()
	if b == nil {
		return BotPose{}, false
	}
	st := b.Status()
	return BotPose{
		Name:      st.Name,
		Pos:       st.Pos,
		Yaw:       st.Yaw,
		Pitch:     st.Pitch,
		Dimension: st.Dimension,
		IsSolid: func(x, y, z int) bool {
			info := b.Block(cube.Pos{x, y, z})
			return info.Solid
		},
	}, true
}

// ConnectedBots lists the bots that are in the game now, by name.
func (s *Server) ConnectedBots() []string {
	s.mu.Lock()
	entries := make([]*entry, 0, len(s.bots))
	for _, e := range s.bots {
		entries = append(entries, e)
	}
	s.mu.Unlock()
	var out []string
	for _, e := range entries {
		e.mu.Lock()
		if e.b != nil && !e.b.Closed() {
			out = append(out, e.name)
		}
		e.mu.Unlock()
	}
	sort.Strings(out)
	return out
}

// BotNames lists every bot the API knows (connected, connecting or waiting to reconnect).
func (s *Server) BotNames() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.bots))
	for n := range s.bots {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// IsBot says whether name is one of the API's bots (connected or connecting).
func (s *Server) IsBot(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for n := range s.bots {
		if strings.EqualFold(n, name) {
			return true
		}
	}
	return false
}

func (s *Server) Connect(ctx context.Context, name string, keep bool) error {
	if !nameRE.MatchString(name) {
		return fmt.Errorf("bot names are 3-16 letters, digits or _")
	}
	s.mu.Lock()
	e, ok := s.bots[name]
	if !ok {
		if len(s.bots) >= s.cfg.MaxBots {
			s.mu.Unlock()
			return fmt.Errorf("at most %d bots", s.cfg.MaxBots)
		}
		e = &entry{name: name, srv: s, act: make(chan struct{}, 1)}
		e.reflex.cfg = defaultReflexes()
		e.reflex.activePriority = -1
		s.loadBotReflexes(e)
		s.bots[name] = e
	}
	s.mu.Unlock()
	e.mu.Lock()
	e.keep = keep
	if e.b != nil && !e.b.Closed() {
		e.mu.Unlock()
		return nil
	}
	if e.conning {
		e.mu.Unlock()
		return fmt.Errorf("%s is already connecting", name)
	}
	e.conning = true
	e.mu.Unlock()
	err := s.dial(ctx, e)
	e.mu.Lock()
	e.conning = false
	e.mu.Unlock()
	return err
}

func (s *Server) dial(ctx context.Context, e *entry) error {
	identity, self, device := ids(e.name)
	dctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	b, err := bot.Connect(dctx, bot.Config{Name: e.name, Target: s.cfg.BDSTarget, Identity: identity, SelfSignedID: self, DeviceID: device, Log: s.log})
	e.mu.Lock()
	defer e.mu.Unlock()
	if err != nil {
		e.lastErr = err.Error()
		return err
	}
	e.b, e.lastErr = b, ""
	s.log.Info("bot joined", "bot", e.name)
	go s.watch(e, b)
	go s.reflexLoop(e, b)
	return nil
}

// watch reconnects a kept bot when its connection ends (BDS restarted, kicked).
func (s *Server) watch(e *entry, b *bot.Bot) {
	<-b.Done()
	e.mu.Lock()
	keep := e.keep && e.b == b
	e.mu.Unlock()
	s.log.Warn("bot disconnected", "bot", e.name, "reconnect", keep, "reason", b.CloseReason())
	for wait := 5 * time.Second; keep; wait = min(wait*2, time.Minute) {
		time.Sleep(wait)
		e.mu.Lock()
		keep = e.keep && (e.b == b || e.b == nil)
		e.mu.Unlock()
		if !keep {
			return
		}
		if err := s.dial(context.Background(), e); err == nil {
			return
		} else {
			s.log.Warn("bot reconnect failed", "bot", e.name, "error", err, "retryIn", wait*2)
		}
	}
}

// ---- HTTP plumbing ---------------------------------------------------------------------------------

type apiError struct {
	status int
	msg    string
}

func (e *apiError) Error() string { return e.msg }

func bad(format string, a ...any) error {
	return &apiError{http.StatusBadRequest, fmt.Sprintf(format, a...)}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

// params merges the query string and a JSON object body.
type params map[string]any

func readParams(r *http.Request) (params, error) {
	p := params{}
	for k, v := range r.URL.Query() {
		if len(v) > 0 {
			p[k] = v[0]
		}
	}
	if r.Body != nil && (r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodPatch || r.Method == http.MethodDelete) {
		var body map[string]any
		dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20))
		dec.UseNumber()
		if err := dec.Decode(&body); err != nil && err.Error() != "EOF" {
			return nil, bad("the body must be a JSON object: %v", err)
		}
		for k, v := range body {
			p[k] = v
		}
	}
	return p, nil
}

func (p params) has(k string) bool { _, ok := p[k]; return ok }

func (p params) str(k string) string {
	switch v := p[k].(type) {
	case string:
		return v
	case json.Number:
		return v.String()
	case nil:
		return ""
	case bool:
		return strconv.FormatBool(v)
	default:
		b, _ := json.Marshal(v)
		return string(b)
	}
}

func (p params) num(k string, def float64) (float64, error) {
	if !p.has(k) {
		return def, nil
	}
	f, err := strconv.ParseFloat(p.str(k), 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, bad("%s must be a number, got %q", k, p.str(k))
	}
	return f, nil
}

func (p params) int(k string, def int) (int, error) {
	f, err := p.num(k, float64(def))
	return int(math.Floor(f)), err
}

func (p params) need(keys ...string) error {
	for _, k := range keys {
		if !p.has(k) {
			return bad("missing parameter %q", k)
		}
	}
	return nil
}

func (p params) boolean(k string) bool {
	switch strings.ToLower(p.str(k)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

func (p params) pos(prefix string) (cube.Pos, error) {
	var out cube.Pos
	for i, axis := range []string{"x", "y", "z"} {
		k := prefix + axis
		if !p.has(k) {
			return out, bad("missing parameter %q", k)
		}
		f, err := p.num(k, 0)
		if err != nil {
			return out, err
		}
		out[i] = int(math.Floor(f))
	}
	return out, nil
}

// audit appends one line to the action log.
func (s *Server) audit(botName, action string, p params, result any, err error, took time.Duration) {
	if s.cfg.AuditDir == "" {
		return
	}
	line := map[string]any{"at": time.Now().Format(time.RFC3339Nano), "bot": botName, "action": action, "params": p, "ms": took.Milliseconds()}
	if err != nil {
		line["error"] = err.Error()
	} else if result != nil {
		line["result"] = result
	}
	b, _ := json.Marshal(line)
	s.auditMu.Lock()
	defer s.auditMu.Unlock()
	_ = os.MkdirAll(s.cfg.AuditDir, 0o755)
	f, ferr := os.OpenFile(filepath.Join(s.cfg.AuditDir, "actions_"+time.Now().Format("2006-01-02")+".jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if ferr != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(b, '\n'))
}

func (s *Server) entry(name string) (*entry, *bot.Bot, error) {
	s.mu.Lock()
	e := s.bots[name]
	s.mu.Unlock()
	if e == nil {
		return nil, nil, &apiError{http.StatusNotFound, fmt.Sprintf("no bot %q (POST /bots {\"name\":%q} to add it)", name, name)}
	}
	e.mu.Lock()
	b := e.b
	e.mu.Unlock()
	if b == nil || b.Closed() {
		return e, nil, &apiError{http.StatusServiceUnavailable, fmt.Sprintf("%s is not connected (POST /bots {\"name\":%q} to reconnect)", name, name)}
	}
	return e, b, nil
}

type readFn func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error)
type actFn func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error)

// read serves an endpoint that only looks.
func (s *Server) read(f readFn) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, err := readParams(r)
		if err == nil {
			var e *entry
			var b *bot.Bot
			if e, b, err = s.entry(r.PathValue("name")); err == nil {
				var v any
				if v, err = f(r.Context(), b, e, p); err == nil {
					writeJSON(w, http.StatusOK, v)
					return
				}
			}
		}
		s.fail(w, err, http.StatusUnprocessableEntity)
	}
}

// runAction runs one body action of a bot: one per bot at a time, cancellable with /stop, audited.
// by says who asked ("" = the agent over HTTP). With wait the caller waits for a running action to end
// (scripts, reflexes) instead of getting busy.
func (s *Server) runAction(ctx context.Context, e *entry, b *bot.Bot, name string, f actFn, p params, by string, wait bool) (any, error) {
	start := time.Now()
	if name != "respawn" && b.Status().Dead {
		return nil, &apiError{http.StatusConflict, e.name + " is dead: it respawns by itself in a moment (or do respawn); items dropped where it died"}
	}
	select {
	case e.act <- struct{}{}:
	default:
		if !wait {
			e.mu.Lock()
			cur, curBy, since := e.actName, e.actBy, time.Since(e.actStart)
			e.mu.Unlock()
			if curBy != "" {
				cur += " (" + curBy + ")"
			}
			return nil, &apiError{http.StatusConflict, fmt.Sprintf("%s is busy with %s (%.1fs); wait for it or POST /bots/%s/stop", e.name, cur, since.Seconds(), e.name)}
		}
		select {
		case e.act <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	actx, cancel := context.WithCancel(ctx)
	e.mu.Lock()
	e.actName, e.actBy, e.actStart, e.cancel = name, by, start, cancel
	e.mu.Unlock()
	v, err := f(actx, b, e, p)
	cancel()
	e.mu.Lock()
	e.actName, e.actBy, e.cancel = "", "", nil
	e.mu.Unlock()
	<-e.act
	s.audit(e.name, name, withBy(p, by), v, err, time.Since(start))
	if err != nil && errors.Is(err, context.Canceled) {
		err = &apiError{http.StatusConflict, name + " was stopped"}
		if r := e.reflex.preemptedSince(start); r != "" {
			err = &apiError{http.StatusConflict, name + " was interrupted by the " + r + " reflex (see events kind reflex)"}
		}
	}
	return v, err
}

func withBy(p params, by string) params {
	if by == "" {
		return p
	}
	q := params{"by": by}
	for k, v := range p {
		q[k] = v
	}
	return q
}

// act serves a body action over HTTP.
func (s *Server) act(name string, f actFn) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, err := readParams(r)
		if err != nil {
			s.fail(w, err, http.StatusBadRequest)
			return
		}
		e, b, err := s.entry(r.PathValue("name"))
		if err != nil {
			s.fail(w, err, http.StatusNotFound)
			return
		}
		e.mu.Lock()
		sc := e.script
		e.mu.Unlock()
		if sc != nil {
			s.fail(w, &apiError{http.StatusConflict, fmt.Sprintf("%s is running script %s; read it with GET /bots/%s/scripts/%s, or POST /bots/%s/stop", e.name, sc.ID, e.name, sc.ID, e.name)}, http.StatusConflict)
			return
		}
		v, err := s.runAction(r.Context(), e, b, name, f, p, "", false)
		warn := e.recordActionOutcome(name, err)
		writeResultWithWarn(w, v, err, warn)
	}
}

func writeResult(w http.ResponseWriter, v any, err error) {
	writeResultWithWarn(w, v, err, "")
}

func writeResultWithWarn(w http.ResponseWriter, v any, err error, warn string) {
	if err != nil {
		body := map[string]any{"ok": false, "error": err.Error()}
		if v != nil {
			body["partial"] = v
		}
		if warn != "" {
			body["replan_warning"] = warn
		}
		status := http.StatusUnprocessableEntity
		var ae *apiError
		if errors.As(err, &ae) {
			status = ae.status
		}
		writeJSON(w, status, body)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": v})
}

func (s *Server) fail(w http.ResponseWriter, err error, status int) {
	var ae *apiError
	if errors.As(err, &ae) {
		status = ae.status
	}
	writeJSON(w, status, map[string]any{"ok": false, "error": err.Error()})
}

// reads are the endpoints that only look: GET /bots/{name}/<name>, and bot.get(name) in scripts.
func (s *Server) reads() map[string]readFn {
	return map[string]readFn{
		"state": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			st := b.Status()
			e.mu.Lock()
			action, by := e.actName, e.actBy
			var script string
			if e.script != nil {
				script = e.script.ID
			}
			e.mu.Unlock()
			e.chatMu.Lock()
			plan, planAt := e.plan, e.planAt
			e.chatMu.Unlock()
			out := map[string]any{"bot": st, "action": action, "chat_language": s.cfg.ChatLanguage}
			if by != "" {
				out["action_by"] = by
			}
			if script != "" {
				out["script"] = script
			}
			if plan != "" {
				out["plan"] = plan
				out["plan_age_s"] = int(time.Since(planAt).Seconds())
			}
			return out, nil
		},
		"inventory": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) { return b.Inventory(), nil },
		"events":    s.events,
		"entities":  entities,
		"block": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			pos, err := p.pos("")
			if err != nil {
				return nil, err
			}
			return b.Block(pos), nil
		},
		"find": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			if err := p.need("block"); err != nil {
				return nil, err
			}
			radius, err := p.int("radius", 32)
			if err != nil {
				return nil, err
			}
			limit, err := p.int("limit", 10)
			if err != nil {
				return nil, err
			}
			return b.Find(p.str("block"), radius, limit), nil
		},
		"region": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			lo, err := cornerPos(p, "1")
			if err != nil {
				return nil, err
			}
			hi, err := cornerPos(p, "2")
			if err != nil {
				return nil, err
			}
			return b.Region(lo, hi)
		},
		"surface": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			radius, err := p.int("radius", 8)
			if err != nil {
				return nil, err
			}
			upN, err := p.int("up", 8)
			if err != nil {
				return nil, err
			}
			return b.Surface(radius, upN), nil
		},
		"recipes": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			f := bot.RecipeFilter{Output: p.str("item"), Input: p.str("input"), Block: p.str("block"), CanMake: p.boolean("can_make")}
			if f.Output == "" {
				f.Output = p.str("output")
			}
			id, err := p.int("id", 0)
			if err != nil {
				return nil, err
			}
			f.ID = uint32(id)
			if f.Output == "" && f.Input == "" && f.ID == 0 && !f.CanMake && f.Block == "" {
				return nil, bad("give item=<output>, input=<item>, block=<workstation>, id=<recipe> or can_make=true")
			}
			f.MaxCount, err = p.int("limit", 50)
			if err != nil {
				return nil, err
			}
			list := b.FindRecipes(f)
			if list == nil {
				list = []bot.Recipe{}
			}
			return list, nil
		},
		"recipe_tags": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			return b.RecipeTags(), nil
		},
		"item": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			if err := p.need("name"); err != nil {
				return nil, err
			}
			name := p.str("name")
			data, tags := b.ItemData(name)
			out := map[string]any{"name": bot.ShortName(bot.FullName(name)), "max_stack": bot.MaxStack(name), "tags": tags, "fuel": bot.IsFuel(name)}
			if s, n := b.SmeltsInto(name, "furnace"); s != "" {
				out["smelts_into"] = fmt.Sprintf("%d %s", n, s)
			}
			if data != nil {
				out["component_data"] = data
			}
			out["crafted_by"] = len(b.Recipes(name))
			out["used_in"] = len(b.FindRecipes(bot.RecipeFilter{Input: name}))
			return out, nil
		},
		"trades": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			name, offers := b.Trades()
			if offers == nil {
				return nil, bad("no trading screen is open (interact id=<villager>)")
			}
			return map[string]any{"villager": name, "offers": offers}, nil
		},
		"enchant_options": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			return b.EnchantOptions(), nil
		},
		"path": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			pos, err := p.pos("")
			if err != nil {
				return nil, err
			}
			rng, err := p.num("range", 0)
			if err != nil {
				return nil, err
			}
			opts, err := routeOpts(p)
			if err != nil {
				return nil, err
			}
			route, err := b.FindRoute(pos, rng, opts)
			if err != nil {
				return nil, err
			}
			return map[string]any{"steps": len(route) - 1, "route": bot.DescribeRoute(route)}, nil
		},
		"light": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			pos, err := posOrFeet(b, p)
			if err != nil {
				return nil, err
			}
			return b.LightAt(pos), nil
		},
		"dark_spots": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			r, err := p.int("radius", 8)
			if err != nil {
				return nil, err
			}
			limit, err := p.int("limit", 20)
			if err != nil {
				return nil, err
			}
			spots := b.DarkSpots(r, p.boolean("night"), limit)
			if spots == nil {
				spots = []bot.Light{}
			}
			return map[string]any{"spots": spots, "note": "standable cells where monsters could spawn (block light 0, light <= 7); light is estimated by the bot"}, nil
		},
		"block_entities": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			r, err := p.num("radius", 16)
			if err != nil {
				return nil, err
			}
			return b.BlockEntities(math.Min(r, 128), p.str("type"), p.boolean("raw")), nil
		},
		"world": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			pos, err := posOrFeet(b, p)
			if err != nil {
				return nil, err
			}
			st := b.Status()
			return map[string]any{"pos": pos, "biome": b.Biome(pos), "weather": b.Weather(), "light": b.LightAt(pos),
				"time_of_day": st.TimeOfDay, "is_night": st.IsNight, "dimension": st.Dimension, "watch": b.Watch()}, nil
		},
		"digest":     s.readDigest,
		"containers": s.readContainers,
		"pois":       s.readPOIs,
		"zones":      s.readZones,
		"goals":      s.readGoals,
		"skills":     s.readSkills,
		"blackboard": s.readBlackboard,
		"memory": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			s.mem.mu.RLock()
			defer s.mem.mu.RUnlock()
			return map[string]any{"containers": s.mem.Containers, "pois": s.mem.POIs, "zones": s.mem.Zones}, nil
		},
		"packets": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			since, err := p.num("since", 0)
			if err != nil {
				return nil, err
			}
			limit, err := p.int("limit", 50)
			if err != nil {
				return nil, err
			}
			var types []string
			if t := p.str("types"); t != "" {
				types = strings.Split(t, ",")
			}
			list := b.Packets(int64(since), types, p.str("dir"), limit)
			if list == nil {
				list = []bot.PacketRecord{}
			}
			return list, nil
		},
	}
}

// ---- routes ----------------------------------------------------------------------------------------

func (s *Server) routes() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		h := help()
		h["chat_language"] = s.cfg.ChatLanguage + " (talk to the players in this language)"
		writeJSON(w, http.StatusOK, h)
	})
	m.HandleFunc("GET /packet-types", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, http.StatusOK, bot.RawPacketTypes()) })
	m.HandleFunc("GET /ui-slots", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, http.StatusOK, bot.UISlots()) })
	m.HandleFunc("GET /bots", s.listBots)
	m.HandleFunc("POST /admin/shutdown", func(w http.ResponseWriter, r *http.Request) {
		if s.cfg.Shutdown == nil || s.cfg.AdminToken == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Agentcraft-Admin")), []byte(s.cfg.AdminToken)) != 1 {
			writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": "not allowed"})
			return
		}
		s.audit("", "admin_shutdown", nil, nil, nil, 0)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": "stopping: BDS saves the world and exits"})
		go s.cfg.Shutdown()
	})
	m.HandleFunc("POST /bots", s.addBot)
	m.HandleFunc("DELETE /bots/{name}", s.removeBot)

	for name, f := range s.reads() {
		m.HandleFunc("GET /bots/{name}/"+name, s.read(f))
	}
	m.HandleFunc("GET /bots/{name}/events/stream", s.eventStream)
	m.HandleFunc("POST /bots/{name}/stop", func(w http.ResponseWriter, r *http.Request) {
		e, b, err := s.entry(r.PathValue("name"))
		if err != nil {
			s.fail(w, err, http.StatusNotFound)
			return
		}
		e.mu.Lock()
		cancel, cur, sc := e.cancel, e.actName, e.script
		e.mu.Unlock()
		out := map[string]string{"stopped": cur}
		if sc != nil {
			sc.cancel()
			out["script"] = sc.ID
		}
		if cancel != nil {
			cancel()
		}
		b.Stop()
		s.audit(e.name, "stop", nil, out, nil, 0)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": out})
	})
	m.HandleFunc("POST /bots/{name}/script", s.runScriptHTTP)
	m.HandleFunc("GET /bots/{name}/scripts", s.botScripts)
	m.HandleFunc("GET /bots/{name}/scripts/{id}", s.botScript)
	m.HandleFunc("GET /scripts", s.listScripts)
	m.HandleFunc("GET /scripts/{script}", s.getScript)
	m.HandleFunc("POST /scripts", s.saveScript)
	m.HandleFunc("DELETE /scripts/{script}", s.deleteScript)
	m.HandleFunc("GET /bots/{name}/reflexes", s.getReflexes)
	m.HandleFunc("POST /bots/{name}/reflexes", s.setReflexes)
	m.HandleFunc("GET /bots/{name}/reflexes/rules", s.listReflexRules)
	m.HandleFunc("POST /bots/{name}/reflexes/rules", s.upsertReflexRule)
	m.HandleFunc("PATCH /bots/{name}/reflexes/rules/{id}", s.editReflexRule)
	m.HandleFunc("DELETE /bots/{name}/reflexes/rules/{id}", s.deleteReflexRule)
	m.HandleFunc("POST /bots/{name}/reflex_add", s.upsertReflexRule)
	m.HandleFunc("POST /bots/{name}/reflex_edit", s.editReflexRule)
	m.HandleFunc("POST /bots/{name}/reflex_del", s.deleteReflexRule)
	m.HandleFunc("POST /bots/{name}/reflex_presets", s.installReflexPresets)

	m.HandleFunc("GET /memory", s.getMemoryHTTP)
	m.HandleFunc("POST /bots/{name}/poi_set", s.setPOIHTTP)
	m.HandleFunc("POST /bots/{name}/poi_del", s.delPOIHTTP)
	m.HandleFunc("POST /bots/{name}/zone_add", s.addZoneHTTP)
	m.HandleFunc("POST /bots/{name}/zone_del", s.delZoneHTTP)

	m.HandleFunc("GET /skills", s.listSkillsHTTP)
	m.HandleFunc("POST /skills", s.saveSkillHTTP)
	m.HandleFunc("POST /bots/{name}/skill_save", s.saveSkillHTTP)

	m.HandleFunc("GET /goals", s.listGoalsHTTP)
	m.HandleFunc("POST /goals", s.addGoalHTTP)
	m.HandleFunc("GET /blackboard", s.blackboardHTTP)
	m.HandleFunc("POST /bots/{name}/goal_add", s.addGoalHTTP)
	m.HandleFunc("POST /bots/{name}/goal_claim", s.claimGoalHTTP)
	m.HandleFunc("POST /bots/{name}/goal_done", s.finishGoalHTTP(true))
	m.HandleFunc("POST /bots/{name}/goal_fail", s.finishGoalHTTP(false))
	m.HandleFunc("POST /bots/{name}/goal_del", s.delGoalHTTP)

	m.HandleFunc("POST /bots/{name}/obtain", s.act("obtain", s.obtainAction))
	m.HandleFunc("POST /bots/{name}/chat", s.say(false))
	m.HandleFunc("POST /bots/{name}/plan", s.say(true))
	for name, f := range actionTable {
		m.HandleFunc("POST /bots/{name}/"+name, s.act(name, f))
	}
	return m
}

// posOrFeet reads x,y,z, or takes the block the bot's feet are in.
func posOrFeet(b *bot.Bot, p params) (cube.Pos, error) {
	if p.has("x") || p.has("y") || p.has("z") {
		return p.pos("")
	}
	f := b.Feet()
	return cube.PosFromVec3([3]float64{float64(f[0]), float64(f[1]) + 0.01, float64(f[2])}), nil
}

func cornerPos(p params, n string) (cube.Pos, error) {
	var out cube.Pos
	for i, axis := range []string{"x", "y", "z"} {
		k := axis + n
		if !p.has(k) {
			return out, bad("give the box corners x1,y1,z1 and x2,y2,z2")
		}
		f, err := p.num(k, 0)
		if err != nil {
			return out, err
		}
		out[i] = int(math.Floor(f))
	}
	return out, nil
}

func (s *Server) listBots(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	names := make([]string, 0, len(s.bots))
	for n := range s.bots {
		names = append(names, n)
	}
	s.mu.Unlock()
	sort.Strings(names)
	out := []map[string]any{}
	for _, n := range names {
		s.mu.Lock()
		e := s.bots[n]
		s.mu.Unlock()
		e.mu.Lock()
		item := map[string]any{"name": n, "connected": e.b != nil && !e.b.Closed(), "action": e.actName, "reconnect": e.keep}
		if e.lastErr != "" {
			item["last_error"] = e.lastErr
		}
		e.mu.Unlock()
		out = append(out, item)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) addBot(w http.ResponseWriter, r *http.Request) {
	p, err := readParams(r)
	if err != nil {
		s.fail(w, err, http.StatusBadRequest)
		return
	}
	name := p.str("name")
	keep := !p.has("reconnect") || p.boolean("reconnect")
	start := time.Now()
	err = s.Connect(r.Context(), name, keep)
	s.audit(name, "join", p, nil, err, time.Since(start))
	if err != nil {
		s.fail(w, err, http.StatusBadGateway)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": map[string]any{"name": name, "joined": true}})
}

func (s *Server) removeBot(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	s.mu.Lock()
	e := s.bots[name]
	delete(s.bots, name)
	s.mu.Unlock()
	if e == nil {
		s.fail(w, &apiError{http.StatusNotFound, "no bot " + name}, http.StatusNotFound)
		return
	}
	e.mu.Lock()
	e.keep = false
	if e.cancel != nil {
		e.cancel()
	}
	if e.b != nil {
		_ = e.b.Close()
	}
	e.mu.Unlock()
	s.audit(name, "leave", nil, nil, nil, 0)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// say sends a chat line, or with plan a "[Plan] ..." line (prefix in the chat language) announcing what
// the bot will do next.
func (s *Server) say(plan bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, err := readParams(r)
		if err != nil {
			s.fail(w, err, http.StatusBadRequest)
			return
		}
		e, b, err := s.entry(r.PathValue("name"))
		if err != nil {
			s.fail(w, err, http.StatusNotFound)
			return
		}
		text := p.str("text")
		if strings.TrimSpace(text) == "" {
			text = p.str("message")
		}
		line, err := s.sayText(e, b, text, plan)
		if err != nil {
			s.fail(w, err, http.StatusBadGateway)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": map[string]string{"sent": line}})
	}
}

// sayText sends one chat or plan line with the rate limits; it returns the line as sent.
func (s *Server) sayText(e *entry, b *bot.Bot, text string, plan bool) (string, error) {
	text = strings.Join(strings.Fields(text), " ") // one line
	if text == "" {
		return "", bad("give text=<message>")
	}
	limit := 200
	if plan {
		limit = 120
	}
	if r := []rune(text); len(r) > limit {
		text = string(r[:limit-1]) + "…"
	}
	e.chatMu.Lock()
	now := time.Now()
	interval, last := s.cfg.ChatInterval, e.lastChat
	if plan {
		interval, last = s.cfg.PlanInterval, e.lastPlan
	}
	if wait := interval - now.Sub(last); wait > 0 {
		e.chatMu.Unlock()
		return "", &apiError{http.StatusTooManyRequests, fmt.Sprintf("too soon: wait %.1fs (one %s every %v)", wait.Seconds(), map[bool]string{true: "plan", false: "chat line"}[plan], interval)}
	}
	// a plan line also counts as chat, and a chat line just before a plan does not block it for long
	if now.Sub(e.lastChat) < s.cfg.ChatInterval {
		e.chatMu.Unlock()
		return "", &apiError{http.StatusTooManyRequests, fmt.Sprintf("too soon after the last chat line: wait %.1fs", (s.cfg.ChatInterval - now.Sub(e.lastChat)).Seconds())}
	}
	e.lastChat = now
	line := text
	if plan {
		e.lastPlan, e.plan, e.planAt = now, text, now
		line = s.planPrefix() + " " + text
	}
	e.chatMu.Unlock()
	err := b.Chat(line)
	action := "chat"
	if plan {
		action = "plan"
	}
	s.audit(e.name, action, params{"text": text}, nil, err, 0)
	return line, err
}

func (s *Server) events(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
	since, err := p.num("since", -1)
	if err != nil {
		return nil, err
	}
	waitS, err := p.num("wait", 0)
	if err != nil {
		return nil, err
	}
	limit, err := p.int("limit", 100)
	if err != nil {
		return nil, err
	}
	mark := int64(since)
	if since < 0 {
		mark = max(0, b.Mark()-20) // the last 20
	}
	var list []bot.Event
	if waitS > 0 {
		list = b.WaitEvents(ctx, mark, time.Duration(min(waitS, 30)*float64(time.Second)))
	} else {
		list = b.Since(mark)
	}
	kinds := map[string]bool{}
	for _, k := range strings.Split(p.str("kinds"), ",") {
		if k = strings.TrimSpace(k); k != "" {
			kinds[k] = true
		}
	}
	out := []bot.Event{}
	for _, ev := range list {
		if len(kinds) == 0 || kinds[ev.Kind] {
			out = append(out, ev)
		}
	}
	if len(out) > limit {
		out = out[len(out)-limit:]
	}
	return map[string]any{"events": out, "next_since": b.Mark()}, nil
}

// eventStream streams bot events over Server-Sent Events (text/event-stream) until the client
// disconnects or the bot closes. Supports optional ?since=<seq>&kinds=chat,hurt,... query params.
func (s *Server) eventStream(w http.ResponseWriter, r *http.Request) {
	_, b, err := s.entry(r.PathValue("name"))
	if err != nil {
		s.fail(w, err, http.StatusNotFound)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		s.fail(w, fmt.Errorf("streaming unsupported"), http.StatusInternalServerError)
		return
	}
	p := params{}
	for k, v := range r.URL.Query() {
		if len(v) > 0 {
			p[k] = v[0]
		}
	}
	since, _ := p.num("since", -1)
	mark := int64(since)
	if since < 0 {
		mark = b.Mark()
	}
	kinds := map[string]bool{}
	for _, k := range strings.Split(p.str("kinds"), ",") {
		if k = strings.TrimSpace(k); k != "" {
			kinds[k] = true
		}
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	fmt.Fprintf(w, ": connected mark=%d\n\n", mark)
	flusher.Flush()

	ctx := r.Context()
	for {
		list := b.WaitEvents(ctx, mark, 15*time.Second)
		if ctx.Err() != nil {
			return
		}
		if len(list) == 0 {
			fmt.Fprint(w, ": keepalive\n\n")
			flusher.Flush()
			if b.Closed() {
				return
			}
			continue
		}
		for _, ev := range list {
			if ev.Seq > mark {
				mark = ev.Seq
			}
			if len(kinds) > 0 && !kinds[ev.Kind] {
				continue
			}
			raw, err := json.Marshal(ev)
			if err != nil {
				continue
			}
			fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", ev.Seq, ev.Kind, raw)
		}
		flusher.Flush()
		if b.Closed() {
			return
		}
	}
}

func entities(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
	radius, err := p.num("radius", 32)
	if err != nil {
		return nil, err
	}
	typ := strings.ToLower(p.str("type"))
	me := b.Feet()
	type ent struct {
		ID       uint64     `json:"id"`
		Type     string     `json:"type"`
		Name     string     `json:"name,omitempty"`
		Pos      [3]float64 `json:"pos"`
		Distance float64    `json:"distance"`
		Held     string     `json:"held,omitempty"`
		Player   bool       `json:"player,omitempty"`
		bot.ActorFacts
	}
	type item struct {
		ID       uint64     `json:"id"`
		Item     string     `json:"item"`
		Count    int        `json:"count"`
		Pos      [3]float64 `json:"pos"`
		Distance float64    `json:"distance"`
	}
	r2 := func(v float32) float64 { return math.Round(float64(v)*10) / 10 }
	var list []ent
	for _, a := range b.Actors() {
		d := float64(a.Pos.Sub(me).Len())
		if d > radius || a.Dead {
			continue
		}
		t := bot.ShortName(a.Type)
		if typ != "" && !strings.Contains(t, typ) && !strings.Contains(strings.ToLower(a.Name), typ) {
			continue
		}
		list = append(list, ent{ID: a.RuntimeID, Type: t, Name: a.Name, Pos: [3]float64{r2(a.Pos[0]), r2(a.Pos[1]), r2(a.Pos[2])},
			Distance: math.Round(d*10) / 10, Held: bot.ShortName(a.Held), Player: a.IsPlayer(), ActorFacts: b.Facts(a)})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Distance < list[j].Distance })
	var items []item
	for _, g := range b.GroundItems() {
		d := float64(g.Pos.Sub(me).Len())
		if d > radius {
			continue
		}
		if typ != "" && !strings.Contains(g.Name, typ) && typ != "item" {
			continue
		}
		items = append(items, item{ID: g.RuntimeID, Item: bot.ShortName(g.Name), Count: g.Count, Pos: [3]float64{r2(g.Pos[0]), r2(g.Pos[1]), r2(g.Pos[2])}, Distance: math.Round(d*10) / 10})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Distance < items[j].Distance })
	if list == nil {
		list = []ent{}
	}
	if items == nil {
		items = []item{}
	}
	return map[string]any{"entities": list, "items": items}, nil
}
