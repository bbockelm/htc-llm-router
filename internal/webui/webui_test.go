package webui

import (
	"io/fs"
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

// Pages built in part are the placeholder, not a failure.
func TestOrPlaceholder(t *testing.T) {
	page := &fstest.MapFile{Data: []byte("<p>built</p>")}
	index := func(fsys fs.FS) string {
		b, err := fs.ReadFile(fsys, "ui/index.html")
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	if got := index(orPlaceholder(fstest.MapFS{"ui/index.html": page, "public/index.html": page})); got != "<p>built</p>" {
		t.Errorf("both pages: %q", got)
	}
	for _, partial := range []fstest.MapFS{
		{"ui/index.html": page},
		{"public/index.html": page},
		{".keep": {}},
	} {
		got := orPlaceholder(partial)
		if !strings.Contains(index(got), "built without its web pages") {
			t.Errorf("%v: not the placeholder", partial)
		}
		if _, err := Load(got); err != nil {
			t.Errorf("%v: %v", partial, err)
		}
	}
}

func TestAdminListsNoDirectories(t *testing.T) {
	p, err := Load(fstest.MapFS{
		"ui/index.html":               {Data: []byte("admin")},
		"ui/404/index.html":           {Data: []byte("not found")},
		"ui/_next/static/chunks/a.js": {Data: []byte("chunk")},
		"public/index.html":           {Data: []byte("public")},
	})
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]int{
		"/": 200, "/404/": 200, "/_next/static/chunks/a.js": 200,
		"/_next/": 404, "/_next": 404, "/_next/static/chunks/": 404, "/_next/static/chunks": 404, "/_next/static/../": 404,
	} {
		w := httptest.NewRecorder()
		p.Admin().ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != want {
			t.Errorf("%s: %d, want %d", path, w.Code, want)
		}
	}
}
