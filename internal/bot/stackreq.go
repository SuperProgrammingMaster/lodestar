package bot

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/df-mc/dragonfly/server/item"
	"github.com/df-mc/dragonfly/server/world"
	"github.com/sandertv/gophertunnel/minecraft/nbt"
	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// Item stack requests beyond moving and crafting: a generic request built from JSON, and the workstation
// screens on top of it (enchanting, villager trading, anvil, stonecutter, smithing, grindstone, furnace).
//
// Workstation slots live in the player's "UI" inventory with fixed numbers (ui:1 anvil input, ui:14
// enchanting input, ...); a craft puts its result in the created-output slot (output, ui:50), from where a
// place action moves it.

var uiSlots = []struct {
	from, to int
	cid      byte
	name     string
}{
	{1, 1, protocol.ContainerAnvilInput, "anvil_input"},
	{2, 2, protocol.ContainerAnvilMaterial, "anvil_material"},
	{3, 3, protocol.ContainerStonecutterInput, "stonecutter_input"},
	{4, 4, protocol.ContainerTradeTwoIngredientOne, "trade_ingredient_1"},
	{5, 5, protocol.ContainerTradeTwoIngredientTwo, "trade_ingredient_2"},
	{6, 6, protocol.ContainerTradeIngredientOne, "old_trade_ingredient_1"},
	{7, 7, protocol.ContainerTradeIngredientTwo, "old_trade_ingredient_2"},
	{8, 8, protocol.ContainerMaterialReducerInput, "material_reducer_input"},
	{9, 9, protocol.ContainerLoomInput, "loom_input"},
	{10, 10, protocol.ContainerLoomDye, "loom_dye"},
	{11, 11, protocol.ContainerLoomMaterial, "loom_material"},
	{12, 12, protocol.ContainerCartographyInput, "cartography_input"},
	{13, 13, protocol.ContainerCartographyAdditional, "cartography_additional"},
	{14, 14, protocol.ContainerEnchantingInput, "enchanting_input"},
	{15, 15, protocol.ContainerEnchantingMaterial, "enchanting_lapis"},
	{16, 16, protocol.ContainerGrindstoneInput, "grindstone_input"},
	{17, 17, protocol.ContainerGrindstoneAdditional, "grindstone_additional"},
	{18, 26, protocol.ContainerCompoundCreatorInput, "compound_creator"},
	{27, 27, protocol.ContainerBeaconPayment, "beacon_payment"},
	{28, 40, protocol.ContainerCraftingInput, "crafting_grid"},
	{41, 49, protocol.ContainerMaterialReducerOutput, "material_reducer_output"},
	{50, 50, protocol.ContainerCreatedOutput, "output"},
	{51, 51, protocol.ContainerSmithingTableInput, "smithing_input"},
	{52, 52, protocol.ContainerSmithingTableMaterial, "smithing_material"},
	{53, 53, protocol.ContainerSmithingTableTemplate, "smithing_template"},
}

var uiContainers = func() map[byte]bool {
	m := map[byte]bool{}
	for _, u := range uiSlots {
		m[u.cid] = true
	}
	return m
}()

var uiSlotByName = func() map[string]int {
	m := map[string]int{}
	for _, u := range uiSlots {
		m[u.name] = u.from
	}
	return m
}()

func uiContainerID(slot int) (byte, error) {
	for _, u := range uiSlots {
		if slot >= u.from && slot <= u.to {
			return u.cid, nil
		}
	}
	return 0, fmt.Errorf("ui slot %d is not a workstation slot (1-53)", slot)
}

func uiSlotName(slot int) string {
	for _, u := range uiSlots {
		if slot >= u.from && slot <= u.to {
			return u.name
		}
	}
	return "?"
}

// UISlots lists the workstation slot numbers by name, for the API help.
func UISlots() map[string]string {
	out := map[string]string{}
	for _, u := range uiSlots {
		if u.from == u.to {
			out[u.name] = "ui:" + strconv.Itoa(u.from)
		} else {
			out[u.name] = fmt.Sprintf("ui:%d-%d", u.from, u.to)
		}
	}
	return out
}

// ---- the generic request ---------------------------------------------------------------------------

// RequestAction is one action of a generic item stack request, as JSON:
//
//	{"type":"place","count":1,"from":"inv:3","to":"ui:14"}      also "take"
//	{"type":"swap","from":"inv:0","to":"inv:9"}
//	{"type":"drop"|"destroy"|"consume","count":1,"from":"ui:15"}
//	{"type":"craft","recipe":123,"times":1}                     CraftRecipe (also enchant options, trades)
//	{"type":"auto_craft","recipe":123,"times":1,"ingredients":[{"item":"oak_planks","count":4}]}
//	{"type":"craft_optional","recipe":0,"filter":0}             anvil/cartography with filter_strings
//	{"type":"grindstone","recipe":0,"times":1,"cost":0}
//	{"type":"loom","pattern":"bo","times":1}
//	{"type":"results","items":[{"item":"diamond_sword","count":1}],"times":1}
//	{"type":"beacon","primary":1,"secondary":0}
//
// "output" names the created-output slot (where a craft puts its result).
type RequestAction map[string]any

func (a RequestAction) str(k string) string {
	switch v := a[k].(type) {
	case string:
		return v
	case nil:
		return ""
	default:
		return fmt.Sprint(v)
	}
}

func (a RequestAction) num(k string, def int) int {
	switch v := a[k].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case int64:
		return int(v)
	case string:
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	case fmt.Stringer:
		if n, err := strconv.Atoi(v.String()); err == nil {
			return n
		}
	}
	return def
}

// RequestResult reports a generic request.
type RequestResult struct {
	Actions int               `json:"actions"`
	Changed map[string]string `json:"changed,omitempty"` // slot -> "count item" after the request
}

// ItemRequest sends one item stack request built from actions. result, if given, names the item a craft
// action creates (so the bot knows what lands in output; "results" actions say it too).
func (b *Bot) ItemRequest(ctx context.Context, actions []RequestAction, filters []string, result string) (RequestResult, error) {
	res := RequestResult{Actions: len(actions)}
	type sim struct {
		kind      string
		from, to  SlotRef
		hasFrom   bool
		hasTo     bool
		count     int
		resultIDs []protocol.StackRequestItem
		times     int
	}
	var sims []sim
	touched := map[SlotRef]bool{}
	build := func(id int32) ([]protocol.StackRequestAction, error) {
		sims = sims[:0]
		var out []protocol.StackRequestAction
		slot := func(a RequestAction, k string) (SlotRef, protocol.StackRequestSlotInfo, error) {
			r, err := ParseSlot(a.str(k))
			if err != nil {
				return r, protocol.StackRequestSlotInfo{}, fmt.Errorf("%s: %w", k, err)
			}
			si, err := b.slotInfo(r)
			if err != nil {
				return r, si, err
			}
			if r.Kind == "output" {
				si.Slot, si.StackNetworkID = 50, id
			}
			touched[r] = true
			return r, si, nil
		}
		for i, a := range actions {
			typ := strings.ToLower(a.str("type"))
			s := sim{kind: typ, count: a.num("count", 0), times: max(1, a.num("times", 1))}
			fail := func(err error) ([]protocol.StackRequestAction, error) {
				return nil, fmt.Errorf("action %d (%s): %w", i+1, typ, err)
			}
			switch typ {
			case "place", "take", "swap":
				fr, fsi, err := slot(a, "from")
				if err != nil {
					return fail(err)
				}
				tr, tsi, err := slot(a, "to")
				if err != nil {
					return fail(err)
				}
				s.from, s.to, s.hasFrom, s.hasTo = fr, tr, true, true
				if s.count <= 0 {
					s.count = int(b.inv.get(fr).Stack.Count)
					if fr.Kind == "output" && s.count == 0 {
						s.count = 1
					}
				}
				switch typ {
				case "place":
					pa := &protocol.PlaceStackRequestAction{}
					pa.Count, pa.Source, pa.Destination = byte(s.count), fsi, tsi
					out = append(out, pa)
				case "take":
					ta := &protocol.TakeStackRequestAction{}
					ta.Count, ta.Source, ta.Destination = byte(s.count), fsi, tsi
					out = append(out, ta)
				default:
					out = append(out, &protocol.SwapStackRequestAction{Source: fsi, Destination: tsi})
				}
			case "drop", "destroy", "consume":
				fr, fsi, err := slot(a, "from")
				if err != nil {
					return fail(err)
				}
				s.from, s.hasFrom = fr, true
				if s.count <= 0 {
					s.count = int(b.inv.get(fr).Stack.Count)
				}
				switch typ {
				case "drop":
					out = append(out, &protocol.DropStackRequestAction{Count: byte(s.count), Source: fsi})
				case "destroy":
					out = append(out, &protocol.DestroyStackRequestAction{Count: byte(s.count), Source: fsi})
				default:
					c := &protocol.ConsumeStackRequestAction{}
					c.Count, c.Source = byte(s.count), fsi
					out = append(out, c)
				}
			case "craft", "craft_recipe":
				out = append(out, &protocol.CraftRecipeStackRequestAction{RecipeNetworkID: uint32(a.num("recipe", 0)), NumberOfCrafts: byte(s.times)})
			case "auto_craft":
				var ings []protocol.ItemDescriptorCount
				if l, ok := a["ingredients"].([]any); ok {
					for _, x := range l {
						m, _ := x.(map[string]any)
						ra := RequestAction(m)
						ings = append(ings, protocol.ItemDescriptorCount{
							Descriptor: &protocol.DefaultItemDescriptor{Name: FullName(ra.str("item")), MetadataValue: int32(ra.num("meta", 0))},
							Count:      int32(max(1, ra.num("count", 1))),
						})
					}
				}
				out = append(out, &protocol.AutoCraftRecipeStackRequestAction{RecipeNetworkID: uint32(a.num("recipe", 0)), NumberOfCrafts: byte(s.times), Ingredients: ings})
			case "craft_optional", "anvil":
				out = append(out, &protocol.CraftRecipeOptionalStackRequestAction{RecipeNetworkID: uint32(a.num("recipe", 0)), FilterStringIndex: int32(a.num("filter", 0))})
			case "grindstone":
				out = append(out, &protocol.CraftGrindstoneRecipeStackRequestAction{RecipeNetworkID: uint32(a.num("recipe", 0)), NumberOfCrafts: byte(s.times), Cost: int32(a.num("cost", 0))})
			case "loom":
				out = append(out, &protocol.CraftLoomRecipeStackRequestAction{Pattern: a.str("pattern"), TimesCrafted: byte(s.times)})
			case "results":
				var items []protocol.StackRequestItem
				if l, ok := a["items"].([]any); ok {
					for _, x := range l {
						m, _ := x.(map[string]any)
						ra := RequestAction(m)
						it := protocol.StackRequestItem{Identifier: FullName(ra.str("item")), Count: uint16(max(1, ra.num("count", 1))), MetadataValue: uint32(ra.num("meta", 0))}
						if n, ok := ra["nbt"].(map[string]any); ok {
							it.NBTData = intNBT(n)
						}
						items = append(items, it)
					}
				}
				s.resultIDs = items
				out = append(out, &protocol.CraftResultsDeprecatedStackRequestAction{ResultItems: items, TimesCrafted: byte(s.times)})
			case "beacon":
				out = append(out, &protocol.BeaconPaymentStackRequestAction{PrimaryEffect: int32(a.num("primary", 0)), SecondaryEffect: int32(a.num("secondary", 0))})
			default:
				return fail(fmt.Errorf("unknown type (place, take, swap, drop, destroy, consume, craft, auto_craft, craft_optional, grindstone, loom, results, beacon)"))
			}
			sims = append(sims, s)
		}
		if len(out) == 0 {
			return nil, fmt.Errorf("no actions")
		}
		return out, nil
	}
	simulate := func(st *invState) {
		delete(st.ui, 50) // the output slot only lives within one request
		if result != "" {
			if id, ok := b.items.ids[FullName(result)]; ok {
				st.put(SlotRef{"ui", 50}, protocol.ItemInstance{Stack: protocol.ItemStack{ItemType: protocol.ItemType{NetworkID: id}, Count: 64}})
			}
		}
		for _, s := range sims {
			switch s.kind {
			case "results":
				if len(s.resultIDs) > 0 {
					r := s.resultIDs[0]
					if id, ok := b.items.ids[r.Identifier]; ok {
						st.put(SlotRef{"ui", 50}, protocol.ItemInstance{Stack: protocol.ItemStack{ItemType: protocol.ItemType{NetworkID: id, MetadataValue: r.MetadataValue}, Count: r.Count * uint16(s.times)}})
					}
				}
			case "place", "take":
				src, dst := st.get(s.from), st.get(s.to)
				moved := src
				if dst.Stack.Count > 0 {
					moved = dst
				}
				moved.Stack.Count = dst.Stack.Count + uint16(s.count)
				if src.Stack.Count >= uint16(s.count) {
					src.Stack.Count -= uint16(s.count)
				} else {
					src.Stack.Count = 0
				}
				st.put(s.from, src)
				st.put(s.to, moved)
			case "swap":
				src, dst := st.get(s.from), st.get(s.to)
				st.put(s.from, dst)
				st.put(s.to, src)
			case "drop", "destroy", "consume":
				src := st.get(s.from)
				if src.Stack.Count >= uint16(s.count) {
					src.Stack.Count -= uint16(s.count)
				} else {
					src.Stack.Count = 0
				}
				st.put(s.from, src)
			}
		}
	}
	if err := checkRequest(actions); err != nil {
		return res, err
	}
	if b.openType() == -1 {
		defer b.openOwnInventory()() // BDS takes slots outside the hotbar only with a screen open
	}
	err := b.stackRequestF(ctx, filters, build, simulate)
	if err != nil {
		return res, err
	}
	b.mu.Lock()
	res.Changed = map[string]string{}
	for r := range touched {
		if r.Kind == "output" {
			continue
		}
		it := b.inv.get(r)
		if it.Stack.Count == 0 {
			res.Changed[r.String()] = "empty"
		} else {
			res.Changed[r.String()] = fmt.Sprintf("%d %s", it.Stack.Count, ShortName(b.items.name(it.Stack.NetworkID)))
		}
	}
	b.mu.Unlock()
	return res, nil
}

// ---- helpers for the screens -----------------------------------------------------------------------

// findInv finds an inventory slot holding item ("" = none).
// item may also be a slot, "inv:12", to pick one of several same items.
func (b *Bot) findInv(item string) (int, protocol.ItemInstance) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if strings.HasPrefix(item, "inv:") {
		if r, err := ParseSlot(item); err == nil && b.inv.main[r.Slot].Stack.Count > 0 {
			return r.Slot, b.inv.main[r.Slot]
		}
		return -1, protocol.ItemInstance{}
	}
	full := FullName(item)
	for i, it := range b.inv.main {
		if it.Stack.Count > 0 && b.items.name(it.Stack.NetworkID) == full {
			return i, it
		}
	}
	return -1, protocol.ItemInstance{}
}

// findInvExcept is findInv skipping one inventory slot (the second of two same items).
func (b *Bot) findInvExcept(item string, except int) (int, protocol.ItemInstance) {
	if strings.HasPrefix(item, "inv:") {
		s, it := b.findInv(item)
		if s == except {
			return -1, protocol.ItemInstance{}
		}
		return s, it
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	full := FullName(item)
	for i, it := range b.inv.main {
		if i != except && it.Stack.Count > 0 && b.items.name(it.Stack.NetworkID) == full {
			return i, it
		}
	}
	return -1, protocol.ItemInstance{}
}

func (b *Bot) emptyInv() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	for i, it := range b.inv.main {
		if it.Stack.Count == 0 {
			return i
		}
	}
	return -1
}

// destInv returns an inventory slot that can receive at least 1 of item: an existing partial stack of
// the same item (same ID, metadata, no custom NBT) with room, or an empty slot (-1 when full).
func (b *Bot) destInv(item protocol.ItemInstance) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	if item.Stack.NetworkID != 0 && len(item.Stack.NBTData) == 0 {
		maxS := maxStackOf(b.items.name(item.Stack.NetworkID), int16(item.Stack.MetadataValue))
		if maxS > 1 {
			for i, it := range b.inv.main {
				if it.Stack.Count > 0 && it.Stack.NetworkID == item.Stack.NetworkID &&
					it.Stack.MetadataValue == item.Stack.MetadataValue && len(it.Stack.NBTData) == 0 &&
					int(it.Stack.Count) < maxS {
					return i
				}
			}
		}
	}
	for i, it := range b.inv.main {
		if it.Stack.Count == 0 {
			return i
		}
	}
	return -1
}

// findInvEnchanted finds an inventory slot holding item, preferring one that has enchantments when
// item is given by name rather than as "inv:N".
func (b *Bot) findInvEnchanted(item string) (int, protocol.ItemInstance) {
	if strings.HasPrefix(item, "inv:") {
		return b.findInv(item)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	full := FullName(item)
	first := -1
	var firstIt protocol.ItemInstance
	for i, it := range b.inv.main {
		if it.Stack.Count == 0 || b.items.name(it.Stack.NetworkID) != full {
			continue
		}
		if first < 0 {
			first, firstIt = i, it
		}
		if list, ok := it.Stack.NBTData["ench"].([]any); ok && len(list) > 0 {
			return i, it
		}
	}
	return first, firstIt
}

func (b *Bot) needOpen(t byte, what string) error {
	if b.openType() != int(t) {
		return fmt.Errorf("open a %s first (use_block on it)", what)
	}
	return nil
}

// putIn moves count of item from the inventory into a ui slot.
func (b *Bot) putIn(ctx context.Context, item string, count int, ui int) error {
	slot, it := b.findInv(item)
	if slot < 0 {
		return fmt.Errorf("no %s in the inventory", ShortName(FullName(item)))
	}
	if count <= 0 || count > int(it.Stack.Count) {
		count = int(it.Stack.Count)
	}
	_, err := b.ItemRequest(ctx, []RequestAction{{"type": "place", "count": count, "from": fmt.Sprintf("inv:%d", slot), "to": fmt.Sprintf("ui:%d", ui)}}, nil, "")
	return err
}

// takeOut moves whatever is in a ui slot back into the inventory.
func (b *Bot) takeOut(ctx context.Context, ui int) error {
	b.mu.Lock()
	it := b.inv.get(SlotRef{"ui", ui})
	b.mu.Unlock()
	if it.Stack.Count == 0 {
		return nil
	}
	dst := b.emptyInv()
	if dst < 0 {
		return fmt.Errorf("the inventory is full")
	}
	_, err := b.ItemRequest(ctx, []RequestAction{{"type": "place", "count": int(it.Stack.Count), "from": fmt.Sprintf("ui:%d", ui), "to": fmt.Sprintf("inv:%d", dst)}}, nil, "")
	return err
}

// craftFromUI crafts with a recipe whose inputs sit in ui slots, consumes them and moves the result to an
// empty inventory slot.
func (b *Bot) craftFromUI(ctx context.Context, craft RequestAction, consume map[int]int, resultItem string, perCraft int, filters []string) (string, error) {
	times := max(1, craft.num("times", 1))
	resultCount := max(1, perCraft) * times
	dst := b.emptyInv()
	if dst < 0 {
		return "", fmt.Errorf("the inventory is full")
	}
	// no "results" action here: BDS 1.26.70 crashes when a workstation craft carries one (seen live at the
	// stonecutter); resultItem only tells the bot what lands in the output slot.
	acts := []RequestAction{craft}
	for slot, n := range consume {
		acts = append(acts, RequestAction{"type": "consume", "count": n, "from": fmt.Sprintf("ui:%d", slot)})
	}
	acts = append(acts, RequestAction{"type": "place", "count": max(1, resultCount), "from": "output", "to": fmt.Sprintf("inv:%d", dst)})
	_, err := b.ItemRequest(ctx, acts, filters, resultItem)
	if err != nil {
		return "", err
	}
	b.mu.Lock()
	v := b.view(b.inv.main[dst])
	b.mu.Unlock()
	if v == nil {
		return fmt.Sprintf("inv:%d", dst), nil
	}
	return fmt.Sprintf("inv:%d %d %s", dst, v.Count, v.Name), nil
}

// ---- enchanting ------------------------------------------------------------------------------------

// EnchantOption is one of the three choices of an enchanting table.
type EnchantOption struct {
	Index    int      `json:"index"`
	Cost     int      `json:"levels"` // XP levels needed; the option also takes index+1 lapis and index+1 levels
	Enchants []string `json:"enchantments"`
	id       uint32
	ench     []protocol.EnchantmentInstance
}

func (b *Bot) setEnchantOptions(p *packet.PlayerEnchantOptions) {
	var out []EnchantOption
	for i, o := range p.Options {
		e := EnchantOption{Index: i, Cost: int(o.Cost), id: o.RecipeNetworkID}
		for _, group := range o.Enchantments.Enchantments {
			for _, en := range group {
				e.Enchants = append(e.Enchants, fmt.Sprintf("%s %d", enchantName(int(en.Type)), en.Level))
				e.ench = append(e.ench, en)
			}
		}
		out = append(out, e)
	}
	b.mu.Lock()
	b.enchantOpts, b.enchantAt = out, time.Now()
	b.mu.Unlock()
}

// EnchantOptions are the options the enchanting table shows for the item in it.
func (b *Bot) EnchantOptions() []EnchantOption {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]EnchantOption(nil), b.enchantOpts...)
}

// Enchant puts item and lapis into an open enchanting table, picks option (0-2) and takes the result.
// With option < 0 it only places the item and returns the options.
func (b *Bot) Enchant(ctx context.Context, item string, option int) (map[string]any, error) {
	if err := b.needOpen(protocol.ContainerTypeEnchantment, "enchanting table"); err != nil {
		return nil, err
	}
	b.mu.Lock()
	in := b.inv.get(SlotRef{"ui", 14})
	b.mu.Unlock()
	if in.Stack.Count == 0 {
		if item == "" {
			return nil, fmt.Errorf("give item=<the item to enchant>")
		}
		b.mu.Lock()
		b.enchantOpts = nil
		b.mu.Unlock()
		if err := b.putIn(ctx, item, 1, 14); err != nil {
			return nil, err
		}
	}
	b.mu.Lock()
	lapis := b.inv.get(SlotRef{"ui", 15})
	b.mu.Unlock()
	if lapis.Stack.Count == 0 {
		if err := b.putIn(ctx, "lapis_lazuli", 0, 15); err != nil {
			return nil, fmt.Errorf("lapis: %w", err)
		}
	}
	var opts []EnchantOption
	for i := 0; i < 30 && len(opts) == 0; i++ {
		opts = b.EnchantOptions()
		if len(opts) == 0 && !sleepCtx(ctx, 100*time.Millisecond) {
			return nil, ctx.Err()
		}
	}
	out := map[string]any{"options": opts}
	if option < 0 {
		return out, nil
	}
	if option >= len(opts) {
		return out, fmt.Errorf("the table offers %d options (bookshelves and the bot's XP level decide)", len(opts))
	}
	o := opts[option]
	b.mu.Lock()
	inItem := b.inv.get(SlotRef{"ui", 14})
	level := b.xpLevel
	b.mu.Unlock()
	if int(level) < o.Cost {
		return out, fmt.Errorf("option %d needs XP level %d, the bot has %.0f", option, o.Cost, level)
	}
	name := ShortName(b.items.name(inItem.Stack.NetworkID))
	if name == "book" {
		name = "enchanted_book"
	}
	got, err := b.craftFromUI(ctx, RequestAction{"type": "craft", "recipe": float64(o.id), "times": 1},
		map[int]int{15: option + 1, 14: 1}, "", 1, nil)
	if err != nil {
		return out, err
	}
	b.fixOutputType(got, name)
	b.editItem(got, func(nbt map[string]any) {
		var list []any
		for _, en := range o.ench {
			list = append(list, map[string]any{"id": int16(en.Type), "lvl": int16(en.Level)})
		}
		nbt["ench"] = list
		nbt[noteKey] = "enchantments as the table offered them (the server does not resend the item)"
	})
	out["enchanted"] = got
	out["chosen"] = o
	return out, nil
}

// fixOutputType sets the item type of a slot that received a crafted item the bot could not predict.
func (b *Bot) fixOutputType(slotDesc, item string) {
	ref, err := ParseSlot(strings.Fields(slotDesc)[0])
	if err != nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	it := b.inv.get(ref)
	if it.Stack.Count > 0 && it.Stack.NetworkID == 0 {
		it.Stack.NetworkID = b.items.ids[FullName(item)]
		b.inv.put(ref, it)
	}
}

// ---- trading ---------------------------------------------------------------------------------------

// TradeOffer is one offer of an open trading screen.
type TradeOffer struct {
	Index   int    `json:"index"`
	Buy     string `json:"buy"`                // "count item"
	Buy2    string `json:"buy2,omitempty"`     // a second price item
	Sell    string `json:"sell"`               // "count item"
	Uses    int    `json:"uses"`               // times traded since the last restock
	MaxUses int    `json:"max_uses"`           //
	Locked  bool   `json:"disabled,omitempty"` // out of stock
	Tier    int    `json:"tier"`
	netID   uint32
	buyA    string
	buyAN   int
	buyB    string
	buyBN   int
	sellID  string
	sellN   int
}

type tradeState struct {
	window   byte
	name     string
	villager int64
	tier     int
	offers   []TradeOffer
	at       time.Time
}

func (b *Bot) setTrade(p *packet.UpdateTrade) {
	var root map[string]any
	if err := nbt.NewDecoderWithEncoding(bytes.NewReader(p.SerialisedOffers), nbt.NetworkLittleEndian).Decode(&root); err != nil {
		b.record(Event{Kind: KindPacket, Text: "trade offers: " + err.Error()})
	}
	ts := &tradeState{window: p.WindowID, name: p.DisplayName, villager: p.EntityUniqueID, tier: int(p.TradeTier), at: time.Now()}
	list, _ := root["Recipes"].([]any)
	itemOf := func(v any) (string, int) {
		m, _ := v.(map[string]any)
		if m == nil {
			return "", 0
		}
		name, _ := m["Name"].(string)
		return ShortName(name), toInt(m["Count"])
	}
	for i, r := range list {
		m, _ := r.(map[string]any)
		if m == nil {
			continue
		}
		o := TradeOffer{Index: i, netID: uint32(toInt(m["netId"])), Uses: toInt(m["uses"]), MaxUses: toInt(m["maxUses"]), Tier: toInt(m["tier"])}
		o.buyA, o.buyAN = itemOf(m["buyA"])
		o.buyB, o.buyBN = itemOf(m["buyB"])
		o.sellID, o.sellN = itemOf(m["sell"])
		if n := toInt(m["buyCountA"]); n > 0 {
			o.buyAN = n
		}
		if n := toInt(m["buyCountB"]); n > 0 && o.buyB != "" {
			o.buyBN = n
		}
		o.Buy = fmt.Sprintf("%d %s", o.buyAN, o.buyA)
		if o.buyB != "" && o.buyB != "air" && o.buyBN > 0 {
			o.Buy2 = fmt.Sprintf("%d %s", o.buyBN, o.buyB)
		} else {
			o.buyB, o.buyBN = "", 0
		}
		o.Sell = fmt.Sprintf("%d %s", o.sellN, o.sellID)
		o.Locked = o.MaxUses > 0 && o.Uses >= o.MaxUses
		ts.offers = append(ts.offers, o)
	}
	b.mu.Lock()
	b.trade = ts
	if b.inv.open == nil || b.inv.open.WindowID != p.WindowID {
		// the trade screen comes without a ContainerOpen
		b.inv.open = &openContainer{WindowID: p.WindowID, Type: p.WindowType, BlockName: "villager", Slots: map[int]protocol.ItemInstance{}, Opened: time.Now()}
	}
	b.mu.Unlock()
	b.record(Event{Kind: KindContainer, Text: fmt.Sprintf("open trade with %s (%d offers)", PlainText(p.DisplayName), len(ts.offers))})
}

// Trades lists the offers of the open trading screen (nil = none open).
func (b *Bot) Trades() (string, []TradeOffer) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.trade == nil || b.inv.open == nil || b.inv.open.WindowID != b.trade.window {
		return "", nil
	}
	return PlainText(b.trade.name), append([]TradeOffer(nil), b.trade.offers...)
}

// Trade buys offer index times times from the villager whose trading screen is open.
func (b *Bot) Trade(ctx context.Context, index, times int) (map[string]any, error) {
	name, offers := b.Trades()
	if offers == nil {
		return nil, fmt.Errorf("no trading screen is open: interact with a villager first (interact id=<villager>)")
	}
	if index < 0 || index >= len(offers) {
		return nil, fmt.Errorf("offer %d does not exist (%d offers)", index, len(offers))
	}
	o := offers[index]
	done := 0
	var last string
	for done < max(1, times) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if b.Count(FullName(o.buyA)) < o.buyAN || (o.buyB != "" && b.Count(FullName(o.buyB)) < o.buyBN) {
			if done == 0 {
				return nil, fmt.Errorf("%s wants %s%s", name, o.Buy, map[bool]string{true: " and " + o.Buy2, false: ""}[o.Buy2 != ""])
			}
			break
		}
		if err := b.putIn(ctx, o.buyA, o.buyAN, 4); err != nil {
			return nil, err
		}
		consume := map[int]int{4: o.buyAN}
		if o.buyB != "" {
			if err := b.putIn(ctx, o.buyB, o.buyBN, 5); err != nil {
				_ = b.takeOut(ctx, 4)
				return nil, err
			}
			consume[5] = o.buyBN
		}
		got, err := b.craftFromUI(ctx, RequestAction{"type": "craft", "recipe": float64(o.netID), "times": 1}, consume, o.sellID, o.sellN, nil)
		if err != nil {
			_ = b.takeOut(ctx, 4)
			_ = b.takeOut(ctx, 5)
			return map[string]any{"traded": done}, fmt.Errorf("the trade was refused: %w", err)
		}
		last = got
		done++
	}
	return map[string]any{"traded": done, "offer": o, "last_result": last}, nil
}

// ---- anvil, stonecutter, smithing, grindstone ------------------------------------------------------

// Anvil combines item with material (optional) and/or renames it on an open anvil.
func (b *Bot) Anvil(ctx context.Context, item, material, rename string) (string, error) {
	if b.openType() != int(protocol.ContainerTypeAnvil) {
		return "", fmt.Errorf("open an anvil first (use_block on it)")
	}
	itemName := item
	if _, it := b.findInv(item); it.Stack.Count > 0 {
		b.mu.Lock()
		itemName = ShortName(b.items.name(it.Stack.NetworkID))
		b.mu.Unlock()
	}
	if err := b.putIn(ctx, item, 1, 1); err != nil {
		return "", err
	}
	consume := map[int]int{1: 1}
	if material != "" {
		slot, it := b.findInv(material)
		if slot < 0 {
			_ = b.takeOut(ctx, 1)
			return "", fmt.Errorf("no %s in the inventory", material)
		}
		n := 1
		if strings.Contains(material, "ingot") || strings.Contains(material, "diamond") || material == "netherite_scrap" || strings.HasSuffix(material, "planks") || material == "leather" || material == "phantom_membrane" || material == "cobblestone" || material == "scute" || material == "armadillo_scute" {
			n = min(int(it.Stack.Count), 4) // repair material: up to 4 units
		}
		if err := b.putIn(ctx, material, n, 2); err != nil {
			_ = b.takeOut(ctx, 1)
			return "", err
		}
		consume[2] = n
	}
	var filters []string
	if rename != "" {
		filters = []string{rename}
	}
	got, err := b.craftFromUI(ctx, RequestAction{"type": "craft_optional", "recipe": 0, "filter": 0}, consume, "", 1, filters)
	if err != nil {
		_ = b.takeOut(ctx, 1)
		_ = b.takeOut(ctx, 2)
		return "", err
	}
	b.fixOutputType(got, itemName)
	b.editItem(got, func(nbt map[string]any) {
		if rename != "" {
			nbt["display"] = map[string]any{"Name": rename}
		}
		if material != "" {
			nbt[noteKey] = "combined on an anvil: enchantments/durability not known until the server resends the item"
		}
	})
	return got, nil
}

// craftAtStation crafts a stonecutter or smithing recipe with its screen open.
func (b *Bot) craftAtStation(ctx context.Context, r Recipe, times int) (string, error) {
	switch r.Block {
	case "stonecutter":
		if b.openType() != int(protocol.ContainerTypeStonecutter) {
			return "", fmt.Errorf("open a stonecutter first (use_block on it)")
		}
		if len(r.Inputs) != 1 {
			return "", fmt.Errorf("unexpected stonecutter recipe")
		}
		in := r.Inputs[0]
		item := in.Item
		if strings.HasPrefix(item, "tag:") {
			return "", fmt.Errorf("tag inputs at the stonecutter are not supported")
		}
		n := in.Count * times
		if err := b.putIn(ctx, item, n, 3); err != nil {
			return "", err
		}
		got, err := b.craftFromUI(ctx, RequestAction{"type": "craft", "recipe": float64(r.NetworkID), "times": times}, map[int]int{3: n}, r.Output, r.OutputCount, nil)
		if err != nil {
			_ = b.takeOut(ctx, 3)
		}
		return got, err
	case "smithing_table":
		if b.openType() != int(protocol.ContainerTypeSmithingTable) {
			return "", fmt.Errorf("open a smithing table first (use_block on it)")
		}
		slots := map[string]int{"template": 53, "base": 51, "addition": 52}
		placed := map[int]int{}
		output := r.Output
		for _, in := range r.Inputs {
			ui := slots[in.Role]
			if ui == 0 {
				continue
			}
			item := in.Item
			if strings.HasPrefix(item, "tag:") || strings.HasPrefix(item, "molang:") {
				// pick any inventory item that matches
				b.mu.Lock()
				for _, it := range b.inv.main {
					if b.matches(in, it) {
						item = ShortName(b.items.name(it.Stack.NetworkID))
						break
					}
				}
				b.mu.Unlock()
			}
			if in.Role == "base" && r.Kind == "smithing_trim" {
				output = item // a trim gives back the base item
			}
			if err := b.putIn(ctx, item, 1, ui); err != nil {
				for s := range placed {
					_ = b.takeOut(ctx, s)
				}
				return "", fmt.Errorf("%s: %w", in.Role, err)
			}
			placed[ui] = 1
		}
		got, err := b.craftFromUI(ctx, RequestAction{"type": "craft", "recipe": float64(r.NetworkID), "times": 1}, placed, output, 1, nil)
		if err != nil {
			for s := range placed {
				_ = b.takeOut(ctx, s)
			}
		}
		return got, err
	}
	return "", fmt.Errorf("recipes of %s are not supported", r.Block)
}

// ---- furnace ---------------------------------------------------------------------------------------

// Smelt puts count of item and enough fuel into the open furnace (or blast furnace / smoker), waits for it
// (at most wait) and takes out the result.
func (b *Bot) Smelt(ctx context.Context, item string, count int, fuel string, wait time.Duration) (map[string]any, error) {
	t := b.openType()
	if t != int(protocol.ContainerTypeFurnace) && t != int(protocol.ContainerTypeBlastFurnace) && t != int(protocol.ContainerTypeSmoker) {
		return nil, fmt.Errorf("open a furnace, blast furnace or smoker first (use_block on it)")
	}
	perItem := 10 * time.Second
	if t != int(protocol.ContainerTypeFurnace) {
		perItem = 5 * time.Second
	}
	b.mu.Lock()
	input := b.inv.get(SlotRef{"container", 0})
	b.mu.Unlock()
	if item != "" && input.Stack.Count == 0 {
		block := map[int]string{int(protocol.ContainerTypeBlastFurnace): "blast_furnace", int(protocol.ContainerTypeSmoker): "smoker"}[t]
		if out, _ := b.SmeltsInto(item, block); out == "" {
			return nil, fmt.Errorf("%s does not smelt in this block (see GET recipes?input=%s)", item, item)
		}
		slot, it := b.findInv(item)
		if slot < 0 {
			return nil, fmt.Errorf("no %s in the inventory", item)
		}
		if count <= 0 || count > int(it.Stack.Count) {
			count = int(it.Stack.Count)
		}
		if err := b.MoveItem(ctx, SlotRef{"inv", slot}, SlotRef{"container", 0}, count); err != nil {
			return nil, fmt.Errorf("putting %s in: %w", item, err)
		}
	}
	b.mu.Lock()
	n := int(b.inv.get(SlotRef{"container", 0}).Stack.Count)
	fuelIn := b.inv.get(SlotRef{"container", 1})
	b.mu.Unlock()
	if fuelIn.Stack.Count == 0 {
		if fuel == "" {
			for _, f := range []string{"coal", "charcoal", "coal_block", "lava_bucket", "dried_kelp_block", "blaze_rod", "oak_log", "spruce_log", "birch_log", "oak_planks", "spruce_planks", "birch_planks", "stick"} {
				if s, _ := b.findInv(f); s >= 0 {
					fuel = f
					break
				}
			}
		}
		if fuel == "" {
			b.mu.Lock()
			for _, it := range b.inv.main {
				if n := ShortName(b.items.name(it.Stack.NetworkID)); it.Stack.Count > 0 && n != ShortName(FullName(item)) && IsFuel(n) {
					fuel = n
					break
				}
			}
			b.mu.Unlock()
		}
		if fuel == "" {
			return nil, fmt.Errorf("give fuel=<item> (nothing that burns found)")
		}
		slot, it := b.findInv(fuel)
		if slot < 0 {
			return nil, fmt.Errorf("no %s in the inventory", fuel)
		}
		need := int(math.Ceil(float64(n) / fuelItems(fuel)))
		need = max(1, min(need, int(it.Stack.Count)))
		if err := b.MoveItem(ctx, SlotRef{"inv", slot}, SlotRef{"container", 1}, need); err != nil {
			return nil, fmt.Errorf("putting fuel in: %w", err)
		}
	}
	if wait <= 0 {
		wait = time.Duration(n)*perItem + 2*time.Second
	}
	end := time.Now().Add(wait)
	taken := 0
	for time.Now().Before(end) {
		if !sleepCtx(ctx, time.Second) {
			return map[string]any{"taken": taken}, ctx.Err()
		}
		b.mu.Lock()
		in := b.inv.get(SlotRef{"container", 0}).Stack.Count
		out := b.inv.get(SlotRef{"container", 2})
		b.mu.Unlock()
		if in == 0 && out.Stack.Count > 0 {
			break
		}
	}
	b.mu.Lock()
	out := b.inv.get(SlotRef{"container", 2})
	left := b.inv.get(SlotRef{"container", 0}).Stack.Count
	b.mu.Unlock()
	res := map[string]any{"left_in_furnace": int(left)}
	if out.Stack.Count > 0 {
		dst := b.destInv(out)
		if dst < 0 {
			res["taken"] = 0
			return res, fmt.Errorf("taking the result: the inventory is full")
		}
		b.mu.Lock()
		existing := b.inv.main[dst]
		outName := b.items.name(out.Stack.NetworkID)
		b.mu.Unlock()
		moveN := int(out.Stack.Count)
		if existing.Stack.Count > 0 {
			space := maxStackOf(outName, int16(out.Stack.MetadataValue)) - int(existing.Stack.Count)
			if space < moveN {
				moveN = space
			}
		}
		if err := b.MoveItem(ctx, SlotRef{"container", 2}, SlotRef{"inv", dst}, moveN); err != nil {
			return res, fmt.Errorf("taking the result: %w", err)
		}
		taken = moveN
		res["result"] = fmt.Sprintf("%d %s", taken, ShortName(outName))
	}
	res["taken"] = taken
	return res, nil
}

// storageCap returns the slot count of the currently open storage container (0 if not a storage container).
func (b *Bot) storageCap() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	o := b.inv.open
	if o == nil {
		return 0
	}
	switch o.Type {
	case protocol.ContainerTypeContainer, protocol.ContainerTypeCartChest:
		if len(o.Slots) > 27 {
			return 54
		}
		return 27
	case protocol.ContainerTypeHopper, protocol.ContainerTypeCartHopper:
		return 5
	case protocol.ContainerTypeDispenser, protocol.ContainerTypeDropper:
		return 9
	}
	return 0
}

// destContainer finds a slot in the open storage container that can receive item (partial stack first, then empty).
func (b *Bot) destContainer(item protocol.ItemInstance, cap int) (int, int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	o := b.inv.open
	if o == nil {
		return -1, 0
	}
	maxS := maxStackOf(b.items.name(item.Stack.NetworkID), int16(item.Stack.MetadataValue))
	if maxS > 1 && len(item.Stack.NBTData) == 0 {
		for i := 0; i < cap; i++ {
			it := o.Slots[i]
			if it.Stack.Count > 0 && it.Stack.NetworkID == item.Stack.NetworkID &&
				it.Stack.MetadataValue == item.Stack.MetadataValue && len(it.Stack.NBTData) == 0 &&
				int(it.Stack.Count) < maxS {
				return i, maxS - int(it.Stack.Count)
			}
		}
	}
	for i := 0; i < cap; i++ {
		if o.Slots[i].Stack.Count == 0 {
			return i, maxS
		}
	}
	return -1, 0
}

// Deposit moves count of item (0 = all matching, item="all" or "" = everything) from the bot's inventory
// into the currently open storage container (chest, barrel, shulker box, hopper, dispenser, dropper).
func (b *Bot) Deposit(ctx context.Context, item string, count int) (map[string]any, error) {
	cap := b.storageCap()
	if cap == 0 {
		return nil, fmt.Errorf("open a chest, barrel, shulker box, hopper, dispenser or dropper first (use_block on it)")
	}
	all := item == "" || strings.EqualFold(item, "all")
	full := FullName(item)
	moved := 0
	rem := count
	for i := 0; i < 36; i++ {
		if count > 0 && rem <= 0 {
			break
		}
		b.mu.Lock()
		it := b.inv.main[i]
		name := b.items.name(it.Stack.NetworkID)
		b.mu.Unlock()
		if it.Stack.Count == 0 {
			continue
		}
		if !all && name != full {
			continue
		}
		for it.Stack.Count > 0 && (count <= 0 || rem > 0) {
			dst, space := b.destContainer(it, cap)
			if dst < 0 {
				res := map[string]any{"moved": moved}
				if moved == 0 {
					return res, fmt.Errorf("the container is full")
				}
				return res, nil
			}
			n := int(it.Stack.Count)
			if space > 0 && n > space {
				n = space
			}
			if count > 0 && n > rem {
				n = rem
			}
			if err := b.MoveItem(ctx, SlotRef{"inv", i}, SlotRef{"container", dst}, n); err != nil {
				return map[string]any{"moved": moved}, err
			}
			moved += n
			if count > 0 {
				rem -= n
			}
			b.mu.Lock()
			it = b.inv.main[i]
			b.mu.Unlock()
		}
	}
	if moved == 0 {
		if all {
			return map[string]any{"moved": 0}, fmt.Errorf("the inventory is empty")
		}
		return map[string]any{"moved": 0}, fmt.Errorf("no %s in the inventory", ShortName(full))
	}
	return map[string]any{"moved": moved}, nil
}

// Withdraw moves count of item (0 = all matching, item="all" or "" = everything) from the currently open
// storage container into the bot's inventory.
func (b *Bot) Withdraw(ctx context.Context, item string, count int) (map[string]any, error) {
	cap := b.storageCap()
	if cap == 0 {
		return nil, fmt.Errorf("open a chest, barrel, shulker box, hopper, dispenser or dropper first (use_block on it)")
	}
	all := item == "" || strings.EqualFold(item, "all")
	full := FullName(item)
	moved := 0
	rem := count
	for i := 0; i < cap; i++ {
		if count > 0 && rem <= 0 {
			break
		}
		b.mu.Lock()
		it := b.inv.get(SlotRef{"container", i})
		name := b.items.name(it.Stack.NetworkID)
		b.mu.Unlock()
		if it.Stack.Count == 0 {
			continue
		}
		if !all && name != full {
			continue
		}
		for it.Stack.Count > 0 && (count <= 0 || rem > 0) {
			dst := b.destInv(it)
			if dst < 0 {
				res := map[string]any{"moved": moved}
				if moved == 0 {
					return res, fmt.Errorf("the inventory is full")
				}
				return res, nil
			}
			b.mu.Lock()
			existing := b.inv.main[dst]
			b.mu.Unlock()
			n := int(it.Stack.Count)
			if existing.Stack.Count > 0 {
				space := maxStackOf(name, int16(it.Stack.MetadataValue)) - int(existing.Stack.Count)
				if space < n {
					n = space
				}
			}
			if count > 0 && n > rem {
				n = rem
			}
			if err := b.MoveItem(ctx, SlotRef{"container", i}, SlotRef{"inv", dst}, n); err != nil {
				return map[string]any{"moved": moved}, err
			}
			moved += n
			if count > 0 {
				rem -= n
			}
			b.mu.Lock()
			it = b.inv.get(SlotRef{"container", i})
			b.mu.Unlock()
		}
	}
	if moved == 0 {
		if all {
			return map[string]any{"moved": 0}, fmt.Errorf("the container is empty")
		}
		return map[string]any{"moved": 0}, fmt.Errorf("no %s in the container", ShortName(full))
	}
	return map[string]any{"moved": moved}, nil
}

// Brew loads blaze powder (if needed), up to 3 bottles, and 1 ingredient into an open brewing stand,
// waits for the brew cycle (~20 s), and moves the finished bottles back into the inventory.
func (b *Bot) Brew(ctx context.Context, ingredient, bottle string, count int, wait time.Duration) (map[string]any, error) {
	if err := b.needOpen(protocol.ContainerTypeBrewingStand, "brewing stand"); err != nil {
		return nil, err
	}
	if count <= 0 || count > 3 {
		count = 3
	}
	if bottle == "" {
		bottle = "potion"
	}
	b.mu.Lock()
	fuelIn := b.inv.get(SlotRef{"container", 4})
	b.mu.Unlock()
	if fuelIn.Stack.Count == 0 {
		if fslot, _ := b.findInv("blaze_powder"); fslot >= 0 {
			if err := b.MoveItem(ctx, SlotRef{"inv", fslot}, SlotRef{"container", 4}, 1); err != nil {
				return nil, fmt.Errorf("putting blaze_powder in: %w", err)
			}
		}
	}
	loaded := 0
	for s := 1; s <= 3 && loaded < count; s++ {
		b.mu.Lock()
		cur := b.inv.get(SlotRef{"container", s})
		b.mu.Unlock()
		if cur.Stack.Count > 0 {
			loaded++
			continue
		}
		bslot, _ := b.findInv(bottle)
		if bslot < 0 {
			break
		}
		if err := b.MoveItem(ctx, SlotRef{"inv", bslot}, SlotRef{"container", s}, 1); err != nil {
			return nil, fmt.Errorf("putting %s in slot %d: %w", bottle, s, err)
		}
		loaded++
	}
	if loaded == 0 {
		return nil, fmt.Errorf("no %s in the inventory or brewing stand", ShortName(FullName(bottle)))
	}
	b.mu.Lock()
	in := b.inv.get(SlotRef{"container", 0})
	b.mu.Unlock()
	if in.Stack.Count == 0 && ingredient != "" {
		islot, _ := b.findInv(ingredient)
		if islot < 0 {
			return nil, fmt.Errorf("no %s in the inventory", ShortName(FullName(ingredient)))
		}
		if err := b.MoveItem(ctx, SlotRef{"inv", islot}, SlotRef{"container", 0}, 1); err != nil {
			return nil, fmt.Errorf("putting %s in: %w", ingredient, err)
		}
	}
	if wait <= 0 {
		wait = 22 * time.Second
	}
	end := time.Now().Add(wait)
	for time.Now().Before(end) {
		if !sleepCtx(ctx, time.Second) {
			return map[string]any{"taken": 0}, ctx.Err()
		}
		b.mu.Lock()
		rem := b.inv.get(SlotRef{"container", 0}).Stack.Count
		b.mu.Unlock()
		if rem == 0 {
			break
		}
	}
	taken := 0
	for s := 1; s <= 3; s++ {
		b.mu.Lock()
		out := b.inv.get(SlotRef{"container", s})
		b.mu.Unlock()
		if out.Stack.Count == 0 {
			continue
		}
		dst := b.destInv(out)
		if dst < 0 {
			return map[string]any{"taken": taken}, fmt.Errorf("taking brewed bottle: the inventory is full")
		}
		if err := b.MoveItem(ctx, SlotRef{"container", s}, SlotRef{"inv", dst}, int(out.Stack.Count)); err != nil {
			return map[string]any{"taken": taken}, fmt.Errorf("taking brewed bottle: %w", err)
		}
		taken += int(out.Stack.Count)
	}
	b.mu.Lock()
	left := b.inv.get(SlotRef{"container", 0}).Stack.Count
	b.mu.Unlock()
	return map[string]any{"taken": taken, "ingredient_left": int(left)}, nil
}

// Grindstone removes the enchantments (all but curses) from an item, or combines two items of the same
// kind into one with their durability added up plus 5%, with a grindstone open. BDS checks the result
// the client predicts and uses the first input slot's StackNetworkID as CraftGrindstoneRecipe's
// RecipeNetworkID, so the request carries: CraftGrindstoneRecipe + CraftResultsDeprecated + Consume + Place.
func (b *Bot) Grindstone(ctx context.Context, item, second string) (string, error) {
	if b.openType() != int(protocol.ContainerTypeGrindstone) {
		return "", fmt.Errorf("open a grindstone first (use_block on it)")
	}
	var slot int
	var it protocol.ItemInstance
	if second == "" {
		slot, it = b.findInvEnchanted(item)
	} else {
		slot, it = b.findInv(item)
	}
	if slot < 0 {
		return "", fmt.Errorf("no %s in the inventory", ShortName(FullName(item)))
	}
	b.mu.Lock()
	name := b.items.name(it.Stack.NetworkID)
	b.mu.Unlock()
	s2 := -1
	var it2 protocol.ItemInstance
	if second != "" {
		var x protocol.ItemInstance
		s2, x = b.findInvExcept(second, slot)
		if s2 < 0 {
			return "", fmt.Errorf("no second %s in the inventory", ShortName(FullName(second)))
		}
		it2 = x
		b.mu.Lock()
		n2 := b.items.name(x.Stack.NetworkID)
		b.mu.Unlock()
		if n2 != name {
			return "", fmt.Errorf("the grindstone only combines two items of the same kind (%s and %s)", ShortName(name), ShortName(n2))
		}
	}
	result := grindResult(name, it, it2, second != "")
	if result == nil {
		return "", fmt.Errorf("%s has nothing to remove (no enchantments) and nothing to combine it with", ShortName(name))
	}
	outName := name
	if ShortName(name) == "enchanted_book" && second == "" {
		if _, hasEnch := result["ench"]; !hasEnch {
			outName = "minecraft:book"
		}
	}
	if err := b.putIn(ctx, fmt.Sprintf("inv:%d", slot), 1, 16); err != nil {
		return "", err
	}
	consume := []RequestAction{{"type": "consume", "count": 1, "from": "ui:16"}}
	if second != "" {
		if err := b.putIn(ctx, fmt.Sprintf("inv:%d", s2), 1, 17); err != nil {
			_ = b.takeOut(ctx, 16)
			return "", err
		}
		consume = append(consume, RequestAction{"type": "consume", "count": 1, "from": "ui:17"})
	}
	dst := b.emptyInv()
	if dst < 0 {
		_ = b.takeOut(ctx, 16)
		_ = b.takeOut(ctx, 17)
		return "", fmt.Errorf("the inventory is full")
	}
	b.mu.Lock()
	recipeID := int(b.inv.get(SlotRef{"ui", 16}).StackNetworkID)
	b.mu.Unlock()
	cost, _ := nbtInt(result["RepairCost"])
	acts := []RequestAction{
		{"type": "grindstone", "recipe": recipeID, "times": 1, "cost": cost},
		{"type": "results", "times": 1, "items": []any{map[string]any{"item": outName, "count": 1, "nbt": result}}},
	}
	acts = append(acts, consume...)
	acts = append(acts, RequestAction{"type": "place", "count": 1, "from": "output", "to": fmt.Sprintf("inv:%d", dst)})
	if _, err := b.ItemRequest(ctx, acts, nil, ShortName(outName)); err != nil {
		_ = b.takeOut(ctx, 16)
		_ = b.takeOut(ctx, 17)
		return "", err
	}
	got := fmt.Sprintf("inv:%d", dst)
	b.editItem(got, func(n map[string]any) {
		for k := range n {
			delete(n, k)
		}
		for k, v := range result {
			n[k] = v
		}
	})
	b.mu.Lock()
	v := b.view(b.inv.main[dst])
	b.mu.Unlock()
	if v != nil {
		got = fmt.Sprintf("inv:%d %d %s", dst, v.Count, v.Name)
	}
	return got, nil
}

// grindResult is the item NBT a grindstone gives: the first item's data without enchantments other than
// curses (from either item), repair cost 2^curses - 1, and when two items are combined the durability of
// both plus 5% of the maximum. nil when the grindstone would give nothing (one item without enchantments).
func grindResult(name string, a, b protocol.ItemInstance, two bool) map[string]any {
	out := map[string]any{}
	for k, v := range a.Stack.NBTData {
		if k != noteKey {
			out[k] = v
		}
	}
	removed := false
	var keep []any
	seenCurse := map[int]bool{}
	collectEnch := func(nbt map[string]any) {
		if l, ok := nbt["ench"].([]any); ok {
			for _, e := range l {
				m, _ := e.(map[string]any)
				if id, _ := nbtInt(m["id"]); id == 27 || id == 28 { // curse of binding, curse of vanishing
					if !seenCurse[id] {
						seenCurse[id] = true
						keep = append(keep, e)
					}
				} else {
					removed = true
				}
			}
		}
	}
	collectEnch(a.Stack.NBTData)
	if two {
		collectEnch(b.Stack.NBTData)
	}
	if len(keep) == 0 {
		delete(out, "ench")
	} else {
		out["ench"] = keep
	}
	if !removed && !two {
		return nil
	}
	dmg, _ := nbtInt(out["Damage"])
	if two {
		maxD := maxDurability(name)
		d2, _ := nbtInt(b.Stack.NBTData["Damage"])
		if maxD > 0 {
			left := (maxD - dmg) + (maxD - d2) + maxD*5/100
			dmg = max(0, maxD-left)
		}
	}
	out["Damage"] = int32(dmg)
	repairCost := 0
	for range keep {
		repairCost = repairCost*2 + 1
	}
	out["RepairCost"] = int32(repairCost)
	return out
}

// intNBT turns whole JSON numbers (float64) into int32, the type item tags such as Damage and RepairCost
// use (and int16 for ench id/lvl); values that are already Go NBT types are kept.
func intNBT(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		switch x := v.(type) {
		case float64:
			if x == math.Trunc(x) {
				out[k] = int32(x)
				continue
			}
		case map[string]any:
			out[k] = intNBT(x)
			continue
		case []any:
			if k == "ench" {
				cp := make([]any, len(x))
				for i, e := range x {
					if em, ok := e.(map[string]any); ok {
						ne := make(map[string]any, len(em))
						for ek, ev := range em {
							if f, ok := ev.(float64); ok && f == math.Trunc(f) {
								ne[ek] = int16(f)
							} else {
								ne[ek] = ev
							}
						}
						cp[i] = ne
					} else {
						cp[i] = e
					}
				}
				out[k] = cp
				continue
			}
		}
		out[k] = v
	}
	return out
}

func nbtInt(v any) (int, bool) {
	switch x := v.(type) {
	case int16:
		return int(x), true
	case int32:
		return int(x), true
	case int64:
		return int(x), true
	case int8:
		return int(x), true
	case uint8:
		return int(x), true
	case float64:
		return int(x), true
	}
	return 0, false
}

// maxDurability is an item's maximum durability (0 when it has none), from dragonfly's item data.
func maxDurability(name string) int {
	if i, ok := world.ItemByName(FullName(name), 0); ok {
		if d, ok := i.(item.Durable); ok {
			return d.DurabilityInfo().MaxDurability
		}
	}
	return 0
}

// fuelItems is how many items one fuel item smelts (dragonfly's fuel table; 10 s per item).
func fuelItems(f string) float64 {
	if i, ok := world.ItemByName(FullName(f), 0); ok {
		if fu, ok := i.(item.Fuel); ok {
			if d := fu.FuelInfo().Duration; d > 0 {
				return d.Seconds() / 10
			}
		}
	}
	return 1
}

// IsFuel says whether an item burns in a furnace.
func IsFuel(name string) bool {
	if i, ok := world.ItemByName(FullName(name), 0); ok {
		_, ok := i.(item.Fuel)
		return ok
	}
	return false
}

// SmeltResult is what smelting an item gives, from dragonfly's smelting table (BDS does not send
// furnace recipes in this protocol version): "" when it does not smelt.
func SmeltResult(name string) (string, int) {
	if i, ok := world.ItemByName(FullName(name), 0); ok {
		if s, ok := i.(item.Smeltable); ok {
			p := s.SmeltInfo().Product
			if p.Empty() {
				return "", 0
			}
			n, _ := p.Item().EncodeItem()
			return ShortName(n), p.Count()
		}
	}
	return "", 0
}

// MaxStack is how many of an item fit in one slot.
func MaxStack(name string) int { return maxStackOf(name, 0) }

// checkRequest refuses requests that are malformed in ways that matter. BDS 1.26.70 crashes (the whole
// server exits) when a stonecutter craft carries a CraftResultsDeprecated action, so "results" is only
// allowed next to auto_craft (the crafting-grid form) and next to grindstone.
func checkRequest(actions []RequestAction) error {
	crafts, results := 0, 0
	autoCraft, grind := false, false
	craftTimes, resultTimes := 0, 0
	for i, a := range actions {
		typ := strings.ToLower(a.str("type"))
		if n := a.num("count", 1); n < 0 || n > 255 {
			return fmt.Errorf("action %d: count must be 1-255", i+1)
		}
		if t := a.num("times", 1); t < 1 || t > 64 {
			return fmt.Errorf("action %d: times must be 1-64", i+1)
		}
		switch typ {
		case "craft", "craft_recipe", "auto_craft", "craft_optional", "anvil", "grindstone", "loom":
			crafts++
			autoCraft = typ == "auto_craft"
			grind = typ == "grindstone"
			craftTimes = a.num("times", 1)
			if typ == "craft_optional" || typ == "anvil" {
				craftTimes = 1
			}
		case "results":
			results++
			resultTimes = a.num("times", 1)
			l, _ := a["items"].([]any)
			if len(l) == 0 {
				return fmt.Errorf("action %d: results needs items", i+1)
			}
			for _, x := range l {
				m, _ := x.(map[string]any)
				if c := RequestAction(m).num("count", 1); c < 1 || c > 64 {
					return fmt.Errorf("action %d: a result count is per craft, 1-64 (times says how many crafts)", i+1)
				}
			}
		}
	}
	if crafts > 1 || results > 1 {
		return fmt.Errorf("one craft action (and at most one results action) per request")
	}
	if results == 1 && !autoCraft && !grind {
		return fmt.Errorf("a results action is only allowed with auto_craft (BDS crashed when a stonecutter craft carried one); give result=<item> instead so the bot knows what it made")
	}
	if results == 1 && craftTimes != resultTimes {
		return fmt.Errorf("the results action's times (%d) must equal the craft action's times (%d)", resultTimes, craftTimes)
	}
	return nil
}

// noteKey is a local-only NBT key the bot uses to say an item's data is its own prediction.
const noteKey = "agentcraft_note"

// editItem changes the local NBT of the item in a slot ("inv:4 ..." as craftFromUI returns it).
func (b *Bot) editItem(slotDesc string, f func(nbt map[string]any)) {
	fields := strings.Fields(slotDesc)
	if len(fields) == 0 {
		return
	}
	ref, err := ParseSlot(fields[0])
	if err != nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	it := b.inv.get(ref)
	if it.Stack.Count == 0 {
		return
	}
	m := map[string]any{}
	for k, v := range it.Stack.NBTData {
		m[k] = v
	}
	f(m)
	it.Stack.NBTData = m
	b.inv.put(ref, it)
}

// returnUIItems moves whatever sits in workstation slots back to the inventory, as the game client does
// before it closes a workstation screen.
func (b *Bot) returnUIItems(ctx context.Context) {
	b.mu.Lock()
	var slots []int
	for k, it := range b.inv.ui {
		if k != 50 && it.Stack.Count > 0 {
			slots = append(slots, k)
		}
	}
	b.mu.Unlock()
	for _, k := range slots {
		if err := b.takeOut(ctx, k); err != nil {
			b.record(Event{Kind: KindContainer, Text: fmt.Sprintf("could not take back ui:%d: %v", k, err)})
		}
	}
}
