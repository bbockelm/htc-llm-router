//go:build !embed_frontend

package webui

import "io/fs"

func embedded() fs.FS { return placeholder }
