package agent

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A model name resolves to what the newest agent started under it ran on; a full id and an old start tell nothing.
func TestResolvedByNewestStart(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "proj", "sess", "subagents")
	os.MkdirAll(sub, 0o755)
	now := time.Now()
	put := func(id, model, ran string, age time.Duration) {
		os.WriteFile(filepath.Join(sub, "agent-"+id+".meta.json"), []byte(`{"description":"x","model":"`+model+`"}`), 0o600)
		os.WriteFile(filepath.Join(sub, "agent-"+id+".jsonl"), []byte(`{"type":"user","message":{"role":"user"}}`+"\n"+`{"type":"assistant","message":{"model":"<synthetic>"}}`+"\n"+`{"type":"assistant","message":{"model":"`+ran+`"}}`+"\n"), 0o600)
		at := now.Add(-age)
		os.Chtimes(filepath.Join(sub, "agent-"+id+".meta.json"), at, at)
	}
	put("a1", "opus", "claude-opus-5-1", 3*time.Hour)
	put("a2", "opus[1m]", "claude-opus-5-5", time.Hour) // newer: the harness was updated since
	put("a3", "fable", "claude-fable-5-1", time.Hour)
	put("a4", "claude-fable-5-2", "claude-fable-5-2", time.Minute) // an id is no name to resolve
	put("a5", "haiku", "claude-haiku-4-5", 30*24*time.Hour)        // too long ago to tell
	got := resolvedIn([]string{dir}, now)
	if len(got) != 2 || got["opus"] != "claude-opus-5-5" || got["fable"] != "claude-fable-5-1" {
		t.Fatalf("resolved: %v", got)
	}
}
