//go:build !windows

package platform

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// OnOrphan calls fn once the process that started this one is gone: the
// session a watcher prints to died, and nothing reads it any more. Started
// by init or launchd, it never fires.
func OnOrphan(fn func()) {
	ppid := os.Getppid()
	go func() {
		for os.Getppid() == ppid {
			time.Sleep(2 * time.Second)
		}
		fn()
	}()
}

// ParentOf: process pid's parent and its command name, as ps tells them; the
// name whole, spaces and all ("…/Application Support/…").
func ParentOf(pid int) (int, string, bool) {
	out, err := exec.Command("ps", "-o", "ppid=,comm=", "-p", strconv.Itoa(pid)).Output()
	n, name, _ := strings.Cut(strings.TrimSpace(string(out)), " ")
	name = strings.TrimSpace(name)
	if err != nil || name == "" {
		return 0, "", false
	}
	ppid, err := strconv.Atoi(n)
	return ppid, name, err == nil
}

// StartedAt: when process pid started, to the second; false when none runs.
func StartedAt(pid int) (time.Time, bool) {
	cmd := exec.Command("ps", "-o", "lstart=", "-p", strconv.Itoa(pid))
	cmd.Env = append(os.Environ(), "LC_ALL=C") // its months in English
	out, err := cmd.Output()
	if err != nil {
		return time.Time{}, false
	}
	at, err := time.ParseInLocation(time.ANSIC, strings.TrimSpace(string(out)), time.Local)
	return at, err == nil
}

// OnExit calls fn once process pid is gone.
func OnExit(pid int, fn func()) {
	go func() {
		for syscall.Kill(pid, 0) != syscall.ESRCH {
			time.Sleep(2 * time.Second)
		}
		fn()
	}()
}

// LockFile takes an exclusive lock that lives as long as the returned file.
func LockFile(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if err == syscall.EWOULDBLOCK {
			return nil, ErrLocked
		}
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	return f, nil
}

// LockWait blocks until the lock is free and takes it.
func LockWait(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// StartDetached runs exe in its own session, from dir, with output to out,
// so it outlives the caller; the channel tells how it ended, if it does so
// before the caller.
func StartDetached(exe string, args []string, dir string, out *os.File) (<-chan error, error) {
	cmd := exec.Command(exe, args...)
	cmd.Dir, cmd.Stdout, cmd.Stderr = dir, out, out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return started(cmd, cmd.Start())
}

// Replace puts from in place of to.
func Replace(from, to string) error { return os.Rename(from, to) }

// Flush hands what was written to f to the disk without the drive's own
// flush (F_FULLFSYNC on macOS, which (*os.File).Sync does): the next full
// sync of any file makes it durable too.
func Flush(f *os.File) error { return syscall.Fsync(int(f.Fd())) }

// BatchFile: only Windows runs a command through cmd.exe unasked.
func BatchFile(string) bool { return false }

func OpenURL(u string) error {
	opener := "xdg-open"
	if runtime.GOOS == "darwin" {
		opener = "open"
	}
	return exec.Command(opener, u).Run()
}

// Child puts a loop's command in its own process group, so a timeout or a
// stop kills what it started too (sh -c spawns grandchildren).
func Child(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
}
