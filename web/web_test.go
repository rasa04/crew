package web

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/rasa04/crew/internal/platform"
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

// TestPage drives the page in a headless browser (page.test.mjs), with the Playwright crew browser put in Crew's
// folder; a machine without it or without node has nothing to run it by.
func TestPage(t *testing.T) {
	pw := filepath.Join(platform.Home(), "browser", "pw")
	if _, err := os.Stat(filepath.Join(pw, "node_modules", "playwright-core")); err != nil {
		t.Skip("no Playwright here: crew browser up puts it in")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("no node here")
	}
	cmd := exec.CommandContext(t.Context(), node, "--test", "--test-timeout=120000", "page.test.mjs")
	cmd.Env = append(os.Environ(), "PW_DIR="+pw)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
}
