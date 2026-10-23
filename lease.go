package main

// Leases: a resource held across rooms, who waits for it, and what they
// hear when it frees, kept over a restart in waits.json.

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
				s.freed(res, "")
			default:
				s.notice(room.Name, pub, fmt.Sprintf("you lost %s to %s: their lease came first from another device; stop using it", res, s.name(l.holder)), false)
			}
			if mine := leaseIn(room, res, now); mine != nil && mine.holder == pub {
				if _, err := s.append(room, s.idents[s.names[pub]], "lease", leaseBody{Res: res, Op: "release"}); err != nil {
					log.Printf("releasing the lost lease on %s: %v", res, err)
				}
			}
		}
	}
}

// activeLease finds who holds a resource now, in any room; s.mu is held.
// Two devices apart can each grant it in a different room. As within a room,
// a take that lands on another's live lease loses, here in (lamport, holder)
// order over every room's leases, ended ones too: the same on every device.
// The loser never held, so it does not hold once the winner lets go either,
// whether or not its device syncs again to release it (lostLeases).
func (s *Store) activeLease(res string) (*leaseState, *Room) {
	type grant struct {
		l    *leaseState
		room *Room
	}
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
			return h.room != g.room && (h.l.gone == 0 || newer(h.l.gone, h.l.holder, g.l.since, g.l.holder)) && g.l.from < h.l.until
		}) {
			continue
		}
		if g.l == g.room.leases[res] && g.l.until > now { // held now: nothing sorted after it can take its place
			return g.l, g.room
		}
		held = append(held, g)
	}
	return nil, nil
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

// queued is one refused a resource, and the room it asked in.
type queued struct{ Pub, Room string }

// addWaiter puts a refused participant in line for the resource, in the
// order they asked: asking again keeps one's place. It answers who is ahead.
// ponytail: the line is this device's; waiters on two devices each get a turn
// when it frees and race as before, a synced line once agents on several
// devices share a stand.
func (s *Store) addWaiter(roomName, res, pub string, until int64) []string {
	i := slices.IndexFunc(s.waiters[res], func(w queued) bool { return w.Pub == pub })
	if i < 0 {
		i = len(s.waiters[res])
		s.waiters[res] = append(s.waiters[res], queued{Pub: pub})
	}
	s.waiters[res][i].Room = roomName // told where it asked last
	s.armWait(res, until)
	var ahead []string
	for _, w := range s.waiters[res][:i] {
		ahead = append(ahead, s.name(w.Pub))
	}
	return ahead
}

// unqueue takes pub out of the line for res.
func (s *Store) unqueue(res, pub string) {
	if q := slices.DeleteFunc(s.waiters[res], func(w queued) bool { return w.Pub == pub }); len(q) > 0 {
		s.waiters[res] = q
	} else {
		delete(s.waiters, res)
	}
}

func (s *Store) armWait(res string, until int64) {
	if t := s.waitT[res]; t != nil {
		t.Stop()
	}
	d := time.Duration(until-s.now().UnixMilli())*time.Millisecond + 50*time.Millisecond
	s.waitT[res] = time.AfterFunc(d, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if len(s.waiters[res]) == 0 {
			return
		}
		if l, _ := s.activeLease(res); l != nil {
			s.armWait(res, l.until) // extended or taken again
			return
		}
		if end, ok := s.turns[res]; ok {
			if s.now().UnixMilli() < end { // a late timer: the turn was given since
				s.armWait(res, end)
				return
			}
			// The first in line let its turn pass: it is out of the line.
			first := s.waiters[res][0].Pub
			s.unqueue(res, first)
			s.freed(res, s.name(first)+" let its turn pass")
			return
		}
		var last *leaseState
		var where *Room
		now := s.now().UnixMilli()
		for _, room := range s.rooms {
			if l := room.leases[res]; l != nil && l.until <= now && (last == nil || l.until > last.until) { // a lost one may run on
				last, where = l, room
			}
		}
		if last == nil {
			s.freed(res, "")
			return
		}
		s.freed(res, s.name(last.holder)+"'s lease ran out")
		// A holder still at work (a build longer than its ttl) must not go on as if it held it.
		if id := s.idents[s.names[last.holder]]; id != nil && id.pub == last.holder {
			s.notice(where.Name, last.holder, "your lease on "+res+" ran out and the next in line was told it is free; stop using it, and lease it again to queue if you still need it", false)
		}
	})
}

// released wakes the waiters of a resource a new entry has just released, and
// moves their timer when a take renews it shorter; not part of apply, which
// also replays old entries on a rebuild.
func (s *Store) released(r *rec) {
	var b leaseBody
	if r.Kind != "lease" || json.Unmarshal(r.Body, &b) != nil {
		return
	}
	if b.Op == "take" {
		s.unqueue(b.Res, r.Author) // it has what it waited for
	}
	if l, _ := s.activeLease(b.Res); b.Op == "take" && l != nil {
		// Held: the turn is over. A first in line that did not take it (the
		// human or another device did) keeps its place for the next free.
		delete(s.turns, b.Res)
		if len(s.waiters[b.Res]) > 0 {
			s.armWait(b.Res, l.until)
		}
	}
	if b.Op != "release" || r.room.leases[b.Res] != nil {
		return
	}
	if l, _ := s.activeLease(b.Res); l == nil {
		s.freed(b.Res, "released by "+s.name(r.Author))
	}
}

// freed tells the first in line for a resource that it is free and gives it
// its turn: the rest hear nothing until it takes it or lets the turn pass;
// s.mu is held.
func (s *Store) freed(res, why string) {
	delete(s.turns, res)
	q := s.waiters[res]
	if len(q) == 0 {
		if t := s.waitT[res]; t != nil {
			t.Stop()
			delete(s.waitT, res)
		}
		delete(s.waiters, res)
		return
	}
	text := res + " is free"
	if why != "" {
		text += " (" + why + ")"
	}
	end := s.now().Add(turnTime)
	s.turns[res] = end.UnixMilli()
	s.notice(q[0].Room, q[0].Pub, text+"; your turn: lease it by "+end.Format("15:04:05")+" if you still need it, or the next in line gets it", true)
	s.armWait(res, end.UnixMilli())
}

// waits.json holds who waits for a resource, the notices nobody heard and
// how far each name read, while the daemon restarts. It is written as the
// daemon stops and every few seconds while it changes (keepWaits): a daemon
// killed with no warning, as a Windows logoff kills it, loses those seconds.
type waits struct {
	Queue   map[string][]queued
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
	b, _ := json.Marshal(waits{Queue: s.waiters, Mailbox: s.mailbox, Heard: s.heard, HeardAt: s.heardAt})
	s.mu.Unlock()
	if bytes.Equal(b, s.waitsLast) {
		return nil
	}
	if err := writeFile(filepath.Join(s.dir, "waits.json"), b); err != nil {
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

// loadWaits takes them back: a resource freed meanwhile is announced now. The
// file stays, for keepWaits to bring up to date.
func (s *Store) loadWaits() {
	var w waits
	path := filepath.Join(s.dir, "waits.json")
	if b, err := os.ReadFile(path); err != nil || json.Unmarshal(b, &w) != nil {
		return
	}
	maps.Copy(s.mailbox, w.Mailbox)
	maps.Copy(s.heard, w.Heard)
	maps.Copy(s.heardAt, w.HeardAt)
	for n := range s.heard {
		if _, ok := s.heardAt[n]; !ok { // a file from before cursors aged: their age starts now
			s.heardAt[n] = s.now().UnixMilli()
		}
	}
	maps.Copy(s.waiters, w.Queue)
	for res, who := range w.Waiters {
		for pub, room := range who {
			s.waiters[res] = append(s.waiters[res], queued{pub, room})
		}
	}
	for res := range s.waiters {
		if l, _ := s.activeLease(res); l != nil {
			s.armWait(res, l.until)
		} else {
			s.freed(res, "")
		}
	}
}

// ownLeases lists what this device's identities hold in a room: live leases
// there that no other room's lease comes before.
func (s *Store) ownLeases(room *Room) map[string]*leaseState {
	out := map[string]*leaseState{}
	for res, l := range room.leases {
		id := s.idents[s.names[l.holder]]
		if held, _ := s.activeLease(res); held == l && id != nil && id.pub == l.holder {
			out[res] = l
		}
	}
	return out
}
