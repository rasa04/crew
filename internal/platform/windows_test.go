//go:build windows

package platform

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// A batch file takes no event text: cmd.exe would run a quote, & or % in it.
func TestBatchFileIsTold(t *testing.T) {
	q := filepath.Join(t.TempDir(), "q.cmd")
	if err := os.WriteFile(q, []byte("@echo %*\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !BatchFile(q) || BatchFile(os.Args[0]) {
		t.Fatalf("q.cmd: %v, the test's .exe: %v", BatchFile(q), BatchFile(os.Args[0]))
	}
}

// A process gone before anyone watches it is gone: crew on --pid of a
// session that already ended ends too.
func TestOnExitOfAProcessAlreadyGone(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	gone := make(chan struct{})
	OnExit(cmd.Process.Pid, func() { close(gone) })
	select {
	case <-gone:
	case <-time.After(20 * time.Second):
		t.Fatal("never heard a process that was already gone")
	}
}

// A file a reader holds open is replaced once it lets go, not refused.
func TestWriteFileWaitsOutAReader(t *testing.T) {
	p := filepath.Join(t.TempDir(), "people.json")
	if err := os.WriteFile(p, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	go func() { time.Sleep(50 * time.Millisecond); f.Close() }()
	if err := WriteFile(p, []byte(`{"a":1}`)); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(p); string(b) != `{"a":1}` {
		t.Fatalf("%s", b)
	}
}
