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

	"github.com/google/uuid"

	"github.com/SuperProgrammingMaster/lodestar/internal/bot"
)

// Goal is a shared task item in the multi-bot Goal Queue & Blackboard.
// External coding agents (Claude Code / Gemini) manage goals without an embedded LLM loop.
type Goal struct {
	ID               string `json:"id"`
	Title            string `json:"title"`
	Status           string `json:"status"` // pending, in_progress, done, failed, blocked
	ParentID         string `json:"parent_id,omitempty"`
	Priority         int    `json:"priority"` // lower = higher priority
	ClaimedBy        string `json:"claimed_by,omitempty"`
	Attempts         int    `json:"attempts"`
	ConsecutiveFails int    `json:"consecutive_fails"`
	LastError        string `json:"last_error,omitempty"`
	Notes            string `json:"notes,omitempty"`
	CreatedAt        string `json:"created_at"`
	UpdatedAt        string `json:"updated_at"`
}

type goalStore struct {
	mu    sync.RWMutex
	Items []*Goal `json:"goals"`
}

func newGoalStore() *goalStore {
	return &goalStore{Items: []*Goal{}}
}

// replanTracker detects repetitive action failures (ReplanGovernor) and warns the coding agent.
type replanTracker struct {
	mu             sync.Mutex
	lastFailAction string
	failStreak     int
	lastFailErr    string
	lastFailAt     time.Time
}

func (e *entry) recordActionOutcome(action string, err error) string {
	e.replan.mu.Lock()
	defer e.replan.mu.Unlock()
	if err == nil {
		e.replan.lastFailAction = ""
		e.replan.failStreak = 0
		e.replan.lastFailErr = ""
		return ""
	}
	now := time.Now()
	if e.replan.lastFailAction == action && now.Sub(e.replan.lastFailAt) <= 90*time.Second {
		e.replan.failStreak++
	} else {
		e.replan.lastFailAction = action
		e.replan.failStreak = 1
	}
	e.replan.lastFailErr = err.Error()
	e.replan.lastFailAt = now
	if e.replan.failStreak >= 3 {
		return fmt.Sprintf("STALL DETECTED: %q failed %d times in a row (last: %s). Switch strategy, check prerequisites, or mark goal blocked.", action, e.replan.failStreak, e.replan.lastFailErr)
	}
	return ""
}

func (e *entry) stallWarning() string {
	e.replan.mu.Lock()
	defer e.replan.mu.Unlock()
	if e.replan.failStreak >= 3 && time.Since(e.replan.lastFailAt) <= 120*time.Second {
		return fmt.Sprintf("STALL DETECTED: %q failed %d times in a row (last: %s). Try a different approach.", e.replan.lastFailAction, e.replan.failStreak, e.replan.lastFailErr)
	}
	return ""
}

func (s *Server) goalsFile() string {
	return filepath.Join(s.stateDir(), "goals.json")
}

func (s *Server) loadGoals() {
	raw, err := os.ReadFile(s.goalsFile())
	if err != nil {
		return
	}
	var loaded goalStore
	if err := json.Unmarshal(raw, &loaded); err != nil {
		s.log.Warn("invalid goals.json", "error", err)
		return
	}
	s.goals.mu.Lock()
	defer s.goals.mu.Unlock()
	if loaded.Items != nil {
		s.goals.Items = loaded.Items
	}
}

func (s *Server) saveGoals() {
	s.goals.mu.RLock()
	b, err := json.MarshalIndent(s.goals, "", "  ")
	s.goals.mu.RUnlock()
	if err != nil {
		return
	}
	if err := os.MkdirAll(s.stateDir(), 0o755); err != nil {
		return
	}
	_ = os.WriteFile(s.goalsFile(), b, 0o644)
}

func (s *Server) activeGoalForBot(botName string) *Goal {
	s.goals.mu.RLock()
	defer s.goals.mu.RUnlock()
	for _, g := range s.goals.Items {
		if g.Status == "in_progress" && strings.EqualFold(g.ClaimedBy, botName) {
			cp := *g
			return &cp
		}
	}
	return nil
}

func (s *Server) queryGoals(p params) []*Goal {
	status := strings.ToLower(strings.TrimSpace(p.str("status")))
	botFilter := strings.ToLower(strings.TrimSpace(p.str("bot")))
	s.goals.mu.RLock()
	defer s.goals.mu.RUnlock()
	out := []*Goal{}
	for _, g := range s.goals.Items {
		if status != "" && !strings.EqualFold(g.Status, status) {
			continue
		}
		if botFilter != "" && !strings.EqualFold(g.ClaimedBy, botFilter) {
			continue
		}
		cp := *g
		out = append(out, &cp)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Priority != out[j].Priority {
			return out[i].Priority < out[j].Priority
		}
		return out[i].CreatedAt < out[j].CreatedAt
	})
	return out
}

// ---- HTTP handlers ---------------------------------------------------------------------------------

func (s *Server) listGoalsHTTP(w http.ResponseWriter, r *http.Request) {
	p, _ := readParams(r)
	writeJSON(w, http.StatusOK, s.queryGoals(p))
}

func (s *Server) readGoals(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
	return s.queryGoals(p), nil
}

func (s *Server) addGoalHTTP(w http.ResponseWriter, r *http.Request) {
	p, err := readParams(r)
	if err != nil {
		s.fail(w, err, http.StatusBadRequest)
		return
	}
	title := strings.TrimSpace(p.str("title"))
	if title == "" {
		s.fail(w, bad("give title=<goal description>"), http.StatusBadRequest)
		return
	}
	prio, err := p.int("priority", 50)
	if err != nil {
		s.fail(w, err, http.StatusBadRequest)
		return
	}
	botName := r.PathValue("name")
	now := time.Now().Format(time.RFC3339)
	g := &Goal{
		ID:        uuid.NewString()[:8],
		Title:     title,
		Status:    "pending",
		ParentID:  strings.TrimSpace(p.str("parent")),
		Priority:  max(0, min(prio, 100)),
		Notes:     strings.TrimSpace(p.str("notes")),
		CreatedAt: now,
		UpdatedAt: now,
	}
	if p.boolean("claim") && botName != "" {
		g.Status = "in_progress"
		g.ClaimedBy = botName
		g.Attempts = 1
	}
	s.goals.mu.Lock()
	s.goals.Items = append(s.goals.Items, g)
	s.goals.mu.Unlock()
	s.saveGoals()
	s.audit(botName, "goal_add", p, g, nil, 0)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": g})
}

func (s *Server) claimGoalHTTP(w http.ResponseWriter, r *http.Request) {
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
	id := strings.TrimSpace(p.str("id"))
	s.goals.mu.Lock()
	var target *Goal
	if id != "" {
		for _, g := range s.goals.Items {
			if g.ID == id {
				target = g
				break
			}
		}
	} else {
		// Claim highest-priority unclaimed pending goal
		for _, g := range s.goals.Items {
			if g.Status == "pending" && g.ClaimedBy == "" {
				if target == nil || g.Priority < target.Priority {
					target = g
				}
			}
		}
	}
	if target == nil {
		s.goals.mu.Unlock()
		s.fail(w, &apiError{http.StatusNotFound, "no matching unclaimed goal"}, http.StatusNotFound)
		return
	}
	if target.ClaimedBy != "" && !strings.EqualFold(target.ClaimedBy, e.name) && !p.boolean("force") {
		owner := target.ClaimedBy
		s.goals.mu.Unlock()
		s.fail(w, &apiError{http.StatusConflict, fmt.Sprintf("goal %s is already claimed by %s (pass force=true to take over)", target.ID, owner)}, http.StatusConflict)
		return
	}
	target.Status = "in_progress"
	target.ClaimedBy = e.name
	target.Attempts++
	target.UpdatedAt = time.Now().Format(time.RFC3339)
	cp := *target
	s.goals.mu.Unlock()
	s.saveGoals()
	s.audit(e.name, "goal_claim", p, cp, nil, 0)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": cp})
}

func (s *Server) finishGoalHTTP(done bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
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
		id := strings.TrimSpace(p.str("id"))
		s.goals.mu.Lock()
		var target *Goal
		for _, g := range s.goals.Items {
			if (id != "" && g.ID == id) || (id == "" && g.Status == "in_progress" && strings.EqualFold(g.ClaimedBy, e.name)) {
				target = g
				break
			}
		}
		if target == nil {
			s.goals.mu.Unlock()
			s.fail(w, &apiError{http.StatusNotFound, "no matching goal (pass id=<goal_id> or claim one first)"}, http.StatusNotFound)
			return
		}
		now := time.Now().Format(time.RFC3339)
		var warn string
		if done {
			target.Status = "done"
			target.ConsecutiveFails = 0
			target.LastError = ""
			if n := strings.TrimSpace(p.str("notes")); n != "" {
				target.Notes = n
			}
		} else {
			target.ConsecutiveFails++
			target.LastError = strings.TrimSpace(p.str("error"))
			if target.ConsecutiveFails >= 3 {
				target.Status = "blocked"
				warn = fmt.Sprintf("REPLAN GOVERNOR: goal %s (%s) failed %d times and was auto-marked blocked. Decompose or choose an alternative strategy.", target.ID, target.Title, target.ConsecutiveFails)
			} else {
				target.Status = "pending"
				target.ClaimedBy = ""
			}
		}
		target.UpdatedAt = now
		cp := *target
		s.goals.mu.Unlock()
		s.saveGoals()
		res := map[string]any{"goal": cp}
		if warn != "" {
			res["replan_warning"] = warn
		}
		actName := "goal_fail"
		if done {
			actName = "goal_done"
		}
		s.audit(e.name, actName, p, res, nil, 0)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": res})
	}
}

func (s *Server) delGoalHTTP(w http.ResponseWriter, r *http.Request) {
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
	id := strings.TrimSpace(p.str("id"))
	if id == "" {
		s.fail(w, bad("give id=<goal_id>"), http.StatusBadRequest)
		return
	}
	s.goals.mu.Lock()
	idx := -1
	for i, g := range s.goals.Items {
		if g.ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		s.goals.mu.Unlock()
		s.fail(w, &apiError{http.StatusNotFound, fmt.Sprintf("no goal %q", id)}, http.StatusNotFound)
		return
	}
	s.goals.Items = append(s.goals.Items[:idx], s.goals.Items[idx+1:]...)
	s.goals.mu.Unlock()
	s.saveGoals()
	s.audit(e.name, "goal_del", p, map[string]string{"deleted": id}, nil, 0)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": map[string]string{"deleted": id}})
}

// buildBlackboard produces a multi-bot coordination snapshot (bots + active/pending goals + POIs count).
func (s *Server) buildBlackboard() map[string]any {
	s.mu.Lock()
	entries := make([]*entry, 0, len(s.bots))
	for _, e := range s.bots {
		entries = append(entries, e)
	}
	s.mu.Unlock()
	sort.Slice(entries, func(i, j int) bool { return entries[i].name < entries[j].name })

	botsView := make([]map[string]any, 0, len(entries))
	for _, e := range entries {
		e.mu.Lock()
		b := e.b
		act, actBy := e.actName, e.actBy
		var scID string
		if e.script != nil {
			scID = e.script.ID
		}
		e.mu.Unlock()
		e.chatMu.Lock()
		plan := e.plan
		e.chatMu.Unlock()

		row := map[string]any{
			"name":      e.name,
			"connected": b != nil && !b.Closed(),
			"action":    act,
			"act_by":    actBy,
			"script":    scID,
			"plan":      plan,
		}
		if b != nil && !b.Closed() {
			st := b.Status()
			f := b.Feet()
			row["dim"] = st.Dimension
			row["pos"] = [3]int{int(math.Floor(float64(f[0]))), int(math.Floor(float64(f[1]))), int(math.Floor(float64(f[2])))}
			row["hp"] = st.Health
			row["food"] = st.Food
		}
		if g := s.activeGoalForBot(e.name); g != nil {
			row["goal"] = map[string]any{"id": g.ID, "title": g.Title}
		}
		if warn := e.stallWarning(); warn != "" {
			row["replan_warning"] = warn
		}
		botsView = append(botsView, row)
	}

	pending := s.queryGoals(params{"status": "pending"})
	if len(pending) > 10 {
		pending = pending[:10]
	}

	s.mem.mu.RLock()
	poiCount := len(s.mem.POIs)
	contCount := len(s.mem.Containers)
	zoneCount := len(s.mem.Zones)
	s.mem.mu.RUnlock()

	return map[string]any{
		"bots":          botsView,
		"pending_goals": pending,
		"memory_counts": map[string]int{"pois": poiCount, "containers": contCount, "zones": zoneCount},
	}
}

func (s *Server) blackboardHTTP(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.buildBlackboard())
}

func (s *Server) readBlackboard(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
	return s.buildBlackboard(), nil
}
