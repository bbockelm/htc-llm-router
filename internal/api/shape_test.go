package api

import (
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/bbockelm/htc-llm-router/internal/config"
)

func parse(t *testing.T, s string) body {
	t.Helper()
	var b body
	if err := json.Unmarshal([]byte(s), &b); err != nil {
		t.Fatal(err)
	}
	return b
}

func model(continuation ...string) *config.Model {
	m := &config.Model{Name: "m"}
	for _, c := range continuation {
		m.Deployments = append(m.Deployments, &config.Deployment{Engine: config.Engine{Continuation: c}})
	}
	return m
}

func said(text string) *partial {
	p := &partial{id: "one", created: 7, tokens: 3}
	p.text.WriteString(text)
	return p
}

func TestResumable(t *testing.T) {
	const plain = `{"messages":[{"role":"user","content":"hi"}]}`
	for _, x := range []struct {
		name, api, body string
		m               *config.Model
		p               *partial
		want            bool
	}{
		{"plain chat", config.APIChat, plain, model("vllm"), said("a"), true},
		{"plain completion", config.APICompletions, `{"prompt":"hi"}`, model("llama.cpp"), said("a"), true},
		{"token prompt", config.APICompletions, `{"prompt":[1,2]}`, model("vllm"), said("a"), false},
		{"one deployment cannot", config.APIChat, plain, model("vllm", ""), said("a"), false},
		{"tools", config.APIChat, `{"tools":[{}],"messages":[{"role":"user"}]}`, model("vllm"), said("a"), false},
		{"empty tools", config.APIChat, `{"tools":[],"messages":[{"role":"user"}]}`, model("vllm"), said("a"), true},
		{"several choices", config.APIChat, `{"n":2,"messages":[{"role":"user"}]}`, model("vllm"), said("a"), false},
		{"client prefill", config.APIChat, `{"messages":[{"role":"assistant"}]}`, model("vllm"), said("a"), false},
		{"reasoning seen", config.APIChat, plain, model("vllm"), &partial{opaque: true}, false},
		{"anthropic", config.APIMessages, plain, model("vllm"), said("a"), false},
	} {
		if got := resumable(x.api, x.m, parse(t, x.body), x.p); got != x.want {
			t.Errorf("%s: %v", x.name, got)
		}
	}
}

func TestResume(t *testing.T) {
	b := parse(t, `{"messages":[{"role":"user","content":"hi"}],"max_tokens":10}`)
	out, _ := json.Marshal(resume(config.APIChat, b, said("so far"), "vllm"))
	want := `{"add_generation_prompt":false,"continue_final_message":true,"max_tokens":7,` +
		`"messages":[{"role":"user","content":"hi"},{"content":"so far","role":"assistant"}]}`
	if string(out) != want {
		t.Errorf("got  %s\nwant %s", out, want)
	}
	if b.integer("max_tokens") != 10 || len(b.elements("messages")) != 1 {
		t.Error("the original request was changed")
	}
}

func TestPartialIsOpaqueAfterReasoningOrTools(t *testing.T) {
	for _, d := range []string{`{"reasoning_content":"hm"}`, `{"reasoning":"hm"}`, `{"tool_calls":[{}]}`} {
		var c chunk
		if err := json.Unmarshal([]byte(`{"choices":[{"delta":`+d+`}]}`), &c); err != nil {
			t.Fatal(err)
		}
		var p partial
		p.add(&c)
		if !p.opaque || p.tokens != 1 {
			t.Errorf("%s: %+v", d, p.opaque)
		}
	}
}

func TestSplice(t *testing.T) {
	do := func(s string) string {
		var c chunk
		if err := json.Unmarshal([]byte(s), &c); err != nil {
			t.Fatal(err)
		}
		return string(splice([]byte(s), &c, "one", 7, 3))
	}
	if got := do(`{"id":"two","created":9,"choices":[{"delta":{"role":"assistant","content":""}}]}`); got != "" {
		t.Errorf("a second opening got through: %s", got)
	}
	if got, want := do(`{"id":"two","created":9,"choices":[{"delta":{"content":"x"}}]}`), `{"choices":[{"delta":{"content":"x"}}],"created":7,"id":"one"}`; got != want {
		t.Errorf("got %s", got)
	}
	got := do(`{"id":"two","choices":[],"usage":{"prompt_tokens":23,"completion_tokens":5,"total_tokens":28}}`)
	if !strings.Contains(got, `"prompt_tokens":20`) || !strings.Contains(got, `"completion_tokens":8`) || !strings.Contains(got, `"total_tokens":28`) {
		t.Errorf("usage: %s", got)
	}
}

func TestUsageOfEveryAPI(t *testing.T) {
	for _, s := range []string{
		`{"prompt_tokens":10,"completion_tokens":5,"prompt_tokens_details":{"cached_tokens":4}}`,
		`{"input_tokens":10,"output_tokens":5,"input_tokens_details":{"cached_tokens":4}}`,
		`{"input_tokens":6,"output_tokens":5,"cache_read_input_tokens":4}`,
	} {
		var r rawUsage
		if err := json.Unmarshal([]byte(s), &r); err != nil {
			t.Fatal(err)
		}
		var u usage
		r.merge(&u)
		if u != (usage{10, 4, 5, true}) {
			t.Errorf("%s: %+v", s, u)
		}
	}
}

func TestEvents(t *testing.T) {
	r := newEventReader(strings.NewReader(": hello\n\nevent: x\r\ndata: a\r\ndata: b\r\n\r\ndata:c\n\ndata: cut off\n"))
	for _, want := range []string{"a\nb", "c"} {
		e, err := r.next()
		if err != nil || string(e.data) != want {
			t.Fatalf("%q %v, want %q", e.data, err, want)
		}
	}
	if _, err := r.next(); !errors.Is(err, io.EOF) {
		t.Errorf("an event that was cut off: %v", err)
	}
}

func TestPromptPartsGrowAtTheEnd(t *testing.T) {
	join := func(s string) string {
		var out strings.Builder
		for _, p := range promptParts(config.APIChat, parse(t, s)) {
			out.Write(p)
		}
		return out.String()
	}
	one := join(`{"messages":[{"role":"user","content":"a"}]}`)
	two := join(`{"messages":[{"role":"user","content":"a"},{"role":"assistant","content":"b"}]}`)
	if one == "" || !strings.HasPrefix(two, one) {
		t.Errorf("the next turn does not begin like the one before: %s / %s", one, two)
	}
}
