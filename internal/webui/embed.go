//go:build embed_frontend

package webui

import (
	"embed"
	"io/fs"
)

// The pages built by `make ui`, copied from frontend/dist.
//
//go:embed all:dist
var dist embed.FS

func embedded() fs.FS {
	sub, err := fs.Sub(dist, "dist")
	if err != nil {
		panic(err) // the embedded tree is fixed at build time
	}
	if _, err := fs.Stat(sub, "ui/index.html"); err != nil {
		return placeholder
	}
	return sub
}
