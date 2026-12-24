package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rasa04/crew/internal/api"
	"github.com/rasa04/crew/internal/client"
	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/peer"
	"github.com/rasa04/crew/internal/platform"
	"github.com/rasa04/crew/internal/store"
	"github.com/rasa04/crew/internal/store/storetest"
)

// TestMain lets client.Dial start this binary as the daemon, as it starts crew, and a test start it as a watch.
// Times print in UTC: the golden files hold them.
func TestMain(m *testing.M) {
	time.Local = time.UTC
	cfg := filepath.Join(os.TempDir(), "crew-test-claude") // no Crew plugin of this machine's: one that brings the track the fixtures' cards walk
	os.Setenv("CLAUDE_CONFIG_DIR", cfg)
	if err := storetest.Install(cfg); err != nil {
		panic(err)
	}
	if len(os.Args) == 2 && os.Args[1] == "serve" || len(os.Args) > 1 && (os.Args[1] == "watch" || os.Args[1] == "on") {
		if err := Run(os.Args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, "crew:", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func startTest(t *testing.T) (*api.Daemon, *client.Client) {
	t.Helper()
	return startAs(t, "alice")
}

// startAs starts a daemon of its own person.
func startAs(t *testing.T, owner string) (*api.Daemon, *client.Client) {
	t.Helper()
	// Short path: unix socket paths are capped at 104 bytes on macOS.
	dir, err := os.MkdirTemp("", "vc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("CREW_OWNER", owner)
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
	return d, c
}

// The commands of the help text, from a human's terminal, against a daemon.
func TestRunCommands(t *testing.T) {
	_, c := startTest(t)
	t.Setenv("CREW_HOME", c.Dir)
	for _, k := range []string{"CLAUDECODE", "CREW_AGENT", "CREW_AS", "CREW_LOOP", "CREW_ROOM"} {
		t.Setenv(k, "")
	}
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "CODEX_") {
			t.Setenv(k, "")
			os.Unsetenv(k)
		}
	}
	t.Setenv("CODEX_HOME", t.TempDir()) // the human's own Codex setting: not an agent's shell
	out := func(args ...string) (string, error) {
		r, w, _ := os.Pipe()
		stdout := os.Stdout
		os.Stdout = w
		err := Run(args)
		os.Stdout = stdout
		w.Close()
		b, _ := io.ReadAll(r)
		return string(b), err
	}
	for _, c := range []struct {
		args []string
		want string // in the output, or in the error
	}{
		{[]string{"send", "r", "hi", "there"}, ": hi there"},
		{[]string{"task", "r", "working", "checklist", "run", "--progress", "3/12"}, ": working 3/12 — checklist run"},
		{[]string{"card", "r", "branch=X-1"}, "card by"},
		{[]string{"card", "r"}, "branch=X-1"},
		{[]string{"lease", "r", "stand", "--ttl", "5m", "--note", "deploy"}, "took stand"},
		{[]string{"leases"}, "r: stand held by "},
		{[]string{"release", "r", "stand"}, "released stand"},
		{[]string{"read", "r", "--n", "5"}, "# r"},
		{[]string{"rooms"}, "r "},
		{[]string{"mute", "r"}, "muted r"},
		{[]string{"loop", "r", "x", "--evry", "20s", "--", "echo", "hi"}, "crew loop takes no --evry"},
		{[]string{"lease", "r", "stand", "--for", "2h"}, "crew lease takes no --for"}, // another command's flag: the lease would be 30 min
		{[]string{"ask", "r", "ship?", "--to", "bob", "--file", "a.png"}, "crew ask takes no --file"},
		{[]string{"lease", "r", "stand", "--ttl", "1h", "--ttl", "2h"}, "--ttl given twice"},
		{[]string{"send", "r", "to two", "--to", "nobody", "--to", "alice"}, `unknown recipient "nobody"`}, // a list flag twice is one list
		{[]string{"task"}, "task needs 2 argument(s)"},
		{[]string{"nope"}, `unknown command "nope"`},
	} {
		got, err := out(c.args...)
		if err != nil {
			got += err.Error()
		}
		if !strings.Contains(got, c.want) {
			t.Errorf("crew %s: %q, want %q in it", strings.Join(c.args, " "), got, c.want)
		}
	}
}

// crew watch --as names whom it listens for, as --as does for every other
// command: ignored, the watch printed every event of every room.
func TestWatchAsIsWhomItListensFor(t *testing.T) {
	_, c := startTest(t)
	t.Setenv("CREW_HOME", c.Dir)
	for _, c := range []struct {
		args []string
		env  string
	}{{[]string{"watch", "--as", "nobody"}, ""}, {[]string{"watch"}, "nobody"}, {[]string{"watch", "--for", "nobody,"}, ""}} {
		t.Setenv("CREW_AS", c.env)
		done := make(chan error, 1)
		go func() { done <- Run(c.args) }()
		select {
		case err := <-done:
			if err == nil || !strings.Contains(err.Error(), "nobody") || strings.Contains(err.Error(), "nobody,") {
				t.Fatalf("%v CREW_AS=%s: %v", c.args, c.env, err)
			}
		case <-time.After(20 * time.Second):
			t.Fatalf("%v CREW_AS=%s listened to everything", c.args, c.env)
		}
	}
}

// A permission prompt's hook (crew asking) neither starts the daemon nor
// waits for a managed one to come back: the prompt would wait with it.
func TestAskingHookDoesNotWaitForTheDaemon(t *testing.T) {
	dir, _ := os.MkdirTemp("", "va")
	defer os.RemoveAll(dir)
	t.Setenv("CREW_HOME", dir)
	os.WriteFile(filepath.Join(dir, "managed"), []byte("test"), 0o600)
	in, _ := os.CreateTemp(dir, "in")
	in.WriteString(`{"transcript_path":"/x/s.jsonl","tool_name":"Bash","tool_input":{"command":"ls"}}`)
	in.Seek(0, 0)
	stdin := os.Stdin
	os.Stdin = in
	defer func() { os.Stdin = stdin }()
	t0 := time.Now()
	if err := Run([]string{"asking"}); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(t0); d > 5*time.Second { // it would wait client.ManagedWait, 20 s
		t.Fatalf("the hook waited %s for a daemon that is down", d)
	}
}

func TestSaidKeepsLines(t *testing.T) {
	if got := said([]string{"план ⏎ 1. ядро ⏎ 2. v3", "и⏎всё"}); got != "план\n1. ядро\n2. v3 и\nвсё" {
		t.Fatalf("%q", got)
	}
}

func TestLeaseWaitTakesWhenFree(t *testing.T) {
	_, c := startTest(t)
	for _, n := range []string{"a1", "a2"} {
		if err := c.Post("/api/join", map[string]string{"name": n}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.Write("a1", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take", TTL: 600}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- leaseWait(c, "a2", "r", fold.LeaseBody{Res: "m4", Op: "take", TTL: 600}) }()
	time.Sleep(200 * time.Millisecond)
	if _, err := c.Write("a1", "r", "lease", fold.LeaseBody{Res: "m4", Op: "release"}); err != nil {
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
	if err := c.Get("/api/room?name=r&limit=1", &st); err != nil || len(st.Leases) != 1 || st.Leases[0].Holder != "a2" {
		t.Fatalf("leases %v %+v", err, st.Leases)
	}
}

func TestLeaseWaitOutlivesARestart(t *testing.T) {
	d, c := startTest(t)
	os.WriteFile(filepath.Join(c.Dir, "managed"), []byte("test"), 0o600) // it waits for the daemon below, and starts none of its own before it
	for _, n := range []string{"a1", "a2"} {
		if err := c.Post("/api/join", map[string]string{"name": n}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.Write("a1", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take", TTL: 600}); err != nil {
		t.Fatal(err)
	}
	stderr := os.Stderr
	said, err := os.Create(filepath.Join(c.Dir, "said"))
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = said
	defer func() { os.Stderr = stderr }()
	done := make(chan error, 1)
	go func() { done <- leaseWait(c, "a2", "r", fold.LeaseBody{Res: "m4", Op: "take", TTL: 600}) }()
	time.Sleep(200 * time.Millisecond)
	d.Close()
	d2, err := api.Start(d.Dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d2.Close)
	time.Sleep(1500 * time.Millisecond) // it asks again, and is told the same
	if _, err := c.Write("a1", "r", "lease", fold.LeaseBody{Res: "m4", Op: "release"}); err != nil {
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
	if b, _ := os.ReadFile(said.Name()); strings.Count(string(b), "; waiting") != 1 {
		t.Errorf("who holds it, and until when, is said again at every try:\n%s", b)
	}
}

// What lease --wait is told while it waits, besides that its resource is free, it says: a notice is delivered once,
// and this listener took it from the name's others.
func TestLeaseWaitSaysWhatElseItIsTold(t *testing.T) {
	_, c := startTest(t)
	for _, n := range []string{"a1", "a2"} {
		if err := c.Post("/api/join", map[string]string{"name": n}, nil); err != nil {
			t.Fatal(err)
		}
	}
	for _, res := range []string{"m4", "stand"} {
		if _, err := c.Write("a1", "r", "lease", fold.LeaseBody{Res: res, Op: "take", TTL: 600}); err != nil {
			t.Fatal(err)
		}
	}
	c.Write("a2", "r", "lease", fold.LeaseBody{Res: "stand", Op: "take", TTL: 600}) // refused: in line for it
	said, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
	if err != nil {
		t.Fatal(err)
	}
	defer func(was *os.File) { os.Stderr = was }(os.Stderr)
	os.Stderr = said
	done := make(chan error, 1)
	go func() { done <- leaseWait(c, "a2", "r", fold.LeaseBody{Res: "m4", Op: "take", TTL: 600}) }()
	for _, res := range []string{"stand", "m4"} {
		time.Sleep(200 * time.Millisecond)
		if _, err := c.Write("a1", "r", "lease", fold.LeaseBody{Res: res, Op: "release"}); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("lease --wait did not take the freed lease")
	}
	if b, _ := os.ReadFile(said.Name()); !strings.Contains(string(b), "stand is free") {
		t.Errorf("told that stand is free while it waited for m4, it said: %q", b)
	}
}

// A command past its dial finds the daemon gone for a restart: it reached nothing, so it waits and asks again.
func TestAWriteWaitsOutARestart(t *testing.T) {
	d, c := startTest(t)
	os.WriteFile(filepath.Join(c.Dir, "managed"), []byte("test"), 0o600) // its service manager brings it back, as below
	d.Close()
	back := make(chan *api.Daemon, 1)
	go func() {
		time.Sleep(300 * time.Millisecond)
		d2, err := api.Start(c.Dir)
		if err != nil {
			t.Error(err)
		}
		back <- d2
	}()
	_, err := c.Write("", "r", "msg", fold.MsgBody{Text: "hi"})
	d2 := <-back
	if err != nil {
		t.Fatal(err)
	}
	defer d2.Close()
	if rs := d2.Store.Rooms(); len(rs) != 1 || rs[0].Entries != 1 {
		t.Fatalf("written %+v, want once", rs)
	}
}

// A write cut off in the middle is not repeated: it may be in the room, and the error says so.
func TestAWriteCutOffSaysItMayBeDone(t *testing.T) {
	dir, err := os.MkdirTemp("", "vc")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	ln, err := net.Listen("unix", filepath.Join(dir, "crew.sock"))
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			panic(http.ErrAbortHandler)
		}
	})}
	go srv.Serve(ln)
	defer srv.Close()
	c, err := client.Dial(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Write("", "r", "msg", fold.MsgBody{Text: "hi"}); err == nil || !strings.Contains(err.Error(), "may have been done") {
		t.Fatalf("a write cut off: %v", err)
	}
}

func TestAgentCannotEditPeers(t *testing.T) {
	_, c := startTest(t)
	t.Setenv("CREW_HOME", c.Dir)
	t.Setenv("CLAUDECODE", "1")
	for _, args := range [][]string{{"peer", "allow", strings.Repeat("a", 64)}, {"peer", "invite"}, {"peer", "join", "CREWDEV1.e30"}} {
		if err := Run(args); err == nil || !strings.Contains(err.Error(), "the human's decision") {
			t.Fatalf("an agent shell ran crew %s: %v", strings.Join(args, " "), err)
		}
	}
}

func TestPeerEditRestartsDaemon(t *testing.T) {
	d, c := startTest(t)
	t.Setenv("CREW_HOME", c.Dir)
	gone := make(chan struct{})
	go func() { <-d.Done(); d.Close(); close(gone) }() // what Serve does
	if err := peerCmd(c, c.Dir, []string{"listen", "off"}); err != nil {
		t.Fatal(err)
	}
	<-gone
	defer c.Post("/api/stop", nil, nil)
	if !c.Alive() {
		t.Fatal("a peer edit left the daemon down")
	}
}

// A service manager's daemon takes the lock the moment the old one lets go of it: the restart sees it up, and does not
// look for a free lock until its time is out.
func TestPeerEditSeesTheManagedDaemonBack(t *testing.T) {
	d, c := startTest(t)
	t.Setenv("CREW_HOME", c.Dir)
	t.Setenv("CREW_MANAGED", "1")
	next := make(chan *api.Daemon)
	go func() { n, _ := api.Start(c.Dir); next <- n }() // waits for the lock
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(c.Dir, "managed")); err == nil {
			break
		}
		if time.Now().After(end) {
			t.Fatal("the next daemon never came to the lock")
		}
	}
	time.Sleep(100 * time.Millisecond)
	go func() { <-d.Done(); d.Close() }() // what Serve does
	at := time.Now()
	if err := peerCmd(c, c.Dir, []string{"listen", "off"}); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(at); took > 4*time.Second {
		t.Fatalf("the restart took %v", took)
	}
	if n := <-next; n == nil || !c.Alive() {
		t.Fatal("no daemon after the edit")
	} else {
		n.Close()
	}
}

// A device is dropped by its key or the start of it crew peer prints; a key of none is an error: it said "saved" and
// the lost laptop was still let in.
func TestPeerDropSaysWhenItDropsNone(t *testing.T) {
	d, c := startTest(t)
	t.Setenv("CREW_HOME", c.Dir)
	lost, kept := "ab"+strings.Repeat("0", 62), "ac"+strings.Repeat("0", 62)
	if err := peer.SaveConfig(c.Dir, peer.Config{Allow: []string{lost, kept}, Dial: []peer.Dial{{Addr: "127.0.0.1:1", Pub: lost}}}); err != nil {
		t.Fatal(err)
	}
	for _, a := range []string{"ad", "a", ""} {
		if err := peerCmd(c, c.Dir, []string{"drop", a}); err == nil || !strings.Contains(err.Error(), lost) {
			t.Fatalf("drop %q: %v", a, err)
		}
	}
	gone := make(chan struct{})
	go func() { <-d.Done(); d.Close(); close(gone) }() // what Serve does
	if out, err := stdout(t, func() error { return peerCmd(c, c.Dir, []string{"drop", lost[:8] + "…"}) }); err != nil || !strings.Contains(out, "on each of them too") {
		t.Fatalf("the device kept may let the lost one in still, unsaid: %q %v", out, err)
	}
	<-gone
	defer c.Post("/api/stop", nil, nil)
	if cfg, err := peer.LoadConfig(c.Dir); err != nil || len(cfg.Dial) != 0 || len(cfg.Allow) != 1 || cfg.Allow[0] != kept {
		t.Fatalf("after the drop: %+v %v", cfg, err)
	}
	// No key names no peer, the one left neither: `crew peer drop "$KEY"`, the variable unset, dropped it.
	for _, a := range []string{"", "…"} {
		if err := peerCmd(c, c.Dir, []string{"drop", a}); err == nil || !strings.Contains(err.Error(), "nothing dropped") {
			t.Fatalf("drop %q with one peer here: %v", a, err)
		}
	}
}

// A watch whose name left Crew ends done, so a mod or a Monitor does not
// start it again.
func TestWatchOfANameThatLeftEndsDone(t *testing.T) {
	_, c := startTest(t)
	t.Setenv("CREW_HOME", c.Dir)
	for _, n := range []string{"eva", "bob"} {
		if err := c.Post("/api/join", map[string]string{"name": n}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := leaveCmd(c, []string{"eva,bob"}); err != nil {
		t.Fatal(err)
	}
	for _, names := range []string{"eva", "eva,bob"} {
		done := make(chan error, 1)
		go func() { done <- watchFor(c, "", map[string]string{"for": names}) }()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("%s: %v", names, err)
			}
		case <-time.After(20 * time.Second):
			t.Fatalf("%s: the watch of names that left still listens", names)
		}
	}
	// A name that never was has not left: that watch failed, and whatever runs it is told so.
	if err := watchFor(c, "", map[string]string{"for": "eva,nobody"}); err == nil || !strings.Contains(err.Error(), "not listening for any of eva,nobody") {
		t.Fatalf("a watch refused for a name ends done: %v", err)
	}
}

// A shell between a session and its watch (a pipe, a list of commands) outlives the session killed: the watch went on
// under it, and the name was refused to the next session.
func TestAWatchEndsWithItsSession(t *testing.T) {
	endsWithItsSession(t, "watch", "--for", "eva", "--session", "PID")
}

// crew on too: the shell that put it in the background has exited, and nothing else would end it.
func TestOnEndsWithItsSession(t *testing.T) {
	endsWithItsSession(t, "on", "--for", "eva", "--pid", "PID", "--", "true")
}

// endsWithItsSession: this binary run as crew with args, PID among them the session's, ends once that session is killed.
func endsWithItsSession(t *testing.T, args ...string) {
	if runtime.GOOS == "windows" {
		t.Skip("no sleep to stand for the session")
	}
	d, c := startTest(t)
	c.Post("/api/join", map[string]any{"name": "eva"}, nil)
	session := exec.Command("sleep", "60")
	if err := session.Start(); err != nil {
		t.Fatal(err)
	}
	go session.Wait() // reaped as it dies, as a session is
	defer session.Process.Kill()
	for i, a := range args {
		if a == "PID" {
			args[i] = strconv.Itoa(session.Process.Pid)
		}
	}
	watch := exec.Command(os.Args[0], args...) // its parent, this test, lives on
	watch.Env = append(os.Environ(), "CREW_HOME="+d.Dir)
	if err := watch.Start(); err != nil {
		t.Fatal(err)
	}
	defer watch.Process.Kill()
	ended := make(chan error, 1)
	go func() { ended <- watch.Wait() }()
	for len(d.Store.Listeners()) == 0 {
		select {
		case err := <-ended:
			t.Fatalf("it ended before its session: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	session.Process.Kill()
	select {
	case err := <-ended:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the watch of a session gone goes on")
	}
}

// A watch ends with the process that started it: what it printed to is gone, nothing reads it any more, and left to
// listen it holds its name.
func TestAWatchEndsWithWhatStartedIt(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no sh to start it and go")
	}
	d, c := startTest(t)
	c.Post("/api/join", map[string]any{"name": "eva"}, nil)
	// A shell starts it and waits for a line; its session, this test, lives on.
	sh := exec.Command("sh", "-c", `"$0" watch --for eva --session "$1" >/dev/null 2>&1 & echo $!; read line`, os.Args[0], strconv.Itoa(os.Getpid()))
	sh.Env = append(os.Environ(), "CREW_HOME="+d.Dir)
	in, _ := sh.StdinPipe()
	out, _ := sh.StdoutPipe()
	if err := sh.Start(); err != nil {
		t.Fatal(err)
	}
	var pid int
	if fmt.Fscan(out, &pid); pid <= 1 {
		t.Fatalf("the shell named no watch: %d", pid)
	}
	watch, _ := os.FindProcess(pid)
	defer watch.Kill()
	storetest.Eventually(t, "the watch", func() bool { return len(d.Store.Listeners()) > 0 })
	in.Close() // the shell goes
	sh.Wait()
	storetest.Eventually(t, "the watch to end with the shell that started it", func() bool {
		time.Sleep(200 * time.Millisecond) // a ps each
		_, _, alive := platform.ParentOf(pid)
		return !alive
	})
}

// An event is heard once it is handled, not as it leaves the daemon: a watch killed in between, or a crew on whose
// session ended with a queue waiting, took the rest with it.
func TestAnEventIsHeardOnceHandled(t *testing.T) {
	d, c := startTest(t)
	c.Post("/api/join", map[string]any{"name": "eva"}, nil)
	from := d.Store.Resume("eva")
	got, next := make(chan store.View), make(chan bool)
	go watchCmd(client.Socket(d.Dir), store.Filter{For: "eva"}, func(v store.View) { got <- v; <-next })
	for len(d.Store.Listeners()) == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	for _, text := range []string{"one", "two"} {
		c.Write("", "r", "msg", fold.MsgBody{Text: text, To: []string{"eva"}})
	}
	one := <-got
	time.Sleep(50 * time.Millisecond) // both are in its socket by now
	if at := d.Store.Resume("eva"); at != from {
		t.Errorf("at work on the first of two, she would go on from %d, not %d", at, from)
	}
	goesOn := func(when string, pos uint64) {
		t.Helper()
		for end := time.Now().Add(20 * time.Second); d.Store.Resume("eva") != pos; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("%s, she would go on from %d, not %d", when, d.Store.Resume("eva"), pos)
			}
		}
	}
	next <- true
	two := <-got
	goesOn("at work on the second", one.Pos)
	next <- true
	goesOn("both handled", two.Pos)
}

// A daemon killed forgets how far a name got in its last seconds: its listener says it again, or the next one would
// have the same events once more.
func TestWatchSaysAgainWhatADaemonForgot(t *testing.T) {
	dir, err := os.MkdirTemp("", "vc")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	l, err := net.Listen("unix", filepath.Join(dir, "crew.sock"))
	if err != nil {
		t.Fatal(err)
	}
	told, cut := make(chan uint64, 9), make(chan bool, 1)
	cut <- true
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/whoami", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, `{"pos":1}`) })
	mux.HandleFunc("GET /api/watch", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		select {
		case <-cut: // the first: one event, and the daemon is gone
			io.WriteString(w, "data: {\"pos\":2,\"kind\":\"msg\",\"body\":{}}\n\n")
		default:
			http.NewResponseController(w).Flush()
			<-r.Context().Done()
		}
	})
	mux.HandleFunc("POST /api/heard", func(w http.ResponseWriter, r *http.Request) {
		var at map[string]uint64
		json.NewDecoder(r.Body).Decode(&at)
		told <- at["eva"]
	})
	srv := &http.Server{Handler: mux}
	go srv.Serve(l)
	defer srv.Close()
	go watchCmd(client.Socket(dir), store.Filter{For: "eva"}, func(store.View) {})
	for _, when := range []string{"as it is handled", "to the next daemon"} {
		select {
		case pos := <-told:
			if pos != 2 {
				t.Fatalf("told %d %s, want 2", pos, when)
			}
		case <-time.After(20 * time.Second):
			t.Fatal("not told ", when)
		}
	}
}

// A daemon slow to take what was heard, its writers ahead at the disk, holds up no event: a listener told it one by
// one, and fell seconds behind the room.
func TestEventsDoNotWaitForWhatWasHeard(t *testing.T) {
	dir, err := os.MkdirTemp("", "vc")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	l, err := net.Listen("unix", filepath.Join(dir, "crew.sock"))
	if err != nil {
		t.Fatal(err)
	}
	busy, told := make(chan bool), make(chan uint64, 9)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/whoami", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, `{"pos":1}`) })
	mux.HandleFunc("GET /api/watch", func(w http.ResponseWriter, r *http.Request) {
		for pos := 2; pos < 6; pos++ {
			fmt.Fprintf(w, "data: {\"pos\":%d,\"kind\":\"msg\",\"body\":{}}\n\n", pos)
		}
		http.NewResponseController(w).Flush()
		<-r.Context().Done()
	})
	mux.HandleFunc("POST /api/heard", func(w http.ResponseWriter, r *http.Request) {
		<-busy
		var at map[string]uint64
		json.NewDecoder(r.Body).Decode(&at)
		told <- at["eva"]
	})
	srv := &http.Server{Handler: mux}
	go srv.Serve(l)
	defer srv.Close()
	got := make(chan uint64, 9)
	go watchCmd(client.Socket(dir), store.Filter{For: "eva"}, func(v store.View) { got <- v.Pos })
	for want := uint64(2); want < 6; want++ {
		select {
		case pos := <-got:
			if pos != want {
				t.Fatalf("event %d, want %d", pos, want)
			}
		case <-time.After(20 * time.Second):
			t.Fatalf("event %d waits for the daemon to take what was heard", want)
		}
	}
	close(busy)
	for last := uint64(0); last != 5; {
		select {
		case last = <-told:
		case <-time.After(20 * time.Second):
			t.Fatalf("told %d last, want 5", last)
		}
	}
}

// Under CREW_ACKS=1 the watch's reader says what is handled: a mod reloaded with events on its hands gets them again.
func TestWatchReaderSaysWhatIsHandled(t *testing.T) {
	d, c := startTest(t)
	t.Setenv("CREW_HOME", c.Dir)
	t.Setenv("CREW_ACKS", "1")
	for _, n := range []string{"eva", "bob"} {
		c.Post("/api/join", map[string]any{"name": n}, nil)
	}
	from := d.Store.Resume("eva")
	var v store.View
	out, err := stdout(t, func() error {
		go func() {
			for len(d.Store.Listeners()) < 2 {
				time.Sleep(10 * time.Millisecond)
			}
			v, _ = c.Write("", "r", "msg", fold.MsgBody{Text: "fix it", To: []string{"eva"}})
			time.Sleep(100 * time.Millisecond) // printed by now
			if at := d.Store.Resume("eva"); at != from {
				t.Errorf("printed, not handled: she would go on from %d, not %d", at, from)
			}
			if err := Run([]string{"heard", "eva", fmt.Sprint(v.Pos), "gone", "7"}); err != nil {
				t.Error(err)
			}
			if at := d.Store.Resume("eva"); at != v.Pos {
				t.Errorf("handled: she would go on from %d, not %d", at, v.Pos)
			}
			leaveCmd(c, []string{"eva,bob"}) // ends the watch
		}()
		return watchFor(c, "", map[string]string{"for": "eva,bob"})
	})
	if err != nil || !strings.HasPrefix(out, fmt.Sprintf("eva\t%d\t", v.Pos)) || !strings.Contains(out, "fix it") {
		t.Fatalf("%v, printed %q", err, out)
	}
}

// Under CREW_ACKS=1 a notice goes out with no position, as the mod reads it: it is dated at the journal's end, and a
// reader that says it is handled would move its name past the events still on its hands.
func TestWatchReaderGetsANoticeWithNoPosition(t *testing.T) {
	d, c := startTest(t)
	t.Setenv("CREW_HOME", c.Dir)
	t.Setenv("CREW_ACKS", "1")
	for _, n := range []string{"eva", "bob"} {
		c.Post("/api/join", map[string]any{"name": n}, nil)
	}
	out, err := stdout(t, func() error {
		go func() {
			for len(d.Store.Listeners()) < 1 {
				time.Sleep(10 * time.Millisecond)
			}
			c.Write("bob", "r", "lease", fold.LeaseBody{Res: "stand", Op: "take"})
			c.Write("eva", "r", "lease", fold.LeaseBody{Res: "stand", Op: "take"}) // refused: she is next in line
			c.Write("bob", "r", "lease", fold.LeaseBody{Res: "stand", Op: "release"})
			time.Sleep(100 * time.Millisecond) // printed by now
			leaveCmd(c, []string{"eva"})       // ends the watch
		}()
		return watchFor(c, "", map[string]string{"for": "eva"})
	})
	if i := strings.Index(out, "stand is free"); err != nil || i < 0 || !strings.HasPrefix(out[strings.LastIndex(out[:i], "\n")+1:], "0\t") {
		t.Fatalf("%v, printed %q", err, out)
	}
}

// A watch on one room hears for that room alone: saying how far it got would move its name's own listener past what
// came in the other rooms meanwhile, and that was handed to no one.
func TestWatchOnARoomSaysNothingOfItsName(t *testing.T) {
	d, c := startTest(t)
	c.Post("/api/join", map[string]any{"name": "eva"}, nil)
	d.Store.Heard(store.Filter{For: "eva"}, d.Store.Resume("eva")) // she has a place to go on from
	from := d.Store.Resume("eva")
	c.Write("", "r", "msg", fold.MsgBody{Text: "before it", To: []string{"eva"}}) // not the room watch's: it starts from now, each time
	got, done := make(chan store.View, 9), make(chan error, 1)
	go func() { done <- watchCmd(c, store.Filter{For: "eva", Room: "r"}, func(v store.View) { got <- v }) }()
	storetest.Eventually(t, "the watch", func() bool { return len(d.Store.Listeners()) > 0 })
	c.Write("", "other", "msg", fold.MsgBody{Text: "elsewhere", To: []string{"eva"}})
	c.Write("", "r", "msg", fold.MsgBody{Text: "here", To: []string{"eva"}})
	select {
	case v := <-got:
		if !strings.Contains(string(v.Body), "here") {
			t.Errorf("heard %s first: from where its name goes on, a place it never moves, so again at every start", v.Body)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the room's watch heard nothing")
	}
	time.Sleep(100 * time.Millisecond) // said beside the events
	if at := d.Store.Resume("eva"); at != from {
		t.Errorf("her own listener would go on from %d, not %d: past the other room's word", at, from)
	}
	c.Post("/api/drop", map[string]any{"name": "eva"}, nil) // ends it
	<-done
}

// One name of several whose watch failed for a passing reason listens again: the process went on for the others, so
// nothing started it anew, and that agent alone heard nothing till its session ended.
func TestWatchOfSeveralGoesOnForEach(t *testing.T) {
	dir, err := os.MkdirTemp("", "vc")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	l, err := net.Listen("unix", filepath.Join(dir, "crew.sock"))
	if err != nil {
		t.Fatal(err)
	}
	var asked atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/whoami", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("for") == "bob" && asked.Add(1) == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			io.WriteString(w, `{"error":"too many open files"}`)
			return
		}
		io.WriteString(w, `{"pos":1}`)
	})
	listens := make(chan bool)
	mux.HandleFunc("GET /api/watch", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("for") == "bob" {
			close(listens)
		}
		http.NewResponseController(w).Flush()
		<-r.Context().Done()
	})
	srv := &http.Server{Handler: mux}
	go srv.Serve(l)
	defer srv.Close()
	go watchFor(client.Socket(dir), "", map[string]string{"for": "eva,bob"})
	select {
	case <-listens:
	case <-time.After(20 * time.Second):
		t.Fatal("bob's watch is over, eva's goes on")
	}
}

// A line that found no room on the disk was lost: the watch went on, and the event counted as heard.
func TestAWatchThatCannotPrintHeardNothing(t *testing.T) {
	d, c := startTest(t)
	c.Post("/api/join", map[string]any{"name": "eva"}, nil)
	from := d.Store.Resume("eva")
	c.Write("", "r", "msg", fold.MsgBody{Text: "deploy", To: []string{"eva"}})
	for _, names := range []string{"eva", "eva," + d.Store.Owner()} {
		watch := exec.Command(os.Args[0], "watch", "--for", names)
		watch.Env = append(os.Environ(), "CREW_HOME="+d.Dir)
		full, err := os.Open(os.Args[0]) // takes no writes, as a full disk does not
		if err != nil {
			t.Fatal(err)
		}
		defer full.Close()
		watch.Stdout = full
		var said strings.Builder
		watch.Stderr = &said
		cut := time.AfterFunc(10*time.Second, func() { watch.Process.Kill() })
		if err := watch.Run(); watch.ProcessState.ExitCode() != 1 || !strings.Contains(said.String(), "crew watch: write") {
			t.Errorf("%s: %v, saying %q", names, err, said.String())
		}
		cut.Stop()
	}
	if at := d.Store.Resume("eva"); at != from {
		t.Errorf("the next watch goes on from %d, past the event, not from %d", at, from)
	}
}

func TestWatchUnknownNameFails(t *testing.T) {
	_, c := startTest(t)
	done := make(chan error, 1)
	go func() { done <- watchCmd(c, store.Filter{For: "no-such"}, func(store.View) {}) }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "no-such") {
			t.Fatalf("err %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("watch of an unknown name listens to nothing")
	}
}

// A script with no HOME (a service without one, env -i) has the person's Crew: a new one, of a new key, was begun in the
// folder the script ran in.
func TestNoHomeInTheEnvironment(t *testing.T) {
	u, err := user.Current()
	if err != nil || u.HomeDir == "" || runtime.GOOS == "windows" {
		t.Skip("the system tells no home folder", err)
	}
	t.Setenv("CREW_HOME", "")
	t.Setenv("HOME", "") // put back after the test
	if err := Run([]string{"version"}); err != nil {
		t.Fatal(err)
	}
	if got := platform.Home(); got != filepath.Join(u.HomeDir, ".crew") {
		t.Errorf("its folder is %s", got)
	}
}
