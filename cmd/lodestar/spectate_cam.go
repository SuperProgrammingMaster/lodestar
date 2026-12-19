package main

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/SuperProgrammingMaster/lodestar/internal/api"
	"github.com/SuperProgrammingMaster/lodestar/internal/bdsproc"
)

// disconnectLine matches BDS's "Player disconnected: <name>, xuid: ..." console line.
var disconnectLine = regexp.MustCompile(`Player disconnected: (.+?)(?:, xuid:| xuid:)`)

// spectateCamera smoothly follows the active AI bot for every joined spectator using Bedrock's
// native `/camera ... set minecraft:free ease ... pos ... facing ...` command, while keeping the
// spectator entity teleported nearby so chunks remain loaded.
type spectateCamera struct {
	srv    *bdsproc.Server
	api    *api.Server
	exempt map[string]string
	log    *slog.Logger

	mu      sync.Mutex
	players map[string]*camViewer // lower(name) -> viewer state
}

type camViewer struct {
	name      string
	enabled   bool
	hasPos    bool
	camPos    [3]float64
	lastTP    [3]float64
	lastDim   string
	lastTPAt  time.Time
	targetBot string
}

func newSpectateCamera(srv *bdsproc.Server, a *api.Server, exempt map[string]string, log *slog.Logger) *spectateCamera {
	return &spectateCamera{
		srv:     srv,
		api:     a,
		exempt:  exempt,
		log:     log,
		players: map[string]*camViewer{},
	}
}

// Add enables the smooth follow camera for a newly spawned spectator.
func (c *spectateCamera) Add(name string) {
	if c == nil || name == "" {
		return
	}
	key := strings.ToLower(name)
	c.mu.Lock()
	c.players[key] = &camViewer{name: name, enabled: true}
	c.mu.Unlock()
}

// Remove stops tracking a player who disconnected.
func (c *spectateCamera) Remove(name string) {
	if c == nil || name == "" {
		return
	}
	c.mu.Lock()
	delete(c.players, strings.ToLower(name))
	c.mu.Unlock()
}

// SetEnabled turns the auto-camera on or off for a spectator (used by `!cam`).
// When disabled, it clears the player's camera override so they regain free spectator flight.
func (c *spectateCamera) SetEnabled(name string, enabled bool) bool {
	if c == nil || name == "" {
		return false
	}
	key := strings.ToLower(name)
	c.mu.Lock()
	v, ok := c.players[key]
	if !ok {
		v = &camViewer{name: name}
		c.players[key] = v
	}
	v.enabled = enabled
	if enabled {
		v.hasPos = false
		v.lastTPAt = time.Time{}
	}
	c.mu.Unlock()

	if !enabled {
		sel := c.selectorFor(name)
		_ = c.srv.Command("camera " + sel + " clear")
	}
	return enabled
}

// Toggle flips the auto-camera state for a spectator and returns the new state.
func (c *spectateCamera) Toggle(name string) bool {
	if c == nil || name == "" {
		return false
	}
	key := strings.ToLower(name)
	c.mu.Lock()
	v, ok := c.players[key]
	next := true
	if ok {
		next = !v.enabled
	}
	c.mu.Unlock()
	return c.SetEnabled(name, next)
}

// FocusBot points the spectator's follow camera at a specific bot (e.g. from `!ai <bot>`).
func (c *spectateCamera) FocusBot(playerName, botName string) {
	if c == nil || playerName == "" {
		return
	}
	key := strings.ToLower(playerName)
	c.mu.Lock()
	v, ok := c.players[key]
	if !ok {
		v = &camViewer{name: playerName}
		c.players[key] = v
	}
	v.enabled = true
	v.targetBot = botName
	v.hasPos = false
	v.lastTPAt = time.Time{}
	c.mu.Unlock()
}

// Run updates every enabled spectator's camera smoothly until ctx is cancelled.
func (c *spectateCamera) Run(ctx context.Context) {
	if c == nil || c.srv == nil {
		return
	}
	// Track disconnects so we stop sending camera commands for players who left.
	c.srv.OnLine(func(line string) {
		if m := disconnectLine.FindStringSubmatch(line); m != nil {
			c.Remove(strings.TrimSpace(m[1]))
		}
	})

	ticker := time.NewTicker(350 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			c.step()
		}
	}
}

func (c *spectateCamera) step() {
	c.mu.Lock()
	if len(c.players) == 0 {
		c.mu.Unlock()
		return
	}
	viewers := make([]*camViewer, 0, len(c.players))
	for _, v := range c.players {
		if v.enabled {
			viewers = append(viewers, v)
		}
	}
	c.mu.Unlock()

	now := time.Now()
	for _, v := range viewers {
		pose, ok := c.api.BotPose(v.targetBot)
		if !ok && v.targetBot != "" {
			pose, ok = c.api.BotPose("")
		}
		if !ok {
			continue
		}
		lookAt := [3]float64{pose.Pos[0], pose.Pos[1] + 1.25, pose.Pos[2]}
		ideal := pickBestCameraPos(pose, lookAt)

		c.mu.Lock()
		dimChanged := v.lastDim != "" && v.lastDim != pose.Dimension
		if !v.hasPos || dimChanged || dist3(v.camPos, ideal) > 16 {
			v.camPos = ideal
			v.hasPos = true
		} else {
			// Gentle exponential smoothing so camera glides cleanly when bot turns or enters tunnels.
			const alpha = 0.35
			v.camPos[0] += (ideal[0] - v.camPos[0]) * alpha
			v.camPos[1] += (ideal[1] - v.camPos[1]) * alpha
			v.camPos[2] += (ideal[2] - v.camPos[2]) * alpha
		}
		cam := v.camPos
		needTP := v.lastTPAt.IsZero() || dimChanged || dist3(v.lastTP, cam) > 8.0
		if needTP {
			v.lastTP = cam
			v.lastDim = pose.Dimension
			v.lastTPAt = now
		}
		name := v.name
		c.mu.Unlock()

		sel := c.selectorFor(name)
		dim := pose.Dimension
		if dim == "" {
			dim = "overworld"
		}
		if needTP {
			// Keep the spectator entity near the camera so chunks & mobs around the bot stay loaded.
			tpCmd := fmt.Sprintf("execute in %s as %s run tp @s %.2f %.2f %.2f facing %.2f %.2f %.2f",
				dim, sel, cam[0], cam[1], cam[2], lookAt[0], lookAt[1], lookAt[2])
			_ = c.srv.Command(tpCmd)
		}
		camCmd := fmt.Sprintf("execute in %s run camera %s set minecraft:free ease 0.40 linear pos %.2f %.2f %.2f facing %.2f %.2f %.2f",
			dim, sel, cam[0], cam[1], cam[2], lookAt[0], lookAt[1], lookAt[2])
		_ = c.srv.Command(camCmd)
	}
}

func (c *spectateCamera) selectorFor(name string) string {
	if isASCII(name) && name != "" {
		return fmt.Sprintf("@a[name=\"%s\",m=spectator]", name)
	}
	sel := "@a[m=spectator"
	skip := append(c.api.BotNames(), mapValues(c.exempt)...)
	for _, n := range skip {
		if isASCII(n) {
			sel += fmt.Sprintf(",name=!\"%s\"", n)
		}
	}
	return sel + "]"
}

type camCandidate struct {
	angleDeg float64 // offset from bot yaw (0 = front, 180 = behind, 145 = 3/4 behind-right)
	dist     float64
	dy       float64
}

// camCandidates are tried in priority order: cinematic 3/4 over-the-shoulder outdoors,
// falling back to tighter angles inside underground mine tunnels so the camera never clips into stone.
var camCandidates = []camCandidate{
	{145, 4.6, 2.2},  // cinematic 3/4 behind-right
	{-145, 4.6, 2.2}, // cinematic 3/4 behind-left
	{180, 4.0, 2.0},  // directly behind
	{150, 3.0, 1.5},  // closer behind-right (tunnels/forests)
	{-150, 3.0, 1.5}, // closer behind-left
	{180, 2.2, 1.2},  // tight behind (1x2 mine corridor)
	{35, 3.6, 1.8},   // 3/4 front-right (shows Gemini's star face!)
	{-35, 3.6, 1.8},  // 3/4 front-left
	{0, 2.4, 1.3},    // tight front
	{180, 1.4, 1.1},  // ultra-tight fallback
}

func pickBestCameraPos(pose api.BotPose, lookAt [3]float64) [3]float64 {
	baseYaw := float64(pose.Yaw)
	for _, cand := range camCandidates {
		rad := (baseYaw + cand.angleDeg) * math.Pi / 180.0
		// Bedrock yaw: 0 = +Z, 90 = -X, 180 = -Z, 270 = +X
		dx := -math.Sin(rad) * cand.dist
		dz := math.Cos(rad) * cand.dist
		pos := [3]float64{
			pose.Pos[0] + dx,
			pose.Pos[1] + cand.dy,
			pose.Pos[2] + dz,
		}
		if hasClearCameraView(pose.IsSolid, lookAt, pos) {
			return pos
		}
	}
	return [3]float64{pose.Pos[0], pose.Pos[1] + 2.0, pose.Pos[2]}
}

func hasClearCameraView(isSolid func(x, y, z int) bool, from, to [3]float64) bool {
	if isSolid == nil {
		return true
	}
	// Check camera point itself + slight vertical headroom so camera doesn't clip ceiling.
	cx, cy, cz := int(math.Floor(to[0])), int(math.Floor(to[1])), int(math.Floor(to[2]))
	if isSolid(cx, cy, cz) || isSolid(cx, int(math.Floor(to[1]+0.3)), cz) {
		return false
	}
	// Ray-march from bot head to camera position.
	const steps = 10
	for i := 1; i <= steps; i++ {
		t := float64(i) / float64(steps)
		x := int(math.Floor(from[0] + (to[0]-from[0])*t))
		y := int(math.Floor(from[1] + (to[1]-from[1])*t))
		z := int(math.Floor(from[2] + (to[2]-from[2])*t))
		if isSolid(x, y, z) {
			return false
		}
	}
	return true
}

func dist3(a, b [3]float64) float64 {
	dx, dy, dz := a[0]-b[0], a[1]-b[1], a[2]-b[2]
	return math.Sqrt(dx*dx + dy*dy + dz*dz)
}
