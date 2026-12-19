package gateway

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/sandertv/go-raknet"
	"github.com/sandertv/gophertunnel/minecraft"
	"github.com/sandertv/gophertunnel/minecraft/protocol/login"
	"github.com/sandertv/gophertunnel/minecraft/resource"
)

// A listener that closes while a player is still logging in (the gateway does that whenever its signaling connection drops or the session closes, and the
// player is downloading the resource packs for seconds) must not crash the process. gophertunnel v1.63.1-0.20261109094306 closed `incoming` and then sent on it
// when the login finished: "panic: send on closed channel" in Listener.handleConn. Upstream fixed this in PR #533 (e6825b30, included since
// v1.63.1-0.20261130155925-9a1b0b460a14), so third_party/gophertunnel and its `replace` directive were removed; this test stays as a regression guard.
//
// The transport's own Close is what would end the half-logged-in connection first; holdNetwork leaves connections open when the listener closes (a
// connection of go-nethernet or go-raknet is torn down a moment after, not before, the accept loop ends) so the window is wide enough to hit reliably.
func TestListenerCloseDuringLogin(t *testing.T) {
	for round := 0; round < 12; round++ {
		entered := make(chan struct{})
		release := make(chan struct{})
		l, err := minecraft.ListenConfig{
			AuthenticationDisabled: true,
			ErrorLog:               quietLog(),
			FetchResourcePacks: func(login.IdentityData, login.ClientData, []*resource.Pack) []*resource.Pack {
				close(entered)
				<-release // the player is "downloading packs"
				return nil
			},
		}.ListenNetwork(holdNetwork{}, "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			for {
				if _, err := l.Accept(); err != nil {
					return
				}
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		done := make(chan struct{})
		go func() {
			defer close(done)
			if c, err := (minecraft.Dialer{ErrorLog: quietLog()}).DialContext(ctx, "raknet", l.Addr().String()); err == nil {
				_ = c.Close()
			}
		}()
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("the login never reached the pack hook")
		}
		_ = l.Close()
		time.Sleep(150 * time.Millisecond) // Listen's goroutine has closed `incoming` by now
		close(release)
		select {
		case <-done:
		case <-time.After(6 * time.Second):
		}
		cancel()
	}
}

// holdNetwork is RakNet whose listener, when closed, stops accepting but leaves the connections it has already accepted alone.
type holdNetwork struct{}

func (holdNetwork) DialContext(ctx context.Context, address string) (net.Conn, error) {
	return raknet.Dialer{}.DialContext(ctx, address)
}
func (holdNetwork) PingContext(ctx context.Context, address string) ([]byte, error) {
	return raknet.Dialer{}.PingContext(ctx, address)
}
func (holdNetwork) Listen(address string) (minecraft.NetworkListener, error) {
	rl, err := raknet.ListenConfig{}.Listen(address)
	if err != nil {
		return nil, err
	}
	h := &holdListener{rl: rl, ch: make(chan net.Conn), stop: make(chan struct{})}
	go func() {
		for {
			c, err := rl.Accept()
			if err != nil {
				return
			}
			select {
			case h.ch <- c:
			case <-h.stop:
				_ = c.Close()
				return
			}
		}
	}()
	return h, nil
}

type holdListener struct {
	rl   *raknet.Listener
	ch   chan net.Conn
	stop chan struct{}
	once sync.Once
}

func (h *holdListener) Accept() (net.Conn, error) {
	select {
	case c := <-h.ch:
		return c, nil
	case <-h.stop:
		return nil, net.ErrClosed
	}
}
func (h *holdListener) Close() error      { h.once.Do(func() { close(h.stop) }); return nil }
func (h *holdListener) Addr() net.Addr    { return h.rl.Addr() }
func (h *holdListener) ID() int64         { return h.rl.ID() }
func (h *holdListener) PongData(b []byte) { h.rl.PongData(b) }
