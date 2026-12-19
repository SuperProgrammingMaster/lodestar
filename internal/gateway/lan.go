package gateway

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"time"

	nethernet "github.com/df-mc/go-nethernet"
	"github.com/df-mc/go-nethernet/endpoint"
	"github.com/pion/webrtc/v4"
	"github.com/sandertv/go-raknet"
	"github.com/sandertv/gophertunnel/minecraft"

	"github.com/SuperProgrammingMaster/lodestar/internal/bdsnet"
)

// directNetherNet is a NetherNet minecraft.Network that serves Bedrock 1.26.70+ HTTP /v1/join
// signaling over TCP and WebRTC (ICE + DataChannel) over UDP.
//
// When lanOnly is true, non-LAN TCP connections are closed immediately without sending any HTTP
// response, and WebRTC ICE candidates are restricted to loopback and private IPv4 addresses (always
// filtering out Tailscale CGNAT 100.64.0.0/10 and link-local 169.254.0.0/16 via bdsnet.UsableIP).
type directNetherNet struct {
	log     *slog.Logger
	lanOnly bool
}

func (n directNetherNet) DialContext(ctx context.Context, address string) (net.Conn, error) {
	return bdsnet.Network().DialContext(ctx, address)
}

func (n directNetherNet) PingContext(ctx context.Context, address string) ([]byte, error) {
	return bdsnet.Network().PingContext(ctx, address)
}

func (n directNetherNet) Listen(address string) (minecraft.NetworkListener, error) {
	tcpLn, err := net.Listen("tcp", address)
	if err != nil {
		return nil, fmt.Errorf("listen tcp %s: %w", address, err)
	}
	if n.lanOnly {
		tcpLn = &lanTCPListener{Listener: tcpLn}
	}

	handler := endpoint.HandlerConfig{
		Logger: n.log,
		NegotiationContext: func(parent context.Context) (context.Context, context.CancelFunc) {
			return context.WithTimeout(parent, nethernetNegotiationTimeout)
		},
	}.New()

	var httpHandler http.Handler = handler
	if n.lanOnly {
		httpHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !isLANRemoteAddr(r.RemoteAddr) {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			handler.ServeHTTP(w, r)
		})
	}

	srv := &http.Server{
		Handler:           httpHandler,
		ReadHeaderTimeout: 10 * time.Second,
	}

	var se webrtc.SettingEngine
	se.SetIncludeLoopbackCandidate(true)
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	if n.lanOnly {
		se.SetIPFilter(func(ip net.IP) bool {
			return bdsnet.UsableIP(ip) && isLANIP(ip)
		})
	} else {
		se.SetIPFilter(bdsnet.UsableIP)
	}

	lcfg := nethernet.ListenConfig{
		API:               webrtc.NewAPI(webrtc.WithSettingEngine(se)),
		Log:               n.log,
		DisableTrickleICE: true,
	}
	applyNetherNetTimeouts(&lcfg)

	nl, err := lcfg.Listen(handler)
	if err != nil {
		_ = handler.Close()
		_ = tcpLn.Close()
		return nil, err
	}

	go func() {
		if err := srv.Serve(tcpLn); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) && n.log != nil {
			n.log.Debug("direct NetherNet HTTP server stopped", "addr", address, "error", err)
		}
	}()

	return &directNetherNetListener{
		NetworkListener: nl,
		httpAddr:        tcpLn.Addr(),
		closeFn: func() error {
			return errors.Join(nl.Close(), handler.Close(), srv.Close())
		},
	}, nil
}

type directNetherNetListener struct {
	minecraft.NetworkListener
	httpAddr net.Addr
	closeFn  func() error
}

func (l *directNetherNetListener) Close() error {
	if l.closeFn != nil {
		return l.closeFn()
	}
	return l.NetworkListener.Close()
}

type lanTCPListener struct {
	net.Listener
}

func (l *lanTCPListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if isLANAddr(c.RemoteAddr()) {
			return c, nil
		}
		_ = c.Close()
	}
}

// lanRakNet is a RakNet minecraft.Network that silently drops any UDP packet whose remote address is not a loopback,
// RFC 1918 / RFC 4193 private, or link-local address. It lets devices on the home Wi-Fi / LAN discover and join the
// gateway on standard port 19132 while remaining completely invisible (no Pong, no handshake) to internet scanners even
// if the router forwards UDP 19132.
type lanRakNet struct {
	log *slog.Logger
}

func (n lanRakNet) DialContext(ctx context.Context, address string) (net.Conn, error) {
	return raknet.Dialer{ErrorLog: n.log}.DialContext(ctx, address)
}

func (n lanRakNet) PingContext(ctx context.Context, address string) ([]byte, error) {
	return raknet.Dialer{ErrorLog: n.log}.PingContext(ctx, address)
}

func (n lanRakNet) Listen(address string) (minecraft.NetworkListener, error) {
	return raknet.ListenConfig{
		ErrorLog:               n.log,
		UpstreamPacketListener: lanPacketListener{},
	}.Listen(address)
}

type lanPacketListener struct{}

func (lanPacketListener) ListenPacket(network, address string) (net.PacketConn, error) {
	c, err := net.ListenPacket(network, address)
	if err != nil {
		return nil, err
	}
	return &lanPacketConn{PacketConn: c}, nil
}

type lanPacketConn struct {
	net.PacketConn
}

func (c *lanPacketConn) ReadFrom(b []byte) (int, net.Addr, error) {
	for {
		n, addr, err := c.PacketConn.ReadFrom(b)
		if err != nil {
			return 0, nil, err
		}
		if isLANAddr(addr) {
			return n, addr, nil
		}
	}
}

func (c *lanPacketConn) WriteTo(b []byte, addr net.Addr) (int, error) {
	if !isLANAddr(addr) {
		return len(b), nil
	}
	return c.PacketConn.WriteTo(b, addr)
}

// isLANIP reports whether ip is a loopback, private (10/8, 172.16/12, 192.168/16, fc00::/7), or link-local address.
func isLANIP(ip net.IP) bool {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return false
	}
	addr = addr.Unmap()
	return addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast()
}

// isLANRemoteAddr reports whether a host:port string (e.g. http.Request.RemoteAddr) belongs to a LAN/loopback IP.
func isLANRemoteAddr(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	addr = addr.Unmap()
	return addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast()
}

// isLANAddr reports whether addr is a loopback, private (10/8, 172.16/12, 192.168/16, fc00::/7), or link-local address.
func isLANAddr(addr net.Addr) bool {
	switch a := addr.(type) {
	case *net.UDPAddr:
		return a != nil && isLANIP(a.IP)
	case *net.TCPAddr:
		return a != nil && isLANIP(a.IP)
	case nil:
		return false
	default:
		return isLANRemoteAddr(addr.String())
	}
}
