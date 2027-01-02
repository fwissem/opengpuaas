// Package ui holds the portal's page templates and static files, embedded in
// the binary: nothing is read from disk or fetched from outside the cluster.
package ui

import (
	"embed"
	"io/fs"
)

// docs holds copies of docs/user-guide.md and docs/admin-guide.md, which
// make generate refreshes (go:embed cannot reach ../../docs); a test checks
// that they equal the files under docs/.
//
//go:embed templates static docs
var files embed.FS

// Templates returns the page templates, at the root of the returned file
// system.
func Templates() fs.FS {
	sub, err := fs.Sub(files, "templates")
	if err != nil {
		panic(err) // the directory is embedded above
	}
	return sub
}

// Static returns the static files, at the root of the returned file system.
func Static() fs.FS {
	sub, err := fs.Sub(files, "static")
	if err != nil {
		panic(err)
	}
	return sub
}

// Docs returns the guides the portal shows (user-guide.md, admin-guide.md),
// at the root of the returned file system.
func Docs() fs.FS {
	sub, err := fs.Sub(files, "docs")
	if err != nil {
		panic(err)
	}
	return sub
}
