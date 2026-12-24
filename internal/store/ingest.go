package store

// What comes from peers: the heads and tails of feeds a round compares,
// entries checked and taken in, and the human key that signs for this device.

import (
	"github.com/rasa04/crew/internal/fold"

	"bytes"
	"cmp"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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

// Names: who a key's feed can name, as far as this device knows, the most first: 2 for this person's own, on any device,
// that says who the guests are too, 1 for another person's, that says who their agents are, 0 for an agent's.
func (s *Store) Names(pub string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.fold.Kinds[pub] != "human":
		return 0
	case s.fold.Mine(pub):
		return 2
	}
	return 1
}

// Heads is room id -> author -> last seq.
func (s *Store) Heads() map[string]map[string]uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.heads()
}

func (s *Store) heads() map[string]map[string]uint64 {
	out := map[string]map[string]uint64{}
	for id, r := range s.fold.Rooms {
		m := map[string]uint64{}
		for a, h := range r.Feeds {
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
	room := s.fold.Rooms[roomID]
	if room == nil {
		return nil
	}
	var out [][]byte
	size := 0
	recs := room.Feeds[author].Recs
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
		fresh    []*fold.Rec
		firstErr error
		dirty    = map[*fold.Room]bool{}
		members  = map[*fold.Room]bool{}               // rooms where another device of this person's said who someone is
		written  = map[string]bool{}                   // feeds written unsynced: each is synced once, below
		deaf     = map[string][]fold.Spot{}            // waiters here another device let pass, told of no turn
		held     map[*fold.Room]map[string]*fold.Lease // own leases before this batch, in every room: one may lose to another room's
	)
	hold := func() {
		if held == nil {
			held = map[*fold.Room]map[string]*fold.Lease{}
			for _, room := range s.fold.Rooms {
				held[room] = s.fold.OwnLeases(room, s.now().UnixMilli())
			}
		}
	}
	for i, line := range lines {
		r, err := s.ingestLine(line, via)
		if f := (*forked)(nil); errors.As(err, &f) && s.keys[f.author] != nil {
			var back []*fold.Rec
			if back, err = s.rejoin(f, lines[i:], via); back != nil {
				hold()
				fresh = append(fresh, back...)
				dirty[f.room] = true
			}
		}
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
		written[s.feedPath(r.Room.ID, r.Author)] = true
		hold()
		if res, w := s.letPass(r); res != "" {
			deaf[res] = append(deaf[res], w)
		}
		if !s.place(r) {
			dirty[r.Room] = true
		}
		if r.Kind == "member" && s.fold.Devices[r.Author] {
			members[r.Room] = true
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
		s.fold.Rebuild(room)
	}
	s.fold.RefoldGuests()
	// Who is who goes ahead of what they said: a guest listening takes this device's word alone on its side's names.
	for room := range members {
		if err := s.vouch(room); err != nil {
			log.Printf("room %s: %v", room.Name, err)
		}
	}
	// Entries first: a notice carries the position of the last of them, and a
	// cursor moved past it must not skip the rest of the batch.
	for _, r := range fresh {
		s.publish(r)
	}
	for res, ws := range deaf {
		s.askAgain(res, ws)
	}
	for _, r := range fresh {
		s.released(r)
	}
	for _, r := range fresh {
		if pub := s.fold.TookOut(r); pub != "" {
			s.tellOut(r.Room, pub)
		}
	}
	s.lostLeases(held)
	return len(fresh), firstErr
}

// vouch says again, under this device's key, what its person's other
// devices said of who is in a room it let guests into: a guest takes only
// this device's word on who is on its side. Each key's newest say once,
// unless this device said it itself; a repeat is marked, so it never
// outweighs a newer say on the host's own devices.
func (s *Store) vouch(room *fold.Room) error {
	me := s.fold.Owner.Pub
	member := func(r *fold.Rec) (b fold.MemberBody, ok bool) {
		ok = r.Kind == "member" && (r.Author == me || s.fold.Devices[r.Author]) && json.Unmarshal(r.Body, &b) == nil
		return b, ok
	}
	guests, last, said := false, map[string]*fold.Rec{}, map[string]fold.MemberBody{}
	for _, r := range room.Log {
		b, ok := member(r)
		if !ok {
			continue
		}
		if !b.Vouch {
			last[b.Pub] = r
		}
		if r.Author == me {
			guests = guests || b.Guest
			b.Vouch = false
			said[b.Pub] = b
		}
	}
	if !guests {
		return nil
	}
	for _, r := range room.Log { // in the log's order: a human before their agents
		if b, ok := member(r); ok && last[b.Pub] == r && r.Author != me && said[b.Pub] != b {
			b.Vouch = true
			if _, err := s.append(room, s.fold.Owner, "member", b); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Store) ingestLine(line []byte, via string) (*fold.Rec, error) {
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
	room := s.fold.Rooms[e.Room]
	if room == nil {
		if err := os.MkdirAll(filepath.Join(s.dir, "rooms", e.Room), 0o700); err != nil {
			return nil, err
		}
		room = fold.NewRoom(e.Room)
		s.fold.Rooms[e.Room] = room
	}
	head := room.Feeds[e.Author]
	switch {
	case head.Broken:
		return nil, fmt.Errorf("feed %s/%s is damaged", e.Room, journal.Short(e.Author))
	case e.Seq <= head.Seq:
		if e.Seq > 0 && e.Seq <= uint64(len(head.Recs)) && head.Recs[e.Seq-1].ID != id { // in bounds whatever slips: a daemon that panics syncs nothing
			return nil, &forked{room, e.Author, e.Seq, fmt.Sprintf("feed %s/%s forked at seq %d: was a copy of ~/.crew used on two devices?", e.Room, journal.Short(e.Author), e.Seq)}
		}
		return nil, nil
	case e.Seq != head.Seq+1 || e.Prev != head.ID:
		off := fmt.Sprintf("feed %s/%s: got seq %d after %d, or a fork", e.Room, journal.Short(e.Author), e.Seq, head.Seq)
		if e.Seq == head.Seq+1 {
			return nil, &forked{room, e.Author, e.Seq, off}
		}
		return nil, errors.New(off)
	}
	return s.commit(room, e, id, append(bytes.Clone(line), '\n'), via, false) // Ingest syncs the feed once a batch
}

// place inserts r into its room's log in (lamport, author) order and applies
// it when it lands at the end; otherwise the room needs a rebuild.
func (s *Store) place(r *fold.Rec) bool {
	room := r.Room
	i := sort.Search(len(room.Log), func(i int) bool { return journal.Before(&r.Entry, &room.Log[i].Entry) })
	room.Log = slices.Insert(room.Log, i, r)
	if i == len(room.Log)-1 {
		s.fold.Apply(r)
		return true
	}
	return false
}

// Sign returns the human key's signature, which is this node's identity.
func (s *Store) Sign(msg []byte) (pub string, sig []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fold.Owner.Pub, ed25519.Sign(s.keys[s.fold.Owner.Pub], msg)
}
