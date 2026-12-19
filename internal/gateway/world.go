package gateway

import (
	"encoding/json"
	"strconv"

	"github.com/lactyy2/pia"
)

// WorldInfo is what the friends tab shows and what the joining client reads from the session's custom properties.
type WorldInfo struct {
	HostName   string // gamertag of the account, shown below the world name
	OwnerXUID  string
	WorldName  string
	Version    string // game version, e.g. 1.26.66
	Protocol   int    // clients with another protocol are refused before they send a packet
	MaxPlayers int
	Players    int
	// BasePlayers is the lowest player count the friends list shows (an empty world is listed as BasePlayers/MaxPlayers).
	BasePlayers int
	Setting     pia.BroadcastSetting
	NetherNet   uint64 // network id our signaling connection listens on
	PmsgID      string // player messaging id of that connection
}

type connectionJSON struct {
	ConnectionType int         `json:"ConnectionType"`
	HostIPAddress  string      `json:"HostIpAddress"`
	HostPort       int         `json:"HostPort"`
	NetherNetID    json.Number `json:"NetherNetId"`
	PmsgID         string      `json:"PmsgId"`
	RakNetGUID     string      `json:"RakNetGUID"`
}

// worldJSON follows the key spelling of a vanilla host's session (see pia.World): some keys are camelCase, some PascalCase.
type worldJSON struct {
	Joinability             string            `json:"Joinability"`
	HostName                string            `json:"hostName"`
	OwnerID                 string            `json:"ownerId"`
	RakNetGUID              string            `json:"rakNetGUID"`
	Version                 string            `json:"version"`
	LevelID                 string            `json:"levelId"`
	WorldName               string            `json:"worldName"`
	WorldType               string            `json:"worldType"`
	Protocol                int               `json:"protocol"`
	MemberCount             int               `json:"MemberCount"`
	MaxMemberCount          int               `json:"MaxMemberCount"`
	BroadcastSetting        int               `json:"BroadcastSetting"`
	LanGame                 bool              `json:"LanGame"`
	IsEditorWorld           bool              `json:"isEditorWorld"`
	IsHardcore              bool              `json:"isHardcore"`
	TransportLayer          int               `json:"TransportLayer"`
	OnlineCrossPlatformGame bool              `json:"OnlineCrossPlatformGame"`
	CrossPlayDisabled       bool              `json:"CrossPlayDisabled"`
	TitleID                 int               `json:"TitleId"`
	SupportedConnections    []connectionJSON  `json:"SupportedConnections"`
	Nonces                  map[string]string `json:"nonces"`
}

// listHeadroom is how many free places the friends list shows at least, once the world has more players than the configured display maximum.
const listHeadroom = 6

// levelID is what MCXboxBroadcast writes for `levelId` (a fixed name works; the client does not parse it).
const levelID = "level"

// CustomProperties encodes the session's custom properties. nonces maps the XUID of every player that joined the session to the nonce the
// host issued for them (joiners copy it into their login data, see handshake in host.go).
func (w WorldInfo) CustomProperties(nonces map[string]string) (json.RawMessage, error) {
	joinability := pia.JoinabilityFriends
	if w.Setting == pia.BroadcastSettingInviteOnly {
		joinability = pia.JoinabilityInviteOnly
	}
	if nonces == nil {
		nonces = map[string]string{} // vanilla hosts always write the key, even when empty
	}
	// Clients since 1.21.70 hide a world (or its join button) from the friends list while it reports 0 players, and a full world cannot be
	// joined: report at least one player and always leave room (MCXboxBroadcast issue #202).
	count := w.Players
	if count < w.BasePlayers {
		count = w.BasePlayers
	}
	if count < 1 {
		count = 1
	}
	// The published maximum always stays well above the real count. With only one free place, anything that makes the client's view of the
	// session fuller than our count (a push that is still on its way, players who are still joining and not counted yet, members of the Xbox
	// session that vanished without leaving) shows the world as full to the next joiner: reported 2026-10-31 at about 25 players.
	max := w.MaxPlayers
	if max < w.Players+listHeadroom {
		max = w.Players + listHeadroom
	}
	if max <= count {
		max = count + 1
	}
	return json.Marshal(worldJSON{
		Joinability:      joinability,
		HostName:         w.HostName,
		OwnerID:          w.OwnerXUID,
		Version:          w.Version,
		LevelID:          levelID,
		WorldName:        w.WorldName,
		WorldType:        "Survival", // shown under the world name in the friends tab
		Protocol:         w.Protocol,
		MemberCount:      count,
		MaxMemberCount:   max,
		BroadcastSetting: int(w.Setting),
		LanGame:          false, // as MCXboxBroadcast (a LAN game is announced on the local network, not through the friends list)
		TransportLayer:   pia.TransportLayerNetherNet,
		// both cross-play flags must say "open": a console friend must be able to see the world, too
		OnlineCrossPlatformGame: true,
		SupportedConnections: []connectionJSON{{
			ConnectionType: pia.ConnectionTypeSignalingOverJSONRPC,
			NetherNetID:    json.Number(strconv.FormatUint(w.NetherNet, 10)),
			PmsgID:         w.PmsgID,
		}},
		Nonces: nonces,
	})
}
