package store

// Who is in a room: agents entering and leaving, another person's guests,
// this person's devices, and the rights their writes are judged by.

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/journal"
)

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
	if h := s.fold.Hosts[room.ID]; h != "" && !s.fold.Mine(pub) { // said here, it would hold on this device alone
		return fmt.Errorf("%s is %s's room: only they take %s out of it", roomName, s.fold.Name(h), name)
	}
	if s.fold.Away[room.ID] && s.fold.Local(pub) == nil { // nor would the host hear of it
		return s.fold.AsGuest(room, s.fold.Owner, "member")
	}
	if _, err := s.append(room, s.fold.Owner, "member", fold.MemberBody{Pub: pub, Name: name, Kind: s.fold.Kinds[pub], Owner: s.fold.OwnerOf[pub], Left: true}); err != nil {
		return err
	}
	// A guest is here by their agents: the last one out, nothing said here reaches them.
	person := s.fold.OwnerOf[pub]
	if s.fold.Hosts[room.ID] != "" || !s.fold.Other[person] || !room.Members[person] {
		return nil
	}
	for k := range room.Members {
		if s.fold.OwnerOf[k] == person {
			return nil
		}
	}
	_, err := s.append(room, s.fold.Owner, "member", fold.MemberBody{Pub: person, Name: s.fold.Names[person], Kind: "human", Left: true})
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
		was, known := s.fold.Names[m.Pub]
		switch {
		case !fold.NameRe.MatchString(m.Name) || fold.Reserved(m.Name) || !journal.IsHexID(m.Pub, 64) || humanPub == agentPub:
			return errors.New("bad name or key")
		case s.fold.Mine(m.Pub):
			return errors.New("that is a key of yours: invites are for other people")
		case known && (was != m.Name || s.fold.OwnerOf[m.Pub] != m.Owner):
			return fmt.Errorf("the key of %s is %s's here", m.Name, was)
		case !known && s.looksTaken(m.Name) && m.Kind == "human":
			return fmt.Errorf("your own name, %q, is taken in this room's Crew: its people could not tell you two apart", m.Name)
		case !known && s.looksTaken(m.Name):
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

// looksTaken: someone here has the name or is shown under it, whatever the case, or it is the orchestrator's: a guest
// called so would be read as them.
func (s *Store) looksTaken(name string) bool {
	if strings.EqualFold(name, Orchestrator) || slices.ContainsFunc(s.fold.KnownNames(), func(n string) bool { return strings.EqualFold(n, name) }) {
		return true
	}
	for _, p := range s.fold.People() {
		if strings.EqualFold(p.Display, name) {
			return true
		}
	}
	return false
}

// Hosted tells whether a room is another person's, joined by their invite.
func (s *Store) Hosted(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fold.Hosts[journal.RoomID(name)] != ""
}

// letOutFor: how long a guest let out while their device was off may still come for the word of it.
const letOutFor = 30 * 24 * time.Hour

// LetOut: the ids of the rooms here this person was let out of of late; of nobody named, of those whose last guest was.
func (s *Store) LetOut(person string) (out []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if person != "" && !s.fold.Other[person] {
		return nil
	}
	since := s.now().Add(-letOutFor).UnixMilli()
	for id, room := range s.fold.Rooms {
		if s.fold.Hosts[id] != "" {
			continue
		}
		for _, r := range slices.Backward(room.Feeds[s.fold.Owner.Pub].Recs) {
			var b fold.MemberBody
			if r.TS < since {
				break
			}
			if r.Kind == "member" && json.Unmarshal(r.Body, &b) == nil && b.Kind == "human" && s.fold.Other[b.Pub] && (person == "" || b.Pub == person) {
				if b.Left {
					out = append(out, id)
				}
				break
			}
		}
	}
	return out
}

// TakenOut keeps the word of a host that let this person out of their room while this device was off: their own entry of
// it stays there, behind all they said till then. It is not for the host, whose word of a later invite outweighs it.
func (s *Store) TakenOut(roomName string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	room, me := s.fold.Rooms[journal.RoomID(roomName)], s.fold.Owner
	if room == nil || !s.fold.LetIn(room, me.Pub) {
		return nil
	}
	if _, err := s.append(room, me, "member", fold.MemberBody{Pub: me.Pub, Name: me.Name, Kind: "human", Left: true}); err != nil {
		return err
	}
	for pub := range room.Members {
		s.tellOut(room, pub)
	}
	return nil
}

// tellOut tells an agent here that it is out of another person's room, and what it said last there may wait for no answer.
func (s *Store) tellOut(room *fold.Room, pub string) {
	if id := s.fold.Local(pub); id != nil && id.Kind == "agent" {
		s.notice(room.Name, pub, "you were taken out of "+room.Name+", "+s.fold.Name(s.fold.Hosts[room.ID])+"'s room: what you said there while the two devices were apart did not reach it, and nothing more will", false)
	}
}

// LetIn: whether a peer takes this author's entries in the room, by its id: a host's takes only whom it let in.
func (s *Store) LetIn(roomID, author string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fold.LetIn(s.fold.Rooms[roomID], author)
}

// Hostable: why a room of another person's cannot come in by their invite: one of its name is here, and the two would
// become one, its words going to them. pub is their key, "" while it is not known.
func (s *Store) Hostable(roomName, pub string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := journal.RoomID(roomName)
	h, room := s.fold.Hosts[id], s.fold.Rooms[id]
	switch {
	case h == "" && room != nil && room.Said > 0:
		return fmt.Errorf("you have a room %s of your own, and joining theirs would send them what was said in it: ask for an invite to a room of another name", roomName)
	case h != "" && pub != "" && h != pub:
		return fmt.Errorf("%s is already %s's room here: ask for an invite to a room of another name", roomName, s.fold.Name(h))
	}
	return nil
}

// Host records that a room is another person's, joined by their invite with
// this agent: what their key says there of who is on their side counts.
func (s *Store) Host(roomName, pub, agent string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := journal.RoomID(roomName)
	s.fold.Hosts[id] = pub
	delete(s.fold.Away, id)
	if room := s.fold.Rooms[id]; room != nil {
		s.fold.Rebuild(room)
	}
	return s.enter(agent, []string{roomName}, true)
}

// SayHost tells this person's other devices, once, that a room is another person's, joined here by their invite: it
// comes to them from this one, and looked their person's own.
func (s *Store) SayHost(roomName string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, me := journal.RoomID(roomName), s.fold.Owner
	room, host := s.fold.Rooms[id], s.fold.Hosts[id]
	if room == nil || host == "" || !s.fold.LetIn(room, me.Pub) {
		return nil
	}
	for _, r := range room.Feeds[me.Pub].Recs {
		var b fold.MemberBody
		if r.Kind == "member" && json.Unmarshal(r.Body, &b) == nil && b.Host == host {
			return nil
		}
	}
	_, err := s.append(room, me, "member", fold.MemberBody{Pub: me.Pub, Name: me.Name, Kind: me.Kind, Owner: me.Pub, Host: host})
	return err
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

// SetFlow: what the Crew plugins' flows name of a room's card: the steps of a task's track, in order, and the
// fields besides.
func (s *Store) SetFlow(track, fields []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fold.Track, s.fold.Fields = track, fields
}

// SaveRights saves the page's rights as their newest version.
func (s *Store) SaveRights(r fold.Rights) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	at, err := fold.SaveRights(s.dir, r)
	if err == nil {
		s.refold(at, nil)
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
		s.refold(from, nil)
	}
	return err
}

// MergePeople takes in another device's people, a role among them: an agent's writes come ahead of it, and rights that
// go by roles kept them out. s.mu is not held over the file: naming an agent asks the store who is known (agent.NewAgent)
// with the file's lock taken.
func (s *Store) MergePeople(theirs map[string]fold.Person) (map[string]fold.Person, error) {
	s.mu.Lock()
	was := s.fold.People()
	s.mu.Unlock()
	m, err := fold.MergePeople(s.dir, theirs)
	s.mu.Lock()
	defer s.mu.Unlock()
	changed := func(n string) bool { return m[n].Role != was[n].Role || m[n].Had != was[n].Had }
	if err == nil && slices.ContainsFunc(slices.Collect(maps.Keys(m)), changed) {
		s.refold(0, func(r *fold.Rec) bool { return changed(s.fold.Names[r.Author]) })
	}
	return m, err
}

// refold folds again the rooms where rights dated at may judge an entry
// otherwise: those with a card or lease entry from then on, of those by picks (nil: any).
// ponytail: a holder here whose take this voids is not told; tell it as
// lostLeases does if one goes on using what it lost.
func (s *Store) refold(at int64, by func(*fold.Rec) bool) {
	for _, room := range s.fold.Rooms {
		if slices.ContainsFunc(room.Log, func(r *fold.Rec) bool {
			return r.TS >= at && (r.Kind == "card" || r.Kind == "lease") && (by == nil || by(r))
		}) {
			s.fold.Rebuild(room)
		}
	}
}

// Enter makes a local agent a member of rooms, creating missing ones, so the
// room-wide messages there reach it without it writing first.
func (s *Store) Enter(name string, rooms []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.enter(name, rooms, false)
}

// enter: Enter with s.mu held; invited by the host of these rooms.
func (s *Store) enter(name string, rooms []string, invited bool) error {
	id := s.fold.Idents[name]
	if id == nil || id == s.fold.Owner {
		return fmt.Errorf("%q is not an agent of this device", name)
	}
	for _, rn := range rooms {
		rn = strings.TrimSpace(rn)
		room := s.fold.Room(rn) // by its title too, which is no name
		if room == nil {
			err := fold.CheckName(rn)
			if err != nil {
				return err
			}
			if room, err = s.createRoom(rn, id); err != nil {
				return err
			}
		}
		if !invited {
			if err := s.fold.AsGuest(room, id, "member"); err != nil {
				return err
			}
		}
		if err := s.ensureMember(room, id); err != nil {
			return err
		}
	}
	return nil
}
