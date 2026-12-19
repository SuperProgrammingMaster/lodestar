package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/dop251/goja"
	"github.com/go-gl/mathgl/mgl32"
	"github.com/google/uuid"

	"github.com/SuperProgrammingMaster/lodestar/internal/bot"
)

// Scripts let the agent hand the bot a small JavaScript program that combines the primitives at tick speed:
// pillaring, a mining loop, a farm round, "fight until the zombie is dead, then collect". A script calls
// the same actions and reads as the HTTP API (with the same fairness checks), so it cannot do anything
// the agent could not do call by call; it only removes the model's latency between the calls.
//
// While a script runs it owns the bot's actions: HTTP actions get 409 busy, reads keep working, and
// POST /bots/{name}/stop ends the script. Reflexes may still step in between two of its actions.

const (
	maxScriptLogs    = 400
	maxScriptHistory = 20
	defaultScriptS   = 600
	maxScriptS       = 3600
)

var scriptNameRE = regexp.MustCompile(`^[a-z0-9_]{1,40}$`)

type scriptRun struct {
	ID      string
	Name    string // library name, "" for inline code
	Started time.Time

	mu        sync.Mutex
	ended     time.Time
	status    string // running, done, failed, stopped, timeout
	result    any
	errText   string
	logs      []string
	dropped   int // log lines dropped from the front
	actions   int
	current   string // action running now
	verified  *bool
	invDelta  map[string]int
	verifyErr string
	cancel    context.CancelFunc
	done      chan struct{}
}

func (r *scriptRun) log(line string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(line) > 500 {
		line = line[:500] + "…"
	}
	r.logs = append(r.logs, time.Now().Format("15:04:05.000")+" "+line)
	if len(r.logs) > maxScriptLogs {
		n := len(r.logs) - maxScriptLogs
		r.logs = append([]string(nil), r.logs[n:]...)
		r.dropped += n
	}
}

// view is the script as the API shows it; logs from line logSince on (counting dropped lines).
func (r *scriptRun) view(logSince int) map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := map[string]any{"id": r.ID, "status": r.status, "started": r.Started.Format(time.RFC3339), "actions": r.actions}
	if r.Name != "" {
		out["name"] = r.Name
	}
	if r.status == "running" {
		out["running_s"] = round1(time.Since(r.Started).Seconds())
		if r.current != "" {
			out["current_action"] = r.current
		}
	} else {
		out["took_s"] = round1(r.ended.Sub(r.Started).Seconds())
	}
	if r.result != nil {
		out["result"] = r.result
	}
	if r.errText != "" {
		out["error"] = r.errText
	}
	if r.verified != nil {
		out["verified"] = *r.verified
	}
	if len(r.invDelta) > 0 {
		out["inv_delta"] = r.invDelta
	}
	if r.verifyErr != "" {
		out["verify_error"] = r.verifyErr
	}
	from := max(0, logSince-r.dropped)
	if from > len(r.logs) {
		from = len(r.logs)
	}
	out["logs"] = append([]string{}, r.logs[from:]...)
	out["next_log"] = r.dropped + len(r.logs)
	if r.dropped > 0 && logSince < r.dropped {
		out["logs_dropped"] = r.dropped - max(0, logSince)
	}
	return out
}

func round1(v float64) float64 { return float64(int64(v*10+0.5)) / 10 }

// ---- library ---------------------------------------------------------------------------------------

func (s *Server) scriptDir() string {
	if s.cfg.ScriptDir != "" {
		return s.cfg.ScriptDir
	}
	return filepath.Join("data", "scripts")
}

type savedScript struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Code        string `json:"code,omitempty"`
	Bytes       int    `json:"bytes"`
	Modified    string `json:"modified"`
}

func (s *Server) loadScript(name string) (savedScript, error) {
	if !scriptNameRE.MatchString(name) {
		return savedScript{}, bad("script names are 1-40 lowercase letters, digits or _")
	}
	path := filepath.Join(s.scriptDir(), name+".js")
	b, err := os.ReadFile(path)
	if err != nil {
		return savedScript{}, &apiError{http.StatusNotFound, "no saved script " + name + " (GET /scripts lists them)"}
	}
	st, _ := os.Stat(path)
	code := string(b)
	return savedScript{Name: name, Description: describeScript(code), Code: code, Bytes: len(b), Modified: st.ModTime().Format(time.RFC3339)}, nil
}

// describeScript takes the description from a first line "// description: ...".
func describeScript(code string) string {
	first, _, _ := strings.Cut(code, "\n")
	if d, ok := strings.CutPrefix(strings.TrimSpace(first), "// description:"); ok {
		return strings.TrimSpace(d)
	}
	return ""
}

func (s *Server) listScripts(w http.ResponseWriter, r *http.Request) {
	files, _ := filepath.Glob(filepath.Join(s.scriptDir(), "*.js"))
	out := []savedScript{}
	for _, f := range files {
		name := strings.TrimSuffix(filepath.Base(f), ".js")
		if sc, err := s.loadScript(name); err == nil {
			sc.Code = ""
			out = append(out, sc)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) getScript(w http.ResponseWriter, r *http.Request) {
	sc, err := s.loadScript(r.PathValue("script"))
	if err != nil {
		s.fail(w, err, http.StatusNotFound)
		return
	}
	writeJSON(w, http.StatusOK, sc)
}

func (s *Server) saveScript(w http.ResponseWriter, r *http.Request) {
	p, err := readParams(r)
	if err != nil {
		s.fail(w, err, http.StatusBadRequest)
		return
	}
	name, code := p.str("name"), p.str("code")
	if !scriptNameRE.MatchString(name) {
		s.fail(w, bad("give name=<1-40 lowercase letters, digits or _>"), http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(code) == "" || len(code) > 200_000 {
		s.fail(w, bad("give code=<JavaScript>, at most 200 kB"), http.StatusBadRequest)
		return
	}
	if d := strings.TrimSpace(p.str("description")); d != "" && describeScript(code) == "" {
		code = "// description: " + strings.Join(strings.Fields(d), " ") + "\n" + code
	}
	if _, err := goja.Compile(name, wrapScript(code), false); err != nil {
		s.fail(w, bad("syntax error: %v", err), http.StatusBadRequest)
		return
	}
	if err := os.MkdirAll(s.scriptDir(), 0o755); err != nil {
		s.fail(w, err, http.StatusInternalServerError)
		return
	}
	if err := os.WriteFile(filepath.Join(s.scriptDir(), name+".js"), []byte(code), 0o644); err != nil {
		s.fail(w, err, http.StatusInternalServerError)
		return
	}
	s.audit("", "script_save", params{"name": name, "bytes": len(code)}, nil, nil, 0)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": map[string]any{"saved": name, "bytes": len(code)}})
}

func (s *Server) deleteScript(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("script")
	if _, err := s.loadScript(name); err != nil {
		s.fail(w, err, http.StatusNotFound)
		return
	}
	if err := os.Remove(filepath.Join(s.scriptDir(), name+".js")); err != nil {
		s.fail(w, err, http.StatusInternalServerError)
		return
	}
	s.audit("", "script_delete", params{"name": name}, nil, nil, 0)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": map[string]any{"deleted": name}})
}

// ---- running ---------------------------------------------------------------------------------------

// wrapScript makes the code a function body, so a script can `return` its result.
func wrapScript(code string) string { return "(function(){\n" + code + "\n})()" }

func (s *Server) runScriptHTTP(w http.ResponseWriter, r *http.Request) {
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
	code, name := p.str("code"), ""
	if code == "" {
		name = p.str("name")
		if name == "" {
			s.fail(w, bad("give code=<JavaScript> or name=<saved script>"), http.StatusBadRequest)
			return
		}
		sc, err := s.loadScript(name)
		if err != nil {
			s.fail(w, err, http.StatusNotFound)
			return
		}
		code = sc.Code
	}
	timeout, err := p.int("timeout_s", defaultScriptS)
	if err != nil {
		s.fail(w, err, http.StatusBadRequest)
		return
	}
	timeout = max(1, min(timeout, maxScriptS))
	var args any
	if p.has("args") {
		switch v := p["args"].(type) {
		case string:
			if json.Unmarshal([]byte(v), &args) != nil {
				args = v
			}
		default:
			raw, _ := json.Marshal(v)
			_ = json.Unmarshal(raw, &args)
		}
	}
	run, err := s.startScript(e, b, name, code, args, time.Duration(timeout)*time.Second)
	if err != nil {
		s.fail(w, err, http.StatusConflict)
		return
	}
	waitS, _ := p.num("wait_s", 0)
	if waitS > 0 {
		select {
		case <-run.done:
		case <-time.After(time.Duration(min(waitS, 60) * float64(time.Second))):
		case <-r.Context().Done():
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": run.view(0)})
}

func (s *Server) startScript(e *entry, b *bot.Bot, name, code string, args any, timeout time.Duration) (*scriptRun, error) {
	prog, err := goja.Compile(name, wrapScript(code), false)
	if err != nil {
		return nil, bad("syntax error: %v", err)
	}
	e.mu.Lock()
	if e.script != nil {
		id := e.script.ID
		e.mu.Unlock()
		return nil, &apiError{http.StatusConflict, fmt.Sprintf("script %s is still running (POST /bots/%s/stop ends it)", id, e.name)}
	}
	if e.actName != "" && !strings.HasPrefix(e.actBy, "reflex:") {
		cur := e.actName
		e.mu.Unlock()
		return nil, &apiError{http.StatusConflict, fmt.Sprintf("%s is busy with %s; wait for it or stop it first", e.name, cur)}
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	run := &scriptRun{ID: uuid.NewString()[:8], Name: name, Started: time.Now(), status: "running", cancel: cancel, done: make(chan struct{})}
	e.script = run
	e.mu.Unlock()
	s.audit(e.name, "script_start", params{"id": run.ID, "name": name, "bytes": len(code), "timeout_s": timeout.Seconds()}, nil, nil, 0)
	b.Note(bot.KindScript, "start "+run.ID+" "+name)
	go s.execScript(ctx, e, run, prog, args)
	return run, nil
}

func (s *Server) execScript(ctx context.Context, e *entry, run *scriptRun, prog *goja.Program, args any) {
	var beforeInv map[string]int
	var beforePos mgl32.Vec3
	e.mu.Lock()
	b0 := e.b
	e.mu.Unlock()
	if b0 != nil && !b0.Closed() {
		beforeInv = b0.Inventory().Totals
		beforePos = b0.Feet()
	}

	vm := goja.New()
	vm.SetFieldNameMapper(goja.TagFieldNameMapper("json", true))
	stopWatch := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			vm.Interrupt(ctx.Err())
		case <-stopWatch:
		}
	}()
	env := &scriptEnv{s: s, e: e, run: run, vm: vm, ctx: ctx}
	var result goja.Value
	err := env.install(args)
	if err == nil {
		result, err = vm.RunProgram(prog)
	}
	close(stopWatch)

	status, errText := "done", ""
	var res any
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		status, errText = "timeout", "the script ran out of time"
	case ctx.Err() != nil:
		status, errText = "stopped", "stopped"
	case err != nil:
		status, errText = "failed", scriptError(err)
	default:
		if result != nil && !goja.IsUndefined(result) && !goja.IsNull(result) {
			res = plainJSON(result.Export())
		}
	}
	run.cancel()

	var verifiedPtr *bool
	var invDelta map[string]int
	var verifyErr string
	if run.Name != "" {
		e.mu.Lock()
		b1 := e.b
		e.mu.Unlock()
		afterInv := beforeInv
		afterPos := beforePos
		if b1 != nil && !b1.Closed() {
			afterInv = b1.Inventory().Totals
			afterPos = b1.Feet()
		}
		v, delta, verr := s.recordSkillOutcome(run.Name, beforeInv, afterInv, beforePos, afterPos, errText)
		verifiedPtr, invDelta, verifyErr = &v, delta, verr
	}

	run.mu.Lock()
	run.status, run.errText, run.result, run.ended, run.current = status, errText, res, time.Now(), ""
	run.verified, run.invDelta, run.verifyErr = verifiedPtr, invDelta, verifyErr
	run.mu.Unlock()
	close(run.done)
	e.mu.Lock()
	if e.script == run {
		e.script = nil
	}
	e.scripts = append(e.scripts, run)
	if len(e.scripts) > maxScriptHistory {
		e.scripts = e.scripts[len(e.scripts)-maxScriptHistory:]
	}
	b := e.b
	e.mu.Unlock()
	if b != nil {
		b.Note(bot.KindScript, "end "+run.ID+" "+status+" "+errText)
	}
	s.audit(e.name, "script_end", params{"id": run.ID, "status": status}, res, nilIfEmpty(errText), time.Since(run.Started))
}

func nilIfEmpty(s string) error {
	if s == "" {
		return nil
	}
	return errors.New(s)
}

func scriptError(err error) string {
	var ex *goja.Exception
	if errors.As(err, &ex) {
		return ex.String()
	}
	return err.Error()
}

// plainJSON turns a value into what encoding/json gives back (maps, slices, float64, ...).
func plainJSON(v any) any {
	raw, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	var out any
	_ = json.Unmarshal(raw, &out)
	return out
}

// ---- the JavaScript environment --------------------------------------------------------------------

type scriptEnv struct {
	s   *Server
	e   *entry
	run *scriptRun
	vm  *goja.Runtime
	ctx context.Context
}

func (env *scriptEnv) bot() (*bot.Bot, error) {
	_, b, err := env.s.entry(env.e.name)
	return b, err
}

func (env *scriptEnv) throw(err error) {
	panic(env.vm.NewGoError(err))
}

func (env *scriptEnv) value(v any) goja.Value { return env.vm.ToValue(plainJSON(v)) }

func (env *scriptEnv) params(v goja.Value) params {
	p := params{}
	if v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
		return p
	}
	if m, ok := plainJSON(v.Export()).(map[string]any); ok {
		for k, x := range m {
			p[k] = x
		}
	}
	return p
}

func (env *scriptEnv) do(name string, p params) (any, error) {
	var f actFn
	if name == "obtain" {
		f = env.s.obtainAction
	} else {
		var ok bool
		f, ok = actionTable[name]
		if !ok {
			return nil, fmt.Errorf("no action %q", name)
		}
	}
	b, err := env.bot()
	if err != nil {
		return nil, err
	}
	env.run.mu.Lock()
	env.run.actions++
	env.run.current = name
	env.run.mu.Unlock()
	v, err := env.s.runAction(env.ctx, env.e, b, name, f, p, "script:"+env.run.ID, true)
	env.run.mu.Lock()
	env.run.current = ""
	env.run.mu.Unlock()
	if env.ctx.Err() != nil {
		panic(env.vm.NewGoError(env.ctx.Err()))
	}
	return v, err
}

func (env *scriptEnv) get(name string, p params) (any, error) {
	f, ok := env.s.reads()[name]
	if !ok {
		return nil, fmt.Errorf("no read %q", name)
	}
	b, err := env.bot()
	if err != nil {
		return nil, err
	}
	return f(env.ctx, b, env.e, p)
}

func (env *scriptEnv) sleep(ms int64) {
	if ms <= 0 {
		return
	}
	select {
	case <-env.ctx.Done():
		panic(env.vm.NewGoError(env.ctx.Err()))
	case <-time.After(time.Duration(ms) * time.Millisecond):
	}
}

func (env *scriptEnv) install(args any) error {
	vm := env.vm
	o := vm.NewObject()
	set := func(k string, v any) {
		if err := o.Set(k, v); err != nil {
			panic(err)
		}
	}
	set("name", env.e.name)
	set("do", func(name string, p goja.Value) goja.Value {
		v, err := env.do(name, env.params(p))
		if err != nil {
			env.throw(err)
		}
		return env.value(v)
	})
	set("try", func(name string, p goja.Value) goja.Value {
		v, err := env.do(name, env.params(p))
		out := map[string]any{"ok": err == nil, "result": v}
		if err != nil {
			out["error"] = err.Error()
		}
		return env.value(out)
	})
	set("get", func(name string, p goja.Value) goja.Value {
		v, err := env.get(name, env.params(p))
		if err != nil {
			env.throw(err)
		}
		return env.value(v)
	})
	// bot.goto({...}), bot.break({...}), ... for every action; bot.state(), bot.find({...}), ... for every read
	for name := range actionTable {
		f := func(p goja.Value) goja.Value {
			v, err := env.do(name, env.params(p))
			if err != nil {
				env.throw(err)
			}
			return env.value(v)
		}
		set(name, f)
		set(jsName(name), f)
	}
	for name := range env.s.reads() {
		f := func(p goja.Value) goja.Value {
			v, err := env.get(name, env.params(p))
			if err != nil {
				env.throw(err)
			}
			return env.value(v)
		}
		set(name, f)
		set(jsName(name), f)
	}
	set("chat", func(text string) {
		if err := env.say(text, false); err != nil {
			env.throw(err)
		}
	})
	set("plan", func(text string) {
		if err := env.say(text, true); err != nil {
			env.throw(err)
		}
	})
	// instant, no action lock: what a player does with keys and mouse between actions
	set("keys", func(c goja.Value, ms int64) {
		b, err := env.bot()
		if err != nil {
			env.throw(err)
		}
		p := env.params(c)
		st := b.Status()
		ctl := bot.Control{Yaw: st.Yaw, Pitch: st.Pitch, Jump: p.boolean("jump"), Sprint: p.boolean("sprint"), Sneak: p.boolean("sneak")}
		ctl.Forward, _ = p.num("forward", 0)
		ctl.Strafe, _ = p.num("strafe", 0)
		if p.has("yaw") {
			y, _ := p.num("yaw", 0)
			ctl.Yaw = float32(y)
		}
		if p.has("pitch") {
			y, _ := p.num("pitch", 0)
			ctl.Pitch = float32(y)
		}
		b.SetControl(ctl, time.Duration(max(0, min(ms, 60000)))*time.Millisecond)
	})
	set("release", func() {
		if b, err := env.bot(); err == nil {
			b.Stop()
		}
	})
	set("lookAt", func(x, y, z float64) {
		b, err := env.bot()
		if err != nil {
			env.throw(err)
		}
		b.LookAt(mgl32.Vec3{float32(x), float32(y), float32(z)})
	})
	set("status", func() goja.Value {
		b, err := env.bot()
		if err != nil {
			env.throw(err)
		}
		return env.value(b.Status())
	})
	set("pos", func() goja.Value {
		b, err := env.bot()
		if err != nil {
			env.throw(err)
		}
		f := b.Feet()
		return env.value(map[string]float64{"x": float64(f[0]), "y": float64(f[1]), "z": float64(f[2])})
	})
	set("mark", func() int64 {
		b, err := env.bot()
		if err != nil {
			env.throw(err)
		}
		return b.Mark()
	})
	set("since", func(mark int64) goja.Value {
		b, err := env.bot()
		if err != nil {
			env.throw(err)
		}
		return env.value(b.Since(mark))
	})
	// bot.waitFor("hurt,died", 5000) -> the first such event after now, or null
	set("waitFor", func(kinds string, ms int64) goja.Value {
		b, err := env.bot()
		if err != nil {
			env.throw(err)
		}
		want := map[string]bool{}
		for _, k := range strings.Split(kinds, ",") {
			if k = strings.TrimSpace(k); k != "" {
				want[k] = true
			}
		}
		ev, ok := b.Wait(env.ctx, b.Mark(), time.Duration(max(0, min(ms, 600000)))*time.Millisecond, func(e bot.Event) bool { return len(want) == 0 || want[e.Kind] })
		if env.ctx.Err() != nil {
			panic(env.vm.NewGoError(env.ctx.Err()))
		}
		if !ok {
			return goja.Null()
		}
		return env.value(ev)
	})
	if err := vm.Set("bot", o); err != nil {
		return err
	}
	_ = vm.Set("args", env.value(args))
	_ = vm.Set("sleep", func(ms int64) { env.sleep(ms) })
	_ = vm.Set("tick", func() { env.sleep(50) })
	_ = vm.Set("now", func() int64 { return time.Now().UnixMilli() })
	logf := func(call goja.FunctionCall) goja.Value {
		parts := make([]string, len(call.Arguments))
		for i, a := range call.Arguments {
			if o, ok := a.(*goja.Object); ok && o.ClassName() != "Function" {
				raw, err := json.Marshal(o.Export())
				if err == nil {
					parts[i] = string(raw)
					continue
				}
			}
			parts[i] = a.String()
		}
		env.run.log(strings.Join(parts, " "))
		return goja.Undefined()
	}
	_ = vm.Set("log", logf)
	console := vm.NewObject()
	_ = console.Set("log", logf)
	_ = vm.Set("console", console)
	// notify("text") puts a line in the bot's event log, so the agent waiting on events sees it
	_ = vm.Set("notify", func(text string) {
		env.run.log("notify: " + text)
		if b, err := env.bot(); err == nil {
			b.Note(bot.KindScript, env.run.ID+": "+text)
		}
	})
	// include("name") runs a saved script here, for shared helper functions
	_ = vm.Set("include", func(name string) {
		sc, err := env.s.loadScript(name)
		if err != nil {
			env.throw(err)
		}
		if _, err := vm.RunScript(name, sc.Code); err != nil {
			panic(err)
		}
	})
	return nil
}

// jsName turns use_block into useBlock and keeps the API spelling available too (bot.use_block).
func jsName(name string) string {
	parts := strings.Split(name, "_")
	for i := 1; i < len(parts); i++ {
		if parts[i] != "" {
			parts[i] = strings.ToUpper(parts[i][:1]) + parts[i][1:]
		}
	}
	return strings.Join(parts, "")
}

func (env *scriptEnv) say(text string, plan bool) error {
	_, b, err := env.s.entry(env.e.name)
	if err != nil {
		return err
	}
	_, err = env.s.sayText(env.e, b, text, plan)
	return err
}

// ---- script endpoints on a bot ---------------------------------------------------------------------

func (s *Server) botScripts(w http.ResponseWriter, r *http.Request) {
	e, _, err := s.entry(r.PathValue("name"))
	if e == nil {
		s.fail(w, err, http.StatusNotFound)
		return
	}
	e.mu.Lock()
	list := append([]*scriptRun{}, e.scripts...)
	if e.script != nil {
		list = append(list, e.script)
	}
	e.mu.Unlock()
	out := []map[string]any{}
	for i := len(list) - 1; i >= 0; i-- {
		v := list[i].view(1 << 30)
		delete(v, "logs")
		out = append(out, v)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) botScript(w http.ResponseWriter, r *http.Request) {
	e, _, err := s.entry(r.PathValue("name"))
	if e == nil {
		s.fail(w, err, http.StatusNotFound)
		return
	}
	p, _ := readParams(r)
	id := r.PathValue("id")
	e.mu.Lock()
	var run *scriptRun
	if e.script != nil && (e.script.ID == id || id == "current") {
		run = e.script
	}
	for i := len(e.scripts) - 1; run == nil && i >= 0; i-- {
		if e.scripts[i].ID == id || id == "last" {
			run = e.scripts[i]
		}
	}
	e.mu.Unlock()
	if run == nil {
		s.fail(w, &apiError{http.StatusNotFound, "no script " + id + " (GET /bots/" + e.name + "/scripts lists them)"}, http.StatusNotFound)
		return
	}
	if waitS, _ := p.num("wait", 0); waitS > 0 {
		select {
		case <-run.done:
		case <-time.After(time.Duration(min(waitS, 30) * float64(time.Second))):
		case <-r.Context().Done():
		}
	}
	since, _ := p.int("log_since", 0)
	writeJSON(w, http.StatusOK, run.view(since))
}

// actionTable is the action map, built once.
var actionTable = actions()
