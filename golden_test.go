package main

// Behaviour locks: what Crew writes to disk, tells peers, answers over HTTP
// and MCP and prints, checked against the files under testdata (see
// internal/golden).

import (
	"bytes"
	"encoding/json"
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
	"github.com/rasa04/crew/internal/golden"
	"github.com/rasa04/crew/internal/platform"
	"github.com/rasa04/crew/internal/store"
)

// openFixture opens a copy of the fixture at golden.Now inside a bubble.
// Loops' watch files are left out: what a watcher saw is the daemon's to
// add to a room's tasks.
func openFixture(t *testing.T) (*store.Store, string) {
	t.Helper()
	time.Sleep(time.Until(golden.Now))
	dir := t.TempDir()
	golden.CopyFixture(t, dir)
	os.RemoveAll(filepath.Join(dir, "watch"))
	cfg, err := loadPeers(dir)
	if err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(dir, cfg.trust())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, dir
}

// How read, watch and their tools print the fixture: a line per entry, every
// kind, a notice and a room's first write among them; each room as read
// shows it, and its card.
func TestFixtureLines(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, dir := openFixture(t)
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
			out.WriteString(lineOf(v) + "\n")
		}
		for _, name := range golden.Rooms {
			st, err := s.RoomState(name, 30)
			if err != nil {
				t.Fatal(err)
			}
			out.WriteString(roomText(steady(st)))
			out.WriteString("card " + name + ":\n" + cardText(st.Card))
		}
		golden.Check(t, "lines.txt", strings.ReplaceAll(out.String(), dir, "$CREW_HOME"))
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
	golden.CopyFixture(t, dir)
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
	for _, name := range golden.Rooms {
		st, err := c.room(name, 100)
		if err != nil {
			t.Fatal(err)
		}
		api.WriteString("room " + golden.JSONLine(steady(st)) + "\n")
	}
	golden.Check(t, "api.txt", api.String())

	var cli strings.Builder
	down := regexp.MustCompile(`down: [^,;\n]*`) // a dial's error is the network's words
	for _, args := range [][]string{{"rights"}, {"agents"}, {"person", "eva"}, {"person", "alice"}, {"rooms"}, {"peer"}} {
		got, err := stdout(t, func() error { return run(args) })
		if err != nil {
			got += "error: " + err.Error() + "\n"
		}
		cli.WriteString("$ crew " + strings.Join(args, " ") + "\n" + down.ReplaceAllString(got, "down: …"))
	}
	golden.Check(t, "cli.txt", cli.String())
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
	golden.Check(t, "mcp.txt", strings.Replace(out.String(), `"version":`+string(v), `"version":"VERSION"`, 1))
}

// The settings files read and written again come out as they were: no field
// renamed, dropped or added. waits.json is the store's, which writes it back
// in its own fixture test; agents.json, testers.json and busy.json are the
// agent package's, loops.json the loop package's.
func TestSettingsRoundTrip(t *testing.T) {
	for name, v := range map[string]any{
		"people.json": &map[string]fold.Person{},
		"rights.json": &fold.Rights{},
		"peers.json":  &peerConfig{},
		"push.json":   &pushFile{},
		"shares.json": &[]share{},
	} {
		golden.RoundTrip(t, name, v)
	}
}

// steady orders a room's members by name past the humans: RoomState puts
// humans first and leaves an agent and a loop in no order of their own.
func steady(st *store.RoomState) *store.RoomState {
	slices.SortStableFunc(st.Members, func(a, b store.MemberView) int {
		if (a.Kind == "human") != (b.Kind == "human") {
			return map[bool]int{true: -1, false: 1}[a.Kind == "human"]
		}
		return strings.Compare(a.Name, b.Name)
	})
	return st
}
