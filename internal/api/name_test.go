package api

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/rasa04/crew/internal/fold"
)

// A name for a new task: an agent of Crew's own that sits idle is lent again, its last task's journal put aside
// and what came for it before not replayed; one in a room still open, one not yet joined, one just lent, or a
// plugin's role gets a new name.
func TestNameLendsAnIdleAgentAgain(t *testing.T) {
	d, c := startTest(t)
	name := func(role string) string {
		t.Helper()
		var out struct{ Name, Display, Gender string }
		if err := c.Post("/api/name", map[string]string{"role": role}, &out); err != nil || out.Name == "" || out.Display == "" || out.Gender == "" {
			t.Fatalf("name: %+v %v", out, err)
		}
		return out.Name
	}
	first := name("")
	if second := name(""); second == first {
		t.Fatalf("%s named twice before it joined", first)
	}
	if err := c.Post("/api/join", map[string]any{"name": first, "rooms": []string{"t1"}}, nil); err != nil {
		t.Fatal(err)
	}
	if got := name(""); got == first {
		t.Fatalf("%s lent again while its room t1 is open", first)
	}
	if _, err := c.Write("", "t1", "msg", fold.MsgBody{Text: "old news", To: []string{first}}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Write("", "t1", "archive", fold.MuteBody{On: true}); err != nil {
		t.Fatal(err)
	}
	if d.Store.Resume(first) == d.Store.Pos() {
		t.Fatal("nothing waits for the agent: the test would show nothing")
	}
	journal := filepath.Join(d.Dir, "journals", first+".md")
	os.MkdirAll(filepath.Dir(journal), 0o700)
	os.WriteFile(journal, []byte("the last task"), 0o600)

	if got := name("default"); got != first {
		t.Fatalf("named %s, want the idle %s again", got, first)
	}
	if _, err := os.Stat(journal); err == nil {
		t.Error("the last task's journal is still the agent's")
	}
	if aside, _ := filepath.Glob(filepath.Join(d.Dir, "journals", first+".*.md")); len(aside) != 1 {
		t.Errorf("the journal put aside: %v", aside)
	}
	if got, end := d.Store.Resume(first), d.Store.Pos(); got != end {
		t.Errorf("its next listener starts at %d of %d: the last task's news would wake the new one", got, end)
	}
	if got := name(""); got == first {
		t.Fatalf("%s lent twice in a row", first)
	}
	if got := name("tester"); got == first {
		t.Fatalf("%s lent to a plugin's role", first)
	}
}
