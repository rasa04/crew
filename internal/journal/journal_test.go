package journal

import (
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// A feed takes its author's entries alone: a line of another room or author, signed as it should be, or one changed after
// it was signed is told of and left out, and costs none but itself.
func TestAFeedTakesItsAuthorsEntriesAlone(t *testing.T) {
	keys, room := map[string]ed25519.PrivateKey{}, strings.Repeat("a", 32)
	var who [2]string
	for i := range who {
		pub, key, _ := ed25519.GenerateKey(nil)
		who[i] = hex.EncodeToString(pub)
		keys[who[i]] = key
	}
	sign := func(e Entry) (line string, id string) {
		e.V, e.Kind, e.Body = 1, "msg", json.RawMessage(`{"text":"hi"}`)
		b, id, err := Sign(e, keys[e.Author])
		if err != nil {
			t.Fatal(err)
		}
		return string(b), id
	}
	one, id := sign(Entry{Room: room, Author: who[0], Seq: 1})
	next := Entry{Room: room, Author: who[0], Seq: 2, Prev: id}
	two, last := sign(next)
	with := func(change func(*Entry)) string { e := next; change(&e); line, _ := sign(e); return line }
	path := filepath.Join(t.TempDir(), who[0]+".jsonl")
	for what, line := range map[string]string{
		"another room's":   with(func(e *Entry) { e.Room = strings.Repeat("b", 32) }),
		"another author's": with(func(e *Entry) { e.Author = who[1] }),
		"changed":          strings.Replace(two, "hi", "no", 1),
		"signed by none":   two[:strings.Index(two, `,"sig"`)] + "}\n",
		"no entry":         "{}\n",
		"no line":          "\n",
	} {
		os.WriteFile(path, []byte(one+line+two), 0o600)
		ls, head, err := ReadFeed(path, room)
		if err == nil || head != (Head{Seq: 2, ID: last}) || len(ls) != 2 || string(ls[1].Raw)+"\n" != two {
			t.Errorf("%s: %d entries, head %+v, %v", what, len(ls), head, err)
		}
		if b, _ := os.ReadFile(path); string(b) != one+line+two {
			t.Errorf("%s: the file was changed", what)
		}
	}
	os.WriteFile(path, []byte(one+two+one[:20]), 0o600) // a crash mid-append
	if ls, head, err := ReadFeed(path, room); err != nil || head != (Head{Seq: 2, ID: last}) || len(ls) != 2 || string(ls[1].Raw)+"\n" != two {
		t.Errorf("read whole: %d entries, head %+v, %v", len(ls), head, err)
	}
	if b, _ := os.ReadFile(path); string(b) != one+two {
		t.Error("the cut line is still there: the next one runs into it")
	}
	if _, head, err := ReadFeed(path+"x", room); err == nil || !head.Broken {
		t.Errorf("a feed that cannot be read, %v: written to, seq 1 again would fork it", err)
	}
	st, _, _ := Decode([]byte(one))
	if !st.Signed(who[0]) || st.Signed(who[1]) || st.Signed(who[0][:62]) || st.Signed("not hex") {
		t.Error("whose signature it is")
	}
}

// A line is on the disk whole or not at all: one whose sync failed is cut back, or the retry's would come after it.
func TestAppendLineIsWholeOrNothing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "feed")
	full := errors.New("no space left on device")
	fails, syncs := func(*os.File) error { return full }, 0
	works := func(*os.File) error { syncs++; return nil }
	for _, x := range []struct {
		last []byte
		line string
		sync func(*os.File) error
		err  error
		want string
	}{{nil, "one\n", works, nil, "one\n"}, {[]byte("one"), "two\n", fails, full, "one\n"}, {[]byte("one"), "three\n", nil, nil, "one\nthree\n"},
		{[]byte("one"), "four\n", works, ErrReplaced, "one\nthree\n"}, {nil, "first\n", works, ErrReplaced, "one\nthree\n"}} {
		err := AppendLine(path, x.last, []byte(x.line), x.sync)
		if b, _ := os.ReadFile(path); err != x.err || string(b) != x.want {
			t.Errorf("%q: %v, the file holds %q", x.line, err, b)
		}
	}
	if err := SyncPath(path, works); err != nil || syncs != 2 {
		t.Errorf("synced %d times: %v", syncs, err)
	}
	if err := SyncPath(path, fails); err != full {
		t.Errorf("a sync that failed: %v", err)
	}
	if SyncPath(path+"x", works) == nil || AppendLine(filepath.Join(path, "x"), nil, nil, nil) == nil {
		t.Error("no file, no word of it")
	}
}

// The order entries came in outlives a damaged order file: a line of it that is none, or is of an entry not here, stops
// nothing; an entry it lacks comes last, and is in it from then on.
func TestArrivalOfADamagedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "order")
	keys := []Key{{"r", "a", 1}, {"r", "a", 2}, {"r", "b", 1}, {"q", "a", 1}}
	os.WriteFile(path, []byte("r b 1\n\nr a\nr a 1 x\nr gone 7\nq a 1\nr b 1\nr a x\nr a 1\nr a"), 0o600)
	want := []int{3, 2, 0, 1}
	for range 2 { // as it read it, and as it wrote it
		if got, _ := Arrival(path, keys); !slices.Equal(got, want) {
			t.Fatalf("the order %v, want %v", got, want)
		}
		if b, _ := os.ReadFile(path); string(b) != "q a 1\nr b 1\nr a 1\nr a 2\n" {
			t.Fatalf("the file: %q", b)
		}
	}
}

// Two devices that write at one count of the clock agree whose write is last: by the author, each on its own.
func TestOneOrderOnEveryDevice(t *testing.T) {
	for _, c := range []struct {
		l     uint64
		a     string
		curL  uint64
		curA  string
		newer bool
	}{{2, "a", 1, "b", true}, {1, "b", 2, "a", false}, {1, "b", 1, "a", true}, {1, "a", 1, "b", false}, {1, "a", 1, "a", false}} {
		if got := Newer(c.l, c.a, c.curL, c.curA); got != c.newer {
			t.Errorf("%d %s over %d %s: %v", c.l, c.a, c.curL, c.curA, got)
		}
		if got := Before(&Entry{Lamport: c.curL, Author: c.curA}, &Entry{Lamport: c.l, Author: c.a}); got != c.newer {
			t.Errorf("%d %s before %d %s: %v", c.curL, c.curA, c.l, c.a, got)
		}
	}
	for s, ok := range map[string]bool{"ab12": true, "ab1": false, "ab1234": false, "../x": false, "ab1g": false, "": false} {
		if IsHexID(s, 4) != ok {
			t.Errorf("%q is a name for a folder: %v", s, !ok)
		}
	}
}
