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
// stand; what was said here instead is said again after them, dated as it was. It returns the entries taken back,
// nil when it changed nothing, and always an error: the peer needs another round, for what is said again. lines are the peer's from f's on.
// In the arrival order what is said again keeps its place, for a cursor past it has read it, and what came back is new
// here and goes last: the other way round an agent that was away never heard it, and heard the rest twice.
// ponytail: said again, an entry has another id, which later ones of its feed follow, and the person's words that name
// an agent's; an agent's reply in a thread of the person's, or of another agent's, may not.
func (s *Store) rejoin(f *forked, lines [][]byte, via string) ([]*fold.Rec, error) {
	path, head, key := s.feedPath(f.room.ID, f.author), f.room.Feeds[f.author], s.keys[f.author]
	if s.closed {
		return nil, f
	}
	// Two peers that hold two ways would have it go from one to the other for good: the first one's stands, a device of
	// this person's over a guest, who may be behind.
	by, met := s.rejoined[path]
	if by != "" && by != via && (s.fold.Devices[by] || !s.fold.Devices[via]) {
		return nil, f
	}
	if s.rejoined == nil {
		s.rejoined = map[string]string{}
	}
	// The person's answers and threads name what their agents said: the agents' feeds go first, and this one the next
	// round, for its words to name theirs as they are said again.
	if !met && f.author == s.fold.Owner.Pub && slices.ContainsFunc(slices.Collect(maps.Keys(f.room.Feeds)), func(a string) bool { return a != f.author && s.keys[a] != nil }) {
		s.rejoined[path] = ""
		s.doubtLocked(via, path)
		return nil, f
	}
	both := f.seq - 1 // the entries on both ways
	last := journal.Head{Seq: both}
	if both > 0 {
		last.ID = head.Recs[both-1].ID
	}
	var recs []*fold.Rec
	lamport, clock := s.lamport, uint64(0) // the clock here, and of the last entry of the feed
	theirs := map[string][]*fold.Rec{}
	same := func(e journal.Entry) string { return fmt.Sprintf("%d %s %s", e.TS, e.Kind, e.Body) }
	for _, b := range lines {
		b = bytes.Clone(bytes.TrimSpace(b))
		l, err := journal.Parse(b, f.room.ID, f.author, last)
		if err != nil {
			break
		}
		l.Raw = b
		l.Share()
		r := &fold.Rec{Line: l, Room: f.room, Via: via}
		recs, theirs[same(l.Entry)] = append(recs, r), append(theirs[same(l.Entry)], r)
		lamport, clock, last = max(lamport, l.Lamport), l.Lamport, journal.Head{Seq: l.Seq, ID: l.ID}
	}
	if len(recs) == 0 { // they parted before this entry: the peer is to bring the whole feed (HeadsFor)
		s.doubtLocked(via, path)
		return nil, f
	}
	// All that is said again, in every feed, moves on by one number: a question still comes before its answer, and of two
	// that wrote a card's field the last one's stands. A thousand, for what others said just before this feed's first.
	again := s.again
	if again.until == 0 {
		again.until, again.by = lamport, lamport+1000-head.Recs[both].Lamport
	}
	lamport = max(lamport, again.until+again.by)
	moved := maps.Clone(s.fold.Moved)
	if moved == nil {
		moved = map[string]string{}
	}
	for _, r := range recs {
		delete(moved, r.ID) // it stands: said again once, and back under its own id
	}
	for _, r := range head.Recs[both:] {
		if r.Raw == nil { // damaged on the disk: no words to say again
			continue
		}
		if k := same(r.Entry); len(theirs[k]) > 0 { // said again already, by this device or its twin
			theirs[k][0].Pos, moved[r.ID] = r.Pos, theirs[k][0].ID
			theirs[k] = theirs[k][1:]
			continue
		}
		at := r.Lamport
		if at <= again.until {
			at += again.by
		}
		clock = max(at, clock+1)
		body := entryID.ReplaceAllFunc(r.Body, func(id []byte) []byte {
			if to := moved[string(id)]; to != "" {
				return []byte(to)
			}
			return id
		})
		l, err := signed(journal.Entry{V: 1, Room: f.room.ID, Author: f.author, Seq: last.Seq + 1, Prev: last.ID, Lamport: clock, TS: r.TS, Kind: r.Kind, Body: body}, key)
		if err != nil {
			return nil, err
		}
		recs = append(recs, &fold.Rec{Line: l, Room: f.room, Pos: r.Pos})
		moved[r.ID], last = l.ID, journal.Head{Seq: l.Seq, ID: l.ID}
	}
	all := append(head.Recs[:both:both], recs...)
	var b bytes.Buffer
	for _, r := range all {
		b.Write(r.Raw)
		b.WriteByte('\n')
	}
	if err := platform.WriteFile(path, b.Bytes()); err != nil { // a full disk: as long as the peer's, the feed would not be looked at again
		s.doubtLocked(via, path)
		return nil, err
	}
	back := []*fold.Rec{}      // not nil: the room's log is another
	from := uint64(len(s.all)) // the entries before it stand in the order file as they did
	for _, r := range recs {
		if r.Pos > 0 {
			s.all[r.Pos-1], from = r, min(from, r.Pos-1)
			continue
		}
		s.all, back = append(s.all, r), append(back, r)
		r.Pos = uint64(len(s.all))
	}
	for _, r := range s.all[from:] { // the later line of an entry is its place
		s.owed = fmt.Appendf(s.owed, "%s %s %d\n", r.Room.ID, r.Author, r.Seq)
	}
	s.began = min(s.began, from) // a device met later has yet to be told of these (HeadsFor)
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
	s.lamport, s.again, s.fold.Moved = max(lamport, clock), again, moved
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
		for _, r := range since {
			if s.keys[r.Author] != nil || r.Via != peer { // the stream brings the peer none of its own
				out[r.Room.ID][r.Author] = min(out[r.Room.ID][r.Author], r.Seq-1)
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
