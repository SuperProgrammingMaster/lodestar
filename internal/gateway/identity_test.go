package gateway

import (
	"testing"

	"github.com/google/uuid"
	"github.com/sandertv/gophertunnel/minecraft/protocol/login"
)

func TestBDSClientDataDropsPlatformOnlineID(t *testing.T) {
	id := login.IdentityData{XUID: "2535400000000001", Identity: "11111111-2222-3333-4444-555555555555", DisplayName: "Mochi"}
	cd := login.ClientData{PlatformOnlineID: "14833418097368085361", PlatformOfflineID: "99999999-8888-3777-8666-555555555555", SelfSignedID: "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"}
	got := bdsClientData(id, cd)
	if got.PlatformOnlineID != "" {
		t.Fatalf("PlatformOnlineID must not reach BDS (a changing value makes BDS see a new player), got %q", got.PlatformOnlineID)
	}
	if got.SelfSignedID != cd.SelfSignedID || got.PlatformOfflineID != cd.PlatformOfflineID {
		t.Fatal("the stable ids must be passed on unchanged so existing records are still found")
	}
}

func TestBDSClientDataSelfSignedIDIsStable(t *testing.T) {
	id := login.IdentityData{XUID: "2535400000000001", Identity: "11111111-2222-3333-4444-555555555555"}
	a := bdsClientData(id, login.ClientData{})
	b := bdsClientData(id, login.ClientData{SelfSignedID: "not a uuid"})
	if _, err := uuid.Parse(a.SelfSignedID); err != nil {
		t.Fatalf("derived id is not a UUID: %v", err)
	}
	if a.SelfSignedID != b.SelfSignedID {
		t.Fatal("the derived id must be the same on every join of the same account")
	}
	other := bdsClientData(login.IdentityData{XUID: "2535400000000002", Identity: id.Identity}, login.ClientData{})
	if other.SelfSignedID == a.SelfSignedID {
		t.Fatal("different accounts must get different ids")
	}
}
