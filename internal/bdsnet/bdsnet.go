// Package bdsnet dials BDS 1.26.70+ over NetherNet on the same machine: HTTP signaling on BDS's TCP
// server-port, then WebRTC (ICE + a data channel) on UDP. Used by the gateway and by the bots.
package bdsnet

import (
	"net"

	"github.com/df-mc/go-nethernet"
	"github.com/df-mc/go-nethernet/endpoint"
	"github.com/pion/webrtc/v4"
	"github.com/sandertv/gophertunnel/minecraft"
)

// Network returns the NetherNet network for a BDS on this machine or the LAN.
//
// ICE is limited to IPv4 host addresses that are not VPN overlays: pion otherwise happily pairs this
// machine's Tailscale/CGNAT address (100.64.0.0/10) with itself, and that path dropped the link every
// ten to thirty seconds. Loopback is added (pion leaves it out by default) because BDS usually listens on
// 127.0.0.1 here. No trickle ICE: the HTTP handshake carries the offer and the answer once.
func Network() minecraft.NetherNet {
	var se webrtc.SettingEngine
	se.SetIncludeLoopbackCandidate(true)
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	se.SetIPFilter(UsableIP)
	return minecraft.NetherNet{
		Signaling: endpoint.NewClient(),
		Dialer:    nethernet.Dialer{API: webrtc.NewAPI(webrtc.WithSettingEngine(se)), DisableTrickleICE: true},
	}
}

// UsableIP keeps loopback and ordinary private/public IPv4 addresses, and drops VPN overlay (CGNAT
// 100.64.0.0/10, used by Tailscale) and link-local ones.
func UsableIP(ip net.IP) bool {
	v4 := ip.To4()
	if v4 == nil {
		return false
	}
	if v4.IsLoopback() {
		return true
	}
	if v4[0] == 100 && v4[1]&0xC0 == 64 {
		return false
	}
	return !v4.IsLinkLocalUnicast()
}
