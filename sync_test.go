package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/journal"
)

func TestIngestChecksEveryEntry(t *testing.T) {
	a := openTest(t, t.TempDir())
	b := openTest(t, t.TempDir())
	mustPost(t, a, "", "r1", "msg", fold.MsgBody{Text: "one"})
	mustPost(t, a, "", "r1", "msg", fold.MsgBody{Text: "two"})
	roomA := a.room("r1")
	lines := a.FeedAfter(roomA.ID, a.owner.pub, 0, 100)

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
	if a.room("r1").ID != b.room("r1").ID || a.room("r1").ID != journal.RoomID("r1") {
		t.Fatal("room ids differ between devices")
	}
}

// pair starts two daemons; b listens, a dials it.
func pair(t *testing.T) (a, b *daemon, ca, cb *client) {
	t.Helper()
	t.Setenv("CREW_OWNER", "alice")
	t.Setenv("CREW_UI_ADDR", "127.0.0.1:0")
	dirs := make([]string, 2)
	pubs := make([]string, 2)
	for i := range dirs {
		d, err := os.MkdirTemp("", "vs")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(d) })
		s, err := Open(d, Trust{})
		if err != nil {
			t.Fatal(err)
		}
		dirs[i], pubs[i] = d, s.OwnerKey()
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
		var b fold.MsgBody
		json.Unmarshal(v.Body, &b)
		out = append(out, v.Kind+":"+b.Text)
	}
	return strings.Join(out, "|")
}

func TestTwoDevicesSync(t *testing.T) {
	a, b, ca, cb := pair(t)

	// Written on a before b ever heard of the room, and after the link is up.
	if _, err := ca.write("", "r1", "msg", fold.MsgBody{Text: "from a"}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "a's message on b", func() bool { return strings.Contains(texts(b.store, "r1"), "from a") })
	if _, err := cb.write("", "r1", "msg", fold.MsgBody{Text: "from b"}); err != nil {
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
	if _, err := ca.write("bot", "r1", "msg", fold.MsgBody{Text: "bot here"}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "bot known on b", func() bool { return b.store.Pos() > 0 && strings.Contains(texts(b.store, "r1"), "bot here") })
	got, pos := make(chan []View, 1), a.store.Pos() // read before b writes: the ping comes after it
	go func() {
		vs, _ := ca.wait(Filter{For: "bot"}, pos, 5)
		got <- vs
	}()
	if _, err := cb.write("", "r1", "msg", fold.MsgBody{Text: "@bot ping from b"}); err != nil {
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
	ca.write("", "stand", "lease", fold.LeaseBody{Op: "take", TTL: 600})
	cb.write("", "stand", "lease", fold.LeaseBody{Op: "take", TTL: 600})
	holder := func(s *Store) string {
		st, err := s.RoomState("stand", 1)
		if err != nil || len(st.Leases) != 1 {
			return ""
		}
		return fmt.Sprintf("%s until %d", st.Leases[0].Holder, st.Leases[0].Until)
	}
	eventually(t, "same lease holder on both", func() bool { h := holder(a.store); return h != "" && h == holder(b.store) })

	// b keeps the room on disk, not only in memory.
	if _, err := os.Stat(filepath.Join(b.dir, "rooms", journal.RoomID("r1"))); err != nil {
		t.Fatal(err)
	}
}

func TestLeaseLostInSyncIsTold(t *testing.T) {
	a, b := openTest(t, t.TempDir()), openTest(t, t.TempDir())
	a.devices[b.owner.pub] = true // as peers.json would say
	a.Join("pa")
	b.Join("pb")
	mustPost(t, b, "pb", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take", TTL: 600})
	for range 5 { // a's take gets the later clock, so b's sorts first
		mustPost(t, a, "pa", "r", "msg", fold.MsgBody{Text: "busy"})
	}
	mustPost(t, a, "pa", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take", TTL: 600})
	_, sb := a.Subscribe(Filter{For: "pa"}, a.Pos())
	if _, err := a.Ingest(allLines(b), "peer"); err != nil {
		t.Fatal(err)
	}
	select {
	case v := <-sb.ch:
		var m fold.MsgBody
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

// A take that sorts after another device's, which was released or ran out
// before the devices met, never held: its holder hears so, and so do those
// waiting for it, when nobody else told them it is free.
func TestLeaseVoidedInSyncIsTold(t *testing.T) {
	for _, released := range []bool{true, false} {
		t0 := time.Now().Add(-10 * time.Minute)
		at := func(d time.Duration) func() time.Time { return func() time.Time { return t0.Add(d) } }
		a, b := openTest(t, t.TempDir()), openTest(t, t.TempDir())
		a.devices[b.owner.pub] = true
		a.Join("pa")
		a.Join("pc")
		b.Join("pb")
		b.now = at(0)
		mustPost(t, b, "pb", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take", TTL: 60})
		a.now = at(30 * time.Second) // pb's lease still runs: pa's take loses to it in the fold
		for range 5 {
			mustPost(t, a, "pa", "r", "msg", fold.MsgBody{Text: "busy"})
		}
		mustPost(t, a, "pa", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take", TTL: 600})
		if _, err := tryPost(a, "pc", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take"}); err == nil {
			t.Fatal("pc took m4 from pa")
		}
		if released {
			b.now = at(40 * time.Second)
			for range 20 { // pb's release sorts after pa's take
				mustPost(t, b, "pb", "r", "msg", fold.MsgBody{Text: "work"})
			}
			mustPost(t, b, "pb", "r", "lease", fold.LeaseBody{Res: "m4", Op: "release"})
		}
		a.now = at(90 * time.Second)
		_, sa := a.Subscribe(Filter{For: "pa"}, a.Pos())
		_, sc := a.Subscribe(Filter{For: "pc"}, a.Pos())
		if _, err := a.Ingest(allLines(b), "peer"); err != nil {
			t.Fatal(err)
		}
		heard := func(sb *Sub) string {
			select {
			case v := <-sb.ch:
				var m fold.MsgBody
				json.Unmarshal(v.Body, &m)
				return m.Text
			default:
				return ""
			}
		}
		if pa, pc := heard(sa), heard(sc); !strings.HasPrefix(pa, "your lease on m4 is void") || !strings.HasPrefix(pc, "m4 is free") {
			t.Fatalf("released %v: pa heard %q, pc heard %q", released, pa, pc)
		}
		if st, _ := a.RoomState("r", 1); len(st.Leases) != 0 {
			t.Fatalf("leases %+v", st.Leases)
		}
	}
}

// Two peers reading one feed at once only read it: the stored lines stay
// as they are (go test -race).
func TestFeedServedToPeersAtOnce(t *testing.T) {
	dir := t.TempDir()
	s := openTest(t, dir)
	mustPost(t, s, "", "r1", "msg", fold.MsgBody{Text: "x"})
	mux := (&daemon{store: s, dir: dir}).peerRoutes()
	url := "/peer/feed?room=" + journal.RoomID("r1") + "&author=" + s.OwnerKey() + "&after=0"
	want := len(s.FeedAfter(journal.RoomID("r1"), s.OwnerKey(), 0, peerBatch))
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, url, nil))
			if n := bytes.Count(w.Body.Bytes(), []byte{'\n'}); n != want || want == 0 {
				t.Errorf("%d lines: %s", n, w.Body)
			}
		})
	}
	wg.Wait()
}

// A catch-up makes each feed durable once, not each entry: the store's lock,
// held meanwhile, stopped the page and every agent for a second a few hundred.
func TestIngestSyncsAFeedOnceABatch(t *testing.T) {
	a, b := openTest(t, t.TempDir()), openTest(t, t.TempDir())
	for i := range 50 {
		mustPost(t, a, "", "r1", "msg", fold.MsgBody{Text: fmt.Sprint(i)})
	}
	syncs := 0
	b.fsync = func(f *os.File) error { syncs++; return f.Sync() }
	if n, err := b.Ingest(allLines(a), "peer"); err != nil || n < 50 {
		t.Fatalf("%d %v", n, err)
	}
	if syncs != 1 {
		t.Fatalf("%d syncs for one feed", syncs)
	}
	if st, _ := openTest(t, b.dir).RoomState("r1", 100); len(st.Entries) != 50 {
		t.Fatalf("%d entries after a restart", len(st.Entries))
	}
}

func TestLeaseIsOneAcrossRoomsOnTwoDevices(t *testing.T) {
	a, b := openTest(t, t.TempDir()), openTest(t, t.TempDir())
	a.devices[b.owner.pub], b.devices[a.owner.pub] = true, true
	a.Join("pa")
	b.Join("pb")
	mustPost(t, b, "pb", "builds", "lease", fold.LeaseBody{Res: "m4", Op: "take", TTL: 600})
	for range 5 { // a's take gets the later clock, so b's comes first
		mustPost(t, a, "pa", "PROJ-1", "msg", fold.MsgBody{Text: "busy"})
	}
	mustPost(t, a, "pa", "PROJ-1", "lease", fold.LeaseBody{Res: "m4", Op: "take", TTL: 600})
	_, sb := a.Subscribe(Filter{For: "pa"}, a.Pos())
	push := func(from, to *Store) {
		if _, err := to.Ingest(allLines(from), "peer"); err != nil {
			t.Fatal(err)
		}
	}
	push(b, a)
	push(a, b)
	select {
	case v := <-sb.ch:
		if !strings.Contains(string(v.Body), "you lost m4 to pb") {
			t.Fatalf("pa heard %s", v.Body)
		}
	default:
		t.Fatal("pa was not told it lost m4")
	}
	for _, s := range []*Store{a, b} {
		builds, _ := s.RoomState("builds", 1)
		proj, _ := s.RoomState("PROJ-1", 1)
		if len(builds.Leases) != 1 || builds.Leases[0].Holder != "pb" || len(proj.Leases) != 0 {
			t.Fatalf("m4 held in builds by %+v and in PROJ-1 by %+v", builds.Leases, proj.Leases)
		}
	}
}

// A take another device granted in another room after this one's lease, on a
// device that never syncs again to release it, never held: once the winner
// lets go the resource is free, and every device that knows both agrees.
func TestLeaseLostOnASilentDeviceDoesNotHold(t *testing.T) {
	a, b, c := openTest(t, t.TempDir()), openTest(t, t.TempDir()), openTest(t, t.TempDir())
	b.devices[a.owner.pub] = true
	c.devices[a.owner.pub], c.devices[b.owner.pub] = true, true
	a.Join("pa")
	b.Join("pb")
	b.Join("pc")
	mustPost(t, b, "pb", "builds", "lease", fold.LeaseBody{Res: "m4", Op: "take", TTL: 600})
	for range 5 { // a's take gets the later clock, so b's comes first
		mustPost(t, a, "pa", "PROJ-1", "msg", fold.MsgBody{Text: "busy"})
	}
	mustPost(t, a, "pa", "PROJ-1", "lease", fold.LeaseBody{Res: "m4", Op: "take", TTL: 600})
	if _, err := b.Ingest(allLines(a), "peer"); err != nil { // and a falls silent
		t.Fatal(err)
	}
	if proj, _ := b.RoomState("PROJ-1", 1); len(proj.Leases) != 0 {
		t.Fatalf("the lost lease shows: %+v", proj.Leases)
	}
	mustPost(t, b, "pb", "builds", "lease", fold.LeaseBody{Res: "m4", Op: "release"})
	released := allLines(b)
	mustPost(t, b, "pc", "builds", "lease", fold.LeaseBody{Res: "m4", Op: "take", TTL: 600})
	// a back at last, from before pc's take: pa hears its lease never held,
	// and it is released, or a renewal would keep its lost place.
	_, sa := a.Subscribe(Filter{For: "pa"}, a.Pos())
	if _, err := a.Ingest(released, "peer"); err != nil {
		t.Fatal(err)
	}
	if v := <-sa.ch; !strings.Contains(string(v.Body), "your lease on m4 is void") {
		t.Fatalf("pa heard %s", v.Body)
	}
	if l := a.rooms[journal.RoomID("PROJ-1")].leases["m4"]; l != nil {
		t.Fatalf("pa's lost lease was left: %+v", l)
	}
	for _, lines := range [][][]byte{allLines(a), allLines(b)} { // a's first: pc's take lands after pa's
		if _, err := c.Ingest(lines, "peer"); err != nil {
			t.Fatal(err)
		}
	}
	a.Ingest(allLines(b), "peer")
	for _, s := range []*Store{a, b, c} {
		if l, _ := s.activeLease("m4"); l == nil || l.holder != b.idents["pc"].pub {
			t.Fatalf("m4 held by %+v", l)
		}
	}
}

// feedOf is every line of one author's feed in a room of s.
func feedOf(s *Store, room, name string) [][]byte {
	return s.FeedAfter(journal.RoomID(room), s.pubOf(name), 0, 1000)
}

// allLines is every line of s, feed by feed.
func allLines(s *Store) [][]byte {
	var lines [][]byte
	for room, authors := range s.Heads() {
		for author := range authors {
			lines = append(lines, s.FeedAfter(room, author, 0, 1000)...)
		}
	}
	return lines
}

func TestRoomStartedBySyncKeepsItsEntries(t *testing.T) {
	dirB := t.TempDir()
	a, b := openTest(t, t.TempDir()), openTest(t, dirB)
	a.Join("pa")
	mustPost(t, a, "pa", "r", "msg", fold.MsgBody{Text: "from a"})
	// The owner's member entries arrive before pa's feed, which holds the room entry.
	if _, err := b.Ingest(feedOf(a, "r", "alice"), "peer"); err != nil {
		t.Fatal(err)
	}
	mustPost(t, b, "", "r", "msg", fold.MsgBody{Text: "from b"})
	if _, err := b.Ingest(feedOf(a, "r", "pa"), "peer"); err != nil {
		t.Fatal(err)
	}
	if st, _ := b.RoomState("r", 50); len(st.Entries) != 2 {
		t.Fatalf("entries %+v", st.Entries)
	}
	verifyFeeds(t, dirB)
	if st, _ := openTest(t, dirB).RoomState("r", 50); len(st.Entries) != 2 {
		t.Fatalf("after reopen %+v", st.Entries)
	}
}

func TestJoinRefusesAnotherDevicesName(t *testing.T) {
	a, b := openTest(t, t.TempDir()), openTest(t, t.TempDir())
	a.devices[b.owner.pub] = true
	b.Join("builder")
	mustPost(t, b, "builder", "r", "msg", fold.MsgBody{Text: "hi"})
	for _, n := range []string{"alice", "builder"} {
		if _, err := a.Ingest(feedOf(b, "r", n), "peer"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.Join("builder"); err == nil {
		t.Fatal("joined under a name another device uses")
	}
}

func TestIngestDistrustsStrangersAndWildClocks(t *testing.T) {
	a, b := openTest(t, t.TempDir()), openTest(t, t.TempDir())
	// b is not one of a's devices: its member entries name nobody, so its
	// key cannot pass for the human.
	mustPost(t, b, "", "r", "msg", fold.MsgBody{Text: "hi"})
	if _, err := a.Ingest(feedOf(b, "r", "alice"), "peer"); err != nil {
		t.Fatal(err)
	}
	if a.kinds[b.owner.pub] == "human" || a.sameHuman(b.owner.pub, a.owner.pub) {
		t.Fatal("a stranger passes for the human")
	}
	// An entry dated a day ahead is refused (and accepted once the clock catches up).
	c := openTest(t, t.TempDir())
	c.now = func() time.Time { return time.Now().Add(24 * time.Hour) }
	mustPost(t, c, "", "r2", "msg", fold.MsgBody{Text: "from tomorrow"})
	if _, err := a.Ingest(feedOf(c, "r2", "alice"), "peer"); err == nil || !strings.Contains(err.Error(), "ahead of this clock") {
		t.Fatalf("err = %v", err)
	}
}

func TestDialerChecksThePeersKey(t *testing.T) {
	a, b, _, _ := pair(t)
	p := &peerClient{s: a.store, dir: a.dir, conf: peerDial{Addr: b.peerAddr, Pub: a.store.OwnerKey()}, hc: &http.Client{Timeout: 5 * time.Second}}
	err := p.syncOnce(t.Context(), func(func(*peerState)) {})
	if err == nil || !strings.Contains(err.Error(), "does not hold the key") {
		t.Fatalf("err = %v", err)
	}
}

func TestForkIsReported(t *testing.T) {
	dirB := t.TempDir()
	a, b := openTest(t, t.TempDir()), openTest(t, dirB)
	mustPost(t, b, "", "r", "msg", fold.MsgBody{Text: "before the copy"})
	dirC := t.TempDir()
	if err := os.CopyFS(dirC, os.DirFS(dirB)); err != nil {
		t.Fatal(err)
	}
	c := openTest(t, dirC) // the same keys used on a second machine
	mustPost(t, b, "", "r", "msg", fold.MsgBody{Text: "on b"})
	mustPost(t, c, "", "r", "msg", fold.MsgBody{Text: "on c"})
	if _, err := a.Ingest(feedOf(b, "r", "alice"), "peer"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Ingest(feedOf(c, "r", "alice"), "peer"); err == nil || !strings.Contains(err.Error(), "forked") {
		t.Fatalf("err = %v", err)
	}
}

func TestPositionsSurviveRestart(t *testing.T) {
	dirA := t.TempDir()
	a, b := openTest(t, dirA), openTest(t, t.TempDir())
	mustPost(t, b, "", "r", "msg", fold.MsgBody{Text: "early clock"})
	for range 5 {
		mustPost(t, a, "", "r", "msg", fold.MsgBody{Text: "local"})
	}
	// b's entries arrive last but sort first in the fold.
	if _, err := a.Ingest(feedOf(b, "r", "alice"), "peer"); err != nil {
		t.Fatal(err)
	}
	mustPost(t, a, "", "r", "msg", fold.MsgBody{Text: "after"})
	pos := func(s *Store) map[string]uint64 {
		backlog, _ := s.Subscribe(Filter{}, 0)
		out := map[string]uint64{}
		for _, v := range backlog {
			out[v.ID] = v.Pos
		}
		return out
	}
	// A write that failed leaves its order line behind; the retry's later one counts.
	order := filepath.Join(dirA, "order")
	b2, _ := os.ReadFile(order)
	lines := strings.Split(strings.TrimSpace(string(b2)), "\n")
	os.WriteFile(order, []byte(lines[len(lines)-1]+"\n"+string(b2)), 0o600)
	before, after := pos(a), pos(openTest(t, dirA))
	if len(before) == 0 || len(before) != len(after) {
		t.Fatalf("%d entries before, %d after", len(before), len(after))
	}
	for id, p := range before {
		if after[id] != p {
			t.Fatalf("entry %s moved from %d to %d", journal.Short(id), p, after[id])
		}
	}
}

func TestPeerListenRetriesUntilTheAddressIsThere(t *testing.T) {
	listenRetry = 50 * time.Millisecond
	busy, err := net.Listen("tcp", "127.0.0.1:0") // the address is not ours yet, as at boot
	if err != nil {
		t.Fatal(err)
	}
	dir, _ := os.MkdirTemp("", "vl")
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("CREW_OWNER", "alice")
	t.Setenv("CREW_UI_ADDR", "127.0.0.1:0")
	if err := savePeers(dir, peerConfig{Listen: busy.Addr().String()}); err != nil {
		t.Fatal(err)
	}
	d, err := startDaemon(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.close)
	busy.Close()
	eventually(t, "the peer listener", func() bool {
		c, err := net.Dial("tcp", busy.Addr().String())
		if err == nil {
			c.Close()
		}
		return err == nil
	})
}

func TestOwnWordsFromAnotherDeviceDoNotWake(t *testing.T) {
	a, b := openTest(t, t.TempDir()), openTest(t, t.TempDir())
	a.devices[b.owner.pub] = true
	mustPost(t, a, "", "r", "msg", fold.MsgBody{Text: "here"}) // a's human is in the room
	mustPost(t, b, "", "r", "msg", fold.MsgBody{Text: "to everyone, from my laptop"})
	_, sb := a.Subscribe(Filter{For: "alice"}, a.Pos())
	if _, err := a.Ingest(feedOf(b, "r", "alice"), "peer"); err != nil {
		t.Fatal(err)
	}
	select {
	case v := <-sb.ch:
		t.Fatalf("woken by own words: %s", v.Body)
	default:
	}
}

func TestArchiveFollowsThePersonAcrossDevices(t *testing.T) {
	a, b := openTest(t, t.TempDir()), openTest(t, t.TempDir())
	a.devices[b.owner.pub] = true
	mustPost(t, b, "", "old", "msg", fold.MsgBody{Text: "done"})
	mustPost(t, b, "", "old", "archive", fold.MuteBody{On: true})
	if _, err := a.Ingest(feedOf(b, "old", "alice"), "peer"); err != nil {
		t.Fatal(err)
	}
	if rooms := a.Rooms(); len(rooms) != 1 || !rooms[0].Archived {
		t.Fatalf("rooms on the other device: %+v", rooms)
	}
}

func TestFeedBatchFitsOnePeerRequest(t *testing.T) {
	room := newRoom("r")
	raw := make([]byte, 4*journal.MaxBody)
	var feed feedHead
	for seq := range uint64(peerBatch) { // a feed of long entries, the longest a peer takes
		feed.recs = append(feed.recs, &rec{Line: journal.Line{Entry: journal.Entry{Author: "a", Seq: seq + 1}, Raw: raw}})
	}
	room.feeds["a"] = feed
	s := &Store{rooms: map[string]*Room{"r": room}}
	lines := s.FeedAfter("r", "a", 0, peerBatch)
	if size := len(bytes.Join(lines, []byte{'\n'})); len(lines) == 0 || size > FeedBytes {
		t.Fatalf("a batch of %d lines takes %d bytes", len(lines), size)
	}
}

// A peer three entries behind in a room of 10k: what it is served costs
// three entries, not the room.
func BenchmarkFeedAfterLongRoom(b *testing.B) {
	s := openTest(b, b.TempDir())
	s.fsync = func(*os.File) error { return nil }
	for range 10_000 {
		mustPost(b, s, "", "r", "msg", fold.MsgBody{Text: "x", To: []string{"all"}})
	}
	id, me := journal.RoomID("r"), s.owner.pub
	head := s.Heads()[id][me]
	for b.Loop() {
		if n := len(s.FeedAfter(id, me, head-3, peerBatch)); n != 3 {
			b.Fatalf("%d lines", n)
		}
	}
}

// A dialer back with a backlog longer than one batch pushes all of it.
func TestCatchUpPushesEveryBatch(t *testing.T) {
	FeedBytes = 4 * journal.MaxBody // a few posts span several batches
	t.Cleanup(func() { FeedBytes = MaxPeerBody / 2 })
	a, b, _, _ := pair(t)
	a.close()
	s := openTest(t, a.dir)
	long := fold.MsgBody{Text: strings.Repeat("x", journal.MaxBody-100), To: []string{"all"}}
	for range FeedBytes/journal.MaxBody + 10 {
		mustPost(t, s, "", "r", "msg", long)
	}
	a, err := startDaemon(a.dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.close)
	want := fmt.Sprint(s.Heads())
	eventually(t, "the whole backlog on b", func() bool { return fmt.Sprint(b.store.Heads()) == want })
}

// A catch-up of more than a listener's buffer from one peer does not cut the
// sync with it: its own entries are left out of its listener.
func TestCatchUpFromAPeerSkipsItsListener(t *testing.T) {
	a := openTest(t, t.TempDir())
	b := openTest(t, t.TempDir())
	for i := range 300 {
		mustPost(t, a, "", "r1", "msg", fold.MsgBody{Text: fmt.Sprint(i)})
	}
	_, sb := b.Subscribe(Filter{Skip: "peer"}, b.Pos())
	defer b.Unsubscribe(sb)
	if _, err := b.Ingest(a.FeedAfter(journal.RoomID("r1"), a.OwnerKey(), 0, 1000), "peer"); err != nil {
		t.Fatal(err)
	}
	select {
	case v, ok := <-sb.C:
		t.Fatalf("the peer's own entries reached its listener: %v %v", ok, v.Kind)
	default:
	}
}

// A room the person archives on one device is archived on the other, and
// taken back there, whatever each device's login name.
func TestArchiveIsThePersonsAcrossLoginNames(t *testing.T) {
	a := openTest(t, t.TempDir()) // alice on the Mac
	b := pcOf(t, a)               // Abdurasul on the PC
	mustPost(t, b, "", "old", "msg", fold.MsgBody{Text: "done"})
	mustPost(t, b, "", "old", "archive", fold.MuteBody{On: true})
	if _, err := a.Ingest(allLines(b), "peer"); err != nil {
		t.Fatal(err)
	}
	if rooms := a.Rooms(); len(rooms) != 1 || !rooms[0].Archived {
		t.Fatalf("archived on the PC, not on the Mac: %+v", rooms)
	}
	mustPost(t, a, "", "old", "archive", fold.MuteBody{On: false})
	if _, err := b.Ingest(allLines(a), "peer"); err != nil {
		t.Fatal(err)
	}
	if rooms := b.Rooms(); len(rooms) != 1 || rooms[0].Archived {
		t.Fatalf("taken back on the Mac, still away on the PC: %+v", rooms)
	}
}

// pcOf opens the person's other device, whose login is another name, each
// device listing the other.
func pcOf(t *testing.T, mac *Store) *Store {
	t.Helper()
	t.Setenv("CREW_OWNER", "Abdurasul")
	pc, err := Open(t.TempDir(), Trust{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pc.Close() })
	mac.devices[pc.owner.pub], pc.devices[mac.owner.pub] = true, true
	return pc
}

// A question to the person reaches them on their other device too, under its
// login, and is theirs to answer there.
func TestAskIsThePersonsAcrossLoginNames(t *testing.T) {
	a := openTest(t, t.TempDir()) // alice on the Mac
	b := pcOf(t, a)               // Abdurasul on the PC
	a.Join("pa")
	ask := mustPost(t, a, "pa", "r", "ask", fold.AskBody{Text: "deploy?", To: []string{"alice"}})
	if _, err := b.Ingest(allLines(a), "peer"); err != nil {
		t.Fatal(err)
	}
	if n := len(b.OpenAsks(b.Owner())); n != 1 {
		t.Fatalf("the PC lists %d of the person's questions", n)
	}
	if rooms := b.Rooms(); len(rooms) != 1 || rooms[0].ForMe != 1 {
		t.Fatalf("the question is not counted for the person on the PC: %+v", rooms)
	}
	if names := b.PersonNames(); !slices.Equal(names, []string{"Abdurasul", "alice"}) { // the page answers questions to either
		t.Fatalf("the person's names on the PC: %v", names)
	}
	if _, err := tryPost(b, "", "r", "answer", fold.AnswerBody{Ask: ask.ID, Text: "yes"}); err != nil {
		t.Fatalf("the person answers on the PC: %v", err)
	}
}

// The person answers on both devices before they meet; the fold keeps the
// first. The answer that lost does not reach the asker as if it counted.
func TestLosingAnswerWakesNoOne(t *testing.T) {
	a, b := openTest(t, t.TempDir()), openTest(t, t.TempDir())
	a.devices[b.owner.pub], b.devices[a.owner.pub] = true, true
	a.Join("pa")
	ask := mustPost(t, a, "pa", "r", "ask", fold.AskBody{Text: "deploy?", To: []string{"alice"}})
	b.Ingest(allLines(a), "peer")
	mustPost(t, a, "", "r", "answer", fold.AnswerBody{Ask: ask.ID, Text: "no"})
	mustPost(t, b, "", "r", "msg", fold.MsgBody{Text: "looking"}) // b's answer gets the later clock
	mustPost(t, b, "", "r", "answer", fold.AnswerBody{Ask: ask.ID, Text: "yes"})
	_, sb := a.Subscribe(Filter{For: "pa"}, a.Pos()) // pa has "no" already
	defer a.Unsubscribe(sb)
	if _, err := a.Ingest(allLines(b), "peer"); err != nil {
		t.Fatal(err)
	}
	for len(sb.ch) > 0 {
		if v := <-sb.ch; v.Kind == "answer" {
			t.Fatalf("pa woken by the answer the fold dropped: %s", v.Body)
		}
	}
}

// Two devices made "x" apart before room ids came from names: "x" stays the
// same room of the two, live and after a restart, whichever entry came first.
func TestLegacyTwinRoomsKeepOneName(t *testing.T) {
	legacy := func(s *Store, id string) {
		s.mu.Lock()
		defer s.mu.Unlock()
		room := newRoom(id)
		os.MkdirAll(filepath.Join(s.dir, "rooms", id), 0o700)
		s.rooms[id] = room
		if _, err := s.append(room, s.owner, "room", fold.RoomBody{Name: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	a, b := openTest(t, dir), openTest(t, t.TempDir())
	a.devices[b.owner.pub], b.devices[a.owner.pub] = true, true
	mustPost(t, a, "", "other", "msg", fold.MsgBody{Text: "a's clock runs ahead"})
	legacy(a, strings.Repeat("b", 32))
	legacy(b, strings.Repeat("a", 32)) // sorts first after a restart
	if _, err := a.Ingest(allLines(b), "peer"); err != nil {
		t.Fatal(err)
	}
	roomOf := func(s *Store, v View) string {
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, r := range s.all {
			if r.ID == v.ID {
				return r.room.ID
			}
		}
		return ""
	}
	before := roomOf(a, mustPost(t, a, "", "x", "msg", fold.MsgBody{Text: "one"}))
	a.Close()
	a2 := openTest(t, dir)
	if after := roomOf(a2, mustPost(t, a2, "", "x", "msg", fold.MsgBody{Text: "two"})); after != before {
		t.Fatalf("x was room %s.. live, %s.. after a restart", before[:4], after[:4])
	}
}

// An observer mirroring the person's questions (closes=1) hears one close on
// either device, as it heard it asked there.
func TestCloseReachesTheObserverAcrossLoginNames(t *testing.T) {
	a := openTest(t, t.TempDir()) // alice on the Mac
	b := pcOf(t, a)               // Abdurasul on the PC
	a.Join("pa")
	ask := mustPost(t, a, "pa", "r", "ask", fold.AskBody{Text: "deploy?", To: []string{"alice"}})
	_, sb := b.Subscribe(Filter{For: "Abdurasul", Closes: true}, b.Pos())
	defer b.Unsubscribe(sb)
	b.Ingest(allLines(a), "peer")
	mustPost(t, b, "", "r", "answer", fold.AnswerBody{Ask: ask.ID, Text: "yes"})
	var kinds []string
	for len(sb.ch) > 0 {
		kinds = append(kinds, (<-sb.ch).Kind)
	}
	if !slices.Contains(kinds, "ask") || !slices.Contains(kinds, "answer") {
		t.Fatalf("the observer on the PC heard %v, want the question and its close", kinds)
	}
}

// The person's names the page answers as are those the daemon takes an answer
// under: a name an agent here holds too resolves to the agent, and is not one.
func TestPersonNamesAreTheDaemonsToo(t *testing.T) {
	a := openTest(t, t.TempDir()) // alice on the Mac
	b := pcOf(t, a)               // Abdurasul on the PC
	b.Join("alice")               // an agent on the PC, before the Mac's entries came
	a.Join("pa")
	ask := mustPost(t, a, "pa", "r", "ask", fold.AskBody{Text: "deploy?", To: []string{"alice"}})
	if _, err := b.Ingest(allLines(a), "peer"); err != nil {
		t.Fatal(err)
	}
	names := b.PersonNames()
	if _, err := tryPost(b, "", "r", "answer", fold.AnswerBody{Ask: ask.ID, Text: "yes"}); slices.Contains(names, "alice") && err != nil {
		t.Fatalf("the page answers as %v, the daemon refuses: %v", names, err)
	}
}

// Devices sync over Tailscale or within the machine, never a plain network.
func TestOnTailnet(t *testing.T) {
	for addr, want := range map[string]bool{
		"100.66.245.28:7879":         true, // a tailnet IP
		"[fd7a:115c:a1e0::1]:7879":   true, // a tailnet IPv6
		"127.0.0.1:7879":             true, // this machine
		"[::1]:7879":                 true,
		"[::ffff:100.92.241.86]:443": true,  // v4-mapped tailnet
		"192.168.1.20:7879":          false, // a home network
		"10.13.242.31:7879":          false, // an office network
		"100.128.0.1:7879":           false, // just past CGNAT
		"8.8.8.8:443":                false,
		"pc:7879":                    false, // a name, not yet resolved: the dialer checks the IP it resolves to
	} {
		if got := onTailnet(addr); got != want {
			t.Errorf("onTailnet(%s) = %v, want %v", addr, got, want)
		}
	}
	if err := dialTailnet("tcp", "192.168.1.20:7879", nil); err == nil || !strings.Contains(err.Error(), "Tailscale") {
		t.Errorf("a LAN peer dialled: %v", err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/peer/heads", nil)
	req.RemoteAddr = "192.168.1.20:51000"
	onlyTailnet(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("a LAN peer got through") })).ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("a LAN peer: %d, want 403", rec.Code)
	}
}

// A known key's large body gets time by its size; a body of unknown size keeps
// the server's read limit.
func TestPeerBodyGetsTimeBySize(t *testing.T) {
	defer func(r time.Duration, s int64) { peerRead, slowLink = r, s }(peerRead, slowLink)
	peerRead, slowLink = 150*time.Millisecond, 1000 // 600 bytes: 600 ms
	pub, priv, _ := ed25519.GenerateKey(nil)
	pubHex := hex.EncodeToString(pub)
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })
	srv := httptest.NewUnstartedServer(peerAuth(ok, func(k string) (*scope, bool) { return nil, k == pubHex }))
	srv.Config.ReadTimeout = peerRead
	srv.Start()
	defer srv.Close()
	body := bytes.Repeat([]byte("x"), 600)
	send := func(sized bool) error {
		pr, pw := io.Pipe()
		go func() { pw.Write(body[:300]); time.Sleep(400 * time.Millisecond); pw.Write(body[300:]); pw.Close() }()
		req, _ := http.NewRequest("PUT", srv.URL+"/peer/blob/f", pr)
		if sized {
			req.ContentLength = int64(len(body))
		}
		ts := strconv.FormatInt(time.Now().UnixMilli(), 10)
		setHeader(req.Header, "Key", pubHex, false)
		setHeader(req.Header, "Time", ts, false)
		setHeader(req.Header, "Sig", hex.EncodeToString(ed25519.Sign(priv, requestDigest("PUT", req.URL.RequestURI(), ts, body))), false)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("status %d", resp.StatusCode)
		}
		return nil
	}
	if err := send(true); err != nil {
		t.Fatalf("a sized body slower than the server's limit: %v", err)
	}
	if err := send(false); err == nil {
		t.Fatal("a body of unknown size got past the server's read limit")
	}
}

// oldListener answers as a build from before the rename: Veche-* alone, no build told.
type oldListener struct{ http.ResponseWriter }

func (w oldListener) strip()                      { w.Header().Del("Crew-Sig"); w.Header().Del("Crew-Build") }
func (w oldListener) WriteHeader(code int)        { w.strip(); w.ResponseWriter.WriteHeader(code) }
func (w oldListener) Write(b []byte) (int, error) { w.strip(); return w.ResponseWriter.Write(b) }
func (w oldListener) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Veche-* headers go only to a peer that has not told its build: a new pair
// drops them once the heads answer told it, a pair with an old build keeps them
// both ways.
func TestVecheHeadersOnlyForPeersThatDoNotTellTheirBuild(t *testing.T) {
	aDir, bDir := t.TempDir(), t.TempDir()
	a := openTest(t, aDir) // dials
	b := openTest(t, bDir) // listens
	routes := peerAuth((&daemon{store: b, dir: bDir}).peerRoutes(), func(k string) (*scope, bool) { return nil, k == a.OwnerKey() })

	// The listener's heads answer to an old dialer, which sends Veche-* alone and no build.
	for _, told := range []bool{false, true} {
		req := httptest.NewRequest(http.MethodGet, "/peer/heads", nil)
		ts := strconv.FormatInt(time.Now().UnixMilli(), 10)
		pub, sig := a.Sign(requestDigest(http.MethodGet, "/peer/heads", ts, nil))
		req.Header.Set("Veche-Key", pub)
		req.Header.Set("Veche-Time", ts)
		req.Header.Set("Veche-Sig", hex.EncodeToString(sig))
		if told {
			req.Header.Set("Crew-Build", "v1")
		}
		w := httptest.NewRecorder()
		routes.ServeHTTP(w, req)
		if h := w.Header(); w.Code != http.StatusOK || (h.Get("Veche-Sig") != "") == told || h.Get("Crew-Sig") == "" || h.Get("Crew-Build") != build {
			t.Fatalf("dialer told its build %v: %d %v", told, w.Code, h)
		}
	}

	// The dialer, to a new listener and to an old one, which reads Veche-* alone.
	for _, old := range []bool{false, true} {
		var mu sync.Mutex
		var veche []bool // whether each request carried Veche-*
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			veche = append(veche, r.Header.Get("Veche-Key") != "")
			mu.Unlock()
			if old {
				for k := range r.Header {
					if strings.HasPrefix(k, "Crew-") {
						r.Header.Del(k)
					}
				}
				w = oldListener{w}
			}
			routes.ServeHTTP(w, r)
		}))
		text := fmt.Sprint("old listener ", old)
		mustPost(t, a, "", "r1", "msg", fold.MsgBody{Text: text})
		var st peerState
		p := &peerClient{s: a, dir: aDir, conf: peerDial{Addr: srv.Listener.Addr().String(), Pub: b.OwnerKey()}, hc: &http.Client{}}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { p.syncOnce(ctx, func(f func(*peerState)) { mu.Lock(); f(&st); mu.Unlock() }); close(done) }()
		eventually(t, "a's entry on b", func() bool { return strings.Contains(texts(b, "r1"), text) })
		cancel()
		<-done
		srv.Close()
		mu.Lock()
		// The heads request goes before the build is known; the push after it.
		if len(veche) < 2 || !veche[0] || slices.Contains(veche[1:], !old) {
			t.Fatalf("old listener %v: Veche-* on requests %v", old, veche)
		}
		if want := map[bool]string{false: build, true: ""}[old]; st.Build != want {
			t.Fatalf("old listener %v: build %q, want %q", old, st.Build, want)
		}
		mu.Unlock()
	}
}

// One line for a resource across the person's devices: waiters on two
// devices are told in the order they asked, a jumper on either is refused
// while the head's turn lasts, and a turn let pass on one device moves to the
// next on the other by the entries' timestamps, without a word from the first.
func TestLeaseLineIsOneAcrossDevices(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b := openTest(t, t.TempDir()), openTest(t, t.TempDir())
		a.devices[b.owner.pub], b.devices[a.owner.pub] = true, true
		for _, n := range []string{"pa1", "pa2", "pa3"} {
			a.Join(n)
		}
		b.Join("pb")
		push := func(from, to *Store) {
			t.Helper()
			if _, err := to.Ingest(allLines(from), "peer"); err != nil {
				t.Fatal(err)
			}
		}
		take := func(s *Store, n string) error {
			_, err := tryPost(s, n, "r", "lease", fold.LeaseBody{Res: "m4", Op: "take"})
			return err
		}
		heard := func(sb *Sub) string {
			select {
			case v := <-sb.ch:
				var m fold.MsgBody
				json.Unmarshal(v.Body, &m)
				return m.Text
			default:
				return ""
			}
		}
		mustPost(t, a, "pa1", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take", TTL: 600})
		push(a, b)
		take(b, "pb")
		push(b, a)
		var busy *BusyError
		if err := take(a, "pa2"); !errors.As(err, &busy) || !slices.Equal(busy.Ahead, []string{"pb"}) {
			t.Fatalf("pa2 refused: %v", err)
		}
		push(a, b)
		_, pb := b.Subscribe(Filter{For: "pb"}, b.Pos())
		_, pa2 := a.Subscribe(Filter{For: "pa2"}, a.Pos())
		mustPost(t, a, "pa1", "r", "lease", fold.LeaseBody{Res: "m4", Op: "release"})
		push(a, b)
		if got, other := heard(pb), heard(pa2); !strings.HasPrefix(got, "m4 is free (released by pa1); your turn") || other != "" {
			t.Fatalf("pb heard %q, pa2 %q", got, other)
		}
		if err := take(a, "pa3"); !errors.As(err, &busy) || !strings.HasPrefix(err.Error(), "m4 is free, but it is pb's turn until") || !slices.Equal(busy.Ahead, []string{"pb", "pa2"}) {
			t.Fatalf("pa3 took pb's turn: %v", err)
		}
		push(a, b)
		time.Sleep(turnTime + time.Second) // pb lets its turn pass; b's word of it reaches a only after
		if got := heard(pa2); !strings.HasPrefix(got, "m4 is free (pb let its turn pass); your turn") {
			t.Fatalf("after pb's turn pa2 heard %q", got)
		}
		push(b, a)
		if got := heard(pa2); got != "" {
			t.Fatalf("pa2 told again: %q", got)
		}
		if err := take(b, "pb"); !errors.As(err, &busy) || !slices.Equal(busy.Ahead, []string{"pa2", "pa3"}) {
			t.Fatalf("pb is not at the back of the line: %v", err)
		}
		push(b, a)
		mustPost(t, a, "pa2", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take", TTL: 600})
		push(a, b)
		for _, s := range []*Store{a, b} {
			if q, _, _ := s.line("m4", s.now().UnixMilli()); len(q) != 2 || s.name(q[0].pub) != "pa3" || s.name(q[1].pub) != "pb" {
				t.Fatalf("line %+v", q)
			}
		}
	})
}

// A device on a build from before synced lines writes no waits and folds
// none, as an entry of a kind a build does not know is stored and skipped:
// its take, granted in someone's turn as it does not know the line, holds,
// and the one whose turn it was keeps its place and is told when it frees.
func TestLeaseLineWithAnOlderDevice(t *testing.T) {
	a, b := openTest(t, t.TempDir()), openTest(t, t.TempDir())
	a.devices[b.owner.pub], b.devices[a.owner.pub] = true, true
	a.Join("pa")
	b.Join("pb")
	b.Join("pc")
	push := func(from, to *Store) {
		t.Helper()
		if _, err := to.Ingest(allLines(from), "peer"); err != nil {
			t.Fatal(err)
		}
	}
	mustPost(t, b, "pb", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take", TTL: 600})
	push(b, a)
	tryPost(a, "pa", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take"}) // b never folds it: an older build would not
	_, sb := a.Subscribe(Filter{For: "pa"}, a.Pos())
	mustPost(t, b, "pb", "r", "lease", fold.LeaseBody{Res: "m4", Op: "release"})
	mustPost(t, b, "pc", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take", TTL: 600})
	push(b, a)
	if len(sb.ch) != 0 {
		t.Fatal("pa was told it is free while pc holds it")
	}
	mustPost(t, b, "pc", "r", "lease", fold.LeaseBody{Res: "m4", Op: "release"})
	push(b, a)
	if v := <-sb.ch; !strings.Contains(string(v.Body), "m4 is free (released by pc); your turn") {
		t.Fatalf("pa heard %s", v.Body)
	}
	b.mu.Lock()
	b.append(b.room("r"), b.idents["pb"], "later", fold.WaitBody{Res: "m4"})
	b.mu.Unlock()
	mustPost(t, b, "pb", "r", "msg", fold.MsgBody{Text: "after it"})
	push(b, a)
	if got := texts(a, "r"); !strings.HasSuffix(got, "msg:after it") {
		t.Fatalf("a kind this build does not know broke pb's feed: %s", got)
	}
}

// A waiter whose device is off for good is let pass by another device of its
// person once its turn ends: the next is told, and at the next free nobody
// waits on it. Two devices writing that pass fold it once, and another
// person's pass for one of the person's waiters counts for nothing.
func TestLeaseTurnLetPassByAnotherDevice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b, c := openTest(t, t.TempDir()), openTest(t, t.TempDir()), openTest(t, t.TempDir())
		for _, x := range []*Store{a, b, c} {
			for _, y := range []*Store{a, b, c} {
				if x != y {
					x.devices[y.owner.pub] = true
				}
			}
		}
		a.Join("pa")
		a.Join("pa2")
		b.Join("pb")
		push := func(from, to *Store) {
			t.Helper()
			if _, err := to.Ingest(allLines(from), "peer"); err != nil {
				t.Fatal(err)
			}
		}
		take := func(s *Store, n string) error {
			_, err := tryPost(s, n, "r", "lease", fold.LeaseBody{Res: "m4", Op: "take", TTL: 600})
			return err
		}
		heard := func(sb *Sub) string {
			select {
			case v := <-sb.ch:
				var m fold.MsgBody
				json.Unmarshal(v.Body, &m)
				return m.Text
			default:
				return ""
			}
		}
		lineOf := func(s *Store) (names []string) {
			s.mu.Lock()
			defer s.mu.Unlock()
			q, _, _ := s.line("m4", s.now().UnixMilli())
			for _, w := range q {
				names = append(names, s.name(w.pub))
			}
			return names
		}
		mustPost(t, a, "pa", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take", TTL: 600})
		push(a, b)
		take(b, "pb")
		push(b, a)
		push(b, c) // b's last word: off from here on
		take(a, "pa2")
		_, sa := a.Subscribe(Filter{For: "pa2"}, a.Pos())
		_, sp := a.Subscribe(Filter{For: "pa"}, a.Pos())
		mustPost(t, a, "pa", "r", "lease", fold.LeaseBody{Res: "m4", Op: "release"})
		push(a, c)
		time.Sleep(turnTime + time.Second) // pb's turn passes; a and c each saw it begin and let it pass
		if got := heard(sa); !strings.HasPrefix(got, "m4 is free (pb let its turn pass); your turn") {
			t.Fatalf("after pb's turn pa2 heard %q", got)
		}
		push(c, a)
		push(a, c)
		if got := heard(sa); got != "" {
			t.Fatalf("the second pass told pa2 again: %q", got)
		}
		for _, s := range []*Store{a, c} {
			if got := lineOf(s); !slices.Equal(got, []string{"pa2"}) {
				t.Fatalf("line %v", got)
			}
		}
		if err := take(a, "pa2"); err != nil {
			t.Fatal(err)
		}
		take(a, "pa")
		mustPost(t, a, "pa2", "r", "lease", fold.LeaseBody{Res: "m4", Op: "release"})
		if got := heard(sp); !strings.HasPrefix(got, "m4 is free (released by pa2); your turn") {
			t.Fatalf("pa waits on pb: heard %q", got)
		}
		// A pass for pa from another person, or for a turn that ended before
		// pa asked (it took the resource, then asked again), keeps its place.
		for _, p := range []struct {
			s    *Store
			pass time.Duration
		}{{openTest(t, t.TempDir()), time.Hour}, {c, time.Minute}} {
			push(a, p.s)
			p.s.mu.Lock()
			p.s.append(p.s.room("r"), p.s.owner, "wait", fold.WaitBody{Of: "m4", For: a.idents["pa"].pub, Pass: p.s.now().Add(p.pass).UnixMilli()})
			p.s.mu.Unlock()
			push(p.s, a)
			if got := lineOf(a); !slices.Equal(got, []string{"pa"}) {
				t.Fatalf("a pass ending in %v moved the line: %v", p.pass, got)
			}
		}
	})
}
