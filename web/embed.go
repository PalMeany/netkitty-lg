// Package web holds the static UI, compiled into lg-hub via embed.FS.
package web

import (
	"embed"
	"io/fs"
)

//go:embed static
var files embed.FS

// FS is the site root (index.html, app.js, style.css, install-agent.sh).
func FS() fs.FS {
	sub, err := fs.Sub(files, "static")
	if err != nil {
		panic(err)
	}
	return sub
}
