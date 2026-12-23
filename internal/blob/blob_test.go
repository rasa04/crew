package blob

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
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
	if _, err := Put(dir, "big.iso", bytes.NewReader(make([]byte, MaxSize+1)), ""); err == nil || !strings.Contains(err.Error(), "up to 25 MB") {
		t.Fatalf("a file over the limit, which a reader cut at it would pass for whole: %v", err)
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

// A file opens from the page's own address, where a page has the human's cookies: only pictures show in place, the rest
// (a page, an SVG, which runs scripts too) downloads. A path in place of a name is no file: ui.token lies one folder up.
func TestServeRunsNothingAndStaysInItsFolder(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "ui.token"), []byte("secret"), 0o600)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /blob/{file}", func(w http.ResponseWriter, r *http.Request) { Serve(w, r, dir) })
	get := func(file string) *http.Response {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("GET", "/blob/"+url.PathEscape(file)+"?name=../its+own+name", nil))
		return w.Result()
	}
	for name, want := range map[string]string{
		"a.png":  "image/png inline",
		"a.html": "application/octet-stream attachment",
		"a.svg":  "application/octet-stream attachment",
		"a":      "application/octet-stream attachment",
	} {
		ref, err := Put(dir, name, strings.NewReader("<script>alert(1)</script>"), "")
		if err != nil {
			t.Fatal(err)
		}
		h := get(File(ref.Sha, name)).Header
		if got := h.Get("Content-Type") + " " + h.Get("Content-Disposition"); got != want+`; filename="its own name"` || h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Content-Security-Policy") != "sandbox" {
			t.Errorf("%s: %q, headers %v", name, got, h)
		}
	}
	for file, want := range map[string]int{"../ui.token": 400, strings.Repeat("a", 64): 404} {
		if r := get(file); r.StatusCode != want {
			b, _ := io.ReadAll(r.Body)
			t.Errorf("%s: %d %s, want %d", file, r.StatusCode, b, want)
		}
	}
}

// Only a picture a page shows in place goes along by its path in a text, once.
func TestPictured(t *testing.T) {
	dir := t.TempDir()
	at := func(name string) string { return filepath.Join(dir, name) }
	os.Mkdir(at("folder.png"), 0o700)
	for _, name := range []string{"shot.PNG", "secrets.env", "draw.svg"} {
		os.WriteFile(at(name), nil, 0o600)
	}
	text := ""
	for _, name := range []string{"shot.PNG", "secrets.env", "draw.svg", "folder.png", "gone.png", "shot.PNG"} {
		text += "![x](" + at(name) + ") "
	}
	if got := Pictured(text, nil); len(got) != 1 || got[0] != at("shot.PNG") {
		t.Errorf("sent along: %v", got)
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
	if err := os.Remove(Path(dir, file)); err != nil {
		t.Fatal(err)
	}
	if got, _ := PlacedPictures(dir, text, refs); got != "before\n![the bug](not on this device yet)\nafter" {
		t.Fatalf("a picture still on its way: %q", got)
	}
	// a picture of another message stays as it was written
	if got, _ := PlacedPictures(dir, "![x]("+other.Sha+".png)", refs); got != "![x]("+other.Sha+".png)" {
		t.Fatalf("foreign picture rewritten: %q", got)
	}
}
