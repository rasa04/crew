//go:build !windows

package platform

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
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

// What StartDetached starts leads a session of its own: left in the caller's, the daemon a command started would go
// with that terminal, closed or at its Ctrl-C.
func TestStartDetachedLeavesTheCallersSession(t *testing.T) {
	out, err := os.Create(filepath.Join(t.TempDir(), "out"))
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	ended, err := StartDetached("sh", []string{"-c", "ps -o pid=,pgid= -p $$"}, t.TempDir(), out)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-ended; err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(out.Name())
	if f := strings.Fields(string(b)); len(f) != 2 || f[0] != f[1] {
		t.Errorf("its pid and its group's: %q", b)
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

// A disk that takes no locks is said so: no other daemon holds it.
func TestLockFileTellsHeldFromUnsupported(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	f, err := LockFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := LockFile(path); !errors.Is(err, ErrLocked) {
		t.Fatalf("a held lock: %v", err)
	}
	f.Close()
	pipe := filepath.Join(t.TempDir(), "pipe") // macOS locks no pipe; Linux does
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Fatal(err)
	}
	if f, err := LockFile(pipe); errors.Is(err, ErrLocked) {
		t.Fatalf("no lock to take, told as held: %v", err)
	} else if err == nil {
		f.Close()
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

// A machine that moved to another time zone: the process goes on in the new one.
func TestZoneFollowsTheMachine(t *testing.T) {
	was, file := time.Local, zoneFile
	t.Cleanup(func() { time.Local, zoneFile = was, file })
	t.Setenv("TZ", "") // put back after the test
	os.Unsetenv("TZ")
	time.Local = time.UTC
	zoneFile = filepath.Join(t.TempDir(), "localtime")
	Zone() // no such file: the zone it had
	for _, to := range []struct{ zone, noon string }{{"Asia/Tashkent", "17:00"}, {"Asia/Tokyo", "21:00"}} {
		data, err := os.ReadFile("/usr/share/zoneinfo/" + to.zone)
		if err != nil {
			t.Skip(err)
		}
		if err := os.WriteFile(zoneFile, data, 0o600); err != nil {
			t.Fatal(err)
		}
		Zone()
		if got := time.UnixMilli(1766577600000).Format("15:04"); got != to.noon {
			t.Errorf("noon in Greenwich is %s in %s, want %s", got, to.zone, to.noon)
		}
	}
	t.Setenv("TZ", "UTC")
	time.Local = time.UTC
	if Zone(); time.Local != time.UTC {
		t.Error("TZ says the zone, and the machine's was taken")
	}
}
