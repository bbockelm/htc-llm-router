package worker

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"text/template"
	"time"

	"github.com/bbockelm/htc-llm-router/internal/tunnel"
)

// engine is the running inference server.
type engine struct {
	cmd    *exec.Cmd
	base   *url.URL
	key    string
	health string
	log    *tail
	done   chan struct{} // closed when the process has ended
	err    error
}

// startEngine runs the command from the bootstrap on a free loopback port.
func startEngine(b *tunnel.Bootstrap, out io.Writer) (*engine, error) {
	port, err := freePort()
	if err != nil {
		return nil, err
	}
	data := map[string]any{
		"Model": b.Model, "ModelPath": b.ModelPath, "Port": port,
		"Slots": b.Slots, "ContextLength": b.ContextLength, "TotalContext": b.ContextLength * b.Slots,
	}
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
			return nil, fmt.Errorf("engine command: %w", err)
		}
		argv = append(argv, v)
	}
	key := rand.Text()
	// The engine listens on loopback, which other users of the machine can
	// reach. vLLM and llama.cpp both take a key from the environment.
	env := append(os.Environ(), "VLLM_API_KEY="+key, "LLAMA_API_KEY="+key)
	for k, v := range b.Env {
		v, err := expand(v)
		if err != nil {
			return nil, fmt.Errorf("engine env %s: %w", k, err)
		}
		env = append(env, k+"="+v)
	}
	e := &engine{
		base: &url.URL{Scheme: "http", Host: fmt.Sprintf("127.0.0.1:%d", port)},
		key:  key, health: b.HealthPath, log: &tail{max: 16 << 10}, done: make(chan struct{}),
	}
	e.cmd = exec.Command(argv[0], argv[1:]...) //nolint:gosec // running it is this program's purpose
	e.cmd.Env = env
	w := io.MultiWriter(out, e.log)
	e.cmd.Stdout, e.cmd.Stderr = w, w
	// Engines start helpers; a group lets all of them be stopped.
	e.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	e.cmd.WaitDelay = 5 * time.Second
	if err := e.cmd.Start(); err != nil {
		return nil, err
	}
	go func() {
		e.err = e.cmd.Wait()
		close(e.done)
	}()
	return e, nil
}

// exit describes the end of the engine, once done is closed.
func (e *engine) exit() error {
	if e.err == nil {
		return errors.New("engine exited with status 0")
	}
	return fmt.Errorf("engine exited: %w", e.err)
}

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
	resp, err := http.DefaultClient.Do(req)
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
		Transport: &http.Transport{MaxIdleConnsPerHost: 64, DisableCompression: true},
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
