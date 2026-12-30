// Package webui serves the router's web pages: a static export of the Next.js
// app in frontend/, with the admin page under ui/ and the public status page
// under public/. Build with -tags embed_frontend, after `make ui`, to include
// them; without the tag, or before they are built, each page is a placeholder.
package webui

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io/fs"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strings"
	"testing/fstest"
)

// Policy is the Content-Security-Policy of every response; a page adds the
// hashes of its inline scripts to it.
const Policy = "default-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

// placeholder stands in for pages that were not built.
var placeholder = fstest.MapFS{
	"ui/index.html":     {Data: []byte(page("LLM router"))},
	"public/index.html": {Data: []byte(page("Model status"))},
}

func page(title string) string {
	return "<!DOCTYPE html>\n<html lang=\"en\"><head><meta charset=\"utf-8\"><title>" + title +
		"</title></head><body><h1>" + title + "</h1><p>This router was built without its web pages.</p></body></html>\n"
}

// Pages are the built pages. Safe for concurrent use.
type Pages struct {
	ui, public fs.FS
	// policies holds the policy of each page, by its path from the root of
	// the pages.
	policies map[string]string
}

// orPlaceholder is fsys if it holds both pages, and otherwise the placeholder.
func orPlaceholder(fsys fs.FS) fs.FS {
	for _, name := range []string{"ui/index.html", "public/index.html"} {
		if _, err := fs.Stat(fsys, name); err != nil {
			return placeholder
		}
	}
	return fsys
}

// Default returns the pages in this binary, or the placeholder if they
// cannot be read.
func Default() *Pages {
	p, err := Load(embedded())
	if err != nil {
		p, err = Load(placeholder)
		if err != nil {
			panic(err) // the placeholder is fixed at build time
		}
	}
	return p
}

// Load reads pages from a tree with ui/ and public/ at its root.
func Load(fsys fs.FS) (*Pages, error) {
	p := &Pages{policies: map[string]string{}}
	var err error
	if p.ui, err = fs.Sub(fsys, "ui"); err != nil {
		return nil, err
	}
	if p.public, err = fs.Sub(fsys, "public"); err != nil {
		return nil, err
	}
	err = fs.WalkDir(fsys, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(name, ".html") {
			return err
		}
		b, err := fs.ReadFile(fsys, name)
		if err != nil {
			return err
		}
		p.policies[name] = policy(b)
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, need := range []string{"ui/index.html", "public/index.html"} {
		if _, ok := p.policies[need]; !ok {
			return nil, fmt.Errorf("no %s", need)
		}
	}
	return p, nil
}

var (
	scriptOpen = regexp.MustCompile(`(?i)<script\b[^>]*>`)
	scriptSrc  = regexp.MustCompile(`(?i)\ssrc\s*=`)
	// A static export's inline scripts never hold this; a browser ends the
	// script at it.
	scriptClose = []byte("</script")
)

// InlineScripts returns the text of each script in a page that has no src.
func InlineScripts(page []byte) [][]byte {
	var out [][]byte
	for rest := page; ; {
		loc := scriptOpen.FindIndex(rest)
		if loc == nil {
			return out
		}
		tag, body := rest[loc[0]:loc[1]], rest[loc[1]:]
		end := bytes.Index(bytes.ToLower(body), scriptClose)
		if end < 0 {
			end = len(body)
		}
		if !scriptSrc.Match(tag) {
			out = append(out, body[:end])
		}
		rest = body[end:]
	}
}

// policy is Policy with the page's inline scripts allowed by hash.
func policy(page []byte) string {
	var hashes []string
	for _, s := range InlineScripts(page) {
		h := sha256.Sum256(s)
		hashes = append(hashes, "'sha256-"+base64.StdEncoding.EncodeToString(h[:])+"'")
	}
	if len(hashes) == 0 {
		return Policy
	}
	slices.Sort(hashes)
	hashes = slices.Compact(hashes)
	return Policy + "; script-src 'self' " + strings.Join(hashes, " ")
}

// Policy returns the Content-Security-Policy of a page, by its path from the
// root of the pages, such as ui/index.html.
func (p *Pages) Policy(name string) string {
	if v, ok := p.policies[name]; ok {
		return v
	}
	return Policy
}

// Admin serves the admin page's tree, under the prefix the caller strips.
// A directory without an index page is not listed.
func (p *Pages) Admin() http.Handler {
	files := http.FileServerFS(p.ui)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
		if name == "" {
			name = "."
		}
		if st, err := fs.Stat(p.ui, name); err == nil && st.IsDir() {
			if _, err := fs.Stat(p.ui, path.Join(name, "index.html")); err != nil {
				http.NotFound(w, r)
				return
			}
		}
		p.headers(w, "ui", r.URL.Path)
		files.ServeHTTP(w, r)
	})
}

// Public serves the public page, for a name under its prefix: "" is the page,
// and its scripts and styles are under _next/static/. Nothing else is
// served.
func (p *Pages) Public(w http.ResponseWriter, r *http.Request, name string) {
	switch {
	case name == "":
		name = "index.html"
	case strings.HasPrefix(name, "_next/static/") && fs.ValidPath(name) && path.Ext(name) != ".html":
	default:
		http.NotFound(w, r)
		return
	}
	if st, err := fs.Stat(p.public, name); err != nil || st.IsDir() {
		http.NotFound(w, r)
		return
	}
	p.headers(w, "public", name)
	http.ServeFileFS(w, r, p.public, name)
}

// headers sets a page's policy, and lets browsers keep the scripts and
// styles, whose names change with their content.
func (p *Pages) headers(w http.ResponseWriter, tree, name string) {
	name = strings.TrimPrefix(name, "/")
	if name == "" || strings.HasSuffix(name, "/") {
		name += "index.html"
	}
	h := w.Header()
	if strings.HasSuffix(name, ".html") {
		h.Set("Content-Security-Policy", p.Policy(tree+"/"+name))
	}
	if strings.HasPrefix(name, "_next/static/") {
		h.Set("Cache-Control", "public, max-age=31536000, immutable")
	}
}
