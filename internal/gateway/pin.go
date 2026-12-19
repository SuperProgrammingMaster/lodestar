package gateway

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/sandertv/gophertunnel/minecraft/protocol/login"
)

// pinnedIDs remembers, for every Xbox account (XUID) that joined, the ids the gateway showed BDS the first time.
//
// BDS (online-mode=false) cannot verify anybody: it finds a returning player by the ids in the login (SelfSignedId, PlatformOfflineId), which
// the CLIENT chooses. A client whose id changes (game reinstalled, app data cleared, another device, a family tablet shared by two accounts) is
// a brand-new player with an empty record. The gateway does verify the account, so the account decides: from the first visit on, BDS always sees
// the same ids for the same XUID, whatever the client sends. A first visit shows what the client sent (so an existing record is still found).
type pinnedIDs struct {
	mu      sync.Mutex
	path    string // "" = memory only (tests)
	log     *slog.Logger
	entries map[string]*pinEntry // xuid -> entry
	owner   map[string]string    // a pinned id -> the xuid that owns it
}

type pinEntry struct {
	Name    string `json:"name"`
	Self    string `json:"self"`
	Offline string `json:"offline,omitempty"`
	First   string `json:"first"`
	Last    string `json:"last"`
	Joins   int    `json:"joins"`
	// Days counts the days with a join (a reconnect on the same day is no new day): the number of visits, for the friend list upkeep (prune.go).
	Days int `json:"days,omitempty"`
	// Others are client ids seen later that differ from the pinned ones (each listed once): proof that a client's ids do change.
	Others []string `json:"others,omitempty"`
}

func newPinnedIDs(path string, log *slog.Logger) *pinnedIDs {
	p := &pinnedIDs{path: path, log: log, entries: map[string]*pinEntry{}, owner: map[string]string{}}
	if path == "" {
		return p
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Error("read the pinned ids", "error", err)
		}
		return p
	}
	if err := json.Unmarshal(raw, &p.entries); err != nil {
		// never overwrite a file that cannot be read: keep it aside and start empty
		log.Error("the pinned ids file is unreadable, keeping a copy", "error", err)
		_ = os.WriteFile(path+".bad", raw, 0o600)
		p.entries = map[string]*pinEntry{}
	}
	for xuid, e := range p.entries {
		p.claim(xuid, e)
	}
	return p
}

func (p *pinnedIDs) claim(xuid string, e *pinEntry) {
	if e.Self != "" {
		p.owner["self:"+e.Self] = xuid
	}
	if e.Offline != "" {
		p.owner["offline:"+e.Offline] = xuid
	}
}

// apply returns the client data BDS gets for this login: `bdsClientData` (no PlatformOnlineId, a usable SelfSignedId) with the ids pinned to the account.
func (p *pinnedIDs) apply(id login.IdentityData, cd login.ClientData) login.ClientData {
	out := bdsClientData(id, cd)
	if id.XUID == "" {
		return out // nothing to pin to
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now().Format(time.RFC3339)
	e := p.entries[id.XUID]
	if e == nil {
		// first visit: the ids of the client, unless another account already owns them (a shared device): then this account gets its own
		if o := p.owner["self:"+out.SelfSignedID]; o != "" && o != id.XUID {
			p.log.Warn("another account already owns this client id, giving this account its own", "player", id.DisplayName, "xuid", id.XUID, "owner", o)
			out.SelfSignedID = uuid.NewSHA1(uuid.NameSpaceOID, []byte("tcc/"+id.XUID+"/"+id.Identity)).String()
		}
		if o := p.owner["offline:"+out.PlatformOfflineID]; out.PlatformOfflineID != "" && o != "" && o != id.XUID {
			out.PlatformOfflineID = ""
		}
		e = &pinEntry{Name: id.DisplayName, Self: out.SelfSignedID, Offline: out.PlatformOfflineID, First: now}
		p.entries[id.XUID] = e
		p.claim(id.XUID, e)
	} else {
		if out.SelfSignedID != e.Self || out.PlatformOfflineID != e.Offline {
			seen := "self=" + out.SelfSignedID + " offline=" + out.PlatformOfflineID
			p.log.Warn("the client's ids differ from the pinned ones, the pinned ones are used", "player", id.DisplayName, "xuid", id.XUID, "client", seen)
			if !contains(e.Others, seen) && len(e.Others) < 20 {
				e.Others = append(e.Others, seen)
			}
		}
		out.SelfSignedID, out.PlatformOfflineID = e.Self, e.Offline
		e.Name = id.DisplayName
	}
	e.countDay(time.Now())
	e.Last = now
	e.Joins++
	p.save()
	return out
}

// countDay adds the day of this join to Days. Entries from before Days was recorded start from what first and last show: one day, or two when they differ.
func (e *pinEntry) countDay(now time.Time) {
	last, err := time.Parse(time.RFC3339, e.Last)
	if err != nil {
		e.Days = max(e.Days, 1)
		return
	}
	if e.Days == 0 {
		e.Days = 1
		if first, err := time.Parse(time.RFC3339, e.First); err == nil && !sameDay(first, last) {
			e.Days = 2
		}
	}
	if !sameDay(last, now) {
		e.Days++
	}
}

// sameDay compares the calendar days in the zone of the first time.
func sameDay(a, b time.Time) bool {
	y1, m1, d1 := a.Date()
	y2, m2, d2 := b.In(a.Location()).Date()
	return y1 == y2 && m1 == m2 && d1 == d2
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// save writes the file next to the old one and renames it, so a crash never leaves half a file.
func (p *pinnedIDs) save() {
	if p.path == "" {
		return
	}
	raw, err := json.MarshalIndent(p.entries, "", "  ")
	if err != nil {
		p.log.Error("encode the pinned ids", "error", err)
		return
	}
	if err := os.MkdirAll(filepath.Dir(p.path), 0o755); err != nil {
		p.log.Error("create the pinned ids directory", "error", err)
		return
	}
	tmp := p.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		p.log.Error("write the pinned ids", "error", err)
		return
	}
	if err := os.Rename(tmp, p.path); err != nil {
		p.log.Error("replace the pinned ids", "error", err)
	}
}
