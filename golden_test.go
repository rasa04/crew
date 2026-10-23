package main

// Behaviour locks: what Crew writes to disk, tells peers, answers over HTTP
// and MCP and prints, checked against files the build before the move to
// packages recorded. testdata/fixture is a data directory that build wrote
// (made-up people, a clock inside a synctest bubble); testdata/golden holds
// what it read from it. go test -update rewrites the golden files: only for
// a change meant to show there.

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/platform"
)

var update = flag.Bool("update", false, "rewrite testdata/golden")

// fixtureNow: the bubble's clock as the golden files saw the fixture, after
// all it holds.
var fixtureNow = time.Date(2000, 1, 1, 6, 0, 0, 0, time.UTC)

// fixtureRooms: the fixture's rooms, as the golden files list them.
var fixtureRooms = []string{"TASK-1", "dans", "e2e", "joint", "main4", "noisy", "old"}

func golden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", "golden", name)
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

// copyFixture puts a copy of the fixture in dir, to open and change.
func copyFixture(t *testing.T, dir string) {
	t.Helper()
	if err := os.CopyFS(dir, os.DirFS(filepath.Join("testdata", "fixture"))); err != nil {
		t.Fatal(err)
	}
}

func jsonLine(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "error: " + err.Error()
	}
	return string(b)
}

// openFixture opens a copy of the fixture at fixtureNow inside a bubble.
// Loops' watch files are left out: what a watcher saw is the daemon's to
// add to a room's tasks.
func openFixture(t *testing.T) (*Store, string) {
	t.Helper()
	time.Sleep(time.Until(fixtureNow))
	dir := t.TempDir()
	copyFixture(t, dir)
	os.RemoveAll(filepath.Join(dir, "watch"))
	cfg, err := loadPeers(dir)
	if err != nil {
		t.Fatal(err)
	}
	s, err := Open(dir, cfg.trust())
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
	want, err := os.ReadFile(filepath.Join("testdata", "fixture", name))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("%s changed:\n got: %.300s\nwant: %.300s", name, got, want)
	}
}

// How read, watch and their tools print the fixture: a line per entry, every
// kind, a notice and a room's first write among them; each room as read
// shows it, and its card.
func TestFixtureLines(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, dir := openFixture(t)
		t.Setenv("CREW_HOME", dir)
		var out strings.Builder
		all, sb := s.Subscribe(Filter{}, 0)
		s.Unsubscribe(sb)
		for _, n := range []string{"builder", "eva"} { // their notices, from the mailbox
			got, sb := s.Subscribe(Filter{For: n}, s.Pos())
			s.Unsubscribe(sb)
			all = append(all, got...)
		}
		first := all[0]
		first.New = true
		for _, v := range append(all, first) {
			out.WriteString(lineOf(v) + "\n")
		}
		for _, name := range fixtureRooms {
			st, err := s.RoomState(name, 30)
			if err != nil {
				t.Fatal(err)
			}
			out.WriteString(roomText(steady(st)))
			out.WriteString("card " + name + ":\n" + cardText(st.Card))
		}
		golden(t, "lines.txt", strings.ReplaceAll(out.String(), dir, "$CREW_HOME"))
	})
}

// A daemon on the fixture: the JSON the page reads a room and the rooms by,
// and what the commands the Claude mod parses print.
func TestFixtureDaemon(t *testing.T) {
	dir, err := os.MkdirTemp("", "vf") // short: a unix socket's path is capped
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	copyFixture(t, dir)
	os.Remove(filepath.Join(dir, "loops.json")) // a loop would run and write
	t.Setenv("CREW_HOME", dir)
	t.Setenv("CREW_UI_ADDR", "127.0.0.1:0")
	t.Setenv("CREW_SHARE_ADDR", "127.0.0.1:0")
	d, err := startDaemon(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.close)
	c, err := dial(dir)
	if err != nil {
		t.Fatal(err)
	}
	var api strings.Builder
	var raw json.RawMessage
	if err := c.get("/api/rooms", &raw); err != nil {
		t.Fatal(err)
	}
	api.WriteString("rooms " + string(raw) + "\n")
	for _, name := range fixtureRooms {
		st, err := c.room(name, 100)
		if err != nil {
			t.Fatal(err)
		}
		api.WriteString("room " + jsonLine(steady(st)) + "\n")
	}
	golden(t, "api.txt", api.String())

	var cli strings.Builder
	down := regexp.MustCompile(`down: [^,;\n]*`) // a dial's error is the network's words
	for _, args := range [][]string{{"rights"}, {"agents"}, {"person", "eva"}, {"person", "alice"}, {"rooms"}, {"peer"}} {
		got, err := stdout(t, func() error { return run(args) })
		if err != nil {
			got += "error: " + err.Error() + "\n"
		}
		cli.WriteString("$ crew " + strings.Join(args, " ") + "\n" + down.ReplaceAllString(got, "down: …"))
	}
	golden(t, "cli.txt", cli.String())
}

// stdout runs f and gives what it printed.
func stdout(t *testing.T, f func() error) (string, error) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	keep := os.Stdout
	os.Stdout = w
	got := make(chan []byte)
	go func() { b, _ := io.ReadAll(r); got <- b }()
	err = f()
	os.Stdout = keep
	w.Close()
	return string(<-got), err
}

// The MCP handshake and the tools as agents see them, whole.
func TestMCPGolden(t *testing.T) {
	var out bytes.Buffer
	m := &mcpServer{out: &out}
	m.handle([]byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25"}}`))
	m.handle([]byte(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`))
	v, _ := json.Marshal(platform.Version())
	golden(t, "mcp.txt", strings.Replace(out.String(), `"version":`+string(v), `"version":"VERSION"`, 1))
}

// The settings files read and written again come out as they were: no field
// renamed, dropped or added.
func TestSettingsRoundTrip(t *testing.T) {
	dir := filepath.Join("testdata", "fixture")
	for name, v := range map[string]any{
		"people.json":  &map[string]fold.Person{},
		"rights.json":  &fold.Rights{},
		"agents.json":  &agentPrefs{},
		"testers.json": &map[string]testUser{},
		"peers.json":   &peerConfig{},
		"loops.json":   &[]Loop{},
		"busy.json":    &busySaved{},
		"push.json":    &pushFile{},
		"shares.json":  &[]share{},
		"waits.json":   &waits{},
	} {
		want, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		d := json.NewDecoder(bytes.NewReader(want))
		d.DisallowUnknownFields()
		if err := d.Decode(v); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		got, _ := json.MarshalIndent(v, "", "  ")
		if name == "waits.json" { // the store writes it in one line
			got, _ = json.Marshal(v)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s written again:\n%s\nwant:\n%s", name, got, want)
		}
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
