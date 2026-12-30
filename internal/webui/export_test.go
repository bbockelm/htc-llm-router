//go:build embed_frontend

package webui

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

// The pages built into the binary work under the policy, and the public one
// carries nothing of the admin page.
func TestExport(t *testing.T) {
	fsys := embedded()
	if _, err := fs.Stat(fsys, "ui/_next"); err != nil {
		t.Fatal("the pages are not built: run make ui")
	}
	p := Default()
	ref := regexp.MustCompile(`/(ui|public)/_next/static/[^"'\\ )]+`)
	err := fs.WalkDir(fsys, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := fs.ReadFile(fsys, name)
		if err != nil {
			return err
		}
		text := string(b)
		if strings.HasPrefix(name, "public/") {
			for _, bad := range []string{"/admin/", "Create token", "Warm leases", "api/stats"} {
				if strings.Contains(text, bad) {
					t.Errorf("%s contains %q", name, bad)
				}
			}
		}
		if !strings.HasSuffix(name, ".html") {
			return nil
		}
		text = strings.ReplaceAll(text, "http://www.w3.org/2000/svg", "")
		for _, bad := range []string{"http://", "https://", ` style="`, "<style", "@import"} {
			if strings.Contains(text, bad) {
				t.Errorf("%s contains %q", name, bad)
			}
		}
		// Every file a page names is served from where it names it.
		for _, u := range ref.FindAllString(text, -1) {
			tree, file, _ := strings.Cut(strings.TrimPrefix(u, "/"), "/")
			if !strings.HasPrefix(name, tree+"/") {
				t.Errorf("%s names %s, outside its prefix", name, u)
				continue
			}
			w := httptest.NewRecorder()
			if tree == "public" {
				p.Public(w, httptest.NewRequest("GET", u, nil), file)
			} else {
				p.Admin().ServeHTTP(w, httptest.NewRequest("GET", "/"+file, nil))
			}
			if w.Code != http.StatusOK {
				t.Errorf("%s names %s: status %d", name, u, w.Code)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"ui/index.html", "public/index.html"} {
		if !strings.Contains(p.Policy(name), "'sha256-") {
			t.Errorf("%s: policy %q has no script hashes", name, p.Policy(name))
		}
	}
}
