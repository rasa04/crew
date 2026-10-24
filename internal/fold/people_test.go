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

// The developer's role was task before the roles became crew-agent-<role>.
func TestTaskRoleIsDefault(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(PeoplePath(dir), []byte(`{"eva":{"role":"task"},"tim":{"role":"tester"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if m := LoadPeople(dir); m["eva"].Role != "default" || m["tim"].Role != "tester" {
		t.Errorf("roles %q %q", m["eva"].Role, m["tim"].Role)
	}
}
