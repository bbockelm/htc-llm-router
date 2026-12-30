package enginecmd

import (
	"errors"
	"testing"
)

func TestListen(t *testing.T) {
	for _, tc := range []struct {
		command []string
		env     map[string]string
		want    string
		err     error
	}{
		{command: []string{"llama-server", "--host", "{{.Socket}}"}, want: Socket},
		{command: []string{"vllm", "serve", "--uds", "{{ $.Socket }}"}, want: Socket},
		{command: []string{"llama-server", "--port", "{{.Port}}"}, want: Port},
		{command: []string{"sh", "-c", "exec engine --port {{if .Slots}}{{.Port}}{{end}}"}, want: Port},
		{command: []string{"engine"}, env: map[string]string{"LISTEN": "unix:{{.Socket}}"}, want: Socket},
		{command: []string{"engine", "{{.Model}}"}, want: ""},
		{command: []string{"engine", "--host", "{{.Socket}}", "--port", "{{.Port}}"}, err: ErrBoth},
		{command: []string{"engine", "--host", "{{.Socket}}"}, env: map[string]string{"PORT": "{{.Port}}"}, err: ErrBoth},
	} {
		got, err := Listen(tc.command, tc.env)
		if got != tc.want || !errors.Is(err, tc.err) {
			t.Errorf("%q %q: got %q, %v; want %q, %v", tc.command, tc.env, got, err, tc.want, tc.err)
		}
	}
	if _, err := Listen([]string{"engine", "{{.Socket"}, nil); err == nil {
		t.Error("a bad template was accepted")
	}
}
