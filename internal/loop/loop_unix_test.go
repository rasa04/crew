//go:build !windows

package loop

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/store/storetest"
)

func TestLoopReportsPastAGrandchildHoldingStdout(t *testing.T) {
	dir := t.TempDir()
	s := storetest.Open(t, dir)
	l, err := open(t, t.Context(), s, dir)
	if err != nil {
		t.Fatal(err)
	}
	l.waitDelay = 100 * time.Millisecond
	pidFile := filepath.Join(t.TempDir(), "pid")
	t.Cleanup(func() {
		b, _ := os.ReadFile(pidFile)
		if pid, _ := strconv.Atoi(strings.TrimSpace(string(b))); pid > 0 {
			syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	if _, err := l.Start(Loop{Name: "bg", Room: "r", Every: time.Hour, Until: "^ok", Cmd: []string{"sh", "-c", "sleep 60 & echo $! > " + pidFile + "; echo ok"}}); err != nil {
		t.Fatal(err)
	}
	// The run ends WaitDelay after sh does, with sh's output.
	for deadline := time.Now().Add(15 * time.Second); len(l.List()) > 0; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the run never ended well")
		}
	}
	if task := loopTask(t, s); task.State != "completed" || task.Text != "ok" {
		t.Fatalf("task %+v", task)
	}
}

func TestLoopStopKillsGrandchildren(t *testing.T) {
	dir := t.TempDir()
	s := storetest.Open(t, dir)
	l, err := open(t, t.Context(), s, dir)
	if err != nil {
		t.Fatal(err)
	}
	pidFile := filepath.Join(t.TempDir(), "pid")
	if _, err := l.Start(Loop{Name: "slow", Room: "r", Every: time.Hour, Cmd: []string{"sh", "-c", "sleep 60 & echo $! > " + pidFile + "; wait"}}); err != nil {
		t.Fatal(err)
	}
	var pid int
	for deadline := time.Now().Add(20 * time.Second); pid == 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the command did not start")
		}
		b, _ := os.ReadFile(pidFile)
		pid, _ = strconv.Atoi(strings.TrimSpace(string(b)))
	}
	l.Stop("slow", "alice")
	waitGone(t, l)
	for deadline := time.Now().Add(20 * time.Second); syscall.Kill(pid, 0) == nil; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			syscall.Kill(pid, syscall.SIGKILL)
			t.Fatal("sleep outlived its loop")
		}
	}
}

// A daemon that stops while a run is under way lets it end and says its
// report: the watcher has kept what it saw, so the next run would have
// nothing to say and the change would go unsaid for good.
func TestLoopRunUnderWayWhenTheDaemonStopsIsSaid(t *testing.T) {
	dir := t.TempDir()
	s := storetest.Open(t, dir)
	ctx, stop := context.WithCancel(t.Context())
	l, err := open(t, ctx, s, dir)
	if err != nil {
		t.Fatal(err)
	}
	seen := filepath.Join(t.TempDir(), "seen")
	watcher := "[ -e " + seen + " ] && exit 0; touch " + seen + "; sleep 1; echo 'Аудит пройден'" // keeps what it saw, then says it
	if _, err := l.Start(Loop{Name: "w", Room: "r", Every: time.Hour, Cmd: []string{"sh", "-c", watcher}}); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(seen); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("never ran")
		}
	}
	stop()
	l.Wait(5 * time.Second)
	st, _ := s.RoomState("r", 100)
	for _, e := range st.Entries {
		var b fold.MsgBody
		if json.Unmarshal(e.Body, &b); e.From == "w" && b.Text == "Аудит пройден" {
			if lp := l.List(); len(lp) != 1 || lp[0].Last != "Аудит пройден" {
				t.Fatalf("the loop, for the next start: %+v", lp)
			}
			return
		}
	}
	t.Fatal("the report of the run under way went unsaid")
}

// A daemon that died left a loop's run at work: the next one waits for it to
// end, and does not take another process of that number for it.
func TestLoopWaitsForTheRunADeadDaemonLeft(t *testing.T) {
	left := exec.Command("sleep", "60")
	if err := left.Start(); err != nil {
		t.Fatal(err)
	}
	ended := make(chan struct{})
	go func() { left.Wait(); close(ended) }() // reaped, as init reaps it
	t.Cleanup(func() { left.Process.Kill(); <-ended })
	now := time.Now()
	loops := func(name string, pid int, began time.Time, timeout time.Duration) func() bool {
		dir := t.TempDir()
		ran := filepath.Join(dir, "ran")
		b, _ := json.Marshal([]Loop{{Name: name, Room: "r", Every: time.Hour, Timeout: timeout, Cmd: []string{"touch", ran},
			Ends: now.Add(time.Hour).UnixMilli(), Pid: pid, PidAt: began.UnixMilli()}})
		if err := os.WriteFile(filepath.Join(dir, "loops.json"), b, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := open(t, t.Context(), storetest.Open(t, dir), dir); err != nil {
			t.Fatal(err)
		}
		return func() bool { _, err := os.Stat(ran); return err == nil }
	}
	soon := func(ran func() bool, what string) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); !ran(); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal(what)
			}
		}
	}
	other := loops("other", left.Process.Pid, now.Add(-time.Minute), time.Hour)
	soon(other, "it waits for a process that is not its run")
	hung := loops("hung", left.Process.Pid, now, 2*time.Second) // that very run: the timeout alone ends the wait
	ran := loops("w", left.Process.Pid, now, time.Hour)
	time.Sleep(300 * time.Millisecond)
	if ran() || hung() {
		t.Fatal("ran beside the run left at work")
	}
	soon(hung, "it waits for a run past its timeout")
	left.Process.Kill()
	soon(ran, "never ran once the run it waited for ended")
}

// CREW_LAST is what a command that says a thing once goes by: a daemon killed with its report leaves it out, and the
// command says it again; one killed once the room had it does not, though loops.json lacks it.
func TestLoopTellsItsCommandWhetherItWasHeard(t *testing.T) {
	watcher := `said=$(cat "$CREW_STATE" 2>/dev/null)
[ -n "$said" ] && [ "$said" = "$CREW_LAST" ] && exit 0
echo 'Конвейер упал' | tee "$CREW_STATE"`
	for heard, want := range map[bool]int{false: 1, true: 1} {
		dir := t.TempDir()
		s := storetest.Open(t, dir)
		if _, err := s.JoinLoop("w"); err != nil {
			t.Fatal(err)
		}
		storetest.MustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "hi"})
		if heard {
			storetest.MustPost(t, s, "w", "r", "msg", fold.MsgBody{Text: "Конвейер упал"})
		}
		// As the killed daemon left it: the run on record, the command's own word that it said it.
		b, _ := json.Marshal([]Loop{{Name: "w", Room: "r", Every: time.Hour, Timeout: time.Hour, Last: "Конвейер идёт", Cmd: []string{"sh", "-c", watcher},
			Ends: time.Now().Add(time.Hour).UnixMilli(), Pid: 1, PidAt: 1}})
		if err := os.WriteFile(filepath.Join(dir, "loops.json"), b, 0o600); err != nil {
			t.Fatal(err)
		}
		os.MkdirAll(filepath.Join(dir, "watch"), 0o700)
		if err := os.WriteFile(StatePath(dir, "w"), []byte("Конвейер упал\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		l, err := open(t, t.Context(), s, dir)
		if err != nil {
			t.Fatal(err)
		}
		for range 2 {
			was := l.List()[0].Ran
			storetest.MustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "@w look"})
			storetest.Eventually(t, "a look", func() bool { return l.List()[0].Ran > was })
		}
		st, _ := s.RoomState("r", 100)
		n := 0
		for _, e := range st.Entries {
			if e.From == "w" && strings.Contains(string(e.Body), "Конвейер упал") {
				n++
			}
		}
		if n != want {
			t.Errorf("heard before the daemon was killed: %v; said %d times in all, want %d", heard, n, want)
		}
	}
}

// What a loop runs is on record while it runs: the next daemon looks for it there.
func TestLoopKeepsItsRunOnRecord(t *testing.T) {
	dir := t.TempDir()
	l, err := open(t, t.Context(), storetest.Open(t, dir), dir)
	if err != nil {
		t.Fatal(err)
	}
	pidFile, done := filepath.Join(dir, "pid"), filepath.Join(dir, "done")
	if _, err := l.Start(Loop{Name: "w", Room: "r", Every: time.Hour, Cmd: []string{"sh", "-c", "echo $$ > " + pidFile + "; while ! [ -e " + done + " ]; do sleep 0.05; done; echo ok"}}); err != nil {
		t.Fatal(err)
	}
	onRecord := func(want func(Loop) bool, what string) Loop {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			var kept []Loop
			b, _ := os.ReadFile(filepath.Join(dir, "loops.json"))
			if json.Unmarshal(b, &kept); len(kept) == 1 && want(kept[0]) {
				return kept[0]
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: %+v", what, kept)
			}
		}
	}
	lp := onRecord(func(lp Loop) bool { return lp.Pid > 0 }, "its run is not on record")
	b, _ := os.ReadFile(pidFile)
	if pid, _ := strconv.Atoi(strings.TrimSpace(string(b))); pid != 0 && pid != lp.Pid || !lp.leftRunning() {
		t.Fatalf("on record %+v, runs as %d", lp, pid)
	}
	if told := l.List(); told[0].Pid != 0 {
		t.Fatalf("told: %+v", told)
	}
	os.WriteFile(done, nil, 0o600)
	onRecord(func(lp Loop) bool { return lp.Last == "ok" && lp.Pid == 0 }, "its run ended, and it is on record still")
}
