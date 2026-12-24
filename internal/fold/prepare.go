package fold

// What a write is checked against before it is signed: its kind's rules,
// the names it tags, the entries it points to, rights and roles, and the
// leases held and the line for them.

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rasa04/crew/internal/blob"
	"github.com/rasa04/crew/internal/journal"
)

// BusyError refuses a take: the resource is leased, or it is free but the
// first in line has its turn (no Holder; Until is when the turn ends).
type BusyError struct {
	Res    string
	Holder string
	Until  int64
	Note   string
	Room   string   // where it was taken, when that is not the room asked
	Ahead  []string // who is in line before the one refused

	Unqueued error // why the one refused is in no line, when it is not: a full disk
}

// Clock: a moment as a line says it to one reading now: the time alone today, its day before it on another, its year
// too in another. A lease of a day, or one taken while its device's clock ran ahead, read «until 03:53» as minutes away.
func Clock(ms int64) string {
	t, now := time.UnixMilli(ms), time.Now()
	switch {
	case t.Year() != now.Year():
		return t.Format("2006-01-02 15:04")
	case t.YearDay() != now.YearDay():
		return t.Format("01-02 15:04")
	}
	return t.Format("15:04")
}

func (e *BusyError) Error() string {
	s := fmt.Sprintf("%s is leased by %s until %s", e.Res, e.Holder, Clock(e.Until))
	switch {
	case e.Holder == "":
		who := "the next in line" // its turn may have passed to the one refused as it queued
		if len(e.Ahead) > 0 {
			who = e.Ahead[0]
		}
		s = fmt.Sprintf("%s is free, but it is %s's turn until %s", e.Res, who, time.UnixMilli(e.Until).Format("15:04:05"))
	case e.Room != "":
		s = fmt.Sprintf("%s is leased by %s in %s until %s", e.Res, e.Holder, e.Room, Clock(e.Until))
	}
	if e.Note != "" {
		s += " (" + e.Note + ")"
	}
	switch {
	case e.Unqueued != nil: // its turn will not come
		s += "; you are not in line for it, ask again later: " + e.Unqueued.Error()
	case len(e.Ahead) > 0:
		s += "; in line before you: " + strings.Join(e.Ahead, ", ") + "; you hear when it is your turn"
	}
	return s
}

// Prepare validates a write, id's entry of kind to the room named roomName
// at now, and returns its normalized body. The room is nil when it does not
// exist yet and the write is allowed to create it.
func (f *Fold) Prepare(id *Ident, kind, roomName string, body json.RawMessage, now int64) (*Room, any, error) {
	if kind == "answer" { // its room is its question's, found by id when none is named
		return f.prepareAnswer(id, roomName, body)
	}
	name := strings.TrimSpace(roomName)
	if r := f.Room(name); r != nil && r.Name != "" { // named by its title
		name = r.Name
	}
	if err := CheckName(name); err != nil {
		return nil, nil, err
	}
	room := f.Room(name)
	prepare := kinds[kind].prepare
	if prepare == nil {
		return nil, nil, fmt.Errorf("unsupported kind %q", kind)
	}
	if err := f.AsGuest(room, id, kind); err != nil {
		return nil, nil, err
	}
	b, err := prepare(f, write{id: id, kind: kind, name: name, room: room, body: body, now: now})
	if err != nil {
		return nil, nil, err
	}
	return room, b, nil
}

// AsGuest: why a write to a room joined by invite would reach no one there: its card and leases are its host's, and
// their Crew takes the words of this device's person and of the agents they let in alone.
func (f *Fold) AsGuest(room *Room, id *Ident, kind string) error {
	if !f.guestRoom(room) {
		return nil
	}
	switch kind {
	case "lease":
		return f.theirs(room)
	case "card", "mute", "archive": // prepareCard; how the room stands in their own list
		return nil
	}
	if f.Away[room.ID] {
		return fmt.Errorf("%s is %s's room, joined by invite on another device of yours: write there from that one", room.Name, f.Name(f.Hosts[room.ID]))
	}
	in, said := f.letIn(room, id.Pub)
	if !in && (said || !room.Members[id.Pub]) { // the host's word on an agent just invited is on its way
		return fmt.Errorf("%s is %s's room, and %s is not let in there: ask them for an invite for it", room.Name, f.Name(f.Hosts[room.ID]), id.Name)
	}
	return nil
}

// LetIn: whether the host of a room joined by invite takes entries of this key: this device's person's and the invited
// agents', until the host says they left; the host's own came from there, and this person's other devices are strangers
// to it. Any other room takes all.
func (f *Fold) LetIn(room *Room, pub string) bool {
	if !f.guestRoom(room) {
		return true
	}
	in, _ := f.letIn(room, pub)
	return in && f.Local(pub) != nil
}

// letIn: LetIn for a room joined by invite, and whether its host has said so.
func (f *Fold) letIn(room *Room, pub string) (in, said bool) {
	in = f.Kinds[pub] == "human"
	var at, over uint64 // of the two, what came here later: the host, who has no entry of over, may date a new invite before it
	for _, r := range room.Log {
		var b MemberBody
		if r.Kind == "member" && r.Author == f.Hosts[room.ID] && json.Unmarshal(r.Body, &b) == nil && b.Pub == pub {
			in, said, at = !b.Left, true, r.Pos
		} else if r.Author == f.Owner.Pub && f.TookOut(r) != "" {
			over = r.Pos
		}
	}
	if over > at {
		return false, true
	}
	return in, said
}

// TookOut: whom of this device's a room joined by invite is over for, by its host's word or, off when that was given, by
// this device's (Store.TakenOut).
func (f *Fold) TookOut(r *Rec) (pub string) {
	var b MemberBody
	if r.Kind != "member" || !f.guestRoom(r.Room) || json.Unmarshal(r.Body, &b) != nil || !b.Left {
		return ""
	}
	if r.Author == f.Hosts[r.Room.ID] && f.Local(b.Pub) != nil || r.Author == f.Owner.Pub && b.Pub == f.Owner.Pub {
		return b.Pub
	}
	return ""
}

func (f *Fold) theirs(room *Room) error {
	return fmt.Errorf("%s is %s's room: its card and leases are theirs. Talk, ask and answer there; what is yours to lease, lease in a room of your own", room.Name, f.Name(f.Hosts[room.ID]))
}

// A write is what a kind's prepare checks: who writes, of which kind, to
// the room named name (room nil until it exists), the body as sent, and when.
type write struct {
	id   *Ident
	kind string
	name string
	room *Room
	body json.RawMessage
	now  int64
}

func (f *Fold) prepareAnswer(id *Ident, roomName string, raw json.RawMessage) (*Room, any, error) {
	var b AnswerBody
	if err := strict(raw, &b); err != nil {
		return nil, nil, err
	}
	room, a, err := f.findAsk(roomName, b.Ask)
	if err != nil {
		return nil, nil, err
	}
	if err := f.AsGuest(room, id, "answer"); err != nil {
		return nil, nil, err
	}
	if a.AnsweredBy != "" {
		return nil, nil, fmt.Errorf("#%s is already answered by %s: %s", journal.Short(a.ID), f.Name(a.AnsweredBy), a.Answer)
	}
	// Its asker answers to close a question that no longer matters.
	if !f.Meant(a.To, id.Pub) && !slices.Contains(a.To, "all") && !f.SameHuman(a.Author, id.Pub) {
		return nil, nil, fmt.Errorf("#%s is addressed to %s", journal.Short(a.ID), strings.Join(a.To, ", "))
	}
	if b.Text = strings.TrimSpace(b.Text); b.Text == "" {
		return nil, nil, errors.New("empty answer")
	}
	b.Ask = a.ID
	return room, b, nil
}

func (f *Fold) prepareMsg(w write) (any, error) {
	var b MsgBody
	if err := strict(w.body, &b); err != nil {
		return nil, err
	}
	if b.Text = strings.TrimSpace(b.Text); b.Text == "" && len(b.Files) == 0 {
		return nil, errors.New("empty message")
	}
	if b.Edits != "" {
		return f.prepareEdit(w, b)
	}
	for i, file := range b.Files {
		file.Name = filepath.Base(strings.TrimSpace(file.Name))
		if !journal.IsHexID(file.Sha, 64) || file.Name == "." || file.Name == "" || !blob.Has(f.dir, blob.File(file.Sha, file.Name)) {
			return nil, fmt.Errorf("file %q is not uploaded here", file.Name)
		}
		b.Files[i] = file
	}
	var err error
	pick := b.Thread == "" && w.id.Kind == "agent"
	if b.Thread == "-" { // the room's feed, said so
		b.Thread = ""
	}
	if b.Thread != "" { // a thread is flat: a reply to a reply goes to the one it all hangs from
		if b.Thread, err = f.ThreadOf(w.room, b.Thread); err != nil {
			return nil, err
		}
	}
	if w.id.Kind != "loop" { // a loop's output is not its words ('@types/node'); its command addresses with --to
		tags, err := f.tagged(b.Text)
		if err != nil {
			return nil, err
		}
		if len(b.To) == 0 {
			b.To = tags
		} else if w.id.Kind == "human" { // the page names whom a reply quotes; tags in the text go too
			b.To = append(b.To, tags...)
		}
	}
	if b.To, err = f.CheckNames(b.To, w.room); err != nil {
		return nil, err
	}
	if pick && w.room != nil {
		b.Thread = f.replyThread(w.room, w.id.Pub, w.id.Name, b.To)
	} else if b.Thread != "" && w.id.Kind == "agent" {
		b.Thread = f.carried(w.room, w.id.Pub, w.id.Name, b.Thread, b.To)
	}
	if w.id.Kind == "agent" && w.room != nil { // words where a human waits on it reach them, tagged or not
		for _, t := range f.spokeTo(w.room, w.id.Pub, w.id.Name, nil) {
			if t.open && t.at == b.Thread && !slices.Contains(b.To, t.who) {
				b.To = append(b.To, t.who)
			}
		}
	}
	if len(b.To) == 0 && w.id.Kind == "human" && b.Thread != "" { // untagged in a thread, to those who speak in it
		b.To = f.threadPeople(w.room, b.Thread, w.id.Pub)
	}
	if len(b.To) == 0 && w.id.Kind == "human" {
		// Untagged, a human speaks to the room's responsible agent when its
		// card names one, else to everyone; a tag reaches anyone else.
		b.To = []string{"all"}
		if c, ok := w.room.cardOf("responsible"); ok && c != w.id.Name && f.Known(c) {
			b.To = []string{c}
		}
	}
	return b, nil
}

// prepareEdit checks a message that replaces the text of an earlier one: its
// writer's own, in this room; an edit of an edit is one more version of the
// first. It wakes no one: the writer tells of a correction in a message of its own.
func (f *Fold) prepareEdit(w write, b MsgBody) (any, error) {
	id, err := f.resolve(w.room, b.Edits)
	if err != nil {
		return nil, err
	}
	r := w.room.Log[slices.IndexFunc(w.room.Log, func(r *Rec) bool { return r.ID == id })]
	var was MsgBody
	if r.Kind != "msg" || json.Unmarshal(r.Body, &was) != nil {
		return nil, fmt.Errorf("#%s is not a message", journal.Short(id))
	}
	if !f.SameWriter(r.Author, w.id.Pub) {
		return nil, fmt.Errorf("#%s is %s's: only its writer edits it", journal.Short(id), f.Name(r.Author))
	}
	if b.Text == "" || len(b.Files) > 0 || len(b.To) > 0 || b.Thread != "" {
		return nil, errors.New("an edit is the message's new text alone: files, recipients and threads stay the message's")
	}
	return MsgBody{Text: b.Text, Edits: cmp.Or(was.Edits, id)}, nil
}

func (f *Fold) prepareAsk(w write) (any, error) {
	var b AskBody
	if err := strict(w.body, &b); err != nil {
		return nil, err
	}
	if b.Text = strings.TrimSpace(b.Text); b.Text == "" {
		return nil, errors.New("empty question")
	}
	var err error
	if len(b.To) == 0 {
		if b.To, err = f.tagged(b.Text); err != nil {
			return nil, err
		}
	}
	if b.To, err = f.CheckNames(b.To, w.room); err != nil {
		return nil, err
	}
	if len(b.To) == 0 {
		if w.id.Kind == "human" {
			return nil, errors.New("say who is asked: --to NAME, or @name in the text")
		}
		b.To = []string{f.Owner.Name}
	}
	if len(b.Options) > 10 {
		return nil, errors.New("at most 10 options")
	}
	if b.Thread == "-" { // the room's feed, said so
		b.Thread = ""
	} else if b.Thread == "" && w.id.Kind == "agent" && w.room != nil {
		b.Thread = f.replyThread(w.room, w.id.Pub, w.id.Name, b.To)
	}
	if b.Thread != "" {
		if b.Thread, err = f.ThreadOf(w.room, b.Thread); err != nil {
			return nil, err
		}
		if w.id.Kind == "agent" {
			b.Thread = f.carried(w.room, w.id.Pub, w.id.Name, b.Thread, b.To)
		}
	}
	if b.Replaces != "" {
		if b.Replaces, err = f.resolve(w.room, b.Replaces); err != nil {
			return nil, err
		}
		switch old := w.room.Asks[b.Replaces]; {
		case old == nil:
			return nil, fmt.Errorf("#%s is not a question", journal.Short(b.Replaces))
		case old.Author != w.id.Pub:
			return nil, fmt.Errorf("#%s is not your question", journal.Short(b.Replaces))
		case old.AnsweredBy != "":
			return nil, fmt.Errorf("#%s is already answered by %s: %s", journal.Short(old.ID), f.Name(old.AnsweredBy), old.Answer)
		}
	}
	if w.room != nil { // the same question twice would be two cards to answer
		to := slices.Sorted(slices.Values(b.To))
		for _, a := range w.room.Asks {
			if a.Author == w.id.Pub && a.AnsweredBy == "" && a.ID != b.Replaces && a.Text == b.Text && slices.Equal(slices.Sorted(slices.Values(a.To)), to) {
				return nil, fmt.Errorf("you already asked this: #%s; pass replaces to change it", journal.Short(a.ID))
			}
		}
	}
	return b, nil
}

func (f *Fold) prepareCard(w write) (any, error) {
	var b CardBody
	if err := strict(w.body, &b); err != nil {
		return nil, err
	}
	if len(b.Fields) == 0 {
		return nil, errors.New("no card fields")
	}
	if _, filed := b.Fields["folder"]; f.guestRoom(w.room) && !(filed && len(b.Fields) == 1 && w.id.Kind == "human") { // where it lies in their own list is the guest's
		return nil, f.theirs(w.room)
	}
	if w.room == nil && w.id.Kind != "human" && w.id.Name != "orchestrator" { // a card is a room's: an agent's would open one for a ticket no task is on
		return nil, fmt.Errorf("no room %q: an agent writes the card of a room there is; a task's room is opened by the human or the orchestrator", w.name)
	}
	// MRs are a ticket's task's: a room whose card names no ticket (research, talk) has none.
	if b.Fields["mr"] != "" {
		ticket, set := b.Fields["ticket"]
		if !set && w.room != nil {
			ticket = w.room.Card["ticket"].Val
		}
		if ticket == "" {
			return nil, errors.New("mr is for a task tied to a ticket: set the card's ticket first; a room without one has no MRs")
		}
	}
	{ // a field of its own past the room's few is refused; clearing one, or changing one there is, is anyone's
		extra := map[string]bool{}
		if w.room != nil {
			for k, c := range w.room.Card {
				if c.Val != "" && f.extraField(k) {
					extra[k] = true
				}
			}
		}
		added := false
		for k, v := range b.Fields {
			if f.extraField(k) {
				added = added || v != "" && !extra[k]
				extra[k] = v != ""
			}
		}
		n := 0
		for _, on := range extra {
			if on {
				n++
			}
		}
		if added && n > ExtraFields {
			return nil, fmt.Errorf("a room's card holds at most %d fields of its own: clear one, or put this in one there is (a value takes Markdown, lists on lines of their own)", ExtraFields)
		}
	}
	for k, v := range b.Fields {
		if k == "" || utf8.RuneCountInString(k) > 64 || len(v) > 4096 {
			return nil, fmt.Errorf("card field %q: key 1-64 chars, value up to 4 KiB", k)
		}
		if k == "topic" && (strings.Contains(v, "\n") || utf8.RuneCountInString(v) > TitleMax) {
			return nil, fmt.Errorf("the card's topic is the room's title: one line of at most %d characters", TitleMax)
		}
		if k == "wait" && (strings.Contains(v, "\n") || utf8.RuneCountInString(v) > WaitMax) {
			return nil, fmt.Errorf("the card's wait is one line of at most %d characters, the one thing your next step waits on (`rasa: принять тикет`): it stands under your name in the people's list and in the tree. Other open matters go in your journal; a decision a human owes, in ask", WaitMax)
		}
		if v != "" { // clearing a step is anyone's: it only takes it back
			if (k == "step" || k == "scheme" || k == "pipeline") && w.id.Kind != "human" && w.id.Name != "orchestrator" { // the name only the orchestrator's session joins under
				return nil, fmt.Errorf("the card's %s puts a room in the pipeline: only the human or the orchestrator sets it; a task's progress goes in its track's fields", k)
			}
			if err := f.refuse(w, "setting the card's "+k, func(r Rights) []string { return r.Card[k] }); err != nil {
				return nil, err
			}
		}
	}
	return b, nil
}

func (f *Fold) prepareTask(w write) (any, error) {
	var b TaskBody
	if err := strict(w.body, &b); err != nil {
		return nil, err
	}
	if w.room == nil { // a task's id named for its room would make a room of it
		for _, r := range f.Rooms {
			if id, err := f.resolveTask(r, w.name); err == nil {
				return nil, fmt.Errorf("no room %q: #%s is a task of %s; name that room, the task's id goes apart", w.name, journal.Short(id), r.Name)
			}
		}
	}
	b.Text = strings.TrimSpace(b.Text)
	if b.Task == "" {
		if b.Text == "" {
			return nil, errors.New("a new task needs a text")
		}
		b.State = cmp.Or(b.State, "working")
	} else {
		var err error
		if b.Task, err = f.resolveTask(w.room, b.Task); err != nil {
			return nil, err
		}
		b.State = cmp.Or(b.State, w.room.Tasks[b.Task].State)
	}
	if !slices.Contains(TaskStates, b.State) {
		return nil, fmt.Errorf("task state must be one of %s", strings.Join(TaskStates, ", "))
	}
	return b, nil
}

// prepareLease: w.name is the room the lease is written to, w.room nil until it exists.
func (f *Fold) prepareLease(w write) (any, error) {
	var b LeaseBody
	if err := strict(w.body, &b); err != nil {
		return nil, err
	}
	if b.Res = strings.TrimSpace(b.Res); b.Res == "" {
		b.Res = w.name
	}
	// A resource is one thing whichever room it is leased from: main4 held
	// in one room is busy in every other.
	l, where := f.ActiveLease(b.Res, w.now)
	switch b.Op {
	case "take":
		if err := f.refuse(w, "taking "+b.Res, func(r Rights) []string { return r.Lease[b.Res] }); err != nil {
			return nil, err
		}
		if b.TTL == 0 {
			b.TTL = DefaultTTL
		}
		if b.TTL < 1 || b.TTL > MaxTTL {
			return nil, errors.New("lease ttl must be 1s..24h")
		}
		if l != nil && l.Holder != w.id.Pub { // Post puts it in line
			busy := &BusyError{Res: b.Res, Holder: f.Name(l.Holder), Until: l.Until, Note: l.Note}
			if where != w.room {
				busy.Room = where.Name
			}
			return nil, busy
		}
		// Free, but the first in line has its turn: the rest wait theirs. The
		// human may take it any time.
		if t := f.TurnOf(b.Res, w.now); l == nil && w.id.Kind != "human" && t.Head < len(t.Line) && t.Line[t.Head].Pub != w.id.Pub {
			return nil, &BusyError{Res: b.Res, Until: t.End}
		}
		if l != nil && where != w.room { // a second lease would outlive a release
			return nil, fmt.Errorf("you hold %s in room %s; renew it there", b.Res, where.Name)
		}
	case "release":
		if own := LeaseIn(w.room, b.Res, w.now); own == nil || own.Holder != w.id.Pub {
			if l != nil && l.Holder == w.id.Pub {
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

// PipelineRoom: a room the pipeline keeps — a step's, a scheme's, or one its card
// puts there: a frame of its own for one job, never archived, unlike a task's
// room, which comes and goes.
func PipelineRoom(r *Room) bool {
	return r.Card["step"].Val != "" || r.Card["scheme"].Val != "" || r.Card["pipeline"].Val != ""
}

// preparePin: anyone in the room pins a message or a question of it, by its id or a prefix; an edit pins what it edits.
func (f *Fold) preparePin(w write) (any, error) {
	var b PinBody
	if err := strict(w.body, &b); err != nil {
		return nil, err
	}
	id, err := f.resolve(w.room, b.Entry)
	if err != nil {
		return nil, err
	}
	r := w.room.Log[slices.IndexFunc(w.room.Log, func(r *Rec) bool { return r.ID == id })]
	if r.Kind != "msg" && r.Kind != "ask" {
		return nil, fmt.Errorf("#%s is no message or question: only those are pinned", journal.Short(id))
	}
	var m MsgBody
	if json.Unmarshal(r.Body, &m) == nil && m.Edits != "" {
		id = m.Edits
	}
	return PinBody{Entry: id, On: b.On}, nil
}

// prepareMute checks both mute and archive: w.kind tells which.
func (f *Fold) prepareMute(w write) (any, error) {
	var b MuteBody
	if err := strict(w.body, &b); err != nil {
		return nil, err
	}
	if w.room == nil {
		return nil, fmt.Errorf("no room %q", w.name)
	}
	if w.id.Kind != "human" && !(w.kind == "archive" && w.id.Name == "orchestrator") { // an agent is woken by what is addressed to it: no room is too loud for it
		if w.kind == "archive" {
			return nil, errors.New("rooms are archived by their human or the orchestrator for them")
		}
		return nil, errors.New("rooms are muted by their human: an agent is woken only by what is addressed to it")
	}
	if w.kind == "archive" && b.On && PipelineRoom(w.room) {
		return nil, fmt.Errorf("%s is a pipeline room (its card's step, scheme or pipeline): it stays; clear that field to archive it", w.name)
	}
	return b, nil
}

// refuse: why w may not do what, by the rules rule picks from the rights
// saved last and from those in force now, which every device folds it by.
func (f *Fold) refuse(w write, what string, rule func(Rights) []string) error {
	return f.forbids(w.id.Kind, w.id.Name, what, rule, math.MaxInt64, w.now)
}

// tagged: the names a text tags. An @word near no name ('@return' in a pasted docblock) is no tag; one a letter off a
// name is a typo, refused with the name.
func (f *Fold) tagged(text string) ([]string, error) {
	var out []string
	for _, n := range Mentions(text) {
		if n == "all" || f.Known(n) {
			out = append(out, n)
			continue
		}
		for _, k := range f.KnownNames() {
			if near(n, k) {
				return nil, fmt.Errorf("unknown recipient %q; did you mean %s?", n, k)
			}
		}
	}
	return out, nil
}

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

// Mentions pulls @names out of a text; trailing dots and dashes are
// punctuation, and an address like user@host is not a mention. Lines in quotes
// and code are someone else's words or the machine's, and a link's address is
// an address: what the page shows as one of these (md, rich) tags no one, the
// rest does.
func Mentions(text string) []string {
	var out []string
	fence := "" // what opened the code block the line is in
	for l := range strings.SplitSeq(text, "\n") {
		t := strings.TrimSpace(l)
		rest := strings.TrimLeft(t, "`")
		ticks := t[:len(t)-len(rest)]
		switch {
		case fence != "":
			if rest == "" && len(ticks) >= len(fence) {
				fence = ""
			}
			continue
		case len(ticks) > 2 && !strings.Contains(rest, "`"): // ```a command``` with words after it opens nothing
			fence = ticks
			continue
		case strings.HasPrefix(t, ">"):
			continue
		}
		for _, m := range MentionRe.FindAllStringSubmatch(urlRe.ReplaceAllString(uncoded(l), " "), -1) {
			if n := strings.TrimRight(m[1], ".-_"); n != "" {
				out = append(out, n)
			}
		}
	}
	return out
}

var (
	urlRe   = regexp.MustCompile(`https?://[^\s<>()\]]+`)
	ticksRe = regexp.MustCompile("`+")
)

// uncoded is a line without its code spans: from a run of backticks to the next one as long.
func uncoded(l string) string {
	runs := ticksRe.FindAllStringIndex(l, -1)
	var out strings.Builder
	from := 0
	for len(runs) > 0 {
		open := runs[0]
		runs = runs[1:]
		i := slices.IndexFunc(runs, func(r []int) bool { return r[1]-r[0] == open[1]-open[0] })
		if i >= 0 {
			out.WriteString(l[from:open[0]] + " ")
			from, runs = runs[i][1], runs[i+1:]
		}
	}
	return out.String() + l[from:]
}

func strict(raw json.RawMessage, v any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return fmt.Errorf("bad body: %w", err)
	}
	return nil
}

// CheckNames normalizes recipients and rejects unknown ones: a typo must not
// silently send a message nobody will read. The refusal lists who is in room, when there is one: every name there
// ever was is hundreds, removed agents and old loops among them.
func (f *Fold) CheckNames(to []string, room *Room) ([]string, error) {
	var out []string
	for _, n := range to {
		n = strings.TrimPrefix(strings.TrimSpace(n), "@")
		if n == "" || slices.Contains(out, n) {
			continue
		}
		if n != "all" && !f.Known(n) {
			for _, k := range f.KnownNames() {
				if near(n, k) {
					return nil, fmt.Errorf("unknown recipient %q; did you mean %s?", n, k)
				}
			}
			if room == nil {
				return nil, fmt.Errorf("unknown recipient %q; known: %s", n, strings.Join(f.KnownNames(), ", "))
			}
			var in []string
			for pub := range room.Members {
				in = append(in, f.Name(pub))
			}
			slices.Sort(in)
			return nil, fmt.Errorf("unknown recipient %q; in %s: %s", n, room.Name, strings.Join(slices.Compact(in), ", "))
		}
		out = append(out, n)
	}
	return out, nil
}

// ThreadOf: the entry the thread of id hangs from; id may be any entry of it, or a prefix of one.
func (f *Fold) ThreadOf(room *Room, id string) (string, error) {
	id, err := f.resolve(room, id)
	if err != nil { // the room itself may not be there yet
		return "", err
	}
	return f.threadRoot(room, id), nil
}

// threadRoot: the entry a thread hangs from, for any entry of it: a reply's root, an answer's question, else id.
func (f *Fold) threadRoot(room *Room, id string) string {
	for _, r := range room.Log {
		if r.ID != id {
			continue
		}
		var b struct{ Thread, Ask string }
		json.Unmarshal(r.Body, &b)
		if (r.Kind == "msg" || r.Kind == "ask") && b.Thread != "" {
			return b.Thread
		}
		if r.Kind == "answer" && b.Ask != "" {
			return b.Ask
		}
		break
	}
	return id
}

// threadPeople: who spoke in a thread, its root's author first, but not who writes now nor a loop.
func (f *Fold) threadPeople(room *Room, root, me string) []string {
	var out []string
	id := []byte(root)
	for _, r := range room.Log {
		if r.ID != root && !bytes.Contains(r.Body, id) { // an entry of the thread names its root: the rest of the room is not read
			continue
		}
		var b struct{ Thread, Ask string }
		json.Unmarshal(r.Body, &b)
		if r.ID != root && b.Thread != root && !(r.Kind == "answer" && b.Ask == root) {
			continue
		}
		if n := f.Name(r.Author); r.Author != me && f.Kinds[r.Author] != "loop" && !slices.Contains(out, n) && !f.SameHuman(r.Author, me) {
			out = append(out, n)
		}
	}
	return out
}

// replyThread: where an agent's words to a human go when it names no thread. Talk goes on where the human's words
// stand: in the thread they said them in; under their question in the feed (a question, or words that ask, with a
// «?»); in the thread of the question they answered. A request in the feed — redo, sort, go on — is answered in the
// feed, where its result is seen: its agent edits what it redoes, or says it anew. Asked in several threads at once,
// it answers the newest still waiting, then the older ones. Thread "-", or words since the agent's own last line to a
// human in the feed, stay in the feed; its words to other agents there do not end the talk.
func (f *Fold) replyThread(room *Room, me, name string, to []string) string {
	ts := f.spokeTo(room, me, name, to)
	for _, t := range ts {
		if t.open {
			return t.at
		}
	}
	if len(ts) > 0 {
		return ts[0].at
	}
	return ""
}

// carried: a thread an agent names for its words to a human gives way to the place that human has since spoken to it
// in and still waits on it, when that is elsewhere: a thread id carried over from earlier talk, the reply to the
// newest words lands in the old thread and the human does not see it where they asked. Untagged words give way too:
// they are its answer to whoever waits on it. A thread they wait in too stands: asked in two threads, the agent
// answers each by its id. So does one they spoke in last: another agent brought it in there.
func (f *Fold) carried(room *Room, me, name, thread string, to []string) string {
	ts := f.spokeTo(room, me, name, to)
	if slices.ContainsFunc(ts, func(t talk) bool { return t.open && t.at == thread }) {
		return thread
	}
	for i := len(room.Log) - 1; i >= 0 && len(ts) > 0; i-- { // the human spoke there last: the agent was brought in since
		r := room.Log[i]
		if f.Kinds[r.Author] != "human" || r.Kind != "msg" && r.Kind != "ask" || !slices.ContainsFunc(ts, func(t talk) bool { return t.who == f.Name(r.Author) }) {
			continue
		}
		if f.threadRoot(room, r.ID) == thread {
			return thread
		}
		break
	}
	for _, t := range ts {
		if t.open && (len(to) == 0 || slices.Contains(to, t.who)) { // untagged, its words answer whoever waits on it
			return t.at
		}
	}
	return thread
}

// talk: where a human's words to an agent stand, as a reply to them is placed, whose they are, and whether they still
// wait on it there: it has said nothing in that place since.
type talk struct {
	at, who string
	open    bool
}

// spokeTo: the places a human spoke to an agent in since it last answered, the newest words first: the batch its next
// reply answers, ended by its own line before them. No such words, its line to a human in the feed since, or words
// to someone else than to: none.
func (f *Fold) spokeTo(room *Room, me, name string, to []string) (out []talk) {
	said := map[string]bool{} // the threads it spoke in since
	for i := len(room.Log) - 1; i >= 0; i-- {
		r := room.Log[i]
		mine := r.Author == me && (r.Kind == "msg" || r.Kind == "ask")
		if !mine && (f.Kinds[r.Author] != "human" || r.Kind != "answer" && !slices.Contains(r.To, name)) {
			continue // neither its own words nor a human's to it: the body is not read
		}
		var b struct{ Thread, Ask, Text string }
		json.Unmarshal(r.Body, &b)
		if mine {
			switch {
			case len(out) > 0:
				return out // words before it it answered then
			case b.Thread != "":
				said[b.Thread] = true
			case !f.toAgents(r.To):
				return nil // it spoke to a human in the feed since
			}
			continue
		}
		if f.Kinds[r.Author] != "human" {
			continue
		}
		var at string
		if (r.Kind == "msg" || r.Kind == "ask") && slices.Contains(r.To, name) {
			if b.Thread == "" && r.Kind == "msg" && !strings.Contains(b.Text, "?") {
				if len(out) > 0 {
					return out
				}
				return []talk{{"", f.Name(r.Author), true}} // a request in the feed: its result goes there
			}
			at = r.ID
		} else if a := room.Asks[b.Ask]; r.Kind == "answer" && a != nil && a.Author == me {
			at = a.ID
		} else {
			continue
		}
		who := f.Name(r.Author)
		if len(to) > 0 && !slices.Contains(to, who) {
			if len(out) == 0 {
				return nil // to someone else
			}
			continue
		}
		if at = f.threadRoot(room, at); !slices.ContainsFunc(out, func(t talk) bool { return t.at == at }) {
			out = append(out, talk{at, who, !said[at]})
		}
	}
	return out
}

// toAgents: words to agents or loops alone, none to a human nor to all.
func (f *Fold) toAgents(to []string) bool {
	return len(to) > 0 && !slices.ContainsFunc(to, func(n string) bool {
		k := f.Kinds[f.PubOf(n)]
		return k != "agent" && k != "loop"
	})
}

// resolve expands a short entry id within a room.
func (f *Fold) resolve(room *Room, prefix string) (string, error) {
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
	if found != "" {
		return found, nil
	}
	if id := f.again(prefix); id != "" {
		return f.resolve(room, id)
	}
	return "", fmt.Errorf("no entry #%s in %s", prefix, room.Name)
}

// again: the id an entry was said again under (Moved): its old one is in an agent's context, or on an open page.
func (f *Fold) again(prefix string) string {
	for old, id := range f.Moved {
		if strings.HasPrefix(old, prefix) {
			return id
		}
	}
	return ""
}

func (f *Fold) resolveTask(room *Room, prefix string) (string, error) {
	id, err := f.resolve(room, prefix)
	if err != nil {
		return "", err
	}
	if room.Tasks[id] == nil {
		return "", fmt.Errorf("#%s is not a task", journal.Short(id))
	}
	return id, nil
}

// findAsk finds an ask by short id, in one room or across all of them.
func (f *Fold) findAsk(roomName, prefix string) (*Room, *Ask, error) {
	prefix = strings.TrimPrefix(prefix, "#")
	if len(prefix) < 4 {
		return nil, nil, errors.New("ask id needs at least 4 characters")
	}
	if r := f.Room(roomName); r != nil { // called by its title
		roomName = r.Name
	}
	var (
		room *Room
		ask  *Ask
	)
	for _, r := range f.Rooms {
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
	if ask != nil {
		return room, ask, nil
	}
	if id := f.again(prefix); id != "" {
		return f.findAsk(roomName, id)
	}
	return nil, nil, fmt.Errorf("no question #%s", prefix)
}
