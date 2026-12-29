package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/bbockelm/htc-llm-router/internal/config"
	"github.com/bbockelm/htc-llm-router/internal/fairshare"
	"github.com/bbockelm/htc-llm-router/internal/fakeengine"
	"github.com/bbockelm/htc-llm-router/internal/fleet"
	"github.com/bbockelm/htc-llm-router/internal/metrics"
	"github.com/bbockelm/htc-llm-router/internal/perf"
	"github.com/bbockelm/htc-llm-router/internal/sched"
)

// big falls back to tiny, then small. tiny has a short context and only chat.
const fallbackConfig = `
LLM_ROUTER_WORKER_LISTEN = :1
LLM_ROUTER_WORKER_ADVERTISE = h:1
LLM_ROUTER_WORKER_BINARIES = linux/arm64=/w
LLM_ROUTER_STATE_DIR = /s
LLM_ROUTER_DEFAULT_USER = u
LLM_ROUTER_MODELS = big small tiny
LLM_MODEL_big_APIS = chat completions messages
LLM_MODEL_big_FALLBACK = tiny small
LLM_MODEL_big_DEPLOYMENTS = d
LLM_MODEL_small_APIS = chat completions messages
LLM_MODEL_small_FALLBACK = tiny
LLM_MODEL_small_DEPLOYMENTS = d
LLM_MODEL_tiny_APIS = chat
LLM_MODEL_tiny_CONTEXT_LENGTH = 64
LLM_MODEL_tiny_DEPLOYMENTS = d
LLM_DEPLOYMENT_d_ENGINE_COMMAND = x
LLM_DEPLOYMENT_d_SLOTS = 1
`

func loadFallbackConfig(t *testing.T) *config.Config {
	t.Helper()
	f := filepath.Join(t.TempDir(), "condor_config")
	if err := os.WriteFile(f, []byte(fallbackConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := config.Load(config.Options{File: f})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// engine runs a fake engine in the caller's goroutine.
type engine struct{ e *fakeengine.Engine }

func (e engine) RoundTrip(r *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	e.e.ServeHTTP(rec, r)
	return rec.Result(), nil
}

type fbEnv struct {
	t     *testing.T
	s     *Server
	sched *sched.Scheduler
	log   *syncBuffer
}

func newFallbackEnv(t *testing.T, cfg *config.Config) *fbEnv {
	book := perf.NewBook(cfg.Models, nil)
	ledgers := fairshare.Ledgers{}
	for _, m := range cfg.Models {
		ledgers[m.Name] = fairshare.New(time.Hour, 1, nil)
	}
	sc := sched.New(cfg.Models, cfg.Queue, book, ledgers, func(string) sched.Outlook { return sched.Outlook{Growable: true} }, sched.Events{})
	log := &syncBuffer{}
	return &fbEnv{t: t, sched: sc, log: log, s: &Server{Config: cfg, Sched: sc, Book: book, Members: func() []fleet.Member { return nil },
		Metrics: metrics.New(), Log: slog.New(slog.NewTextHandler(log, nil)), Started: time.Now()}}
}

func (e *fbEnv) worker(model string) {
	e.sched.AddWorker(&sched.Worker{ID: model + "-w", Key: perf.Key{Hardware: "h", Model: model, Deployment: "d"}, Slots: 1, KVBlocks: 100,
		Transport: engine{&fakeengine.Engine{PrefillTPS: 1e6, DecodeTPS: 1000, Slots: 1}}})
}

func (e *fbEnv) post(path, priority string, body map[string]any) <-chan *httptest.ResponseRecorder {
	raw, _ := json.Marshal(body)
	r := httptest.NewRequestWithContext(e.t.Context(), http.MethodPost, path, bytes.NewReader(raw))
	r.Header.Set("X-HTC-Priority", priority)
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		w := httptest.NewRecorder()
		e.s.Handler().ServeHTTP(w, r)
		done <- w
	}()
	synctest.Wait()
	return done
}

func answered(ch <-chan *httptest.ResponseRecorder) *httptest.ResponseRecorder {
	select {
	case w := <-ch:
		return w
	default:
		return nil
	}
}

func chatBody(stream bool, text string) map[string]any {
	return map[string]any{"model": "big", "max_tokens": 8, "stream": stream,
		"messages": []map[string]string{{"role": "user", "content": text}}}
}

// models lists the model of the response, or of each event of a stream.
func models(t *testing.T, w *httptest.ResponseRecorder) []string {
	t.Helper()
	var out []string
	body := w.Body.String()
	if !strings.HasPrefix(w.Header().Get("Content-Type"), "text/event-stream") {
		var v struct{ Model string }
		if err := json.Unmarshal([]byte(body), &v); err != nil {
			t.Fatalf("%v: %s", err, body)
		}
		return []string{v.Model}
	}
	er := newEventReader(strings.NewReader(body))
	for {
		ev, err := er.next()
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		var v struct{ Model string }
		if json.Unmarshal(ev.data, &v) == nil && v.Model != "" {
			out = append(out, v.Model)
		}
	}
}

func value(t *testing.T, c prometheus.Counter) float64 {
	t.Helper()
	var m dto.Metric
	if err := c.Write(&m); err != nil {
		t.Fatal(err)
	}
	return m.GetCounter().GetValue()
}

func series(c prometheus.Collector) int {
	ch := make(chan prometheus.Metric, 1000)
	c.Collect(ch)
	close(ch)
	return len(ch)
}

func TestChatFallsBack(t *testing.T) {
	cfg := loadFallbackConfig(t)
	for _, stream := range []bool{false, true} {
		t.Run(map[bool]string{false: "whole", true: "stream"}[stream], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newFallbackEnv(t, cfg)
				e.worker("small")
				got := e.post("/v1/chat/completions", "interactive", chatBody(stream, "hello"))
				time.Sleep(time.Minute - time.Second)
				synctest.Wait()
				if answered(got) != nil {
					t.Fatal("answered before the fallback wait")
				}
				time.Sleep(2 * time.Second)
				synctest.Wait()
				w := answered(got)
				if w == nil || w.Code != http.StatusOK {
					t.Fatalf("got %v", w)
				}
				ms := models(t, w)
				if len(ms) == 0 {
					t.Fatal("no model in the response")
				}
				for _, m := range ms {
					if m != "small" {
						t.Fatalf("response names %v", ms)
					}
				}
				h := w.Header()
				if stream {
					// The keepalive sent the headers before the fallback.
					if h.Get("X-HTC-Model") != "" || h.Get("X-HTC-Fallback-From") != "" {
						t.Errorf("headers %v", h)
					}
				} else if h.Get("X-HTC-Model") != "small" || h.Get("X-HTC-Fallback-From") != "big" || h.Get("X-HTC-Queue-Ms") != "60000" {
					t.Errorf("headers %v", h)
				}
				met := e.s.Metrics
				if n := value(t, met.Fallbacks.WithLabelValues("big", "small")); n != 1 {
					t.Errorf("%v fallbacks counted", n)
				}
				if n := value(t, met.Requests.WithLabelValues("small", "interactive", "chat", "200")); n != 1 {
					t.Errorf("%v requests counted for small", n)
				}
				if n := value(t, met.Tokens.WithLabelValues("small", "interactive", "output")); n != 8 {
					t.Errorf("%v output tokens counted for small", n)
				}
				if n := series(met.Requests) + series(met.Tokens); n != 4 {
					t.Errorf("%d series; something was counted for big", n)
				}
				if n := strings.Count(e.log.String(), "request fell back"); n != 1 {
					t.Errorf("%d fallback log lines:\n%s", n, e.log)
				}
				for _, u := range e.sched.Stats("big").Users {
					t.Errorf("big has user %+v", u)
				}
				if us := e.sched.Stats("small").Users; len(us) != 1 || us[0].Usage <= 0 {
					t.Errorf("small users %+v", us)
				}
			})
		})
	}
}

// These wait for big, though small can take them.
func TestRequestsThatDoNotFallBack(t *testing.T) {
	cfg := loadFallbackConfig(t)
	for _, x := range []struct {
		name, path, priority string
		warm                 string
		body                 map[string]any
	}{
		{"completions", "/v1/completions", "interactive", "small", map[string]any{"model": "big", "prompt": "hello", "max_tokens": 8}},
		{"batch", "/v1/chat/completions", "batch", "small", chatBody(false, "hello")},
		{"an api the fallback lacks", "/v1/messages", "interactive", "tiny",
			map[string]any{"model": "big", "max_tokens": 8, "messages": []map[string]string{{"role": "user", "content": "hello"}}}},
		{"too long for the fallback", "/v1/chat/completions", "interactive", "tiny", chatBody(false, strings.Repeat("word ", 100))},
	} {
		t.Run(x.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newFallbackEnv(t, cfg)
				e.worker(x.warm)
				got := e.post(x.path, x.priority, x.body)
				time.Sleep(5 * time.Minute)
				synctest.Wait()
				if w := answered(got); w != nil {
					t.Fatalf("answered by %v: %s", w.Header().Get("X-HTC-Model"), w.Body)
				}
				e.worker("big")
				time.Sleep(time.Second)
				synctest.Wait()
				w := answered(got)
				if w == nil || w.Code != http.StatusOK {
					t.Fatalf("got %v", w)
				}
				if m := models(t, w); len(m) != 1 || m[0] != "big" || w.Header().Get("X-HTC-Model") != "big" || w.Header().Get("X-HTC-Fallback-From") != "" {
					t.Errorf("models %v, headers %v", m, w.Header())
				}
				if n := series(e.s.Metrics.Fallbacks); n != 0 {
					t.Errorf("%d fallback series", n)
				}
			})
		})
	}
}

// With FALLBACK_WHEN_BUSY, a request waiting for big's busy worker falls back.
func TestChatFallsBackFromABusyModel(t *testing.T) {
	cfg := loadFallbackConfig(t)
	cfg.Model("big").FallbackWhenBusy = true
	synctest.Test(t, func(t *testing.T) {
		e := newFallbackEnv(t, cfg)
		e.worker("big")
		e.worker("small")
		hold, err := e.sched.Acquire(t.Context(), &sched.Request{ID: "hold", User: "other", Model: "big", Class: sched.Interactive, PromptTokens: 1, ExpectedOutput: 1})
		if err != nil {
			t.Fatal(err)
		}
		defer hold.Release(sched.Succeeded)
		got := e.post("/v1/chat/completions", "interactive", chatBody(false, "hello"))
		time.Sleep(time.Minute - time.Second)
		synctest.Wait()
		if w := answered(got); w != nil {
			t.Fatalf("answered before the fallback wait by %s", w.Header().Get("X-HTC-Model"))
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		w := answered(got)
		if w == nil || w.Code != http.StatusOK {
			t.Fatalf("got %v", w)
		}
		if h := w.Header(); h.Get("X-HTC-Model") != "small" || h.Get("X-HTC-Fallback-From") != "big" {
			t.Errorf("headers %v", h)
		}
	})
}

// The client leaving while the request may fall back leaves nothing behind.
func TestClientLeavesWhileWaitingToFallBack(t *testing.T) {
	cfg := loadFallbackConfig(t)
	synctest.Test(t, func(t *testing.T) {
		e := newFallbackEnv(t, cfg)
		ctx, cancel := context.WithCancel(t.Context())
		raw, _ := json.Marshal(chatBody(false, "hello"))
		r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions", bytes.NewReader(raw))
		done := make(chan struct{})
		go func() {
			e.s.Handler().ServeHTTP(httptest.NewRecorder(), r)
			close(done)
		}()
		time.Sleep(2 * time.Minute)
		cancel()
		<-done
		e.worker("small")
		if st := e.sched.Stats("big"); st.Queued[sched.Interactive] != 0 {
			t.Errorf("still queued: %+v", st.Queued)
		}
		if st := e.sched.Stats("small"); st.Workers[0].Inflight != 0 {
			t.Error("the request went to small after the client left")
		}
	})
}
