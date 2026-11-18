package browser

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The whole way with the real headless shell: up, a run of steps on a page, the browser closed after its idle time.
// Skipped where Playwright's shell or Node is not installed.
func TestUpRunIdle(t *testing.T) {
	if shellPath() == "" {
		t.Skip("no Playwright headless shell")
	}
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("no node")
	}
	home := t.TempDir()
	exe := filepath.Join(t.TempDir(), "crew")
	if out, err := exec.Command("go", "build", "-o", exe, "../../cmd/crew").CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	crew := func(args ...string) (string, error) {
		c := exec.Command(exe, append([]string{"browser", "--profile", "t"}, args...)...)
		c.Env = append(os.Environ(), "CREW_HOME="+home, "CREW_BROWSER_IDLE=3s")
		out, err := c.CombinedOutput()
		return string(out), err
	}
	if out, err := crew("up", "--arg", "--host-resolver-rules=MAP crew.test 127.0.0.1"); err != nil || !strings.HasPrefix(out, "browser on ") {
		t.Fatalf("up: %v %s", err, out)
	}
	if out, err := crew("up", "--arg", "--lang=fr"); err == nil || !strings.Contains(out, "down --profile t first") {
		t.Errorf("other flags for a browser up: %v %s", err, out)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "<h1>"+r.Host+"</h1>") }))
	defer srv.Close()
	port := srv.URL[strings.LastIndex(srv.URL, ":")+1:]
	if out, err := crew("run", "nav http://crew.test:"+port+"/; text h1"); err != nil || !strings.Contains(out, "2 text h1: crew.test:"+port) {
		t.Errorf("the profile's flags (a host mapped): %v %s", err, out)
	}
	out, err := crew("run", `nav data:text/html,<button onclick="this.after(Object.assign(document.createElement('p'),{className:'ok',textContent:'done'}))">Go</button>; click text=Go until .ok; text .ok`)
	if err != nil || !strings.Contains(out, "3 text .ok: done") {
		t.Fatalf("run: %v %s", err, out)
	}
	if out, err := crew("wait", ".missing", "1"); err == nil || !strings.Contains(out, "not there after 1s") {
		t.Errorf("a wait for nothing: %v %s", err, out)
	}
	dir := profileDir(home, "t")
	for end := time.Now().Add(15 * time.Second); alive(dir) != 0; time.Sleep(500 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the browser is still up past its idle time")
		}
	}
}
