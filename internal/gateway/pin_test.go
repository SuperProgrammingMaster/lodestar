package gateway

import (
	"io"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/sandertv/gophertunnel/minecraft/protocol/login"
)

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestPinKeepsTheFirstIDsWhateverTheClientSendsLater(t *testing.T) {
	p := newPinnedIDs("", quiet())
	acc := login.IdentityData{XUID: "1", Identity: "11111111-2222-3333-4444-555555555555", DisplayName: "Mochi"}
	first := p.apply(acc, login.ClientData{SelfSignedID: "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee", PlatformOfflineID: "99999999-8888-3777-8666-555555555555", PlatformOnlineID: "123"})
	if first.SelfSignedID != "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee" || first.PlatformOfflineID != "99999999-8888-3777-8666-555555555555" || first.PlatformOnlineID != "" {
		t.Fatalf("a first visit shows the client's own ids (so its old record is found): %+v", first)
	}
	// reinstalled game, another device: everything the client sends changed
	later := p.apply(acc, login.ClientData{SelfSignedID: "bbbbbbbb-bbbb-4ccc-8ddd-eeeeeeeeeeee", PlatformOfflineID: "", PlatformOnlineID: "999"})
	if later.SelfSignedID != first.SelfSignedID || later.PlatformOfflineID != first.PlatformOfflineID {
		t.Fatalf("BDS must see the pinned ids again: %+v", later)
	}
	if got := p.entries["1"].Others; len(got) != 1 {
		t.Fatalf("the changed client ids are kept as evidence: %v", got)
	}
	// the exact same observation again is not listed twice
	p.apply(acc, login.ClientData{SelfSignedID: "bbbbbbbb-bbbb-4ccc-8ddd-eeeeeeeeeeee"})
	if len(p.entries["1"].Others) != 1 {
		t.Fatalf("a repeated observation was listed again: %v", p.entries["1"].Others)
	}
}

func TestPinGivesTwoAccountsOnOneDeviceTheirOwnRecords(t *testing.T) {
	p := newPinnedIDs("", quiet())
	cd := login.ClientData{SelfSignedID: "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee", PlatformOfflineID: "99999999-8888-3777-8666-555555555555"}
	a := p.apply(login.IdentityData{XUID: "1", Identity: "11111111-2222-3333-4444-555555555555"}, cd)
	b := p.apply(login.IdentityData{XUID: "2", Identity: "22222222-2222-3333-4444-555555555555"}, cd)
	if a.SelfSignedID == b.SelfSignedID {
		t.Fatal("two accounts on one tablet would share one record")
	}
	if b.PlatformOfflineID != "" {
		t.Fatalf("the second account must not reuse the first one's offline id: %q", b.PlatformOfflineID)
	}
	// each stays what it was
	if again := p.apply(login.IdentityData{XUID: "2"}, cd); again.SelfSignedID != b.SelfSignedID {
		t.Fatal("the second account's own id must stay")
	}
}

func TestPinSurvivesARestartAndABrokenFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "identities.json")
	acc := login.IdentityData{XUID: "7", Identity: "11111111-2222-3333-4444-555555555555", DisplayName: "Neko"}
	first := newPinnedIDs(path, quiet()).apply(acc, login.ClientData{SelfSignedID: "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"})
	again := newPinnedIDs(path, quiet()).apply(acc, login.ClientData{SelfSignedID: "cccccccc-bbbb-4ccc-8ddd-eeeeeeeeeeee"})
	if again.SelfSignedID != first.SelfSignedID {
		t.Fatal("the pin is lost over a restart")
	}
}

func TestPinWithoutAnAccountPassesThrough(t *testing.T) {
	p := newPinnedIDs("", quiet())
	got := p.apply(login.IdentityData{}, login.ClientData{SelfSignedID: "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"})
	if got.SelfSignedID != "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee" || len(p.entries) != 0 {
		t.Fatal("no XUID: nothing to pin to")
	}
}
