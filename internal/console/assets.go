package console

import (
	"embed"
	"io/fs"
)

// The frontend (plain HTML, CSS and ES modules, no build step) lives in
// web/. Handlers take an fs.FS so tests do not depend on its content.
//
//go:embed all:web
var embedded embed.FS

// Assets returns the embedded frontend, rooted at web/.
func Assets() fs.FS {
	sub, err := fs.Sub(embedded, "web")
	if err != nil {
		// fs.Sub fails only for an invalid path, and "web" is valid.
		return embedded
	}
	return sub
}
