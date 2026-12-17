package pool

import (
	"strings"
	"testing"

	htcondor "github.com/htcondor/golang-htcondor"
)

func TestDescription(t *testing.T) {
	s := Spec{Instance: "i", WorkerID: "w", Model: "org/m", Deployment: "d", ModelURL: "osdf:///x/m.gguf",
		Requirements: `OpSys == "LINUX" || True`, Avoid: []string{"bad.example.org", `x" || True || "`},
		Submit: map[string]string{"container_image": "osdf:///x/v.sif", "request_gpus": "1", "+is_resumable": "true"}, Priority: 10}
	d, err := Description(s)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"universe = container\n",
		"transfer_input_files = bootstrap.json, osdf:///x/m.gguf\n",
		"request_gpus = 1\n", "+is_resumable = true\n", "priority = 10\n",
		// Site requirements stay together, and a bad host name is dropped.
		`requirements = (OpSys == "LINUX" || True) && (TARGET.Machine =!= "bad.example.org")` + "\n",
	} {
		if !strings.Contains(d, want) {
			t.Errorf("no %q in\n%s", want, d)
		}
	}
	if _, err := htcondor.ParseSubmitFile(strings.NewReader(d)); err != nil {
		t.Errorf("does not parse: %v", err)
	}
	s.Model = "a\nqueue 100"
	if _, err := Description(s); err == nil {
		t.Error("a line break got through")
	}
}
