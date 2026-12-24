package store

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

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

// What comes back is news here and what is said again is not: an agent that read on past the words said since the copy,
// and one that listens, each hear what was lost once, and the words they had once.
func TestRejoinedWordsAreHeardOnce(t *testing.T) {
	dir, old := t.TempDir(), t.TempDir()
	mac, pc := openTest(t, dir), openTest(t, t.TempDir())
	mac.Join("away")
	mac.Join("here")
	mustPost(t, mac, "", "r", "msg", fold.MsgBody{Text: "before", To: []string{"away", "here"}})
	if err := os.CopyFS(old, os.DirFS(dir)); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"lost 1", "lost 2"} {
		mustPost(t, mac, "", "r", "msg", fold.MsgBody{Text: s, To: []string{"away", "here"}})
	}
	if _, err := pc.Ingest(allLines(mac), "mac"); err != nil {
		t.Fatal(err)
	}

	mac = openTest(t, old)
	_, live := mac.Subscribe(Filter{For: "here"}, mac.Pos())
	mustPost(t, mac, "", "r", "msg", fold.MsgBody{Text: "new", To: []string{"away", "here"}})
	mac.Heard(Filter{For: "away"}, mac.Pos())
	hear := func(vs ...View) (out []string) {
		for _, v := range vs {
			var b fold.MsgBody
			json.Unmarshal(v.Body, &b)
			out = append(out, b.Text)
			mac.Heard(Filter{For: "here"}, v.Pos)
		}
		return out
	}
	got := map[string][]string{"here": hear(<-live.C), "away": nil}
	if _, err := mac.Ingest(allLines(pc), "pc"); err == nil {
		t.Fatal("the ways part, and nobody is told")
	}
	for len(live.C) > 0 {
		got["here"] = append(got["here"], hear(<-live.C)...)
	}
	mac.Unsubscribe(live)
	for restarted := range 2 { // its watch starts again, then the daemon under it
		for n := range got {
			vs, sb := mac.Subscribe(Filter{For: n}, mac.Resume(n))
			got[n] = append(got[n], hear(vs...)...)
			mac.Heard(Filter{For: n}, mac.Pos())
			mac.Unsubscribe(sb)
		}
		if restarted == 0 {
			mac.SaveWaits()
			mac = openTest(t, old)
		}
	}
	for n, want := range map[string][]string{"away": {"lost 1", "lost 2"}, "here": {"new", "lost 1", "lost 2"}} {
		if !slices.Equal(got[n], want) {
			t.Errorf("%s heard %q, not %q", n, got[n], want)
		}
	}
}

// What two said since the copy goes on as it went: a question answered stays answered, a reply is in its thread, and a
// card's field holds what was written last, whichever feed is made one again first.
func TestWhatWasSaidSinceTheCopyKeepsItsOrder(t *testing.T) {
	for _, first := range []string{"alice", "bot"} {
		t.Run(first+" first", func(t *testing.T) {
			dir, old := t.TempDir(), t.TempDir()
			mac, pc := openTest(t, dir), openTest(t, t.TempDir())
			mac.Join("bot")
			mustPost(t, mac, "", "r", "msg", fold.MsgBody{Text: "before"})
			mustPost(t, mac, "bot", "r", "msg", fold.MsgBody{Text: "bot before"})
			if err := os.CopyFS(old, os.DirFS(dir)); err != nil {
				t.Fatal(err)
			}
			mustPost(t, mac, "bot", "r", "msg", fold.MsgBody{Text: "bot lost"})
			mustPost(t, mac, "", "r", "msg", fold.MsgBody{Text: "lost"})
			if _, err := pc.Ingest(allLines(mac), "mac"); err != nil {
				t.Fatal(err)
			}

			mac = openTest(t, old)
			mac.fold.Devices["pc"] = true
			said := mustPost(t, mac, "bot", "r", "msg", fold.MsgBody{Text: "bot new"})
			ask := mustPost(t, mac, "bot", "r", "ask", fold.AskBody{Text: "yes?", To: []string{"alice"}})
			mustPost(t, mac, "", "r", "card", fold.CardBody{Fields: map[string]string{"note": "1", "todo": "2"}})
			mustPost(t, mac, "bot", "r", "card", fold.CardBody{Fields: map[string]string{"note": "2"}})
			mustPost(t, mac, "", "r", "answer", fold.AnswerBody{Ask: ask.ID, Text: "yes"})
			mustPost(t, mac, "", "r", "msg", fold.MsgBody{Text: "in the thread", Thread: said.ID})
			mustPost(t, mac, "", "r", "card", fold.CardBody{Fields: map[string]string{"topic": "since"}})
			heads := pc.Heads()[journal.RoomID("r")]
			for round := 0; ; round++ { // as the peer brings them, feed by feed
				if round > 3 {
					t.Fatal("the feeds do not come to one")
				}
				told, _ := mac.HeadsFor("pc")
				failed := false
				for _, a := range []string{first, map[string]string{"alice": "bot", "bot": "alice"}[first]} {
					pub := mac.fold.PubOf(a)
					if told := told[journal.RoomID("r")][pub]; told < heads[pub] {
						_, err := mac.Ingest(pc.FeedAfter(journal.RoomID("r"), pub, told, 1000), "pc")
						failed = failed || err != nil
					}
				}
				if !failed {
					break
				}
			}
			if got := texts(mac, "r"); !strings.Contains(got, ":lost") || !strings.Contains(got, "bot lost") {
				t.Fatalf("what was lost is not back: %s", got)
			}
			if _, err := pc.Ingest(allLines(mac), "mac"); err != nil {
				t.Fatal(err)
			}
			for name, s := range map[string]*Store{"the mac": mac, "the other device": pc, "the mac after a restart": openTest(t, old)} {
				st, err := s.RoomState("r", 100)
				if err != nil {
					t.Fatal(err)
				}
				if len(st.Asks) > 0 {
					t.Errorf("%s: the question answered is open again", name)
				}
				if st.Card["note"] != "2" {
					t.Errorf("%s: the card's note is %q, not the last written", name, st.Card["note"])
				}
				id := st.Entries[slices.IndexFunc(st.Entries, func(v View) bool { return strings.Contains(string(v.Body), "bot new") })].ID
				if vs, _ := s.Thread("r", id); len(vs) != 2 {
					t.Errorf("%s: the thread has %d entries, not the message and its reply", name, len(vs))
				}
			}
		})
	}
}

// An entry said again is found by the id it had: an agent has it in its context, a page left open has it in its forms.
func TestAnEntrySaidAgainAnswersToItsOldID(t *testing.T) {
	dir, old := t.TempDir(), t.TempDir()
	mac, pc := openTest(t, dir), openTest(t, t.TempDir())
	mac.Join("bot")
	mustPost(t, mac, "bot", "r", "msg", fold.MsgBody{Text: "before"})
	if err := os.CopyFS(old, os.DirFS(dir)); err != nil {
		t.Fatal(err)
	}
	mustPost(t, mac, "bot", "r", "msg", fold.MsgBody{Text: "lost"})
	if _, err := pc.Ingest(allLines(mac), "mac"); err != nil {
		t.Fatal(err)
	}

	mac = openTest(t, old)
	task := mustPost(t, mac, "bot", "r", "task", fold.TaskBody{State: "working", Text: "long"})
	said := mustPost(t, mac, "bot", "r", "msg", fold.MsgBody{Text: "new"})
	ask := mustPost(t, mac, "bot", "r", "ask", fold.AskBody{Text: "yes?", To: []string{"alice"}})
	if _, err := mac.Ingest(allLines(pc), "pc"); err == nil {
		t.Fatal("the ways part, and nobody is told")
	}
	mustPost(t, mac, "", "r", "answer", fold.AnswerBody{Ask: ask.ID, Text: "yes"})
	mustPost(t, mac, "", "r", "msg", fold.MsgBody{Text: "in the thread", Thread: said.ID})
	mustPost(t, mac, "bot", "r", "msg", fold.MsgBody{Text: "edited", Edits: journal.Short(said.ID)})
	mustPost(t, mac, "bot", "r", "task", fold.TaskBody{Task: task.ID, State: "completed"})
	st, err := mac.RoomState("r", 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Asks) > 0 || len(st.Tasks) != 1 || st.Tasks[0].State != "completed" {
		t.Errorf("open questions %v, tasks %+v", st.Asks, st.Tasks)
	}
	if vs, err := mac.Thread("r", said.ID); len(vs) != 3 {
		t.Errorf("the thread is %d entries, not the message, its reply and its edit: %v", len(vs), err)
	}
}

// A feed that a full disk kept from being made one again is tried once more: as long as the peer's, its heads show nothing.
func TestAFeedAFullDiskKeptApartIsTriedAgain(t *testing.T) {
	dir, old := t.TempDir(), t.TempDir()
	mac, pc := openTest(t, dir), openTest(t, t.TempDir())
	mustPost(t, mac, "", "r", "msg", fold.MsgBody{Text: "before"})
	if err := os.CopyFS(old, os.DirFS(dir)); err != nil {
		t.Fatal(err)
	}
	mustPost(t, mac, "", "r", "msg", fold.MsgBody{Text: "lost"})
	if _, err := pc.Ingest(allLines(mac), "mac"); err != nil {
		t.Fatal(err)
	}
	mac = openTest(t, old)
	mac.fold.Devices["pc"] = true
	mustPost(t, mac, "", "r", "msg", fold.MsgBody{Text: "new"})
	id, pub := journal.RoomID("r"), mac.fold.Owner.Pub
	round := func() {
		if told, _ := mac.HeadsFor("pc"); told[id][pub] < pc.Heads()[id][pub] {
			mac.Ingest(pc.FeedAfter(id, pub, told[id][pub], 1000), "pc")
		}
	}
	feeds := filepath.Join(old, "rooms", id)
	os.Chmod(feeds, 0o500)
	round()
	os.Chmod(feeds, 0o700)
	round()
	if got := texts(mac, "r"); !strings.HasSuffix(got, "msg:before|msg:lost|msg:new") {
		t.Fatalf("the feed stays apart: %s", got)
	}
	verifyFeeds(t, old)
}

// The agent came into the room after the copy was made: the entry that let it in is back last of all, and what was said to all meanwhile is still to it.
func TestWordsToAllBeforeAMemberIsBackAreToIt(t *testing.T) {
	dir, old := t.TempDir(), t.TempDir()
	mac, pc := openTest(t, dir), openTest(t, t.TempDir())
	mac.Join("bot")
	mustPost(t, mac, "", "r", "msg", fold.MsgBody{Text: "before"})
	if err := os.CopyFS(old, os.DirFS(dir)); err != nil {
		t.Fatal(err)
	}
	if err := mac.Enter("bot", []string{"r"}); err != nil {
		t.Fatal(err)
	}
	if _, err := pc.Ingest(allLines(mac), "mac"); err != nil {
		t.Fatal(err)
	}

	mac = openTest(t, old)
	if err := mac.Enter("bot", []string{"r"}); err != nil {
		t.Fatal(err)
	}
	at := mac.Pos()
	mustPost(t, mac, "", "r", "msg", fold.MsgBody{Text: "new", To: []string{"all"}})
	if _, err := mac.Ingest(allLines(pc), "pc"); err == nil {
		t.Fatal("the ways part, and nobody is told")
	}
	backlog, sb := mac.Subscribe(Filter{For: "bot"}, at)
	mac.Unsubscribe(sb)
	if len(backlog) != 1 {
		t.Errorf("the agent hears %v, not the words said to all", backlog)
	}
}

// The other way holds the very same entries, said again by a twin: nothing is taken back, but their ids are others, and the room's questions go by them.
func TestTwinsOfAFeedAreFoldedAnew(t *testing.T) {
	dir, twin := t.TempDir(), t.TempDir()
	s := openTest(t, dir)
	s.Join("bot")
	mustPost(t, s, "bot", "r", "msg", fold.MsgBody{Text: "before"})
	s.Close()
	if err := os.CopyFS(twin, os.DirFS(dir)); err != nil {
		t.Fatal(err)
	}
	a, b, at := openTest(t, dir), openTest(t, twin), time.Now()
	a.now, b.now = func() time.Time { return at }, func() time.Time { return at }
	mustPost(t, b, "", "other", "msg", fold.MsgBody{Text: "its clock is ahead"})
	ask := fold.AskBody{Text: "yes?", To: []string{"alice"}}
	mustPost(t, a, "bot", "r", "ask", ask)
	theirs := mustPost(t, b, "bot", "r", "ask", ask)
	if _, err := a.Ingest(allLines(b), "pc"); err == nil {
		t.Fatal("the ways part, and nobody is told")
	}
	st, err := a.RoomState("r", 100)
	if err != nil || len(st.Asks) != 1 || st.Asks[0].ID != theirs.ID {
		t.Errorf("open questions %+v, not the one #%s the feed holds: %v", st.Asks, theirs.ID, err)
	}
}
