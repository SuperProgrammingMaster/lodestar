package bot

import (
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// The packet-level API: every packet the bot receives (and every packet it sends, except the 20-per-second
// PlayerAuthInput) is kept in a ring buffer the API can read, filtered by type; and a program may send
// packets it builds itself, except the ones that would let it cheat (blockedRaw).

// PacketRecord is one packet in the log.
type PacketRecord struct {
	Seq  int64           `json:"seq"`
	At   time.Time       `json:"at"`
	Dir  string          `json:"dir"` // "in" from the server, "out" to the server
	Type string          `json:"type"`
	Data json.RawMessage `json:"data,omitempty"`
	pk   packet.Packet
}

// noisy packets are kept out of the log unless asked for by name (they arrive many times a second).
var noisy = map[string]bool{
	"LevelChunk": true, "SubChunk": true, "MoveActorDelta": true, "MoveActorAbsolute": true, "SetActorData": true,
	"SetActorMotion": true, "NetworkChunkPublisherUpdate": true, "UpdateAttributes": true, "LevelEvent": true,
	"SubChunkRequest": true, "PlayerAuthInput": true, "MovePlayer": true, "UpdateBlock": true, "LevelSoundEvent": true,
	"BiomeDefinitionList": true, "AvailableActorIdentifiers": true, "CraftingData": true, "CreativeContent": true,
	"ItemRegistry": true, "NetworkStackLatency": true, "Animate": true, "CurrentStructureFeature": true,
}

type packetLog struct {
	mu   sync.Mutex
	buf  []PacketRecord
	next int
	full bool
	seq  int64
	keep map[string]bool // noisy types the API asked to keep anyway
}

func newPacketLog(n int) *packetLog {
	return &packetLog{buf: make([]PacketRecord, n), keep: map[string]bool{}}
}

func packetName(pk packet.Packet) string {
	t := reflect.TypeOf(pk)
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return t.Name()
}

func (l *packetLog) add(dir string, pk packet.Packet) {
	name := packetName(pk)
	l.mu.Lock()
	defer l.mu.Unlock()
	if noisy[name] && !l.keep[name] {
		return
	}
	l.seq++
	l.buf[l.next] = PacketRecord{Seq: l.seq, At: time.Now(), Dir: dir, Type: name, pk: pk}
	l.next = (l.next + 1) % len(l.buf)
	if l.next == 0 {
		l.full = true
	}
}

// Packets returns logged packets after seq whose type is in types (all types when empty), at most limit,
// oldest first, with their fields as JSON.
func (b *Bot) Packets(after int64, types []string, dir string, limit int) []PacketRecord {
	want := map[string]bool{}
	for _, t := range types {
		if t = strings.TrimSpace(t); t != "" {
			want[t] = true
			if noisy[t] {
				b.pkts.mu.Lock()
				b.pkts.keep[t] = true // from now on
				b.pkts.mu.Unlock()
			}
		}
	}
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	l := b.pkts
	l.mu.Lock()
	var all []PacketRecord
	if l.full {
		all = append(all, l.buf[l.next:]...)
	}
	all = append(all, l.buf[:l.next]...)
	l.mu.Unlock()
	var out []PacketRecord
	for _, r := range all {
		if r.Seq <= after || (len(want) > 0 && !want[r.Type]) || (dir != "" && r.Dir != dir) {
			continue
		}
		out = append(out, r)
	}
	if len(out) > limit {
		out = out[len(out)-limit:]
	}
	for i := range out {
		data, err := json.Marshal(plain(reflect.ValueOf(out[i].pk)))
		if err != nil {
			data, _ = json.Marshal(map[string]string{"error": err.Error()})
		}
		out[i].Data = data
	}
	return out
}

// blockedRaw are packets a program may not send itself: movement and position only go through the
// physics (PlayerAuthInput / MovePlayer), commands and permission changes are cheats, and the login
// and spawn handshake belong to the connection.
var blockedRaw = map[string]string{
	"PlayerAuthInput":             "movement is predicted by the bot's physics: use move/goto/look",
	"MovePlayer":                  "teleporting is not allowed: use move/goto",
	"CommandRequest":              "commands are cheats in this survival world",
	"SettingsCommand":             "commands are cheats in this survival world",
	"RequestAbility":              "abilities (flying, no-clip) are cheats",
	"RequestPermissions":          "permissions are the server owner's",
	"SetPlayerGameType":           "game mode changes are cheats",
	"SetDefaultGameType":          "game mode changes are cheats",
	"SetDifficulty":               "server settings are the owner's",
	"GameRulesChanged":            "game rules are the owner's",
	"Login":                       "handled by the connection",
	"ClientToServerHandshake":     "handled by the connection",
	"RequestNetworkSettings":      "handled by the connection",
	"ResourcePackClientResponse":  "handled by the connection",
	"SetLocalPlayerAsInitialised": "handled by the connection",
	"RequestChunkRadius":          "handled by the bot",
	"Respawn":                     "handled by the bot",
	"Disconnect":                  "use DELETE /bots/{name} to leave",
	"Text":                        "use the chat action (it is rate limited)",
	"AdventureSettings":           "abilities are cheats",
	"CreativeContent":             "creative inventory is a cheat",
	"ScriptMessage":               "server scripts are the owner's",
}

var clientPackets = func() map[string]func() packet.Packet {
	out := map[string]func() packet.Packet{}
	for _, f := range packet.NewClientPool() {
		name := packetName(f())
		out[name] = f
	}
	return out
}()

// RawPacketTypes lists the packet types SendRaw accepts.
func RawPacketTypes() []string {
	var out []string
	for n := range clientPackets {
		if _, bad := blockedRaw[n]; !bad {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}

// SendRaw builds a client packet of the named type (gophertunnel's struct name, e.g. "Interact",
// "ContainerClose", "ItemStackRequest") from JSON fields and sends it. Field names are the Go field
// names; interface fields (stack request actions, transaction data) cannot be built from JSON.
func (b *Bot) SendRaw(typ string, fields json.RawMessage) (string, error) {
	if why, bad := blockedRaw[typ]; bad {
		return "", fmt.Errorf("%s may not be sent raw: %s", typ, why)
	}
	f, ok := clientPackets[typ]
	if !ok {
		return "", fmt.Errorf("unknown client packet type %q (list them with GET /packet-types)", typ)
	}
	pk := f()
	if len(fields) > 0 && string(fields) != "null" {
		dec := json.NewDecoder(strings.NewReader(string(fields)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(pk); err != nil {
			return "", fmt.Errorf("fields for %s: %w", typ, err)
		}
	}
	// the bot's own entity id is filled in for packets that carry one, so programs need not know it
	v := reflect.ValueOf(pk).Elem()
	if fld := v.FieldByName("EntityRuntimeID"); fld.IsValid() && fld.CanSet() && fld.Kind() == reflect.Uint64 && fld.Uint() == 0 {
		fld.SetUint(b.runtimeID)
	}
	if err := b.send(pk); err != nil {
		return "", err
	}
	data, _ := json.Marshal(pk)
	return string(data), nil
}

// plain turns a packet into JSON-friendly values. It exists for protocol.Optional, whose fields are
// unexported and would otherwise print as {}: a set Optional becomes its value, an unset one null.
func plain(v reflect.Value) any {
	for v.Kind() == reflect.Pointer || v.Kind() == reflect.Interface {
		if v.IsNil() {
			return nil
		}
		v = v.Elem()
	}
	t := v.Type()
	if t.Kind() == reflect.Struct && strings.HasPrefix(t.Name(), "Optional[") {
		c := reflect.New(t) // a copy, so the method set of the pointer is there either way
		c.Elem().Set(v)
		m := c.MethodByName("Value")
		if m.IsValid() {
			r := m.Call(nil)
			if r[1].Bool() {
				return plain(r[0])
			}
			return nil
		}
	}
	switch t.Kind() {
	case reflect.Struct:
		out := make(map[string]any, t.NumField())
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			switch {
			case f.Anonymous && f.Type.Kind() == reflect.Struct:
				// an embedded struct (also an unexported one, like the transfer part of item stack
				// request actions): its exported fields are promoted
				fv := v.Field(i)
				if !f.IsExported() {
					if !fv.CanAddr() {
						continue
					}
					fv = reflect.NewAt(f.Type, unsafe.Pointer(fv.UnsafeAddr())).Elem() // read-only access to the promoted fields
				}
				if m, ok := plain(fv).(map[string]any); ok {
					for k, x := range m {
						out[k] = x
					}
				}
			case f.IsExported():
				out[f.Name] = plain(v.Field(i))
			}
		}
		if strings.HasSuffix(t.Name(), "StackRequestAction") {
			out["action"] = strings.TrimSuffix(t.Name(), "StackRequestAction") // which action, as the interface does not say
		}
		return out
	case reflect.Slice:
		if v.IsNil() {
			return nil
		}
		if t.Elem().Kind() == reflect.Uint8 {
			return v.Interface() // []byte as base64, like encoding/json
		}
		fallthrough
	case reflect.Array:
		out := make([]any, v.Len())
		for i := range out {
			out[i] = plain(v.Index(i))
		}
		return out
	case reflect.Map:
		if v.IsNil() {
			return nil
		}
		out := make(map[string]any, v.Len())
		it := v.MapRange()
		for it.Next() {
			out[fmt.Sprint(it.Key().Interface())] = plain(it.Value())
		}
		return out
	case reflect.Float32, reflect.Float64:
		if f := v.Float(); math.IsNaN(f) || math.IsInf(f, 0) {
			return nil
		}
		return v.Interface()
	case reflect.Func, reflect.Chan, reflect.UnsafePointer:
		return nil
	}
	if v.CanInterface() {
		return v.Interface()
	}
	return nil
}
