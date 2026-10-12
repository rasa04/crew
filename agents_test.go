package main

import "testing"

func TestAgentPrefs(t *testing.T) {
	dir := t.TempDir()
	if p := loadAgentPrefs(dir); p != (agentPrefs{"opus", "high"}) {
		t.Fatalf("default = %+v", p)
	}
	if _, err := saveAgentPrefs(dir, agentPrefs{Model: "gpt"}); err == nil {
		t.Fatal("an unknown model was taken")
	}
	if _, err := saveAgentPrefs(dir, agentPrefs{Model: "haiku"}); err != nil {
		t.Fatal(err)
	}
	if _, err := saveAgentPrefs(dir, agentPrefs{Effort: "xhigh"}); err != nil {
		t.Fatal(err)
	}
	if p := loadAgentPrefs(dir); p != (agentPrefs{"haiku", "xhigh"}) {
		t.Fatalf("after two saves = %+v", p)
	}
}
