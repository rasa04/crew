package client

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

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
}

// Wrote is what its writer is told of a write: its line, and a message's id,
// which an edit of it names.
func Wrote(v store.View) string {
	if v.Kind == "msg" {
		return Line(v) + " #" + journal.Short(v.ID)
	}
	return Line(v)
}

// Line renders an event as a single line: a watcher sees one event per line.
func Line(v store.View) string {
	var b anyBody
	json.Unmarshal(v.Body, &b)
	var s strings.Builder
	fmt.Fprintf(&s, "%s [%s] ", time.UnixMilli(v.TS).Format("15:04"), v.Room)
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
		fmt.Fprintf(&s, "card by %s: %s", v.From, strings.ReplaceAll(strings.TrimSpace(CardText(b.Fields)), "\n", "; "))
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
			fmt.Fprintf(&s, "lease: %s took %s until %s", v.From, b.Res, time.UnixMilli(v.TS+b.TTL*1000).Format("15:04"))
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
		fmt.Fprintf(&s, "+ %s (%s)", b.Name, b.Kind)
	default:
		fmt.Fprintf(&s, "%s %s", v.From, v.Kind)
	}
	if v.New {
		s.WriteString(" (new room: check the name)")
	}
	return strings.NewReplacer("\r\n", " ⏎ ", "\n", " ⏎ ").Replace(s.String())
}

func CardText(card map[string]string) string {
	var s strings.Builder
	for _, k := range slices.Sorted(maps.Keys(card)) {
		fmt.Fprintf(&s, "%s=%s\n", k, card[k])
	}
	return s.String()
}

// PlaceText: where the room stands among rooms, a line each — the room heading its folder, the rooms in the folder it heads.
func PlaceText(st *store.RoomState) string {
	var s strings.Builder
	if st.Up != "" {
		fmt.Fprintf(&s, "in the folder of: %s\n", st.Up)
	}
	if len(st.Under) > 0 {
		fmt.Fprintf(&s, "rooms under it: %s\n", strings.Join(st.Under, ", "))
	}
	return s.String()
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
		fmt.Fprintf(&s, "lease: %s held by %s until %s", l.Res, l.Holder, time.UnixMilli(l.Until).Format("15:04"))
		if l.Note != "" {
			fmt.Fprintf(&s, " (%s)", l.Note)
		}
		s.WriteString("\n")
	}
	for _, a := range st.Asks {
		fmt.Fprintf(&s, "open question #%s %s → %s: %s", journal.Short(a.ID), a.From, strings.Join(a.To, ", "), a.Text)
		if len(a.Options) > 0 {
			fmt.Fprintf(&s, " [%s]", strings.Join(a.Options, " / "))
		}
		s.WriteString("\n")
	}
	for _, t := range st.Tasks {
		if fold.Terminal(t.State) && time.Since(time.UnixMilli(t.Updated)) > time.Hour {
			continue // done and over: an agent reads the room before every step
		}
		fmt.Fprintf(&s, "task #%s %s: %s %s — %s", journal.Short(t.ID), t.From, t.State, t.Progress, t.Title)
		if t.Text != "" && t.Text != t.Title {
			fmt.Fprintf(&s, " (%s)", t.Text)
		}
		s.WriteString("\n")
	}
	s.WriteString("---\n")
	for _, v := range st.Entries {
		var b fold.TaskBody
		if v.Kind == "task" && json.Unmarshal(v.Body, &b) == nil && b.Task != "" && !fold.Terminal(b.State) {
			continue // as on the page: a task's start and end, not its every step
		}
		s.WriteString(Line(v))
		s.WriteString("\n")
	}
	return s.String()
}
