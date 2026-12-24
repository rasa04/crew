//go:build windows

package platform

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	errorSharingViolation  syscall.Errno = 32
	errorInvalidParameter  syscall.Errno = 87 // OpenProcess of a pid no process has
	detachedProcess                      = 0x00000008
	createBreakawayFromJob               = 0x01000000
	createNoWindow                       = 0x08000000
)

// LockFile opens the lock file with no sharing: a second open fails while
// this handle lives.
func LockFile(path string) (*os.File, error) {
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := syscall.CreateFile(p, syscall.GENERIC_READ|syscall.GENERIC_WRITE, 0, nil,
		syscall.OPEN_ALWAYS, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if err == errorSharingViolation {
		return nil, ErrLocked
	}
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(h), path), nil
}

// LockWait takes the lock once its holder lets go.
func LockWait(path string) (*os.File, error) {
	for {
		f, err := LockFile(path)
		if !errors.Is(err, ErrLocked) {
			return f, err
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// StartDetached runs exe without a console and, where the caller's job allows
// it, outside the job, so closing the caller (an ssh session, an agent) does
// not kill it; the channel tells how it ended, if it does so before the
// caller.
func StartDetached(exe string, args []string, dir string, out *os.File) (<-chan error, error) {
	flags := uint32(syscall.CREATE_NEW_PROCESS_GROUP | detachedProcess)
	var err error
	for _, f := range []uint32{flags | createBreakawayFromJob, flags} {
		cmd := exec.Command(exe, args...)
		cmd.Dir, cmd.Stdout, cmd.Stderr = dir, out, out
		cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: f, HideWindow: true}
		if err = cmd.Start(); err == nil {
			return started(cmd, nil)
		}
	}
	return nil, err
}

// Flush makes what was written to f durable.
func Flush(f *os.File) error { return f.Sync() }

// Replace puts from in place of to. A reader holding to open (Go opens files
// without delete sharing) makes the rename fail until it lets go: a moment.
func Replace(from, to string) error {
	err := os.Rename(from, to)
	for i := 0; err != nil && i < 20; i++ {
		time.Sleep(10 * time.Millisecond)
		err = os.Rename(from, to)
	}
	return err
}

// BatchFile: name runs as a .bat or .cmd, under cmd.exe, which reads its
// command line again by rules of its own: no quoting Go does keeps a quote,
// & or % in an argument from running as a command there.
func BatchFile(name string) bool {
	p, err := exec.LookPath(name)
	ext := strings.ToLower(filepath.Ext(p))
	return err == nil && (ext == ".bat" || ext == ".cmd")
}

func OpenURL(u string) error {
	return exec.Command("rundll32", "url.dll,FileProtocolHandler", u).Run()
}

// Child keeps a loop's command from opening a console window (the daemon has
// none), and makes a timeout or a stop kill its whole tree (cmd /c spawns
// grandchildren).
func Child(cmd *exec.Cmd) {
	cmd.SysProcAttr = noWindow()
	cmd.Cancel = func() error {
		kill := exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid))
		kill.SysProcAttr = noWindow()
		return kill.Run()
	}
}

// OnOrphan calls fn once the process that started this one exits: the
// session a watcher prints to died, and nothing reads it any more.
func OnOrphan(fn func()) { OnExit(os.Getppid(), fn) }

// OnExit calls fn once process pid is gone, at once when it already is.
func OnExit(pid int, fn func()) {
	h, err := syscall.OpenProcess(syscall.SYNCHRONIZE, false, uint32(pid))
	if err == errorInvalidParameter {
		go fn()
		return
	}
	if err != nil {
		return // out of reach (another user's): keep going
	}
	go func() {
		defer syscall.CloseHandle(h)
		syscall.WaitForSingleObject(h, syscall.INFINITE)
		fn()
	}()
}

// StartedAt: when process pid started; false when none runs.
func StartedAt(pid int) (time.Time, bool) {
	const queryLimitedInformation = 0x1000
	h, err := syscall.OpenProcess(queryLimitedInformation|syscall.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return time.Time{}, false
	}
	defer syscall.CloseHandle(h)
	if on, _ := syscall.WaitForSingleObject(h, 0); on != syscall.WAIT_TIMEOUT {
		return time.Time{}, false // ended, a handle somewhere still keeps it
	}
	var began, ended, kernel, user syscall.Filetime
	if syscall.GetProcessTimes(h, &began, &ended, &kernel, &user) != nil {
		return time.Time{}, false
	}
	return time.Unix(0, began.Nanoseconds()), true
}

func noWindow() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{CreationFlags: createNoWindow, HideWindow: true}
}

// ParentOf: on Windows the watch takes its parent as the session; Git Bash
// gives $PPID as 1 anyway (heldElsewhere).
func ParentOf(int) (int, string, bool) { return 0, "", false }

// Zone: Go asks Windows for the zone in a way of its own, once; a move is seen at the next start.
func Zone() {}
