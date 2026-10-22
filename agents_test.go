package main

import (
	"reflect"
	"sync"
	"testing"
)

func TestAgentPrefs(t *testing.T) {
	dir := t.TempDir()
	if p := loadAgentPrefs(dir); !reflect.DeepEqual(p, agentPrefs{"claude-opus-5-5", "high", "claude-haiku-5-5", nil}) {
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
	if _, err := saveAgentPrefs(dir, agentPrefs{Explore: "gpt"}); err == nil {
		t.Fatal("an unknown model was taken for Explore")
	}
	if p, err := saveAgentPrefs(dir, agentPrefs{Explore: "inherit"}); err != nil || p.Explore != "inherit" {
		t.Fatalf("explore inherit: %+v %v", p, err)
	}
	saveAgentPrefs(dir, agentPrefs{Explore: "claude-haiku-5-5"})
	if p := loadAgentPrefs(dir); !reflect.DeepEqual(p, agentPrefs{"claude-haiku-5-5", "xhigh", "claude-haiku-5-5", nil}) {
		t.Fatalf("after two saves = %+v", p)
	}
	// The page and the terminal at once: both changes land, neither fails.
	for range 50 {
		saveAgentPrefs(dir, agentPrefs{Model: "claude-opus-5-5", Effort: "high"})
		var wg sync.WaitGroup
		errs := make(chan error, 2)
		for _, q := range []agentPrefs{{Model: "claude-haiku-5-5"}, {Effort: "low"}} {
			wg.Go(func() { _, err := saveAgentPrefs(dir, q); errs <- err })
		}
		wg.Wait()
		if err1, err2 := <-errs, <-errs; err1 != nil || err2 != nil {
			t.Fatal(err1, err2)
		}
		if p := loadAgentPrefs(dir); !reflect.DeepEqual(p, agentPrefs{"claude-haiku-5-5", "low", "claude-haiku-5-5", nil}) {
			t.Fatalf("after two saves at once = %+v", p)
		}
	}
}

func TestAgentContext(t *testing.T) {
	dir := t.TempDir()
	for _, bad := range []map[string]int{{"editor": 99_999}, {"editor": 1_000_001}, {"Editor": 200_000}, {"": 200_000}} {
		if _, err := saveAgentPrefs(dir, agentPrefs{Context: bad}); err == nil {
			t.Fatalf("%v was taken", bad)
		}
	}
	saveAgentPrefs(dir, agentPrefs{Context: map[string]int{"editor": 200_000}})
	saveAgentPrefs(dir, agentPrefs{Context: map[string]int{"task": 500_000}})
	saveAgentPrefs(dir, agentPrefs{Context: map[string]int{"editor": 300_000}, Effort: "xhigh"})
	if p := loadAgentPrefs(dir); !reflect.DeepEqual(p.Context, map[string]int{"editor": 300_000, "task": 500_000}) || p.Effort != "xhigh" {
		t.Fatalf("context after three saves = %+v", p)
	}
}
