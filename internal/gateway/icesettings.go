package gateway

import (
	"fmt"
	"io"
	"log/slog"

	"github.com/pion/ice/v4"
	"github.com/pion/webrtc/v4"
)

// newFriendsAPI builds the WebRTC API the friends-tab (NetherNet) listener accepts players with. Settings follow the beacon-proxy relay
// (a Bedrock friends-tab relay that runs the same way), see docs/gateway.md "ICE settings":
//   - IPv4 candidates only unless cfg.ICEIPv6: a host with a VPN (Tailscale) or Hyper-V/WSL adapter otherwise offers a dozen useless IPv6 and
//     virtual-adapter pairs, which makes the selected pair harder to keep alive;
//   - cfg.ICEPortMin/ICEPortMax (a range) or cfg.ICEUDPPort (one port shared by every connection through a UDP mux) pin the local UDP ports,
//     so the NAT/firewall sees one stable endpoint; both zero keeps one random port per connection.
//
// The returned closer (nil when no mux was opened) must be closed when the listener stops.
func newFriendsAPI(log *slog.Logger, cfg Config) (*webrtc.API, io.Closer, error) {
	var closer io.Closer
	api, err := newWebRTCAPIWithDiag(log, func(se *webrtc.SettingEngine) error {
		networks := []webrtc.NetworkType{webrtc.NetworkTypeUDP4}
		iceNetworks := []ice.NetworkType{ice.NetworkTypeUDP4}
		if cfg.ICEIPv6 {
			networks = append(networks, webrtc.NetworkTypeUDP6)
			iceNetworks = append(iceNetworks, ice.NetworkTypeUDP6)
		}
		se.SetNetworkTypes(networks)
		switch {
		case cfg.ICEPortMin != 0 && cfg.ICEPortMax >= cfg.ICEPortMin:
			return se.SetEphemeralUDPPortRange(cfg.ICEPortMin, cfg.ICEPortMax)
		case cfg.ICEUDPPort != 0:
			mux, err := ice.NewMultiUDPMuxFromPort(int(cfg.ICEUDPPort),
				ice.UDPMuxFromPortWithNetworks(iceNetworks...),
				ice.UDPMuxFromPortWithLogger(se.LoggerFactory.NewLogger("ice-mux")))
			if err != nil {
				return fmt.Errorf("listen on UDP port %d (is another program using it? use -ice-udp-port 0 for a random port per player): %w", cfg.ICEUDPPort, err)
			}
			se.SetICEUDPMux(mux)
			closer = mux
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return api, closer, nil
}
