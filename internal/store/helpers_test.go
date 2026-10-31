package store

import (
	"bufio"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/journal"
)

// The track the fixtures' cards walk, as a plugin would give it: Crew has none of its own.
func init() {
	fold.TrackSteps = []string{"todo", "work", "ai", "build", "e2e", "audit", "qa", "ship", "prod", "accepted"}
}

func openTest(t testing.TB, dir string) *Store {
	t.Helper()
	t.Setenv("CREW_OWNER", "alice")
	s, err := Open(dir, Trust{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func mustPost(t testing.TB, s *Store, as, room, kind string, body any) View {
	t.Helper()
	v, err := tryPost(s, as, room, kind, body)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func tryPost(s *Store, as, room, kind string, body any) (View, error) {
	b, _ := json.Marshal(body)
	return s.Post(PostReq{As: as, Room: room, Kind: kind, Body: b})
}

// verifyFeeds checks every line under dir: signature by the author named in
// the file name, and an unbroken seq/prev chain.
func verifyFeeds(t *testing.T, dir string) int {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join(dir, "rooms", "*", "*.jsonl"))
	n := 0
	for _, f := range files {
		pub, _ := hex.DecodeString(strings.TrimSuffix(filepath.Base(f), ".jsonl"))
		fh, err := os.Open(f)
		if err != nil {
			t.Fatal(err)
		}
		var head fold.FeedHead
		sc := bufio.NewScanner(fh)
		for sc.Scan() {
			var st journal.Stored
			if err := json.Unmarshal(sc.Bytes(), &st); err != nil {
				t.Fatalf("%s: %v", f, err)
			}
			sig, _ := hex.DecodeString(st.Sig)
			if !ed25519.Verify(pub, st.E, sig) {
				t.Fatalf("%s: bad signature at seq %d", f, head.Seq+1)
			}
			var e journal.Entry
			json.Unmarshal(st.E, &e)
			if e.Seq != head.Seq+1 || e.Prev != head.ID {
				t.Fatalf("%s: chain breaks at seq %d", f, e.Seq)
			}
			sum := sha256.Sum256(st.E)
			head = fold.FeedHead{Head: journal.Head{Seq: e.Seq, ID: hex.EncodeToString(sum[:])}}
			n++
		}
		fh.Close()
	}
	return n
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func texts(s *Store, room string) string {
	st, err := s.RoomState(room, 100)
	if err != nil {
		return ""
	}
	var out []string
	for _, v := range st.Entries {
		var b fold.MsgBody
		json.Unmarshal(v.Body, &b)
		out = append(out, v.Kind+":"+b.Text)
	}
	return strings.Join(out, "|")
}

// feedOf is every line of one author's feed in a room of s.
func feedOf(s *Store, room, name string) [][]byte {
	return s.FeedAfter(journal.RoomID(room), s.fold.PubOf(name), 0, 1000)
}

// allLines is every line of s, feed by feed.
func allLines(s *Store) [][]byte {
	var lines [][]byte
	for room, authors := range s.Heads() {
		for author := range authors {
			lines = append(lines, s.FeedAfter(room, author, 0, 1000)...)
		}
	}
	return lines
}

// pcOf opens the person's other device, whose login is another name, each
// device listing the other.
func pcOf(t *testing.T, mac *Store) *Store {
	t.Helper()
	t.Setenv("CREW_OWNER", "Abdurasul")
	pc, err := Open(t.TempDir(), Trust{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pc.Close() })
	mac.fold.Devices[pc.fold.Owner.Pub], pc.fold.Devices[mac.fold.Owner.Pub] = true, true
	return pc
}

// to: whom a message or a question went to.
func to(v View) []string {
	var b struct{ To []string }
	json.Unmarshal(v.Body, &b)
	return b.To
}
