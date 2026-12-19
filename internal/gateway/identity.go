package gateway

import (
	"time"

	"github.com/google/uuid"
	"github.com/sandertv/gophertunnel/minecraft"
	"github.com/sandertv/gophertunnel/minecraft/protocol/login"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// bdsClientData is the client data the gateway shows BDS for a player it relays.
//
// BDS (online-mode=false) recognises a returning player by the ids in the login: a PlatformOnlineId that differs from the stored one makes it a
// NEW player with an empty record, even when everything else is the same (measured 2026-10-09 against BDS 1.26.52.3: changing only that field
// lost the player's data, changing the others did not). The scripts keep the wallet, stats and progress in that record, so a client whose
// PlatformOnlineId changes between visits lost its coins and cosmetics on every rejoin. The field is therefore not passed on; the stable ids
// of the verified login (Identity, SelfSignedId, PlatformOfflineId) decide, and any one of them is enough for BDS to find the record again.
func bdsClientData(id login.IdentityData, cd login.ClientData) login.ClientData {
	cd.PlatformOnlineID = ""
	if _, err := uuid.Parse(cd.SelfSignedID); err != nil {
		// gophertunnel would invent a random one per connection: derive it from the verified account instead
		cd.SelfSignedID = uuid.NewSHA1(uuid.NameSpaceOID, []byte("tcc/"+id.XUID+"/"+id.Identity)).String()
	}
	return cd
}

// closeServer ends the relay's connection to BDS the way a client leaves: with a Disconnect packet. Closing the socket alone leaves the player
// in BDS for about 10 s, during which a rejoin with the same identity is refused, and its data is saved late.
func closeServer(srv *minecraft.Conn) {
	_ = srv.WritePacket(&packet.Disconnect{HideDisconnectionScreen: true})
	// give the packet a moment to leave before the socket goes away
	time.Sleep(50 * time.Millisecond)
	_ = srv.Close()
}
