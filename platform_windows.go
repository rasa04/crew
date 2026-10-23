//go:build windows

package main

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

// lockFile opens the lock file with no sharing: a second open fails while
// this handle lives.
func lockFile(path string) (*os.File, error) {
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := syscall.CreateFile(p, syscall.GENERIC_READ|syscall.GENERIC_WRITE, 0, nil,
		syscall.OPEN_ALWAYS, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if err == errorSharingViolation {
		return nil, errLocked
	}
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(h), path), nil
}

// lockWait takes the lock once its holder lets go.
func lockWait(path string) (*os.File, error) {
	for {
		f, err := lockFile(path)
		if !errors.Is(err, errLocked) {
			return f, err
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// startDetached runs exe without a console and, where the caller's job allows
// it, outside the job, so closing the caller (an ssh session, an agent) does
// not kill it.
func startDetached(exe string, args []string, dir string, out *os.File) error {
	flags := uint32(syscall.CREATE_NEW_PROCESS_GROUP | detachedProcess)
	var err error
	for _, f := range []uint32{flags | createBreakawayFromJob, flags} {
		cmd := exec.Command(exe, args...)
		cmd.Dir, cmd.Stdout, cmd.Stderr = dir, out, out
		cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: f, HideWindow: true}
		if err = cmd.Start(); err == nil {
			return cmd.Process.Release()
		}
	}
	return err
}

// flush makes what was written to f durable.
func flush(f *os.File) error { return f.Sync() }

// replace puts from in place of to. A reader holding to open (Go opens files
// without delete sharing) makes the rename fail until it lets go: a moment.
func replace(from, to string) error {
	err := os.Rename(from, to)
	for i := 0; err != nil && i < 20; i++ {
		time.Sleep(10 * time.Millisecond)
		err = os.Rename(from, to)
	}
	return err
}

// batchFile: name runs as a .bat or .cmd, under cmd.exe, which reads its
// command line again by rules of its own: no quoting Go does keeps a quote,
// & or % in an argument from running as a command there.
func batchFile(name string) bool {
	p, err := exec.LookPath(name)
	ext := strings.ToLower(filepath.Ext(p))
	return err == nil && (ext == ".bat" || ext == ".cmd")
}

func openURL(u string) error {
	return exec.Command("rundll32", "url.dll,FileProtocolHandler", u).Run()
}

// child keeps a loop's command from opening a console window (the daemon has
// none), and makes a timeout or a stop kill its whole tree (cmd /c spawns
// grandchildren).
func child(cmd *exec.Cmd) {
	cmd.SysProcAttr = noWindow()
	cmd.Cancel = func() error {
		kill := exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid))
		kill.SysProcAttr = noWindow()
		return kill.Run()
	}
}

// onOrphan calls fn once the process that started this one exits: the
// session a watcher prints to died, and nothing reads it any more.
func onOrphan(fn func()) { onExit(os.Getppid(), fn) }

// onExit calls fn once process pid is gone, at once when it already is.
func onExit(pid int, fn func()) {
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

func noWindow() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{CreationFlags: createNoWindow, HideWindow: true}
}

// parentOf: on Windows the watch takes its parent as the session; Git Bash
// gives $PPID as 1 anyway (heldElsewhere).
func parentOf(int) (int, string, bool) { return 0, "", false }
