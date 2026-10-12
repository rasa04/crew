package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestBusyComesAndGoes(t *testing.T) {
	var b busyMap
	b.set("a", time.Minute)
	b.set("b", time.Minute)
	b.set("b", 0)
	b.set("c", -time.Second)
	got := b.list()
	if _, ok := got["a"]; !ok || len(got) != 1 {
		t.Fatalf("busy = %v, want only a", got)
	}
	b.until["a"] = time.Now().Add(-time.Second).UnixMilli()
	if got := b.list(); len(got) != 0 {
		t.Fatalf("expired busy still listed: %v", got)
	}
}

func TestLastContextReadsTheLastResponse(t *testing.T) {
	p := filepath.Join(t.TempDir(), "agent-x.jsonl")
	os.WriteFile(p, []byte(`{"type":"assistant","message":{"usage":{"input_tokens":5,"cache_creation_input_tokens":10,"cache_read_input_tokens":100}}}
{"type":"user","message":{"content":"next"}}
{"type":"assistant","message":{"usage":{"input_tokens":2,"cache_creation_input_tokens":300,"cache_read_input_tokens":120000}}}
{"type":"user","message":{"content":"tool result, no usage"}}
`), 0o600)
	if got := lastContext(p); got != 120302 {
		t.Fatalf("lastContext = %d, want 120302", got)
	}
	if got := lastContext(filepath.Join(t.TempDir(), "none.jsonl")); got != 0 {
		t.Fatalf("a missing transcript gave %d", got)
	}
}
