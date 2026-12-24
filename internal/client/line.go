package client

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/rasa04/crew/internal/blob"
	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/journal"
	"github.com/rasa04/crew/internal/platform"
	"github.com/rasa04/crew/internal/store"
)

type anyBody struct {
	Text, Thread, Ask, Task, State, Progress, Res, Op, Note, Name, Kind, Replaces, Edits string
	To, Options                                                                          []string
	Fields                                                                               map[string]string
	Files                                                                                []blob.FileRef
	TTL                                                                                  int64
	Left                                                                                 bool
}

// Wrote is what its writer is told of a write: its line, and a message's id,
// which an edit of it names.
func Wrote(v store.View) string {
	l := Line(v)
	if v.Kind == "msg" {
		l += " #" + journal.Short(v.ID)
	}
	if len(v.Deaf) > 0 {
		l += "\n(not listening now: " + strings.Join(v.Deaf, ", ") + ": they get it once their session listens again)"
	}
	return l
}

// toldRunes: how much of its own words a writer is told back.
const toldRunes = 80

// Told is Wrote for the one who wrote it: of its own words the start alone, by which it knows them, with what is news
// to it — when, to whom, the id, the thread they landed in, the files. The whole text went back with every send, a
// second copy of each message in its writer's context.
func Told(v store.View) string {
	var m map[string]json.RawMessage
	var text string
	if json.Unmarshal(v.Body, &m) == nil && json.Unmarshal(m["text"], &text) == nil {
		if r := []rune(text); len(r) > toldRunes {
			m["text"], _ = json.Marshal(string(r[:toldRunes]) + "…")
			v.Body, _ = json.Marshal(m)
		}
	}
	return Wrote(v)
}

// Line renders an event as a single line: a watcher sees one event per line. One of another day than today says its
// date before its time, in one word (a mod reads a line by its first): what waited days for a name is not today's.
func Line(v store.View) string {
	at := time.UnixMilli(v.TS)
	if at.Format(time.DateOnly) != time.Now().Format(time.DateOnly) {
		return line(v, at.Format("2006-01-02T15:04"))
	}
	return line(v, at.Format("15:04"))
}

// line: Line, its time as at says it.
func line(v store.View, at string) string {
	var b anyBody
	json.Unmarshal(v.Body, &b)
	var s strings.Builder
	fmt.Fprintf(&s, "%s [%s] ", at, v.Room)
	to := ""
	if len(b.To) > 0 {
		to = " → " + strings.Join(b.To, ", ")
	}
	switch v.Kind {
	case "msg":
		text, rest := blob.PlacedPictures(platform.Home(), b.Text, b.Files)
		fmt.Fprintf(&s, "%s%s: %s", v.From, to, text)
		if b.Thread != "" {
			fmt.Fprintf(&s, " (thread #%s)", journal.Short(b.Thread))
		}
		if b.Edits != "" { // the newest text of an earlier message
			fmt.Fprintf(&s, " (edits #%s)", journal.Short(b.Edits))
		}
		// Files by their path on this device, which an agent can read.
		for _, f := range rest {
			p := blob.Path(platform.Home(), blob.File(f.Sha, f.Name))
			if !blob.Has(platform.Home(), blob.File(f.Sha, f.Name)) {
				p = "not on this device yet"
			}
			fmt.Fprintf(&s, " [file %s, %s, %d KB: %s]", f.Name, f.Type, (f.Size+1023)/1024, p)
		}
	case "ask":
		fmt.Fprintf(&s, "? %s%s: %s", v.From, to, b.Text)
		if len(b.Options) > 0 {
			fmt.Fprintf(&s, " [%s]", strings.Join(b.Options, " / "))
		}
		fmt.Fprintf(&s, " #%s", journal.Short(v.ID))
		if b.Thread != "" {
			fmt.Fprintf(&s, " (thread #%s)", journal.Short(b.Thread))
		}
		if b.Replaces != "" {
			fmt.Fprintf(&s, " (replaces #%s)", journal.Short(b.Replaces))
		}
	case "answer":
		verb := "✓ " + v.From + " on"
		if v.Asked != nil && v.Asked.From == v.From { // its asker closing it: a withdrawal, not a yes
			verb = "✕ " + v.From + " withdrew"
		}
		fmt.Fprintf(&s, "%s #%s", verb, journal.Short(b.Ask))
		if v.Asked != nil {
			q, _, _ := strings.Cut(v.Asked.Text, "\n")
			fmt.Fprintf(&s, " «%s»", q)
		}
		fmt.Fprintf(&s, ": %s", b.Text)
	case "card":
		fmt.Fprintf(&s, "card by %s: %s", v.From, strings.NewReplacer(more, " ⏎ ", "\n", "; ").Replace(strings.TrimSpace(CardText(b.Fields))))
	case "task":
		id := b.Task
		if id == "" {
			id = v.ID
		}
		fmt.Fprintf(&s, "task #%s %s: %s", journal.Short(id), v.From, b.State)
		if b.Progress != "" {
			fmt.Fprintf(&s, " %s", b.Progress)
		}
		if b.Text != "" {
			fmt.Fprintf(&s, " — %s", b.Text)
		}
	case "lease":
		if b.Op == "take" {
			fmt.Fprintf(&s, "lease: %s took %s until %s", v.From, b.Res, fold.Clock(v.TS+b.TTL*1000))
			if b.Note != "" {
				fmt.Fprintf(&s, " (%s)", b.Note)
			}
		} else {
			fmt.Fprintf(&s, "lease: %s released %s", v.From, b.Res)
		}
	case "notice":
		fmt.Fprintf(&s, "crew: %s", b.Text)
	case "room":
		fmt.Fprintf(&s, "room created by %s", v.From)
	case "member":
		if b.Left { // this device's person, in a room joined by invite (store.RoomState)
			fmt.Fprintf(&s, "%s was taken out of the room: what is said here since does not reach it", b.Name)
		} else {
			fmt.Fprintf(&s, "+ %s (%s)", b.Name, b.Kind)
		}
	default:
		fmt.Fprintf(&s, "%s %s", v.From, v.Kind)
	}
	if v.New {
		s.WriteString(" (new room: check the name)")
	}
	return oneLine(s.String())
}

// oneLine keeps what one said on its line: past a line break, or a character that moves a terminal's cursor, its text
// could draw a line of another's, the human's among them.
func oneLine(s string) string {
	return strings.ReplaceAll(plain(s), "\n", " ⏎ ")
}

// plain: s without what moves a terminal's cursor or gives it orders; its line breaks, of any kind, are \n.
func plain(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\t' && r != '\n' {
			return -1
		}
		return r
	}, strings.NewReplacer("\r\n", "\n", "\r", "\n", "\u2028", "\n", "\u2029", "\n").Replace(s))
}

// more begins each further line of a card's field.
const more = "\n    "

// CardText: a card, its fields from the edge and the further lines of one under it: a list is read, and written again,
// as the list it is, and a line in the card of another person's room, checked by no one here, passes for no one's words.
func CardText(card map[string]string) string {
	var s strings.Builder
	for _, k := range slices.Sorted(maps.Keys(card)) {
		s.WriteString(strings.ReplaceAll(plain(k+"="+card[k]), "\n", more) + "\n")
	}
	return s.String()
}

// PlaceText: where the room stands among rooms — the rooms over it from the top, then the rooms in the folder it
// heads, each with what it is about; rooms tree draws the whole branch.
func PlaceText(st *store.RoomState) string {
	var s strings.Builder
	if len(st.Path) > 0 {
		s.WriteString(oneLine(fmt.Sprintf("path: %s › %s", strings.Join(st.Path, " › "), st.Name)) + "\n") // a folder may be named by a title
	}
	if len(st.Under) > 0 {
		s.WriteString("rooms under it:\n")
		for _, n := range st.Under {
			fmt.Fprintf(&s, "  %s\n", WithTopic(n, st.Topics[n]))
		}
	}
	return s.String()
}

// WithTopic: a room's name and its title after it, when it has one.
func WithTopic(name, topic string) string {
	if topic == "" {
		return name
	}
	return name + " — " + oneLine(topic)
}

// TreeText draws the rooms as their folders hold them, a room a line under the room heading its folder (a folder no
// room heads stands as «name/»). at: a room's branch alone — the rooms over it, then it and all under it, put away
// ones too; the whole tree ("" or "*") leaves out what is put away. A line: name — topic [responsible; put away; waits: …].
func TreeText(rooms []store.RoomInfo, at string) (string, error) {
	at = strings.TrimPrefix(at, "*")
	by := map[string]store.RoomInfo{}
	for _, r := range rooms {
		by[r.Name] = r
	}
	up := func(n string) string {
		if r, ok := by[n]; ok {
			if r.Folder != n {
				return r.Folder
			}
			return ""
		}
		if i := strings.LastIndex(n, "/"); i > 0 {
			return n[:i]
		}
		return ""
	}
	nodes := map[string]bool{}
	for _, r := range rooms {
		for n := r.Name; n != "" && !nodes[n]; n = up(n) {
			nodes[n] = true
		}
	}
	kids, roots := map[string][]string{}, []string{}
	for n := range nodes {
		if p := up(n); p != "" && nodes[p] {
			kids[p] = append(kids[p], n)
		} else {
			roots = append(roots, n)
		}
	}
	live := map[string]bool{} // in use: not put away, or over a room that is not
	for _, r := range rooms {
		for n := r.Name; !r.Archived && n != "" && !live[n]; n = up(n) {
			live[n] = true
		}
	}
	line := func(n string) string {
		r, ok := by[n]
		if !ok {
			return oneLine(n) + "/"
		}
		var tags []string
		if r.Responsible != "" {
			tags = append(tags, r.Responsible)
		}
		if r.Archived {
			tags = append(tags, "put away")
		}
		if w, _, _ := strings.Cut(r.Wait, "\n"); w != "" {
			if rs := []rune(w); len(rs) > 80 {
				w = string(rs[:80]) + "…"
			}
			tags = append(tags, "waits: "+w)
		}
		s := WithTopic(n, r.Topic)
		if len(tags) > 0 {
			s += " [" + strings.Join(tags, "; ") + "]"
		}
		return oneLine(s) // a card's responsible and wait are anyone's words, as its folder's name above
	}
	var s strings.Builder
	drawn := map[string]bool{} // once each: folders named in a loop would go round for good
	var walk func(n string, depth int, all bool)
	walk = func(n string, depth int, all bool) {
		if drawn[n] || !all && !live[n] {
			return
		}
		drawn[n] = true
		fmt.Fprintf(&s, "%s%s\n", strings.Repeat("  ", depth), line(n))
		ks := slices.Sorted(slices.Values(kids[n]))
		for _, k := range ks {
			walk(k, depth+1, all)
		}
	}
	if at == "" {
		slices.Sort(roots)
		for _, n := range append(roots, slices.Sorted(maps.Keys(nodes))...) { // then those in a loop, under no root
			walk(n, 0, false)
		}
		return s.String(), nil
	}
	if i := slices.IndexFunc(rooms, func(r store.RoomInfo) bool { return r.Topic == at }); !nodes[at] && i >= 0 { // by its title, as other commands take a room
		at = rooms[i].Name
	}
	if !nodes[at] {
		return "", fmt.Errorf("no room %q", at)
	}
	var path []string
	for n := up(at); n != "" && nodes[n] && !slices.Contains(path, n) && n != at; n = up(n) {
		path = append([]string{n}, path...)
	}
	for i, n := range path {
		drawn[n] = true
		fmt.Fprintf(&s, "%s%s\n", strings.Repeat("  ", i), line(n))
	}
	walk(at, len(path), true)
	return s.String(), nil
}

func LeaseText(l store.LeaseView) string {
	line := fmt.Sprintf("%s held by %s until %s", l.Res, l.Holder, fold.Clock(l.Until))
	if l.Note != "" {
		line += fmt.Sprintf(" (%s)", l.Note)
	}
	return oneLine(line)
}

func RoomText(st *store.RoomState) string {
	var s strings.Builder
	fmt.Fprintf(&s, "# %s\n", st.Name)
	if len(st.Members) > 0 {
		var names []string
		for _, m := range st.Members {
			n := m.Name
			if m.Display != "" { // people call it so: «Ким» is orchestrator
				n += " (" + m.Display + ")"
			}
			if m.Kind == "loop" {
				n += " (loop)"
			}
			if m.Muted {
				n += " (muted)"
			}
			if m.Remote {
				n += " (another device)"
			}
			names = append(names, n)
		}
		fmt.Fprintf(&s, "here: %s\n", strings.Join(names, ", "))
	}
	if len(st.Card) > 0 {
		s.WriteString("card:\n")
		for l := range strings.SplitSeq(strings.TrimSpace(CardText(st.Card)), "\n") {
			fmt.Fprintf(&s, "  %s\n", l)
		}
	}
	s.WriteString(PlaceText(st))
	for _, l := range st.Leases {
		s.WriteString("lease: " + LeaseText(l) + "\n")
	}
	for _, a := range st.Asks {
		line := fmt.Sprintf("open question #%s %s → %s: %s", journal.Short(a.ID), a.From, strings.Join(a.To, ", "), a.Text)
		if len(a.Options) > 0 {
			line += fmt.Sprintf(" [%s]", strings.Join(a.Options, " / "))
		}
		s.WriteString(oneLine(line) + "\n")
	}
	for _, t := range st.Tasks {
		if fold.Terminal(t.State) && time.Since(time.UnixMilli(t.Updated)) > time.Hour {
			continue // done and over: an agent reads the room before every step
		}
		line := fmt.Sprintf("task #%s %s: %s %s — %s", journal.Short(t.ID), t.From, t.State, t.Progress, t.Title)
		if t.Text != "" && t.Text != t.Title {
			line += fmt.Sprintf(" (%s)", t.Text)
		}
		s.WriteString(oneLine(line) + "\n")
	}
	s.WriteString("---\n")
	// A line of its own for each day the entries turn to, none over a room of today alone: the times below it are that
	// day's, and a date in every line would cost a read of a long room a thousand tokens.
	day := time.Now().Format("2006-01-02 Mon")
	for _, v := range st.Entries {
		var b fold.TaskBody
		if v.Kind == "task" && json.Unmarshal(v.Body, &b) == nil && b.Task != "" && !fold.Terminal(b.State) {
			continue // as on the page: a task's start and end, not its every step
		}
		at := time.UnixMilli(v.TS)
		if d := at.Format("2006-01-02 Mon"); d != day {
			day = d
			s.WriteString(d + "\n")
		}
		s.WriteString(line(v, at.Format("15:04")))
		s.WriteString("\n")
	}
	return s.String()
}
