package gateway

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lactyy2/pia"
)

func testInfo() WorldInfo {
	return WorldInfo{
		HostName: "TheCuteCatBot", OwnerXUID: "2535400000000001", WorldName: "The Cute Cat", Version: "1.26.66", Protocol: 2225,
		MaxPlayers: 10, Players: 3, BasePlayers: 1, Setting: pia.BroadcastSettingFriendsOfFriends,
		NetherNet: 18446744073709551, PmsgID: uuid.NewString(),
	}
}

// The session properties must decode with the joining side's reader (pia is what the client project and vanilla-compatible tools use)
// into a world that offers a usable NetherNet connection and the nonce for the joiner.
func TestCustomPropertiesAreJoinable(t *testing.T) {
	info := testInfo()
	raw, err := info.CustomProperties(map[string]string{"2535400000000042": "8acf212df03d71f1"})
	if err != nil {
		t.Fatal(err)
	}
	var w pia.World
	if err := json.Unmarshal(raw, &w); err != nil {
		t.Fatalf("decode: %v\n%s", err, raw)
	}
	conn, err := w.Connection()
	if err != nil {
		t.Fatalf("no usable connection: %v\n%s", err, raw)
	}
	if conn.Type != pia.ConnectionTypeSignalingOverJSONRPC || string(conn.NetherNetID) != "18446744073709551" || conn.PlayerMessagingID.String() != info.PmsgID {
		t.Fatalf("connection = %+v", conn)
	}
	if w.Nonces["2535400000000042"] != "8acf212df03d71f1" {
		t.Fatalf("nonces = %v", w.Nonces)
	}
	if w.WorldName != "The Cute Cat" || w.HostName != "TheCuteCatBot" || w.OwnerID != info.OwnerXUID || w.Protocol != 2225 || w.Version != "1.26.66" {
		t.Fatalf("world = %+v", w)
	}
	if w.MemberCount != 3 || w.MaxMemberCount != 10 || w.BroadcastSetting != pia.BroadcastSettingFriendsOfFriends || w.TransportLayer != pia.TransportLayerNetherNet {
		t.Fatalf("world = %+v", w)
	}
	// the NetherNet id is a JSON number, as vanilla hosts write it
	if !strings.Contains(string(raw), `"NetherNetId":18446744073709551`) {
		t.Fatalf("NetherNetId is not a number: %s", raw)
	}
}

func TestInviteOnlyJoinability(t *testing.T) {
	info := testInfo()
	info.Setting = pia.BroadcastSettingInviteOnly
	raw, err := info.CustomProperties(nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"Joinability":"invite_only"`) || !strings.Contains(string(raw), `"nonces":{}`) {
		t.Fatalf("%s", raw)
	}
}

func TestNonceShape(t *testing.T) {
	a, b := newNonce(), newNonce()
	if len(a) != 16 || a == b {
		t.Fatalf("nonces %q %q", a, b)
	}
}

// A world that reports 0 players is hidden by 1.21.70+ clients, and a full one cannot be joined (MCXboxBroadcast issue #202).
func TestPlayerCountsAlwaysShowAndLeaveRoom(t *testing.T) {
	for _, c := range []struct{ players, max, base, wantCount, wantMax int }{
		{0, 10, 0, 1, 10}, {3, 10, 0, 3, 10}, {10, 10, 0, 10, 16}, {0, 0, 0, 1, 6},
		{0, 12, 10, 10, 12}, {3, 12, 10, 10, 12}, {5, 12, 10, 10, 12}, {6, 12, 10, 10, 12}, {7, 12, 10, 10, 13},
		{11, 12, 10, 11, 17}, {12, 12, 10, 12, 18}, {25, 12, 10, 25, 31}, {28, 12, 10, 28, 34},
	} {
		info := testInfo()
		info.Players, info.MaxPlayers, info.BasePlayers = c.players, c.max, c.base
		raw, err := info.CustomProperties(nil)
		if err != nil {
			t.Fatal(err)
		}
		var w pia.World
		if err := json.Unmarshal(raw, &w); err != nil {
			t.Fatal(err)
		}
		if w.MemberCount != c.wantCount || w.MaxMemberCount != c.wantMax {
			t.Fatalf("players %d/%d base %d: got %d/%d, want %d/%d", c.players, c.max, c.base, w.MemberCount, w.MaxMemberCount, c.wantCount, c.wantMax)
		}
	}
}
