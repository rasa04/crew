package mcp

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rasa04/crew/internal/api"
	"github.com/rasa04/crew/internal/client"
	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/golden"
	"github.com/rasa04/crew/internal/journal"
	"github.com/rasa04/crew/internal/platform"
	"github.com/rasa04/crew/internal/store"
	"github.com/rasa04/crew/internal/store/storetest"
)

// TestMain lets client.Dial start this binary as the daemon, as it starts
// crew, and a test start it as the MCP server.
func TestMain(m *testing.M) {
	os.Setenv("CLAUDE_CONFIG_DIR", os.TempDir()+"/crew-test-no-claude") // no Crew plugin of this machine's: no flow
	if len(os.Args) == 2 && os.Args[1] == "serve" {
		if err := api.Serve(platform.Home()); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	if len(os.Args) == 2 && os.Args[1] == "mcp" {
		if f, err := os.OpenFile(os.Getenv("MCP_TEST_STARTS"), os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o600); err == nil { // each build its process has been
			fmt.Fprintln(f, os.Getpid())
			f.Close()
		}
		if err := Run(platform.Home()); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	client.ManagedWait = 5 * time.Second // for all of them: Run's first call reads it still when the next test has begun
	os.Exit(m.Run())
}

// startTest starts a daemon of alice's.
func startTest(t *testing.T) (*api.Daemon, *client.Client) {
	t.Helper()
	// Short path: unix socket paths are capped at 104 bytes on macOS.
	dir, err := os.MkdirTemp("", "vc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("CREW_OWNER", "alice")
	t.Setenv("CREW_UI_ADDR", "127.0.0.1:0")
	d, err := api.Start(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Close)
	c, err := client.Dial(dir)
	if err != nil {
		t.Fatal(err)
	}
	// The test's session orchestrates: for now the one way a session joins other names.
	if err := c.Post("/api/join", map[string]any{"name": "orchestrator", "session": os.Getppid()}, nil); err != nil {
		t.Fatal(err)
	}
	return d, c
}

// handle takes a message to its end, as a session that sends one at a time sees it.
func (m *mcpServer) handle(b []byte) {
	if run := m.begin(b); run != nil {
		run()
	}
}

// A session's server lives for days, and an update of crew never reached it: it goes over to the new build at a
// request, in the same process on the same pipes, with its names and what they have read. Not to one that does not
// run, or knows nothing of this, or was not the one tried, and not while a call is under way.
func TestMCPGoesOverToANewBuild(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no exec in place")
	}
	d, c := startTest(t)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	exe, ran := filepath.Join(dir, "crew"), filepath.Join(dir, "ran")
	put := func(b []byte) { // in place as an update puts it
		if err := os.WriteFile(exe+".new", b, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(exe+".new", exe); err != nil {
			t.Fatal(err)
		}
	}
	put(bin) // not a link to it: macOS kills a file's start now and then while another link of the file goes
	build := func(script string) { put([]byte("#!/bin/sh\n" + script)) }
	c.Post("/api/join", map[string]any{"name": "orchestrator", "session": os.Getpid()}, nil) // the server's session is this process
	mcp := exec.Command(exe, "mcp")
	mcp.Env = append(os.Environ(), "CREW_HOME="+d.Dir)
	in, _ := mcp.StdinPipe()
	out, _ := mcp.StdoutPipe()
	if err := mcp.Start(); err != nil {
		t.Fatal(err)
	}
	defer mcp.Wait()
	defer in.Close()
	over := func() bool {
		b, _ := os.ReadFile(ran)
		return slices.Contains(strings.Fields(string(b)), strconv.Itoa(mcp.Process.Pid))
	}
	replies := bufio.NewScanner(out)
	send := func(tool, args string) {
		fmt.Fprintf(in, `{"jsonrpc":"2.0","id":%q,"method":"tools/call","params":{"name":%[1]q,"arguments":%s}}`+"\n", tool, args)
	}
	reply := func(tool string) string {
		t.Helper()
		if !replies.Scan() {
			t.Fatalf("%s: the server ended: %v", tool, mcp.Wait())
		}
		if !strings.Contains(replies.Text(), fmt.Sprintf(`"id":%q`, tool)) {
			t.Fatalf("%s: %q", tool, replies.Text())
		}
		return replies.Text()
	}
	say := func(text string) { c.Write("", "r", "msg", fold.MsgBody{Text: text, To: []string{"kay"}}) }

	send("join", `{"name":"kay","rooms":["r"]}`)
	reply("join")
	say("one")
	send("wait", `{"room":"r"}`)
	if got := reply("wait"); !strings.Contains(got, "one") {
		t.Fatal(got)
	}
	build("exit 1")
	send("rooms", `{}`)
	reply("rooms")
	build("cat >/dev/null") // starts and serves, but does not say it took the request
	send("rooms", `{}`)
	reply("rooms")
	build(fmt.Sprintf("echo '#!/usr/bin/false' >%[1]q; chmod +x %[1]q; mv %[1]q %[2]q\nexec %[3]q \"$@\"", exe+".new", exe, self)) // good, and another in its place before it is gone over to
	send("rooms", `{}`)
	reply("rooms")

	send("wait", `{"room":"r"}`)
	for len(d.Store.Listeners()) == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	build(fmt.Sprintf("echo $$ >>%q\nexec %q \"$@\"", ran, self))
	send("rooms", `{}`)
	reply("rooms")
	if over() {
		t.Fatal("it went over with a call under way")
	}
	say("two")
	if got := reply("wait"); !strings.Contains(got, "two") {
		t.Fatal(got)
	}

	say("three")
	send("wait", `{}`) // no name told: the one that joined
	if got := reply("wait"); !strings.Contains(got, "three") || strings.Contains(got, "one") || strings.Contains(got, "two") {
		t.Fatal(got)
	}
	if !over() {
		t.Fatal("it is the old build still")
	}
}

// Two updates of crew in a row, as on a day of fixes: the second build takes over what the server holds now. What the
// first take-over brought stays in the process's environment, and the build after it would begin from there: the request
// answered then done again, a message sent twice, and the one at hand never answered.
func TestMCPGoesOverToTheNextBuildToo(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no exec in place")
	}
	d, c := startTest(t)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	exe, starts := filepath.Join(dir, "crew"), filepath.Join(dir, "starts")
	build := func() { // this binary once more, put in place as an update puts it
		if err := os.WriteFile(exe+".new", bin, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(exe+".new", exe); err != nil {
			t.Fatal(err)
		}
	}
	build()
	c.Post("/api/join", map[string]any{"name": "orchestrator", "session": os.Getpid()}, nil) // the server's session is this process
	mcp := exec.Command(exe, "mcp")
	mcp.Env = append(os.Environ(), "CREW_HOME="+d.Dir, "MCP_TEST_STARTS="+starts)
	in, _ := mcp.StdinPipe()
	out, _ := mcp.StdoutPipe()
	if err := mcp.Start(); err != nil {
		t.Fatal(err)
	}
	defer mcp.Wait()
	defer in.Close()
	builds := func() int { // how many the server's process has been
		b, _ := os.ReadFile(starts)
		return strings.Count("\n"+string(b), "\n"+strconv.Itoa(mcp.Process.Pid)+"\n")
	}
	replies := bufio.NewScanner(out)
	call := func(tool, args string) {
		t.Helper()
		fmt.Fprintf(in, `{"jsonrpc":"2.0","id":%q,"method":"tools/call","params":{"name":%[1]q,"arguments":%s}}`+"\n", tool, args)
		if !replies.Scan() || !strings.Contains(replies.Text(), fmt.Sprintf(`"id":%q`, tool)) {
			t.Fatalf("%s: %q %v", tool, replies.Text(), replies.Err())
		}
	}
	call("join", `{"name":"kay","rooms":["r"]}`)
	build()
	call("send", `{"room":"r","text":"once"}`)
	if n := builds(); n != 2 {
		t.Fatalf("after one update the server has been %d builds", n)
	}
	build()
	call("rooms", `{}`)
	if n := builds(); n != 3 {
		t.Fatalf("after two updates the server has been %d builds", n)
	}
	st, err := d.Store.RoomState("r", 10)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(slices.DeleteFunc(st.Entries, func(v store.View) bool { return v.Kind != "msg" })); n != 1 {
		t.Fatalf("one send, and the room has it %d times", n)
	}
}

// The JSON-RPC layer agents talk to: each line in, its reply out.
func TestMCPProtocol(t *testing.T) {
	_, c := startTest(t)
	var out bytes.Buffer
	m := &mcpServer{c: c, out: &out}
	ask := func(line string) map[string]any {
		t.Helper()
		out.Reset()
		m.handle([]byte(line))
		if out.Len() == 0 {
			return nil
		}
		var r map[string]any
		if err := json.Unmarshal(out.Bytes(), &r); err != nil {
			t.Fatalf("%s: %q", line, out.String())
		}
		return r
	}
	code := func(r map[string]any) float64 {
		e, _ := r["error"].(map[string]any)
		c, _ := e["code"].(float64)
		return c
	}
	init := ask(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"1999-01-01"}}`)
	if v := init["result"].(map[string]any)["protocolVersion"]; v != mcpVersions[0] {
		t.Errorf("an unknown version answered with %v, want the newest known", v)
	}
	if r := ask(`{"jsonrpc":"2.0","method":"notifications/initialized"}`); r != nil {
		t.Errorf("a notification answered: %v", r)
	}
	for line, want := range map[string]float64{
		`{"id":2,"method":`:                                                       -32700, // not JSON
		`[{"jsonrpc":"2.0","id":3,"method":"ping"}]`:                              -32600, // a batch
		`{"jsonrpc":"2.0","id":null,"method":"ping"}`:                             -32600,
		`{"jsonrpc":"2.0","id":4,"method":"nope"}`:                                -32601,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"nope"}}`: -32602,
	} {
		if got := code(ask(line)); got != want {
			t.Errorf("%s: code %v, want %v", line, got, want)
		}
	}
	list := ask(`{"jsonrpc":"2.0","id":6,"method":"tools/list"}`)["result"].(map[string]any)["tools"].([]any)
	if len(list) != len(tools) {
		t.Errorf("tools/list gave %d tools", len(list))
	}
	ask(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"join","arguments":{"name":"bot"}}}`)
	r := ask(`{"jsonrpc":"2.0","id":"8","method":"tools/call","params":{"name":"send","arguments":{"room":"r","text":"hi there"}}}`)
	res := r["result"].(map[string]any)
	if r["id"] != "8" || res["isError"] != false || !strings.Contains(res["content"].([]any)[0].(map[string]any)["text"].(string), "bot: hi there") {
		t.Errorf("send: %v", r)
	}
}

// A name another session here listens for is not this session's to act as,
// joined or not: its join is refused, and so is a write under it.
func TestMCPActsAsNoNameAnotherSessionHolds(t *testing.T) {
	d, c := startTest(t)
	// The other session, the orchestrator now, which joins its agent tess: a live process, as the daemon
	// lets the orchestrator go when its session's process ends.
	sleep := exec.Command("sleep", "60")
	if err := sleep.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sleep.Process.Kill(); sleep.Wait() })
	other := sleep.Process.Pid
	for _, n := range []string{"orchestrator", "tess"} {
		if err := c.Post("/api/join", map[string]any{"name": n, "session": other}, nil); err != nil {
			t.Fatal(err)
		}
	}
	go c.Watch(t.Context(), store.Filter{For: "tess", Session: other}, d.Store.Pos(), func(store.View) {})
	for i := 0; !d.Store.HeldElsewhere("tess", os.Getppid()); i++ {
		if i > 100 {
			t.Fatal("the watch never listened")
		}
		time.Sleep(10 * time.Millisecond)
	}
	m := &mcpServer{c: c}
	if _, err := m.call(t.Context(), "send", json.RawMessage(`{"room":"r","as":"tess","text":"hi"}`)); err == nil || !strings.Contains(err.Error(), "another session") {
		t.Fatalf("wrote as a name another session holds: %v", err)
	}
}

// A wait over all rooms does not hand over again what a wait on one room did:
// the agent would act on the same request twice.
func TestMCPWaitHandsAnEntryOnce(t *testing.T) {
	_, c := startTest(t)
	m := &mcpServer{c: c}
	if _, err := m.call(t.Context(), "join", json.RawMessage(`{"name":"a2"}`)); err != nil {
		t.Fatal(err)
	}
	c.Write("", "r", "msg", fold.MsgBody{Text: "deploy main4 now", To: []string{"a2"}})
	if got, _ := m.call(t.Context(), "wait", json.RawMessage(`{"room":"r","timeout_seconds":1}`)); !strings.Contains(got, "deploy main4 now") {
		t.Fatalf("the room's wait: %q", got)
	}
	c.Write("", "q", "msg", fold.MsgBody{Text: "and this", To: []string{"a2"}})
	if got, _ := m.call(t.Context(), "wait", json.RawMessage(`{"timeout_seconds":1}`)); strings.Contains(got, "deploy main4 now") || !strings.Contains(got, "and this") {
		t.Fatalf("the wait over all rooms: %q", got)
	}
	if got, _ := m.call(t.Context(), "wait", json.RawMessage(`{"timeout_seconds":1}`)); got != "nothing new" {
		t.Fatalf("then: %q", got)
	}
}

// A daemon gone for a restart is waited out, as the CLI waits it out: every
// tool call failed until something else brought the daemon back.
func TestMCPWaitsOutADaemonRestart(t *testing.T) {
	d, c := startTest(t)
	dir := d.Dir
	t.Setenv("CREW_HOME", dir)
	os.WriteFile(filepath.Join(dir, "managed"), []byte("test"), 0o600) // its service manager brings it back, as below
	d.Close()
	back := make(chan *api.Daemon, 1)
	go func() {
		time.Sleep(300 * time.Millisecond)
		d2, err := api.Start(dir)
		if err != nil {
			t.Error(err)
		}
		back <- d2
	}()
	var out bytes.Buffer
	m := &mcpServer{c: c, out: &out}
	m.handle([]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"rooms","arguments":{}}}`))
	if d2 := <-back; d2 != nil {
		d2.Close()
	}
	if strings.Contains(out.String(), `"isError":true`) {
		t.Fatalf("a call across the restart: %s", out.String())
	}
}

// A session that opens while the daemon is down gets its tools at once, not
// after the daemon: one that did not come up in time left it without Crew for
// good. The first call waits for it.
func TestMCPAnswersBeforeTheDaemonIsUp(t *testing.T) {
	d, _ := startTest(t)
	os.WriteFile(filepath.Join(d.Dir, "managed"), []byte("test"), 0o600) // its service manager brings it back, as below
	d.Close()
	inR, in, _ := os.Pipe()
	out, outW, _ := os.Pipe()
	stdin, stdout := os.Stdin, os.Stdout
	os.Stdin, os.Stdout = inR, outW
	ended := make(chan error, 1)
	go func() { ended <- Run(d.Dir) }()
	defer func() {
		in.Close()
		<-ended
		os.Stdin, os.Stdout = stdin, stdout
	}()
	lines := bufio.NewScanner(out)
	out.SetReadDeadline(time.Now().Add(20 * time.Second)) // the daemon itself is waited for longer
	fmt.Fprintln(in, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)
	if !lines.Scan() || !strings.Contains(lines.Text(), "serverInfo") {
		t.Fatalf("with no daemon, initialize got %q, %v", lines.Text(), lines.Err())
	}
	fmt.Fprintln(in, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"rooms","arguments":{}}}`)
	d2, err := api.Start(d.Dir)
	if err != nil {
		t.Fatal(err)
	}
	defer d2.Close()
	out.SetReadDeadline(time.Now().Add(20 * time.Second))
	if !lines.Scan() || strings.Contains(lines.Text(), `"isError":true`) {
		t.Fatalf("the first call, the daemon coming up: %q, %v", lines.Text(), lines.Err())
	}
}

// A session killed as it waited kept its name for the rest of the wait, up to 50 s: the one started in its place was
// refused it, and worked without Crew. What it was given and nobody read comes to that one.
func TestMCPWaitEndsWithItsSession(t *testing.T) {
	d, c := startTest(t)
	c.Post("/api/join", map[string]any{"name": "a1"}, nil)
	inR, in, _ := os.Pipe()
	stdin := os.Stdin
	os.Stdin = inR
	ended := make(chan error, 1)
	go func() { ended <- Run(d.Dir) }()
	defer func() { os.Stdin = stdin }()
	fmt.Fprintln(in, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"wait","arguments":{"as":"a1","timeout_seconds":50}}}`)
	storetest.Eventually(t, "the wait", func() bool { return d.Store.HeldElsewhere("a1", os.Getppid()+1) })
	in.Close()
	select {
	case <-ended:
	case <-time.After(20 * time.Second):
		t.Fatal("its session is gone, and it waits on")
	}
	storetest.Eventually(t, "the next session let in", func() bool { // the daemon hears of the closed call a moment later
		err := c.Post("/api/join", map[string]any{"name": "a1", "session": os.Getppid() + 1}, nil)
		return err == nil || !strings.Contains(err.Error(), "taken by")
	})
}

// Numbers are JSON numbers, as the tools' schema says: 10.0 is ten.
func TestMCPNumbersAreNumbers(t *testing.T) {
	_, c := startTest(t)
	c.Write("", "r", "msg", fold.MsgBody{Text: "hi"})
	m := &mcpServer{c: c}
	if _, err := m.call(t.Context(), "read", json.RawMessage(`{"room":"r","limit":10.0}`)); err != nil {
		t.Fatalf("read with limit 10.0: %v", err)
	}
	m.call(t.Context(), "join", json.RawMessage(`{"name":"a1"}`))
	if _, err := m.call(t.Context(), "wait", json.RawMessage(`{"timeout_seconds":1.0}`)); err != nil {
		t.Fatalf("wait with timeout 1.0: %v", err)
	}
}

// A tool call that wrote and then lost the daemon is not made again: its
// write reached the daemon. Only a call that reached nothing is repeated.
func TestMCPRepeatsNoWriteThatReachedTheDaemon(t *testing.T) {
	dir, err := os.MkdirTemp("", "vc")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	t.Setenv("CREW_HOME", dir)
	os.WriteFile(filepath.Join(dir, "managed"), []byte("test"), 0o600) // wait, never spawn
	sock := filepath.Join(dir, "crew.sock")
	var posts atomic.Int32
	serve := func(dieAfterPost bool) *http.Server {
		os.Remove(sock)
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Error(err) // also from the goroutine that brings it back
			return &http.Server{}
		}
		srv := &http.Server{}
		srv.SetKeepAlivesEnabled(false) // each request dials: the stop shows
		mux := http.NewServeMux()
		mux.HandleFunc("GET /api/whoami", func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`{"name":"alice","agent":true}`))
		})
		mux.HandleFunc("POST /api/join", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{}`)) })
		mux.HandleFunc("POST /api/post", func(w http.ResponseWriter, r *http.Request) {
			posts.Add(1)
			if dieAfterPost {
				ln.Close() // the daemon stops right after the write; this reply still goes out
				os.Remove(sock)
			}
			w.Write([]byte(`{"pos":1,"room":"r","from":"a1","kind":"task","body":{}}`))
		})
		mux.HandleFunc("GET /api/room", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{}`)) })
		srv.Handler = mux
		go srv.Serve(ln)
		return srv
	}
	s1 := serve(true)
	defer s1.Close()
	out := &bytes.Buffer{}
	m := &mcpServer{c: client.Socket(dir), out: out}
	m.listen("a1", 0)
	back := make(chan *http.Server, 1) // the daemon comes back, as its service manager would bring it
	go func() {
		time.Sleep(500 * time.Millisecond)
		back <- serve(false)
	}()
	defer func() { (<-back).Close() }()
	m.handle([]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"card","arguments":{"room":"r","set":{"step":"build"},"as":"a1"}}}`))
	if n := posts.Load(); n != 1 {
		t.Fatalf("one card call posted %d times: %s", n, out)
	}
}

func TestMCPWaitOnOneRoomKeepsOthersUnread(t *testing.T) {
	_, c := startTest(t)
	m := &mcpServer{c: c}
	if _, err := m.call(t.Context(), "join", json.RawMessage(`{"name":"a2"}`)); err != nil {
		t.Fatal(err)
	}
	for _, room := range []string{"s", "r"} {
		if _, err := c.Write("", room, "msg", fold.MsgBody{Text: "for a2 in " + room, To: []string{"a2"}}); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := m.call(t.Context(), "wait", json.RawMessage(`{"room":"r","timeout_seconds":1}`)); err != nil || !strings.Contains(got, "for a2 in r") {
		t.Fatalf("wait r: %q %v", got, err)
	}
	if got, err := m.call(t.Context(), "wait", json.RawMessage(`{"timeout_seconds":1}`)); err != nil || !strings.Contains(got, "for a2 in s") {
		t.Fatalf("wait after it skipped room s: %q %v", got, err)
	}
}

func TestMCPOneSessionManyAgents(t *testing.T) {
	_, c := startTest(t)
	m := &mcpServer{c: c}
	call := func(tool, args string) (string, error) { return m.call(t.Context(), tool, json.RawMessage(args)) }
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
	if _, err := c.Write("", "t-1", "msg", fold.MsgBody{Text: "status?"}); err != nil {
		t.Fatal(err)
	}
	if got, err := call("wait", `{"as":"orchestrator","timeout_seconds":1}`); err != nil || !strings.Contains(got, "status?") {
		t.Fatalf("orchestrator wait: %q %v", got, err)
	}
}

// A send to an agent whose session is gone read as delivered, and its writer waited for an answer nobody would give.
func TestMCPSendSaysWhoIsNotListening(t *testing.T) {
	d, c := startTest(t)
	m := &mcpServer{c: c}
	call := func(tool, args string) string {
		got, err := m.call(t.Context(), tool, json.RawMessage(args))
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	call("join", `{"name":"boss"}`)
	call("join", `{"name":"eva"}`)
	const deaf = "(not listening now: eva: they get it once their session listens again)"
	for _, args := range []string{`{"room":"r","text":"@eva look","as":"boss"}`, `{"room":"r","text":"@eva and @alice, look","as":"boss"}`} { // the human reads the page
		if got := call("send", args); !strings.HasSuffix(got, "\n"+deaf) {
			t.Errorf("sent to a name nobody listens for: %q", got)
		}
	}
	if got := call("ask", `{"room":"r","text":"@eva well?","as":"boss"}`); !strings.Contains(got, deaf) {
		t.Errorf("asked: %q", got)
	}
	_, sub := d.Store.Subscribe(store.Filter{For: "eva"}, 0)
	defer d.Store.Unsubscribe(sub)
	if got := call("send", `{"room":"r","text":"@eva again","as":"boss"}`); strings.Contains(got, "not listening") {
		t.Errorf("sent to one who listens: %q", got)
	}
}

// A room opened by its title has an id for a name: the list says the title, and says so when it holds no room.
func TestMCPRoomsTellTitles(t *testing.T) {
	_, c := startTest(t)
	m := &mcpServer{c: c}
	c.Write("", "a1b2c3d4e5f6", "card", fold.CardBody{Fields: map[string]string{"topic": "Release notes"}})
	if got, _ := m.call(t.Context(), "rooms", nil); !strings.HasPrefix(got, "a1b2c3d4e5f6 — Release notes: 1 entries") {
		t.Fatalf("rooms: %q", got)
	}
	c.Write("", "a1b2c3d4e5f6", "archive", fold.MuteBody{On: true})
	if got, _ := m.call(t.Context(), "rooms", nil); !strings.Contains(got, "all are put away") {
		t.Fatalf("rooms, none in use: %q", got)
	}
}

func TestMCPTaskRemindsOpenQuestion(t *testing.T) {
	_, c := startTest(t)
	m := &mcpServer{c: c}
	call := func(tool, args string) (string, error) { return m.call(t.Context(), tool, json.RawMessage(args)) }
	call("join", `{"name":"builder","rooms":["builds"]}`)
	call("ask", `{"room":"builds","text":"rebuild?","to":["alice"],"options":["yes","no"]}`)
	got, err := call("task", `{"room":"builds","state":"working","text":"rebuild main4"}`)
	if err != nil || !strings.Contains(got, "still open") {
		t.Fatalf("task: %q %v", got, err)
	}
}

func TestMCPRestartKnowsJoinedAgents(t *testing.T) {
	_, c := startTest(t)
	call := func(m *mcpServer, tool, args string) (string, error) {
		return m.call(t.Context(), tool, json.RawMessage(args))
	}
	old := &mcpServer{c: c}
	call(old, "join", `{"name":"sub-a","rooms":["t-2"]}`)
	call(old, "join", `{"name":"sub-b"}`)
	c.Write("", "t-2", "msg", fold.MsgBody{Text: "while you were away", To: []string{"sub-a"}})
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

func TestMCPSendTakesPicturesByPath(t *testing.T) {
	_, c := startTest(t)
	m := &mcpServer{c: c}
	m.call(t.Context(), "join", json.RawMessage(`{"name":"shooter"}`))
	shot := filepath.Join(t.TempDir(), "shot.png")
	os.WriteFile(shot, []byte("png"), 0o600)
	args, _ := json.Marshal(map[string]string{"room": "r", "text": "look ![x](" + shot + ") ![y](/no/such.png)"})
	if _, err := m.call(t.Context(), "send", args); err != nil {
		t.Fatal(err)
	}
	var st store.RoomState
	c.Get("/api/room?name=r", &st)
	var b fold.MsgBody
	json.Unmarshal(st.Entries[len(st.Entries)-1].Body, &b)
	if len(b.Files) != 1 || strings.Contains(b.Text, shot) || !strings.Contains(b.Text, "](/no/such.png)") {
		t.Fatalf("stored %+v", b)
	}
	if _, err := m.call(t.Context(), "send", json.RawMessage(`{"room":"r","text":"log","files":["no-such.log"]}`)); err == nil || !strings.Contains(err.Error(), "pass an absolute path") {
		t.Fatalf("a relative path: %v", err)
	}
}

// The MCP handshake and the tools as agents see them, whole.
func TestMCPGolden(t *testing.T) {
	var out bytes.Buffer
	m := &mcpServer{out: &out}
	m.handle([]byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25"}}`))
	m.handle([]byte(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`))
	v, _ := json.Marshal(platform.Version())
	golden.Check(t, "mcp.txt", strings.Replace(out.String(), `"version":`+string(v), `"version":"VERSION"`, 1))
}

// An argument a tool does not take was dropped in silence, and the call did something else: a lease of the room's name
// in place of the stand's, a new task in place of the state of the old one.
func TestMCPRefusesAnArgumentItDoesNotTake(t *testing.T) {
	d, c := startTest(t)
	m := &mcpServer{c: c}
	m.call(t.Context(), "join", json.RawMessage(`{"name":"a1"}`))
	if _, err := m.call(t.Context(), "lease", json.RawMessage(`{"room":"r","stand":"main4","as":"a1"}`)); err == nil || !strings.Contains(err.Error(), `takes no "stand"`) || !strings.Contains(err.Error(), "res, room, ttl_minutes") {
		t.Fatalf("lease: %v", err)
	}
	if rs := d.Store.Rooms(); len(rs) != 0 {
		t.Fatalf("it wrote all the same: %+v", rs)
	}
	if _, err := m.call(t.Context(), "rooms", json.RawMessage(`{"as":"a1"}`)); err != nil {
		t.Fatalf("as, which goes with every call: %v", err)
	}
}

// A wait its human interrupted takes nothing with it: it went on to its end, and what came meanwhile went into a reply
// no one read.
func TestMCPCancelledWaitLosesNoEvent(t *testing.T) {
	d, c := startTest(t)
	var out bytes.Buffer
	m := &mcpServer{c: c, out: &out}
	m.handle([]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"join","arguments":{"name":"a1"}}}`))
	out.Reset()
	done := make(chan struct{})
	go func() {
		m.handle([]byte(`{"jsonrpc":"2.0","id":"w-2","method":"tools/call","params":{"name":"wait","arguments":{"timeout_seconds":20}}}`))
		close(done)
	}()
	storetest.Eventually(t, "the wait", func() bool { return len(d.Store.Listeners()) > 0 })
	m.handle([]byte(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"w-2","reason":"interrupted"}}`))
	c.Write("", "r", "msg", fold.MsgBody{Text: "deploy now", To: []string{"a1"}})
	<-done
	if out.Len() > 0 {
		t.Errorf("a cancelled call answered: %s", out.String())
	}
	m.handle([]byte(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"wait","arguments":{"timeout_seconds":1}}}`))
	if !strings.Contains(out.String(), "deploy now") {
		t.Fatalf("the next wait: %s", out.String())
	}
}

// Given up as its answer was on the way, a wait was read by no one: the next one hands its events over, once. Its
// notices too, which are no entries: the daemon had given them out.
func TestMCPAWaitGivenUpAsItWasAnsweredLosesNoEvent(t *testing.T) {
	_, c := startTest(t)
	var out bytes.Buffer
	m := &mcpServer{c: c, out: &out}
	n := 0
	ask := func(tool, args string) string {
		n++
		out.Reset()
		m.handle(fmt.Appendf(nil, `{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, n, tool, args))
		return out.String()
	}
	giveUp := func() {
		m.handle(fmt.Appendf(nil, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":%d}}`, n))
	}
	ask("join", `{"name":"a1"}`)
	ask("join", `{"name":"b1"}`)
	ask("lease", `{"room":"r","as":"b1"}`)
	ask("lease", `{"room":"r","as":"a1"}`) // busy: a1 is in line
	c.Write("", "r", "msg", fold.MsgBody{Text: "deploy now", To: []string{"a1"}})
	ask("release", `{"room":"r","as":"b1"}`)
	for _, where := range []string{``, `"room":"r",`, ``} { // over all rooms, on one, and given up twice in a row
		if got := ask("wait", `{`+where+`"as":"a1","timeout_seconds":1}`); !strings.Contains(got, "deploy now") || !strings.Contains(got, "your turn") {
			t.Fatalf("the wait to be given up: %s", got)
		}
		giveUp()
	}
	if got := ask("wait", `{"as":"a1","timeout_seconds":1}`); strings.Count(got, "deploy now") != 1 || strings.Count(got, "your turn") != 1 {
		t.Fatalf("the next wait: %s", got)
	}
	if got := ask("wait", `{"as":"a1","timeout_seconds":1}`); !strings.Contains(got, "nothing new") {
		t.Fatalf("and the one after: %s", got)
	}
	// Given up before it had begun: a call and its cancel came in one breath.
	c.Write("", "r", "msg", fold.MsgBody{Text: "stop", To: []string{"a1"}})
	n++
	run := m.begin(fmt.Appendf(nil, `{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"wait","arguments":{"as":"a1"}}}`, n))
	giveUp()
	out.Reset()
	if run(); out.Len() > 0 {
		t.Errorf("a call given up before it began answered: %s", out.String())
	}
	if got := ask("wait", `{"as":"a1","timeout_seconds":1}`); !strings.Contains(got, "stop") {
		t.Fatalf("after it: %s", got)
	}
}

// A subagent that left out its name, or misspelled it, is told to pass it: sent to join, it is refused and told to
// carry on without Crew.
func TestMCPTellsASubagentToNameItself(t *testing.T) {
	_, c := startTest(t)
	m := &mcpServer{c: c}
	for args, want := range map[string]string{
		`{"room":"r","text":"hi"}`:              "pass as with your Crew name",
		`{"room":"r","text":"hi","as":"ghost"}`: "the name your orchestrator gave you",
	} {
		if _, err := m.call(t.Context(), "send", json.RawMessage(args)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", args, err)
		}
	}
}

// A tool that asks an orchestrator with agents which name calls has a field for it: remove had none, and its call by
// the schema was refused.
func TestMCPEveryToolThatNeedsAsHasIt(t *testing.T) {
	_, c := startTest(t)
	m := &mcpServer{c: c}
	for _, n := range []string{"orchestrator", "a1"} {
		if _, err := m.call(t.Context(), "join", json.RawMessage(`{"name":"`+n+`"}`)); err != nil {
			t.Fatal(err)
		}
	}
	for _, x := range tools {
		if x.Name == "leave" { // it takes both names away
			continue
		}
		_, err := m.call(t.Context(), x.Name, json.RawMessage(`{}`))
		schema, _ := json.Marshal(x.InputSchema)
		if err != nil && strings.Contains(err.Error(), "pass as") && !strings.Contains(string(schema), `"as":`) {
			t.Errorf("%s: %v, and its schema has no as", x.Name, err)
		}
	}
}

// A name the session left is no longer one of its own: the call that names nobody goes to the one that stayed, and
// with none left there is nothing to leave.
func TestMCPLeave(t *testing.T) {
	d, c := startTest(t)
	m := &mcpServer{c: c}
	for _, n := range []string{"eva", "kay"} {
		if _, err := m.call(t.Context(), "join", json.RawMessage(`{"name":"`+n+`"}`)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.call(t.Context(), "leave", json.RawMessage(`{"names":["eva"]}`)); err != nil || !d.Store.Left("eva") || d.Store.Left("kay") {
		t.Fatalf("leave as eva: %v, eva left %v, kay left %v", err, d.Store.Left("eva"), d.Store.Left("kay"))
	}
	if out, err := m.call(t.Context(), "send", json.RawMessage(`{"room":"r","text":"mine"}`)); err != nil {
		t.Fatalf("the one name that stayed: %q %v", out, err)
	}
	if _, err := m.call(t.Context(), "leave", json.RawMessage(`{}`)); err != nil || !d.Store.Left("kay") {
		t.Fatalf("leave: %v, kay left %v", err, d.Store.Left("kay"))
	}
	if out, err := m.call(t.Context(), "leave", json.RawMessage(`{}`)); err == nil {
		t.Fatalf("left as nobody: %q", out)
	}
}

// The session is one for the orchestrator and the agents it started, so who may remove an agent the name alone tells:
// an agent that passes its own removes no one.
func TestMCPRemoveIsTheOrchestrators(t *testing.T) {
	d, c := startTest(t)
	m := &mcpServer{c: c}
	for _, n := range []string{"eva", "kay"} {
		if _, err := m.call(t.Context(), "join", json.RawMessage(`{"name":"`+n+`"}`)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.call(t.Context(), "remove", json.RawMessage(`{"names":["eva"],"as":"kay"}`)); err == nil || d.Store.Left("eva") {
		t.Fatalf("an agent removed another: %v", err)
	}
}

// The daemon tells the orchestrator's session from any other by the process a join names: the server names its
// session's, or a join through it would be the human's own, which no rule refuses.
func TestMCPJoinNamesItsSession(t *testing.T) {
	_, c := startTest(t)
	if err := c.Post("/api/join", map[string]any{"name": "orchestrator", "session": os.Getpid()}, nil); err != nil { // another session orchestrates now
		t.Fatal(err)
	}
	m := &mcpServer{c: c}
	if _, err := m.call(t.Context(), "join", json.RawMessage(`{"name":"kay","rooms":["r"]}`)); err == nil || !strings.Contains(err.Error(), "only as orchestrator") {
		t.Fatalf("a session that orchestrates nothing joined an agent's name: %v", err)
	}
}

// Refused halfway, remove tells whom it removed already: the orchestrator took it for none.
func TestMCPRemoveHalfway(t *testing.T) {
	d, c := startTest(t)
	c.Post("/api/join", map[string]any{"name": "eva"}, nil)
	m := &mcpServer{c: c}
	if _, err := m.call(t.Context(), "remove", json.RawMessage(`{"names":["eva","nobody"],"as":"orchestrator"}`)); err == nil || !strings.Contains(err.Error(), "removed before it: eva") {
		t.Fatalf("remove: %v", err)
	}
	if !d.Store.Left("eva") {
		t.Fatal("eva stayed")
	}
	// A crew mcp that starts anew takes up the names of this device by itself; a removed one waits for its join.
	m = &mcpServer{c: c}
	if _, err := m.call(t.Context(), "send", json.RawMessage(`{"room":"r","text":"still here","as":"eva"}`)); err == nil || !d.Store.Left("eva") {
		t.Fatalf("a word of a removed agent's brought it back into Crew: %v", err)
	}
}

// A wait of a name that no longer listens here says so, as its watch does: «nothing new» was the answer for good to an
// agent removed, and one that had left went on getting its events.
func TestMCPWaitOfANameThatIsNoLongerHere(t *testing.T) {
	d, c := startTest(t)
	m := &mcpServer{c: c}
	wait := func(want string) {
		t.Helper()
		got, err := m.call(t.Context(), "wait", json.RawMessage(`{"as":"eva","timeout_seconds":1}`))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want %q: %q, %v", want, got, err)
		}
	}
	join := func() {
		t.Helper()
		if _, err := m.call(t.Context(), "join", json.RawMessage(`{"name":"eva"}`)); err != nil {
			t.Fatal(err)
		}
		if got, err := m.call(t.Context(), "wait", json.RawMessage(`{"as":"eva","timeout_seconds":1}`)); err != nil || got != "nothing new" {
			t.Fatalf("joined: %q, %v", got, err)
		}
	}
	join()
	for path, body := range map[string]any{"/api/unlisten": map[string][]string{"names": {"eva"}}, "/api/drop": map[string]string{"name": "eva"}} {
		if err := c.Post(path, body, nil); err != nil {
			t.Fatal(err)
		}
		wait("eva left Crew on this device: join again")
		join()
	}
	_, sb := d.Store.Subscribe(store.Filter{For: "eva", Session: os.Getppid() + 1}, d.Store.Pos())
	wait("taken by another session")
	d.Store.Unsubscribe(sb)
}

// An agent that hears by wait listens between two of them as well: at every step of its work the page said the
// orchestrator was gone, whoever wrote to it was told it did not listen, and a second session joined under its name.
func TestMCPListensBetweenWaits(t *testing.T) {
	d, c := startTest(t)
	m := &mcpServer{c: c}
	other := func() error {
		return c.Post("/api/join", map[string]any{"name": "orchestrator", "session": os.Getppid() + 1}, nil)
	}
	c.Write("orchestrator", "r", "msg", fold.MsgBody{Text: "at work"})
	told := func(deaf bool) {
		t.Helper()
		v, err := c.Write("", "r", "msg", fold.MsgBody{Text: "deploy", To: []string{"orchestrator"}})
		if err != nil || slices.Contains(v.Deaf, "orchestrator") != deaf || slices.Contains(d.Store.Listeners(), "orchestrator") == deaf {
			t.Errorf("deaf %v, listeners %v, want deaf: %v (%v)", v.Deaf, d.Store.Listeners(), deaf, err)
		}
	}
	told(true) // it has not listened yet
	if got, err := m.call(t.Context(), "wait", json.RawMessage(`{"as":"orchestrator","timeout_seconds":1}`)); err != nil || !strings.Contains(got, "deploy") {
		t.Fatalf("its wait: %q, %v", got, err)
	}
	told(false)
	if err := other(); err == nil || !strings.Contains(err.Error(), "taken by another session") {
		t.Errorf("another session took its name between two waits: %v", err)
	}
	if d.Store.HeldElsewhere("orchestrator", os.Getppid()+1) {
		t.Error("a watch started next, whose shell tells another process for its session, is refused")
	}
	if _, err := m.call(t.Context(), "leave", json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	told(true)
	if err := other(); err != nil {
		t.Errorf("it left, and its name is still held: %v", err)
	}
}

// A room called by its title heard nothing: the wait went by it for a name, and «nothing new» was all it said.
func TestMCPWaitOnARoomByItsTitle(t *testing.T) {
	_, c := startTest(t)
	m := &mcpServer{c: c}
	m.call(t.Context(), "join", json.RawMessage(`{"name":"a1"}`))
	c.Write("", "r-1", "card", fold.CardBody{Fields: map[string]string{"topic": "Release notes"}})
	c.Write("", "r-1", "msg", fold.MsgBody{Text: "look", To: []string{"a1"}})
	if got, err := m.call(t.Context(), "wait", json.RawMessage(`{"room":"Release notes","timeout_seconds":1}`)); err != nil || !strings.Contains(got, "look") {
		t.Fatalf("by its title: %q %v", got, err)
	}
	for _, args := range []string{`{"room":"r-1","timeout_seconds":1}`, `{"timeout_seconds":1}`} {
		if got, err := m.call(t.Context(), "wait", json.RawMessage(args)); err != nil || got != "nothing new" {
			t.Fatalf("read already, yet %s: %q %v", args, got, err)
		}
	}
}

// An agent whose harness keeps the schemas out of its prompt guesses: card with fields for set was taken for a look at
// the card, and what it waits for was never written there; "to": "rasa" was refused with the words of Go's decoder.
func TestMCPArgumentsAsAgentsGuessThem(t *testing.T) {
	d, c := startTest(t)
	m := &mcpServer{c: c}
	m.call(t.Context(), "join", json.RawMessage(`{"name":"a1"}`))
	m.call(t.Context(), "join", json.RawMessage(`{"name":"a2"}`))
	for _, x := range []struct{ tool, args, want string }{
		{"send", `{"room":"r","text":"hi","to":"a2","as":"a1"}`, "a1 → a2: hi"},
		{"send", `{"room":"r","text":"both","to":"a2, alice","as":"a1"}`, "→ a2, alice: both"},
		{"send", `{"room":"r","text":"both","to":"[\"a2\",\"alice\"]","as":"a1"}`, "→ a2, alice: both"},
		{"card", `{"room":"r","fields":"{\"wait\": \"alice: push it\"}","as":"a1"}`, "alice: push it"},
		{"card", `{"room":"r","fields":{"note":"n1"},"as":"a1"}`, "n1"},
		{"ask", `{"room":"r","question":"push?","options":"yes, all of it","to":"alice","as":"a1"}`, "push? [yes, all of it]"},
		{"ask", `{"room":"r","question":"push?","text":"pull?","to":"alice","as":"a1"}`, `ask takes no "question"`},
		{"ask", `{"room":"r","question":"merge?","as":"a1"}`, "a1 → alice: merge?"},
		{"lease", `{"room":"r","resource":"main4","ttl_minutes":"5","as":"a1"}`, "took main4"},
		{"release", `{"room":"r","resource":"main4","as":"a1"}`, "released main4"},
		{"task", `{"room":"r","status":"working","text":"build","as":"a1"}`, "working"},
		{"read", `{"room":"r","n":"lots","as":"a1"}`, `n is number, not "lots"`},
		{"read", `{"room":"r","since":"14:28","as":"a1"}`, `read takes no "since"`},
		{"send", `{"room":"r","text":"hi","to":null,"thread":null,"as":"a1"}`, "a1: hi"},
		{"send", `{"text":"hi","as":"a1"}`, "room is missing"},
		{"read", `{"room":"r","thread":"-","as":"a1"}`, "# r"},
	} {
		got, err := m.call(t.Context(), x.tool, json.RawMessage(x.args))
		if err != nil {
			got = err.Error()
		}
		if !strings.Contains(got, x.want) {
			t.Errorf("%s %s: %q, want %q in it", x.tool, x.args, got, x.want)
		}
	}
	if w := d.Store.Card("r", "wait"); w != "alice: push it" {
		t.Errorf("the card's wait: %q", w)
	}
}

// A write tells its writer what is news to it, not its own words again: send gave back the whole message, 799
// characters a call on a week of real sessions.
func TestMCPWriteTellsWhereNotWhat(t *testing.T) {
	d, c := startTest(t)
	m := &mcpServer{c: c}
	m.call(t.Context(), "join", json.RawMessage(`{"name":"a1"}`))
	call := func(tool, args string) string {
		t.Helper()
		got, err := m.call(t.Context(), tool, json.RawMessage(args))
		if err != nil {
			t.Fatalf("%s %s: %v", tool, args, err)
		}
		return got
	}
	call("send", `{"room":"r","text":"opens the room","as":"a1"}`)
	if got := call("send", `{"room":"r","text":"short one","to":["alice"],"as":"a1"}`); !strings.Contains(got, "a1 → alice: short one #") {
		t.Errorf("a short message is told whole: %q", got)
	}
	long := "Первая строка итога, по которой его узнают. " + strings.Repeat("Подробности, которые автор только что написал сам. ", 40)
	args, _ := json.Marshal(map[string]any{"room": "r", "text": long + "\nхвост", "to": []string{"alice"}, "as": "a1"})
	got := call("send", string(args))
	st, _ := d.Store.RoomState("r", 1)
	id := journal.Short(st.Entries[len(st.Entries)-1].ID)
	if !strings.Contains(got, "a1 → alice: Первая строка итога") || !strings.HasSuffix(got, "… #"+id) || strings.Contains(got, "хвост") || len([]rune(got)) > 140 {
		t.Errorf("a long message: %d characters told back, %q", len([]rune(got)), got)
	}
	var b fold.MsgBody
	if json.Unmarshal(st.Entries[len(st.Entries)-1].Body, &b); !strings.HasSuffix(b.Text, "хвост") {
		t.Errorf("the room got it cut: %q", b.Text)
	}
	args, _ = json.Marshal(map[string]any{"room": "r", "text": long, "thread": id, "as": "a1"})
	if got := call("send", string(args)); !strings.Contains(got, "… (thread #"+id+") #") {
		t.Errorf("where it landed is told: %q", got)
	}
	args, _ = json.Marshal(map[string]any{"room": "r", "text": long, "to": []string{"alice"}, "options": []string{"yes", "no"}, "as": "a1"})
	if got := call("ask", string(args)); !strings.Contains(got, "… [yes / no] #") || len([]rune(got)) > 150 {
		t.Errorf("a long question: %q", got)
	}
}

// Setting a card's field tells that field: the whole card came back with every set, 543 characters a call on a week
// of real sessions, for a card its writer has just read.
func TestMCPCardSetTellsWhatWasSet(t *testing.T) {
	_, c := startTest(t)
	m := &mcpServer{c: c}
	m.call(t.Context(), "join", json.RawMessage(`{"name":"a1"}`))
	m.call(t.Context(), "card", json.RawMessage(`{"room":"r","set":{"branch":"feature/x","stand":"main4"},"as":"orchestrator"}`))
	if got, err := m.call(t.Context(), "card", json.RawMessage(`{"room":"r","set":{"wait":"alice: push it"},"as":"a1"}`)); err != nil || !strings.Contains(got, "card by a1: wait=alice: push it") || strings.Contains(got, "branch") {
		t.Errorf("one field set tells that field: %q, %v", got, err)
	}
	if got, err := m.call(t.Context(), "card", json.RawMessage(`{"room":"r"}`)); err != nil || !strings.Contains(got, "branch=feature/x\n") || !strings.Contains(got, "wait=alice: push it\n") {
		t.Errorf("the card without set is whole: %q, %v", got, err)
	}
}

// An answer that names its question's room is the one a short id found in two rooms asks for: the tool refused the
// room as an argument it does not take, though the call below it has always passed it on.
func TestMCPAnswerNamesItsRoom(t *testing.T) {
	_, c := startTest(t)
	m := &mcpServer{c: c}
	call := func(tool, args string) (string, error) { return m.call(t.Context(), tool, json.RawMessage(args)) }
	call("join", `{"name":"a1"}`)
	call("join", `{"name":"a2"}`)
	v, err := c.Write("a1", "r", "ask", fold.AskBody{Text: "push?", To: []string{"a2"}})
	if err != nil {
		t.Fatal(err)
	}
	args, _ := json.Marshal(map[string]string{"room": "r", "id": v.ID[:8], "answer": "yes", "as": "a2"}) // as agents write it: 5 of 25 answers in a month
	if got, err := m.call(t.Context(), "answer", args); err != nil || !strings.Contains(got, "yes") {
		t.Fatalf("answer with its room: %q %v", got, err)
	}
	if _, err := call("answer", `{"room":"q","ask":"`+v.ID[:8]+`","text":"again","as":"a2"}`); err == nil || !strings.Contains(err.Error(), "no question") {
		t.Fatalf("the room it names is where the question is looked for: %v", err)
	}
}

// Rooms given as one string are told apart by commas alone: a room has no space in its name, so a title of two words
// is refused as a list of it is, where the words of it were made two rooms.
func TestMCPJoinMakesNoRoomOfEachWord(t *testing.T) {
	d, c := startTest(t)
	m := &mcpServer{c: c}
	if _, err := m.call(t.Context(), "join", json.RawMessage(`{"name":"orchestrator","rooms":"Release notes"}`)); err == nil || !strings.Contains(err.Error(), `no room "Release notes", by its name or title`) {
		t.Errorf("a title for a room's name: %v", err)
	}
	if rs := d.Store.Rooms(); len(rs) != 0 {
		t.Errorf("rooms made of its words: %+v", rs)
	}
	if _, err := m.call(t.Context(), "join", json.RawMessage(`{"name":"orchestrator","rooms":"r1, r2"}`)); err != nil || len(d.Store.Rooms()) != 2 {
		t.Errorf("two rooms in one string: %v, %+v", err, d.Store.Rooms())
	}
}
