package blob

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBlobNamesAndChecks(t *testing.T) {
	dir := t.TempDir()
	ref, err := Put(dir, "Shot.PNG", strings.NewReader("png bytes"), "")
	if err != nil {
		t.Fatal(err)
	}
	if ref.Name != "Shot.PNG" || ref.Type != "image/png" || ref.Size != 9 || !Has(dir, ref.Sha+".png") {
		t.Fatalf("ref = %+v", ref)
	}
	if File(ref.Sha, "../../x.sh;rm") != ref.Sha {
		t.Fatal("a strange extension went into a blob name")
	}
	if _, err := Put(dir, "a.txt", strings.NewReader("other"), ref.Sha); err == nil {
		t.Fatal("bytes that do not match the hash were stored")
	}
	// a file cut short by a crash is whole again once it is sent again
	p := Path(dir, ref.Sha+".png")
	if err := os.Truncate(p, 3); err != nil {
		t.Fatal(err)
	}
	if _, err := Put(dir, "Shot.PNG", strings.NewReader("png bytes"), ""); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(p); string(b) != "png bytes" {
		t.Fatalf("left cut short: %q", b)
	}
}

func TestPlacedPictures(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "shot.png")
	os.WriteFile(src, []byte("png"), 0o644)
	refs, err := Attach(dir, []string{src})
	if err != nil {
		t.Fatal(err)
	}
	file := File(refs[0].Sha, refs[0].Name)
	text := PlaceAttached("before\n![the bug]("+src+")\nafter", []string{src}, refs)
	if text != "before\n![the bug]("+file+")\nafter" {
		t.Fatalf("not placed: %q", text)
	}
	other := FileRef{Name: "log.txt", Sha: strings.Repeat("a", 64)}
	got, rest := PlacedPictures(dir, text, append(refs, other))
	if want := "before\n![the bug](" + Path(dir, file) + ")\nafter"; got != want {
		t.Fatalf("agent text %q, want %q", got, want)
	}
	if len(rest) != 1 || rest[0].Name != "log.txt" {
		t.Fatalf("left to list: %v", rest)
	}
	// a picture of another message stays as it was written
	if got, _ := PlacedPictures(dir, "![x]("+other.Sha+".png)", refs); got != "![x]("+other.Sha+".png)" {
		t.Fatalf("foreign picture rewritten: %q", got)
	}
}
