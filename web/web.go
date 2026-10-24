// Package web is the page and what it loads, built into the binary.
package web

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"fmt"
	"net/http"
	"time"
)

//go:embed ui.html
var Page []byte

//go:embed sw.js
var SW []byte

//go:embed icon.png
var Icon []byte

// The page's typefaces, Latin and Cyrillic, served from the binary: a link
// opened without the internet looks the same.
//
//go:embed fonts/*.woff2
var fontFiles embed.FS

// ServeFont: fontFiles holds only fonts, and a name with ".." is no valid path in it.
func ServeFont(w http.ResponseWriter, r *http.Request) {
	b, err := fontFiles.ReadFile("fonts/" + r.PathValue("file"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	serve(w, r, "font/woff2", b)
}

// ELK lays the scheme's groups out: elkjs 0.9.3 (elk.bundled.js), under the
// Eclipse Public License 2.0 (elk/LICENSE.md). The page loads it when a scheme
// first shows.
//
//go:embed elk/elk.bundled.js
var elk []byte

func ServeELK(w http.ResponseWriter, r *http.Request) {
	serve(w, r, "text/javascript; charset=utf-8", elk)
}

func serve(w http.ResponseWriter, r *http.Request, typ string, b []byte) {
	w.Header().Set("Content-Type", typ)
	w.Header().Set("Cache-Control", "no-cache") // asked again each time, answered 304: what a new build changes reaches the page
	w.Header().Set("ETag", fmt.Sprintf(`"%x"`, sha256.Sum256(b)))
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(b))
}

// Rev names this build's page: an open tab whose daemon came back with
// another one reloads.
var Rev = fmt.Sprintf("%x", sha256.Sum256(Page))[:12]
