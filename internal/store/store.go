// Package store is this device's Crew: the feeds on disk, each author's
// signed entries per room, and what they fold into (rooms, cards, leases and
// their lines, questions, tasks); writes checked and signed, entries from
// peers taken in, and who hears what as it comes.
package store

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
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
	"unicode/utf8"

	"github.com/rasa04/crew/internal/blob"
	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/journal"
	"github.com/rasa04/crew/internal/platform"
)

// keyFile is an identity of this device as keys/<name>.json keeps it.
type keyFile struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
	Seed string `json:"seed"`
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
	Raw   []byte          `json:"-"`               // the stored line, for a peer: never in what clients and waits.json get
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
	Now      string `json:"now,omitempty"` // a watching loop's: where what it watches stands, as the daemon adds it (withNow)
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

// Sub is a subscription: what matches its filter comes on C, which closes
// when the subscriber falls too far behind.
type Sub struct {
	C  <-chan View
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
	keys    map[string]ed25519.PrivateKey // pub -> the key of an identity of this device
	fold    *fold.Fold
	all     []*fold.Rec
	lamport uint64
	subs    map[*Sub]struct{}

	told    map[string]told // res → whose turn this device last saw begin
	waitT   map[string]*time.Timer
	mailbox map[string][]View // notices nobody was listening for, by name, until someone subscribes
	heard   map[string]uint64 // name → how far its watches got: the next one picks up there
	heardAt map[string]int64  // name → when a listener last read or left: a cursor older than cursorAge is dropped

	order *os.File // arrival order of entries, so positions survive a restart
	fsync func(*os.File) error

	waitsMu   sync.Mutex // one waits.json write at a time
	waitsLast []byte     // what it last wrote
}

// Trust is what this device knows of other keys (peers.json): this person's
// other devices, which vouch for members, and by room name the person whose
// room this device joined by invite.
type Trust struct {
	Devices []string
	Hosts   map[string]string
}

// Open takes up the store in dir: its keys, feeds, their arrival order and
// what waits.json kept.
func Open(dir string, t Trust) (*Store, error) {
	for _, d := range []string{dir, filepath.Join(dir, "keys"), filepath.Join(dir, "rooms")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	s := &Store{
		dir:     dir,
		now:     time.Now,
		fsync:   (*os.File).Sync,
		keys:    map[string]ed25519.PrivateKey{},
		fold:    fold.New(dir),
		subs:    map[*Sub]struct{}{},
		told:    map[string]told{},
		waitT:   map[string]*time.Timer{},
		mailbox: map[string][]View{},
		heard:   map[string]uint64{},
		heardAt: map[string]int64{},
	}
	if err := s.loadKeys(); err != nil {
		return nil, err
	}
	if s.fold.Owner == nil {
		if _, err := s.newIdent(ownerName(), "human"); err != nil {
			return nil, err
		}
	}
	for _, k := range t.Devices {
		s.fold.Devices[k] = true
	}
	for room, pub := range t.Hosts {
		s.fold.Hosts[journal.RoomID(room)] = pub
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
		if fold.NameRe.MatchString(n) {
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
		id := &keyFile{}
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
	if len(broken) > 0 && s.fold.Owner == nil {
		return fmt.Errorf("cannot read %s; if it is the human's key, restore it from a backup", strings.Join(broken, ", "))
	}
	for _, f := range broken {
		os.Rename(f, f+".broken")
	}
	return nil
}

func (s *Store) addIdent(f *keyFile, seed []byte) *fold.Ident {
	key := ed25519.NewKeyFromSeed(seed)
	id := &fold.Ident{Name: f.Name, Kind: f.Kind, Pub: hex.EncodeToString(key.Public().(ed25519.PublicKey))}
	s.keys[id.Pub] = key
	s.fold.Idents[id.Name] = id
	s.fold.Names[id.Pub] = id.Name
	s.fold.Kinds[id.Pub] = id.Kind
	if id.Kind == "human" {
		s.fold.Owner = id
	}
	return id
}

func (s *Store) newIdent(name, kind string) (*fold.Ident, error) {
	seed := make([]byte, ed25519.SeedSize)
	rand.Read(seed)
	id := &keyFile{Name: name, Kind: kind, Seed: hex.EncodeToString(seed)}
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
	return s.addIdent(id, seed), nil
}

func (s *Store) Owner() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fold.Owner.Name
}

// OwnerKey: the human's key, which is this device's identity to peers.
func (s *Store) OwnerKey() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fold.Owner.Pub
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

// JoinLoop creates (or returns) a loop's identity, as Join an agent's.
func (s *Store) JoinLoop(name string) (string, error) { return s.join(name, "loop") }

// LocalAgent: name is an agent joined on this device.
func (s *Store) LocalAgent(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := s.fold.Idents[name]
	return id != nil && id.Kind == "agent"
}

// LocalAgents: the names of the agents joined on this device.
func (s *Store) LocalAgents() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for n, id := range s.fold.Idents {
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
	if !fold.NameRe.MatchString(name) {
		return "", fmt.Errorf("bad name %q: letters, digits, . _ -, up to 64", name)
	}
	if id := s.fold.Idents[name]; id != nil {
		if id.Kind == "human" {
			return "", fmt.Errorf("%q is the human's name; join under a name of your own", name)
		}
		if id.Kind != kind {
			return "", fmt.Errorf("%q is already taken (%s)", name, id.Kind)
		}
		return id.Pub, nil
	}
	for pub, n := range s.fold.Names {
		if n == name && s.fold.OwnerOf[pub] != s.fold.Owner.Pub {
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
	return id.Pub, nil
}

func (s *Store) Post(q PostReq) (View, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := s.fold.Owner
	if q.As != "" {
		if id = s.fold.Idents[q.As]; id == nil {
			return View{}, fmt.Errorf("unknown identity %q: join first", q.As)
		}
		// The human writes with an empty As (terminal, page); naming the human
		// explicitly is how an agent would impersonate them.
		if id == s.fold.Owner {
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
	if b, _ := json.Marshal(body); len(b) > journal.MaxBody {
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
func (s *Store) prepare(id *fold.Ident, q PostReq) (*fold.Room, any, error) {
	if q.Kind == "answer" { // its room is its question's, found by id when none is named
		return s.prepareAnswer(id, q)
	}
	name := strings.TrimSpace(q.Room)
	if err := fold.CheckName(name); err != nil {
		return nil, nil, err
	}
	room := s.fold.Room(name)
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

func (s *Store) prepareAnswer(id *fold.Ident, q PostReq) (*fold.Room, any, error) {
	var b fold.AnswerBody
	if err := strict(q.Body, &b); err != nil {
		return nil, nil, err
	}
	room, a, err := s.findAsk(q.Room, b.Ask)
	if err != nil {
		return nil, nil, err
	}
	if a.AnsweredBy != "" {
		return nil, nil, fmt.Errorf("#%s is already answered by %s: %s", journal.Short(a.ID), s.fold.Name(a.AnsweredBy), a.Answer)
	}
	// Its asker answers to close a question that no longer matters.
	if !s.fold.Meant(a.To, id.Pub) && !slices.Contains(a.To, "all") && !s.fold.SameHuman(a.Author, id.Pub) {
		return nil, nil, fmt.Errorf("#%s is addressed to %s", journal.Short(a.ID), strings.Join(a.To, ", "))
	}
	if b.Text = strings.TrimSpace(b.Text); b.Text == "" {
		return nil, nil, errors.New("empty answer")
	}
	b.Ask = a.ID
	return room, b, nil
}

func (s *Store) prepareMsg(id *fold.Ident, room *fold.Room, raw json.RawMessage) (any, error) {
	var b fold.MsgBody
	if err := strict(raw, &b); err != nil {
		return nil, err
	}
	if b.Text = strings.TrimSpace(b.Text); b.Text == "" && len(b.Files) == 0 {
		return nil, errors.New("empty message")
	}
	for i, f := range b.Files {
		f.Name = filepath.Base(strings.TrimSpace(f.Name))
		if !journal.IsHexID(f.Sha, 64) || f.Name == "." || f.Name == "" || !blob.Has(s.dir, blob.File(f.Sha, f.Name)) {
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
		if c, ok := room.CardOf("responsible"); ok && c != id.Name && s.fold.Known(c) {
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

func (s *Store) prepareAsk(id *fold.Ident, room *fold.Room, raw json.RawMessage) (any, error) {
	var b fold.AskBody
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
		switch old := room.Asks[b.Replaces]; {
		case old == nil:
			return nil, fmt.Errorf("#%s is not a question", journal.Short(b.Replaces))
		case old.Author != id.Pub:
			return nil, fmt.Errorf("#%s is not your question", journal.Short(b.Replaces))
		case old.AnsweredBy != "":
			return nil, fmt.Errorf("#%s is already answered by %s: %s", journal.Short(old.ID), s.fold.Name(old.AnsweredBy), old.Answer)
		}
	}
	if room != nil { // the same question twice would be two cards to answer
		to := slices.Sorted(slices.Values(b.To))
		for _, a := range room.Asks {
			if a.Author == id.Pub && a.AnsweredBy == "" && a.ID != b.Replaces && a.Text == b.Text && slices.Equal(slices.Sorted(slices.Values(a.To)), to) {
				return nil, fmt.Errorf("you already asked this: #%s; pass replaces to change it", journal.Short(a.ID))
			}
		}
	}
	return b, nil
}

func (s *Store) prepareCard(id *fold.Ident, room *fold.Room, raw json.RawMessage) (any, error) {
	var b fold.CardBody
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
			ticket = room.Card["ticket"].Val
		}
		if ticket == "" {
			return nil, errors.New("mr is for a task tied to a Jira ticket: set the card's ticket first; a room without one has no MRs")
		}
	}
	r, role := fold.LoadRights(s.dir), fold.LoadPeople(s.dir)[id.Name].Role // read once, not per field, under the store's lock
	for k, v := range b.Fields {
		if k == "" || utf8.RuneCountInString(k) > 64 || len(v) > 4096 {
			return nil, fmt.Errorf("card field %q: key 1-64 chars, value up to 4 KiB", k)
		}
		if who := r.Card[k]; v != "" && id.Kind != "human" && !fold.Allowed(who, id.Name, role) { // clearing a step is anyone's: it only takes it back
			return nil, fold.Refusal("setting the card's "+k, who)
		}
	}
	return b, nil
}

func (s *Store) prepareTask(room *fold.Room, raw json.RawMessage) (any, error) {
	var b fold.TaskBody
	if err := strict(raw, &b); err != nil {
		return nil, err
	}
	if !slices.Contains(fold.TaskStates, b.State) {
		return nil, fmt.Errorf("task state must be one of %s", strings.Join(fold.TaskStates, ", "))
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
func (s *Store) prepareLease(id *fold.Ident, name string, room *fold.Room, raw json.RawMessage) (any, error) {
	var b fold.LeaseBody
	if err := strict(raw, &b); err != nil {
		return nil, err
	}
	if b.Res = strings.TrimSpace(b.Res); b.Res == "" {
		b.Res = name
	}
	// A resource is one thing whichever room it is leased from: main4 held
	// in one room is busy in every other.
	l, where := s.fold.ActiveLease(b.Res, s.now().UnixMilli())
	switch b.Op {
	case "take":
		if who := fold.LoadRights(s.dir).Lease[b.Res]; id.Kind != "human" && !fold.Allowed(who, id.Name, fold.LoadPeople(s.dir)[id.Name].Role) {
			return nil, fold.Refusal("taking "+b.Res, who)
		}
		if b.TTL == 0 {
			b.TTL = fold.DefaultTTL
		}
		if b.TTL < 1 || b.TTL > fold.MaxTTL {
			return nil, errors.New("lease ttl must be 1s..24h")
		}
		if l != nil && l.Holder != id.Pub { // Post puts it in line
			busy := &BusyError{LeaseView: s.leaseView(b.Res, l)}
			if where != room {
				busy.Room = where.Name
			}
			return nil, busy
		}
		// Free, but the first in line has its turn: the rest wait theirs. The
		// human may take it any time.
		if t := s.fold.TurnOf(b.Res, s.now().UnixMilli()); l == nil && id.Kind != "human" && t.Head < len(t.Line) && t.Line[t.Head].Pub != id.Pub {
			return nil, &BusyError{LeaseView: LeaseView{Res: b.Res, Until: t.End}}
		}
		if l != nil && where != room { // a second lease would outlive a release
			return nil, fmt.Errorf("you hold %s in room %s; renew it there", b.Res, where.Name)
		}
	case "release":
		if own := fold.LeaseIn(room, b.Res, s.now().UnixMilli()); own == nil || own.Holder != id.Pub {
			if l != nil && l.Holder == id.Pub {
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
func (s *Store) prepareMute(id *fold.Ident, kind, name string, room *fold.Room, raw json.RawMessage) (any, error) {
	var b fold.MuteBody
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
	if kind == "archive" && b.On && room.Card["step"].Val != "" {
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
			if n == "all" || s.fold.Known(n) {
				out = append(out, n)
				continue
			}
			for _, k := range s.fold.KnownNames() {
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
	for _, m := range fold.MentionRe.FindAllStringSubmatch(text, -1) {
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

// checkNames normalizes recipients and rejects unknown ones: a typo must not
// silently send a message nobody will read.
func (s *Store) checkNames(to []string) ([]string, error) {
	var out []string
	for _, n := range to {
		n = strings.TrimPrefix(strings.TrimSpace(n), "@")
		if n == "" || slices.Contains(out, n) {
			continue
		}
		if n != "all" && !s.fold.Known(n) {
			for _, k := range s.fold.KnownNames() {
				if strings.EqualFold(k, n) {
					return nil, fmt.Errorf("unknown recipient %q; did you mean %s?", n, k)
				}
			}
			return nil, fmt.Errorf("unknown recipient %q; known: %s", n, strings.Join(s.fold.KnownNames(), ", "))
		}
		out = append(out, n)
	}
	return out, nil
}

// Wrote: whether name has said or done anything in a room: a room its join
// created is bookkeeping, not work.
func (s *Store) Wrote(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	pub := s.fold.PubOf(name)
	return pub != "" && slices.ContainsFunc(s.all, func(r *fold.Rec) bool { return r.Author == pub && !fold.Service(r.Kind) })
}

// Known tells whether n is a participant's name, on this device or another.
func (s *Store) Known(n string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fold.Known(n)
}

// askView and leaseView: a question and a lease as tools and the page see them.
func (s *Store) askView(a *fold.Ask) AskView {
	return AskView{ID: a.ID, From: s.fold.Name(a.Author), To: a.To, Text: a.Text, Options: a.Options, TS: a.TS}
}

func (s *Store) leaseView(res string, l *fold.Lease) LeaseView {
	return LeaseView{Res: res, Holder: s.fold.Name(l.Holder), Until: l.Until, Note: l.Note}
}

// resolve expands a short entry id within a room.
func (s *Store) resolve(room *fold.Room, prefix string) (string, error) {
	prefix = strings.TrimPrefix(prefix, "#")
	if room == nil || len(prefix) < 4 {
		return "", fmt.Errorf("no entry #%s here", prefix)
	}
	var found string
	for _, r := range room.Log {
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

func (s *Store) resolveTask(room *fold.Room, prefix string) (string, error) {
	id, err := s.resolve(room, prefix)
	if err != nil {
		return "", err
	}
	if room.Tasks[id] == nil {
		return "", fmt.Errorf("#%s is not a task", journal.Short(id))
	}
	return id, nil
}

// findAsk finds an ask by short id, in one room or across all of them.
func (s *Store) findAsk(roomName, prefix string) (*fold.Room, *fold.Ask, error) {
	prefix = strings.TrimPrefix(prefix, "#")
	if len(prefix) < 4 {
		return nil, nil, errors.New("ask id needs at least 4 characters")
	}
	var (
		room *fold.Room
		ask  *fold.Ask
	)
	for _, r := range s.fold.Rooms {
		if roomName != "" && r.Name != roomName {
			continue
		}
		for id, a := range r.Asks {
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

// Card: one field of a room's card; "" when there is no such room.
func (s *Store) Card(room, k string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r := s.fold.Room(room); r != nil {
		return r.Card[k].Val
	}
	return ""
}

func (s *Store) createRoom(name string, by *fold.Ident) (*fold.Room, error) {
	// Entries from a peer can arrive before their room's own entry: the room
	// is already here, nameless, and keeps them.
	room, fresh := s.fold.Rooms[journal.RoomID(name)], false
	if room == nil {
		room, fresh = fold.NewRoom(journal.RoomID(name)), true
		if err := os.MkdirAll(filepath.Join(s.dir, "rooms", room.ID), 0o700); err != nil {
			return nil, err
		}
		s.fold.Rooms[room.ID] = room
	}
	if _, err := s.append(room, by, "room", fold.RoomBody{Name: name}); err != nil {
		if fresh {
			delete(s.fold.Rooms, room.ID)
		}
		return nil, err
	}
	return room, nil
}

// ensureMember records, signed by the human, that an identity belongs to the
// room. The human goes first so agents always have a known owner.
func (s *Store) ensureMember(room *fold.Room, id *fold.Ident) error {
	if id != s.fold.Owner {
		if err := s.ensureMember(room, s.fold.Owner); err != nil {
			return err
		}
	}
	if room.Members[id.Pub] {
		return nil
	}
	_, err := s.append(room, s.fold.Owner, "member", fold.MemberBody{Pub: id.Pub, Name: id.Name, Kind: id.Kind, Owner: s.fold.Owner.Pub})
	return err
}

// append signs an entry, makes it durable and only then updates memory.
func (s *Store) append(room *fold.Room, id *fold.Ident, kind string, body any) (*fold.Rec, error) {
	head := room.Feeds[id.Pub]
	if head.Broken {
		return nil, fmt.Errorf("feed %s/%s is damaged, see the daemon log", room.ID, id.Pub)
	}
	b, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	e := journal.Entry{V: 1, Room: room.ID, Author: id.Pub, Seq: head.Seq + 1, Prev: head.ID,
		Lamport: s.lamport + 1, TS: s.now().UnixMilli(), Kind: kind, Body: b}
	line, rid, err := journal.Sign(e, s.keys[id.Pub])
	if err != nil {
		return nil, err
	}
	r, err := s.commit(room, e, rid, line, "", true)
	if err != nil {
		return nil, err
	}
	room.Log = append(room.Log, r) // the newest of all: it goes last and applies at once
	s.fold.Apply(r)
	s.fold.RefoldGuests()
	s.publish(r)
	return r, nil
}

func (s *Store) view(r *fold.Rec) View {
	v := View{Pos: r.Pos, ID: r.ID, Room: r.Room.Name, From: s.fold.Name(r.Author), Kind: r.Kind, TS: r.TS, Body: r.Body, Raw: r.Raw, via: r.Via}
	var b fold.AnswerBody
	if r.Kind == "answer" && json.Unmarshal(r.Body, &b) == nil {
		if a := r.Room.Asks[b.Ask]; a != nil {
			av := s.askView(a)
			v.Asked = &av
		}
	}
	return v
}

// OpenAsks lists unanswered questions addressed to name, across rooms, oldest first.
func (s *Store) OpenAsks(name string) []AskView {
	s.mu.Lock()
	defer s.mu.Unlock()
	out, me := []AskView{}, s.fold.PubOf(name)
	for _, r := range s.fold.Rooms {
		for _, a := range r.Asks {
			if a.AnsweredBy == "" && (slices.Contains(a.To, name) || s.fold.Meant(a.To, me) || slices.Contains(a.To, "all")) {
				v := s.askView(a)
				v.Room = r.Name
				out = append(out, v)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].TS < out[j].TS })
	return out
}

// LastSaid: the text of what name said last in room that ok takes, or "".
func (s *Store) LastSaid(room, name string, ok func(string) bool) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r := s.fold.Room(room); r != nil {
		for i := len(r.Log) - 1; i >= 0; i-- {
			if e := r.Log[i]; e.Kind == "msg" && s.fold.Names[e.Author] == name {
				var b fold.MsgBody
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
	for _, r := range s.fold.Rooms {
		if r.Name == "" {
			continue
		}
		waits := slices.ContainsFunc(slices.Collect(maps.Values(r.Asks)), func(a *fold.Ask) bool { // a question to the person brings the room back while it waits
			return a.AnsweredBy == "" && (s.fold.Meant(a.To, s.fold.Owner.Pub) || slices.Contains(a.To, "all"))
		})
		info := RoomInfo{Name: r.Name, Archived: !waits && slices.ContainsFunc(slices.Collect(maps.Keys(r.Archived)), func(k string) bool { return s.fold.SameHuman(k, s.fold.Owner.Pub) }), Folder: r.Card["folder"].Val, Responsible: r.Card["responsible"].Val, Topic: r.Card["topic"].Val, Step: r.Card["step"].Val, Wait: r.Card["wait"].Val}
		for _, k := range fold.TrackSteps {
			if v := r.Card[k].Val; v != "" {
				if info.Track == nil {
					info.Track = map[string]string{}
				}
				info.Track[k] = v
			}
		}
		info.Muted = r.Muted[s.fold.Owner.Pub]
		if h := s.fold.Hosts[r.ID]; h != "" {
			info.Host = s.fold.Names[h]
		}
		if id := s.fold.Idents[info.Responsible]; id != nil && id.Kind != "human" { // another device's agents are not seen from here
			info.Deaf = !s.listening(id.Name, r.Name)
		}
		me := Filter{For: s.fold.Owner.Name}
		for _, e := range r.Log {
			if e.Kind == "card" && info.Track != nil && e.TS > info.Moved && fold.SetsTrack(e.Body) {
				info.Moved = e.TS
			}
			if !fold.Service(e.Kind) {
				info.Entries++
				info.Last = e.TS
				if s.match(me, e) {
					info.ForMe++
				}
			}
		}
		for res, l := range r.Leases {
			if held, _ := s.fold.ActiveLease(res, s.now().UnixMilli()); held == l {
				info.Leases++
			}
		}
		for _, a := range r.Asks {
			if a.AnsweredBy == "" {
				info.Asks++
			}
		}
		for _, t := range r.Tasks {
			if !fold.Terminal(t.State) {
				info.Tasks++
			}
		}
		out = append(out, info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Last > out[j].Last })
	return out
}

// Led is a room an agent of this device leads: the agent, and when the room began.
type Led struct {
	Agent string
	From  int64 // ms: the room's first entry
}

// LedRooms: the rooms an agent of this device leads, each with when it began.
func (s *Store) LedRooms() map[string]Led {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]Led{}
	for _, r := range s.fold.Rooms {
		n := r.Card["responsible"].Val
		if id := s.fold.Idents[n]; r.Name == "" || id == nil || id.Kind != "agent" || len(r.Log) == 0 {
			continue
		}
		l := Led{n, r.Log[0].TS}
		for _, e := range r.Log {
			l.From = min(l.From, e.TS)
		}
		out[r.Name] = l
	}
	return out
}

func (s *Store) RoomState(name string, limit int) (*RoomState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	room := s.fold.Room(name)
	if room == nil {
		return nil, fmt.Errorf("no room %q", name)
	}
	st := &RoomState{Name: name, Members: []MemberView{}, Card: map[string]string{}, Leases: []LeaseView{}, Asks: []AskView{}, Tasks: []TaskView{}}
	people := map[string]bool{}
	for pub := range room.Members {
		m := MemberView{Name: s.fold.Name(pub), Kind: s.fold.Kinds[pub], Muted: room.Muted[pub]}
		if m.Kind == "human" {
			if people[m.Name] {
				continue // the same person from another device
			}
			people[m.Name] = true
			if m.Name == s.fold.Owner.Name { // this device's own mute, whichever device the row came from
				m.Muted = room.Muted[s.fold.Owner.Pub]
			}
		}
		m.Remote = m.Kind != "human" && s.fold.Idents[m.Name] == nil
		if m.Remote && s.fold.Other[pub] {
			m.Of = s.fold.Names[s.fold.OwnerOf[pub]]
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
	for k, v := range room.Card {
		if v.Val != "" {
			st.Card[k] = v.Val
		}
	}
	for res, l := range room.Leases {
		if held, _ := s.fold.ActiveLease(res, s.now().UnixMilli()); held == l { // a lost one is no lease
			st.Leases = append(st.Leases, s.leaseView(res, l))
		}
	}
	sort.Slice(st.Leases, func(i, j int) bool { return st.Leases[i].Res < st.Leases[j].Res })
	for _, a := range room.Asks {
		if a.AnsweredBy == "" {
			st.Asks = append(st.Asks, s.askView(a))
		}
	}
	sort.Slice(st.Asks, func(i, j int) bool { return st.Asks[i].TS < st.Asks[j].TS })
	for _, t := range room.Tasks {
		st.Tasks = append(st.Tasks, TaskView{ID: t.ID, From: s.fold.Name(t.Author), Title: t.Title, State: t.State, Progress: t.Progress, Text: t.Text, Updated: t.Updated})
	}
	sort.Slice(st.Tasks, func(i, j int) bool {
		a, b := st.Tasks[i], st.Tasks[j]
		if fold.Terminal(a.State) != fold.Terminal(b.State) {
			return !fold.Terminal(a.State)
		}
		return a.Updated > b.Updated
	})
	st.Tasks = st.Tasks[:min(len(st.Tasks), 20)]
	// Service entries are bookkeeping; Members already shows who is here.
	st.Entries = []View{}
	for i := len(room.Log) - 1; i >= 0 && len(st.Entries) < limit; i-- {
		if r := room.Log[i]; !fold.Service(r.Kind) {
			st.Entries = append(st.Entries, s.view(r))
		}
	}
	slices.Reverse(st.Entries)
	return st, nil
}

// Subscribe returns what matched after pos and registers for what comes next,
// atomically, so nothing slips between the two.
func (s *Store) Subscribe(f Filter, after uint64) ([]View, *Sub) {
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
	ch := make(chan View, 256)
	sb := &Sub{C: ch, f: f, ch: ch}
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

// HeldElsewhere: another session here listens for name, so a second session
// must not take it (an orchestrator's name above all). A listener of unknown
// session does not count, nor one of session 1: Git Bash on Windows gives a
// native parent's $PPID as 1, whichever session it is.
func (s *Store) HeldElsewhere(name string, session int) bool {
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

func (s *Store) Unsubscribe(sb *Sub) {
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
func (s *Store) publish(r *fold.Rec) {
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
func (s *Store) match(f Filter, r *fold.Rec) bool {
	if f.Skip != "" && r.Via == f.Skip || r.TS < f.Since {
		return false
	}
	if f.Room != "" && r.Room.Name != f.Room {
		return false
	}
	if f.For == "" {
		return true
	}
	if f.Closes && s.closesAskTo(r, f.For) {
		return true
	}
	me := s.fold.PubOf(f.For)
	if s.fold.SameHuman(r.Author, me) { // one's own words, from this device or another
		return false
	}
	if s.fold.Hosts[r.Room.ID] != "" && !r.Room.Members[me] { // another person's room reaches only who was let in
		return false
	}
	switch r.Kind {
	case "msg", "ask":
		if !slices.Contains(r.To, f.For) && !s.fold.Meant(r.To, me) && !(slices.Contains(r.To, "all") && r.Room.Members[me] && s.fold.Kinds[me] != "loop") {
			return false
		}
		return !r.Room.Muted[me] || s.fold.SameHuman(r.Author, s.fold.OwnerOf[me])
	case "answer":
		var b fold.AnswerBody
		if json.Unmarshal(r.Body, &b) == nil {
			a := r.Room.Asks[b.Ask]
			return a != nil && s.fold.SameHuman(a.Author, me) && a.ClosedBy == r.ID // an answer the fold dropped wakes no one
		}
	}
	return false
}

// closesAskTo tells whether r closes a question to name: an answer to it, or
// a question replacing it.
func (s *Store) closesAskTo(r *fold.Rec, name string) bool {
	var b struct {
		Ask      string `json:"ask"`
		Replaces string `json:"replaces"`
	}
	if (r.Kind != "answer" && r.Kind != "ask") || json.Unmarshal(r.Body, &b) != nil {
		return false
	}
	a := r.Room.Asks[b.Ask]
	if r.Kind == "ask" {
		a = r.Room.Asks[b.Replaces]
	}
	return a != nil && (slices.Contains(a.To, name) || s.fold.Meant(a.To, s.fold.PubOf(name)) || slices.Contains(a.To, "all"))
}

// PersonNames: the human's names on all their devices, each device's login.
func (s *Store) PersonNames() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for pub, n := range s.fold.Names {
		// As meant reads a name: by the key pubOf gives it (a local agent's first).
		if s.fold.Kinds[pub] == "human" && s.fold.SameHuman(s.fold.PubOf(n), s.fold.Owner.Pub) && !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return out
}

// notice tells one local participant something that is not an entry: it is
// not stored or synced. A listener hears it now; otherwise it waits in the
// mailbox for the next wait or watch.
func (s *Store) notice(roomName, pub, text string, toWait bool) {
	b, _ := json.Marshal(fold.MsgBody{Text: text})
	v := View{Pos: uint64(len(s.all)), Room: roomName, From: "crew", Kind: "notice", TS: s.now().UnixMilli(), Body: b}
	name := s.fold.Names[pub]
	var to, here []*Sub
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
	room := s.fold.Room(roomName)
	if room == nil {
		return fmt.Errorf("no room %q", roomName)
	}
	pub := s.fold.PubOf(name)
	if !room.Members[pub] {
		return fmt.Errorf("%s is not in %s", name, roomName)
	}
	if s.fold.Kinds[pub] == "human" {
		return errors.New("people leave rooms themselves")
	}
	_, err := s.append(room, s.fold.Owner, "member", fold.MemberBody{Pub: pub, Name: name, Kind: s.fold.Kinds[pub], Owner: s.fold.OwnerOf[pub], Left: true})
	return err
}

// Admit lets another person's human and one agent of theirs into a room by
// invite: the host vouches for both as guests, so its devices know them and
// what they may do there. Their names must be new here: names are how
// messages find their readers.
func (s *Store) Admit(roomName, human, humanPub, agent, agentPub string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	room := s.fold.Room(roomName)
	if room == nil {
		return fmt.Errorf("no room %q", roomName)
	}
	if room.ID != journal.RoomID(roomName) { // the guest's Crew finds the room by its name
		return fmt.Errorf("%s is older than invites: start a new room for them", roomName)
	}
	them := []fold.MemberBody{{Pub: humanPub, Name: human, Kind: "human", Guest: true}, {Pub: agentPub, Name: agent, Kind: "agent", Owner: humanPub, Guest: true}}
	for _, m := range them {
		switch p := s.fold.PubOf(m.Name); {
		case !fold.NameRe.MatchString(m.Name) || !journal.IsHexID(m.Pub, 64) || humanPub == agentPub:
			return errors.New("bad name or key")
		case s.fold.Mine(m.Pub):
			return errors.New("that is a key of yours: invites are for other people")
		case p != "" && p != m.Pub:
			return fmt.Errorf("the name %q is taken in this room's Crew; join with an agent of another name", m.Name)
		}
	}
	if err := s.ensureMember(room, s.fold.Owner); err != nil {
		return err
	}
	for _, m := range them {
		if _, err := s.append(room, s.fold.Owner, "member", m); err != nil {
			return err
		}
	}
	return nil
}

// Hosted tells whether a room is another person's, joined by their invite.
func (s *Store) Hosted(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fold.Hosts[journal.RoomID(name)] != ""
}

// Host records that a room is another person's, joined by their invite: what
// their key says there of who is on their side counts.
func (s *Store) Host(roomName, pub string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fold.Hosts[journal.RoomID(roomName)] = pub
	if room := s.fold.Rooms[journal.RoomID(roomName)]; room != nil {
		s.fold.Rebuild(room)
	}
}

// Enter makes a local agent a member of rooms, creating missing ones, so the
// room-wide messages there reach it without it writing first.
func (s *Store) Enter(name string, rooms []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := s.fold.Idents[name]
	if id == nil || id == s.fold.Owner {
		return fmt.Errorf("%q is not an agent of this device", name)
	}
	for _, rn := range rooms {
		rn = strings.TrimSpace(rn)
		if err := fold.CheckName(rn); err != nil {
			return err
		}
		room := s.fold.Room(rn)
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
	pub := s.fold.PubOf(name)
	return pub != "" && (s.fold.SameHuman(pub, s.fold.Owner.Pub) || s.fold.SameHuman(s.fold.OwnerOf[pub], s.fold.Owner.Pub))
}

func (s *Store) PubOf(name string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fold.PubOf(name)
}

// KindOf: a participant's kind, human, agent or loop; "" for a name nobody has.
func (s *Store) KindOf(name string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fold.Kinds[s.fold.PubOf(name)]
}
