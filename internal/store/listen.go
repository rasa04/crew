package store

// Who hears what: subscriptions, what wakes a participant, where its next
// watch picks up, and notices, which are no entries.

import (
	"cmp"
	"encoding/json"
	"maps"
	"slices"
	"time"

	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/journal"
)

type Filter struct {
	For  string
	Room string
	// Closes: an observer mirroring For's questions elsewhere (a bot, a
	// notification) hears them close too — answered by anyone, For among
	// them, or replaced — to close its copies.
	Closes bool
	// Session: the process the listener runs under (a watch's parent: the
	// Claude Code session it listens for); 0 when unknown.
	Session int
	// Skip: a peer whose entries the listener leaves out, as they came from
	// it; a catch-up from that peer then never fills the listener's buffer.
	Skip string
	// Folder: a folder link's reader hears the rooms of the folder this room heads, its folders' too, as they are now.
	Folder string
	// Guest: a share link's reader gets bookkeeping (member, mute, archive)
	// as a bare event its page redraws on, not the keys those entries name.
	Guest bool
	// Since: entries older than this (ms) are left out — a share link
	// without the room's history; 0 lets everything through.
	Since int64
	// Acks: the listener says itself how far its events were handled (Heard):
	// one sent to it is not one its agent got.
	Acks bool
}

// Sub is a subscription: what matches its filter comes on C, which closes
// when the subscriber falls too far behind.
type Sub struct {
	C  <-chan View
	f  Filter
	ch chan View
}

// betweenWaits: an agent that has no watch and calls wait between its steps hears at the next one, so for so long after
// a wait it listens still. Told as deaf at every step, it was written off by those who had something to say to it.
const betweenWaits = 3 * time.Minute

// Polled: a wait of name's over all rooms was answered, and its agent went on to its next step.
func (s *Store) Polled(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.polled[name] = s.now().UnixMilli()
}

// between: name is between two waits.
func (s *Store) between(name string) bool {
	at, ok := s.polled[name]
	return ok && s.now().Sub(time.UnixMilli(at)) < betweenWaits
}

// hangUp ends every listener for name.
func (s *Store) hangUp(name string) {
	delete(s.polled, name)
	for sb := range s.subs {
		if sb.f.For == name {
			close(sb.ch)
			delete(s.subs, sb)
		}
	}
}

// Listeners: the names someone here listens for, sorted; empty, not nil:
// the page reads no list as a share link's, which is not told.
func (s *Store) Listeners() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	on := map[string]bool{}
	for sb := range s.subs {
		if sb.f.For != "" {
			on[sb.f.For] = true
		}
	}
	for n := range s.polled {
		if s.between(n) {
			on[n] = true
		}
	}
	return append([]string{}, slices.Sorted(maps.Keys(on))...)
}

// Subscribe returns what matched after pos and registers for what comes next,
// atomically, so nothing slips between the two.
func (s *Store) Subscribe(f Filter, after uint64) ([]View, *Sub) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var backlog []View
	if after > uint64(len(s.all)) { // from before an older copy of ~/.crew was put back: whoever holds it has all the copy came with
		after = s.began
	}
	for _, r := range s.all[after:] {
		if s.match(f, r) {
			backlog = append(backlog, s.view(r))
		}
	}
	// Waiting notices go out once, whatever the cursor. They are dated at
	// the cursor or the last entry handed out: a later date would move a
	// cursor shared across rooms past entries it has not read.
	if kept := s.mailbox[f.For][:0]; f.For != "" {
		at := after
		if len(backlog) > 0 {
			at = backlog[len(backlog)-1].Pos
		}
		for _, v := range s.mailbox[f.For] {
			if f.Room == "" || f.Room == v.Room {
				v.Pos, v.solo = at, true // out of the mailbox, it is with nobody else
				backlog = append(backlog, v)
			} else {
				kept = append(kept, v)
			}
		}
		if s.mailbox[f.For] = kept; len(kept) == 0 { // every name that ever listened, each loop's too, would stay in waits.json
			delete(s.mailbox, f.For)
		}
	}
	ch := make(chan View, 256)
	sb := &Sub{C: ch, f: f, ch: ch}
	s.subs[sb] = struct{}{}
	return backlog, sb
}

// listening: someone here listens for name in room, or in any one ("").
func (s *Store) listening(name, room string) bool {
	for sb := range s.subs {
		if sb.f.For == name && (sb.f.Room == "" || room == "" || sb.f.Room == room) {
			return true
		}
	}
	return s.between(name)
}

// HeldElsewhere: another session here listens for name, so a second session
// must not take it (an orchestrator's name above all). A listener of unknown
// session does not count, nor one of session 1: Git Bash on Windows gives a
// native parent's $PPID as 1, whichever session it is.
func (s *Store) HeldElsewhere(name string, session int) bool {
	if session <= 1 {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if name == Orchestrator && session == s.orch { // its own, whatever process its listener takes for its session
		return false
	}
	for sb := range s.subs {
		if sb.f.For == name && sb.f.Session > 1 && sb.f.Session != session {
			return true
		}
	}
	return false
}

// OrchestratedElsewhere: another session joined as the orchestrator, runs and listens, be it by a listener that tells no
// session or by a wait now and then: a second one does not join.
func (s *Store) OrchestratedElsewhere(session int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.orch > 1 && s.orch != session && s.listening(Orchestrator, "")
}

// Heard notes how far a listener for a name has read, so its next watch,
// after a resume or a dead watch, picks up what came in between.
func (s *Store) Heard(f Filter, pos uint64) {
	if f.For == "" || f.Room != "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.heard[f.For] = max(s.heard[f.For], min(pos, uint64(len(s.all)))) // past the end, it would skip what comes next
	s.heardAt[f.For] = s.now().UnixMilli()
}

// cursorAge: a name nobody listened to for longer starts from now. A month
// away is past a vacation; a backlog older than that would wake its session
// on stale news, which stays in the rooms to read.
const cursorAge = 30 * 24 * time.Hour

// Forget: what came for name before now is not replayed to its next listener: its cursor and waiting notices go,
// as for a name lent to a new task.
func (s *Store) Forget(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.heard, name)
	delete(s.heardAt, name)
	delete(s.mailbox, name)
}

// Resume is where a new listener for name starts: after what its last one
// read, or now for a name nobody listened to, or nobody for cursorAge: what
// came for it before now is then not replayed. Such cursors are dropped here.
func (s *Store) Resume(name string) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	for n, at := range s.heardAt {
		if s.now().Sub(time.UnixMilli(at)) > cursorAge {
			delete(s.heard, n)
			delete(s.heardAt, n)
		}
	}
	if p, ok := s.heard[name]; ok {
		return p
	}
	return uint64(len(s.all))
}

// Unsubscribe ends a subscription. unsent is what it was given and did not pass on: its reader was gone.
func (s *Store) Unsubscribe(sb *Sub, unsent ...View) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.subs, sb)
	if _, ok := s.heard[sb.f.For]; ok && sb.f.Room == "" { // it listened until now
		s.heardAt[sb.f.For] = s.now().UnixMilli()
	}
	// A wait returns its first event and leaves: notices queued behind it go
	// back to the mailbox (entries are found again by cursor).
	for len(sb.ch) > 0 {
		unsent = append(unsent, <-sb.ch)
	}
	for _, v := range unsent {
		if v.solo { // another listener has it otherwise
			s.mailbox[sb.f.For] = append(s.mailbox[sb.f.For], v)
		}
	}
}

// publish never blocks the writer: a subscriber that fell 256 events behind is
// dropped and reconnects from its last pos.
func (s *Store) publish(r *fold.Rec) {
	for sb := range s.subs {
		if !s.match(sb.f, r) {
			continue
		}
		select {
		case sb.ch <- s.view(r):
		default:
			close(sb.ch)
			delete(s.subs, sb)
		}
	}
}

// match decides what wakes a participant: messages and questions addressed to
// it or to all it is one of, and answers to its own questions. A room
// the participant muted only lets through its own human and answers to its
// questions.
func (s *Store) match(f Filter, r *fold.Rec) bool {
	if f.Skip != "" && r.Via == f.Skip || r.TS < f.Since {
		return false
	}
	if f.Room != "" && r.Room.Name != f.Room || f.Folder != "" && !s.under(f.Folder, r.Room.Name) {
		return false
	}
	if f.For == "" {
		return true
	}
	if f.Closes && s.closesAskTo(r, f.For) {
		return true
	}
	if a := r.Room.Asks[r.ID]; f.Closes && r.Kind == "ask" && a != nil && a.AnsweredBy != "" {
		return false // closed before it came (a peer's feeds come in no order): the observer has heard its close, or never will
	}
	me := s.fold.PubOf(f.For)
	if s.fold.SameHuman(r.Author, me) { // one's own words, from this device or another
		return false
	}
	if s.fold.Hosts[r.Room.ID] != "" && !r.Room.Members[me] && !(s.fold.Away[r.Room.ID] && me == s.fold.Owner.Pub) { // another person's room reaches only who was let in
		return false
	}
	switch r.Kind {
	case "msg", "ask":
		named := slices.Contains(r.To, f.For) || s.fold.Meant(r.To, me)
		if !(named && !s.namesake(r.Author, f.For, me)) && !(slices.Contains(r.To, "all") && s.oneOfAll(r, me)) {
			return false
		}
		return !r.Room.Muted[me] || s.fold.SameHuman(r.Author, s.fold.OwnerOf[me])
	case "answer":
		a := r.Room.Answers[r.ID] // an answer the fold dropped wakes no one
		return a != nil && s.fold.SameHuman(a.Author, me)
	}
	return false
}

// namesake: me, an agent of this device, has one of its name on the author's device, another of this person's: words
// said there to that name are for that one.
func (s *Store) namesake(author, name, me string) bool {
	home := cmp.Or(s.fold.OwnerOf[author], author)
	if !s.fold.Devices[home] || s.fold.Kinds[me] != "agent" {
		return false
	}
	for pub, n := range s.fold.Names {
		if n == name && s.fold.OwnerOf[pub] == home {
			return true
		}
	}
	return false
}

// oneOfAll: words to all in r's room are to me: a member, no loop; an agent
// only what came once it was in, as a watch hears it live: let into a room,
// it was woken by the room's old words at the next restart of its watch.
func (s *Store) oneOfAll(r *fold.Rec, me string) bool {
	kind, came := s.fold.Kinds[me], r.Room.Came[me]
	return r.Room.Members[me] && kind != "loop" && (kind != "agent" || r.Pos > came.Pos || journal.Before(&came.Entry, &r.Entry)) // the entry that let it in may be back after them (rejoin)
}

// closesAskTo tells whether r closes a question to name: an answer to it, or
// a question replacing it.
func (s *Store) closesAskTo(r *fold.Rec, name string) bool {
	var b struct {
		Ask      string `json:"ask"`
		Replaces string `json:"replaces"`
	}
	if (r.Kind != "answer" && r.Kind != "ask") || json.Unmarshal(r.Body, &b) != nil {
		return false
	}
	a := r.Room.Asks[b.Ask]
	if r.Kind == "ask" {
		a = r.Room.Asks[b.Replaces]
	}
	return a != nil && s.asked(a, name)
}

// notice tells one local participant something that is not an entry: it is
// not stored or synced. A listener hears it now; otherwise it waits in the
// mailbox for the next wait or watch.
func (s *Store) notice(roomName, pub, text string, toWait bool) {
	b, _ := json.Marshal(fold.MsgBody{Text: text})
	v := View{Pos: uint64(len(s.all)), Room: roomName, From: "crew", Kind: "notice", TS: s.now().UnixMilli(), Body: b}
	name := s.fold.Names[pub]
	var to, here []*Sub
	for sb := range s.subs {
		if sb.f.For == name && (sb.f.Room == "" || sb.f.Room == roomName) {
			to = append(to, sb)
			if sb.f.Room != "" {
				here = append(here, sb)
			}
		}
	}
	if toWait && len(here) > 0 { // "free" is for the wait on this very room (lease --wait); a lost lease is for the session
		to = here
	}
	v.solo = len(to) == 1
	heard := false
	for _, sb := range to {
		select {
		case sb.ch <- v:
			heard = true
		default:
			close(sb.ch)
			delete(s.subs, sb)
		}
	}
	if !heard {
		s.mailbox[name] = append(s.mailbox[name][max(0, len(s.mailbox[name])-19):], v)
	}
}
