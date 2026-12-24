package browser

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rasa04/crew/internal/platform"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "browser" { // a keeper Up asked for: run here, the tests would start themselves without end
		os.Exit(1)
	}
	os.Exit(m.Run())
}

// sandbox: crew browser --profile t … of this code in a home of its own, a browser closed after a minute unused; env on top of this one's.
// Its Playwright is a copy of this machine's: npm asked the registry at every run, and one without a network failed.
func sandbox(t *testing.T, env ...string) (crew func(args ...string) (string, error), home string) {
	pw := filepath.Join("browser", "pw", "node_modules")
	got, _ := os.ReadFile(filepath.Join(platform.Home(), pw, ".package-lock.json"))
	if shellPath() == "" || got == nil {
		t.Skip("no Playwright here: crew browser up puts it in")
	}
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("no node")
	}
	if !strings.Contains(string(got), `"version": "`+PW+`"`) {
		t.Fatalf("the Playwright here is not %s: go run ./cmd/crew browser up puts it in", PW)
	}
	t.Parallel() // a home, a browser and a port of its own each
	home = t.TempDir()
	t.Cleanup(func() { // a browser that answers no more still writes its profile down for a moment: TempDir's own removal, tried once, failed the test
		for end := time.Now().Add(10 * time.Second); os.RemoveAll(home) != nil && time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		}
	})
	if err := os.CopyFS(filepath.Join(home, pw), os.DirFS(filepath.Join(platform.Home(), pw))); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(t.TempDir(), "crew")
	if out, err := exec.Command("go", "build", "-o", exe, "../../cmd/crew").CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	return func(args ...string) (string, error) {
		c := exec.Command(exe, append([]string{"browser", "--profile", "t"}, args...)...)
		c.Env = append(append(os.Environ(), "CREW_HOME="+home, "CREW_BROWSER_IDLE=1m"), env...)
		out, err := c.CombinedOutput()
		return string(out), err
	}, home
}

// The whole way with the real headless shell: up, a run of steps on a page, the browser closed after its idle time.
// Skipped where Playwright's shell or Node is not installed.
func TestUpRunIdle(t *testing.T) {
	crew, home := sandbox(t)
	if out, err := crew("up", "--host-resolver-rules=MAP crew.test 127.0.0.1"); err == nil || !strings.Contains(out, "--arg=") {
		t.Fatalf("a flag up does not know went without a word: %v %s", err, out)
	}
	if out, err := crew("up", "--arg=--host-resolver-rules=MAP crew.test 127.0.0.1"); err != nil || !strings.HasPrefix(out, "browser on ") {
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
	if out, err := crew("text", ".missing"); err == nil || !strings.Contains(out, ".missing: not there") {
		t.Errorf("the text of nothing: %v %s", err, out)
	}
	if out, err := crew("text", "text=don"); err != nil || strings.TrimSpace(out) != "done" {
		t.Errorf("the text of an element by its words: %v %s", err, out)
	}
	if out, err := crew("wait", ".missing", "1"); err == nil || !strings.Contains(out, "not there after 1s") {
		t.Errorf("a wait for nothing: %v %s", err, out)
	}
	dir, was := profileDir(home, "t"), time.Now().Add(-time.Hour) // unused for an hour: a real pause closes it between two steps of a busy machine
	if err := os.Chtimes(filepath.Join(dir, "used"), was, was); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(15 * time.Second); alive(dir) != 0; time.Sleep(500 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the browser is still up past its idle time")
		}
	}
}

// kill ends the processes whose command line has every word, how many there were: this test's own, by its folder.
func kill(words ...string) (n int) {
	out, _ := exec.Command("ps", "-axww", "-o", "pid=,command=").Output()
	for line := range strings.Lines(string(out)) {
		if slices.ContainsFunc(words, func(w string) bool { return !strings.Contains(line, w) }) {
			continue
		}
		pid, _ := strconv.Atoi(strings.Fields(line)[0])
		if p, err := os.FindProcess(pid); err == nil && p.Kill() == nil {
			n++
		}
	}
	return n
}

// A browser whose keeper was killed goes with it: nobody would close it, by its idle time or by down.
func TestDiesWithItsKeeper(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no pipe to hold it by there")
	}
	crew, home := sandbox(t)
	if out, err := crew("up"); err != nil {
		t.Fatalf("up: %v %s", err, out)
	}
	dir := profileDir(home, "t")
	if kill(filepath.Dir(home), " browser host ") != 1 {
		t.Fatal("no keeper to kill")
	}
	for end := time.Now().Add(20 * time.Second); alive(dir) != 0; time.Sleep(100 * time.Millisecond) {
		if time.Now().After(end) {
			crew("down")
			kill("user-data-dir=" + dir)
			t.Fatal("the browser is still up without its keeper")
		}
	}
}

// What a page set is in the profile the moment the browser is closed: a login a second before down too. It stays once
// the caches of a profile long unused are gone.
func TestDownKeepsCookies(t *testing.T) {
	crew, home := sandbox(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/login" {
			http.SetCookie(w, &http.Cookie{Name: "who", Value: "kim", Path: "/", MaxAge: 3600})
		}
		c, _ := r.Cookie("who")
		io.WriteString(w, "<h1>"+c.String()+"</h1>")
	}))
	defer srv.Close()
	if out, err := crew("nav", srv.URL+"/login"); err != nil {
		t.Fatalf("nav: %v %s", err, out)
	}
	if out, err := crew("down"); err != nil {
		t.Fatalf("down: %v %s", err, out)
	}
	defer crew("down")
	cache := filepath.Join(profileDir(home, "t"), "Default", "Cache")
	if _, err := os.Stat(cache); err != nil {
		t.Fatalf("no caches where they are dropped: %v", err)
	}
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(100 * time.Millisecond) { // its keeper goes a moment after it
		dropCaches(home, time.Now().Add(8*24*time.Hour))
		if _, err := os.Stat(cache); err != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the caches stay")
		}
	}
	if out, err := crew("run", "nav "+srv.URL+"/; text h1"); err != nil || !strings.Contains(out, "text h1: who=kim") {
		t.Errorf("the login is gone after down: %v %s", err, out)
	}
}

// A browser asked for while the last one is still closing (down, then up at once) starts as that one's keeper goes.
func TestUpWhileTheLastCloses(t *testing.T) {
	crew, home := sandbox(t)
	dir := profileDir(home, "t")
	os.MkdirAll(dir, 0o700)
	closing, err := platform.LockFile(filepath.Join(dir, "host.lock"))
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for t.Context().Err() == nil {
			if _, err := os.Stat(filepath.Join(dir, "host.log")); err == nil {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		time.Sleep(time.Second) // the new keeper runs, and finds the profile taken
		closing.Close()
	}()
	defer crew("down")
	if out, err := crew("up"); err != nil {
		t.Errorf("up: %v %s", err, out)
	}
}

// A port another program holds is said at once: chromium took ::1 in its place, up told of 20 s without an answer, and
// the profile stood locked for 3 h.
func TestUpOnATakenPort(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	port := srv.URL[strings.LastIndex(srv.URL, ":")+1:]
	if _, err := Up(t.TempDir(), "t", port); err == nil || !strings.Contains(err.Error(), "--port "+port+":") {
		t.Errorf("up on a taken port: %v", err)
	}
}

// A browser that hung answers nothing, yet down closes it: its keeper holds the profile, and no other starts there.
func TestDownClosesOneThatDoesNotAnswer(t *testing.T) {
	home := t.TempDir()
	dir := profileDir(home, "t")
	os.MkdirAll(dir, 0o700)
	keeper, err := platform.LockFile(filepath.Join(dir, "host.lock"))
	if err != nil {
		t.Fatal(err)
	}
	told := make(chan bool, 1)
	go func() {
		for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
			if _, err := os.Stat(filepath.Join(dir, "stop")); err == nil {
				told <- true
				break
			}
		}
		keeper.Close()
		close(told)
	}()
	if err := Down(home, "t"); err != nil || !<-told {
		t.Errorf("down told its keeper nothing: %v", err)
	}
}

// Playwright is one for all profiles: agents that ask at once, on a new Crew or a new version of it, install it once.
func TestEnsureInstallsOnce(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("npm and node are shell scripts here")
	}
	home, bin := t.TempDir(), t.TempDir()
	shell := filepath.Join(bin, "chromium_headless_shell-1", "chrome-headless-shell-x", "chrome-headless-shell")
	os.MkdirAll(filepath.Dir(shell), 0o700)
	os.WriteFile(shell, nil, 0o700)
	os.WriteFile(filepath.Join(bin, "chromium_headless_shell-1", "INSTALLATION_COMPLETE"), nil, 0o600)
	// Left half written by a full disk or a killed install: neither is taken for the real one.
	half, pkg := strings.Replace(shell, "shell-1", "shell-2", 1), filepath.Join(home, "browser", "pw", "node_modules", "playwright-core")
	os.MkdirAll(filepath.Dir(half), 0o700)
	os.WriteFile(half, nil, 0o700)
	os.MkdirAll(pkg, 0o700)
	os.WriteFile(filepath.Join(pkg, "package.json"), []byte(`{"version": "`+PW+`"}`), 0o600)
	os.WriteFile(filepath.Join(bin, "node"), []byte("#!/bin/sh\n"), 0o700)
	os.WriteFile(filepath.Join(bin, "npm"), []byte(`#!/bin/sh
printf x >> "`+bin+`/runs"
sleep 0.3
echo '{"packages": {"node_modules/playwright-core": {"version": "`+PW+`"}}}' > "$3/node_modules/.package-lock.json"
`), 0o700)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("PLAYWRIGHT_BROWSERS_PATH", bin)
	said, _ := os.Create(filepath.Join(bin, "said"))
	defer func(f *os.File) { os.Stderr = f }(os.Stderr)
	os.Stderr = said
	var all sync.WaitGroup
	for range 5 {
		all.Go(func() {
			if s, err := Ensure(home); err != nil || s != shell {
				t.Errorf("ensure: %q %v", s, err)
			}
		})
	}
	all.Wait()
	if b, _ := os.ReadFile(filepath.Join(bin, "runs")); string(b) != "x" {
		t.Errorf("npm install ran %d times", len(b))
	}
	if b, _ := os.ReadFile(said.Name()); strings.Count(string(b), "downloading") != 5 { // the ones that wait for the first too, for minutes
		t.Errorf("said:\n%s", b)
	}
}

// A download past its time says so, not «signal: killed».
func TestEnsureSaysTheDownloadTookTooLong(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("node is a shell script here")
	}
	home, bin := t.TempDir(), t.TempDir()
	lock := filepath.Join(home, "browser", "pw", "node_modules", ".package-lock.json")
	os.MkdirAll(filepath.Dir(lock), 0o700)
	os.WriteFile(lock, []byte(`{"packages": {"node_modules/playwright-core": {"version": "`+PW+`"}}}`), 0o600)
	os.WriteFile(filepath.Join(bin, "node"), []byte("#!/bin/sh\necho '40% of 95 MiB'\nexec sleep 20\n"), 0o700)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("PLAYWRIGHT_BROWSERS_PATH", bin)
	defer func(d time.Duration) { downloadTime = d }(downloadTime)
	downloadTime = 500 * time.Millisecond
	if _, err := Ensure(home); err == nil || !strings.Contains(err.Error(), "not here in 500ms: is the network up?") {
		t.Error(err)
	}
}

// The port a browser left in its profile (a machine switched off) may be another's by now.
func TestAliveIsThisBrowser(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"webSocketDebuggerUrl": "ws://`+r.Host+`/devtools/browser/1b4e"}`)
	}))
	defer srv.Close()
	dir, port := t.TempDir(), srv.URL[strings.LastIndex(srv.URL, ":")+1:]
	for id, up := range map[string]bool{"/devtools/browser/1b4e": true, "/devtools/browser/77aa": false} {
		os.WriteFile(filepath.Join(dir, "DevToolsActivePort"), []byte(port+"\n"+id), 0o600)
		if got := alive(dir) != 0; got != up {
			t.Errorf("%s: up %v, want %v", id, got, up)
		}
	}
}

// An empty --profile $NAME takes the next flag for the profile's name.
func TestFlagIsNoProfile(t *testing.T) {
	home := t.TempDir()
	if err := Cmd(home, []string{"--profile", "--port", "ls"}); err == nil {
		t.Error("a profile named --port")
	}
	if err := Cmd(home, []string{"--profile", "tester-2-u", "ls"}); err != nil {
		t.Error(err)
	}
}

// A machine behind a proxy (HTTP_PROXY, its own exceptions besides) reaches its own browser past it.
func TestPastTheProxy(t *testing.T) {
	crew, _ := sandbox(t, "HTTP_PROXY=http://127.0.0.1:1", "no_proxy=corp.example")
	if out, err := crew("up"); err != nil {
		t.Fatal(err, out)
	}
	defer crew("down")
	if out, err := crew("eval", "1+1"); err != nil || strings.TrimSpace(out) != "2" {
		t.Errorf("%v %s", err, out)
	}
}

// xhr on with another RE captures by it: on the page as it is, and on the ones opened after.
func TestXhrOnAgain(t *testing.T) {
	crew, _ := sandbox(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "hi") }))
	defer srv.Close()
	defer crew("down")
	nav := "nav " + srv.URL + "/; "
	ask := "eval Promise.all([fetch('/one'), fetch('/two')]).then(() => new Promise(done => setTimeout(done, 200))); xhr log"
	if out, err := crew("run", "xhr on /one; "+nav+ask); err != nil || !strings.Contains(out, "GET /one 200") {
		t.Fatalf("the first: %v %s", err, out)
	}
	for _, steps := range []string{"xhr on /two; xhr clear; " + ask, "xhr on /two; xhr clear; " + nav + ask} {
		crew("xhr", "on", "/one")
		if out, err := crew("run", steps); err != nil || !strings.Contains(out, "GET /two 200") || strings.Contains(out, "GET /one 200") {
			t.Errorf("%s: %v %s", steps, err, out)
		}
	}
}

// A step that did not do its thing says so: each of these read as done, and the agent went on from the page it was not on.
func TestStepsSayWhatDidNotHappen(t *testing.T) {
	crew, _ := sandbox(t)
	hang := make(chan bool)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		switch r.URL.Path {
		case "/hangs":
			<-hang
		case "/broken":
			w.WriteHeader(http.StatusBadGateway)
		}
		io.WriteString(w, `<input id=p><button onclick="confirm('Delete it?')">Delete</button>`)
	}))
	defer srv.Close()
	defer close(hang)
	defer crew("down")
	if out, err := crew("text"); err != nil || !strings.Contains(out, "a new one is on a blank page") {
		t.Errorf("a browser started anew under a step: %v %s", err, out)
	}
	if out, err := crew("nav", srv.URL+"/"); err != nil || strings.TrimSpace(out) != srv.URL+"/" {
		t.Fatalf("a page: %v %s", err, out)
	}
	if out, err := crew("click", "text=Delete"); err != nil || !strings.Contains(out, "the page asked (confirm): «Delete it?», dismissed") {
		t.Errorf("a click that asked: %v %s", err, out)
	}
	if out, err := crew("fillpw", "#p"); err == nil || !strings.Contains(out, "$PW is empty") {
		t.Errorf("a password not set: %v %s", err, out)
	}
	if out, err := crew("nav", srv.URL+"/broken"); err != nil || !strings.Contains(out, "/broken (HTTP 502)") {
		t.Errorf("a server's error: %v %s", err, out)
	}
	if out, err := crew("nav", srv.URL+"/hangs"); err == nil || !strings.Contains(out, "/hangs gave no answer in 8 s: the page is still "+srv.URL+"/broken") {
		t.Errorf("a server that does not answer: %v %s", err, out)
	}
}

// Help and a word that is no step start no browser: one asked for help stood half an hour on the profile human.
func TestHelpStartsNoBrowser(t *testing.T) {
	t.Setenv("PATH", "") // no Node: a start would say so
	home := t.TempDir()
	for _, a := range [][]string{nil, {"--help"}, {"-h"}, {"help"}} {
		if err := Cmd(home, a); err != nil {
			t.Errorf("crew browser %s: %v", a, err)
		}
	}
	if err := Cmd(home, []string{"clik", "text=Go"}); err == nil || !strings.Contains(err.Error(), `no "clik"`) {
		t.Errorf("a word that is no step: %v", err)
	}
	if _, err := os.Stat(root(home)); err == nil {
		t.Error("a profile was opened")
	}
	for _, a := range []string{"nav", "click", "fill", "wait", "gone", "text", "url", "eval", "shot", "key", "xhr", "cookies", "run"} {
		if err := Cmd(home, []string{a}); err == nil || !strings.Contains(err.Error(), "Node.js") {
			t.Errorf("%s does not reach the browser: %v", a, err)
		}
	}
}

// Profiles add up, 400 MB of caches each: one long unused keeps its login alone.
func TestLongUnusedProfileKeepsItsLoginNotItsCaches(t *testing.T) {
	home := t.TempDir()
	profile := func(name string, unused time.Duration) string {
		dir := profileDir(home, name)
		for _, f := range []string{"Default/Cache/Cache_Data/f_01", "Default/Code Cache/js/index", "Default/Cookies"} {
			if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, f)), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, f), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		touch(dir)
		at := time.Now().Add(-unused)
		os.Chtimes(filepath.Join(dir, "used"), at, at)
		return dir
	}
	has := func(dir, f string) bool { _, err := os.Stat(filepath.Join(dir, "Default", f)); return err == nil }
	old, up, fresh := profile("old", 8*24*time.Hour), profile("up", 8*24*time.Hour), profile("fresh", time.Hour)
	lock, err := platform.LockFile(filepath.Join(up, "host.lock")) // its browser runs
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	dropCaches(home, time.Now())
	if has(old, "Cache") || has(old, "Code Cache") || !has(old, "Cookies") {
		t.Fatal("long unused: want its login alone")
	}
	for _, dir := range []string{up, fresh} {
		if !has(dir, "Cache") || !has(dir, "Code Cache") {
			t.Fatalf("%s lost its caches", dir)
		}
	}
}
