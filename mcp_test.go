package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/store"
)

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
	other := os.Getppid() + 1 // the other session
	if err := c.post("/api/join", map[string]any{"name": "tess", "session": other}, nil); err != nil {
		t.Fatal(err)
	}
	go c.watch(t.Context(), store.Filter{For: "tess", Session: other}, d.store.Pos(), func(store.View) {})
	for i := 0; !d.store.HeldElsewhere("tess", os.Getppid()); i++ {
		if i > 100 {
			t.Fatal("the watch never listened")
		}
		time.Sleep(10 * time.Millisecond)
	}
	m := &mcpServer{c: c}
	if _, err := m.call("send", json.RawMessage(`{"room":"r","as":"tess","text":"hi"}`)); err == nil || !strings.Contains(err.Error(), "another session") {
		t.Fatalf("wrote as a name another session holds: %v", err)
	}
}

// A wait over all rooms does not hand over again what a wait on one room did:
// the agent would act on the same request twice.
func TestMCPWaitHandsAnEntryOnce(t *testing.T) {
	_, c := startTest(t)
	m := &mcpServer{c: c}
	if _, err := m.call("join", json.RawMessage(`{"name":"a2"}`)); err != nil {
		t.Fatal(err)
	}
	c.write("", "r", "msg", fold.MsgBody{Text: "deploy main4 now", To: []string{"a2"}})
	if got, _ := m.call("wait", json.RawMessage(`{"room":"r","timeout_seconds":1}`)); !strings.Contains(got, "deploy main4 now") {
		t.Fatalf("the room's wait: %q", got)
	}
	c.write("", "q", "msg", fold.MsgBody{Text: "and this", To: []string{"a2"}})
	if got, _ := m.call("wait", json.RawMessage(`{"timeout_seconds":1}`)); strings.Contains(got, "deploy main4 now") || !strings.Contains(got, "and this") {
		t.Fatalf("the wait over all rooms: %q", got)
	}
	if got, _ := m.call("wait", json.RawMessage(`{"timeout_seconds":1}`)); got != "nothing new" {
		t.Fatalf("then: %q", got)
	}
}

// A daemon gone for a restart is waited out, as the CLI waits it out: every
// tool call failed until something else brought the daemon back.
func TestMCPWaitsOutADaemonRestart(t *testing.T) {
	d, c := startTest(t)
	dir := d.dir
	t.Setenv("CREW_HOME", dir)
	os.WriteFile(filepath.Join(dir, "managed"), []byte("test"), 0o600) // its service manager brings it back, as below
	d.close()
	back := make(chan *daemon, 1)
	go func() {
		time.Sleep(300 * time.Millisecond)
		d2, err := startDaemon(dir)
		if err != nil {
			t.Error(err)
		}
		back <- d2
	}()
	var out bytes.Buffer
	m := &mcpServer{c: c, out: &out}
	m.handle([]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"rooms","arguments":{}}}`))
	if d2 := <-back; d2 != nil {
		d2.close()
	}
	if strings.Contains(out.String(), `"isError":true`) {
		t.Fatalf("a call across the restart: %s", out.String())
	}
}

// Numbers are JSON numbers, as the tools' schema says: 10.0 is ten.
func TestMCPNumbersAreNumbers(t *testing.T) {
	_, c := startTest(t)
	c.write("", "r", "msg", fold.MsgBody{Text: "hi"})
	m := &mcpServer{c: c}
	if _, err := m.call("read", json.RawMessage(`{"room":"r","limit":10.0}`)); err != nil {
		t.Fatalf("read with limit 10.0: %v", err)
	}
	m.call("join", json.RawMessage(`{"name":"a1"}`))
	if _, err := m.call("wait", json.RawMessage(`{"timeout_seconds":1.0}`)); err != nil {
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
	old := managedWait
	managedWait = 3 * time.Second
	defer func() { managedWait = old }()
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
	c := &client{dir: dir, hc: &http.Client{Transport: &http.Transport{DisableKeepAlives: true, // each request dials: the stop shows
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", sock)
		},
	}}}
	out := &bytes.Buffer{}
	m := &mcpServer{c: c, out: out}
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
