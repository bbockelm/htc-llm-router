package api

import (
	"bytes"
	"encoding/json"
	"maps"
	"strings"

	"github.com/bbockelm/htc-llm-router/internal/config"
)

// body is a request body with only its top level decoded.
type body map[string]json.RawMessage

func (b body) str(k string) string {
	var s string
	_ = json.Unmarshal(b[k], &s)
	return s
}

func (b body) boolean(k string) bool {
	var v bool
	_ = json.Unmarshal(b[k], &v)
	return v
}

func (b body) integer(k string) int {
	var v float64
	_ = json.Unmarshal(b[k], &v)
	return int(v)
}

func (b body) set(k string, v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(err) // only plain values get here
	}
	b[k] = raw
}

// has reports whether a field is present and not null.
func (b body) has(k string) bool {
	v := bytes.TrimSpace(b[k])
	return len(v) > 0 && !bytes.Equal(v, []byte("null"))
}

// elements splits an array; anything else is one element.
func (b body) elements(k string) [][]byte {
	var a []json.RawMessage
	if json.Unmarshal(b[k], &a) != nil {
		if len(b[k]) == 0 {
			return nil
		}
		return [][]byte{b[k]}
	}
	out := make([][]byte, len(a))
	for i, e := range a {
		out[i] = e
	}
	return out
}

// promptParts returns the prompt in the order engines lay it out, so that
// requests that share a beginning share it here too.
func promptParts(api string, b body) [][]byte {
	var keys []string
	switch api {
	case config.APIChat:
		keys = []string{"tools", "messages"}
	case config.APICompletions:
		keys = []string{"prompt"}
	case config.APIResponses:
		keys = []string{"tools", "instructions", "input"}
	case config.APIMessages:
		keys = []string{"tools", "system", "messages"}
	case config.APIEmbeddings:
		keys = []string{"input"}
	}
	var out [][]byte
	for _, k := range keys {
		out = append(out, b.elements(k)...)
	}
	return out
}

func outputLimit(b body) int {
	for _, k := range []string{"max_completion_tokens", "max_tokens", "max_output_tokens"} {
		if n := b.integer(k); n > 0 {
			return n
		}
	}
	return 0
}

// usage is token counts, whatever the API calls them.
type usage struct {
	prompt, cached, output int
	known                  bool
}

type rawUsage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	PromptDetails    *struct {
		Cached int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
	InputDetails *struct {
		Cached int `json:"cached_tokens"`
	} `json:"input_tokens_details"`
	CacheRead     int `json:"cache_read_input_tokens"`
	CacheCreation int `json:"cache_creation_input_tokens"`
}

func (r *rawUsage) merge(u *usage) {
	if r == nil {
		return
	}
	p := r.PromptTokens + r.InputTokens + r.CacheRead + r.CacheCreation
	c := r.CacheRead
	if r.PromptDetails != nil {
		c += r.PromptDetails.Cached
	}
	if r.InputDetails != nil {
		c += r.InputDetails.Cached
	}
	o := r.CompletionTokens + r.OutputTokens
	u.prompt, u.cached, u.output = max(u.prompt, p), max(u.cached, c), max(u.output, o)
	u.known = u.known || p+o > 0
}

// chunk is the part of a streamed event the router looks at, for every API.
type chunk struct {
	ID      string          `json:"id"`
	Created int64           `json:"created"`
	Error   json.RawMessage `json:"error"`
	Type    string          `json:"type"` // messages and responses
	Choices []struct {
		Index int `json:"index"`
		Delta struct {
			Role      string          `json:"role"`
			Content   string          `json:"content"`
			ToolCalls json.RawMessage `json:"tool_calls"`
			Function  json.RawMessage `json:"function_call"`
			Refusal   string          `json:"refusal"`
			Reasoning string          `json:"reasoning"`
			Thinking  string          `json:"reasoning_content"`
		} `json:"delta"`
		Text         string `json:"text"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage   *rawUsage `json:"usage"`
	Message *struct {
		Usage *rawUsage `json:"usage"`
	} `json:"message"`
	Response *struct {
		Usage *rawUsage `json:"usage"`
	} `json:"response"`
}

// produced reports whether the event carries output, which is about one token.
func (c *chunk) produced() bool {
	if strings.HasSuffix(c.Type, "_delta") && c.Type != "message_delta" || strings.HasSuffix(c.Type, ".delta") {
		return true
	}
	for _, ch := range c.Choices {
		d := ch.Delta
		if d.Content != "" || ch.Text != "" || d.Reasoning != "" || d.Thinking != "" || d.Refusal != "" ||
			len(d.ToolCalls) > 0 || len(d.Function) > 0 {
			return true
		}
	}
	return false
}

// terminal reports whether the event is the last one of its stream.
func terminal(api string, data []byte, c *chunk) bool {
	switch api {
	case config.APIMessages:
		return c.Type == "message_stop"
	case config.APIResponses:
		return c.Type == "response.completed" || c.Type == "response.incomplete" || c.Type == "response.failed"
	}
	return bytes.Equal(bytes.TrimSpace(data), []byte("[DONE]"))
}

// partial is the output a client has already been sent.
type partial struct {
	id       string
	created  int64
	text     strings.Builder
	tokens   int
	finished bool // a finish_reason has been sent
	// opaque output, such as tool calls and reasoning, cannot be handed to
	// another engine to go on from.
	opaque bool
}

func (p *partial) add(c *chunk) {
	if p.id == "" {
		p.id, p.created = c.ID, c.Created
	}
	if c.produced() {
		p.tokens++
	}
	for _, ch := range c.Choices {
		p.text.WriteString(ch.Delta.Content)
		p.text.WriteString(ch.Text)
		p.finished = p.finished || ch.FinishReason != ""
		d := ch.Delta
		p.opaque = p.opaque || ch.Index > 0 || len(d.ToolCalls) > 0 || len(d.Function) > 0 ||
			d.Reasoning != "" || d.Thinking != "" || d.Refusal != ""
	}
}

// constrained are the options whose effect depends on where the output began.
var constrained = []string{"tools", "functions", "response_format", "structured_outputs", "guided_json",
	"guided_regex", "guided_choice", "guided_grammar", "grammar", "json_schema", "logprobs", "echo", "suffix", "best_of"}

// resumable reports whether another engine can carry on with a request after
// this much output.
func resumable(api string, m *config.Model, b body, p *partial) bool {
	if p.opaque || p.text.Len() == 0 || b.integer("n") > 1 {
		return false
	}
	for _, k := range constrained {
		if b.has(k) && !bytes.Equal(b[k], []byte("false")) && !bytes.Equal(b[k], []byte("[]")) {
			return false
		}
	}
	// Any deployment may be next, so all of them must know how.
	for _, d := range m.Deployments {
		if d.Engine.Continuation == "" {
			return false
		}
	}
	switch api {
	case config.APICompletions:
		var s string
		return json.Unmarshal(b["prompt"], &s) == nil
	case config.APIChat:
		msgs := b.elements("messages")
		if len(msgs) == 0 {
			return false
		}
		var last struct {
			Role string `json:"role"`
		}
		return json.Unmarshal(msgs[len(msgs)-1], &last) == nil && last.Role != "assistant"
	}
	return false
}

// resume is the request for the rest of the output.
func resume(api string, b body, p *partial, style string) body {
	b = maps.Clone(b)
	if api == config.APICompletions {
		b.set("prompt", b.str("prompt")+p.text.String())
	} else {
		var msgs []json.RawMessage
		_ = json.Unmarshal(b["messages"], &msgs)
		last, _ := json.Marshal(map[string]string{"role": "assistant", "content": p.text.String()})
		b.set("messages", append(msgs, last))
		if style == "vllm" {
			b.set("add_generation_prompt", false)
			b.set("continue_final_message", true)
		}
	}
	for _, k := range []string{"max_tokens", "max_completion_tokens"} {
		if n := b.integer(k); n > 0 {
			b.set(k, max(n-p.tokens, 1))
		}
	}
	return b
}

// splice makes an event of a resumed stream look like more of the first one,
// which had this id and prior output tokens. It returns nil for an event that
// only opens the new stream.
func splice(data []byte, c *chunk, id string, created int64, prior int) []byte {
	if len(c.Choices) > 0 && !c.produced() && c.Choices[0].FinishReason == "" && c.Usage == nil {
		return nil
	}
	var m body
	if json.Unmarshal(data, &m) != nil {
		return data
	}
	m.set("id", id)
	m.set("created", created)
	if c.Usage != nil {
		var u body
		if json.Unmarshal(m["usage"], &u) == nil {
			// The second engine saw the first one's output as prompt.
			u.set("prompt_tokens", max(c.Usage.PromptTokens-prior, 0))
			u.set("completion_tokens", c.Usage.CompletionTokens+prior)
			m.set("usage", u)
		}
	}
	out, err := json.Marshal(m)
	if err != nil {
		return data
	}
	return out
}
