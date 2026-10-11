package main

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

func startTest(t *testing.T) (*daemon, *client) {
	t.Helper()
	// Short path: unix socket paths are capped at 104 bytes on macOS.
	dir, err := os.MkdirTemp("", "vc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("VECHE_OWNER", "alice")
	t.Setenv("VECHE_UI_ADDR", "127.0.0.1:0")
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
	if _, err := startDaemon(d.store.dir); err == nil {
		t.Fatal("two daemons on one directory")
	}
}

func TestWaitDeliversOverSocket(t *testing.T) {
	_, c := startTest(t)
	var j struct{ Pos uint64 }
	if err := c.post("/api/join", map[string]string{"name": "bot"}, &j); err != nil {
		t.Fatal(err)
	}
	got := make(chan []View, 1)
	go func() {
		vs, err := c.wait(Filter{For: "bot"}, j.Pos, 5)
		if err != nil {
			t.Error(err)
		}
		got <- vs
	}()
	time.Sleep(100 * time.Millisecond)
	if _, err := c.write("", "r1", "msg", msgBody{Text: "build done", To: []string{"bot"}}); err != nil {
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

	if _, err := c.write("bot", "r1", "lease", leaseBody{Op: "take"}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.write("", "r1", "lease", leaseBody{Op: "take"}); err == nil || !strings.Contains(err.Error(), "leased by bot") {
		t.Fatalf("err = %v, want busy", err)
	}
}

func TestUIGuard(t *testing.T) {
	d, _ := startTest(t)
	token, _ := uiToken(d.store.dir)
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
	req, _ = http.NewRequest("POST", base+"/api/post", strings.NewReader(`{"room":"r1","kind":"msg","body":{"text":"x"}}`))
	req.AddCookie(&http.Cookie{Name: "veche", Value: token})
	req.Header.Set("Origin", "http://evil.example")
	if code := status(req); code != http.StatusForbidden {
		t.Fatalf("cross-origin post: %d", code)
	}
	req, _ = http.NewRequest("POST", base+"/api/join", strings.NewReader(`{"name":"x"}`))
	req.AddCookie(&http.Cookie{Name: "veche", Value: token})
	if code := status(req); code != http.StatusForbidden {
		t.Fatalf("join from browser: %d", code)
	}
}

func TestLeaseWaitTakesWhenFree(t *testing.T) {
	_, c := startTest(t)
	for _, n := range []string{"a1", "a2"} {
		if err := c.post("/api/join", map[string]string{"name": n}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.write("a1", "r", "lease", leaseBody{Res: "m4", Op: "take", TTL: 600}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- leaseWait(c, "a2", "r", leaseBody{Res: "m4", Op: "take", TTL: 600}) }()
	time.Sleep(200 * time.Millisecond)
	if _, err := c.write("a1", "r", "lease", leaseBody{Res: "m4", Op: "release"}); err != nil {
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
	var st RoomState
	if err := c.get("/api/room?name=r&limit=1", &st); err != nil || len(st.Leases) != 1 || st.Leases[0].Holder != "a2" {
		t.Fatalf("leases %v %+v", err, st.Leases)
	}
}

func TestMCPWaitOnOneRoomKeepsOthersUnread(t *testing.T) {
	_, c := startTest(t)
	m := &mcpServer{c: c}
	if _, err := m.call("join", json.RawMessage(`{"name":"a2"}`)); err != nil {
		t.Fatal(err)
	}
	for _, room := range []string{"s", "r"} {
		if _, err := c.write("", room, "msg", msgBody{Text: "for a2 in " + room, To: []string{"a2"}}); err != nil {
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
