package terrain

import (
	"testing"

	"github.com/df-mc/dragonfly/server/block"
	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/world"
	"github.com/df-mc/dragonfly/server/world/chunk"
)

// TestDecodeMatchesDragonflyEncoder encodes a sub-chunk with dragonfly's own network encoder and
// checks that every block decodes back to the same block.
func TestDecodeMatchesDragonflyEncoder(t *testing.T) {
	r := cube.Range{-64, 319}
	c := chunk.New(Registry(), r)
	stone, slab, water := world.BlockRuntimeID(block.Stone{}), world.BlockRuntimeID(block.Slab{Block: block.Stone{}}), world.BlockRuntimeID(block.Water{Depth: 8, Still: true})
	set := map[[3]int]uint32{}
	for x := 0; x < 16; x++ {
		for z := 0; z < 16; z++ {
			c.SetBlock(uint8(x), -64, uint8(z), 0, stone)
			set[[3]int{x, -64, z}] = stone
		}
	}
	c.SetBlock(3, -63, 4, 0, slab)
	set[[3]int{3, -63, 4}] = slab
	c.SetBlock(7, -50, 9, 0, water)
	set[[3]int{7, -50, 9}] = water

	payload := chunk.EncodeSubChunk(c, chunk.NetworkEncoding, 0)
	tr := New(false) // upstream dragonfly encodes runtime IDs, not hashes
	sub, y, err := tr.DecodeSubChunk(payload)
	if err != nil {
		t.Fatal(err)
	}
	if y != -4 {
		t.Fatalf("sub-chunk y = %d, want -4", y)
	}
	tr.SetSubChunk(0, int32(y), 0, sub)
	for x := 0; x < 16; x++ {
		for yy := -64; yy < -48; yy++ {
			for z := 0; z < 16; z++ {
				want, ok := set[[3]int{x, yy, z}]
				if !ok {
					want = airRID
				}
				if got, _ := tr.RuntimeID(cube.Pos{x, yy, z}); got != want {
					t.Fatalf("block at %d %d %d = %d, want %d", x, yy, z, got, want)
				}
			}
		}
	}
	if _, ok := tr.Block(cube.Pos{3, -63, 4}).(block.Slab); !ok {
		t.Fatalf("slab decoded as %T", tr.Block(cube.Pos{3, -63, 4}))
	}
	if tr.Loaded(cube.Pos{0, 100, 0}) {
		t.Fatal("unloaded sub-chunk reported as loaded")
	}
	if tr.Unknown() != 0 {
		t.Fatalf("%d unknown ids", tr.Unknown())
	}
}

func TestHashesResolveAndUnknownIsSolid(t *testing.T) {
	tr := New(true)
	stone := world.BlockRuntimeID(block.Stone{})
	hash, ok := Registry().RuntimeIDToHash(world.BlockRuntimeID(block.Planks{}))
	if !ok {
		t.Fatal("no hash for planks")
	}
	tr.SetBlock(cube.Pos{1, 2, 3}, hash)
	if _, ok := tr.Block(cube.Pos{1, 2, 3}).(block.Planks); !ok {
		t.Fatalf("hashed planks resolved to %T", tr.Block(cube.Pos{1, 2, 3}))
	}
	tr.SetBlock(cube.Pos{1, 3, 3}, 0xdeadbeef)
	if rid, _ := tr.RuntimeID(cube.Pos{1, 3, 3}); rid != stone || tr.Unknown() != 1 {
		t.Fatalf("unknown id -> rid %d (stone %d), unknown count %d", rid, stone, tr.Unknown())
	}
	// the rest of the sub-chunk SetBlock created is air
	if _, ok := tr.Block(cube.Pos{0, 0, 0}).(block.Air); !ok {
		t.Fatalf("filler = %T", tr.Block(cube.Pos{0, 0, 0}))
	}
}
