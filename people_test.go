package main

import (
	"strings"
	"testing"
)

func TestSetPerson(t *testing.T) {
	dir := t.TempDir()
	ref, err := putBlob(dir, "me.png", strings.NewReader("png"), "")
	if err != nil {
		t.Fatal(err)
	}
	pic, none, name := blobFile(ref.Sha, ref.Name), strings.Repeat("a", 64)+".png", "Абдурасул"
	if _, err := setPerson(dir, "rasa", &none, nil, nil); err == nil {
		t.Error("a file never uploaded was taken")
	}
	txt, _ := putBlob(dir, "notes.txt", strings.NewReader("txt"), "")
	if f := blobFile(txt.Sha, txt.Name); func() error { _, err := setPerson(dir, "rasa", &f, nil, nil); return err }() == nil {
		t.Error("a text file was taken for a picture")
	}
	if _, err := setPerson(dir, "rasa", &pic, nil, nil); err != nil {
		t.Fatal(err)
	}
	if m, _ := setPerson(dir, "rasa", nil, &name, nil); m["rasa"] != (person{Avatar: pic, Display: name}) {
		t.Errorf("display kept the avatar: %+v", m["rasa"])
	}
	if m := loadPeople(dir); m["rasa"].Display != name {
		t.Errorf("not kept: %+v", m)
	}
	empty := ""
	if m, _ := setPerson(dir, "rasa", &empty, &empty, nil); len(m) != 0 {
		t.Errorf("both off leaves nobody: %+v", m)
	}
}

func TestAgentsComeOutEven(t *testing.T) {
	dir := t.TempDir()
	he := "he"
	setPerson(dir, "builder", nil, nil, &he)
	got := map[string]int{"he": 1}
	for _, n := range []string{"a", "b", "c", "d", "e"} {
		g, err := genderOf(dir, n)
		if err != nil {
			t.Fatal(err)
		}
		got[g]++
	}
	if got["she"] != 3 || got["he"] != 3 {
		t.Errorf("not even: %v", got)
	}
	if g, _ := genderOf(dir, "a"); g != "she" {
		t.Errorf("a joined again as %s", g)
	}
	bad := "it"
	if _, err := setPerson(dir, "a", nil, nil, &bad); err == nil {
		t.Error("a gender other than she or he was taken")
	}
}
