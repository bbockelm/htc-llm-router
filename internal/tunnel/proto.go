// Package tunnel connects workers to the router.
//
// A worker always makes the connection, because a desktop cannot accept one. It
// reaches the router directly or through an HTCondor connection broker, and in
// both cases speaks TLS to it: the worker knows the router by the hash of its
// key, and the router knows the worker by a secret only its job was given. After
// one message each way the roles turn around, and the router sends HTTP/2
// requests down the connection.
package tunnel

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"
)

const (
	alpn       = "htc-llm-worker/1"
	serverName = "htc-llm-router"
	maxMessage = 1 << 20
	// helloTimeout bounds TLS and the first exchange.
	helloTimeout = 20 * time.Second
	// pingAfter and pingTimeout detect a peer that vanished without closing.
	pingAfter   = 10 * time.Second
	pingTimeout = 10 * time.Second
)

// ExitUnreachable is a worker's exit status when it never reached the router.
// The job's stderr then has the only account of why.
const ExitUnreachable = 3

// Bootstrap is the file a job is given. It contains secrets.
type Bootstrap struct {
	Instance string `json:"instance"`
	WorkerID string `json:"worker_id"`
	Secret   string `json:"secret"`
	// RouterPin is the hex SHA-256 of the router's public key.
	RouterPin string    `json:"router_pin"`
	Endpoints Endpoints `json:"endpoints"`

	Model         string            `json:"model"`
	Deployment    string            `json:"deployment"`
	ModelPath     string            `json:"model_path,omitempty"`
	ContextLength int               `json:"context_length"`
	Slots         int               `json:"slots"`
	Command       []string          `json:"command"`
	Env           map[string]string `json:"env,omitempty"`
	HealthPath    string            `json:"health_path"`

	StartupTimeout time.Duration `json:"startup_timeout"`
	OrphanTimeout  time.Duration `json:"orphan_timeout"`
	Grace          time.Duration `json:"grace"`
	// DrainLimit bounds how long a worker whose machine is reclaiming its slot
	// lets requests finish.
	DrainLimit time.Duration `json:"drain_limit,omitempty"`
	// Hardware overrides what the worker detects.
	Hardware     string `json:"hardware,omitempty"`
	ReliableAttr string `json:"reliable_attr,omitempty"`
}

// Endpoints says where the router can be reached.
type Endpoints struct {
	// Direct are host:port addresses.
	Direct []string `json:"direct,omitempty"`
	// CCB are broker#id contacts.
	CCB []string `json:"ccb,omitempty"`
	// CCBToken is an IDTOKEN for the broker.
	CCBToken string `json:"ccb_token,omitempty"`
}

// Hello is the worker's first message.
type Hello struct {
	WorkerID string `json:"worker_id"`
	Secret   string `json:"secret"`
	Machine  string `json:"machine"`
	Hardware string `json:"hardware"`
	Reliable bool   `json:"reliable"`
	Version  string `json:"version"`
}

// Welcome is the router's answer.
type Welcome struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

// State is what a worker is doing.
type State string

// Worker states.
const (
	Starting State = "starting"
	Ready    State = "ready"
	Draining State = "draining"
	Failed   State = "failed"
)

// Status is one line of the stream at WatchPath.
type Status struct {
	State State `json:"state"`
	// Detail explains a failure, with the end of the engine's log, or says
	// why the worker is draining.
	Detail string `json:"detail,omitempty"`
	// Exiting, with Draining, means the worker ends its job once its requests
	// are done, and HTCondor does not run the job again.
	Exiting bool `json:"exiting,omitempty"`
}

const (
	// WatchPath streams Status lines, at least one per WatchInterval.
	WatchPath = "/_worker/watch"
	// WatchInterval is the longest a healthy worker is silent.
	WatchInterval = 5 * time.Second
)

// ErrRefused means the router answered and does not want this worker.
var ErrRefused = errors.New("refused by the router")

// HashSecret is how the router stores a worker's secret.
func HashSecret(s string) []byte {
	h := sha256.Sum256([]byte(s))
	return h[:]
}

func writeMessage(w io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	buf := binary.BigEndian.AppendUint32(make([]byte, 0, len(b)+4), uint32(len(b))) //nolint:gosec // far below 4 GiB
	_, err = w.Write(append(buf, b...))
	return err
}

func readMessage(r io.Reader, v any) error {
	var n [4]byte
	if _, err := io.ReadFull(r, n[:]); err != nil {
		return err
	}
	size := binary.BigEndian.Uint32(n[:])
	if size > maxMessage {
		return fmt.Errorf("message of %d bytes is too long", size)
	}
	b := make([]byte, size)
	if _, err := io.ReadFull(r, b); err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}
