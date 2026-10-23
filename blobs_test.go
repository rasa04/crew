package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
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

func TestFilesTravelToPeers(t *testing.T) {
	a, b, ca, cb := pair(t)
	files, err := blob.Attach(ca.dir, []string{writeTemp(t, "shot.png", strings.Repeat("p", blob.MaxSize))}) // the largest a page takes
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ca.write("", "r1", "msg", fold.MsgBody{Text: "look", Files: files}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "a's file on b", func() bool { return blob.Has(b.dir, files[0].Sha+".png") })
	back, err := blob.Attach(cb.dir, []string{writeTemp(t, "report.pdf", "%PDF")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cb.write("", "r1", "msg", fold.MsgBody{Files: back}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "b's file on a", func() bool { return blob.Has(a.dir, back[0].Sha+".pdf") })
}

func TestFileThePeerRefusesHoldsBackOnlyItsFeed(t *testing.T) {
	a, b, ca, _ := pair(t)
	// b cannot store files, as a peer with a full disk or an older crew.
	if err := os.WriteFile(filepath.Join(b.dir, "blobs"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	files, err := blob.Attach(ca.dir, []string{writeTemp(t, "shot.png", "pixels")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ca.write("", "r1", "msg", fold.MsgBody{Text: "look", Files: files}); err != nil {
		t.Fatal(err)
	}
	if _, err := ca.write("", "r2", "msg", fold.MsgBody{Text: "elsewhere"}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the link up with r1 lagging and r2 on b", func() bool {
		st := a.peerStates()[0]
		return st.Connected && strings.Contains(st.Error, "/peer/blob/") && strings.Contains(texts(b.store, "r2"), "elsewhere")
	})
}

func TestMissedFileIsFetchedNextRound(t *testing.T) {
	a, b, _, cb := pair(t)
	// a cannot store files when the message comes, as with a full disk.
	blobs := filepath.Join(a.dir, "blobs")
	if err := os.WriteFile(blobs, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	files, err := blob.Attach(cb.dir, []string{writeTemp(t, "shot.png", "pixels")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cb.write("", "r1", "msg", fold.MsgBody{Text: "look", Files: files}); err != nil {
		t.Fatal(err)
	}
	file := files[0].Sha + ".png"
	eventually(t, "b's message on a", func() bool { return fmt.Sprint(a.store.Heads()) == fmt.Sprint(b.store.Heads()) })
	os.Remove(blobs)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	defer func() { cancel(); <-done }()
	p := &peerClient{s: a.store, dir: a.dir, conf: peerDial{Addr: b.peerAddr, Pub: b.store.OwnerKey()}, hc: &http.Client{}}
	go func() { p.syncOnce(ctx, func(func(*peerState)) {}); close(done) }()
	eventually(t, "the file fetched in the next round", func() bool { return blob.Has(a.dir, file) })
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
	for _, f := range []string{named, avatar, again, young} {
		if !blob.Has(s.dir, f) {
			t.Fatalf("%s went", f)
		}
	}
}

func writeTemp(t *testing.T, name, data string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// A file cut short by a crash is not sent as it is: it goes, and its feed syncs on.
func TestCutFileDoesNotHoldBackItsFeed(t *testing.T) {
	a, b, ca, _ := pair(t)
	files, err := blob.Attach(ca.dir, []string{writeTemp(t, "shot.png", "pixels")})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(blob.Path(ca.dir, files[0].Sha+".png"), []byte("pix"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ca.write("", "r1", "msg", fold.MsgBody{Text: "look", Files: files}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the message on b", func() bool { return fmt.Sprint(b.store.Heads()) == fmt.Sprint(a.store.Heads()) })
	if blob.Has(ca.dir, files[0].Sha+".png") {
		t.Fatal("the cut file stayed")
	}
}

// A file the listener lacks reaches it from the dialer within a round: the
// heads answer names it and the dialer puts it, of the rooms its dial carries
// only.
func TestListenerGetsItsMissingFileFromTheDialer(t *testing.T) {
	aDir, bDir := t.TempDir(), t.TempDir()
	a := openTest(t, aDir) // dials, carrying r1 alone
	b := openTest(t, bDir) // listens
	var files []string
	for _, room := range []string{"r1", "r2"} {
		refs, err := blob.Attach(aDir, []string{writeTemp(t, room+".png", room)})
		if err != nil {
			t.Fatal(err)
		}
		mustPost(t, a, "", room, "msg", fold.MsgBody{Files: refs})
		files = append(files, blob.File(refs[0].Sha, refs[0].Name))
	}
	// The entries reached b from a device that lacked their files.
	if _, err := b.Ingest(allLines(a), "peer"); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(peerAuth((&daemon{store: b, dir: bDir}).peerRoutes(), func(k string) (*scope, bool) { return nil, k == a.OwnerKey() }))
	defer srv.Close()
	p := &peerClient{s: a, dir: aDir, conf: peerDial{Addr: srv.Listener.Addr().String(), Pub: b.OwnerKey(), Room: "r1"}, hc: &http.Client{}}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	defer func() { cancel(); <-done }()
	var caughtUp atomic.Bool
	go func() {
		p.syncOnce(ctx, func(f func(*peerState)) {
			var st peerState
			if f(&st); st.Connected {
				caughtUp.Store(true)
			}
		})
		close(done)
	}()
	eventually(t, "r1's file on b", func() bool { return caughtUp.Load() && blob.Has(bDir, files[0]) })
	if blob.Has(bDir, files[1]) {
		t.Fatal("a file of a room the dial does not carry went to the listener")
	}
}
