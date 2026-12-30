package router

import (
	"net"
	"testing"
	"time"
)

func TestNetwork(t *testing.T) {
	for addr, want := range map[string]string{
		"0.0.0.0:9090": "tcp4", "127.0.0.1:0": "tcp4", "192.0.2.1:80": "tcp4",
		":9090": "tcp", "localhost:9090": "tcp", "example.org:80": "tcp",
		"[::]:9090": "tcp", "[::1]:0": "tcp", "[::ffff:127.0.0.1]:0": "tcp", "[fe80::1%en0]:80": "tcp", "nonsense": "tcp",
	} {
		if got := network(addr); got != want {
			t.Errorf("%s: %s, want %s", addr, got, want)
		}
	}
}

// TestIPv4ListenIsIPv4Only: 0.0.0.0:PORT takes no connections over IPv6.
func TestIPv4ListenIsIPv4Only(t *testing.T) {
	if l, err := net.Listen("tcp6", "[::1]:0"); err != nil {
		t.Skip("no IPv6 loopback:", err)
	} else {
		_ = l.Close()
	}
	var lc net.ListenConfig
	l, err := lc.Listen(t.Context(), network("0.0.0.0:0"), "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	_, port, _ := net.SplitHostPort(l.Addr().String())
	d := net.Dialer{Timeout: 5 * time.Second}
	c, err := d.DialContext(t.Context(), "tcp", net.JoinHostPort("127.0.0.1", port))
	if err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
	if c, err := d.DialContext(t.Context(), "tcp", net.JoinHostPort("::1", port)); err == nil {
		_ = c.Close()
		t.Errorf("[::1]:%s took a connection", port)
	}
}
