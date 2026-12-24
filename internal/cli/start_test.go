package cli

// The daemon's start from a command: what a person new to Crew, or one whose
// daemon just went down, meets.

import (
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/rasa04/crew/internal/client"
	"github.com/rasa04/crew/internal/loop"
	"github.com/rasa04/crew/internal/platform"
	"github.com/rasa04/crew/internal/store"
)

// home: a data directory of its own that no daemon serves yet, stopped after.
func home(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "vs") // short: a unix socket's path is capped
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stdout(t, func() error { return stopCmd(dir) }); os.RemoveAll(dir) })
	t.Setenv("CREW_HOME", dir)
	t.Setenv("CREW_OWNER", "alice")
	t.Setenv("CREW_UI_ADDR", "127.0.0.1:0")
	t.Setenv("CREW_SHARE_ADDR", "127.0.0.1:0")
	return dir
}

// A command right after crew stop: the daemon on its way out still holds the
// folder, so the one started in its place quits, and is started again.
func TestCommandWhileTheLastDaemonStillCloses(t *testing.T) {
	dir := home(t)
	held, err := platform.LockFile(filepath.Join(dir, "lock"))
	if err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(500*time.Millisecond, func() { held.Close() })
	if _, err := client.Dial(dir); err != nil {
		t.Fatal(err)
	}
}

// A daemon that cannot start says why at once, in the command's own error.
func TestCommandSaysWhyTheDaemonDidNotStart(t *testing.T) {
	dir := home(t)
	os.MkdirAll(filepath.Join(dir, "keys"), 0o700)
	os.WriteFile(filepath.Join(dir, "keys", "alice.json"), []byte("{"), 0o600)
	at := time.Now()
	expect(t, "restore it from a backup", "rooms")
	if d := time.Since(at); d > 10*time.Second {
		t.Fatalf("told after %v", d)
	}
	defer func(w time.Duration) { client.ManagedWait = w }(client.ManagedWait)
	client.ManagedWait = 100 * time.Millisecond
	os.WriteFile(filepath.Join(dir, "managed"), []byte("launchctl …"), 0o600) // so does the one a service manager runs
	expect(t, "restore it from a backup", "rooms")
	os.WriteFile(filepath.Join(dir, "crew.log"), []byte("crew: serving\npanic: assignment to entry in nil map\n\ngoroutine 1 [running]:\nmain.main()\n\tmain.go:16 +0x74\n"), 0o600)
	expect(t, "ends: panic: assignment to entry in nil map", "rooms") // not of a trace's last line
	long := filepath.Join(dir, strings.Repeat("x", 100))
	t.Setenv("CREW_HOME", long)
	expect(t, "set CREW_HOME to a shorter folder", "rooms")
}

// CREW_HOME given relative to where the command runs: the daemon runs
// elsewhere, and serves that folder all the same.
func TestRelativeHome(t *testing.T) {
	dir := home(t)
	t.Chdir(dir)
	t.Setenv("CREW_HOME", "data")
	t.Cleanup(func() { stdout(t, func() error { return stopCmd(filepath.Join(dir, "data")) }) })
	humanEnv(t)
	expect(t, "hi", "send", "r", "hi")
	if _, err := os.Stat(filepath.Join(dir, "data", "rooms")); err != nil {
		t.Fatal(err)
	}
}

// Listeners on a daemon that cannot start do not start one a second each, forever.
func TestListenersEaseOff(t *testing.T) {
	pause := time.Second
	for _, want := range []time.Duration{2, 4, 8, 16, 30, 30} {
		if pause = pauseAfter(pause, errors.New("daemon did not start")); pause != want*time.Second {
			t.Fatalf("the next pause is %s, want %ds", pause, want)
		}
	}
	if pause = pauseAfter(pause, io.ErrUnexpectedEOF); pause != time.Second {
		t.Fatalf("a restart is waited out by the second, not %s", pause)
	}
}

// crew stop with no daemon up starts none, whose loops would run.
func TestStopStartsNoDaemon(t *testing.T) {
	dir := home(t)
	expect(t, "no daemon runs", "stop")
	if _, err := os.Stat(filepath.Join(dir, "keys")); err == nil {
		t.Fatal("a daemon was started to be stopped")
	}
}

// crew stop, then the folder moved to put a copy in its place, as one pasted block: the daemon still wrote its last into
// the folder, and a session that listened started an empty Crew of a new key where the copy was to go.
func TestAStoppedFolderIsFreeToMove(t *testing.T) {
	dir := home(t)
	c, err := client.Dial(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Post("/api/join", map[string]string{"name": "eva"}, nil); err != nil {
		t.Fatal(err)
	}
	listens := make(chan struct{})
	go func() {
		client.Socket(dir).Watch(t.Context(), store.Filter{For: "eva"}, 0, func(store.View) {})
		close(listens)
	}()
	if err := c.Post("/api/loop", loop.Loop{Room: "r", Name: "beat", Every: time.Minute, Max: time.Hour, Timeout: time.Minute, Cmd: []string{"true"}}, nil); err != nil {
		t.Fatal(err)
	}
	for on := []string(nil); len(on) < 2; time.Sleep(10 * time.Millisecond) {
		var st struct{ Listening []string }
		if err := c.Get("/api/busy", &st); err != nil {
			t.Fatal(err)
		}
		on = st.Listening
	}
	if out, err := stdout(t, func() error { return stopCmd(dir) }); err != nil || !strings.Contains(out, "listens for eva and") {
		t.Errorf("crew stop said %q, %v", out, err)
	}
	l, err := platform.LockFile(filepath.Join(dir, "lock"))
	if err != nil {
		t.Fatalf("the daemon still holds the folder: %v", err)
	}
	l.Close()
	<-listens
	if err := os.Rename(dir, dir+".old"); err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir + ".old")
	if err := c.Get("/api/rooms", nil); err == nil || !strings.Contains(err.Error(), "is gone") {
		t.Errorf("a session that knew it: %v", err)
	}
	for _, report := range [][]string{{"busy", "eva", "--for", "10m"}, {"busy", "eva", "--off"}, {"heard", "eva"}, {"watch", "--for", "eva"}, {"send", "r", "hi", "--as", "eva"}} { // each a process of its own
		expect(t, "is gone", report...)
	}
	if _, err := os.Stat(dir); err == nil {
		t.Error("another folder was made in its place")
	}
}

// The page's port taken by another program: crew ui says so, and does not
// hand that program the token that signs in.
func TestUIWithItsPortTaken(t *testing.T) {
	home(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	t.Setenv("CREW_UI_ADDR", l.Addr().String())
	expect(t, "the page is off", "ui")
}

// On every interface Crew comes up beside a program that holds the port on localhost alone, and a browser at localhost
// reaches that one: crew ui opened it with the token that signs in.
func TestUIBesideAnotherProgramOnLocalhost(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("elsewhere the page is off then")
	}
	dir := home(t)
	opened := filepath.Join(dir, "opened")
	os.MkdirAll(filepath.Join(dir, "bin"), 0o700)
	os.WriteFile(filepath.Join(dir, "bin", "open"), []byte("#!/bin/sh\necho \"$1\" >"+opened+"\n"), 0o700)
	t.Setenv("PATH", filepath.Join(dir, "bin")+":"+os.Getenv("PATH"))
	for _, at := range []string{"127.0.0.1", "::1"} {
		other := httptest.NewUnstartedServer(http.NotFoundHandler())
		l, err := net.Listen("tcp", net.JoinHostPort(at, "0"))
		if err != nil {
			t.Fatal(err)
		}
		other.Listener.Close()
		other.Listener = l
		other.Start()
		_, port, _ := net.SplitHostPort(l.Addr().String())
		t.Setenv("CREW_UI_ADDR", ":"+port)
		expect(t, "another program answers at "+l.Addr().String(), "ui")
		if b, err := os.ReadFile(opened); err == nil {
			t.Fatalf("it got %s", b)
		}
		other.Close()
		expect(t, "", "ui")
		if _, err := os.Stat(opened); err != nil {
			t.Fatal("the page is not opened once that program is gone")
		}
		os.Remove(opened)
		run(t, "stop")
	}
}

// crew peer said «listening» of an address it only wished to: a word that is
// no address, a port another program holds, a tailnet not up.
func TestPeerSaysItDoesNotListen(t *testing.T) {
	home(t)
	humanEnv(t)
	expect(t, "an address is IP:port", "peer", "listen", "nonsense")
	expect(t, "an address is IP:port", "peer", "dial", "100.64.0.5", strings.Repeat("a", 64))
	expect(t, "a key is 64 hex characters", "peer", "allow", "not-a-key") // saved, it lets no one in, and the answer is "saved"
	expect(t, "a key is 64 hex characters", "peer", "dial", "100.64.0.5:7879", strings.Repeat("a", 63))
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	expect(t, "saved", "peer", "listen", taken.Addr().String())
	expect(t, "not listening on "+taken.Addr().String(), "peer")
	expect(t, "saved", "peer", "listen", "127.0.0.1:0")
	expect(t, "\nlistening on 127.0.0.1:0", "peer")
}
