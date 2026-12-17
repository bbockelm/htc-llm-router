// Package fakeengine imitates an inference server, with set speeds and a fixed
// number of slots, for tests and demonstrations without a GPU.
//
// Its output is the words "w0 w1 w2 ...". Asked to continue a partial answer it
// counts on from there, so a test can tell whether a resumed stream is whole.
package fakeengine

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// Engine is the server.
type Engine struct {
	// PrefillTPS and DecodeTPS are tokens per second; decoding is shared by
	// the running requests once there are more than Slots/2 of them.
	PrefillTPS, DecodeTPS float64
	Slots                 int
	// Key is the API key required, if any.
	Key string
	// ReadyAt is when /health starts to succeed.
	ReadyAt time.Time

	running atomic.Int64
	seq     atomic.Int64
}

type message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type request struct {
	Model               string    `json:"model"`
	Messages            []message `json:"messages"`
	Prompt              string    `json:"prompt"`
	Input               any       `json:"input"`
	MaxTokens           int       `json:"max_tokens"`
	MaxCompletionTokens int       `json:"max_completion_tokens"`
	Stream              bool      `json:"stream"`
	StreamOptions       struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
}

// ServeHTTP implements http.Handler.
func (e *Engine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/health" {
		if time.Now().Before(e.ReadyAt) {
			http.Error(w, "loading", http.StatusServiceUnavailable)
			return
		}
		_, _ = fmt.Fprintln(w, "ok")
		return
	}
	if e.Key != "" && r.Header.Get("Authorization") != "Bearer "+e.Key {
		http.Error(w, `{"error":{"message":"bad key"}}`, http.StatusUnauthorized)
		return
	}
	var q request
	if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
		http.Error(w, `{"error":{"message":"bad request"}}`, http.StatusBadRequest)
		return
	}
	e.running.Add(1)
	defer e.running.Add(-1)

	text, next := q.Prompt, 0
	chat := false
	switch r.URL.Path {
	case "/v1/chat/completions", "/v1/messages":
		chat = true
		for _, m := range q.Messages {
			text += m.Content + " "
		}
		if n := len(q.Messages); n > 0 && q.Messages[n-1].Role == "assistant" {
			next = after(q.Messages[n-1].Content)
		}
	case "/v1/completions":
		next = after(q.Prompt)
	case "/v1/embeddings":
		text = fmt.Sprint(q.Input)
	default:
		http.NotFound(w, r)
		return
	}
	if strings.Contains(text, "REJECT") {
		http.Error(w, `{"error":{"message":"rejected"}}`, http.StatusBadRequest)
		return
	}
	prompt := max(len(text)/4, 1)
	if !e.sleep(r, float64(prompt)/e.PrefillTPS) {
		return
	}
	if r.URL.Path == "/v1/embeddings" {
		reply(w, map[string]any{"object": "list", "model": q.Model,
			"data":  []any{map[string]any{"object": "embedding", "index": 0, "embedding": []float64{0.1, 0.2}}},
			"usage": map[string]int{"prompt_tokens": prompt, "total_tokens": prompt}})
		return
	}
	n := max(q.MaxTokens, q.MaxCompletionTokens)
	if n == 0 {
		n = 16
	}
	id, created := fmt.Sprintf("fake-%d", e.seq.Add(1)), time.Now().Unix()
	u := map[string]int{"prompt_tokens": prompt, "completion_tokens": n, "total_tokens": prompt + n}
	if r.URL.Path == "/v1/messages" {
		e.messages(w, r, q, id, next, n, prompt)
		return
	}
	object := "text_completion"
	if chat {
		object = "chat.completion"
	}
	if !q.Stream {
		var b strings.Builder
		for i := range n {
			if !e.token(r) {
				return
			}
			b.WriteString(word(next + i))
		}
		choice := map[string]any{"index": 0, "finish_reason": "length", "text": b.String()}
		if chat {
			choice = map[string]any{"index": 0, "finish_reason": "length", "message": message{"assistant", b.String()}}
		}
		reply(w, map[string]any{"id": id, "object": object, "created": created, "model": q.Model, "choices": []any{choice}, "usage": u})
		return
	}
	send := sender(w)
	event := func(choices []any, usage any) {
		o := object
		if chat {
			o += ".chunk"
		}
		send("", map[string]any{"id": id, "object": o, "created": created, "model": q.Model, "choices": choices, "usage": usage})
	}
	piece := func(s string, finish any) []any {
		if chat {
			d := map[string]string{}
			if s != "" {
				d["content"] = s
			}
			return []any{map[string]any{"index": 0, "delta": d, "finish_reason": finish}}
		}
		return []any{map[string]any{"index": 0, "text": s, "finish_reason": finish}}
	}
	if chat {
		event([]any{map[string]any{"index": 0, "delta": message{Role: "assistant"}, "finish_reason": nil}}, nil)
	}
	for i := range n {
		if !e.token(r) {
			return
		}
		event(piece(word(next+i), nil), nil)
	}
	event(piece("", "length"), nil)
	if q.StreamOptions.IncludeUsage {
		event([]any{}, u)
	}
	_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
}

func (e *Engine) messages(w http.ResponseWriter, r *http.Request, q request, id string, next, n, prompt int) {
	if !q.Stream {
		var b strings.Builder
		for i := range n {
			if !e.token(r) {
				return
			}
			b.WriteString(word(next + i))
		}
		reply(w, map[string]any{"id": id, "type": "message", "role": "assistant", "model": q.Model, "stop_reason": "max_tokens",
			"content": []any{map[string]string{"type": "text", "text": b.String()}},
			"usage":   map[string]int{"input_tokens": prompt, "output_tokens": n}})
		return
	}
	send := sender(w)
	send("message_start", map[string]any{"type": "message_start", "message": map[string]any{"id": id, "role": "assistant",
		"usage": map[string]int{"input_tokens": prompt, "output_tokens": 1}}})
	send("content_block_start", map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]string{"type": "text", "text": ""}})
	for i := range n {
		if !e.token(r) {
			return
		}
		send("content_block_delta", map[string]any{"type": "content_block_delta", "index": 0,
			"delta": map[string]string{"type": "text_delta", "text": word(next + i)}})
	}
	send("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})
	send("message_delta", map[string]any{"type": "message_delta", "delta": map[string]string{"stop_reason": "max_tokens"},
		"usage": map[string]int{"output_tokens": n}})
	send("message_stop", map[string]any{"type": "message_stop"})
}

func word(i int) string { return "w" + strconv.Itoa(i) + " " }

// after returns the number that follows the last word of a partial answer.
func after(s string) int {
	f := strings.Fields(s)
	if len(f) == 0 {
		return 0
	}
	n, err := strconv.Atoi(strings.TrimPrefix(f[len(f)-1], "w"))
	if err != nil {
		return 0
	}
	return n + 1
}

// token waits for one token's time.
func (e *Engine) token(r *http.Request) bool {
	n := float64(e.running.Load())
	full := e.DecodeTPS / max(float64(e.Slots)/2, 1)
	return e.sleep(r, 1/min(full, e.DecodeTPS/n))
}

func (e *Engine) sleep(r *http.Request, seconds float64) bool {
	select {
	case <-time.After(time.Duration(seconds * float64(time.Second))):
		return true
	case <-r.Context().Done():
		return false
	}
}

func reply(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func sender(w http.ResponseWriter) func(string, any) {
	w.Header().Set("Content-Type", "text/event-stream")
	rc := http.NewResponseController(w)
	return func(name string, v any) {
		b, _ := json.Marshal(v)
		if name != "" {
			_, _ = fmt.Fprintf(w, "event: %s\n", name)
		}
		_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
		_ = rc.Flush()
	}
}
