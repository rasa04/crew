package client

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/golden"
	"github.com/rasa04/crew/internal/store"
	"github.com/rasa04/crew/internal/store/storetest"
)

// TestMain prints times in UTC: the golden files hold them.
func TestMain(m *testing.M) {
	time.Local = time.UTC
	os.Exit(m.Run())
}

// How read, watch and their tools print the fixture: a line per entry, every
// kind, a notice and a room's first write among them; each room as read
// shows it, and its card.
func TestFixtureLines(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, dir := storetest.OpenFixture(t)
		t.Setenv("CREW_HOME", dir)
		var out strings.Builder
		all, sb := s.Subscribe(store.Filter{}, 0)
		s.Unsubscribe(sb)
		for _, n := range []string{"builder", "eva"} { // their notices, from the mailbox
			got, sb := s.Subscribe(store.Filter{For: n}, s.Pos())
			s.Unsubscribe(sb)
			all = append(all, got...)
		}
		first := all[0]
		first.New = true
		for _, v := range append(all, first) {
			out.WriteString(Line(v) + "\n")
		}
		for _, name := range golden.Rooms {
			st, err := s.RoomState(name, 30)
			if err != nil {
				t.Fatal(err)
			}
			out.WriteString(RoomText(storetest.Steady(st)))
			out.WriteString("card " + name + ":\n" + CardText(st.Card))
		}
		golden.Check(t, "lines.txt", strings.ReplaceAll(out.String(), dir, "$CREW_HOME"))
	})
}

func TestReadLeavesOutOldTasksAndTheirSteps(t *testing.T) {
	old := time.Now().Add(-2 * time.Hour).UnixMilli()
	body := func(b fold.TaskBody) json.RawMessage { j, _ := json.Marshal(b); return j }
	st := &store.RoomState{Name: "r",
		Tasks: []store.TaskView{{ID: "aaaa1111", State: "completed", Title: "old build", Updated: old}, {ID: "bbbb2222", State: "working", Title: "deploy", Updated: old}},
		Entries: []store.View{
			{Kind: "task", ID: "bbbb2222", Body: body(fold.TaskBody{State: "working", Text: "deploy"})},
			{Kind: "task", Body: body(fold.TaskBody{Task: "bbbb2222", State: "working", Progress: "3/10"})},
			{Kind: "task", Body: body(fold.TaskBody{Task: "bbbb2222", State: "failed", Text: "no disk"})},
		}}
	got := RoomText(st)
	if strings.Contains(got, "old build") || strings.Contains(got, "3/10") || !strings.Contains(got, "working  — deploy") || !strings.Contains(got, "no disk") {
		t.Fatal(got)
	}
}
