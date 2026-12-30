package webui

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

func TestInlineScripts(t *testing.T) {
	page := `<html><script src="/a.js" async=""></script><SCRIPT>one()</SCRIPT>` +
		`<script id="_R_">two()</script><script type="module" src='/b.js'></script><script>three("</scr")</script>`
	got := InlineScripts([]byte(page))
	want := []string{"one()", "two()", `three("</scr")`}
	if len(got) != len(want) {
		t.Fatalf("got %q", got)
	}
	for i := range want {
		if string(got[i]) != want[i] {
			t.Errorf("script %d: %q, want %q", i, got[i], want[i])
		}
	}
	if p := policy([]byte(`<p>no scripts</p>`)); p != Policy {
		t.Errorf("policy without scripts: %q", p)
	}
	// The same script twice is one hash.
	if p := policy([]byte(`<script>x</script><script>x</script>`)); strings.Count(p, "sha256-") != 1 {
		t.Errorf("policy: %q", p)
	}
}

func TestDefault(t *testing.T) {
	p := Default()
	for _, path := range []string{"/", "/index.html"} {
		w := httptest.NewRecorder()
		p.Admin().ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if path == "/" && (w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "LLM router")) {
			t.Errorf("admin %s: %d %q", path, w.Code, w.Body.String())
		}
	}
	w := httptest.NewRecorder()
	p.Public(w, httptest.NewRequest("GET", "/public/", nil), "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Model status") {
		t.Errorf("public: %d %q", w.Code, w.Body.String())
	}
}

func TestLoadNeedsBothPages(t *testing.T) {
	if _, err := Load(fstest.MapFS{"ui/index.html": {Data: []byte("x")}}); err == nil {
		t.Error("loaded pages without the public one")
	}
}

func TestPublicServesOnlyItsFiles(t *testing.T) {
	p, err := Load(fstest.MapFS{
		"ui/index.html":                   {Data: []byte("admin")},
		"public/index.html":               {Data: []byte("public")},
		"public/index.txt":                {Data: []byte("payload")},
		"public/_next/static/chunks/a.js": {Data: []byte("chunk")},
		"public/_next/static/x.html":      {Data: []byte("page")},
	})
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]int{
		"": 200, "_next/static/chunks/a.js": 200,
		"index.html": 404, "index.txt": 404, "_next/static/x.html": 404, "_next/static/chunks": 404,
		"_next/static/chunks/../../../index.txt": 404, "_next/static/chunks/missing.js": 404,
	} {
		w := httptest.NewRecorder()
		p.Public(w, httptest.NewRequest("GET", "/public/x", nil), name)
		if w.Code != want {
			t.Errorf("%q: %d, want %d", name, w.Code, want)
		}
	}
}
