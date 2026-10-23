package agent

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func TestCountUsage(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	ts := func(at time.Time) string { return at.UTC().Format(time.RFC3339) }
	line := func(at time.Time, id string, in, write, read int) string {
		return `{"type":"assistant","timestamp":"` + ts(at) + `","requestId":"r` + id + `","message":{"id":"` + id +
			`","usage":{"input_tokens":` + strconv.Itoa(in) + `,"cache_creation_input_tokens":` + strconv.Itoa(write) + `,"cache_read_input_tokens":` + strconv.Itoa(read) + `}}}` + "\n"
	}
	sub := filepath.Join(dir, "p", "s", "subagents")
	os.MkdirAll(sub, 0o700)
	os.WriteFile(filepath.Join(dir, "p", "s.jsonl"),
		[]byte(line(now, "a", 10, 100, 900)+line(now, "a", 10, 100, 900)+ // one reply, two blocks
			`{"type":"user","message":{"content":"no usage here"}}`+"\n"+
			line(now.Add(-48*time.Hour), "old", 0, 1000, 0)), 0o600) // yesterday's
	os.WriteFile(filepath.Join(sub, "agent-1.jsonl"), []byte(line(now, "b", 0, 0, 1000)), 0o600)
	d := countUsage([]string{dir, dir}, now)
	if d.Read != 1900 || d.Write != 100 || d.Fresh != 10 {
		t.Fatalf("read %d write %d fresh %d", d.Read, d.Write, d.Fresh)
	}
	if want := 1900.0 / 2010; d.Hit != want {
		t.Fatalf("hit %v, want %v", d.Hit, want)
	}
}
