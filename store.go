package main

import (
	"bufio"
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	maxBody    = 64 << 10
	defaultTTL = 30 * 60
	maxTTL     = 24 * 3600
)

var (
	nameRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	mentionRe = regexp.MustCompile(`(?:^|[^A-Za-z0-9._@-])@([A-Za-z0-9][A-Za-z0-9._-]*)`)
)

var taskStates = []string{"submitted", "working", "input-required", "completed", "failed", "canceled"}

// Entry is one record in an author's per-room feed. Its JSON encoding is what
// gets signed and hashed, so the field set and order are the wire format.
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

// stored is one line of a feed file: the entry bytes exactly as signed, plus the signature.
type stored struct {
	E   json.RawMessage `json:"e"`
	Sig string          `json:"sig"`
}

type msgBody struct {
	Text   string    `json:"text"`
	To     []string  `json:"to,omitempty"`
	Thread string    `json:"thread,omitempty"`
	Files  []fileRef `json:"files,omitempty"` // in the blobs directory, by hash
}

type askBody struct {
	Text     string   `json:"text"`
	To       []string `json:"to"`
	Options  []string `json:"options,omitempty"`
	Thread   string   `json:"thread,omitempty"`
	Replaces string   `json:"replaces,omitempty"` // the asker's own open question this one closes
}

type answerBody struct {
	Ask  string `json:"ask"`
	Text string `json:"text"`
}

type cardBody struct {
	Fields map[string]string `json:"fields"`
}

type taskBody struct {
	Task     string `json:"task,omitempty"`
	State    string `json:"state"`
	Progress string `json:"progress,omitempty"`
	Text     string `json:"text,omitempty"`
}

type leaseBody struct {
	Res  string `json:"res"`
	Op   string `json:"op"`
	TTL  int64  `json:"ttl,omitempty"`
	Note string `json:"note,omitempty"`
}

type roomBody struct {
	Name string `json:"name"`
}

type memberBody struct {
	Pub   string `json:"pub"`
	Name  string `json:"name"`
	Kind  string `json:"kind"`
	Owner string `json:"owner,omitempty"`
	Left  bool   `json:"left,omitempty"` // the human took them out of the room
}

type muteBody struct {
	On bool `json:"on"`
}

type rec struct {
	Entry
	ID   string
	Pos  uint64
	room *Room
	to   []string
	raw  []byte // the stored line, as signed, without the newline
	via  string // peer that delivered it; empty when written here
}

type feedHead struct {
	seq    uint64
	id     string
	broken bool
}

type cardVal struct {
	val     string
	lamport uint64
	author  string
}

type leaseState struct {
	holder string
	until  int64
	note   string
	since  uint64 // lamport of the take that began it: of two devices' leases in different rooms the earlier holds
}

type askState struct {
	id, author, text, answer, answeredBy string
	to, options                          []string
	ts                                   int64
}

type taskState struct {
	id, author, title, state, progress, text string
	updated                                  int64
	lamport                                  uint64
	lwwAuthor                                string
}

type Room struct {
	ID       string
	Name     string
	log      []*rec
	feeds    map[string]feedHead
	members  map[string]bool
	card     map[string]cardVal
	leases   map[string]*leaseState
	asks     map[string]*askState
	tasks    map[string]*taskState
	muted    map[string]bool
	archived map[string]bool // human names that put the room away until something new happens there
}

// cardOf reads a card field; a room not yet created has none.
func (r *Room) cardOf(k string) (string, bool) {
	if r == nil {
		return "", false
	}
	c, ok := r.card[k]
	return c.val, ok && c.val != ""
}

func newRoom(id string) *Room {
	return &Room{
		ID:       id,
		feeds:    map[string]feedHead{},
		members:  map[string]bool{},
		card:     map[string]cardVal{},
		leases:   map[string]*leaseState{},
		asks:     map[string]*askState{},
		tasks:    map[string]*taskState{},
		muted:    map[string]bool{},
		archived: map[string]bool{},
	}
}

type ident struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
	Seed string `json:"seed"`
	pub  string
	key  ed25519.PrivateKey
}

// View is an entry as clients see it: names instead of keys.
type View struct {
	Pos   uint64          `json:"pos"`
	ID    string          `json:"id"`
	Room  string          `json:"room"`
	From  string          `json:"from"`
	Kind  string          `json:"kind"`
	TS    int64           `json:"ts"`
	Body  json.RawMessage `json:"body"`
	Asked *AskView        `json:"asked,omitempty"` // the question an answer closes, so the answer reads on its own
	New   bool            `json:"new,omitempty"`   // this write created its room: a typo in its name shows
	raw   []byte
	via   string
	solo  bool // a notice only one subscription got: if it leaves unread, the mailbox keeps it
}

type LeaseView struct {
	Res    string `json:"res"`
	Holder string `json:"holder"`
	Until  int64  `json:"until"`
	Note   string `json:"note,omitempty"`
	Room   string `json:"room,omitempty"` // where it was taken, when that is not the room asked
}

type AskView struct {
	ID      string   `json:"id"`
	Room    string   `json:"room,omitempty"`
	From    string   `json:"from"`
	To      []string `json:"to"`
	Text    string   `json:"text"`
	Options []string `json:"options,omitempty"`
	TS      int64    `json:"ts"`
}

type TaskView struct {
	ID       string `json:"id"`
	From     string `json:"from"`
	Title    string `json:"title"`
	State    string `json:"state"`
	Progress string `json:"progress,omitempty"`
	Text     string `json:"text,omitempty"`
	Updated  int64  `json:"updated"`
	Now      string `json:"now,omitempty"` // a watching loop's: where what it watches stands (watch.go)
}

type RoomState struct {
	Name    string            `json:"name"`
	Members []MemberView      `json:"members"`
	Card    map[string]string `json:"card"`
	Leases  []LeaseView       `json:"leases"`
	Asks    []AskView         `json:"asks"`
	Tasks   []TaskView        `json:"tasks"`
	Entries []View            `json:"entries"`
}

type MemberView struct {
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	Muted     bool   `json:"muted,omitempty"`
	Listening bool   `json:"listening,omitempty"`
	Remote    bool   `json:"remote,omitempty"` // an agent on another device: its listening is not visible here
}

type RoomInfo struct {
	Name        string `json:"name"`
	Entries     int    `json:"entries"` // what people see: no service entries
	Archived    bool   `json:"archived,omitempty"`
	Folder      string `json:"folder,omitempty"`      // the card's folder field
	Responsible string `json:"responsible,omitempty"` // the card's responsible: the page shows when it works
	Topic       string `json:"topic,omitempty"`       // the card's topic: what the room is about, the list's name for it
	Wait        string `json:"wait,omitempty"`        // the card's wait: what the room's agent waits on, between its turns
	Step        string `json:"step,omitempty"`        // the card's step: a pipeline room, where agents bring every task at that step
	// A task's way to shipping, from its card: each step "<state> [note]",
	// state one of wait, run, ok, fail, part, skip.
	Track  map[string]string `json:"track,omitempty"`
	Deaf   bool              `json:"deaf,omitempty"`   // the responsible is an agent of this device nobody listens for
	ForMe  int               `json:"for_me,omitempty"` // entries that would wake the human: to them, to all, answers to their questions
	Last   int64             `json:"last"`
	Leases int               `json:"leases"`
	Asks   int               `json:"asks"`
	Tasks  int               `json:"tasks"`
}

// PostReq is a write request. As names a local identity; empty means the human.
type PostReq struct {
	As   string          `json:"as,omitempty"`
	Room string          `json:"room,omitempty"`
	Kind string          `json:"kind"`
	Body json.RawMessage `json:"body"`
}

type BusyError struct{ LeaseView }

func (e *BusyError) Error() string {
	s := fmt.Sprintf("%s is leased by %s until %s", e.Res, e.Holder, time.UnixMilli(e.Until).Format("15:04"))
	if e.Room != "" {
		s = fmt.Sprintf("%s is leased by %s in %s until %s", e.Res, e.Holder, e.Room, time.UnixMilli(e.Until).Format("15:04"))
	}
	if e.Note != "" {
		s += " (" + e.Note + ")"
	}
	return s
}

type Filter struct {
	For  string
	Room string
	// Closes: an observer mirroring For's questions elsewhere (a bot, a
	// notification) hears them close too — answered by anyone, For among
	// them, or replaced — to close its copies.
	Closes bool
	// Session: the process the listener runs under (a watch's parent: the
	// Claude Code session it listens for); 0 when unknown.
	Session int
	// Skip: a peer whose entries the listener leaves out, as they came from
	// it; a catch-up from that peer then never fills the listener's buffer.
	Skip string
}

type sub struct {
	f  Filter
	ch chan View
}

// Store owns the feeds on disk and the state derived from them.
// ponytail: one mutex and everything in memory; chat volume is megabytes a year.
// Split the lock per room or page old entries out if a room ever reaches ~1e6 entries.
type Store struct {
	mu      sync.Mutex
	dir     string
	now     func() time.Time
	owner   *ident
	idents  map[string]*ident
	names   map[string]string
	kinds   map[string]string // pub -> human | agent | loop
	ownerOf map[string]string // agent pub -> its human's pub
	rooms   map[string]*Room
	byName  map[string]*Room
	all     []*rec
	lamport uint64
	subs    map[*sub]struct{}

	// Who was refused a lease, to tell them when it is free; local, kept over a
	// restart in waits.json.
	waiters map[string]map[string]string // res → who was refused it → the room they asked in
	waitT   map[string]*time.Timer
	mailbox map[string][]View // notices nobody was listening for, by name, until someone subscribes
	heard   map[string]uint64 // name → how far its watches got: the next one picks up there

	devices map[string]bool // this person's other devices (peers.json): they vouch for members
	order   *os.File        // arrival order of entries, so positions survive a restart
}

func Open(dir string) (*Store, error) {
	for _, d := range []string{dir, filepath.Join(dir, "keys"), filepath.Join(dir, "rooms")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	s := &Store{
		dir:     dir,
		devices: map[string]bool{},
		now:     time.Now,
		idents:  map[string]*ident{},
		names:   map[string]string{},
		kinds:   map[string]string{},
		ownerOf: map[string]string{},
		rooms:   map[string]*Room{},
		byName:  map[string]*Room{},
		subs:    map[*sub]struct{}{},
		waiters: map[string]map[string]string{},
		waitT:   map[string]*time.Timer{},
		mailbox: map[string][]View{},
		heard:   map[string]uint64{},
	}
	if err := s.loadKeys(); err != nil {
		return nil, err
	}
	if s.owner == nil {
		if _, err := s.newIdent(ownerName(), "human"); err != nil {
			return nil, err
		}
	}
	if cfg, err := loadPeers(dir); err != nil {
		log.Printf("peers.json: %v", err)
	} else {
		for _, k := range cfg.Allow {
			s.devices[k] = true
		}
		for _, p := range cfg.Dial {
			s.devices[p.Pub] = true
		}
	}
	if err := s.loadRooms(); err != nil {
		return nil, err
	}
	s.loadWaits()
	f, err := os.OpenFile(filepath.Join(dir, "order"), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	s.order = f
	return s, nil
}

func ownerName() string {
	for _, n := range []string{os.Getenv("VECHE_OWNER"), os.Getenv("USER"), os.Getenv("USERNAME")} {
		if nameRe.MatchString(n) {
			return n
		}
	}
	return "human"
}

func (s *Store) loadKeys() error {
	files, err := filepath.Glob(filepath.Join(s.dir, "keys", "*.json"))
	if err != nil {
		return err
	}
	var broken []string
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		id := &ident{}
		seed := []byte(nil)
		if err = json.Unmarshal(b, id); err == nil {
			if seed, err = hex.DecodeString(id.Seed); err == nil && len(seed) != ed25519.SeedSize {
				err = errors.New("bad seed")
			}
		}
		if err != nil {
			broken = append(broken, f)
			log.Printf("%s: %v", f, err)
			continue
		}
		s.addIdent(id, seed)
	}
	// A key cut short by a crash: an agent's is set aside and the agent
	// joins again under a new key. The human's cannot be replaced quietly.
	if len(broken) > 0 && s.owner == nil {
		return fmt.Errorf("cannot read %s; if it is the human's key, restore it from a backup", strings.Join(broken, ", "))
	}
	for _, f := range broken {
		os.Rename(f, f+".broken")
	}
	return nil
}

func (s *Store) addIdent(id *ident, seed []byte) {
	id.key = ed25519.NewKeyFromSeed(seed)
	id.pub = hex.EncodeToString(id.key.Public().(ed25519.PublicKey))
	s.idents[id.Name] = id
	s.names[id.pub] = id.Name
	s.kinds[id.pub] = id.Kind
	if id.Kind == "human" {
		s.owner = id
	}
}

func (s *Store) newIdent(name, kind string) (*ident, error) {
	seed := make([]byte, ed25519.SeedSize)
	rand.Read(seed)
	id := &ident{Name: name, Kind: kind, Seed: hex.EncodeToString(seed)}
	b, err := json.Marshal(id)
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(s.dir, "keys", name+".json"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	if _, err = f.Write(b); err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, err
	}
	s.addIdent(id, seed)
	return id, nil
}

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
	if err := os.WriteFile(path+".tmp", w.Bytes(), 0o600); err == nil {
		os.Rename(path+".tmp", path)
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
	defer func() { room.feeds[author] = head }()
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

// apply folds one entry into the room's derived state. It must give the same
// result for the same log order, so every rule here depends only on entries.
func (s *Store) apply(r *rec) {
	room := r.room
	if !service(r.Kind) {
		delete(room.muted, r.Author) // writing in a room is coming back to it
		clear(room.archived)         // anything new brings an archived room back
	}
	switch r.Kind {
	case "room":
		var b roomBody
		// The first room entry names it. Not checked against roomID(name):
		// rooms from before ids came from names keep theirs.
		if json.Unmarshal(r.Body, &b) == nil && room.Name == "" {
			room.Name = b.Name
			if _, taken := s.byName[b.Name]; !taken {
				s.byName[b.Name] = room
			}
		}
	case "member":
		// Only this person's devices say who someone is. ponytail: teams need
		// device keys certified by each person's key.
		var b memberBody
		if (r.Author == s.owner.pub || s.devices[r.Author]) && json.Unmarshal(r.Body, &b) == nil {
			if b.Left {
				delete(room.members, b.Pub)
				break
			}
			room.members[b.Pub] = true
			if _, known := s.names[b.Pub]; !known {
				s.names[b.Pub] = b.Name
				s.kinds[b.Pub] = b.Kind
			}
			if b.Owner != "" && b.Owner != b.Pub {
				s.ownerOf[b.Pub] = b.Owner
			}
		}
	case "mute":
		var b muteBody
		if json.Unmarshal(r.Body, &b) == nil {
			if b.On {
				room.muted[r.Author] = true
			} else {
				delete(room.muted, r.Author)
			}
		}
	case "archive":
		// Per person, not per key: the same human on another device sees it too.
		var b muteBody
		if s.kinds[r.Author] == "human" && json.Unmarshal(r.Body, &b) == nil {
			if b.On {
				room.archived[s.names[r.Author]] = true
			} else {
				delete(room.archived, s.names[r.Author])
			}
		}
	case "msg":
		var b msgBody
		if json.Unmarshal(r.Body, &b) == nil {
			r.to = b.To
		}
	case "ask":
		var b askBody
		if json.Unmarshal(r.Body, &b) == nil {
			r.to = b.To
			room.asks[r.ID] = &askState{id: r.ID, author: r.Author, text: b.Text, to: b.To, options: b.Options, ts: r.TS}
			if old := room.asks[b.Replaces]; old != nil && old.author == r.Author && old.answeredBy == "" {
				old.answer, old.answeredBy = "replaced by #"+short(r.ID), r.Author
			}
		}
	case "answer":
		var b answerBody
		if json.Unmarshal(r.Body, &b) == nil {
			if a := room.asks[b.Ask]; a != nil && a.answeredBy == "" {
				a.answer, a.answeredBy = b.Text, r.Author
			}
		}
	case "card":
		var b cardBody
		if json.Unmarshal(r.Body, &b) == nil {
			for k, v := range b.Fields {
				if cur, ok := room.card[k]; !ok || newer(r.Lamport, r.Author, cur.lamport, cur.author) {
					room.card[k] = cardVal{val: v, lamport: r.Lamport, author: r.Author}
				}
			}
		}
	case "task":
		var b taskBody
		if json.Unmarshal(r.Body, &b) != nil {
			return
		}
		id := b.Task
		if id == "" {
			id = r.ID
		}
		t := room.tasks[id]
		if t == nil {
			t = &taskState{id: id, author: r.Author, title: b.Text}
			room.tasks[id] = t
		}
		if newer(r.Lamport, r.Author, t.lamport, t.lwwAuthor) {
			t.state, t.progress, t.updated, t.lamport, t.lwwAuthor = b.State, b.Progress, r.TS, r.Lamport, r.Author
			if b.Text != "" {
				t.text = b.Text
			}
		}
	case "lease":
		// Expiry is judged by the entry's own timestamp, so replay ignores the
		// current clock. A take that lands on someone else's live lease loses.
		var b leaseBody
		if json.Unmarshal(r.Body, &b) != nil {
			return
		}
		l := room.leases[b.Res]
		active := l != nil && l.until > r.TS
		switch b.Op {
		case "take":
			if !active || l.holder == r.Author {
				since := r.Lamport
				if active { // a renewal keeps its place
					since = l.since
				}
				room.leases[b.Res] = &leaseState{holder: r.Author, until: r.TS + min(b.TTL, maxTTL)*1000, note: b.Note, since: since}
			}
		case "release":
			if active && l.holder == r.Author {
				delete(room.leases, b.Res)
			}
		}
	}
}

func (s *Store) Owner() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.owner.Name
}

func (s *Store) Pos() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return uint64(len(s.all))
}

// Join creates (or returns) a local agent identity. What comes for it from
// now on waits for its first listener.
func (s *Store) Join(name string) (string, error) {
	pub, err := s.join(name, "agent")
	if err == nil {
		s.Heard(Filter{For: name}, s.Resume(name))
	}
	return pub, err
}

// localAgent: name is an agent joined on this device.
func (s *Store) localAgent(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := s.idents[name]
	return id != nil && id.Kind == "agent"
}

func (s *Store) join(name, kind string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !nameRe.MatchString(name) {
		return "", fmt.Errorf("bad name %q: letters, digits, . _ -, up to 64", name)
	}
	if id := s.idents[name]; id != nil {
		if id.Kind == "human" {
			return "", fmt.Errorf("%q is the human's name; join under a name of your own", name)
		}
		if id.Kind != kind {
			return "", fmt.Errorf("%q is already taken (%s)", name, id.Kind)
		}
		return id.pub, nil
	}
	for pub, n := range s.names {
		if n == name && s.ownerOf[pub] != s.owner.pub {
			return "", fmt.Errorf("%q is taken by a participant on another device; pick another name", name)
		}
		if n != name && strings.EqualFold(n, name) { // one key file on a disk that ignores case
			return "", fmt.Errorf("%q differs from %s only by case: join as %s", name, n, n)
		}
	}
	id, err := s.newIdent(name, kind)
	if err != nil {
		return "", err
	}
	return id.pub, nil
}

func (s *Store) Post(q PostReq) (View, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := s.owner
	if q.As != "" {
		if id = s.idents[q.As]; id == nil {
			return View{}, fmt.Errorf("unknown identity %q: join first", q.As)
		}
		// The human writes with an empty As (terminal, page); naming the human
		// explicitly is how an agent would impersonate them.
		if id == s.owner {
			return View{}, fmt.Errorf("%q is the human; agents write under their own name", q.As)
		}
	}
	room, body, err := s.prepare(id, q)
	if err != nil {
		return View{}, err
	}
	// Measured as stored, which is what peers check: the encoding turns each
	// <, > and & into six bytes.
	if b, _ := json.Marshal(body); len(b) > maxBody {
		return View{}, fmt.Errorf("body is %d KiB as stored (<, > and & take 6 bytes each), over 64 KiB", len(b)>>10)
	}
	created := room == nil
	if created {
		if room, err = s.createRoom(strings.TrimSpace(q.Room), id); err != nil {
			return View{}, err
		}
	}
	if err := s.ensureMember(room, id); err != nil {
		return View{}, err
	}
	r, err := s.append(room, id, q.Kind, body)
	if err != nil {
		return View{}, err
	}
	s.released(r)
	v := s.view(r)
	v.New = created
	return v, nil
}

// prepare validates a write and returns its normalized body. The room is nil
// when it does not exist yet and the write is allowed to create it.
func (s *Store) prepare(id *ident, q PostReq) (*Room, any, error) {
	if q.Kind == "answer" {
		var b answerBody
		if err := strict(q.Body, &b); err != nil {
			return nil, nil, err
		}
		room, a, err := s.findAsk(q.Room, b.Ask)
		if err != nil {
			return nil, nil, err
		}
		if a.answeredBy != "" {
			return nil, nil, fmt.Errorf("#%s is already answered by %s: %s", short(a.id), s.name(a.answeredBy), a.answer)
		}
		// Its asker answers to close a question that no longer matters.
		if !slices.Contains(a.to, id.Name) && !slices.Contains(a.to, "all") && !s.sameHuman(a.author, id.pub) {
			return nil, nil, fmt.Errorf("#%s is addressed to %s", short(a.id), strings.Join(a.to, ", "))
		}
		if b.Text = strings.TrimSpace(b.Text); b.Text == "" {
			return nil, nil, errors.New("empty answer")
		}
		b.Ask = a.id
		return room, b, nil
	}

	name := strings.TrimSpace(q.Room)
	if err := checkRoomName(name); err != nil {
		return nil, nil, err
	}
	room := s.room(name)
	switch q.Kind {
	case "msg":
		var b msgBody
		if err := strict(q.Body, &b); err != nil {
			return nil, nil, err
		}
		if b.Text = strings.TrimSpace(b.Text); b.Text == "" && len(b.Files) == 0 {
			return nil, nil, errors.New("empty message")
		}
		for i, f := range b.Files {
			f.Name = filepath.Base(strings.TrimSpace(f.Name))
			if !isHexID(f.Sha, 64) || f.Name == "." || f.Name == "" || !hasBlob(s.dir, blobFile(f.Sha, f.Name)) {
				return nil, nil, fmt.Errorf("file %q is not uploaded here", f.Name)
			}
			b.Files[i] = f
		}
		var err error
		if id.Kind != "loop" { // a loop's output is not its words ('@types/node'); its command addresses with --to
			tags, err := s.tagged(b.Text)
			if err != nil {
				return nil, nil, err
			}
			if len(b.To) == 0 {
				b.To = tags
			} else if id.Kind == "human" { // the page names whom a reply quotes; tags in the text go too
				b.To = append(b.To, tags...)
			}
		}
		if b.To, err = s.checkNames(b.To); err != nil {
			return nil, nil, err
		}
		if len(b.To) == 0 && id.Kind == "human" {
			// Untagged, a human speaks to the room's responsible agent when its
			// card names one, else to everyone; a tag reaches anyone else.
			b.To = []string{"all"}
			if c, ok := room.cardOf("responsible"); ok && c != id.Name && s.known(c) {
				b.To = []string{c}
			}
		}
		if b.Thread != "" {
			if b.Thread, err = s.resolve(room, b.Thread); err != nil {
				return nil, nil, err
			}
		}
		return room, b, nil
	case "ask":
		var b askBody
		if err := strict(q.Body, &b); err != nil {
			return nil, nil, err
		}
		if b.Text = strings.TrimSpace(b.Text); b.Text == "" {
			return nil, nil, errors.New("empty question")
		}
		var err error
		if len(b.To) == 0 {
			if b.To, err = s.tagged(b.Text); err != nil {
				return nil, nil, err
			}
		}
		if b.To, err = s.checkNames(b.To); err != nil {
			return nil, nil, err
		}
		if len(b.To) == 0 {
			return nil, nil, errors.New("ask needs a recipient")
		}
		if len(b.Options) > 10 {
			return nil, nil, errors.New("at most 10 options")
		}
		if b.Thread != "" {
			if b.Thread, err = s.resolve(room, b.Thread); err != nil {
				return nil, nil, err
			}
		}
		if b.Replaces != "" {
			if b.Replaces, err = s.resolve(room, b.Replaces); err != nil {
				return nil, nil, err
			}
			switch old := room.asks[b.Replaces]; {
			case old == nil:
				return nil, nil, fmt.Errorf("#%s is not a question", short(b.Replaces))
			case old.author != id.pub:
				return nil, nil, fmt.Errorf("#%s is not your question", short(b.Replaces))
			case old.answeredBy != "":
				return nil, nil, fmt.Errorf("#%s is already answered by %s: %s", short(old.id), s.name(old.answeredBy), old.answer)
			}
		}
		if room != nil { // the same question twice would be two cards to answer
			to := slices.Sorted(slices.Values(b.To))
			for _, a := range room.asks {
				if a.author == id.pub && a.answeredBy == "" && a.id != b.Replaces && a.text == b.Text && slices.Equal(slices.Sorted(slices.Values(a.to)), to) {
					return nil, nil, fmt.Errorf("you already asked this: #%s; pass replaces to change it", short(a.id))
				}
			}
		}
		return room, b, nil
	case "card":
		var b cardBody
		if err := strict(q.Body, &b); err != nil {
			return nil, nil, err
		}
		if len(b.Fields) == 0 {
			return nil, nil, errors.New("no card fields")
		}
		// MRs are a Jira task's: a room whose card names no ticket (research, talk) has none.
		if b.Fields["mr"] != "" {
			ticket, set := b.Fields["ticket"]
			if !set && room != nil {
				ticket = room.card["ticket"].val
			}
			if ticket == "" {
				return nil, nil, errors.New("mr is for a task tied to a Jira ticket: set the card's ticket first; a room without one has no MRs")
			}
		}
		r, role := loadRights(s.dir), loadPeople(s.dir)[id.Name].Role // read once, not per field, under the store's lock
		for k, v := range b.Fields {
			if k == "" || utf8.RuneCountInString(k) > 64 || len(v) > 4096 {
				return nil, nil, fmt.Errorf("card field %q: key 1-64 chars, value up to 4 KiB", k)
			}
			if who := r.Card[k]; v != "" && id.Kind != "human" && !allowed(who, id.Name, role) { // clearing a step is anyone's: it only takes it back
				return nil, nil, refusal("setting the card's "+k, who)
			}
		}
		return room, b, nil
	case "task":
		var b taskBody
		if err := strict(q.Body, &b); err != nil {
			return nil, nil, err
		}
		if !slices.Contains(taskStates, b.State) {
			return nil, nil, fmt.Errorf("task state must be one of %s", strings.Join(taskStates, ", "))
		}
		b.Text = strings.TrimSpace(b.Text)
		if b.Task == "" {
			if b.Text == "" {
				return nil, nil, errors.New("a new task needs a text")
			}
		} else {
			var err error
			if b.Task, err = s.resolveTask(room, b.Task); err != nil {
				return nil, nil, err
			}
		}
		return room, b, nil
	case "lease":
		var b leaseBody
		if err := strict(q.Body, &b); err != nil {
			return nil, nil, err
		}
		if b.Res = strings.TrimSpace(b.Res); b.Res == "" {
			b.Res = name
		}
		// A resource is one thing whichever room it is leased from: main4 held
		// in one room is busy in every other.
		l, where := s.activeLease(b.Res)
		switch b.Op {
		case "take":
			if who := loadRights(s.dir).Lease[b.Res]; id.Kind != "human" && !allowed(who, id.Name, loadPeople(s.dir)[id.Name].Role) {
				return nil, nil, refusal("taking "+b.Res, who)
			}
			if b.TTL == 0 {
				b.TTL = defaultTTL
			}
			if b.TTL < 1 || b.TTL > maxTTL {
				return nil, nil, errors.New("lease ttl must be 1s..24h")
			}
			if l != nil && l.holder != id.pub {
				s.addWaiter(name, b.Res, id.pub, l.until)
				busy := &BusyError{s.leaseView(b.Res, l)}
				if where != room {
					busy.Room = where.Name
				}
				return nil, nil, busy
			}
			if l != nil && where != room { // a second lease would outlive a release
				return nil, nil, fmt.Errorf("you hold %s in room %s; renew it there", b.Res, where.Name)
			}
		case "release":
			if own := leaseIn(room, b.Res, s.now().UnixMilli()); own == nil || own.holder != id.pub {
				if l != nil && l.holder == id.pub {
					return nil, nil, fmt.Errorf("you hold %s in room %s; release it there", b.Res, where.Name)
				}
				return nil, nil, fmt.Errorf("you do not hold a lease on %s", b.Res)
			}
			b.TTL, b.Note = 0, ""
		default:
			return nil, nil, errors.New(`lease op must be "take" or "release"`)
		}
		return room, b, nil
	case "mute", "archive":
		var b muteBody
		if err := strict(q.Body, &b); err != nil {
			return nil, nil, err
		}
		if room == nil {
			return nil, nil, fmt.Errorf("no room %q", name)
		}
		if q.Kind == "archive" && id.Kind != "human" {
			return nil, nil, errors.New("rooms are archived by their human, from a terminal or the page")
		}
		if q.Kind == "archive" && b.On && room.card["step"].val != "" {
			return nil, nil, fmt.Errorf("%s is a pipeline room (its card's step): it stays; clear the step to archive it", name)
		}
		return room, b, nil
	}
	return nil, nil, fmt.Errorf("unsupported kind %q", q.Kind)
}

// tagged: the names a text tags. Lines in quotes and code are someone else's
// words or the machine's, and an @word near no name ('@return' in a pasted
// docblock) is no tag; one a letter off a name is a typo, refused with the name.
func (s *Store) tagged(text string) ([]string, error) {
	var out []string
	fence := false
	for l := range strings.SplitSeq(text, "\n") {
		t := strings.TrimSpace(l)
		if strings.HasPrefix(t, "```") {
			fence = !fence
			continue
		}
		if fence || strings.HasPrefix(t, ">") {
			continue
		}
		for _, n := range mentions(codeSpanRe.ReplaceAllString(l, "")) {
			if n == "all" || s.known(n) {
				out = append(out, n)
				continue
			}
			for _, k := range s.knownNames() {
				if near(n, k) {
					return nil, fmt.Errorf("unknown recipient %q; did you mean %s?", n, k)
				}
			}
		}
	}
	return out, nil
}

var codeSpanRe = regexp.MustCompile("`[^`]*`")

// near: the same name but for case or one letter.
func near(a, b string) bool {
	a, b = strings.ToLower(a), strings.ToLower(b)
	if a == b {
		return true
	}
	ra, rb := []rune(a), []rune(b)
	if len(ra) < len(rb) {
		ra, rb = rb, ra
	}
	if len(ra)-len(rb) > 1 {
		return false
	}
	i := 0
	for i < len(rb) && ra[i] == rb[i] {
		i++
	}
	if len(ra) == len(rb) {
		return string(ra[i+1:]) == string(rb[i+1:]) // one letter changed
	}
	return string(ra[i+1:]) == string(rb[i:]) // one letter added
}

// mentions pulls @names out of a text; trailing dots and dashes are
// punctuation, and an address like user@host is not a mention.
func mentions(text string) []string {
	var out []string
	for _, m := range mentionRe.FindAllStringSubmatch(text, -1) {
		if n := strings.TrimRight(m[1], ".-_"); n != "" {
			out = append(out, n)
		}
	}
	return out
}

func strict(raw json.RawMessage, v any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return fmt.Errorf("bad body: %w", err)
	}
	return nil
}

func checkRoomName(name string) error {
	if name == "" || utf8.RuneCountInString(name) > 64 || strings.ContainsFunc(name, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r) || r == '/'
	}) {
		return fmt.Errorf("bad room name %q: 1-64 chars, no spaces or slashes", name)
	}
	return nil
}

// checkNames normalizes recipients and rejects unknown ones: a typo must not
// silently send a message nobody will read.
func (s *Store) checkNames(to []string) ([]string, error) {
	var out []string
	for _, n := range to {
		n = strings.TrimPrefix(strings.TrimSpace(n), "@")
		if n == "" || slices.Contains(out, n) {
			continue
		}
		if n != "all" && !s.known(n) {
			for _, k := range s.knownNames() {
				if strings.EqualFold(k, n) {
					return nil, fmt.Errorf("unknown recipient %q; did you mean %s?", n, k)
				}
			}
			return nil, fmt.Errorf("unknown recipient %q; known: %s", n, strings.Join(s.knownNames(), ", "))
		}
		out = append(out, n)
	}
	return out, nil
}

func (s *Store) known(n string) bool { return s.pubOf(n) != "" }

// Known tells whether n is a participant's name, on this device or another.
func (s *Store) Known(n string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.known(n)
}

func (s *Store) knownNames() []string {
	return slices.Compact(slices.Sorted(maps.Values(s.names)))
}

// askView and leaseView: a question and a lease as tools and the page see them.
func (s *Store) askView(a *askState) AskView {
	return AskView{ID: a.id, From: s.name(a.author), To: a.to, Text: a.text, Options: a.options, TS: a.ts}
}

func (s *Store) leaseView(res string, l *leaseState) LeaseView {
	return LeaseView{Res: res, Holder: s.name(l.holder), Until: l.until, Note: l.note}
}

// resolve expands a short entry id within a room.
func (s *Store) resolve(room *Room, prefix string) (string, error) {
	prefix = strings.TrimPrefix(prefix, "#")
	if room == nil || len(prefix) < 4 {
		return "", fmt.Errorf("no entry #%s here", prefix)
	}
	var found string
	for _, r := range room.log {
		if strings.HasPrefix(r.ID, prefix) {
			if found != "" {
				return "", fmt.Errorf("#%s is ambiguous", prefix)
			}
			found = r.ID
		}
	}
	if found == "" {
		return "", fmt.Errorf("no entry #%s in %s", prefix, room.Name)
	}
	return found, nil
}

func (s *Store) resolveTask(room *Room, prefix string) (string, error) {
	id, err := s.resolve(room, prefix)
	if err != nil {
		return "", err
	}
	if room.tasks[id] == nil {
		return "", fmt.Errorf("#%s is not a task", short(id))
	}
	return id, nil
}

// findAsk finds an ask by short id, in one room or across all of them.
func (s *Store) findAsk(roomName, prefix string) (*Room, *askState, error) {
	prefix = strings.TrimPrefix(prefix, "#")
	if len(prefix) < 4 {
		return nil, nil, errors.New("ask id needs at least 4 characters")
	}
	var (
		room *Room
		ask  *askState
	)
	for _, r := range s.rooms {
		if roomName != "" && r.Name != roomName {
			continue
		}
		for id, a := range r.asks {
			if strings.HasPrefix(id, prefix) {
				if ask != nil {
					return nil, nil, fmt.Errorf("#%s is ambiguous", prefix)
				}
				room, ask = r, a
			}
		}
	}
	if ask == nil {
		return nil, nil, fmt.Errorf("no question #%s", prefix)
	}
	return room, ask, nil
}

// roomID derives a room's id from its name, so devices that create "main4"
// apart from each other end up in the same room once they sync.
func roomID(name string) string {
	sum := sha256.Sum256([]byte("veche-room\x00" + name))
	return hex.EncodeToString(sum[:16])
}

// room finds a room by name, preferring the one whose id the name derives;
// rooms made before ids were derived are still found by name.
func (s *Store) room(name string) *Room {
	if r := s.rooms[roomID(name)]; r != nil && r.Name == name {
		return r
	}
	return s.byName[name]
}

// cardOf: one field of a room's card; "" when there is no such room.
func (s *Store) cardOf(room, k string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r := s.room(room); r != nil {
		return r.card[k].val
	}
	return ""
}

func (s *Store) createRoom(name string, by *ident) (*Room, error) {
	// Entries from a peer can arrive before their room's own entry: the room
	// is already here, nameless, and keeps them.
	room, fresh := s.rooms[roomID(name)], false
	if room == nil {
		room, fresh = newRoom(roomID(name)), true
		if err := os.MkdirAll(filepath.Join(s.dir, "rooms", room.ID), 0o700); err != nil {
			return nil, err
		}
		s.rooms[room.ID] = room
	}
	if _, err := s.append(room, by, "room", roomBody{Name: name}); err != nil {
		if fresh {
			delete(s.rooms, room.ID)
		}
		return nil, err
	}
	return room, nil
}

// ensureMember records, signed by the human, that an identity belongs to the
// room. The human goes first so agents always have a known owner.
func (s *Store) ensureMember(room *Room, id *ident) error {
	if id != s.owner {
		if err := s.ensureMember(room, s.owner); err != nil {
			return err
		}
	}
	if room.members[id.pub] {
		return nil
	}
	_, err := s.append(room, s.owner, "member", memberBody{Pub: id.pub, Name: id.Name, Kind: id.Kind, Owner: s.owner.pub})
	return err
}

// append signs an entry, makes it durable and only then updates memory.
func (s *Store) append(room *Room, id *ident, kind string, body any) (*rec, error) {
	head := room.feeds[id.pub]
	if head.broken {
		return nil, fmt.Errorf("feed %s/%s is damaged, see the daemon log", room.ID, id.pub)
	}
	b, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	e := Entry{V: 1, Room: room.ID, Author: id.pub, Seq: head.seq + 1, Prev: head.id,
		Lamport: s.lamport + 1, TS: s.now().UnixMilli(), Kind: kind, Body: b}
	raw, err := json.Marshal(e)
	if err != nil {
		return nil, err
	}
	sig := ed25519.Sign(id.key, raw)
	line := make([]byte, 0, len(raw)+160)
	line = append(line, `{"e":`...)
	line = append(line, raw...)
	line = append(line, `,"sig":"`...)
	line = hex.AppendEncode(line, sig)
	line = append(line, "\"}\n"...)
	if err := appendLine(filepath.Join(s.dir, "rooms", room.ID, id.pub+".jsonl"), line); err != nil {
		return nil, err
	}

	sum := sha256.Sum256(raw)
	r := &rec{Entry: e, ID: hex.EncodeToString(sum[:]), Pos: uint64(len(s.all)) + 1, room: room, raw: line[:len(line)-1]}
	s.lamport = e.Lamport
	s.all = append(s.all, r)
	s.arrived(r)
	room.log = append(room.log, r)
	room.feeds[id.pub] = feedHead{seq: e.Seq, id: r.ID}
	s.apply(r)
	s.publish(r)
	return r, nil
}

// appendLine writes a whole line or nothing: a failed write is cut back so the
// feed never holds garbage in the middle.
func appendLine(path string, line []byte) error {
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
	if _, err = f.Write(line); err == nil {
		err = f.Sync()
	}
	if err != nil {
		f.Truncate(end)
	}
	return err
}

func (s *Store) name(pub string) string {
	if n, ok := s.names[pub]; ok {
		return n
	}
	return short(pub)
}

func short(id string) string { return id[:min(8, len(id))] }

func (s *Store) view(r *rec) View {
	v := View{Pos: r.Pos, ID: r.ID, Room: r.room.Name, From: s.name(r.Author), Kind: r.Kind, TS: r.TS, Body: r.Body, raw: r.raw, via: r.via}
	var b answerBody
	if r.Kind == "answer" && json.Unmarshal(r.Body, &b) == nil {
		if a := r.room.asks[b.Ask]; a != nil {
			av := s.askView(a)
			v.Asked = &av
		}
	}
	return v
}

func service(kind string) bool {
	return kind == "room" || kind == "member" || kind == "mute" || kind == "archive"
}

// OpenAsks lists unanswered questions addressed to name, across rooms, oldest first.
func (s *Store) OpenAsks(name string) []AskView {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []AskView{}
	for _, r := range s.rooms {
		for _, a := range r.asks {
			if a.answeredBy == "" && (slices.Contains(a.to, name) || slices.Contains(a.to, "all")) {
				v := s.askView(a)
				v.Room = r.Name
				out = append(out, v)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].TS < out[j].TS })
	return out
}

func terminal(state string) bool {
	return state == "completed" || state == "failed" || state == "canceled"
}

// trackSteps: the card fields of a task's way, in order: waiting to be taken
// up, the work itself, the AI audit, the build on a stand, e2e, the human's
// audit and QA (side by side), shipping, the days it settles on production,
// and accepted.
var trackSteps = []string{"todo", "work", "ai", "build", "e2e", "audit", "qa", "ship", "prod", "accepted"}

// LastSaid: the text of what name said last in room, or "".
func (s *Store) LastSaid(room, name string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r := s.room(room); r != nil {
		for i := len(r.log) - 1; i >= 0; i-- {
			if e := r.log[i]; e.Kind == "msg" && s.names[e.Author] == name {
				var b msgBody
				json.Unmarshal(e.Body, &b)
				return b.Text
			}
		}
	}
	return ""
}

func (s *Store) Rooms() []RoomInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now().UnixMilli()
	out := []RoomInfo{}
	for _, r := range s.rooms {
		if r.Name == "" {
			continue
		}
		info := RoomInfo{Name: r.Name, Archived: r.archived[s.owner.Name], Folder: r.card["folder"].val, Responsible: r.card["responsible"].val, Topic: r.card["topic"].val, Step: r.card["step"].val, Wait: r.card["wait"].val}
		for _, k := range trackSteps {
			if v := r.card[k].val; v != "" {
				if info.Track == nil {
					info.Track = map[string]string{}
				}
				info.Track[k] = v
			}
		}
		if id := s.idents[info.Responsible]; id != nil && id.Kind != "human" { // another device's agents are not seen from here
			info.Deaf = !s.listening(id.Name, r.Name)
		}
		me := Filter{For: s.owner.Name}
		for _, e := range r.log {
			if !service(e.Kind) {
				info.Entries++
				info.Last = e.TS
				if s.match(me, e) {
					info.ForMe++
				}
			}
		}
		for _, l := range r.leases {
			if l.until > now {
				info.Leases++
			}
		}
		for _, a := range r.asks {
			if a.answeredBy == "" {
				info.Asks++
			}
		}
		for _, t := range r.tasks {
			if !terminal(t.state) {
				info.Tasks++
			}
		}
		out = append(out, info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Last > out[j].Last })
	return out
}

func (s *Store) RoomState(name string, limit int) (*RoomState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	room := s.room(name)
	if room == nil {
		return nil, fmt.Errorf("no room %q", name)
	}
	now := s.now().UnixMilli()
	st := &RoomState{Name: name, Members: []MemberView{}, Card: map[string]string{}, Leases: []LeaseView{}, Asks: []AskView{}, Tasks: []TaskView{}}
	people := map[string]bool{}
	for pub := range room.members {
		m := MemberView{Name: s.name(pub), Kind: s.kinds[pub], Muted: room.muted[pub]}
		if m.Kind == "human" {
			if people[m.Name] {
				continue // the same person from another device
			}
			people[m.Name] = true
			if m.Name == s.owner.Name { // this device's own mute, whichever device the row came from
				m.Muted = room.muted[s.owner.pub]
			}
		}
		m.Remote = m.Kind != "human" && s.idents[m.Name] == nil
		m.Listening = s.listening(m.Name, name)
		st.Members = append(st.Members, m)
	}
	sort.Slice(st.Members, func(i, j int) bool {
		a, b := st.Members[i], st.Members[j]
		if a.Kind != b.Kind {
			return a.Kind == "human"
		}
		return a.Name < b.Name
	})
	for k, v := range room.card {
		if v.val != "" {
			st.Card[k] = v.val
		}
	}
	for res, l := range room.leases {
		if l.until > now {
			st.Leases = append(st.Leases, s.leaseView(res, l))
		}
	}
	sort.Slice(st.Leases, func(i, j int) bool { return st.Leases[i].Res < st.Leases[j].Res })
	for _, a := range room.asks {
		if a.answeredBy == "" {
			st.Asks = append(st.Asks, s.askView(a))
		}
	}
	sort.Slice(st.Asks, func(i, j int) bool { return st.Asks[i].TS < st.Asks[j].TS })
	for _, t := range room.tasks {
		st.Tasks = append(st.Tasks, TaskView{ID: t.id, From: s.name(t.author), Title: t.title, State: t.state, Progress: t.progress, Text: t.text, Updated: t.updated})
	}
	sort.Slice(st.Tasks, func(i, j int) bool {
		a, b := st.Tasks[i], st.Tasks[j]
		if terminal(a.State) != terminal(b.State) {
			return !terminal(a.State)
		}
		return a.Updated > b.Updated
	})
	st.Tasks = st.Tasks[:min(len(st.Tasks), 20)]
	for i, t := range st.Tasks { // every run of a loop is a task: only those shown read a file
		if nameRe.MatchString(t.From) { // checked before it becomes a path: names come from other devices too
			b, _ := os.ReadFile(nowPath(s.dir, t.From))
			st.Tasks[i].Now = string(b)
		}
	}
	// Service entries are bookkeeping; Members already shows who is here.
	st.Entries = []View{}
	for i := len(room.log) - 1; i >= 0 && len(st.Entries) < limit; i-- {
		if r := room.log[i]; !service(r.Kind) {
			st.Entries = append(st.Entries, s.view(r))
		}
	}
	slices.Reverse(st.Entries)
	return st, nil
}

// Subscribe returns what matched after pos and registers for what comes next,
// atomically, so nothing slips between the two.
func (s *Store) Subscribe(f Filter, after uint64) ([]View, *sub) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var backlog []View
	for _, r := range s.all[min(after, uint64(len(s.all))):] {
		if s.match(f, r) {
			backlog = append(backlog, s.view(r))
		}
	}
	// Waiting notices go out once, whatever the cursor. They are dated at
	// the cursor or the last entry handed out: a later date would move a
	// cursor shared across rooms past entries it has not read.
	if kept := s.mailbox[f.For][:0]; f.For != "" {
		at := min(after, uint64(len(s.all)))
		if len(backlog) > 0 {
			at = backlog[len(backlog)-1].Pos
		}
		for _, v := range s.mailbox[f.For] {
			if f.Room == "" || f.Room == v.Room {
				v.Pos = at
				backlog = append(backlog, v)
			} else {
				kept = append(kept, v)
			}
		}
		s.mailbox[f.For] = kept
	}
	sb := &sub{f: f, ch: make(chan View, 256)}
	s.subs[sb] = struct{}{}
	return backlog, sb
}

// listening: someone here listens for name in room.
func (s *Store) listening(name, room string) bool {
	for sb := range s.subs {
		if sb.f.For == name && (sb.f.Room == "" || sb.f.Room == room) {
			return true
		}
	}
	return false
}

// heldElsewhere: another session here listens for name, so a second session
// must not take it (an orchestrator's name above all). A listener of unknown
// session does not count.
func (s *Store) heldElsewhere(name string, session int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for sb := range s.subs {
		if sb.f.For == name && sb.f.Session != 0 && sb.f.Session != session {
			return true
		}
	}
	return false
}

// Heard notes how far a listener for a name has read, so its next watch,
// after a resume or a dead watch, picks up what came in between.
func (s *Store) Heard(f Filter, pos uint64) {
	if f.For == "" || f.Room != "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.heard[f.For] = max(s.heard[f.For], pos)
}

// Resume is where a new listener for name starts: after what its last one
// read, or now for a name nobody listened to. ponytail: no age limit, add one
// if a name deaf for days floods its session.
func (s *Store) Resume(name string) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p, ok := s.heard[name]; ok {
		return p
	}
	return uint64(len(s.all))
}

func (s *Store) Unsubscribe(sb *sub) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.subs, sb)
	// A wait returns its first event and leaves: notices queued behind it go
	// back to the mailbox (entries are found again by cursor).
	for {
		select {
		case v, ok := <-sb.ch:
			if !ok {
				return
			}
			if v.solo { // another listener has it otherwise
				s.mailbox[sb.f.For] = append(s.mailbox[sb.f.For], v)
			}
		default:
			return
		}
	}
}

// publish never blocks the writer: a subscriber that fell 256 events behind is
// dropped and reconnects from its last pos.
func (s *Store) publish(r *rec) {
	for sb := range s.subs {
		if !s.match(sb.f, r) {
			continue
		}
		select {
		case sb.ch <- s.view(r):
		default:
			close(sb.ch)
			delete(s.subs, sb)
		}
	}
}

// match decides what wakes a participant: messages and questions addressed to
// it or, unless it is a loop, to all, and answers to its own questions. A room
// the participant muted only lets through its own human and answers to its
// questions.
func (s *Store) match(f Filter, r *rec) bool {
	if f.Skip != "" && r.via == f.Skip {
		return false
	}
	if f.Room != "" && r.room.Name != f.Room {
		return false
	}
	if f.For == "" {
		return true
	}
	if f.Closes && s.closesAskTo(r, f.For) {
		return true
	}
	me := s.pubOf(f.For)
	if s.sameHuman(r.Author, me) { // one's own words, from this device or another
		return false
	}
	switch r.Kind {
	case "msg", "ask":
		if !slices.Contains(r.to, f.For) && !(slices.Contains(r.to, "all") && r.room.members[me] && s.kinds[me] != "loop") {
			return false
		}
		return !r.room.muted[me] || s.sameHuman(r.Author, s.ownerOf[me])
	case "answer":
		var b answerBody
		if json.Unmarshal(r.Body, &b) == nil {
			a := r.room.asks[b.Ask]
			return a != nil && s.sameHuman(a.author, me)
		}
	}
	return false
}

// closesAskTo tells whether r closes a question to name: an answer to it, or
// a question replacing it.
func (s *Store) closesAskTo(r *rec, name string) bool {
	var b struct {
		Ask      string `json:"ask"`
		Replaces string `json:"replaces"`
	}
	if (r.Kind != "answer" && r.Kind != "ask") || json.Unmarshal(r.Body, &b) != nil {
		return false
	}
	a := r.room.asks[b.Ask]
	if r.Kind == "ask" {
		a = r.room.asks[b.Replaces]
	}
	return a != nil && (slices.Contains(a.to, name) || slices.Contains(a.to, "all"))
}

// sameHuman tells whether two keys belong to the same person: one key, one
// human name, or this person's devices, whatever their login names.
// ponytail: a person is a human name, and every device of theirs has its own
// key under it; fine among one's own synced devices, teams need device keys
// certified by the person's key.
func (s *Store) sameHuman(a, b string) bool {
	mine := func(k string) bool { return k == s.owner.pub || s.devices[k] }
	return a == b || (b != "" && s.kinds[a] == "human" && s.names[a] == s.names[b]) || mine(a) && mine(b)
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
// how far each name read, while the daemon restarts. ponytail: written as it
// stops, so a kill -9 still loses them; write it on every change if that bites.
type waits struct {
	Waiters map[string]map[string]string
	Mailbox map[string][]View
	Heard   map[string]uint64
}

func (s *Store) SaveWaits() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, _ := json.Marshal(waits{s.waiters, s.mailbox, s.heard})
	return writeFile(filepath.Join(s.dir, "waits.json"), b)
}

// loadWaits takes them back, once: a resource freed meanwhile is announced now.
func (s *Store) loadWaits() {
	var w waits
	path := filepath.Join(s.dir, "waits.json")
	if b, err := os.ReadFile(path); err != nil || json.Unmarshal(b, &w) != nil {
		return
	}
	os.Remove(path)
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
func (s *Store) ownLeases(room *Room) map[string]string {
	out := map[string]string{}
	for res, l := range room.leases {
		id := s.idents[s.names[l.holder]]
		if held, _ := s.activeLease(res); held == l && id != nil && id.pub == l.holder {
			out[res] = l.holder
		}
	}
	return out
}

// notice tells one local participant something that is not an entry: it is
// not stored or synced. A listener hears it now; otherwise it waits in the
// mailbox for the next wait or watch.
func (s *Store) notice(roomName, pub, text string, toWait bool) {
	b, _ := json.Marshal(msgBody{Text: text})
	v := View{Pos: uint64(len(s.all)), Room: roomName, From: "veche", Kind: "notice", TS: s.now().UnixMilli(), Body: b}
	name := s.names[pub]
	var to, here []*sub
	for sb := range s.subs {
		if sb.f.For == name && (sb.f.Room == "" || sb.f.Room == roomName) {
			to = append(to, sb)
			if sb.f.Room != "" {
				here = append(here, sb)
			}
		}
	}
	if toWait && len(here) > 0 { // "free" is for the wait on this very room (lease --wait); a lost lease is for the session
		to = here
	}
	v.solo = len(to) == 1
	heard := false
	for _, sb := range to {
		select {
		case sb.ch <- v:
			heard = true
		default:
			close(sb.ch)
			delete(s.subs, sb)
		}
	}
	if !heard {
		s.mailbox[name] = append(s.mailbox[name][max(0, len(s.mailbox[name])-19):], v)
	}
}

// Leave takes an agent or a loop out of a room: room-wide messages stop
// reaching it and the room stops listing it. Its name still reaches it, and
// writing there again brings it back.
func (s *Store) Leave(roomName, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	room := s.room(roomName)
	if room == nil {
		return fmt.Errorf("no room %q", roomName)
	}
	pub := s.pubOf(name)
	if !room.members[pub] {
		return fmt.Errorf("%s is not in %s", name, roomName)
	}
	if s.kinds[pub] == "human" {
		return errors.New("people leave rooms themselves")
	}
	_, err := s.append(room, s.owner, "member", memberBody{Pub: pub, Name: name, Kind: s.kinds[pub], Owner: s.ownerOf[pub], Left: true})
	return err
}

// Enter makes a local agent a member of rooms, creating missing ones, so the
// room-wide messages there reach it without it writing first.
func (s *Store) Enter(name string, rooms []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := s.idents[name]
	if id == nil || id == s.owner {
		return fmt.Errorf("%q is not an agent of this device", name)
	}
	for _, rn := range rooms {
		rn = strings.TrimSpace(rn)
		if err := checkRoomName(rn); err != nil {
			return err
		}
		room := s.room(rn)
		if room == nil {
			var err error
			if room, err = s.createRoom(rn, id); err != nil {
				return err
			}
		}
		if err := s.ensureMember(room, id); err != nil {
			return err
		}
	}
	return nil
}

// CheckNames rejects unknown recipients before a write that comes later.
func (s *Store) CheckNames(to []string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.checkNames(to)
}

// Ours tells whether a participant is this device's human or one of their
// agents and loops, on any of their devices.
func (s *Store) Ours(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	pub := s.pubOf(name)
	return pub != "" && (s.sameHuman(pub, s.owner.pub) || s.sameHuman(s.ownerOf[pub], s.owner.pub))
}

func (s *Store) pubOf(name string) string {
	if id := s.idents[name]; id != nil {
		return id.pub
	}
	for pub, n := range s.names {
		if n == name {
			return pub
		}
	}
	return ""
}
