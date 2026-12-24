package store

// Who this device speaks as: its keys, the agents and loops joined under
// them, the orchestrator's session, and the names the human removed.

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/platform"
)

// keyFile is an identity of this device as keys/<name>.json keeps it.
type keyFile struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
	Seed string `json:"seed"`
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
			platform.Alarm("key %s: %v", f, err)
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

// keyLost: rooms are here, and their human's key was not: a new one was just made. It is said how to have the old one's
// words back, and by which key: the one that vouched for the agents whose keys are here, if they name one.
func (s *Store) keyLost() {
	was := map[string]bool{}
	for _, r := range s.all {
		var b fold.MemberBody
		if r.Kind == "member" && json.Unmarshal(r.Body, &b) == nil && b.Owner == r.Author && s.keys[b.Pub] != nil && b.Pub != r.Author {
			was[r.Author] = true
		}
	}
	allow := "crew peer allow with its key"
	if len(was) == 1 {
		for k := range was {
			allow = "crew peer allow " + k
		}
	}
	platform.Alarm("keys/ in %s has no key of the human's, and the rooms are there: Crew made a new key, so what the human said before stands as a stranger's and other devices do not know this one. With a copy of keys/: stop Crew, put the files back, start Crew. With none: %s makes the old words the human's again, and crew peer invite on another device with crew peer join here brings the two together", s.dir, allow)
}

// Strangers: how many people's words are in the rooms whose keys nobody here speaks for: the human's other devices are
// among them once peers.json is gone.
func (s *Store) Strangers() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	who := map[string]bool{}
	for _, r := range s.all {
		var b fold.MemberBody
		if r.Kind == "member" && s.fold.Names[r.Author] == "" && json.Unmarshal(r.Body, &b) == nil && b.Pub == r.Author && b.Kind == "human" {
			who[r.Author] = true
		}
	}
	return len(who)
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
	path := filepath.Join(s.dir, "keys", name+".json")
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	if _, err = f.Write(b); err == nil {
		err = s.fsync(f)
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(path) // left behind, it would refuse the name's next join until a restart set it aside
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

// Join creates (or returns) a local agent identity. What comes for it from
// now on waits for its first listener.
func (s *Store) Join(name string) (string, error) {
	pub, err := s.join(name, "agent")
	if err == nil {
		s.mu.Lock()
		delete(s.left, name)
		if s.dropped[name] { // started again: back in Crew
			delete(s.dropped, name)
			if err := s.saveDropped(); err != nil { // unwritten, the next daemon would have it removed, and tell it nothing
				s.dropped[name] = true
				s.mu.Unlock()
				return "", err
			}
			delete(s.mailbox, name) // its turns came for the one that was removed
		}
		_, had := s.heard[name]
		s.mu.Unlock()
		s.Heard(Filter{For: name}, s.Resume(name))
		if !had { // its first cursor, not left to KeepWaits: lost with a daemon killed, its watch would start from now, past what came for it
			if err := s.SaveWaits(); err != nil {
				log.Printf("waits: %v", err)
			}
		}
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
	s.hangUp(name)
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
			delete(s.polled, Orchestrator)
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

// Left: name left Crew here, or the human removed it, and it has not joined since.
func (s *Store) Left(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.left[name] || s.dropped[name]
}

// Removed: the human removed name, and it has not joined since.
func (s *Store) Removed(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dropped[name]
}

// Drop: the human removes an agent. It goes out of every room, what it leased is free, its listeners end, what came
// for it is forgotten, it writes nothing, and a message tagging it is refused, so no one starts it by a tag; it is back
// once it joins.
func (s *Store) Drop(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := s.fold.Idents[name]
	if name == Orchestrator {
		return errors.New("the orchestrator is not removed: its session leaves Crew, crew leave orchestrator")
	}
	if id == nil || id.Kind != "agent" {
		return fmt.Errorf("%s is no agent of this device to remove", name)
	}
	now := s.now().UnixMilli()
	for _, room := range s.fold.Rooms {
		for res := range room.Leases { // no one else lets go of what it held, for up to a day
			if l := fold.LeaseIn(room, res, now); l != nil && l.Holder == id.Pub {
				r, err := s.append(room, id, "lease", fold.LeaseBody{Res: res, Op: "release"})
				if err != nil {
					return err
				}
				s.released(r)
			}
		}
		for res := range room.Lines { // nor waits for anything: its turn would hold up those behind it
			t := s.fold.TurnOf(res, now)
			i := slices.IndexFunc(t.Line, func(w fold.Spot) bool { return w.Pub == id.Pub && w.Room == room })
			if i < 0 {
				continue
			}
			pass := int64(1) // out of the line, with no turn of anyone's moved
			if i == t.Head {
				pass = now
			}
			r, err := s.append(room, id, "wait", fold.WaitBody{Res: res, Pass: pass})
			if err != nil {
				return err
			}
			s.released(r)
		}
		if room.Name == "" || !room.Members[id.Pub] {
			continue
		}
		if _, err := s.append(room, s.fold.Owner, "member", fold.MemberBody{Pub: id.Pub, Name: name, Kind: id.Kind, Owner: s.fold.OwnerOf[id.Pub], Left: true}); err != nil {
			return err
		}
	}
	s.hangUp(name)
	delete(s.heard, name)
	delete(s.heardAt, name)
	delete(s.mailbox, name)
	s.dropped[name] = true
	return s.saveDropped()
}

func (s *Store) saveDropped() error {
	b, _ := json.Marshal(s.dropped)
	return platform.WriteFile(filepath.Join(s.dir, "dropped.json"), b) // whole or not at all: cut short, it would bring every removed agent back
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
	if fold.Reserved(name) {
		return "", fmt.Errorf("%q is Crew's own word; pick another name", name)
	}
	for pub, n := range s.fold.Names {
		if n == name && s.fold.OwnerOf[pub] != s.fold.Owner.Pub && name != Orchestrator { // each Crew has its own orchestrator: a session joins under no other name
			// A lost device's agents would hold their names for good: the ones its orchestrator starts, a plugin's roles among them.
			if kind != "agent" || s.fold.Kinds[pub] != "agent" || !s.fold.Devices[s.fold.OwnerOf[pub]] {
				return "", fmt.Errorf("%q is taken by a participant on another device; pick another name", name)
			}
			if free := time.UnixMilli(s.lastSign()[name]).Add(StaleAge); s.now().Before(free) {
				return "", fmt.Errorf("%q is taken by an agent on another device of yours, and free once that one is silent for %d days, %s; pick another name", name, StaleAge/(24*time.Hour), free.Format("01-02 15:04"))
			}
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

// NamedLike: the participant, on this device or another, whose name reads as n, whatever the case; "" for none.
func (s *Store) NamedLike(n string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	names := s.fold.KnownNames()
	if i := slices.IndexFunc(names, func(k string) bool { return strings.EqualFold(k, n) }); i >= 0 {
		return names[i]
	}
	return ""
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

// CheckNames rejects unknown recipients before a write that comes later.
func (s *Store) CheckNames(to []string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fold.CheckNames(to, nil)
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

// StaleAge: an agent idle for longer is out of Crew: the nightly sweep of its device removes it (Stale), and another
// device of this person's may give its name to one of its own.
const StaleAge = 72 * time.Hour

// lastSign: when each name last wrote or joined a room.
func (s *Store) lastSign() map[string]int64 {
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
	return last
}

// Stale: the agents of this device idle for longer than age — nobody listens for them now, none read for them, they
// wrote nothing and joined no room in that time — and responsible for no room still open: the nightly sweep removes
// them, as the human would one by one. The orchestrator is never one.
func (s *Store) Stale(age time.Duration) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	cut := s.now().Add(-age).UnixMilli()
	last := s.lastSign()
	held := map[string]bool{}
	for _, r := range s.fold.Rooms {
		if n := r.Card["responsible"].Val; r.Name != "" && n != "" && !s.away(r) {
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
