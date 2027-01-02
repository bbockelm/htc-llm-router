package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bbockelm/htc-llm-router/internal/config"
	"github.com/bbockelm/htc-llm-router/internal/fakeengine"
	"github.com/bbockelm/htc-llm-router/internal/perf"
	"github.com/bbockelm/htc-llm-router/internal/sched"
)

// loadAutoConfig is fallbackConfig with small as big's auto model.
func loadAutoConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg := loadFallbackConfig(t)
	cfg.Model("big").AutoModel = cfg.Model("small")
	return cfg
}

func get(e *fbEnv, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	e.s.Handler().ServeHTTP(w, httptest.NewRequestWithContext(e.t.Context(), http.MethodGet, path, nil))
	return w
}

func autoBody(stream bool) map[string]any {
	b := chatBody(stream, "hello")
	b["model"] = "big-auto"
	return b
}

// A request for big-auto goes to small at once while big has no worker, and
// to big once it has one.
func TestAutoAnswersAtOnce(t *testing.T) {
	cfg := loadAutoConfig(t)
	for _, stream := range []bool{false, true} {
		t.Run(map[bool]string{false: "whole", true: "stream"}[stream], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newFallbackEnv(t, cfg)
				e.worker("small")
				got := e.post("/v1/chat/completions", "interactive", autoBody(stream))
				time.Sleep(time.Second)
				synctest.Wait()
				w := answered(got)
				if w == nil || w.Code != http.StatusOK {
					t.Fatalf("got %v", w)
				}
				for _, m := range models(t, w) {
					if m != "small" {
						t.Fatalf("response names %v", models(t, w))
					}
				}
				if h := w.Header(); !stream && (h.Get("X-HTC-Model") != "small" || h.Get("X-HTC-Fallback-From") != "big" || h.Get("X-HTC-Queue-Ms") != "0") {
					t.Errorf("headers %v", h)
				}
				met := e.s.Metrics
				if n := value(t, met.Fallbacks.WithLabelValues("big", "small")); n != 1 {
					t.Errorf("%v fallbacks counted", n)
				}
				if n := value(t, met.Requests.WithLabelValues("small", "interactive", "chat", "200")); n != 1 {
					t.Errorf("%v requests counted for small", n)
				}
				if st := e.sched.Stats("big"); st.Rate[sched.Interactive] <= 0 || len(st.Users) != 0 {
					t.Errorf("big: arrivals %v, users %+v", st.Rate, st.Users)
				}

				e.worker("big")
				got = e.post("/v1/chat/completions", "interactive", autoBody(stream))
				time.Sleep(time.Second)
				synctest.Wait()
				w = answered(got)
				if w == nil || w.Code != http.StatusOK {
					t.Fatalf("got %v", w)
				}
				if ms := models(t, w); len(ms) == 0 || ms[0] != "big" || w.Header().Get("X-HTC-Fallback-From") != "" {
					t.Errorf("models %v, headers %v", ms, w.Header())
				}
			})
		})
	}
}

// big-auto does not use big's FALLBACK, and a request that may not fall back
// waits for big.
func TestAutoWaitsForTheModel(t *testing.T) {
	cfg := loadAutoConfig(t)
	for _, x := range []struct {
		name, priority, warm string
	}{
		{"batch", "batch", "small"},
		{"not the auto model", "interactive", "tiny"},
	} {
		t.Run(x.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newFallbackEnv(t, cfg)
				e.worker(x.warm)
				got := e.post("/v1/chat/completions", x.priority, autoBody(false))
				time.Sleep(5 * time.Minute)
				synctest.Wait()
				if w := answered(got); w != nil {
					t.Fatalf("answered by %v", w.Header().Get("X-HTC-Model"))
				}
				e.worker("big")
				time.Sleep(time.Second)
				synctest.Wait()
				if w := answered(got); w == nil || w.Code != http.StatusOK || w.Header().Get("X-HTC-Model") != "big" {
					t.Fatalf("got %v", w)
				}
			})
		})
	}
}

// big-auto is listed after big's aliases, with big as its root.
func TestAutoIsListed(t *testing.T) {
	cfg := loadAutoConfig(t)
	e := newFallbackEnv(t, cfg)
	var v struct {
		Data []struct{ ID, Root string }
	}
	w := get(e, "/v1/models")
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, m := range v.Data {
		ids = append(ids, m.ID+"<"+m.Root)
	}
	if want := []string{"big<", "big-auto<big", "small<", "tiny<"}; !slices.Equal(ids, want) {
		t.Errorf("models %v, want %v", ids, want)
	}
	if w := get(e, "/v1/models/big-auto"); w.Code != http.StatusOK {
		t.Errorf("/v1/models/big-auto: %d", w.Code)
	}
	if w := get(e, "/v1/models/small-auto"); w.Code != http.StatusNotFound {
		t.Errorf("/v1/models/small-auto: %d", w.Code)
	}
	for _, e := range e.s.entries(nil) {
		if e.ID == "big-auto" && e.Root != "big" {
			t.Errorf("status entry %+v", e)
		}
	}
}

// A model's auto name is for the callers who may use the model.
func TestAutoRestricted(t *testing.T) {
	e := restrictedEnv(t, true)
	e.s.Config.Model("sealed").AutoModel = e.s.Config.Model("open")
	for _, c := range []struct {
		user string
		may  bool
	}{{"alice", true}, {"bob", false}} {
		var v struct{ Data []struct{ ID string } }
		if err := json.Unmarshal(e.do(http.MethodGet, "/v1/models", c.user, "", nil).Body.Bytes(), &v); err != nil {
			t.Fatal(err)
		}
		listed := slices.ContainsFunc(v.Data, func(m struct{ ID string }) bool { return m.ID == "sealed-auto" })
		if listed != c.may {
			t.Errorf("%s: sealed-auto listed %v", c.user, listed)
		}
		w := e.do(http.MethodGet, "/v1/models/sealed-auto", c.user, "", nil)
		if (w.Code == http.StatusOK) != c.may {
			t.Errorf("%s: /v1/models/sealed-auto: %d", c.user, w.Code)
		}
		w = e.do(http.MethodPost, "/v1/chat/completions", c.user, "", chatFor("sealed-auto"))
		if c.may && w.Code != http.StatusOK || !c.may && !forbidden(t, w) {
			t.Errorf("%s: %d %s", c.user, w.Code, w.Body)
		}
	}
}

// A token may name a model's AutoName, which stands for the model, and
// warming the AutoName warms the model.
func TestAutoInTokensAndWarm(t *testing.T) {
	e := newTokenEnv(t)
	e.s.Config.Model("big").AutoModel = e.s.Config.Model("small")
	secret, _ := e.create(map[string]any{"kind": "user", "user": "alice", "models": []string{"big-auto"}, "warm": []string{"big-auto"}})
	auth := []string{"Authorization", "Bearer " + secret}
	var v struct{ Data []struct{ ID string } }
	if err := json.Unmarshal(e.do(e.api, http.MethodGet, "/v1/models", nil, auth...).Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, m := range v.Data {
		ids = append(ids, m.ID)
	}
	if want := []string{"big", "large", "big-auto"}; !slices.Equal(ids, want) {
		t.Errorf("models %v, want %v", ids, want)
	}
	var wr warmResponse
	w := e.do(e.api, http.MethodPost, "/v1/models/big-auto/warm", map[string]any{"seconds": 60}, auth...)
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &wr) != nil || wr.Model != "big" {
		t.Errorf("warm big-auto: %d %s", w.Code, w.Body)
	}
	if ls := e.s.Leases(); len(ls) != 1 || ls[0].Model != "big" {
		t.Errorf("leases %+v", ls)
	}
	if w := e.do(e.admin, http.MethodPost, "/admin/tokens", map[string]any{"kind": "user", "user": "bob", "models": []string{"small-auto"}},
		"X-Forwarded-Email", "admin@example.org"); w.Code != http.StatusBadRequest {
		t.Errorf("a token for small-auto: %d %s", w.Code, w.Body)
	}
}

// A token that names big-auto lets small answer requests for big-auto, and
// not requests for small.
func TestAutoTokenAllowsTheAutoModelThroughAuto(t *testing.T) {
	e := newTokenEnv(t)
	e.s.Config.Model("big").AutoModel = e.s.Config.Model("small")
	e.s.Sched.AddWorker(&sched.Worker{ID: "small-w", Key: perf.Key{Hardware: "h", Model: "small", Deployment: "d"}, Slots: 1, KVBlocks: 100,
		Transport: engine{&fakeengine.Engine{PrefillTPS: 1e6, DecodeTPS: 1e6, Slots: 1}}})
	secret, _ := e.create(map[string]any{"kind": "user", "user": "alice", "models": []string{"big-auto"}})
	chat := func(model string) *httptest.ResponseRecorder {
		return e.do(e.api, http.MethodPost, "/v1/chat/completions", map[string]any{"model": model, "max_tokens": 1,
			"messages": []map[string]string{{"role": "user", "content": "hi"}}}, "Authorization", "Bearer "+secret, "X-HTC-Priority", "interactive")
	}
	if w := chat("big-auto"); w.Code != http.StatusOK || w.Header().Get("X-HTC-Model") != "small" || w.Header().Get("X-HTC-Fallback-From") != "big" {
		t.Errorf("big-auto: %d %v %s", w.Code, w.Header(), w.Body)
	}
	if w := chat("small"); w.Code != http.StatusForbidden {
		t.Errorf("small: %d %s", w.Code, w.Body)
	}
}
