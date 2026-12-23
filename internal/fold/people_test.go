package fold

import (
	"os"
	"strings"
	"testing"

	"github.com/rasa04/crew/internal/blob"
	"github.com/rasa04/crew/internal/golden"
)

func TestSetPerson(t *testing.T) {
	dir := t.TempDir()
	ref, err := blob.Put(dir, "me.png", strings.NewReader("png"), "")
	if err != nil {
		t.Fatal(err)
	}
	pic, none, name := blob.File(ref.Sha, ref.Name), strings.Repeat("a", 64)+".png", "Абдурасул"
	if _, err := SetPerson(dir, "rasa", &none, nil, nil, nil); err == nil {
		t.Error("a file never uploaded was taken")
	}
	txt, _ := blob.Put(dir, "notes.txt", strings.NewReader("txt"), "")
	if f := blob.File(txt.Sha, txt.Name); func() error { _, err := SetPerson(dir, "rasa", &f, nil, nil, nil); return err }() == nil {
		t.Error("a text file was taken for a picture")
	}
	if _, err := SetPerson(dir, "rasa", &pic, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if m, _ := SetPerson(dir, "rasa", nil, &name, nil, nil); m["rasa"] != (Person{Avatar: pic, Display: name, At: m["rasa"].At}) {
		t.Errorf("display kept the avatar: %+v", m["rasa"])
	}
	if m := LoadPeople(dir); m["rasa"].Display != name {
		t.Errorf("not kept: %+v", m)
	}
	empty := ""
	if m, _ := SetPerson(dir, "rasa", &empty, &empty, nil, nil); len(m) != 1 || m["rasa"] != (Person{At: m["rasa"].At}) || m["rasa"].At == 0 {
		t.Errorf("both off leaves when it went, for the other devices: %+v", m)
	}
}

// A settings file that does not parse is kept aside, not written over by the next save.
func TestBadSettingsFileIsKeptAside(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(PeoplePath(dir), []byte(`{"bob":{"display":"Bo`), 0o600); err != nil {
		t.Fatal(err)
	}
	eva := "Ева"
	if _, err := SetPerson(dir, "eva", nil, &eva, nil, nil); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(PeoplePath(dir) + ".bad"); string(b) != `{"bob":{"display":"Bo` {
		t.Fatalf("the bad file: %q", b)
	}
	if LoadPeople(dir)["eva"].Display != "Ева" {
		t.Fatal("the save after it")
	}
}

// people.json and rights.json read and written again come out as they were:
// no field renamed, dropped or added.
func TestSettingsRoundTrip(t *testing.T) {
	golden.RoundTrip(t, "people.json", &map[string]Person{})
	golden.RoundTrip(t, "rights.json", &rightsFile{})
}

// A people.json or rights.json that cannot be read right now is saved over by no edit, and rights already read stay in
// force.
func TestUnreadableSettingsAreKept(t *testing.T) {
	dir := t.TempDir()
	role := "tester"
	if _, err := SetPerson(dir, "bot", nil, nil, nil, &role); err != nil {
		t.Fatal(err)
	}
	if _, err := SaveRights(dir, Rights{Card: map[string][]string{"e2e": {"tester"}}}); err != nil {
		t.Fatal(err)
	}
	f := New(dir)
	f.judging()
	files := []string{PeoplePath(dir), rightsPath(dir)}
	for _, p := range files {
		os.Chmod(p, 0)
		if b, err := os.ReadFile(p); err == nil {
			t.Skipf("a file with no rights still reads here: %d bytes", len(b))
		}
	}
	if _, err := SetPerson(dir, "ann", nil, nil, nil, &role); err == nil {
		t.Error("an edit went over people it could not read")
	}
	if _, err := MergePeople(dir, map[string]Person{"ann": {Role: role, At: 1}}); err == nil {
		t.Error("another device's people went over people it could not read")
	}
	if _, err := SaveRights(dir, Rights{}); err == nil {
		t.Error("rights went over rights it could not read")
	}
	if _, err := MergeRights(dir, []RightsVersion{{At: 1}}); err == nil {
		t.Error("another device's rights went over rights it could not read")
	}
	settingsGen.Add(1)
	if vs, people := f.judging(); len(vs) != 1 || people["bot"].Role != role {
		t.Errorf("judging by %v and %v", vs, people)
	}
	for _, p := range files {
		os.Chmod(p, 0o600)
	}
	if people := LoadPeople(dir); people["bot"].Role != role || len(people) != 1 {
		t.Errorf("people.json holds %v", people)
	}
}

// A settings file of null, left by a hand or a tool: every change of a person fell on it, "a bug in Crew", for good.
func TestNullPeopleAreNone(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(PeoplePath(dir), []byte("null\n"), 0o600)
	role := "tester"
	if _, err := SetPerson(dir, "ann", nil, nil, nil, &role); err != nil {
		t.Fatal(err)
	}
	if p := LoadPeople(dir)["ann"]; p.Role != role {
		t.Fatalf("kept %+v", p)
	}
}
