package bot

import (
	"testing"

	"github.com/sandertv/gophertunnel/minecraft/protocol"
)

func TestGrindResult(t *testing.T) {
	sword := protocol.ItemInstance{Stack: protocol.ItemStack{Count: 1, NBTData: map[string]any{
		"Damage": int32(10), "RepairCost": int32(3),
		"ench": []any{map[string]any{"id": int16(9), "lvl": int16(3)}, map[string]any{"id": int16(28), "lvl": int16(1)}},
	}}}
	r := grindResult("minecraft:iron_sword", sword, protocol.ItemInstance{}, false)
	if r["Damage"] != int32(10) || r["RepairCost"] != int32(1) {
		t.Fatalf("result %v", r)
	}
	if l, _ := r["ench"].([]any); len(l) != 1 {
		t.Fatalf("curse should stay: %v", r["ench"])
	}
	plain := protocol.ItemInstance{Stack: protocol.ItemStack{Count: 1}}
	if grindResult("minecraft:iron_sword", plain, protocol.ItemInstance{}, false) != nil {
		t.Fatal("an item without enchantments gives nothing")
	}
	// the captured case: a new enchanted sword gives {Damage:0 RepairCost:0}
	r = grindResult("minecraft:iron_sword", protocol.ItemInstance{Stack: protocol.ItemStack{Count: 1, NBTData: map[string]any{
		"ench": []any{map[string]any{"id": int16(9), "lvl": int16(3)}}}}}, protocol.ItemInstance{}, false)
	if len(r) != 2 || r["Damage"] != int32(0) || r["RepairCost"] != int32(0) {
		t.Fatalf("captured case %v", r)
	}
	// two iron pickaxes (250): 150 + 50 left + 12 bonus = 212 left -> damage 38
	a := protocol.ItemInstance{Stack: protocol.ItemStack{Count: 1, NBTData: map[string]any{"Damage": int32(100)}}}
	b := protocol.ItemInstance{Stack: protocol.ItemStack{Count: 1, NBTData: map[string]any{"Damage": int32(200)}}}
	if r = grindResult("minecraft:iron_pickaxe", a, b, true); r["Damage"] != int32(38) || r["RepairCost"] != int32(0) {
		t.Fatalf("combined %v", r)
	}
	// two curses kept -> RepairCost = 3
	helm := protocol.ItemInstance{Stack: protocol.ItemStack{Count: 1, NBTData: map[string]any{
		"ench": []any{
			map[string]any{"id": int16(0), "lvl": int16(2)},
			map[string]any{"id": int16(27), "lvl": int16(1)},
			map[string]any{"id": int16(28), "lvl": int16(1)},
		},
	}}}
	if r = grindResult("minecraft:iron_helmet", helm, protocol.ItemInstance{}, false); r["RepairCost"] != int32(3) {
		t.Fatalf("two curses %v", r)
	}
	// combining two items keeps curses from the second item too
	cursed := protocol.ItemInstance{Stack: protocol.ItemStack{Count: 1, NBTData: map[string]any{
		"Damage": int32(100),
		"ench":   []any{map[string]any{"id": int16(28), "lvl": int16(1)}},
	}}}
	r = grindResult("minecraft:iron_pickaxe", a, cursed, true)
	if l, _ := r["ench"].([]any); len(l) != 1 || r["RepairCost"] != int32(1) {
		t.Fatalf("second curse %v", r)
	}
}
