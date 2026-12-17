package tunnel

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"
)

// Dial connects a worker to its router, trying every endpoint in turn.
func Dial(ctx context.Context, b *Bootstrap, h Hello) (net.Conn, error) {
	type path struct {
		name string
		sni  string
		dial func(context.Context) (net.Conn, error)
	}
	var paths []path
	for _, a := range b.Endpoints.Direct {
		paths = append(paths, path{a, sniFor(a), func(ctx context.Context) (net.Conn, error) {
			d := net.Dialer{Timeout: helloTimeout, KeepAlive: 15 * time.Second}
			return d.DialContext(ctx, "tcp", a)
		}})
	}
	if len(b.Endpoints.CCB) > 0 {
		paths = append(paths, path{"ccb", serverName, func(ctx context.Context) (net.Conn, error) {
			return dialCCB(ctx, b.Endpoints.CCB, b.Endpoints.CCBToken)
		}})
	}
	if len(paths) == 0 {
		return nil, errors.New("no endpoints to reach the router at")
	}
	var errs []error
	for _, p := range paths {
		raw, err := p.dial(ctx)
		if err == nil {
			var c net.Conn
			if c, err = attach(ctx, raw, p.sni, b.RouterPin, h); err == nil {
				return c, nil
			}
			_ = raw.Close()
		}
		errs = append(errs, fmt.Errorf("%s: %w", p.name, err))
	}
	return nil, errors.Join(errs...)
}

// sniFor is the TLS server name for a direct address: its host name, so that a
// proxy in front of the router can route on it, or the fixed name for an IP.
func sniFor(addr string) string {
	host, _, err := net.SplitHostPort(addr)
	if err != nil || host == "" || net.ParseIP(host) != nil {
		return serverName
	}
	return host
}

func attach(ctx context.Context, raw net.Conn, sni, pin string, h Hello) (net.Conn, error) {
	_ = raw.SetDeadline(time.Now().Add(helloTimeout))
	c := tls.Client(raw, &tls.Config{
		ServerName: sni, MinVersion: tls.VersionTLS13, NextProtos: []string{alpn},
		// The pin below replaces the certificate chain.
		InsecureSkipVerify: true, //nolint:gosec // VerifyConnection checks the key
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return errors.New("router sent no certificate")
			}
			spki, err := x509.MarshalPKIXPublicKey(cs.PeerCertificates[0].PublicKey)
			if err != nil {
				return err
			}
			sum := sha256.Sum256(spki)
			if subtle.ConstantTimeCompare([]byte(hex.EncodeToString(sum[:])), []byte(pin)) != 1 {
				return errors.New("this is not the router that submitted the job")
			}
			return nil
		},
	})
	if err := c.HandshakeContext(ctx); err != nil {
		return nil, err
	}
	if err := writeMessage(c, h); err != nil {
		return nil, err
	}
	var w Welcome
	if err := readMessage(c, &w); err != nil {
		return nil, err
	}
	if !w.OK {
		return nil, fmt.Errorf("%w: %s", ErrRefused, w.Error)
	}
	_ = raw.SetDeadline(time.Time{})
	return c, nil
}

// ServeRouter answers the router's requests on a connection from Dial until it
// breaks.
func ServeRouter(ctx context.Context, c net.Conn, h http.Handler) {
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	defer stop()
	s := &http.Server{
		Handler: h, Protocols: onlyHTTP2(),
		BaseContext:       func(net.Listener) context.Context { return ctx },
		ReadHeaderTimeout: helloTimeout,
		HTTP2:             &http.HTTP2Config{MaxConcurrentStreams: 1024, SendPingTimeout: pingAfter, PingTimeout: pingTimeout},
	}
	one := &oneConn{Conn: c, closed: make(chan struct{})}
	_ = s.Serve(&oneListener{conn: one})
	_ = c.Close()
}

// onlyHTTP2 is HTTP/2 without its own TLS: the connection already has it.
func onlyHTTP2() *http.Protocols {
	p := new(http.Protocols)
	p.SetUnencryptedHTTP2(true)
	return p
}

// oneConn reports when the server is finished with the connection. It also
// hides the *tls.Conn, whose handshake is over.
type oneConn struct {
	net.Conn
	once   sync.Once
	closed chan struct{}
}

func (c *oneConn) Close() error {
	defer c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

// oneListener accepts one connection and ends with it.
type oneListener struct {
	conn     *oneConn
	accepted bool
}

func (l *oneListener) Accept() (net.Conn, error) {
	if !l.accepted {
		l.accepted = true
		return l.conn, nil
	}
	<-l.conn.closed
	return nil, net.ErrClosed
}

func (l *oneListener) Close() error   { return nil }
func (l *oneListener) Addr() net.Addr { return l.conn.LocalAddr() }
