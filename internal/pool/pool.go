// Package pool runs worker jobs.
package pool

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
)

// State is a job's state.
type State string

// Job states.
const (
	Idle    State = "idle"
	Running State = "running"
	Held    State = "held"
	Done    State = "done"
)

// Job is a worker's job.
type Job struct {
	ID       string
	WorkerID string
	State    State
	// Machine is where it runs or last ran.
	Machine string
	// StartedAt is the start of the current run.
	StartedAt time.Time
	// Reason is the hold reason.
	Reason string
	// ExitCode is a finished job's exit code.
	ExitCode int
	// Removed is whether the job is already on its way out of the queue.
	Removed bool
}

// Spec describes a worker to start.
type Spec struct {
	Instance   string
	WorkerID   string
	Model      string
	Deployment string
	// Bootstrap is the content of the worker's bootstrap file.
	Bootstrap []byte
	// Binary is the htc-llm-worker to run.
	Binary       string
	ModelURL     string
	Requirements string
	Submit       map[string]string
	// Avoid are machines that keep failing.
	Avoid []string
	// Priority orders this router's own idle jobs; higher goes first.
	Priority int
}

// Pool starts and stops workers.
type Pool interface {
	Submit(ctx context.Context, s Spec) (jobID string, err error)
	// List returns every job of this router that is still in the queue.
	List(ctx context.Context) ([]Job, error)
	Remove(ctx context.Context, jobIDs []string, reason string) error
	// Log returns the end of what a finished worker that never connected wrote
	// to stderr, if there is any.
	Log(ctx context.Context, jobID string) (string, error)
}

const (
	binaryName    = "htc-llm-worker"
	bootstrapName = "bootstrap.json"

	stderrName   = "worker.err"
	attrInstance = "HTCLLMInstance"
	attrWorker   = "HTCLLMWorker"
)

var hostRE = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?$`)

// Description writes the submit description for a worker.
func Description(s Spec) (string, error) {
	for _, v := range []string{s.Instance, s.WorkerID, s.Model, s.Deployment, s.ModelURL, s.Requirements} {
		if strings.ContainsAny(v, "\r\n") {
			return "", errors.New("line break in a submit value")
		}
	}
	var b strings.Builder
	p := func(f string, a ...any) { fmt.Fprintf(&b, f+"\n", a...) }

	lower := map[string]bool{}
	keys := make([]string, 0, len(s.Submit))
	for k := range s.Submit {
		keys = append(keys, k)
		lower[strings.ToLower(k)] = true
	}
	sort.Strings(keys)

	if !lower["universe"] {
		if lower["container_image"] || lower["docker_image"] {
			p("universe = container")
		} else {
			p("universe = vanilla")
		}
	}
	// The executable is the worker, not the image's entry point.
	if !lower["docker_override_entrypoint"] && !lower["+dockeroverrideentrypoint"] {
		p("docker_override_entrypoint = true")
	}
	p("executable = %s", binaryName)
	p("arguments = -bootstrap %s", bootstrapName)
	inputs := bootstrapName
	if s.ModelURL != "" {
		inputs += ", " + s.ModelURL
	}
	p("transfer_input_files = %s", inputs)
	p("should_transfer_files = YES")
	p("when_to_transfer_output = ON_EXIT")
	p(`transfer_output_files = ""`)
	p("output = worker.out")
	p("error = %s", stderrName)
	p("kill_sig = SIGTERM")
	// A worker reports over its connection. One that failed stays until the
	// router has fetched its stderr.
	p("leave_in_queue = JobStatus == 4 && ExitCode =!= 0 && time() - EnteredCurrentStatus < 86400")
	if !lower["priority"] {
		p("priority = %d", s.Priority)
	}
	if !lower["batch_name"] && !lower["jobbatchname"] {
		p("batch_name = htc-llm %s", s.Model)
	}
	p("+%s = %q", attrInstance, s.Instance)
	p("+%s = %q", attrWorker, s.WorkerID)
	p("+HTCLLMModel = %q", s.Model)
	p("+HTCLLMDeployment = %q", s.Deployment)
	for _, k := range keys {
		p("%s = %s", k, s.Submit[k])
	}
	var reqs []string
	if r := strings.TrimSpace(s.Requirements); r != "" {
		reqs = append(reqs, "("+r+")")
	}
	avoid := slices.Clone(s.Avoid)
	sort.Strings(avoid)
	for _, m := range avoid {
		if hostRE.MatchString(m) {
			reqs = append(reqs, fmt.Sprintf("(TARGET.Machine =!= %q)", m))
		}
	}
	if len(reqs) > 0 {
		p("requirements = %s", strings.Join(reqs, " && "))
	}
	p("queue 1")
	return b.String(), nil
}
