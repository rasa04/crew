package store

// A room is a set of append-only feeds, one per author, each a file of
// signed lines: reading them at start, ordering what arrives, and writing a
// line whole or not at all.

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"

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
		room  *Room
		lines []journal.Line
		head  journal.Head
		err   error
	}
	var reads []*feedRead
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		room := newRoom(d.Name())
		s.rooms[room.ID] = room
		feeds, err := filepath.Glob(filepath.Join(s.dir, "rooms", room.ID, "*.jsonl"))
		if err != nil {
			return err
		}
		for _, f := range feeds {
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
	var recs []*rec
	for _, fr := range reads {
		if fr.err != nil {
			log.Printf("feed %s: %v; writes to it are blocked until it is fixed", fr.path, fr.err)
		}
		feed := make([]*rec, len(fr.lines))
		for i, l := range fr.lines {
			feed[i] = &rec{Line: l, room: fr.room}
		}
		fr.room.feeds[strings.TrimSuffix(filepath.Base(fr.path), ".jsonl")] = feedHead{fr.head, feed}
		recs = append(recs, feed...)
	}
	// One global (lamport, author) order makes replay deterministic on every node.
	sort.Slice(recs, func(i, j int) bool { return journal.Before(&recs[i].Entry, &recs[j].Entry) })
	for _, r := range recs {
		s.lamport = max(s.lamport, r.Lamport)
		r.room.log = append(r.room.log, r)
		s.apply(r)
	}
	s.refoldGuests()
	// Positions follow arrival, as they did before the restart: cursors held
	// by watchers stay valid.
	s.all = s.arrival(recs)
	for i, r := range s.all {
		r.Pos = uint64(i) + 1
	}
	return nil
}

// arrival orders recs as the order file saw them arrive (journal.Arrival).
func (s *Store) arrival(recs []*rec) []*rec {
	keys := make([]journal.Key, len(recs))
	for i, r := range recs {
		keys[i] = journal.Key{Room: r.room.ID, Author: r.Author, Seq: r.Seq}
	}
	out := make([]*rec, 0, len(recs))
	for _, i := range journal.Arrival(filepath.Join(s.dir, "order"), keys) {
		out = append(out, recs[i])
	}
	return out
}

// commit writes an entry, signed and checked, to its feed and takes it in:
// the one way an entry lands, made here (append) or from a peer (ingestLine).
// line ends with its newline; via names the peer it came from. Unsynced, its
// feed is the caller's to sync before the store's lock lets anyone see it.
func (s *Store) commit(room *Room, e journal.Entry, id string, line []byte, via string, synced bool) (*rec, error) {
	// Its place in the arrival order goes first, handed to the disk before the
	// feed's sync: that one drive flush (F_FULLFSYNC on macOS, ~5 ms; a second
	// one an entry would double it) makes both durable. A failed write leaves
	// its order line behind, and the retry's later line wins (arrival).
	fmt.Fprintf(s.order, "%s %s %d\n", room.ID, e.Author, e.Seq)
	var sync func(*os.File) error
	if synced {
		sync = func(f *os.File) error {
			platform.Flush(s.order) // a lost order line costs its entry its place, not the entry
			return s.fsync(f)
		}
	}
	if err := journal.AppendLine(s.feedPath(room.ID, e.Author), line, sync); err != nil {
		return nil, err
	}
	r := &rec{Line: journal.Line{Entry: e, ID: id, Raw: line[:len(line)-1]}, Pos: uint64(len(s.all)) + 1, room: room, via: via}
	s.lamport = max(s.lamport, e.Lamport)
	s.all = append(s.all, r)
	room.feeds[e.Author] = feedHead{journal.Head{Seq: e.Seq, ID: id}, append(room.feeds[e.Author].recs, r)}
	return r, nil
}

func (s *Store) feedPath(roomID, author string) string {
	return filepath.Join(s.dir, "rooms", roomID, author+".jsonl")
}
