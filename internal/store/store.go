// Package store is this device's Crew: the feeds on disk, each author's
// signed entries per room, and what they fold into (rooms, cards, leases and
// their lines, questions, tasks); writes checked and signed, entries from
// peers taken in, and who hears what as it comes.
package store

import (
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
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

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

// StepAt: who set a track step last, and since when (ms) it stands in its state: a new note in it keeps the time.
type StepAt struct {
	By    string `json:"by"`
	Since int64  `json:"since"`
}

type RoomState struct {
	Name    string            `json:"name"`
	Members []MemberView      `json:"members"`
	Card    map[string]string `json:"card"`
	Steps   map[string]StepAt `json:"steps,omitempty"` // a track step's field: who set its state, and since when
	Leases  []LeaseView       `json:"leases"`
	Asks    []AskView         `json:"asks"`
	Tasks   []TaskView        `json:"tasks"`
	Entries []View            `json:"entries"`
	Pinned  []PinView         `json:"pinned"` // pinned to the room's top, oldest pinned first: the page has them however far back
	// The room's place among rooms, as its docs draw it: the room heading the folder it is in, the rooms over it up
	// to the top (the top first), the rooms in the folder it heads, and what each of them is about.
	Up     string            `json:"up,omitempty"`
	Path   []string          `json:"path,omitempty"`
	Under  []string          `json:"under,omitempty"`
	Topics map[string]string `json:"topics,omitempty"`
}

// PinView: a pinned message or question as it reads now, its last edit's text.
type PinView struct {
	ID     string `json:"id"`
	From   string `json:"from"`
	Kind   string `json:"kind"`
	TS     int64  `json:"ts"`
	Text   string `json:"text"`
	Thread string `json:"thread,omitempty"` // said in a thread: the thread's first message
}

type MemberView struct {
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	Muted     bool   `json:"muted,omitempty"`
	Listening bool   `json:"listening,omitempty"`
	Remote    bool   `json:"remote,omitempty"`  // an agent on another device: its listening is not visible here
	Of        string `json:"of,omitempty"`      // the person whose agent this is, when another person's
	Display   string `json:"display,omitempty"` // the name people call it by, where it is not the handle
}

type RoomInfo struct {
	Name        string   `json:"name"`
	Entries     int      `json:"entries"` // what people see: no service entries
	Archived    bool     `json:"archived,omitempty"`
	waits       bool     // a question waits on the person: the room is not away, its folder's or its own
	Folder      string   `json:"folder,omitempty"`      // the card's folder field
	Responsible string   `json:"responsible,omitempty"` // the card's responsible: the page shows when it works
	Topic       string   `json:"topic,omitempty"`       // the card's topic: what the room is about, the list's name for it
	Wait        string   `json:"wait,omitempty"`        // the card's wait: what the room's agent waits on, between its turns
	Step        string   `json:"step,omitempty"`        // the card's step: a pipeline room, where agents bring every task at that step
	Scheme      string   `json:"scheme,omitempty"`      // the card's scheme: the file, posted in the room, the page draws over its messages
	Pipeline    string   `json:"pipeline,omitempty"`    // the card's pipeline: a room of Crew's own, listed with the pipeline's
	Agents      []string `json:"agents,omitempty"`      // a pipeline room's agents: its staff at work shows on its row, not only its responsible
	Dropped     string   `json:"dropped,omitempty"`     // the card's dropped: why the task is no longer its human's (another took it, it was cancelled)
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
	// Folder: a folder link's reader hears the rooms of the folder this room heads, its folders' too, as they are now.
	Folder string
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
// ponytail: one mutex, everything in memory. BenchmarkScale (M1 Max; a room of
// 1M entries, 50 of 1000, a writer posting nonstop): the page's reads stay
// under 20 ms p99 and a write waits for at most one other's fsync, p99 21 ms,
// as at 9k entries; a lock per room would spare only that fsync. Memory breaks
// first: 1.9 GB at 1M (1.8 KB an entry, 1.3 KB as real ones run), 2 GB at
// 1.1-1.5M, where Open takes 11 s (signature checks); page old entries out of
// memory then. Linear still: a reply's short id walks its room (26 ms at 1M),
// and Rooms reads every log on each call the page makes (2 ms today, 0.2 s at
// 1M): keep a count per room then.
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
	left    map[string]bool   // names whose session left Crew: no listener until they join again
	dropped map[string]bool   // names the human removed: no listener and no tag until one joins again; dropped.json
	orch    int               // the session that joined as the orchestrator, till it leaves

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
		left:    map[string]bool{},
		dropped: map[string]bool{},
	}
	if b, err := os.ReadFile(filepath.Join(dir, "dropped.json")); err == nil {
		json.Unmarshal(b, &s.dropped)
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
	s.loadOrchestrator()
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
		s.mu.Lock()
		delete(s.left, name)
		if s.dropped[name] { // started again: back in Crew
			delete(s.dropped, name)
			s.saveDropped()
		}
		s.mu.Unlock()
		s.Heard(Filter{For: name}, s.Resume(name))
	}
	return pub, err
}

// Unlisten: name's session left Crew. Its listeners here end and no new one
// starts until name joins again, so another session may take the name.
func (s *Store) Unlisten(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if id := s.fold.Idents[name]; id == nil || id.Kind != "agent" {
		return fmt.Errorf("%s is no agent of this device", name)
	}
	s.left[name] = true
	if name == Orchestrator {
		s.orch = 0
		os.Remove(filepath.Join(s.dir, "orchestrator.json"))
	}
	for sb := range s.subs {
		if sb.f.For == name {
			close(sb.ch)
			delete(s.subs, sb)
		}
	}
	return nil
}

// Orchestrator is, for now, the one name a session joins Crew under by
// itself: the names of the agents it starts the orchestrator joins from its
// own session.
const Orchestrator = "orchestrator"

// orchFile keeps the orchestrator's session across a restart of the daemon:
// the names of its agents come from it before its watch is back.
type orchFile struct {
	Session int    `json:"session"`
	Comm    string `json:"comm"`             // the process's command: a pid used again by another is not it
	Config  string `json:"config,omitempty"` // its harness's config folder, when not the default: where its own md and memory are
}

// Orchestrate: session joined as the orchestrator, its harness's config
// folder config ("" the default); it is till it leaves or its process ends.
func (s *Store) Orchestrate(session int, config string) {
	s.mu.Lock()
	again := s.orch == session
	s.orch = session
	s.mu.Unlock()
	if _, comm, ok := platform.ParentOf(session); ok {
		platform.SaveJSON(filepath.Join(s.dir, "orchestrator.json"), orchFile{session, comm, config})
	}
	if !again {
		s.untilExit(session)
	}
}

// loadOrchestrator takes the session kept by Orchestrate, if its process
// still runs.
func (s *Store) loadOrchestrator() {
	var o orchFile
	if platform.LoadJSON(filepath.Join(s.dir, "orchestrator.json"), &o) != nil || o.Session <= 1 {
		return
	}
	if _, comm, ok := platform.ParentOf(o.Session); ok && comm == o.Comm {
		s.orch = o.Session
		s.untilExit(o.Session)
	}
}

func (s *Store) untilExit(session int) {
	platform.OnExit(session, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.orch == session {
			s.orch = 0
		}
	})
}

// Orchestrates: session joined as the orchestrator here, or listens for it
// (a daemon restarted since the join remembers no join).
func (s *Store) Orchestrates(session int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if session == s.orch {
		return true
	}
	for sb := range s.subs {
		if sb.f.For == Orchestrator && sb.f.Session == session {
			return true
		}
	}
	return false
}

// Listeners: the names someone here listens for, sorted; empty, not nil:
// the page reads no list as a share link's, which is not told.
func (s *Store) Listeners() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	on := map[string]bool{}
	for sb := range s.subs {
		if sb.f.For != "" {
			on[sb.f.For] = true
		}
	}
	return append([]string{}, slices.Sorted(maps.Keys(on))...)
}

// Left: name left Crew here, or the human removed it, and it has not joined since.
func (s *Store) Left(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.left[name] || s.dropped[name]
}

// Drop: the human removes an agent. It goes out of every room, its listeners end, what came for it is
// forgotten, and a message tagging it is refused, so no one starts it by a tag; it is back once it joins.
func (s *Store) Drop(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := s.fold.Idents[name]
	if id == nil || id.Kind != "agent" || name == Orchestrator {
		return fmt.Errorf("%s is no agent of this device to remove", name)
	}
	for _, room := range s.fold.Rooms {
		if room.Name == "" || !room.Members[id.Pub] {
			continue
		}
		if _, err := s.append(room, s.fold.Owner, "member", fold.MemberBody{Pub: id.Pub, Name: name, Kind: id.Kind, Owner: s.fold.OwnerOf[id.Pub], Left: true}); err != nil {
			return err
		}
	}
	for sb := range s.subs {
		if sb.f.For == name {
			close(sb.ch)
			delete(s.subs, sb)
		}
	}
	delete(s.heard, name)
	delete(s.heardAt, name)
	delete(s.mailbox, name)
	s.dropped[name] = true
	return s.saveDropped()
}

func (s *Store) saveDropped() error {
	b, _ := json.Marshal(s.dropped)
	return os.WriteFile(filepath.Join(s.dir, "dropped.json"), b, 0o600)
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
	room, body, err := s.fold.Prepare(id, q.Kind, q.Room, q.Body, s.now().UnixMilli())
	if busy := (*fold.BusyError)(nil); errors.As(err, &busy) {
		busy.Ahead = s.queue(id, strings.TrimSpace(q.Room), busy.Res)
	}
	if err != nil {
		return View{}, err
	}
	// A removed agent gets nothing: a tag of it is refused, so no one counts on it; one the page addressed by itself
	// (a thread it spoke in) is left out, and the words go to the rest.
	keep := func(to []string, text string) ([]string, error) {
		out := to[:0:0]
		for _, n := range to {
			if !s.dropped[n] {
				out = append(out, n)
			} else if strings.Contains(text, "@"+n) {
				return nil, fmt.Errorf("%s was removed from Crew: it gets nothing; tag someone else", n)
			}
		}
		return out, nil
	}
	switch b := body.(type) {
	case fold.MsgBody:
		if b.To, err = keep(b.To, b.Text); err != nil {
			return View{}, err
		}
		body = b
	case fold.AskBody:
		if b.To, err = keep(b.To, b.Text); err != nil {
			return View{}, err
		}
		body = b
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
		info := RoomInfo{Name: r.Name, Archived: !waits && slices.ContainsFunc(slices.Collect(maps.Keys(r.Archived)), func(k string) bool { return s.fold.SameHuman(k, s.fold.Owner.Pub) }), Folder: r.Card["folder"].Val, Responsible: r.Card["responsible"].Val, Topic: r.Card["topic"].Val, Step: r.Card["step"].Val, Scheme: r.Card["scheme"].Val, Pipeline: r.Card["pipeline"].Val, Wait: r.Card["wait"].Val, Dropped: r.Card["dropped"].Val}
		for _, k := range fold.TrackSteps {
			if v := r.Card[k].Val; v != "" {
				if info.Track == nil {
					info.Track = map[string]string{}
				}
				info.Track[k] = v
			}
		}
		if info.Step != "" || info.Pipeline != "" {
			for pub := range r.Members {
				if k := s.fold.Kinds[pub]; k != "human" && k != "loop" {
					info.Agents = append(info.Agents, s.fold.Names[pub])
				}
			}
			slices.Sort(info.Agents)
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
		info.waits = waits
		out = append(out, info)
	}
	// A folder put away takes its rooms with it, and brings them back: a room is away while the head of its folder,
	// or of a folder that folder sits in, is, unless a question waits on the person there. A folder sits in another
	// by its name, «A/B» in A, or by its head's card, an epic in a folder.
	away, in := map[string]bool{}, map[string]string{}
	for _, r := range out {
		away[r.Name], in[r.Name] = r.Archived, r.Folder
	}
	up := func(f string) string {
		if i := strings.Index(f, "/"); i > 0 {
			return f[:i]
		}
		return in[f]
	}
	for i, r := range out {
		for f, n := r.Folder, 0; f != "" && f != r.Name && n < 8 && !r.waits; f, n = up(f), n+1 { // a folder in itself goes round: a few steps up are all there are
			if away[f] {
				out[i].Archived = true
				break
			}
		}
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
	st := &RoomState{Name: room.Name, Members: []MemberView{}, Card: map[string]string{}, Leases: []LeaseView{}, Asks: []AskView{}, Tasks: []TaskView{}, Pinned: []PinView{}}
	people, names := map[string]bool{}, fold.LoadPeople(s.dir)
	for pub := range room.Members {
		m := MemberView{Name: s.fold.Name(pub), Kind: s.fold.Kinds[pub], Muted: room.Muted[pub]}
		if d := names[m.Name].Display; !strings.EqualFold(d, m.Name) {
			m.Display = d
		}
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
			if slices.Contains(fold.TrackSteps, k) {
				if st.Steps == nil {
					st.Steps = map[string]StepAt{}
				}
				st.Steps[k] = StepAt{By: v.By, Since: v.Since}
			}
		}
	}
	st.Topics = map[string]string{}
	for at, n := room, 0; n < 16; n++ { // a folder named in a loop ends the climb where it began
		up := at.Card["folder"].Val
		if up == "" || up == at.Name || up == name || slices.Contains(st.Path, up) || s.fold.Room(up) == nil {
			break
		}
		at = s.fold.Room(up)
		st.Path = append([]string{up}, st.Path...)
		st.Topics[up] = at.Card["topic"].Val
	}
	if len(st.Path) > 0 {
		st.Up = st.Path[len(st.Path)-1]
	}
	for _, r := range s.fold.Rooms {
		if r.Name != name && r.Card["folder"].Val == name {
			st.Under = append(st.Under, r.Name)
			st.Topics[r.Name] = r.Card["topic"].Val
		}
	}
	slices.Sort(st.Under)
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
	for _, id := range room.Pinned {
		var p PinView
		for _, r := range room.Log {
			var b struct{ Text, Edits, Thread string }
			json.Unmarshal(r.Body, &b)
			switch {
			case r.ID == id:
				p = PinView{ID: id, From: s.fold.Name(r.Author), Kind: r.Kind, TS: r.TS, Text: b.Text, Thread: b.Thread}
			case r.Kind == "msg" && b.Edits == id && p.ID != "":
				p.Text = b.Text
			}
		}
		if p.ID != "" {
			st.Pinned = append(st.Pinned, p)
		}
	}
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

// Thread: an entry of a room and what was said in the thread it hangs from, oldest first: the root, the replies,
// and a question's answer. id may be any entry of the thread, or a prefix of one.
func (s *Store) Thread(name, id string) ([]View, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	room := s.fold.Room(name)
	if room == nil {
		return nil, fmt.Errorf("no room %q", name)
	}
	root := ""
	for _, r := range room.Log {
		if strings.HasPrefix(r.ID, strings.TrimPrefix(id, "#")) && len(id) >= 4 {
			root = r.ID
			var b struct{ Thread, Ask string }
			json.Unmarshal(r.Body, &b)
			if b.Thread != "" && (r.Kind == "msg" || r.Kind == "ask") {
				root = b.Thread
			} else if r.Kind == "answer" {
				root = b.Ask
			}
			break
		}
	}
	if root == "" {
		return nil, fmt.Errorf("no entry #%s in %s", id, name)
	}
	out, in := []View{}, map[string]bool{} // in: the thread's entries so far; an answer to a question of it, or an edit of its words, is of it too
	for _, r := range room.Log {
		var b struct{ Thread, Ask, Edits string }
		json.Unmarshal(r.Body, &b)
		if r.ID == root || b.Thread == root && (r.Kind == "msg" || r.Kind == "ask") || r.Kind == "answer" && in[b.Ask] || r.Kind == "msg" && in[b.Edits] {
			in[r.ID] = true
			out = append(out, s.view(r))
		}
	}
	return out, nil
}

// InFolder: whether room is head, or is in the folder head heads, at any depth: in it, in a folder «head/…», or in a
// folder headed by a room that is.
func (s *Store) InFolder(head, room string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.under(head, room)
}

// under: InFolder with s.mu held. A folder sits in another by its name, «A/B» in A, or by its head's card.
func (s *Store) under(head, room string) bool {
	if room == head {
		return true
	}
	folder := func(name string) string {
		if r := s.fold.Room(name); r != nil {
			return r.Card["folder"].Val
		}
		return ""
	}
	f := folder(room)
	for n := 0; f != "" && n < 8; n++ { // a folder in itself goes round: a few steps up are all there are
		if f == head {
			return true
		}
		if i := strings.Index(f, "/"); i > 0 {
			f = f[:i]
		} else {
			f = folder(f)
		}
	}
	return false
}

// Hit: a message of a room that says what was searched for. At is the entry it is shown in (an answer's
// question), Depth how many entries back from the newest that one stands: the page reads that far to reach it.
type Hit struct {
	ID    string `json:"id"`
	At    string `json:"at"`
	From  string `json:"from"`
	TS    int64  `json:"ts"`
	Depth int    `json:"depth"`
	Text  string `json:"text"` // a line round the first place it says it
}

// Search: the messages, questions and answers of a room whose text holds q in any case, newest first, at most
// limit; an edited message by its newest words.
func (s *Store) Search(name, q string, limit int) ([]Hit, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	room := s.fold.Room(name)
	if room == nil {
		return nil, fmt.Errorf("no room %q", name)
	}
	want := lowerRunes(strings.TrimSpace(q))
	hits := []Hit{}
	if len(want) == 0 {
		return hits, nil
	}
	depth, n := map[string]int{}, 0
	for i := len(room.Log) - 1; i >= 0; i-- {
		if r := room.Log[i]; !fold.Service(r.Kind) {
			n++
			depth[r.ID] = n
		}
	}
	type said struct {
		r    *fold.Rec
		at   string
		text string
	}
	var all []*said
	byID := map[string]*said{}
	for _, r := range room.Log { // oldest first: an edit comes after what it edits
		if r.Kind != "msg" && r.Kind != "ask" && r.Kind != "answer" {
			continue
		}
		var b struct{ Text, Edits, Ask string }
		json.Unmarshal(r.Body, &b)
		if o := byID[b.Edits]; r.Kind == "msg" && o != nil && o.r.Author == r.Author { // the page shows the newest words in the message
			o.text = b.Text
			continue
		}
		x := &said{r, r.ID, b.Text}
		if r.Kind == "answer" && b.Ask != "" {
			x.at = b.Ask
		}
		all = append(all, x)
		byID[r.ID] = x
	}
	for i := len(all) - 1; i >= 0 && len(hits) < limit; i-- {
		x := all[i]
		text := []rune(x.text)
		at := indexRunes(lowerRunes(x.text), want)
		if at < 0 {
			continue
		}
		from, to := max(0, at-40), min(len(text), at+len(want)+80)
		line := strings.Join(strings.Fields(string(text[from:to])), " ")
		if from > 0 {
			line = "…" + line
		}
		if to < len(text) {
			line += "…"
		}
		d := depth[x.at]
		if d == 0 {
			d = depth[x.r.ID]
		}
		hits = append(hits, Hit{ID: x.r.ID, At: x.at, From: s.fold.Name(x.r.Author), TS: x.r.TS, Depth: d, Text: line})
	}
	return hits, nil
}

// lowerRunes: s in lower case, a rune for a rune, so a place in it is the same place in s.
func lowerRunes(s string) []rune {
	rs := []rune(s)
	for i, r := range rs {
		rs[i] = unicode.ToLower(r)
	}
	return rs
}

func indexRunes(s, sub []rune) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if slices.Equal(s[i:i+len(sub)], sub) {
			return i
		}
	}
	return -1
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

// Joined: the rooms name is a member of.
func (s *Store) Joined(name string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := s.fold.Idents[name]
	if id == nil {
		return nil
	}
	var out []string
	for _, r := range s.fold.Rooms {
		if r.Name != "" && r.Members[id.Pub] {
			out = append(out, r.Name)
		}
	}
	return out
}

// Forget: what came for name before now is not replayed to its next listener: its cursor and waiting notices go,
// as for a name lent to a new task.
func (s *Store) Forget(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.heard, name)
	delete(s.heardAt, name)
	delete(s.mailbox, name)
}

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
	if f.Room != "" && r.Room.Name != f.Room || f.Folder != "" && !s.under(f.Folder, r.Room.Name) {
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
	return s.vouch(room)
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

// AddDevice counts a key as another device of this person's from now on, as
// peers.json does at a restart: rooms it wrote in already are judged again.
func (s *Store) AddDevice(pub string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fold.Devices[pub] = true
	for _, room := range s.fold.Rooms {
		if _, wrote := room.Feeds[pub]; wrote {
			s.fold.Rebuild(room)
		}
	}
}

// SaveRights saves the page's rights as their newest version.
func (s *Store) SaveRights(r fold.Rights) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	at, err := fold.SaveRights(s.dir, r)
	if err == nil {
		s.refold(at)
	}
	return err
}

// MergeRights takes in the versions of rights another device of this
// person's has; one dated ahead of this clock waits, as an entry would.
func (s *Store) MergeRights(theirs []fold.RightsVersion) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	ahead := s.now().Add(entrySkew).UnixMilli()
	from, err := fold.MergeRights(s.dir, slices.DeleteFunc(theirs, func(v fold.RightsVersion) bool { return v.At > ahead }))
	if from != 0 {
		s.refold(from)
	}
	return err
}

// refold folds again the rooms where rights dated at may judge an entry
// otherwise: those with a card or lease entry from then on.
// ponytail: a holder here whose take this voids is not told; tell it as
// lostLeases does if one goes on using what it lost.
func (s *Store) refold(at int64) {
	for _, room := range s.fold.Rooms {
		if slices.ContainsFunc(room.Log, func(r *fold.Rec) bool { return r.TS >= at && (r.Kind == "card" || r.Kind == "lease") }) {
			s.fold.Rebuild(room)
		}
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
	return s.fold.CheckNames(to)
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

// Stale: the agents of this device idle for longer than age — nobody listens for them now, none read for them, they
// wrote nothing and joined no room in that time — and responsible for no room still open: the nightly sweep removes
// them, as the human would one by one. The orchestrator is never one.
func (s *Store) Stale(age time.Duration) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	cut := s.now().Add(-age).UnixMilli()
	last := map[string]int64{}
	for _, r := range s.all {
		n := s.fold.Names[r.Author]
		if r.Kind == "member" { // a join is a sign of life for the one joined, whoever wrote it
			var b fold.MemberBody
			if json.Unmarshal(r.Body, &b) == nil && b.Pub != "" {
				n = s.fold.Names[b.Pub]
			}
		}
		if n != "" && r.TS > last[n] {
			last[n] = r.TS
		}
	}
	held := map[string]bool{}
	for _, r := range s.fold.Rooms {
		archived := slices.ContainsFunc(slices.Collect(maps.Keys(r.Archived)), func(k string) bool { return s.fold.SameHuman(k, s.fold.Owner.Pub) })
		if n := r.Card["responsible"].Val; r.Name != "" && n != "" && !archived {
			held[n] = true
		}
	}
	var out []string
	for n, id := range s.fold.Idents {
		if id.Kind != "agent" || n == Orchestrator || s.dropped[n] || held[n] || s.listening(n, "") || max(last[n], s.heardAt[n]) > cut {
			continue
		}
		out = append(out, n)
	}
	slices.Sort(out)
	return out
}
