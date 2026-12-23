// Package journal is Crew's record on disk and on the wire: entries, each
// signed by its author, in append-only feeds, one per author and room, a
// file of signed lines each; reading them, ordering them, and writing a
// line whole or not at all.
package journal

import (
	"bufio"
	"bytes"
	"cmp"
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
	"slices"
	"strconv"
	"strings"

	"github.com/rasa04/crew/internal/platform"
)

// MaxBody: the most an entry's body may take, as stored.
const MaxBody = 64 << 10

// Entry is one record in an author's per-room feed. Its JSON encoding is what
// gets signed and hashed, so the field set and order are the wire format:
// never change them.
type Entry struct {
	V       int             `json:"v"`
	Room    string          `json:"room"`
	Author  string          `json:"author"`
	Seq     uint64          `json:"seq"`
	Prev    string          `json:"prev,omitempty"`
	Lamport uint64          `json:"lamport"`
	TS      int64           `json:"ts"`
	Kind    string          `json:"kind"`
	Body    json.RawMessage `json:"body"`
}

// Stored is one line of a feed file: the entry bytes exactly as signed, plus the signature.
type Stored struct {
	E   json.RawMessage `json:"e"`
	Sig string          `json:"sig"`
}

// Line is an entry as its feed holds it: its id, the hash of the signed
// bytes, and the stored line, as signed, without the newline.
type Line struct {
	Entry
	ID  string
	Raw []byte
}

// Share points l's body into its stored line, which holds the same bytes:
// apart, the two took an entry's memory twice.
func (l *Line) Share() {
	if i := bytes.LastIndex(l.Raw, l.Body); len(l.Body) > 0 && i >= 0 {
		l.Body = l.Raw[i : i+len(l.Body) : i+len(l.Body)]
	}
}

// Head is where a feed stands: its last seq and id, and whether its file
// cannot be read, which blocks writes to it.
type Head struct {
	Seq    uint64
	ID     string
	Broken bool
}

// Sign encodes e as key signs it: the stored line, ending with its newline,
// and the entry's id.
func Sign(e Entry, key ed25519.PrivateKey) ([]byte, string, error) {
	raw, err := json.Marshal(e)
	if err != nil {
		return nil, "", err
	}
	sig := ed25519.Sign(key, raw)
	line := make([]byte, 0, len(raw)+160)
	line = append(line, `{"e":`...)
	line = append(line, raw...)
	line = append(line, `,"sig":"`...)
	line = hex.AppendEncode(line, sig)
	line = append(line, "\"}\n"...)
	sum := sha256.Sum256(raw)
	return line, hex.EncodeToString(sum[:]), nil
}

// Decode: a stored line's envelope and the entry it signs.
func Decode(b []byte) (Stored, Entry, error) {
	var st Stored
	var e Entry
	err := json.Unmarshal(b, &st)
	if err == nil {
		err = json.Unmarshal(st.E, &e)
	}
	return st, e, err
}

// Signed: whether the line is signed by author, the key in hex.
func (st Stored) Signed(author string) bool {
	pub, err := hex.DecodeString(author)
	sig, err2 := hex.DecodeString(st.Sig)
	return err == nil && err2 == nil && len(pub) == ed25519.PublicKeySize && ed25519.Verify(pub, st.E, sig)
}

// Parse decodes one feed line and checks it continues the chain and is
// its author's: a file edited by hand or by another program is not taken in.
func Parse(b []byte, roomID, author string, head Head) (Line, error) {
	st, e, err := Decode(b)
	if err != nil {
		return Line{}, err
	}
	if e.Room != roomID || e.Author != author {
		return Line{}, errors.New("entry belongs to another feed")
	}
	if e.Seq != head.Seq+1 || e.Prev != head.ID {
		return Line{}, fmt.Errorf("chain breaks at seq %d", e.Seq)
	}
	if !st.Signed(author) {
		return Line{}, fmt.Errorf("bad signature at seq %d", e.Seq)
	}
	sum := sha256.Sum256(st.E)
	return Line{Entry: e, ID: hex.EncodeToString(sum[:])}, nil
}

// ReadFeed loads one author's feed: its entries and its head. A partial last
// line is what a crash mid-append leaves behind, so it is cut off. A line
// damaged otherwise is told as the error, and costs itself alone: the ones
// after it each say, signed, where they stand, and an entry with no words
// keeps its number. Damaged lines at the end, whose ids nobody says, are cut
// off, the file as it was kept in .bad. A feed that cannot be read or cut is
// broken.
func ReadFeed(path, roomID string) ([]Line, Head, error) {
	author := strings.TrimSuffix(filepath.Base(path), ".jsonl")
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return nil, Head{Broken: true}, err // seq 1 again would fork it
	}
	defer f.Close()
	var (
		out       []Line
		off, good int64 // where the read is, and where the last entry taken in ends
		head      Head
		damage    error
	)
	br := bufio.NewReaderSize(f, 64<<10)
	for {
		b, err := br.ReadBytes('\n')
		if err == io.EOF {
			if off > good {
				if err := keepBad(path); err != nil {
					head.Broken = true
					return out, head, errors.Join(damage, err)
				}
			}
			if len(b) > 0 {
				log.Printf("feed %s: dropping %d-byte partial tail", path, len(b))
			}
			if off += int64(len(b)); off > good {
				if err := f.Truncate(good); err != nil {
					head.Broken = true
					return out, head, err
				}
			}
			return out, head, damage
		}
		if err != nil {
			head.Broken = true
			return out, head, err
		}
		l, err := Parse(b, roomID, author, head)
		if err != nil {
			damage = cmp.Or(damage, fmt.Errorf("byte %d: %w", off, err))
			_, e, _ := Decode(b)
			l, err = Parse(b, roomID, author, Head{Seq: e.Seq - 1, ID: e.Prev})
		}
		off += int64(len(b))
		if err != nil || l.Seq <= head.Seq {
			continue
		}
		for seq := head.Seq + 1; seq < l.Seq; seq++ {
			out = append(out, Line{Entry: Entry{Room: roomID, Author: author, Seq: seq}})
			if seq == l.Seq-1 {
				out[len(out)-1].ID = l.Prev
			}
		}
		l.Raw = b[:len(b)-1]
		l.Share()
		l.Room, l.Author = roomID, author // the same words, as Parse checked: one string a feed, not three an entry
		if l.Prev == head.ID {
			l.Prev = head.ID
		}
		out = append(out, l)
		head = Head{Seq: l.Seq, ID: l.ID}
		good = off
	}
}

// keepBad puts a feed's damaged file aside before it is cut.
func keepBad(path string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return platform.WriteFile(path+".bad", b)
}

// ErrReplaced: a feed does not end as its writer left it: a copy was put over it.
var ErrReplaced = errors.New("the file was changed by another program")

// AppendLine writes a whole line or nothing: a failed write is cut back so the
// feed never holds garbage in the middle. last is the line the feed ends with,
// nil when it has none yet. sync makes it durable; nil leaves that to SyncPath.
func AppendLine(path string, last, line []byte, sync func(*os.File) error) error {
	// Not O_APPEND: on Windows such a handle cannot truncate. One daemon
	// writes, so seeking to the end is as good.
	flag := os.O_RDWR
	if last == nil {
		flag |= os.O_CREATE
	}
	f, err := os.OpenFile(path, flag, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) && last != nil {
			return ErrReplaced
		}
		return err
	}
	defer f.Close()
	end, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	if last == nil && end > 0 {
		return ErrReplaced
	}
	if last != nil {
		is := make([]byte, len(last)+1)
		if _, err := f.ReadAt(is, max(0, end-int64(len(is)))); err != nil && err != io.EOF {
			return err
		}
		if !bytes.Equal(is[:len(last)], last) || is[len(last)] != '\n' {
			return ErrReplaced
		}
	}
	if _, err = f.Write(line); err == nil && sync != nil {
		err = sync(f)
	}
	if err != nil {
		f.Truncate(end)
	}
	return err
}

// SyncPath makes what was written to path durable; on Windows only a handle
// that may write flushes it.
func SyncPath(path string, sync func(*os.File) error) error {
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

// Key names an entry in the order file: its room, author and seq.
type Key struct {
	Room, Author string
	Seq          uint64
}

// Arrival orders keys as the order file at path saw them arrive, as indices
// into keys. Entries it lacks (from before it existed, or a line lost in a
// crash) follow in the order given, and the file is rewritten to hold them; on
// a full disk it is not, and owed is what to write to it before any other line.
func Arrival(path string, keys []Key) (out []int, owed []byte) {
	left := make(map[Key]int, len(keys))
	for i, k := range keys {
		left[k] = i
	}
	out = make([]int, 0, len(keys))
	b, _ := os.ReadFile(path)
	// From the end: of two lines of one entry the earlier is of a write that
	// failed, or was lost in a crash, before the one that landed (commit).
	lines := bytes.Split(b, []byte{'\n'})
	// What follows the last newline is a line a power cut ended early: it is no entry's, though cut in its seq it
	// reads as an older one's, and the next line written would run into it. The file is rewritten without it.
	torn := len(lines[len(lines)-1]) > 0
	lines = lines[:len(lines)-1]
	for i := len(lines) - 1; i >= 0; i-- {
		f := strings.Fields(string(lines[i]))
		if len(f) != 3 {
			continue
		}
		seq, _ := strconv.ParseUint(f[2], 10, 64)
		k := Key{f[0], f[1], seq}
		if i, ok := left[k]; ok {
			out = append(out, i)
			delete(left, k)
		}
	}
	slices.Reverse(out)
	if len(left) == 0 && !torn {
		return out, nil
	}
	if torn {
		owed = append(owed, " torn\n"...) // ends the cut line as no entry's
	}
	for i, k := range keys {
		if _, ok := left[k]; ok {
			out = append(out, i)
			owed = fmt.Appendf(owed, "%s %s %d\n", k.Room, k.Author, k.Seq)
		}
	}
	var w bytes.Buffer
	for _, i := range out {
		fmt.Fprintf(&w, "%s %s %d\n", keys[i].Room, keys[i].Author, keys[i].Seq)
	}
	if err := platform.WriteFile(path, w.Bytes()); err != nil { // synced before its rename: a power cut must not leave it empty
		log.Printf("order: %v", err)
		return out, owed
	}
	return out, nil
}

// Before: a sorts before b in the one global (lamport, author) order that
// makes replay deterministic on every node; an author whose clock stood still,
// as no Crew's does, goes by its feed.
func Before(a, b *Entry) bool {
	return cmp.Or(cmp.Compare(a.Lamport, b.Lamport), cmp.Compare(a.Author, b.Author), cmp.Compare(a.Seq, b.Seq)) < 0
}

// Newer: of two writes, (l, a) wins over (curL, curA), last writer first.
func Newer(l uint64, a string, curL uint64, curA string) bool {
	return l > curL || (l == curL && a > curA)
}

// RoomID derives a room's id from its name, so devices that create "main4"
// apart from each other end up in the same room once they sync.
func RoomID(name string) string {
	sum := sha256.Sum256([]byte("crew-room\x00" + name))
	return hex.EncodeToString(sum[:16])
}

// IsHexID: an id or a key of n digits as Crew writes it, in small letters: in capitals the same key would be another
// author, whose feed is the same file on a disk that knows no case.
func IsHexID(s string, n int) bool {
	if len(s) != n || s != strings.ToLower(s) {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// Short: an id or key as people read it.
func Short(id string) string { return id[:min(8, len(id))] }

// FeedOfLine names the (room, author) feed a stored line belongs to.
func FeedOfLine(line []byte) [2]string {
	var st Stored
	var e struct{ Room, Author string }
	if json.Unmarshal(line, &st) == nil {
		json.Unmarshal(st.E, &e)
	}
	return [2]string{e.Room, e.Author}
}
