package router

import (
	"encoding/json"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// TestLlamaCpp runs llama.cpp's server as the engine. It needs llama-server on
// PATH and a GGUF model named by HTC_LLM_TEST_GGUF; a small instruct model,
// such as Qwen2.5-0.5B-Instruct at Q4_K_M, is enough.
func TestLlamaCpp(t *testing.T) {
	model := os.Getenv("HTC_LLM_TEST_GGUF")
	if model == "" {
		t.Skip("HTC_LLM_TEST_GGUF is not set")
	}
	server, err := exec.LookPath("llama-server")
	if err != nil {
		t.Skip("llama-server is not on PATH")
	}
	e := start(t, opts{minWorkers: 1, maxWorkers: 2, slots: 2, continuation: "llama.cpp",
		engine: server + " -m {{.ModelPath}} --alias {{.Model}} --host 127.0.0.1 --port {{.Port}} -np {{.Slots}} -c {{.TotalContext}}",
		extra:  "LLM_MODEL_test_CONTEXT_LENGTH = 2048\nLLM_DEPLOYMENT_fake_MODEL_PATH = " + model})
	e.waitWorkers(1)

	t.Run("buffered", func(t *testing.T) {
		body := chat("Reply with the single word: yes", 8, false)
		body["temperature"] = 0
		resp := e.post("/v1/chat/completions", "alice", "", body)
		var out struct {
			Model   string
			Choices []struct{ Message struct{ Content string } }
			Usage   struct {
				CompletionTokens int `json:"completion_tokens"`
			}
		}
		text := read(t, resp)
		if err := json.Unmarshal([]byte(text), &out); err != nil || len(out.Choices) == 0 {
			t.Fatalf("%v: %s", err, text)
		}
		if out.Model != "test-model" || out.Usage.CompletionTokens == 0 {
			t.Errorf("model %q, %d tokens: %s", out.Model, out.Usage.CompletionTokens, text)
		}
	})

	t.Run("stream survives a lost worker", func(t *testing.T) {
		body := chat("Write the numbers from 1 to 300, separated by commas, and nothing else.", 600, true)
		body["temperature"] = 0
		body["stream_options"] = map[string]any{"include_usage": true}
		resp := e.post("/v1/chat/completions", "alice", "", body)
		var once sync.Once
		s := readStream(t, resp.Body, func(text string) {
			if strings.Contains(text, "40,") {
				once.Do(e.killBusy)
			}
		})
		if !s.done || strings.Count(s.ids, " ") != 1 {
			t.Errorf("done %v, ids %q", s.done, s.ids)
		}
		// The second engine went on from where the first one stopped.
		var nums []int
		for _, m := range regexp.MustCompile(`\d+`).FindAllString(s.text, -1) {
			n, _ := strconv.Atoi(m)
			nums = append(nums, n)
		}
		for i, n := range nums {
			if n != i+1 {
				t.Fatalf("number %d is %d: %q", i+1, n, s.text)
			}
		}
		if len(nums) < 100 {
			t.Errorf("only %d numbers: %q", len(nums), s.text)
		}
		if s.usage["completion_tokens"] != 600.0 {
			t.Errorf("usage: %v", s.usage)
		}
		if v := e.metric(`htc_llm_resumed_streams_total{model="test-model",result="resumed"}`); v != 1 {
			t.Errorf("resumed: %v", v)
		}
	})
}
