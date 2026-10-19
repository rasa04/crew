package main

// Leases: a resource held across rooms, who waits for it, and what they
// hear when it frees, kept over a restart in waits.json.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"maps"
	"os"
	"path/filepath"
	"time"
)

// lostLeases: a take from another device that sorts first wins, in this room
// or another, and the local holder that already went ahead (held: the own
// leases before a sync) has to hear it. Its lease in another room is
// released, or it would hold the resource again once the winner lets go. A
// take the winner's lease outlived in the fold never held at all, though the
// winner has let go since: its holder hears that, and those waiting for it
// that it is free; s.mu is held.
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
				continue
			}
			s.notice(room.Name, pub, fmt.Sprintf("you lost %s to %s: their lease came first from another device; stop using it", res, s.name(l.holder)), false)
			if mine := leaseIn(room, res, now); mine != nil && mine.holder == pub {
				if _, err := s.append(room, s.idents[s.names[pub]], "lease", leaseBody{Res: res, Op: "release"}); err != nil {
					log.Printf("releasing the lost lease on %s: %v", res, err)
				}
			}
		}
	}
}

// activeLease finds the live lease on a resource in any room; s.mu is held.
// Two devices apart can each grant it in a different room: the one taken
// first in (lamport, holder) order holds it, the same on every device, and
// the loser's device releases the other (Ingest). ponytail: a loser's device
// that never syncs again leaves its lease to hold once the winner lets go,
// until its ttl.
func (s *Store) activeLease(res string) (*leaseState, *Room) {
	now := s.now().UnixMilli()
	var best *leaseState
	var where *Room
	for _, room := range s.rooms {
		if l := leaseIn(room, res, now); l != nil && (best == nil || newer(best.since, best.holder, l.since, l.holder)) {
			best, where = l, room
		}
	}
	return best, where
}

func leaseIn(room *Room, res string, now int64) *leaseState {
	if room == nil || room.leases[res] == nil || room.leases[res].until <= now {
		return nil
	}
	return room.leases[res]
}

// addWaiter remembers a refused participant and wakes it, in the room it
// asked in, when the resource is released or its lease runs out. ponytail:
// everyone waiting hears at once and the first take wins; a FIFO queue entry
// when agents start fighting over a stand.
func (s *Store) addWaiter(roomName, res, pub string, until int64) {
	if s.waiters[res] == nil {
		s.waiters[res] = map[string]string{}
	}
	s.waiters[res][pub] = roomName
	s.armWait(res, until)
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
		var last *leaseState
		var where *Room
		for _, room := range s.rooms {
			if l := room.leases[res]; l != nil && (last == nil || l.until > last.until) {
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
			s.notice(where.Name, last.holder, "your lease on "+res+" ran out and those waiting were told it is free; lease it again now if you still use it", false)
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
		delete(s.waiters[b.Res], r.Author) // it has what it waited for
	}
	if l, _ := s.activeLease(b.Res); b.Op == "take" && l != nil && len(s.waiters[b.Res]) > 0 {
		s.armWait(b.Res, l.until)
	}
	if b.Op != "release" || r.room.leases[b.Res] != nil {
		return
	}
	if l, _ := s.activeLease(b.Res); l == nil {
		s.freed(b.Res, "released by "+s.name(r.Author))
	}
}

// freed tells the waiters of a resource that it is free; s.mu is held.
func (s *Store) freed(res, why string) {
	if t := s.waitT[res]; t != nil {
		t.Stop()
		delete(s.waitT, res)
	}
	text := res + " is free"
	if why != "" {
		text += " (" + why + ")"
	}
	for pub, roomName := range s.waiters[res] {
		s.notice(roomName, pub, text+"; lease it now if you still need it", true)
	}
	delete(s.waiters, res)
}

// waits.json holds who waits for a resource, the notices nobody heard and
// how far each name read, while the daemon restarts. It is written as the
// daemon stops and every few seconds while it changes (keepWaits): a daemon
// killed with no warning, as a Windows logoff kills it, loses those seconds.
type waits struct {
	Waiters map[string]map[string]string
	Mailbox map[string][]View
	Heard   map[string]uint64
}

// SaveWaits writes waits.json when it changed since its last write: one write
// at a time, each of the state as it starts, so the newest lands last.
func (s *Store) SaveWaits() error {
	s.waitsMu.Lock()
	defer s.waitsMu.Unlock()
	s.mu.Lock()
	b, _ := json.Marshal(waits{s.waiters, s.mailbox, s.heard})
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
	for res, who := range w.Waiters {
		s.waiters[res] = who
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
