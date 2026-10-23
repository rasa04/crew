package main

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/rasa04/crew/internal/blob"
)

func TestSetPerson(t *testing.T) {
	dir := t.TempDir()
	ref, err := blob.Put(dir, "me.png", strings.NewReader("png"), "")
	if err != nil {
		t.Fatal(err)
	}
	pic, none, name := blob.File(ref.Sha, ref.Name), strings.Repeat("a", 64)+".png", "Абдурасул"
	if _, err := setPerson(dir, "rasa", &none, nil, nil, nil); err == nil {
		t.Error("a file never uploaded was taken")
	}
	txt, _ := blob.Put(dir, "notes.txt", strings.NewReader("txt"), "")
	if f := blob.File(txt.Sha, txt.Name); func() error { _, err := setPerson(dir, "rasa", &f, nil, nil, nil); return err }() == nil {
		t.Error("a text file was taken for a picture")
	}
	if _, err := setPerson(dir, "rasa", &pic, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if m, _ := setPerson(dir, "rasa", nil, &name, nil, nil); m["rasa"] != (person{Avatar: pic, Display: name}) {
		t.Errorf("display kept the avatar: %+v", m["rasa"])
	}
	if m := loadPeople(dir); m["rasa"].Display != name {
		t.Errorf("not kept: %+v", m)
	}
	empty := ""
	if m, _ := setPerson(dir, "rasa", &empty, &empty, nil, nil); len(m) != 0 {
		t.Errorf("both off leaves nobody: %+v", m)
	}
}

func TestAgentsComeOutEven(t *testing.T) {
	dir := t.TempDir()
	he := "he"
	setPerson(dir, "builder", nil, nil, &he, nil)
	got, names := map[string]int{"he": 1}, map[string]bool{}
	for _, n := range []string{"a", "b", "c", "d", "e"} {
		p, err := christen(dir, n)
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
	a := loadPeople(dir)["a"]
	if p, _ := christen(dir, "a"); p != a || p.Gender != "she" {
		t.Errorf("a joined again as %+v, was %+v", p, a)
	}
	bad, tester := "it", "tester"
	if _, err := setPerson(dir, "a", nil, nil, &bad, nil); err == nil {
		t.Error("a gender other than she or he was taken")
	}
	if m, err := setPerson(dir, "a", nil, nil, nil, &tester); err != nil || m["a"].Role != "tester" {
		t.Errorf("role: %v %v", m["a"], err)
	}
	if word := "Тестер!"; func() error { _, err := setPerson(dir, "a", nil, nil, nil, &word); return err }() == nil {
		t.Error("a role that is no word was taken")
	}
	h, p, err := newAgent(dir, func(string) bool { return false })
	if err != nil || h != latin(p.Display) || loadPeople(dir)[h] != p || !nameRe.MatchString(h) {
		t.Errorf("a new agent: %q %+v %v", h, p, err)
	}
	if h, p, _ := newAgent(dir, func(h string) bool { return !strings.Contains(h, "-") }); h != latin(p.Display)+"-2" { // a participant holds the plain one
		t.Errorf("a handle in use handed out: %q", h)
	}
	if latin("Велислав") != "velislav" || latin("Хельмут") != "khelmut" || latin("Ия") != "iya" {
		t.Error("spelled in Latin wrong")
	}
	if len(sheNames) != 500 || len(heNames) != 500 {
		t.Errorf("names: %d she, %d he", len(sheNames), len(heNames))
	}
}

// A settings file that does not parse is kept aside, not written over by the next save.
func TestBadSettingsFileIsKeptAside(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(peoplePath(dir), []byte(`{"bob":{"display":"Bo`), 0o600); err != nil {
		t.Fatal(err)
	}
	eva := "Ева"
	if _, err := setPerson(dir, "eva", nil, &eva, nil, nil); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(peoplePath(dir) + ".bad"); string(b) != `{"bob":{"display":"Bo` {
		t.Fatalf("the bad file: %q", b)
	}
	if loadPeople(dir)["eva"].Display != "Ева" {
		t.Fatal("the save after it")
	}
}
