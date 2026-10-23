package api

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rasa04/crew/internal/blob"
	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/store/storetest"
)

func TestFilesTravelToPeers(t *testing.T) {
	a, b, ca, cb := pair(t)
	files, err := blob.Attach(ca.Dir, []string{writeTemp(t, "shot.png", strings.Repeat("p", blob.MaxSize))}) // the largest a page takes
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ca.Write("", "r1", "msg", fold.MsgBody{Text: "look", Files: files}); err != nil {
		t.Fatal(err)
	}
	storetest.Eventually(t, "a's file on b", func() bool { return blob.Has(b.Dir, files[0].Sha+".png") })
	back, err := blob.Attach(cb.Dir, []string{writeTemp(t, "report.pdf", "%PDF")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cb.Write("", "r1", "msg", fold.MsgBody{Files: back}); err != nil {
		t.Fatal(err)
	}
	storetest.Eventually(t, "b's file on a", func() bool { return blob.Has(a.Dir, back[0].Sha+".pdf") })
}

func TestFileThePeerRefusesHoldsBackOnlyItsFeed(t *testing.T) {
	a, b, ca, _ := pair(t)
	// b cannot store files, as a peer with a full disk or an older crew.
	if err := os.WriteFile(filepath.Join(b.Dir, "blobs"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	files, err := blob.Attach(ca.Dir, []string{writeTemp(t, "shot.png", "pixels")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ca.Write("", "r1", "msg", fold.MsgBody{Text: "look", Files: files}); err != nil {
		t.Fatal(err)
	}
	if _, err := ca.Write("", "r2", "msg", fold.MsgBody{Text: "elsewhere"}); err != nil {
		t.Fatal(err)
	}
	storetest.Eventually(t, "the link up with r1 lagging and r2 on b", func() bool {
		st := a.peers.States()[0]
		return st.Connected && strings.Contains(st.Error, "/peer/blob/") && strings.Contains(storetest.Texts(b.Store, "r2"), "elsewhere")
	})
}

// A file cut short by a crash is not sent as it is: it goes, and its feed syncs on.
func TestCutFileDoesNotHoldBackItsFeed(t *testing.T) {
	a, b, ca, _ := pair(t)
	files, err := blob.Attach(ca.Dir, []string{writeTemp(t, "shot.png", "pixels")})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(blob.Path(ca.Dir, files[0].Sha+".png"), []byte("pix"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ca.Write("", "r1", "msg", fold.MsgBody{Text: "look", Files: files}); err != nil {
		t.Fatal(err)
	}
	storetest.Eventually(t, "the message on b", func() bool { return fmt.Sprint(b.Store.Heads()) == fmt.Sprint(a.Store.Heads()) })
	if blob.Has(ca.Dir, files[0].Sha+".png") {
		t.Fatal("the cut file stayed")
	}
}
