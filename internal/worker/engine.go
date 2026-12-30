package worker

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"text/template"
	"time"

	"github.com/bbockelm/htc-llm-router/internal/enginecmd"
	"github.com/bbockelm/htc-llm-router/internal/tunnel"
)

// engine is the running inference server.
type engine struct {
	cmd *exec.Cmd
	// base is the engine's URL. For an engine on a socket its host is a
	// placeholder: transport dials the socket whatever the URL says.
	base      *url.URL
	transport *http.Transport
	// sockDir is the private directory that holds the engine's socket, or
	// "" for an engine on a port.
	sockDir string
	key     string
	health  string
	log     *tail
	done    chan struct{} // closed when the process has ended
	err     error
}

// startEngine runs the command from the bootstrap, listening on a Unix socket
// that it names with {{.Socket}}, or, for a command that still uses the
// deprecated {{.Port}}, on a free loopback port.
func startEngine(b *tunnel.Bootstrap, out io.Writer, log *slog.Logger) (*engine, error) {
	listen, err := enginecmd.Listen(b.Command, b.Env)
	if err != nil {
		return nil, fmt.Errorf("engine command: %w", err)
	}
	data := map[string]any{
		"Model": b.Model, "ModelPath": b.ModelPath,
		"Slots": b.Slots, "ContextLength": b.ContextLength, "TotalContext": b.ContextLength * b.Slots,
	}
	e := &engine{
		transport: &http.Transport{MaxIdleConnsPerHost: 64, DisableCompression: true},
		health:    b.HealthPath, log: &tail{max: 16 << 10}, done: make(chan struct{}),
	}
	if listen == enginecmd.Port {
		log.Warn("the engine command uses {{.Port}}, which is deprecated and will be removed; use {{.Socket}}")
		port, err := freePort()
		if err != nil {
			return nil, err
		}
		data[enginecmd.Port] = port
		e.base = &url.URL{Scheme: "http", Host: fmt.Sprintf("127.0.0.1:%d", port)}
	} else {
		dir, sock, err := engineSocket(socketBases())
		if err != nil {
			return nil, err
		}
		e.sockDir = dir
		data[enginecmd.Socket] = sock
		e.base = &url.URL{Scheme: "http", Host: "engine"}
		// No Proxy: the host name is not a real one.
		e.transport.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sock)
		}
	}
	if err := e.run(b, data, out); err != nil {
		e.removeSocket()
		return nil, err
	}
	return e, nil
}

// run expands the command's templates with data and starts it.
func (e *engine) run(b *tunnel.Bootstrap, data map[string]any, out io.Writer) error {
	expand := func(s string) (string, error) {
		t, err := template.New("").Option("missingkey=error").Parse(s)
		if err != nil {
			return "", err
		}
		var w strings.Builder
		err = t.Execute(&w, data)
		return w.String(), err
	}
	var argv []string
	for _, a := range b.Command {
		v, err := expand(a)
		if err != nil {
			return fmt.Errorf("engine command: %w", err)
		}
		argv = append(argv, v)
	}
	e.key = rand.Text()
	// An engine on a port listens on loopback, which other users of the
	// machine can reach. vLLM and llama.cpp both take a key from the
	// environment.
	env := append(os.Environ(), "VLLM_API_KEY="+e.key, "LLAMA_API_KEY="+e.key)
	for k, v := range b.Env {
		v, err := expand(v)
		if err != nil {
			return fmt.Errorf("engine env %s: %w", k, err)
		}
		env = append(env, k+"="+v)
	}
	e.cmd = exec.Command(argv[0], argv[1:]...) //nolint:gosec // running it is this program's purpose
	e.cmd.Env = env
	w := io.MultiWriter(out, e.log)
	e.cmd.Stdout, e.cmd.Stderr = w, w
	// Engines start helpers; a group lets all of them be stopped.
	e.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	e.cmd.WaitDelay = 5 * time.Second
	if err := e.cmd.Start(); err != nil {
		return err
	}
	go func() {
		e.err = e.cmd.Wait()
		close(e.done)
	}()
	return nil
}

// socketName is the engine's socket in its directory. llama-server takes a
// --host that ends in .sock as the path of a Unix socket.
const socketName = "engine.sock"

// maxSocketPath is the longest path a Unix socket address holds: sun_path
// less its terminating NUL, 103 bytes on macOS and 107 on Linux.
var maxSocketPath = len(syscall.RawSockaddrUnix{}.Path) - 1

// socketBases are where engineSocket tries to make the socket's directory, in
// order: the job's working directory, which HTCondor removes with the job;
// the temporary directory, which HTCondor also points into the job's scratch
// directory; and /tmp.
func socketBases() []string {
	var bases []string
	if wd, err := os.Getwd(); err == nil {
		bases = append(bases, wd)
	}
	return append(bases, os.TempDir(), "/tmp")
}

// engineSocket makes a directory that only this user can enter, in the first
// of bases where the socket's path fits in a socket address, and returns the
// directory and the socket's absolute path.
//
// The path must be short: an HTCondor scratch directory can be long enough
// that a socket in it cannot be named, which is why there are fallbacks. A
// relative path would always fit, but only if the engine resolved it from the
// worker's working directory, which a wrapper such as sh -c 'cd ... && exec
// ...' does not keep. Each fallback is visible to the engine, which runs in
// the same file system as the worker, also in a container job.
func engineSocket(bases []string) (dir, sock string, err error) {
	var errs []error
	for _, base := range bases {
		base, err := filepath.Abs(base)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		// The name MkdirTemp adds is at most 10 digits.
		if len(filepath.Join(base, "eng0123456789", socketName)) > maxSocketPath {
			errs = append(errs, fmt.Errorf("%s: too long for a socket address", base))
			continue
		}
		d, err := os.MkdirTemp(base, "eng")
		if err != nil {
			errs = append(errs, err)
			continue
		}
		return d, filepath.Join(d, socketName), nil
	}
	return "", "", fmt.Errorf("no directory for the engine's socket: %w", errors.Join(errs...))
}

// removeSocket removes the directory of the engine's socket.
func (e *engine) removeSocket() {
	if e.sockDir != "" {
		_ = os.RemoveAll(e.sockDir)
	}
}

// exit describes the end of the engine, once done is closed.
func (e *engine) exit() error {
	if e.err == nil {
		return errors.New("engine exited with status 0")
	}
	return fmt.Errorf("engine exited: %w", e.err)
}

// freePort picks a loopback port for an engine command that uses the
// deprecated {{.Port}}. The port is free only at the moment it is picked; this
// goes away with {{.Port}}.
func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port, nil
}

// waitReady polls the health endpoint until it says 200.
func (e *engine) waitReady(ctx context.Context) error {
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	for {
		if e.healthy(ctx) {
			return nil
		}
		select {
		case <-e.done:
			return e.exit()
		case <-ctx.Done():
			return fmt.Errorf("engine not ready: %w", context.Cause(ctx))
		case <-tick.C:
		}
	}
}

func (e *engine) healthy(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, e.base.ResolveReference(&url.URL{Path: e.health}).String(), nil)
	if err != nil {
		return false
	}
	req.Header.Set("Authorization", "Bearer "+e.key)
	resp, err := (&http.Client{Transport: e.transport}).Do(req)
	if err != nil {
		return false
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// proxy passes the router's requests to the engine.
func (e *engine) proxy() http.Handler {
	return &httputil.ReverseProxy{
		FlushInterval: -1,
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(e.base)
			r.Out.Header.Set("Authorization", "Bearer "+e.key)
		},
		Transport: e.transport,
	}
}

// stop ends the engine and everything it started.
func (e *engine) stop(patience time.Duration) {
	_ = syscall.Kill(-e.cmd.Process.Pid, syscall.SIGTERM)
	select {
	case <-e.done:
	case <-time.After(patience):
	}
	_ = syscall.Kill(-e.cmd.Process.Pid, syscall.SIGKILL)
	<-e.done
	e.removeSocket()
}

// tail keeps the end of what is written to it.
type tail struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > 2*t.max {
		t.buf = append([]byte(nil), t.buf[len(t.buf)-t.max:]...)
	}
	return len(p), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	b := t.buf
	if len(b) > t.max {
		b = b[len(b)-t.max:]
	}
	return string(bytes.ToValidUTF8(b, []byte("?")))
}
