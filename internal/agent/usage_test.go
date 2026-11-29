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
	var c usageDay
	d := c.count([]string{dir, dir}, now)
	if d.Read != 1900 || d.Write != 100 || d.Fresh != 10 {
		t.Fatalf("read %d write %d fresh %d", d.Read, d.Write, d.Fresh)
	}
	if want := 1900.0 / 2010; d.Hit != want {
		t.Fatalf("hit %v, want %v", d.Hit, want)
	}

	// The next count reads only what was added: a reply still being written
	// waits to be whole, and what was counted is not counted again.
	main := filepath.Join(dir, "p", "s.jsonl")
	add := func(text string) {
		f, _ := os.OpenFile(main, os.O_APPEND|os.O_WRONLY, 0)
		f.WriteString(text)
		f.Close()
	}
	whole := line(now, "c", 5, 0, 95)
	add(line(now, "a", 10, 100, 900) + whole[:len(whole)-20])
	if d = c.count([]string{dir}, now); d.Read != 1900 || d.Fresh != 10 {
		t.Fatalf("half a line counted: read %d fresh %d", d.Read, d.Fresh)
	}
	add(whole[len(whole)-20:])
	if d = c.count([]string{dir}, now); d.Read != 1995 || d.Fresh != 15 || d.Write != 100 {
		t.Fatalf("the line made whole: read %d write %d fresh %d", d.Read, d.Write, d.Fresh)
	}
	// Tomorrow starts from nothing.
	if d = c.count([]string{dir}, now.Add(24*time.Hour)); d.Read != 0 || d.Hit != 0 {
		t.Fatalf("the next day: %+v", d)
	}
}
