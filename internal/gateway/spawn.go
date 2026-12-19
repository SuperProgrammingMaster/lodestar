package gateway

import (
	"bytes"
	"errors"

	"github.com/google/uuid"
	"github.com/sandertv/gophertunnel/minecraft"
	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// finishLoading tells BDS that the player's loading screen is over, right after the relay's own spawn on BDS.
//
// Measured 2026-10-24 (BDS 1.26.52): until BDS gets ServerBoundLoadingScreen{End} it puts a LoadingScreen ability layer (type 5: build, mine,
// doors, containers and both attacks off) into every UpdateAbilities it sends, and when the End comes it removes the layer WITHOUT sending a
// new UpdateAbilities. Through the relay the client's End reached BDS only after the client's whole spawn handshake (seconds later), so every
// ability change in between (the op the scripts give admins 1-6 s after the join) left the client with that layer for good: it could use
// commands and teleport, but not drop items, break or place blocks. gophertunnel already finishes the rest of the spawn on BDS by itself
// (its own SetLocalPlayerAsInitialised, the client's one is consumed), so the loading screen is finished the same way.
// The client's own initial Start/End must then be dropped (see initialLoading): a second Start makes BDS disconnect the player.
func finishLoading(srv *minecraft.Conn) error {
	if err := srv.WritePacket(&packet.ServerBoundLoadingScreen{Type: packet.LoadingScreenTypeStart}); err != nil {
		return err
	}
	if err := srv.WritePacket(&packet.ServerBoundLoadingScreen{Type: packet.LoadingScreenTypeEnd}); err != nil {
		return err
	}
	return srv.Flush()
}

// initialLoading drops the client's ServerBoundLoadingScreen packets of the first spawn (finishLoading already sent them to BDS) and lets
// every later one through (a dimension change has its own loading screen).
type initialLoading struct{ done bool }

// drop reports whether the raw client packet b is to be dropped.
func (s *initialLoading) drop(b []byte) bool {
	if s.done {
		return false
	}
	var pk packet.ServerBoundLoadingScreen
	if !decodeRaw(b, packet.IDServerBoundLoadingScreen, &pk) {
		return false
	}
	if pk.Type == packet.LoadingScreenTypeEnd {
		s.done = true
	}
	return true
}

// fillXUIDs fills in the XUIDs BDS leaves empty in a PlayerList packet. BDS (online-mode=false) never learns a relayed player's XUID (it ignores the one
// in a login that Microsoft did not sign, measured 2026-10-26 with every way gophertunnel can write it: `Player connected: <name>, xuid: ` stays empty), so
// the client showed no Xbox profile for anybody. xuidOf returns "" for an unknown player (not relayed by this gateway). The packet is returned only when
// something was filled in; err is set when the bytes are a PlayerList that could not be decoded (they are passed on unchanged, without XUIDs).
func fillXUIDs(b []byte, xuidOf func(uuid.UUID) string) (pk *packet.PlayerList, changed bool, err error) {
	buf := bytes.NewBuffer(b)
	var h packet.Header
	if h.Read(buf) != nil || h.PacketID != packet.IDPlayerList {
		return nil, false, nil
	}
	var list packet.PlayerList
	if !decodeRaw(b, packet.IDPlayerList, &list) {
		return nil, false, errors.New("the PlayerList packet does not decode exactly")
	}
	for i := range list.Entries {
		e := &list.Entries[i]
		if e.ActionType != protocol.PlayerListActionAdd || e.XUID != "" {
			continue
		}
		if x := xuidOf(e.UUID); x != "" {
			e.XUID = x
			changed = true
		}
	}
	return &list, changed, nil
}

// FillXUIDs is fillXUIDs for the end-to-end tests, which play the relay against a real BDS.
func FillXUIDs(b []byte, xuidOf func(uuid.UUID) string) (*packet.PlayerList, bool, error) {
	return fillXUIDs(b, xuidOf)
}

// decodeRaw decodes the raw packet b (header and payload, as ReadBytes returns it) into pk when it has the given id. A packet that does not
// decode exactly is reported as not decoded, so the caller passes the original bytes on.
func decodeRaw(b []byte, id uint32, pk packet.Packet) (ok bool) {
	buf := bytes.NewBuffer(b)
	var h packet.Header
	if err := h.Read(buf); err != nil || h.PacketID != id {
		return false
	}
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	pk.Marshal(protocol.NewReader(buf, 0, false))
	return buf.Len() == 0
}
