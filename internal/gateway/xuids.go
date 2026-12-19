package gateway

import (
	"sync"

	"github.com/google/uuid"
)

// xuidBook remembers the XUID of every player this gateway relays, by the identity UUID BDS uses for them (the PlayerList packets BDS sends name a player
// by that UUID and carry no XUID, see fillXUIDs).
//
// The entry exists from before BDS is dialled until the relay ends. It used to be written only after the player's whole spawn handshake, but BDS tells
// the players that are already in about a newcomer while the newcomer is still joining: they got the announcement without an XUID, so the newcomer had
// no Xbox profile for them, while the newcomer saw everybody who had been there before (reported 2026-10-26: "some players' profiles work, some do
// not" - exactly the pairs where one had joined after the other).
type xuidBook struct {
	mu      sync.Mutex
	entries map[uuid.UUID]*xuidClaim
}

// xuidClaim is one relay's entry. A rejoin claims the same identity again before the old relay has let go: the old relay's release must then leave the
// new entry alone.
type xuidClaim struct {
	book     *xuidBook
	identity uuid.UUID
	xuid     string
}

func newXUIDBook() *xuidBook { return &xuidBook{entries: map[uuid.UUID]*xuidClaim{}} }

// claim records the XUID of the player with this identity UUID string. It returns nil when there is nothing to record (a guest without an XUID, an
// identity that is not a UUID); a nil claim is safe to release.
func (b *xuidBook) claim(identity, xuid string) *xuidClaim {
	id, err := uuid.Parse(identity)
	if err != nil || xuid == "" {
		return nil
	}
	c := &xuidClaim{book: b, identity: id, xuid: xuid}
	b.mu.Lock()
	b.entries[id] = c
	b.mu.Unlock()
	return c
}

// release removes the entry, unless a newer claim replaced it.
func (c *xuidClaim) release() {
	if c == nil {
		return
	}
	c.book.mu.Lock()
	defer c.book.mu.Unlock()
	if c.book.entries[c.identity] == c {
		delete(c.book.entries, c.identity)
	}
}

// lookup returns the XUID of a relayed player, "" for anybody else.
func (b *xuidBook) lookup(identity uuid.UUID) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if c := b.entries[identity]; c != nil {
		return c.xuid
	}
	return ""
}
