package gateway

import (
	"net"
	"testing"
)

func freeUDPPort(t *testing.T) uint16 {
	t.Helper()
	c, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	return uint16(c.LocalAddr().(*net.UDPAddr).Port)
}

func TestFriendsAPISharedPort(t *testing.T) {
	port := freeUDPPort(t)
	api, closer, err := newFriendsAPI(quietLog(), Config{ICEUDPPort: port})
	if err != nil || api == nil || closer == nil {
		t.Fatalf("shared port: api=%v closer=%v err=%v", api, closer, err)
	}
	// the port is taken now: a second gateway (or another program) gets a clear error, not a silent fallback
	if _, _, err := newFriendsAPI(quietLog(), Config{ICEUDPPort: port}); err == nil {
		t.Fatal("expected an error while the port is in use")
	}
	if err := closer.Close(); err != nil {
		t.Fatal(err)
	}
	// and free again once closed
	_, closer2, err := newFriendsAPI(quietLog(), Config{ICEUDPPort: port})
	if err != nil {
		t.Fatalf("port not released: %v", err)
	}
	_ = closer2.Close()
}

func TestFriendsAPIRandomPortAndRange(t *testing.T) {
	if _, closer, err := newFriendsAPI(quietLog(), Config{}); err != nil || closer != nil {
		t.Fatalf("random port: closer=%v err=%v", closer, err)
	}
	// a range wins over the shared port
	if _, closer, err := newFriendsAPI(quietLog(), Config{ICEPortMin: 50000, ICEPortMax: 50100, ICEUDPPort: 1}); err != nil || closer != nil {
		t.Fatalf("range: closer=%v err=%v", closer, err)
	}
}
