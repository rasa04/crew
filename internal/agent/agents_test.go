package agent

import (
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/rasa04/crew/internal/flow"
	"github.com/rasa04/crew/internal/golden"
)

func prefsOf(dir string) Prefs { p, _ := LoadPrefs(dir); return p }

func TestAgentPrefs(t *testing.T) {
	dir := t.TempDir()
	if p := prefsOf(dir); !reflect.DeepEqual(p, Prefs{"opus", "high", "haiku", nil, nil, nil, nil, nil, nil}) {
		t.Fatalf("default = %+v", p)
	}
	if _, err := SavePrefs(dir, Prefs{Model: "gpt"}); err == nil {
		t.Fatal("an unknown model was taken")
	}
	if _, err := SavePrefs(dir, Prefs{Model: "haiku"}); err != nil {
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
	SavePrefs(dir, Prefs{Explore: "haiku"})
	if p := prefsOf(dir); !reflect.DeepEqual(p, Prefs{"haiku", "xhigh", "haiku", nil, nil, nil, nil, nil, nil}) {
		t.Fatalf("after two saves = %+v", p)
	}
	// The page and the terminal at once: both changes land, neither fails.
	for range 50 {
		SavePrefs(dir, Prefs{Model: "opus", Effort: "high"})
		var wg sync.WaitGroup
		errs := make(chan error, 2)
		for _, q := range []Prefs{{Model: "haiku"}, {Effort: "low"}} {
			wg.Go(func() { _, err := SavePrefs(dir, q); errs <- err })
		}
		wg.Wait()
		if err1, err2 := <-errs, <-errs; err1 != nil || err2 != nil {
			t.Fatal(err1, err2)
		}
		if p := prefsOf(dir); !reflect.DeepEqual(p, Prefs{"haiku", "low", "haiku", nil, nil, nil, nil, nil, nil}) {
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
	if p := prefsOf(dir); !reflect.DeepEqual(p.Context, map[string]int{"editor": 300_000, "task": 500_000}) || p.Effort != "xhigh" {
		t.Fatalf("context after three saves = %+v", p)
	}
	SavePrefs(dir, Prefs{Models: map[string]string{"auditor": "sonnet"}})
	SavePrefs(dir, Prefs{Models: map[string]string{"tester": "haiku"}, Efforts: map[string]string{"tester": "medium"}})
	if p := prefsOf(dir); p.Models["auditor"] != "sonnet" || p.Models["tester"] != "haiku" || p.Efforts["tester"] != "medium" || p.Effort != "xhigh" { // a role's own, the rest as they were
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
	p := Prefs{Model: "opus", Effort: "xhigh", Models: map[string]string{"auditor": "sonnet"}}
	got := WithStarts(p, []flow.Plugin{{Starts: map[string]flow.RoleStart{
		"auditor": {Model: "claude-opus-5-5", Effort: "xhigh", Context: 300_000}, // a full id reads as its alias
		"tester":  {Model: "gpt", Effort: "high", Context: 50_000},
	}}}, Harness{})
	if got.Models["auditor"] != "sonnet" || got.Efforts["auditor"] != "xhigh" || got.Context["auditor"] != 300_000 {
		t.Errorf("auditor: %+v", got)
	}
	if _, ok := got.Models["tester"]; ok || got.Efforts["tester"] != "high" || got.Context["tester"] != 0 {
		t.Errorf("tester: %+v", got)
	}
	if len(p.Efforts) != 0 || len(p.Models) != 1 {
		t.Errorf("p itself changed: %+v", p)
	}
}

// The harness tells what it offers; a save takes those and no other, and a
// full id saved before aliases reads as its alias.
func TestHarness(t *testing.T) {
	dir := t.TempDir()
	if _, err := SavePrefs(dir, Prefs{Model: "fable"}); err == nil {
		t.Fatal("a model no harness offers was taken")
	}
	if _, err := SaveHarness(dir, Harness{Name: "claude-code", Models: []string{"sonnet", "opus", "fable", "opus[1m]"}, Efforts: []string{"low", "medium", "high", "xhigh", "max"}}); err != nil {
		t.Fatal(err)
	}
	if h := LoadHarness(dir); h.Name != "claude-code" || len(h.Models) != 4 || h.At == 0 {
		t.Fatalf("harness %+v", h)
	}
	if _, err := SavePrefs(dir, Prefs{Model: "fable", Models: map[string]string{"auditor": "opus[1m]"}, Efforts: map[string]string{"auditor": "max"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := SavePrefs(dir, Prefs{Model: "haiku"}); err == nil {
		t.Fatal("a model the harness no longer lists was taken")
	}
	for _, bad := range []Harness{{Name: "x"}, {Name: "x", Models: []string{"a b"}}, {Name: "../x", Models: []string{"opus"}}} {
		if _, err := SaveHarness(dir, bad); err == nil {
			t.Errorf("%+v was taken", bad)
		}
	}
	// The windows: an agent's from what the harness takes, none past its most; 0 gives the role its own again.
	// The orchestrator starts on its harness's own: none of it is Crew's.
	for _, q := range []Prefs{{Context: map[string]int{"orchestrator": 200_000}}, {Models: map[string]string{"orchestrator": "opus"}}, {Efforts: map[string]string{"orchestrator": "high"}}} {
		if _, err := SavePrefs(dir, q); err == nil {
			t.Errorf("the orchestrator's %+v was taken", q)
		}
	}
	SavePrefs(dir, Prefs{Context: map[string]int{"builder": 200_000}})
	if _, err := SavePrefs(dir, Prefs{Context: map[string]int{"auditor": 64_000}}); err == nil {
		t.Fatal("an agent's window under what the harness takes was taken")
	}
	SaveHarness(dir, Harness{Name: "claude-code", Models: []string{"opus"}, MinWindow: 100_000, MaxWindow: 500_000})
	if _, err := SavePrefs(dir, Prefs{Context: map[string]int{"auditor": 600_000}}); err == nil {
		t.Fatal("a window past the harness's most was taken")
	}
	SavePrefs(dir, Prefs{Context: map[string]int{"auditor": 400_000}})
	if p, _ := SavePrefs(dir, Prefs{Context: map[string]int{"auditor": 0}}); p.Context["auditor"] != 0 || p.Context["builder"] != 200_000 {
		t.Fatalf("0 left %+v", p.Context)
	}
	if _, err := SaveHarness(dir, Harness{Name: "x", Models: []string{"opus"}, MinWindow: 500_000, MaxWindow: 100_000}); err == nil {
		t.Error("a least past the most was taken")
	}
	os.WriteFile(agentPrefsPath(dir), []byte(`{"model":"claude-opus-5-5","explore":"claude-haiku-5-5","models":{"auditor":"claude-sonnet-5-5"}}`), 0o600)
	if p := prefsOf(dir); p.Model != "opus" || p.Explore != "haiku" || p.Models["auditor"] != "sonnet" {
		t.Errorf("ids read as %+v", p)
	}
	testResolved = map[string]string{"opus": "claude-opus-5-6", "haiku": "claude-haiku-5-5"} // Opus moved on: 5.5 is a pick of its own
	defer func() { testResolved = nil }()
	if p := prefsOf(dir); p.Model != "claude-opus-5-5" || p.Explore != "haiku" || p.Models["auditor"] != "sonnet" {
		t.Errorf("ids after an alias moved on read as %+v", p)
	}
}

// A role's tools are switched off by name or by a server's whole set, and none switches them all on again.
func TestAgentToolsOff(t *testing.T) {
	dir := t.TempDir()
	for _, bad := range []map[string][]string{{"orchestrator": {"Bash"}}, {"Tester": {"Bash"}}, {"tester": {"rm -rf"}}, {"tester": {"mcp__*__x"}}} {
		if _, err := SavePrefs(dir, Prefs{Off: bad}); err == nil {
			t.Fatalf("%v was taken", bad)
		}
	}
	p, err := SavePrefs(dir, Prefs{Off: map[string][]string{"tester": {"WebSearch", "mcp__figma__*", "WebSearch"}}})
	if err != nil || !reflect.DeepEqual(p.Off, map[string][]string{"tester": {"WebSearch", "mcp__figma__*"}}) {
		t.Fatalf("off = %+v %v", p.Off, err)
	}
	if p, err = SavePrefs(dir, Prefs{Off: map[string][]string{"tester": {}}}); err != nil || len(prefsOf(dir).Off) != 0 {
		t.Fatalf("all on again = %+v %v", p.Off, err)
	}
	// The harness's tools stay as last told when a mod tells none.
	if _, err := SaveHarness(dir, Harness{Name: "claude-code", Models: []string{"opus"}, Tools: []string{"Bash", "mcp__crew__*"}}); err != nil {
		t.Fatal(err)
	}
	if h, err := SaveHarness(dir, Harness{Name: "claude-code", Models: []string{"opus"}}); err != nil || len(h.Tools) != 2 {
		t.Fatalf("tools = %v %v", h.Tools, err)
	}
	// What each does is kept for its tools alone, cut short.
	h, err := SaveHarness(dir, Harness{Name: "claude-code", Models: []string{"opus"}, Tools: []string{"Bash"}, About: map[string]string{"Bash": strings.Repeat("я", 400), "Gone": "x"},
		Roles: map[string]RoleTools{"tester": {Tools: []string{"Bash", "mcp__crew__*"}, Got: []string{"Bash", "WebFetch", "mcp__crew__*"}}, "default": {No: []string{"Agent"}}}})
	if err != nil || len([]rune(h.About["Bash"])) != 300 || len(h.About) != 1 || len(h.Roles) != 2 {
		t.Fatalf("about = %d runes of %d, roles %v, %v", len([]rune(h.About["Bash"])), len(h.About), h.Roles, err)
	}
	if _, err := SaveHarness(dir, Harness{Name: "claude-code", Models: []string{"opus"}, Tools: []string{"Bash"}, Roles: map[string]RoleTools{"tester": {Tools: []string{"Bash(git:*)"}}}}); err == nil {
		t.Fatal("a role's tool that is no name was taken")
	}
	if _, err := SaveHarness(dir, Harness{Name: "claude-code", Models: []string{"opus"}, Tools: []string{"a b"}}); err == nil {
		t.Fatal("a tool that is no name was taken")
	}
}
