package api

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/df-mc/dragonfly/server/block/cube"

	"github.com/SuperProgrammingMaster/lodestar/internal/bot"
)

// rawItemBlockMap maps common survival item drops to the block name substring to mine for them.
var rawItemBlockMap = map[string]string{
	"cobblestone":  "stone",
	"coal":         "coal_ore",
	"raw_iron":     "iron_ore",
	"raw_copper":   "copper_ore",
	"raw_gold":     "gold_ore",
	"diamond":      "diamond_ore",
	"redstone":     "redstone_ore",
	"lapis_lazuli": "lapis_ore",
	"emerald":      "emerald_ore",
	"flint":        "gravel",
	"clay_ball":    "clay",
	"obsidian":     "obsidian",
	"netherrack":   "netherrack",
	"quartz":       "quartz_ore",
}

// obtainAction implements the deterministic Zero-LLM obtain waterfall:
// 1. Inventory -> 2. Ground drops -> 3. Remembered containers -> 4. Craft (with 1-level planks/stick prep) -> 5. Mine raw blocks.
func (s *Server) obtainAction(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
	if err := p.need("item"); err != nil {
		return nil, err
	}
	want := bot.ShortName(bot.FullName(p.str("item")))
	count, err := p.int("count", 1)
	if err != nil {
		return nil, err
	}
	count = max(1, min(count, 256))
	chestRadius, err := p.num("chest_radius", 48)
	if err != nil {
		return nil, err
	}
	mineRadius, err := p.int("mine_radius", 24)
	if err != nil {
		return nil, err
	}
	allowMine := !p.has("mine") || p.boolean("mine")

	tried := []string{}
	have := func() int {
		inv := b.Inventory().Totals
		if v := inv[want]; v > 0 {
			return v
		}
		// Allow generic suffix match like "log" or "planks"
		if want == "log" || want == "planks" {
			sum := 0
			for k, v := range inv {
				if strings.HasSuffix(k, "_"+want) {
					sum += v
				}
			}
			return sum
		}
		return 0
	}

	if cur := have(); cur >= count {
		return map[string]any{"item": want, "have": cur, "source": "inventory", "tried": []string{"inventory"}}, nil
	}

	// Step 2: Ground drops within 16 blocks
	var groundNear bool
	me := b.Feet()
	for _, g := range b.GroundItems() {
		if float64(g.Pos.Sub(me).Len()) <= 16 && (g.Name == want || strings.HasSuffix(g.Name, "_"+want)) {
			groundNear = true
			break
		}
	}
	if groundNear {
		tried = append(tried, "ground_drops")
		if collectFn, ok := actionTable["collect"]; ok {
			_, _ = collectFn(ctx, b, e, params{"radius": 16, "item": want})
		}
		if ctx.Err() != nil {
			return map[string]any{"item": want, "have": have(), "tried": tried}, ctx.Err()
		}
		if cur := have(); cur >= count {
			return map[string]any{"item": want, "have": cur, "source": "ground_drops", "tried": tried}, nil
		}
	}

	// Step 3: Remembered containers (ContainerMemory)
	st := b.Status()
	chests := s.findContainersWithItem(st.Dimension, want, b.Feet(), chestRadius)
	for _, c := range chests {
		if have() >= count {
			break
		}
		tried = append(tried, fmt.Sprintf("container(%d,%d,%d)", c.Pos[0], c.Pos[1], c.Pos[2]))
		cpos := cube.Pos{c.Pos[0], c.Pos[1], c.Pos[2]}
		if _, gerr := b.GotoRoute(ctx, cpos, 3, bot.RouteOptions{}, 30*time.Second); gerr != nil {
			if ctx.Err() != nil {
				return map[string]any{"item": want, "have": have(), "tried": tried}, ctx.Err()
			}
			continue
		}
		if opened, uerr := b.UseBlock(ctx, cpos); uerr == nil && opened != "" {
			need := count - have()
			_, _ = b.Withdraw(ctx, want, need)
			if cont := b.Inventory().Container; cont != nil {
				s.recordContainer(e.name, b.Status().Dimension, cpos, cont.Type, cont.Items)
			}
			_ = b.CloseContainer()
		}
		if ctx.Err() != nil {
			return map[string]any{"item": want, "have": have(), "tried": tried}, ctx.Err()
		}
	}
	if cur := have(); cur >= count {
		return map[string]any{"item": want, "have": cur, "source": "container", "tried": tried}, nil
	}

	// Step 4: Direct crafting (plus automatic planks/stick preparation if logs/planks are in inventory)
	if recipes := b.FindRecipes(bot.RecipeFilter{Output: want, MaxCount: 10}); len(recipes) > 0 {
		tried = append(tried, "craft")
		// Prepare basic wood intermediates if needed and possible
		s.tryPrepWoodIntermediates(ctx, b, want)
		if err := s.tryCraftItem(ctx, b, want, count-have()); err == nil {
			if cur := have(); cur >= count {
				return map[string]any{"item": want, "have": cur, "source": "craft", "tried": tried}, nil
			}
		}
		if ctx.Err() != nil {
			return map[string]any{"item": want, "have": have(), "tried": tried}, ctx.Err()
		}
	}

	// Step 4b: Direct smelting if we already hold a raw item that smelts into want
	if smeltable := findSmeltableInput(b, want); smeltable != "" {
		tried = append(tried, "smelt:"+smeltable)
		if err := s.trySmeltItem(ctx, b, e, smeltable, count-have()); err == nil {
			if cur := have(); cur >= count {
				return map[string]any{"item": want, "have": cur, "source": "smelt", "tried": tried}, nil
			}
		}
		if ctx.Err() != nil {
			return map[string]any{"item": want, "have": have(), "tried": tried}, ctx.Err()
		}
	}

	// Step 5: Direct block mining for raw gatherable blocks
	if allowMine {
		blockQuery := want
		if mapped, ok := rawItemBlockMap[want]; ok {
			blockQuery = mapped
		}
		hits := b.Find(blockQuery, min(mineRadius, 48), 8)
		if len(hits) > 0 {
			tried = append(tried, "mine:"+blockQuery)
			mined := 0
			for _, h := range hits {
				if have() >= count || mined >= min(count*2, 16) {
					break
				}
				bpos := cube.Pos{h.Pos[0], h.Pos[1], h.Pos[2]}
				if zone := s.checkProtectedZone(b.Status().Dimension, bpos); zone != "" {
					continue
				}
				if _, gerr := b.GotoRoute(ctx, bpos, 3.5, bot.RouteOptions{}, 20*time.Second); gerr != nil {
					if ctx.Err() != nil {
						return map[string]any{"item": want, "have": have(), "tried": tried}, ctx.Err()
					}
					continue
				}
				if held, _ := b.HoldBestToolFor(ctx, h.Name); held != "" {
					time.Sleep(60 * time.Millisecond)
				}
				if _, berr := b.Break(ctx, bpos, 0); berr == nil {
					mined++
					time.Sleep(250 * time.Millisecond)
					if collectFn, ok := actionTable["collect"]; ok {
						_, _ = collectFn(ctx, b, e, params{"radius": 6, "item": want})
					}
				}
				if ctx.Err() != nil {
					return map[string]any{"item": want, "have": have(), "tried": tried}, ctx.Err()
				}
			}
		}
	}

	cur := have()
	if cur >= count {
		return map[string]any{"item": want, "have": cur, "source": "mine", "tried": tried}, nil
	}

	// Build actionable missing-ingredient hint for the coding agent
	var missing []string
	if recs := b.FindRecipes(bot.RecipeFilter{Output: want, MaxCount: 3}); len(recs) > 0 && recs[0].Missing != "" {
		missing = append(missing, recs[0].Missing)
	}
	hint := fmt.Sprintf("could only get %d/%d %s; check recipes or explore for raw materials", cur, count, want)
	if len(missing) > 0 {
		hint = fmt.Sprintf("missing craft ingredients for %s: %s", want, strings.Join(missing, ", "))
	}
	return map[string]any{
		"item":    want,
		"have":    cur,
		"need":    count,
		"tried":   tried,
		"missing": missing,
		"hint":    hint,
	}, fmt.Errorf("obtain %s (%d/%d): %s", want, cur, count, hint)
}

func (s *Server) tryPrepWoodIntermediates(ctx context.Context, b *bot.Bot, want string) {
	// If the recipe needs planks or sticks and we have logs, craft planks/sticks in 2x2 inventory.
	recs := b.FindRecipes(bot.RecipeFilter{Output: want, MaxCount: 5})
	needsPlanks, needsStick := false, false
	for _, r := range recs {
		if strings.Contains(r.Missing, "planks") {
			needsPlanks = true
		}
		if strings.Contains(r.Missing, "stick") {
			needsStick = true
		}
	}
	if needsPlanks || needsStick {
		inv := b.Inventory().Totals
		for k, v := range inv {
			if v > 0 && strings.HasSuffix(k, "_log") {
				plank := strings.TrimSuffix(k, "_log") + "_planks"
				_, _ = b.Craft(ctx, plank, 4, bot.CraftOptions{})
				break
			}
		}
	}
	if needsStick {
		_, _ = b.Craft(ctx, "stick", 4, bot.CraftOptions{})
	}
}

func (s *Server) tryCraftItem(ctx context.Context, b *bot.Bot, want string, need int) error {
	// Try direct 2x2 craft first
	if _, err := b.Craft(ctx, want, need, bot.CraftOptions{}); err == nil {
		return nil
	}
	// If it needs a crafting_table, look for one nearby within 16 blocks
	tables := b.Find("crafting_table", 16, 3)
	var tpos cube.Pos
	placedTemp := false
	if len(tables) > 0 {
		tpos = cube.Pos{tables[0].Pos[0], tables[0].Pos[1], tables[0].Pos[2]}
	} else {
		// Auto-craft crafting_table if we don't have one yet, then place temporarily
		inv := b.Inventory().Totals
		if inv["crafting_table"] <= 0 {
			_, _ = b.Craft(ctx, "crafting_table", 1, bot.CraftOptions{})
		}
		if b.Inventory().Totals["crafting_table"] <= 0 {
			return fmt.Errorf("no crafting_table nearby or in inventory")
		}
		spot, ok := s.findTempPlaceSpot(b)
		if !ok {
			return fmt.Errorf("no clear spot to place temporary crafting_table")
		}
		if _, err := b.Place(ctx, spot, "crafting_table"); err != nil {
			return fmt.Errorf("could not place temporary crafting_table: %v", err)
		}
		tpos = spot
		placedTemp = true
	}
	if !placedTemp && (math.Abs(float64(tpos[0])-float64(b.Feet()[0])) > 4 || math.Abs(float64(tpos[2])-float64(b.Feet()[2])) > 4) {
		if _, err := b.GotoRoute(ctx, tpos, 3, bot.RouteOptions{}, 20*time.Second); err != nil {
			return err
		}
	}
	if opened, err := b.UseBlock(ctx, tpos); err != nil || opened == "" {
		return fmt.Errorf("could not open crafting_table: %v", err)
	}
	_, craftErr := b.Craft(ctx, want, need, bot.CraftOptions{})
	_ = b.CloseContainer()
	// Recover temporary crafting_table
	if placedTemp {
		if held, _ := b.HoldBestToolFor(ctx, "crafting_table"); held != "" {
			time.Sleep(60 * time.Millisecond)
		}
		if _, berr := b.Break(ctx, tpos, 0); berr == nil {
			time.Sleep(250 * time.Millisecond)
			if collectFn, ok := actionTable["collect"]; ok {
				_, _ = collectFn(ctx, b, &entry{name: b.Status().Name, srv: s}, params{"radius": 5, "item": "crafting_table"})
			}
		}
	}
	return craftErr
}

func (s *Server) findTempPlaceSpot(b *bot.Bot) (cube.Pos, bool) {
	f := b.Feet()
	base := cube.Pos{int(math.Floor(float64(f[0]))), int(math.Floor(float64(f[1]) + 0.01)), int(math.Floor(float64(f[2])))}
	dim := b.Status().Dimension
	for _, off := range [][3]int{{1, 0, 0}, {-1, 0, 0}, {0, 0, 1}, {0, 0, -1}, {1, 0, 1}, {-1, 0, -1}, {1, 0, -1}, {-1, 0, 1}} {
		cand := cube.Pos{base[0] + off[0], base[1] + off[1], base[2] + off[2]}
		if s.checkProtectedZone(dim, cand) != "" {
			continue
		}
		if !b.Block(cand).Solid && b.Block(cube.Pos{cand[0], cand[1] - 1, cand[2]}).Solid {
			return cand, true
		}
	}
	return cube.Pos{}, false
}

func findSmeltableInput(b *bot.Bot, want string) string {
	inv := b.Inventory().Totals
	for item, n := range inv {
		if n <= 0 {
			continue
		}
		if out, _ := b.SmeltsInto(item, "furnace"); bot.ShortName(out) == want {
			return item
		}
	}
	return ""
}

func (s *Server) trySmeltItem(ctx context.Context, b *bot.Bot, e *entry, input string, need int) error {
	var fpos cube.Pos
	found := false
	for _, kind := range []string{"furnace", "blast_furnace", "smoker"} {
		if hits := b.Find(kind, 16, 2); len(hits) > 0 {
			fpos = cube.Pos{hits[0].Pos[0], hits[0].Pos[1], hits[0].Pos[2]}
			found = true
			break
		}
	}
	if !found {
		if b.Inventory().Totals["furnace"] <= 0 {
			return fmt.Errorf("no furnace nearby or in inventory")
		}
		spot, ok := s.findTempPlaceSpot(b)
		if !ok {
			return fmt.Errorf("no clear spot to place furnace")
		}
		if _, err := b.Place(ctx, spot, "furnace"); err != nil {
			return err
		}
		fpos = spot
	}
	if _, err := b.GotoRoute(ctx, fpos, 3, bot.RouteOptions{}, 20*time.Second); err != nil {
		return err
	}
	if opened, err := b.UseBlock(ctx, fpos); err != nil || opened == "" {
		return fmt.Errorf("could not open furnace: %v", err)
	}
	defer b.CloseContainer()
	haveIn := b.Inventory().Totals[input]
	n := min(need, haveIn)
	if n <= 0 {
		return fmt.Errorf("no %s to smelt", input)
	}
	_, err := b.Smelt(ctx, input, n, "", time.Duration(n*12+5)*time.Second)
	return err
}
