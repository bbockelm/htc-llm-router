package tunnel

import (
	"context"
	"crypto/tls"
	"log/slog"
	"net"
	"path/filepath"
	"testing"
	"time"
)

// TestServerName checks the name a worker sends in its TLS hello, which a
// proxy such as Traefik routes on.
func TestServerName(t *testing.T) {
	srv, err := NewServer(filepath.Join(t.TempDir(), "key"), slog.New(slog.DiscardHandler), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	cert := srv.cert
	for _, tc := range []struct{ host, want string }{
		{"localhost", "localhost"},
		{"127.0.0.1", serverName},
	} {
		t.Run(tc.host, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = ln.Close() }()
			got := make(chan string, 1)
			go func() {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				defer func() { _ = c.Close() }()
				s := tls.Server(c, &tls.Config{
					Certificates: []tls.Certificate{cert}, NextProtos: []string{alpn},
					GetConfigForClient: func(hi *tls.ClientHelloInfo) (*tls.Config, error) {
						got <- hi.ServerName
						return nil, nil
					},
				})
				_ = s.Handshake()
			}()
			_, port, _ := net.SplitHostPort(ln.Addr().String())
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			b := &Bootstrap{RouterPin: "not this router", Endpoints: Endpoints{Direct: []string{net.JoinHostPort(tc.host, port)}}}
			if _, err := Dial(ctx, b, Hello{}); err == nil {
				t.Fatal("dial succeeded with the wrong pin")
			}
			select {
			case name := <-got:
				if name != tc.want {
					t.Errorf("server name %q, want %q", name, tc.want)
				}
			case <-ctx.Done():
				t.Fatal("no TLS hello")
			}
		})
	}
}
