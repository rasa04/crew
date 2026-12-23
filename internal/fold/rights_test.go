package fold

import (
	"os"
	"reflect"
	"testing"
	"time"
)

func TestRights(t *testing.T) {
	dir := t.TempDir()
	if _, err := SaveRights(dir, Rights{Card: map[string][]string{"ai": {"auditor"}, "e2e": {"tester*"}, "gone": {" "}}, Lease: map[string][]string{"main4": {"builder"}}}); err != nil {
		t.Fatal(err)
	}
	if r, _ := LoadRights(dir); r.Card["gone"] != nil {
		t.Errorf("a rule naming nobody stayed: %v", r.Card)
	}
	if !Allowed([]string{}, "settings-1", "task") { // [] written by hand
		t.Error("an empty rule refused")
	}
}

// rights.json from before versions loads as one version, dated as it is
// first read and written back so; a save dates the next after it, and a
// write is judged by the version in force at its time.
func TestRightsVersions(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(rightsPath(dir), []byte(`{"card":{"ai":["auditor"]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	before := time.Now().UnixMilli()
	vs := RightsVersions(dir)
	if len(vs) != 1 || vs[0].At < before || vs[0].At > time.Now().UnixMilli() || vs[0].Card["ai"][0] != "auditor" {
		t.Fatalf("the old file: %+v", vs)
	}
	if again := RightsVersions(dir); len(again) != 1 || again[0].At != vs[0].At {
		t.Fatalf("its date moved: %+v", again)
	}
	at, err := SaveRights(dir, Rights{Card: map[string][]string{"ai": {"auditor", "tester*"}}})
	if vs = RightsVersions(dir); err != nil || len(vs) != 2 || vs[1].At != at || at <= vs[0].At {
		t.Fatalf("a save after it: %v %+v", err, vs)
	}
	for ts, want := range map[int64][]string{vs[0].At - 1: nil, vs[0].At: {"auditor"}, at - 1: {"auditor"}, at + 1: {"auditor", "tester*"}} {
		if got := InForce(vs, ts).Card["ai"]; !reflect.DeepEqual(got, want) {
			t.Errorf("in force at %d: %v, want %v", ts, got, want)
		}
	}
	if r, _ := LoadRights(dir); len(r.Card["ai"]) != 2 {
		t.Errorf("LoadRights is not the newest: %+v", r)
	}
}

// Two devices that take each other's versions keep the same ones: of two
// dated alike, the same wins on both, whichever came first; a version with
// a bad pattern stays out.
func TestMergeRights(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	v := func(at int64, who string) RightsVersion {
		return RightsVersion{Rights{Card: map[string][]string{"ai": {who}}}, at}
	}
	MergeRights(a, []RightsVersion{v(10, "auditor"), v(30, "qa")})
	MergeRights(b, []RightsVersion{v(20, "builder"), v(30, "tester")})
	if from, err := MergeRights(a, RightsVersions(b)); from != 20 || err != nil {
		t.Fatalf("a took from %d: %v", from, err)
	}
	MergeRights(b, RightsVersions(a))
	if va, vb := RightsVersions(a), RightsVersions(b); !reflect.DeepEqual(va, vb) || len(va) != 3 || va[2].Card["ai"][0] != "tester" {
		t.Fatalf("a: %+v\nb: %+v", va, vb)
	}
	if from, _ := MergeRights(a, append(RightsVersions(b), v(40, "["))); from != 0 {
		t.Errorf("took again what it has, or a bad pattern: from %d", from)
	}
}
