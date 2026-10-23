package main

// A room is a set of append-only feeds, one per author, each a file of
// signed lines: reading them at start, ordering what arrives, and writing a
// line whole or not at all.

import (
	"bufio"
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/rasa04/crew/internal/platform"
)

func (s *Store) loadRooms() error {
	dirs, err := os.ReadDir(filepath.Join(s.dir, "rooms"))
	if err != nil {
		return err
	}
	type feedRead struct {
		path string
		room *Room
		recs []*rec
		head feedHead
		err  error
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
			fr.recs, fr.head, fr.err = readFeed(fr.path, fr.room.ID)
			<-cores
		})
	}
	wg.Wait()
	var recs []*rec
	for _, fr := range reads {
		if fr.err != nil {
			log.Printf("feed %s: %v; writes to it are blocked until it is fixed", fr.path, fr.err)
		}
		for _, r := range fr.recs {
			r.room = fr.room
		}
		fr.head.recs = fr.recs
		fr.room.feeds[strings.TrimSuffix(filepath.Base(fr.path), ".jsonl")] = fr.head
		recs = append(recs, fr.recs...)
	}
	// One global (lamport, author) order makes replay deterministic on every node.
	sort.Slice(recs, func(i, j int) bool { return before(recs[i], recs[j]) })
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
	// From the end: of two lines of one entry the earlier is of a write that
	// failed, or was lost in a crash, before the one that landed (commit).
	lines := bytes.Split(b, []byte{'\n'})
	for i := len(lines) - 1; i >= 0; i-- {
		f := strings.Fields(string(lines[i]))
		if len(f) != 3 {
			continue
		}
		seq, _ := strconv.ParseUint(f[2], 10, 64)
		if k := (entryKey{f[0], f[1], seq}); left[k] != nil {
			out = append(out, left[k])
			delete(left, k)
		}
	}
	slices.Reverse(out)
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
	if err := platform.WriteFile(path, w.Bytes()); err != nil { // synced before its rename: a power cut must not leave it empty
		log.Printf("order: %v", err)
	}
	return out
}

func before(a, b *rec) bool {
	return a.Lamport < b.Lamport || (a.Lamport == b.Lamport && a.Author < b.Author)
}

func newer(l uint64, a string, curL uint64, curA string) bool {
	return l > curL || (l == curL && a > curA)
}

// readFeed loads one author's feed: its entries, without their room yet,
// and its head. A partial last line is what a crash mid-append leaves
// behind, so it is cut off; any other damage stops the read and marks the
// feed broken.
func readFeed(path, roomID string) ([]*rec, feedHead, error) {
	author := strings.TrimSuffix(filepath.Base(path), ".jsonl")
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return nil, feedHead{broken: true}, err // seq 1 again would fork it
	}
	defer f.Close()
	var (
		out  []*rec
		off  int64
		head feedHead
	)
	br := bufio.NewReaderSize(f, 64<<10)
	for {
		b, err := br.ReadBytes('\n')
		if err == io.EOF {
			if len(b) > 0 {
				log.Printf("feed %s: dropping %d-byte partial tail", path, len(b))
				if err := f.Truncate(off); err != nil {
					head.broken = true
					return out, head, err
				}
			}
			return out, head, nil
		}
		if err != nil {
			head.broken = true
			return out, head, err
		}
		r, err := parseLine(b, roomID, author, head)
		if err != nil {
			head.broken = true
			return out, head, fmt.Errorf("byte %d: %w", off, err)
		}
		r.raw = b[:len(b)-1]
		out = append(out, r)
		head = feedHead{seq: r.Seq, id: r.ID}
		off += int64(len(b))
	}
}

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

// signed: whether the line is signed by author, the key in hex.
func (st stored) signed(author string) bool {
	pub, err := hex.DecodeString(author)
	sig, err2 := hex.DecodeString(st.Sig)
	return err == nil && err2 == nil && len(pub) == ed25519.PublicKeySize && ed25519.Verify(pub, st.E, sig)
}

// parseLine decodes one feed line and checks it continues the chain and is
// its author's: a file edited by hand or by another program is not taken in.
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
	if !st.signed(author) {
		return nil, fmt.Errorf("bad signature at seq %d", e.Seq)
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
	if err := appendLine(s.feedPath(room.ID, e.Author), line, sync); err != nil {
		return nil, err
	}
	r := &rec{Entry: e, ID: id, Pos: uint64(len(s.all)) + 1, room: room, raw: line[:len(line)-1], via: via}
	s.lamport = max(s.lamport, e.Lamport)
	s.all = append(s.all, r)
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
