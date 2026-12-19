package gateway

import (
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"sync"
	"time"

	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// requestCapture writes real players' item stack requests (and the server's answers and the screens it
// opens) to a JSON-lines file, so the request forms of workstation screens can be learned from the real
// client. Off unless Config.CaptureItemRequests names a file. The packets are only read; the raw bytes
// are relayed unchanged.
type requestCapture struct {
	mu sync.Mutex
	f  *os.File
}

func newRequestCapture(path string) (*requestCapture, error) {
	if path == "" {
		return nil, nil
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	return &requestCapture{f: f}, nil
}

var capturedIDs = map[uint32]func() packet.Packet{
	packet.IDItemStackRequest:     func() packet.Packet { return &packet.ItemStackRequest{} },
	packet.IDItemStackResponse:    func() packet.Packet { return &packet.ItemStackResponse{} },
	packet.IDContainerOpen:        func() packet.Packet { return &packet.ContainerOpen{} },
	packet.IDPlayerEnchantOptions: func() packet.Packet { return &packet.PlayerEnchantOptions{} },
}

// record looks at one raw packet from (dir "client" or "bds") player.
func (c *requestCapture) record(player, dir string, b []byte) {
	if c == nil || len(b) == 0 {
		return
	}
	var id uint32
	var shift uint
	for i := 0; i < len(b) && i < 5; i++ {
		id |= uint32(b[i]&0x7f) << shift
		if b[i]&0x80 == 0 {
			break
		}
		shift += 7
	}
	id &= 0x3ff
	mk, ok := capturedIDs[id]
	if !ok {
		return
	}
	pk := mk()
	if !decodeRaw(b, id, pk) {
		return
	}
	line := map[string]any{"at": time.Now().Format(time.RFC3339Nano), "player": player, "dir": dir, "type": reflect.TypeOf(pk).Elem().Name(), "data": describePacket(pk)}
	raw, err := json.Marshal(line)
	if err != nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	_, _ = c.f.Write(append(raw, '\n'))
}

// describePacket spells out item stack request actions (interfaces, which JSON would print as {}).
func describePacket(pk packet.Packet) any {
	req, ok := pk.(*packet.ItemStackRequest)
	if !ok {
		return pk
	}
	var out []any
	for _, r := range req.Requests {
		var acts []string
		for _, a := range r.Actions {
			acts = append(acts, fmt.Sprintf("%T %+v", a, deref(a)))
		}
		out = append(out, map[string]any{"id": r.RequestID, "actions": acts, "filters": r.FilterStrings, "filter_cause": r.FilterCause})
	}
	return out
}

func deref(a protocol.StackRequestAction) any {
	v := reflect.ValueOf(a)
	if v.Kind() == reflect.Pointer && !v.IsNil() {
		return v.Elem().Interface()
	}
	return a
}
