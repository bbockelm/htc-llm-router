package enginecmd

import (
	"errors"
	"testing"
)

func TestCheck(t *testing.T) {
	for _, tc := range []struct {
		command []string
		env     map[string]string
		err     error
	}{
		{command: []string{"llama-server", "--host", "{{.Socket}}"}},
		{command: []string{"vllm", "serve", "--uds", "{{ $.Socket }}"}},
		{command: []string{"engine"}, env: map[string]string{"LISTEN": "unix:{{.Socket}}"}},
		{command: []string{"engine", "{{.Model}}"}},
		{command: []string{"llama-server", "--port", "{{.Port}}"}, err: ErrPort},
		{command: []string{"sh", "-c", "exec engine --port {{if .Slots}}{{$.Port}}{{end}}"}, err: ErrPort},
		{command: []string{"engine", "--host", "{{.Socket}}"}, env: map[string]string{"PORT": "{{.Port}}"}, err: ErrPort},
	} {
		if err := Check(tc.command, tc.env); !errors.Is(err, tc.err) {
			t.Errorf("%q %q: got %v, want %v", tc.command, tc.env, err, tc.err)
		}
	}
	if err := Check([]string{"engine", "{{.Socket"}, nil); err == nil {
		t.Error("a bad template was accepted")
	}
}

func TestUses(t *testing.T) {
	uses, err := Uses("{{.Model}} {{with .Slots}}{{$.Socket}}{{end}}")
	if err != nil || !uses["Model"] || !uses["Slots"] || !uses["Socket"] || len(uses) != 3 {
		t.Errorf("%v %v", uses, err)
	}
}
