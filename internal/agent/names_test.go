package agent

import (
	"slices"
	"strings"
	"testing"

	"github.com/rasa04/crew/internal/fold"
)

func TestAgentsComeOutEven(t *testing.T) {
	dir := t.TempDir()
	he := "he"
	fold.SetPerson(dir, "builder", nil, nil, &he, nil)
	got, names := map[string]int{"he": 1}, map[string]bool{}
	for _, n := range []string{"a", "b", "c", "d", "e"} {
		p, err := Christen(dir, n)
		if err != nil {
			t.Fatal(err)
		}
		got[p.Gender]++
		if pool := map[string][]string{"she": sheNames, "he": heNames}[p.Gender]; !slices.Contains(pool, p.Display) || names[p.Display] {
			t.Errorf("%s is named %q", n, p.Display)
		}
		names[p.Display] = true
	}
	if got["she"] != 3 || got["he"] != 3 {
		t.Errorf("not even: %v", got)
	}
	a := fold.LoadPeople(dir)["a"]
	if p, _ := Christen(dir, "a"); p != a || p.Gender != "she" {
		t.Errorf("a joined again as %+v, was %+v", p, a)
	}
	bad, tester := "it", "tester"
	if _, err := fold.SetPerson(dir, "a", nil, nil, &bad, nil); err == nil {
		t.Error("a gender other than she or he was taken")
	}
	if m, err := fold.SetPerson(dir, "a", nil, nil, nil, &tester); err != nil || m["a"].Role != "tester" {
		t.Errorf("role: %v %v", m["a"], err)
	}
	if word := "Тестер!"; func() error { _, err := fold.SetPerson(dir, "a", nil, nil, nil, &word); return err }() == nil {
		t.Error("a role that is no word was taken")
	}
	h, p, err := NewAgent(dir, func(string) bool { return false })
	if err != nil || h != latin(p.Display) || fold.LoadPeople(dir)[h].Display != p.Display || !fold.NameRe.MatchString(h) {
		t.Errorf("a new agent: %q %+v %v", h, p, err)
	}
	if h, p, _ := NewAgent(dir, func(h string) bool { return !strings.Contains(h, "-") }); h != latin(p.Display)+"-2" { // a participant holds the plain one
		t.Errorf("a handle in use handed out: %q", h)
	}
	if latin("Велислав") != "velislav" || latin("Хельмут") != "khelmut" || latin("Ия") != "iya" {
		t.Error("spelled in Latin wrong")
	}
	if len(sheNames) != 500 || len(heNames) != 500 {
		t.Errorf("names: %d she, %d he", len(sheNames), len(heNames))
	}
}
