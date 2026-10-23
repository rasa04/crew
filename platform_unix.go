//go:build !windows

package main

import (
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// onOrphan calls fn once the process that started this one is gone: the
// session a watcher prints to died, and nothing reads it any more. Started
// by init or launchd, it never fires.
func onOrphan(fn func()) {
	ppid := os.Getppid()
	go func() {
		for os.Getppid() == ppid {
			time.Sleep(2 * time.Second)
		}
		fn()
	}()
}

// parentOf: process pid's parent and its command name, as ps tells them.
func parentOf(pid int) (int, string, bool) {
	out, err := exec.Command("ps", "-o", "ppid=,comm=", "-p", strconv.Itoa(pid)).Output()
	f := strings.Fields(string(out))
	if err != nil || len(f) < 2 {
		return 0, "", false
	}
	ppid, err := strconv.Atoi(f[0])
	return ppid, f[1], err == nil
}

// onExit calls fn once process pid is gone.
func onExit(pid int, fn func()) {
	go func() {
		for syscall.Kill(pid, 0) != syscall.ESRCH {
			time.Sleep(2 * time.Second)
		}
		fn()
	}()
}

// lockFile takes an exclusive lock that lives as long as the returned file.
func lockFile(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, errLocked
	}
	return f, nil
}

// lockWait blocks until the lock is free and takes it.
func lockWait(path string) (*os.File, error) {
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

// startDetached runs exe in its own session, from dir, with output to out,
// so it outlives the caller.
func startDetached(exe string, args []string, dir string, out *os.File) error {
	cmd := exec.Command(exe, args...)
	cmd.Dir, cmd.Stdout, cmd.Stderr = dir, out, out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

// replace puts from in place of to.
func replace(from, to string) error { return os.Rename(from, to) }

// flush hands what was written to f to the disk without the drive's own
// flush (F_FULLFSYNC on macOS, which (*os.File).Sync does): the next full
// sync of any file makes it durable too.
func flush(f *os.File) error { return syscall.Fsync(int(f.Fd())) }

// batchFile: only Windows runs a command through cmd.exe unasked.
func batchFile(string) bool { return false }

func openURL(u string) error {
	opener := "xdg-open"
	if runtime.GOOS == "darwin" {
		opener = "open"
	}
	return exec.Command(opener, u).Run()
}

// child puts a loop's command in its own process group, so a timeout or a
// stop kills what it started too (sh -c spawns grandchildren).
func child(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
}
