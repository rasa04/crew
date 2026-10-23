package store

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// The behaviour lock on the format: the fixture a build before the move to
// packages wrote, as the store folds it (see golden_test.go at the root).

var update = flag.Bool("update", false, "rewrite testdata/golden")

// testdata: the module's, beside the root package's tests.
var testdata = filepath.Join("..", "..", "testdata")

// fixtureNow: the bubble's clock as the golden files saw the fixture, after
// all it holds.
var fixtureNow = time.Date(2000, 1, 1, 6, 0, 0, 0, time.UTC)

// fixtureRooms: the fixture's rooms, as the golden files list them.
var fixtureRooms = []string{"TASK-1", "dans", "e2e", "joint", "main4", "noisy", "old"}

func golden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join(testdata, "golden", name)
	if *update {
		os.MkdirAll(filepath.Dir(path), 0o700)
		if err := os.WriteFile(path, []byte(got), 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		g, w := strings.Split(got, "\n"), strings.Split(string(want), "\n")
		for i := range max(len(g), len(w)) {
			if i >= len(g) || i >= len(w) || g[i] != w[i] {
				t.Fatalf("%s differs at line %d:\n got: %.400s\nwant: %.400s", path, i+1, at(g, i), at(w, i))
			}
		}
	}
}

func at(lines []string, i int) string {
	if i < len(lines) {
		return lines[i]
	}
	return "(end)"
}

func jsonLine(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "error: " + err.Error()
	}
	return string(b)
}

// openFixture opens a copy of the fixture at fixtureNow inside a bubble,
// trusting the keys its peers.json names as the daemon would. Loops' watch
// files are left out: what a watcher saw is the daemon's to add.
func openFixture(t *testing.T) (*Store, string) {
	t.Helper()
	time.Sleep(time.Until(fixtureNow))
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(filepath.Join(testdata, "fixture"))); err != nil {
		t.Fatal(err)
	}
	os.RemoveAll(filepath.Join(dir, "watch"))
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
	s, err := Open(dir, trust)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, dir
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
			say("entry %s", jsonLine(v))
		}
		for _, r := range s.Rooms() {
			say("rooms %s", jsonLine(r))
		}
		for _, name := range fixtureRooms {
			st, err := s.RoomState(name, 1000)
			if err != nil {
				t.Fatal(err)
			}
			say("room %s", jsonLine(steady(st)))
		}
		names := []string{"alice", "ali", "eva", "builder", "watch-x", "tester", "carol", "kim", "dan"}
		for _, n := range names {
			say("asks %s %s", n, jsonLine(s.OpenAsks(n)))
			say("resume %s %d", n, s.Resume(n))
		}
		say("person %s", jsonLine(s.PersonNames()))
		say("agents %s", jsonLine(s.LocalAgents()))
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
		golden(t, "store.txt", out.String())
	})
}

// same: the copy's file is the fixture's, byte for byte.
func same(t *testing.T, dir, name string) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(filepath.Join(testdata, "fixture", name))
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
