package bot

import (
	"testing"

	"github.com/df-mc/dragonfly/server/block"
	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/world"
	"github.com/go-gl/mathgl/mgl64"

	"github.com/SuperProgrammingMaster/lodestar/internal/terrain"
)

func testFlatBot(t *testing.T) *Bot {
	t.Helper()
	tr := terrain.New(false)
	stone := world.BlockRuntimeID(block.Stone{})
	for x := 0; x < 16; x++ {
		for z := 0; z < 16; z++ {
			tr.SetBlock(cube.Pos{x, 0, z}, stone)
		}
	}
	b := &Bot{
		terrain: tr,
		items:   newItemTable(nil),
	}
	b.mv.phys.Pos = mgl64.Vec3{2.5, 1, 2.5}
	return b
}

func TestNameMatches(t *testing.T) {
	if !nameMatches("oak_leaves", naturalBlocks) {
		t.Fatal("oak_leaves should match _leaves")
	}
	if !nameMatches("iron_ore", naturalBlocks) {
		t.Fatal("iron_ore should match _ore")
	}
	if !nameMatches("infested_stone", naturalBlocks) {
		t.Fatal("infested_stone should match infested_")
	}
	if !nameMatches("trapped_chest", neverDig) {
		t.Fatal("trapped_chest should match chest in neverDig")
	}
}

func TestFindRouteFlatAndStepUp(t *testing.T) {
	b := testFlatBot(t)
	// Place a 1-block step wall across x=5
	stone := world.BlockRuntimeID(block.Stone{})
	for z := 0; z < 16; z++ {
		b.terrain.SetBlock(cube.Pos{5, 1, z}, stone)
	}
	steps, err := b.FindRoute(cube.Pos{7, 1, 2}, 0.5, RouteOptions{})
	if err != nil {
		t.Fatalf("FindRoute over 1-block step failed: %v", err)
	}
	if len(steps) < 3 {
		t.Fatalf("too few steps: %d", len(steps))
	}
	foundJump := false
	for _, s := range steps {
		if s.Move == "jump" {
			foundJump = true
		}
	}
	if !foundJump {
		t.Fatalf("expected a jump step over the 1-block wall, got %+v", steps)
	}
}

func TestFindRouteGapJump(t *testing.T) {
	b := testFlatBot(t)
	air := world.BlockRuntimeID(block.Air{})
	// Carve a 1-block wide trench across x=4 (y=0)
	for z := 0; z < 16; z++ {
		b.terrain.SetBlock(cube.Pos{4, 0, z}, air)
	}
	steps, err := b.FindRoute(cube.Pos{6, 1, 2}, 0.5, RouteOptions{})
	if err != nil {
		t.Fatalf("FindRoute across 1-block gap failed: %v", err)
	}
	crossed := false
	for _, s := range steps {
		if s.Pos[0] >= 5 && s.Move == "jump" {
			crossed = true
		}
	}
	if !crossed {
		t.Fatalf("expected parkour jump across x=4 trench, got %+v", steps)
	}
}
