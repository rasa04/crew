package agent

import (
	"slices"
	"testing"
)

// A role whose agents start otherwise is named with what changed; a role no change reaches is not.
func TestRestarts(t *testing.T) {
	p := Prefs{Model: "opus", Effort: "xhigh", Efforts: map[string]string{"auditor": "xhigh"}, Context: map[string]int{"tester": 300000}}
	q := Prefs{Model: "opus", Effort: "xhigh", Efforts: map[string]string{"auditor": "xhigh", "default": "high"}, Context: map[string]int{"tester": 300000}}
	if got := Restarts(p, q); !slices.Equal(got, []string{"default: effort xhigh → high"}) {
		t.Fatalf("one role's effort: %q", got)
	}
	if got := Restarts(q, q); len(got) != 0 {
		t.Fatalf("nothing changed: %q", got)
	}
	r := q
	r.Model = "sonnet"
	if got := Restarts(q, r); !slices.Equal(got, []string{"all: opus/xhigh → sonnet/xhigh"}) { // a role with no model of its own goes with all
		t.Fatalf("the model for all: %q", got)
	}
}

// One agent set on a model over its role's: saved by its name, said as its own restart, and taken off again.
func TestNamedModel(t *testing.T) {
	dir := t.TempDir()
	if _, err := SavePrefs(dir, Prefs{Named: map[string]string{"auditor": "gpt"}}); err == nil {
		t.Fatal("an unknown model was taken")
	}
	if _, err := SavePrefs(dir, Prefs{Named: map[string]string{"orchestrator": "haiku"}}); err == nil {
		t.Fatal("the orchestrator, a session, was given a model")
	}
	p := LoadPrefs(dir)
	q, err := SavePrefs(dir, Prefs{Named: map[string]string{"auditor": "sonnet"}})
	if err != nil || q.Named["auditor"] != "sonnet" {
		t.Fatalf("named: %+v %v", q, err)
	}
	if got := Restarts(p, q); !slices.Equal(got, []string{"agent auditor: model its role's → sonnet"}) {
		t.Fatalf("restarts: %q", got)
	}
	e, err := SavePrefs(dir, Prefs{NamedEfforts: map[string]string{"auditor": "max"}})
	if err != nil || e.NamedEfforts["auditor"] != "max" {
		t.Fatalf("named effort: %+v %v", e, err)
	}
	if got := Restarts(q, e); !slices.Equal(got, []string{"agent auditor: effort its role's → max"}) {
		t.Fatalf("restarts of an effort: %q", got)
	}
	if _, err := SavePrefs(dir, Prefs{NamedEfforts: map[string]string{"auditor": "huge"}}); err == nil {
		t.Fatal("an unknown effort was taken")
	}
	if r, err := SavePrefs(dir, Prefs{Named: map[string]string{"auditor": ""}}); err != nil || len(r.Named) != 0 {
		t.Fatalf("taken off: %+v %v", r, err)
	}
}
