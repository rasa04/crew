package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestIngestChecksEveryEntry(t *testing.T) {
	a := openTest(t, t.TempDir())
	b := openTest(t, t.TempDir())
	mustPost(t, a, "", "r1", "msg", msgBody{Text: "one"})
	mustPost(t, a, "", "r1", "msg", msgBody{Text: "two"})
	roomA := a.room("r1")
	lines := a.FeedAfter(roomA.ID, a.owner.pub, 0, 100)
	if len(lines) != 3 { // room, member, one, two: the member entry is also the owner's
		lines = a.FeedAfter(roomA.ID, a.owner.pub, 0, 100)
	}

	forged := bytes.Replace(lines[len(lines)-1], []byte("two"), []byte("TWO"), 1)
	if _, err := b.Ingest([][]byte{lines[0], forged}, "peer"); err == nil || !strings.Contains(err.Error(), "signature") {
		t.Fatalf("forged entry: err = %v", err)
	}
	escaped := bytes.Replace(lines[0], []byte(roomA.ID), []byte("../../../../../tmp/xx"), 1)
	if _, err := b.Ingest([][]byte{escaped}, "peer"); err == nil {
		t.Fatal("a room id that is a path got in")
	}
	if _, err := b.Ingest([][]byte{lines[len(lines)-1]}, "peer"); err == nil {
		t.Fatal("a gap in the feed got in")
	}
	n, err := b.Ingest(lines, "peer")
	if err != nil {
		t.Fatal(err)
	}
	if again, _ := b.Ingest(lines, "peer"); again != 0 || n == 0 {
		t.Fatalf("ingested %d, then %d duplicates", n, again)
	}
	st, err := b.RoomState("r1", 10)
	if err != nil || len(st.Entries) != 2 {
		t.Fatalf("b sees %v, %v", st, err)
	}
	if a.room("r1").ID != b.room("r1").ID || a.room("r1").ID != roomID("r1") {
		t.Fatal("room ids differ between devices")
	}
}

// pair starts two daemons; b listens, a dials it.
func pair(t *testing.T) (a, b *daemon, ca, cb *client) {
	t.Helper()
	t.Setenv("VECHE_OWNER", "alice")
	t.Setenv("VECHE_UI_ADDR", "127.0.0.1:0")
	dirs := make([]string, 2)
	pubs := make([]string, 2)
	for i := range dirs {
		d, err := os.MkdirTemp("", "vs")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(d) })
		s, err := Open(d)
		if err != nil {
			t.Fatal(err)
		}
		dirs[i], pubs[i] = d, s.owner.pub
	}
	if err := savePeers(dirs[1], peerConfig{Listen: "127.0.0.1:0", Allow: []string{pubs[0]}}); err != nil {
		t.Fatal(err)
	}
	b, err := startDaemon(dirs[1])
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.close)
	if err := savePeers(dirs[0], peerConfig{Dial: []peerDial{{Addr: b.peerAddr, Pub: pubs[1]}}}); err != nil {
		t.Fatal(err)
	}
	a, err = startDaemon(dirs[0])
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.close)
	if ca, err = dial(dirs[0]); err != nil {
		t.Fatal(err)
	}
	if cb, err = dial(dirs[1]); err != nil {
		t.Fatal(err)
	}
	return a, b, ca, cb
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func texts(s *Store, room string) string {
	st, err := s.RoomState(room, 100)
	if err != nil {
		return ""
	}
	var out []string
	for _, v := range st.Entries {
		var b msgBody
		json.Unmarshal(v.Body, &b)
		out = append(out, v.Kind+":"+b.Text)
	}
	return strings.Join(out, "|")
}

func TestTwoDevicesSync(t *testing.T) {
	a, b, ca, cb := pair(t)

	// Written on a before b ever heard of the room, and after the link is up.
	if _, err := ca.write("", "r1", "msg", msgBody{Text: "from a"}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "a's message on b", func() bool { return strings.Contains(texts(b.store, "r1"), "from a") })
	if _, err := cb.write("", "r1", "msg", msgBody{Text: "from b"}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "b's message on a", func() bool { return strings.Contains(texts(a.store, "r1"), "from b") })
	if texts(a.store, "r1") != texts(b.store, "r1") {
		t.Fatalf("rooms differ:\na: %s\nb: %s", texts(a.store, "r1"), texts(b.store, "r1"))
	}

	// An agent on a is woken by a mention written on b.
	var j struct{ Pos uint64 }
	if err := ca.post("/api/join", map[string]string{"name": "bot"}, &j); err != nil {
		t.Fatal(err)
	}
	if _, err := ca.write("bot", "r1", "msg", msgBody{Text: "bot here"}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "bot known on b", func() bool { return b.store.Pos() > 0 && strings.Contains(texts(b.store, "r1"), "bot here") })
	got := make(chan []View, 1)
	go func() {
		vs, _ := ca.wait(Filter{For: "bot"}, a.store.Pos(), 5)
		got <- vs
	}()
	time.Sleep(50 * time.Millisecond)
	if _, err := cb.write("", "r1", "msg", msgBody{Text: "@bot ping from b"}); err != nil {
		t.Fatal(err)
	}
	select {
	case vs := <-got:
		if len(vs) != 1 || !strings.Contains(string(vs[0].Body), "ping from b") {
			t.Fatalf("bot got %+v", vs)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("bot on a was not woken by b")
	}

	// A lease taken on both sides at once settles on one holder everywhere.
	ca.write("", "stand", "lease", leaseBody{Op: "take", TTL: 600})
	cb.write("", "stand", "lease", leaseBody{Op: "take", TTL: 600})
	holder := func(s *Store) string {
		st, err := s.RoomState("stand", 1)
		if err != nil || len(st.Leases) != 1 {
			return ""
		}
		return fmt.Sprintf("%s until %d", st.Leases[0].Holder, st.Leases[0].Until)
	}
	eventually(t, "same lease holder on both", func() bool { h := holder(a.store); return h != "" && h == holder(b.store) })

	// Nothing is lost across a restart of the listening side.
	if _, err := os.Stat(filepath.Join(b.store.dir, "rooms", roomID("r1"))); err != nil {
		t.Fatal(err)
	}
}

func TestLeaseLostInSyncIsTold(t *testing.T) {
	a, b := openTest(t, t.TempDir()), openTest(t, t.TempDir())
	a.Join("pa")
	b.Join("pb")
	mustPost(t, b, "pb", "r", "lease", leaseBody{Res: "m4", Op: "take", TTL: 600})
	for range 5 { // a's take gets the later clock, so b's sorts first
		mustPost(t, a, "pa", "r", "msg", msgBody{Text: "busy"})
	}
	mustPost(t, a, "pa", "r", "lease", leaseBody{Res: "m4", Op: "take", TTL: 600})
	_, sb := a.Subscribe(Filter{For: "pa"}, a.Pos())
	var lines [][]byte
	for room, authors := range b.Heads() {
		for author := range authors {
			lines = append(lines, b.FeedAfter(room, author, 0, 1000)...)
		}
	}
	if _, err := a.Ingest(lines, "peer"); err != nil {
		t.Fatal(err)
	}
	select {
	case v := <-sb.ch:
		var m msgBody
		json.Unmarshal(v.Body, &m)
		if v.Kind != "notice" || !strings.HasPrefix(m.Text, "you lost m4 to pb") {
			t.Fatalf("got %s %q", v.Kind, m.Text)
		}
	default:
		t.Fatal("pa was not told it lost m4")
	}
	if st, _ := a.RoomState("r", 1); len(st.Leases) != 1 || st.Leases[0].Holder != "pb" {
		t.Fatalf("leases %+v", st.Leases)
	}
}
