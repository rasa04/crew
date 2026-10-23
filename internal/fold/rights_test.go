package fold

import "testing"

func TestRights(t *testing.T) {
	dir := t.TempDir()
	if err := SaveRights(dir, Rights{Card: map[string][]string{"ai": {"auditor"}, "e2e": {"tester*"}, "gone": {" "}}, Lease: map[string][]string{"main4": {"builder"}}}); err != nil {
		t.Fatal(err)
	}
	if r := LoadRights(dir); r.Card["gone"] != nil {
		t.Errorf("a rule naming nobody stayed: %v", r.Card)
	}
	if !Allowed([]string{}, "settings-1", "task") { // [] written by hand
		t.Error("an empty rule refused")
	}
}
