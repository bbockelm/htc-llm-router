// Package api is the HTTP server clients talk to. It speaks the OpenAI and
// Anthropic inference APIs and passes requests to the engines that implement
// them.
package api

import (
	"bufio"
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/bbockelm/htc-llm-router/internal/config"
	"github.com/bbockelm/htc-llm-router/internal/fleet"
	"github.com/bbockelm/htc-llm-router/internal/metrics"
	"github.com/bbockelm/htc-llm-router/internal/perf"
	"github.com/bbockelm/htc-llm-router/internal/sched"
)

// Server handles client requests.
type Server struct {
	Config *config.Config
	Sched  *sched.Scheduler
	Book   *perf.Book
	// Members lists the workers, for /v1/models and /status.
	Members func() []fleet.Member
	Metrics *metrics.Metrics
	Log     *slog.Logger
	// Keys are the bearer keys accepted; with none, everyone is let in.
	Keys    []string
	Started time.Time
}

// LoadKeys reads one key per line, ignoring blank lines and # comments.
func LoadKeys(file string) ([]string, error) {
	f, err := os.Open(file) //nolint:gosec // the operator names the file
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	var keys []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if k := strings.TrimSpace(sc.Text()); k != "" && !strings.HasPrefix(k, "#") {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 && sc.Err() == nil {
		return nil, fmt.Errorf("%s holds no keys", file)
	}
	return keys, sc.Err()
}

// Handler serves the inference APIs.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	for path, api := range map[string]string{
		"/v1/chat/completions": config.APIChat,
		"/v1/completions":      config.APICompletions,
		"/v1/responses":        config.APIResponses,
		"/v1/messages":         config.APIMessages,
		"/v1/embeddings":       config.APIEmbeddings,
	} {
		mux.HandleFunc("POST "+path, func(w http.ResponseWriter, r *http.Request) { s.infer(w, r, api) })
	}
	mux.HandleFunc("GET /v1/models", s.models)
	mux.HandleFunc("GET /v1/models/{id...}", s.model)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			_, _ = io.WriteString(w, "ok\n")
			return
		}
		if !s.allowed(r) {
			writeError(w, r.URL.Path == "/v1/messages", http.StatusUnauthorized, "authentication_error", "invalid API key")
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func (s *Server) allowed(r *http.Request) bool {
	if len(s.Keys) == 0 {
		return true
	}
	got := r.Header.Get("X-Api-Key")
	if b, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
		got = b
	}
	ok := 0
	for _, k := range s.Keys {
		ok |= subtle.ConstantTimeCompare([]byte(k), []byte(got))
	}
	return ok == 1
}

// errorBody formats an error the way the API's clients expect.
func errorBody(anthropic bool, kind, msg string) []byte {
	e := map[string]any{"message": msg, "type": kind}
	var v any = map[string]any{"error": e}
	if anthropic {
		v = map[string]any{"type": "error", "error": e}
	} else {
		e["code"], e["param"] = kind, nil
	}
	b, _ := json.Marshal(v) // strings only; cannot fail
	return b
}

func writeError(w http.ResponseWriter, anthropic bool, status int, kind, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(append(errorBody(anthropic, kind, msg), '\n'))
}

// user identifies the requester from the front end's headers. A header given
// twice with different names is refused: a proxy that passes on the client's
// headers may have added its own.
func (s *Server) user(r *http.Request) (string, error) {
	for _, h := range s.Config.API.UserHeaders {
		u := ""
		for _, v := range r.Header.Values(h) {
			v = strings.TrimSpace(v)
			if v == "" || v == u {
				continue
			}
			if u != "" {
				return "", fmt.Errorf("more than one user in %s", h)
			}
			if len(v) > 256 || strings.ContainsFunc(v, func(c rune) bool { return !unicode.IsPrint(c) }) {
				return "", fmt.Errorf("bad user name in %s", h)
			}
			u = v
		}
		if u != "" {
			return u, nil
		}
	}
	if u := s.Config.API.DefaultUser; u != "" {
		return u, nil
	}
	return "", fmt.Errorf("no user: the front end must set %s", strings.Join(s.Config.API.UserHeaders, " or "))
}

// class reads the priority header. Of several values the least urgent wins,
// so a client cannot raise what its proxy set.
func (s *Server) class(r *http.Request) (sched.Class, error) {
	var vals []string
	for _, v := range r.Header.Values(s.Config.API.PriorityHeader) {
		for p := range strings.SplitSeq(v, ",") {
			if p = strings.ToLower(strings.TrimSpace(p)); p != "" {
				vals = append(vals, p)
			}
		}
	}
	if len(vals) == 0 {
		vals = []string{s.Config.API.DefaultPriority}
	}
	least := sched.Interactive
	for _, v := range vals {
		c, err := sched.ParseClass(v)
		if err != nil {
			return 0, err
		}
		least = max(least, c)
	}
	return least, nil
}

func (s *Server) infer(w http.ResponseWriter, r *http.Request, api string) {
	anthropic := api == config.APIMessages
	code := 0
	model, class := "", s.Config.API.DefaultPriority
	defer func() {
		s.Metrics.Requests.WithLabelValues(model, class, api, strconv.Itoa(code)).Inc()
	}()
	refuse := func(status int, kind, f string, a ...any) {
		code = status
		writeError(w, anthropic, status, kind, fmt.Sprintf(f, a...))
	}

	user, err := s.user(r)
	if err != nil {
		refuse(http.StatusBadRequest, "invalid_request_error", "%v", err)
		return
	}
	cl, err := s.class(r)
	if err != nil {
		refuse(http.StatusBadRequest, "invalid_request_error", "%s: %v", s.Config.API.PriorityHeader, err)
		return
	}
	class = cl.String()

	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.Config.API.MaxBodyBytes))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			refuse(http.StatusRequestEntityTooLarge, "invalid_request_error", "request is larger than %d bytes", tooBig.Limit)
			return
		}
		code = statusClientGone
		return
	}
	var b body
	if err := json.Unmarshal(raw, &b); err != nil || b == nil {
		refuse(http.StatusBadRequest, "invalid_request_error", "request is not a JSON object")
		return
	}
	m := s.Config.Model(b.str("model"))
	if m == nil {
		refuse(http.StatusNotFound, "model_not_found", "model %q does not exist", b.str("model"))
		return
	}
	model = m.Name
	if !slices.Contains(m.APIs, api) {
		refuse(http.StatusBadRequest, "invalid_request_error", "model %s does not support the %s API", m.Name, api)
		return
	}
	b.set("model", m.Name)
	c := newCall(s, api, user, cl, m, b)
	code = s.run(w, r, c)
	model = c.model.Name
}

// availability is the state of a model, for clients that want to choose one
// that answers at once.
type availability struct {
	// State is ready, starting or cold.
	State   string `json:"state"`
	Workers int    `json:"workers"`
	// Pending is the number of workers on their way.
	Pending int `json:"pending_workers"`
	Slots   int `json:"slots"`
	Running int `json:"running"`
	Queued  int `json:"queued"`
}

type modelEntry struct {
	ID            string       `json:"id"`
	Object        string       `json:"object"`
	Created       int64        `json:"created"`
	OwnedBy       string       `json:"owned_by"`
	Root          string       `json:"root,omitempty"`
	Description   string       `json:"description,omitempty"`
	ContextLength int          `json:"context_length"`
	MaxModelLen   int          `json:"max_model_len"`
	APIs          []string     `json:"apis"`
	Availability  availability `json:"availability"`
}

func (s *Server) entries() []modelEntry {
	members := s.Members()
	var out []modelEntry
	for _, m := range s.Config.Models {
		a := availability{State: "cold"}
		st := s.Sched.Stats(m.Name)
		for _, w := range st.Workers {
			if w.State == sched.Ready.String() {
				a.Workers++
				a.Slots += w.Slots
			}
			a.Running += w.Inflight
		}
		for _, n := range st.Queued {
			a.Queued += n
		}
		for _, w := range members {
			if w.Model == m.Name && !w.InService && w.State != "removing" {
				a.Pending++
			}
		}
		switch {
		case a.Workers > 0:
			a.State = "ready"
		case a.Pending > 0:
			a.State = "starting"
		}
		e := modelEntry{ID: m.Name, Object: "model", Created: s.Started.Unix(), OwnedBy: "htcondor", Description: m.Description,
			ContextLength: m.ContextLength, MaxModelLen: m.ContextLength, APIs: m.APIs, Availability: a}
		out = append(out, e)
		for _, n := range m.Aliases {
			e.ID, e.Root = n, m.Name
			out = append(out, e)
		}
	}
	return out
}

func writeJSON(w http.ResponseWriter, v any) {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetIndent("", "  ")
	if err := e.Encode(v); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(b.Bytes())
}

func (s *Server) models(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, map[string]any{"object": "list", "data": s.entries()})
}

func (s *Server) model(w http.ResponseWriter, r *http.Request) {
	for _, e := range s.entries() {
		if e.ID == r.PathValue("id") {
			writeJSON(w, e)
			return
		}
	}
	writeError(w, false, http.StatusNotFound, "model_not_found", "no such model")
}

// Status serves everything the router knows, for operators.
func (s *Server) Status(w http.ResponseWriter, _ *http.Request) {
	type load struct {
		modelEntry
		InService []sched.WorkerStat `json:"in_service"`
		Users     []sched.UserStat   `json:"users"`
	}
	var ms []load
	for _, e := range s.entries() {
		if e.Root == "" {
			st := s.Sched.Stats(e.ID)
			ms = append(ms, load{e, st.Workers, st.Users})
		}
	}
	writeJSON(w, map[string]any{
		"models": ms, "workers": s.Members(), "profiles": s.Book.All(),
	})
}
