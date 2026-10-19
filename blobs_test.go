package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBlobNamesAndChecks(t *testing.T) {
	dir := t.TempDir()
	ref, err := putBlob(dir, "Shot.PNG", strings.NewReader("png bytes"), "")
	if err != nil {
		t.Fatal(err)
	}
	if ref.Name != "Shot.PNG" || ref.Type != "image/png" || ref.Size != 9 || !hasBlob(dir, ref.Sha+".png") {
		t.Fatalf("ref = %+v", ref)
	}
	if blobFile(ref.Sha, "../../x.sh;rm") != ref.Sha {
		t.Fatal("a strange extension went into a blob name")
	}
	if _, err := putBlob(dir, "a.txt", strings.NewReader("other"), ref.Sha); err == nil {
		t.Fatal("bytes that do not match the hash were stored")
	}
}

func TestMessageWithFiles(t *testing.T) {
	s := openTest(t, t.TempDir())
	ref, err := putBlob(s.dir, "log.txt", strings.NewReader("boom"), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tryPost(s, "", "r1", "msg", msgBody{Files: []fileRef{{Name: "x.png", Sha: strings.Repeat("ab", 32)}}}); err == nil {
		t.Fatal("a message named a file that is not here")
	}
	v := mustPost(t, s, "", "r1", "msg", msgBody{Files: []fileRef{ref}}) // no text: the file is the message
	if got := blobsOf(v.raw); len(got) != 1 || got[0] != ref.Sha+".txt" {
		t.Fatalf("blobsOf = %v", got)
	}
}

func TestFilesTravelToPeers(t *testing.T) {
	a, b, ca, cb := pair(t)
	files, err := attach(ca.dir, []string{writeTemp(t, "shot.png", strings.Repeat("p", maxBlob))}) // the largest a page takes
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ca.write("", "r1", "msg", msgBody{Text: "look", Files: files}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "a's file on b", func() bool { return hasBlob(b.store.dir, files[0].Sha+".png") })
	back, err := attach(cb.dir, []string{writeTemp(t, "report.pdf", "%PDF")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cb.write("", "r1", "msg", msgBody{Files: back}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "b's file on a", func() bool { return hasBlob(a.store.dir, back[0].Sha+".pdf") })
}

func TestFileThePeerRefusesHoldsBackOnlyItsFeed(t *testing.T) {
	a, b, ca, _ := pair(t)
	// b cannot store files, as a peer with a full disk or an older veche.
	if err := os.WriteFile(filepath.Join(b.store.dir, "blobs"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	files, err := attach(ca.dir, []string{writeTemp(t, "shot.png", "pixels")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ca.write("", "r1", "msg", msgBody{Text: "look", Files: files}); err != nil {
		t.Fatal(err)
	}
	if _, err := ca.write("", "r2", "msg", msgBody{Text: "elsewhere"}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the link up with r1 lagging and r2 on b", func() bool {
		st := a.peerStates()[0]
		return st.Connected && strings.Contains(st.Error, "/peer/blob/") && strings.Contains(texts(b.store, "r2"), "elsewhere")
	})
}

func TestMissedFileIsFetchedNextRound(t *testing.T) {
	a, b, _, cb := pair(t)
	files, err := attach(cb.dir, []string{writeTemp(t, "shot.png", "pixels")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cb.write("", "r1", "msg", msgBody{Text: "look", Files: files}); err != nil {
		t.Fatal(err)
	}
	file := files[0].Sha + ".png"
	eventually(t, "b's file on a", func() bool { return hasBlob(a.store.dir, file) })
	os.Remove(blobPath(a.store.dir, file)) // as if the round broke off while fetching it
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	defer func() { cancel(); <-done }()
	p := &peerClient{s: a.store, conf: peerDial{Addr: b.peerAddr, Pub: b.store.owner.pub}, hc: &http.Client{}}
	go func() { p.syncOnce(ctx, func(func(*peerState)) {}); close(done) }()
	eventually(t, "the file fetched in the next round", func() bool { return hasBlob(a.store.dir, file) })
}

func writeTemp(t *testing.T, name, data string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestPlacedPictures(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "shot.png")
	os.WriteFile(src, []byte("png"), 0o644)
	refs, err := attach(dir, []string{src})
	if err != nil {
		t.Fatal(err)
	}
	file := blobFile(refs[0].Sha, refs[0].Name)
	text := placeAttached("before\n![the bug]("+src+")\nafter", []string{src}, refs)
	if text != "before\n![the bug]("+file+")\nafter" {
		t.Fatalf("not placed: %q", text)
	}
	other := fileRef{Name: "log.txt", Sha: strings.Repeat("a", 64)}
	got, rest := placedPictures(dir, text, append(refs, other))
	if want := "before\n![the bug](" + blobPath(dir, file) + ")\nafter"; got != want {
		t.Fatalf("agent text %q, want %q", got, want)
	}
	if len(rest) != 1 || rest[0].Name != "log.txt" {
		t.Fatalf("left to list: %v", rest)
	}
	// a picture of another message stays as it was written
	if got, _ := placedPictures(dir, "![x]("+other.Sha+".png)", refs); got != "![x]("+other.Sha+".png)" {
		t.Fatalf("foreign picture rewritten: %q", got)
	}
}

// A file cut short by a crash is not sent as it is: it goes, and its feed syncs on.
func TestCutFileDoesNotHoldBackItsFeed(t *testing.T) {
	a, b, ca, _ := pair(t)
	files, err := attach(ca.dir, []string{writeTemp(t, "shot.png", "pixels")})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(blobPath(ca.dir, files[0].Sha+".png"), []byte("pix"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ca.write("", "r1", "msg", msgBody{Text: "look", Files: files}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the message on b", func() bool { return fmt.Sprint(b.store.Heads()) == fmt.Sprint(a.store.Heads()) })
	if hasBlob(ca.dir, files[0].Sha+".png") {
		t.Fatal("the cut file stayed")
	}
}
