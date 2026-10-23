//go:build !windows

package main

import (
	"context"
	"encoding/json"
	"os"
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
	l, err := startLoops(t.Context(), s, dir)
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
	l, err := startLoops(t.Context(), s, dir)
	if err != nil {
		t.Fatal(err)
	}
	pidFile := filepath.Join(t.TempDir(), "pid")
	if _, err := l.Start(Loop{Name: "slow", Room: "r", Every: time.Hour, Cmd: []string{"sh", "-c", "sleep 60 & echo $! > " + pidFile + "; wait"}}); err != nil {
		t.Fatal(err)
	}
	var pid int
	for deadline := time.Now().Add(5 * time.Second); pid == 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the command did not start")
		}
		b, _ := os.ReadFile(pidFile)
		pid, _ = strconv.Atoi(strings.TrimSpace(string(b)))
	}
	l.Stop("slow", "alice")
	waitGone(t, l)
	for deadline := time.Now().Add(5 * time.Second); syscall.Kill(pid, 0) == nil; time.Sleep(20 * time.Millisecond) {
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
	l, err := startLoops(ctx, s, dir)
	if err != nil {
		t.Fatal(err)
	}
	seen := filepath.Join(t.TempDir(), "seen")
	watcher := "[ -e " + seen + " ] && exit 0; touch " + seen + "; sleep 1; echo 'Аудит пройден'" // keeps what it saw, then says it
	if _, err := l.Start(Loop{Name: "w", Room: "r", Every: time.Hour, Cmd: []string{"sh", "-c", watcher}}); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(seen); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("never ran")
		}
	}
	stop()
	l.wait(5 * time.Second)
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
