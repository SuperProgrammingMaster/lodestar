package bot

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/df-mc/dragonfly/server/item"
	"github.com/df-mc/dragonfly/server/world"
	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// ---- item names ------------------------------------------------------------------------------------

// itemTable maps the server's item network IDs to identifiers ("minecraft:oak_log") and back.
type itemTable struct {
	names map[int32]string
	ids   map[string]int32
	data  map[string]map[string]any  // the item's component data, when the server sent some
	tags  map[string]map[string]bool // tag -> item names, from the component data (custom items mostly)
}

func newItemTable(entries []protocol.ItemEntry) *itemTable {
	t := &itemTable{names: map[int32]string{}, ids: map[string]int32{}, data: map[string]map[string]any{}, tags: map[string]map[string]bool{}}
	for _, e := range entries {
		t.names[int32(e.RuntimeID)] = e.Name
		t.ids[e.Name] = int32(e.RuntimeID)
		if len(e.Data) > 0 {
			t.data[e.Name] = e.Data
			for _, tag := range findTags(e.Data) {
				tag = ShortName(tag)
				if t.tags[tag] == nil {
					t.tags[tag] = map[string]bool{}
				}
				t.tags[tag][ShortName(e.Name)] = true
			}
		}
	}
	return t
}

// findTags looks for item tag lists ("item_tags", "minecraft:tags") anywhere in component data.
func findTags(v any) []string {
	var out []string
	switch x := v.(type) {
	case map[string]any:
		for k, c := range x {
			if k == "item_tags" || k == "minecraft:tags" || k == "tags" {
				if l, ok := c.([]any); ok {
					for _, s := range l {
						if s, ok := s.(string); ok {
							out = append(out, s)
						}
					}
					continue
				}
			}
			out = append(out, findTags(c)...)
		}
	case []any:
		for _, c := range x {
			out = append(out, findTags(c)...)
		}
	}
	return out
}

// ItemData is the component data the server sent for an item (nil for most vanilla items) and the tags
// the bot knows it has.
func (b *Bot) ItemData(name string) (map[string]any, []string) {
	full := FullName(name)
	var tags []string
	for tag, items := range b.items.tags {
		if items[ShortName(full)] {
			tags = append(tags, tag)
		}
	}
	for _, tag := range knownTags {
		if tagMembers(tag, full) {
			tags = append(tags, tag+" (built-in list)")
		}
	}
	sort.Strings(tags)
	return b.items.data[full], tags
}

func (t *itemTable) name(id int32) string {
	if id == 0 {
		return ""
	}
	if n, ok := t.names[id]; ok {
		return n
	}
	return fmt.Sprintf("unknown_item_%d", id)
}

// ShortName drops the "minecraft:" namespace.
func ShortName(n string) string { return strings.TrimPrefix(n, "minecraft:") }

// FullName adds the "minecraft:" namespace when a name has none.
func FullName(n string) string {
	n = strings.ToLower(strings.TrimSpace(n))
	if n == "" || strings.Contains(n, ":") {
		return n
	}
	return "minecraft:" + n
}

// ---- inventory state -------------------------------------------------------------------------------

// openContainer is a container window the server opened for the bot (chest, furnace, crafting table, ...).
type openContainer struct {
	WindowID  byte
	Type      byte
	Pos       protocol.BlockPos
	BlockName string
	Slots     map[int]protocol.ItemInstance
	Opened    time.Time
}

type invState struct {
	main    [36]protocol.ItemInstance // 0-8 hotbar, 9-35 inventory
	armor   [4]protocol.ItemInstance  // head, chest, legs, feet
	offhand protocol.ItemInstance
	cursor  protocol.ItemInstance
	open    *openContainer
	ui      map[int]protocol.ItemInstance // workstation slots (anvil, enchanting, trade, ...): ui:1-53
}

func (s *invState) clone() invState {
	c := *s
	c.ui = map[int]protocol.ItemInstance{}
	for k, v := range s.ui {
		c.ui[k] = v
	}
	if s.open != nil {
		o := *s.open
		o.Slots = map[int]protocol.ItemInstance{}
		for k, v := range s.open.Slots {
			o.Slots[k] = v
		}
		c.open = &o
	}
	return c
}

// SlotRef names a slot: Kind is "inv" (0-35, 0-8 is the hotbar), "armor" (0-3), "offhand" (0),
// "cursor" (0) or "container" (the open container's slots).
type SlotRef struct {
	Kind string
	Slot int
}

func (r SlotRef) String() string { return fmt.Sprintf("%s:%d", r.Kind, r.Slot) }

// ParseSlot reads "inv:5", "hotbar:2" (= inv:2), "5" (= inv:5), "armor:head", "offhand", "container:3".
func ParseSlot(s string) (SlotRef, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	kind, num, found := strings.Cut(s, ":")
	if !found {
		if n, err := strconv.Atoi(s); err == nil {
			return SlotRef{"inv", n}, checkSlot(SlotRef{"inv", n})
		}
		kind, num = s, "0"
	}
	switch kind {
	case "hotbar", "hb":
		kind = "inv"
	case "inventory", "i":
		kind = "inv"
	case "chest", "c", "box":
		kind = "container"
	}
	if kind == "ui" {
		if n, ok := uiSlotByName[num]; ok {
			num = strconv.Itoa(n)
		}
	}
	if kind == "output" || kind == "created_output" {
		kind, num = "output", "50"
	}
	if kind == "armor" || kind == "armour" {
		kind = "armor"
		switch num {
		case "head", "helmet":
			num = "0"
		case "chest", "chestplate", "body":
			num = "1"
		case "legs", "leggings":
			num = "2"
		case "feet", "boots":
			num = "3"
		}
	}
	n, err := strconv.Atoi(num)
	if err != nil {
		return SlotRef{}, fmt.Errorf("bad slot %q", s)
	}
	r := SlotRef{kind, n}
	return r, checkSlot(r)
}

func checkSlot(r SlotRef) error {
	limit := map[string]int{"inv": 36, "armor": 4, "offhand": 1, "cursor": 1, "container": 54, "ui": 54, "output": 51}[r.Kind]
	if limit == 0 {
		return fmt.Errorf("unknown slot kind %q (inv, armor, offhand, cursor, container, ui, output)", r.Kind)
	}
	if r.Slot < 0 || r.Slot >= limit {
		return fmt.Errorf("slot %s out of range 0-%d", r, limit-1)
	}
	return nil
}

func (s *invState) get(r SlotRef) protocol.ItemInstance {
	switch r.Kind {
	case "inv":
		return s.main[r.Slot]
	case "armor":
		return s.armor[r.Slot]
	case "offhand":
		return s.offhand
	case "cursor":
		return s.cursor
	case "container":
		if s.open != nil {
			return s.open.Slots[r.Slot]
		}
	case "ui":
		return s.ui[r.Slot]
	case "output":
		return s.ui[50]
	}
	return protocol.ItemInstance{}
}

func (s *invState) put(r SlotRef, it protocol.ItemInstance) {
	if it.Stack.Count == 0 {
		it = protocol.ItemInstance{}
	}
	switch r.Kind {
	case "inv":
		s.main[r.Slot] = it
	case "armor":
		s.armor[r.Slot] = it
	case "offhand":
		s.offhand = it
	case "cursor":
		s.cursor = it
	case "container":
		if s.open != nil {
			s.open.Slots[r.Slot] = it
		}
	case "ui", "output":
		if s.ui == nil {
			s.ui = map[int]protocol.ItemInstance{}
		}
		slot := r.Slot
		if r.Kind == "output" {
			slot = 50
		}
		s.ui[slot] = it
	}
}

// containerName is the FullContainerName an item stack request uses for a slot.
func (s *invState) containerName(r SlotRef) (byte, error) {
	switch r.Kind {
	case "inv":
		// a screen is open (the bot's own inventory, a chest, a workstation): the client names every
		// inventory slot through the combined hotbar-and-inventory container. With no screen open only
		// the hotbar can be used (BDS 1.26.70 answers status 49/50 otherwise); MoveItem opens the
		// inventory for other slots.
		if r.Slot < 9 && s.open == nil {
			return protocol.ContainerHotBar, nil
		}
		return protocol.ContainerCombinedHotBarAndInventory, nil
	case "armor":
		return protocol.ContainerArmor, nil
	case "offhand":
		return protocol.ContainerOffhand, nil
	case "cursor":
		return protocol.ContainerCursor, nil
	case "container":
		if s.open == nil {
			return 0, fmt.Errorf("no container is open (use_block a chest/furnace first)")
		}
		return openContainerID(s.open, r.Slot)
	case "ui":
		return uiContainerID(r.Slot)
	case "output":
		return protocol.ContainerCreatedOutput, nil
	}
	return 0, fmt.Errorf("unknown slot kind %q", r.Kind)
}

func openContainerID(o *openContainer, slot int) (byte, error) {
	switch o.Type {
	case protocol.ContainerTypeFurnace, protocol.ContainerTypeBlastFurnace, protocol.ContainerTypeSmoker:
		switch slot {
		case 0:
			switch o.Type {
			case protocol.ContainerTypeBlastFurnace:
				return protocol.ContainerBlastFurnaceIngredient, nil
			case protocol.ContainerTypeSmoker:
				return protocol.ContainerSmokerIngredient, nil
			}
			return protocol.ContainerFurnaceIngredient, nil
		case 1:
			return protocol.ContainerFurnaceFuel, nil
		case 2:
			return protocol.ContainerFurnaceResult, nil
		}
		return 0, fmt.Errorf("a furnace has slots 0 (input), 1 (fuel), 2 (result)")
	case protocol.ContainerTypeContainer, protocol.ContainerTypeHopper, protocol.ContainerTypeDispenser, protocol.ContainerTypeDropper:
		switch {
		case strings.Contains(o.BlockName, "barrel"):
			return protocol.ContainerBarrel, nil
		case strings.Contains(o.BlockName, "shulker_box"):
			return protocol.ContainerShulkerBox, nil
		}
		return protocol.ContainerLevelEntity, nil
	case protocol.ContainerTypeBrewingStand:
		switch slot {
		case 0:
			return protocol.ContainerBrewingStandInput, nil
		case 1, 2, 3:
			return protocol.ContainerBrewingStandResult, nil
		case 4:
			return protocol.ContainerBrewingStandFuel, nil
		}
		return 0, fmt.Errorf("a brewing stand has slots 0 (ingredient), 1-3 (bottles), 4 (fuel)")
	case protocol.ContainerTypeWorkbench:
		return 0, fmt.Errorf("a crafting table has no storage slots: use craft while it is open")
	}
	return 0, fmt.Errorf("container type %d is not supported for item moves (use raw packets)", o.Type)
}

// slotFromResponse maps a container in an ItemStackResponse back to a slot.
func (s *invState) slotFromResponse(container byte, slot int) (SlotRef, bool) {
	switch container {
	case protocol.ContainerHotBar, protocol.ContainerInventory, protocol.ContainerCombinedHotBarAndInventory:
		return SlotRef{"inv", slot}, slot < 36
	case protocol.ContainerArmor:
		return SlotRef{"armor", slot}, slot < 4
	case protocol.ContainerOffhand:
		return SlotRef{"offhand", 0}, true
	case protocol.ContainerCursor:
		return SlotRef{"cursor", 0}, true
	case protocol.ContainerFurnaceIngredient, protocol.ContainerBlastFurnaceIngredient, protocol.ContainerSmokerIngredient:
		return SlotRef{"container", 0}, s.open != nil
	case protocol.ContainerFurnaceFuel:
		return SlotRef{"container", 1}, s.open != nil
	case protocol.ContainerFurnaceResult:
		return SlotRef{"container", 2}, s.open != nil
	case protocol.ContainerBrewingStandInput:
		return SlotRef{"container", 0}, s.open != nil
	case protocol.ContainerBrewingStandResult:
		return SlotRef{"container", slot}, s.open != nil && slot >= 1 && slot <= 3
	case protocol.ContainerBrewingStandFuel:
		return SlotRef{"container", 4}, s.open != nil
	case protocol.ContainerLevelEntity, protocol.ContainerBarrel, protocol.ContainerShulkerBox:
		return SlotRef{"container", slot}, s.open != nil
	case protocol.ContainerCreatedOutput:
		return SlotRef{"ui", 50}, true
	}
	if _, ok := uiContainers[container]; ok {
		return SlotRef{"ui", slot}, slot < 54
	}
	return SlotRef{}, false
}

// ---- views -----------------------------------------------------------------------------------------

// ItemView is an item as the API shows it.
type ItemView struct {
	Slot          string `json:"slot,omitempty"`
	Name          string `json:"name"`
	Count         int    `json:"count"`
	Meta          int    `json:"meta,omitempty"`
	Damage        int    `json:"damage,omitempty"`
	MaxDurability int    `json:"max_durability,omitempty"`
	Durability    int    `json:"durability,omitempty"`
	CustomName    string `json:"custom_name,omitempty"`
	Enchants      string `json:"enchants,omitempty"`
	Note          string `json:"note,omitempty"` // e.g. the enchantments are the bot's prediction
}

func (b *Bot) view(it protocol.ItemInstance) *ItemView {
	if it.Stack.Count == 0 || it.Stack.NetworkID == 0 {
		return nil
	}
	full := b.items.name(it.Stack.NetworkID)
	v := &ItemView{Name: ShortName(full), Count: int(it.Stack.Count), Meta: int(it.Stack.MetadataValue)}
	if d, ok := it.Stack.NBTData["Damage"]; ok {
		v.Damage = toInt(d)
	}
	if maxD := maxDurability(full); maxD > 0 {
		v.MaxDurability = maxD
		v.Durability = max(0, maxD-v.Damage)
	}
	if disp, ok := it.Stack.NBTData["display"].(map[string]any); ok {
		if n, ok := disp["Name"].(string); ok {
			v.CustomName = n
		}
	}
	if list, ok := it.Stack.NBTData["ench"].([]any); ok {
		var parts []string
		for _, e := range list {
			if m, ok := e.(map[string]any); ok {
				parts = append(parts, fmt.Sprintf("%s %d", enchantName(toInt(m["id"])), toInt(m["lvl"])))
			}
		}
		v.Enchants = strings.Join(parts, ", ")
	}
	if n, ok := it.Stack.NBTData[noteKey].(string); ok {
		v.Note = n
	}
	return v
}

func toInt(v any) int {
	switch x := v.(type) {
	case int16:
		return int(x)
	case int32:
		return int(x)
	case int64:
		return int(x)
	case int8:
		return int(x)
	case uint8:
		return int(x)
	case int:
		return x
	}
	return 0
}

// Inventory is the API view of everything the bot carries and the open container.
type Inventory struct {
	HeldSlot  int        `json:"held_slot"`
	Items     []ItemView `json:"items"` // every non-empty slot of inv / armor / offhand / cursor
	Container *struct {
		Type  string     `json:"type"`
		Block string     `json:"block,omitempty"`
		Pos   [3]int32   `json:"pos"`
		Items []ItemView `json:"items"`
	} `json:"container,omitempty"`
	FreeSlots int            `json:"free_slots"`
	Totals    map[string]int `json:"totals"` // item name -> total count
}

// Inventory returns the bot's inventory.
func (b *Bot) Inventory() Inventory {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := Inventory{HeldSlot: b.heldSlot, Totals: map[string]int{}}
	add := func(r SlotRef, it protocol.ItemInstance) {
		if v := b.view(it); v != nil {
			v.Slot = r.String()
			out.Items = append(out.Items, *v)
			if r.Kind != "container" && r.Kind != "ui" {
				out.Totals[v.Name] += v.Count
			}
		} else if r.Kind == "inv" {
			out.FreeSlots++
		}
	}
	for i, it := range b.inv.main {
		add(SlotRef{"inv", i}, it)
	}
	for i, it := range b.inv.armor {
		add(SlotRef{"armor", i}, it)
	}
	add(SlotRef{"offhand", 0}, b.inv.offhand)
	add(SlotRef{"cursor", 0}, b.inv.cursor)
	uiKeys := make([]int, 0, len(b.inv.ui))
	for k := range b.inv.ui {
		uiKeys = append(uiKeys, k)
	}
	sort.Ints(uiKeys)
	for _, k := range uiKeys {
		if v := b.view(b.inv.ui[k]); v != nil {
			v.Slot = SlotRef{"ui", k}.String() + " (" + uiSlotName(k) + ")"
			out.Items = append(out.Items, *v)
		}
	}
	if o := b.inv.open; o != nil {
		c := &struct {
			Type  string     `json:"type"`
			Block string     `json:"block,omitempty"`
			Pos   [3]int32   `json:"pos"`
			Items []ItemView `json:"items"`
		}{Type: containerTypeName(o.Type), Block: ShortName(o.BlockName), Pos: [3]int32(o.Pos), Items: []ItemView{}}
		keys := make([]int, 0, len(o.Slots))
		for k := range o.Slots {
			keys = append(keys, k)
		}
		sort.Ints(keys)
		for _, k := range keys {
			if v := b.view(o.Slots[k]); v != nil {
				v.Slot = SlotRef{"container", k}.String()
				c.Items = append(c.Items, *v)
			}
		}
		out.Container = c
	}
	if out.Items == nil {
		out.Items = []ItemView{}
	}
	return out
}

// Count is how many of an item (short or full name) the bot carries in inv, armor and offhand.
func (b *Bot) Count(name string) int {
	full := FullName(name)
	b.mu.Lock()
	defer b.mu.Unlock()
	n := 0
	for _, it := range b.inv.main {
		if it.Stack.Count > 0 && b.items.name(it.Stack.NetworkID) == full {
			n += int(it.Stack.Count)
		}
	}
	return n
}

func containerTypeName(t byte) string {
	switch t {
	case protocol.ContainerTypeContainer:
		return "chest"
	case protocol.ContainerTypeWorkbench:
		return "crafting_table"
	case protocol.ContainerTypeFurnace:
		return "furnace"
	case protocol.ContainerTypeBlastFurnace:
		return "blast_furnace"
	case protocol.ContainerTypeSmoker:
		return "smoker"
	case protocol.ContainerTypeHopper:
		return "hopper"
	case protocol.ContainerTypeDispenser:
		return "dispenser"
	case protocol.ContainerTypeDropper:
		return "dropper"
	case protocol.ContainerTypeAnvil:
		return "anvil"
	case protocol.ContainerTypeEnchantment:
		return "enchanting_table"
	case protocol.ContainerTypeBrewingStand:
		return "brewing_stand"
	case protocol.ContainerTypeStonecutter:
		return "stonecutter"
	case protocol.ContainerTypeSmithingTable:
		return "smithing_table"
	case protocol.ContainerTypeGrindstone:
		return "grindstone"
	case protocol.ContainerTypeLoom:
		return "loom"
	case protocol.ContainerTypeCartography:
		return "cartography_table"
	case protocol.ContainerTypeTrade:
		return "trade"
	case protocol.ContainerTypeBeacon:
		return "beacon"
	case 0xff: // ContainerTypeInventory (-1)
		return "inventory"
	}
	return fmt.Sprintf("type_%d", t)
}

// ---- packets from the server -----------------------------------------------------------------------

func (b *Bot) handleInventory(pk packet.Packet) bool {
	switch p := pk.(type) {
	case *packet.InventoryContent:
		b.mu.Lock()
		switch {
		case p.WindowID == protocol.WindowIDInventory:
			for i, it := range p.Content {
				if i < 36 {
					b.inv.main[i] = it
				}
			}
		case p.WindowID == protocol.WindowIDArmour:
			for i, it := range p.Content {
				if i < 4 {
					b.inv.armor[i] = it
				}
			}
		case p.WindowID == protocol.WindowIDOffHand:
			if len(p.Content) > 0 {
				b.inv.offhand = p.Content[0]
			}
		case p.WindowID == protocol.WindowIDUI:
			if len(p.Content) > 0 {
				b.inv.cursor = p.Content[0]
			}
			b.inv.ui = map[int]protocol.ItemInstance{}
			for i, it := range p.Content {
				if i > 0 && i < 54 && it.Stack.Count > 0 {
					b.inv.ui[i] = it
				}
			}
		case b.inv.open != nil && p.WindowID == uint32(b.inv.open.WindowID):
			for i, it := range p.Content {
				b.inv.open.Slots[i] = it
			}
		}
		b.mu.Unlock()
		return true
	case *packet.InventorySlot:
		b.mu.Lock()
		b.setSlotLocked(p.WindowID, p.Slot, p.NewItem)
		b.mu.Unlock()
		return true
	case *packet.InventoryTransaction:
		// The server reports items the player picked up from the ground (and a few other changes it makes
		// itself) as a normal transaction: a container action per changed slot plus a world action for the
		// item entity that went away.
		b.mu.Lock()
		for _, a := range p.Actions {
			if a.SourceType != protocol.InventoryActionSourceContainer {
				continue
			}
			w, ok := a.WindowID.Value()
			if !ok {
				w = protocol.WindowIDInventory
			}
			b.setSlotLocked(uint32(int32(w)), a.InventorySlot, a.NewItem)
		}
		b.mu.Unlock()
		return true
	case *packet.ContainerOpen:
		if p.WindowID == protocol.WindowIDInventory {
			return true // the player's own inventory screen
		}
		pos := p.ContainerPosition
		name := ""
		if rid, ok := b.terrain.RuntimeID(blockPos(pos)); ok {
			name = blockNameOf(rid)
		}
		b.mu.Lock()
		b.inv.open = &openContainer{WindowID: p.WindowID, Type: p.ContainerType, Pos: pos, BlockName: name, Slots: map[int]protocol.ItemInstance{}, Opened: time.Now()}
		b.mu.Unlock()
		b.record(Event{Kind: KindContainer, Text: fmt.Sprintf("open %s at %d %d %d", containerTypeName(p.ContainerType), pos[0], pos[1], pos[2])})
		return true
	case *packet.ContainerClose:
		b.mu.Lock()
		was := b.inv.open != nil && b.inv.open.WindowID == p.WindowID
		if was {
			b.inv.open = nil
		}
		b.mu.Unlock()
		if was && p.ServerSide {
			b.record(Event{Kind: KindContainer, Text: "close"})
			_ = b.send(&packet.ContainerClose{WindowID: p.WindowID, ContainerType: p.ContainerType})
		}
		return true
	case *packet.ItemStackResponse:
		for _, r := range p.Responses {
			b.reqs.deliver(r)
		}
		return true
	case *packet.CraftingData:
		b.setRecipes(p)
		return true
	case *packet.PlayerEnchantOptions:
		b.setEnchantOptions(p)
		return true
	case *packet.UpdateTrade:
		b.setTrade(p)
		return true
	case *packet.PlayerHotBar:
		if p.SelectHotBarSlot && p.SelectedHotBarSlot < 9 {
			b.mu.Lock()
			b.heldSlot = int(p.SelectedHotBarSlot)
			b.mu.Unlock()
		}
		return true
	}
	return false
}

// ---- item stack requests ---------------------------------------------------------------------------

type stackRequests struct {
	mu      sync.Mutex // one request at a time
	pmu     sync.Mutex
	next    int32
	waiting map[int32]chan protocol.ItemStackResponse
}

func newStackRequests() *stackRequests {
	return &stackRequests{next: -1, waiting: map[int32]chan protocol.ItemStackResponse{}}
}

func (s *stackRequests) deliver(r protocol.ItemStackResponse) {
	s.pmu.Lock()
	ch := s.waiting[r.RequestID]
	delete(s.waiting, r.RequestID)
	s.pmu.Unlock()
	if ch != nil {
		ch <- r
	}
}

var stackStatusNames = map[uint8]string{
	protocol.ItemStackResponseStatusOK:                                "ok",
	protocol.ItemStackResponseStatusError:                             "error",
	protocol.ItemStackResponseStatusInvalidRequestActionType:          "invalid action type",
	protocol.ItemStackResponseStatusActionRequestNotAllowed:           "action not allowed",
	protocol.ItemStackResponseStatusInvalidCraftRequest:               "invalid craft request",
	protocol.ItemStackResponseStatusInvalidCraftRequestScreen:         "craft needs the right screen open",
	protocol.ItemStackResponseStatusInvalidCraftResult:                "invalid craft result",
	protocol.ItemStackResponseStatusInvalidItemNetId:                  "stale item id (inventory out of sync)",
	protocol.ItemStackResponseStatusConsumedTooMuchFromSlot:           "consumed too much from a slot",
	protocol.ItemStackResponseStatusMismatchSlotExpectedConsumedItem:  "slot does not hold the expected item",
	protocol.ItemStackResponseStatusFailedToFindRecipeByNetId:         "unknown recipe",
	protocol.ItemStackResponseStatusMismatchedRecipeForInputGridItems: "grid items do not match the recipe",
	protocol.ItemStackResponseStatusMissingInputItem:                  "missing input item",
}

// stackRequest sends one ItemStackRequest built by build (which gets the request ID, for references to
// items created in the same request) and waits for the server's answer. simulate applies the expected
// result to the local inventory first, so item types are known for the slots the response reports;
// a rejected request restores the inventory as it was.
func (b *Bot) stackRequest(ctx context.Context, build func(id int32) ([]protocol.StackRequestAction, error), simulate func(s *invState)) error {
	return b.stackRequestF(ctx, nil, build, simulate)
}

// stackRequestF is stackRequest with filter strings (anvil renames).
func (b *Bot) stackRequestF(ctx context.Context, filters []string, build func(id int32) ([]protocol.StackRequestAction, error), simulate func(s *invState)) error {
	b.reqs.mu.Lock()
	defer b.reqs.mu.Unlock()
	b.reqs.pmu.Lock()
	id := b.reqs.next
	b.reqs.next -= 2
	ch := make(chan protocol.ItemStackResponse, 1)
	b.reqs.waiting[id] = ch
	b.reqs.pmu.Unlock()
	defer func() {
		b.reqs.pmu.Lock()
		delete(b.reqs.waiting, id)
		b.reqs.pmu.Unlock()
	}()

	b.mu.Lock()
	actions, err := build(id)
	if err != nil {
		b.mu.Unlock()
		return err
	}
	snapshot := b.inv.clone()
	if simulate != nil {
		simulate(&b.inv)
	}
	b.mu.Unlock()

	if err := b.send(&packet.ItemStackRequest{Requests: []protocol.ItemStackRequest{{RequestID: id, Actions: actions, FilterStrings: filters}}}); err != nil {
		return err
	}
	var resp protocol.ItemStackResponse
	select {
	case resp = <-ch:
	case <-time.After(3 * time.Second):
		b.mu.Lock()
		b.inv = snapshot
		b.mu.Unlock()
		return fmt.Errorf("the server did not answer the inventory request")
	case <-ctx.Done():
		return ctx.Err()
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if resp.Status != protocol.ItemStackResponseStatusOK {
		b.inv = snapshot
		name := stackStatusNames[resp.Status]
		if name == "" {
			name = fmt.Sprintf("status %d", resp.Status)
		}
		return fmt.Errorf("the server rejected the inventory request (%s)", name)
	}
	for _, c := range resp.ContainerInfo {
		for _, si := range c.SlotInfo {
			r, ok := b.inv.slotFromResponse(c.Container.ContainerID, int(si.Slot))
			if !ok {
				continue
			}
			it := b.inv.get(r)
			if si.Count == 0 {
				b.inv.put(r, protocol.ItemInstance{})
				continue
			}
			it.Stack.Count = uint16(si.Count)
			it.StackNetworkID = si.StackNetworkID
			b.inv.put(r, it)
		}
	}
	return nil
}

func (b *Bot) slotInfo(r SlotRef) (protocol.StackRequestSlotInfo, error) {
	cid, err := b.inv.containerName(r)
	if err != nil {
		return protocol.StackRequestSlotInfo{}, err
	}
	return protocol.StackRequestSlotInfo{Container: protocol.FullContainerName{ContainerID: cid}, Slot: byte(r.Slot), StackNetworkID: b.inv.get(r).StackNetworkID}, nil
}

func sameItem(a, b protocol.ItemInstance) bool {
	return a.Stack.NetworkID == b.Stack.NetworkID && a.Stack.MetadataValue == b.Stack.MetadataValue && len(a.Stack.NBTData) == 0 && len(b.Stack.NBTData) == 0
}

// MoveItem moves count items (0 = the whole stack) from one slot to another. Into an empty slot or onto
// the same item it places; onto a different item the two stacks swap.
func (b *Bot) MoveItem(ctx context.Context, from, to SlotRef, count int) error {
	if from == to {
		return fmt.Errorf("source and destination are the same slot")
	}
	if b.openType() == -1 && (!isHotbar(from) || !isHotbar(to)) {
		defer b.openOwnInventory()()
	}
	return b.stackRequest(ctx, func(int32) ([]protocol.StackRequestAction, error) {
		src, dst := b.inv.get(from), b.inv.get(to)
		if src.Stack.Count == 0 {
			return nil, fmt.Errorf("%s is empty", from)
		}
		si, err := b.slotInfo(from)
		if err != nil {
			return nil, err
		}
		di, err := b.slotInfo(to)
		if err != nil {
			return nil, err
		}
		n := int(src.Stack.Count)
		if count > 0 && count < n {
			n = count
		}
		limit := b.maxStack(src)
		if dst.Stack.Count > 0 && (!sameItem(src, dst) || limit == 1) {
			return []protocol.StackRequestAction{&protocol.SwapStackRequestAction{Source: si, Destination: di}}, nil
		}
		if dst.Stack.Count > 0 && int(dst.Stack.Count)+n > limit {
			n = limit - int(dst.Stack.Count)
			if n <= 0 {
				return nil, fmt.Errorf("%s is full", to)
			}
		}
		a := &protocol.PlaceStackRequestAction{}
		a.Count, a.Source, a.Destination = byte(n), si, di
		return []protocol.StackRequestAction{a}, nil
	}, func(s *invState) {
		src, dst := s.get(from), s.get(to)
		limit := b.maxStack(src)
		if dst.Stack.Count > 0 && (!sameItem(src, dst) || limit == 1) {
			s.put(from, dst)
			s.put(to, src)
			return
		}
		n := int(src.Stack.Count)
		if count > 0 && count < n {
			n = count
		}
		if dst.Stack.Count > 0 && int(dst.Stack.Count)+n > limit {
			n = limit - int(dst.Stack.Count)
		}
		moved := src
		moved.Stack.Count = uint16(n + int(dst.Stack.Count))
		src.Stack.Count -= uint16(n)
		s.put(from, src)
		s.put(to, moved)
	})
}

// DropItem throws count items (0 = all) of a slot on the ground.
func (b *Bot) DropItem(ctx context.Context, from SlotRef, count int) error {
	if b.openType() == -1 && !isHotbar(from) {
		defer b.openOwnInventory()()
	}
	return b.stackRequest(ctx, func(int32) ([]protocol.StackRequestAction, error) {
		src := b.inv.get(from)
		if src.Stack.Count == 0 {
			return nil, fmt.Errorf("%s is empty", from)
		}
		si, err := b.slotInfo(from)
		if err != nil {
			return nil, err
		}
		n := int(src.Stack.Count)
		if count > 0 && count < n {
			n = count
		}
		return []protocol.StackRequestAction{&protocol.DropStackRequestAction{Count: byte(n), Source: si}}, nil
	}, func(s *invState) {
		src := s.get(from)
		n := int(src.Stack.Count)
		if count > 0 && count < n {
			n = count
		}
		src.Stack.Count -= uint16(n)
		s.put(from, src)
	})
}

// findItem returns the first inventory slot (hotbar first) holding the named item, or -1.
func (b *Bot) findItem(full string) int {
	for i, it := range b.inv.main {
		if it.Stack.Count > 0 && b.items.name(it.Stack.NetworkID) == full {
			return i
		}
	}
	return -1
}

// Select holds hotbar slot 0-8, like scrolling to it.
func (b *Bot) Select(slot int) error {
	if slot < 0 || slot > 8 {
		return fmt.Errorf("hotbar slot must be 0-8")
	}
	b.mu.Lock()
	it := b.inv.main[slot]
	b.heldSlot = slot
	b.mu.Unlock()
	return b.send(&packet.MobEquipment{EntityRuntimeID: b.runtimeID, NewItem: it, InventorySlot: byte(slot), HotBarSlot: byte(slot), WindowID: protocol.WindowIDInventory})
}

// Hold puts the named item in the hand: it selects it in the hotbar, or first moves it from the
// inventory into the hotbar (an empty hotbar slot if there is one, else the selected slot). "" or "hand"
// selects an empty hotbar slot.
func (b *Bot) Hold(ctx context.Context, name string) error {
	if name == "" || name == "hand" || name == "air" || name == "minecraft:air" {
		b.mu.Lock()
		empty := -1
		for i := 0; i < 9; i++ {
			if b.inv.main[i].Stack.Count == 0 {
				empty = i
				break
			}
		}
		b.mu.Unlock()
		if empty < 0 {
			return fmt.Errorf("no empty hotbar slot")
		}
		return b.Select(empty)
	}
	full := FullName(name)
	b.mu.Lock()
	slot := b.findItem(full)
	held := b.heldSlot
	empty := -1
	for i := 0; i < 9; i++ {
		if b.inv.main[i].Stack.Count == 0 {
			empty = i
			break
		}
	}
	b.mu.Unlock()
	if slot < 0 {
		return fmt.Errorf("no %s in the inventory", ShortName(full))
	}
	if slot < 9 {
		return b.Select(slot)
	}
	dst := empty
	if dst < 0 {
		dst = held
	}
	if err := b.MoveItem(ctx, SlotRef{"inv", slot}, SlotRef{"inv", dst}, 0); err != nil {
		return err
	}
	return b.Select(dst)
}

// heldItem returns the selected hotbar slot and its item.
func (b *Bot) heldItem() (int, protocol.ItemInstance) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.heldSlot, b.inv.main[b.heldSlot]
}

// HeldName is the identifier of the held item, "" for an empty hand.
func (b *Bot) HeldName() string {
	_, it := b.heldItem()
	if it.Stack.Count == 0 {
		return ""
	}
	return b.items.name(it.Stack.NetworkID)
}

// armorSlotFor guesses the armor slot of an item from its name.
func armorSlotFor(name string) int {
	switch {
	case strings.HasSuffix(name, "_helmet") || strings.HasSuffix(name, "turtle_helmet") || strings.HasSuffix(name, "carved_pumpkin") || strings.HasSuffix(name, "_head") || strings.HasSuffix(name, "_skull"):
		return 0
	case strings.HasSuffix(name, "_chestplate") || strings.HasSuffix(name, "elytra"):
		return 1
	case strings.HasSuffix(name, "_leggings"):
		return 2
	case strings.HasSuffix(name, "_boots"):
		return 3
	}
	return -1
}

// Equip puts an armor piece into its armor slot, or a shield/totem/other item into the offhand when
// offhand is true.
func (b *Bot) Equip(ctx context.Context, name string, offhand bool) error {
	full := FullName(name)
	b.mu.Lock()
	slot := b.findItem(full)
	b.mu.Unlock()
	if slot < 0 {
		return fmt.Errorf("no %s in the inventory", ShortName(full))
	}
	if offhand {
		return b.MoveItem(ctx, SlotRef{"inv", slot}, SlotRef{"offhand", 0}, 1)
	}
	a := armorSlotFor(full)
	if a < 0 {
		return fmt.Errorf("%s is not armor (pass offhand=true for the offhand)", ShortName(full))
	}
	return b.MoveItem(ctx, SlotRef{"inv", slot}, SlotRef{"armor", a}, 1)
}

// CloseContainer closes the open container window.
func (b *Bot) CloseContainer() error {
	b.returnUIItems(context.Background())
	b.mu.Lock()
	o := b.inv.open
	b.inv.open = nil
	b.mu.Unlock()
	if o == nil {
		return fmt.Errorf("no container is open")
	}
	b.record(Event{Kind: KindContainer, Text: "close"})
	return b.send(&packet.ContainerClose{WindowID: o.WindowID, ContainerType: o.Type})
}

// openWindow returns the open container's type, or -1.
func isHotbar(r SlotRef) bool { return r.Kind == "inv" && r.Slot < 9 }

// openOwnInventory opens the bot's own inventory screen (as pressing E does), which BDS wants open for
// moves that involve slots outside the hotbar; it returns the function that closes it again.
func (b *Bot) openOwnInventory() func() {
	_ = b.send(&packet.Interact{ActionType: packet.InteractActionOpenInventory, TargetEntityRuntimeID: b.runtimeID})
	deadline := time.Now().Add(time.Second)
	for b.openType() == -1 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	return func() {
		b.mu.Lock()
		o := b.inv.open
		own := o != nil && o.Type == 0xff // ContainerTypeInventory (-1) as a byte
		if own {
			b.inv.open = nil
		}
		b.mu.Unlock()
		if own {
			_ = b.send(&packet.ContainerClose{WindowID: o.WindowID, ContainerType: 0xff})
		}
	}
}

func (b *Bot) openType() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.inv.open == nil {
		return -1
	}
	return int(b.inv.open.Type)
}

// setSlotLocked stores one slot the server changed. b.mu must be held.
func (b *Bot) setSlotLocked(window, slot uint32, it protocol.ItemInstance) {
	switch {
	case window == protocol.WindowIDInventory && slot < 36:
		b.inv.main[slot] = it
	case window == protocol.WindowIDArmour && slot < 4:
		b.inv.armor[slot] = it
	case window == protocol.WindowIDOffHand:
		b.inv.offhand = it
	case window == protocol.WindowIDUI && slot == 0:
		b.inv.cursor = it
	case window == protocol.WindowIDUI && slot < 54:
		if b.inv.ui == nil {
			b.inv.ui = map[int]protocol.ItemInstance{}
		}
		b.inv.ui[int(slot)] = it
	case b.inv.open != nil && window == uint32(b.inv.open.WindowID):
		b.inv.open.Slots[int(slot)] = it
	}
}

// maxStack is how many of the item fit in one slot: 1 for tools and armour, 16 for ender pearls, signs,
// snowballs, ..., 64 otherwise (dragonfly's item registry; unknown items count as 64).
func (b *Bot) maxStack(it protocol.ItemInstance) int {
	return maxStackOf(b.items.name(it.Stack.NetworkID), int16(it.Stack.MetadataValue))
}

func maxStackOf(name string, meta int16) int {
	if i, ok := world.ItemByName(FullName(name), meta); ok {
		if mc, ok := i.(item.MaxCounter); ok {
			return mc.MaxCount()
		}
	}
	return 64
}
