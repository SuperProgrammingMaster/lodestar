package gateway

import (
	"context"
	"fmt"
	"github.com/SuperProgrammingMaster/lodestar/internal/bdsnet"
	"strings"

	"github.com/sandertv/gophertunnel/minecraft"
)

// The transports the gateway can reach BDS with.
const (
	// TransportRakNet: `transport=raknet`, BDS listens on UDP server-port. Only for a BDS older than 1.26.70 (1.26.63.1 still accepted RakNet logins; 1.26.70.3
	// no longer has a `transport` setting and does not answer RakNet at all).
	TransportRakNet = "raknet"
	// TransportNetherNet: BDS runs with `transport=nethernet`. It listens on ONE TCP socket on server-port for an HTTP signaling handshake (POST
	// /v1/join/<id> with the SDP offer, the SDP answer comes back), then the game traffic flows over a WebRTC data channel on UDP ports BDS picks
	// (server-udp-ports). The default since BDS 1.26.70.
	TransportNetherNet = "nethernet"
)

// bdsNetwork is the NetherNet network used to dial BDS (see bdsnet.Network for the ICE choices).
func bdsNetwork() minecraft.NetherNet { return bdsnet.Network() }

// bdsURL turns "127.0.0.1:19134" into the "http://127.0.0.1:19134" the endpoint client wants (an address that already has a scheme is kept).
func bdsURL(addr string) string {
	if strings.HasPrefix(addr, "http://") || strings.HasPrefix(addr, "https://") {
		return addr
	}
	return "http://" + addr
}

// DialBDS logs in to BDS as the player described by d (identity and client data as the gateway forwards them) over the given transport
// (TransportRakNet, the default for ""; or TransportNetherNet). addr is BDS's server-port: "127.0.0.1:19134" for both (for NetherNet it is the TCP
// port of the signaling endpoint, for RakNet the UDP port).
func DialBDS(ctx context.Context, transport, addr string, d minecraft.Dialer) (*minecraft.Conn, error) {
	switch transport {
	case "", TransportRakNet:
		return d.DialContext(ctx, "raknet", addr)
	case TransportNetherNet:
		return d.DialContextNetwork(ctx, bdsNetwork(), bdsURL(addr))
	}
	return nil, fmt.Errorf("unknown BDS transport %q (want %s or %s)", transport, TransportNetherNet, TransportRakNet)
}
