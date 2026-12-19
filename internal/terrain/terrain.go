// Package terrain is a block store for the bot: it decodes the sub-chunks BDS sends over the network
// and resolves every block to a dragonfly world.Block, so collision boxes, liquids, hardness and other
// block properties come from dragonfly's block implementations.
//
// Memory: a sub-chunk is a palette plus 4096 uint16 indices (8 KiB), an all-air or single-block sub-chunk
// keeps no indices at all, and Evict drops what is far from the bot, so a bot walking around a survival
// world stays at a few tens of MB.
//
// Only layer 0 (the "real" block, not waterlogging) is kept. The network ID the server sent is kept too
// (NetworkID), because a client has to name the clicked block by that ID when it places a block.
package terrain

import (
	"bytes"
	"fmt"
	"sync"

	"github.com/df-mc/dragonfly/server/block"
	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/world"
	"github.com/sandertv/gophertunnel/minecraft/protocol"
)

var finalize sync.Once

// Registry makes sure dragonfly's block registry is complete (the block package registered every
// block in its init) and finalized, which lookups by runtime ID or network hash require.
func Registry() *world.BasicBlockRegistry {
	finalize.Do(func() { world.DefaultBlockRegistry.Finalize() })
	return world.DefaultBlockRegistry
}

var (
	airRID     uint32
	airNet     uint32
	unknownRID uint32 // what an unknown network block becomes: a full solid block, the safe guess for movement
)

func init() {
	Registry()
	airRID = world.BlockRuntimeID(block.Air{})
	airNet, _ = Registry().RuntimeIDToHash(airRID)
	unknownRID = world.BlockRuntimeID(block.Stone{})
}

// AirRuntimeID is dragonfly's runtime ID of air.
func AirRuntimeID() uint32 { return airRID }

// SubChunk holds the 16×16×16 blocks of one sub-chunk: a palette of (dragonfly runtime ID, network ID)
// pairs and, unless every block is palette entry 0, an index per block, ordered (x<<8)|(z<<4)|y.
type SubChunk struct {
	rids []uint32
	nets []uint32
	idx  *[4096]uint16
}

// Uniform returns a sub-chunk made of one block.
func Uniform(rid, net uint32) *SubChunk { return &SubChunk{rids: []uint32{rid}, nets: []uint32{net}} }

func (s *SubChunk) at(i int) int {
	if s.idx == nil {
		return 0
	}
	return int(s.idx[i])
}

// RuntimeIDAt returns the runtime ID of block index i.
func (s *SubChunk) RuntimeIDAt(i int) uint32 { return s.rids[s.at(i)] }

func (s *SubChunk) set(i int, rid, net uint32) {
	p := -1
	for k, r := range s.rids {
		if r == rid && s.nets[k] == net {
			p = k
			break
		}
	}
	if p < 0 {
		s.rids = append(s.rids, rid)
		s.nets = append(s.nets, net)
		p = len(s.rids) - 1
	}
	if s.idx == nil {
		if p == 0 {
			return
		}
		s.idx = new([4096]uint16)
	}
	s.idx[i] = uint16(p)
}

func (s *SubChunk) clone() *SubChunk {
	c := &SubChunk{rids: append([]uint32(nil), s.rids...), nets: append([]uint32(nil), s.nets...)}
	if s.idx != nil {
		idx := *s.idx
		c.idx = &idx
	}
	return c
}

type subPos [3]int32

// Terrain is a concurrency-safe block store. Positions that were never loaded read as air (see Loaded).
type Terrain struct {
	// Hashes says whether network block IDs are hashes (BDS's block-network-ids-are-hashes, the
	// default) or dragonfly-style runtime IDs.
	Hashes bool

	mu      sync.RWMutex
	subs    map[subPos]*SubChunk
	unknown map[uint32]int // network IDs that did not resolve, with how often they were seen
}

// New returns an empty Terrain.
func New(hashes bool) *Terrain {
	return &Terrain{Hashes: hashes, subs: map[subPos]*SubChunk{}, unknown: map[uint32]int{}}
}

// Resolve maps a network block ID to a dragonfly runtime ID. Unknown IDs become solid stone.
func (t *Terrain) Resolve(networkID uint32) uint32 {
	rid, _ := t.resolve(networkID)
	return rid
}

func (t *Terrain) resolve(networkID uint32) (uint32, bool) {
	if t.Hashes {
		if rid, ok := Registry().HashToRuntimeID(networkID); ok {
			return rid, true
		}
	} else if _, ok := world.BlockByRuntimeID(networkID); ok {
		return networkID, true
	}
	t.mu.Lock()
	t.unknown[networkID]++
	t.mu.Unlock()
	return unknownRID, false
}

// Unknown returns how many distinct network block IDs could not be resolved.
func (t *Terrain) Unknown() int {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return len(t.unknown)
}

// IsUnknown reports whether the block at pos came from a network ID dragonfly does not know (it reads as stone).
func (t *Terrain) IsUnknown(pos cube.Pos) bool {
	net, ok := t.NetworkID(pos)
	if !ok {
		return false
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	_, unk := t.unknown[net]
	return unk
}

// SetSubChunk stores a decoded sub-chunk at sub-chunk coordinates (x, y, z) (block coordinates >> 4).
func (t *Terrain) SetSubChunk(x, y, z int32, s *SubChunk) {
	t.mu.Lock()
	t.subs[subPos{x, y, z}] = s
	t.mu.Unlock()
}

// SetAir stores an all-air sub-chunk.
func (t *Terrain) SetAir(x, y, z int32) { t.SetSubChunk(x, y, z, Uniform(airRID, airNet)) }

// SetBlock changes one block (an UpdateBlock from the server). networkID is resolved like in sub-chunks.
func (t *Terrain) SetBlock(pos cube.Pos, networkID uint32) {
	rid, _ := t.resolve(networkID)
	sp := subPos{int32(pos[0] >> 4), int32(pos[1] >> 4), int32(pos[2] >> 4)}
	t.mu.Lock()
	defer t.mu.Unlock()
	s := t.subs[sp]
	if s == nil {
		s = Uniform(airRID, airNet)
	} else {
		s = s.clone() // readers may hold the old one
	}
	s.set(index(pos), rid, networkID)
	t.subs[sp] = s
}

func index(pos cube.Pos) int { return (pos[0]&15)<<8 | (pos[2]&15)<<4 | (pos[1] & 15) }

func (t *Terrain) sub(pos cube.Pos) *SubChunk {
	t.mu.RLock()
	s := t.subs[subPos{int32(pos[0] >> 4), int32(pos[1] >> 4), int32(pos[2] >> 4)}]
	t.mu.RUnlock()
	return s
}

// RuntimeID returns the dragonfly runtime ID at pos and whether that sub-chunk was loaded.
func (t *Terrain) RuntimeID(pos cube.Pos) (uint32, bool) {
	s := t.sub(pos)
	if s == nil {
		return airRID, false
	}
	return s.RuntimeIDAt(index(pos)), true
}

// NetworkID returns the block ID the server used for the block at pos (a hash on BDS).
func (t *Terrain) NetworkID(pos cube.Pos) (uint32, bool) {
	s := t.sub(pos)
	if s == nil {
		return 0, false
	}
	return s.nets[s.at(index(pos))], true
}

// Loaded reports whether the sub-chunk holding pos arrived.
func (t *Terrain) Loaded(pos cube.Pos) bool { return t.sub(pos) != nil }

// Block implements world.BlockSource: the block at pos, air where nothing was loaded.
func (t *Terrain) Block(pos cube.Pos) world.Block {
	rid, _ := t.RuntimeID(pos)
	b, ok := world.BlockByRuntimeID(rid)
	if !ok {
		return block.Stone{}
	}
	return b
}

// SubChunks is the number of loaded sub-chunks.
func (t *Terrain) SubChunks() int {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return len(t.subs)
}

// Evict drops every sub-chunk whose chunk is more than radius chunks (Chebyshev distance) from the
// chunk (cx, cz) and returns how many were dropped. The server sends them again when the bot comes back.
func (t *Terrain) Evict(cx, cz, radius int32) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := 0
	for p := range t.subs {
		if abs32(p[0]-cx) > radius || abs32(p[2]-cz) > radius {
			delete(t.subs, p)
			n++
		}
	}
	return n
}

// Clear drops everything (dimension change).
func (t *Terrain) Clear() {
	t.mu.Lock()
	t.subs = map[subPos]*SubChunk{}
	t.mu.Unlock()
}

func abs32(v int32) int32 {
	if v < 0 {
		return -v
	}
	return v
}

// DecodeSubChunk decodes one sub-chunk in network encoding (versions 1, 8 and 9; the layout
// dragonfly's chunk.NetworkDecode reads) and returns its layer 0 and, for version 9, the Y the
// payload says it belongs to.
func (t *Terrain) DecodeSubChunk(payload []byte) (*SubChunk, int8, error) {
	s, y, _, err := t.DecodeSubChunkPrefix(payload)
	return s, y, err
}

// DecodeSubChunkPrefix is DecodeSubChunk for a sub-chunk at the front of a longer buffer (the inline
// sub-chunks of a LevelChunk); it also returns how many bytes the sub-chunk took.
func (t *Terrain) DecodeSubChunkPrefix(payload []byte) (*SubChunk, int8, int, error) {
	s, y, buf, err := t.decode(payload)
	if err != nil {
		return nil, 0, 0, err
	}
	return s, y, len(payload) - buf.Len(), nil
}

func (t *Terrain) decode(payload []byte) (*SubChunk, int8, *bytes.Buffer, error) {
	buf := bytes.NewBuffer(payload)
	ver, err := buf.ReadByte()
	if err != nil {
		return nil, 0, nil, fmt.Errorf("sub-chunk version: %w", err)
	}
	var y int8
	storages := 1
	switch ver {
	case 1:
	case 8, 9:
		n, err := buf.ReadByte()
		if err != nil {
			return nil, 0, nil, fmt.Errorf("storage count: %w", err)
		}
		storages = int(n)
		if ver == 9 {
			b, err := buf.ReadByte()
			if err != nil {
				return nil, 0, nil, fmt.Errorf("sub-chunk y: %w", err)
			}
			y = int8(b)
		}
	default:
		return nil, 0, nil, fmt.Errorf("unknown sub-chunk version %d", ver)
	}
	out := Uniform(airRID, airNet)
	for s := 0; s < storages; s++ {
		indices, palette, err := decodeStorage(buf)
		if err != nil {
			return nil, 0, nil, fmt.Errorf("storage %d: %w", s, err)
		}
		if s != 0 {
			continue // layer 1+ (water in waterlogged blocks) is not tracked
		}
		sc := &SubChunk{rids: make([]uint32, len(palette)), nets: palette}
		for i, id := range palette {
			sc.rids[i], _ = t.resolve(id)
		}
		if indices != nil {
			for i := range indices {
				if int(indices[i]) >= len(palette) {
					return nil, 0, nil, fmt.Errorf("palette index %d out of range (%d entries)", indices[i], len(palette))
				}
			}
			sc.idx = indices
		}
		out = sc
	}
	return out, y, buf, nil
}

// decodeStorage reads one paletted block storage: a header byte (bits per block << 1 | network flag),
// the packed indices and a varint32 palette. indices is nil when every block is palette entry 0.
func decodeStorage(buf *bytes.Buffer) (*[4096]uint16, []uint32, error) {
	header, err := buf.ReadByte()
	if err != nil {
		return nil, nil, err
	}
	bits := int(header >> 1)
	if bits == 0x7f {
		return nil, nil, fmt.Errorf("storage refers to a previous one (biome-only encoding)")
	}
	switch bits {
	case 0, 1, 2, 3, 4, 5, 6, 8, 16:
	default:
		return nil, nil, fmt.Errorf("invalid bits per block %d", bits)
	}
	var indices *[4096]uint16
	if bits > 0 {
		indices = new([4096]uint16)
		perWord := 32 / bits
		words := (4096 + perWord - 1) / perWord
		data := buf.Next(words * 4)
		if len(data) != words*4 {
			return nil, nil, fmt.Errorf("want %d bytes of block data, have %d", words*4, len(data))
		}
		mask := uint32(1)<<bits - 1
		for i := 0; i < 4096; i++ {
			w := i / perWord
			word := uint32(data[w*4]) | uint32(data[w*4+1])<<8 | uint32(data[w*4+2])<<16 | uint32(data[w*4+3])<<24
			indices[i] = uint16(word >> (uint(i%perWord) * uint(bits)) & mask)
		}
	}
	count := int32(1)
	if bits > 0 {
		if err := protocol.Varint32(buf, &count); err != nil {
			return nil, nil, fmt.Errorf("palette size: %w", err)
		}
		if count <= 0 || count > 4096 {
			return nil, nil, fmt.Errorf("invalid palette size %d", count)
		}
	}
	palette := make([]uint32, count)
	for i := range palette {
		var v int32
		if err := protocol.Varint32(buf, &v); err != nil {
			return nil, nil, fmt.Errorf("palette entry: %w", err)
		}
		palette[i] = uint32(v)
	}
	return indices, palette, nil
}
