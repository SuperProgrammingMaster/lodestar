package gateway

import (
	"bytes"
	"testing"

	"github.com/google/uuid"
	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

func encodeRaw(t *testing.T, pk packet.Packet) []byte {
	t.Helper()
	buf := new(bytes.Buffer)
	h := packet.Header{PacketID: pk.ID()}
	if err := h.Write(buf); err != nil {
		t.Fatal(err)
	}
	pk.Marshal(protocol.NewWriter(buf, 0))
	return buf.Bytes()
}

func TestInitialLoadingDropsOnlyTheFirstSpawn(t *testing.T) {
	start := encodeRaw(t, &packet.ServerBoundLoadingScreen{Type: packet.LoadingScreenTypeStart})
	end := encodeRaw(t, &packet.ServerBoundLoadingScreen{Type: packet.LoadingScreenTypeEnd})
	other := encodeRaw(t, &packet.Text{TextType: packet.TextTypeChat, Message: "hi"})
	var s initialLoading
	for i, c := range []struct {
		b    []byte
		drop bool
	}{
		{other, false}, {start, true}, {other, false}, {end, true},
		// a later loading screen (dimension change) goes through
		{start, false}, {end, false},
	} {
		if got := s.drop(c.b); got != c.drop {
			t.Fatalf("packet %d: drop=%v, want %v", i, got, c.drop)
		}
	}
}

func TestWithXUIDs(t *testing.T) {
	known, stranger := uuid.New(), uuid.New()
	pk := &packet.PlayerList{Entries: []protocol.PlayerListEntry{
		{ActionType: protocol.PlayerListActionAdd, UUID: known, Username: "a", EntityUniqueID: 1},
		{ActionType: protocol.PlayerListActionAdd, UUID: stranger, Username: "b", EntityUniqueID: 2},
	}}
	lookup := func(id uuid.UUID) string {
		if id == known {
			return "2535400000000001"
		}
		return ""
	}
	out, ok, err := fillXUIDs(encodeRaw(t, pk), lookup)
	if err != nil || !ok {
		t.Fatal("nothing filled in")
	}
	if out.Entries[0].XUID != "2535400000000001" || out.Entries[1].XUID != "" || out.Entries[0].Username != "a" {
		t.Fatalf("entries: %+v", out.Entries)
	}
	// removals carry no XUID and nothing to fill
	rm := &packet.PlayerList{Entries: []protocol.PlayerListEntry{{ActionType: protocol.PlayerListActionRemove, UUID: known}}}
	if _, ok, _ := fillXUIDs(encodeRaw(t, rm), lookup); ok {
		t.Fatal("a removal was rewritten")
	}
	if _, ok, err := fillXUIDs(encodeRaw(t, &packet.Text{Message: "x"}), lookup); ok || err != nil {
		t.Fatalf("another packet was rewritten or reported: ok=%v err=%v", ok, err)
	}
	// a PlayerList that does not decode exactly is reported (the caller logs it) and passed on unchanged
	broken := append(encodeRaw(t, pk), 0xff)
	if _, ok, err := fillXUIDs(broken, lookup); ok || err == nil {
		t.Fatalf("a broken PlayerList: ok=%v err=%v", ok, err)
	}
}

// The newcomer is announced to the players that are in while it is still joining: its XUID must be in the book from before BDS is dialled.
func TestXUIDBookRejoinKeepsTheNewEntry(t *testing.T) {
	b := newXUIDBook()
	id := uuid.New()
	old := b.claim(id.String(), "111")
	if got := b.lookup(id); got != "111" {
		t.Fatalf("lookup = %q", got)
	}
	// the player comes back before the old relay has let go
	fresh := b.claim(id.String(), "111")
	old.release()
	if got := b.lookup(id); got != "111" {
		t.Fatalf("the old relay's release removed the new entry: %q", got)
	}
	fresh.release()
	if got := b.lookup(id); got != "" {
		t.Fatalf("still known after the last release: %q", got)
	}
	var none *xuidClaim
	none.release() // a guest has no claim and releases nothing
	if c := b.claim("not-a-uuid", "222"); c != nil {
		t.Fatal("a claim for an identity that is not a UUID")
	}
	if c := b.claim(id.String(), ""); c != nil {
		t.Fatal("a claim without an XUID")
	}
}
