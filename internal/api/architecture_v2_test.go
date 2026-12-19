package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/go-gl/mathgl/mgl32"

	"github.com/SuperProgrammingMaster/lodestar/internal/bot"
)

func newTestServerWithBot(t *testing.T, botName string) (*Server, *entry, http.Handler) {
	t.Helper()
	dir := t.TempDir()
	s := New(Config{StateDir: dir, ScriptDir: dir + "/scripts"})
	e := &entry{name: botName, srv: s, act: make(chan struct{}, 1)}
	e.reflex.cfg = defaultReflexes()
	e.reflex.activePriority = -1
	s.bots[botName] = e
	return s, e, s.routes()
}

func TestProgrammableReflexCRUDAndGuardrails(t *testing.T) {
	s, e, h := newTestServerWithBot(t, "Gemini")

	// 1. Add a locked declarative + JS reflex rule via CLI-friendly reflex_add
	addBody := `{
		"id": "nether_ghast",
		"priority": 8,
		"urgent": true,
		"locked": true,
		"cooldown_ms": 50,
		"description": "shield against ghast in nether",
		"when": {"dimension": "nether", "mob_type": "ghast", "mob_within": 24},
		"action": "auto_shield"
	}`
	req := httptest.NewRequest(http.MethodPost, "/bots/Gemini/reflex_add", bytes.NewBufferString(addBody))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("reflex_add status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Verify cooldown clamped to minReflexCooldownMs (200)
	e.reflex.mu.Lock()
	if len(e.reflex.rules) != 1 || e.reflex.rules[0].CooldownMs != minReflexCooldownMs {
		t.Fatalf("expected 1 rule with clamped cooldown %d, got %+v", minReflexCooldownMs, e.reflex.rules)
	}
	rule := e.reflex.rules[0]
	e.reflex.mu.Unlock()

	// Verify condition matching
	snapMatch := &reflexSnapshot{
		st:      bot.Status{Dimension: "nether"},
		nearest: map[string]float64{"ghast": 15},
	}
	if ok, err := rule.matches(snapMatch); err != nil || !ok {
		t.Fatalf("expected nether_ghast to match, ok=%v err=%v", ok, err)
	}
	snapOverworld := &reflexSnapshot{
		st:      bot.Status{Dimension: "overworld"},
		nearest: map[string]float64{"ghast": 15},
	}
	if ok, err := rule.matches(snapOverworld); err != nil || ok {
		t.Fatalf("expected overworld not to match, ok=%v err=%v", ok, err)
	}

	// 2. Locked rule cannot be deleted without force=true
	req = httptest.NewRequest(http.MethodDelete, "/bots/Gemini/reflexes/rules/nether_ghast", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("deleting locked rule without force should be 409, got %d", rec.Code)
	}

	// 3. Edit rule priority & disable via PATCH
	req = httptest.NewRequest(http.MethodPatch, "/bots/Gemini/reflexes/rules/nether_ghast", bytes.NewBufferString(`{"priority":12,"enabled":false}`))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH reflex rule status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 4. Reload from disk into a fresh server and verify persistence
	s2 := New(Config{StateDir: s.cfg.StateDir})
	e2 := &entry{name: "Gemini", srv: s2, act: make(chan struct{}, 1)}
	e2.reflex.cfg = defaultReflexes()
	s2.loadBotReflexes(e2)
	if len(e2.reflex.rules) != 1 || e2.reflex.rules[0].Priority != 12 || e2.reflex.rules[0].Enabled {
		t.Fatalf("persisted rule mismatch: %+v", e2.reflex.rules)
	}

	// 5. Test WhenJS 15ms timeout guardrail against infinite loop
	badJS := &ReflexRule{
		ID:      "inf_loop",
		Enabled: true,
		WhenJS:  "(function(){ while(true){} })()",
		Action:  "eat_best_food",
	}
	if err := badJS.compile(); err != nil {
		t.Fatalf("compile failed: %v", err)
	}
	if _, err := badJS.matches(&reflexSnapshot{}); err == nil {
		t.Fatal("expected infinite loop when_js to time out with error")
	}

	// 6. Force delete succeeds
	req = httptest.NewRequest(http.MethodPost, "/bots/Gemini/reflex_del", bytes.NewBufferString(`{"id":"nether_ghast","force":true}`))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("force reflex_del status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestWorldMemoryContainersPOIsAndZones(t *testing.T) {
	s, _, h := newTestServerWithBot(t, "Gemini")

	// Record 2 chests with iron_ingot at different distances
	s.recordContainer("Gemini", "overworld", cube.Pos{10, 64, 10}, "chest", []bot.ItemView{{Name: "iron_ingot", Count: 12}})
	s.recordContainer("Gemini", "overworld", cube.Pos{100, 64, 100}, "chest", []bot.ItemView{{Name: "iron_ingot", Count: 64}})
	s.recordContainer("Gemini", "nether", cube.Pos{5, 64, 5}, "chest", []bot.ItemView{{Name: "iron_ingot", Count: 5}})

	found := s.findContainersWithItem("overworld", "iron_ingot", mgl32.Vec3{0, 64, 0}, 50)
	if len(found) != 1 || found[0].Pos != [3]int{10, 64, 10} {
		t.Fatalf("expected 1 nearby overworld chest at (10,64,10), got %+v", found)
	}

	// Add POI & ProtectedZone via HTTP
	req := httptest.NewRequest(http.MethodPost, "/bots/Gemini/poi_set", bytes.NewBufferString(`{"name":"base","tag":"base","x":10,"y":64,"z":10,"note":"main house"}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("poi_set status=%d body=%s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodPost, "/bots/Gemini/zone_add", bytes.NewBufferString(`{"name":"spawn_house","dim":"overworld","x1":0,"y1":60,"z1":0,"x2":20,"y2":80,"z2":20}`))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("zone_add status=%d body=%s", rec.Code, rec.Body.String())
	}

	if z := s.checkProtectedZone("overworld", cube.Pos{10, 65, 10}); z != "spawn_house" {
		t.Fatalf("expected spawn_house, got %q", z)
	}
	if z := s.checkProtectedZone("overworld", cube.Pos{50, 65, 50}); z != "" {
		t.Fatalf("expected unprotected outside zone, got %q", z)
	}
	if z := s.checkProtectedBox("overworld", cube.Pos{19, 64, 19}, cube.Pos{25, 70, 25}); z != "spawn_house" {
		t.Fatalf("expected overlapping box to be blocked by spawn_house, got %q", z)
	}

	// Verify persistence across server reload
	s2 := New(Config{StateDir: s.cfg.StateDir})
	if z := s2.checkProtectedZone("overworld", cube.Pos{5, 64, 5}); z != "spawn_house" {
		t.Fatalf("expected persisted zone after reload, got %q", z)
	}
}

func TestVerifiedSkillLibraryPreventsErrorFossilization(t *testing.T) {
	s, _, h := newTestServerWithBot(t, "Gemini")

	body := `{
		"name": "chop_oak",
		"description": "chop nearby oak",
		"tags": "wood,early",
		"expect_item_gain": {"oak_log": 2},
		"code": "return 1;"
	}`
	req := httptest.NewRequest(http.MethodPost, "/bots/Gemini/skill_save", bytes.NewBufferString(body))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("skill_save status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 1st run succeeds (gained +3 oak_log >= 2)
	ok, delta, verr := s.recordSkillOutcome("chop_oak", map[string]int{"oak_log": 1}, map[string]int{"oak_log": 4}, mgl32.Vec3{}, mgl32.Vec3{}, "")
	if !ok || delta["oak_log"] != 3 || verr != "" {
		t.Fatalf("expected verified pass, got ok=%v delta=%v verr=%q", ok, delta, verr)
	}

	// 3 consecutive runs gain 0 oak_log -> objective post-check fails -> skill auto-flagged degraded!
	for i := 0; i < 3; i++ {
		ok, _, verr = s.recordSkillOutcome("chop_oak", map[string]int{"oak_log": 4}, map[string]int{"oak_log": 4}, mgl32.Vec3{}, mgl32.Vec3{}, "")
		if ok || verr == "" {
			t.Fatalf("expected post-check failure on run %d", i)
		}
	}

	// healthy_only=true should now filter out the degraded skill
	req = httptest.NewRequest(http.MethodGet, "/skills?healthy_only=true", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var list []map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &list)
	if len(list) != 0 {
		t.Fatalf("expected degraded skill to be filtered by healthy_only=true, got %+v", list)
	}
}

func TestGoalQueueReplanGovernorAndBlackboard(t *testing.T) {
	s, e, h := newTestServerWithBot(t, "Gemini")

	// Add goal and claim it
	req := httptest.NewRequest(http.MethodPost, "/bots/Gemini/goal_add", bytes.NewBufferString(`{"title":"Mine 16 iron","priority":10,"claim":true}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("goal_add status=%d body=%s", rec.Code, rec.Body.String())
	}
	var addResp struct {
		Result Goal `json:"result"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &addResp)
	gid := addResp.Result.ID
	if gid == "" {
		t.Fatal("expected goal ID")
	}

	// 3 consecutive goal failures auto-mark blocked with replan_warning
	for i := 0; i < 3; i++ {
		req = httptest.NewRequest(http.MethodPost, "/bots/Gemini/goal_fail", bytes.NewBufferString(`{"id":"`+gid+`","error":"no cave nearby"}`))
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("goal_fail %d status=%d body=%s", i, rec.Code, rec.Body.String())
		}
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte("REPLAN GOVERNOR")) {
		t.Fatalf("expected REPLAN GOVERNOR warning after 3 goal fails: %s", rec.Body.String())
	}

	// Action-level ReplanGovernor stall detection
	for i := 0; i < 2; i++ {
		if w := e.recordActionOutcome("goto", errors.New("no walkable path")); w != "" {
			t.Fatalf("unexpected early stall warning on attempt %d: %s", i+1, w)
		}
	}
	if w := e.recordActionOutcome("goto", errors.New("no walkable path")); w == "" {
		t.Fatal("expected STALL DETECTED warning on 3rd consecutive failure")
	}
	if e.stallWarning() == "" {
		t.Fatal("expected active stallWarning()")
	}
	// Success clears stall
	e.recordActionOutcome("goto", nil)
	if e.stallWarning() != "" {
		t.Fatal("expected stallWarning() cleared after success")
	}

	// Blackboard endpoint returns bots + memory counts
	_ = s
	req = httptest.NewRequest(http.MethodGet, "/blackboard", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte("Gemini")) {
		t.Fatalf("blackboard status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestReflexPresets(t *testing.T) {
	_, e, h := newTestServerWithBot(t, "Gemini")

	// Install presets first time
	req := httptest.NewRequest(http.MethodPost, "/bots/Gemini/reflex_presets", bytes.NewBufferString(`{}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("reflex_presets status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte("nether_ghast_shield")) || !bytes.Contains(rec.Body.Bytes(), []byte("auto_torch_dark")) {
		t.Fatalf("expected presets installed: %s", rec.Body.String())
	}

	// Second call without overwrite skips existing
	req = httptest.NewRequest(http.MethodPost, "/bots/Gemini/reflex_presets", bytes.NewBufferString(`{}`))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte(`"skipped"`)) {
		t.Fatalf("second reflex_presets status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Verify rules were persisted on entry
	e.reflex.mu.Lock()
	n := len(e.reflex.rules)
	e.reflex.mu.Unlock()
	if n < 3 {
		t.Fatalf("expected at least 3 reflex rules, got %d", n)
	}
}
