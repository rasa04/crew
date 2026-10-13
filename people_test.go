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
	if _, err := setPerson(dir, "rasa", &none, nil); err == nil {
		t.Error("a file never uploaded was taken")
	}
	txt, _ := putBlob(dir, "notes.txt", strings.NewReader("txt"), "")
	if f := blobFile(txt.Sha, txt.Name); func() error { _, err := setPerson(dir, "rasa", &f, nil); return err }() == nil {
		t.Error("a text file was taken for a picture")
	}
	if _, err := setPerson(dir, "rasa", &pic, nil); err != nil {
		t.Fatal(err)
	}
	if m, _ := setPerson(dir, "rasa", nil, &name); m["rasa"] != (person{Avatar: pic, Display: name}) {
		t.Errorf("display kept the avatar: %+v", m["rasa"])
	}
	if m := loadPeople(dir); m["rasa"].Display != name {
		t.Errorf("not kept: %+v", m)
	}
	empty := ""
	if m, _ := setPerson(dir, "rasa", &empty, &empty); len(m) != 0 {
		t.Errorf("both off leaves nobody: %+v", m)
	}
}
