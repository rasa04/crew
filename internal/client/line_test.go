package client

import (
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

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
