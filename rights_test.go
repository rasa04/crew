package main

import (
	"strings"
	"testing"
)

func TestRights(t *testing.T) {
	dir := t.TempDir()
	s := openTest(t, dir)
	for _, n := range []string{"settings-1", "auditor", "tester-2", "builder"} {
		s.Join(n)
	}
	if err := saveRights(dir, rights{Card: map[string][]string{"ai": {"auditor"}, "e2e": {"tester*"}, "gone": {" "}}, Lease: map[string][]string{"main4": {"builder"}}}); err != nil {
		t.Fatal(err)
	}
	if r := loadRights(dir); r.Card["gone"] != nil {
		t.Errorf("a rule naming nobody stayed: %v", r.Card)
	}
	if !allowed([]string{}, "settings-1", "task") { // [] written by hand
		t.Error("an empty rule refused")
	}
	card := func(as, k string) error {
		_, err := tryPost(s, as, "T-1", "card", cardBody{Fields: map[string]string{k: "ok"}})
		return err
	}
	if err := card("settings-1", "ai"); err == nil || !strings.Contains(err.Error(), "@auditor") {
		t.Errorf("a task agent set its AI audit: %v", err)
	}
	if _, err := tryPost(s, "settings-1", "T-1", "card", cardBody{Fields: map[string]string{"ai": ""}}); err != nil {
		t.Errorf("a task agent could not take its AI audit back after a push: %v", err)
	}
	for _, c := range [][2]string{{"auditor", "ai"}, {"tester-2", "e2e"}, {"settings-1", "branch"}, {"", "ai"}} {
		if err := card(c[0], c[1]); err != nil {
			t.Errorf("%s setting %s: %v", c[0], c[1], err)
		}
	}
	if _, err := tryPost(s, "settings-1", "builds", "lease", leaseBody{Op: "take", Res: "main4"}); err == nil {
		t.Error("a task agent took main4")
	}
	if _, err := tryPost(s, "builder", "builds", "lease", leaseBody{Op: "take", Res: "main4"}); err != nil {
		t.Errorf("the builder could not take main4: %v", err)
	}
	role := "tester"
	setPerson(dir, "eva", nil, nil, nil, &role)
	s.Join("eva")
	saveRights(dir, rights{Card: map[string][]string{"e2e": {"tester"}}})
	if err := card("eva", "e2e"); err != nil {
		t.Errorf("a tester by role: %v", err)
	}
	if err := card("settings-1", "e2e"); err == nil {
		t.Error("an agent of another role set e2e")
	}
	if _, err := tryPost(s, "settings-1", "e2e", "lease", leaseBody{Op: "take", Res: "e2e-user"}); err != nil {
		t.Errorf("a resource no rule names: %v", err)
	}
}
