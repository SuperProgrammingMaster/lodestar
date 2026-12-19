package bot

import "testing"

func TestMaxStackOf(t *testing.T) {
	for name, want := range map[string]int{
		"wooden_pickaxe": 1, "diamond_chestplate": 1, "ender_pearl": 16, "oak_planks": 64, "stick": 64, "not_an_item_xyz": 64,
	} {
		if got := maxStackOf(name, 0); got != want {
			t.Errorf("%s: max stack %d, want %d", name, got, want)
		}
	}
}
