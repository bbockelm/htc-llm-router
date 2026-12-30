package stats

import (
	"testing/fstest"

	"github.com/bbockelm/htc-llm-router/internal/webui"
)

// testPages stand in for the built pages.
var testPages = func() *webui.Pages {
	file := func(s string) *fstest.MapFile { return &fstest.MapFile{Data: []byte(s)} }
	p, err := webui.Load(fstest.MapFS{
		"ui/index.html": file(`<!DOCTYPE html><html><head><link rel="stylesheet" href="/ui/_next/static/chunks/a.css">` +
			`<script src="/ui/_next/static/chunks/a.js" async=""></script></head><body>ADMIN PAGE<script>admin()</script></body></html>`),
		"ui/_next/static/chunks/a.js":  file("ADMIN CHUNK"),
		"ui/_next/static/chunks/a.css": file(":root{--series:#257de0}"),
		"ui/404.html":                  file("<!DOCTYPE html><p>Not found</p>"),
		"public/index.html": file(`<!DOCTYPE html><html><head><script src="/public/_next/static/chunks/p.js" async=""></script></head>` +
			`<body>PUBLIC PAGE<script>pub()</script></body></html>`),
		"public/_next/static/chunks/p.js":  file("PUBLIC CHUNK"),
		"public/_next/static/chunks/p.css": file(":root{--series:#257de0}"),
		"public/index.txt":                 file("PUBLIC PAYLOAD"),
		"public/404.html":                  file("<!DOCTYPE html><p>Not found</p>"),
	})
	if err != nil {
		panic(err)
	}
	return p
}()
