package bot

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// Ingredient is one input of a recipe: Count items matching Item (an item name, "tag:<tag>" or
// "molang:<expression>").
type Ingredient struct {
	Item  string `json:"item"`
	Meta  int    `json:"meta,omitempty"` // -1 = any
	Count int    `json:"count"`
	Role  string `json:"role,omitempty"` // smithing: template, base, addition
	desc  protocol.ItemDescriptor
}

// Recipe is a recipe the server sent: crafting table / inventory grid, stonecutter, smithing table, ...
type Recipe struct {
	NetworkID   uint32       `json:"id"`
	RecipeID    string       `json:"name,omitempty"` // e.g. "minecraft:oak_planks_from_logs"
	Output      string       `json:"output"`
	OutputCount int          `json:"output_count"`
	Inputs      []Ingredient `json:"inputs"`
	Kind        string       `json:"kind"` // shaped, shapeless, smithing_transform, smithing_trim
	Width       int          `json:"width,omitempty"`
	Height      int          `json:"height,omitempty"`
	NeedsTable  bool         `json:"needs_crafting_table,omitempty"` // needs a 3x3 grid
	Block       string       `json:"block"`                          // crafting_table, stonecutter, smithing_table, ...
	Priority    int          `json:"priority,omitempty"`
	CanMake     *bool        `json:"can_make_now,omitempty"` // filled by Recipes when asked
	Missing     string       `json:"missing,omitempty"`
	Shaped      bool         `json:"-"`
	descriptors []protocol.ItemDescriptorCount
	output      protocol.ItemStack
}

// craftable says whether Craft handles the recipe's block.
func (r Recipe) craftable() bool {
	switch r.Block {
	case "crafting_table", "deprecated", "stonecutter", "smithing_table":
		return true
	}
	return false
}

// CraftVariant selects the wire format of a crafting-grid craft (kept for experiments).
// 1 = open the inventory screen first, 2 = full result item, 4 = put the ingredients in the grid and use
// CraftRecipe, 8 = consume from the combined hotbar-and-inventory container.
var CraftVariant = 9 // found against BDS 1.26.70: inventory screen open + consume from the combined container

func (b *Bot) setRecipes(p *packet.CraftingData) {
	var out []Recipe
	conv := func(in []protocol.ItemDescriptorCount) ([]Ingredient, int) {
		agg := map[string]*Ingredient{}
		var order []string
		slots := 0
		for _, d := range in {
			if _, ok := d.Descriptor.(*protocol.InvalidItemDescriptor); ok || d.Count == 0 {
				continue
			}
			slots++
			ing := describe(d)
			key := fmt.Sprintf("%s/%d", ing.Item, ing.Meta)
			if a, ok := agg[key]; ok {
				a.Count += int(d.Count)
				continue
			}
			agg[key] = &ing
			order = append(order, key)
		}
		res := make([]Ingredient, 0, len(order))
		for _, k := range order {
			res = append(res, *agg[k])
		}
		return res, slots
	}
	add := func(id uint32, name, block string, in []protocol.ItemDescriptorCount, outItems []protocol.ItemStack, shaped bool, w, h int, prio int32) {
		if len(outItems) == 0 {
			return
		}
		inputs, slots := conv(in)
		kind := "shapeless"
		if shaped {
			kind = "shaped"
		}
		r := Recipe{NetworkID: id, RecipeID: name, Output: ShortName(b.items.name(outItems[0].NetworkID)), OutputCount: int(outItems[0].Count),
			Inputs: inputs, Shaped: shaped, Kind: kind, Width: w, Height: h, Block: block, Priority: int(prio), descriptors: in, output: outItems[0]}
		if block == "crafting_table" || block == "deprecated" {
			r.NeedsTable = slots > 4 || w > 2 || h > 2
		}
		out = append(out, r)
	}
	for _, r := range p.ShapedRecipes {
		add(r.RecipeNetworkID, r.RecipeID, r.Block, r.Input, r.Output, true, int(r.Width), int(r.Height), r.Priority)
	}
	for _, r := range p.ShapelessRecipes {
		add(r.RecipeNetworkID, r.RecipeID, r.Block, r.Input, r.Output, false, 0, 0, r.Priority)
	}
	smith := func(id uint32, name, block string, t, base, a protocol.ItemDescriptorCount, result *protocol.ItemStack) {
		var inputs []Ingredient
		for _, x := range []struct {
			d    protocol.ItemDescriptorCount
			role string
		}{{t, "template"}, {base, "base"}, {a, "addition"}} {
			if _, ok := x.d.Descriptor.(*protocol.InvalidItemDescriptor); ok || x.d.Descriptor == nil {
				continue
			}
			ing := describe(x.d)
			ing.Count, ing.Role = 1, x.role
			inputs = append(inputs, ing)
		}
		r := Recipe{NetworkID: id, RecipeID: name, Inputs: inputs, Block: block, Kind: "smithing_transform", OutputCount: 1}
		if result != nil {
			r.Output, r.output = ShortName(b.items.name(result.NetworkID)), *result
		} else {
			r.Kind, r.Output = "smithing_trim", "armor_trim (the base item, trimmed)"
		}
		out = append(out, r)
	}
	for _, r := range p.MultiRecipes {
		// special recipes the server works out itself (map cloning, firework stars, repairs, ...)
		name := multiRecipeNames[r.UUID.String()]
		if name == "" {
			name = "special " + r.UUID.String()
		}
		out = append(out, Recipe{NetworkID: r.RecipeNetworkID, RecipeID: r.UUID.String(), Output: name, Kind: "multi", Block: "special", Inputs: []Ingredient{}})
	}
	for _, r := range p.SmithingTransformRecipes {
		res := r.Result
		smith(r.RecipeNetworkID, r.RecipeID, r.Block, r.Template, r.Base, r.Addition, &res)
	}
	for _, r := range p.SmithingTrimRecipes {
		smith(r.RecipeNetworkID, r.RecipeID, r.Block, r.Template, r.Base, r.Addition, nil)
	}
	b.mu.Lock()
	if p.ClearRecipes {
		b.recipes = out
	} else {
		b.recipes = append(b.recipes, out...)
	}
	b.mu.Unlock()
}

func describe(d protocol.ItemDescriptorCount) Ingredient {
	ing := Ingredient{Count: int(d.Count), Meta: -1, desc: d.Descriptor}
	switch x := d.Descriptor.(type) {
	case *protocol.DefaultItemDescriptor:
		ing.Item = ShortName(x.Name)
		if x.MetadataValue != 32767 && x.MetadataValue >= 0 {
			ing.Meta = int(x.MetadataValue)
		}
		// some recipes (stonecutter) spell the metadata into the name: "minecraft:cobbled_deepslate:0"
		if i := strings.LastIndexByte(ing.Item, ':'); i > 0 {
			if n, err := strconv.Atoi(ing.Item[i+1:]); err == nil {
				ing.Item = ing.Item[:i]
				if n != 0 && n != 32767 {
					ing.Meta = n
				}
			}
		}
	case *protocol.ItemTagItemDescriptor:
		ing.Item = "tag:" + ShortName(x.Tag)
	case *protocol.MoLangItemDescriptor:
		ing.Item = "molang:" + x.Expression
	default:
		ing.Item = fmt.Sprintf("%T", d.Descriptor)
	}
	return ing
}

// ---- item tags -------------------------------------------------------------------------------------

// Bedrock does not send vanilla item tags to clients (only custom items carry theirs in the item
// registry, which itemTable reads). The tags vanilla recipes use are spelled out here by name pattern.
var knownTags = []string{"planks", "logs", "logs_that_burn", "wooden_slabs", "stone_tool_materials", "stone_crafting_materials",
	"coals", "wool", "soul_fire_base_blocks", "sand", "arrow", "boat", "boats", "trim_templates", "trimmable_armors", "trim_materials",
	"netherite_tool_materials", "iron_tool_materials", "diamond_tool_materials", "gold_tool_materials", "wooden_tool_materials",
	"copper_tool_materials", "is_tool", "is_armor", "is_sword", "is_pickaxe", "is_axe", "is_shovel", "is_hoe", "digger",
	"horse_armor", "music_disc", "is_fish", "is_meat", "is_food", "egg", "banner", "candles", "crimson_stems", "warped_stems",
	"mangrove_logs", "bamboo_blocks", "cherry_logs", "pale_oak_logs", "oak_logs", "spruce_logs", "birch_logs", "jungle_logs",
	"acacia_logs", "dark_oak_logs", "glass", "terracotta", "concrete_powder", "shulker_boxes", "dyes", "is_dye", "beds",
	"wooden_doors", "wooden_buttons", "wooden_pressure_plates", "wooden_fences", "wooden_stairs", "leaves", "saplings",
	"flowers", "small_flowers", "decorated_pot_sherds", "chest_boat", "is_trident", "is_shears", "copper", "metal_nuggets", "mushrooms_for_stew"}

var woodNames = []string{"oak", "spruce", "birch", "jungle", "acacia", "dark_oak", "mangrove", "cherry", "bamboo", "crimson", "warped", "pale_oak"}

var dyeColours = []string{"white", "orange", "magenta", "light_blue", "yellow", "lime", "pink", "gray", "light_gray", "cyan", "purple", "blue", "brown", "green", "red", "black"}

func hasAnySuffix(s string, suf ...string) bool {
	for _, x := range suf {
		if strings.HasSuffix(s, x) {
			return true
		}
	}
	return false
}

func isIn(s string, list ...string) bool {
	for _, x := range list {
		if s == x {
			return true
		}
	}
	return false
}

// tagMembers decides whether an item belongs to a vanilla item tag (see knownTags).
func tagMembers(tag, item string) bool {
	item = ShortName(item)
	tag = ShortName(tag)
	if strings.HasSuffix(tag, "_logs") || strings.HasSuffix(tag, "_stems") {
		w := strings.TrimSuffix(strings.TrimSuffix(tag, "_logs"), "_stems")
		if isIn(w, woodNames...) {
			return isIn(item, w+"_log", w+"_wood", "stripped_"+w+"_log", "stripped_"+w+"_wood", w+"_stem", w+"_hyphae", "stripped_"+w+"_stem", "stripped_"+w+"_hyphae")
		}
	}
	switch tag {
	case "planks":
		return strings.HasSuffix(item, "_planks")
	case "logs", "logs_that_burn":
		ok := hasAnySuffix(item, "_log", "_wood", "_stem", "_hyphae") && item != "petrified_oak_log"
		if tag == "logs_that_burn" {
			ok = ok && !strings.Contains(item, "crimson") && !strings.Contains(item, "warped")
		}
		return ok
	case "bamboo_blocks":
		return item == "bamboo_block" || item == "stripped_bamboo_block"
	case "wooden_slabs":
		return strings.HasSuffix(item, "_slab") && isWoodName(item)
	case "wooden_stairs":
		return strings.HasSuffix(item, "_stairs") && isWoodName(item)
	case "wooden_doors":
		return strings.HasSuffix(item, "_door") && (isWoodName(item) || item == "wooden_door")
	case "wooden_buttons":
		return strings.HasSuffix(item, "_button") && (isWoodName(item) || item == "wooden_button")
	case "wooden_pressure_plates":
		return strings.HasSuffix(item, "_pressure_plate") && (isWoodName(item) || item == "wooden_pressure_plate")
	case "wooden_fences":
		return strings.HasSuffix(item, "_fence") && isWoodName(item)
	case "stone_tool_materials", "stone_crafting_materials":
		return isIn(item, "cobblestone", "blackstone", "cobbled_deepslate")
	case "wooden_tool_materials":
		return strings.HasSuffix(item, "_planks")
	case "iron_tool_materials":
		return item == "iron_ingot"
	case "copper_tool_materials", "copper":
		return item == "copper_ingot"
	case "gold_tool_materials":
		return item == "gold_ingot"
	case "diamond_tool_materials":
		return item == "diamond"
	case "metal_nuggets":
		return isIn(item, "iron_nugget", "gold_nugget", "copper_nugget")
	case "mushrooms_for_stew":
		return item == "red_mushroom" || item == "brown_mushroom"
	case "netherite_tool_materials":
		return item == "netherite_ingot"
	case "coals":
		return item == "coal" || item == "charcoal"
	case "wool":
		return strings.HasSuffix(item, "_wool")
	case "soul_fire_base_blocks":
		return item == "soul_sand" || item == "soul_soil"
	case "sand":
		return item == "sand" || item == "red_sand"
	case "arrow":
		return item == "arrow"
	case "boat", "boats":
		return strings.HasSuffix(item, "_boat") || strings.HasSuffix(item, "_raft")
	case "chest_boat":
		return strings.HasSuffix(item, "_chest_boat") || strings.HasSuffix(item, "_chest_raft")
	case "trim_templates":
		return strings.HasSuffix(item, "_armor_trim_smithing_template")
	case "trimmable_armors", "is_armor":
		return hasAnySuffix(item, "_helmet", "_chestplate", "_leggings", "_boots") && item != "turtle_helmet" || item == "turtle_helmet" ||
			(tag == "is_armor" && item == "elytra")
	case "trim_materials":
		return isIn(item, "iron_ingot", "copper_ingot", "gold_ingot", "lapis_lazuli", "emerald", "diamond", "netherite_ingot", "redstone", "amethyst_shard", "quartz", "resin_brick")
	case "is_sword":
		return strings.HasSuffix(item, "_sword")
	case "is_pickaxe":
		return strings.HasSuffix(item, "_pickaxe")
	case "is_axe":
		return strings.HasSuffix(item, "_axe")
	case "is_shovel":
		return strings.HasSuffix(item, "_shovel")
	case "is_hoe":
		return strings.HasSuffix(item, "_hoe")
	case "digger":
		return hasAnySuffix(item, "_pickaxe", "_axe", "_shovel", "_hoe")
	case "is_tool":
		return hasAnySuffix(item, "_pickaxe", "_axe", "_shovel", "_hoe", "_sword", "_spear") || isIn(item, "shears", "trident", "mace")
	case "is_trident":
		return item == "trident"
	case "is_shears":
		return item == "shears"
	case "horse_armor":
		return strings.HasSuffix(item, "_horse_armor")
	case "music_disc":
		return strings.HasPrefix(item, "music_disc_")
	case "is_fish":
		return isIn(item, "cod", "salmon", "tropical_fish", "pufferfish", "cooked_cod", "cooked_salmon")
	case "is_meat":
		return isIn(item, "beef", "cooked_beef", "porkchop", "cooked_porkchop", "chicken", "cooked_chicken", "mutton", "cooked_mutton", "rabbit", "cooked_rabbit", "rotten_flesh")
	case "is_food":
		return isIn(item, foodOrder...) || isIn(item, starvingFood...)
	case "egg":
		return isIn(item, "egg", "blue_egg", "brown_egg")
	case "banner":
		return item == "banner" || strings.HasSuffix(item, "_banner")
	case "candles":
		return item == "candle" || strings.HasSuffix(item, "_candle")
	case "glass":
		return item == "glass" || strings.HasSuffix(item, "_stained_glass")
	case "terracotta":
		return item == "hardened_clay" || strings.HasSuffix(item, "_terracotta")
	case "concrete_powder":
		return strings.HasSuffix(item, "_concrete_powder")
	case "shulker_boxes":
		return strings.HasSuffix(item, "shulker_box")
	case "dyes", "is_dye":
		for _, c := range dyeColours {
			if item == c+"_dye" {
				return true
			}
		}
		return isIn(item, "ink_sac", "bone_meal", "cocoa_beans", "lapis_lazuli")
	case "beds":
		return item == "bed" || strings.HasSuffix(item, "_bed")
	case "leaves":
		return strings.HasSuffix(item, "_leaves") || item == "leaves" || item == "leaves2"
	case "saplings":
		return strings.HasSuffix(item, "_sapling") || item == "sapling" || item == "mangrove_propagule"
	case "flowers", "small_flowers":
		return isIn(item, "dandelion", "poppy", "blue_orchid", "allium", "azure_bluet", "red_tulip", "orange_tulip", "white_tulip",
			"pink_tulip", "oxeye_daisy", "cornflower", "lily_of_the_valley", "wither_rose", "torchflower", "open_eyeblossom", "closed_eyeblossom") ||
			(tag == "flowers" && isIn(item, "sunflower", "lilac", "rose_bush", "peony", "pink_petals", "pitcher_plant", "flowering_azalea"))
	case "decorated_pot_sherds":
		return strings.HasSuffix(item, "_pottery_sherd") || item == "brick"
	}
	return false
}

func isWoodName(item string) bool {
	for _, w := range woodNames {
		if strings.HasPrefix(item, w+"_") {
			return true
		}
	}
	return false
}

// hasTag checks the server-sent tags first, then the built-in list.
func (b *Bot) hasTag(tag, item string) bool {
	tag = ShortName(tag)
	if m := b.items.tags[tag]; m != nil && m[ShortName(item)] {
		return true
	}
	return tagMembers(tag, item)
}

// ---- MoLang item descriptors -----------------------------------------------------------------------

// molangMatch evaluates the small MoLang subset recipes use for ingredients: q.any_tag(...),
// q.all_tags(...), q.is_name_any(...), joined with ||, && and !, with parentheses. Unknown queries are
// false and reported in the error.
func (b *Bot) molangMatch(expr, item string) (bool, error) {
	p := &molang{src: expr, b: b, item: ShortName(item)}
	v := p.or()
	p.space()
	if p.err == nil && p.pos < len(p.src) {
		p.err = fmt.Errorf("unexpected %q", p.src[p.pos:])
	}
	return v, p.err
}

type molang struct {
	src  string
	pos  int
	b    *Bot
	item string
	err  error
}

func (m *molang) space() {
	for m.pos < len(m.src) && (m.src[m.pos] == ' ' || m.src[m.pos] == '\t') {
		m.pos++
	}
}

func (m *molang) eat(tok string) bool {
	m.space()
	if strings.HasPrefix(m.src[m.pos:], tok) {
		m.pos += len(tok)
		return true
	}
	return false
}

func (m *molang) or() bool {
	v := m.and()
	for m.eat("||") {
		w := m.and()
		v = v || w
	}
	return v
}

func (m *molang) and() bool {
	v := m.unary()
	for m.eat("&&") {
		w := m.unary()
		v = v && w
	}
	return v
}

func (m *molang) unary() bool {
	if m.eat("!") {
		return !m.unary()
	}
	if m.eat("(") {
		v := m.or()
		if !m.eat(")") && m.err == nil {
			m.err = fmt.Errorf("missing )")
		}
		return v
	}
	m.space()
	start := m.pos
	for m.pos < len(m.src) && (m.src[m.pos] == '_' || m.src[m.pos] == '.' || m.src[m.pos] >= 'a' && m.src[m.pos] <= 'z' || m.src[m.pos] >= '0' && m.src[m.pos] <= '9') {
		m.pos++
	}
	name := strings.TrimPrefix(strings.TrimPrefix(m.src[start:m.pos], "query."), "q.")
	if name == "" {
		if m.err == nil {
			m.err = fmt.Errorf("expected a query at %q", m.src[m.pos:])
		}
		m.pos = len(m.src)
		return false
	}
	if name == "true" || name == "1" {
		return true
	}
	if name == "false" || name == "0" {
		return false
	}
	var args []string
	if m.eat("(") {
		for !m.eat(")") {
			m.space()
			if m.pos >= len(m.src) {
				if m.err == nil {
					m.err = fmt.Errorf("missing ) after %s", name)
				}
				return false
			}
			q := m.src[m.pos]
			if q == '\'' || q == '"' {
				end := strings.IndexByte(m.src[m.pos+1:], q)
				if end < 0 {
					m.err = fmt.Errorf("unterminated string")
					m.pos = len(m.src)
					return false
				}
				args = append(args, m.src[m.pos+1:m.pos+1+end])
				m.pos += end + 2
			} else {
				m.err = fmt.Errorf("expected a string argument to %s", name)
				m.pos = len(m.src)
				return false
			}
			m.eat(",")
		}
	}
	switch name {
	case "any_tag":
		for _, t := range args {
			if m.b.hasTag(t, m.item) {
				return true
			}
		}
		return false
	case "all_tags":
		for _, t := range args {
			if !m.b.hasTag(t, m.item) {
				return false
			}
		}
		return len(args) > 0
	case "is_name_any":
		for _, n := range args {
			if ShortName(FullName(n)) == m.item {
				return true
			}
		}
		return false
	}
	if m.err == nil {
		m.err = fmt.Errorf("unsupported query %s", name)
	}
	return false
}

func (b *Bot) matches(ing Ingredient, it protocol.ItemInstance) bool {
	if it.Stack.Count == 0 {
		return false
	}
	name := ShortName(b.items.name(it.Stack.NetworkID))
	switch {
	case strings.HasPrefix(ing.Item, "tag:"):
		return b.hasTag(strings.TrimPrefix(ing.Item, "tag:"), name)
	case strings.HasPrefix(ing.Item, "molang:"):
		ok, _ := b.molangMatch(strings.TrimPrefix(ing.Item, "molang:"), name)
		return ok
	}
	if name != ing.Item {
		return false
	}
	return ing.Meta < 0 || int(it.Stack.MetadataValue) == ing.Meta
}

// RecipeFilter narrows Recipes.
type RecipeFilter struct {
	Output   string // output item ("" = any)
	Input    string // only recipes that use this item
	Block    string // crafting_table, stonecutter, smithing_table, ...
	ID       uint32 // one recipe
	CanMake  bool   // only recipes the inventory has the items for
	MaxCount int    // 0 = no limit
}

// Recipes lists the recipes for an output item ("" = every recipe, which is long).
func (b *Bot) Recipes(output string) []Recipe {
	return b.FindRecipes(RecipeFilter{Output: output})
}

// FindRecipes lists recipes matching f, with whether the inventory has the items for one craft.
func (b *Bot) FindRecipes(f RecipeFilter) []Recipe {
	output := ""
	if f.Output != "" {
		output = ShortName(FullName(f.Output))
	}
	input := ""
	if f.Input != "" {
		input = ShortName(FullName(f.Input))
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []Recipe
	for _, r := range b.recipes {
		if f.ID != 0 && r.NetworkID != f.ID {
			continue
		}
		if output != "" && r.Output != output && !(r.Kind == "smithing_trim" && output == "armor_trim") {
			continue
		}
		if f.Block != "" && r.Block != f.Block && !(f.Block == "crafting_table" && r.Block == "deprecated") {
			continue
		}
		if input != "" {
			uses := false
			probe := protocol.ItemInstance{Stack: protocol.ItemStack{ItemType: protocol.ItemType{NetworkID: b.items.ids[FullName(input)]}, Count: 1}}
			for _, ing := range r.Inputs {
				if ing.Item == input || b.matches(Ingredient{Item: ing.Item, Meta: -1}, probe) {
					uses = true
					break
				}
			}
			if !uses {
				continue
			}
		}
		_, why := b.plan(r, 1)
		ok := why == ""
		if f.CanMake && !ok {
			continue
		}
		r.CanMake, r.Missing = &ok, why
		out = append(out, r)
		if f.MaxCount > 0 && len(out) >= f.MaxCount {
			break
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if (*out[i].CanMake) != (*out[j].CanMake) {
			return *out[i].CanMake
		}
		return len(out[i].Inputs) < len(out[j].Inputs)
	})
	return out
}

// RecipeTags lists every tag and MoLang expression the server's recipes use, with the inventory items
// that match each (to check the built-in tag list).
func (b *Bot) RecipeTags() map[string][]string {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := map[string][]string{}
	for _, r := range b.recipes {
		for _, ing := range r.Inputs {
			if !strings.HasPrefix(ing.Item, "tag:") && !strings.HasPrefix(ing.Item, "molang:") {
				continue
			}
			if _, ok := out[ing.Item]; ok {
				continue
			}
			var have []string
			for _, it := range b.inv.main {
				if b.matches(ing, it) {
					have = append(have, ShortName(b.items.name(it.Stack.NetworkID)))
				}
			}
			if strings.HasPrefix(ing.Item, "molang:") {
				if _, err := b.molangMatch(strings.TrimPrefix(ing.Item, "molang:"), "air"); err != nil {
					have = append(have, "(cannot evaluate: "+err.Error()+")")
				}
			}
			out[ing.Item] = uniq(have)
		}
	}
	return out
}

// plan finds, for times crafts of r, which inventory slots give each ingredient. Call with b.mu held.
func (b *Bot) plan(r Recipe, times int) (map[int]int, string) {
	left := map[int]int{}
	for i, it := range b.inv.main {
		left[i] = int(it.Stack.Count)
	}
	use := map[int]int{}
	for _, ing := range r.Inputs {
		need := ing.Count * times
		for i, it := range b.inv.main {
			if need == 0 {
				break
			}
			if left[i] == 0 || !b.matches(ing, it) {
				continue
			}
			n := min(need, left[i])
			left[i] -= n
			use[i] += n
			need -= n
		}
		if need > 0 {
			return nil, fmt.Sprintf("%d more %s", need, ing.Item)
		}
	}
	return use, ""
}

// CraftResult says what a craft did.
type CraftResult struct {
	Output  string `json:"output"`
	Crafted int    `json:"crafted"` // items made
	Crafts  int    `json:"crafts"`  // recipe uses
	Recipe  uint32 `json:"recipe"`
	Block   string `json:"block,omitempty"`
	Result  string `json:"result,omitempty"` // where a workstation craft put its item
}

// CraftOptions refines Craft.
type CraftOptions struct {
	Recipe uint32 // use this recipe network ID (from the recipes read) instead of picking one
}

// Craft makes at least count of output (0 or 1 = one craft) from the inventory. Crafting-grid recipes that
// need a 3x3 grid need an open crafting table; stonecutter and smithing recipes need that block open
// (use_block on it first). It crafts several times per request when it can, like shift-clicking.
func (b *Bot) Craft(ctx context.Context, output string, count int, opts ...CraftOptions) (CraftResult, error) {
	var o CraftOptions
	if len(opts) > 0 {
		o = opts[0]
	}
	var recipes []Recipe
	if o.Recipe != 0 {
		recipes = b.FindRecipes(RecipeFilter{ID: o.Recipe})
		if len(recipes) == 0 {
			return CraftResult{}, fmt.Errorf("no recipe has id %d", o.Recipe)
		}
		output = recipes[0].Output
	} else {
		recipes = b.Recipes(output)
	}
	res := CraftResult{Output: ShortName(FullName(output))}
	if len(recipes) == 0 {
		return res, fmt.Errorf("no recipe makes %s (check the name with the recipes read)", res.Output)
	}
	open := b.openType()
	tableOpen := open == int(protocol.ContainerTypeWorkbench)
	if count <= 0 {
		count = 1
	}
	single := map[uint32]bool{} // recipes the server refused to batch
	for res.Crafted < count {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		var chosen *Recipe
		var missing []string
		b.mu.Lock()
		for i := range recipes {
			r := recipes[i]
			if !r.craftable() {
				switch r.Block {
				case "furnace", "blast_furnace", "smoker", "campfire", "soul_campfire":
					missing = append(missing, "a "+r.Block+" (use the smelt action with item="+r.Inputs[0].Item+")")
				default:
					missing = append(missing, "a supported workstation (recipes of "+r.Block+" are not supported, try item_request)")
				}
				continue
			}
			switch {
			case r.Block == "stonecutter" && open != int(protocol.ContainerTypeStonecutter):
				missing = append(missing, "an open stonecutter (use_block on one)")
				continue
			case r.Block == "smithing_table" && open != int(protocol.ContainerTypeSmithingTable):
				missing = append(missing, "an open smithing table (use_block on one)")
				continue
			case r.NeedsTable && !tableOpen:
				missing = append(missing, "a crafting table (open one with use_block) for the 3x3 recipe")
				continue
			}
			if _, why := b.plan(r, 1); why != "" {
				missing = append(missing, why)
				continue
			}
			chosen = &r
			break
		}
		b.mu.Unlock()
		if chosen == nil {
			if res.Crafted > 0 {
				return res, fmt.Errorf("crafted %d, then ran out: need %s", res.Crafted, strings.Join(uniq(missing), " or "))
			}
			return res, fmt.Errorf("cannot craft %s: need %s", res.Output, strings.Join(uniq(missing), " or "))
		}
		r := *chosen
		// how many crafts in one request: what is still wanted, what the inventory allows, one output stack
		times := (count - res.Crafted + r.OutputCount - 1) / max(1, r.OutputCount)
		times = min(times, max(1, maxStackOf(r.Output, 0)/max(1, r.OutputCount)), 64)
		if single[r.NetworkID] || r.Block == "smithing_table" {
			times = 1
		}
		b.mu.Lock()
		for times > 1 {
			if _, why := b.plan(r, times); why == "" {
				break
			}
			times--
		}
		use, _ := b.plan(r, times)
		b.mu.Unlock()
		var err error
		if r.Block == "stonecutter" || r.Block == "smithing_table" {
			res.Result, err = b.craftAtStation(ctx, r, times)
		} else {
			err = b.craftOnce(ctx, r, use, times, CraftVariant)
		}
		if err != nil && times > 1 {
			single[r.NetworkID] = true
			continue // retry one craft at a time
		}
		if err != nil {
			if res.Crafted > 0 {
				return res, fmt.Errorf("crafted %d, then: %w", res.Crafted, err)
			}
			return res, err
		}
		res.Crafted += r.OutputCount * times
		res.Crafts += times
		res.Recipe, res.Block = r.NetworkID, r.Block
	}
	return res, nil
}

// outputSlot picks where a crafted item goes: a stack of the same item with room, else an empty slot,
// else a slot the craft empties. Call with b.mu held.
func (b *Bot) outputSlot(outID int32, n int, use map[int]int) int {
	for i, it := range b.inv.main {
		if it.Stack.Count > 0 && it.Stack.NetworkID == outID && len(it.Stack.NBTData) == 0 && int(it.Stack.Count)+n <= b.maxStack(it) && use[i] == 0 {
			return i
		}
	}
	for i, it := range b.inv.main {
		if it.Stack.Count == 0 {
			return i
		}
	}
	for i, it := range b.inv.main {
		if use[i] == int(it.Stack.Count) {
			return i
		}
	}
	return -1
}

func uniq(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func (b *Bot) craftOnce(ctx context.Context, r Recipe, use map[int]int, times int, variant int) error {
	if times < 1 {
		times = 1
	}
	outID := b.items.ids[FullName(r.Output)]
	if variant&1 != 0 && b.openType() != int(protocol.ContainerTypeWorkbench) {
		_ = b.send(&packet.Interact{ActionType: packet.InteractActionOpenInventory, TargetEntityRuntimeID: b.runtimeID})
		time.Sleep(250 * time.Millisecond)
		defer b.send(&packet.ContainerClose{WindowID: 0, ContainerType: 0xff})
	}
	result := protocol.StackRequestItem{Identifier: FullName(r.Output), Count: uint16(r.OutputCount)}
	made := r.OutputCount * times
	if variant&2 != 0 {
		result.BlockRuntimeID = r.output.BlockRuntimeID
		result.MetadataValue = uint32(r.output.MetadataValue)
	}
	invSlot := func(slot int) (protocol.StackRequestSlotInfo, error) {
		si, err := b.slotInfo(SlotRef{"inv", slot})
		if variant&8 != 0 {
			si.Container.ContainerID = protocol.ContainerCombinedHotBarAndInventory
		}
		return si, err
	}
	// grid: where each ingredient goes (grid slot -> inventory slot)
	type cell struct{ grid, inv int }
	var cells []cell
	if variant&4 != 0 {
		g, base := 2, 28
		if r.NeedsTable || b.openType() == int(protocol.ContainerTypeWorkbench) {
			g, base = 3, 32
		}
		b.mu.Lock()
		left := map[int]int{}
		for i, it := range b.inv.main {
			left[i] = int(it.Stack.Count)
		}
		k := 0
		for i, d := range r.descriptors {
			if _, ok := d.Descriptor.(*protocol.InvalidItemDescriptor); ok || d.Count == 0 {
				continue
			}
			ing := describe(d)
			gs := base + k
			if r.Shaped && r.Width > 0 {
				gs = base + (i/r.Width)*g + i%r.Width
			}
			k++
			found := -1
			for j, it := range b.inv.main {
				if left[j] > 0 && b.matches(ing, it) {
					found = j
					break
				}
			}
			if found < 0 {
				b.mu.Unlock()
				return fmt.Errorf("missing %s", ing.Item)
			}
			left[found]--
			cells = append(cells, cell{gs, found})
		}
		b.mu.Unlock()
		// move one item into each grid slot
		err := b.stackRequest(ctx, func(int32) ([]protocol.StackRequestAction, error) {
			var acts []protocol.StackRequestAction
			for _, c := range cells {
				si, err := invSlot(c.inv)
				if err != nil {
					return nil, err
				}
				pl := &protocol.PlaceStackRequestAction{}
				pl.Count, pl.Source = 1, si
				pl.Destination = protocol.StackRequestSlotInfo{Container: protocol.FullContainerName{ContainerID: protocol.ContainerCraftingInput}, Slot: byte(c.grid)}
				acts = append(acts, pl)
			}
			return acts, nil
		}, func(s *invState) {
			for _, c := range cells {
				it := s.main[c.inv]
				it.Stack.Count--
				s.put(SlotRef{"inv", c.inv}, it)
			}
		})
		if err != nil {
			return fmt.Errorf("putting the ingredients in the grid: %w", err)
		}
	}
	dest := -1
	return b.stackRequest(ctx, func(id int32) ([]protocol.StackRequestAction, error) {
		dest = b.outputSlot(outID, made, use)
		if dest < 0 {
			return nil, fmt.Errorf("the inventory is full")
		}
		var actions []protocol.StackRequestAction
		if variant&4 != 0 {
			actions = append(actions, &protocol.CraftRecipeStackRequestAction{RecipeNetworkID: r.NetworkID, NumberOfCrafts: byte(times)})
		} else {
			ingredients := b.concreteIngredients(r, use)
			actions = append(actions, &protocol.AutoCraftRecipeStackRequestAction{RecipeNetworkID: r.NetworkID, NumberOfCrafts: byte(times), Ingredients: ingredients})
		}
		actions = append(actions, &protocol.CraftResultsDeprecatedStackRequestAction{ResultItems: []protocol.StackRequestItem{result}, TimesCrafted: byte(times)})
		if variant&4 != 0 {
			for _, c := range cells {
				cs := &protocol.ConsumeStackRequestAction{}
				cs.Count = 1
				cs.Source = protocol.StackRequestSlotInfo{Container: protocol.FullContainerName{ContainerID: protocol.ContainerCraftingInput}, Slot: byte(c.grid)}
				actions = append(actions, cs)
			}
		} else {
			slots := make([]int, 0, len(use))
			for s := range use {
				slots = append(slots, s)
			}
			sort.Ints(slots)
			for _, s := range slots {
				si, err := invSlot(s)
				if err != nil {
					return nil, err
				}
				c := &protocol.ConsumeStackRequestAction{}
				c.Count, c.Source = byte(use[s]), si
				actions = append(actions, c)
			}
		}
		di, err := invSlot(dest)
		if err != nil {
			return nil, err
		}
		p := &protocol.PlaceStackRequestAction{}
		p.Count = byte(made)
		p.Source = protocol.StackRequestSlotInfo{Container: protocol.FullContainerName{ContainerID: protocol.ContainerCreatedOutput}, Slot: 50, StackNetworkID: id}
		p.Destination = di
		actions = append(actions, p)
		return actions, nil
	}, func(s *invState) {
		if variant&4 == 0 {
			for slot, n := range use {
				it := s.main[slot]
				it.Stack.Count -= uint16(n)
				s.put(SlotRef{"inv", slot}, it)
			}
		}
		it := s.main[dest]
		if it.Stack.Count == 0 {
			it = protocol.ItemInstance{Stack: protocol.ItemStack{ItemType: protocol.ItemType{NetworkID: outID}}}
		}
		it.Stack.Count += uint16(made)
		s.put(SlotRef{"inv", dest}, it)
	})
}

// concreteIngredients lists a recipe's ingredients the way the vanilla client does in an auto-craft: as the
// actual items used, not the recipe's tags (BDS rejects "tag:planks" there). Call with b.mu held.
func (b *Bot) concreteIngredients(r Recipe, use map[int]int) []protocol.ItemDescriptorCount {
	var out []protocol.ItemDescriptorCount
	for _, d := range r.descriptors {
		if _, ok := d.Descriptor.(*protocol.InvalidItemDescriptor); ok || d.Count == 0 {
			continue
		}
		if _, ok := d.Descriptor.(*protocol.DefaultItemDescriptor); ok {
			out = append(out, d)
			continue
		}
		ing := describe(d)
		slots := make([]int, 0, len(use))
		for s := range use {
			slots = append(slots, s)
		}
		sort.Ints(slots)
		resolved := false
		for _, s := range slots {
			it := b.inv.main[s]
			if it.Stack.Count > 0 && b.matches(ing, it) {
				out = append(out, protocol.ItemDescriptorCount{
					Descriptor: &protocol.DefaultItemDescriptor{Name: FullName(b.items.name(it.Stack.NetworkID)), MetadataValue: int32(it.Stack.MetadataValue)},
					Count:      d.Count,
				})
				resolved = true
				break
			}
		}
		if !resolved {
			out = append(out, d)
		}
	}
	return out
}

// SmeltsInto is what smelting item gives in a block ("furnace", "blast_furnace", "smoker", "campfire"),
// from the server's furnace recipes, falling back to dragonfly's smelting table.
func (b *Bot) SmeltsInto(item, block string) (string, int) {
	item = ShortName(FullName(item))
	if block == "" {
		block = "furnace"
	}
	b.mu.Lock()
	for _, r := range b.recipes {
		if r.Block == block && len(r.Inputs) == 1 && r.Inputs[0].Item == item {
			b.mu.Unlock()
			return r.Output, r.OutputCount
		}
	}
	b.mu.Unlock()
	return SmeltResult(item)
}

// multiRecipeNames are the known special (multi) recipe UUIDs.
var multiRecipeNames = map[string]string{
	"00000000-0000-0000-0000-000000000001": "repair_item",
	"00000000-0000-0000-0000-000000000002": "map_extending",
	"d1ca6b84-338e-4f2f-9c6b-76cc8b4bd98d": "map_cloning",
	"602234e4-cac1-4353-8bb7-b1ebff70024b": "map_upgrading",
	"98c84b38-1085-46bd-b1ce-dd38c159e6cc": "map_locking",
	"8b36268c-1829-483c-a0f1-993b7156a8f2": "book_cloning",
	"442d85ed-8272-4543-a6f1-418f90ded05d": "banner_duplicate",
	"85939755-ba10-4d9d-a4cc-efb7a8e943c4": "firework_star",
	"00000000-0000-0000-0000-000000000003": "decorated_pot",
}
