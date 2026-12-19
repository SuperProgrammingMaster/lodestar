package bot

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

func TestPlainShowsRequestActions(t *testing.T) {
	pk := &packet.ItemStackRequest{Requests: []protocol.ItemStackRequest{{RequestID: -1, Actions: []protocol.StackRequestAction{
		&protocol.PlaceStackRequestAction{},
	}}}}
	a := pk.Requests[0].Actions[0].(*protocol.PlaceStackRequestAction)
	a.Count = 3
	a.Destination.Slot = 7
	b, err := json.Marshal(plain(reflect.ValueOf(pk)))
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	if !strings.Contains(s, `"action":"Place"`) || !strings.Contains(s, `"Count":3`) || !strings.Contains(s, `"Slot":7`) {
		t.Fatalf("plain = %s", s)
	}
}
