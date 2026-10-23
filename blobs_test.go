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

	"github.com/rasa04/crew/internal/blob"
	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/store/storetest"
)

func TestFilesTravelToPeers(t *testing.T) {
	a, b, ca, cb := pair(t)
	files, err := blob.Attach(ca.dir, []string{writeTemp(t, "shot.png", strings.Repeat("p", blob.MaxSize))}) // the largest a page takes
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ca.write("", "r1", "msg", fold.MsgBody{Text: "look", Files: files}); err != nil {
		t.Fatal(err)
	}
	storetest.Eventually(t, "a's file on b", func() bool { return blob.Has(b.dir, files[0].Sha+".png") })
	back, err := blob.Attach(cb.dir, []string{writeTemp(t, "report.pdf", "%PDF")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cb.write("", "r1", "msg", fold.MsgBody{Files: back}); err != nil {
		t.Fatal(err)
	}
	storetest.Eventually(t, "b's file on a", func() bool { return blob.Has(a.dir, back[0].Sha+".pdf") })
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
	storetest.Eventually(t, "the link up with r1 lagging and r2 on b", func() bool {
		st := a.peerStates()[0]
		return st.Connected && strings.Contains(st.Error, "/peer/blob/") && strings.Contains(storetest.Texts(b.store, "r2"), "elsewhere")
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
	storetest.Eventually(t, "b's message on a", func() bool { return fmt.Sprint(a.store.Heads()) == fmt.Sprint(b.store.Heads()) })
	os.Remove(blobs)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	defer func() { cancel(); <-done }()
	p := &peerClient{s: a.store, dir: a.dir, conf: peerDial{Addr: b.peerAddr, Pub: b.store.OwnerKey()}, hc: &http.Client{}}
	go func() { p.syncOnce(ctx, func(func(*peerState)) {}); close(done) }()
	storetest.Eventually(t, "the file fetched in the next round", func() bool { return blob.Has(a.dir, file) })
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
	storetest.Eventually(t, "the message on b", func() bool { return fmt.Sprint(b.store.Heads()) == fmt.Sprint(a.store.Heads()) })
	if blob.Has(ca.dir, files[0].Sha+".png") {
		t.Fatal("the cut file stayed")
	}
}

// A file the listener lacks reaches it from the dialer within a round: the
// heads answer names it and the dialer puts it, of the rooms its dial carries
// only.
func TestListenerGetsItsMissingFileFromTheDialer(t *testing.T) {
	aDir, bDir := t.TempDir(), t.TempDir()
	a := storetest.Open(t, aDir) // dials, carrying r1 alone
	b := storetest.Open(t, bDir) // listens
	var files []string
	for _, room := range []string{"r1", "r2"} {
		refs, err := blob.Attach(aDir, []string{writeTemp(t, room+".png", room)})
		if err != nil {
			t.Fatal(err)
		}
		storetest.MustPost(t, a, "", room, "msg", fold.MsgBody{Files: refs})
		files = append(files, blob.File(refs[0].Sha, refs[0].Name))
	}
	// The entries reached b from a device that lacked their files.
	if _, err := b.Ingest(storetest.Lines(a), "peer"); err != nil {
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
	storetest.Eventually(t, "r1's file on b", func() bool { return caughtUp.Load() && blob.Has(bDir, files[0]) })
	if blob.Has(bDir, files[1]) {
		t.Fatal("a file of a room the dial does not carry went to the listener")
	}
}
