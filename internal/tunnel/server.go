package tunnel

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"os"
	"time"
)

// Conn is a connected worker. It is an http.RoundTripper.
type Conn struct {
	Hello Hello
	// Via is "direct" or "ccb".
	Via  string
	cc   *http.ClientConn
	conn net.Conn
}

// RoundTrip sends a request to the worker.
func (c *Conn) RoundTrip(r *http.Request) (*http.Response, error) { return c.cc.RoundTrip(r) }

// Close drops the connection; requests on it fail.
func (c *Conn) Close() error { return c.conn.Close() }

// Server accepts workers.
type Server struct {
	cert tls.Certificate
	pin  string
	log  *slog.Logger
	// authorize checks a hello. handle owns the connection and returns when it
	// is finished.
	authorize func(Hello) error
	handle    func(context.Context, *Conn)
}

// NewServer returns a server that keeps its key in keyFile, creating it the
// first time. The key must outlive restarts: jobs already queued know it.
func NewServer(keyFile string, log *slog.Logger, authorize func(Hello) error, handle func(context.Context, *Conn)) (*Server, error) {
	key, err := loadKey(keyFile)
	if err != nil {
		return nil, err
	}
	// The certificate only carries the key; workers check nothing else in it.
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: serverName},
		DNSNames:     []string{serverName},
		NotBefore:    time.Unix(0, 0),
		NotAfter:     time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	spki, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(spki)
	return &Server{
		cert: tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key},
		pin:  hex.EncodeToString(sum[:]),
		log:  log, authorize: authorize, handle: handle,
	}, nil
}

func loadKey(file string) (*ecdsa.PrivateKey, error) {
	raw, err := os.ReadFile(file) //nolint:gosec // our own state directory
	if err == nil {
		b, _ := pem.Decode(raw)
		if b == nil {
			return nil, fmt.Errorf("%s: not PEM", file)
		}
		return x509.ParseECPrivateKey(b.Bytes)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, err
	}
	return key, os.WriteFile(file, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}), 0o600)
}

// Pin identifies the server's key to workers.
func (s *Server) Pin() string { return s.pin }

// Serve accepts direct connections until ctx ends.
func (s *Server) Serve(ctx context.Context, l net.Listener) error {
	stop := context.AfterFunc(ctx, func() { _ = l.Close() })
	defer stop()
	for {
		c, err := l.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			return err
		}
		go s.ServeConn(ctx, c, "direct")
	}
}

// ServeConn runs one worker connection to its end.
func (s *Server) ServeConn(ctx context.Context, raw net.Conn, via string) {
	defer func() { _ = raw.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = raw.Close() })
	defer stop()
	log := s.log.With("remote", raw.RemoteAddr(), "via", via)

	_ = raw.SetDeadline(time.Now().Add(helloTimeout))
	c := tls.Server(raw, &tls.Config{Certificates: []tls.Certificate{s.cert}, MinVersion: tls.VersionTLS13, NextProtos: []string{alpn}})
	if err := c.HandshakeContext(ctx); err != nil {
		log.Debug("worker handshake failed", "err", err)
		return
	}
	var h Hello
	if err := readMessage(c, &h); err != nil {
		log.Debug("worker sent no hello", "err", err)
		return
	}
	log = log.With("worker", h.WorkerID, "machine", h.Machine)
	if err := s.authorize(h); err != nil {
		log.Warn("worker refused", "err", err)
		_ = writeMessage(c, Welcome{Error: err.Error()})
		return
	}
	if err := writeMessage(c, Welcome{OK: true}); err != nil {
		return
	}
	_ = raw.SetDeadline(time.Time{})

	t := &http.Transport{
		Protocols: onlyHTTP2(), DisableCompression: true,
		HTTP2: &http.HTTP2Config{
			SendPingTimeout: pingAfter, PingTimeout: pingTimeout, WriteByteTimeout: pingAfter + pingTimeout,
		},
		DialContext: func(context.Context, string, string) (net.Conn, error) { return c, nil },
	}
	cc, err := t.NewClientConn(ctx, "http", serverName+":80")
	if err != nil {
		log.Warn("worker connection failed", "err", err)
		return
	}
	h.Secret = ""
	s.handle(ctx, &Conn{Hello: h, Via: via, cc: cc, conn: raw})
}
