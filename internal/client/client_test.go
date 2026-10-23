package client

import "testing"

// A watch from a Monitor runs under shells: its session is the process past them.
func TestSessionPIDSkipsShells(t *testing.T) {
	tree := map[int]struct {
		ppid int
		name string
	}{40: {30, "/bin/zsh"}, 30: {20, "-zsh"}, 20: {10, "claude"}, 10: {1, "launchd"}}
	parent := func(pid int) (int, string, bool) { p, ok := tree[pid]; return p.ppid, p.name, ok }
	if got := SessionPID(40, parent); got != 20 {
		t.Fatalf("session %d, want 20: the shells are skipped, claude is not", got)
	}
	if got := SessionPID(20, parent); got != 20 {
		t.Fatalf("session %d, want 20: no shell between", got)
	}
	if got := SessionPID(99, parent); got != 99 {
		t.Fatalf("session %d, want 99: an unknown parent stays as given", got)
	}
}
