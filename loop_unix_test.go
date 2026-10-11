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
