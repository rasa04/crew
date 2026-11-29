package store

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rasa04/crew/internal/golden"
)

// The behaviour lock on the format: the fixture a build before the move to
// packages wrote, as the store folds it.

// openFixture opens a copy of the fixture at golden.Now inside a bubble,
// trusting the keys its peers.json names as the daemon would. Loops' watch
// files are left out: what a watcher saw is the daemon's to add.
func openFixture(t *testing.T) (*Store, string) {
	t.Helper()
	time.Sleep(time.Until(golden.Now))
	dir := t.TempDir()
	golden.CopyFixture(t, dir)
	os.RemoveAll(filepath.Join(dir, "watch"))
	s, err := Open(dir, trustOf(t, dir))
	if err != nil {
		t.Fatal(err)
	}
	s.SetFlow(testTrack, nil)
	t.Cleanup(func() { s.Close() })
	return s, dir
}

// trustOf: the keys a store's peers.json names, trusted as the daemon would.
func trustOf(t testing.TB, dir string) Trust {
	t.Helper()
	var cfg struct {
		Allow []string
		Dial  []struct{ Pub, Room string }
	}
	b, err := os.ReadFile(filepath.Join(dir, "peers.json"))
	if err == nil {
		err = json.Unmarshal(b, &cfg)
	}
	if err != nil {
		t.Fatal(err)
	}
	trust := Trust{Devices: cfg.Allow, Hosts: map[string]string{}}
	for _, p := range cfg.Dial {
		if p.Room != "" {
			trust.Hosts[p.Room] = p.Pub
		} else {
			trust.Devices = append(trust.Devices, p.Pub)
		}
	}
	return trust
}

// The fixture as the store folds it: positions, feeds, every entry as
// clients see it, rooms, their state, questions, cursors, waits and whom
// each entry wakes. Opening it writes nothing.
func TestFixtureStore(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, dir := openFixture(t)
		var out strings.Builder
		say := func(format string, a ...any) {
			out.WriteString(strings.TrimRight(fmt.Sprintf(format, a...), "\n") + "\n")
		}
		say("pos %d", s.Pos())
		heads := s.Heads()
		for _, room := range sortedKeys(heads) {
			for _, author := range sortedKeys(heads[room]) {
				say("head %s %s %d", room, author, heads[room][author])
			}
		}
		all, sb := s.Subscribe(Filter{}, 0)
		s.Unsubscribe(sb)
		for _, v := range all {
			say("entry %s", golden.JSONLine(v))
		}
		for _, r := range s.Rooms() {
			say("rooms %s", golden.JSONLine(r))
		}
		for _, name := range golden.Rooms {
			st, err := s.RoomState(name, 1000)
			if err != nil {
				t.Fatal(err)
			}
			say("room %s", golden.JSONLine(steady(st)))
		}
		names := []string{"alice", "ali", "eva", "builder", "watch-x", "tester", "carol", "kim", "dan"}
		for _, n := range names {
			say("asks %s %s", n, golden.JSONLine(s.OpenAsks(n)))
			say("resume %s %d", n, s.Resume(n))
		}
		say("person %s", golden.JSONLine(s.PersonNames()))
		say("agents %s", golden.JSONLine(s.LocalAgents()))
		if err := s.SaveWaits(); err != nil {
			t.Fatal(err)
		}
		for _, f := range []string{"waits.json", "order"} {
			same(t, dir, f)
		}
		feeds, _ := filepath.Glob(filepath.Join(dir, "rooms", "*", "*.jsonl"))
		if len(feeds) == 0 {
			t.Fatal("no feeds")
		}
		for _, f := range feeds {
			same(t, dir, strings.TrimPrefix(f, dir+string(filepath.Separator)))
		}
		for _, n := range names { // last: a listener takes its mailbox
			got, sb := s.Subscribe(Filter{For: n}, 0)
			s.Unsubscribe(sb)
			for _, v := range got {
				say("for %s %d %s %s", n, v.Pos, v.Kind, v.ID)
			}
		}
		golden.Check(t, "store.txt", out.String())
	})
}

// same: the copy's file is the fixture's, byte for byte.
func same(t *testing.T, dir, name string) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(filepath.Join(golden.Dir, "fixture", name))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("%s changed:\n got: %.300s\nwant: %.300s", name, got, want)
	}
}

// steady orders a room's members by name past the humans: RoomState puts
// humans first and leaves an agent and a loop in no order of their own.
func steady(st *RoomState) *RoomState {
	slices.SortStableFunc(st.Members, func(a, b MemberView) int {
		if (a.Kind == "human") != (b.Kind == "human") {
			return map[bool]int{true: -1, false: 1}[a.Kind == "human"]
		}
		return strings.Compare(a.Name, b.Name)
	})
	return st
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
