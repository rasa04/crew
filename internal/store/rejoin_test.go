package store

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/journal"
)

// ~/.crew put back from an older copy, and written to before it met the other device, which holds what the copy lacks:
// both have it all in the end, what was said since the copy after it, an edit still its message's, and every entry
// keeps its place over a restart.
func TestAFeedOfAnOlderCopyIsOneAgain(t *testing.T) {
	dir, old := t.TempDir(), t.TempDir()
	mac, pc := openTest(t, dir), openTest(t, t.TempDir())
	mac.Join("bot")
	mustPost(t, mac, "", "r", "msg", fold.MsgBody{Text: "before"})
	mustPost(t, mac, "bot", "r", "msg", fold.MsgBody{Text: "bot before"})
	if err := os.CopyFS(old, os.DirFS(dir)); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"lost 1", "lost 2", "lost 3"} {
		mustPost(t, mac, "", "r", "msg", fold.MsgBody{Text: s})
	}
	mustPost(t, mac, "bot", "r", "msg", fold.MsgBody{Text: "bot lost"})
	if _, err := pc.Ingest(allLines(mac), "mac"); err != nil {
		t.Fatal(err)
	}

	mac = openTest(t, old)
	said := mustPost(t, mac, "", "r", "msg", fold.MsgBody{Text: "new"})
	mustPost(t, mac, "", "r", "msg", fold.MsgBody{Text: "new, edited", Edits: said.ID})
	mustPost(t, mac, "bot", "r", "msg", fold.MsgBody{Text: "bot new"}) // as many as it lost: the numbers alone show nothing
	// Rounds as syncOnce goes: each side brings what the other's heads say it lacks.
	bring := func(from, to *Store, via string, heads map[string]map[string]uint64) (failed bool) {
		for room, authors := range from.Heads() {
			for a, seq := range authors {
				if has := heads[room][a]; has < seq {
					_, err := to.Ingest(from.FeedAfter(room, a, has, 1000), via)
					failed = failed || err != nil
				}
			}
		}
		return failed
	}
	rounds := 0
	for more := true; more; rounds++ {
		if rounds > 5 {
			t.Fatal("the two do not come to one")
		}
		heads, _ := mac.HeadsFor("pc")
		more = bring(pc, mac, "pc", heads)
		more = bring(mac, pc, "mac", pc.Heads()) || more
	}
	want := []string{"before", "bot before", "lost 1", "lost 2", "lost 3", "bot lost", "bot new", "new"}
	for name, s := range map[string]*Store{"the mac": mac, "the other device": pc, "the mac after a restart": openTest(t, old)} {
		got := texts(s, "r")
		for _, w := range want {
			if strings.Count(got+"|", ":"+w+"|") != 1 {
				t.Errorf("%s: %q is there %d times: %s", name, w, strings.Count(got+"|", ":"+w+"|"), got)
			}
		}
		if strings.Index(got, ":new") < strings.Index(got, ":lost 3") {
			t.Errorf("%s: what was said since stands before what was lost: %s", name, got)
		}
		id := s.fold.Room("r").Log[slices.IndexFunc(s.fold.Room("r").Log, func(r *fold.Rec) bool { return strings.Contains(string(r.Body), `"new"`) })].ID
		if e := s.fold.Room("r").Edited[id]; len(e) != 1 {
			t.Errorf("%s: the message has %d edits, not its one", name, len(e))
		}
	}
	verifyFeeds(t, old)
	was := arrived(mac)
	for i, r := range mac.all {
		if r.Pos != uint64(i)+1 {
			t.Fatalf("the entry at %d says it is at %d", i+1, r.Pos)
		}
	}
	if now := arrived(openTest(t, old)); !slices.Equal(was, now) {
		t.Fatalf("after a restart the entries stand\n%v\nthey stood\n%v", shorts(now), shorts(was))
	}
}

// Two devices that hold two different ways of a feed: it takes one of them and stays with it, whatever the other
// brings; a guest's way, who may be behind, gives place to a device of this person's.
func TestAFeedOfTwoWaysStaysWithOne(t *testing.T) {
	dir := t.TempDir()
	mac := openTest(t, dir)
	mustPost(t, mac, "", "r", "msg", fold.MsgBody{Text: "before"})
	way := func(text string) [][]byte {
		twin := t.TempDir()
		if err := os.CopyFS(twin, os.DirFS(dir)); err != nil {
			t.Fatal(err)
		}
		s := openTest(t, twin)
		mustPost(t, s, "", "r", "msg", fold.MsgBody{Text: text})
		return feedOf(s, "r", "alice")
	}
	one, two, three := way("one"), way("two"), way("three")
	mac.fold.Devices["pc"], mac.fold.Devices["laptop"] = true, true
	mustPost(t, mac, "", "r", "msg", fold.MsgBody{Text: "here"})
	head := func() string {
		f := mac.FeedAfter(journal.RoomID("r"), mac.fold.Owner.Pub, uint64(len(one)-1), 1)
		return string(f[0])
	}
	for _, step := range []struct {
		via  string
		way  [][]byte
		want string // whose entry stands where the ways part
	}{{"guest", one, "one"}, {"other guest", two, "one"}, {"pc", two, "two"}, {"laptop", three, "two"}, {"guest", one, "two"}} {
		if _, err := mac.Ingest(step.way, step.via); err == nil {
			t.Errorf("%s: the ways part, and nobody is told", step.via)
		}
		if got := head(); !strings.Contains(got, `"`+step.want+`"`) {
			t.Fatalf("after %s: %s stands, not %s", step.via, got, step.want)
		}
	}
	if got := texts(mac, "r"); strings.Count(got, "msg:here") != 1 || strings.Count(got, "msg:one") != 1 {
		t.Fatalf("said here, and taken from the guest: %s", got)
	}
}
