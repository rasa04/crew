package agent

import (
	"reflect"
	"sync"
	"testing"

	"github.com/rasa04/crew/internal/flow"
	"github.com/rasa04/crew/internal/golden"
)

func TestAgentPrefs(t *testing.T) {
	dir := t.TempDir()
	if p := LoadPrefs(dir); !reflect.DeepEqual(p, Prefs{"claude-opus-5-5", "high", "claude-haiku-5-5", nil, nil, nil}) {
		t.Fatalf("default = %+v", p)
	}
	if _, err := SavePrefs(dir, Prefs{Model: "gpt"}); err == nil {
		t.Fatal("an unknown model was taken")
	}
	if _, err := SavePrefs(dir, Prefs{Model: "claude-haiku-5-5"}); err != nil {
		t.Fatal(err)
	}
	if _, err := SavePrefs(dir, Prefs{Effort: "xhigh"}); err != nil {
		t.Fatal(err)
	}
	if _, err := SavePrefs(dir, Prefs{Explore: "gpt"}); err == nil {
		t.Fatal("an unknown model was taken for Explore")
	}
	if p, err := SavePrefs(dir, Prefs{Explore: "inherit"}); err != nil || p.Explore != "inherit" {
		t.Fatalf("explore inherit: %+v %v", p, err)
	}
	SavePrefs(dir, Prefs{Explore: "claude-haiku-5-5"})
	if p := LoadPrefs(dir); !reflect.DeepEqual(p, Prefs{"claude-haiku-5-5", "xhigh", "claude-haiku-5-5", nil, nil, nil}) {
		t.Fatalf("after two saves = %+v", p)
	}
	// The page and the terminal at once: both changes land, neither fails.
	for range 50 {
		SavePrefs(dir, Prefs{Model: "claude-opus-5-5", Effort: "high"})
		var wg sync.WaitGroup
		errs := make(chan error, 2)
		for _, q := range []Prefs{{Model: "claude-haiku-5-5"}, {Effort: "low"}} {
			wg.Go(func() { _, err := SavePrefs(dir, q); errs <- err })
		}
		wg.Wait()
		if err1, err2 := <-errs, <-errs; err1 != nil || err2 != nil {
			t.Fatal(err1, err2)
		}
		if p := LoadPrefs(dir); !reflect.DeepEqual(p, Prefs{"claude-haiku-5-5", "low", "claude-haiku-5-5", nil, nil, nil}) {
			t.Fatalf("after two saves at once = %+v", p)
		}
	}
}

func TestAgentContext(t *testing.T) {
	dir := t.TempDir()
	for _, bad := range []map[string]int{{"editor": 99_999}, {"editor": 1_000_001}, {"Editor": 200_000}, {"": 200_000}} {
		if _, err := SavePrefs(dir, Prefs{Context: bad}); err == nil {
			t.Fatalf("%v was taken", bad)
		}
	}
	SavePrefs(dir, Prefs{Context: map[string]int{"editor": 200_000}})
	SavePrefs(dir, Prefs{Context: map[string]int{"task": 500_000}})
	SavePrefs(dir, Prefs{Context: map[string]int{"editor": 300_000}, Effort: "xhigh"})
	if p := LoadPrefs(dir); !reflect.DeepEqual(p.Context, map[string]int{"editor": 300_000, "task": 500_000}) || p.Effort != "xhigh" {
		t.Fatalf("context after three saves = %+v", p)
	}
	SavePrefs(dir, Prefs{Models: map[string]string{"auditor": "claude-sonnet-5-5"}})
	SavePrefs(dir, Prefs{Models: map[string]string{"tester": "claude-haiku-5-5"}, Efforts: map[string]string{"tester": "medium"}})
	if p := LoadPrefs(dir); p.Models["auditor"] != "claude-sonnet-5-5" || p.Models["tester"] != "claude-haiku-5-5" || p.Efforts["tester"] != "medium" || p.Effort != "xhigh" { // a role's own, the rest as they were
		t.Fatalf("by role = %+v", p)
	}
	for _, bad := range []Prefs{{Models: map[string]string{"auditor": "gpt"}}, {Efforts: map[string]string{"Auditor": "high"}}} {
		if _, err := SavePrefs(dir, bad); err == nil {
			t.Fatalf("%+v was taken", bad)
		}
	}
}

// The settings files kept here, read and written again, come out as they
// were: no field renamed, dropped or added.
func TestSettingsRoundTrip(t *testing.T) {
	golden.RoundTrip(t, "agents.json", &Prefs{})
	golden.RoundTrip(t, "settings/testers.json", &Records{})
	golden.RoundTrip(t, "busy.json", &busySaved{})
}

// A plugin role starts as its file says until the page sets its own; a value
// the page cannot pick (an alias, a window out of bounds) stays the file's alone.
func TestWithStarts(t *testing.T) {
	p := Prefs{Model: "claude-opus-5-5", Effort: "xhigh", Models: map[string]string{"auditor": "claude-sonnet-5-5"}}
	got := WithStarts(p, []flow.Plugin{{Starts: map[string]flow.RoleStart{
		"auditor": {Model: "claude-opus-5-5", Effort: "xhigh", Context: 300_000},
		"tester":  {Model: "sonnet", Effort: "high", Context: 50_000},
	}}})
	if got.Models["auditor"] != "claude-sonnet-5-5" || got.Efforts["auditor"] != "xhigh" || got.Context["auditor"] != 300_000 {
		t.Errorf("auditor: %+v", got)
	}
	if _, ok := got.Models["tester"]; ok || got.Efforts["tester"] != "high" || got.Context["tester"] != 0 {
		t.Errorf("tester: %+v", got)
	}
	if len(p.Efforts) != 0 || len(p.Models) != 1 {
		t.Errorf("p itself changed: %+v", p)
	}
}
