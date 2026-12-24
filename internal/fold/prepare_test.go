package fold

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

// A name a letter off another is near it; one that only shares its letters
// is not.
func TestNear(t *testing.T) {
	for a, b := range map[string]bool{"bott": true, "bo": true, "bat": true, "Bot": true, "bto": false, "return": false, "rasa": false} {
		if near(a, "bot") != b {
			t.Errorf("near(%q, bot) = %v", a, !b)
		}
	}
}

// logOf is a room r of log, an entry a line: ID AUTHOR KIND TO in THREAD: TEXT, TO by commas, THREAD - for the feed (of an
// answer, the question; of a pin, what it pins). rasa (on a PC too) and bob are people, tick a loop, the rest agents.
func logOf(log string) (*Fold, *Room) {
	f, room := New(""), NewRoom("r")
	room.Name, f.Rooms["r"] = "r", room
	f.Owner = &Ident{Name: "rasa", Kind: "human", Pub: "rasa"}
	f.Devices["pc"] = true
	for _, n := range []string{"rasa", "pc", "bob", "bot", "karp", "tick"} {
		f.Names[n], f.Kinds[n] = n, "agent"
	}
	f.Names["pc"] = "rasa"
	f.Kinds["rasa"], f.Kinds["pc"], f.Kinds["bob"], f.Kinds["tick"] = "human", "human", "human", "loop"
	for l := range strings.Lines(log) {
		head, text, _ := strings.Cut(strings.TrimSpace(l), ": ")
		w := strings.Fields(head) // id author kind to in thread
		if len(w) == 0 {
			continue
		}
		at, to := strings.TrimPrefix(w[5], "-"), strings.Split(w[3], ",")
		body := map[string]any{"text": text, "thread": at}
		switch w[2] {
		case "answer":
			body = map[string]any{"text": text, "ask": at}
		case "pin":
			body = map[string]any{"entry": at, "on": true}
		case "ask":
			room.Asks[w[0]] = &Ask{ID: w[0], Author: w[1], To: to}
		case "task":
			room.Tasks[w[0]] = &Task{ID: w[0]}
		}
		r := &Rec{To: to}
		r.ID, r.Author, r.Kind = w[0], w[1], w[2]
		r.Body, _ = json.Marshal(body)
		room.Log = append(room.Log, r)
	}
	return f, room
}

// Where bot's words go when it names no thread, and when it names th1: under the human's words that still wait on it.
func TestWhereAReplyGoes(t *testing.T) {
	for _, c := range []struct {
		what, log string
		to        string // whom its words are to, by commas
		no, th1   string // the thread, none named and th1 named
	}{
		{"no one spoke to it", `
			th1 karp msg all in -: hi
			aa1 rasa msg karp in th1: and you?`, "rasa", "", "th1"},
		{"asked in two threads: the newest", `
			th1 bot msg rasa in -: one
			th2 bot msg rasa in -: two
			aa1 rasa msg bot in th1: why?
			aa2 rasa msg bot in th2: when?`, "rasa", "th2", "th1"},
		{"the newest answered: the older one still waits", `
			th1 karp msg all in -: one
			th2 karp msg all in -: two
			th3 karp msg all in -: three
			aa1 rasa msg bot in th3: why?
			aa2 rasa msg bot in th2: when?
			aa3 bot msg rasa in th2: now`, "rasa", "th3", "th3"},
		{"both answered: the talk goes on where it was last", `
			th1 karp msg all in -: one
			th2 karp msg all in -: two
			aa1 rasa msg bot in th1: why?
			aa2 rasa msg bot in th2: when?
			aa3 bot msg rasa in th2: now
			aa4 bot msg rasa in th1: so`, "rasa", "th2", "th1"},
		{"a loop or an agent called it there, not a human", `
			th1 rasa msg karp in -: one
			th2 karp msg all in -: two
			aa1 tick msg bot in th2: red?
			aa2 karp msg bot in th2: look?`, "rasa", "", "th1"},
		{"another human asked: words to rasa are not the answer", `
			th1 karp msg all in -: one
			th2 karp msg all in -: two
			aa1 bob msg bot in th2: why?`, "rasa", "", "th1"},
		{"two humans asked: each is answered where they did", `
			th1 karp msg all in -: one
			th2 karp msg all in -: two
			th3 karp msg all in -: three
			aa1 rasa msg bot in th3: why?
			aa2 bob msg bot in th2: when?`, "bob", "th2", "th2"},
		{"rasa answered its question", `
			th1 karp msg all in -: one
			as1 bot ask rasa in -: push?
			aa1 rasa answer bot in as1: yes`, "rasa", "as1", "as1"},
		{"rasa answered another's", `
			th1 karp msg all in -: one
			as1 karp ask rasa in -: push?
			aa1 rasa answer karp in as1: yes`, "rasa", "", "th1"},
		{"a request in the feed", `
			th1 karp msg all in -: one
			aa1 rasa msg bot in -: redo it`, "rasa", "", ""},
		{"a request in the feed after a question in a thread", `
			th1 karp msg all in -: one
			th2 karp msg all in -: two
			aa1 rasa msg bot in -: redo it
			aa2 rasa msg bot in th2: when?`, "rasa", "th2", "th2"},
		{"it spoke in the feed since", `
			th1 karp msg all in -: one
			th2 karp msg all in -: two
			aa1 rasa msg bot in th2: when?
			aa2 bot msg rasa in -: done`, "rasa", "", "th1"},
		{"it spoke in the feed to agents and loops alone since", `
			th1 karp msg all in -: one
			th2 karp msg all in -: two
			aa1 rasa msg bot in th2: when?
			aa2 bot msg karp,tick in -: look`, "rasa", "th2", "th2"},
		{"they spoke last in the thread named, to another", `
			th1 karp msg all in -: one
			th2 karp msg all in -: two
			aa1 rasa msg bot in th2: when?
			aa2 rasa msg karp in th1: take bot in`, "rasa", "th2", "th1"},
		{"another human spoke last in the thread named", `
			th1 karp msg all in -: one
			th2 karp msg all in -: two
			aa1 rasa msg bot in th2: when?
			aa2 bob msg karp in th1: take bot in
			aa3 karp msg bot in th1: come`, "rasa", "th2", "th2"},
	} {
		f, room := logOf(c.log)
		to := strings.Split(c.to, ",")
		if got := f.replyThread(room, "bot", "bot", to); got != c.no {
			t.Errorf("%s: to %q, want %q", c.what, got, c.no)
		}
		if got := f.carried(room, "bot", "bot", "th1", to); got != c.th1 {
			t.Errorf("%s: with th1 named, to %q, want %q", c.what, got, c.th1)
		}
	}
}

// The human's untagged words in a thread go to those who speak in it: not to a loop, to themself, or to one who only
// pinned what it hangs from.
func TestThreadPeople(t *testing.T) {
	f, room := logOf(`
		as1 bot ask rasa in -: push?
		th2 karp msg all in -: elsewhere
		aa1 bob answer bot in as1: yes
		aa2 tick msg all in as1: green
		aa3 bot msg all in as1: pushed
		aa4 pc msg all in as1: thanks
		aa5 karp pin all in as1:
		aa6 zoe answer karp in th2: no`)
	if got := f.threadPeople(room, "as1", "rasa"); !slices.Equal(got, []string{"bot", "bob"}) {
		t.Errorf("the thread's people: %v", got)
	}
	for id, root := range map[string]string{"as1": "as1", "aa1": "as1", "aa3": "as1", "aa5": "aa5", "th2": "th2"} {
		if got := f.threadRoot(room, id); got != root {
			t.Errorf("%s hangs from %s, want %s", id, got, root)
		}
	}
}

// Of two entries an id's start is the same for, neither is taken: an answer or an edit would go to the wrong one.
func TestAnIDThatFitsTwo(t *testing.T) {
	f, room := logOf(`
		abcd1 bot ask rasa in -: push?
		abcd2 bot ask rasa in -: merge?
		ffff1 bot task all in -: build
		eeee1 bot msg all in -: hi`)
	far := NewRoom("far")
	far.Name, far.Asks["ffff9"], f.Rooms["far"] = "far", &Ask{ID: "ffff9"}, far
	for id, want := range map[string]string{"abcd": "ambiguous", "abc": "no entry #abc here", "#abcd1": "", "9999": "no entry #9999 in r"} {
		if got, err := f.resolve(room, id); (err == nil) != (want == "") || err != nil && !strings.Contains(err.Error(), want) {
			t.Errorf("entry %s: %q, %v; want %q", id, got, err, want)
		}
	}
	if _, err := f.ThreadOf(nil, "abcd1"); err == nil {
		t.Error("an entry of a room not there")
	}
	for id, want := range map[string]string{"abcd": "ambiguous", "abc": "at least 4", "#abcd1": "", "eeee1": "no question", "ffff9": "no question"} {
		if _, a, err := f.findAsk("r", id); (err == nil) != (want == "") || err != nil && !strings.Contains(err.Error(), want) {
			t.Errorf("question %s: %+v, %v; want %q", id, a, err, want)
		}
	}
	if in, a, err := f.findAsk("", "ffff"); err != nil || in != far || a.ID != "ffff9" {
		t.Errorf("a question of any room: %v", err)
	}
	if id, err := f.resolveTask(room, "ffff"); err != nil || id != "ffff1" {
		t.Errorf("a task: %q %v", id, err)
	}
	if _, err := f.resolveTask(room, "eeee"); err == nil {
		t.Error("a message for a task")
	}
}
