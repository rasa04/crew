package fold

// Leases: a resource held across rooms, and the line of those waiting for
// it, one across the person's devices.

import (
	"cmp"
	"slices"
	"strings"
	"time"

	"github.com/rasa04/crew/internal/journal"
)

type Lease struct {
	Holder string
	Until  int64
	Note   string
	Since  uint64 // lamport of the take that began it: of two devices' leases in different rooms the earlier holds
	From   int64  // when that take was made
	Gone   uint64 // lamport of the release that ended it, 0 while not released
	GoneAt int64  // and when
}

// end is when a lease ended, or will.
func (l *Lease) end() int64 {
	if l.Gone != 0 {
		return l.GoneAt
	}
	return l.Until
}

// ended keeps a lease that ended, dropping those that ended two days before
// ts: a take still live began within the last one.
func (r *Room) ended(res string, l *Lease, ts int64) {
	r.past[res] = append(slices.DeleteFunc(r.past[res], func(p *Lease) bool { return p.Until < ts-2*MaxTTL*1000 }), l)
}

// inLine keeps an entry that moves r's author, or the waiter it passes, in
// the line for res, dropping those older than a wait lasts.
func (room *Room) inLine(res string, r *Rec, b WaitBody, out bool) {
	q := slices.DeleteFunc(room.Lines[res], func(e LineEv) bool { return e.ts < r.TS-waitTTL })
	room.Lines[res] = append(q, LineEv{pub: cmp.Or(b.For, r.Author), by: r.Author, lamport: r.Lamport, ts: r.TS, room: room, out: out, pass: b.Pass})
}

// ActiveLease finds who holds a resource at now, in any room.
func (f *Fold) ActiveLease(res string, now int64) (*Lease, *Room) {
	g, _ := f.grants(res, now)
	return g.Lease, g.Room
}

type Grant struct {
	Lease *Lease
	Room  *Room
}

// grants folds a resource's leases in every room: the one held now, if any,
// and of those that held, the one that ended last. Two devices apart can
// each grant it in a different room. As within a room, a take that lands on
// another's live lease loses, here in (lamport, holder) order over every
// room's leases, ended ones too: the same on every device. The loser never
// held, so it does not hold once the winner lets go either, whether or not
// its device syncs again to release it (the store's lostLeases).
func (f *Fold) grants(res string, now int64) (live, last Grant) {
	var all []Grant
	for _, room := range f.Rooms {
		for _, l := range room.past[res] {
			all = append(all, Grant{l, room})
		}
		if l := room.Leases[res]; l != nil {
			all = append(all, Grant{l, room})
		}
	}
	slices.SortFunc(all, func(a, b Grant) int {
		return cmp.Or(cmp.Compare(a.Lease.Since, b.Lease.Since), strings.Compare(a.Lease.Holder, b.Lease.Holder))
	})
	var held []Grant
	for _, g := range all {
		// Taken after one held in another room, before its release and before it ran out.
		if slices.ContainsFunc(held, func(h Grant) bool {
			return h.Room != g.Room && (h.Lease.Gone == 0 || journal.Newer(h.Lease.Gone, h.Lease.Holder, g.Lease.Since, g.Lease.Holder)) && g.Lease.From < h.Lease.Until
		}) {
			continue
		}
		if g.Lease == g.Room.Leases[res] && g.Lease.Until > now { // held now: nothing sorted after it can take its place
			return g, last
		}
		held = append(held, g)
		if last.Lease == nil || g.Lease.end() >= last.Lease.end() { // of two at once, the later taken
			last = g
		}
	}
	return Grant{}, last
}

func LeaseIn(room *Room, res string, now int64) *Lease {
	if room == nil || room.Leases[res] == nil || room.Leases[res].Until <= now {
		return nil
	}
	return room.Leases[res]
}

// TurnTime is how long the first in line has a freed resource to itself: a
// `lease --wait` takes it at once, an agent between two steps within a
// minute, and one that is gone holds the rest up no longer than this.
const TurnTime = 2 * time.Minute

// waitTTL is how long a wait lasts, in ms: the longest lease. One asking again
// past it goes to the back.
const waitTTL = MaxTTL * 1000

// LineEv is a room's entry that moves someone in a resource's line: a wait,
// a turn let pass or a take.
type LineEv struct {
	pub     string // whom it moves
	by      string // who wrote it: pub, or another key of its person passing its turn
	lamport uint64
	ts      int64
	room    *Room
	out     bool  // a take or a turn let pass
	pass    int64 // when the turn let pass ended
}

// Spot is one's place in line for a resource, told its turn in the room it
// asked from last.
type Spot struct {
	Pub  string
	Room *Room
	TS   int64 // when it asked first: its turn starts no earlier
	End  int64 // when its turn ends, once it has had one
}

// Turn is a resource's line as every device that has the same entries folds
// it, and whose turn it is.
type Turn struct {
	Line []Spot
	Head int    // whose turn it is: -1 while the resource is held, len(Line) when nobody's; those before it let theirs pass
	End  int64  // when the head's turn ends, or the lease that holds it
	Why  string // what freed it, for the head
	Last Grant  // of the leases that held it, the one that ended last
}

// Line folds the waits for res in every room in (lamport, author) order: a
// wait puts its author at the back, or, asked again from another room, keeps
// its place; a take or a turn let pass takes it out, and a wait lapses after
// waitTTL. It also answers when the last turn let pass ended, and whose it
// was.
func (f *Fold) Line(res string, now int64) (q []Spot, passed int64, by string) {
	var evs []LineEv
	for _, room := range f.Rooms {
		evs = append(evs, room.Lines[res]...)
	}
	slices.SortFunc(evs, func(a, b LineEv) int {
		return cmp.Or(cmp.Compare(a.lamport, b.lamport), strings.Compare(a.by, b.by))
	})
	for _, e := range evs {
		if e.ts < now-waitTTL {
			continue
		}
		i := slices.IndexFunc(q, func(w Spot) bool { return w.Pub == e.pub })
		// A pass another device wrote counts once, from the waiter's own
		// person, and for a wait asked before the turn it ended: one asked
		// after (it took the resource, then asked again) keeps its place.
		if e.by != e.pub && (!e.out || i < 0 || q[i].TS+TurnTime.Milliseconds() > e.pass || !f.SamePerson(e.by, e.pub)) {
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
			q[i].Room = e.room
		default:
			q = append(q, Spot{Pub: e.pub, Room: e.room, TS: e.ts})
		}
	}
	return q, passed, by
}

// TurnOf finds whose turn it is for res now. Turns follow one another from
// when it was last freed, or from the end of the last turn let pass: a turn
// that passed moves to the next on every device by the entries' timestamps,
// with no word from the device of the one who let it pass.
func (f *Fold) TurnOf(res string, now int64) Turn {
	live, last := f.grants(res, now)
	q, from, by := f.Line(res, now)
	t := Turn{Line: q, Head: -1, Last: last}
	if live.Lease != nil {
		t.End = live.Lease.Until
		return t
	}
	why := ""
	if by != "" {
		why = f.Name(by) + " let its turn pass"
	}
	if l := last.Lease; l != nil && l.end() > from {
		from, why = l.end(), f.Name(l.Holder)+"'s lease ran out"
		if l.Gone != 0 {
			why = "released by " + f.Name(l.Holder)
		}
	}
	for t.Head = 0; t.Head < len(q); t.Head++ {
		w := &q[t.Head]
		w.End = max(from, w.TS) + TurnTime.Milliseconds()
		t.End, t.Why = w.End, why
		if now < w.End {
			break
		}
		from, why = w.End, f.Name(w.Pub)+" let its turn pass"
	}
	return t
}

// OwnLeases lists what this device's identities hold in a room: live leases
// there that no other room's lease comes before.
func (f *Fold) OwnLeases(room *Room, now int64) map[string]*Lease {
	out := map[string]*Lease{}
	for res, l := range room.Leases {
		if held, _ := f.ActiveLease(res, now); held == l && f.Local(l.Holder) != nil {
			out[res] = l
		}
	}
	return out
}
