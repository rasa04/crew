package cli

// The daemon's start from a command: what a person new to Crew, or one whose
// daemon just went down, meets.

import (
	"os"
	"path/filepath"
	"testing"
)

// home: a data directory of its own that no daemon serves yet, stopped after.
func home(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "vs") // short: a unix socket's path is capped
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stdout(t, func() error { return stopCmd(dir) }); os.RemoveAll(dir) })
	t.Setenv("CREW_HOME", dir)
	t.Setenv("CREW_OWNER", "alice")
	t.Setenv("CREW_UI_ADDR", "127.0.0.1:0")
	t.Setenv("CREW_SHARE_ADDR", "127.0.0.1:0")
	return dir
}

// crew stop with no daemon up starts none, whose loops would run.
func TestStopStartsNoDaemon(t *testing.T) {
	dir := home(t)
	expect(t, "no daemon runs", "stop")
	if _, err := os.Stat(filepath.Join(dir, "keys")); err == nil {
		t.Fatal("a daemon was started to be stopped")
	}
}
