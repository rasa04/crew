// Package storetest opens a store for tests above it and writes to it as
// they need: as alice, the device's human, with no other device trusted.
package storetest

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/golden"
	"github.com/rasa04/crew/internal/store"
)

// Track: a plugin's track as the fixtures' cards walk it; Crew has none of its own.
var Track = []string{"todo", "work", "ai", "build", "e2e", "audit", "qa", "ship", "prod", "accepted"}

// Open opens a store in dir as alice's device, closed when the test ends.
func Open(t testing.TB, dir string) *store.Store {
	t.Helper()
	t.Setenv("CREW_OWNER", "alice")
	s, err := store.Open(dir, store.Trust{})
	if err != nil {
		t.Fatal(err)
	}
	s.SetFlow(Track, nil)
	t.Cleanup(func() { s.Close() })
	return s
}

// Install puts a Crew plugin that brings Track, and nothing else, under a Claude Code config folder: a daemon
// started with CLAUDE_CONFIG_DIR there walks the fixtures' track, as it would a real plugin's.
func Install(config string) error {
	dir := filepath.Join(config, "track")
	if err := os.MkdirAll(filepath.Join(config, "plugins"), 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	var steps []map[string]string
	for _, s := range Track {
		steps = append(steps, map[string]string{"step": s})
	}
	fl, _ := json.Marshal(map[string]any{"track": steps})
	inst, _ := json.Marshal(map[string]any{"plugins": map[string]any{"track@test": []map[string]string{{"installPath": dir}}}})
	if err := os.WriteFile(filepath.Join(dir, "crew-flow.json"), fl, 0o644); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(config, "plugins", "installed_plugins.json"), inst, 0o644)
}

// MustPost writes body as as (empty: the human), failing the test on an error.
func MustPost(t testing.TB, s *store.Store, as, room, kind string, body any) store.View {
	t.Helper()
	v, err := TryPost(s, as, room, kind, body)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// TryPost writes body as as (empty: the human).
func TryPost(s *store.Store, as, room, kind string, body any) (store.View, error) {
	b, _ := json.Marshal(body)
	return s.Post(store.PostReq{As: as, Room: room, Kind: kind, Body: b})
}

// Lines: every stored line of every feed, as a peer would take them.
func Lines(s *store.Store) [][]byte {
	var lines [][]byte
	for room, authors := range s.Heads() {
		for author := range authors {
			lines = append(lines, s.FeedAfter(room, author, 0, 1000)...)
		}
	}
	return lines
}

// Texts: a room's entries as kind:text, joined by |.
func Texts(s *store.Store, room string) string {
	st, err := s.RoomState(room, 100)
	if err != nil {
		return ""
	}
	var out []string
	for _, v := range st.Entries {
		var b fold.MsgBody
		json.Unmarshal(v.Body, &b)
		out = append(out, v.Kind+":"+b.Text)
	}
	return strings.Join(out, "|")
}

// Eventually waits up to five seconds for ok.
func Eventually(t testing.TB, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

// OpenFixture opens a copy of the fixture at golden.Now, inside the test's
// synctest bubble, trusting the keys its peers.json names as the daemon
// would. Loops' watch files are left out: what a watcher saw is the
// daemon's to add to a room's tasks.
func OpenFixture(t testing.TB) (*store.Store, string) {
	t.Helper()
	time.Sleep(time.Until(golden.Now))
	dir := t.TempDir()
	golden.CopyFixture(t, dir)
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
	trust := store.Trust{Devices: cfg.Allow, Hosts: map[string]string{}}
	for _, p := range cfg.Dial {
		if p.Room != "" {
			trust.Hosts[p.Room] = p.Pub
		} else {
			trust.Devices = append(trust.Devices, p.Pub)
		}
	}
	s, err := store.Open(dir, trust)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, dir
}

// Steady orders a room's members by name past the humans: RoomState puts
// humans first and leaves an agent and a loop in no order of their own.
func Steady(st *store.RoomState) *store.RoomState {
	slices.SortStableFunc(st.Members, func(a, b store.MemberView) int {
		if (a.Kind == "human") != (b.Kind == "human") {
			return map[bool]int{true: -1, false: 1}[a.Kind == "human"]
		}
		return strings.Compare(a.Name, b.Name)
	})
	return st
}
