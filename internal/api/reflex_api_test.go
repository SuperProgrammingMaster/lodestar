package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestReflexDefaultsAndHTTPUpdate(t *testing.T) {
	s := New(Config{StateDir: t.TempDir()})
	e := &entry{name: "testbot", srv: s, act: make(chan struct{}, 1)}
	e.reflex.cfg = defaultReflexes()
	e.reflex.activePriority = -1
	s.bots["testbot"] = e

	if !e.reflex.cfg.EscapeLava || !e.reflex.cfg.AvoidDrowning || !e.reflex.cfg.AutoShield || e.reflex.cfg.AirBelow != 60 {
		t.Fatalf("unexpected default reflexes: %+v", e.reflex.cfg)
	}

	h := s.routes()

	// Disable all reflexes
	req := httptest.NewRequest(http.MethodPost, "/bots/testbot/reflexes", bytes.NewBufferString(`{"all":false}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST reflexes status = %d: %s", rec.Code, rec.Body.String())
	}
	cfg := e.reflex.config()
	if cfg.AutoEat || cfg.FleeCreepers || cfg.FightBack || cfg.EscapeLava || cfg.AvoidDrowning || cfg.AutoShield || cfg.FleeBelowHealth != 0 {
		t.Fatalf("all=false left a reflex enabled: %+v", cfg)
	}

	// Tune air_below (clamped to <= 280) and re-enable escape_lava
	req = httptest.NewRequest(http.MethodPost, "/bots/testbot/reflexes", bytes.NewBufferString(`{"escape_lava":true,"air_below":999}`))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST reflexes tune status = %d: %s", rec.Code, rec.Body.String())
	}
	cfg = e.reflex.config()
	if !cfg.EscapeLava || cfg.AirBelow != 280 {
		t.Fatalf("tuned cfg = %+v, want EscapeLava=true AirBelow=280", cfg)
	}

	// GET reflexes returns config JSON
	req = httptest.NewRequest(http.MethodGet, "/bots/testbot/reflexes", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET reflexes status = %d", rec.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if _, ok := body["config"]; !ok {
		t.Fatalf("GET reflexes missing config key: %v", body)
	}
}

func TestReflexCooldownAndPreempt(t *testing.T) {
	var r reflexState
	if !r.ready("escape_lava") {
		t.Fatal("fresh reflex should be ready")
	}
	r.cool("escape_lava", 100*time.Millisecond)
	if r.ready("escape_lava") {
		t.Fatal("cooled reflex should not be ready immediately")
	}
	t0 := time.Now()
	r.preempt, r.preemptAt = "escape_lava", t0.Add(time.Millisecond)
	if got := r.preemptedSince(t0); got != "escape_lava" {
		t.Fatalf("preemptedSince = %q, want escape_lava", got)
	}
	if got := r.preemptedSince(t0.Add(time.Second)); got != "" {
		t.Fatalf("preemptedSince future = %q, want empty", got)
	}
}

func TestEventStreamNotFound(t *testing.T) {
	s := New(Config{})
	h := s.routes()
	req := httptest.NewRequest(http.MethodGet, "/bots/missing/events/stream", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("SSE missing bot status = %d, want 404", rec.Code)
	}
}
