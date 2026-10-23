package main

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rasa04/crew/internal/agent"
	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/loop"
	"github.com/rasa04/crew/internal/platform"
	"github.com/rasa04/crew/internal/store"
	"github.com/rasa04/crew/internal/store/storetest"
)

// TestMain lets dial start this binary as the daemon, as it starts crew.
// Times print in UTC: the golden files hold them.
func TestMain(m *testing.M) {
	time.Local = time.UTC
	if len(os.Args) == 2 && os.Args[1] == "serve" {
		if err := run(os.Args[1:]); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func startTest(t *testing.T) (*daemon, *client) {
	t.Helper()
	return startAs(t, "alice")
}

// startAs starts a daemon of its own person.
func startAs(t *testing.T, owner string) (*daemon, *client) {
	t.Helper()
	// Short path: unix socket paths are capped at 104 bytes on macOS.
	dir, err := os.MkdirTemp("", "vc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("CREW_OWNER", owner)
	t.Setenv("CREW_UI_ADDR", "127.0.0.1:0")
	d, err := startDaemon(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.close)
	c, err := dial(dir)
	if err != nil {
		t.Fatal(err)
	}
	return d, c
}

func TestSecondDaemonRefused(t *testing.T) {
	d, _ := startTest(t)
	if _, err := startDaemon(d.dir); err == nil {
		t.Fatal("two daemons on one directory")
	}
}

func TestJoinRefusesAnotherSessionsName(t *testing.T) {
	d, c := startTest(t)
	me := os.Getppid() // a watch tells its parent, the session it runs under
	if err := c.post("/api/join", map[string]any{"name": "orchestrator", "session": me}, nil); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	go c.watch(ctx, store.Filter{For: "orchestrator"}, d.store.Pos(), func(store.View) {})
	for i := 0; !d.store.HeldElsewhere("orchestrator", me+2); i++ {
		if i > 100 {
			t.Fatal("the watch never listened")
		}
		time.Sleep(10 * time.Millisecond)
	}
	err := c.post("/api/join", map[string]any{"name": "orchestrator", "session": me + 1}, nil)
	if err == nil || !strings.Contains(err.Error(), "another session") {
		t.Fatalf("a second session took the orchestrator's name: %v", err)
	}
	if err := c.post("/api/join", map[string]any{"name": "orchestrator", "session": me}, nil); err != nil {
		t.Fatalf("the session itself joins again: %v", err)
	}
	if err := c.post("/api/join", map[string]any{"name": "orchestrator"}, nil); err != nil {
		t.Fatalf("a join that does not tell its session: %v", err)
	}
	// A second session's watch is refused as its join is: two must not act on one name's events.
	if _, err := c.watch(ctx, store.Filter{For: "orchestrator", Session: me + 1}, d.store.Pos(), func(store.View) {}); err == nil || !strings.Contains(err.Error(), "another session") {
		t.Fatalf("another session's watch: %v", err)
	}
}

func TestWaitDeliversOverSocket(t *testing.T) {
	_, c := startTest(t)
	var j struct{ Pos uint64 }
	if err := c.post("/api/join", map[string]string{"name": "bot"}, &j); err != nil {
		t.Fatal(err)
	}
	got := make(chan []store.View, 1)
	go func() {
		vs, err := c.wait(store.Filter{For: "bot"}, j.Pos, 5)
		if err != nil {
			t.Error(err)
		}
		got <- vs
	}()
	time.Sleep(100 * time.Millisecond)
	if _, err := c.write("", "r1", "msg", fold.MsgBody{Text: "build done", To: []string{"bot"}}); err != nil {
		t.Fatal(err)
	}
	select {
	case vs := <-got:
		if len(vs) != 1 || !strings.Contains(lineOf(vs[0]), "alice → bot: build done") {
			t.Fatalf("got %+v", vs)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("wait did not wake up")
	}

	if _, err := c.write("bot", "r1", "lease", fold.LeaseBody{Op: "take"}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.write("", "r1", "lease", fold.LeaseBody{Op: "take"}); err == nil || !strings.Contains(err.Error(), "leased by bot") {
		t.Fatalf("err = %v, want busy", err)
	}
}

func TestUIGuard(t *testing.T) {
	d, _ := startTest(t)
	token, _ := uiToken(d.dir)
	base := "http://" + d.uiAddr
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	status := func(req *http.Request) int {
		resp, err := noRedirect.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	req, _ := http.NewRequest("GET", base+"/api/rooms", nil)
	if code := status(req); code != http.StatusUnauthorized {
		t.Fatalf("no token: %d", code)
	}
	req, _ = http.NewRequest("GET", base+"/?t="+token, nil)
	req.Host = "evil.example:80"
	if code := status(req); code != http.StatusForbidden {
		t.Fatalf("foreign host: %d", code)
	}
	req, _ = http.NewRequest("GET", base+"/?t="+token, nil)
	if code := status(req); code != http.StatusSeeOther {
		t.Fatalf("token login: %d", code)
	}
	cookie := &http.Cookie{Name: "crew-" + d.uiAddr[strings.LastIndex(d.uiAddr, ":")+1:], Value: token}
	req, _ = http.NewRequest("POST", base+"/api/post", strings.NewReader(`{"room":"r1","kind":"msg","body":{"text":"x"}}`))
	req.AddCookie(cookie)
	req.Header.Set("Origin", "http://evil.example")
	if code := status(req); code != http.StatusForbidden {
		t.Fatalf("cross-origin post: %d", code)
	}
	req, _ = http.NewRequest("POST", base+"/api/join", strings.NewReader(`{"name":"x"}`))
	req.AddCookie(cookie)
	if code := status(req); code != http.StatusForbidden {
		t.Fatalf("join from browser: %d", code)
	}
	for _, path := range []string{"/", "/SETTINGS-273", "/settings", "/-/settings"} { // a room's address, and the settings', open the page
		req, _ = http.NewRequest("GET", base+path, nil)
		req.AddCookie(cookie)
		if code := status(req); code != http.StatusOK {
			t.Fatalf("page at %s: %d", path, code)
		}
	}
	for value, want := range map[string]int{token: http.StatusOK, "wrong": http.StatusUnauthorized} {
		req, _ = http.NewRequest("GET", base+"/api/rooms", nil)
		req.AddCookie(&http.Cookie{Name: "veche", Value: value}) // a tab signed in before the cookie took the port, and before Crew took its name
		if code := status(req); code != want {
			t.Fatalf("old cookie %q: %d, want %d", value, code, want)
		}
	}
	// What only local tools may do, the page may not: loops run commands.
	for _, path := range []string{"/api/stop", "/api/loop", "/api/loop/stop", "/api/busy", "/api/name", "/api/join"} {
		req, _ = http.NewRequest("POST", base+path, strings.NewReader(`{}`))
		req.AddCookie(cookie)
		if code := status(req); code != http.StatusForbidden {
			t.Errorf("%s from the page: %d", path, code)
		}
	}
	// A page on another port of this host carries the cookie: it gets nothing but a link opened.
	for _, c := range []struct {
		path, mode string
		want       int
	}{{"/api/watch?for=x", "no-cors", http.StatusForbidden}, {"/api/rooms", "cors", http.StatusForbidden}, {"/api/watch?for=x", "navigate", http.StatusForbidden}, {"/r1", "navigate", http.StatusOK}} {
		req, _ = http.NewRequest("GET", base+c.path, nil)
		req.AddCookie(cookie)
		req.Header.Set("Sec-Fetch-Site", "same-site")
		req.Header.Set("Sec-Fetch-Mode", c.mode)
		if code := status(req); code != c.want {
			t.Errorf("same-site %s %s: %d, want %d", c.mode, c.path, code, c.want)
		}
	}
	req, _ = http.NewRequest("GET", base+"/", nil)
	req.AddCookie(cookie)
	if resp, err := noRedirect.Do(req); err != nil || resp.Header.Get("X-Frame-Options") != "DENY" || resp.Header.Get("Content-Security-Policy") != "frame-ancestors 'none'" {
		t.Errorf("the page can be framed: %v", err)
	}
	req, _ = http.NewRequest("GET", base+"/api/peers", nil)
	req.AddCookie(cookie)
	if resp, err := noRedirect.Do(req); err == nil {
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if strings.Contains(string(b), "config") || !strings.Contains(string(b), "peers") {
			t.Errorf("the page got more than the devices: %s", b)
		}
	}
}

// An agent cannot dress up as the human or change the role its rights go by; the page can.
func TestLocalToolsCannotTakeRoles(t *testing.T) {
	d, c := startTest(t)
	set := func(q map[string]string) error { var m map[string]fold.Person; return c.post("/api/people", q, &m) }
	if err := set(map[string]string{"name": "bot", "role": "tester"}); err != nil {
		t.Fatal("the first role, as the mod sets it:", err)
	}
	if err := set(map[string]string{"name": "bot", "role": "auditor"}); err == nil {
		t.Fatal("an agent changed its role")
	}
	c.post("/api/join", map[string]any{"name": "ivy", "rooms": []string{"fresh"}}, nil) // its orchestrator joins it into a new room, as the skill says
	if err := set(map[string]string{"name": "ivy", "role": "tester"}); err != nil {
		t.Fatal("the first role of an agent joined into a new room:", err)
	}
	c.post("/api/join", map[string]string{"name": "eva"}, nil)
	c.write("eva", "r", "msg", fold.MsgBody{Text: "at work"})
	if err := set(map[string]string{"name": "eva", "role": "tester"}); err == nil {
		t.Fatal("an agent at work gave itself a role, and the rights that go with it")
	}
	if err := set(map[string]string{"name": d.store.Owner(), "display": "x"}); err == nil {
		t.Fatal("a local tool changed the human's look")
	}
	if err := set(map[string]string{"name": "bot", "display": d.store.Owner()}); err == nil {
		t.Fatal("an agent took the human's name for its display")
	}
}

func TestLeaseWaitTakesWhenFree(t *testing.T) {
	_, c := startTest(t)
	for _, n := range []string{"a1", "a2"} {
		if err := c.post("/api/join", map[string]string{"name": n}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.write("a1", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take", TTL: 600}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- leaseWait(c, "a2", "r", fold.LeaseBody{Res: "m4", Op: "take", TTL: 600}) }()
	time.Sleep(200 * time.Millisecond)
	if _, err := c.write("a1", "r", "lease", fold.LeaseBody{Res: "m4", Op: "release"}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("lease --wait did not take the freed lease")
	}
	var st store.RoomState
	if err := c.get("/api/room?name=r&limit=1", &st); err != nil || len(st.Leases) != 1 || st.Leases[0].Holder != "a2" {
		t.Fatalf("leases %v %+v", err, st.Leases)
	}
}

func TestLeaseWaitOutlivesARestart(t *testing.T) {
	d, c := startTest(t)
	for _, n := range []string{"a1", "a2"} {
		if err := c.post("/api/join", map[string]string{"name": n}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.write("a1", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take", TTL: 600}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- leaseWait(c, "a2", "r", fold.LeaseBody{Res: "m4", Op: "take", TTL: 600}) }()
	time.Sleep(200 * time.Millisecond)
	d.close()
	d2, err := startDaemon(d.dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d2.close)
	if _, err := c.write("a1", "r", "lease", fold.LeaseBody{Res: "m4", Op: "release"}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("lease --wait did not take the freed lease")
	}
}

func TestMCPWaitOnOneRoomKeepsOthersUnread(t *testing.T) {
	_, c := startTest(t)
	m := &mcpServer{c: c}
	if _, err := m.call("join", json.RawMessage(`{"name":"a2"}`)); err != nil {
		t.Fatal(err)
	}
	for _, room := range []string{"s", "r"} {
		if _, err := c.write("", room, "msg", fold.MsgBody{Text: "for a2 in " + room, To: []string{"a2"}}); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := m.call("wait", json.RawMessage(`{"room":"r","timeout_seconds":1}`)); err != nil || !strings.Contains(got, "for a2 in r") {
		t.Fatalf("wait r: %q %v", got, err)
	}
	if got, err := m.call("wait", json.RawMessage(`{"timeout_seconds":1}`)); err != nil || !strings.Contains(got, "for a2 in s") {
		t.Fatalf("wait after it skipped room s: %q %v", got, err)
	}
}

func TestMCPOneSessionManyAgents(t *testing.T) {
	_, c := startTest(t)
	m := &mcpServer{c: c}
	call := func(tool, args string) (string, error) { return m.call(tool, json.RawMessage(args)) }
	if _, err := call("join", `{"name":"orchestrator","rooms":["t-1"]}`); err != nil {
		t.Fatal(err)
	}
	if got, _ := call("send", `{"room":"t-1","text":"one agent here"}`); !strings.Contains(got, "orchestrator: one agent here") {
		t.Fatalf("send as the only one: %q", got)
	}
	if got, err := call("join", `{"name":"t-1-agent"}`); err != nil || !strings.Contains(got, "passes as") {
		t.Fatalf("second join: %q %v", got, err)
	}
	if _, err := call("send", `{"room":"t-1","text":"who am I"}`); err == nil || !strings.Contains(err.Error(), "pass as") {
		t.Fatalf("an unnamed call went through: %v", err)
	}
	if _, err := call("send", `{"room":"t-1","text":"x","as":"stranger"}`); err == nil {
		t.Fatal("a name that never joined here wrote")
	}
	if got, _ := call("send", `{"room":"t-1","text":"fixed it","as":"t-1-agent"}`); !strings.Contains(got, "t-1-agent: fixed it") {
		t.Fatalf("send as the subagent: %q", got)
	}
	// Joined with rooms, the orchestrator hears room-wide messages there.
	if _, err := c.write("", "t-1", "msg", fold.MsgBody{Text: "status?"}); err != nil {
		t.Fatal(err)
	}
	if got, err := call("wait", `{"as":"orchestrator","timeout_seconds":1}`); err != nil || !strings.Contains(got, "status?") {
		t.Fatalf("orchestrator wait: %q %v", got, err)
	}
}

func TestShareLinkReadsOneRoomOnly(t *testing.T) {
	t.Setenv("CREW_SHARE_ADDR", "127.0.0.1:0")
	d, c := startTest(t)
	c.write("", "open", "msg", fold.MsgBody{Text: "for the guest"})
	c.write("", "secret", "msg", fold.MsgBody{Text: "not for the guest"})
	var out struct{ Urls []string }
	if err := c.post("/api/share", map[string]any{"room": "open"}, &out); err != nil || len(out.Urls) == 0 {
		t.Fatalf("share: %v %v", err, out.Urls)
	}
	token := out.Urls[0][strings.LastIndex(out.Urls[0], "/")+1:]
	base := "http://" + d.shareAddr + "/s/" + token
	get := func(path string) (int, string) {
		resp, err := http.Get(base + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	var who struct{ UI string }
	if _, body := get("/api/whoami"); c.get("/api/whoami", &who) != nil || len(who.UI) != 12 || !strings.Contains(body, `"ui":"`+who.UI+`"`) {
		t.Fatalf("the page's revision: %q, guest %s", who.UI, body)
	}
	if code, body := get("/api/room?name=secret"); code != 200 || !strings.Contains(body, "for the guest") || strings.Contains(body, "not for the guest") {
		t.Fatalf("room: %d %s", code, body)
	}
	for _, path := range []string{"/api/rooms", "/api/post", "/api/asks"} {
		if code, _ := get(path); code != 404 {
			t.Fatalf("%s answered %d on a read-only link", path, code)
		}
	}
	if resp, _ := http.Get("http://" + d.shareAddr + "/s/" + strings.Repeat("0", 32)); resp.StatusCode != 404 {
		t.Fatal("a wrong token got in")
	}
	c.post("/api/share", map[string]any{"room": "open", "stop": true}, nil)
	if code, _ := get(""); code != 404 {
		t.Fatal("a revoked link still works")
	}
}

func TestAgentCannotEditPeers(t *testing.T) {
	_, c := startTest(t)
	t.Setenv("CREW_HOME", c.dir)
	t.Setenv("CLAUDECODE", "1")
	if err := run([]string{"peer", "allow", strings.Repeat("a", 64)}); err == nil {
		t.Fatal("an agent shell added a peer")
	}
}

func TestPeerEditRestartsDaemon(t *testing.T) {
	d, c := startTest(t)
	t.Setenv("CREW_HOME", c.dir)
	gone := make(chan struct{})
	go func() { <-d.done; d.close(); close(gone) }() // what serve does
	if err := peerCmd(c, c.dir, []string{"listen", "off"}); err != nil {
		t.Fatal(err)
	}
	<-gone
	defer c.post("/api/stop", nil, nil)
	if !c.alive() {
		t.Fatal("a peer edit left the daemon down")
	}
}

func TestManagedDaemonWaitsForTheLock(t *testing.T) {
	dir, err := os.MkdirTemp("", "vc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("CREW_OWNER", "alice")
	t.Setenv("CREW_UI_ADDR", "127.0.0.1:0")
	t.Setenv("CREW_MANAGED", "1")
	held, err := platform.LockFile(filepath.Join(dir, "lock"))
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan *daemon, 1)
	go func() {
		d, err := startDaemon(dir)
		if err != nil {
			t.Error(err)
		}
		started <- d
	}()
	select {
	case <-started:
		t.Fatal("started while another daemon held the lock")
	case <-time.After(300 * time.Millisecond):
	}
	if _, err := os.Stat(filepath.Join(dir, "managed")); err != nil {
		t.Fatal("the directory is not marked managed:", err)
	}
	held.Close()
	select {
	case d := <-started:
		if d != nil {
			d.close()
		}
	case <-time.After(3 * time.Second):
		t.Fatal("did not take the lock once it was free")
	}
}

func TestClientWaitsForAManagedDaemon(t *testing.T) {
	dir, err := os.MkdirTemp("", "vc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	os.WriteFile(filepath.Join(dir, "managed"), []byte("launchctl kickstart gui/1/x"), 0o600)
	defer func(w time.Duration) { managedWait = w }(managedWait)
	managedWait = 300 * time.Millisecond
	if _, err := dial(dir); err == nil || !strings.Contains(err.Error(), "kickstart") {
		t.Fatalf("got %v, want the restart hint", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "lock")); err == nil {
		t.Fatal("the client started a daemon of its own")
	}
}

func TestWatchUnknownNameFails(t *testing.T) {
	_, c := startTest(t)
	done := make(chan error, 1)
	go func() { done <- watchCmd(c, store.Filter{For: "no-such"}, func(string) {}) }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "no-such") {
			t.Fatalf("err %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("watch of an unknown name listens to nothing")
	}
}

func TestMCPTaskRemindsOpenQuestion(t *testing.T) {
	_, c := startTest(t)
	m := &mcpServer{c: c}
	call := func(tool, args string) (string, error) { return m.call(tool, json.RawMessage(args)) }
	call("join", `{"name":"builder","rooms":["builds"]}`)
	call("ask", `{"room":"builds","text":"rebuild?","to":["alice"],"options":["yes","no"]}`)
	got, err := call("task", `{"room":"builds","state":"working","text":"rebuild main4"}`)
	if err != nil || !strings.Contains(got, "still open") {
		t.Fatalf("task: %q %v", got, err)
	}
}

func TestMCPRestartKnowsJoinedAgents(t *testing.T) {
	_, c := startTest(t)
	call := func(m *mcpServer, tool, args string) (string, error) { return m.call(tool, json.RawMessage(args)) }
	old := &mcpServer{c: c}
	call(old, "join", `{"name":"sub-a","rooms":["t-2"]}`)
	call(old, "join", `{"name":"sub-b"}`)
	c.write("", "t-2", "msg", fold.MsgBody{Text: "while you were away", To: []string{"sub-a"}})
	m := &mcpServer{c: c} // a resumed session starts a new crew mcp
	if got, err := call(m, "wait", `{"as":"sub-a","timeout_seconds":1}`); err != nil || !strings.Contains(got, "while you were away") {
		t.Fatalf("wait after a restart: %q %v", got, err)
	}
	if _, err := call(m, "send", `{"as":"sub-c","room":"t-2","text":"x"}`); err == nil {
		t.Fatal("a name nobody joined wrote")
	}
	if _, err := call(m, "send", `{"as":"sub-b","room":"t-2","text":"b here"}`); err != nil {
		t.Fatal(err)
	}
	if _, err := call(m, "card", `{"room":"t-2"}`); err != nil {
		t.Fatalf("reading a card with two agents here: %v", err)
	}
}

func TestReadLeavesOutOldTasksAndTheirSteps(t *testing.T) {
	old := time.Now().Add(-2 * time.Hour).UnixMilli()
	body := func(b fold.TaskBody) json.RawMessage { j, _ := json.Marshal(b); return j }
	st := &store.RoomState{Name: "r",
		Tasks: []store.TaskView{{ID: "aaaa1111", State: "completed", Title: "old build", Updated: old}, {ID: "bbbb2222", State: "working", Title: "deploy", Updated: old}},
		Entries: []store.View{
			{Kind: "task", ID: "bbbb2222", Body: body(fold.TaskBody{State: "working", Text: "deploy"})},
			{Kind: "task", Body: body(fold.TaskBody{Task: "bbbb2222", State: "working", Progress: "3/10"})},
			{Kind: "task", Body: body(fold.TaskBody{Task: "bbbb2222", State: "failed", Text: "no disk"})},
		}}
	got := roomText(st)
	if strings.Contains(got, "old build") || strings.Contains(got, "3/10") || !strings.Contains(got, "working  — deploy") || !strings.Contains(got, "no disk") {
		t.Fatal(got)
	}
}

func TestBusyOutlivesARestart(t *testing.T) {
	d, c := startTest(t)
	c.post("/api/join", map[string]string{"name": "a1"}, nil)
	if err := c.post("/api/busy", map[string]any{"name": "a1", "for": 600, "tokens": 5000, "window": 200000}, nil); err != nil {
		t.Fatal(err)
	}
	d.close()
	d2, err := startDaemon(d.dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d2.close)
	var got struct {
		Busy map[string]int64
		Ctx  map[string]agent.ContextUse
	}
	if err := c.get("/api/busy", &got); err != nil || got.Busy["a1"] == 0 || got.Ctx["a1"].Tokens != 5000 {
		t.Fatalf("after a restart: %+v %v", got, err)
	}
}

func TestMCPSendTakesPicturesByPath(t *testing.T) {
	_, c := startTest(t)
	m := &mcpServer{c: c}
	m.call("join", json.RawMessage(`{"name":"shooter"}`))
	shot := filepath.Join(t.TempDir(), "shot.png")
	os.WriteFile(shot, []byte("png"), 0o600)
	args, _ := json.Marshal(map[string]string{"room": "r", "text": "look ![x](" + shot + ") ![y](/no/such.png)"})
	if _, err := m.call("send", args); err != nil {
		t.Fatal(err)
	}
	var st store.RoomState
	c.get("/api/room?name=r", &st)
	var b fold.MsgBody
	json.Unmarshal(st.Entries[len(st.Entries)-1].Body, &b)
	if len(b.Files) != 1 || strings.Contains(b.Text, shot) || !strings.Contains(b.Text, "](/no/such.png)") {
		t.Fatalf("stored %+v", b)
	}
	if _, err := m.call("send", json.RawMessage(`{"room":"r","text":"log","files":["no-such.log"]}`)); err == nil || !strings.Contains(err.Error(), "pass an absolute path") {
		t.Fatalf("a relative path: %v", err)
	}
}

func TestPushOfATaskBranchTakesItsTrackBackAndARelease(t *testing.T) {
	d, c := startTest(t)
	for _, n := range []string{"dev", "auditor"} {
		if err := c.post("/api/join", map[string]string{"name": n}, nil); err != nil {
			t.Fatal(err)
		}
	}
	fold.SaveRights(d.dir, fold.Rights{Card: map[string][]string{"ai": {"auditor"}}})
	c.write("", "TT-1", "card", fold.CardBody{Fields: map[string]string{"responsible": "dev", "branch": "feature/TT-1 @ 1a2b", "build": "ok"}})
	c.write("auditor", "TT-1", "card", fold.CardBody{Fields: map[string]string{"ai": "ok"}})
	c.write("", "TT-2", "card", fold.CardBody{Fields: map[string]string{"ship": "run в релизе QA-1"}})
	if why := inRelease(c, []string{"feature/TT-1", "TT-2-m4"}); strings.Contains(why, "TT-1") || !strings.Contains(why, "TT-2-m4: TT-2 в отгрузке") {
		t.Fatalf("in release: %q", why)
	}
	if why := inRelease(c, []string{"stand/TT-1-TT-2"}); !strings.Contains(why, "TT-2 в отгрузке") { // a stand branch built from two tickets
		t.Fatalf("a stand branch of a ticket in a release, named second: %q", why)
	}
	annulTrack(c, []string{"TT-1-m4"}) // a stand branch is not the task's own
	if st, _ := c.room("TT-1", 5); st.Card["ai"] != "ok" {
		t.Fatalf("a stand branch took the track back: %v", st.Card)
	}
	annulTrack(c, []string{"feature/PHP-8-TT-1"}) // not the task's own branch, whichever its keys
	if st, _ := c.room("TT-1", 5); st.Card["ai"] != "ok" {
		t.Fatalf("another branch took the track back: %v", st.Card)
	}
	c.write("", "TT-3", "card", fold.CardBody{Fields: map[string]string{"responsible": "dev", "branch": "fix/PHP-8-TT-3", "build": "ok"}})
	if annulTrack(c, []string{"fix/PHP-8-TT-3"}); func() string { st, _ := c.room("TT-3", 5); return st.Card["build"] }() != "" {
		t.Fatal("the task's own branch, its key named second, kept its build")
	}
	c.write("", "TT-4", "card", fold.CardBody{Fields: map[string]string{"responsible": "dev", "branch": "ядро feature/TT-5, v3 feature/TT-4", "build": "ok"}})
	if annulTrack(c, []string{"feature/TT-5"}); func() string { st, _ := c.room("TT-4", 5); return st.Card["build"] }() != "" {
		t.Fatal("a branch named after another ticket, the room's own by its card, kept its build")
	}
	annulTrack(c, []string{"feature/TT-1"})
	st, _ := c.room("TT-1", 5)
	if st.Card["ai"] != "" || st.Card["build"] != "" || st.Card["branch"] == "" {
		t.Fatalf("after the push: %v", st.Card)
	}
	if last := st.Entries[len(st.Entries)-1]; last.From != "dev" || !strings.Contains(string(last.Body), "ИИ-аудит, сборка сброшены") {
		t.Fatalf("said: %s %s", last.From, last.Body)
	}
}

// A log past eight megabytes keeps its last one, from a whole line.
func TestLogIsTrimmed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "crew.log")
	line := strings.Repeat("x", 99) + "\n"
	os.WriteFile(path, []byte(strings.Repeat(line, 9<<20/len(line))), 0o600)
	trimLog(path)
	b, _ := os.ReadFile(path)
	if len(b) > 1<<20 || len(b) < 1<<19 || !strings.HasPrefix(string(b), line) {
		t.Fatalf("%d bytes, starts %q", len(b), b[:10])
	}
}

// A read asking for more than the daemon gives gets the most it gives, not its default.
func TestRoomReadOverTheCapGetsTheCap(t *testing.T) {
	d, c := startTest(t)
	for i := range 60 {
		storetest.MustPost(t, d.store, "", "r", "msg", fold.MsgBody{Text: strconv.Itoa(i)})
	}
	if st, err := c.room("r", 6000); err != nil || len(st.Entries) != 60 {
		t.Fatalf("read 6000 of 60: %d %v", len(st.Entries), err)
	}
}

// A watch from a Monitor runs under shells: its session is the process past them.
func TestSessionPIDSkipsShells(t *testing.T) {
	tree := map[int]struct {
		ppid int
		name string
	}{40: {30, "/bin/zsh"}, 30: {20, "-zsh"}, 20: {10, "claude"}, 10: {1, "launchd"}}
	parent := func(pid int) (int, string, bool) { p, ok := tree[pid]; return p.ppid, p.name, ok }
	if got := sessionPID(40, parent); got != 20 {
		t.Fatalf("session %d, want 20: the shells are skipped, claude is not", got)
	}
	if got := sessionPID(20, parent); got != 20 {
		t.Fatalf("session %d, want 20: no shell between", got)
	}
	if got := sessionPID(99, parent); got != 99 {
		t.Fatalf("session %d, want 99: an unknown parent stays as given", got)
	}
}

// A watcher's task carries where what it watches stands.
func TestRoomTasksShowAWatchersNow(t *testing.T) {
	dir := t.TempDir()
	s := storetest.Open(t, dir)
	s.JoinLoop("w")
	storetest.MustPost(t, s, "w", "r", "task", fold.TaskBody{State: "working", Text: "watch"})
	os.MkdirAll(filepath.Join(dir, "watch"), 0o700)
	os.WriteFile(loop.NowPath(dir, "w"), []byte("Тикет: «Готово»"), 0o600)
	st, err := s.RoomState("r", 1)
	if err == nil {
		st = withNow(dir, st)
	}
	if err != nil || len(st.Tasks) != 1 || st.Tasks[0].Now != "Тикет: «Готово»" {
		t.Fatalf("tasks %+v, %v", st, err)
	}
}
