package platform

import (
	"errors"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime/debug"
)

// Version: the module's as go install stamps it, or the commit a local build
// was made from.
func Version() string {
	if bi, ok := debug.ReadBuildInfo(); ok {
		return bi.Main.Version
	}
	return "devel"
}

// Getenv reads CREW_<k>.
func Getenv(k string) string { return os.Getenv("CREW_" + k) }

// Home: Crew's folder, whole: the daemon runs in it, where a relative path
// would name another one inside.
func Home() string {
	d := Getenv("HOME")
	if d == "" {
		h, _ := os.UserHomeDir()
		d = filepath.Join(h, ".crew")
	}
	if abs, err := filepath.Abs(d); err == nil {
		return abs
	}
	return d
}

// Homed gives HOME to a program started without one, by a service manager or `env -i`, as the system knows it: Crew in
// such a script began anew, with a key of its own, in the folder the script ran in.
func Homed() error {
	if _, err := os.UserHomeDir(); err == nil {
		return nil
	}
	if u, err := user.Current(); err == nil && u.HomeDir != "" {
		return os.Setenv("HOME", u.HomeDir)
	}
	if Getenv("HOME") == "" {
		return errors.New("no home folder is known here: set HOME, or CREW_HOME to Crew's own")
	}
	return nil
}

func started(cmd *exec.Cmd, err error) (<-chan error, error) {
	if err != nil {
		return nil, err
	}
	ended := make(chan error, 1)
	go func() { ended <- cmd.Wait() }()
	return ended, nil
}
