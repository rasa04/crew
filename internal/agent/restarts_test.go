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
