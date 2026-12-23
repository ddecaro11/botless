// Package webui is the interface of Botless: plain HTML, CSS and JavaScript,
// used by the desktop client and, as a web app, by the backend.
package webui

import (
	"embed"
	"io/fs"
)

//go:embed ui
var files embed.FS

// Files of the interface, with index.html at the root.
var Files = func() fs.FS {
	f, err := fs.Sub(files, "ui")
	if err != nil {
		panic(err)
	}
	return f
}()
