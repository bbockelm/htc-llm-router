package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/bbockelm/htc-llm-router/internal/auth"
	"github.com/bbockelm/htc-llm-router/internal/config"
	"github.com/bbockelm/htc-llm-router/internal/kvhash"
	"github.com/bbockelm/htc-llm-router/internal/sched"
)

const (
	// statusClientGone is recorded, never sent.
	statusClientGone = 499
	// maxResponse bounds a buffered response.
	maxResponse = 256 << 20
	// stall is how long a streaming engine may be silent.
	stall = 5 * time.Minute
	// chargeEvery is how many tokens go by between updates of a user's usage.
	chargeEvery = 16
)

var (
	errStalled  = errors.New("engine stopped answering")
	errCutShort = errors.New("response ended early")
	// errClientGone can be noticed by a write before the request's context ends.
	errClientGone = errors.New("client went away")
)

// call is one client request, over all its attempts.
type call struct {
	s     *Server
	api   string
	model *config.Model
	// fellBackFrom is the model asked for, if another one answers.
	fellBackFrom *config.Model
	user         string
	gateway      string
	class        sched.Class
	body         body
	req          *sched.Request

	streaming bool
	// hold keeps a stream back until it is complete. Batch clients do not
	// watch output arrive, and a held request can be moved at any time.
	hold      bool
	wantUsage bool // the client asked for the usage event
	bytes     int

	// mu guards what headers reads, which a stream's keepalive may call.
	mu      sync.Mutex
	start   time.Time
	waited  time.Duration
	out     *clientStream
	sent    partial
	tries   int
	resumes int
}

// newCall starts a request for m. auto says the client asked for m's
// AutoName: m.AutoModel answers at once if m has no ready worker, in place of
// m's own fallbacks.
func newCall(s *Server, api string, caller auth.Caller, class sched.Class, m *config.Model, auto bool, b body) *call {
	user := caller.User
	c := &call{s: s, api: api, model: m, user: user, gateway: caller.Gateway, class: class, body: b, start: time.Now()}
	c.streaming = b.boolean("stream") && api != config.APIEmbeddings
	c.hold = c.streaming && class == sched.Batch

	if c.streaming && (api == config.APIChat || api == config.APICompletions) {
		// The router needs the token counts whether the client does or not.
		opts := body{}
		_ = json.Unmarshal(b["stream_options"], &opts)
		if opts == nil {
			opts = body{}
		}
		c.wantUsage = opts.boolean("include_usage")
		opts.set("include_usage", true)
		b.set("stream_options", opts)
	}

	parts := promptParts(api, b)
	for _, p := range parts {
		c.bytes += len(p)
	}
	r := &sched.Request{ID: rand.Text(), User: user, Gateway: caller.Gateway, Vouched: caller.Vouched(), Model: m.Name, Class: class}
	r.PromptTokens = min(s.Book.EstimateTokens(m.Name, c.bytes), m.ContextLength)
	if api != config.APIEmbeddings {
		r.Prefix = kvhash.Chain(cacheSalt(m, user), parts...)
		r.ExpectedOutput = s.Book.ExpectedOutput(m.Name, class.String(), outputLimit(b)) * max(b.integer("n"), 1)
	}
	if class == sched.Interactive && fallsBack(api, b) {
		fbs := m.Fallbacks
		r.FallbackAfter, r.FallbackWhenBusy = m.FallbackAfter.D(), m.FallbackWhenBusy
		if auto {
			fbs = []*config.Model{m.AutoModel}
			r.FallbackAfter, r.FallbackWhenBusy = 0, false
		}
		for _, fb := range fbs {
			n := s.Book.EstimateTokens(fb.Name, c.bytes)
			may := caller.MayUse(fb) || (auto && caller.MayUseAuto(m))
			if !slices.Contains(fb.APIs, api) || n > fb.ContextLength || !may {
				continue
			}
			r.Fallbacks = append(r.Fallbacks, sched.Alternative{Model: fb.Name, Prefix: kvhash.Chain(cacheSalt(fb, user), parts...), PromptTokens: n,
				ExpectedOutput: s.Book.ExpectedOutput(fb.Name, class.String(), outputLimit(b)) * max(b.integer("n"), 1)})
		}
	}
	c.req = r
	return c
}

// cacheSalt keeps a model's KV-cache entries apart, and its users' if any
// deployment does.
func cacheSalt(m *config.Model, user string) string {
	for _, d := range m.Deployments {
		if d.Engine.CacheSalt {
			return m.Name + "\x00" + user
		}
	}
	return m.Name
}

// fallsBack reports whether another model may answer the request: it is made
// of messages, not a prompt in one model's template, and does not refer to
// state an engine keeps.
func fallsBack(api string, b body) bool {
	switch api {
	case config.APIChat, config.APIMessages:
		return true
	case config.APIResponses:
		return b.str("previous_response_id") == "" && len(b["conversation"]) == 0
	}
	return false
}

// switchModel follows the request to the model that took it instead, and
// reports whether there was one.
func (c *call) switchModel() bool {
	m := c.s.Config.Model(c.req.Model)
	if m == nil || m == c.model {
		return false
	}
	c.mu.Lock()
	c.fellBackFrom = c.model
	c.model = m
	c.mu.Unlock()
	c.body.set("model", m.Name)
	c.s.Metrics.Fallbacks.WithLabelValues(c.fellBackFrom.Name, m.Name).Inc()
	c.s.Log.Info("request fell back to another model", "request", c.req.ID, "user", c.user, "class", c.class.String(),
		"model", c.fellBackFrom.Name, "to", m.Name, "waited", time.Since(c.start).Round(time.Millisecond))
	return true
}

func (c *call) anthropic() bool { return c.api == config.APIMessages }

func (c *call) headers(h http.Header) {
	c.mu.Lock()
	defer c.mu.Unlock()
	h.Set("X-HTC-Request-Id", c.req.ID)
	h.Set("X-HTC-Queue-Ms", strconv.FormatInt(c.waited.Milliseconds(), 10))
	h.Set("X-HTC-Attempts", strconv.Itoa(c.tries))
	if c.tries > 0 {
		h.Set("X-HTC-Model", c.model.Name)
	}
	if c.fellBackFrom != nil {
		h.Set("X-HTC-Fallback-From", c.fellBackFrom.Name)
	}
}

// run sees a request through and returns its status code.
func (s *Server) run(w http.ResponseWriter, r *http.Request, c *call) (code int) {
	log := s.Log.With("request", c.req.ID, "user", c.user, "gateway", c.gateway, "model", c.model.Name, "class", c.class.String())
	if c.streaming {
		c.out = newClientStream(w, s.Config.API.Keepalive.D(), c.headers)
		defer c.out.close()
	}
	defer func() {
		if code == http.StatusOK {
			s.Metrics.Duration.WithLabelValues(c.model.Name, c.class.String()).Observe(time.Since(c.start).Seconds())
		}
		log.Debug("request done", "code", code, "attempts", c.tries, "queued", c.waited, "took", time.Since(c.start))
	}()

	fail := func(status int, kind, msg string, retryAfter time.Duration) int {
		if c.out != nil {
			c.out.close()
			if c.out.hasStarted() {
				ev := append([]byte("data: "), errorBody(c.anthropic(), kind, msg)...)
				if c.anthropic() {
					ev = append([]byte("event: error\n"), ev...)
				}
				_ = c.out.send(append(ev, "\n\n"...))
				return status
			}
		}
		c.headers(w.Header())
		if retryAfter > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(retryAfter.Seconds()))))
		}
		writeError(w, c.anthropic(), status, kind, msg)
		return status
	}

	failures := 0
	for {
		l, err := s.Sched.Acquire(r.Context(), c.req)
		var throttled *sched.ThrottledError
		switch {
		case err == nil:
		case r.Context().Err() != nil:
			return statusClientGone
		case errors.As(err, &throttled):
			return fail(http.StatusTooManyRequests, "rate_limit_error", throttled.Reason, throttled.RetryAfter)
		case errors.Is(err, sched.ErrForbidden):
			return fail(http.StatusForbidden, "permission_error", err.Error(), 0)
		default:
			return fail(http.StatusServiceUnavailable, "overloaded_error", err.Error(), time.Minute)
		}
		if c.tries == 0 {
			if c.switchModel() {
				log = s.Log.With("request", c.req.ID, "user", c.user, "model", c.model.Name, "requested", c.fellBackFrom.Name, "class", c.class.String())
			}
			c.mu.Lock()
			c.waited = l.Waited
			c.mu.Unlock()
			s.Metrics.QueueWait.WithLabelValues(c.model.Name, c.class.String()).Observe(l.Waited.Seconds())
		}
		c.mu.Lock()
		c.tries++
		c.mu.Unlock()

		status, err := c.attempt(r.Context(), w, l)
		switch {
		case err == nil:
			return status
		case r.Context().Err() != nil || errors.Is(err, errClientGone):
			return statusClientGone
		case errors.Is(err, sched.ErrPreempted):
			continue
		}
		failures++
		reason := "error"
		switch {
		case errors.Is(err, sched.ErrWorkerLost):
			reason = "worker_lost"
		case errors.Is(err, errStalled):
			reason = "stalled"
		}
		log.Warn("attempt failed", "worker", l.Worker.ID, "machine", l.Worker.Machine, "reason", reason, "err", err, "sent_tokens", c.sent.tokens)
		if c.sent.finished {
			// Everything but the end marker arrived.
			_ = c.out.send([]byte("data: [DONE]\n\n"))
			return http.StatusOK
		}
		if c.sent.id != "" || c.sent.tokens > 0 {
			if failures >= s.Config.API.MaxAttempts || !resumable(c.api, c.model, c.body, &c.sent) {
				s.Metrics.Resumes.WithLabelValues(c.model.Name, "impossible").Inc()
				return fail(http.StatusBadGateway, "api_error", "the machine running this request went away; please retry", 0)
			}
			c.resumes++
			s.Metrics.Resumes.WithLabelValues(c.model.Name, "resumed").Inc()
		} else if failures >= s.Config.API.MaxAttempts {
			return fail(http.StatusBadGateway, "api_error", fmt.Sprintf("no worker could answer this request after %d attempts", failures), 0)
		}
		s.Metrics.Retries.WithLabelValues(c.model.Name, reason).Inc()
	}
}

// payload is the request body for one attempt.
func (c *call) payload(d *config.Deployment) ([]byte, error) {
	b := c.body
	if c.resumes > 0 {
		b = resume(c.api, b, &c.sent, d.Engine.Continuation)
	}
	if d.Engine.CacheSalt {
		b = maps.Clone(b)
		h := sha256.Sum256([]byte(c.s.Config.Instance + "\x00" + c.user))
		b.set("cache_salt", hex.EncodeToString(h[:16]))
	}
	return json.Marshal(b)
}

var enginePaths = map[string]string{
	config.APIChat:        "/v1/chat/completions",
	config.APICompletions: "/v1/completions",
	config.APIResponses:   "/v1/responses",
	config.APIMessages:    "/v1/messages",
	config.APIEmbeddings:  "/v1/embeddings",
}

// attempt runs the request on one worker. An error means that nothing final was
// sent to the client.
func (c *call) attempt(client context.Context, w http.ResponseWriter, l *sched.Lease) (status int, err error) {
	outcome := sched.Failed
	ctx, cancel := context.WithCancelCause(client)
	defer cancel(nil)
	stop := context.AfterFunc(l.Context(), func() { cancel(context.Cause(l.Context())) })
	defer stop()
	defer func() {
		if err != nil {
			if cause := context.Cause(ctx); cause != nil {
				err = cause
			}
			if client.Err() != nil || errors.Is(err, errClientGone) || errors.Is(err, sched.ErrPreempted) {
				outcome = sched.Neutral
			}
		}
		l.Release(outcome)
	}()

	d := c.model.Deployment(l.Worker.Key.Deployment)
	if d == nil {
		return 0, errors.New("deployment is gone")
	}
	raw, err := c.payload(d)
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://worker"+enginePaths[c.api], bytes.NewReader(raw))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.anthropic() {
		req.Header.Set("Anthropic-Version", "2023-06-01")
	}
	watchdog := time.AfterFunc(stall, func() {
		if c.streaming {
			cancel(errStalled)
		}
	})
	defer watchdog.Stop()
	started := time.Now()
	resp, err := l.Worker.Transport.RoundTrip(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		msg, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if err != nil {
			return 0, err
		}
		retry := resp.StatusCode >= 500 || resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden ||
			resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusRequestTimeout
		if retry || c.resumes > 0 {
			return 0, fmt.Errorf("engine said %s: %.300s", resp.Status, msg)
		}
		// The request itself is at fault.
		outcome = sched.Succeeded
		if c.out != nil {
			c.out.close()
			if c.out.hasStarted() {
				_ = c.out.send(append(append([]byte("data: "), bytes.ReplaceAll(msg, []byte("\n"), nil)...), "\n\n"...))
				return resp.StatusCode, nil
			}
		}
		c.headers(w.Header())
		w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(msg)
		return resp.StatusCode, nil
	}

	if c.streaming {
		err = c.relay(ctx, l, resp.Body, started, watchdog)
	} else {
		err = c.whole(w, l, resp, started)
	}
	if err != nil {
		return 0, err
	}
	outcome = sched.Succeeded
	return http.StatusOK, nil
}

// whole passes on a response that is not streamed.
func (c *call) whole(w http.ResponseWriter, l *sched.Lease, resp *http.Response, started time.Time) error {
	area0, t0 := l.Area()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil {
		return err
	}
	if len(raw) > maxResponse {
		return errors.New("response too long")
	}
	if n := resp.ContentLength; n >= 0 && int64(len(raw)) != n {
		return errCutShort
	}
	var v struct {
		Usage *rawUsage `json:"usage"`
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return fmt.Errorf("engine sent bad JSON: %w", err)
	}
	if !l.Commit() {
		return sched.ErrPreempted
	}
	var u usage
	v.Usage.merge(&u)
	c.account(l, u)

	// Without a stream there is only the total time to judge the worker by.
	// Engines answer with headers only once the output is done, so the
	// concurrency at the start stands in for the average.
	if area1, t1 := l.Area(); u.output >= 16 {
		n := float64(l.Concurrency)
		if dt := t1.Sub(t0).Seconds(); dt > 1 {
			n = (area1 - area0) / dt
		}
		p := c.s.Book.Get(l.Worker.Key)
		if r := p.DecodeAt(max(int(math.Round(n)), 1)); r > 0 && p.PrefillTPS > 0 {
			want := float64(c.uncached(l, u))/p.PrefillTPS + float64(u.output)/r
			c.s.Sched.ObserveSpeed(l.Worker.ID, want/time.Since(started).Seconds())
		}
	}
	c.headers(w.Header())
	w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
	w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
	_, _ = w.Write(raw)
	return nil
}

func (c *call) uncached(l *sched.Lease, u usage) int {
	if !u.known {
		return max(c.req.PromptTokens-l.CachedTokens, 0)
	}
	if u.cached > 0 {
		return u.prompt - u.cached
	}
	// Not every engine says how much was cached.
	return max(u.prompt-l.CachedTokens, 0)
}

// account settles the bill and records the request's shape.
func (c *call) account(l *sched.Lease, u usage) {
	uncached := c.uncached(l, u)
	if !u.known {
		u.prompt = c.req.PromptTokens
	}
	u.cached = max(u.prompt-uncached, 0)
	l.Charge(u.prompt, u.cached, u.output)
	tokens := func(kind string, n int) {
		c.s.Metrics.Tokens.WithLabelValues(c.model.Name, c.class.String(), kind).Add(float64(n))
	}
	tokens("prompt", u.prompt)
	tokens("cached", u.cached)
	tokens("output", u.output)
	if u.known && c.resumes == 0 {
		c.s.Book.ObserveRequest(c.model.Name, c.class.String(), c.bytes, u.prompt, u.cached, u.output)
	}
}

// relay passes on a stream, or collects it and passes it on at the end.
func (c *call) relay(ctx context.Context, l *sched.Lease, r io.Reader, started time.Time, watchdog *time.Timer) (err error) {
	var (
		er          = newEventReader(r)
		held        [][]byte
		u           usage
		tokens      int
		first, last time.Time
		area0       float64
		blocked0    = c.out.timeBlocked()
		prior       = c.sent.tokens // from earlier attempts
		committed   bool
	)
	defer func() {
		// The client gets what it was sent, and pays for it, however this ends.
		if err != nil && !c.hold && c.sent.tokens > 0 {
			l.Charge(c.req.PromptTokens, min(l.CachedTokens, c.req.PromptTokens), c.sent.tokens)
		}
	}()
	for {
		ev, err := er.next()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return errCutShort
			}
			return err
		}
		watchdog.Reset(stall)
		var ch chunk
		end := terminal(c.api, ev.data, &ch)
		if !end {
			if err := json.Unmarshal(ev.data, &ch); err != nil {
				return fmt.Errorf("engine sent a bad event: %w", err)
			}
			end = terminal(c.api, ev.data, &ch)
		}
		if len(ch.Error) > 0 && string(ch.Error) != "null" && ch.Type != "response.created" {
			return fmt.Errorf("engine reported an error: %.300s", ch.Error)
		}
		ch.Usage.merge(&u)
		if ch.Message != nil {
			ch.Message.Usage.merge(&u)
		}
		if ch.Response != nil {
			ch.Response.Usage.merge(&u)
		}
		if ch.produced() {
			tokens++
			last = time.Now()
			if tokens == 1 {
				first = last
				area0, _ = l.Area()
				c.s.Metrics.TTFT.WithLabelValues(c.model.Name, c.class.String(), l.Worker.Key.Hardware).Observe(first.Sub(started).Seconds())
			}
			if tokens%chargeEvery == 0 && !c.hold {
				l.Charge(0, 0, prior+tokens)
			}
		}

		out := ev.raw
		switch {
		case ch.Usage != nil && len(ch.Choices) == 0 && !c.wantUsage && (c.api == config.APIChat || c.api == config.APICompletions):
			out = nil // asked for by the router
		case c.resumes > 0 && !end:
			if out = splice(ev.data, &ch, c.sent.id, c.sent.created, prior); out != nil {
				out = append(append([]byte("data: "), out...), "\n\n"...)
			}
		}
		if c.hold {
			if out != nil {
				held = append(held, out)
			}
		} else {
			if out != nil {
				if !committed && !l.Commit() {
					return sched.ErrPreempted
				}
				committed = true
				if err := c.out.send(out); err != nil {
					return fmt.Errorf("%w: %w", errClientGone, err)
				}
			}
			c.sent.add(&ch)
		}
		if end {
			break
		}
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
	}

	if !u.known {
		u.output = tokens
	}
	area1, _ := l.Area()
	c.observe(l, u, tokens, started, first, last, area1-area0, c.out.timeBlocked()-blocked0)
	if c.resumes > 0 && u.known {
		u.prompt, u.output = max(u.prompt-prior, 0), u.output+prior
	}
	if c.hold {
		if !l.Commit() {
			return sched.ErrPreempted
		}
		c.account(l, u)
		for _, h := range held {
			if err := c.out.send(h); err != nil {
				return nil //nolint:nilerr // the client left; the work is done
			}
		}
		return nil
	}
	c.account(l, u)
	return nil
}

// observe compares a stream with the worker's profile.
func (c *call) observe(l *sched.Lease, u usage, events int, started, first, last time.Time, area float64, blocked time.Duration) {
	k := l.Worker.Key
	if n := c.uncached(l, u); l.Concurrency == 1 && u.known && n >= 256 && !first.IsZero() {
		c.s.Book.ObservePrefill(k, float64(n)/first.Sub(started).Seconds())
	}
	dt := last.Sub(first)
	// An engine that sends several tokens per event still reports them all in
	// the usage. A client that reads slowly makes the engine look slow.
	n := max(u.output, events)
	if n < 16 || dt <= 0 || blocked > dt/10 {
		return
	}
	conc := max(int(math.Round(area/dt.Seconds())), 1)
	tps := float64(n-1) / dt.Seconds()
	c.s.Metrics.OutputSpeed.WithLabelValues(k.Model, k.Hardware).Observe(tps)
	ratio := c.s.Book.ObserveDecode(k, min(conc, l.Worker.Slots), tps)
	c.s.Metrics.DecodeRatio.WithLabelValues(k.Model, k.Hardware, k.Deployment).Observe(ratio)
	c.s.Sched.ObserveSpeed(l.Worker.ID, ratio)
}
