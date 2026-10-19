//go:build !windows

package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestLoopReportsPastAGrandchildHoldingStdout(t *testing.T) {
	s := openTest(t, t.TempDir())
	l, err := startLoops(t.Context(), s)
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
	s := openTest(t, t.TempDir())
	l, err := startLoops(t.Context(), s)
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
