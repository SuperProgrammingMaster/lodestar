package bot

import (
	"testing"

	"github.com/go-gl/mathgl/mgl32"
	"github.com/go-gl/mathgl/mgl64"
	"github.com/sandertv/gophertunnel/minecraft/protocol"
)

func testBotWithItems(entries ...protocol.ItemEntry) *Bot {
	return &Bot{
		items: newItemTable(entries),
	}
}

func TestFindInvEnchantedPrefersEnchanted(t *testing.T) {
	b := testBotWithItems(protocol.ItemEntry{Name: "minecraft:iron_sword", RuntimeID: 10})
	// Slot 0: plain iron_sword; Slot 2: enchanted iron_sword
	b.inv.main[0] = protocol.ItemInstance{Stack: protocol.ItemStack{ItemType: protocol.ItemType{NetworkID: 10}, Count: 1}}
	b.inv.main[2] = protocol.ItemInstance{Stack: protocol.ItemStack{
		ItemType: protocol.ItemType{NetworkID: 10}, Count: 1,
		NBTData: map[string]any{"ench": []any{map[string]any{"id": int16(9), "lvl": int16(2)}}},
	}}

	slot, _ := b.findInvEnchanted("iron_sword")
	if slot != 2 {
		t.Fatalf("findInvEnchanted picked slot %d, want 2", slot)
	}
	// Explicit inv:0 overrides preference
	slot, _ = b.findInvEnchanted("inv:0")
	if slot != 0 {
		t.Fatalf("findInvEnchanted(inv:0) picked slot %d, want 0", slot)
	}
}

func TestDestInvStacksWhenFull(t *testing.T) {
	b := testBotWithItems(
		protocol.ItemEntry{Name: "minecraft:stone", RuntimeID: 1},
		protocol.ItemEntry{Name: "minecraft:iron_ingot", RuntimeID: 2},
	)
	// Fill all 36 slots with stone, except slot 5 has 10 iron_ingot
	for i := range b.inv.main {
		b.inv.main[i] = protocol.ItemInstance{Stack: protocol.ItemStack{ItemType: protocol.ItemType{NetworkID: 1}, Count: 64}}
	}
	b.inv.main[5] = protocol.ItemInstance{Stack: protocol.ItemStack{ItemType: protocol.ItemType{NetworkID: 2}, Count: 10}}

	ingot := protocol.ItemInstance{Stack: protocol.ItemStack{ItemType: protocol.ItemType{NetworkID: 2}, Count: 4}}
	if dst := b.destInv(ingot); dst != 5 {
		t.Fatalf("destInv = %d, want 5 (partial stack)", dst)
	}
	// When iron_ingot stack is full (64), destInv must return -1
	b.inv.main[5].Stack.Count = 64
	if dst := b.destInv(ingot); dst != -1 {
		t.Fatalf("destInv when full = %d, want -1", dst)
	}
}

func TestStorageCapAndDestContainer(t *testing.T) {
	b := testBotWithItems(protocol.ItemEntry{Name: "minecraft:cobblestone", RuntimeID: 4})
	if b.storageCap() != 0 {
		t.Fatalf("storageCap with no container = %d, want 0", b.storageCap())
	}
	b.inv.open = &openContainer{
		Type:  protocol.ContainerTypeContainer,
		Slots: map[int]protocol.ItemInstance{3: {Stack: protocol.ItemStack{ItemType: protocol.ItemType{NetworkID: 4}, Count: 20}}},
	}
	if cap := b.storageCap(); cap != 27 {
		t.Fatalf("storageCap single chest = %d, want 27", cap)
	}
	cobble := protocol.ItemInstance{Stack: protocol.ItemStack{ItemType: protocol.ItemType{NetworkID: 4}, Count: 16}}
	dst, space := b.destContainer(cobble, 27)
	if dst != 3 || space != 44 {
		t.Fatalf("destContainer = (%d, %d), want (3, 44)", dst, space)
	}
}

func TestItemViewDurability(t *testing.T) {
	b := testBotWithItems(
		protocol.ItemEntry{Name: "minecraft:diamond_pickaxe", RuntimeID: 20},
		protocol.ItemEntry{Name: "minecraft:stone", RuntimeID: 1},
	)
	pick := protocol.ItemInstance{Stack: protocol.ItemStack{
		ItemType: protocol.ItemType{NetworkID: 20}, Count: 1,
		NBTData: map[string]any{"Damage": int32(100)},
	}}
	v := b.view(pick)
	if v == nil || v.MaxDurability <= 0 || v.Durability != v.MaxDurability-100 {
		t.Fatalf("pickaxe view = %+v, want MaxDurability>0 and Durability=Max-100", v)
	}
	stone := protocol.ItemInstance{Stack: protocol.ItemStack{ItemType: protocol.ItemType{NetworkID: 1}, Count: 16}}
	vs := b.view(stone)
	if vs == nil || vs.MaxDurability != 0 || vs.Durability != 0 {
		t.Fatalf("stone view = %+v, want zero durability fields", vs)
	}
}

func TestBrewingStandSlots(t *testing.T) {
	s := invState{open: &openContainer{Type: protocol.ContainerTypeBrewingStand}}
	cases := []struct {
		slot int
		want byte
	}{
		{0, protocol.ContainerBrewingStandInput},
		{1, protocol.ContainerBrewingStandResult},
		{2, protocol.ContainerBrewingStandResult},
		{3, protocol.ContainerBrewingStandResult},
		{4, protocol.ContainerBrewingStandFuel},
	}
	for _, tc := range cases {
		got, err := openContainerID(s.open, tc.slot)
		if err != nil || got != tc.want {
			t.Fatalf("openContainerID(brewing, %d) = (%d, %v), want (%d, nil)", tc.slot, got, err, tc.want)
		}
		ref, ok := s.slotFromResponse(tc.want, tc.slot)
		if !ok || ref.Kind != "container" || ref.Slot != tc.slot {
			t.Fatalf("slotFromResponse(%d, %d) = (%v, %v)", tc.want, tc.slot, ref, ok)
		}
	}
}

func TestLeadAim(t *testing.T) {
	eye := mgl32.Vec3{0, 65, 0}
	target := mgl32.Vec3{0, 65, 30}
	// Stationary target: aim should be above target Y due to gravity drop
	aimStatic := leadAim(eye, target, mgl32.Vec3{})
	if aimStatic[1] <= target[1] {
		t.Fatalf("static aim Y = %v, expected > %v for gravity drop", aimStatic[1], target[1])
	}
	// Moving target (+X velocity): aim X should lead ahead in +X
	aimMoving := leadAim(eye, target, mgl32.Vec3{0.2, 0, 0})
	if aimMoving[0] <= target[0] {
		t.Fatalf("moving aim X = %v, expected > %v for velocity lead", aimMoving[0], target[0])
	}
}

func TestPathControlDeepWater(t *testing.T) {
	// Diving down in deep water: dy < -0.25 -> Sneak=true, Jump=false, Pitch=35
	m := &mover{
		path: []mgl64.Vec3{{0.5, 50, 5.5}},
	}
	m.phys.Pos = mgl64.Vec3{0.5, 55, 0.5}
	m.phys.InWater = true
	var c Control
	m.pathControl(&c)
	if c.Jump || !c.Sneak || c.Pitch != 35 {
		t.Fatalf("deep water dive control = %+v, want Jump=false Sneak=true Pitch=35", c)
	}

	// Swimming up in water: dy > 0.25 -> Jump=true
	m.path = []mgl64.Vec3{{0.5, 60, 5.5}}
	c = Control{}
	m.pathControl(&c)
	if !c.Jump {
		t.Fatalf("water swim up control = %+v, want Jump=true", c)
	}
}

func TestBestToolFor(t *testing.T) {
	inv := map[string]int{
		"stone_pickaxe":   1,
		"diamond_pickaxe": 1,
		"iron_axe":        1,
		"wooden_shovel":   1,
		"shears":          1,
	}
	cases := []struct {
		block string
		want  string
	}{
		{"minecraft:stone", "diamond_pickaxe"},
		{"minecraft:deepslate_iron_ore", "diamond_pickaxe"},
		{"minecraft:oak_log", "iron_axe"},
		{"minecraft:dirt", "wooden_shovel"},
		{"minecraft:white_wool", "shears"},
		{"minecraft:torch", ""},
	}
	for _, tc := range cases {
		if got := BestToolFor(tc.block, inv); got != tc.want {
			t.Fatalf("BestToolFor(%q) = %q, want %q", tc.block, got, tc.want)
		}
	}
}
