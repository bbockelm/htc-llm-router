package fleet

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/bbockelm/htc-llm-router/internal/config"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestBenchmarkFitsTheContext uses an engine whose vocabulary makes every word
// several tokens, so a prompt sized from the context length is too long.
func TestBenchmarkFitsTheContext(t *testing.T) {
	const context, tokensPerWord = 256, 5
	longest := 0
	engine := roundTrip(func(r *http.Request) (*http.Response, error) {
		var body struct {
			Messages  []struct{ Content string }
			MaxTokens int `json:"max_tokens"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			return nil, err
		}
		prompt := len(strings.Fields(body.Messages[0].Content)) * tokensPerWord
		if prompt+body.MaxTokens > context {
			return &http.Response{StatusCode: http.StatusBadRequest, Status: "400 Bad Request",
				Body: io.NopCloser(strings.NewReader(`{"error":"exceeds the available context size"}`))}, nil
		}
		longest = max(longest, prompt)
		var sse strings.Builder
		for range body.MaxTokens {
			sse.WriteString(`data: {"choices":[{"delta":{"content":"x"}}]}` + "\n\n")
		}
		fmt.Fprintf(&sse, `data: {"choices":[],"usage":{"prompt_tokens":%d,"completion_tokens":%d}}`+"\n\ndata: [DONE]\n\n", prompt, body.MaxTokens)
		return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(sse.String()))}, nil
	})
	m := &config.Model{Name: "m", ContextLength: context, APIs: []string{config.APIChat}}
	res, err := benchmark(t.Context(), engine, m, 1, false)
	if err != nil {
		t.Fatal(err)
	}
	if res.prefill <= 0 || res.decode[1] <= 0 || longest < context/4 {
		t.Errorf("prefill %v, decode %v, longest prompt %d tokens", res.prefill, res.decode, longest)
	}
}
