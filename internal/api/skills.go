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

	"github.com/dop251/goja"
	"github.com/go-gl/mathgl/mgl32"

	"github.com/SuperProgrammingMaster/lodestar/internal/bot"
)

// SkillMeta stores objective verification rules and reliability metrics for a saved JS script.
// Objective post-condition verification prevents Voyager-style Error Fossilization.
type SkillMeta struct {
	Name             string         `json:"name"`
	Description      string         `json:"description,omitempty"`
	Tags             []string       `json:"tags,omitempty"`
	Preconditions    []string       `json:"preconditions,omitempty"`
	ExpectItemGain   map[string]int `json:"expect_item_gain,omitempty"`
	ExpectMinMoved   float64        `json:"expect_min_moved,omitempty"`
	Runs             int            `json:"runs"`
	Successes        int            `json:"successes"`
	Failures         int            `json:"failures"`
	ConsecutiveFails int            `json:"consecutive_fails"`
	SuccessRate      float64        `json:"success_rate"`
	Degraded         bool           `json:"degraded"`
	LastRun          string         `json:"last_run,omitempty"`
	LastError        string         `json:"last_error,omitempty"`
}

type skillStore struct {
	mu    sync.RWMutex
	Items map[string]*SkillMeta `json:"skills"`
}

func newSkillStore() *skillStore {
	return &skillStore{Items: map[string]*SkillMeta{}}
}

func (s *Server) skillsMetaFile() string {
	return filepath.Join(s.stateDir(), "skills_meta.json")
}

func (s *Server) loadSkillsMeta() {
	raw, err := os.ReadFile(s.skillsMetaFile())
	if err != nil {
		return
	}
	var loaded skillStore
	if err := json.Unmarshal(raw, &loaded); err != nil {
		s.log.Warn("invalid skills_meta.json", "error", err)
		return
	}
	s.skills.mu.Lock()
	defer s.skills.mu.Unlock()
	if loaded.Items != nil {
		s.skills.Items = loaded.Items
	}
}

func (s *Server) saveSkillsMeta() {
	s.skills.mu.RLock()
	b, err := json.MarshalIndent(s.skills, "", "  ")
	s.skills.mu.RUnlock()
	if err != nil {
		return
	}
	if err := os.MkdirAll(s.stateDir(), 0o755); err != nil {
		return
	}
	_ = os.WriteFile(s.skillsMetaFile(), b, 0o644)
}

// recordSkillOutcome runs objective Go-side inventory/position delta verification on a finished saved script.
func (s *Server) recordSkillOutcome(name string, beforeInv, afterInv map[string]int, beforePos, afterPos mgl32.Vec3, runErr string) (verified bool, delta map[string]int, verifyErr string) {
	delta = map[string]int{}
	for k, v := range afterInv {
		if d := v - beforeInv[k]; d != 0 {
			delta[k] = d
		}
	}
	for k, v := range beforeInv {
		if _, seen := afterInv[k]; !seen && v > 0 {
			delta[k] = -v
		}
	}
	moved := float64(afterPos.Sub(beforePos).Len())

	s.skills.mu.Lock()
	meta := s.skills.Items[name]
	if meta == nil {
		meta = &SkillMeta{Name: name}
		s.skills.Items[name] = meta
	}
	verified = runErr == ""
	if verified {
		for item, wantGain := range meta.ExpectItemGain {
			short := bot.ShortName(item)
			if delta[short] < wantGain {
				verified = false
				verifyErr = fmt.Sprintf("post-check failed: expected +%d %s, got %+d", wantGain, short, delta[short])
				break
			}
		}
	}
	if verified && meta.ExpectMinMoved > 0 && moved < meta.ExpectMinMoved {
		verified = false
		verifyErr = fmt.Sprintf("post-check failed: expected movement >= %.1fm, moved %.1fm", meta.ExpectMinMoved, moved)
	}

	meta.Runs++
	meta.LastRun = time.Now().Format(time.RFC3339)
	if verified {
		meta.Successes++
		meta.ConsecutiveFails = 0
		meta.LastError = ""
	} else {
		meta.Failures++
		meta.ConsecutiveFails++
		if verifyErr != "" {
			meta.LastError = verifyErr
		} else {
			meta.LastError = runErr
		}
	}
	if meta.Runs > 0 {
		meta.SuccessRate = math.Round((float64(meta.Successes)/float64(meta.Runs))*100) / 100
	}
	meta.Degraded = meta.Runs >= 3 && meta.SuccessRate < 0.35
	s.skills.mu.Unlock()
	s.saveSkillsMeta()
	return verified, delta, verifyErr
}

// ---- HTTP handlers ---------------------------------------------------------------------------------

func (s *Server) listSkillsHTTP(w http.ResponseWriter, r *http.Request) {
	p, _ := readParams(r)
	writeJSON(w, http.StatusOK, s.querySkills(p))
}

func (s *Server) readSkills(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
	return s.querySkills(p), nil
}

func (s *Server) querySkills(p params) []map[string]any {
	tag := strings.ToLower(strings.TrimSpace(p.str("tag")))
	q := strings.ToLower(strings.TrimSpace(p.str("q")))
	healthyOnly := p.boolean("healthy_only")

	files, _ := filepath.Glob(filepath.Join(s.scriptDir(), "*.js"))
	s.skills.mu.RLock()
	defer s.skills.mu.RUnlock()

	out := []map[string]any{}
	for _, f := range files {
		name := strings.TrimSuffix(filepath.Base(f), ".js")
		sc, err := s.loadScript(name)
		if err != nil {
			continue
		}
		meta := s.skills.Items[name]
		if meta == nil {
			meta = &SkillMeta{Name: name, Description: sc.Description}
		}
		if healthyOnly && meta.Degraded {
			continue
		}
		if tag != "" {
			matchedTag := false
			for _, t := range meta.Tags {
				if strings.EqualFold(t, tag) {
					matchedTag = true
					break
				}
			}
			if !matchedTag {
				continue
			}
		}
		desc := meta.Description
		if desc == "" {
			desc = sc.Description
		}
		if q != "" && !strings.Contains(strings.ToLower(name), q) && !strings.Contains(strings.ToLower(desc), q) {
			continue
		}
		out = append(out, map[string]any{
			"name":             name,
			"description":      desc,
			"tags":             meta.Tags,
			"preconditions":    meta.Preconditions,
			"expect_item_gain": meta.ExpectItemGain,
			"expect_min_moved": meta.ExpectMinMoved,
			"runs":             meta.Runs,
			"successes":        meta.Successes,
			"failures":         meta.Failures,
			"success_rate":     meta.SuccessRate,
			"degraded":         meta.Degraded,
			"last_error":       meta.LastError,
			"bytes":            sc.Bytes,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i]["name"].(string) < out[j]["name"].(string) })
	return out
}

func (s *Server) saveSkillHTTP(w http.ResponseWriter, r *http.Request) {
	p, err := readParams(r)
	if err != nil {
		s.fail(w, err, http.StatusBadRequest)
		return
	}
	name := strings.TrimSpace(p.str("name"))
	code := p.str("code")
	if !scriptNameRE.MatchString(name) {
		s.fail(w, bad("give name=<1-40 lowercase letters, digits or _>"), http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(code) == "" || len(code) > 200_000 {
		s.fail(w, bad("give code=<JavaScript>, at most 200 kB"), http.StatusBadRequest)
		return
	}
	desc := strings.TrimSpace(p.str("description"))
	if desc != "" && describeScript(code) == "" {
		code = "// description: " + strings.Join(strings.Fields(desc), " ") + "\n" + code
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

	s.skills.mu.Lock()
	meta := s.skills.Items[name]
	if meta == nil {
		meta = &SkillMeta{Name: name}
		s.skills.Items[name] = meta
	}
	if desc != "" {
		meta.Description = desc
	}
	if p.has("tags") {
		meta.Tags = splitCSV(p.str("tags"))
	}
	if p.has("preconditions") {
		meta.Preconditions = splitCSV(p.str("preconditions"))
	}
	if p.has("expect_min_moved") {
		if v, err := p.num("expect_min_moved", 0); err == nil {
			meta.ExpectMinMoved = v
		}
	}
	if p.has("expect_item_gain") {
		var raw []byte
		switch v := p["expect_item_gain"].(type) {
		case string:
			raw = []byte(v)
		default:
			raw, _ = json.Marshal(v)
		}
		var m map[string]int
		if err := json.Unmarshal(raw, &m); err != nil {
			s.skills.mu.Unlock()
			s.fail(w, bad("expect_item_gain must be a JSON object {\"item\":count}: %v", err), http.StatusBadRequest)
			return
		}
		meta.ExpectItemGain = m
	}
	// Reset degraded flag when updated
	meta.Degraded = false
	meta.ConsecutiveFails = 0
	cp := *meta
	s.skills.mu.Unlock()
	s.saveSkillsMeta()

	s.audit(r.PathValue("name"), "skill_save", params{"name": name, "bytes": len(code)}, cp, nil, 0)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": cp})
}

func splitCSV(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		if t := strings.TrimSpace(part); t != "" {
			out = append(out, t)
		}
	}
	return out
}
