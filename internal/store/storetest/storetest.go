// Package storetest opens a store for tests above it and writes to it as
// they need: as alice, the device's human, with no other device trusted.
package storetest

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/journal"
	"github.com/rasa04/crew/internal/store"
)

// Open opens a store in dir as alice's device, closed when the test ends.
func Open(t testing.TB, dir string) *store.Store {
	t.Helper()
	t.Setenv("CREW_OWNER", "alice")
	s, err := store.Open(dir, store.Trust{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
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

// FeedOf: the stored lines name wrote in room.
func FeedOf(s *store.Store, room, name string) [][]byte {
	return s.FeedAfter(journal.RoomID(room), s.PubOf(name), 0, 1000)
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
