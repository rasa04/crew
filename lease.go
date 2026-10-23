package main

// Leases: a resource held across rooms, the line of those waiting for it,
// one across the person's devices, and what they hear when it frees.

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rasa04/crew/internal/journal"
	"github.com/rasa04/crew/internal/platform"
)

// lostLeases: a take from another device that sorts first wins, in this room
// or another, and the local holder that already went ahead (held: the own
// leases before a sync) has to hear it. A take the winner's lease outlived in
// the fold never held at all, though the winner has let go since: its holder
// hears that, and those waiting for it that it is free. Either way a lease
// left in its room is released: renewed, it would keep its lost place; s.mu
// is held.
func (s *Store) lostLeases(held map[*Room]map[string]*leaseState) {
	now := s.now().UnixMilli()
	for room, own := range held {
		for res, was := range own {
			pub := was.holder
			l, _ := s.activeLease(res)
			switch {
			case l != nil && l.holder == pub, l == nil && was.until <= now: // still its own, or ran out: the timer tells
				continue
			case l == nil:
				s.notice(room.Name, pub, "your lease on "+res+" is void: a take from another device came first; it is free now, lease it again if you still use it", false)
				s.settle(res)
			default:
				s.notice(room.Name, pub, fmt.Sprintf("you lost %s to %s: their lease came first from another device; stop using it", res, s.name(l.holder)), false)
			}
			if mine := leaseIn(room, res, now); mine != nil && mine.holder == pub {
				if _, err := s.append(room, s.local(pub), "lease", leaseBody{Res: res, Op: "release"}); err != nil {
					log.Printf("releasing the lost lease on %s: %v", res, err)
				}
			}
		}
	}
}

// activeLease finds who holds a resource now, in any room; s.mu is held.
func (s *Store) activeLease(res string) (*leaseState, *Room) {
	g, _ := s.grants(res)
	return g.l, g.room
}

type grant struct {
	l    *leaseState
	room *Room
}

// grants folds a resource's leases in every room: the one held now, if any,
// and of those that held, the one that ended last. Two devices apart can
// each grant it in a different room. As within a room, a take that lands on
// another's live lease loses, here in (lamport, holder) order over every
// room's leases, ended ones too: the same on every device. The loser never
// held, so it does not hold once the winner lets go either, whether or not
// its device syncs again to release it (lostLeases).
func (s *Store) grants(res string) (live, last grant) {
	var all []grant
	for _, room := range s.rooms {
		for _, l := range room.past[res] {
			all = append(all, grant{l, room})
		}
		if l := room.leases[res]; l != nil {
			all = append(all, grant{l, room})
		}
	}
	slices.SortFunc(all, func(a, b grant) int {
		return cmp.Or(cmp.Compare(a.l.since, b.l.since), strings.Compare(a.l.holder, b.l.holder))
	})
	now := s.now().UnixMilli()
	var held []grant
	for _, g := range all {
		// Taken after one held in another room, before its release and before it ran out.
		if slices.ContainsFunc(held, func(h grant) bool {
			return h.room != g.room && (h.l.gone == 0 || journal.Newer(h.l.gone, h.l.holder, g.l.since, g.l.holder)) && g.l.from < h.l.until
		}) {
			continue
		}
		if g.l == g.room.leases[res] && g.l.until > now { // held now: nothing sorted after it can take its place
			return g, last
		}
		held = append(held, g)
		if last.l == nil || g.l.end() >= last.l.end() { // of two at once, the later taken
			last = g
		}
	}
	return grant{}, last
}

func leaseIn(room *Room, res string, now int64) *leaseState {
	if room == nil || room.leases[res] == nil || room.leases[res].until <= now {
		return nil
	}
	return room.leases[res]
}

// turnTime is how long the first in line has a freed resource to itself: a
// `lease --wait` takes it at once, an agent between two steps within a
// minute, and one that is gone holds the rest up no longer than this.
const turnTime = 2 * time.Minute

// waitTTL is how long a wait lasts, in ms: the longest lease. One asking again
// past it goes to the back.
const waitTTL = maxTTL * 1000

// waitBody is a "wait" entry: its author is in line for Res, synced like a
// lease so every device of the person folds one line. Pass, when set, is the
// end of the turn it let pass: it is out. For is the waiter whose turn another
// device of its person lets pass; that pass names the resource in Of, not Res,
// so builds that know only a waiter's own pass fold it into no line: read as
// its writer's own, it would hold the line up a turn. Builds before waits
// store the entry and fold nothing from it.
type waitBody struct {
	Res  string `json:"res,omitempty"`
	Pass int64  `json:"pass,omitempty"`
	For  string `json:"for,omitempty"`
	Of   string `json:"of,omitempty"`
}

// lineEv is a room's entry that moves someone in a resource's line: a wait,
// a turn let pass or a take.
type lineEv struct {
	pub     string // whom it moves
	by      string // who wrote it: pub, or another key of its person passing its turn
	lamport uint64
	ts      int64
	room    *Room
	out     bool  // a take or a turn let pass
	pass    int64 // when the turn let pass ended
}

// queued is one in line in waits.json from before lines were synced.
type queued struct{ Pub, Room string }

// spot is one's place in line for a resource, told its turn in the room it
// asked from last.
type spot struct {
	pub  string
	room *Room
	ts   int64 // when it asked first: its turn starts no earlier
	end  int64 // when its turn ends, once it has had one
}

// turn is a resource's line as every device that has the same entries folds
// it, and whose turn it is.
type turn struct {
	line []spot
	head int    // whose turn it is: -1 while the resource is held, len(line) when nobody's; those before it let theirs pass
	end  int64  // when the head's turn ends, or the lease that holds it
	why  string // what freed it, for the head
	last grant  // of the leases that held it, the one that ended last
}

// line folds the waits for res in every room in (lamport, author) order: a
// wait puts its author at the back, or, asked again from another room, keeps
// its place; a take or a turn let pass takes it out, and a wait lapses after
// waitTTL. It also answers when the last turn let pass ended, and whose it
// was; s.mu is held.
func (s *Store) line(res string, now int64) (q []spot, passed int64, by string) {
	var evs []lineEv
	for _, room := range s.rooms {
		evs = append(evs, room.lines[res]...)
	}
	slices.SortFunc(evs, func(a, b lineEv) int {
		return cmp.Or(cmp.Compare(a.lamport, b.lamport), strings.Compare(a.by, b.by))
	})
	for _, e := range evs {
		if e.ts < now-waitTTL {
			continue
		}
		i := slices.IndexFunc(q, func(w spot) bool { return w.pub == e.pub })
		// A pass another device wrote counts once, from the waiter's own
		// person, and for a wait asked before the turn it ended: one asked
		// after (it took the resource, then asked again) keeps its place.
		if e.by != e.pub && (!e.out || i < 0 || q[i].ts+turnTime.Milliseconds() > e.pass || !s.samePerson(e.by, e.pub)) {
			continue
		}
		switch {
		case e.out:
			if i >= 0 {
				q = slices.Delete(q, i, i+1)
			}
			if e.pass > passed {
				passed, by = e.pass, e.pub
			}
		case i >= 0:
			q[i].room = e.room
		default:
			q = append(q, spot{pub: e.pub, room: e.room, ts: e.ts})
		}
	}
	return q, passed, by
}

// turnOf finds whose turn it is for res now. Turns follow one another from
// when it was last freed, or from the end of the last turn let pass: a turn
// that passed moves to the next on every device by the entries' timestamps,
// with no word from the device of the one who let it pass; s.mu is held.
func (s *Store) turnOf(res string) turn {
	now := s.now().UnixMilli()
	live, last := s.grants(res)
	q, from, by := s.line(res, now)
	t := turn{line: q, head: -1, last: last}
	if live.l != nil {
		t.end = live.l.until
		return t
	}
	why := ""
	if by != "" {
		why = s.name(by) + " let its turn pass"
	}
	if l := last.l; l != nil && l.end() > from {
		from, why = l.end(), s.name(l.holder)+"'s lease ran out"
		if l.gone != 0 {
			why = "released by " + s.name(l.holder)
		}
	}
	for t.head = 0; t.head < len(q); t.head++ {
		w := &q[t.head]
		w.end = max(from, w.ts) + turnTime.Milliseconds()
		t.end, t.why = w.end, why
		if now < w.end {
			break
		}
		from, why = w.end, s.name(w.pub)+" let its turn pass"
	}
	return t
}

// told is whose turn for a resource this device last saw begin, and after
// which lease: the human may take and free it again within one turn.
type told struct {
	pub, holder string
	end         int64
	since       uint64
}

// local: pub's identity when it is on this device.
func (s *Store) local(pub string) *ident {
	if id := s.idents[s.names[pub]]; id != nil && id.pub == pub {
		return id
	}
	return nil
}

// settle does what this device owes the line for res: the person's waiters
// whose turn passed leave the line, its own whose turn it is hear that it is
// free, its own holder whose lease ran out on someone waiting hears that, and
// a timer waits for the next change. Others' devices do the same for theirs;
// s.mu is held.
func (s *Store) settle(res string) {
	t := s.turnOf(res)
	was := s.told[res]
	// A waiter's own device lets its turn pass, and so does any other of its
	// person's that saw that turn begin: one whose device is off holds nobody
	// up at the next free, and a device back from off passes nothing on the
	// log it had. ponytail: each device that saw the turn writes the pass, an
	// entry apiece folded as one; leave it to one device if the log minds.
	for _, w := range t.line[:max(t.head, 0)] {
		id, b := s.local(w.pub), waitBody{Res: res, Pass: w.end}
		if id == nil && w.pub == was.pub && w.end == was.end && s.samePerson(s.owner.pub, w.pub) {
			id, b = s.owner, waitBody{Of: res, Pass: w.end, For: w.pub}
		}
		if id == nil {
			continue
		}
		if _, err := s.append(w.room, id, "wait", b); err != nil {
			log.Printf("letting %s's turn on %s pass: %v", s.name(w.pub), res, err)
		}
	}
	if old := s.waitT[res]; old != nil {
		old.Stop()
		delete(s.waitT, res)
	}
	if t.head >= len(t.line) { // nobody waits, or every turn passed: it is free for anyone
		return
	}
	s.waitT[res] = time.AfterFunc(time.Duration(t.end-s.now().UnixMilli())*time.Millisecond+50*time.Millisecond, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.settle(res)
	})
	if t.head < 0 {
		return
	}
	w, l := t.line[t.head], t.last.l
	now := told{pub: w.pub, end: t.end}
	if l != nil {
		now.holder, now.since = l.holder, l.since
	}
	if now == was {
		return
	}
	s.told[res] = now
	if s.local(w.pub) != nil {
		text := res + " is free"
		if t.why != "" {
			text += " (" + t.why + ")"
		}
		s.notice(w.room.Name, w.pub, text+"; your turn: lease it by "+time.UnixMilli(t.end).Format("15:04:05")+" if you still need it, or the next in line gets it", true)
	}
	// A holder still at work (a build longer than its ttl) must not go on as if it held it.
	if l != nil && l.gone == 0 && (was.holder != l.holder || was.since != l.since) && s.local(l.holder) != nil {
		s.notice(t.last.room.Name, l.holder, "your lease on "+res+" ran out and the next in line was told it is free; stop using it, and lease it again to queue if you still need it", false)
	}
}

// queue puts one refused res in line, as asked in roomName: asking again
// keeps its place, and is written only from another room, which then hears
// its turn. It answers who is ahead; s.mu is held.
func (s *Store) queue(id *ident, roomName, res string) []string {
	s.settle(res) // a turn of its own that passed is let go: it goes to the back
	t := s.turnOf(res)
	ahead := t.line[max(t.head, 0):]
	i := slices.IndexFunc(ahead, func(w spot) bool { return w.pub == id.pub })
	if room := s.room(roomName); i < 0 || ahead[i].room != room {
		var err error
		if room == nil {
			room, err = s.createRoom(roomName, id)
		}
		if err == nil {
			err = s.ensureMember(room, id)
		}
		if err == nil {
			_, err = s.append(room, id, "wait", waitBody{Res: res})
		}
		if err != nil {
			log.Printf("%s waiting for %s: %v", id.Name, res, err)
		}
		s.settle(res)
	}
	if i < 0 {
		i = len(ahead)
	}
	var names []string
	for _, w := range ahead[:i] {
		names = append(names, s.name(w.pub))
	}
	return names
}

// released settles the line for the resource a new entry takes, releases or
// waits for; not part of apply, which also replays old entries on a rebuild.
func (s *Store) released(r *rec) {
	var b waitBody
	if (r.Kind == "lease" || r.Kind == "wait") && json.Unmarshal(r.Body, &b) == nil {
		s.settle(cmp.Or(b.Of, b.Res))
	}
}

// waits.json holds the notices nobody heard and how far each name read,
// while the daemon restarts. It is written as the daemon stops and every few
// seconds while it changes (keepWaits): a daemon killed with no warning, as a
// Windows logoff kills it, loses those seconds. Who waits is in the log.
type waits struct {
	Queue   map[string][]queued          `json:",omitempty"` // the line as kept here before it was synced: read, never written
	Waiters map[string]map[string]string `json:",omitempty"` // as written before the line, in no order: read, never written
	Mailbox map[string][]View
	Heard   map[string]uint64
	HeardAt map[string]int64
}

// SaveWaits writes waits.json when it changed since its last write: one write
// at a time, each of the state as it starts, so the newest lands last.
func (s *Store) SaveWaits() error {
	s.waitsMu.Lock()
	defer s.waitsMu.Unlock()
	s.mu.Lock()
	b, _ := json.Marshal(waits{Mailbox: s.mailbox, Heard: s.heard, HeardAt: s.heardAt})
	s.mu.Unlock()
	if bytes.Equal(b, s.waitsLast) {
		return nil
	}
	if err := platform.WriteFile(filepath.Join(s.dir, "waits.json"), b); err != nil {
		return err
	}
	s.waitsLast = b
	return nil
}

// keepWaits saves the waits every so often, until ctx ends.
func (s *Store) keepWaits(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := s.SaveWaits(); err != nil {
				log.Printf("waits: %v", err)
			}
		}
	}
}

// loadWaits takes them back, and settles every line: a resource freed
// meanwhile is announced now. The file stays, for keepWaits to bring up to
// date.
func (s *Store) loadWaits() {
	var w waits
	if b, err := os.ReadFile(filepath.Join(s.dir, "waits.json")); err == nil {
		json.Unmarshal(b, &w)
	}
	maps.Copy(s.mailbox, w.Mailbox)
	maps.Copy(s.heard, w.Heard)
	maps.Copy(s.heardAt, w.HeardAt)
	for n := range s.heard {
		if _, ok := s.heardAt[n]; !ok { // a file from before cursors aged: their age starts now
			s.heardAt[n] = s.now().UnixMilli()
		}
	}
	// A line kept here before lines were synced: its waiters join the
	// synced one in the order they had.
	requeue := func(res, pub, room string) {
		if id := s.local(pub); id != nil && checkRoomName(room) == nil {
			s.queue(id, room, res)
		}
	}
	for res, q := range w.Queue {
		for _, x := range q {
			requeue(res, x.Pub, x.Room)
		}
	}
	for res, who := range w.Waiters {
		for pub, room := range who {
			requeue(res, pub, room)
		}
	}
	lines := map[string]bool{}
	for _, room := range s.rooms {
		for res := range room.lines {
			lines[res] = true
		}
	}
	for res := range lines {
		s.settle(res)
	}
}

// ownLeases lists what this device's identities hold in a room: live leases
// there that no other room's lease comes before.
func (s *Store) ownLeases(room *Room) map[string]*leaseState {
	out := map[string]*leaseState{}
	for res, l := range room.leases {
		if held, _ := s.activeLease(res); held == l && s.local(l.holder) != nil {
			out[res] = l
		}
	}
	return out
}
