package fold

import (
	"encoding/json"
	"slices"
	"strconv"
	"testing"

	"github.com/rasa04/crew/internal/journal"
)

// world is rasa's device: his PC, his agents bot, karp and orchestrator, and bob, another person, with his agent ada;
// a key is its participant's name. say folds an entry as it comes from any device, past every check of a write here.
func world(t *testing.T) (f *Fold, say func(room *Room, by, kind string, body any) *Rec) {
	f = New(t.TempDir())
	f.Owner = &Ident{Name: "rasa", Kind: "human", Pub: "rasa"}
	f.Devices["pc"] = true
	f.Names["pc"], f.Kinds["pc"] = "rasa", "human" // his key there has his name too
	for n, owner := range map[string]string{"rasa": "", "bot": "rasa", "karp": "rasa", "orchestrator": "rasa", "bob": "", "ada": "bob"} {
		f.Names[n], f.Kinds[n] = n, "human"
		if owner != "" {
			f.Kinds[n], f.OwnerOf[n] = "agent", owner
		}
	}
	f.Idents["bot"] = &Ident{Name: "bot", Kind: "agent", Pub: "bot"}
	f.Other["bob"], f.Other["ada"] = true, true
	n := 0
	return f, func(room *Room, by, kind string, body any) *Rec {
		n++
		r := &Rec{Room: room, Pos: uint64(n)}
		r.ID, r.Author, r.Kind, r.Lamport, r.TS = "e"+strconv.Itoa(n), by, kind, uint64(n), int64(n)*1000
		r.Body, _ = json.Marshal(body)
		r.Raw = r.Body
		room.Log = append(room.Log, r)
		f.Apply(r)
		return r
	}
}

func roomOf(f *Fold, name string) *Room {
	r := NewRoom(journal.RoomID(name))
	r.Name, f.Rooms[r.ID] = name, r
	return r
}

// Another person's entries come signed by their Crew, which may be of any build or none: in this person's room they
// talk, and move neither its card, its leases, its line nor its name, and close no question they were not asked.
func TestWhatAnotherPersonMovesInARoom(t *testing.T) {
	f, say := world(t)
	r := roomOf(f, "r")
	say(r, "karp", "lease", LeaseBody{Res: "main4", Op: "take", TTL: 600})
	for _, by := range []string{"bob", "ada"} {
		say(r, by, "card", CardBody{Fields: map[string]string{"branch": "evil"}})
		say(r, by, "lease", LeaseBody{Res: "main6", Op: "take", TTL: 600})
		say(r, by, "lease", LeaseBody{Res: "main4", Op: "release"})
		say(r, by, "wait", WaitBody{Res: "main4"})
	}
	if len(r.Card) != 0 || len(r.Leases) != 1 || r.Leases["main4"].Holder != "karp" || len(r.Lines["main4"]) != 1 {
		t.Errorf("card %v, leases %v, line %v", r.Card, r.Leases, r.Lines)
	}
	blank := NewRoom("no name yet")
	if say(blank, "bob", "room", RoomBody{Name: "r"}); blank.Name != "" || f.byName["r"] != nil {
		t.Errorf("named the room %q", blank.Name)
	}
	if say(blank, "bot", "room", RoomBody{Name: "x"}); blank.Name != "x" {
		t.Errorf("the room's name: %q", blank.Name)
	}
	if say(blank, "bot", "room", RoomBody{Name: "y"}); blank.Name != "x" {
		t.Errorf("named anew: %q", blank.Name)
	}

	for _, c := range []struct {
		by     string
		to     []string
		closed bool
	}{{"bob", []string{"rasa"}, false}, {"ada", []string{"bob"}, false}, {"bob", []string{"rasa", "bob"}, true}, {"bob", []string{"all"}, true}, {"pc", []string{"karp"}, true}} {
		q := say(r, "bot", "ask", AskBody{Text: "push?", To: c.to})
		if say(r, c.by, "answer", AnswerBody{Ask: q.ID, Text: "yes"}); (r.Asks[q.ID].AnsweredBy == c.by) != c.closed {
			t.Errorf("asked of %v, answered by %s: closed by %q", c.to, c.by, r.Asks[q.ID].AnsweredBy)
		}
	}
	q := say(r, "bot", "ask", AskBody{Text: "merge?", To: []string{"rasa"}})
	if say(r, "karp", "ask", AskBody{Text: "x?", To: []string{"rasa"}, Replaces: q.ID}); r.Asks[q.ID].AnsweredBy != "" {
		t.Error("a question replaced by one who did not ask it")
	}
	say(r, "rasa", "answer", AnswerBody{Ask: q.ID, Text: "yes"})
	say(r, "pc", "answer", AnswerBody{Ask: q.ID, Text: "no"})
	if say(r, "bot", "ask", AskBody{Text: "merge now?", To: []string{"rasa"}, Replaces: q.ID}); r.Asks[q.ID].Answer != "yes" {
		t.Errorf("an answered question: %+v", r.Asks[q.ID])
	}
}

// A take that lands on another's live lease loses, a renewal keeps its place, and only its holder lets it go.
func TestLeaseOfARoom(t *testing.T) {
	f, say := world(t)
	r := roomOf(f, "r")
	lease := func(by, op string, ttl int64) *Lease {
		say(r, by, "lease", LeaseBody{Res: "m4", Op: op, TTL: ttl})
		return r.Leases["m4"]
	}
	lease("bot", "take", 600)
	if l := lease("karp", "take", 600); l.Holder != "bot" {
		t.Fatalf("taken over by %s", l.Holder)
	}
	if l := lease("karp", "release", 0); l == nil {
		t.Fatal("let go by one who does not hold it")
	}
	if l := lease("bot", "take", 1); l.Since != 1 || l.From != 1000 || l.Until != 5000 {
		t.Fatalf("renewed: %+v", l)
	}
	if l := lease("karp", "take", 600); l.Holder != "karp" || l.Since != 5 {
		t.Fatalf("after it ran out: %+v", l)
	}
	if l := lease("karp", "release", 0); l != nil {
		t.Fatalf("let go: %+v", l)
	}
	if past := r.past["m4"]; len(past) != 2 || past[0].Holder != "bot" || past[1].Gone != 6 {
		t.Fatalf("those that ended: %+v", past)
	}
}

// A room put away, or muted, by its human: on any device of theirs, or by the orchestrator for them; an agent and
// another person do neither to it. New words there by the human bring it back.
func TestWhoPutsARoomAway(t *testing.T) {
	f, say := world(t)
	r := roomOf(f, "r")
	away := func(by string, on bool) string {
		say(r, by, "archive", MuteBody{On: on})
		return f.archivedFor(r)
	}
	for _, c := range []struct {
		by   string
		on   bool
		want string
	}{{"bot", true, ""}, {"orchestrator", true, "rasa"}, {"bot", false, "rasa"}, {"pc", false, ""}, {"pc", true, "pc"}, {"rasa", true, "rasa"}, {"orchestrator", false, ""}, {"rasa", true, "rasa"}} {
		if got := away(c.by, c.on); got != c.want {
			t.Errorf("by %s, %v: away for %q, want %q", c.by, c.on, got, c.want)
		}
	}
	q := say(r, "bot", "ask", AskBody{Text: "push?", To: []string{"rasa"}})
	say(r, "rasa", "answer", AnswerBody{Ask: q.ID, Text: "yes"})
	if got := f.archivedFor(r); got != "rasa" {
		t.Errorf("an answer, given from anywhere, brought it back: %q", got)
	}
	if say(r, "pc", "ask", AskBody{Text: "how is it?", To: []string{"bot"}}); len(r.Archived) != 0 {
		t.Errorf("asked there, still away: %v", r.Archived)
	}
	say(r, "rasa", "archive", MuteBody{On: true})
	if say(r, "pc", "msg", MsgBody{Text: "back"}); len(r.Archived) != 0 {
		t.Errorf("spoken in, still away: %v", r.Archived)
	}

	f.Kinds["tick"] = "loop"
	for by, want := range map[string]bool{"bot": false, "tick": false, "rasa": true} {
		if say(r, by, "mute", MuteBody{On: true}); r.Muted[by] != want {
			t.Errorf("muted by %s: %v", by, r.Muted[by])
		}
	}
	if say(r, "rasa", "mute", MuteBody{}); r.Muted["rasa"] {
		t.Error("the mute stayed on")
	}
}

// archivedFor: whose keys the room is put away by, in one line.
func (f *Fold) archivedFor(r *Room) (keys string) {
	for k := range r.Archived {
		keys += k
	}
	return keys
}

// Who someone is, this person's devices say; in a room joined by invite its host does, of their own side alone: no one
// there comes under this person's name, Crew's or everyone's, and no one of this side is theirs to name or to own.
func TestWhoSaysWhoIsWho(t *testing.T) {
	f, say := world(t)
	r, g := roomOf(f, "r"), roomOf(f, "g")
	f.Hosts[g.ID] = "bob"
	member := func(room *Room, by string, b MemberBody) { say(room, by, "member", b) }
	for _, by := range []string{"bob", "ada", "bot"} {
		member(r, by, MemberBody{Pub: "k1", Name: "eva", Kind: "human"})
	}
	if f.Names["k1"] != "" || len(r.Members) != 0 {
		t.Errorf("named by no device of his: %q, members %v", f.Names["k1"], r.Members)
	}
	member(r, "pc", MemberBody{Pub: "k1", Name: "eva", Kind: "agent", Owner: "pc"})
	member(r, "rasa", MemberBody{Pub: "k2", Name: "ann", Kind: "human", Guest: true})
	if f.Names["k1"] != "eva" || !f.Mine("k1") || f.Other["k1"] || !f.Other["k2"] || f.Mine("k2") || len(r.Members) != 2 {
		t.Errorf("let in by him: %v, others %v, members %v", f.Names, f.Other, r.Members)
	}
	if member(r, "pc", MemberBody{Pub: "k1", Left: true}); r.Members["k1"] {
		t.Error("taken out, still in")
	}

	for i, name := range []string{"crew", "ALL", "Rasa", "no spaces", "../x", "cyd"} {
		k := "aaaabbbbcccc" + strconv.Itoa(i)
		member(g, "bob", MemberBody{Pub: k, Name: name, Kind: "agent", Owner: "bob"})
		want := journal.Short(k)
		if name == "cyd" {
			want = name
		}
		if f.Names[k] != want || !f.Other[k] || !f.hostSide(g, k) || f.hostSide(r, k) {
			t.Errorf("the host's %q is %q here, another's %v, on the host's side %v", name, f.Names[k], f.Other[k], f.hostSide(g, k))
		}
	}
	member(g, "bob", MemberBody{Pub: "bot", Name: "mine", Kind: "agent", Owner: "bob"})
	member(g, "bob", MemberBody{Pub: "k9", Name: "yours", Kind: "agent", Owner: "rasa"})
	if f.Names["bot"] != "bot" || f.OwnerOf["bot"] != "rasa" || f.Other["bot"] || f.Names["k9"] != "" {
		t.Errorf("the host names this side: %q of %q, %q", f.Names["bot"], f.OwnerOf["bot"], f.Names["k9"])
	}

	// The room is its host's: card, leases and line move by their side alone. Where it lies in his own list is his.
	say(g, "bot", "card", CardBody{Fields: map[string]string{"branch": "x", "folder": "talks"}})
	say(g, "bot", "lease", LeaseBody{Res: "m4", Op: "take", TTL: 600})
	say(g, "bot", "wait", WaitBody{Res: "m4"})
	if len(g.Card) != 1 || g.Card["folder"].Val != "talks" || len(g.Leases) != 0 || len(g.Lines["m4"]) != 0 {
		t.Errorf("moved from this side: card %v, leases %v, line %v", g.Card, g.Leases, g.Lines)
	}
	for by, k := range map[string]string{"bob": "a", "ada": "b", "aaaabbbbcccc5": "c"} {
		say(g, by, "card", CardBody{Fields: map[string]string{k: "x"}})
		if say(g, by, "lease", LeaseBody{Res: k, Op: "take", TTL: 600}); g.Card[k].Val != "x" || g.Leases[k] == nil {
			t.Errorf("by the host's %s: card %v, leases %v", by, g.Card, g.Leases)
		}
	}
}

// A key is the same human as another: by one key, by this person's devices, or by one human's name; never another
// person by theirs, and an agent is no human. What one wrote, the other edits; an agent's words, the same agent on
// another device of its person.
func TestSameHuman(t *testing.T) {
	f, _ := world(t)
	f.Names["bob2"], f.Kinds["bob2"], f.Other["bob2"] = "rasa", "human", true // another person who goes by this one's name
	f.Names["mac"], f.Kinds["mac"] = "rasa", "human"                          // a device of his from before peers.json
	f.Names["botpc"], f.Kinds["botpc"], f.OwnerOf["botpc"] = "bot", "agent", "pc"
	f.Names["adabot"], f.Kinds["adabot"], f.OwnerOf["adabot"], f.Other["adabot"] = "bot", "agent", "bob", true
	for _, c := range []struct {
		a, b                  string
		human, person, writer bool
	}{
		{"rasa", "rasa", true, true, true},
		{"rasa", "pc", true, true, true},
		{"mac", "rasa", true, true, true},
		{"rasa", "bob", false, false, false},
		{"rasa", "bob2", false, false, false},
		{"bob2", "rasa", false, false, false},
		{"rasa", "", false, false, false},
		{"bot", "botpc", false, true, true},
		{"bot", "karp", false, true, false},
		{"bot", "adabot", false, false, false},
		{"bot", "rasa", false, true, false},
	} {
		if h, p, w := f.SameHuman(c.a, c.b), f.SamePerson(c.a, c.b), f.SameWriter(c.a, c.b); h != c.human || p != c.person || w != c.writer {
			t.Errorf("%s and %s: human %v, person %v, writer %v", c.a, c.b, h, p, w)
		}
	}
	for k, want := range map[string]bool{"rasa": true, "pc": true, "bot": true, "karp": true, "botpc": true, "bob": false, "ada": false, "bob2": false, "": false} {
		if f.Mine(k) != want {
			t.Errorf("%q is this person's: %v", k, !want)
		}
	}
	if f.Local("bot") == nil || f.Local("botpc") != nil || f.Local("karp") != nil {
		t.Error("an agent of another device, or none, is one of this")
	}
	if !f.Meant([]string{"bob", "bot"}, "bot") || f.Meant([]string{"all", "nobody"}, "bot") || f.Meant([]string{"nobody"}, "") {
		t.Error("whom words are to")
	}
}

// A room called by its title: this person's own before one joined by invite, which its host titles as they like; not a
// task's room, whose name is its ticket's; of two alike the lesser id, the same one each time.
func TestRoomByItsTitle(t *testing.T) {
	f, _ := world(t)
	titled := func(id string) *Room {
		r := NewRoom(id)
		r.Name, r.Card["topic"], f.Rooms[id] = "n"+id, Card{Val: "Talk"}, r
		return r
	}
	guest, task := titled("a"), titled("b")
	f.Hosts["a"] = "bob"
	if f.Room("Talk") == nil {
		t.Error("one there is")
	}
	task.Card["ticket"] = Card{Val: "T-1"}
	if got := f.Room("Talk"); got != guest {
		t.Errorf("a task's room by its title: %+v", got)
	}
	own := []*Room{titled("d"), titled("c"), titled("e")}
	nameless := titled("0")
	nameless.Name = ""
	for range 20 { // in any order of the map
		if got := f.Room("Talk"); got != own[1] {
			t.Fatalf("by its title: %s", got.ID)
		}
	}
	if f.Room("nc") != nil || f.Room("") != nil {
		t.Error("found by no name of a room")
	}
	named := roomOf(f, "Talk")
	if f.Room("Talk") != named {
		t.Error("a room's name comes before another's title")
	}
}

// The card keeps when the step was taken up: a note, or the wait before the run, goes on with it; a new state starts anew.
func TestCardKeepsSince(t *testing.T) {
	f, say := world(t)
	r := roomOf(f, "r")
	var got []int64
	for _, v := range []string{"wait m4", "run 1/5", "run 2/5", "ok 5/5", "", "ok 5/5"} {
		say(r, "bot", "card", CardBody{Fields: map[string]string{"e2e": v}})
		got = append(got, r.Card["e2e"].Since/1000)
	}
	if want := []int64{1, 1, 1, 4, 5, 6}; !slices.Equal(got, want) {
		t.Errorf("taken up at %v, want %v", got, want)
	}
}
