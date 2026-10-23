package store

// What comes from peers: the heads and tails of feeds a round compares,
// entries checked and taken in, and the human key that signs for this device.

import (
	"bytes"
	"cmp"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"time"

	"github.com/rasa04/crew/internal/blob"
	"github.com/rasa04/crew/internal/journal"
	"github.com/rasa04/crew/internal/platform"
)

const entrySkew = 10 * time.Minute // how far ahead an entry from another device may be dated

// MaxPeerBody: the most a peer's request carries; a file of the largest size fits one.
const MaxPeerBody = blob.MaxSize + 1<<20

// Heads is room id -> author -> last seq.
func (s *Store) Heads() map[string]map[string]uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]map[string]uint64{}
	for id, r := range s.rooms {
		m := map[string]uint64{}
		for a, h := range r.feeds {
			if h.Seq > 0 {
				m[a] = h.Seq
			}
		}
		if len(m) > 0 {
			out[id] = m
		}
	}
	return out
}

// FeedAfter returns up to limit stored lines of one author's feed after seq,
// and no more than half a peer request of them: room to spare, an older
// peer's smaller limit included.
func (s *Store) FeedAfter(roomID, author string, after uint64, limit int) [][]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	room := s.rooms[roomID]
	if room == nil {
		return nil
	}
	var out [][]byte
	size := 0
	recs := room.feeds[author].recs
	for _, r := range recs[min(after, uint64(len(recs))):] {
		if len(out) == limit || size+len(r.Raw) > FeedBytes {
			break
		}
		out = append(out, r.Raw)
		size += len(r.Raw) + 1
	}
	return out
}

// FeedBytes: the most a batch of entries carries, half a peer request.
var FeedBytes = MaxPeerBody / 2

// Ingest stores entries that came from a peer. Each must be signed by its
// author and continue that author's feed; duplicates are skipped and anything
// else is refused. via names the peer so its entries are not echoed back.
func (s *Store) Ingest(lines [][]byte, via string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var (
		fresh    []*rec
		firstErr error
		dirty    = map[*Room]bool{}
		written  = map[string]bool{}              // feeds written unsynced: each is synced once, below
		held     map[*Room]map[string]*leaseState // own leases before this batch, in every room: one may lose to another room's
	)
	for _, line := range lines {
		r, err := s.ingestLine(line, via)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if r == nil {
			continue
		}
		fresh = append(fresh, r)
		written[s.feedPath(r.room.ID, r.Author)] = true
		if held == nil {
			held = map[*Room]map[string]*leaseState{}
			for _, room := range s.rooms {
				held[room] = s.ownLeases(room)
			}
		}
		if !s.place(r) {
			dirty[r.room] = true
		}
	}
	// A sync a feed, not one an entry: the lock is held through them, and
	// nothing of the batch is seen before they are done. The order file goes
	// to the disk first, so the feeds' syncs make it durable too.
	if len(written) > 0 {
		platform.Flush(s.order)
	}
	for p := range written {
		if err := journal.SyncPath(p, s.fsync); err != nil {
			log.Printf("feed %s: %v", p, err)
			firstErr = cmp.Or(firstErr, err)
		}
	}
	for room := range dirty {
		s.rebuild(room)
	}
	s.refoldGuests()
	// Entries first: a notice carries the position of the last of them, and a
	// cursor moved past it must not skip the rest of the batch.
	for _, r := range fresh {
		s.publish(r)
	}
	for _, r := range fresh {
		s.released(r)
	}
	s.lostLeases(held)
	return len(fresh), firstErr
}

func (s *Store) ingestLine(line []byte, via string) (*rec, error) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 || len(line) > 4*journal.MaxBody {
		return nil, errors.New("bad line size")
	}
	st, e, err := journal.Decode(line)
	if err != nil {
		return nil, err
	}
	// Room and author become path components: only hex gets that far.
	if e.V != 1 || !journal.IsHexID(e.Room, 32) || !journal.IsHexID(e.Author, 64) || len(e.Body) > journal.MaxBody {
		return nil, errors.New("malformed entry")
	}
	if !st.Signed(e.Author) {
		return nil, fmt.Errorf("bad signature on %s/%s seq %d", e.Room, journal.Short(e.Author), e.Seq)
	}
	sum := sha256.Sum256(st.E)
	id := hex.EncodeToString(sum[:])
	// A clock far ahead would wrap ours or pin a lease for good.
	if e.Lamport > s.lamport+1<<32 {
		return nil, fmt.Errorf("%s/%s seq %d: lamport %d jumps too far", e.Room, journal.Short(e.Author), e.Seq, e.Lamport)
	}
	if e.TS > s.now().Add(entrySkew).UnixMilli() {
		return nil, fmt.Errorf("%s/%s seq %d is dated %s, ahead of this clock", e.Room, journal.Short(e.Author), e.Seq, time.UnixMilli(e.TS).Format(time.DateTime))
	}
	room := s.rooms[e.Room]
	if room == nil {
		if err := os.MkdirAll(filepath.Join(s.dir, "rooms", e.Room), 0o700); err != nil {
			return nil, err
		}
		room = newRoom(e.Room)
		s.rooms[e.Room] = room
	}
	head := room.feeds[e.Author]
	switch {
	case head.Broken:
		return nil, fmt.Errorf("feed %s/%s is damaged", e.Room, journal.Short(e.Author))
	case e.Seq <= head.Seq:
		if e.Seq > 0 && e.Seq <= uint64(len(head.recs)) && head.recs[e.Seq-1].ID != id { // in bounds whatever slips: a daemon that panics syncs nothing
			return nil, fmt.Errorf("feed %s/%s forked at seq %d: was a copy of ~/.crew used on two devices?", e.Room, journal.Short(e.Author), e.Seq)
		}
		return nil, nil
	case e.Seq != head.Seq+1 || e.Prev != head.ID:
		return nil, fmt.Errorf("feed %s/%s: got seq %d after %d, or a fork", e.Room, journal.Short(e.Author), e.Seq, head.Seq)
	}
	return s.commit(room, e, id, append(bytes.Clone(line), '\n'), via, false) // Ingest syncs the feed once a batch
}

// place inserts r into its room's log in (lamport, author) order and applies
// it when it lands at the end; otherwise the room needs a rebuild.
func (s *Store) place(r *rec) bool {
	room := r.room
	i := sort.Search(len(room.log), func(i int) bool { return journal.Before(&r.Entry, &room.log[i].Entry) })
	room.log = slices.Insert(room.log, i, r)
	if i == len(room.log)-1 {
		s.apply(r)
		return true
	}
	return false
}

// rebuild replays a room's log from scratch, so every node with the same
// entries derives the same leases, cards, questions and tasks.
func (s *Store) rebuild(room *Room) {
	fresh := newRoom(room.ID)
	fresh.log, fresh.feeds = room.log, room.feeds
	*room = *fresh // files too: the replay below names them again
	for _, r := range room.log {
		r.to = nil
		s.apply(r)
	}
}

// Sign returns the human key's signature, which is this node's identity.
func (s *Store) Sign(msg []byte) (pub string, sig []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.roster.Owner.Pub, ed25519.Sign(s.keys[s.roster.Owner.Pub], msg)
}
