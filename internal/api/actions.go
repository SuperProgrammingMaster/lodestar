package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/go-gl/mathgl/mgl32"

	"github.com/SuperProgrammingMaster/lodestar/internal/bot"
)

// actions are the body actions: POST /bots/{name}/<action>.
func actions() map[string]actFn {
	return map[string]actFn{
		"move": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			fwd, err := p.num("forward", 0)
			if err != nil {
				return nil, err
			}
			str, err := p.num("strafe", 0)
			if err != nil {
				return nil, err
			}
			ms, err := p.int("ms", 1000)
			if err != nil {
				return nil, err
			}
			if ms <= 0 || ms > 10000 {
				return nil, bad("ms must be 1-10000 (use goto for long walks)")
			}
			st := b.Status()
			c := bot.Control{Forward: fwd, Strafe: str, Jump: p.boolean("jump"), Sprint: p.boolean("sprint"), Sneak: p.boolean("sneak"), Yaw: st.Yaw, Pitch: st.Pitch}
			if p.has("yaw") {
				y, err := p.num("yaw", 0)
				if err != nil {
					return nil, err
				}
				c.Yaw = float32(y)
			}
			if p.has("pitch") {
				pt, err := p.num("pitch", 0)
				if err != nil {
					return nil, err
				}
				c.Pitch = float32(pt)
			}
			b.SetControl(c, time.Duration(ms)*time.Millisecond)
			select {
			case <-ctx.Done():
				b.Stop()
				return nil, ctx.Err()
			case <-time.After(time.Duration(ms)*time.Millisecond + 60*time.Millisecond):
			}
			return b.Status().Pos, nil
		},
		"keys": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			if p.boolean("release") {
				b.Stop()
				return map[string]string{"keys": "released"}, nil
			}
			st := b.Status()
			c := bot.Control{Jump: p.boolean("jump"), Sprint: p.boolean("sprint"), Sneak: p.boolean("sneak"), Yaw: st.Yaw, Pitch: st.Pitch}
			var err1, err2, err3, err4 error
			c.Forward, err1 = p.num("forward", 0)
			c.Strafe, err2 = p.num("strafe", 0)
			yaw, err3 := p.num("yaw", float64(st.Yaw))
			pitch, err4 := p.num("pitch", float64(st.Pitch))
			if err := firstErr(err1, err2, err3, err4); err != nil {
				return nil, err
			}
			c.Yaw, c.Pitch = float32(yaw), float32(pitch)
			b.SetKeys(c)
			return map[string]any{"held": c, "note": "held until keys release=true, stop, goto or move; break/place/use keep them"}, nil
		},
		"watch_blocks": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			w := b.Watch()
			var err error
			if w.Radius, err = p.int("radius", w.Radius); err != nil {
				return nil, err
			}
			if w.MaxRate, err = p.int("max_per_s", w.MaxRate); err != nil {
				return nil, err
			}
			if p.has("blocks") {
				w.Blocks = nil
				for _, s := range strings.Split(p.str("blocks"), ",") {
					if s = strings.TrimSpace(s); s != "" {
						w.Blocks = append(w.Blocks, s)
					}
				}
			}
			if p.has("states") {
				w.States = p.boolean("states")
			}
			if p.has("liquids") {
				w.Liquids = p.boolean("liquids")
			}
			return b.SetWatch(w), nil
		},
		"pillar": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			n, err := p.int("count", 1)
			if err != nil {
				return nil, err
			}
			return b.Pillar(ctx, max(1, min(n, 64)), p.str("item"))
		},
		"bridge": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			if err := p.need("direction"); err != nil {
				return nil, err
			}
			n, err := p.int("count", 8)
			if err != nil {
				return nil, err
			}
			d, err := p.num("distance", 0)
			if err != nil {
				return nil, err
			}
			return b.Bridge(ctx, p.str("direction"), max(1, min(n, 64)), d, p.str("item"))
		},
		"fill": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			p1, err := cornerPos(p, "1")
			if err != nil {
				return nil, err
			}
			p2, err := cornerPos(p, "2")
			if err != nil {
				return nil, err
			}
			if !p.boolean("ignore_zones") && e.srv != nil {
				if z := e.srv.checkProtectedBox(b.Status().Dimension, p1, p2); z != "" {
					return nil, bad("blocked by protected zone %q (pass ignore_zones=true to override)", z)
				}
			}
			return b.Fill(ctx, p1, p2, p.str("item"), p.boolean("hollow"))
		},
		"stairs": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			if err := p.need("direction"); err != nil {
				return nil, err
			}
			n, err := p.int("steps", 5)
			if err != nil {
				return nil, err
			}
			asc := true
			if p.has("up") {
				asc = p.boolean("up")
			}
			return b.Stairs(ctx, p.str("direction"), max(1, min(n, 32)), asc, p.str("item"))
		},
		"look": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			if p.has("x") {
				x, err1 := p.num("x", 0)
				y, err2 := p.num("y", 0)
				z, err3 := p.num("z", 0)
				if err := firstErr(err1, err2, err3); err != nil {
					return nil, err
				}
				b.LookAt(mgl32.Vec3{float32(x), float32(y), float32(z)})
			} else {
				st := b.Status()
				yaw, err1 := p.num("yaw", float64(st.Yaw))
				pitch, err2 := p.num("pitch", float64(st.Pitch))
				if err := firstErr(err1, err2); err != nil {
					return nil, err
				}
				b.SetLook(float32(yaw), float32(pitch))
			}
			time.Sleep(60 * time.Millisecond)
			st := b.Status()
			return map[string]float32{"yaw": st.Yaw, "pitch": st.Pitch}, nil
		},
		"goto": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			pos, err := p.pos("")
			if err != nil {
				return nil, err
			}
			rng, err := p.num("range", 0)
			if err != nil {
				return nil, err
			}
			timeout, err := p.int("timeout_ms", 60000)
			if err != nil {
				return nil, err
			}
			opts, err := routeOpts(p)
			if err != nil {
				return nil, err
			}
			return b.GotoRoute(ctx, pos, rng, opts, time.Duration(min(timeout, 600000))*time.Millisecond)
		},
		"break": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			pos, err := p.pos("")
			if err != nil {
				return nil, err
			}
			if !p.boolean("ignore_zones") && e.srv != nil {
				if z := e.srv.checkProtectedZone(b.Status().Dimension, pos); z != "" {
					return nil, bad("blocked by protected zone %q (pass ignore_zones=true to override)", z)
				}
			}
			hold, err := p.int("hold_ms", 0)
			if err != nil {
				return nil, err
			}
			if p.has("tool") {
				if err := b.Hold(ctx, p.str("tool")); err != nil {
					return nil, err
				}
				time.Sleep(60 * time.Millisecond)
			} else if !p.has("auto_tool") || p.boolean("auto_tool") {
				if held, _ := b.HoldBestToolFor(ctx, b.Block(pos).Name); held != "" {
					time.Sleep(60 * time.Millisecond)
				}
			}
			return b.Break(ctx, pos, int64(hold))
		},
		"place": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			pos, err := p.pos("")
			if err != nil {
				return nil, err
			}
			if !p.boolean("ignore_zones") && e.srv != nil {
				if z := e.srv.checkProtectedZone(b.Status().Dimension, pos); z != "" {
					return nil, bad("blocked by protected zone %q (pass ignore_zones=true to override)", z)
				}
			}
			return b.Place(ctx, pos, p.str("item"))
		},
		"use_block": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			pos, err := p.pos("")
			if err != nil {
				return nil, err
			}
			if p.has("item") {
				if err := b.Hold(ctx, p.str("item")); err != nil {
					return nil, err
				}
				time.Sleep(60 * time.Millisecond)
			}
			opened, err := b.UseBlock(ctx, pos)
			if err != nil {
				return nil, err
			}
			out := map[string]any{"used": b.Block(pos).Name}
			if opened != "" {
				cont := b.Inventory().Container
				out["opened"] = opened
				out["container"] = cont
				e.mu.Lock()
				pCopy := pos
				e.openContPos = &pCopy
				e.mu.Unlock()
				if cont != nil && e.srv != nil {
					e.srv.recordContainer(e.name, b.Status().Dimension, pos, cont.Type, cont.Items)
				}
			}
			return out, nil
		},
		"use_item": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			if p.has("item") {
				if err := b.Hold(ctx, p.str("item")); err != nil {
					return nil, err
				}
				time.Sleep(60 * time.Millisecond)
			}
			hold, err := p.int("hold_ms", 0)
			if err != nil {
				return nil, err
			}
			if hold > 10000 {
				return nil, bad("hold_ms at most 10000")
			}
			return map[string]string{"used": b.HeldName()}, b.UseItem(ctx, hold)
		},
		"eat": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			food, err := b.Eat(ctx, p.str("item"))
			return map[string]float32{"food": food}, err
		},
		"attack": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			if err := p.need("id"); err != nil {
				return nil, err
			}
			id, err := p.num("id", 0)
			if err != nil {
				return nil, err
			}
			times, err := p.int("times", 1)
			if err != nil {
				return nil, err
			}
			times = max(1, min(times, 20))
			chase := p.boolean("chase")
			crit := p.boolean("crit")
			hits, chases := 0, 0
			for hits < times {
				a, ok := b.Actor(uint64(id))
				if !ok || a.Dead {
					return map[string]any{"hits": hits, "target": "gone or dead"}, nil
				}
				if chase && b.ReachTo(a) > bot.AttackReach-0.2 {
					if chases++; chases > 12 {
						return map[string]any{"hits": hits}, fmt.Errorf("could not catch up with %d", int64(id))
					}
					goal := cube.PosFromVec3(vec64(a.Pos))
					if _, err := b.Goto(ctx, goal, 1.5, true, 6*time.Second); err != nil && ctx.Err() != nil {
						return map[string]any{"hits": hits}, ctx.Err()
					}
					continue
				}
				var aerr error
				if crit {
					aerr = b.AttackCrit(ctx, uint64(id))
				} else {
					aerr = b.Attack(ctx, uint64(id))
				}
				if aerr != nil {
					return map[string]any{"hits": hits}, aerr
				}
				hits++
				if hits < times {
					select {
					case <-ctx.Done():
						return map[string]any{"hits": hits}, ctx.Err()
					case <-time.After(550 * time.Millisecond):
					}
				}
			}
			return map[string]any{"hits": hits}, nil
		},
		"shield": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			id, err := p.num("id", 0)
			if err != nil {
				return nil, err
			}
			ms, err := p.int("duration_ms", 1000)
			if err != nil {
				return nil, err
			}
			return map[string]any{"blocked_ms": ms}, b.ShieldBlock(ctx, uint64(id), ms)
		},
		"shoot": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			if err := p.need("id"); err != nil {
				return nil, err
			}
			id, err := p.num("id", 0)
			if err != nil {
				return nil, err
			}
			ms, err := p.int("charge_ms", 0)
			if err != nil {
				return nil, err
			}
			return map[string]any{"shot": uint64(id)}, b.Shoot(ctx, uint64(id), ms)
		},
		"interact": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			if err := p.need("id"); err != nil {
				return nil, err
			}
			id, err := p.num("id", 0)
			if err != nil {
				return nil, err
			}
			if p.has("item") {
				if err := b.Hold(ctx, p.str("item")); err != nil {
					return nil, err
				}
				time.Sleep(60 * time.Millisecond)
			}
			return nil, b.InteractEntity(ctx, uint64(id))
		},
		"select": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			slot, err := p.int("slot", -1)
			if err != nil {
				return nil, err
			}
			if err := b.Select(slot); err != nil {
				return nil, err
			}
			return map[string]any{"held_slot": slot, "held": b.HeldName()}, nil
		},
		"hold": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			if err := b.Hold(ctx, p.str("item")); err != nil {
				return nil, err
			}
			time.Sleep(60 * time.Millisecond)
			return map[string]any{"held_slot": b.Status().HeldSlot, "held": bot.ShortName(b.HeldName())}, nil
		},
		"move_item": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			if err := p.need("from", "to"); err != nil {
				return nil, err
			}
			from, err := bot.ParseSlot(p.str("from"))
			if err != nil {
				return nil, bad("%v", err)
			}
			to, err := bot.ParseSlot(p.str("to"))
			if err != nil {
				return nil, bad("%v", err)
			}
			n, err := p.int("count", 0)
			if err != nil {
				return nil, err
			}
			if err := b.MoveItem(ctx, from, to, n); err != nil {
				return nil, err
			}
			e.refreshContainerMemory(b)
			return nil, nil
		},
		"drop": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			n, err := p.int("count", 0)
			if err != nil {
				return nil, err
			}
			var from bot.SlotRef
			switch {
			case p.has("slot"):
				if from, err = bot.ParseSlot(p.str("slot")); err != nil {
					return nil, bad("%v", err)
				}
			case p.has("item"):
				inv := b.Inventory()
				want := bot.ShortName(bot.FullName(p.str("item")))
				found := false
				for _, it := range inv.Items {
					if it.Name == want && strings.HasPrefix(it.Slot, "inv:") {
						from, _ = bot.ParseSlot(it.Slot)
						found = true
						break
					}
				}
				if !found {
					return nil, bad("no %s in the inventory", want)
				}
			default:
				return nil, bad("give slot=<slot> or item=<name>")
			}
			return nil, b.DropItem(ctx, from, n)
		},
		"equip": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			if err := p.need("item"); err != nil {
				return nil, err
			}
			return nil, b.Equip(ctx, p.str("item"), p.boolean("offhand"))
		},
		"craft": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			if !p.has("item") && !p.has("recipe") {
				return nil, bad("give item=<output> or recipe=<recipe id from the recipes read>")
			}
			n, err := p.int("count", 1)
			if err != nil {
				return nil, err
			}
			if n > 256 {
				return nil, bad("count at most 256")
			}
			rid, err := p.int("recipe", 0)
			if err != nil {
				return nil, err
			}
			return b.Craft(ctx, p.str("item"), n, bot.CraftOptions{Recipe: uint32(rid)})
		},
		"grindstone": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			if err := p.need("item"); err != nil {
				return nil, err
			}
			got, err := b.Grindstone(ctx, p.str("item"), p.str("second"))
			if err != nil {
				return nil, err
			}
			return map[string]string{"result": got}, nil
		},
		"mount": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			if err := p.need("id"); err != nil {
				return nil, err
			}
			id, err := p.int("id", 0)
			if err != nil {
				return nil, err
			}
			return b.Mount(ctx, uint64(id))
		},
		"dismount": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			return nil, b.Dismount(ctx)
		},
		"drive": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			if err := p.need("x", "z"); err != nil {
				return nil, err
			}
			x, err := p.num("x", 0)
			if err != nil {
				return nil, err
			}
			z, err := p.num("z", 0)
			if err != nil {
				return nil, err
			}
			rng, err := p.num("range", 2)
			if err != nil {
				return nil, err
			}
			ms, err := p.int("timeout_ms", 120000)
			if err != nil {
				return nil, err
			}
			return b.Drive(ctx, x, z, rng, time.Duration(min(ms, 600000))*time.Millisecond)
		},
		"glide": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			if err := p.need("x", "z"); err != nil {
				return nil, err
			}
			x, err := p.num("x", 0)
			if err != nil {
				return nil, err
			}
			z, err := p.num("z", 0)
			if err != nil {
				return nil, err
			}
			ms, err := p.int("timeout_ms", 60000)
			if err != nil {
				return nil, err
			}
			return b.Glide(ctx, x, z, p.boolean("rockets"), time.Duration(min(ms, 300000))*time.Millisecond)
		},
		"item_request": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			acts, err := listParam[bot.RequestAction](p, "actions")
			if err != nil {
				return nil, err
			}
			filters, err := listParam[string](p, "filters")
			if err != nil {
				return nil, err
			}
			return b.ItemRequest(ctx, acts, filters, p.str("result"))
		},
		"enchant": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			opt, err := p.int("option", -1)
			if err != nil {
				return nil, err
			}
			return b.Enchant(ctx, p.str("item"), opt)
		},
		"trade": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			if err := p.need("index"); err != nil {
				return nil, err
			}
			i, err := p.int("index", 0)
			if err != nil {
				return nil, err
			}
			n, err := p.int("times", 1)
			if err != nil {
				return nil, err
			}
			return b.Trade(ctx, i, min(n, 64))
		},
		"anvil": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			if err := p.need("item"); err != nil {
				return nil, err
			}
			if p.str("material") == "" && p.str("rename") == "" {
				return nil, bad("give material=<item or enchanted_book> and/or rename=<name>")
			}
			got, err := b.Anvil(ctx, p.str("item"), p.str("material"), p.str("rename"))
			return map[string]any{"result": got}, err
		},
		"smelt": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			n, err := p.int("count", 0)
			if err != nil {
				return nil, err
			}
			wait, err := p.int("wait_ms", 0)
			if err != nil {
				return nil, err
			}
			return b.Smelt(ctx, p.str("item"), n, p.str("fuel"), time.Duration(min(wait, 600000))*time.Millisecond)
		},
		"brew": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			n, err := p.int("count", 3)
			if err != nil {
				return nil, err
			}
			wait, err := p.int("wait_ms", 0)
			if err != nil {
				return nil, err
			}
			return b.Brew(ctx, p.str("ingredient"), p.str("bottle"), n, time.Duration(min(wait, 120000))*time.Millisecond)
		},
		"deposit": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			n, err := p.int("count", 0)
			if err != nil {
				return nil, err
			}
			res, err := b.Deposit(ctx, p.str("item"), n)
			e.refreshContainerMemory(b)
			return res, err
		},
		"withdraw": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			n, err := p.int("count", 0)
			if err != nil {
				return nil, err
			}
			res, err := b.Withdraw(ctx, p.str("item"), n)
			e.refreshContainerMemory(b)
			return res, err
		},
		"respawn": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			return nil, b.Respawn()
		},
		"close_container": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			e.refreshContainerMemory(b)
			e.mu.Lock()
			e.openContPos = nil
			e.mu.Unlock()
			return nil, b.CloseContainer()
		},
		"collect": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			radius, err := p.num("radius", 8)
			if err != nil {
				return nil, err
			}
			radius = math.Min(radius, 24)
			want := strings.ToLower(p.str("item"))
			before := b.Inventory().Totals
			visited := 0
			var problems []string
			skip := map[uint64]int{}
			for round := 0; round < 16; round++ {
				var target *bot.GroundItem
				me := b.Feet()
				items := b.GroundItems()
				sort.Slice(items, func(i, j int) bool { return items[i].Pos.Sub(me).Len() < items[j].Pos.Sub(me).Len() })
				for i := range items {
					g := items[i]
					if float64(g.Pos.Sub(me).Len()) > radius || (want != "" && !strings.Contains(g.Name, want)) || skip[g.RuntimeID] >= 2 {
						continue
					}
					target = &g
					break
				}
				if target == nil {
					break
				}
				goal := cube.PosFromVec3(vec64(target.Pos))
				_, err := b.Goto(ctx, goal, 0, false, 20*time.Second) // onto the item's block: the pickup box is small
				var pe *bot.PathError
				if errors.As(err, &pe) && pe.ClosestDist <= 2 {
					// the item lies where no one can stand (on a slab of leaves, in a corner): the pickup range
					// is about a block around the body, so the closest standing spot often is enough
					_, err = b.Goto(ctx, pe.Closest, 0, false, 20*time.Second)
				}
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				if err != nil {
					problems = append(problems, fmt.Sprintf("%s at %v: %v", target.Name, goal, err))
				}
				visited++
				skip[target.RuntimeID]++
				time.Sleep(500 * time.Millisecond)
			}
			after := b.Inventory().Totals
			gained := map[string]int{}
			for k, v := range after {
				if d := v - before[k]; d > 0 {
					gained[k] = d
				}
			}
			out := map[string]any{"visited": visited, "gained": gained}
			if len(problems) > 0 {
				out["problems"] = problems
			}
			var left []string
			for _, g := range b.GroundItems() {
				if float64(g.Pos.Sub(b.Feet()).Len()) <= radius && (want == "" || strings.Contains(g.Name, want)) {
					left = append(left, fmt.Sprintf("%dx %s at %.1f,%.1f,%.1f", g.Count, g.Name, g.Pos[0], g.Pos[1], g.Pos[2]))
				}
			}
			if len(left) > 0 {
				out["left_on_ground"] = left
			}
			return out, nil
		},
		"form": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			if err := p.need("id"); err != nil {
				return nil, err
			}
			id, err := p.num("id", 0)
			if err != nil {
				return nil, err
			}
			return nil, b.AnswerForm(uint32(id), p.str("response"))
		},
		"packet": func(ctx context.Context, b *bot.Bot, e *entry, p params) (any, error) {
			if err := p.need("type"); err != nil {
				return nil, err
			}
			var fields json.RawMessage
			if p.has("fields") {
				switch v := p["fields"].(type) {
				case string:
					fields = json.RawMessage(v)
				default:
					fields, _ = json.Marshal(v)
				}
			}
			sent, err := b.SendRaw(p.str("type"), fields)
			if err != nil {
				return nil, err
			}
			return map[string]json.RawMessage{"sent": json.RawMessage(sent)}, nil
		},
	}
}

// routeOpts reads the route options of goto and path.
func routeOpts(p params) (bot.RouteOptions, error) {
	o := bot.RouteOptions{Dig: p.boolean("dig"), Place: p.boolean("place"), NoDoors: p.boolean("no_doors"), NoClimb: p.boolean("no_climb"),
		Sprint: p.boolean("sprint"), PlaceItem: p.str("place_item")}
	var errs [4]error
	var drop, nodes int
	drop, errs[0] = p.int("max_drop", 3)
	o.DigCost, errs[1] = p.num("dig_cost", 0)
	o.PlaceCost, errs[2] = p.num("place_cost", 0)
	nodes, errs[3] = p.int("max_nodes", 0)
	if err := firstErr(errs[:]...); err != nil {
		return o, err
	}
	o.MaxDrop, o.MaxNodes = max(1, min(drop, 20)), max(0, min(nodes, 200000))
	split := func(k string) []string {
		var out []string
		for _, s := range strings.Split(p.str(k), ",") {
			if s = strings.TrimSpace(s); s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	o.DigBlocks, o.Avoid = split("dig_blocks"), split("avoid")
	return o, nil
}

func firstErr(errs ...error) error {
	for _, e := range errs {
		if e != nil {
			return e
		}
	}
	return nil
}

func vec64(v mgl32.Vec3) [3]float64 { return [3]float64{float64(v[0]), float64(v[1]), float64(v[2])} }

// help is GET /: a short map of the API.
func help() map[string]any {
	return map[string]any{
		"about": "lodestar bot API. Full guide: docs/AGENT_GUIDE.md; rules: docs/RULES.md. Positions are block coordinates (x east, y up, z south).",
		"bots": []string{
			"GET /bots", "POST /bots {name}", "DELETE /bots/{name}",
		},
		"look (never busy)": []string{
			"GET /bots/{name}/digest (compact token-budgeted summary for coding agents)",
			"GET /bots/{name}/state", "GET /bots/{name}/inventory", "GET /bots/{name}/events?since=&wait=&kinds=",
			"GET /bots/{name}/events/stream?since=&kinds= (SSE)",
			"GET /bots/{name}/containers?item=&radius=", "GET /bots/{name}/pois?tag=", "GET /bots/{name}/zones", "GET /memory",
			"GET /bots/{name}/goals?status=", "GET /bots/{name}/skills?tag=&q=&healthy_only=", "GET /bots/{name}/blackboard",
			"GET /bots/{name}/entities?radius=&type=", "GET /bots/{name}/block?x=&y=&z=", "GET /bots/{name}/find?block=&radius=&limit=",
			"GET /bots/{name}/region?x1=&y1=&z1=&x2=&y2=&z2=", "GET /bots/{name}/surface?radius=", "GET /bots/{name}/recipes?item=&input=&block=&id=&can_make=",
			"GET /bots/{name}/recipe_tags", "GET /bots/{name}/item?name=", "GET /bots/{name}/trades", "GET /bots/{name}/enchant_options",
			"GET /bots/{name}/light?x=&y=&z=", "GET /bots/{name}/dark_spots?radius=", "GET /bots/{name}/block_entities?radius=&type=", "GET /bots/{name}/world",
			"GET /bots/{name}/path?x=&y=&z=&range=", "GET /bots/{name}/packets?since=&types=&dir=&limit=", "GET /packet-types",
		},
		"act (one at a time per bot)": []string{
			"obtain {item,count,chest_radius,mine_radius,mine} (deterministic waterfall: inv -> ground -> chests -> craft -> mine)",
			"move {forward,strafe,jump,sprint,sneak,yaw,pitch,ms}", "look {yaw,pitch | x,y,z}", "goto {x,y,z,range,sprint,timeout_ms, dig,place,place_item,dig_blocks,avoid,no_doors,no_climb,max_drop,dig_cost,place_cost}",
			"keys {forward,strafe,jump,sprint,sneak,yaw,pitch | release}", "pillar {count,item}", "bridge {direction,count,distance,item}", "fill {x1,y1,z1,x2,y2,z2,item,hollow}", "stairs {direction,steps,up,item}", "watch_blocks {radius,blocks,states,liquids,max_per_s}",
			"break {x,y,z,tool,hold_ms}", "place {x,y,z,item}", "use_block {x,y,z,item}", "use_item {item,hold_ms}", "eat {item}",
			"attack {id,times,chase,crit}", "shield {id,duration_ms}", "shoot {id,charge_ms}", "interact {id,item}", "select {slot}", "hold {item}", "move_item {from,to,count}", "deposit {item,count}", "withdraw {item,count}", "drop {slot|item,count}",
			"equip {item,offhand}", "craft {item|recipe,count}", "smelt {item,count,fuel,wait_ms}", "brew {ingredient,bottle,count,wait_ms}", "enchant {item,option}", "trade {index,times}",
			"anvil {item,material,rename}", "item_request {actions:[...],filters,result}",
			"grindstone {item,second}", "mount {id}", "dismount", "drive {x,z,range,timeout_ms}", "glide {x,z,rockets,timeout_ms}", "close_container", "respawn", "collect {radius,item}", "form {id,response}", "packet {type,fields}",
		},
		"memory & goals (never busy)": []string{
			"POST /bots/{name}/poi_set {name,tag,x,y,z,note}", "POST /bots/{name}/poi_del {name}",
			"POST /bots/{name}/zone_add {name,x1,y1,z1,x2,y2,z2,note}", "POST /bots/{name}/zone_del {name}",
			"POST /bots/{name}/goal_add {title,priority,parent,claim,notes}", "POST /bots/{name}/goal_claim {id,force}",
			"POST /bots/{name}/goal_done {id,notes}", "POST /bots/{name}/goal_fail {id,error}", "POST /bots/{name}/goal_del {id}",
		},
		"talk (rate limited)": []string{"chat {text}", "plan {text}  -> \"[Plan] text\" in chat (prefix in chat_language), at most every 8 s"},
		"always":              []string{"stop  (cancels the running action, lets go of every key)"},
		"slots":               "inv:0-35 (0-8 hotbar), armor:head|chest|legs|feet, offhand, container:N, ui:N or ui:<name> (workstation slots, see GET /ui-slots), output (a craft's result)",
		"scripts & skills":    []string{"POST /bots/{name}/script {code|name, args, timeout_s}", "GET /bots/{name}/scripts[/{id}]", "GET|POST /skills {name,code,description,tags,preconditions,expect_item_gain,expect_min_moved}", "POST /bots/{name}/skill_save {...}"},
		"reflexes":            []string{"GET|POST /bots/{name}/reflexes {auto_eat,... | all | defaults}", "GET|POST /bots/{name}/reflexes/rules", "PATCH|DELETE /bots/{name}/reflexes/rules/{id}", "POST /bots/{name}/reflex_add|reflex_edit|reflex_del|reflex_presets"},
		"time":                fmt.Sprint("time_of_day 0-24000: 0 sunrise, 6000 noon, 12000 sunset, 18000 midnight"),
	}
}

// listParam reads a list parameter given as a JSON array in the body or as a JSON string.
func listParam[T any](p params, k string) ([]T, error) {
	v, ok := p[k]
	if !ok || v == nil {
		return nil, nil
	}
	var raw []byte
	if str, ok := v.(string); ok {
		raw = []byte(str)
	} else {
		var err error
		if raw, err = json.Marshal(v); err != nil {
			return nil, bad("%s: %v", k, err)
		}
	}
	var out []T
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, bad("%s must be a JSON list: %v", k, err)
	}
	return out, nil
}
