// Package web is the page and what it loads, built into the binary.
package web

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"embed"
	"fmt"
	"net/http"
	"strings"
	"sync"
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

func serve(w http.ResponseWriter, r *http.Request, typ string, b []byte) {
	w.Header().Set("Content-Type", typ)
	w.Header().Set("Cache-Control", "no-cache") // asked again each time, answered 304: what a new build changes reaches the page
	w.Header().Set("ETag", fmt.Sprintf(`"%x"`, sha256.Sum256(b)))
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(b))
}

// Rev names this build's page: an open tab whose daemon came back with
// another one reloads.
var Rev = fmt.Sprintf("%x", sha256.Sum256(Page))[:12]

var pageGz = sync.OnceValue(func() []byte {
	var b bytes.Buffer
	z, _ := gzip.NewWriterLevel(&b, gzip.BestCompression)
	z.Write(Page)
	z.Close()
	return b.Bytes()
})

// ServePage sends the page with the status code: compressed to a browser that
// takes it so, under a third of its bytes, and to one that already has this
// build's, nothing. A page some header keeps out of the cache (a share
// link's, the login's) is sent whole each time.
func ServePage(w http.ResponseWriter, r *http.Request, code int) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Vary", "Accept-Encoding")
	b := Page
	if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
		h.Set("Content-Encoding", "gzip")
		b = pageGz()
	}
	if tag := `"` + Rev + `"`; code == http.StatusOK && h.Get("Cache-Control") == "" {
		h.Set("Cache-Control", "no-cache") // asked again each time, as the fonts are
		h.Set("ETag", tag)
		if r.Header.Get("If-None-Match") == tag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	w.WriteHeader(code)
	w.Write(b)
}
