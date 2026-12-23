package store

// A room is a set of append-only feeds, one per author, each a file of
// signed lines: reading them at start, ordering what arrives, and writing a
// line whole or not at all.

import (
	"cmp"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"

	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/journal"
	"github.com/rasa04/crew/internal/platform"
)

func (s *Store) loadRooms() error {
	dirs, err := os.ReadDir(filepath.Join(s.dir, "rooms"))
	if err != nil {
		return err
	}
	type feedRead struct {
		path  string
		room  *fold.Room
		lines []journal.Line
		head  journal.Head
		err   error
	}
	var reads []*feedRead
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		room := fold.NewRoom(d.Name())
		s.fold.Rooms[room.ID] = room
		feeds, err := filepath.Glob(filepath.Join(s.dir, "rooms", room.ID, "*.jsonl"))
		if err != nil {
			return err
		}
		for _, f := range feeds {
			if !journal.IsHexID(strings.TrimSuffix(filepath.Base(f), ".jsonl"), 64) { // no feed: "<key> 2.jsonl", as a copy laid over makes them
				log.Printf("%s is no feed, left as it is", f)
				continue
			}
			reads = append(reads, &feedRead{path: f, room: room})
		}
	}
	// Feeds are read side by side: a line's signature takes ~45 µs to check,
	// half a second for 10k entries on one core.
	var wg sync.WaitGroup
	cores := make(chan struct{}, runtime.GOMAXPROCS(0))
	for _, fr := range reads {
		cores <- struct{}{}
		wg.Go(func() {
			fr.lines, fr.head, fr.err = journal.ReadFeed(fr.path, fr.room.ID)
			<-cores
		})
	}
	wg.Wait()
	var recs []*fold.Rec
	for _, fr := range reads {
		feed := make([]*fold.Rec, len(fr.lines))
		for i, l := range fr.lines {
			feed[i] = &fold.Rec{Line: l, Room: fr.room}
			if l.Raw != nil { // else its line is damaged: it only keeps its number
				recs = append(recs, feed[i])
			}
		}
		fr.room.Feeds[strings.TrimSuffix(filepath.Base(fr.path), ".jsonl")] = fold.FeedHead{Head: fr.head, Recs: feed}
	}
	// One global (lamport, author) order makes replay deterministic on every node.
	sort.Slice(recs, func(i, j int) bool { return journal.Before(&recs[i].Entry, &recs[j].Entry) })
	for _, r := range recs {
		s.lamport = max(s.lamport, r.Lamport)
		r.Room.Log = append(r.Room.Log, r)
		s.fold.Apply(r)
	}
	s.fold.RefoldGuests()
	for _, fr := range reads { // told by the names the entries gave
		who := s.fold.Name(strings.TrimSuffix(filepath.Base(fr.path), ".jsonl"))
		if fr.head.Broken {
			platform.Alarm("room %s: what %s said there cannot be read, and nothing more of theirs is taken until it can and Crew starts again: %s: %v", cmp.Or(fr.room.Name, fr.room.ID), who, fr.path, fr.err)
		} else if fr.err != nil {
			platform.Alarm("room %s: some of what %s said there is damaged on the disk and left out, the rest stands. Another device of yours has it whole: stop Crew, move the file away, start Crew, and it comes back from there: %s: %v", cmp.Or(fr.room.Name, fr.room.ID), who, fr.path, fr.err)
		}
	}
	// Positions follow arrival, as they did before the restart: cursors held
	// by watchers stay valid.
	s.all = s.arrival(recs)
	for i, r := range s.all {
		r.Pos = uint64(i) + 1
	}
	return nil
}

// arrival orders recs as the order file saw them arrive (journal.Arrival).
func (s *Store) arrival(recs []*fold.Rec) []*fold.Rec {
	keys := make([]journal.Key, len(recs))
	for i, r := range recs {
		keys[i] = journal.Key{Room: r.Room.ID, Author: r.Author, Seq: r.Seq}
	}
	out := make([]*fold.Rec, 0, len(recs))
	at, owed := journal.Arrival(filepath.Join(s.dir, "order"), keys)
	s.owed = owed
	for _, i := range at {
		out = append(out, recs[i])
	}
	return out
}

// commit writes an entry, signed and checked, to its feed and takes it in:
// the one way an entry lands, made here (append) or from a peer (ingestLine).
// line ends with its newline; via names the peer it came from. Unsynced, its
// feed is the caller's to sync before the store's lock lets anyone see it.
func (s *Store) commit(room *fold.Room, e journal.Entry, id string, line []byte, via string, synced bool) (*fold.Rec, error) {
	if s.closed {
		return nil, errors.New("the daemon is stopping: this was not written, say it again once it is back")
	}
	// Its place in the arrival order goes first, handed to the disk before the
	// feed's sync: that one drive flush (F_FULLFSYNC on macOS, ~5 ms; a second
	// one an entry would double it) makes both durable. A failed write leaves
	// its order line behind, and the retry's later line wins (arrival).
	s.owed = fmt.Appendf(s.owed, "%s %s %d\n", room.ID, e.Author, e.Seq)
	n, err := s.order.Write(s.owed)
	if s.owed = s.owed[n:]; err != nil {
		log.Printf("order: %v", err)
	}
	var sync func(*os.File) error
	if synced {
		sync = func(f *os.File) error {
			platform.Flush(s.order) // a lost order line costs its entry its place, not the entry
			return s.fsync(f)
		}
	}
	var last []byte
	if recs := room.Feeds[e.Author].Recs; len(recs) > 0 {
		last = recs[len(recs)-1].Raw
	}
	if err := journal.AppendLine(s.feedPath(room.ID, e.Author), last, line, sync); err != nil {
		if errors.Is(err, journal.ErrReplaced) { // a line of what is remembered here would break the copy's chain
			s.closed = true
			close(s.replaced)
			err = fmt.Errorf("%s was replaced while Crew ran: it starts anew to read what is there; this was not written, say it again", s.dir)
		}
		return nil, err
	}
	r := &fold.Rec{Line: journal.Line{Entry: e, ID: id, Raw: line[:len(line)-1]}, Pos: uint64(len(s.all)) + 1, Room: room, Via: via}
	r.Share()
	s.lamport = max(s.lamport, e.Lamport)
	s.all = append(s.all, r)
	room.Feeds[e.Author] = fold.FeedHead{Head: journal.Head{Seq: e.Seq, ID: id}, Recs: append(room.Feeds[e.Author].Recs, r)}
	return r, nil
}

func (s *Store) feedPath(roomID, author string) string {
	return filepath.Join(s.dir, "rooms", roomID, author+".jsonl")
}
