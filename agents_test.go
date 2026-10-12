package main

import "testing"

func TestAgentPrefs(t *testing.T) {
	dir := t.TempDir()
	if p := loadAgentPrefs(dir); p != (agentPrefs{"claude-opus-5-5", "high"}) {
		t.Fatalf("default = %+v", p)
	}
	if _, err := saveAgentPrefs(dir, agentPrefs{Model: "gpt"}); err == nil {
		t.Fatal("an unknown model was taken")
	}
	if _, err := saveAgentPrefs(dir, agentPrefs{Model: "claude-haiku-5-5"}); err != nil {
		t.Fatal(err)
	}
	if _, err := saveAgentPrefs(dir, agentPrefs{Effort: "xhigh"}); err != nil {
		t.Fatal(err)
	}
	if p := loadAgentPrefs(dir); p != (agentPrefs{"claude-haiku-5-5", "xhigh"}) {
		t.Fatalf("after two saves = %+v", p)
	}
}
