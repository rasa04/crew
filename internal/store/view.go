package store

// What tools and the page read: the rooms and each one's place among them,
// a room's state, a thread, a search.

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"unicode"

	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/journal"
)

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
	Deaf  []string        `json:"deaf,omitempty"`  // agents of this device this write is to and nobody listens for now: told its writer, who may wait on them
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

func (s *Store) view(r *fold.Rec) View {
	v := View{Pos: r.Pos, ID: r.ID, Room: r.Room.Name, From: s.fold.Name(r.Author), Kind: r.Kind, TS: r.TS, Body: r.Body, Raw: r.Raw, via: r.Via}
	if !r.Plain {
		if body := fold.Legible(r.Kind, r.Body); bytes.Equal(body, r.Body) {
			r.Plain = true // the line's own bytes, not a copy of them
		} else {
			v.Body = body
		}
	}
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
	out := []AskView{}
	for _, r := range s.fold.Rooms {
		for _, a := range r.Asks {
			if a.AnsweredBy == "" && s.asked(a, name) {
				v := s.askView(a)
				v.Room = r.Name
				out = append(out, v)
			}
		}
	}
	slices.SortFunc(out, byTime)
	return out
}

// byTime: questions oldest first; of one moment, by id: read again they stand as they stood.
func byTime(a, b AskView) int { return cmp.Or(cmp.Compare(a.TS, b.TS), strings.Compare(a.ID, b.ID)) }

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
		waits := false // a question to the person brings the room back while it waits
		for _, a := range r.Asks {
			waits = waits || a.AnsweredBy == "" && s.asked(a, s.fold.Owner.Name)
		}
		info := RoomInfo{Name: r.Name, Archived: !waits && s.away(r), Folder: r.Card["folder"].Val, Responsible: r.Card["responsible"].Val, Topic: r.Card["topic"].Val, Step: r.Card["step"].Val, Scheme: r.Card["scheme"].Val, Pipeline: r.Card["pipeline"].Val, Wait: r.Card["wait"].Val, Dropped: r.Card["dropped"].Val}
		moved := int64(0)
		for _, k := range s.fold.Track {
			c := r.Card[k]
			moved = max(moved, c.At)
			if c.Val != "" {
				if info.Track == nil {
					info.Track = map[string]string{}
				}
				info.Track[k] = c.Val
			}
		}
		if info.Track != nil {
			info.Moved = moved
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
		info.Entries, info.Last = r.Said, r.Last
		info.ForMe = s.forMe(r)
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
	slices.SortFunc(out, func(a, b RoomInfo) int { // where no one has spoken yet, by name: read again they stand as they stood
		return cmp.Or(cmp.Compare(b.Last, a.Last), strings.Compare(a.Name, b.Name))
	})
	return out
}

// forMe counts a room's entries that would wake the person of this device, as
// the room is muted and its people are known now, not as they were: only what
// the log grew by, until one of those changes. A key once known keeps its name
// and its kind, so how many are known tells whether more are.
func (s *Store) forMe(r *fold.Room) int {
	f := s.fold
	was, now := r.Wakes, fold.Wakes{Muted: r.Muted[f.Owner.Pub], In: r.Members[f.Owner.Pub], Known: len(f.Names) + len(f.Other) + len(f.Devices)}
	if was.Muted == now.Muted && was.In == now.In && was.Known == now.Known && was.N <= len(r.Log) {
		now.N, now.Count = was.N, was.Count
	}
	for _, e := range r.Log[now.N:] {
		if !fold.Service(e.Kind) && s.match(Filter{For: f.Owner.Name}, e) {
			now.Count++
		}
	}
	now.N = len(r.Log)
	r.Wakes = now
	return now.Count
}

// Led is a room an agent of this device leads: the agent, and since when.
type Led struct {
	Agent string
	From  int64 // ms: when the card first named it responsible
}

// LedRooms: the rooms an agent of this device leads, each with since when. A room may be older than that, of another
// agent's or no one's till then, while this one was at other work.
func (s *Store) LedRooms() map[string]Led {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]Led{}
	for _, r := range s.fold.Rooms {
		n := r.Card["responsible"].Val
		if id := s.fold.Idents[n]; r.Name == "" || id == nil || id.Kind != "agent" || len(r.Log) == 0 {
			continue
		}
		l := Led{n, r.Card["responsible"].Since}
		for _, e := range r.Log {
			var b fold.CardBody
			if e.Kind == "card" && json.Unmarshal(e.Body, &b) == nil && b.Fields["responsible"] == n {
				l.From = min(l.From, e.TS)
				break
			}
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
	name = room.Name // it may be called by its title
	st := &RoomState{Name: name, Members: []MemberView{}, Card: map[string]string{}, Leases: []LeaseView{}, Asks: []AskView{}, Tasks: []TaskView{}, Pinned: []PinView{}}
	people, names := map[string]bool{}, s.fold.People()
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
	// People first, then the rest by name, the same at every read: the page
	// draws a feed anew when its room's members change.
	sort.Slice(st.Members, func(i, j int) bool {
		a, b := st.Members[i], st.Members[j]
		if ah, bh := a.Kind == "human", b.Kind == "human"; ah != bh {
			return ah
		}
		return a.Name < b.Name
	})
	for k, v := range room.Card {
		if v.Val != "" {
			st.Card[k] = v.Val
			if slices.Contains(s.fold.Track, k) {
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
	slices.SortFunc(st.Asks, byTime)
	for _, t := range room.Tasks {
		st.Tasks = append(st.Tasks, TaskView{ID: t.ID, From: s.fold.Name(t.Author), Title: t.Title, State: t.State, Progress: t.Progress, Text: t.Text, Updated: t.Updated})
	}
	sort.Slice(st.Tasks, func(i, j int) bool {
		a, b := st.Tasks[i], st.Tasks[j]
		if fold.Terminal(a.State) != fold.Terminal(b.State) {
			return !fold.Terminal(a.State)
		}
		return a.Updated > b.Updated || a.Updated == b.Updated && a.ID < b.ID
	})
	st.Tasks = st.Tasks[:min(len(st.Tasks), 20)]
	for _, id := range room.Pinned {
		i := slices.IndexFunc(room.Log, func(r *fold.Rec) bool { return r.ID == id })
		if i < 0 {
			continue
		}
		r := room.Log[i]
		var b, edit struct{ Text, Thread string }
		json.Unmarshal(r.Body, &b)
		for _, e := range slices.Backward(room.Edited[id]) { // its writer's edit alone, as the feed shows it
			if s.fold.SameWriter(r.Author, e.Author) && journal.Before(&r.Entry, &e.Entry) {
				json.Unmarshal(e.Body, &edit)
				b.Text = edit.Text
				break
			}
		}
		st.Pinned = append(st.Pinned, PinView{ID: id, From: s.fold.Name(r.Author), Kind: r.Kind, TS: r.TS, Text: b.Text, Thread: b.Thread})
	}
	// Service entries are bookkeeping; Members already shows who is here. That this person is no more in another's room is not.
	st.Entries = []View{}
	me := s.fold.Owner.Pub
	out := !s.fold.LetIn(room, me)
	for i := len(room.Log) - 1; i >= 0 && len(st.Entries) < limit; i-- {
		if r := room.Log[i]; !fold.Service(r.Kind) || out && s.fold.TookOut(r) == me {
			st.Entries = append(st.Entries, s.view(r))
		}
	}
	slices.Reverse(st.Entries)
	return st, nil
}

// threadKeys: what a body names another entry of its thread by.
var threadKeys = [][]byte{[]byte(`"thread":`), []byte(`"ask":`), []byte(`"edits":`)}

// Thread: an entry of a room and what was said in the thread it hangs from, oldest first: the root, the replies,
// and a question's answer. id may be any entry of the thread, or a prefix of one.
func (s *Store) Thread(name, id string) ([]View, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	room := s.fold.Room(name)
	if room == nil {
		return nil, fmt.Errorf("no room %q", name)
	}
	root, err := s.fold.ThreadOf(room, id)
	if err != nil {
		return nil, err
	}
	out, in := []View{}, map[string]bool{} // in: the thread's entries so far; an answer to a question of it, or an edit of its words, is of it too
	for _, r := range room.Log {
		if r.ID != root && !slices.ContainsFunc(threadKeys, func(k []byte) bool { return bytes.Contains(r.Body, k) }) {
			continue // it names no other entry: the rest of the room is not read
		}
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

// under: InFolder with s.mu held. A folder sits in another by its name, «A/B» in A, or by its head's card. A room of
// another person's, joined by their invite, is under none: a link to the folder is this person's, the room is not.
func (s *Store) under(head, room string) bool {
	if room == head {
		return true
	}
	if at := s.fold.Room(room); at == nil || s.fold.Hosts[at.ID] != "" { // it may be called by its title
		return false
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
	log, names, edits, err := s.logOf(name) // read without the lock, nothing of s.fold: a long room takes a third of a second
	if err != nil {
		return nil, err
	}
	want := lowerRunes(strings.TrimSpace(q))
	hits := []Hit{}
	if len(want) == 0 {
		return hits, nil
	}
	depth, n := map[string]int{}, 0
	for i := len(log) - 1; i >= 0; i-- {
		if r := log[i]; !fold.Service(r.Kind) {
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
	for _, r := range log { // oldest first: an edit comes after what it edits
		if r.Kind != "msg" && r.Kind != "ask" && r.Kind != "answer" {
			continue
		}
		var b struct{ Text, Edits, Ask string }
		json.Unmarshal(r.Body, &b)
		if o := byID[b.Edits]; o != nil && edits[r.ID] { // the page shows the newest words in the message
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
		hits = append(hits, Hit{ID: x.r.ID, At: x.at, From: names[x.r.Author], TS: x.r.TS, Depth: d, Text: line})
	}
	return hits, nil
}

// logOf gives what reads a room without the lock: its entries as they are now, whose words never change, the names of
// their writers, and which of them edit a message that is theirs to edit.
func (s *Store) logOf(name string) (log []*fold.Rec, names map[string]string, edits map[string]bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	room := s.fold.Room(name)
	if room == nil {
		return nil, nil, nil, fmt.Errorf("no room %q", name)
	}
	names, edits = map[string]string{}, map[string]bool{}
	for pub := range room.Feeds {
		names[pub] = s.fold.Name(pub)
	}
	for _, r := range room.Log {
		for _, e := range room.Edited[r.ID] {
			edits[e.ID] = s.fold.SameWriter(r.Author, e.Author)
		}
	}
	return slices.Clone(room.Log), names, edits, nil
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

// InRooms: this device's agents, each with whether it is in one of rooms. One look for all of them: asked agent by
// agent, each look waited its turn behind everyone writing.
func (s *Store) InRooms(rooms map[string]bool) map[string]bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]bool{}
	for n, id := range s.fold.Idents {
		if id.Kind != "agent" {
			continue
		}
		out[n] = false
		for _, r := range s.fold.Rooms {
			if rooms[r.Name] && r.Members[id.Pub] {
				out[n] = true
				break
			}
		}
	}
	return out
}

// asked: the question is to name, under whatever name its person goes by, or to everyone.
func (s *Store) asked(a *fold.Ask, name string) bool {
	return slices.Contains(a.To, name) || slices.Contains(a.To, "all") || s.fold.Meant(a.To, s.fold.PubOf(name))
}

// away: this device's human put the room away.
func (s *Store) away(r *fold.Room) bool {
	for k := range r.Archived {
		if s.fold.SameHuman(k, s.fold.Owner.Pub) {
			return true
		}
	}
	return false
}
