package web

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestFontsServedFromTheBinary(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /fonts/{file}", ServeFont)
	for path, want := range map[string]int{"/fonts/onest-cyrillic-wght-normal.woff2": 200, "/fonts/onest-latin-wght-normal.woff2": 200, "/fonts/golos-text-latin-wght-normal.woff2": 404, "/fonts/nope.woff2": 404, "/fonts/..%2Fui.html": 404} {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != want || (want == 200 && w.Header().Get("Content-Type") != "font/woff2") {
			t.Errorf("%s: %d %s", path, w.Code, w.Header().Get("Content-Type"))
		}
	}
}

func TestELKServedFromTheBinary(t *testing.T) {
	w := httptest.NewRecorder()
	ServeELK(w, httptest.NewRequest("GET", "/elk.js", nil))
	if w.Code != 200 || w.Header().Get("ETag") == "" || !bytes.Contains(w.Body.Bytes(), []byte("g.ELK = f()")) {
		t.Errorf("elk.js: %d %q", w.Code, w.Header().Get("ETag"))
	}
}
