package gateway

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

func TestRequestCapture(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cap.jsonl")
	c, err := newRequestCapture(path)
	if err != nil {
		t.Fatal(err)
	}
	req := &packet.ItemStackRequest{Requests: []protocol.ItemStackRequest{{RequestID: -3, Actions: []protocol.StackRequestAction{
		&protocol.CraftGrindstoneRecipeStackRequestAction{RecipeNetworkID: 7, NumberOfCrafts: 1, Cost: 4},
	}}}}
	c.record("Steve", "client", encodeRaw(t, req))
	c.record("Steve", "client", encodeRaw(t, &packet.Text{Message: "hi"})) // not captured
	c.f.Close()
	b, _ := os.ReadFile(path)
	s := string(b)
	if strings.Count(s, "\n") != 1 || !strings.Contains(s, "CraftGrindstoneRecipeStackRequestAction") || !strings.Contains(s, "Cost:4") {
		t.Fatalf("capture = %s", s)
	}
}
