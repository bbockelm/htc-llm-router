package fleet

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bbockelm/htc-llm-router/internal/config"
)

// result is what a benchmark measured.
type result struct {
	prefill float64
	decode  map[int]float64 // concurrency to tokens/s per request
}

const benchTimeout = 5 * time.Minute

// benchmark measures an engine nobody else is using yet. With full unset it only
// takes one reading of each kind, to compare with the profile.
func benchmark(ctx context.Context, rt http.RoundTripper, m *config.Model, slots int, full bool) (result, error) {
	ctx, cancel := context.WithTimeout(ctx, benchTimeout)
	defer cancel()
	b := bench{rt: rt, m: m}
	switch {
	case slices.Contains(m.APIs, config.APIChat):
		b.path = "/v1/chat/completions"
	case slices.Contains(m.APIs, config.APICompletions):
		b.path = "/v1/completions"
	case slices.Contains(m.APIs, config.APIEmbeddings):
		b.path = "/v1/embeddings"
	default:
		return result{}, errNoBenchmark
	}
	res := result{decode: map[int]float64{}}
	words := min(2000, m.ContextLength/4)
	if !full {
		words = min(words, 500)
	}
	// The first requests pay for lazy initialization, such as GPU kernels
	// compiled on first use, so an untimed request runs a prompt as long as
	// the timed one and generates a few tokens: the first token comes from
	// the prompt pass, and only the ones after it run the decode step.
	// A word is a token or more, depending on the vocabulary: shorten the
	// prompt until the engine takes it.
	const warmTokens = 8
	_, err := b.once(ctx, words, warmTokens)
	for errors.Is(err, errRejected) && words > 16 {
		words /= 2
		_, err = b.once(ctx, words, warmTokens)
	}
	if err != nil {
		return res, fmt.Errorf("engine does not answer: %w", err)
	}
	r, err := b.once(ctx, words, 1)
	if err != nil {
		return res, err
	}
	res.prefill = float64(r.prompt) / r.total.Seconds()
	if b.path == "/v1/embeddings" {
		return res, nil
	}
	levels := []int{1}
	if full {
		for n := 2; n < slots; n *= 2 {
			levels = append(levels, n)
		}
		if slots > 1 {
			levels = append(levels, slots)
		}
	}
	for _, n := range levels {
		tps, err := b.decode(ctx, n)
		if err != nil {
			if len(res.decode) > 0 {
				break // a slow machine ran out of time; what there is will do
			}
			return res, err
		}
		res.decode[n] = tps
	}
	return res, nil
}

var (
	errNoBenchmark = errors.New("no API of this model can be benchmarked")
	// errRejected is a 400 from the engine, such as for a prompt too long.
	errRejected = errors.New("engine rejected the request")
)

type bench struct {
	rt   http.RoundTripper
	m    *config.Model
	path string
}

type reading struct {
	prompt, output     int
	total, first, last time.Duration
}

// prompt returns random words, so that no cache has seen them.
func prompt(words int) string {
	var b strings.Builder
	for range words {
		for range 2 {
			b.WriteByte("bdfgklmnprstvz"[rand.IntN(14)]) //nolint:gosec // not a secret
			b.WriteByte("aeiou"[rand.IntN(5)])           //nolint:gosec // not a secret
		}
		b.WriteByte(' ')
	}
	return b.String()
}

func (b bench) decode(ctx context.Context, n int) (float64, error) {
	const tokens = 64
	var wg sync.WaitGroup
	rates := make([]float64, n)
	errs := make([]error, n)
	for i := range n {
		wg.Go(func() {
			r, err := b.once(ctx, 32, tokens)
			if err == nil && (r.output < 2 || r.last <= r.first) {
				err = errors.New("too little output to time")
			}
			if err != nil {
				errs[i] = err
				return
			}
			rates[i] = float64(r.output-1) / (r.last - r.first).Seconds()
		})
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return 0, err
	}
	sum := 0.0
	for _, r := range rates {
		sum += r
	}
	return sum / float64(n), nil
}

func (b bench) once(ctx context.Context, words, maxTokens int) (reading, error) {
	var r reading
	text := prompt(words)
	body := map[string]any{"model": b.m.Name}
	switch b.path {
	case "/v1/embeddings":
		body["input"] = text
	case "/v1/completions":
		body["prompt"] = text
	default:
		body["messages"] = []map[string]string{{"role": "user", "content": text}}
	}
	stream := b.path != "/v1/embeddings"
	if stream {
		body["max_tokens"] = maxTokens
		body["temperature"] = 0
		body["ignore_eos"] = true
		body["stream"] = true
		body["stream_options"] = map[string]any{"include_usage": true}
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return r, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://worker"+b.path, bytes.NewReader(raw))
	if err != nil {
		return r, err
	}
	req.Header.Set("Content-Type", "application/json")
	start := time.Now()
	resp, err := b.rt.RoundTrip(req)
	if err != nil {
		return r, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		err := fmt.Errorf("engine said %s: %s", resp.Status, msg)
		if resp.StatusCode == http.StatusBadRequest {
			err = fmt.Errorf("%w: %w", errRejected, err)
		}
		return r, err
	}
	type usage struct {
		Prompt int `json:"prompt_tokens"`
		Output int `json:"completion_tokens"`
	}
	var last struct {
		Usage   *usage            `json:"usage"`
		Choices []json.RawMessage `json:"choices"`
	}
	if !stream {
		if err := json.NewDecoder(resp.Body).Decode(&last); err != nil {
			return r, err
		}
	} else {
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(nil, 1<<20)
		events := 0
		for sc.Scan() {
			data, ok := bytes.CutPrefix(sc.Bytes(), []byte("data:"))
			if !ok || bytes.Contains(data, []byte("[DONE]")) {
				continue
			}
			u := last.Usage
			last.Usage, last.Choices = nil, nil
			if err := json.Unmarshal(data, &last); err != nil {
				return r, err
			}
			if last.Usage == nil {
				last.Usage = u
			}
			// The first event may carry only the role; timing from the first
			// with text needs one more field than it is worth.
			if len(last.Choices) > 0 && !bytes.Contains(data, []byte(`"finish_reason":"`)) {
				events++
				r.last = time.Since(start)
				if events == 1 {
					r.first = r.last
				}
			}
		}
		if err := sc.Err(); err != nil {
			return r, err
		}
		r.output = events
	}
	r.total = time.Since(start)
	r.prompt = words * 2
	if last.Usage != nil {
		r.prompt = max(last.Usage.Prompt, 1)
		if last.Usage.Output > 0 {
			r.output = last.Usage.Output
		}
	}
	return r, nil
}
