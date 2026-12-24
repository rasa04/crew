package loop

import (
	"cmp"
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/golden"
	"github.com/rasa04/crew/internal/journal"
	"github.com/rasa04/crew/internal/platform"
	"github.com/rasa04/crew/internal/store"
	"github.com/rasa04/crew/internal/store/storetest"
)

// open opens the loops; the test's end waits for them, or one still writing loops.json would have its folder go from under it.
func open(t *testing.T, ctx context.Context, s *store.Store, dir string) (*Loops, error) {
	l, err := Open(ctx, s, dir)
	t.Cleanup(func() { l.Wait(5 * time.Second) })
	return l, err
}

func startTestLoop(t *testing.T, s *store.Store, dir string, ctx context.Context) (*Loops, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the test command is sh")
	}
	l, err := open(t, ctx, s, dir)
	if err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(t.TempDir(), "state")
	os.WriteFile(state, []byte("opened · pipeline running\n"), 0o600)
	if _, err := l.Start(Loop{Name: "ci", Room: "r", Every: time.Hour, Until: "^merged", Cmd: []string{"sh", "-c", "cat " + state}}); err != nil {
		t.Fatal(err)
	}
	return l, state
}

// How long a loop's word is waited for: one that must not come, a run taking milliseconds, and one that must.
const quiet, news = 400 * time.Millisecond, 20 * time.Second

func nextText(t *testing.T, sb *store.Sub) string {
	t.Helper()
	select {
	case v := <-sb.C:
		var b fold.MsgBody
		json.Unmarshal(v.Body, &b)
		return b.Text
	case <-time.After(20 * time.Second):
		t.Fatal("no report from the loop")
	}
	return ""
}

func waitGone(t *testing.T, l *Loops) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); len(l.List()) > 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the loop did not stop")
		}
	}
}

func loopTask(t *testing.T, s *store.Store) store.TaskView {
	t.Helper()
	st, err := s.RoomState("r", 50)
	if err != nil || len(st.Tasks) != 1 {
		t.Fatalf("tasks: %v %+v", err, st)
	}
	return st.Tasks[0]
}

func TestLoopReportsChangesUntilDone(t *testing.T) {
	dir := t.TempDir()
	s := storetest.Open(t, dir)
	_, sb := s.Subscribe(store.Filter{For: "alice"}, 0)
	l, state := startTestLoop(t, s, dir, t.Context())
	if got := nextText(t, sb); got != "opened · pipeline running" {
		t.Fatalf("first report %q", got)
	}
	// A message to the loop runs it now; an unchanged output says nothing,
	// so the next report is the new state whichever run sees it first.
	storetest.MustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "@ci check"})
	os.WriteFile(state, []byte("opened · pipeline failed: unit\n"), 0o600)
	storetest.MustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "@ci check"})
	if got := nextText(t, sb); got != "opened · pipeline failed: unit" {
		t.Fatalf("second report %q", got)
	}
	// "~ " news goes to the room without waking anyone.
	os.WriteFile(state, []byte("~ opened · pipeline running again\n"), 0o600)
	storetest.MustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "@ci check"})
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		st, _ := s.RoomState("r", 50)
		if last := st.Entries[len(st.Entries)-1]; last.From == "ci" && strings.Contains(string(last.Body), `"opened · pipeline running again"`) {
			if strings.Contains(string(last.Body), `"to"`) {
				t.Fatalf("quiet news addressed: %s", last.Body)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the quiet news never reached the room")
		}
	}
	os.WriteFile(state, []byte("merged · https://x\n"), 0o600)
	storetest.MustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "@ci check"})
	if got := nextText(t, sb); got != "merged · https://x" {
		t.Fatalf("last report %q", got)
	}
	waitGone(t, l)
	if task := loopTask(t, s); task.State != "completed" || task.From != "ci" {
		t.Fatalf("task %+v", task)
	}
	if b, _ := os.ReadFile(l.path); string(b) != "[]" {
		t.Fatalf("loops.json %s", b)
	}
}

// An error is the room's news once it has lasted, and only once: CREW_LAST
// stays the report before it, and that report coming back wakes nobody. A
// blip says nothing at all.
func TestLoopErrorKeepsLastReport(t *testing.T) {
	dir := t.TempDir()
	s := storetest.Open(t, dir)
	_, room := s.Subscribe(store.Filter{Room: "r"}, 0)
	l, state := startTestLoop(t, s, dir, t.Context())
	said := func(within time.Duration) (fold.MsgBody, bool) {
		t.Helper()
		for {
			select {
			case v := <-room.C:
				var b fold.MsgBody
				if json.Unmarshal(v.Body, &b); v.From == "ci" && v.Kind == "msg" {
					return b, true
				}
			case <-time.After(within):
				return fold.MsgBody{}, false
			}
		}
	}
	check := func() { storetest.MustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "@ci check"}) }
	said(news)
	os.Remove(state)
	check()
	if b, ok := said(quiet); ok { // a blip
		t.Fatalf("a short failure said %+v", b)
	}
	os.WriteFile(state, nil, 0o600)
	check()
	if b, ok := said(quiet); ok {
		t.Fatalf("back after a blip with nothing new %+v", b)
	}

	l.mu.Lock()
	l.errFor = 0
	l.mu.Unlock()
	os.Remove(state)
	check()
	if b, _ := said(news); !strings.HasPrefix(b.Text, "Не работает с ") || len(b.To) > 0 {
		t.Fatalf("error %+v", b)
	}
	check()
	if b, ok := said(quiet); ok {
		t.Fatalf("the error said twice %+v", b)
	}
	if last := l.List()[0].Last; last != "opened · pipeline running" {
		t.Fatalf("CREW_LAST after an error %q", last)
	}
	os.WriteFile(state, []byte("opened · pipeline running\n"), 0o600)
	check()
	if b, _ := said(news); b.Text != "opened · pipeline running" || len(b.To) > 0 {
		t.Fatalf("the same report after an error %+v", b)
	}
	os.Remove(state)
	check()
	said(news)
	os.WriteFile(state, nil, 0o600)
	check()
	if b, _ := said(news); b.Text != "Снова работает" || len(b.To) > 0 {
		t.Fatalf("back with nothing new %+v", b)
	}
}

func TestLoopSurvivesRestartAndStopsOnOwnersWord(t *testing.T) {
	dir := t.TempDir()
	s := storetest.Open(t, dir)
	_, sb := s.Subscribe(store.Filter{For: "alice"}, 0)
	ctx, down := context.WithCancel(t.Context())
	old, _ := startTestLoop(t, s, dir, ctx)
	nextText(t, sb)
	down() // the daemon goes down: the loop pauses, it does not end
	old.Wait(5 * time.Second)
	l, err := open(t, t.Context(), s, dir)
	if err != nil || len(l.List()) != 1 {
		t.Fatalf("after restart: %v %v", err, l.List())
	}
	if task := loopTask(t, s); task.State != "working" {
		t.Fatalf("task %+v", task)
	}
	storetest.MustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "@ci stop"})
	waitGone(t, l)
	if task := loopTask(t, s); task.State != "canceled" || task.Text != "stopped by alice" {
		t.Fatalf("task %+v", task)
	}
	select {
	case v := <-sb.C:
		t.Fatalf("the restart repeated a report: %s", v.Body)
	default:
	}
}

func TestLoopTimeIsUpMidPause(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test command is sh")
	}
	dir := t.TempDir()
	s := storetest.Open(t, dir)
	l, err := open(t, t.Context(), s, dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.Start(Loop{Name: "ci", Room: "r", Every: time.Hour, Max: 200 * time.Millisecond, Cmd: []string{"sh", "-c", "echo up"}}); err != nil {
		t.Fatal(err)
	}
	waitGone(t, l)
	if task := loopTask(t, s); task.State != "canceled" || task.Text != "time is up; last: up" {
		t.Fatalf("task %+v", task)
	}
}

// The word that a loop's time is up, not taken by the room (a full disk), is said once it takes it: it was in the log
// alone, and who waited on the loop waited for good.
func TestLoopSaysItsTimeIsUpOnceItCan(t *testing.T) {
	dir := t.TempDir()
	s := storetest.Open(t, dir)
	_, sb := s.Subscribe(store.Filter{For: "alice"}, 0)
	l, err := open(t, t.Context(), s, dir)
	if err != nil {
		t.Fatal(err)
	}
	l.hold = 20 * time.Millisecond
	if _, err := l.Start(Loop{Name: "ci", Room: "r", To: []string{"alice"}, Every: time.Hour, Max: time.Second, Cmd: []string{"git", "--version"}}); err != nil {
		t.Fatal(err)
	}
	nextText(t, sb)
	feed := filepath.Join(dir, "rooms", journal.RoomID("r"), s.PubOf("ci")+".jsonl")
	if err := os.Chmod(feed, 0o400); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1200 * time.Millisecond)
	os.Chmod(feed, 0o600)
	if got := nextText(t, sb); !strings.HasPrefix(got, "loop stopped: time is up") {
		t.Fatalf("said %q", got)
	}
	waitGone(t, l)
	if task := loopTask(t, s); task.State != "canceled" {
		t.Errorf("task %+v", task)
	}
}

// A loop's own timeout cuts its run and is kept across a restart; a loop
// that names none keeps the default.
func TestLoopRunCutAtItsTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test command is sh")
	}
	dir := t.TempDir()
	s := storetest.Open(t, dir)
	_, room := s.Subscribe(store.Filter{Room: "r"}, 0)
	ctx, down := context.WithCancel(t.Context())
	l, err := open(t, ctx, s, dir)
	if err != nil {
		t.Fatal(err)
	}
	l.errFor = 0 // the cut run is said at once
	if _, err := l.Start(Loop{Name: "slow", Room: "r", Every: time.Hour, Timeout: 100 * time.Millisecond, Cmd: []string{"sh", "-c", "sleep 5"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Start(Loop{Name: "plain", Room: "r", Every: time.Hour, Cmd: []string{"true"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Start(Loop{Name: "long", Room: "r", Every: time.Hour, Timeout: 3 * time.Hour, Cmd: []string{"true"}}); err == nil {
		t.Fatal("a 3h timeout taken")
	}
	for deadline := time.After(20 * time.Second); ; {
		select {
		case v := <-room.C:
			var b fold.MsgBody
			if json.Unmarshal(v.Body, &b); v.From != "slow" || v.Kind != "msg" {
				continue
			}
			if !strings.HasSuffix(b.Text, ": ran longer than 100ms") {
				t.Fatalf("the cut run said %q", b.Text)
			}
		case <-deadline:
			t.Fatal("the run was not cut at its timeout")
		}
		break
	}
	down()
	l.Wait(5 * time.Second)
	l, err = open(t, t.Context(), s, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { l.Stop("slow", "alice"); l.Stop("plain", "alice"); waitGone(t, l) }()
	got := map[string]time.Duration{}
	for _, lp := range l.List() {
		got[lp.Name] = lp.Timeout
	}
	if got["slow"] != 100*time.Millisecond || got["plain"] != 10*time.Minute {
		t.Fatalf("timeouts after a restart: %v", got)
	}
}

func TestLoopCommandWritesAsTheLoop(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test command is sh")
	}
	dir := t.TempDir()
	s := storetest.Open(t, dir)
	_, sb := s.Subscribe(store.Filter{For: "alice"}, 0)
	l, err := open(t, t.Context(), s, dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.Start(Loop{Name: "ci", Room: "r", Every: time.Hour, Cmd: []string{"sh", "-c", `echo "agent=$CREW_AGENT as=$CREW_AS"`}}); err != nil {
		t.Fatal(err)
	}
	if got := nextText(t, sb); got != "agent=1 as=ci" {
		t.Fatalf("the command's env: %q", got)
	}
}

func TestCappedOutput(t *testing.T) {
	head, tail := &capped{}, &capped{tail: true}
	src := strings.Repeat("x", 100_000) + "the reason"
	io.Copy(head, strings.NewReader(src)) // as exec copies a pipe
	io.Copy(tail, strings.NewReader(src))
	if len(head.b) != maxOutput+1 || len(tail.b) != maxOutput || !strings.HasSuffix(tail.String(), "the reason") {
		t.Fatalf("head %d bytes, tail %d bytes", len(head.b), len(tail.b))
	}
}

func TestBackoff(t *testing.T) {
	m := time.Minute
	for _, c := range []struct {
		every time.Duration
		idle  int
		want  time.Duration
	}{
		{3 * m, 0, 3 * m}, {3 * m, 2, 3 * m}, {3 * m, 3, 5 * m}, {3 * m, 7, 5 * m},
		{3 * m, 8, 10 * m}, {3 * m, 17, 10 * m}, {3 * m, 18, time.Hour}, {3 * m, 500, time.Hour},
		{10 * time.Second, 0, 10 * time.Second}, {2 * time.Hour, 30, 2 * time.Hour},
	} {
		if got := backoff(c.every, c.idle); got != c.want {
			t.Errorf("backoff(%s, %d) = %s, want %s", c.every, c.idle, got, c.want)
		}
	}
}

func TestSlowestHoldsTheBackoff(t *testing.T) {
	lp := Loop{Every: 10 * time.Minute, Idle: 30, Slowest: 15 * time.Minute}
	if got := lp.Pace(); got != 15*time.Minute {
		t.Errorf("held: %s", got)
	}
	if lp.Slowest = 0; lp.Pace() != time.Hour {
		t.Errorf("unheld: %s", lp.Pace())
	}
	if lp := (Loop{Every: 20 * time.Minute, Idle: 30, Slowest: 15 * time.Minute}); lp.Pace() != 20*time.Minute {
		t.Errorf("slowest under every: %s", lp.Pace())
	}
}

// A loop stopped and started again under its name does not repeat its report.
func TestLoopStartedAgainKeepsItsWord(t *testing.T) {
	dir := t.TempDir()
	s := storetest.Open(t, dir)
	l, _ := startTestLoop(t, s, dir, t.Context())
	said := func() int {
		n := 0
		st, _ := s.RoomState("r", 100)
		for _, e := range st.Entries {
			if e.From == "ci" && e.Kind == "msg" {
				n++
			}
		}
		return n
	}
	for deadline := time.Now().Add(20 * time.Second); said() == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("no first report")
		}
	}
	cmd := l.List()[0].Cmd
	if err := l.Stop("ci", s.Owner()); err != nil { // returns with the name free: a start may follow it at once
		t.Fatal(err)
	}
	lp := Loop{Name: "ci", Room: "r", Every: time.Hour, Until: "^merged", Cmd: cmd}
	if _, err := l.Start(lp); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(20 * time.Second); len(l.List()) == 0 || l.List()[0].Ran == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the restarted loop never ran")
		}
	}
	if n := said(); n != 1 {
		t.Fatalf("the same report said %d times", n)
	}
}

// A loop whose time ran out, started again, still knows its last report:
// the notice that it stopped is no report.
func TestLoopStartedAgainAfterItsTimeKeepsItsWord(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test command is sh")
	}
	dir := t.TempDir()
	s := storetest.Open(t, dir)
	l, err := open(t, t.Context(), s, dir)
	if err != nil {
		t.Fatal(err)
	}
	lp := Loop{Name: "ci", Room: "r", Every: time.Hour, Max: 300 * time.Millisecond, Cmd: []string{"sh", "-c", "echo green"}}
	if _, err := l.Start(lp); err != nil {
		t.Fatal(err)
	}
	waitGone(t, l)
	lp.Max = time.Hour
	if got, err := l.Start(lp); err != nil || got.Last != "green" {
		t.Fatalf("CREW_LAST of the loop started again: %q %v", got.Last, err)
	}
	for deadline := time.Now().Add(20 * time.Second); l.List()[0].Ran == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the loop started again never ran")
		}
	}
	st, _ := s.RoomState("r", 100)
	n := 0
	for _, e := range st.Entries {
		if e.From == "ci" && e.Kind == "msg" && strings.Contains(string(e.Body), `"green"`) {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("the same report said %d times", n)
	}
}

// A command that ends its lines with CRLF, as Windows tools do, reads as one
// that ends them with LF: its until matches, its task text has no \r.
func TestLoopReadsCRLFAsLF(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test command is sh")
	}
	dir := t.TempDir()
	s := storetest.Open(t, dir)
	l, err := open(t, t.Context(), s, dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.Start(Loop{Name: "ci", Room: "r", Every: time.Hour, Until: "(?m)^merged$", Cmd: []string{"sh", "-c", `printf 'merged\r\nmaster\r\n'`}}); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(20 * time.Second); len(l.List()) > 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("until never matched a CRLF line")
		}
	}
	if task := loopTask(t, s); task.State != "completed" || task.Text != "merged" {
		t.Fatalf("task %+v", task)
	}
}

// A watcher says only what changed: the same line twice is news twice.
func TestLoopWatcherRepeatIsNews(t *testing.T) {
	dir := t.TempDir()
	s := storetest.Open(t, dir)
	_, room := s.Subscribe(store.Filter{Room: "r"}, 0)
	os.MkdirAll(filepath.Join(dir, "watch"), 0o700)
	os.WriteFile(filepath.Join(dir, "watch", "ci.json"), []byte("{}"), 0o600)
	startTestLoop(t, s, dir, t.Context())
	reports := 0
	for i := range 2 {
		if i > 0 {
			storetest.MustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "@ci check"})
		}
		for done := false; !done; {
			select {
			case v := <-room.C:
				if v.From == "ci" && v.Kind == "msg" {
					reports, done = reports+1, true
				}
			case <-time.After(20 * time.Second):
				done = true
			}
		}
	}
	if reports != 2 {
		t.Fatalf("the watcher's repeat said %d times, want 2", reports)
	}
}

func TestLoopHoldsWhileItsHostIsDown(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test command is sh")
	}
	dir := t.TempDir()
	s := storetest.Open(t, dir)
	_, room := s.Subscribe(store.Filter{Room: "r"}, 0)
	l, err := open(t, t.Context(), s, dir)
	if err != nil {
		t.Fatal(err)
	}
	l.errFor = 0 // were it an error, the room would hear it at once
	l.hold = 50 * time.Millisecond
	runs := filepath.Join(t.TempDir(), "runs")
	cmd := "echo x >> " + runs + "; echo 'crew: нет связи с 127.0.0.1:1' >&2; exit 1"
	if _, err := l.Start(Loop{Name: "ci", Room: "r", Every: time.Hour, Cmd: []string{"sh", "-c", cmd}}); err != nil {
		t.Fatal(err)
	}
	for range 2 { // asked again within the minute: the gate answers, the command does not run
		storetest.MustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "@ci check"})
	}
	for deadline := time.After(time.Second); ; {
		select {
		case v := <-room.C:
			if v.From == "ci" && v.Kind == "msg" {
				t.Fatalf("said %s", v.Body)
			}
			continue
		case <-deadline:
		}
		break
	}
	if b, _ := os.ReadFile(runs); string(b) != "x\n" {
		t.Fatalf("runs %q", b)
	}
	if lp := l.List()[0]; lp.Err != "" || lp.ErrAt != 0 || lp.Offline != "127.0.0.1:1" { // why it is past its pace
		t.Fatalf("offline kept as an error, or not told %+v", lp)
	}
	if b, _ := os.ReadFile(l.path); strings.Contains(string(b), "offline") {
		t.Fatalf("kept: %s", b)
	}
	l.gate.mu.Lock() // another loop's dial found the host back: this one runs with no word said
	delete(l.gate.down, "127.0.0.1:1")
	l.gate.mu.Unlock()
	storetest.Eventually(t, "the loop running again", func() bool { b, _ := os.ReadFile(runs); return string(b) == "x\nx\n" })
}

func TestNetGateDialsOnceAMinute(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var g netGate
	g.lost("127.0.0.1:1")
	if g.up("127.0.0.1:1") {
		t.Fatal("up within the minute it was lost")
	}
	g.down["127.0.0.1:1"] = time.Now().Add(-2 * time.Minute)
	if g.up("127.0.0.1:1") || time.Since(g.down["127.0.0.1:1"]) > time.Minute {
		t.Fatal("a dead host is up, or its time was not renewed")
	}
	g.lost(ln.Addr().String())
	g.down[ln.Addr().String()] = time.Now().Add(-2 * time.Minute)
	if !g.up(ln.Addr().String()) || !g.up(ln.Addr().String()) {
		t.Fatal("a host back is still down")
	}
}

// A long report keeps what it can show: bytes not in UTF-8 early on do not cut it short.
func TestClipKeepsTheReport(t *testing.T) {
	s := "\x8f" + strings.Repeat("я", maxOutput) // a tool's own code page first, a rune cut in two at the end
	got := clip(s)
	if !utf8.ValidString(got) || len(got) < maxOutput-utf8.UTFMax || !strings.HasSuffix(got, "…") {
		t.Fatalf("%d bytes, valid %v", len(got), utf8.ValidString(got))
	}
	// A short one is kept as the room and loops.json keep it: raw, it would differ from them, news again after a restart.
	if got := clip("\x8f\xa0 green"); got != "� green" {
		t.Fatalf("%q", got)
	}
}

// loops.json read and written again comes out as it was: no field renamed,
// dropped or added.
func TestSettingsRoundTrip(t *testing.T) {
	golden.RoundTrip(t, "loops.json", &[]Loop{})
}

// A loop's command gets where to keep what it saw, where things stand and
// what it asks; repointed, the loop runs the new command and keeps the rest.
func TestLoopToolsAndRepoint(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test command is sh")
	}
	dir := t.TempDir()
	s := storetest.Open(t, dir)
	_, sb := s.Subscribe(store.Filter{For: "alice"}, 0)
	l, err := open(t, t.Context(), s, dir)
	if err != nil {
		t.Fatal(err)
	}
	write := `echo "$CREW_STATE $CREW_NOW" && echo '[{"url":"u1","next":0}]' > "$CREW_CHECKS"`
	lp, err := l.Start(Loop{Name: "ci", Room: "r", Every: time.Hour, Cmd: []string{"sh", "-c", write}})
	if err != nil {
		t.Fatal(err)
	}
	if got := nextText(t, sb); got != StatePath(dir, "ci")+" "+NowPath(dir, "ci") {
		t.Fatalf("paths: %q", got)
	}
	before := time.Now().UnixMilli()
	if c := Checks(dir, lp); len(c) != 1 || c[0].URL != "u1" || c[0].Next < before {
		t.Fatalf("checks: %+v", c)
	}
	got, err := l.Repoint("ci", []string{"echo", "new"}, dir)
	if err != nil || got.Cmd[0] != "echo" || got.Task != lp.Task || got.Ends != lp.Ends {
		t.Fatalf("repointed: %+v %v", got, err)
	}
	if _, err := l.Repoint("nope", []string{"true"}, dir); err == nil {
		t.Error("no such loop repointed")
	}
	if got, err := l.Repoint("ci", nil, dir); err == nil {
		t.Errorf("repointed to no command, which its next run takes the daemon down on: %+v", got)
	}
}

// A report with a NUL in it, from a command that prints bytes, does not end
// the loop: it is CREW_LAST of every run after, which no process takes as is.
func TestLoopRunsOnPastANULInItsReport(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test command is sh")
	}
	dir := t.TempDir()
	s := storetest.Open(t, dir)
	_, sb := s.Subscribe(store.Filter{For: "alice"}, 0)
	l, err := open(t, t.Context(), s, dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.Start(Loop{Name: "ci", Room: "r", Every: time.Hour, Cmd: []string{"sh", "-c", `[ -z "$CREW_LAST" ] && printf 'a\000b' || echo "after $CREW_LAST"`}}); err != nil {
		t.Fatal(err)
	}
	if got := nextText(t, sb); got != "a\x00b" {
		t.Fatalf("first report %q", got)
	}
	storetest.MustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "@ci check"})
	if got := nextText(t, sb); got != "after ab" {
		t.Fatalf("second report %q", got)
	}
}

// A daemon started again keeps its loops' pace: one that ran a moment ago
// waits its turn, one overdue runs now; and loops.json, which holds them all,
// is not written short while they start.
func TestLoopKeepsItsPaceOverARestart(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test command is sh")
	}
	dir := t.TempDir()
	s := storetest.Open(t, dir)
	ctx, down := context.WithCancel(t.Context())
	l, err := open(t, ctx, s, dir)
	if err != nil {
		t.Fatal(err)
	}
	ran := map[string]string{}
	runs := func(name string) string { b, _ := os.ReadFile(ran[name]); return string(b) }
	for _, n := range []string{"a", "b", "c"} {
		ran[n] = filepath.Join(t.TempDir(), n)
		if _, err := l.Start(Loop{Name: n, Room: "r", Every: time.Hour, Cmd: []string{"sh", "-c", "echo x >> " + ran[n]}}); err != nil {
			t.Fatal(err)
		}
	}
	storetest.Eventually(t, "the first runs", func() bool {
		all := l.List()
		return all[0].Ran > 0 && all[1].Ran > 0 && all[2].Ran > 0
	})
	down()
	l.Wait(5 * time.Second)
	b, _ := os.ReadFile(l.path)
	var saved []Loop
	if err := json.Unmarshal(b, &saved); err != nil || len(saved) != 3 {
		t.Fatalf("saved: %v %s", err, b)
	}
	for i := range saved {
		if saved[i].Name == "b" { // its turn passed while the daemon was down
			saved[i].Ran -= 2 * time.Hour.Milliseconds()
		}
	}
	b, _ = json.Marshal(saved)
	os.WriteFile(l.path, b, 0o600)
	was, _ := os.Stat(l.path)
	ctx, down = context.WithCancel(t.Context())
	down() // the file as Open leaves it, no loop running to write it
	if l, err = open(t, ctx, s, dir); err != nil {
		t.Fatal(err)
	}
	l.Wait(5 * time.Second)
	if now, _ := os.Stat(l.path); !os.SameFile(was, now) {
		t.Fatal("Open wrote loops.json again, a loop at a time")
	}
	if l, err = open(t, t.Context(), s, dir); err != nil {
		t.Fatal(err)
	}
	storetest.Eventually(t, "the overdue loop's run", func() bool { return runs("b") == "x\nx\n" })
	time.Sleep(200 * time.Millisecond)
	if runs("a") != "x\n" || runs("c") != "x\n" {
		t.Fatalf("not due yet, run again at the restart: a %q, c %q", runs("a"), runs("c"))
	}
}

// What was said to a loop as the daemon went down, its own listening over, is
// heard as the daemon comes back: a look asked for, and a stop.
func TestLoopHearsWhatCameWhileTheDaemonWasDown(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test command is sh")
	}
	dir := t.TempDir()
	s := storetest.Open(t, dir)
	storetest.MustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "warm"})
	ctx, down := context.WithCancel(t.Context())
	l, err := open(t, ctx, s, dir)
	if err != nil {
		t.Fatal(err)
	}
	runs := filepath.Join(t.TempDir(), "runs")
	for _, n := range []string{"asked", "stopped", "left"} {
		if _, err := l.Start(Loop{Name: n, Room: "r", Every: time.Hour, Cmd: []string{"sh", "-c", "echo $CREW_AS$CREW_ASKED >> " + runs}}); err != nil {
			t.Fatal(err)
		}
	}
	ran := func() string {
		b, _ := os.ReadFile(runs)
		out := strings.Fields(string(b))
		slices.Sort(out)
		return strings.Join(out, " ")
	}
	storetest.Eventually(t, "the first runs", func() bool {
		return !slices.ContainsFunc(l.List(), func(lp Loop) bool { return lp.Ran == 0 })
	})
	down()
	l.Wait(5 * time.Second)
	storetest.MustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "@asked check"})
	storetest.MustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "@stopped stop"})
	if l, err = open(t, t.Context(), s, dir); err != nil {
		t.Fatal(err)
	}
	storetest.Eventually(t, "the look asked for and the stop", func() bool {
		return len(l.List()) == 2 && ran() == "asked asked1 left stopped"
	})
}

// A loop hears what is said to it while its command runs: a stop cuts the
// run, not waits out its hours; looks asked for meanwhile are one more run.
func TestLoopHearsWhileItRuns(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test command is sh")
	}
	dir := t.TempDir()
	s := storetest.Open(t, dir)
	l, err := open(t, t.Context(), s, dir)
	if err != nil {
		t.Fatal(err)
	}
	runs, gate := filepath.Join(t.TempDir(), "runs"), filepath.Join(t.TempDir(), "gate")
	ran := func(want string) func() bool {
		return func() bool { b, _ := os.ReadFile(runs); return string(b) == want }
	}
	cmd := "echo x$CREW_ASKED >> " + runs + "; until [ -e " + gate + " ]; do sleep 0.02; done"
	if _, err := l.Start(Loop{Name: "ci", Room: "r", Every: time.Hour, Cmd: []string{"sh", "-c", cmd}}); err != nil {
		t.Fatal(err)
	}
	storetest.Eventually(t, "the first run", ran("x\n"))
	for range 3 {
		storetest.MustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "@ci check"})
	}
	os.WriteFile(gate, nil, 0o600)
	storetest.Eventually(t, "the look asked for meanwhile", ran("x\nx1\n"))
	time.Sleep(200 * time.Millisecond)
	if !ran("x\nx1\n")() {
		t.Fatal("three asks were more than one look")
	}
	os.Remove(gate)
	storetest.MustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "@ci check"})
	storetest.Eventually(t, "the run to stop", ran("x\nx1\nx1\n"))
	storetest.MustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "@ci stop"})
	waitGone(t, l)
	if task := loopTask(t, s); task.State != "canceled" || task.Text != "stopped by alice" {
		t.Fatalf("task %+v", task)
	}
}

// A room known by its title alone takes a loop by that title, and the loop
// hears what is said to it there.
func TestLoopInARoomNamedByItsTitle(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test command is sh")
	}
	dir := t.TempDir()
	s := storetest.Open(t, dir)
	storetest.MustPost(t, s, "", "34b183eb4aa5", "card", fold.CardBody{Fields: map[string]string{"topic": "Моя комната"}})
	l, err := open(t, t.Context(), s, dir)
	if err != nil {
		t.Fatal(err)
	}
	lp, err := l.Start(Loop{Name: "ci", Room: "Моя комната", Every: time.Hour, Cmd: []string{"true"}})
	if err != nil || lp.Room != "34b183eb4aa5" {
		t.Fatalf("%+v %v", lp, err)
	}
	storetest.MustPost(t, s, "", "Моя комната", "msg", fold.MsgBody{Text: "@ci stop"})
	waitGone(t, l)
}

// A command that finds no way to a host that answers is broken, not offline:
// the room hears of it as of any error, and that it is over; a word of the
// error is not lost to a spell offline either.
func TestLoopOfflineToAHostThatAnswers(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test command is sh")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	host := ln.Addr().String()
	dir := t.TempDir()
	s := storetest.Open(t, dir)
	_, room := s.Subscribe(store.Filter{Room: "r"}, 0)
	l, err := open(t, t.Context(), s, dir)
	if err != nil {
		t.Fatal(err)
	}
	l.errFor = 0 // an error is said at once
	script := filepath.Join(t.TempDir(), "script")
	next := func(sh string) {
		t.Helper()
		runs := filepath.Join(t.TempDir(), "ran")
		os.WriteFile(script, []byte("touch "+runs+"\n"+sh), 0o600)
		l.gate.mu.Lock()
		if _, ok := l.gate.down[host]; ok { // its minute has passed
			l.gate.down[host] = time.Now().Add(-2 * time.Minute)
		}
		l.gate.mu.Unlock()
		if len(l.List()) == 0 {
			if _, err := l.Start(Loop{Name: "ci", Room: "r", Every: time.Hour, Cmd: []string{"sh", script}}); err != nil {
				t.Fatal(err)
			}
		} else {
			storetest.MustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "@ci check"})
		}
		storetest.Eventually(t, "a run of "+sh, func() bool { _, err := os.Stat(runs); return err == nil })
	}
	said := func(within time.Duration) string {
		for {
			select {
			case v := <-room.C:
				var b fold.MsgBody
				if json.Unmarshal(v.Body, &b); v.From == "ci" && v.Kind == "msg" {
					return b.Text
				}
			case <-time.After(within):
				return ""
			}
		}
	}
	lost := "echo 'нет связи с " + host + "' >&2; exit 1"
	next(lost)
	if got := said(quiet); got != "" {
		t.Fatalf("offline said %q", got)
	}
	next(lost) // the host is back, the command does not see it
	if got := said(news); !strings.HasSuffix(got, ": нет связи с "+host) {
		t.Fatalf("broken said %q", got)
	}
	next("exit 0")
	if got := said(news); got != "Снова работает" {
		t.Fatalf("back said %q", got)
	}
	next("echo boom >&2; exit 1")
	if got := said(news); !strings.HasSuffix(got, ": boom") {
		t.Fatalf("an error said %q", got)
	}
	next(lost)
	if got := said(quiet); got != "" {
		t.Fatalf("offline after an error said %q", got)
	}
	next("exit 0")
	if got := said(news); got != "Снова работает" {
		t.Fatalf("back after a spell offline said %q", got)
	}
}

// A report the room did not take (a full disk) is said by the next run that
// can, though the output is the same by then; the loop does not end on it.
func TestLoopSaysWhatTheRoomDidNotTake(t *testing.T) {
	dir := t.TempDir()
	s := storetest.Open(t, dir)
	_, sb := s.Subscribe(store.Filter{For: "alice"}, 0)
	l, state := startTestLoop(t, s, dir, t.Context())
	nextText(t, sb)
	ran := func() int64 { return l.List()[0].Ran }
	storetest.Eventually(t, "the first run", func() bool { return ran() > 0 })
	feed := filepath.Join(dir, "rooms", journal.RoomID("r"), s.PubOf("ci")+".jsonl")
	if err := os.Chmod(feed, 0o400); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(state, []byte("merged · https://x\n"), 0o600)
	was := ran()
	storetest.MustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "@ci check"})
	storetest.Eventually(t, "a run", func() bool { return ran() > was })
	os.Chmod(feed, 0o600)
	storetest.MustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "@ci check"})
	if got := nextText(t, sb); got != "merged · https://x" {
		t.Fatalf("said %q", got)
	}
	waitGone(t, l)
}

// A watcher keeps what it saw and says it once: its report, not taken by the room, is the loop's to say, over a
// restart of the daemon too, to whom it was, and the loop ends on it.
func TestLoopSaysWhatItsWatcherWillNotSayAgain(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test command is sh")
	}
	dir := t.TempDir()
	s := storetest.Open(t, dir)
	_, sb := s.Subscribe(store.Filter{For: "alice"}, 0)
	ctx, down := context.WithCancel(t.Context())
	l, err := open(t, ctx, s, dir)
	if err != nil {
		t.Fatal(err)
	}
	l.hold = 20 * time.Millisecond
	news := filepath.Join(t.TempDir(), "news")
	if _, err := l.Start(Loop{Name: "ci", Room: "r", Every: time.Hour, Until: "^Тикет закрыт", Cmd: []string{"sh", "-c", "[ -e " + news + " ] || exit 0; cat " + news + "; rm " + news}}); err != nil {
		t.Fatal(err)
	}
	storetest.Eventually(t, "the first run", func() bool { return l.List()[0].Ran > 0 })
	feed := filepath.Join(dir, "rooms", journal.RoomID("r"), s.PubOf("ci")+".jsonl")
	look := func(says string) { // while the room takes nothing of the loop's
		t.Helper()
		if err := os.Chmod(feed, 0o400); err != nil {
			t.Fatal(err)
		}
		was := l.List()[0].Ran
		os.WriteFile(news, []byte(says), 0o600)
		storetest.MustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "@ci check"})
		storetest.Eventually(t, "a run, and what came of it", func() bool {
			lp := l.List()[0]
			return lp.Ran > was && strings.HasPrefix(lp.Err, "Комната не берёт отчёт: ")
		})
	}
	look("Конвейер упал\n")
	os.Chmod(feed, 0o600)
	if got := nextText(t, sb); got != "Конвейер упал" { // no look asked for, no turn of the loop's come
		t.Fatalf("said %q", got)
	}
	storetest.Eventually(t, "the loop to be well again", func() bool { return l.List()[0].Err == "" })
	look("Тикет закрыт\n")
	down()
	l.Wait(5 * time.Second)
	if l, err = open(t, t.Context(), s, dir); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond) // tried again, and refused again
	os.Chmod(feed, 0o600)
	storetest.MustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "@ci check"})
	if got := nextText(t, sb); got != "Тикет закрыт" {
		t.Fatalf("after a restart said %q", got)
	}
	waitGone(t, l)
	if task := loopTask(t, s); task.State != "completed" || task.Text != "Тикет закрыт" {
		t.Fatalf("task %+v", task)
	}
}

// A loop's report that names an agent the human removed is said all the same: it is output, not a tag.
func TestLoopSaysTheNameOfARemovedAgent(t *testing.T) {
	dir := t.TempDir()
	s := storetest.Open(t, dir)
	s.Join("eva")
	_, room := s.Subscribe(store.Filter{Room: "r"}, 0)
	l, err := open(t, t.Context(), s, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Drop("eva"); err != nil {
		t.Fatal(err)
	}
	// echo of git's own: any platform's command that prints its argument
	if _, err := l.Start(Loop{Name: "ci", Room: "r", To: []string{"eva", "alice"}, Every: time.Hour, Cmd: []string{"git", "check-ref-format", "--branch", "@eva/look"}}); err != nil {
		t.Fatal(err)
	}
	for {
		if got := nextText(t, room); got == "@eva/look" {
			return
		}
	}
}

// A loop whose key a crash cut short, or a copy put back came without, speaks under a new one, as an agent does.
func TestLoopWithNoKeySpeaks(t *testing.T) {
	dir := t.TempDir()
	s := storetest.Open(t, dir)
	ctx, down := context.WithCancel(t.Context())
	l, state := startTestLoop(t, s, dir, ctx)
	storetest.Eventually(t, "the first run", func() bool { return l.List()[0].Ran > 0 })
	down()
	l.Wait(5 * time.Second)
	s.Close()
	if err := os.WriteFile(filepath.Join(dir, "keys", "ci.json"), []byte(`{"na`), 0o600); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(state, []byte("merged\n"), 0o600)
	s = storetest.Open(t, dir)
	_, sb := s.Subscribe(store.Filter{For: "alice"}, s.Pos())
	if _, err := open(t, t.Context(), s, dir); err != nil {
		t.Fatal(err)
	}
	storetest.MustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "@ci check"})
	if got := nextText(t, sb); got != "merged" {
		t.Fatalf("said %q", got)
	}
}

// "~ " with nothing after it (a command within it said nothing) is no news.
func TestLoopQuietAndEmptyIsNothing(t *testing.T) {
	dir := t.TempDir()
	s := storetest.Open(t, dir)
	_, sb := s.Subscribe(store.Filter{For: "alice"}, 0)
	l, state := startTestLoop(t, s, dir, t.Context())
	nextText(t, sb)
	os.WriteFile(state, []byte("~ \n"), 0o600)
	storetest.MustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "@ci check"})
	storetest.Eventually(t, "a run", func() bool { return l.List()[0].Idle == 1 })
	select {
	case v := <-sb.C:
		t.Fatalf("said %s", v.Body)
	default:
	}
}

// Why a run failed: its last word on stderr, or on stdout when it said none there.
func TestLoopErrorReason(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test command is sh")
	}
	l := &Loops{dir: t.TempDir(), runs: t.Context(), waitDelay: time.Second}
	for sh, want := range map[string]string{
		"echo out; echo why >&2; exit 1":   "why",
		"echo ok; echo 'FAIL 3/7'; exit 1": "FAIL 3/7",
		"exit 3":                           "exit status 3",
	} {
		if got, failed := l.exec(t.Context(), Loop{Name: "ci", Timeout: time.Minute, Cmd: []string{"sh", "-c", sh}}, false); got != want || !failed {
			t.Errorf("%s: %q %v", sh, got, failed)
		}
	}
}

// A stop said on another device before the loop's last run, brought here only
// after the daemon started again, stops the loop all the same.
func TestLoopHearsWhatAnotherDeviceBringsLate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test command is sh")
	}
	dir := t.TempDir()
	s, other := storetest.Open(t, dir), storetest.Open(t, t.TempDir()) // the same person's laptop
	s.AddDevice(other.OwnerKey())
	other.AddDevice(s.OwnerKey())
	ctx, down := context.WithCancel(t.Context())
	l, err := open(t, ctx, s, dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.Start(Loop{Name: "ci", Room: "r", Every: time.Hour, Cmd: []string{"true"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := other.Ingest(storetest.Lines(s), "peer"); err != nil {
		t.Fatal(err)
	}
	storetest.MustPost(t, other, "", "r", "msg", fold.MsgBody{Text: "@ci stop"})
	time.Sleep(5 * time.Millisecond) // the run that follows is dated after it
	storetest.MustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "@ci check"})
	storetest.Eventually(t, "a run after the stop was said", func() bool { return l.List()[0].Idle == 2 })
	down()
	l.Wait(5 * time.Second)
	if l, err = open(t, t.Context(), s, dir); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Ingest(storetest.Lines(other), "peer"); err != nil {
		t.Fatal(err)
	}
	waitGone(t, l)
}

// A guest let into the room by an invite does not stop the loop: a stop is the word of the loop's human and their
// agents. A guest's tag asks for a look, as anyone's does.
func TestLoopIsNotStoppedByAGuest(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test command is sh")
	}
	dir := t.TempDir()
	s := storetest.Open(t, dir)
	t.Setenv("CREW_OWNER", "bob")
	guest, err := store.Open(t.TempDir(), store.Trust{Hosts: map[string]string{"r": s.OwnerKey()}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { guest.Close() })
	l, err := open(t, t.Context(), s, dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.Start(Loop{Name: "ci", Room: "r", Every: time.Hour, Cmd: []string{"true"}}); err != nil {
		t.Fatal(err)
	}
	ga, _ := guest.Join("ga")
	if err := s.Admit("r", "bob", guest.OwnerKey(), "ga", ga); err != nil {
		t.Fatal(err)
	}
	if _, err := guest.Ingest(storetest.Lines(s), "peer"); err != nil {
		t.Fatal(err)
	}
	storetest.MustPost(t, guest, "ga", "r", "msg", fold.MsgBody{Text: "@ci stop"})
	if _, err := s.Ingest(storetest.Lines(guest), "peer"); err != nil {
		t.Fatal(err)
	}
	storetest.Eventually(t, "the look the guest's tag asked for, the loop still there", func() bool {
		lp := l.List()
		return len(lp) == 1 && lp[0].Idle == 2
	})
}

// What Start refuses: no command, a pace that would spin, a recipient nobody is, a name that runs already (two would
// run under it, and a stop end one). A daemon on its way down starts and stops none: the file it leaves is what the
// next one runs, whatever was answered.
func TestLoopStartAndStopRefuse(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test command is sh")
	}
	dir := t.TempDir()
	ctx, down := context.WithCancel(t.Context())
	l, err := open(t, ctx, storetest.Open(t, dir), dir)
	if err != nil {
		t.Fatal(err)
	}
	ok := Loop{Name: "w", Room: "r", Every: time.Hour, Cmd: []string{"true"}}
	if _, err := l.Start(ok); err != nil {
		t.Fatal(err)
	}
	for why, lp := range map[string]Loop{
		"a loop needs a command": {Name: "a", Room: "r", Every: time.Hour},
		"every is 10s at least":  {Name: "b", Room: "r", Every: time.Second, Cmd: []string{"true"}},
		"nobody":                 {Name: "c", Room: "r", Every: time.Hour, Cmd: []string{"true"}, To: []string{"nobody"}},
		"crew loop stop w first": ok,
	} {
		if _, err := l.Start(lp); err == nil || !strings.Contains(err.Error(), why) {
			t.Errorf("%s: %v", why, err)
		}
	}
	if lp := l.List(); len(lp) != 1 || lp[0].Name != "w" {
		t.Fatalf("the loops: %+v", lp)
	}
	down()
	if err := l.Stop("w", "alice"); err != errStopping {
		t.Errorf("a stop as the daemon goes down: %v", err)
	}
	if _, err := l.Start(Loop{Name: "late", Room: "r", Every: time.Hour, Cmd: []string{"true"}}); err != errStopping {
		t.Errorf("a start as the daemon goes down: %v", err)
	}
}

// A run that fails does not end the loop, whatever its error reads like: «not merged» has the word --until waits for.
func TestLoopUntilIsNotMetByAFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test command is sh")
	}
	dir := t.TempDir()
	l, err := open(t, t.Context(), storetest.Open(t, dir), dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.Start(Loop{Name: "ci", Room: "r", Every: time.Hour, Until: "merged", Cmd: []string{"sh", "-c", "echo not merged >&2; exit 1"}}); err != nil {
		t.Fatal(err)
	}
	storetest.Eventually(t, "the run that failed", func() bool { lp := l.List(); return len(lp) == 1 && lp[0].Idle == 1 })
	time.Sleep(quiet)
	if lp := l.List(); len(lp) != 1 {
		t.Fatalf("the loop ended on a failure: %+v", loopTask(t, l.s))
	}
}

// A loops.json that does not parse is kept beside it: the first loop started after would be written over it.
func TestLoopsFileThatDoesNotParseIsKept(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "loops.json")
	if err := os.WriteFile(file, []byte(`[{"name":"ci","cmd":["true"]},{"name":`), 0o600); err != nil {
		t.Fatal(err)
	}
	l, err := open(t, t.Context(), storetest.Open(t, dir), dir)
	if err == nil || !strings.Contains(err.Error(), ".bad") {
		t.Fatalf("opened: %v", err)
	}
	if _, err := l.Start(Loop{Name: "w", Room: "r", Every: time.Hour, Cmd: []string{"true"}}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(file + ".bad"); !strings.Contains(string(b), `"ci"`) {
		t.Fatalf("what the file held: %q", b)
	}
	if b, _ := os.ReadFile(file); !strings.Contains(string(b), `"w"`) || strings.Contains(string(b), `"ci"`) {
		t.Fatalf("the file after a start: %q", b)
	}
}

// A loop that loops.json holds with no command (the file edited by hand) is dropped, and said to be: run, it took the
// daemon down with it at every start.
func TestLoopWithNoCommandInTheFileIsDropped(t *testing.T) {
	dir := t.TempDir()
	ends := time.Now().Add(time.Hour).UnixMilli()
	b, _ := json.Marshal([]Loop{{Name: "none", Room: "r", Every: time.Hour, Ends: ends}, {Name: "w", Room: "r", Every: time.Hour, Ends: ends, Cmd: []string{"true"}}})
	if err := os.WriteFile(filepath.Join(dir, "loops.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	l, err := open(t, t.Context(), storetest.Open(t, dir), dir)
	if err != nil {
		t.Fatal(err)
	}
	if lp := l.List(); len(lp) != 1 || lp[0].Name != "w" {
		t.Fatalf("the loops: %+v", lp)
	}
	if told := strings.Join(platform.Alarms(), "\n"); !strings.Contains(told, "loop none is dropped") {
		t.Fatalf("told: %q", told)
	}
}

// A look asked for that the daemon's going down cut short is taken as it
// comes back, as one asked for: a watcher then asks what it otherwise asks
// less often.
func TestLoopTakesTheLookARestartCut(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test command is sh")
	}
	dir := t.TempDir()
	s := storetest.Open(t, dir)
	ctx, down := context.WithCancel(t.Context())
	l, err := open(t, ctx, s, dir)
	if err != nil {
		t.Fatal(err)
	}
	runs, gate := filepath.Join(t.TempDir(), "runs"), filepath.Join(t.TempDir(), "gate")
	ran := func(want string) func() bool {
		return func() bool { b, _ := os.ReadFile(runs); return string(b) == want }
	}
	cmd := "echo x$CREW_ASKED >> " + runs + "; until [ -e " + gate + " ]; do sleep 0.02; done; rm " + gate
	if _, err := l.Start(Loop{Name: "ci", Room: "r", Every: time.Hour, Cmd: []string{"sh", "-c", cmd}}); err != nil {
		t.Fatal(err)
	}
	storetest.Eventually(t, "the first run", ran("x\n"))
	storetest.MustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "@ci check"}) // said before that run ends
	os.WriteFile(gate, nil, 0o600)
	storetest.Eventually(t, "the look asked for", ran("x\nx1\n"))
	down()
	l.Wait(0) // the look is cut
	if _, err := open(t, t.Context(), s, dir); err != nil {
		t.Fatal(err)
	}
	storetest.Eventually(t, "the look again", ran("x\nx1\nx1\n"))
	os.WriteFile(gate, nil, 0o600) // and it ends
}

// A run cut by a restart is taken again, and a stop said after the cut is still
// heard: whether the loop had run before, or this was its first run.
func TestLoopCutByARestartHearsTheStop(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test command is sh")
	}
	dir := t.TempDir()
	s := storetest.Open(t, dir)
	ctx, down := context.WithCancel(t.Context())
	l, err := open(t, ctx, s, dir)
	if err != nil {
		t.Fatal(err)
	}
	runs := filepath.Join(t.TempDir(), "runs")
	ran := func(want string) func() bool {
		return func() bool {
			b, _ := os.ReadFile(runs)
			out := strings.Fields(string(b))
			slices.Sort(out)
			return strings.Join(out, " ") == want
		}
	}
	// "asked" ends its first run and hangs in the look asked for; "new" hangs in its first.
	cmd := "echo $CREW_AS$CREW_ASKED >> " + runs + "; [ $CREW_AS$CREW_ASKED = asked ] || sleep 600"
	for _, n := range []string{"asked", "new"} {
		if _, err := l.Start(Loop{Name: n, Room: "r", Every: time.Hour, Cmd: []string{"sh", "-c", cmd}}); err != nil {
			t.Fatal(err)
		}
	}
	storetest.Eventually(t, "the first runs", ran("asked new"))
	storetest.MustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "@asked check"})
	storetest.Eventually(t, "the look asked for", ran("asked asked1 new"))
	down()
	l.Wait(0)
	storetest.MustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "@asked stop"})
	storetest.MustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "@new stop"})
	if l, err = open(t, t.Context(), s, dir); err != nil {
		t.Fatal(err)
	}
	waitGone(t, l)
	if !ran("asked asked1 new")() {
		t.Fatal("a stopped loop ran again")
	}
}

// A loop whose turn came while the machine slept runs soon after it wakes: a
// timer's clock stood still meanwhile, the wall's did not.
func TestLoopRunsWhatFellDueInASleep(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test command is sh")
	}
	dir := t.TempDir()
	s := storetest.Open(t, dir)
	l, err := open(t, t.Context(), s, dir)
	if err != nil {
		t.Fatal(err)
	}
	var slept atomic.Int64
	l.nap, l.wall = 20*time.Millisecond, func() time.Time { return time.Now().Round(0).Add(time.Duration(slept.Load())) }
	if _, err := l.Start(Loop{Name: "ci", Room: "r", Every: time.Hour, Cmd: []string{"true"}}); err != nil {
		t.Fatal(err)
	}
	runs := func(n int) func() bool { return func() bool { return l.List()[0].Idle == n } }
	storetest.Eventually(t, "the first run", runs(1))
	time.Sleep(200 * time.Millisecond)
	if !runs(1)() {
		t.Fatal("run again before its turn")
	}
	slept.Store(int64(8 * time.Hour))
	storetest.Eventually(t, "the run due in the sleep", runs(2))
	time.Sleep(200 * time.Millisecond)
	if !runs(2)() {
		t.Fatal("run more than once for one sleep")
	}
}

// Loops overdue as the daemon starts (a night off) run one after another, not
// all in one second; one that is not due yet waits its own turn.
func TestLoopsOverdueAtTheStartRunInTurn(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	saved := []Loop{{Name: "due", Ran: now.UnixMilli()}, {Name: "a"}, {Name: "b"}, {Name: "c"}}
	for i := range saved {
		lp := &saved[i]
		lp.Room, lp.Every, lp.Ends, lp.Cmd = "r", time.Hour, now.Add(time.Hour).UnixMilli(), []string{"true"}
		lp.Ran = cmp.Or(lp.Ran, now.Add(-8*time.Hour).UnixMilli())
	}
	b, _ := json.Marshal(saved)
	os.WriteFile(filepath.Join(dir, "loops.json"), b, 0o600)
	ctx, down := context.WithCancel(t.Context())
	down() // no run: only what each waits
	l, err := open(t, ctx, storetest.Open(t, dir), dir)
	if err != nil {
		t.Fatal(err)
	}
	for i, n := range []string{"a", "b", "c"} {
		if got := l.m[n].wait; got != time.Duration(i)*apart {
			t.Errorf("%s waits %s", n, got)
		}
	}
	if got := l.m["due"].wait; got < 55*time.Minute || got > time.Hour {
		t.Errorf("the one not due waits %s", got)
	}
}

// A disk full as a loop starts lost it to the next restart: loops.json waited for the loop's next run.
func TestLoopsAreSavedOnceTheDiskTakesThem(t *testing.T) {
	dir := t.TempDir()
	l, _ := open(t, t.Context(), storetest.Open(t, t.TempDir()), dir)
	l.again = 20 * time.Millisecond
	bad := filepath.Join(dir, "loops.json")
	os.Mkdir(bad, 0o700) // a file does not take a folder's place
	if _, err := l.Start(Loop{Name: "ci", Room: "r", Every: time.Hour, Cmd: []string{"true"}}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	os.Remove(bad)
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if b, _ := os.ReadFile(bad); strings.Contains(string(b), `"ci"`) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the loop is not written down")
		}
	}
}
