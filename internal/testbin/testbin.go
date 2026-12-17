// Package testbin builds this module's programs for tests.
package testbin

import (
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
)

var (
	once sync.Once
	dir  string
	fail string
)

// Path returns a freshly built command, such as "htc-llm-worker".
func Path(t testing.TB, name string) string {
	t.Helper()
	once.Do(func() {
		var err error
		if dir, err = os.MkdirTemp("", "htc-llm-test-bin-"); err != nil {
			fail = err.Error()
			return
		}
		cmd := exec.Command("go", "build", "-o", dir, "github.com/bbockelm/htc-llm-router/cmd/...") //nolint:gosec // fixed arguments
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		if out, err := cmd.CombinedOutput(); err != nil {
			fail = string(out) + err.Error()
		}
	})
	if fail != "" {
		t.Fatal(fail)
	}
	return filepath.Join(dir, name)
}

// Cleanup removes what Path built. Call it at the end of TestMain.
func Cleanup() {
	if dir != "" {
		_ = os.RemoveAll(dir)
	}
}
