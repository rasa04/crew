package main

import (
	"strings"
	"testing"
)

func TestSetAvatar(t *testing.T) {
	dir := t.TempDir()
	ref, err := putBlob(dir, "me.png", strings.NewReader("png"), "")
	if err != nil {
		t.Fatal(err)
	}
	file := blobFile(ref.Sha, ref.Name)
	if _, err := setAvatar(dir, "rasa", strings.Repeat("a", 64)+".png"); err == nil {
		t.Error("a file never uploaded was taken")
	}
	txt, _ := putBlob(dir, "notes.txt", strings.NewReader("txt"), "")
	if _, err := setAvatar(dir, "rasa", blobFile(txt.Sha, txt.Name)); err == nil {
		t.Error("a text file was taken for a picture")
	}
	if m, err := setAvatar(dir, "rasa", file); err != nil || m["rasa"] != file {
		t.Fatalf("set: %v %v", m, err)
	}
	if m := loadAvatars(dir); m["rasa"] != file {
		t.Errorf("not kept: %v", m)
	}
	if m, err := setAvatar(dir, "rasa", ""); err != nil || len(m) != 0 {
		t.Errorf("cleared: %v %v", m, err)
	}
}
