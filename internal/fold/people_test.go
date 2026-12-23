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

// The page shows display names alone, so two alike would pass for one; and what one device refuses, it does not take from
// another either: a path for a picture, a role that is no role's name.
func TestWhatAPersonIsNot(t *testing.T) {
	dir := t.TempDir()
	eva, long, bad := "Eva", strings.Repeat("ж", 41), "Of Any Kind"
	if _, err := SetPerson(dir, "bot", nil, &eva, nil, nil); err != nil {
		t.Fatal(err)
	}
	same, handle := " eVA ", "BOT"
	for what, set := range map[string]func() (map[string]Person, error){
		"nobody":              func() (map[string]Person, error) { return SetPerson(dir, "", nil, &bad, nil, nil) },
		"another's name":      func() (map[string]Person, error) { return SetPerson(dir, "rasa", nil, &same, nil, nil) },
		"another's handle":    func() (map[string]Person, error) { return SetPerson(dir, "rasa", nil, &handle, nil, nil) },
		"a name too long":     func() (map[string]Person, error) { return SetPerson(dir, "rasa", nil, &long, nil, nil) },
		"a gender of neither": func() (map[string]Person, error) { return SetPerson(dir, "rasa", nil, nil, &bad, nil) },
		"a role in two words": func() (map[string]Person, error) { return SetPerson(dir, "rasa", nil, nil, nil, &bad) },
	} {
		if m, err := set(); err == nil {
			t.Errorf("%s was taken: %+v", what, m)
		}
	}
	she, role, off := "she", "tester", ""
	if m, err := SetPerson(dir, "bot", nil, &same, &she, &role); err != nil || m["bot"].Display != "eVA" || m["bot"].Gender != "she" || m["bot"].Role != "tester" {
		t.Errorf("their own name anew: %v %+v", err, m)
	}
	if m, err := SetPerson(dir, "bot", nil, nil, &off, &off); err != nil || m["bot"].Gender != "" || m["bot"].Role != "" || m["bot"].Had != "tester" {
		t.Errorf("taken off: %v %+v", err, m)
	}

	pic := strings.Repeat("a", 64)
	m, err := MergePeople(dir, map[string]Person{
		"../x": {Display: "x", At: 9}, "nothing": {}, "p1": {Avatar: "../../ui.png", At: 9}, "p2": {Avatar: pic + ".html", At: 9},
		"p3": {Display: long, At: 9}, "p4": {Gender: "it", At: 9}, "p5": {Role: bad, At: 9}, "p6": {Had: "tester," + bad, At: 9},
		"ann": {Avatar: pic + ".png", Display: "Ann", Gender: "she", Role: "qa", Had: "tester", At: 9}, "bob": {Gender: "he"}, // dated by no clock
	})
	if err != nil || len(m) != 3 || m["ann"].Display != "Ann" || m["bob"].Gender != "he" {
		t.Errorf("of another device's people: %v %+v", err, m)
	}
	if again := LoadPeople(dir); len(again) != 3 {
		t.Errorf("kept: %+v", again)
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
	for _, p := range files { // one of the two alone
		os.Chmod(p, 0)
		settingsGen.Add(1)
		if vs, people := f.judging(); len(vs) != 1 || people["bot"].Role != role {
			t.Errorf("%s unread: judging by %v and %v", p, vs, people)
		}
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
