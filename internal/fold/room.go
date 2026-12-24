package fold

// What a device's entries fold into: its rooms, each with its feeds and log,
// members, card, leases and the line for them, questions, tasks, mutes and
// the files its entries name; how an entry of each kind folds, the same for
// the same entries on every device.

import (
	"cmp"
	"encoding/json"
	"slices"
	"strings"

	"github.com/rasa04/crew/internal/blob"
	"github.com/rasa04/crew/internal/journal"
)

// Rec is an entry as the fold keeps it: its line, its place in arrival
// order, its room and whom it is to.
type Rec struct {
	journal.Line
	Pos   uint64
	Room  *Room
	To    []string
	Via   string // peer that delivered it; empty when written here
	Plain bool   // its body is as its kind has it (Legible): a page reads the same entries over and over
}

// FeedHead is where an author's feed in a room stands, with its entries.
type FeedHead struct {
	journal.Head
	Recs []*Rec // the feed's entries, seq i+1 at i: a peer's tail is a slice, not a walk of the room
}

// Card is a card field, the newest write of it by (lamport, author).
type Card struct {
	Val     string
	Lamport uint64
	Author  string
	Since   int64  // ms: when the step was taken up — its state word became what it is, wait and run one stretch; a note keeps it
	At      int64  // ms: when it was last written, a note too
	By      string // who set it last: the one at it now
}

// stateWord: a track step's state, its value's first word; wait and run are one stretch, the step taken up and not
// yet done: a tester's time counts from taking the run, its wait for a build too.
func stateWord(v string) string {
	w, _, _ := strings.Cut(strings.TrimSpace(v), " ")
	if w == "wait" {
		return "run"
	}
	return w
}

// Ask is a question, open until answered or replaced.
type Ask struct {
	ID, Author, Text, Answer, AnsweredBy string
	ClosedBy                             string // the entry that answered or replaced it: the one the fold keeps
	To, Options                          []string
	TS                                   int64
}

// Task is where a task stands: the newest write by (lamport, author).
type Task struct {
	ID, Author, Title, State, Progress, Text string
	Updated                                  int64
	Lamport                                  uint64
	LWWAuthor                                string
}

// Room is a room as its entries fold, the same on every device that has them.
type Room struct {
	ID       string
	Name     string
	Log      []*Rec
	Said     int   // the entries people see: no service ones
	Last     int64 // ms: the newest of them
	Feeds    map[string]FeedHead
	Members  map[string]bool
	Came     map[string]*Rec // a member's key → the entry that brought it in: words to all that came before were not to it
	Card     map[string]Card
	Leases   map[string]*Lease
	past     map[string][]*Lease // leases that ended, two days back: another room's take may have landed on one (ActiveLease)
	Lines    map[string][]LineEv // res → the waits, turns let pass and takes here, a wait's life back: the line is folded from every room's (Line)
	Asks     map[string]*Ask
	Tasks    map[string]*Task
	Muted    map[string]bool
	Archived map[string]bool   // the keys of the humans who put the room away, until something new happens there
	Files    map[string]int64  // blob file → the time of the newest entry naming it
	Pinned   []string          // the entries pinned to the room's top, oldest pinned first
	Edited   map[string][]*Rec // a message → those that name it as the one they edit, whoever wrote them (SameWriter), oldest first
	Answers  map[string]*Ask   // an answer the fold kept → the question it closed
	Wakes    Wakes
}

// Wakes: how many of the log's first N entries would wake the person of this
// device, counted with the room muted by them or not, them in it or not, and
// so many keys known (the store's forMe). A rebuild counts anew.
type Wakes struct {
	N, Count, Known int
	Muted, In       bool
}

// cardOf reads a card field; a room not yet created has none.
func (r *Room) cardOf(k string) (string, bool) {
	if r == nil {
		return "", false
	}
	c, ok := r.Card[k]
	return c.Val, ok && c.Val != ""
}

func NewRoom(id string) *Room {
	return &Room{
		ID:       id,
		Feeds:    map[string]FeedHead{},
		Members:  map[string]bool{},
		Came:     map[string]*Rec{},
		Card:     map[string]Card{},
		Leases:   map[string]*Lease{},
		past:     map[string][]*Lease{},
		Lines:    map[string][]LineEv{},
		Asks:     map[string]*Ask{},
		Tasks:    map[string]*Task{},
		Muted:    map[string]bool{},
		Archived: map[string]bool{},
		Files:    map[string]int64{},
		Edited:   map[string][]*Rec{},
		Answers:  map[string]*Ask{},
	}
}

// Fold is what this device's entries fold into: the rooms, and who keys are.
type Fold struct {
	Roster
	Rooms   map[string]*Room // by id
	Track   []string         // the card fields of a task's way, in order, as the Crew plugins' flow names them: Crew has none of its own
	Fields  []string         // the card fields the plugins' flows name besides
	Missing map[string]bool  // blob files entries name that are not on this device: a round asks for them
	dir     string           // the store's: its blobs, rights.json and people.json
	byName  map[string]*Room
	Moved   map[string]string // an entry said again (the store's rejoin) → its new id
	refold  map[*Room]bool    // rooms where a key became another person's after its entries there were folded
	judged  uint64            // settingsGen as rights and people were read (judging)
	rights  []RightsVersion
	people  map[string]Person
}

// New is an empty fold of the store in dir.
func New(dir string) *Fold {
	return &Fold{
		Roster:  NewRoster(),
		Rooms:   map[string]*Room{},
		Missing: map[string]bool{},
		dir:     dir,
		byName:  map[string]*Room{},
		refold:  map[*Room]bool{},
	}
}

// Room finds a room by name, preferring the one whose id the name derives;
// rooms made before ids were derived are still found by name. A room opened by
// its title alone is found by that title too (its topic): its name is a hidden id.
func (f *Fold) Room(name string) *Room {
	if name == "" { // every room without a title has this one
		return nil
	}
	if r := f.Rooms[journal.RoomID(name)]; r != nil && r.Name == name {
		return r
	}
	if r := f.byName[name]; r != nil {
		return r
	}
	var found *Room
	for _, r := range f.Rooms { // ponytail: a scan of every room, an index by topic if rooms grow to thousands
		if r.Name == "" || r.Card["topic"].Val != name || r.Card["ticket"].Val != "" {
			continue
		}
		// This person's own first: a host titles their room as they like, and what is written by that title goes to them.
		if found == nil || f.guestRoom(found) && !f.guestRoom(r) || f.guestRoom(found) == f.guestRoom(r) && r.ID < found.ID {
			found = r
		}
	}
	return found
}

// Apply folds one entry into the room's derived state. It must give the same
// result for the same log order, so every rule here depends only on entries,
// and on the rights and roles every device of the person trades.
func (f *Fold) Apply(r *Rec) {
	room := r.Room
	for _, file := range blob.Of(r.Raw) { // whoever wrote it: a guest's check and a round go by the room's files
		if _, ok := room.Files[file]; !ok && !blob.Has(f.dir, file) {
			f.Missing[file] = true
		}
		room.Files[file] = max(room.Files[file], r.TS)
	}
	if !Service(r.Kind) {
		room.Said, room.Last = room.Said+1, r.TS
	}
	// Another person's in the room talks there: its card, leases and name stay
	// the host's, however its entries are ordered (RefoldGuests).
	if (r.Kind == "card" || r.Kind == "lease" || r.Kind == "wait" || r.Kind == "room") && f.Other[r.Author] && !f.hostSide(room, r.Author) {
		return
	}
	// So on the guest's own device: a lease of theirs, held here alone, would be a stand taken twice (applyCard: the card).
	if (r.Kind == "lease" || r.Kind == "wait") && f.guestRoom(room) && !f.hostSide(room, r.Author) {
		return
	}
	if !Service(r.Kind) {
		delete(room.Muted, r.Author)            // writing in a room is coming back to it
		if r.Kind == "msg" || r.Kind == "ask" { // so for a room put away; others' work there is not, nor an answer, given from anywhere
			for k := range room.Archived {
				if f.SameHuman(k, r.Author) {
					delete(room.Archived, k)
				}
			}
		}
	}
	if apply := kinds[r.Kind].apply; apply != nil {
		apply(f, room, r)
	}
}

// A kind is what the fold does with entries of one kind: prepare checks a
// write of it and gives its body as stored, past Prepare's checks for every
// kind; apply folds one into its room, past Apply's rules for every kind.
type kind struct {
	prepare func(f *Fold, w write) (any, error)
	apply   func(f *Fold, room *Room, r *Rec)
}

// kinds: an entry of a kind not here folds nothing, and a kind without a
// prepare is not written through Post: the store writes rooms, members and
// waits itself, and Prepare checks an answer before its room is known.
var kinds = map[string]kind{
	"room":    {apply: (*Fold).applyRoom},
	"member":  {apply: (*Fold).applyMember},
	"mute":    {prepare: (*Fold).prepareMute, apply: (*Fold).applyMute},
	"archive": {prepare: (*Fold).prepareMute, apply: (*Fold).applyArchive},
	"msg":     {prepare: (*Fold).prepareMsg, apply: (*Fold).applyMsg},
	"ask":     {prepare: (*Fold).prepareAsk, apply: (*Fold).applyAsk},
	"answer":  {apply: (*Fold).applyAnswer},
	"card":    {prepare: (*Fold).prepareCard, apply: (*Fold).applyCard},
	"task":    {prepare: (*Fold).prepareTask, apply: (*Fold).applyTask},
	"lease":   {prepare: (*Fold).prepareLease, apply: (*Fold).applyLease},
	"wait":    {apply: (*Fold).applyWait},
	"pin":     {prepare: (*Fold).preparePin, apply: (*Fold).applyPin},
}

func (f *Fold) applyPin(room *Room, r *Rec) {
	var b PinBody
	if json.Unmarshal(r.Body, &b) == nil && b.Entry != "" {
		room.Pinned = slices.DeleteFunc(room.Pinned, func(id string) bool { return id == b.Entry })
		if b.On {
			room.Pinned = append(room.Pinned, b.Entry)
		}
	}
}

func (f *Fold) applyRoom(room *Room, r *Rec) {
	var b RoomBody
	// The first room entry names it. Not checked against roomID(name):
	// rooms from before ids came from names keep theirs. One joined by invite is: under another name its host would get
	// what is written to a room of this person's.
	if json.Unmarshal(r.Body, &b) == nil && room.Name == "" && !(f.guestRoom(room) && journal.RoomID(b.Name) != room.ID) {
		room.Name = b.Name
		// Twins made apart before ids came from names: the lesser id is
		// the name's, whichever came first, here and after a restart.
		if cur, taken := f.byName[b.Name]; !taken || room.ID < cur.ID {
			f.byName[b.Name] = room
		}
	}
}

func (f *Fold) applyMember(room *Room, r *Rec) {
	// Only this person's devices say who someone is; in a room joined by
	// invite its host says who is on the other side, never who is on this,
	// the host's other devices and their agents included (Store.vouch).
	var b MemberBody
	if json.Unmarshal(r.Body, &b) != nil {
		return
	}
	hosted, ours := r.Author == f.Hosts[room.ID], f.Mine(b.Pub) || f.Mine(b.Owner)
	host := hosted && !ours
	if b.Vouch && !hosted {
		return // the host's devices have the entry it repeats: that one counts
	}
	if b.Host != "" && f.Devices[r.Author] && f.Hosts[room.ID] == "" {
		f.Hosts[room.ID], f.Away[room.ID], f.refold[room] = b.Host, true, true
	}
	if hosted || r.Author == f.Owner.Pub || f.Devices[r.Author] { // who is in the room its host says of either side
		if b.Left { // what it said here stays: whose it is, and on which side, may be news to a guest let in since
			delete(room.Members, b.Pub)
		} else if !room.Members[b.Pub] && (!hosted || host || room.Came[b.Pub] != nil) { // an agent here that was not brought in from here is not theirs to wake
			room.Members[b.Pub], room.Came[b.Pub] = true, r
		}
	}
	if r.Author == f.Owner.Pub || f.Devices[r.Author] || host {
		other, side, guest := f.Other[b.Pub], f.Side[b.Pub], f.Guests[b.Pub]
		if b.Guest || host {
			f.Other[b.Pub] = true
		}
		if host && !b.Guest && (!b.Left || b.Owner == r.Author || f.Side[b.Owner] == r.Author) { // a guest's leave is not marked one's
			f.Side[b.Pub] = r.Author
		}
		if b.Guest && !host {
			f.Guests[b.Pub] = true
		}
		if other != f.Other[b.Pub] || side != f.Side[b.Pub] || guest != f.Guests[b.Pub] { // what it wrote, here or elsewhere, may have been judged a stranger's
			for _, wrote := range f.Rooms {
				if wrote.Feeds[b.Pub].Seq > 0 {
					f.refold[wrote] = true
				}
			}
		}
		if _, known := f.Names[b.Pub]; !known {
			if host && (!NameRe.MatchString(b.Name) || Reserved(b.Name) || f.ownPerson(b.Name)) {
				b.Name = journal.Short(b.Pub) // the host's word: no one on their side speaks here as this person, nor as Crew
			}
			f.Names[b.Pub] = b.Name
			f.Kinds[b.Pub] = b.Kind
		}
		if b.Owner != "" && b.Owner != b.Pub && !(host && f.Guests[b.Pub]) {
			f.OwnerOf[b.Pub] = b.Owner
		}
	}
}

func (f *Fold) applyMute(room *Room, r *Rec) {
	var b MuteBody
	if k := f.Kinds[r.Author]; k == "agent" || k == "loop" {
		return // an agent's mute from before agents could not mute: it hears what is addressed to it
	}
	if json.Unmarshal(r.Body, &b) == nil {
		if b.On {
			room.Muted[r.Author] = true
		} else {
			delete(room.Muted, r.Author)
		}
	}
}

func (f *Fold) applyArchive(room *Room, r *Rec) {
	// Per person, not per key or login: the same human on another device
	// sees it, and takes it back, too.
	// The orchestrator puts a room away, or brings it back, for its human.
	var b MuteBody
	who := r.Author
	if f.Kinds[who] == "agent" && f.Names[who] == "orchestrator" {
		who = f.OwnerOf[who]
	}
	if f.Kinds[who] == "human" && json.Unmarshal(r.Body, &b) == nil {
		for k := range room.Archived {
			if f.SameHuman(k, who) {
				delete(room.Archived, k)
			}
		}
		if b.On {
			room.Archived[who] = true
		}
	}
}

func (f *Fold) applyMsg(room *Room, r *Rec) {
	var b MsgBody
	if json.Unmarshal(r.Body, &b) == nil {
		r.To = b.To
		if b.Edits != "" {
			room.Edited[b.Edits] = append(room.Edited[b.Edits], r)
		}
	}
}

func (f *Fold) applyAsk(room *Room, r *Rec) {
	var b AskBody
	if json.Unmarshal(r.Body, &b) == nil {
		r.To = b.To
		room.Asks[r.ID] = &Ask{ID: r.ID, Author: r.Author, Text: b.Text, To: b.To, Options: b.Options, TS: r.TS}
		if old := room.Asks[b.Replaces]; old != nil && old.Author == r.Author && old.AnsweredBy == "" {
			old.Answer, old.AnsweredBy, old.ClosedBy = "replaced by #"+journal.Short(r.ID), r.Author, r.ID
		}
	}
}

func (f *Fold) applyAnswer(room *Room, r *Rec) {
	var b AnswerBody
	if json.Unmarshal(r.Body, &b) == nil {
		// Another person answers only what was asked of them, or of everyone, and closes what they asked; the host's
		// Crew has let in what its side answers.
		if a := room.Asks[b.Ask]; a != nil && a.AnsweredBy == "" && (!f.Other[r.Author] || a.Author == r.Author || f.hostSide(room, r.Author) || slices.Contains(a.To, f.Names[r.Author]) || slices.Contains(a.To, "all")) {
			a.Answer, a.AnsweredBy, a.ClosedBy = b.Text, r.Author, r.ID
			room.Answers[r.ID] = a
		}
	}
}

func (f *Fold) applyCard(room *Room, r *Rec) {
	var b CardBody
	if json.Unmarshal(r.Body, &b) == nil {
		for k, v := range b.Fields {
			if v != "" && f.voids(r, func(rs Rights) []string { return rs.Card[k] }) {
				return // the whole write, as Prepare refuses it
			}
		}
		for k, v := range b.Fields {
			if k != "folder" && f.guestRoom(room) && !f.hostSide(room, r.Author) {
				continue
			}
			if cur, ok := room.Card[k]; !ok || journal.Newer(r.Lamport, r.Author, cur.Lamport, cur.Author) {
				c := Card{Val: v, Lamport: r.Lamport, Author: r.Author, Since: r.TS, At: r.TS, By: f.Names[r.Author]}
				if ok && cur.Val != "" && v != "" && stateWord(cur.Val) == stateWord(v) {
					c.Since = cur.Since
				}
				room.Card[k] = c
			}
		}
	}
}

func (f *Fold) applyTask(room *Room, r *Rec) {
	var b TaskBody
	if json.Unmarshal(r.Body, &b) != nil {
		return
	}
	id := b.Task
	if id == "" {
		id = r.ID
	}
	t := room.Tasks[id]
	if t == nil {
		t = &Task{ID: id, Author: r.Author, Title: b.Text}
		room.Tasks[id] = t
	}
	if journal.Newer(r.Lamport, r.Author, t.Lamport, t.LWWAuthor) {
		t.State, t.Progress, t.Updated, t.Lamport, t.LWWAuthor = b.State, b.Progress, r.TS, r.Lamport, r.Author
		if b.Text != "" {
			t.Text = b.Text
		}
	}
}

func (f *Fold) applyLease(room *Room, r *Rec) {
	// Expiry is judged by the entry's own timestamp, so replay ignores the
	// current clock. A take that lands on someone else's live lease loses.
	var b LeaseBody
	if json.Unmarshal(r.Body, &b) != nil || b.Op == "take" && f.voids(r, func(rs Rights) []string { return rs.Lease[b.Res] }) {
		return
	}
	l := room.Leases[b.Res]
	active := l != nil && l.Until > r.TS
	switch b.Op {
	case "take":
		room.inLine(b.Res, r, WaitBody{}, true) // it has what it waited for, held or lost
		if !active || l.Holder == r.Author {
			since, from := r.Lamport, r.TS
			if active { // a renewal keeps its place
				since, from = l.Since, l.From
			} else if l != nil {
				room.ended(b.Res, l, r.TS)
			}
			// A ttl below zero, as no build writes it, would wrap past the clock's end and hold for good.
			room.Leases[b.Res] = &Lease{Holder: r.Author, Until: r.TS + max(0, min(b.TTL, MaxTTL))*1000, Note: b.Note, Since: since, From: from}
		}
	case "release":
		if active && l.Holder == r.Author {
			l.Gone, l.GoneAt = r.Lamport, r.TS
			room.ended(b.Res, l, r.TS)
			delete(room.Leases, b.Res)
		}
	}
}

func (f *Fold) applyWait(room *Room, r *Rec) {
	var b WaitBody
	if json.Unmarshal(r.Body, &b) == nil {
		room.inLine(cmp.Or(b.Of, b.Res), r, b, b.Pass != 0)
	}
}

// Rebuild replays a room's log from scratch, so every node with the same
// entries derives the same leases, cards, questions and tasks.
func (f *Fold) Rebuild(room *Room) {
	fresh := NewRoom(room.ID)
	fresh.Log, fresh.Feeds = room.Log, room.Feeds
	*room = *fresh // files too: the replay below names them again
	for _, r := range room.Log {
		r.To = nil
		f.Apply(r)
	}
}

// RefoldGuests folds again the rooms where a key became another person's after
// its entries there were folded: one it dated before its admission counts as
// another person's, the same after a restart and on every device.
func (f *Fold) RefoldGuests() {
	for range 2 { // in a room just known for another person's, the first tells who is on their side
		rooms := f.refold
		f.refold = map[*Room]bool{}
		for room := range rooms {
			f.Rebuild(room)
		}
	}
	clear(f.refold) // two hosts may each call one key theirs, over and over
}

// guestRoom: the room is another person's, joined by their invite.
func (f *Fold) guestRoom(room *Room) bool { return room != nil && f.Hosts[room.ID] != "" }

// hostSide: the key is the invite's host's in a room this device joined by
// one: theirs, their agent's, or one they vouched for as their own.
func (f *Fold) hostSide(room *Room, k string) bool {
	h := f.Hosts[room.ID]
	return h != "" && (k == h || f.OwnerOf[k] == h || f.Side[k] == h)
}
