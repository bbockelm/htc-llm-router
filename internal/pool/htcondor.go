package pool

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/htcondor/cedar/commands"
	"github.com/htcondor/cedar/security"
	htcondor "github.com/htcondor/golang-htcondor"
	hconfig "github.com/htcondor/golang-htcondor/config"

	"github.com/bbockelm/htc-llm-router/internal/config"
)

// HTCondor submits workers to a schedd, as whoever the HTCondor configuration
// authenticates this process as.
type HTCondor struct {
	instance string
	cfg      config.HTCondor
	hcfg     *hconfig.Config

	log *slog.Logger

	mu     sync.Mutex
	schedd *htcondor.Schedd

	credsMu      sync.Mutex
	credsChecked time.Time
	newCredd     func() creddChecker // tests only
}

// NewHTCondor uses the HTCondor configuration the router's came from.
func NewHTCondor(instance string, cfg config.HTCondor, h *hconfig.Config, log *slog.Logger) *HTCondor {
	return &HTCondor{instance: instance, cfg: cfg, hcfg: h, log: log}
}

// BrokerSecurity is the security configuration for registering with a CCB.
func (h *HTCondor) BrokerSecurity() (*security.SecurityConfig, error) {
	return htcondor.GetSecurityConfig(h.hcfg, commands.CCB_REGISTER, "CLIENT")
}

func daemon(ctx context.Context) context.Context {
	return htcondor.WithDaemonCredential(ctx, "htc-llm-router manages its own jobs")
}

func (h *HTCondor) locate(ctx context.Context) (*htcondor.Schedd, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.schedd != nil {
		return h.schedd, nil
	}
	name, addr := h.cfg.Schedd, h.cfg.ScheddAddress
	switch {
	case addr != "":
	case name == "":
		resolve, _, err := htcondor.LocalDaemonAddress(h.hcfg, "SCHEDD")
		if err == nil {
			addr, err = resolve()
		}
		if err != nil {
			return nil, fmt.Errorf("local schedd: %w", err)
		}
	default:
		loc, err := htcondor.NewCollector(h.cfg.Collector).WithConfig(h.hcfg).LocateDaemon(ctx, htcondor.DaemonSchedd, name)
		if err != nil {
			return nil, fmt.Errorf("locating schedd %q: %w", name, err)
		}
		name, addr = loc.Name, loc.Address
	}
	h.schedd = htcondor.NewSchedd(name, addr).WithConfig(h.hcfg)
	return h.schedd, nil
}

// forget makes the next call look the schedd up again; it may have moved.
func (h *HTCondor) forget(err error) error {
	if err != nil {
		h.mu.Lock()
		h.schedd = nil
		h.mu.Unlock()
	}
	return err
}

// Submit implements Pool.
func (h *HTCondor) Submit(ctx context.Context, s Spec) (string, error) {
	ctx = daemon(ctx)
	desc, err := Description(s)
	if err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp("", "htc-llm-spool-")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	if err := os.WriteFile(filepath.Join(dir, bootstrapName), s.Bootstrap, 0o600); err != nil {
		return "", err
	}
	if err := os.Symlink(s.Binary, filepath.Join(dir, binaryName)); err != nil {
		return "", err
	}
	schedd, err := h.locate(ctx)
	if err != nil {
		return "", err
	}
	h.checkCreds(ctx)
	cluster, ads, err := schedd.SubmitRemote(ctx, desc)
	if err != nil {
		return "", h.forget(fmt.Errorf("submit: %w", err))
	}
	id := fmt.Sprintf("%d.0", cluster)
	if err := schedd.SpoolJobFilesFromFS(ctx, ads, os.DirFS(dir)); err != nil {
		_, _ = schedd.RemoveJobsByID(ctx, []string{id}, "spooling failed")
		return "", h.forget(fmt.Errorf("spooling job %s: %w", id, err))
	}
	return id, nil
}

// spooling is the hold code of a job whose input has not arrived yet.
const spooling = 16

// List implements Pool.
func (h *HTCondor) List(ctx context.Context) ([]Job, error) {
	ctx = daemon(ctx)
	schedd, err := h.locate(ctx)
	if err != nil {
		return nil, err
	}
	ads, _, err := schedd.QueryWithOptions(ctx, attrInstance+" == "+classad.Quote(h.instance), &htcondor.QueryOptions{
		Limit: -1,
		Projection: []string{"ClusterId", "ProcId", "JobStatus", attrWorker, "RemoteHost", "LastRemoteHost",
			"JobCurrentStartDate", "HoldReason", "HoldReasonCode", "ExitCode"},
	})
	if err != nil {
		return nil, h.forget(fmt.Errorf("query: %w", err))
	}
	jobs := make([]Job, 0, len(ads))
	for _, ad := range ads {
		c, _ := ad.EvaluateAttrInt("ClusterId")
		p, _ := ad.EvaluateAttrInt("ProcId")
		st, _ := ad.EvaluateAttrInt("JobStatus")
		j := Job{ID: fmt.Sprintf("%d.%d", c, p)}
		j.WorkerID, _ = ad.EvaluateAttrString(attrWorker)
		switch st {
		case 1:
			j.State = Idle
		case 2, 6, 7:
			j.State = Running
		case 5:
			j.State = Held
			if code, _ := ad.EvaluateAttrInt("HoldReasonCode"); code == spooling {
				j.State = Idle
			}
		default:
			j.State = Done
			j.Removed = st == 3
		}
		host, ok := ad.EvaluateAttrString("RemoteHost")
		if !ok {
			host, _ = ad.EvaluateAttrString("LastRemoteHost")
		}
		j.Machine = host[strings.LastIndex(host, "@")+1:]
		if t, ok := ad.EvaluateAttrInt("JobCurrentStartDate"); ok && j.State == Running {
			j.StartedAt = time.Unix(t, 0)
		}
		j.Reason, _ = ad.EvaluateAttrString("HoldReason")
		if code, ok := ad.EvaluateAttrInt("ExitCode"); ok {
			j.ExitCode = int(code)
		}
		jobs = append(jobs, j)
	}
	return jobs, nil
}

// Log implements Pool.
func (h *HTCondor) Log(ctx context.Context, id string) (string, error) {
	var cluster, proc int
	if _, err := fmt.Sscanf(id, "%d.%d", &cluster, &proc); err != nil {
		return "", fmt.Errorf("job ID %q: %w", id, err)
	}
	ctx = daemon(ctx)
	schedd, err := h.locate(ctx)
	if err != nil {
		return "", err
	}
	r, w := io.Pipe()
	defer func() { _ = r.Close() }() // unblocks the sender
	done := schedd.ReceiveJobSandbox(ctx, fmt.Sprintf("ClusterId == %d && ProcId == %d", cluster, proc), w)
	go func() { _ = w.CloseWithError(<-done) }()
	for t := tar.NewReader(r); ; {
		f, err := t.Next()
		if errors.Is(err, io.EOF) {
			return "", nil
		}
		if err != nil {
			return "", h.forget(fmt.Errorf("fetching the output of job %s: %w", id, err))
		}
		if path.Base(f.Name) != stderrName {
			continue
		}
		var last tail
		_, err = io.Copy(&last, t) //nolint:gosec // keeps 2 KiB
		return string(last), err
	}
}

// tail keeps the last 2 KiB written to it.
type tail []byte

func (t *tail) Write(p []byte) (int, error) {
	*t = append(*t, p...)
	if n := len(*t) - 2048; n > 0 {
		*t = append((*t)[:0], (*t)[n:]...)
	}
	return len(p), nil
}

// Remove implements Pool.
func (h *HTCondor) Remove(ctx context.Context, ids []string, reason string) error {
	if len(ids) == 0 {
		return nil
	}
	ctx = daemon(ctx)
	schedd, err := h.locate(ctx)
	if err != nil {
		return err
	}
	_, err = schedd.RemoveJobsByID(ctx, ids, reason)
	return h.forget(err)
}
