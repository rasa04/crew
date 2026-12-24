package store

// A feed of this device's own that went two ways: ~/.crew was put back from
// an older copy, or runs on two machines, and what was said here since took
// the numbers of entries another device still has.

import (
	"bytes"
	"crypto/ed25519"
	"fmt"
	"log"
	"maps"
	"regexp"
	"slices"

	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/journal"
	"github.com/rasa04/crew/internal/platform"
)

// forked: a peer's entry is not the one held here under its number, or does not follow the one before it.
type forked struct {
	room   *fold.Room
	author string
	seq    uint64
	msg    string
}

func (e *forked) Error() string { return e.msg }

var entryID = regexp.MustCompile(`[0-9a-f]{64}`)

// rejoin makes f's feed one again. Only this device writes it, and others hold the peer's entries already, so those
// stand; what was said here instead is said again after them, dated as it was. It returns the entries taken back, and
// always an error: the peer needs another round, for what is said again. lines are the peer's from f's on.
// ponytail: said again, an entry has another id, which later ones of its feed follow; an answer or a thread's reply to
// it in another feed, said before this, does not.
func (s *Store) rejoin(f *forked, lines [][]byte, via string) ([]*fold.Rec, error) {
	path, head, key := s.feedPath(f.room.ID, f.author), f.room.Feeds[f.author], s.keys[f.author]
	if s.closed {
		return nil, f
	}
	// Two peers that hold two ways would have it go from one to the other for good: the first one's stands, a device of
	// this person's over a guest, who may be behind.
	if by, ok := s.rejoined[path]; ok && by != via && (s.fold.Devices[by] || !s.fold.Devices[via]) {
		return nil, f
	}
	both := f.seq - 1 // the entries on both ways
	last := journal.Head{Seq: both}
	if both > 0 {
		last.ID = head.Recs[both-1].ID
	}
	var recs []*fold.Rec
	lamport := s.lamport
	theirs := map[string]int{}
	same := func(e journal.Entry) string { return fmt.Sprintf("%d %s %s", e.TS, e.Kind, e.Body) }
	for _, b := range lines {
		b = bytes.Clone(bytes.TrimSpace(b))
		l, err := journal.Parse(b, f.room.ID, f.author, last)
		if err != nil {
			break
		}
		l.Raw = b
		l.Share()
		recs = append(recs, &fold.Rec{Line: l, Room: f.room, Via: via})
		theirs[same(l.Entry)]++
		lamport, last = max(lamport, l.Lamport), journal.Head{Seq: l.Seq, ID: l.ID}
	}
	if len(recs) == 0 { // they parted before this entry: the peer is to bring the whole feed (HeadsFor)
		s.doubtLocked(via, path)
		return nil, f
	}
	back, was := recs[:len(recs):len(recs)], head.Recs[both:]
	moved := maps.Clone(s.moved)
	if moved == nil {
		moved = map[string]string{}
	}
	for _, r := range was {
		if r.Raw == nil { // damaged on the disk: no words to say again
			continue
		}
		if k := same(r.Entry); theirs[k] > 0 { // said again already, by this device or its twin
			theirs[k]--
			continue
		}
		lamport++
		body := entryID.ReplaceAllFunc(r.Body, func(id []byte) []byte {
			if to := moved[string(id)]; to != "" {
				return []byte(to)
			}
			return id
		})
		l, err := signed(journal.Entry{V: 1, Room: f.room.ID, Author: f.author, Seq: last.Seq + 1, Prev: last.ID, Lamport: lamport, TS: r.TS, Kind: r.Kind, Body: body}, key)
		if err != nil {
			return nil, err
		}
		recs = append(recs, &fold.Rec{Line: l, Room: f.room})
		moved[r.ID], last = l.ID, journal.Head{Seq: l.Seq, ID: l.ID}
	}
	all := append(head.Recs[:both:both], recs...)
	var b bytes.Buffer
	for _, r := range all {
		b.Write(r.Raw)
		b.WriteByte('\n')
	}
	if err := platform.WriteFile(path, b.Bytes()); err != nil {
		return nil, err
	}
	for i, r := range recs { // a number keeps its place in the arrival order, as the order file has it; the new ones come last
		if i < len(was) && was[i].Pos > 0 {
			r.Pos = was[i].Pos
			s.all[r.Pos-1] = r
			continue
		}
		s.all = append(s.all, r)
		r.Pos = uint64(len(s.all))
		s.owed = fmt.Appendf(s.owed, "%s %s %d\n", f.room.ID, f.author, r.Seq)
	}
	n, err := s.order.Write(s.owed)
	if s.owed = s.owed[n:]; err != nil {
		log.Printf("order: %v", err)
	}
	f.room.Feeds[f.author] = fold.FeedHead{Head: last, Recs: all}
	f.room.Log = slices.DeleteFunc(f.room.Log, func(r *fold.Rec) bool { return r.Author == f.author && r.Seq > both })
	f.room.Log = append(f.room.Log, recs...)
	slices.SortFunc(f.room.Log, func(a, b *fold.Rec) int {
		if journal.Before(&a.Entry, &b.Entry) {
			return -1
		}
		return 1
	})
	s.lamport, s.moved = lamport, moved
	if s.rejoined == nil {
		s.rejoined = map[string]string{}
	}
	s.rejoined[path] = via
	log.Printf("feed %s: %s had %d entries this device lost, as one put back from an older copy does: they are back, and the %d said here since follow them", path, journal.Short(via), len(back), len(recs)-len(back))
	return back, fmt.Errorf("feed %s/%s had gone two ways and is one again: another round brings the rest", f.room.ID, journal.Short(f.author))
}

func signed(e journal.Entry, key ed25519.PrivateKey) (journal.Line, error) {
	line, id, err := journal.Sign(e, key)
	if err != nil {
		return journal.Line{}, err
	}
	l := journal.Line{Entry: e, ID: id, Raw: line[:len(line)-1]}
	l.Share()
	return l, nil
}

// Signs: author's key is this device's: a feed of its own.
func (s *Store) Signs(author string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.keys[author] != nil
}

// HostSigns: author's key is of the device whose room this one joined by invite: a feed it can lose with an older copy,
// and take back from its guest.
func (s *Store) HostSigns(roomID, author string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := s.fold.Hosts[roomID]
	return h != "" && (author == h || s.fold.OwnerOf[author] == h)
}

// Doubt: a peer refused a feed as another way of the one it has. Of one of this device's own, its next round finds
// where they part.
func (s *Store) Doubt(peer, roomID, author string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.keys[author] != nil {
		s.doubtLocked(peer, s.feedPath(roomID, author))
	}
}

func (s *Store) doubtLocked(peer, path string) {
	if s.doubt == nil {
		s.doubt = map[string]map[string]bool{}
	}
	if s.doubt[peer] == nil {
		s.doubt[peer] = map[string]bool{}
	}
	s.doubt[peer][path] = true
}

// HeadsFor is Heads as a round with peer compares them, and the position the peer's stream goes on from.
//
// Two ways of a feed that are as long look the same. So the first time a device of this person's is met, the feeds are
// told as they were when the daemon started: what the peer holds past that comes, and shows whether they part; what
// came here since goes by the stream, in the order it came: a guest's words after the entry that names them. A guest is
// told all at once: what they bring goes by who the host's entries let in.
//
// After an entry that parts from a feed of this device's own, that feed is told as empty, once, for the peer's to come
// whole, and the others of this device's own one entry short.
func (s *Store) HeadsFor(peer string) (map[string]map[string]uint64, uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.heads()
	pos, met := s.began, s.met[peer] || !s.fold.Devices[peer]
	if s.met == nil {
		s.met = map[string]bool{}
	}
	s.met[peer] = true
	if since := s.all[s.began:]; met || len(since) > 1000 { // a line at a time, the stream takes long over more
		pos = uint64(len(s.all))
	} else {
		for _, r := range slices.Backward(since) {
			if s.keys[r.Author] != nil || r.Via != peer { // the stream brings the peer none of its own
				out[r.Room.ID][r.Author] = r.Seq - 1
			}
		}
	}
	if doubt := s.doubt[peer]; doubt != nil {
		delete(s.doubt, peer)
		for room, authors := range out {
			for a, seq := range authors {
				if doubt[s.feedPath(room, a)] {
					authors[a] = 0
				} else if s.keys[a] != nil {
					authors[a] = max(seq, 1) - 1
				}
			}
		}
	}
	return out, pos
}
