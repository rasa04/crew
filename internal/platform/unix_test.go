//go:build !windows

package platform

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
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
	if os.Getenv("CREW_TEST_SLEEP") != "" {
		time.Sleep(5 * time.Second)
		os.Exit(0)
	}
	ppid, name, ok := ParentOf(os.Getpid())
	if !ok || ppid != os.Getppid() || name == "" {
		t.Fatalf("ParentOf(self) = %d %q %v, want %d", ppid, name, ok, os.Getppid())
	}
	// A command in a folder with a space keeps its whole name (macOS gives the path): this test, copied there.
	dir := filepath.Join(t.TempDir(), "Application Support")
	os.Mkdir(dir, 0o700)
	b, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(dir, "platform.test")
	if err := os.WriteFile(exe, b, 0o700); err != nil {
		t.Fatal(err)
	}
	p := exec.Command(exe, "-test.run=^TestParentOf$")
	p.Env = append(os.Environ(), "CREW_TEST_SLEEP=1")
	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	defer p.Process.Kill()
	time.Sleep(200 * time.Millisecond)
	if _, name, ok := ParentOf(p.Process.Pid); !ok || !strings.HasSuffix(name, "platform.test") || runtime.GOOS == "darwin" && !strings.Contains(name, "Application Support/") {
		t.Fatalf("ParentOf of a command under a space: %q %v", name, ok)
	}
}
