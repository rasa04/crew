package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rasa04/crew/internal/blob"
	"github.com/rasa04/crew/internal/fold"
)

func TestMessageWithFiles(t *testing.T) {
	s := openTest(t, t.TempDir())
	ref, err := blob.Put(s.dir, "log.txt", strings.NewReader("boom"), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tryPost(s, "", "r1", "msg", fold.MsgBody{Files: []blob.FileRef{{Name: "x.png", Sha: strings.Repeat("ab", 32)}}}); err == nil {
		t.Fatal("a message named a file that is not here")
	}
	v := mustPost(t, s, "", "r1", "msg", fold.MsgBody{Files: []blob.FileRef{ref}}) // no text: the file is the message
	if got := blob.Of(v.Raw); len(got) != 1 || got[0] != ref.Sha+".txt" {
		t.Fatalf("blobsOf = %v", got)
	}
}

// A room's files follow its entries: written here, from a peer out of order,
// and over a restart; one not on this device waits in missing until it comes.
func TestFileIndexFollowsEntries(t *testing.T) {
	dir := t.TempDir()
	a, b := openTest(t, dir), openTest(t, t.TempDir())
	ref, err := blob.Put(a.dir, "a.txt", strings.NewReader("here"), "")
	if err != nil {
		t.Fatal(err)
	}
	mustPost(t, a, "", "r1", "msg", fold.MsgBody{Files: []blob.FileRef{ref}})
	mustPost(t, a, "", "r1", "msg", fold.MsgBody{Text: "after"})
	here := blob.File(ref.Sha, ref.Name)
	if !a.RoomHasBlob("r1", here, 0) || a.RoomHasBlob("r2", here, 0) || len(a.MissingFiles(func(string) bool { return true })) != 0 {
		t.Fatal("a file written here is not indexed to its room alone")
	}
	// b's entry sorts before a's (its clock is behind): a rebuild of the room.
	other, err := blob.Put(b.dir, "b.png", strings.NewReader("there"), "")
	if err != nil {
		t.Fatal(err)
	}
	v := mustPost(t, b, "", "r1", "msg", fold.MsgBody{Files: []blob.FileRef{other}})
	if _, err := a.Ingest(allLines(b), "peer"); err != nil {
		t.Fatal(err)
	}
	there := blob.File(other.Sha, other.Name)
	if !a.RoomHasBlob("r1", here, 0) || !a.RoomHasBlob("r1", there, v.TS) || a.RoomHasBlob("r1", there, v.TS+1) {
		t.Fatal("the index lost a file in the rebuild, or ignores since")
	}
	all := func(string) bool { return true }
	if got := a.MissingFiles(all); len(got) != 1 || got[0] != there || len(a.MissingFiles(func(string) bool { return false })) != 0 {
		t.Fatalf("missing = %v, want %s for the rooms carried", got, there)
	}
	if _, err := blob.Put(a.dir, "b.png", strings.NewReader("there"), ""); err != nil {
		t.Fatal(err)
	}
	if got := a.MissingFiles(all); len(got) != 0 {
		t.Fatalf("missing = %v after the file came", got)
	}
	os.Remove(blob.Path(a.dir, there))
	back := openTest(t, dir)
	if !back.RoomHasBlob("r1", here, 0) || !back.RoomHasBlob("r1", there, 0) || len(back.MissingFiles(all)) != 1 {
		t.Fatal("the index is not the same after a restart")
	}
}

// gc takes only what nothing names and has lain a day: a file in an entry,
// an avatar, a file just come (its entry on the way) and one uploaded again
// stay.
func TestGCKeepsWhatIsNamedOrYoung(t *testing.T) {
	s := openTest(t, t.TempDir())
	put := func(name, data string) string {
		ref, err := blob.Put(s.dir, name, strings.NewReader(data), "")
		if err != nil {
			t.Fatal(err)
		}
		return blob.File(ref.Sha, ref.Name)
	}
	named, avatar, old, again := put("a.txt", "named"), put("me.png", "face"), put("old.txt", "old"), put("again.txt", "again")
	mustPost(t, s, "", "r1", "msg", fold.MsgBody{Files: []blob.FileRef{{Name: "a.txt", Sha: strings.TrimSuffix(named, ".txt")}}})
	if _, err := fold.SetPerson(s.dir, "alice", &avatar, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	dayAgo := time.Now().Add(-25 * time.Hour)
	for _, f := range []string{named, avatar, old, again} {
		os.Chtimes(blob.Path(s.dir, f), dayAgo, dayAgo)
	}
	put("again.txt", "again")
	young := put("young.txt", "young")
	if n, size, err := GC(s.dir, false, time.Now()); err != nil || n != 1 || size != 3 || !blob.Has(s.dir, old) {
		t.Fatalf("dry run: %d files, %d bytes, %v; want old.txt alone, kept", n, size, err)
	}
	if n, _, err := GC(s.dir, true, time.Now()); err != nil || n != 1 || blob.Has(s.dir, old) {
		t.Fatalf("gc --yes: %d files, %v; want old.txt gone", n, err)
	}
	// Settings set aside as unreadable keep their pictures; a feed that cannot be read leaves unknown what it names.
	os.Rename(fold.PeoplePath(s.dir), fold.PeoplePath(s.dir)+".bad")
	if n, _, err := GC(s.dir, true, time.Now()); err != nil || n != 0 {
		t.Fatalf("the avatar of a people.json set aside: %d files gone, %v", n, err)
	}
	os.Chtimes(blob.Path(s.dir, young), dayAgo, dayAgo)
	os.MkdirAll(filepath.Join(s.dir, "rooms", "r", "x.jsonl"), 0o700)
	if n, _, err := GC(s.dir, true, time.Now()); err == nil || n != 0 {
		t.Fatalf("with a feed that cannot be read: %d files gone, %v", n, err)
	}
	for _, f := range []string{named, avatar, again, young} {
		if !blob.Has(s.dir, f) {
			t.Fatalf("%s went", f)
		}
	}
	if n, _, err := GC(t.TempDir(), true, time.Now()); err != nil || n != 0 {
		t.Fatalf("a Crew with no files yet: %d, %v", n, err)
	}
}
