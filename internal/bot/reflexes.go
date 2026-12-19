package bot

import (
	"context"
	"math"
	"strings"

	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/go-gl/mathgl/mgl64"
)

// hostileTypes are the mobs that attack a survival player on sight (endermen, piglins, wolves and bees
// only when provoked, so they are not listed).
var hostileTypes = map[string]bool{
	"zombie": true, "husk": true, "drowned": true, "zombie_villager": true, "skeleton": true, "stray": true, "bogged": true,
	"spider": true, "cave_spider": true, "creeper": true, "witch": true, "slime": true, "magma_cube": true, "phantom": true,
	"pillager": true, "vindicator": true, "evocation_illager": true, "evoker": true, "ravager": true, "vex": true,
	"blaze": true, "ghast": true, "wither_skeleton": true, "piglin_brute": true, "hoglin": true, "zoglin": true,
	"silverfish": true, "endermite": true, "guardian": true, "elder_guardian": true, "warden": true, "breeze": true,
	"shulker": true, "wither": true, "ender_dragon": true, "creaking": true,
}

// Hostile reports whether an entity type attacks players on sight.
func Hostile(entityType string) bool { return hostileTypes[ShortName(entityType)] }

// foodOrder is the eating preference: best first. The last group is only eaten when starving.
var foodOrder = []string{
	"golden_carrot", "cooked_beef", "cooked_porkchop", "cooked_mutton", "cooked_salmon", "rabbit_stew", "cooked_chicken",
	"cooked_rabbit", "mushroom_stew", "beetroot_soup", "bread", "baked_potato", "cooked_cod", "pumpkin_pie", "apple",
	"carrot", "melon_slice", "sweet_berries", "glow_berries", "beef", "porkchop", "mutton", "rabbit", "cod", "salmon",
	"potato", "beetroot", "cookie", "dried_kelp", "honey_bottle",
}
var starvingFood = []string{"chicken", "rotten_flesh", "spider_eye", "poisonous_potato"}

// BestFood picks the food to eat from the inventory ("" = none). desperate allows food with bad effects.
func (b *Bot) BestFood(desperate bool) string {
	inv := b.Inventory()
	have := map[string]bool{}
	for _, it := range inv.Items {
		if strings.HasPrefix(it.Slot, "inv:") {
			have[it.Name] = true
		}
	}
	for _, f := range foodOrder {
		if have[f] {
			return f
		}
	}
	if desperate {
		for _, f := range starvingFood {
			if have[f] {
				return f
			}
		}
	}
	return ""
}

// weaponOrder is the melee preference.
var weaponOrder = []string{
	"netherite_sword", "diamond_sword", "netherite_axe", "diamond_axe", "iron_sword", "iron_axe", "stone_sword",
	"golden_sword", "stone_axe", "wooden_sword", "golden_axe", "wooden_axe", "mace", "trident",
}

// HoldBestWeapon takes the best melee weapon in the inventory into the hand (no error when there is none).
func (b *Bot) HoldBestWeapon(ctx context.Context) error {
	have := map[string]bool{}
	for _, it := range b.Inventory().Items {
		if strings.HasPrefix(it.Slot, "inv:") {
			have[it.Name] = true
		}
	}
	if h := ShortName(b.HeldName()); h != "" {
		for _, w := range weaponOrder {
			if w == h {
				return nil // already armed (maybe not the best, but switching costs a tick)
			}
		}
	}
	for _, w := range weaponOrder {
		if have[w] {
			return b.Hold(ctx, w)
		}
	}
	return nil
}

// toolClassOrder maps preferred tool classes to tier-ranked item names.
var toolClassOrder = map[string][]string{
	"pickaxe": {"netherite_pickaxe", "diamond_pickaxe", "iron_pickaxe", "stone_pickaxe", "golden_pickaxe", "wooden_pickaxe"},
	"axe":     {"netherite_axe", "diamond_axe", "iron_axe", "stone_axe", "golden_axe", "wooden_axe"},
	"shovel":  {"netherite_shovel", "diamond_shovel", "iron_shovel", "stone_shovel", "golden_shovel", "wooden_shovel"},
	"hoe":     {"netherite_hoe", "diamond_hoe", "iron_hoe", "stone_hoe", "golden_hoe", "wooden_hoe"},
	"shears":  {"shears"},
}

// preferredToolClass returns the ideal tool class for breaking blockName, or "" for hand-breakable blocks.
func preferredToolClass(blockName string) string {
	n := strings.ToLower(ShortName(blockName))
	switch {
	case strings.Contains(n, "wool") || strings.Contains(n, "vine") || strings.Contains(n, "cobweb"):
		return "shears"
	case strings.Contains(n, "log") || strings.Contains(n, "wood") || strings.Contains(n, "planks") ||
		strings.Contains(n, "chest") || strings.Contains(n, "crafting_table") || strings.Contains(n, "barrel") ||
		strings.Contains(n, "fence") || strings.Contains(n, "sign") || strings.Contains(n, "bookshelf") ||
		strings.Contains(n, "ladder") || strings.Contains(n, "pumpkin") || strings.Contains(n, "melon"):
		return "axe"
	case strings.Contains(n, "dirt") || strings.Contains(n, "grass_block") || strings.Contains(n, "sand") ||
		strings.Contains(n, "gravel") || strings.Contains(n, "clay") || strings.Contains(n, "snow") ||
		strings.Contains(n, "mud") || strings.Contains(n, "mycelium") || strings.Contains(n, "podzol") ||
		strings.Contains(n, "farmland") || strings.Contains(n, "soul_soil"):
		return "shovel"
	case strings.Contains(n, "leaves") || strings.Contains(n, "hay_block") || strings.Contains(n, "sculk") ||
		strings.Contains(n, "sponge") || strings.Contains(n, "wart_block") || strings.Contains(n, "moss_block"):
		return "hoe"
	case strings.Contains(n, "stone") || strings.Contains(n, "ore") || strings.Contains(n, "deepslate") ||
		strings.Contains(n, "brick") || strings.Contains(n, "obsidian") || strings.Contains(n, "netherrack") ||
		strings.Contains(n, "furnace") || strings.Contains(n, "anvil") || strings.Contains(n, "grindstone") ||
		strings.Contains(n, "basalt") || strings.Contains(n, "granite") || strings.Contains(n, "diorite") ||
		strings.Contains(n, "andesite") || strings.Contains(n, "tuff") || strings.Contains(n, "calcite") ||
		strings.Contains(n, "terracotta") || strings.Contains(n, "concrete") || strings.Contains(n, "copper") ||
		strings.Contains(n, "iron_block") || strings.Contains(n, "gold_block") || strings.Contains(n, "diamond_block") ||
		strings.Contains(n, "quartz") || strings.Contains(n, "prismarine") || strings.Contains(n, "end_stone") ||
		strings.Contains(n, "rail") || strings.Contains(n, "ice") || strings.Contains(n, "amethyst") ||
		strings.Contains(n, "dripstone") || strings.Contains(n, "lantern") || strings.Contains(n, "cauldron") ||
		strings.Contains(n, "brewing_stand") || strings.Contains(n, "enchanting_table") || strings.Contains(n, "hopper"):
		return "pickaxe"
	}
	return ""
}

// BestToolFor returns the best tool name present in inv for breaking blockName, or "".
func BestToolFor(blockName string, inv map[string]int) string {
	class := preferredToolClass(blockName)
	if class == "" {
		return ""
	}
	for _, t := range toolClassOrder[class] {
		if inv[t] > 0 {
			return t
		}
	}
	return ""
}

// HoldBestToolFor equips the optimal tool from inventory for breaking blockName (no-op if none or already held).
func (b *Bot) HoldBestToolFor(ctx context.Context, blockName string) (string, error) {
	want := BestToolFor(blockName, b.Inventory().Totals)
	if want == "" {
		return "", nil
	}
	if ShortName(b.HeldName()) == want {
		return want, nil
	}
	if err := b.Hold(ctx, want); err != nil {
		return "", err
	}
	return want, nil
}

// SafeHeading returns the walking direction closest to yaw that does not run into a wall, off a drop of
// more than 3 blocks, or into lava/fire. ok is false when no direction is safe (yaw is returned then).
func (b *Bot) SafeHeading(yaw float32) (float32, bool) {
	feet := b.Feet()
	start := mgl64.Vec3{float64(feet[0]), float64(feet[1]) + 0.01, float64(feet[2])}
	for _, off := range []float32{0, 30, -30, 60, -60, 90, -90, 135, -135, 180} {
		y := yaw + off
		r := float64(y) * math.Pi / 180
		dir := mgl64.Vec3{-math.Sin(r), 0, math.Cos(r)}
		if b.headingSafe(start, dir) {
			return normYaw(y), true
		}
	}
	return yaw, false
}

func (b *Bot) headingSafe(start, dir mgl64.Vec3) bool {
	for _, step := range []float64{0.8, 1.6, 2.4} {
		p := cube.PosFromVec3(start.Add(dir.Mul(step)))
		k, _ := b.cell(p)
		if k == cellDanger {
			return false
		}
		if k == cellBlocked {
			// a one-block step is fine if there is room above it
			if !b.passable(up(p, 1)) || !b.passable(up(p, 2)) {
				return false
			}
			continue
		}
		if !b.passable(up(p, 1)) {
			return false
		}
		// ground within 3 blocks below, and not lava
		ground := false
		for d := 1; d <= 4; d++ {
			k, blk := b.cell(p.Sub(cube.Pos{0, d, 0}))
			if k == cellDanger {
				return false
			}
			if k == cellBlocked || (blk != nil && isWater(blk)) {
				ground = true
				break
			}
		}
		if !ground {
			return false
		}
	}
	return true
}
