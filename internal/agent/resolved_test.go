package agent

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// A model name resolves to what the newest agent started under it ran on; a full id and an old start tell nothing.
func TestResolvedByNewestStart(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "proj", "sess", "subagents")
	os.MkdirAll(sub, 0o755)
	now := time.Now()
	first := ""
	put := func(id, model, ran string, age time.Duration) {
		os.WriteFile(filepath.Join(sub, "agent-"+id+".meta.json"), []byte(`{"description":"x","model":"`+model+`"}`), 0o600)
		os.WriteFile(filepath.Join(sub, "agent-"+id+".jsonl"), []byte(`{"type":"user","message":{"role":"user"}}`+"\n"+`{"type":"assistant","message":{"model":"<synthetic>"}}`+"\n"+first+`{"type":"assistant","message":{"model":"`+ran+`"}}`+"\n"), 0o600)
		at := now.Add(-age)
		os.Chtimes(filepath.Join(sub, "agent-"+id+".meta.json"), at, at)
	}
	put("a1", "opus", "claude-opus-5-1", 3*time.Hour)
	put("a2", "opus[1m]", "claude-opus-5-5", time.Hour) // newer: the harness was updated since
	first = `{"type":"assistant","message":{"model":"claude-opus-5-5"}}` + "\n"
	put("a6", "opus", "claude-opus-5-6", time.Minute) // started before the update, resumed after it: the last reply tells
	first = ""
	put("a3", "fable", "claude-fable-5-1", time.Hour)
	put("a4", "claude-fable-5-2", "claude-fable-5-2", time.Minute) // an id is no name to resolve
	put("a5", "haiku", "claude-haiku-4-5", 30*24*time.Hour)        // too long ago to tell
	// A session run on a model of late: its id is seen, though no agent was started under it.
	os.WriteFile(filepath.Join(dir, "proj", "sess.jsonl"), []byte(`{"type":"assistant","message":{"model":"claude-sonnet-5-5","usage":{}}}`+"\n"), 0o600)
	half := filepath.Join(sub, "agent-a7.meta.json") // Claude Code is writing it: its file stays where it is
	os.WriteFile(half, []byte(`{"descr`), 0o600)
	got, seen := modelsIn([]string{dir}, now)
	if _, err := os.Stat(half); err != nil {
		t.Fatalf("the harness's file was moved: %v", err)
	}
	if len(got) != 2 || got["opus"] != "claude-opus-5-6" || got["fable"] != "claude-fable-5-1" {
		t.Fatalf("resolved: %v", got)
	}
	if want := []string{"claude-fable-5-1", "claude-fable-5-2", "claude-opus-5-6", "claude-sonnet-5-5"}; !slices.Equal(seen, want) {
		t.Fatalf("seen: %v, want %v", seen, want)
	}
}
