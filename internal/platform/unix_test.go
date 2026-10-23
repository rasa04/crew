//go:build !windows

package platform

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestOnOrphanFiresWhenTheParentDies(t *testing.T) {
	if done := os.Getenv("CREW_TEST_ORPHAN"); done != "" {
		OnOrphan(func() { os.WriteFile(done, nil, 0o600); os.Exit(0) })
		time.Sleep(time.Minute)
		os.Exit(1)
	}
	done := filepath.Join(t.TempDir(), "done")
	sh := exec.Command("sh", "-c", `"$0" -test.run='^TestOnOrphanFiresWhenTheParentDies$' & sleep 2`, os.Args[0])
	sh.Env = append(os.Environ(), "CREW_TEST_ORPHAN="+done)
	if err := sh.Run(); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if _, err := os.Stat(done); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the watcher outlived its parent")
		}
	}
}

func TestOnExitFiresWhenTheProcessEnds(t *testing.T) {
	t.Parallel()
	cmd := exec.Command("sleep", "0.1")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go cmd.Wait() // reaped, as the session's own parent reaps it
	gone := make(chan struct{})
	OnExit(cmd.Process.Pid, func() { close(gone) })
	select {
	case <-gone:
	case <-time.After(10 * time.Second):
		t.Fatal("never heard the process end")
	}
}

func TestParentOf(t *testing.T) {
	ppid, name, ok := ParentOf(os.Getpid())
	if !ok || ppid != os.Getppid() || name == "" {
		t.Fatalf("ParentOf(self) = %d %q %v, want %d", ppid, name, ok, os.Getppid())
	}
}
