package pool

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

// Local runs workers as processes on this machine, for development and tests.
type Local struct {
	dir string
	log *slog.Logger

	mu   sync.Mutex
	next int
	jobs map[string]*localJob
}

type localJob struct {
	Job
	cmd  *exec.Cmd
	done chan struct{}
}

// NewLocal keeps scratch directories under dir.
func NewLocal(dir string, log *slog.Logger) *Local {
	return &Local{dir: dir, log: log, jobs: map[string]*localJob{}}
}

// Submit implements Pool.
func (l *Local) Submit(_ context.Context, s Spec) (string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.next++
	id := fmt.Sprintf("%d.0", l.next)
	dir := filepath.Join(l.dir, s.WorkerID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, bootstrapName), s.Bootstrap, 0o600); err != nil {
		return "", err
	}
	out, err := os.Create(filepath.Join(dir, "worker.log")) //nolint:gosec // our own directory
	if err != nil {
		return "", err
	}
	defer func() { _ = out.Close() }()
	cmd := exec.Command(s.Binary, "-bootstrap", bootstrapName) //nolint:gosec // configured by the operator
	cmd.Dir, cmd.Stdout, cmd.Stderr = dir, out, out
	// As under HTCondor, which also leaves the slot's ad there.
	cmd.Env = append(os.Environ(), "_CONDOR_SCRATCH_DIR="+dir)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return "", err
	}
	host, _ := os.Hostname()
	j := &localJob{cmd: cmd, done: make(chan struct{}), Job: Job{ID: id, WorkerID: s.WorkerID, State: Running, Machine: host, StartedAt: time.Now()}}
	l.jobs[id] = j
	go func() {
		err := cmd.Wait()
		close(j.done)
		l.log.Info("local worker ended", "worker", s.WorkerID, "err", err)
		l.mu.Lock()
		delete(l.jobs, id)
		l.mu.Unlock()
		_ = os.RemoveAll(dir)
	}()
	return id, nil
}

// List implements Pool.
func (l *Local) List(context.Context) ([]Job, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]Job, 0, len(l.jobs))
	for _, j := range l.jobs {
		out = append(out, j.Job)
	}
	return out, nil
}

// Log implements Pool. Local workers leave the list when they end, so there is
// never one to ask about.
func (l *Local) Log(context.Context, string) (string, error) { return "", nil }

// Remove implements Pool.
func (l *Local) Remove(_ context.Context, ids []string, _ string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, id := range ids {
		if j := l.jobs[id]; j != nil {
			_ = j.cmd.Process.Signal(syscall.SIGTERM)
		}
	}
	return nil
}

// Close stops every worker.
func (l *Local) Close() {
	l.mu.Lock()
	var js []*localJob
	for _, j := range l.jobs {
		js = append(js, j)
		_ = j.cmd.Process.Signal(syscall.SIGTERM)
	}
	l.mu.Unlock()
	for _, j := range js {
		select {
		case <-j.done:
		case <-time.After(15 * time.Second):
			_ = j.cmd.Process.Kill()
		}
	}
}
