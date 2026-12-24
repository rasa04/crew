package store

// Leases as this device acts on what the fold has of them: who hears that a
// resource frees, whose turn passes, who lost one to another device; and
// waits.json, kept over a restart.

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"maps"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/platform"
)

// lostLeases: a take from another device that sorts first wins, in this room
// or another, and the local holder that already went ahead (held: the own
// leases before a sync) has to hear it. A take the winner's lease outlived in
// the fold never held at all, though the winner has let go since: its holder
// hears that, and those waiting for it that it is free. Either way it is
// released: left in its room and renewed, it would keep its lost place, and
// the winner's release, if it sorts before the take, would bring it back to
// one told to stop; s.mu is held.
func (s *Store) lostLeases(held map[*fold.Room]map[string]*fold.Lease) {
	now := s.now().UnixMilli()
	for room, own := range held {
		for res, was := range own {
			pub := was.Holder
			l, _ := s.fold.ActiveLease(res, s.now().UnixMilli())
			switch {
			case l != nil && l.Holder == pub, l == nil && was.Until <= now: // still its own, or ran out: the timer tells
				continue
			case l == nil:
				s.notice(room.Name, pub, "your lease on "+res+" is void: a take from another device came first; it is free now, lease it again if you still use it", false)
				s.settle(res)
			default:
				s.notice(room.Name, pub, fmt.Sprintf("you lost %s to %s: their lease came first from another device; stop using it", res, s.fold.Name(l.Holder)), false)
			}
			if _, err := s.append(room, s.fold.Local(pub), "lease", fold.LeaseBody{Res: res, Op: "release"}); err != nil {
				log.Printf("releasing the lost lease on %s: %v", res, err)
			}
		}
	}
}

// queued is one in line in waits.json from before lines were synced.
type queued struct{ Pub, Room string }

// told is whose turn for a resource this device last saw begin, and after
// which lease: the human may take and free it again within one turn.
type told struct {
	Pub, Holder string
	End         int64
	Since       uint64
}

// nap: how often a line looks at the wall clock. A timer's stands still while
// the machine sleeps (macOS), and a lease that ran out overnight was free
// for its rest still.
const nap = time.Minute

// settle does what this device owes the line for res: the person's waiters
// whose turn passed leave the line, its own whose turn it is hear that it is
// free, its own holder whose lease ran out on someone waiting hears that, and
// a timer waits for the next change. Others' devices do the same for theirs;
// s.mu is held.
func (s *Store) settle(res string) {
	t := s.fold.TurnOf(res, s.now().UnixMilli())
	was := s.told[res]
	// A waiter's own device lets its turn pass, and so does any other of its
	// person's that saw that turn begin: one whose device is off holds nobody
	// up at the next free, and a device back from off passes nothing on the
	// log it had. ponytail: each device that saw the turn writes the pass, an
	// entry apiece folded as one; leave it to one device if the log minds.
	var deaf []fold.Spot
	for _, w := range t.Line[:max(t.Head, 0)] {
		id, b := s.fold.Local(w.Pub), fold.WaitBody{Res: res, Pass: w.End}
		if id != nil && (w.Pub != was.Pub || w.End != was.End) {
			deaf = append(deaf, w)
		}
		if id == nil && w.Pub == was.Pub && w.End == was.End && s.fold.SamePerson(s.fold.Owner.Pub, w.Pub) {
			id, b = s.fold.Owner, fold.WaitBody{Of: res, Pass: w.End, For: w.Pub}
		}
		if id == nil {
			continue
		}
		if _, err := s.append(w.Room, id, "wait", b); err != nil {
			log.Printf("letting %s's turn on %s pass: %v", s.fold.Name(w.Pub), res, err)
		}
	}
	if s.askAgain(res, deaf); len(deaf) > 0 {
		t = s.fold.TurnOf(res, s.now().UnixMilli())
		t.Why = "" // the turns nobody heard are no reason to give: «free (bob let its turn pass); your turn» was said to bob himself
	}
	if old := s.waitT[res]; old != nil {
		old.Stop()
		delete(s.waitT, res)
	}
	if len(t.Line) == 0 {
		delete(s.told, res)
	}
	if t.Head >= len(t.Line) { // nobody waits, or every turn passed: it is free for anyone
		return
	}
	s.waitT[res] = time.AfterFunc(min(time.Duration(t.End-s.now().UnixMilli())*time.Millisecond+50*time.Millisecond, nap), func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if !s.closed {
			s.settle(res)
		}
	})
	if t.Head < 0 {
		return
	}
	w, l := t.Line[t.Head], t.Last.Lease
	now := told{Pub: w.Pub, End: t.End}
	if l != nil {
		now.Holder, now.Since = l.Holder, l.Since
	}
	if now == was {
		return
	}
	s.told[res] = now
	if s.fold.Local(w.Pub) != nil {
		text := res + " is free"
		if t.Why != "" {
			text += " (" + t.Why + ")"
		}
		s.notice(w.Room.Name, w.Pub, text+"; your turn: lease it by "+time.UnixMilli(t.End).Format("15:04:05")+" if you still need it, or the next in line gets it", true)
	}
	// A holder still at work (a build longer than its ttl) must not go on as if it held it.
	if l != nil && l.Gone == 0 && (was.Holder != l.Holder || was.Since != l.Since) && s.fold.Local(l.Holder) != nil {
		s.notice(t.Last.Room.Name, l.Holder, "your lease on "+res+" ran out and the next in line was told it is free; stop using it, and lease it again to queue if you still need it", false)
	}
}

// askAgain puts waiters here back in line for res: their turn came and went while this device slept, was down or had no
// word of the release, so they were told of none. s.mu is held.
func (s *Store) askAgain(res string, deaf []fold.Spot) {
	line, _, _ := s.fold.Line(res, s.now().UnixMilli())
	for _, w := range deaf {
		if slices.ContainsFunc(line, func(l fold.Spot) bool { return l.Pub == w.Pub }) {
			continue
		}
		if _, err := s.append(w.Room, s.fold.Local(w.Pub), "wait", fold.WaitBody{Res: res}); err != nil {
			log.Printf("%s waiting for %s again: %v", s.fold.Name(w.Pub), res, err)
		}
	}
}

// letPass finds the waiter here whose turn a peer's entry, not folded yet, lets pass, when it was told of none.
func (s *Store) letPass(r *fold.Rec) (res string, w fold.Spot) {
	var b fold.WaitBody
	if r.Kind != "wait" || json.Unmarshal(r.Body, &b) != nil || b.Of == "" || s.fold.Local(b.For) == nil {
		return "", w
	}
	if t := s.told[b.Of]; t.Pub == b.For && t.End == b.Pass {
		return "", w
	}
	line, _, _ := s.fold.Line(b.Of, s.now().UnixMilli())
	if i := slices.IndexFunc(line, func(l fold.Spot) bool { return l.Pub == b.For }); i >= 0 {
		return b.Of, line[i]
	}
	return "", w
}

// queue puts one refused res in line, as asked in roomName: asking again
// keeps its place, and is written only from another room, which then hears
// its turn. It answers who is ahead, and why it is in no line when it is not; s.mu is held.
func (s *Store) queue(id *fold.Ident, roomName, res string) (names []string, err error) {
	s.settle(res) // a turn of its own that passed is let go: it goes to the back
	t := s.fold.TurnOf(res, s.now().UnixMilli())
	ahead := t.Line[max(t.Head, 0):]
	i := slices.IndexFunc(ahead, func(w fold.Spot) bool { return w.Pub == id.Pub })
	if was := s.told[res]; t.Head < 0 && was.Pub == id.Pub { // it asks past a turn it was told: another device's word that it let that one pass ends no wait of now (letPass)
		was.Pub, was.End = "", 0
		s.told[res] = was
	}
	if room := s.fold.Room(roomName); i < 0 || ahead[i].Room != room {
		if room == nil {
			room, err = s.createRoom(roomName, id)
		}
		if err == nil {
			err = s.ensureMember(room, id)
		}
		if err == nil {
			_, err = s.append(room, id, "wait", fold.WaitBody{Res: res})
		}
		if err != nil {
			log.Printf("%s waiting for %s: %v", id.Name, res, err)
		}
		s.settle(res)
	}
	if i < 0 {
		i = len(ahead)
	} else { // where it waited it waits on
		err = nil
	}
	for _, w := range ahead[:i] {
		names = append(names, s.fold.Name(w.Pub))
	}
	return names, err
}

// released settles the line for the resource a new entry takes, releases or
// waits for; not part of the fold, which also replays old entries on a rebuild.
func (s *Store) released(r *fold.Rec) {
	var b fold.WaitBody
	if (r.Kind != "lease" && r.Kind != "wait") || json.Unmarshal(r.Body, &b) != nil {
		return
	}
	res := cmp.Or(b.Of, b.Res)
	if s.coming > 0 && s.fold.Local(r.Author) == nil {
		s.unsaid[res] = true
		return
	}
	s.settle(res)
}

// CatchUp: a peer's feeds come one by one from now until caught is called. A lease let go in one may be taken again in
// the next, so the lines they move are settled at the end, or in a minute: a turn is not much longer.
func (s *Store) CatchUp() (caught func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.coming++
	caught = sync.OnceFunc(func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.coming--; s.coming > 0 || s.closed {
			return
		}
		for res := range s.unsaid {
			s.settle(res)
		}
		clear(s.unsaid)
	})
	time.AfterFunc(time.Minute, caught)
	return caught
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
	Told    map[string]told `json:",omitempty"` // whose turns were told, so that a restart within one does not tell it again
}

// SaveWaits writes waits.json when it changed since its last write: one write
// at a time, each of the state as it starts, so the newest lands last.
func (s *Store) SaveWaits() error {
	s.waitsMu.Lock()
	defer s.waitsMu.Unlock()
	s.mu.Lock()
	b, _ := json.Marshal(waits{Mailbox: s.mailbox, Heard: s.heard, HeardAt: s.heardAt, Told: s.told})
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

// KeepWaits saves the waits every so often, until ctx ends.
func (s *Store) KeepWaits(ctx context.Context, every time.Duration) {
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
	platform.LoadJSON(filepath.Join(s.dir, "waits.json"), &w)
	maps.DeleteFunc(w.Mailbox, func(_ string, vs []View) bool { return len(vs) == 0 }) // an older Crew wrote these too
	maps.Copy(s.mailbox, w.Mailbox)
	maps.Copy(s.heard, w.Heard)
	maps.Copy(s.heardAt, w.HeardAt)
	maps.Copy(s.told, w.Told)
	for n, pos := range s.heard {
		s.heard[n] = min(pos, uint64(len(s.all))) // past the end once entries are gone (a room's folder, a copy taken while Crew wrote), it would skip as many of the next
		if _, ok := s.heardAt[n]; !ok {           // a file from before cursors aged: their age starts now
			s.heardAt[n] = s.now().UnixMilli()
		}
	}
	// A line kept here before lines were synced: its waiters join the
	// synced one in the order they had.
	requeue := func(res, pub, room string) {
		if id := s.fold.Local(pub); id != nil && fold.CheckName(room) == nil {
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
	for _, room := range s.fold.Rooms {
		for res := range room.Lines {
			lines[res] = true
		}
	}
	for res := range lines {
		s.settle(res)
	}
}
