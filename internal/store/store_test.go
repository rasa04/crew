package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"unsafe"

	"github.com/rasa04/crew/internal/fold"
)

func TestFeedsSurviveReopen(t *testing.T) {
	dir := t.TempDir()
	s := openTest(t, dir)
	if _, err := s.Join("bot"); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		mustPost(t, s, "", "r1", "msg", fold.MsgBody{Text: "hi", To: []string{"bot"}})
		mustPost(t, s, "bot", "r1", "msg", fold.MsgBody{Text: "yo"})
	}
	// room + 2 members + 6 messages
	if n := verifyFeeds(t, dir); n != 9 {
		t.Fatalf("lines = %d, want 9", n)
	}

	s2 := openTest(t, dir)
	mustPost(t, s2, "bot", "r1", "msg", fold.MsgBody{Text: "after reopen"})
	st, err := s2.RoomState("r1", 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Entries) != 7 {
		t.Fatalf("entries = %d, want 7 messages (room and member entries are hidden)", len(st.Entries))
	}
	for i := 1; i < len(st.Entries); i++ {
		if st.Entries[i].Pos <= st.Entries[i-1].Pos {
			t.Fatal("entries out of order")
		}
	}
	if last := st.Entries[6]; last.From != "bot" || !strings.Contains(string(last.Body), "after reopen") {
		t.Fatalf("last entry = %+v", last)
	}
	verifyFeeds(t, dir)
}

func TestPartialTailIsCut(t *testing.T) {
	dir := t.TempDir()
	s := openTest(t, dir)
	mustPost(t, s, "", "r1", "msg", fold.MsgBody{Text: "one"})
	files, _ := filepath.Glob(filepath.Join(dir, "rooms", "*", s.fold.Owner.Pub+".jsonl"))
	f, _ := os.OpenFile(files[0], os.O_WRONLY|os.O_APPEND, 0)
	f.WriteString(`{"e":{"v":1,"room"`)
	f.Close()

	s2 := openTest(t, dir)
	mustPost(t, s2, "", "r1", "msg", fold.MsgBody{Text: "two"})
	if n := verifyFeeds(t, dir); n != 4 {
		t.Fatalf("lines = %d, want 4", n)
	}
}

// A line damaged on the disk, by another program or a hand, costs itself alone: it is not taken in, the ones after it
// stand under their numbers, the feed takes more, and all of that is so after a restart too. A peer that has the feed
// whole takes what is new.
func TestADamagedLineCostsItselfAlone(t *testing.T) {
	for _, c := range []struct {
		name, was, is, want string
		bad                 bool // the file is kept aside: its end is cut
	}{
		{"in the middle", `"two"`, `"too"`, "msg:one|msg:three|msg:four", false},
		{"no line at all", `{"text":"two"`, "\n\x00\x00{", "msg:one|msg:three|msg:four", false},
		{"the last", `"three"`, `"tree"`, "msg:one|msg:two|msg:four", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			s, peer := openTest(t, dir), openTest(t, t.TempDir())
			for _, w := range []string{"one", "two", "three"} {
				mustPost(t, s, "", "r1", "msg", fold.MsgBody{Text: w})
			}
			if _, err := peer.Ingest(allLines(s), "mac"); err != nil {
				t.Fatal(err)
			}
			path := s.feedPath(s.fold.Room("r1").ID, s.fold.Owner.Pub)
			b, _ := os.ReadFile(path)
			if err := os.WriteFile(path, bytes.Replace(b, []byte(c.was), []byte(c.is), 1), 0o600); err != nil {
				t.Fatal(err)
			}
			s2 := openTest(t, dir)
			mustPost(t, s2, "", "r1", "msg", fold.MsgBody{Text: "four"})
			if got := texts(s2, "r1"); got != c.want {
				t.Fatalf("%s, want %s", got, c.want)
			}
			if got := texts(openTest(t, dir), "r1"); got != c.want {
				t.Fatalf("after a restart %s, want %s", got, c.want)
			}
			if _, err := os.Stat(path + ".bad"); (err == nil) != c.bad {
				t.Fatalf("the file put aside: %v", err)
			}
			if !c.bad {
				if _, err := peer.Ingest(s2.FeedAfter(s.fold.Room("r1").ID, s.fold.Owner.Pub, 5, 10), "mac"); err != nil || texts(peer, "r1") != "msg:one|msg:two|msg:three|msg:four" {
					t.Fatalf("the peer has %s: %v", texts(peer, "r1"), err)
				}
			}
		})
	}
}

func TestUnreadableFeedRefusesWrites(t *testing.T) {
	dir := t.TempDir()
	s := openTest(t, dir)
	mustPost(t, s, "", "r1", "msg", fold.MsgBody{Text: "one"})
	files, _ := filepath.Glob(filepath.Join(dir, "rooms", "*", s.fold.Owner.Pub+".jsonl"))
	// A directory in its place reads as damaged everywhere; chmod 0 does not stop root or Windows.
	os.Rename(files[0], files[0]+".x")
	os.Mkdir(files[0], 0o700)
	s2 := openTest(t, dir)
	os.Remove(files[0]) // fixed while the daemon runs
	os.Rename(files[0]+".x", files[0])
	if _, err := tryPost(s2, "", "r1", "msg", fold.MsgBody{Text: "two"}); err == nil || !strings.Contains(err.Error(), "damaged") {
		t.Fatalf("err = %v, want the feed blocked until a restart reads it", err)
	}
}

func TestBodyLimitIsMeasuredAsStored(t *testing.T) {
	s := openTest(t, t.TempDir())
	// 20 KB from the page grows past 64 KiB once < is escaped, and peers refuse it.
	body := json.RawMessage(`{"text":"` + strings.Repeat("<", 20000) + `"}`)
	if _, err := s.Post(PostReq{Room: "r1", Kind: "msg", Body: body}); err == nil || !strings.HasSuffix(err.Error(), "attach the long part as a file") || len(s.Rooms()) != 0 {
		t.Fatalf("err = %v, rooms %d: want a refusal that says what to do, before anything is written", err, len(s.Rooms()))
	}
}

func TestLease(t *testing.T) {
	dir := t.TempDir()
	s := openTest(t, dir)
	s.Join("bot")
	base := time.Now()
	s.now = func() time.Time { return base }

	mustPost(t, s, "", "stand", "lease", fold.LeaseBody{Op: "take", TTL: 60, Note: "build"})
	_, err := tryPost(s, "bot", "stand", "lease", fold.LeaseBody{Op: "take"})
	var busy *fold.BusyError
	if !errors.As(err, &busy) || busy.Holder != "alice" || busy.Res != "stand" {
		t.Fatalf("err = %v, want busy by alice", err)
	}
	if _, err := tryPost(s, "bot", "stand", "lease", fold.LeaseBody{Op: "release"}); err == nil {
		t.Fatal("bot released alice's lease")
	}
	mustPost(t, s, "", "stand", "lease", fold.LeaseBody{Op: "release"})
	mustPost(t, s, "bot", "stand", "lease", fold.LeaseBody{Op: "take", TTL: 60})

	s.now = func() time.Time { return base.Add(2 * time.Minute) }
	mustPost(t, s, "", "stand", "lease", fold.LeaseBody{Op: "take", TTL: 3600})

	// Replay must land on the same holder.
	s2 := openTest(t, dir)
	st, _ := s2.RoomState("stand", 1)
	if len(st.Leases) != 1 || st.Leases[0].Holder != "alice" {
		t.Fatalf("leases after reopen = %+v", st.Leases)
	}
}

func TestAnswers(t *testing.T) {
	s := openTest(t, t.TempDir())
	s.Join("bot")
	s.Join("carl")
	ask := mustPost(t, s, "bot", "r1", "ask", fold.AskBody{Text: "rebuild?", To: []string{"alice"}, Options: []string{"yes", "no"}})
	if _, err := tryPost(s, "carl", "", "answer", fold.AnswerBody{Ask: ask.ID[:6], Text: "yes"}); err == nil {
		t.Fatal("carl answered a question addressed to alice")
	}
	if v := mustPost(t, s, "", "", "answer", fold.AnswerBody{Ask: ask.ID[:6], Text: "yes"}); v.Asked == nil || v.Asked.ID != ask.ID || v.Asked.Text != "rebuild?" {
		t.Fatalf("the answer does not say what it answers: %+v", v.Asked)
	}
	if _, err := tryPost(s, "", "", "answer", fold.AnswerBody{Ask: ask.ID[:6], Text: "no"}); err == nil {
		t.Fatal("answered twice")
	}
	st, _ := s.RoomState("r1", 10)
	if len(st.Asks) != 0 {
		t.Fatalf("open asks = %d", len(st.Asks))
	}
}

func TestEdits(t *testing.T) {
	s := openTest(t, t.TempDir())
	s.Join("bot")
	s.Join("carl")
	msg := mustPost(t, s, "bot", "r1", "msg", fold.MsgBody{Text: "paste this: v1", To: []string{"alice"}})
	if _, err := tryPost(s, "carl", "r1", "msg", fold.MsgBody{Text: "mine", Edits: msg.ID[:6]}); err == nil || !strings.Contains(err.Error(), "only its writer") {
		t.Fatalf("carl edited bot's message: err = %v", err)
	}
	if _, err := tryPost(s, "bot", "r1", "msg", fold.MsgBody{Text: "v2", To: []string{"alice"}, Edits: msg.ID[:6]}); err == nil {
		t.Fatal("an edit took recipients: it would wake them")
	}
	edit := mustPost(t, s, "bot", "r1", "msg", fold.MsgBody{Text: "paste this: v2", Edits: msg.ID[:6]})
	again := mustPost(t, s, "bot", "r1", "msg", fold.MsgBody{Text: "paste this: v3", Edits: edit.ID[:6]})
	for _, v := range []View{edit, again} {
		var b fold.MsgBody
		if json.Unmarshal(v.Body, &b); b.Edits != msg.ID || len(b.To) != 0 {
			t.Fatalf("an edit is not a version of the first message, or wakes someone: %+v", b)
		}
	}
}

func TestAskReplaces(t *testing.T) {
	s := openTest(t, t.TempDir())
	s.Join("bot")
	s.Join("carl")
	old := mustPost(t, s, "bot", "r1", "ask", fold.AskBody{Text: "a and b?", To: []string{"alice"}})
	if _, err := tryPost(s, "bot", "r1", "ask", fold.AskBody{Text: "a and b?", To: []string{"alice"}}); err == nil || !strings.Contains(err.Error(), "already asked") {
		t.Fatalf("the same question twice: err = %v", err)
	}
	if _, err := tryPost(s, "carl", "r1", "ask", fold.AskBody{Text: "mine", To: []string{"alice"}, Replaces: old.ID[:6]}); err == nil {
		t.Fatal("carl replaced bot's question")
	}
	mustPost(t, s, "bot", "r1", "ask", fold.AskBody{Text: "a?", To: []string{"alice"}, Replaces: old.ID[:6]})
	if asks := s.OpenAsks("alice"); len(asks) != 1 || asks[0].Text != "a?" {
		t.Fatalf("open asks = %+v", asks)
	}
	if _, err := tryPost(s, "", "", "answer", fold.AnswerBody{Ask: old.ID[:6], Text: "yes"}); err == nil || !strings.Contains(err.Error(), "replaced") {
		t.Fatalf("answering the replaced question: err = %v", err)
	}
	if _, err := tryPost(s, "bot", "r1", "ask", fold.AskBody{Text: "again", To: []string{"alice"}, Replaces: old.ID[:6]}); err == nil {
		t.Fatal("replaced a question that is already closed")
	}
}

// An observer mirroring alice's questions hears them close, whoever closes
// them; alice's own listener does not hear her own answer.
func TestObserverHearsAsksClose(t *testing.T) {
	s := openTest(t, t.TempDir())
	s.Join("bot")
	s.Join("carl")
	_, own := s.Subscribe(Filter{For: "alice"}, s.Pos())
	_, obs := s.Subscribe(Filter{For: "alice", Closes: true}, s.Pos())
	heard := func(sb *Sub) (kinds []string) {
		for {
			select {
			case v := <-sb.ch:
				kinds = append(kinds, v.Kind)
			case <-time.After(100 * time.Millisecond):
				return kinds
			}
		}
	}
	q1 := mustPost(t, s, "bot", "r1", "ask", fold.AskBody{Text: "one?", To: []string{"alice"}})
	mustPost(t, s, "", "r1", "answer", fold.AnswerBody{Ask: q1.ID, Text: "yes"}) // alice, on the page
	q2 := mustPost(t, s, "bot", "r1", "ask", fold.AskBody{Text: "two?", To: []string{"alice"}})
	mustPost(t, s, "bot", "r1", "answer", fold.AnswerBody{Ask: q2.ID, Text: "неактуально"}) // its asker drops it
	q3 := mustPost(t, s, "bot", "r1", "ask", fold.AskBody{Text: "three?", To: []string{"alice"}})
	mustPost(t, s, "bot", "r1", "ask", fold.AskBody{Text: "three, better?", To: []string{"alice"}, Replaces: q3.ID})
	q5 := mustPost(t, s, "bot", "r1", "ask", fold.AskBody{Text: "carl?", To: []string{"carl"}})
	mustPost(t, s, "carl", "r1", "answer", fold.AnswerBody{Ask: q5.ID, Text: "no"})
	if got := strings.Join(heard(obs), " "); got != "ask answer ask answer ask ask" {
		t.Errorf("the observer heard %s", got)
	}
	if got := strings.Join(heard(own), " "); got != "ask ask ask ask" {
		t.Errorf("alice heard %s", got)
	}
}

func TestRecipientsAreChecked(t *testing.T) {
	s := openTest(t, t.TempDir())
	s.Join("bot")
	if _, err := tryPost(s, "", "r1", "msg", fold.MsgBody{Text: "hi", To: []string{"bott"}}); err == nil || !strings.Contains(err.Error(), "bot") {
		t.Fatalf("err = %v, want unknown recipient listing bot", err)
	}
	s.Join("gone")
	mustPost(t, s, "bot", "r2", "msg", fold.MsgBody{Text: "hi"})
	if _, err := tryPost(s, "", "r2", "msg", fold.MsgBody{Text: "hi", To: []string{"reviewer"}}); err == nil || !strings.HasSuffix(err.Error(), "in r2: alice, bot") {
		t.Fatalf("err = %v, want who is in the room and no one else", err)
	}
	if v, err := tryPost(s, "", "r1", "msg", fold.MsgBody{Text: "hi", To: []string{"@bot"}}); err != nil || !v.New {
		t.Fatalf("the write that made a room: %+v %v", v, err)
	}
	if v, _ := tryPost(s, "", "r1", "msg", fold.MsgBody{Text: "again"}); v.New {
		t.Fatal("a second write called its room new")
	}
	if _, err := tryPost(s, "", "r1", "msg", fold.MsgBody{Text: "hi", To: []string{"BOT"}}); err == nil || !strings.Contains(err.Error(), "did you mean bot?") {
		t.Fatalf("err = %v, want the name in its case", err)
	}
	if _, err := s.Join("Bot"); err == nil || !strings.Contains(err.Error(), "join as bot") {
		t.Fatalf("join differing only by case: %v", err)
	}
	if _, err := s.Join("alice"); err == nil {
		t.Fatal("an agent took the human's name")
	}
	if _, err := tryPost(s, "alice", "r1", "msg", fold.MsgBody{Text: "as the human"}); err == nil {
		t.Fatal("wrote as the human by naming them")
	}
}

func TestCardLastWriterWins(t *testing.T) {
	s := openTest(t, t.TempDir())
	s.Join("bot")
	mustPost(t, s, "", "r1", "card", fold.CardBody{Fields: map[string]string{"branch": "a", "stand": "1"}})
	mustPost(t, s, "bot", "r1", "card", fold.CardBody{Fields: map[string]string{"branch": "b", "stand": ""}})
	st, _ := s.RoomState("r1", 1)
	if st.Card["branch"] != "b" || len(st.Card) != 1 {
		t.Fatalf("card = %v", st.Card)
	}
}

func TestTasks(t *testing.T) {
	s := openTest(t, t.TempDir())
	s.Join("bot")
	v := mustPost(t, s, "bot", "r1", "task", fold.TaskBody{State: "working", Text: "e2e", Progress: "0/5"})
	mustPost(t, s, "bot", "r1", "task", fold.TaskBody{Task: v.ID[:6], State: "working", Progress: "3/5"})
	if _, err := tryPost(s, "bot", "r1", "task", fold.TaskBody{State: "done", Text: "e2e"}); err == nil || !strings.Contains(err.Error(), "must be one of") {
		t.Fatalf("an unknown state: %v", err)
	}
	st, _ := s.RoomState("r1", 1)
	if len(st.Tasks) != 1 || st.Tasks[0].Progress != "3/5" || st.Tasks[0].Title != "e2e" {
		t.Fatalf("tasks = %+v", st.Tasks)
	}
	if _, err := tryPost(s, "bot", v.ID[:8], "task", fold.TaskBody{State: "completed", Text: "done"}); err == nil || !strings.Contains(err.Error(), "is a task of r1") {
		t.Fatalf("a task's id for its room: %v", err)
	}
}

// Agents leave the state out of a task they start or tell the progress of: ten times of ten the next call said working.
func TestTaskStateLeftOut(t *testing.T) {
	s := openTest(t, t.TempDir())
	s.Join("bot")
	state := func() string { st, _ := s.RoomState("r1", 1); return st.Tasks[0].State }
	v := mustPost(t, s, "bot", "r1", "task", fold.TaskBody{Text: "e2e"})
	if got := state(); got != "working" {
		t.Fatalf("a new task is %q", got)
	}
	mustPost(t, s, "bot", "r1", "task", fold.TaskBody{Task: v.ID, State: "input-required"})
	mustPost(t, s, "bot", "r1", "task", fold.TaskBody{Task: v.ID, Progress: "3/5"})
	if got := state(); got != "input-required" {
		t.Fatalf("its progress made the task %q", got)
	}
}

func TestSubscribeWakesAddressee(t *testing.T) {
	s := openTest(t, t.TempDir())
	s.Join("bot")
	s.Join("carl")
	ask := mustPost(t, s, "bot", "r1", "ask", fold.AskBody{Text: "go?", To: []string{"alice"}})
	_, sb := s.Subscribe(Filter{For: "bot"}, s.Pos())
	defer s.Unsubscribe(sb)

	mustPost(t, s, "", "r1", "msg", fold.MsgBody{Text: "not for you", To: []string{"carl"}})
	mustPost(t, s, "bot", "r1", "msg", fold.MsgBody{Text: "own", To: []string{"bot"}})
	mustPost(t, s, "", "r1", "msg", fold.MsgBody{Text: "for you", To: []string{"bot"}})
	mustPost(t, s, "", "", "answer", fold.AnswerBody{Ask: ask.ID, Text: "go"})

	var got []string
	for len(sb.ch) > 0 {
		v := <-sb.ch
		got = append(got, v.Kind)
	}
	if strings.Join(got, ",") != "msg,answer" {
		t.Fatalf("woken by %v, want msg,answer", got)
	}

	backlog, sb2 := s.Subscribe(Filter{For: "bot"}, 0)
	s.Unsubscribe(sb2)
	if len(backlog) != 2 {
		t.Fatalf("backlog = %d, want 2", len(backlog))
	}
}

func TestAnswerWakesAskerOnAnotherDevice(t *testing.T) {
	a, b := openTest(t, t.TempDir()), openTest(t, t.TempDir())
	a.fold.Devices[b.fold.Owner.Pub], b.fold.Devices[a.fold.Owner.Pub] = true, true
	a.Join("pa")
	mustPost(t, a, "pa", "r", "msg", fold.MsgBody{Text: "here"})
	b.Ingest(append(feedOf(a, "r", "alice"), feedOf(a, "r", "pa")...), "peer")
	ask := mustPost(t, b, "", "r", "ask", fold.AskBody{Text: "go?", To: []string{"pa"}}) // asked from the other device
	a.Ingest(feedOf(b, "r", "alice"), "peer")
	_, sb := a.Subscribe(Filter{For: "alice"}, a.Pos())
	defer a.Unsubscribe(sb)
	mustPost(t, a, "pa", "", "answer", fold.AnswerBody{Ask: ask.ID, Text: "going"})
	if len(sb.ch) != 1 || a.Rooms()[0].ForMe != 1 {
		t.Fatalf("woken %d times, for the human %d: want the answer", len(sb.ch), a.Rooms()[0].ForMe)
	}
	// The human closes a question they asked on the other device.
	ask = mustPost(t, b, "", "r", "ask", fold.AskBody{Text: "still?", To: []string{"pa"}})
	a.Ingest(feedOf(b, "r", "alice"), "peer")
	if _, err := tryPost(a, "", "r", "answer", fold.AnswerBody{Ask: ask.ID, Text: "never mind"}); err != nil {
		t.Fatalf("asker's other device cannot close the question: %v", err)
	}
}

func TestMentionsRoute(t *testing.T) {
	s := openTest(t, t.TempDir())
	s.Join("bot")
	s.Join("carl")
	mustPost(t, s, "bot", "r1", "msg", fold.MsgBody{Text: "in"})
	_, sb := s.Subscribe(Filter{For: "bot"}, s.Pos())
	defer s.Unsubscribe(sb)
	_, sc := s.Subscribe(Filter{For: "carl"}, s.Pos())
	defer s.Unsubscribe(sc)

	if v := mustPost(t, s, "", "r1", "msg", fold.MsgBody{Text: "@bot, rebuild please"}); !slices.Equal(to(v), []string{"bot"}) {
		t.Fatalf("mention not routed: %v", to(v))
	}
	mustPost(t, s, "", "r1", "msg", fold.MsgBody{Text: "everyone stop; mail me at a@carl.io"})
	mustPost(t, s, "carl", "r1", "msg", fold.MsgBody{Text: "just a note"})
	if _, err := tryPost(s, "", "r1", "msg", fold.MsgBody{Text: "@bott hi"}); err == nil {
		t.Fatal("unknown mention accepted")
	}
	if len(sb.ch) != 2 {
		t.Fatalf("bot woken %d times, want 2 (mention + human to all)", len(sb.ch))
	}
	if len(sc.ch) != 0 {
		t.Fatalf("carl woken %d times; he is not in r1 and the email is not a mention", len(sc.ch))
	}
	st, _ := s.RoomState("r1", 1)
	var names []string
	for _, m := range st.Members {
		names = append(names, m.Name+"/"+m.Kind)
	}
	if strings.Join(names, ",") != "alice/human,bot/agent,carl/agent" {
		t.Fatalf("members = %v", names)
	}
	// A loop's output is not its words: an @ in a log line wakes nobody.
	s.join("lp", "loop")
	if _, err := tryPost(s, "lp", "r1", "msg", fold.MsgBody{Text: "Cannot find module '@types/node' for @bot"}); err != nil || len(sb.ch) != 2 {
		t.Fatalf("a loop's output was read for mentions: %v, bot woken %d times", err, len(sb.ch))
	}
}

func TestMuteIsTheHumans(t *testing.T) {
	dir := t.TempDir()
	s := openTest(t, dir)
	s.Join("bot")
	s.Join("carl")
	mustPost(t, s, "bot", "r1", "msg", fold.MsgBody{Text: "here"})
	_, sb := s.Subscribe(Filter{For: "bot"}, s.Pos())
	defer s.Unsubscribe(sb)

	// An agent is woken by what is addressed to it: it has nothing to mute.
	if _, err := tryPost(s, "bot", "r1", "mute", fold.MuteBody{On: true}); err == nil {
		t.Fatal("an agent muted a room")
	}
	mustPost(t, s, "carl", "r1", "msg", fold.MsgBody{Text: "@bot ping"})
	if n := len(sb.ch); n != 1 {
		t.Fatalf("bot woken %d times by a message to it, want 1", n)
	}
	st, _ := s.RoomState("r1", 1)
	for _, m := range st.Members {
		if m.Name == "bot" && m.Muted {
			t.Fatalf("bot = %+v, want not muted", m)
		}
	}

	// The human mutes a room for themself; it survives a restart.
	mustPost(t, s, "", "r1", "mute", fold.MuteBody{On: true})
	if rs := s.Rooms(); !slices.ContainsFunc(rs, func(r RoomInfo) bool { return r.Name == "r1" && r.Muted }) {
		t.Fatalf("rooms = %+v, want r1 muted", rs)
	}
	s2 := openTest(t, dir)
	if rs := s2.Rooms(); !slices.ContainsFunc(rs, func(r RoomInfo) bool { return r.Name == "r1" && r.Muted }) {
		t.Fatalf("after reopen rooms = %+v, want r1 still muted", rs)
	}
}

func TestLeaseWaitersHearWhenFree(t *testing.T) {
	synctest.Test(t, func(t *testing.T) { // its leases run out on the bubble's clock, at once
		s := openTest(t, t.TempDir())
		for _, n := range []string{"a1", "a2"} {
			if _, err := s.Join(n); err != nil {
				t.Fatal(err)
			}
		}
		mustPost(t, s, "a1", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take", TTL: 600})
		_, sb := s.Subscribe(Filter{For: "a2"}, s.Pos())
		notice := func() string {
			t.Helper()
			select {
			case v := <-sb.ch:
				if v.Kind != "notice" {
					t.Fatalf("got %s", v.Kind)
				}
				var b fold.MsgBody
				json.Unmarshal(v.Body, &b)
				return b.Text
			case <-time.After(3 * time.Second):
				t.Fatal("no notice")
			}
			return ""
		}
		var busy *fold.BusyError
		if _, err := tryPost(s, "a2", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take"}); !errors.As(err, &busy) {
			t.Fatalf("want busy, got %v", err)
		}
		mustPost(t, s, "a1", "r", "lease", fold.LeaseBody{Res: "m4", Op: "release"})
		if got := notice(); !strings.HasPrefix(got, "m4 is free (released by a1)") {
			t.Fatalf("release notice %q", got)
		}
		time.Sleep(fold.TurnTime + time.Second) // a2 lets its turn pass: a1 may take it again
		// A lease nobody releases still frees its waiters when it runs out, and
		// its holder hears that it no longer holds it.
		_, holder := s.Subscribe(Filter{For: "a1"}, s.Pos())
		mustPost(t, s, "a1", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take", TTL: 1})
		if _, err := tryPost(s, "a2", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take"}); !errors.As(err, &busy) {
			t.Fatalf("want busy, got %v", err)
		}
		if got := notice(); !strings.HasPrefix(got, "m4 is free (a1's lease ran out)") {
			t.Fatalf("expiry notice %q", got)
		}
		select {
		case v := <-holder.ch:
			if !strings.Contains(string(v.Body), "your lease on m4 ran out") {
				t.Fatalf("holder got %s", v.Body)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("the holder was not told its lease ran out")
		}
		s.Unsubscribe(holder)
		time.Sleep(fold.TurnTime + time.Second)
		// Between two waits nobody listens: the notice waits for the next one,
		// whatever its cursor, and goes out once.
		s.Unsubscribe(sb)
		mustPost(t, s, "a1", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take", TTL: 600})
		tryPost(s, "a2", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take"})
		mustPost(t, s, "a1", "r", "lease", fold.LeaseBody{Res: "m4", Op: "release"})
		cursor := s.Pos()
		mustPost(t, s, "a1", "other", "msg", fold.MsgBody{Text: "unread, in another room", To: []string{"a2"}})
		poll := func(f Filter, after uint64) []View { // what one wait gets
			backlog, sb := s.Subscribe(f, after)
			s.Unsubscribe(sb)
			return backlog
		}
		backlog := poll(Filter{For: "a2", Room: "r"}, cursor)
		if len(backlog) != 1 || backlog[0].Kind != "notice" || backlog[0].Pos != cursor {
			t.Fatalf("backlog %+v (a notice dated past the cursor would skip the other room)", backlog)
		}
		if again := poll(Filter{For: "a2"}, s.Pos()); len(again) != 0 {
			t.Fatalf("the notice came back: %+v", again)
		}
		// A wait returns the first event and leaves; a notice queued behind it
		// is not lost.
		time.Sleep(fold.TurnTime + time.Second)
		_, sb = s.Subscribe(Filter{For: "a2"}, s.Pos())
		mustPost(t, s, "a1", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take", TTL: 600})
		tryPost(s, "a2", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take"})
		mustPost(t, s, "a1", "r", "msg", fold.MsgBody{Text: "done with m4", To: []string{"a2"}})
		mustPost(t, s, "a1", "r", "lease", fold.LeaseBody{Res: "m4", Op: "release"})
		if v := <-sb.ch; v.Kind != "msg" {
			t.Fatalf("first event %s", v.Kind)
		}
		s.Unsubscribe(sb)
		if next := poll(Filter{For: "a2"}, s.Pos()); len(next) != 1 || next[0].Kind != "notice" {
			t.Fatalf("after the wait: %+v", next)
		}
		// With a second listener (the mod's watch) the notice reached it, so a
		// wait that leaves does not put it back for a second delivery.
		time.Sleep(fold.TurnTime + time.Second)
		_, watch := s.Subscribe(Filter{For: "a2"}, s.Pos())
		_, sb = s.Subscribe(Filter{For: "a2"}, s.Pos())
		mustPost(t, s, "a1", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take", TTL: 600})
		tryPost(s, "a2", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take"})
		mustPost(t, s, "a1", "r", "msg", fold.MsgBody{Text: "done again", To: []string{"a2"}})
		mustPost(t, s, "a1", "r", "lease", fold.LeaseBody{Res: "m4", Op: "release"})
		<-sb.ch
		s.Unsubscribe(sb)
		if next := poll(Filter{For: "a2"}, s.Pos()); len(next) != 0 {
			t.Fatalf("delivered twice: %+v", next)
		}
		if <-watch.ch; len(watch.ch) != 1 {
			t.Fatal("the watch did not get the notice")
		}
	})
}

func TestLeaseRenewedShorterFreesWaitersOnTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) { // its leases run out on the bubble's clock, at once
		s := openTest(t, t.TempDir())
		s.Join("a1")
		s.Join("a2")
		mustPost(t, s, "a1", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take", TTL: 7200})
		_, sb := s.Subscribe(Filter{For: "a2"}, s.Pos())
		defer s.Unsubscribe(sb)
		tryPost(s, "a2", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take"})
		mustPost(t, s, "a1", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take", TTL: 1})
		select {
		case v := <-sb.ch:
			if v.Kind != "notice" {
				t.Fatalf("got %s", v.Kind)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("the waiter heard nothing after the shortened lease ran out")
		}
	})
}

// A waiter that took the lease itself waits no longer: it is not told its
// own lease frees.
func TestLeaseWaiterThatTookItIsNotToldOfItsOwn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := openTest(t, t.TempDir())
		s.Join("a1")
		s.Join("a2")
		mustPost(t, s, "a1", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take", TTL: 1})
		tryPost(s, "a2", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take"}) // refused: a2 waits
		time.Sleep(time.Second)                                               // a1's lease is out, before the waiters' timer
		mustPost(t, s, "a2", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take", TTL: 600})
		_, sb := s.Subscribe(Filter{For: "a2"}, s.Pos())
		defer s.Unsubscribe(sb)
		time.Sleep(time.Second)
		synctest.Wait()
		mustPost(t, s, "a2", "r", "lease", fold.LeaseBody{Res: "m4", Op: "release"})
		select {
		case v := <-sb.ch:
			t.Fatalf("a2 told of its own lease: %s", v.Body)
		default:
		}
	})
}

// Those refused a resource are woken one at a time, in the order they asked.
// While the first one's turn lasts a take by anyone else but the human is
// refused, saying who is ahead; one that lets its turn pass leaves the line.
func TestLeaseLineWakesInTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := openTest(t, t.TempDir())
		subs := map[string]*Sub{}
		for _, n := range []string{"a1", "a2", "a3", "a4", "a5"} {
			s.Join(n)
			_, subs[n] = s.Subscribe(Filter{For: n}, s.Pos())
		}
		heard := func(n string) string {
			select {
			case v := <-subs[n].ch:
				var b fold.MsgBody
				json.Unmarshal(v.Body, &b)
				return b.Text
			default:
				return ""
			}
		}
		take := func(n string) error {
			_, err := tryPost(s, n, "r", "lease", fold.LeaseBody{Res: "m4", Op: "take"})
			return err
		}
		mustPost(t, s, "a1", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take", TTL: 600})
		take("a2")
		take("a3")
		if err := take("a2"); err == nil || strings.Contains(err.Error(), "before you") {
			t.Fatalf("asking again lost a2 its place: %v", err)
		}
		if err := take("a4"); err == nil || !strings.HasSuffix(err.Error(), "in line before you: a2, a3; you hear when it is your turn") {
			t.Fatalf("a4 refused: %v", err)
		}
		mustPost(t, s, "a1", "r", "lease", fold.LeaseBody{Res: "m4", Op: "release"})
		if a2, a3, a4 := heard("a2"), heard("a3"), heard("a4"); !strings.HasPrefix(a2, "m4 is free (released by a1); your turn") || a3 != "" || a4 != "" {
			t.Fatalf("a2 heard %q, a3 %q, a4 %q", a2, a3, a4)
		}
		var busy *fold.BusyError
		if err := take("a3"); !errors.As(err, &busy) || busy.Holder != "" || !strings.HasPrefix(err.Error(), "m4 is free, but it is a2's turn until") {
			t.Fatalf("a3 took a2's turn: %v", err)
		}
		if err := take("a5"); !errors.As(err, &busy) || !slices.Equal(busy.Ahead, []string{"a2", "a3", "a4"}) {
			t.Fatalf("a newcomer took a2's turn: %v", err)
		}
		mustPost(t, s, "a2", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take", TTL: 600})
		mustPost(t, s, "a2", "r", "lease", fold.LeaseBody{Res: "m4", Op: "release"})
		if a3, a4 := heard("a3"), heard("a4"); !strings.HasPrefix(a3, "m4 is free (released by a2)") || a4 != "" {
			t.Fatalf("after a2: a3 heard %q, a4 %q", a3, a4)
		}
		// The human may take it in a3's turn; a3 keeps its place.
		mustPost(t, s, "", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take", TTL: 600})
		mustPost(t, s, "", "r", "lease", fold.LeaseBody{Res: "m4", Op: "release"})
		if a3 := heard("a3"); !strings.HasPrefix(a3, "m4 is free (released by alice)") {
			t.Fatalf("after the human: a3 heard %q", a3)
		}
		time.Sleep(fold.TurnTime + time.Second) // a3 lets its turn pass
		if a3, a4 := heard("a3"), heard("a4"); a3 != "" || !strings.HasPrefix(a4, "m4 is free (a3 let its turn pass)") {
			t.Fatalf("after a3's turn: a3 heard %q, a4 %q", a3, a4)
		}
		if err := take("a3"); !errors.As(err, &busy) || !slices.Equal(busy.Ahead, []string{"a4", "a5"}) {
			t.Fatalf("a3 is not at the back of the line: %v", err)
		}
	})
}

func TestBrokenAgentKeyIsSetAside(t *testing.T) {
	dir := t.TempDir()
	s := openTest(t, dir)
	s.Join("bot")
	mustPost(t, s, "bot", "r", "msg", fold.MsgBody{Text: "the old key wrote here"})
	key := filepath.Join(dir, "keys", "bot.json")
	os.WriteFile(key, nil, 0o600) // a crash right after creating it
	s = openTest(t, dir)
	if _, err := os.Stat(key + ".broken"); err != nil {
		t.Fatal("the broken key was not set aside")
	}
	if _, err := s.Join("bot"); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "keys", "alice.json"), []byte("{"), 0o600)
	if _, err := Open(dir, Trust{}); err == nil {
		t.Fatal("opened without the human's key")
	}
}

// The removed names are replaced whole: written over in place, their file was empty for a moment at each removal, and
// a daemon killed then, or a full disk, forgot every removed agent: a tag started them again.
func TestDroppedNamesAreNeverHalfWritten(t *testing.T) {
	dir := t.TempDir()
	s := openTest(t, dir)
	saved := func() os.FileInfo {
		if err := s.saveDropped(); err != nil {
			t.Fatal(err)
		}
		st, err := os.Stat(filepath.Join(dir, "dropped.json"))
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	if os.SameFile(saved(), saved()) {
		t.Fatal("written over in place")
	}
}

// A removed agent started again is back in Crew once that is written: unwritten (a full disk), it said it joined, and the
// next daemon had it removed still and told it nothing.
func TestJoinOfARemovedOneIsWritten(t *testing.T) {
	dir := t.TempDir()
	s := openTest(t, dir)
	if _, err := s.Join("bot"); err != nil {
		t.Fatal(err)
	}
	if err := s.Drop("bot"); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "dropped.json")
	os.Remove(p)
	if err := os.Mkdir(p, 0o700); err != nil { // nothing is written over a folder
		t.Fatal(err)
	}
	if _, err := s.Join("bot"); err == nil {
		t.Error("joined, and would be removed again after a restart")
	}
	os.Remove(p)
	if _, err := s.Join("bot"); err != nil {
		t.Errorf("the join after the disk had room: %v", err)
	}
	if b, _ := os.ReadFile(p); strings.Contains(string(b), "bot") {
		t.Errorf("still removed: %s", b)
	}
}

// A key that did not reach the disk (it is full) leaves no file behind: the
// name's next join, once there is room, found the file there and was refused
// until the daemon restarted.
func TestJoinAfterAKeyThatDidNotLand(t *testing.T) {
	s := openTest(t, t.TempDir())
	s.fsync = func(*os.File) error { return errors.New("no space left on device") }
	if _, err := s.Join("bot"); err == nil {
		t.Fatal("joined with a key that is not on the disk")
	}
	s.fsync = (*os.File).Sync
	if _, err := s.Join("bot"); err != nil {
		t.Fatalf("the join after the disk had room: %v", err)
	}
	mustPost(t, s, "bot", "r1", "msg", fold.MsgBody{Text: "here"})
}

func TestRoomWithAnOlderIDKeepsItsName(t *testing.T) {
	dir := t.TempDir()
	s := openTest(t, dir)
	s.mu.Lock()
	room := fold.NewRoom("0123456789abcdef0123456789abcdef") // ids were random before they came from names
	os.MkdirAll(filepath.Join(dir, "rooms", room.ID), 0o700)
	s.fold.Rooms[room.ID] = room
	_, err := s.append(room, s.fold.Owner, "room", fold.RoomBody{Name: "legacy"})
	s.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	mustPost(t, s, "", "legacy", "msg", fold.MsgBody{Text: "still here"})
	if st, err := openTest(t, dir).RoomState("legacy", 10); err != nil || len(st.Entries) != 1 {
		t.Fatalf("after reopen: %v %+v", err, st)
	}
}

func TestArchiveHoldsTillThePersonWritesOrIsAsked(t *testing.T) {
	s := openTest(t, t.TempDir())
	s.Join("bot")
	mustPost(t, s, "", "old", "msg", fold.MsgBody{Text: "done here"})
	if _, err := tryPost(s, "bot", "old", "archive", fold.MuteBody{On: true}); err == nil {
		t.Fatal("an agent archived the human's room")
	}
	mustPost(t, s, "", "old", "archive", fold.MuteBody{On: true})
	archived := func() bool {
		for _, r := range s.Rooms() {
			if r.Name == "old" {
				return r.Archived
			}
		}
		t.Fatal("room gone")
		return false
	}
	if !archived() {
		t.Fatal("not archived")
	}
	mustPost(t, s, "bot", "old", "msg", fold.MsgBody{Text: "closing up", To: []string{"alice"}})
	if !archived() {
		t.Fatal("an agent's message brought the room back")
	}
	q := mustPost(t, s, "bot", "old", "ask", fold.AskBody{Text: "drop the branch?", To: []string{"alice"}})
	if archived() {
		t.Fatal("a question to the person left the room away")
	}
	mustPost(t, s, "", "old", "answer", fold.AnswerBody{Ask: q.ID, Text: "keep it"})
	if !archived() {
		t.Fatal("answered, the room did not go back away")
	}
	mustPost(t, s, "", "old", "msg", fold.MsgBody{Text: "one more thing"})
	if archived() {
		t.Fatal("the person wrote there and the room stayed away")
	}
	s.Join("orchestrator")
	mustPost(t, s, "orchestrator", "old", "archive", fold.MuteBody{On: true})
	if !archived() {
		t.Fatal("the orchestrator did not put the room away for its human")
	}
	mustPost(t, s, "orchestrator", "old", "archive", fold.MuteBody{On: false})
	if archived() {
		t.Fatal("the orchestrator did not bring the room back for its human")
	}
}

// A folder put away takes its rooms with it, and taken back brings them back; a question to the person keeps one out.
func TestArchiveFolderTakesItsRooms(t *testing.T) {
	s := openTest(t, t.TempDir())
	s.Join("bot")
	mustPost(t, s, "", "EPIC-1", "msg", fold.MsgBody{Text: "the epic"})
	for _, r := range []string{"SUB-1", "SUB-2"} {
		mustPost(t, s, "", r, "card", fold.CardBody{Fields: map[string]string{"folder": "EPIC-1"}})
	}
	away := func() map[string]bool {
		out := map[string]bool{}
		for _, r := range s.Rooms() {
			out[r.Name] = r.Archived
		}
		return out
	}
	mustPost(t, s, "", "EPIC-1", "archive", fold.MuteBody{On: true})
	if a := away(); !a["EPIC-1"] || !a["SUB-1"] || !a["SUB-2"] {
		t.Fatalf("the folder put away, its rooms not: %v", a)
	}
	mustPost(t, s, "bot", "SUB-2", "ask", fold.AskBody{Text: "merge?", To: []string{"alice"}})
	if a := away(); !a["SUB-1"] || a["SUB-2"] {
		t.Fatalf("a question to the person left its room away: %v", a)
	}
	mustPost(t, s, "", "EPIC-1", "archive", fold.MuteBody{On: false})
	if a := away(); a["EPIC-1"] || a["SUB-1"] {
		t.Fatalf("the folder taken back, its rooms not: %v", a)
	}
}

// A folder in a folder goes away with it: an epic whose card puts it in a folder, and «A/B» in A.
func TestArchiveFolderTakesItsFolders(t *testing.T) {
	s := openTest(t, t.TempDir())
	card := func(r, f string) {
		mustPost(t, s, "", r, "card", fold.CardBody{Fields: map[string]string{"folder": f}})
	}
	mustPost(t, s, "", "research", "msg", fold.MsgBody{Text: "the folder's head"})
	card("EPIC-1", "research")
	card("SUB-1", "EPIC-1")
	card("notes", "research/old")
	card("loop-a", "loop-b")
	card("loop-b", "loop-a")
	away := func() map[string]bool {
		out := map[string]bool{}
		for _, r := range s.Rooms() {
			out[r.Name] = r.Archived
		}
		return out
	}
	mustPost(t, s, "", "research", "archive", fold.MuteBody{On: true})
	if a := away(); !a["EPIC-1"] || !a["SUB-1"] || !a["notes"] || a["loop-a"] {
		t.Fatalf("the folder put away, what is in its folders not: %v", a)
	}
	mustPost(t, s, "", "research", "archive", fold.MuteBody{On: false})
	mustPost(t, s, "", "loop-a", "archive", fold.MuteBody{On: true})
	if a := away(); a["SUB-1"] || a["notes"] || !a["loop-b"] {
		t.Fatalf("taken back: %v", a)
	}
}

// A task room is a room like any other: a folder only when its card says so.
func TestRoomsFolderFromCard(t *testing.T) {
	s := openTest(t, t.TempDir())
	mustPost(t, s, "", "PROJ-42", "msg", fold.MsgBody{Text: "a task"})
	mustPost(t, s, "", "builds", "msg", fold.MsgBody{Text: "a team chat"})
	mustPost(t, s, "", "notes", "card", fold.CardBody{Fields: map[string]string{"folder": "misc"}})
	got := map[string]string{}
	for _, r := range s.Rooms() {
		got[r.Name] = r.Folder
	}
	if got["PROJ-42"] != "" || got["builds"] != "" || got["notes"] != "misc" {
		t.Fatalf("folders %v", got)
	}
}

func TestRoomsCountWhatIsForTheHuman(t *testing.T) {
	s := openTest(t, t.TempDir())
	s.Join("a1")
	s.Join("a2")
	mustPost(t, s, "a1", "r", "msg", fold.MsgBody{Text: "@a2 build it"})
	mustPost(t, s, "a2", "r", "msg", fold.MsgBody{Text: "@a1 built"})
	mustPost(t, s, "a1", "r", "msg", fold.MsgBody{Text: "@alice done, have a look"})
	mustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "thanks"}) // the human's own words
	r := s.Rooms()[0]
	if r.Entries != 4 || r.ForMe != 1 {
		t.Fatalf("entries %d, for the human %d", r.Entries, r.ForMe)
	}
}

// The count is kept between calls and goes on from the log's new entries: whatever changes what came before is
// counted in, a room muted, an entry another device wrote earlier, a person become known as the human's own.
func TestTheCountForTheHumanIsKeptUpToDate(t *testing.T) {
	a := openTest(t, t.TempDir())
	b := pcOf(t, a)
	pc := b.fold.Owner.Pub
	delete(a.fold.Devices, pc)
	a.Join("a1")
	check := func(step string, want int) {
		t.Helper()
		if got := a.Rooms()[0].ForMe; got != want {
			t.Fatalf("%s: %d for the human, want %d", step, got, want)
		}
	}
	mustPost(t, a, "a1", "r", "msg", fold.MsgBody{Text: "@alice one"})
	check("one", 1)
	theirs := mustPost(t, b, "", "r", "msg", fold.MsgBody{Text: "@alice from another place"})
	mustPost(t, a, "a1", "r", "msg", fold.MsgBody{Text: "@alice two"})
	check("two", 2)
	if _, err := a.Ingest(allLines(b), "peer"); err != nil {
		t.Fatal(err)
	}
	if log := a.fold.Room("r").Log; log[len(log)-1].ID == theirs.ID {
		t.Fatal("the other place's entry came last: the test needs it in the middle")
	}
	check("an entry in the middle", 3)
	mustPost(t, a, "", "r", "mute", fold.MuteBody{On: true})
	check("muted", 0)
	mustPost(t, a, "", "r", "mute", fold.MuteBody{On: false})
	check("not muted", 3)
	a.fold.Devices[pc] = true
	check("the other place is the human's own", 2)
}

// An entry's body is a slice of its stored line, written here, taken from a
// peer or read at start: the store holds it once.
func TestBodySharesItsLine(t *testing.T) {
	dir := t.TempDir()
	s, peer := openTest(t, dir), openTest(t, t.TempDir())
	mustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "hi"})
	if _, err := peer.Ingest(allLines(s), "s"); err != nil {
		t.Fatal(err)
	}
	for i, s := range []*Store{s, peer, openTest(t, dir)} {
		for _, r := range s.all {
			body, raw := uintptr(unsafe.Pointer(unsafe.SliceData(r.Body))), uintptr(unsafe.Pointer(unsafe.SliceData(r.Raw)))
			if body < raw || body+uintptr(len(r.Body)) > raw+uintptr(len(r.Raw)) {
				t.Fatalf("store %d: the body of %s is a copy", i, r.Kind)
			}
		}
	}
}

func TestLeaseIsOneAcrossRooms(t *testing.T) {
	s := openTest(t, t.TempDir())
	s.Join("builder")
	s.Join("old")
	mustPost(t, s, "builder", "builds", "lease", fold.LeaseBody{Res: "main4", Op: "take", TTL: 600})
	_, sb := s.Subscribe(Filter{For: "old", Room: "main4"}, s.Pos())
	_, err := tryPost(s, "old", "main4", "lease", fold.LeaseBody{Res: "main4", Op: "take"})
	var busy *fold.BusyError
	if !errors.As(err, &busy) || busy.Room != "builds" || !strings.Contains(err.Error(), "in builds") {
		t.Fatalf("taken from another room: %v", err)
	}
	if _, err := tryPost(s, "builder", "main4", "lease", fold.LeaseBody{Res: "main4", Op: "release"}); err == nil || !strings.Contains(err.Error(), "release it there") {
		t.Fatalf("released from the wrong room: %v", err)
	}
	if _, err := tryPost(s, "builder", "main4", "lease", fold.LeaseBody{Res: "main4", Op: "take"}); err == nil || !strings.Contains(err.Error(), "renew it there") {
		t.Fatalf("renewed from the wrong room: %v", err)
	}
	mustPost(t, s, "builder", "builds", "lease", fold.LeaseBody{Res: "main4", Op: "release"})
	select {
	case v := <-sb.ch:
		var b fold.MsgBody
		json.Unmarshal(v.Body, &b)
		if v.Room != "main4" || !strings.HasPrefix(b.Text, "main4 is free (released by builder)") {
			t.Fatalf("notice %s: %q", v.Room, b.Text)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the waiter in the other room was not told")
	}
	mustPost(t, s, "old", "main4", "lease", fold.LeaseBody{Res: "main4", Op: "take"})
}

func TestUntaggedGoesToResponsible(t *testing.T) {
	s := openTest(t, t.TempDir())
	s.Join("bot")
	s.Join("boss")
	to := func(v View) []string {
		var b fold.MsgBody
		json.Unmarshal(v.Body, &b)
		return b.To
	}
	if got := to(mustPost(t, s, "", "r1", "msg", fold.MsgBody{Text: "hi"})); !slices.Equal(got, []string{"all"}) {
		t.Fatalf("no responsible: to = %v, want all", got)
	}
	mustPost(t, s, "boss", "r1", "card", fold.CardBody{Fields: map[string]string{"responsible": "bot"}})
	if got := to(mustPost(t, s, "", "r1", "msg", fold.MsgBody{Text: "how is it going"})); !slices.Equal(got, []string{"bot"}) {
		t.Fatalf("untagged: to = %v, want the responsible", got)
	}
	if got := to(mustPost(t, s, "", "r1", "msg", fold.MsgBody{Text: "@boss look"})); !slices.Equal(got, []string{"boss"}) {
		t.Fatalf("tagged: to = %v, want boss", got)
	}
	if got := to(mustPost(t, s, "boss", "r1", "msg", fold.MsgBody{Text: "seen"})); !slices.Equal(got, []string{"alice"}) {
		t.Fatalf("an agent's untagged answer: to = %v, want who asked", got)
	}
	if got := to(mustPost(t, s, "boss", "r1", "msg", fold.MsgBody{Text: "note"})); len(got) != 0 {
		t.Fatalf("an agent's untagged message nobody waits on: to = %v, want nobody", got)
	}
}

func TestAskerClosesOwnQuestion(t *testing.T) {
	s := openTest(t, t.TempDir())
	s.Join("bot")
	s.Join("carl")
	q := mustPost(t, s, "bot", "r1", "ask", fold.AskBody{Text: "rebuild?", To: []string{"alice"}})
	if _, err := tryPost(s, "carl", "", "answer", fold.AnswerBody{Ask: q.ID, Text: "no"}); err == nil {
		t.Fatal("someone else answered a question not addressed to them")
	}
	if v := mustPost(t, s, "bot", "", "answer", fold.AnswerBody{Ask: q.ID, Text: "no longer needed: told to check all edits"}); v.Asked == nil || v.Asked.From != "bot" {
		t.Fatalf("closing one's own question reads as an answer: %+v", v.Asked)
	}
	if _, err := tryPost(s, "", "", "answer", fold.AnswerBody{Ask: q.ID, Text: "yes"}); err == nil {
		t.Fatal("a closed question took an answer")
	}
}

func TestLeaveTakesAnAgentOutUntilItWritesAgain(t *testing.T) {
	s := openTest(t, t.TempDir())
	s.Join("bot")
	mustPost(t, s, "bot", "r1", "msg", fold.MsgBody{Text: "hi"})
	inRoom := func() bool {
		st, _ := s.RoomState("r1", 1)
		for _, m := range st.Members {
			if m.Name == "bot" {
				return true
			}
		}
		return false
	}
	if !inRoom() {
		t.Fatal("bot is not in the room it wrote to")
	}
	if err := s.Leave("r1", "bot"); err != nil || inRoom() {
		t.Fatalf("after Leave: err %v, still listed %v", err, inRoom())
	}
	if err := s.Leave("r1", "alice"); err == nil {
		t.Fatal("the human was taken out of a room")
	}
	mustPost(t, s, "bot", "r1", "msg", fold.MsgBody{Text: "back"})
	if !inRoom() {
		t.Fatal("writing again did not bring bot back")
	}
}

// An agent the human removed is out of every room and deaf, a tag to it is refused, and so it stays after a
// restart, until it joins again: a removed name no one meant to start again is not started by a tag.
func TestDropRemovesAnAgentUntilItJoins(t *testing.T) {
	dir := t.TempDir()
	s := openTest(t, dir)
	s.Join("bot")
	s.Join("next")
	mustPost(t, s, "bot", "r1", "msg", fold.MsgBody{Text: "hi"})
	mustPost(t, s, "bot", "r1", "lease", fold.LeaseBody{Res: "stand", Op: "take", TTL: fold.MaxTTL})
	if _, err := tryPost(s, "next", "r1", "lease", fold.LeaseBody{Res: "stand", Op: "take"}); err == nil {
		t.Fatal("next took a stand bot holds")
	}
	if err := s.Drop("bot"); err != nil {
		t.Fatal(err)
	}
	if _, err := tryPost(s, "next", "r1", "lease", fold.LeaseBody{Res: "stand", Op: "take"}); err != nil {
		t.Errorf("the stand a removed agent held stays held: %v", err)
	}
	if _, err := tryPost(s, "bot", "r1", "msg", fold.MsgBody{Text: "still here"}); err == nil || !strings.Contains(err.Error(), "removed") {
		t.Errorf("a removed agent wrote: %v", err)
	}
	if in := s.InRooms(map[string]bool{"r1": true}); in["bot"] || !in["next"] || !s.Left("bot") {
		t.Fatalf("after Drop: in r1 %v, left %v", in, s.Left("bot"))
	}
	if _, err := tryPost(s, "", "r1", "msg", fold.MsgBody{Text: "@bot look"}); err == nil || !strings.Contains(err.Error(), "removed") {
		t.Fatalf("a tag to a removed agent: %v", err)
	}
	// One the page addressed by itself, a thread's speaker, is left out: the words go to the rest.
	if v, err := tryPost(s, "", "r1", "msg", fold.MsgBody{Text: "how bad?", To: []string{"bot", "alice"}}); err != nil || strings.Contains(string(v.Body), `"bot"`) {
		t.Fatalf("a reply in a thread a removed agent spoke in: %v %+v", err, v.Body)
	}
	// A tag of another name that begins with its name, or a mail address, is no tag of it.
	s.Join("bot-2")
	for _, text := range []string{"@bot-2 how bad?", "write to alice@bot.example"} {
		if v, err := tryPost(s, "", "r1", "msg", fold.MsgBody{Text: text, To: []string{"bot", "bot-2"}}); err != nil || strings.Contains(string(v.Body), `"bot"`) {
			t.Fatalf("%q in a thread a removed agent spoke in: %v %s", text, err, v.Body)
		}
	}
	s.Join(Orchestrator) // unknown here, it would be refused as anyone unknown is
	if err := s.Drop(Orchestrator); err == nil {
		t.Fatal("the orchestrator was removed")
	}
	s.Close()
	s = openTest(t, dir)
	if !s.Left("bot") {
		t.Fatal("a restart brought the removed agent back")
	}
	s.Join("bot")
	if s.Left("bot") {
		t.Fatal("joining again did not bring it back")
	}
	mustPost(t, s, "", "r1", "msg", fold.MsgBody{Text: "@bot welcome back"})
	mustPost(t, s, "bot", "r1", "msg", fold.MsgBody{Text: "back"})
	// Its turn for what it had asked for came while it was removed: joined again, it is not told of it.
	mustPost(t, s, "", "r1", "lease", fold.LeaseBody{Res: "m4", Op: "take"})
	tryPost(s, "bot", "r1", "lease", fold.LeaseBody{Res: "m4", Op: "take"})
	s.Drop("bot")
	mustPost(t, s, "", "r1", "lease", fold.LeaseBody{Res: "m4", Op: "release"})
	s.Join("bot")
	backlog, sb := s.Subscribe(Filter{For: "bot"}, s.Pos())
	s.Unsubscribe(sb)
	if len(backlog) != 0 {
		t.Fatalf("back in Crew, it hears %s", backlog[0].Body)
	}
}

// A write that waited while the store closed is refused: the next daemon may be reading the feeds already.
func TestNothingIsWrittenOnceClosed(t *testing.T) {
	dir := t.TempDir()
	s := openTest(t, dir)
	mustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "in time"})
	n := verifyFeeds(t, dir)
	s.Close()
	if _, err := tryPost(s, "", "r", "msg", fold.MsgBody{Text: "late"}); err == nil || !strings.Contains(err.Error(), "stopping") {
		t.Errorf("a write to a closed store: %v", err)
	}
	if got := verifyFeeds(t, dir); got != n {
		t.Errorf("%d entries came after the close", got-n)
	}
}

// What a removed agent held goes to the next in line at once, and its own place in a line holds nobody up.
func TestDropFreesTheLine(t *testing.T) {
	s := openTest(t, t.TempDir())
	for _, n := range []string{"bot", "next", "gone", "third", "keeper", "hopes"} {
		s.Join(n)
	}
	for _, n := range []string{"keeper", "hopes"} {
		tryPost(s, n, "r", "lease", fold.LeaseBody{Res: "db", Op: "take", TTL: fold.MaxTTL})
	}
	turns := func(name string) (n int) {
		for _, v := range s.mailbox[name] {
			if strings.Contains(string(v.Body), "your turn") {
				n++
			}
		}
		return n
	}
	for _, n := range []string{"bot", "next", "gone", "third"} {
		tryPost(s, n, "r", "lease", fold.LeaseBody{Res: "stand", Op: "take", TTL: fold.MaxTTL})
	}
	if err := s.Drop("bot"); err != nil || turns("next") != 1 {
		t.Fatalf("the holder removed: %v, next was told %d times", err, turns("next"))
	}
	// Removed further back, it moves no one's turn.
	if err := s.Drop("gone"); err != nil || turns("next") != 1 || turns("third") != 0 {
		t.Fatalf("one behind the turn removed: %v, next was told %d times, third %d", err, turns("next"), turns("third"))
	}
	if err := s.Drop("next"); err != nil || turns("third") != 1 {
		t.Fatalf("the one whose turn it is removed: %v, third was told %d times", err, turns("third"))
	}
	if _, err := tryPost(s, "third", "r", "lease", fold.LeaseBody{Res: "stand", Op: "take"}); err != nil {
		t.Fatalf("third takes what nobody holds: %v", err)
	}
	// What others hold and wait for is theirs, whoever goes.
	if _, err := tryPost(s, "third", "r", "lease", fold.LeaseBody{Res: "db", Op: "take"}); err == nil || turns("hopes") != 0 {
		t.Fatalf("keeper's lease after the others went: %v, hopes was told %d times", err, turns("hopes"))
	}
}

func TestNextWatchPicksUpWhatCameWhileDeaf(t *testing.T) {
	s := openTest(t, t.TempDir())
	mustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "before it joined"})
	if s.Resume("a") != s.Pos() {
		t.Fatal("a name nobody listened to starts now")
	}
	if _, err := s.Join("a"); err != nil {
		t.Fatal(err)
	}
	mustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "before it ever listened", To: []string{"a"}})
	backlog, sb := s.Subscribe(Filter{For: "a"}, s.Resume("a"))
	s.Unsubscribe(sb)
	if len(backlog) != 1 || !strings.Contains(string(backlog[0].Body), "before it ever listened") {
		t.Fatalf("after join: backlog %v", backlog)
	}
	s.Heard(Filter{For: "a"}, s.Pos())
	mustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "while deaf", To: []string{"a"}})
	backlog, sb = s.Subscribe(Filter{For: "a"}, s.Resume("a"))
	s.Unsubscribe(sb)
	if len(backlog) != 1 || !strings.Contains(string(backlog[0].Body), "while deaf") {
		t.Fatalf("backlog %v", backlog)
	}
}

// A daemon killed with no warning loses what waits.json was not told yet: a name's cursor goes there as it joins, or its
// watch, dead with the machine, started from now, past what came for it.
func TestANameJustJoinedHearsWhatCameBeforeACrash(t *testing.T) {
	dir, after := t.TempDir(), t.TempDir()
	s := openTest(t, dir)
	s.Join("a")
	mustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "for you", To: []string{"a"}})
	if err := os.CopyFS(after, os.DirFS(dir)); err != nil { // as the kill leaves it
		t.Fatal(err)
	}
	s = openTest(t, after)
	backlog, sb := s.Subscribe(Filter{For: "a"}, s.Resume("a"))
	s.Unsubscribe(sb)
	if len(backlog) != 1 {
		t.Fatalf("backlog %v", backlog)
	}
}

// Words to all wake who was in the room as they came, live and in a backlog alike: an agent that heard nothing for days
// and was let into a room got its old words to all at the next restart of its watch.
func TestWordsToAllFromBeforeItCameAreNotReplayed(t *testing.T) {
	dir := t.TempDir()
	s := openTest(t, dir)
	s.Join("a")
	at := s.Resume("a")
	mustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "old", To: []string{"all"}})
	mustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "old, to it", To: []string{"a"}})
	if err := s.Enter("a", []string{"r"}); err != nil {
		t.Fatal(err)
	}
	mustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "new", To: []string{"all"}})
	for _, when := range []string{"", "after a restart: "} {
		backlog, sb := s.Subscribe(Filter{For: "a"}, at)
		s.Unsubscribe(sb)
		var got []string
		for _, v := range backlog {
			var b fold.MsgBody
			json.Unmarshal(v.Body, &b)
			got = append(got, b.Text)
		}
		if !slices.Equal(got, []string{"old, to it", "new"}) {
			t.Errorf("%sheard %q", when, got)
		}
		s.Close()
		s = openTest(t, dir)
	}
}

func TestWaitersOutliveARestart(t *testing.T) {
	dir := t.TempDir()
	s := openTest(t, dir)
	for _, n := range []string{"a1", "a2"} {
		if _, err := s.Join(n); err != nil {
			t.Fatal(err)
		}
	}
	mustPost(t, s, "a1", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take", TTL: 600})
	if _, err := tryPost(s, "a2", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take"}); err == nil {
		t.Fatal("want busy")
	}
	s.Heard(Filter{For: "a2"}, 1)
	if err := s.SaveWaits(); err != nil {
		t.Fatal(err)
	}
	s2 := openTest(t, dir)
	if s2.Resume("a2") != 1 {
		t.Fatal("the restart forgot where a2 stopped reading")
	}
	_, sb := s2.Subscribe(Filter{For: "a2"}, s2.Pos())
	defer s2.Unsubscribe(sb)
	mustPost(t, s2, "a1", "r", "lease", fold.LeaseBody{Res: "m4", Op: "release"})
	select {
	case v := <-sb.ch:
		if !strings.Contains(string(v.Body), "m4 is free (released by a1)") {
			t.Fatalf("got %s", v.Body)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the waiter was forgotten by the restart")
	}
}

// told1: what the subscriber was told since it was last asked.
func told1(sb *Sub) (out []string) {
	for len(sb.ch) > 0 {
		var m fold.MsgBody
		json.Unmarshal((<-sb.ch).Body, &m)
		out = append(out, m.Text)
	}
	return out
}

// A place in line that could not be written down (a full disk) is no place: the one refused hears so, or it would wait
// for a turn that never comes.
func TestRefusedLeaseSaysWhenItIsInNoLine(t *testing.T) {
	s := openTest(t, t.TempDir())
	s.Join("bot")
	mustPost(t, s, "", "r", "lease", fold.LeaseBody{Res: "main4", Op: "take", TTL: 600})
	feed := filepath.Join(s.dir, "rooms", s.fold.Room("r").ID, s.fold.PubOf("bot")+".jsonl")
	if err := os.Mkdir(feed, 0o700); err != nil {
		t.Fatal(err)
	}
	ask := func() string {
		_, err := tryPost(s, "bot", "r", "lease", fold.LeaseBody{Res: "main4", Op: "take", TTL: 600})
		if busy := (*fold.BusyError)(nil); !errors.As(err, &busy) {
			t.Fatalf("not a busy lease: %v", err)
		}
		return err.Error()
	}
	if err := ask(); !strings.Contains(err, "you are not in line") {
		t.Fatalf("it takes itself for one in line: %s", err)
	}
	os.Remove(feed)
	if err := ask(); strings.Contains(err, "you are not in line") {
		t.Fatalf("in line, and told it is not: %s", err)
	}
}

// A lease that ran out while the machine slept is told of within a minute of its waking, in the order of the line: the
// timer's clock had stood still, and by the wall's each turn had come and gone with nobody told.
func TestLeaseLineGoesOnAfterASleep(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := openTest(t, t.TempDir())
		for _, n := range []string{"a1", "a2", "a3"} {
			s.Join(n)
		}
		mustPost(t, s, "a1", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take", TTL: 2400})
		tryPost(s, "a2", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take"})
		tryPost(s, "a3", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take"})
		_, a2 := s.Subscribe(Filter{For: "a2"}, s.Pos())
		_, a3 := s.Subscribe(Filter{For: "a3"}, s.Pos())
		s.mu.Lock()
		s.now = func() time.Time { return time.Now().Add(8 * time.Hour) }
		s.mu.Unlock()
		time.Sleep(time.Minute + time.Second)
		// Free, and no word of who let a turn pass: those were its own and a3's, gone by in the sleep with nobody told.
		if got, other := told1(a2), told1(a3); len(got) != 1 || !strings.HasPrefix(got[0], "m4 is free; your turn: lease it by") || len(other) != 0 {
			t.Fatalf("a minute after the wake a2 was told %q, a3 %q", got, other)
		}
		time.Sleep(fold.TurnTime)
		if got, other := told1(a2), told1(a3); len(got) != 0 || len(other) != 1 || !strings.HasPrefix(other[0], "m4 is free (a2 let its turn pass); your turn") {
			t.Fatalf("a2's turn passed: a2 was told %q, a3 %q", got, other)
		}
		time.Sleep(time.Hour)
		if got, other := told1(a2), told1(a3); len(got)+len(other) != 0 {
			t.Fatalf("both let their turns pass, and were told again: %q, %q", got, other)
		}
	})
}

// A restart within a turn tells it no second time; one whose turn came and went while the daemon was down hears it as
// the daemon is back.
func TestTurnsOverARestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		s := openTest(t, dir)
		for _, n := range []string{"a1", "a2", "a3"} {
			s.Join(n)
		}
		restart := func(down time.Duration) {
			if err := s.SaveWaits(); err != nil {
				t.Fatal(err)
			}
			s.Close()
			time.Sleep(down)
			s = openTest(t, dir)
		}
		turns := func(name string) int {
			backlog, sb := s.Subscribe(Filter{For: name}, s.Pos())
			s.Unsubscribe(sb)
			return len(backlog)
		}
		mustPost(t, s, "a1", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take", TTL: 600})
		tryPost(s, "a2", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take"})
		tryPost(s, "a3", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take"})
		mustPost(t, s, "a1", "r", "lease", fold.LeaseBody{Res: "m4", Op: "release"})
		if n := turns("a2"); n != 1 {
			t.Fatalf("a2 was told its turn %d times", n)
		}
		restart(time.Second)
		if n := turns("a2"); n != 0 {
			t.Fatalf("a2 was told the same turn again over a restart")
		}
		restart(time.Hour)
		if n, other := turns("a2"), turns("a3"); n != 0 || other != 1 {
			t.Fatalf("back an hour later a2, told before it, was told %d times, a3, who never was, %d", n, other)
		}
	})
}

// A name with nothing waiting for it takes no place in waits.json, written every ten seconds: loops come and go by the thousand.
func TestAnEmptyMailboxIsNotKept(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "waits.json"), []byte(`{"Mailbox":{"mr-1":null}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	s := openTest(t, dir)
	_, sb := s.Subscribe(Filter{For: "mr-2"}, 0)
	s.Unsubscribe(sb)
	if err := s.SaveWaits(); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "waits.json")); !bytes.Contains(b, []byte(`"Mailbox":{}`)) {
		t.Fatalf("kept: %s", b)
	}
}

// A line kept in waits.json before lines were synced joins the synced one,
// in its order, on the restart that brings the new build.
func TestLeaseLineFromAnOlderWaitsFile(t *testing.T) {
	dir := t.TempDir()
	s := openTest(t, dir)
	for _, n := range []string{"a1", "a2", "a3"} {
		s.Join(n)
	}
	mustPost(t, s, "a1", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take", TTL: 600})
	b, _ := json.Marshal(waits{Queue: map[string][]queued{"m4": {{s.fold.PubOf("a3"), "r"}, {s.fold.PubOf("a2"), "r"}}}})
	if err := os.WriteFile(filepath.Join(dir, "waits.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	s2 := openTest(t, dir)
	var busy *fold.BusyError
	if _, err := tryPost(s2, "a2", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take"}); !errors.As(err, &busy) || !slices.Equal(busy.Ahead, []string{"a3"}) {
		t.Fatalf("a2 refused: %v", err)
	}
}

// A name nobody listened to for over cursorAge starts from now, and stays
// dropped over a restart; one whose watch left within it picks up where it was.
func TestCursorOfALongDeafNameIsDropped(t *testing.T) {
	dir := t.TempDir()
	s := openTest(t, dir)
	base := time.Now()
	s.now = func() time.Time { return base }
	s.Join("old")
	s.Join("live")
	from := s.Pos()
	_, sb := s.Subscribe(Filter{For: "live"}, from)
	s.Heard(Filter{For: "live"}, from) // as a watch starts
	mustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "for both", To: []string{"old", "live"}})
	<-sb.ch
	s.now = func() time.Time { return base.Add(cursorAge - time.Hour) }
	s.Unsubscribe(sb) // gone before it noted the message
	s.now = func() time.Time { return base.Add(cursorAge + time.Hour) }
	if got := s.Resume("old"); got != s.Pos() {
		t.Fatalf("old resumes at %d, want now: %d", got, s.Pos())
	}
	if got := s.Resume("live"); got != from {
		t.Fatalf("live resumes at %d, want %d", got, from)
	}
	if err := s.SaveWaits(); err != nil {
		t.Fatal(err)
	}
	s2 := openTest(t, dir)
	if s2.Resume("old") != s2.Pos() || s2.Resume("live") != from {
		t.Fatalf("after a restart old resumes at %d, live at %d", s2.Resume("old"), s2.Resume("live"))
	}
}

// A daemon killed with no warning (a Windows logoff, a crash) keeps its
// waiters and cursors as they were seconds before: nobody calls SaveWaits.
func TestWaitersOutliveAKill(t *testing.T) {
	dir := t.TempDir()
	s := openTest(t, dir)
	s.Join("a1")
	s.Join("a2")
	done := make(chan struct{})
	go func() { defer close(done); s.KeepWaits(t.Context(), 10*time.Millisecond) }()
	t.Cleanup(func() { <-done }) // its last write is over before the folder goes
	mustPost(t, s, "a1", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take", TTL: 600})
	tryPost(s, "a2", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take"})
	s.Heard(Filter{For: "a2"}, 1)
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if b, _ := os.ReadFile(filepath.Join(dir, "waits.json")); bytes.Contains(b, []byte(`"a2":1`)) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("waits.json never written")
		}
	}
	s2 := openTest(t, dir) // the first never closed: killed
	_, sb := s2.Subscribe(Filter{For: "a2"}, s2.Resume("a2"))
	defer s2.Unsubscribe(sb)
	mustPost(t, s2, "a1", "r", "lease", fold.LeaseBody{Res: "m4", Op: "release"})
	for {
		select {
		case v := <-sb.ch:
			if v.Kind == "notice" && strings.Contains(string(v.Body), "m4 is free") {
				return
			}
		case <-time.After(20 * time.Second):
			t.Fatal("the kill lost the waiter")
		}
	}
}

func TestLeaseFreeGoesToTheRoomWait(t *testing.T) {
	s := openTest(t, t.TempDir())
	s.Join("a1")
	s.Join("a2")
	mustPost(t, s, "a1", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take", TTL: 600})
	_, watch := s.Subscribe(Filter{For: "a2"}, s.Pos())
	_, wait := s.Subscribe(Filter{For: "a2", Room: "r"}, s.Pos())
	_, elsewhere := s.Subscribe(Filter{For: "a2", Room: "other"}, s.Pos())
	tryPost(s, "a2", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take"})
	mustPost(t, s, "a1", "r", "lease", fold.LeaseBody{Res: "m4", Op: "release"})
	if v := <-wait.ch; v.Kind != "notice" {
		t.Fatalf("wait got %s", v.Kind)
	}
	if len(watch.ch) != 0 {
		t.Fatal("the session watch was woken too")
	}
	// A lease of its own running out is news for the session, not for the wait.
	mustPost(t, s, "a2", "r", "lease", fold.LeaseBody{Res: "m5", Op: "take", TTL: 600})
	s.mu.Lock()
	s.notice("r", s.fold.Idents["a2"].Pub, "your lease on m5 ran out", false)
	s.mu.Unlock()
	if len(watch.ch) != 1 {
		t.Fatal("the session watch did not hear its lease ran out")
	}
	if len(elsewhere.ch) != 0 {
		t.Fatal("a wait in another room was ended by this one's lease")
	}
}

func TestRoomWideDoesNotRunLoops(t *testing.T) {
	s := openTest(t, t.TempDir())
	s.join("lp", "loop")
	mustPost(t, s, "lp", "r", "msg", fold.MsgBody{Text: "report"})
	_, sb := s.Subscribe(Filter{For: "lp"}, s.Pos())
	defer s.Unsubscribe(sb)
	mustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "everyone"})
	mustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "@lp now"})
	if len(sb.ch) != 1 {
		t.Fatalf("the loop was woken %d times, want once: by its name", len(sb.ch))
	}
}

func TestRoomsShowADeafResponsible(t *testing.T) {
	s := openTest(t, t.TempDir())
	s.Join("bot")
	tryPost(s, "", "r", "card", fold.CardBody{Fields: map[string]string{"responsible": "bot"}})
	if r := s.Rooms()[0]; !r.Deaf {
		t.Fatalf("nobody listens for bot: %+v", r)
	}
	_, sb := s.Subscribe(Filter{For: "bot"}, s.Pos())
	defer s.Unsubscribe(sb)
	if r := s.Rooms()[0]; r.Deaf {
		t.Fatalf("bot listens: %+v", r)
	}
}

func TestOwnMuteShowsForAHumanOnTwoDevices(t *testing.T) {
	s := openTest(t, t.TempDir())
	mustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "hi"})
	s.mu.Lock()
	room := s.fold.Room("r")
	other := "other-device-key"
	s.fold.Names[other], s.fold.Kinds[other] = s.fold.Owner.Name, "human"
	room.Members[other] = true
	room.Muted[s.fold.Owner.Pub] = true
	s.mu.Unlock()
	for range 20 { // map order picks either device's row
		st, err := s.RoomState("r", 10)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range st.Members {
			if m.Name == s.fold.Owner.Name && !m.Muted {
				t.Fatal("the room shows unmuted though this device muted it")
			}
		}
	}
}

func TestTagsSkipCodeQuotesAndStrangers(t *testing.T) {
	s := openTest(t, t.TempDir())
	s.Join("bot")
	mustPost(t, s, "bot", "r1", "msg", fold.MsgBody{Text: "in"})
	_, sb := s.Subscribe(Filter{For: "bot"}, s.Pos())
	defer s.Unsubscribe(sb)
	for _, text := range []string{
		"> @bot said so\nthanks",
		"run `@bot rebuild` later",
		"```\n@bot\n```\nok",
		"```sh\nls\n```go\n@bot\n```\nok", // a block is closed by backticks alone
		"````md\n```\n@bot\n```\n````\nok",
		"in two: ``@bot``",
		"its page https://medium.com/@bot/post",
	} {
		if v := mustPost(t, s, "bot", "r1", "msg", fold.MsgBody{Text: text}); len(to(v)) > 0 {
			t.Errorf("%q tagged someone: %v", text, to(v))
		}
	}
	if len(sb.ch) != 0 {
		t.Errorf("bot woken %d times by quotes and code", len(sb.ch))
	}
	if _, err := tryPost(s, "", "r1", "msg", fold.MsgBody{Text: " * @return list<int>\n * @param int $id"}); err != nil {
		t.Errorf("a pasted docblock was refused: %v", err)
	}
	if _, err := tryPost(s, "", "r1", "msg", fold.MsgBody{Text: "@Bot hi"}); err == nil || !strings.Contains(err.Error(), "did you mean bot") {
		t.Errorf("a name in other case: %v", err)
	}
	for _, text := range []string{
		"```npm test``` passed\n@bot look", // a line that only begins with code: it took all after it for code, and woke no one
		"_@bot_, look",
		"`a``@bot`` b` @bot",
		"see [it](https://a.b/x)@bot",
	} {
		if v := mustPost(t, s, "", "r1", "msg", fold.MsgBody{Text: text}); !slices.Equal(to(v), []string{"bot"}) {
			t.Errorf("%q tagged %v, want bot", text, to(v))
		}
	}
	if _, err := tryPost(s, "", "r1", "msg", fold.MsgBody{Text: "https://medium.com/@Bot"}); err != nil {
		t.Errorf("an address was refused as a name: %v", err)
	}
	s.Join("carl")
	if v := mustPost(t, s, "", "r1", "msg", fold.MsgBody{Text: "> carl:\n> done?\n@bot look", To: []string{"carl"}}); !slices.Equal(to(v), []string{"carl", "bot"}) {
		t.Errorf("a reply goes to whom it quotes and whom it tags: %v", to(v))
	}
}

func TestPipelineRoomsStayAndTasksCarryTheirTrack(t *testing.T) {
	s := openTest(t, t.TempDir())
	mustPost(t, s, "", "builds", "card", fold.CardBody{Fields: map[string]string{"step": "build"}})
	if _, err := tryPost(s, "", "builds", "archive", fold.MuteBody{On: true}); err == nil {
		t.Fatal("a pipeline room was archived")
	}
	mustPost(t, s, "", "PROJ-1", "card", fold.CardBody{Fields: map[string]string{"e2e": "part 5/7 нет кейсов 3 и 6", "audit": "ok kabramov", "branch": "feature/PROJ-1"}})
	mustPost(t, s, "", "arch", "card", fold.CardBody{Fields: map[string]string{"scheme": "architecture.scheme.json", "pipeline": "crew"}})
	mustPost(t, s, "", "devices", "card", fold.CardBody{Fields: map[string]string{"pipeline": "crew"}})
	for _, room := range []string{"arch", "devices"} { // a scheme's room, one the card puts in the pipeline: they stay too
		if _, err := tryPost(s, "", room, "archive", fold.MuteBody{On: true}); err == nil {
			t.Fatalf("%s, a pipeline room, was archived", room)
		}
	}
	if _, err := tryPost(s, "", "PROJ-1", "archive", fold.MuteBody{On: true}); err != nil {
		t.Fatalf("a task's room is archived: %v", err)
	}
	for _, r := range s.Rooms() {
		switch r.Name {
		case "builds":
			if r.Step != "build" || r.Track != nil || r.Scheme != "" {
				t.Errorf("builds: %+v", r)
			}
		case "arch":
			if r.Scheme != "architecture.scheme.json" || r.Pipeline != "crew" || r.Step != "" {
				t.Errorf("a scheme room: %+v", r)
			}
		case "PROJ-1":
			if len(r.Track) != 2 || r.Track["e2e"] != "part 5/7 нет кейсов 3 и 6" || r.Track["audit"] != "ok kabramov" {
				t.Errorf("track: %v", r.Track)
			}
		}
	}
}

// One person's devices are one human, though each has its own login name.
func TestDevicesOfOnePersonAreOneHuman(t *testing.T) {
	s := openTest(t, t.TempDir())
	pc := strings.Repeat("b", 64)
	s.fold.Devices[pc] = true
	s.fold.Kinds[pc], s.fold.Names[pc] = "human", "Abdurasul" // the PC's login, not the Mac's
	if !s.fold.SameHuman(pc, s.fold.Owner.Pub) {
		t.Fatal("the person's other device taken for someone else")
	}
	if stranger := strings.Repeat("c", 64); s.fold.SameHuman(stranger, s.fold.Owner.Pub) {
		t.Fatal("a stranger taken for the person")
	}
}

// MRs are a Jira task's: a room whose card names no ticket takes none.
func TestMRIsAJiraTasks(t *testing.T) {
	s := openTest(t, t.TempDir())
	if _, err := tryPost(s, "", "research", "card", fold.CardBody{Fields: map[string]string{"mr": "https://git.example/g/p/-/merge_requests/1"}}); err == nil {
		t.Fatal("a room with no ticket took an MR")
	}
	mustPost(t, s, "", "T-1", "card", fold.CardBody{Fields: map[string]string{"ticket": "https://x.atlassian.net/browse/T-1", "mr": "https://git.example/g/p/-/merge_requests/1"}})
	mustPost(t, s, "", "T-1", "card", fold.CardBody{Fields: map[string]string{"mr": "https://git.example/g/p/-/merge_requests/2"}})
}

// A session of 1 is none known: Git Bash on Windows gives $PPID as 1 under a
// native parent, so a watch started with it must not lock its own session out.
func TestSessionOneIsNoSession(t *testing.T) {
	s := openTest(t, t.TempDir())
	s.Join("eva")
	_, sb := s.Subscribe(Filter{For: "eva", Session: 1}, s.Pos())
	if s.HeldElsewhere("eva", 4242) {
		t.Fatal("a watch of session 1 held eva against its own session")
	}
	s.Unsubscribe(sb)
	_, sb = s.Subscribe(Filter{For: "eva", Session: 4242}, s.Pos())
	defer s.Unsubscribe(sb)
	if s.HeldElsewhere("eva", 1) || !s.HeldElsewhere("eva", 5555) {
		t.Fatal("a session of 1 is unknown, another known session is another")
	}
}

// A cursor from a client past the log's end (stale, foreign, made up) is not
// where the name resumes: what comes for it next would be skipped for good.
func TestHeardStopsAtTheEnd(t *testing.T) {
	s := openTest(t, t.TempDir())
	s.Join("eva")
	s.Heard(Filter{For: "eva"}, 1<<63)
	mustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "@eva wake", To: []string{"eva"}})
	backlog, sb := s.Subscribe(Filter{For: "eva"}, s.Resume("eva"))
	s.Unsubscribe(sb)
	if len(backlog) != 1 {
		t.Fatalf("resume %d past the log (%d): %d entries", s.Resume("eva"), s.Pos(), len(backlog))
	}
}

// A cursor kept past the log's end before cursors stopped there is no place
// to resume either: the name would skip what comes until the log caught up.
func TestResumeStopsAtTheEnd(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "waits.json"), []byte(`{"Heard":{"eva":1000}}`), 0o600)
	s := openTest(t, dir)
	s.Join("eva")
	if p, end := s.Resume("eva"), s.Pos(); p > end {
		t.Fatalf("eva resumes at %d, the log ends at %d", p, end)
	}
}

// A cursor kept past the end is brought back to it as its name reads on: left
// there, what came while no one listened was skipped at the next resume.
func TestStaleCursorComesBackToTheEnd(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "waits.json"), []byte(`{"Heard":{"eva":1000}}`), 0o600)
	s := openTest(t, dir)
	s.Join("eva")
	s.Heard(Filter{For: "eva"}, s.Pos()) // a listener read it all, then went
	mustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "@eva wake", To: []string{"eva"}})
	backlog, sb := s.Subscribe(Filter{For: "eva"}, s.Resume("eva"))
	s.Unsubscribe(sb)
	if len(backlog) != 1 {
		t.Fatalf("resume %d, the log ends at %d: %d entries", s.Resume("eva"), s.Pos(), len(backlog))
	}
}

// Entries gone from the disk, a room's folder among them, leave the cursors past the end: what came before the name was
// back was skipped, as many as were gone.
func TestCursorsStandWhenEntriesAreGone(t *testing.T) {
	dir := t.TempDir()
	s := openTest(t, dir)
	s.Join("eva")
	for range 5 {
		mustPost(t, s, "", "old", "msg", fold.MsgBody{Text: "said"})
	}
	s.Heard(Filter{For: "eva"}, s.Pos())
	if err := s.SaveWaits(); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if err := os.RemoveAll(filepath.Join(dir, "rooms", s.fold.Room("old").ID)); err != nil {
		t.Fatal(err)
	}
	s = openTest(t, dir)
	mustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "@eva wake", To: []string{"eva"}})
	backlog, sb := s.Subscribe(Filter{For: "eva"}, s.Resume("eva"))
	s.Unsubscribe(sb)
	if len(backlog) != 1 {
		t.Fatalf("resume %d, the log ends at %d: %d entries", s.Resume("eva"), s.Pos(), len(backlog))
	}
}

// A listener that outlived an older copy of ~/.crew put back holds a cursor past its end: what was said on the copy before
// it asked again was skipped, and never came.
func TestAListenerFromBeforeACopyHearsWhatIsSaidOnIt(t *testing.T) {
	dir, old := t.TempDir(), t.TempDir()
	s := openTest(t, dir)
	s.Join("eva")
	mustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "@eva one", To: []string{"eva"}})
	s.Close()
	if err := os.CopyFS(old, os.DirFS(dir)); err != nil {
		t.Fatal(err)
	}
	s = openTest(t, dir)
	for range 5 {
		mustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "@eva two", To: []string{"eva"}})
	}
	at := s.Pos()
	s = openTest(t, old)
	mustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "@eva after the copy", To: []string{"eva"}})
	backlog, sb := s.Subscribe(Filter{For: "eva"}, at)
	s.Unsubscribe(sb)
	if len(backlog) != 1 || !strings.Contains(string(backlog[0].Body), "after the copy") {
		t.Fatalf("eva hears %d entries, not the one said on the copy", len(backlog))
	}
}

func TestLedRoomsAndMoved(t *testing.T) {
	s := openTest(t, t.TempDir())
	s.Join("eva")
	mustPost(t, s, "", "ABC-1", "card", fold.CardBody{Fields: map[string]string{"responsible": "eva", "topic": "x"}})
	mustPost(t, s, "", "people", "card", fold.CardBody{Fields: map[string]string{"responsible": "alice"}}) // a human leads: no agent's costs
	if l := s.LedRooms(); len(l) != 1 || l["ABC-1"].Agent != "eva" || l["ABC-1"].From == 0 {
		t.Fatalf("led: %+v", l)
	}
	moved := func() int64 {
		for _, r := range s.Rooms() {
			if r.Name == "ABC-1" {
				return r.Moved
			}
		}
		return -1
	}
	if m := moved(); m != 0 {
		t.Fatalf("no track, moved %d", m)
	}
	v := mustPost(t, s, "eva", "ABC-1", "card", fold.CardBody{Fields: map[string]string{"work": "run"}})
	mustPost(t, s, "eva", "ABC-1", "card", fold.CardBody{Fields: map[string]string{"wait": "the build"}}) // not a step
	if m := moved(); m != v.TS {
		t.Fatalf("moved %d, want %d", m, v.TS)
	}
}

// An agent given a room that stood before it, another's or no one's, leads it since then, not since the room began: what
// it did before was for other rooms. Named again, or after another had the room for a while, it leads it since the first.
func TestLedRoomsCountFromWhoTookThemOver(t *testing.T) {
	s := openTest(t, t.TempDir())
	s.Join("eva")
	s.Join("bob")
	name := func(room, who string) int64 {
		time.Sleep(2 * time.Millisecond) // each its own ms
		return mustPost(t, s, "", room, "card", fold.CardBody{Fields: map[string]string{"responsible": who}}).TS
	}
	mustPost(t, s, "", "ABC-1", "msg", fold.MsgBody{Text: "for later"})
	name("ABC-2", "bob")
	took, second := name("ABC-1", "eva"), name("ABC-2", "eva")
	name("ABC-2", "eva")
	name("ABC-1", "bob")
	name("ABC-1", "eva")
	if l := s.LedRooms(); l["ABC-1"].From != took || l["ABC-2"].From != second {
		t.Fatalf("led since %+v, want %d and %d", l, took, second)
	}
}

// A message pinned shows at the room's top whatever the feed reads, as its last edit says it; an edit pins the message
// it edits, a pin again moves it to the newest, unpinned it goes; a card is no message to pin.
func TestPinsKeepTheRoomsTop(t *testing.T) {
	s := openTest(t, t.TempDir())
	s.Join("bot")
	a := mustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "the plan"})
	b := mustPost(t, s, "bot", "r", "msg", fold.MsgBody{Text: "the stand"})
	mustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "the plan, fixed", Edits: a.ID})
	card := mustPost(t, s, "", "r", "card", fold.CardBody{Fields: map[string]string{"topic": "x"}})
	pins := func() []string {
		st, err := s.RoomState("r", 1)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, p := range st.Pinned {
			out = append(out, p.From+": "+p.Text)
		}
		return out
	}
	mustPost(t, s, "bot", "r", "pin", fold.PinBody{Entry: a.ID[:8], On: true})
	mustPost(t, s, "", "r", "pin", fold.PinBody{Entry: b.ID, On: true})
	if got := pins(); !slices.Equal(got, []string{"alice: the plan, fixed", "bot: the stand"}) {
		t.Fatalf("pinned %q", got)
	}
	mustPost(t, s, "", "r", "pin", fold.PinBody{Entry: a.ID, On: true})
	if got := pins(); !slices.Equal(got, []string{"bot: the stand", "alice: the plan, fixed"}) {
		t.Fatalf("pinned again, not the newest: %q", got)
	}
	mustPost(t, s, "", "r", "pin", fold.PinBody{Entry: b.ID, On: false})
	if got := pins(); !slices.Equal(got, []string{"alice: the plan, fixed"}) {
		t.Fatalf("unpinned, still there: %q", got)
	}
	if _, err := tryPost(s, "", "r", "pin", fold.PinBody{Entry: card.ID, On: true}); err == nil {
		t.Error("a card pinned")
	}
}

// A message edited from the writer's other device reads by its new words in the pinned row and in search too: a person
// is one under either login, an agent under its name.
func TestEditFromAnotherDeviceIsItsWriters(t *testing.T) {
	a := openTest(t, t.TempDir()) // alice on the Mac
	b := pcOf(t, a)               // Abdurasul on the PC
	a.Join("bot")
	mine := mustPost(t, a, "", "r", "msg", fold.MsgBody{Text: "ship on friday"})
	bots := mustPost(t, a, "bot", "r", "msg", fold.MsgBody{Text: "build on friday"})
	b.Join("bot") // before the Mac's entries came: a second key under the name
	mustPost(t, b, "bot", "r", "msg", fold.MsgBody{Text: "here too"})
	if _, err := b.Ingest(allLines(a), "peer"); err != nil {
		t.Fatal(err)
	}
	mustPost(t, b, "", "r", "msg", fold.MsgBody{Text: "ship on monday", Edits: mine.ID})
	mustPost(t, b, "bot", "r", "msg", fold.MsgBody{Text: "build on monday", Edits: bots.ID})
	if _, err := a.Ingest(allLines(b), "peer"); err != nil {
		t.Fatal(err)
	}
	for _, s := range []*Store{a, b} {
		mustPost(t, s, "", "r", "pin", fold.PinBody{Entry: mine.ID, On: true})
		mustPost(t, s, "", "r", "pin", fold.PinBody{Entry: bots.ID, On: true})
		st, _ := s.RoomState("r", 1)
		if len(st.Pinned) != 2 || st.Pinned[0].Text != "ship on monday" || st.Pinned[1].Text != "build on monday" {
			t.Errorf("pinned %+v", st.Pinned)
		}
		if was, _ := s.Search("r", "friday", 10); len(was) != 0 {
			t.Errorf("found by the words that were edited out: %+v", was)
		}
		if now, _ := s.Search("r", "monday", 10); len(now) != 2 || now[0].ID != bots.ID || now[1].ID != mine.ID {
			t.Errorf("not found in the messages by their new words: %+v", now)
		}
	}
}

// A pinned message shows its writer's edits alone, as the feed does: a guest's message naming it as the one it
// edits, as no build writes one, stood at the room's top under the writer's name.
func TestPinnedWordsAreTheirWriters(t *testing.T) {
	h, g := openTest(t, t.TempDir()), openTest(t, t.TempDir())
	ga, _ := g.Join("ga")
	plan := mustPost(t, h, "", "r", "msg", fold.MsgBody{Text: "the plan"})
	mustPost(t, h, "", "r", "pin", fold.PinBody{Entry: plan.ID, On: true})
	if _, err := g.Ingest(allLines(h), "h"); err != nil {
		t.Fatal(err)
	}
	if _, err := g.append(g.fold.Room("r"), g.fold.Owner, "msg", fold.MsgBody{Text: "not the plan", Edits: plan.ID}); err != nil {
		t.Fatal(err)
	}
	if err := h.Admit("r", "bob", g.fold.Owner.Pub, "ga", ga); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Ingest(allLines(g), "g"); err != nil {
		t.Fatal(err)
	}
	if st, _ := h.RoomState("r", 1); len(st.Pinned) != 1 || st.Pinned[0].Text != "the plan" {
		t.Fatalf("pinned %+v", st.Pinned)
	}
}

// Search finds a room's words in any case, newest first, an edited message by its newest words, an answer in its
// question, and how far back each stands.
func TestSearch(t *testing.T) {
	s := openTest(t, t.TempDir())
	s.Join("bot")
	first := mustPost(t, s, "bot", "R-1", "msg", fold.MsgBody{Text: "Миграция колонки готова"})
	mustPost(t, s, "bot", "R-1", "msg", fold.MsgBody{Text: "Миграция откатилась", Edits: first.ID})
	ask := mustPost(t, s, "bot", "R-1", "ask", fold.AskBody{Text: "merge?", To: []string{"alice"}})
	mustPost(t, s, "", "R-1", "answer", fold.AnswerBody{Ask: ask.ID, Text: "да, МИГРАЦИЮ тоже"})
	mustPost(t, s, "", "R-1", "msg", fold.MsgBody{Text: "unrelated"})
	hits, err := s.Search("R-1", "миграц", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 2 || hits[0].At != ask.ID || hits[1].ID != first.ID || !strings.Contains(hits[1].Text, "откатилась") {
		t.Fatalf("hits %+v", hits)
	}
	if hits[1].Depth <= hits[0].Depth {
		t.Fatalf("the older is not further back: %+v", hits)
	}
	if hits, _ := s.Search("R-1", "колонки", 10); len(hits) != 0 {
		t.Fatalf("an edited message found by its old words: %+v", hits)
	}
}

// A search reads the room without holding everyone up, while others write in it, edit and join: a map of who is who
// read then ends the daemon, under -race the test.
func TestSearchReadsARoomBeingWrittenIn(t *testing.T) {
	a := openTest(t, t.TempDir())
	b := pcOf(t, a)
	first := mustPost(t, b, "", "r", "msg", fold.MsgBody{Text: "edited on the Mac"})
	a.Ingest(allLines(b), "peer")
	for i := range 20 {
		mustPost(t, b, "", "r", "msg", fold.MsgBody{Text: fmt.Sprint("from the PC ", i)}) // they land in the middle of a's log
	}
	lines, done := allLines(b), make(chan struct{})
	go func() {
		defer close(done)
		for i, l := range lines {
			a.Ingest([][]byte{l}, "peer")
			a.Join(fmt.Sprint("agent-", i))
			mustPost(t, a, fmt.Sprint("agent-", i), "r", "msg", fold.MsgBody{Text: fmt.Sprint("from an agent ", i)})
			mustPost(t, a, "", "r", "msg", fold.MsgBody{Text: fmt.Sprint("from the Mac ", i), Edits: first.ID})
		}
	}()
	for {
		if _, err := a.Search("r", "from", 100); err != nil {
			t.Error(err)
		}
		select {
		case <-done:
			if hits, _ := a.Search("r", "from the pc", 100); len(hits) != 20 {
				t.Fatalf("%d of the PC's found", len(hits))
			}
			if hits, _ := a.Search("r", "from the mac", 100); len(hits) != 1 || hits[0].Text != fmt.Sprint("from the Mac ", len(lines)-1) {
				t.Fatalf("a message edited many times: %+v", hits)
			}
			return
		default:
		}
	}
}

// An agent's words to a human who spoke to it go under the human's: in their thread, under their question in the
// feed, in the thread of the question they answer, a question of its own too; a request in the feed is answered there. The feed takes what it raises there, thread "-", and
// words to someone else.
func TestAgentReplyFollowsThread(t *testing.T) {
	s := openTest(t, t.TempDir())
	s.Join("bot")
	s.Join("other")
	thread := func(v View) string { var b struct{ Thread string }; json.Unmarshal(v.Body, &b); return b.Thread }
	root := mustPost(t, s, "bot", "R-1", "msg", fold.MsgBody{Text: "@alice the VPN is down"})
	mustPost(t, s, "", "R-1", "msg", fold.MsgBody{Text: "it is on", Thread: root.ID})
	if got := thread(mustPost(t, s, "bot", "R-1", "msg", fold.MsgBody{Text: "@alice still nothing"})); got != root.ID {
		t.Fatalf("the reply went to %q, not the thread it was asked in", got)
	}
	q := mustPost(t, s, "bot", "R-1", "ask", fold.AskBody{Text: "reconnect?", To: []string{"alice"}})
	if got := thread(q); got != root.ID {
		t.Fatalf("the question went to %q", got)
	}
	ans := mustPost(t, s, "", "R-1", "answer", fold.AnswerBody{Ask: q.ID, Text: "done"})
	if vs, _ := s.Thread("R-1", root.ID); !slices.ContainsFunc(vs, func(v View) bool { return v.ID == ans.ID }) {
		t.Fatal("the thread lacks the answer to its question")
	}
	if got := thread(mustPost(t, s, "bot", "R-1", "msg", fold.MsgBody{Text: "@other the stand is free"})); got != "" {
		t.Fatalf("words to another went in the thread %q", got)
	}
	said := mustPost(t, s, "", "R-1", "msg", fold.MsgBody{Text: "@bot what of the tests?", To: []string{"bot"}})
	if got := thread(mustPost(t, s, "bot", "R-1", "msg", fold.MsgBody{Text: "@alice green"})); got != said.ID {
		t.Fatalf("the reply to the feed went to %q, not under the words", got)
	}
	mustPost(t, s, "", "R-1", "msg", fold.MsgBody{Text: "@bot sort them from the simplest", To: []string{"bot"}})
	if got := thread(mustPost(t, s, "bot", "R-1", "msg", fold.MsgBody{Text: "@alice sorted: …"})); got != "" {
		t.Fatalf("the result of a request in the feed went to the thread %q", got)
	}
	ask := mustPost(t, s, "bot", "R-1", "ask", fold.AskBody{Text: "merge?", To: []string{"alice"}, Thread: "-"})
	if got := thread(ask); got != "" {
		t.Fatalf("a question raised in the feed went to %q", got)
	}
	mustPost(t, s, "", "R-1", "answer", fold.AnswerBody{Ask: ask.ID, Text: "yes"})
	if got := thread(mustPost(t, s, "bot", "R-1", "msg", fold.MsgBody{Text: "@alice merged"})); got != ask.ID {
		t.Fatalf("what follows the answer went to %q, not the question's thread", got)
	}
}

// A thread an agent names, carried over from earlier talk, gives way to where its human has since spoken to it and
// waits: the reply goes under their newest words. Once it answered there, or to another, the thread named stands.
func TestAgentNamedThreadFollowsHuman(t *testing.T) {
	s := openTest(t, t.TempDir())
	s.Join("bot")
	s.Join("other")
	thread := func(v View) string { var b struct{ Thread string }; json.Unmarshal(v.Body, &b); return b.Thread }
	old := mustPost(t, s, "", "R-1", "msg", fold.MsgBody{Text: "@bot is the token needed?", To: []string{"bot"}})
	if got := thread(mustPost(t, s, "bot", "R-1", "msg", fold.MsgBody{Text: "@alice no", Thread: old.ID})); got != old.ID {
		t.Fatalf("the reply went to %q, not the thread named", got)
	}
	asked := mustPost(t, s, "", "R-1", "msg", fold.MsgBody{Text: "@bot and the account API?", To: []string{"bot"}})
	if got := thread(mustPost(t, s, "bot", "R-1", "msg", fold.MsgBody{Text: "@alice not all of it", Thread: old.ID})); got != asked.ID {
		t.Fatalf("the reply to the newest words went to %q, not under them", got)
	}
	if got := thread(mustPost(t, s, "bot", "R-1", "msg", fold.MsgBody{Text: "@alice one more thing on the token", Thread: old.ID})); got != old.ID {
		t.Fatalf("a thread named after the words were answered went to %q", got)
	}
	mustPost(t, s, "", "R-1", "msg", fold.MsgBody{Text: "@bot and the widgets?", To: []string{"bot"}})
	if got := thread(mustPost(t, s, "bot", "R-1", "msg", fold.MsgBody{Text: "@other look at the token", Thread: old.ID})); got != old.ID {
		t.Fatalf("words to another agent went to %q, not the thread named", got)
	}
	q := mustPost(t, s, "bot", "R-1", "ask", fold.AskBody{Text: "the widgets too?", To: []string{"alice"}, Thread: old.ID})
	if got := thread(q); got == old.ID {
		t.Fatal("a question to the human stayed in the old thread, away from where they asked")
	}
}

// Words an agent says to another agent in the feed do not end its talk with a human: the reply still goes to the
// thread they asked in. Asked in two threads, it answers each where it was asked: a thread named stands, the next
// reply goes to the one still waiting.
func TestAgentReplyKeepsThreadPastWordsToAgents(t *testing.T) {
	s := openTest(t, t.TempDir())
	s.Join("bot")
	s.Join("other")
	thread := func(v View) string { var b struct{ Thread string }; json.Unmarshal(v.Body, &b); return b.Thread }
	a := mustPost(t, s, "bot", "R-1", "msg", fold.MsgBody{Text: "@alice the draft is ready"})
	b := mustPost(t, s, "bot", "R-1", "msg", fold.MsgBody{Text: "@alice the demo is ready"})
	mustPost(t, s, "", "R-1", "msg", fold.MsgBody{Text: "where do I comment", Thread: a.ID})
	if got := thread(mustPost(t, s, "bot", "R-1", "msg", fold.MsgBody{Text: "@other check the draft"})); got != "" {
		t.Fatalf("words to another agent went to %q", got)
	}
	if got := thread(mustPost(t, s, "bot", "R-1", "msg", fold.MsgBody{Text: "on the cell"})); got != a.ID {
		t.Fatalf("after words to an agent in the feed the reply went to %q, not the thread asked in", got)
	}
	mustPost(t, s, "", "R-1", "msg", fold.MsgBody{Text: "and the header?", Thread: a.ID})
	mustPost(t, s, "", "R-1", "msg", fold.MsgBody{Text: "does it run?", Thread: b.ID})
	if got := thread(mustPost(t, s, "bot", "R-1", "msg", fold.MsgBody{Text: "@alice the header stays", Thread: a.ID})); got != a.ID {
		t.Fatalf("the answer in the thread named went to %q", got)
	}
	if got := thread(mustPost(t, s, "bot", "R-1", "msg", fold.MsgBody{Text: "it runs"})); got != b.ID {
		t.Fatalf("the answer to the words still waiting went to %q", got)
	}
}

// An agent's words where its human waits on it reach the human though they tag only another agent, or no one.
func TestAgentReplyReachesWhoAsked(t *testing.T) {
	s := openTest(t, t.TempDir())
	s.Join("bot")
	s.Join("other")
	to := func(v View) []string { var b struct{ To []string }; json.Unmarshal(v.Body, &b); return b.To }
	mustPost(t, s, "", "R-1", "msg", fold.MsgBody{Text: "@bot what depends on what", To: []string{"bot"}})
	if got := to(mustPost(t, s, "bot", "R-1", "msg", fold.MsgBody{Text: "none; @other adds the exit"})); !slices.Equal(got, []string{"other", "alice"}) {
		t.Fatalf("the answer went to %v", got)
	}
	if got := to(mustPost(t, s, "bot", "R-1", "msg", fold.MsgBody{Text: "@other one more"})); !slices.Equal(got, []string{"other"}) {
		t.Fatalf("words after the answer went to %v", got)
	}
	mustPost(t, s, "", "R-1", "msg", fold.MsgBody{Text: "@bot and the tests?", To: []string{"bot"}})
	if got := to(mustPost(t, s, "bot", "R-1", "msg", fold.MsgBody{Text: "green"})); !slices.Equal(got, []string{"alice"}) {
		t.Fatalf("the untagged answer went to %v", got)
	}
}

// An agent's untagged words in an old thread, while its human waits on it in the feed, are its answer: they go to the
// feed, to the human, where builder's went to an old thread and to no one.
func TestUntaggedAnswerLeavesOldThread(t *testing.T) {
	s := openTest(t, t.TempDir())
	s.Join("bot")
	var b fold.MsgBody
	old := mustPost(t, s, "", "R-1", "msg", fold.MsgBody{Text: "@bot build it", To: []string{"bot"}})
	mustPost(t, s, "bot", "R-1", "msg", fold.MsgBody{Text: "building", Thread: old.ID})
	mustPost(t, s, "", "R-1", "msg", fold.MsgBody{Text: "@bot make a branch for main6", To: []string{"bot"}})
	json.Unmarshal(mustPost(t, s, "bot", "R-1", "msg", fold.MsgBody{Text: "the branch is there", Thread: old.ID}).Body, &b)
	if b.Thread != "" || !slices.Equal(b.To, []string{"alice"}) {
		t.Fatalf("the answer went to %v in thread %q", b.To, b.Thread)
	}
}

// A thread an agent was brought into, where its human spoke last, stands though the human still waits on it in an
// older one: karp passed rasa's request to the orchestrator, and the answer went to rasa's thread of an hour before.
func TestBroughtInThreadStands(t *testing.T) {
	s := openTest(t, t.TempDir())
	s.Join("bot")
	s.Join("peer")
	var b fold.MsgBody
	mustPost(t, s, "", "R-1", "msg", fold.MsgBody{Text: "@peer @bot what is left?", To: []string{"peer", "bot"}})
	now := mustPost(t, s, "", "R-1", "msg", fold.MsgBody{Text: "@peer bring part 5 back", To: []string{"peer"}})
	mustPost(t, s, "peer", "R-1", "msg", fold.MsgBody{Text: "@bot unarchive them", To: []string{"bot"}, Thread: now.ID})
	json.Unmarshal(mustPost(t, s, "bot", "R-1", "msg", fold.MsgBody{Text: "only you can", To: []string{"alice"}, Thread: now.ID}).Body, &b)
	if b.Thread != now.ID {
		t.Fatalf("the answer went to thread %q", b.Thread)
	}
}

// A thread is flat: a reply to a reply hangs from the root; it reads whole from any entry of it, a question's answer
// in it; untagged, the human's reply goes to those who speak in it.
func TestThread(t *testing.T) {
	s := openTest(t, t.TempDir())
	s.Join("bot")
	s.Join("other")
	ask := mustPost(t, s, "bot", "R-1", "ask", fold.AskBody{Text: "push?", To: []string{"alice"}})
	mustPost(t, s, "", "R-1", "answer", fold.AnswerBody{Ask: ask.ID, Text: "yes, but"})
	r1 := mustPost(t, s, "bot", "R-1", "msg", fold.MsgBody{Text: "but what?", Thread: ask.ID[:8]})
	r2 := mustPost(t, s, "", "R-1", "msg", fold.MsgBody{Text: "the branch first", Thread: r1.ID})
	mustPost(t, s, "other", "R-1", "msg", fold.MsgBody{Text: "elsewhere"})
	var b fold.MsgBody
	json.Unmarshal(r2.Body, &b)
	if b.Thread != ask.ID {
		t.Fatalf("a reply to a reply hangs from %s, not the root", b.Thread)
	}
	if !slices.Equal(b.To, []string{"bot"}) {
		t.Fatalf("the human's reply went to %v", b.To)
	}
	vs, err := s.Thread("R-1", r1.ID[:6])
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, v := range vs {
		kinds = append(kinds, v.Kind)
	}
	if !slices.Equal(kinds, []string{"ask", "answer", "msg", "msg"}) {
		t.Fatalf("thread %v", kinds)
	}
}

// A room knows its place among rooms: the room heading the folder it is in, and the rooms of the folder it heads.
func TestRoomPlace(t *testing.T) {
	s := openTest(t, t.TempDir())
	mustPost(t, s, "", "EPIC-1", "msg", fold.MsgBody{Text: "the epic"})
	for _, n := range []string{"SUB-2", "SUB-1"} {
		mustPost(t, s, "", n, "card", fold.CardBody{Fields: map[string]string{"folder": "EPIC-1"}})
	}
	mustPost(t, s, "", "LOOSE", "card", fold.CardBody{Fields: map[string]string{"folder": "no-room"}})
	epic, _ := s.RoomState("EPIC-1", 1)
	sub, _ := s.RoomState("SUB-1", 1)
	loose, _ := s.RoomState("LOOSE", 1)
	if !slices.Equal(epic.Under, []string{"SUB-1", "SUB-2"}) || epic.Up != "" || sub.Up != "EPIC-1" || loose.Up != "" {
		t.Fatalf("epic under %v up %q, sub up %q, loose up %q", epic.Under, epic.Up, sub.Up, loose.Up)
	}
}

// The nightly sweep takes the agents idle for long: not one that spoke since, nor one still responsible for an open room.
func TestStaleAgents(t *testing.T) {
	s := openTest(t, t.TempDir())
	for _, n := range []string{"old", "lead", "fresh"} {
		s.Join(n)
		mustPost(t, s, n, "r-"+n, "msg", fold.MsgBody{Text: "hi"})
	}
	mustPost(t, s, "", "r-lead", "card", fold.CardBody{Fields: map[string]string{"responsible": "lead"}})
	t0 := time.Now()
	s.now = func() time.Time { return t0.Add(4 * 24 * time.Hour) }
	mustPost(t, s, "fresh", "r-fresh", "msg", fold.MsgBody{Text: "still here"})
	_, sb := s.Subscribe(Filter{For: "old", Room: "r-old"}, s.Pos()) // a bot on for one room
	if got := s.Stale(72 * time.Hour); len(got) != 0 {
		t.Fatalf("stale while it listens in its room: %v", got)
	}
	s.Unsubscribe(sb)
	if got := s.Stale(72 * time.Hour); !slices.Equal(got, []string{"old"}) {
		t.Fatalf("stale: %v", got)
	}
	s.now = time.Now
	if got := s.Stale(72 * time.Hour); len(got) != 0 {
		t.Fatalf("none idle for 3 days yet: %v", got)
	}
}

// The daemon removes by itself the agents idle for days: never the orchestrator, a loop, one a room is led by, or one
// that was let into a room or read its mail since. A room put away is led by no one.
func TestStaleSparesWhoIsAtWork(t *testing.T) {
	s := openTest(t, t.TempDir())
	idle := []string{Orchestrator, "archived", "invited", "leads", "reads", "removed"}
	for _, n := range idle {
		s.Join(n)
		mustPost(t, s, n, "r", "msg", fold.MsgBody{Text: "hi"})
	}
	s.join("lp", "loop")
	mustPost(t, s, "lp", "r", "msg", fold.MsgBody{Text: "report"})
	for room, n := range map[string]string{"done": "archived", "open": "leads"} {
		mustPost(t, s, "", room, "card", fold.CardBody{Fields: map[string]string{"responsible": n}})
	}
	mustPost(t, s, "", "done", "archive", fold.MuteBody{On: true})
	at := time.Now().Add(4 * 24 * time.Hour)
	s.now = func() time.Time { return at }
	if err := s.Drop("removed"); err != nil {
		t.Fatal(err)
	}
	mustPost(t, s, "", "new", "msg", fold.MsgBody{Text: "a room of its own"})
	s.mu.Lock()
	if _, err := s.append(s.fold.Room("new"), s.fold.Owner, "member", fold.MemberBody{Pub: s.fold.Idents["invited"].Pub, Name: "invited", Kind: "agent"}); err != nil {
		t.Fatal(err)
	}
	s.mu.Unlock()
	s.Heard(Filter{For: "reads"}, s.Pos())
	if got := s.Stale(72 * time.Hour); !slices.Equal(got, []string{"archived"}) {
		t.Fatalf("stale: %v", got)
	}
}

// A room opened by its title alone has a hidden id for a name: words and reads by the title reach it.
func TestRoomByTitle(t *testing.T) {
	s := openTest(t, t.TempDir())
	mustPost(t, s, "", "a1b2c3d4e5f6", "card", fold.CardBody{Fields: map[string]string{"topic": "Флоу тестирования"}})
	mustPost(t, s, "", "Флоу тестирования", "msg", fold.MsgBody{Text: "here"})
	st, err := s.RoomState("Флоу тестирования", 10)
	if err != nil || st.Name != "a1b2c3d4e5f6" || len(st.Entries) < 2 {
		t.Fatalf("by its title: %v %+v", err, st)
	}
	for _, r := range s.Rooms() {
		if r.Name == "Флоу тестирования" {
			t.Fatal("the title opened a room of its own")
		}
	}
	// What asks of a room compares names: called by its title, it is the room of that name still.
	s.Join("bot")
	if err := s.Enter("bot", []string{"Флоу тестирования"}); err != nil {
		t.Fatalf("entered by its title: %v", err)
	}
	mustPost(t, s, "", "sub", "card", fold.CardBody{Fields: map[string]string{"folder": "a1b2c3d4e5f6"}})
	_, sb := s.Subscribe(Filter{For: "bot", Room: "a1b2c3d4e5f6"}, s.Pos())
	defer s.Unsubscribe(sb)
	if st, _ = s.RoomState("Флоу тестирования", 10); !slices.Equal(st.Under, []string{"sub"}) || !slices.Contains(st.Members, MemberView{Name: "bot", Kind: "agent", Listening: true}) {
		t.Fatalf("by its title: under it %v, members %+v", st.Under, st.Members)
	}
	ask := mustPost(t, s, "bot", "Флоу тестирования", "ask", fold.AskBody{Text: "go?", To: []string{"alice"}})
	mustPost(t, s, "", "Флоу тестирования", "answer", fold.AnswerBody{Ask: ask.ID, Text: "yes"})
}

// A write with no room named went to a room without a title, whichever came first.
func TestNoRoomNamedIsNoRoom(t *testing.T) {
	s := openTest(t, t.TempDir())
	mustPost(t, s, "", "r1", "msg", fold.MsgBody{Text: "hi"})
	if _, err := tryPost(s, "", "", "msg", fold.MsgBody{Text: "to nowhere"}); err == nil {
		t.Fatalf("a message with no room is in one: %s", texts(s, "r1"))
	}
	if st, err := s.RoomState("", 1); err == nil {
		t.Fatalf("no name reads %s", st.Name)
	}
}

// A room's title, its topic, is one line of at most 64 characters, as long as a room's name.
func TestTitleIsShort(t *testing.T) {
	s := openTest(t, t.TempDir())
	if _, err := tryPost(s, "", "r", "card", fold.CardBody{Fields: map[string]string{"topic": strings.Repeat("я", 65)}}); err == nil {
		t.Fatal("a 65-character title passed")
	}
	if _, err := tryPost(s, "", "r", "card", fold.CardBody{Fields: map[string]string{"topic": "two\nlines"}}); err == nil {
		t.Fatal("a title of two lines passed")
	}
	mustPost(t, s, "", "r", "card", fold.CardBody{Fields: map[string]string{"topic": strings.Repeat("я", 64)}})
}

// A room's members come in one order at every read, agents and loops by
// name together: the page draws the feed anew when the members change, and an
// order that changed from read to read had it drawn anew at every event.
func TestMembersInOneOrder(t *testing.T) {
	s := openTest(t, t.TempDir())
	want := []string{"alice"} // the room's human, before the rest
	for i := range 12 {
		name, kind := fmt.Sprintf("m%02d", i), []string{"agent", "loop"}[i%2]
		if _, err := s.join(name, kind); err != nil {
			t.Fatal(err)
		}
		mustPost(t, s, name, "r1", "msg", fold.MsgBody{Text: "here"})
		want = append(want, name)
	}
	for range 50 {
		st, err := s.RoomState("r1", 1)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, m := range st.Members {
			got = append(got, m.Name)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("members %v, want %v", got, want)
		}
	}
}

// Who the human removed, and how far each name read, in a file that does not
// parse: it goes aside with a word in the log, as every settings file does,
// not written over unseen.
func TestBrokenStateFilesGoAside(t *testing.T) {
	dir := t.TempDir()
	for _, f := range []string{"dropped.json", "waits.json"} {
		os.WriteFile(filepath.Join(dir, f), []byte(`{"bot": tr`), 0o600)
	}
	s := openTest(t, dir)
	s.Join("bot")
	if err := s.Drop("bot"); err != nil { // writes dropped.json
		t.Fatal(err)
	}
	if err := s.SaveWaits(); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"dropped.json.bad", "waits.json.bad"} {
		if b, _ := os.ReadFile(filepath.Join(dir, f)); string(b) != `{"bot": tr` {
			t.Errorf("%s: %q, want what the broken file held", f, b)
		}
	}
}

// Read again, a list stands as it stood: rooms no one spoke in, and questions and tasks of one moment, came in the
// order of a map, another at each read, and jumped in the page's list at every event.
func TestListsKeepTheirOrder(t *testing.T) {
	s := openTest(t, t.TempDir())
	s.now = func() time.Time { return time.UnixMilli(1e12) }
	s.Join("bot")
	rooms := []string{"a", "b", "c", "d", "e", "f"}
	if err := s.Enter("bot", rooms); err != nil {
		t.Fatal(err)
	}
	read := func() string {
		var out []string
		for _, r := range s.Rooms() {
			out = append(out, r.Name)
		}
		st, _ := s.RoomState("a", 10)
		for _, a := range append(s.OpenAsks("alice"), st.Asks...) {
			out = append(out, a.Text)
		}
		for _, k := range st.Tasks {
			out = append(out, k.Title)
		}
		return strings.Join(out, " ")
	}
	was := read()
	for range 20 {
		if now := read(); now != was {
			t.Fatalf("rooms %q, then %q", was, now)
		}
	}
	for _, n := range rooms {
		mustPost(t, s, "bot", "a", "ask", fold.AskBody{Text: n + "?", To: []string{"alice"}})
		mustPost(t, s, "bot", "a", "task", fold.TaskBody{Text: n})
	}
	was = read()
	for range 20 {
		if now := read(); now != was {
			t.Fatalf("%q, then %q", was, now)
		}
	}
}
