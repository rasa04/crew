package store

import (
	"strings"
	"testing"

	"github.com/rasa04/crew/internal/fold"
)

// Rights hold the writes of agents: card fields and leases.
func TestRights(t *testing.T) {
	dir := t.TempDir()
	s := openTest(t, dir)
	for _, n := range []string{"settings-1", "auditor", "tester-2", "builder"} {
		s.Join(n)
	}
	if err := fold.SaveRights(dir, fold.Rights{Card: map[string][]string{"ai": {"auditor"}, "e2e": {"tester*"}}, Lease: map[string][]string{"main4": {"builder"}}}); err != nil {
		t.Fatal(err)
	}
	card := func(as, k string) error {
		_, err := tryPost(s, as, "T-1", "card", fold.CardBody{Fields: map[string]string{k: "ok"}})
		return err
	}
	if err := card("settings-1", "ai"); err == nil || !strings.Contains(err.Error(), "@auditor") {
		t.Errorf("a task agent set its AI audit: %v", err)
	}
	if _, err := tryPost(s, "settings-1", "T-1", "card", fold.CardBody{Fields: map[string]string{"ai": ""}}); err != nil {
		t.Errorf("a task agent could not take its AI audit back after a push: %v", err)
	}
	for _, c := range [][2]string{{"auditor", "ai"}, {"tester-2", "e2e"}, {"settings-1", "branch"}, {"", "ai"}} {
		if err := card(c[0], c[1]); err != nil {
			t.Errorf("%s setting %s: %v", c[0], c[1], err)
		}
	}
	if _, err := tryPost(s, "settings-1", "builds", "lease", fold.LeaseBody{Op: "take", Res: "main4"}); err == nil {
		t.Error("a task agent took main4")
	}
	if _, err := tryPost(s, "builder", "builds", "lease", fold.LeaseBody{Op: "take", Res: "main4"}); err != nil {
		t.Errorf("the builder could not take main4: %v", err)
	}
	role := "tester"
	fold.SetPerson(dir, "eva", nil, nil, nil, &role)
	s.Join("eva")
	fold.SaveRights(dir, fold.Rights{Card: map[string][]string{"e2e": {"tester"}}})
	if err := card("eva", "e2e"); err != nil {
		t.Errorf("a tester by role: %v", err)
	}
	if err := card("settings-1", "e2e"); err == nil {
		t.Error("an agent of another role set e2e")
	}
	if _, err := tryPost(s, "settings-1", "e2e", "lease", fold.LeaseBody{Op: "take", Res: "e2e-user"}); err != nil {
		t.Errorf("a resource no rule names: %v", err)
	}
}
