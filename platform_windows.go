//go:build windows

package main

import (
	"os"
	"os/exec"
	"syscall"
)

const (
	errorSharingViolation  syscall.Errno = 32
	detachedProcess                      = 0x00000008
	createBreakawayFromJob               = 0x01000000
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

func openURL(u string) error {
	return exec.Command("rundll32", "url.dll,FileProtocolHandler", u).Run()
}

// quiet keeps a child of the detached daemon from opening a console window.
func quiet(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: 0x08000000, HideWindow: true} // CREATE_NO_WINDOW
}
