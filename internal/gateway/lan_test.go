package gateway

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/sandertv/gophertunnel/minecraft"
	"github.com/sandertv/gophertunnel/minecraft/protocol/login"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"

	"github.com/SuperProgrammingMaster/lodestar/internal/bdsnet"
)

func TestIsLANAddr(t *testing.T) {
	allow := []string{
		"127.0.0.1:19132",
		"192.168.0.15:54321",
		"192.168.1.1:19132",
		"10.0.0.5:19132",
		"172.16.0.1:19132",
		"172.31.255.254:19132",
		"[::1]:19132",
		"[fe80::1]:19132",
		"[fd00::1]:19132",
	}
	for _, s := range allow {
		addr, err := net.ResolveUDPAddr("udp", s)
		if err != nil {
			t.Fatalf("resolve udp %s: %v", s, err)
		}
		if !isLANAddr(addr) {
			t.Fatalf("expected udp %s to be allowed as LAN address", s)
		}
		taddr, err := net.ResolveTCPAddr("tcp", s)
		if err != nil {
			t.Fatalf("resolve tcp %s: %v", s, err)
		}
		if !isLANAddr(taddr) {
			t.Fatalf("expected tcp %s to be allowed as LAN address", s)
		}
		if !isLANRemoteAddr(s) {
			t.Fatalf("expected remote %s to be allowed as LAN address", s)
		}
	}

	deny := []string{
		"8.8.8.8:53",
		"1.1.1.1:19132",
		"172.32.0.1:19132",
		"203.0.113.5:19132",
		"[2001:4860:4860::8888]:19132",
	}
	for _, s := range deny {
		addr, err := net.ResolveUDPAddr("udp", s)
		if err != nil {
			t.Fatalf("resolve udp %s: %v", s, err)
		}
		if isLANAddr(addr) {
			t.Fatalf("expected public udp address %s to be rejected", s)
		}
		taddr, err := net.ResolveTCPAddr("tcp", s)
		if err != nil {
			t.Fatalf("resolve tcp %s: %v", s, err)
		}
		if isLANAddr(taddr) {
			t.Fatalf("expected public tcp address %s to be rejected", s)
		}
		if isLANRemoteAddr(s) {
			t.Fatalf("expected public remote address %s to be rejected", s)
		}
	}
}

func TestDirectNetherNetPing(t *testing.T) {
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve local port: %v", err)
	}
	addr := probe.Addr().String()
	_ = probe.Close()

	lc := minecraft.ListenConfig{
		MaximumPlayers: 10,
		StatusProvider: minecraft.NewStatusProvider("Gemini AI Survival Showcase", "lodestar"),
	}
	l, err := lc.ListenNetwork(directNetherNet{lanOnly: true}, addr)
	if err != nil {
		t.Fatalf("listen direct NetherNet: %v", err)
	}
	defer func() { _ = l.Close() }()

	// Verify HTTP GET /v1/join returns 200 OK with the server status.
	resp, err := http.Get("http://" + addr + "/v1/join")
	if err != nil {
		t.Fatalf("GET /v1/join: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK from /v1/join, got %d (%s)", resp.StatusCode, string(body))
	}
	if !strings.Contains(string(body), "Gemini AI Survival Showcase") {
		t.Fatalf("expected server name in /v1/join body, got: %s", string(body))
	}

	// Verify Bedrock NetherNet PingContext succeeds against the listener.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	pong, err := bdsnet.Network().PingContext(ctx, "http://"+addr)
	if err != nil {
		t.Fatalf("NetherNet PingContext: %v", err)
	}
	if !strings.Contains(string(pong), "Gemini AI Survival Showcase") {
		t.Fatalf("expected server name in pong, got: %s", string(pong))
	}
}

// TestProbeSequence dials a running BDS (127.0.0.1:19134 over RakNet; TCC_BDS_ADDR / TCC_BDS_TRANSPORT=nethernet override) and logs the abilities it sends: a live probe, run with TCC_LIVE_BDS=1.
func TestProbeSequence(t *testing.T) {
	if os.Getenv("TCC_LIVE_BDS") == "" {
		t.Skip("needs a running BDS (set TCC_LIVE_BDS=1)")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	id := login.IdentityData{
		DisplayName: "AAAACuteCat",
		Identity:    "00000000-0000-4000-8000-000000009998",
		XUID:        "2535426547587670",
		TitleID:     "896928775",
	}
	cd := bdsClientData(id, login.ClientData{})
	addr := os.Getenv("TCC_BDS_ADDR")
	if addr == "" {
		addr = "127.0.0.1:19134"
	}
	conn, err := DialBDS(ctx, os.Getenv("TCC_BDS_TRANSPORT"), addr, minecraft.Dialer{IdentityData: id, ClientData: cd, KeepXBLIdentityData: true})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer closeServer(conn)
	// a NetherNet connection ignores read deadlines: closing it ends the read loop below
	time.AfterFunc(8*time.Second, func() { _ = conn.Close() })
	if err := conn.DoSpawnContext(ctx); err != nil {
		t.Fatalf("spawn: %v", err)
	}
	sentEnd := false
	deadline := time.After(2500 * time.Millisecond)
	for {
		_ = conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		pk, err := conn.ReadPacket()
		if err != nil {
			select {
			case <-deadline:
				return
			default:
				continue
			}
		}
		if p, ok := pk.(*packet.UpdateAbilities); ok && p.AbilityData.EntityUniqueID == conn.GameData().EntityUniqueID {
			t.Logf("SELF UpdateAbilities: PlayerPerm=%d CmdPerm=%d Layers=%+v",
				p.AbilityData.PlayerPermissions, p.AbilityData.CommandPermissions, p.AbilityData.Layers)
			if !sentEnd && len(p.AbilityData.Layers) > 1 {
				sentEnd = true
				_ = conn.WritePacket(&packet.ServerBoundLoadingScreen{Type: packet.LoadingScreenTypeStart})
				_ = conn.WritePacket(&packet.ServerBoundLoadingScreen{Type: packet.LoadingScreenTypeEnd})
				_ = conn.WritePacket(&packet.Text{TextType: packet.TextTypeChat, Message: "!tcc help"})
				_ = conn.Flush()
			}
		}
	}
}
