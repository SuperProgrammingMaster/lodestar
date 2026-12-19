package api

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/dop251/goja"
)

func TestScriptRunsWithoutBot(t *testing.T) {
	s := New(Config{})
	e := &entry{name: "nobot", act: make(chan struct{}, 1)}
	s.bots["nobot"] = e
	code := `log("hi", {a: 1}); var err = ""; try { bot.state() } catch (x) { err = x.message }; log("err:", err); sleep(20); return {sum: 1 + 1, err: err, names: typeof bot.useBlock + typeof bot.goto + typeof bot.find}`
	prog, err := goja.Compile("t", wrapScript(code), false)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	run := &scriptRun{ID: "t1", Started: time.Now(), status: "running", cancel: cancel, done: make(chan struct{})}
	e.script = run
	s.execScript(ctx, e, run, prog, map[string]any{"n": 3})
	v := run.view(0)
	if v["status"] != "done" {
		t.Fatalf("status %v: %v", v["status"], v["error"])
	}
	res := v["result"].(map[string]any)
	if res["sum"].(float64) != 2 || !strings.Contains(res["err"].(string), "not connected") || res["names"] != "functionfunctionfunction" {
		t.Fatalf("result %v", res)
	}
	logs := v["logs"].([]string)
	if len(logs) != 2 || !strings.Contains(logs[0], `hi {"a":1}`) {
		t.Fatalf("logs %q", logs)
	}
	if e.script != nil || len(e.scripts) != 1 {
		t.Fatal("script not moved to history")
	}
}

func TestScriptStops(t *testing.T) {
	s := New(Config{})
	e := &entry{name: "nobot", act: make(chan struct{}, 1)}
	s.bots["nobot"] = e
	prog, _ := goja.Compile("t", wrapScript(`while (true) {}`), false)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	run := &scriptRun{ID: "t2", Started: time.Now(), status: "running", cancel: cancel, done: make(chan struct{})}
	s.execScript(ctx, e, run, prog, nil)
	if v := run.view(0); v["status"] != "timeout" {
		t.Fatalf("status %v", v["status"])
	}
}

func TestJSName(t *testing.T) {
	if jsName("use_block") != "useBlock" || jsName("goto") != "goto" || jsName("close_container") != "closeContainer" {
		t.Fatal(jsName("use_block"))
	}
}
