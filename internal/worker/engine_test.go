package worker

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bbockelm/htc-llm-router/internal/enginecmd"
	"github.com/bbockelm/htc-llm-router/internal/tunnel"
)

// shortDir is a directory whose path leaves room for a socket in it, which
// t.TempDir on macOS may not.
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "s")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func TestEngineSocketFallsBack(t *testing.T) {
	short := shortDir(t)
	long := filepath.Join(short, strings.Repeat("d", 60), strings.Repeat("e", 60))
	if err := os.MkdirAll(long, 0o700); err != nil {
		t.Fatal(err)
	}
	dir, sock, err := engineSocket([]string{long, short})
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(dir) != short || filepath.Dir(sock) != dir || !strings.HasSuffix(sock, ".sock") || len(sock) > maxSocketPath {
		t.Errorf("dir %s, socket %s", dir, sock)
	}
	if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("%v %v", fi.Mode(), err)
	}
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	_ = l.Close()

	if _, _, err := engineSocket([]string{long}); err == nil || !strings.Contains(err.Error(), "too long") {
		t.Errorf("a directory too long for a socket: %v", err)
	}
}

// TestHelperEngine is the engine TestStartEngineOnSocket starts: this test
// binary, serving on the socket named after "--".
func TestHelperEngine(t *testing.T) {
	if os.Getenv("HTC_LLM_HELPER_ENGINE") != "1" {
		t.Skip("run by TestStartEngineOnSocket")
	}
	sock := os.Args[len(os.Args)-1]
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	key := os.Getenv("VLLM_API_KEY")
	_ = http.Serve(l, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { //nolint:gosec // a test
		if r.Header.Get("Authorization") != "Bearer "+key {
			http.Error(w, "no key", http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, r.URL.Path) //nolint:gosec // a test engine echoing the path
	}))
}

func TestStartEngineOnSocket(t *testing.T) {
	// The working directory is the first place the socket may go.
	t.Chdir(shortDir(t))
	b := &tunnel.Bootstrap{
		Command:    []string{os.Args[0], "-test.run=^TestHelperEngine$", "--", "{{.Socket}}"},
		Env:        map[string]string{"HTC_LLM_HELPER_ENGINE": "1"},
		HealthPath: "/health",
	}
	e, err := startEngine(b, io.Discard, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	stopped := false
	defer func() {
		if !stopped {
			e.stop(time.Second)
		}
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if err := e.waitReady(ctx); err != nil {
		t.Fatalf("%v\n%s", err, e.log.String())
	}
	if fi, err := os.Stat(e.sockDir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("socket directory: %v %v", fi.Mode(), err)
	}

	w := httptest.NewRecorder()
	e.proxy().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("{}")))
	if w.Code != http.StatusOK || w.Body.String() != "/v1/chat/completions" {
		t.Errorf("through the proxy: %d %s", w.Code, w.Body.String())
	}

	e.stop(time.Second)
	stopped = true
	if _, err := os.Stat(e.sockDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("socket directory left behind: %v", err)
	}
}

func TestStartEngineRefusesPortAndSocket(t *testing.T) {
	b := &tunnel.Bootstrap{Command: []string{"engine", "--host", "{{.Socket}}", "--port", "{{.Port}}"}}
	if _, err := startEngine(b, io.Discard, slog.New(slog.DiscardHandler)); !errors.Is(err, enginecmd.ErrBoth) {
		t.Errorf("got %v", err)
	}
}
