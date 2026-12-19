package bot

import "testing"

func TestMolangMatch(t *testing.T) {
	b := &Bot{items: newItemTable(nil)}
	cases := []struct {
		expr, item string
		want       bool
	}{
		{"q.any_tag('minecraft:planks')", "oak_planks", true},
		{"q.any_tag('minecraft:planks')", "cobblestone", false},
		{"query.any_tag('minecraft:trim_templates')", "coast_armor_trim_smithing_template", true},
		{"q.any_tag('minecraft:trimmable_armors') && !q.is_name_any('minecraft:turtle_helmet')", "iron_chestplate", true},
		{"q.any_tag('minecraft:trimmable_armors') && !q.is_name_any('minecraft:turtle_helmet')", "turtle_helmet", false},
		{"q.is_name_any('minecraft:coal', 'minecraft:charcoal') || q.all_tags('minecraft:wool')", "red_wool", true},
		{"(q.any_tag('minecraft:logs'))", "stripped_cherry_wood", true},
	}
	for _, c := range cases {
		got, err := b.molangMatch(c.expr, c.item)
		if err != nil || got != c.want {
			t.Errorf("%s on %s = %v, %v; want %v", c.expr, c.item, got, err, c.want)
		}
	}
	if _, err := b.molangMatch("q.weird('x')", "stone"); err == nil {
		t.Error("unknown query should report an error")
	}
}

func TestTagMembers(t *testing.T) {
	for _, c := range []struct {
		tag, item string
		want      bool
	}{
		{"oak_logs", "stripped_oak_log", true}, {"oak_logs", "birch_log", false}, {"logs_that_burn", "crimson_stem", false},
		{"logs", "crimson_stem", true}, {"stone_tool_materials", "cobbled_deepslate", true}, {"coals", "charcoal", true},
	} {
		if got := tagMembers(c.tag, c.item); got != c.want {
			t.Errorf("tag %s item %s = %v", c.tag, c.item, got)
		}
	}
}
