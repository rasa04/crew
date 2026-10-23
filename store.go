package main

import (
	"bytes"
	"cmp"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/rasa04/crew/internal/platform"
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
	Left  bool   `json:"left,omitempty"`  // the human took them out of the room
	Guest bool   `json:"guest,omitempty"` // another person's, let in by invite: they talk here, the room stays the host's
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
	recs   []*rec // the feed's entries, seq i+1 at i: a peer's tail is a slice, not a walk of the room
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
	from   int64  // when that take was made
	gone   uint64 // lamport of the release that ended it, 0 while not released
	goneAt int64  // and when
}

// end is when a lease ended, or will.
func (l *leaseState) end() int64 {
	if l.gone != 0 {
		return l.goneAt
	}
	return l.until
}

type askState struct {
	id, author, text, answer, answeredBy string
	closedBy                             string // the entry that answered or replaced it: the one the fold keeps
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
	past     map[string][]*leaseState // leases that ended, two days back: another room's take may have landed on one (activeLease)
	lines    map[string][]lineEv      // res → the waits, turns let pass and takes here, a wait's life back: the line is folded from every room's (line)
	asks     map[string]*askState
	tasks    map[string]*taskState
	muted    map[string]bool
	archived map[string]bool  // the keys of the humans who put the room away, until something new happens there
	files    map[string]int64 // blob file → the time of the newest entry naming it
}

// ended keeps a lease that ended, dropping those that ended two days before
// ts: a take still live began within the last one.
func (r *Room) ended(res string, l *leaseState, ts int64) {
	r.past[res] = append(slices.DeleteFunc(r.past[res], func(p *leaseState) bool { return p.until < ts-2*maxTTL*1000 }), l)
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
		past:     map[string][]*leaseState{},
		lines:    map[string][]lineEv{},
		asks:     map[string]*askState{},
		tasks:    map[string]*taskState{},
		muted:    map[string]bool{},
		archived: map[string]bool{},
		files:    map[string]int64{},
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
	Of        string `json:"of,omitempty"`     // the person whose agent this is, when another person's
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
	Moved  int64             `json:"moved,omitempty"`  // when an entry last set a step of the track, ms
	Deaf   bool              `json:"deaf,omitempty"`   // the responsible is an agent of this device nobody listens for
	Muted  bool              `json:"muted,omitempty"`  // this device's human muted it
	Host   string            `json:"host,omitempty"`   // whose room this is, when joined by their invite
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

// BusyError refuses a take: the resource is leased, or it is free but the
// first in line has its turn (no Holder; Until is when the turn ends).
type BusyError struct {
	LeaseView
	Ahead []string // who is in line before the one refused
}

func (e *BusyError) Error() string {
	s := fmt.Sprintf("%s is leased by %s until %s", e.Res, e.Holder, time.UnixMilli(e.Until).Format("15:04"))
	switch {
	case e.Holder == "":
		who := "the next in line" // its turn may have passed to the one refused as it queued
		if len(e.Ahead) > 0 {
			who = e.Ahead[0]
		}
		s = fmt.Sprintf("%s is free, but it is %s's turn until %s", e.Res, who, time.UnixMilli(e.Until).Format("15:04:05"))
	case e.Room != "":
		s = fmt.Sprintf("%s is leased by %s in %s until %s", e.Res, e.Holder, e.Room, time.UnixMilli(e.Until).Format("15:04"))
	}
	if e.Note != "" {
		s += " (" + e.Note + ")"
	}
	if len(e.Ahead) > 0 {
		s += "; in line before you: " + strings.Join(e.Ahead, ", ") + "; you hear when it is your turn"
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
	// Guest: a share link's reader gets bookkeeping (member, mute, archive)
	// as a bare event its page redraws on, not the keys those entries name.
	Guest bool
	// Since: entries older than this (ms) are left out — a share link
	// without the room's history; 0 lets everything through.
	Since int64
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

	told    map[string]told // res → whose turn this device last saw begin
	waitT   map[string]*time.Timer
	mailbox map[string][]View // notices nobody was listening for, by name, until someone subscribes
	heard   map[string]uint64 // name → how far its watches got: the next one picks up there
	heardAt map[string]int64  // name → when a listener last read or left: a cursor older than cursorAge is dropped

	devices map[string]bool   // this person's other devices (peers.json): they vouch for members
	hosts   map[string]string // room id -> the key of the person whose room this device joined by invite
	other   map[string]bool   // keys of other people: guests let into a room, and a host's side
	refold  map[*Room]bool    // rooms where a key became another person's after its entries there were folded
	order   *os.File          // arrival order of entries, so positions survive a restart
	missing map[string]bool   // blob files entries name that are not on this device: a round asks for them
	fsync   func(*os.File) error

	waitsMu   sync.Mutex // one waits.json write at a time
	waitsLast []byte     // what it last wrote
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
		hosts:   map[string]string{},
		other:   map[string]bool{},
		refold:  map[*Room]bool{},
		now:     time.Now,
		fsync:   (*os.File).Sync,
		idents:  map[string]*ident{},
		names:   map[string]string{},
		kinds:   map[string]string{},
		ownerOf: map[string]string{},
		rooms:   map[string]*Room{},
		byName:  map[string]*Room{},
		subs:    map[*sub]struct{}{},
		told:    map[string]told{},
		waitT:   map[string]*time.Timer{},
		mailbox: map[string][]View{},
		heard:   map[string]uint64{},
		missing: map[string]bool{},
		heardAt: map[string]int64{},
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
			if p.Room != "" { // another person's, for one room
				s.hosts[roomID(p.Room)] = p.Pub
				continue
			}
			s.devices[p.Pub] = true
		}
	}
	if err := s.loadRooms(); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, "order"), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	s.order = f
	s.loadWaits() // it may write: a turn let pass
	return s, nil
}

// Close lets go of the files the store keeps open: on Windows an open file
// cannot be removed, and its directory with it.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.order.Close()
}

func ownerName() string {
	for _, n := range []string{platform.Getenv("OWNER"), os.Getenv("USER"), os.Getenv("USERNAME")} {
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

// apply folds one entry into the room's derived state. It must give the same
// result for the same log order, so every rule here depends only on entries.
func (s *Store) apply(r *rec) {
	room := r.room
	for _, f := range blobsOf(r.raw) { // whoever wrote it: a guest's check and a round go by the room's files
		if _, ok := room.files[f]; !ok && !hasBlob(s.dir, f) {
			s.missing[f] = true
		}
		room.files[f] = max(room.files[f], r.TS)
	}
	// Another person's in the room talks there: its card, leases and name stay
	// the host's, however its entries are ordered (refoldGuests).
	if (r.Kind == "card" || r.Kind == "lease" || r.Kind == "wait" || r.Kind == "room") && s.other[r.Author] && !s.hostSide(room, r.Author) {
		return
	}
	if !service(r.Kind) {
		delete(room.muted, r.Author)            // writing in a room is coming back to it
		if r.Kind == "msg" || r.Kind == "ask" { // so for a room put away; others' work there is not, nor an answer, given from anywhere
			for k := range room.archived {
				if s.sameHuman(k, r.Author) {
					delete(room.archived, k)
				}
			}
		}
	}
	switch r.Kind {
	case "room":
		var b roomBody
		// The first room entry names it. Not checked against roomID(name):
		// rooms from before ids came from names keep theirs.
		if json.Unmarshal(r.Body, &b) == nil && room.Name == "" {
			room.Name = b.Name
			// Twins made apart before ids came from names: the lesser id is
			// the name's, whichever came first, here and after a restart.
			if cur, taken := s.byName[b.Name]; !taken || room.ID < cur.ID {
				s.byName[b.Name] = room
			}
		}
	case "member":
		// Only this person's devices say who someone is; in a room joined by
		// invite its host says who is on the other side, never who is on this.
		// ponytail: the host's other devices and their agents stay unnamed on
		// the guest's; teams need device keys certified by each person's key.
		var b memberBody
		if json.Unmarshal(r.Body, &b) != nil {
			break
		}
		host := r.Author == s.hosts[room.ID] && !s.mine(b.Pub) && !s.mine(b.Owner)
		if r.Author == s.owner.pub || s.devices[r.Author] || host {
			if b.Left {
				delete(room.members, b.Pub)
				break
			}
			room.members[b.Pub] = true
			if b.Guest || host {
				if !s.other[b.Pub] && room.feeds[b.Pub].seq > 0 { // what it wrote here may have been judged a stranger's
					s.refold[room] = true
				}
				s.other[b.Pub] = true
			}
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
		if k := s.kinds[r.Author]; k == "agent" || k == "loop" {
			break // an agent's mute from before agents could not mute: it hears what is addressed to it
		}
		if json.Unmarshal(r.Body, &b) == nil {
			if b.On {
				room.muted[r.Author] = true
			} else {
				delete(room.muted, r.Author)
			}
		}
	case "archive":
		// Per person, not per key or login: the same human on another device
		// sees it, and takes it back, too.
		var b muteBody
		if s.kinds[r.Author] == "human" && json.Unmarshal(r.Body, &b) == nil {
			for k := range room.archived {
				if s.sameHuman(k, r.Author) {
					delete(room.archived, k)
				}
			}
			if b.On {
				room.archived[r.Author] = true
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
				old.answer, old.answeredBy, old.closedBy = "replaced by #"+short(r.ID), r.Author, r.ID
			}
		}
	case "answer":
		var b answerBody
		if json.Unmarshal(r.Body, &b) == nil {
			// Another person answers only what was asked of them, or of everyone.
			if a := room.asks[b.Ask]; a != nil && a.answeredBy == "" && (!s.other[r.Author] || slices.Contains(a.to, s.names[r.Author]) || slices.Contains(a.to, "all")) {
				a.answer, a.answeredBy, a.closedBy = b.Text, r.Author, r.ID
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
			room.inLine(b.Res, r, waitBody{}, true) // it has what it waited for, held or lost
			if !active || l.holder == r.Author {
				since, from := r.Lamport, r.TS
				if active { // a renewal keeps its place
					since, from = l.since, l.from
				} else if l != nil {
					room.ended(b.Res, l, r.TS)
				}
				room.leases[b.Res] = &leaseState{holder: r.Author, until: r.TS + min(b.TTL, maxTTL)*1000, note: b.Note, since: since, from: from}
			}
		case "release":
			if active && l.holder == r.Author {
				l.gone, l.goneAt = r.Lamport, r.TS
				room.ended(b.Res, l, r.TS)
				delete(room.leases, b.Res)
			}
		}
	case "wait":
		var b waitBody
		if json.Unmarshal(r.Body, &b) == nil {
			room.inLine(cmp.Or(b.Of, b.Res), r, b, b.Pass != 0)
		}
	}
}

// inLine keeps an entry that moves r's author, or the waiter it passes, in
// the line for res, dropping those older than a wait lasts.
func (room *Room) inLine(res string, r *rec, b waitBody, out bool) {
	q := slices.DeleteFunc(room.lines[res], func(e lineEv) bool { return e.ts < r.TS-waitTTL })
	room.lines[res] = append(q, lineEv{pub: cmp.Or(b.For, r.Author), by: r.Author, lamport: r.Lamport, ts: r.TS, room: room, out: out, pass: b.Pass})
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

// LocalAgents: the names of the agents joined on this device.
func (s *Store) LocalAgents() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for n, id := range s.idents {
		if id.Kind == "agent" {
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return out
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
	if busy := (*BusyError)(nil); errors.As(err, &busy) {
		busy.Ahead = s.queue(id, strings.TrimSpace(q.Room), busy.Res)
	}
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
	if q.Kind == "answer" { // its room is its question's, found by id when none is named
		return s.prepareAnswer(id, q)
	}
	name := strings.TrimSpace(q.Room)
	if err := checkRoomName(name); err != nil {
		return nil, nil, err
	}
	room := s.room(name)
	var b any
	var err error
	switch q.Kind {
	case "msg":
		b, err = s.prepareMsg(id, room, q.Body)
	case "ask":
		b, err = s.prepareAsk(id, room, q.Body)
	case "card":
		b, err = s.prepareCard(id, room, q.Body)
	case "task":
		b, err = s.prepareTask(room, q.Body)
	case "lease":
		b, err = s.prepareLease(id, name, room, q.Body)
	case "mute", "archive":
		b, err = s.prepareMute(id, q.Kind, name, room, q.Body)
	default:
		return nil, nil, fmt.Errorf("unsupported kind %q", q.Kind)
	}
	if err != nil {
		return nil, nil, err
	}
	return room, b, nil
}

func (s *Store) prepareAnswer(id *ident, q PostReq) (*Room, any, error) {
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
	if !s.meant(a.to, id.pub) && !slices.Contains(a.to, "all") && !s.sameHuman(a.author, id.pub) {
		return nil, nil, fmt.Errorf("#%s is addressed to %s", short(a.id), strings.Join(a.to, ", "))
	}
	if b.Text = strings.TrimSpace(b.Text); b.Text == "" {
		return nil, nil, errors.New("empty answer")
	}
	b.Ask = a.id
	return room, b, nil
}

func (s *Store) prepareMsg(id *ident, room *Room, raw json.RawMessage) (any, error) {
	var b msgBody
	if err := strict(raw, &b); err != nil {
		return nil, err
	}
	if b.Text = strings.TrimSpace(b.Text); b.Text == "" && len(b.Files) == 0 {
		return nil, errors.New("empty message")
	}
	for i, f := range b.Files {
		f.Name = filepath.Base(strings.TrimSpace(f.Name))
		if !isHexID(f.Sha, 64) || f.Name == "." || f.Name == "" || !hasBlob(s.dir, blobFile(f.Sha, f.Name)) {
			return nil, fmt.Errorf("file %q is not uploaded here", f.Name)
		}
		b.Files[i] = f
	}
	var err error
	if id.Kind != "loop" { // a loop's output is not its words ('@types/node'); its command addresses with --to
		tags, err := s.tagged(b.Text)
		if err != nil {
			return nil, err
		}
		if len(b.To) == 0 {
			b.To = tags
		} else if id.Kind == "human" { // the page names whom a reply quotes; tags in the text go too
			b.To = append(b.To, tags...)
		}
	}
	if b.To, err = s.checkNames(b.To); err != nil {
		return nil, err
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
			return nil, err
		}
	}
	return b, nil
}

func (s *Store) prepareAsk(id *ident, room *Room, raw json.RawMessage) (any, error) {
	var b askBody
	if err := strict(raw, &b); err != nil {
		return nil, err
	}
	if b.Text = strings.TrimSpace(b.Text); b.Text == "" {
		return nil, errors.New("empty question")
	}
	var err error
	if len(b.To) == 0 {
		if b.To, err = s.tagged(b.Text); err != nil {
			return nil, err
		}
	}
	if b.To, err = s.checkNames(b.To); err != nil {
		return nil, err
	}
	if len(b.To) == 0 {
		return nil, errors.New("ask needs a recipient")
	}
	if len(b.Options) > 10 {
		return nil, errors.New("at most 10 options")
	}
	if b.Thread != "" {
		if b.Thread, err = s.resolve(room, b.Thread); err != nil {
			return nil, err
		}
	}
	if b.Replaces != "" {
		if b.Replaces, err = s.resolve(room, b.Replaces); err != nil {
			return nil, err
		}
		switch old := room.asks[b.Replaces]; {
		case old == nil:
			return nil, fmt.Errorf("#%s is not a question", short(b.Replaces))
		case old.author != id.pub:
			return nil, fmt.Errorf("#%s is not your question", short(b.Replaces))
		case old.answeredBy != "":
			return nil, fmt.Errorf("#%s is already answered by %s: %s", short(old.id), s.name(old.answeredBy), old.answer)
		}
	}
	if room != nil { // the same question twice would be two cards to answer
		to := slices.Sorted(slices.Values(b.To))
		for _, a := range room.asks {
			if a.author == id.pub && a.answeredBy == "" && a.id != b.Replaces && a.text == b.Text && slices.Equal(slices.Sorted(slices.Values(a.to)), to) {
				return nil, fmt.Errorf("you already asked this: #%s; pass replaces to change it", short(a.id))
			}
		}
	}
	return b, nil
}

func (s *Store) prepareCard(id *ident, room *Room, raw json.RawMessage) (any, error) {
	var b cardBody
	if err := strict(raw, &b); err != nil {
		return nil, err
	}
	if len(b.Fields) == 0 {
		return nil, errors.New("no card fields")
	}
	// MRs are a Jira task's: a room whose card names no ticket (research, talk) has none.
	if b.Fields["mr"] != "" {
		ticket, set := b.Fields["ticket"]
		if !set && room != nil {
			ticket = room.card["ticket"].val
		}
		if ticket == "" {
			return nil, errors.New("mr is for a task tied to a Jira ticket: set the card's ticket first; a room without one has no MRs")
		}
	}
	r, role := loadRights(s.dir), loadPeople(s.dir)[id.Name].Role // read once, not per field, under the store's lock
	for k, v := range b.Fields {
		if k == "" || utf8.RuneCountInString(k) > 64 || len(v) > 4096 {
			return nil, fmt.Errorf("card field %q: key 1-64 chars, value up to 4 KiB", k)
		}
		if who := r.Card[k]; v != "" && id.Kind != "human" && !allowed(who, id.Name, role) { // clearing a step is anyone's: it only takes it back
			return nil, refusal("setting the card's "+k, who)
		}
	}
	return b, nil
}

func (s *Store) prepareTask(room *Room, raw json.RawMessage) (any, error) {
	var b taskBody
	if err := strict(raw, &b); err != nil {
		return nil, err
	}
	if !slices.Contains(taskStates, b.State) {
		return nil, fmt.Errorf("task state must be one of %s", strings.Join(taskStates, ", "))
	}
	b.Text = strings.TrimSpace(b.Text)
	if b.Task == "" {
		if b.Text == "" {
			return nil, errors.New("a new task needs a text")
		}
	} else {
		var err error
		if b.Task, err = s.resolveTask(room, b.Task); err != nil {
			return nil, err
		}
	}
	return b, nil
}

// prepareLease: name is the room the lease is written to, room nil until it exists.
func (s *Store) prepareLease(id *ident, name string, room *Room, raw json.RawMessage) (any, error) {
	var b leaseBody
	if err := strict(raw, &b); err != nil {
		return nil, err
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
			return nil, refusal("taking "+b.Res, who)
		}
		if b.TTL == 0 {
			b.TTL = defaultTTL
		}
		if b.TTL < 1 || b.TTL > maxTTL {
			return nil, errors.New("lease ttl must be 1s..24h")
		}
		if l != nil && l.holder != id.pub { // Post puts it in line
			busy := &BusyError{LeaseView: s.leaseView(b.Res, l)}
			if where != room {
				busy.Room = where.Name
			}
			return nil, busy
		}
		// Free, but the first in line has its turn: the rest wait theirs. The
		// human may take it any time.
		if t := s.turnOf(b.Res); l == nil && id.Kind != "human" && t.head < len(t.line) && t.line[t.head].pub != id.pub {
			return nil, &BusyError{LeaseView: LeaseView{Res: b.Res, Until: t.end}}
		}
		if l != nil && where != room { // a second lease would outlive a release
			return nil, fmt.Errorf("you hold %s in room %s; renew it there", b.Res, where.Name)
		}
	case "release":
		if own := leaseIn(room, b.Res, s.now().UnixMilli()); own == nil || own.holder != id.pub {
			if l != nil && l.holder == id.pub {
				return nil, fmt.Errorf("you hold %s in room %s; release it there", b.Res, where.Name)
			}
			return nil, fmt.Errorf("you do not hold a lease on %s", b.Res)
		}
		b.TTL, b.Note = 0, ""
	default:
		return nil, errors.New(`lease op must be "take" or "release"`)
	}
	return b, nil
}

// prepareMute checks both mute and archive: kind tells which.
func (s *Store) prepareMute(id *ident, kind, name string, room *Room, raw json.RawMessage) (any, error) {
	var b muteBody
	if err := strict(raw, &b); err != nil {
		return nil, err
	}
	if room == nil {
		return nil, fmt.Errorf("no room %q", name)
	}
	if id.Kind != "human" { // an agent is woken by what is addressed to it: no room is too loud for it
		if kind == "archive" {
			return nil, errors.New("rooms are archived by their human, from a terminal or the page")
		}
		return nil, errors.New("rooms are muted by their human: an agent is woken only by what is addressed to it")
	}
	if kind == "archive" && b.On && room.card["step"].val != "" {
		return nil, fmt.Errorf("%s is a pipeline room (its card's step): it stays; clear the step to archive it", name)
	}
	return b, nil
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

// wrote: whether name has said or done anything in a room: a room its join
// created is bookkeeping, not work.
func (s *Store) wrote(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	pub := s.pubOf(name)
	return pub != "" && slices.ContainsFunc(s.all, func(r *rec) bool { return r.Author == pub && !service(r.Kind) })
}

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
	sum := sha256.Sum256(raw)
	r, err := s.commit(room, e, hex.EncodeToString(sum[:]), line, "", true)
	if err != nil {
		return nil, err
	}
	room.log = append(room.log, r) // the newest of all: it goes last and applies at once
	s.apply(r)
	s.refoldGuests()
	s.publish(r)
	return r, nil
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
	return kind == "room" || kind == "member" || kind == "mute" || kind == "archive" || kind == "wait"
}

// OpenAsks lists unanswered questions addressed to name, across rooms, oldest first.
func (s *Store) OpenAsks(name string) []AskView {
	s.mu.Lock()
	defer s.mu.Unlock()
	out, me := []AskView{}, s.pubOf(name)
	for _, r := range s.rooms {
		for _, a := range r.asks {
			if a.answeredBy == "" && (slices.Contains(a.to, name) || s.meant(a.to, me) || slices.Contains(a.to, "all")) {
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

// setsTrack: whether a card entry's body sets a step of the track.
func setsTrack(body []byte) bool {
	var b cardBody
	return json.Unmarshal(body, &b) == nil && slices.ContainsFunc(trackSteps, func(k string) bool { _, ok := b.Fields[k]; return ok })
}

// LastSaid: the text of what name said last in room that ok takes, or "".
func (s *Store) LastSaid(room, name string, ok func(string) bool) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r := s.room(room); r != nil {
		for i := len(r.log) - 1; i >= 0; i-- {
			if e := r.log[i]; e.Kind == "msg" && s.names[e.Author] == name {
				var b msgBody
				if json.Unmarshal(e.Body, &b) == nil && ok(b.Text) {
					return b.Text
				}
			}
		}
	}
	return ""
}

func (s *Store) Rooms() []RoomInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []RoomInfo{}
	for _, r := range s.rooms {
		if r.Name == "" {
			continue
		}
		waits := slices.ContainsFunc(slices.Collect(maps.Values(r.asks)), func(a *askState) bool { // a question to the person brings the room back while it waits
			return a.answeredBy == "" && (s.meant(a.to, s.owner.pub) || slices.Contains(a.to, "all"))
		})
		info := RoomInfo{Name: r.Name, Archived: !waits && slices.ContainsFunc(slices.Collect(maps.Keys(r.archived)), func(k string) bool { return s.sameHuman(k, s.owner.pub) }), Folder: r.card["folder"].val, Responsible: r.card["responsible"].val, Topic: r.card["topic"].val, Step: r.card["step"].val, Wait: r.card["wait"].val}
		for _, k := range trackSteps {
			if v := r.card[k].val; v != "" {
				if info.Track == nil {
					info.Track = map[string]string{}
				}
				info.Track[k] = v
			}
		}
		info.Muted = r.muted[s.owner.pub]
		if h := s.hosts[r.ID]; h != "" {
			info.Host = s.names[h]
		}
		if id := s.idents[info.Responsible]; id != nil && id.Kind != "human" { // another device's agents are not seen from here
			info.Deaf = !s.listening(id.Name, r.Name)
		}
		me := Filter{For: s.owner.Name}
		for _, e := range r.log {
			if e.Kind == "card" && info.Track != nil && e.TS > info.Moved && setsTrack(e.Body) {
				info.Moved = e.TS
			}
			if !service(e.Kind) {
				info.Entries++
				info.Last = e.TS
				if s.match(me, e) {
					info.ForMe++
				}
			}
		}
		for res, l := range r.leases {
			if held, _ := s.activeLease(res); held == l {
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
		if m.Remote && s.other[pub] {
			m.Of = s.names[s.ownerOf[pub]]
		}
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
		if held, _ := s.activeLease(res); held == l { // a lost one is no lease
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
// session does not count, nor one of session 1: Git Bash on Windows gives a
// native parent's $PPID as 1, whichever session it is.
func (s *Store) heldElsewhere(name string, session int) bool {
	if session <= 1 {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for sb := range s.subs {
		if sb.f.For == name && sb.f.Session > 1 && sb.f.Session != session {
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
	end := uint64(len(s.all)) // a cursor past the end, given or kept, would skip what comes next
	s.heard[f.For] = max(min(s.heard[f.For], end), min(pos, end))
	s.heardAt[f.For] = s.now().UnixMilli()
}

// cursorAge: a name nobody listened to for longer starts from now. A month
// away is past a vacation; a backlog older than that would wake its session
// on stale news, which stays in the rooms to read.
const cursorAge = 30 * 24 * time.Hour

// Resume is where a new listener for name starts: after what its last one
// read, or now for a name nobody listened to, or nobody for cursorAge: what
// came for it before now is then not replayed. Such cursors are dropped here.
func (s *Store) Resume(name string) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	for n, at := range s.heardAt {
		if s.now().Sub(time.UnixMilli(at)) > cursorAge {
			delete(s.heard, n)
			delete(s.heardAt, n)
		}
	}
	if p, ok := s.heard[name]; ok {
		return min(p, uint64(len(s.all))) // one kept past the end (waits.json from before Heard stopped there)
	}
	return uint64(len(s.all))
}

func (s *Store) Unsubscribe(sb *sub) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.subs, sb)
	if _, ok := s.heard[sb.f.For]; ok && sb.f.Room == "" { // it listened until now
		s.heardAt[sb.f.For] = s.now().UnixMilli()
	}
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
	if f.Skip != "" && r.via == f.Skip || r.TS < f.Since {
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
	if s.hosts[r.room.ID] != "" && !r.room.members[me] { // another person's room reaches only who was let in
		return false
	}
	switch r.Kind {
	case "msg", "ask":
		if !slices.Contains(r.to, f.For) && !s.meant(r.to, me) && !(slices.Contains(r.to, "all") && r.room.members[me] && s.kinds[me] != "loop") {
			return false
		}
		return !r.room.muted[me] || s.sameHuman(r.Author, s.ownerOf[me])
	case "answer":
		var b answerBody
		if json.Unmarshal(r.Body, &b) == nil {
			a := r.room.asks[b.Ask]
			return a != nil && s.sameHuman(a.author, me) && a.closedBy == r.ID // an answer the fold dropped wakes no one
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
	return a != nil && (slices.Contains(a.to, name) || s.meant(a.to, s.pubOf(name)) || slices.Contains(a.to, "all"))
}

// sameHuman tells whether two keys belong to the same person: one key, one
// human name, or this person's devices, whatever their login names.
// ponytail: a person is a human name, and every device of theirs has its own
// key under it; fine among one's own synced devices, teams need device keys
// certified by the person's key.
func (s *Store) sameHuman(a, b string) bool {
	mine := func(k string) bool { return k == s.owner.pub || s.devices[k] }
	return a == b || (b != "" && s.kinds[a] == "human" && s.names[a] == s.names[b] && !s.other[a] && !s.other[b]) || mine(a) && mine(b)
}

// samePerson: two keys, a device's or an agent's, of the same human.
func (s *Store) samePerson(a, b string) bool {
	return s.sameHuman(cmp.Or(s.ownerOf[a], a), cmp.Or(s.ownerOf[b], b))
}

// mine: a key of this person, a device's or an agent's of theirs.
func (s *Store) mine(k string) bool {
	if k == "" {
		return false
	}
	for _, id := range s.idents {
		if id.pub == k {
			return true
		}
	}
	o := cmp.Or(s.ownerOf[k], k)
	return o == s.owner.pub || s.devices[o]
}

// refoldGuests folds again the rooms where a key became another person's after
// its entries there were folded: one it dated before its admission counts as
// another person's, the same after a restart and on every device.
func (s *Store) refoldGuests() {
	for room := range s.refold {
		s.rebuild(room)
	}
	clear(s.refold)
}

// hostSide: the key is the invite's host's in a room this device joined by one.
func (s *Store) hostSide(room *Room, k string) bool {
	h := s.hosts[room.ID]
	return h != "" && (k == h || s.ownerOf[k] == h)
}

// PersonNames: the human's names on all their devices, each device's login.
func (s *Store) PersonNames() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for pub, n := range s.names {
		// As meant reads a name: by the key pubOf gives it (a local agent's first).
		if s.kinds[pub] == "human" && s.sameHuman(s.pubOf(n), s.owner.pub) && !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return out
}

// meant: whether recipients to name pub's participant, under whatever name:
// a person is one under each device's login.
func (s *Store) meant(to []string, pub string) bool {
	return pub != "" && slices.ContainsFunc(to, func(n string) bool { // "all" is no one's name: pubOf would walk every name for it
		p := ""
		if n != "all" {
			p = s.pubOf(n)
		}
		return p != "" && s.sameHuman(p, pub)
	})
}

// notice tells one local participant something that is not an entry: it is
// not stored or synced. A listener hears it now; otherwise it waits in the
// mailbox for the next wait or watch.
func (s *Store) notice(roomName, pub, text string, toWait bool) {
	b, _ := json.Marshal(msgBody{Text: text})
	v := View{Pos: uint64(len(s.all)), Room: roomName, From: "crew", Kind: "notice", TS: s.now().UnixMilli(), Body: b}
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

// Admit lets another person's human and one agent of theirs into a room by
// invite: the host vouches for both as guests, so its devices know them and
// what they may do there. Their names must be new here: names are how
// messages find their readers.
func (s *Store) Admit(roomName, human, humanPub, agent, agentPub string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	room := s.room(roomName)
	if room == nil {
		return fmt.Errorf("no room %q", roomName)
	}
	if room.ID != roomID(roomName) { // the guest's Crew finds the room by its name
		return fmt.Errorf("%s is older than invites: start a new room for them", roomName)
	}
	them := []memberBody{{Pub: humanPub, Name: human, Kind: "human", Guest: true}, {Pub: agentPub, Name: agent, Kind: "agent", Owner: humanPub, Guest: true}}
	for _, m := range them {
		switch p := s.pubOf(m.Name); {
		case !nameRe.MatchString(m.Name) || !isHexID(m.Pub, 64) || humanPub == agentPub:
			return errors.New("bad name or key")
		case s.mine(m.Pub):
			return errors.New("that is a key of yours: invites are for other people")
		case p != "" && p != m.Pub:
			return fmt.Errorf("the name %q is taken in this room's Crew; join with an agent of another name", m.Name)
		}
	}
	if err := s.ensureMember(room, s.owner); err != nil {
		return err
	}
	for _, m := range them {
		if _, err := s.append(room, s.owner, "member", m); err != nil {
			return err
		}
	}
	return nil
}

// Hosted tells whether a room is another person's, joined by their invite.
func (s *Store) Hosted(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hosts[roomID(name)] != ""
}

// Host records that a room is another person's, joined by their invite: what
// their key says there of who is on their side counts.
func (s *Store) Host(roomName, pub string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hosts[roomID(roomName)] = pub
	if room := s.rooms[roomID(roomName)]; room != nil {
		s.rebuild(room)
	}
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

func (s *Store) PubOf(name string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pubOf(name)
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
