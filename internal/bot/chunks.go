package bot

import (
	"fmt"

	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"

	"github.com/SuperProgrammingMaster/lodestar/internal/terrain"
)

// subRange is the sub-chunk range of a dimension: overworld blocks -64..319 = sub-chunks -4..19,
// nether 0..127 = 0..7, end 0..255 = 0..15.
func subRange(dim int32) (minSubY, count int) {
	switch dim {
	case 1:
		return 0, 8
	case 2:
		return 0, 16
	}
	return -4, 24
}

func (b *Bot) dimension() int32 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.dim
}

// handleChunk keeps the terrain up to date. BDS sends a LevelChunk with no sub-chunks and a
// SubChunkLimit ("request mode"): the blocks only come after the client asks for them with a
// SubChunkRequest, which a real client does for every chunk it receives.
func (b *Bot) handleChunk(pk packet.Packet) bool {
	switch p := pk.(type) {
	case *packet.LevelChunk:
		dim := b.dimension()
		if p.Dimension != dim {
			return true
		}
		minSubY, subChunks := subRange(dim)
		if limit, ok := p.SubChunkLimit.Value(); ok {
			n := int(limit)
			if n < 0 || n > subChunks {
				n = subChunks // -1 = no limit
			}
			offsets := make([]protocol.SubChunkOffset, n)
			for i := range offsets {
				offsets[i] = protocol.SubChunkOffset{0, int8(i), 0}
			}
			if n > 0 {
				_ = b.conn.WritePacket(&packet.SubChunkRequest{Dimension: dim, Position: protocol.SubChunkPos{p.Position[0], int32(minSubY), p.Position[1]}, Offsets: offsets})
				_ = b.conn.Flush()
			}
			b.chunkExtras(p.Position[0], p.Position[1], p.RawPayload) // biomes and block entities
			return true
		}
		// sub-chunks inline in the payload, bottom up
		data := p.RawPayload
		for i := 0; i < int(p.SubChunkCount); i++ {
			sub, y, n, err := b.decodeInline(data, minSubY+i)
			if err != nil {
				b.record(Event{Kind: KindPacket, Text: fmt.Sprintf("chunk %v: %v", p.Position, err)})
				break
			}
			b.terrain.SetSubChunk(p.Position[0], int32(y), p.Position[1], sub)
			data = data[n:]
		}
		b.chunkExtras(p.Position[0], p.Position[1], data)
		return true
	case *packet.SubChunk:
		if p.Dimension != b.dimension() {
			return true
		}
		for _, e := range p.SubChunkEntries {
			x := p.Position[0] + int32(e.Offset[0])
			y := p.Position[1] + int32(e.Offset[1])
			z := p.Position[2] + int32(e.Offset[2])
			switch e.Result {
			case protocol.SubChunkResultSuccessAllAir:
				b.terrain.SetAir(x, y, z)
			case protocol.SubChunkResultSuccess:
				raw, _ := e.RawPayload.Value()
				sub, _, used, err := b.terrain.DecodeSubChunkPrefix(raw)
				if err != nil {
					b.record(Event{Kind: KindPacket, Text: fmt.Sprintf("sub-chunk %d %d %d: %v", x, y, z, err)})
					continue
				}
				b.terrain.SetSubChunk(x, y, z, sub)
				b.blockEntities(raw[used:])
			}
		}
		return true
	case *packet.UpdateBlock:
		if p.Layer == 0 {
			pos := cube.Pos{int(p.Position[0]), int(p.Position[1]), int(p.Position[2])}
			old, _ := b.terrain.RuntimeID(pos)
			b.terrain.SetBlock(pos, p.NewBlockRuntimeID)
			now, _ := b.terrain.RuntimeID(pos)
			b.blockChanged(pos, old, now)
		}
		return true
	case *packet.UpdateSubChunkBlocks:
		for _, e := range p.Blocks {
			pos := cube.Pos{int(e.BlockPos[0]), int(e.BlockPos[1]), int(e.BlockPos[2])}
			old, _ := b.terrain.RuntimeID(pos)
			b.terrain.SetBlock(pos, e.BlockRuntimeID)
			now, _ := b.terrain.RuntimeID(pos)
			b.blockChanged(pos, old, now)
		}
		return true
	}
	return false
}

// decodeInline decodes one sub-chunk from the front of an inline LevelChunk payload and returns how
// many bytes it used. The decoder works on a copy, so the length is found by decoding prefixes.
func (b *Bot) decodeInline(data []byte, fallbackY int) (*terrain.SubChunk, int, int, error) {
	sub, y, used, err := b.terrain.DecodeSubChunkPrefix(data)
	if err != nil {
		return nil, 0, 0, err
	}
	if data[0] != 9 {
		y = int8(fallbackY)
	}
	return sub, int(y), used, nil
}
