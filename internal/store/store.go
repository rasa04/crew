// Package store is this device's Crew: the feeds on disk, each author's
// signed entries per room, and what they fold into (rooms, cards, leases and
// their lines, questions, tasks); writes checked and signed, entries from
// peers taken in, and who hears what as it comes.
package store

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/journal"
	"github.com/rasa04/crew/internal/platform"
)

// PostReq is a write request. As names a local identity; empty means the human.
type PostReq struct {
	As   string          `json:"as,omitempty"`
	Room string          `json:"room,omitempty"`
	Kind string          `json:"kind"`
	Body json.RawMessage `json:"body"`
}

// Store owns the feeds on disk and the state derived from them.
// ponytail: one mutex, everything in memory. BenchmarkScale (M1 Max; a room of
// 1M entries, 50 of 1000, a writer posting nonstop): the page's reads stay
// under 20 ms p99 and a write waits for at most one other's fsync, p99 21 ms,
// as at 9k entries; a lock per room would spare only that fsync. Memory breaks
// first: 1.9 GB at 1M (1.8 KB an entry, 1.3 KB as real ones run), 2 GB at
// 1.1-1.5M, where Open takes 11 s (signature checks); page old entries out of
// memory then. Linear still: a reply's short id walks its room (26 ms at 1M).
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
	coming  int               // peers whose feeds come one by one now (CatchUp)
	unsaid  map[string]bool   // res whose lines wait for their end
	mailbox map[string][]View // notices nobody was listening for, by name, until someone subscribes
	heard   map[string]uint64 // name → how far its watches got: the next one picks up there
	heardAt map[string]int64  // name → when a listener last read or left: a cursor older than cursorAge is dropped
	polled  map[string]int64  // name → when a wait of its was last answered: it listens on between two (betweenWaits)
	left    map[string]bool   // names whose session left Crew: no listener until they join again
	dropped map[string]bool   // names the human removed: no listener and no tag until one joins again; dropped.json
	orch    int               // the session that joined as the orchestrator, till it leaves

	order    *os.File // arrival order of entries, so positions survive a restart
	owed     []byte   // what a full disk kept out of it, a line's rest among it: goes with the next
	fsync    func(*os.File) error
	closed   bool          // its files may be the next daemon's already: nothing is written
	replaced chan struct{} // closed once a feed is found not to be the one written here

	began    uint64                     // how many entries it had when it was opened
	met      map[string]bool            // peers whose heads were compared since (HeadsFor)
	rejoined map[string]string          // a feed made one again → the peer whose way it took; none yet: the person's, once put off
	again    struct{ until, by uint64 } // how rejoin moves the clock of what it says again: up to until, by so much
	doubt    map[string]map[string]bool // a peer → this device's own feeds that part from its (HeadsFor)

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
		fsync:   platform.Sync,
		keys:    map[string]ed25519.PrivateKey{},
		fold:    fold.New(dir),
		subs:    map[*Sub]struct{}{},
		told:    map[string]told{},
		waitT:   map[string]*time.Timer{},
		unsaid:  map[string]bool{},
		mailbox: map[string][]View{},
		heard:   map[string]uint64{},
		heardAt: map[string]int64{},
		polled:  map[string]int64{},
		left:    map[string]bool{},
		dropped: map[string]bool{},

		replaced: make(chan struct{}),
	}
	platform.LoadJSON(filepath.Join(dir, "dropped.json"), &s.dropped)
	if err := s.loadKeys(); err != nil {
		return nil, err
	}
	keyless := s.fold.Owner == nil
	if keyless {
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
	if keyless && len(s.all) > 0 {
		s.keyLost()
	}
	f, err := os.OpenFile(filepath.Join(dir, "order"), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	s.order = f
	s.began = uint64(len(s.all))
	s.loadWaits() // it may write: a turn let pass
	s.loadOrchestrator()
	return s, nil
}

// Close lets go of the files the store keeps open: on Windows an open file
// cannot be removed, and its directory with it. Its lines wait no more, and a
// write that waited for the lock meanwhile is refused.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.waitT {
		t.Stop()
	}
	s.closed = true
	return s.order.Close()
}

// Replaced is closed once a copy of ~/.crew is found to have been put over the one read at the start.
func (s *Store) Replaced() <-chan struct{} { return s.replaced }

func (s *Store) Pos() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return uint64(len(s.all))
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
		if s.dropped[q.As] { // a word of its would put it back in the room, where no tag reaches it
			return View{}, fmt.Errorf("%s was removed from Crew: it writes again once it joins", q.As)
		}
	}
	room, body, err := s.fold.Prepare(id, q.Kind, q.Room, q.Body, s.now().UnixMilli())
	if busy := (*fold.BusyError)(nil); errors.As(err, &busy) {
		busy.Ahead, busy.Unqueued = s.queue(id, strings.TrimSpace(q.Room), busy.Res)
	}
	if err != nil {
		return View{}, err
	}
	// A removed agent gets nothing: a tag of it is refused, so no one counts on it; one the page addressed by itself
	// (a thread it spoke in) is left out, and the words go to the rest. A loop's output is not its words: no tag in it.
	keep := func(to []string, text string) ([]string, error) {
		out := to[:0:0]
		for _, n := range to {
			if !s.dropped[n] {
				out = append(out, n)
			} else if id.Kind != "loop" && slices.Contains(fold.Mentions(text), n) { // "@bot-2" and "a@bot.example" are no tag of bot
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
		return View{}, fmt.Errorf("body is %d KiB as stored (<, > and & take 6 bytes each), over 64 KiB: attach the long part as a file", len(b)>>10)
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
	var to struct{ To []string }
	json.Unmarshal(r.Body, &to)
	for _, n := range to.To {
		if a := s.fold.Idents[n]; a != nil && a.Kind == "agent" && !s.listening(n, room.Name) {
			v.Deaf = append(v.Deaf, n)
		}
	}
	return v, nil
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
