package main

// A room is a set of append-only feeds, one per author, each a file of
// signed lines: reading them at start, ordering what arrives, and writing a
// line whole or not at all.

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

func (s *Store) loadRooms() error {
	dirs, err := os.ReadDir(filepath.Join(s.dir, "rooms"))
	if err != nil {
		return err
	}
	var recs []*rec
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
			rs, err := readFeed(f, room)
			if err != nil {
				log.Printf("feed %s: %v; writes to it are blocked until it is fixed", f, err)
			}
			recs = append(recs, rs...)
		}
	}
	// One global (lamport, author) order makes replay deterministic on every node.
	sort.Slice(recs, func(i, j int) bool { return before(recs[i], recs[j]) })
	for _, r := range recs {
		s.lamport = max(s.lamport, r.Lamport)
		r.room.log = append(r.room.log, r)
		s.apply(r)
	}
	// Positions follow arrival, as they did before the restart: cursors held
	// by watchers stay valid.
	s.all = s.arrival(recs)
	for i, r := range s.all {
		r.Pos = uint64(i) + 1
	}
	return nil
}

type entryKey struct {
	room, author string
	seq          uint64
}

// arrival orders recs as the order file saw them arrive. Entries it lacks
// (from before it existed, or a line lost in a crash) follow in fold order,
// and the file is rewritten to hold them.
func (s *Store) arrival(recs []*rec) []*rec {
	left := make(map[entryKey]*rec, len(recs))
	for _, r := range recs {
		left[entryKey{r.room.ID, r.Author, r.Seq}] = r
	}
	out := make([]*rec, 0, len(recs))
	path := filepath.Join(s.dir, "order")
	b, _ := os.ReadFile(path)
	for line := range bytes.SplitSeq(b, []byte{'\n'}) {
		f := strings.Fields(string(line))
		if len(f) != 3 {
			continue
		}
		seq, _ := strconv.ParseUint(f[2], 10, 64)
		if k := (entryKey{f[0], f[1], seq}); left[k] != nil {
			out = append(out, left[k])
			delete(left, k)
		}
	}
	if len(left) == 0 {
		return out
	}
	for _, r := range recs {
		if left[entryKey{r.room.ID, r.Author, r.Seq}] != nil {
			out = append(out, r)
		}
	}
	var w bytes.Buffer
	for _, r := range out {
		fmt.Fprintf(&w, "%s %s %d\n", r.room.ID, r.Author, r.Seq)
	}
	if err := writeFile(path, w.Bytes()); err != nil { // synced before its rename: a power cut must not leave it empty
		log.Printf("order: %v", err)
	}
	return out
}

// arrived records an entry's place in the arrival order. ponytail: no fsync;
// a line lost in a crash puts its entry after the others on the next start.
func (s *Store) arrived(r *rec) {
	fmt.Fprintf(s.order, "%s %s %d\n", r.room.ID, r.Author, r.Seq)
}

func before(a, b *rec) bool {
	return a.Lamport < b.Lamport || (a.Lamport == b.Lamport && a.Author < b.Author)
}

func newer(l uint64, a string, curL uint64, curA string) bool {
	return l > curL || (l == curL && a > curA)
}

// readFeed loads one author's feed. A partial last line is what a crash
// mid-append leaves behind, so it is cut off; any other damage stops the read
// and marks the feed broken.
func readFeed(path string, room *Room) ([]*rec, error) {
	author := strings.TrimSuffix(filepath.Base(path), ".jsonl")
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		room.feeds[author] = feedHead{broken: true} // seq 1 again would fork it
		return nil, err
	}
	defer f.Close()
	var (
		out  []*rec
		off  int64
		head feedHead
	)
	defer func() { head.recs = out; room.feeds[author] = head }()
	br := bufio.NewReaderSize(f, 64<<10)
	for {
		b, err := br.ReadBytes('\n')
		if err == io.EOF {
			if len(b) > 0 {
				log.Printf("feed %s: dropping %d-byte partial tail", path, len(b))
				if err := f.Truncate(off); err != nil {
					head.broken = true
					return out, err
				}
			}
			return out, nil
		}
		if err != nil {
			head.broken = true
			return out, err
		}
		r, err := parseLine(b, room.ID, author, head)
		if err != nil {
			head.broken = true
			return out, fmt.Errorf("byte %d: %w", off, err)
		}
		r.room, r.raw = room, b[:len(b)-1]
		out = append(out, r)
		head = feedHead{seq: r.Seq, id: r.ID}
		off += int64(len(b))
	}
}

// parseLine decodes one feed line and checks it continues the chain.
// ponytail: signatures are not re-verified on load, the files are our own;
// entries arriving from other nodes must be verified before they are stored.
// decodeLine: a stored line's envelope and the entry it signs.
func decodeLine(b []byte) (stored, Entry, error) {
	var st stored
	var e Entry
	err := json.Unmarshal(b, &st)
	if err == nil {
		err = json.Unmarshal(st.E, &e)
	}
	return st, e, err
}

func parseLine(b []byte, roomID, author string, head feedHead) (*rec, error) {
	st, e, err := decodeLine(b)
	if err != nil {
		return nil, err
	}
	if e.Room != roomID || e.Author != author {
		return nil, errors.New("entry belongs to another feed")
	}
	if e.Seq != head.seq+1 || e.Prev != head.id {
		return nil, fmt.Errorf("chain breaks at seq %d", e.Seq)
	}
	sum := sha256.Sum256(st.E)
	return &rec{Entry: e, ID: hex.EncodeToString(sum[:])}, nil
}

// roomID derives a room's id from its name, so devices that create "main4"
// apart from each other end up in the same room once they sync.
func roomID(name string) string {
	sum := sha256.Sum256([]byte("crew-room\x00" + name))
	return hex.EncodeToString(sum[:16])
}

// commit writes an entry, signed and checked, to its feed and takes it in:
// the one way an entry lands, made here (append) or from a peer (ingestLine).
// line ends with its newline; via names the peer it came from. Unsynced, its
// feed is the caller's to sync before the store's lock lets anyone see it.
func (s *Store) commit(room *Room, e Entry, id string, line []byte, via string, synced bool) (*rec, error) {
	sync := s.fsync
	if !synced {
		sync = nil
	}
	if err := appendLine(s.feedPath(room.ID, e.Author), line, sync); err != nil {
		return nil, err
	}
	r := &rec{Entry: e, ID: id, Pos: uint64(len(s.all)) + 1, room: room, raw: line[:len(line)-1], via: via}
	s.lamport = max(s.lamport, e.Lamport)
	s.all = append(s.all, r)
	s.arrived(r)
	room.feeds[e.Author] = feedHead{seq: e.Seq, id: id, recs: append(room.feeds[e.Author].recs, r)}
	return r, nil
}

func (s *Store) feedPath(roomID, author string) string {
	return filepath.Join(s.dir, "rooms", roomID, author+".jsonl")
}

// appendLine writes a whole line or nothing: a failed write is cut back so the
// feed never holds garbage in the middle. sync makes it durable; nil leaves
// that to syncPath.
func appendLine(path string, line []byte, sync func(*os.File) error) error {
	// Not O_APPEND: on Windows such a handle cannot truncate. One daemon
	// writes, so seeking to the end is as good.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	end, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	if _, err = f.Write(line); err == nil && sync != nil {
		err = sync(f)
	}
	if err != nil {
		f.Truncate(end)
	}
	return err
}

// syncPath makes what was written to path durable; on Windows only a handle
// that may write flushes it.
func syncPath(path string, sync func(*os.File) error) error {
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	err = sync(f)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}
