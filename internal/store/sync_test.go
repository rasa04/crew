package store

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
	roomA := a.fold.Room("r1")
	lines := a.FeedAfter(roomA.ID, a.fold.Owner.Pub, 0, 100)

	forged := bytes.Replace(lines[len(lines)-1], []byte("two"), []byte("TWO"), 1)
	if _, err := b.Ingest([][]byte{lines[0], forged}, "peer"); err == nil || !strings.Contains(err.Error(), "signature") {
		t.Fatalf("forged entry: err = %v", err)
	}
	// What its author signs itself is no better for that: a room that is a path would be a folder anywhere on this disk.
	pub, key, _ := ed25519.GenerateKey(nil)
	for what, change := range map[string]func(*journal.Entry){
		"a room id that is a path":        func(e *journal.Entry) { e.Room = "../../" + roomA.ID[:26] },
		"a room id of another length":     func(e *journal.Entry) { e.Room = roomA.ID + "00" },
		"an author's key cut short":       func(e *journal.Entry) { e.Author = e.Author[:62] },
		"an entry of a later format":      func(e *journal.Entry) { e.V = 2 },
		"a body past the limit":           func(e *journal.Entry) { e.Body = json.RawMessage(`"` + strings.Repeat("x", journal.MaxBody) + `"`) },
		"a clock no other can go on from": func(e *journal.Entry) { e.Lamport = 1 << 60 },
		"no seq":                          func(e *journal.Entry) { e.Seq = 0 },
	} {
		e := journal.Entry{V: 1, Room: roomA.ID, Author: hex.EncodeToString(pub), Seq: 1, Lamport: 1, TS: time.Now().UnixMilli(), Kind: "msg", Body: json.RawMessage(`{"text":"hi"}`)}
		change(&e)
		line, _, err := journal.Sign(e, key)
		if err != nil {
			t.Fatal(err)
		}
		if n, _ := b.Ingest([][]byte{line}, "peer"); n != 0 {
			t.Errorf("%s got in", what)
		}
	}
	// An author's entries run on one from another: one left out, or put in another's place, is not taken for the next.
	prev := ""
	put := func(seq uint64, prev, text string) (string, error) {
		line, id, err := journal.Sign(journal.Entry{V: 1, Room: roomA.ID, Author: hex.EncodeToString(pub), Seq: seq, Prev: prev, Lamport: seq, TS: time.Now().UnixMilli(), Kind: "msg", Body: json.RawMessage(`{"text":"` + text + `"}`)}, key)
		if err != nil {
			t.Fatal(err)
		}
		_, err = b.Ingest([][]byte{bytes.TrimSpace(line)}, "peer")
		return id, err
	}
	for _, x := range []struct {
		what, prev string
		seq        uint64
		ok         bool
	}{{"the first", "", 1, true}, {"one with the second left out", "=", 3, false}, {"a second after another first", strings.Repeat("0", 64), 2, false},
		{"a second after none", "", 2, false}, {"the second", "=", 2, true}, {"another second", "=", 2, false}} {
		if x.prev == "=" {
			x.prev = prev
		}
		id, err := put(x.seq, x.prev, x.what)
		if (err == nil) != x.ok {
			t.Errorf("%s: %v", x.what, err)
		}
		if x.ok && x.seq == 1 {
			prev = id
		}
	}
	if d, _ := os.ReadDir(filepath.Join(b.dir, "rooms")); len(d) > 1 || len(d) == 1 && d[0].Name() != roomA.ID {
		t.Errorf("what was refused left folders: %v", d)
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
	if err != nil || len(st.Entries) != 4 { // the two of a's and the two that ran on
		t.Fatalf("b sees %v, %v", st, err)
	}
	if a.fold.Room("r1").ID != b.fold.Room("r1").ID || a.fold.Room("r1").ID != journal.RoomID("r1") {
		t.Fatal("room ids differ between devices")
	}
}

func TestLeaseLostInSyncIsTold(t *testing.T) {
	a, b := openTest(t, t.TempDir()), openTest(t, t.TempDir())
	a.fold.Devices[b.fold.Owner.Pub] = true // as peers.json would say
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
	// pb lets go, by its device's slower clock before pa's take: pa, told to stop, holds it no more either.
	mustPost(t, b, "pb", "r", "lease", fold.LeaseBody{Res: "m4", Op: "release"})
	for _, way := range [][2]*Store{{b, a}, {a, b}} {
		if _, err := way[1].Ingest(allLines(way[0]), "peer"); err != nil {
			t.Fatal(err)
		}
		if l, _ := way[1].fold.ActiveLease("m4", way[1].now().UnixMilli()); l != nil {
			t.Fatalf("m4, released, is held by %s", way[1].fold.Name(l.Holder))
		}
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
		a.fold.Devices[b.fold.Owner.Pub] = true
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
	a.fold.Devices[b.fold.Owner.Pub], b.fold.Devices[a.fold.Owner.Pub] = true, true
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
	b.fold.Devices[a.fold.Owner.Pub] = true
	c.fold.Devices[a.fold.Owner.Pub], c.fold.Devices[b.fold.Owner.Pub] = true, true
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
	if l := a.fold.Rooms[journal.RoomID("PROJ-1")].Leases["m4"]; l != nil {
		t.Fatalf("pa's lost lease was left: %+v", l)
	}
	for _, lines := range [][][]byte{allLines(a), allLines(b)} { // a's first: pc's take lands after pa's
		if _, err := c.Ingest(lines, "peer"); err != nil {
			t.Fatal(err)
		}
	}
	a.Ingest(allLines(b), "peer")
	for _, s := range []*Store{a, b, c} {
		if l, _ := s.fold.ActiveLease("m4", s.now().UnixMilli()); l == nil || l.Holder != b.fold.Idents["pc"].Pub {
			t.Fatalf("m4 held by %+v", l)
		}
	}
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

// The names of a guest and of their agent stay theirs however long they are silent: only this person's own lost devices
// give theirs up.
func TestASilentGuestsNamesStayTheirs(t *testing.T) {
	h, g := openTest(t, t.TempDir()), openTest(t, t.TempDir())
	ga, err := g.Join("ga")
	if err != nil {
		t.Fatal(err)
	}
	mustPost(t, h, "", "r", "msg", fold.MsgBody{Text: "hi"})
	if err := h.Admit("r", "gus", g.OwnerKey(), "ga", ga); err != nil {
		t.Fatal(err)
	}
	h.now = func() time.Time { return time.Now().Add(10 * StaleAge) }
	for _, n := range []string{"ga", "gus"} {
		if _, err := h.Join(n); err == nil || !strings.Contains(err.Error(), "taken by a participant") {
			t.Errorf("the host's agent joins as %s: %v", n, err)
		}
	}
}

// A lost device's agents do not hold their names for good: the orchestrator, the one name a session joins under, is
// each device's own, and another agent's is free once it is silent as long as the nightly sweep lets one be. Words to a
// name two devices have are for the one on their author's.
func TestALostDevicesNamesAreTakenAgain(t *testing.T) {
	mac := openTest(t, t.TempDir())
	pc := pcOf(t, mac)
	hears := func(s *Store, name, text string) bool {
		t.Helper()
		backlog, sb := s.Subscribe(Filter{For: name}, 0)
		s.Unsubscribe(sb)
		return slices.ContainsFunc(backlog, func(v View) bool { return strings.Contains(string(v.Body), text) })
	}
	swap := func() {
		t.Helper()
		for from, to := range map[*Store]*Store{mac: pc, pc: mac} {
			for range 2 { // the human's feed says who the agents are
				if _, err := to.Ingest(allLines(from), "peer"); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	for _, n := range []string{Orchestrator, "auditor"} {
		if _, err := pc.Join(n); err != nil {
			t.Fatal(err)
		}
		mustPost(t, pc, n, "r", "msg", fold.MsgBody{Text: "hi"})
	}
	swap()
	if _, err := mac.Join(Orchestrator); err != nil {
		t.Fatalf("no session joins on a second device: %v", err)
	}
	if _, err := mac.Join("auditor"); err == nil || !strings.Contains(err.Error(), "silent for 3 days") {
		t.Fatalf("joined under a name another device's agent uses now: %v", err)
	}
	mac.now = func() time.Time { return time.Now().Add(StaleAge + time.Minute) }
	if _, err := mac.Join("auditor"); err != nil {
		t.Fatalf("a lost device's agent holds its name: %v", err)
	}
	mac.now = time.Now
	for _, n := range []string{Orchestrator, "auditor"} {
		mustPost(t, mac, n, "r", "msg", fold.MsgBody{Text: "here too"})
		mustPost(t, mac, "", "r", "msg", fold.MsgBody{Text: "from the mac to " + n, To: []string{n}})
		mustPost(t, pc, "", "r", "msg", fold.MsgBody{Text: "from the pc to " + n, To: []string{n}})
	}
	mustPost(t, pc, "", "r", "msg", fold.MsgBody{Text: "to everyone", To: []string{"all"}})
	swap()
	for _, n := range []string{Orchestrator, "auditor"} {
		for _, d := range []struct {
			s          *Store
			own, other string
		}{{mac, "from the mac to " + n, "from the pc to " + n}, {pc, "from the pc to " + n, "from the mac to " + n}} {
			if !hears(d.s, n, d.own) || hears(d.s, n, d.other) || !hears(d.s, n, "to everyone") {
				t.Errorf("%s of %s hears its own device's words %v, the other's %v, those to all %v", n, d.s.Owner(), hears(d.s, n, d.own), hears(d.s, n, d.other), hears(d.s, n, "to everyone"))
			}
		}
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
	if a.fold.Kinds[b.fold.Owner.Pub] == "human" || a.fold.SameHuman(b.fold.Owner.Pub, a.fold.Owner.Pub) {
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

// A take whose ttl is below zero, as no build writes it, comes from another
// device all the same: times a thousand it wrapped past the clock's end, the
// lease held for 285 million years in every room, and the timer for its end,
// wrapped too, ran the daemon in a circle under the store's lock.
func TestLeaseTTLFromAPeerCannotWrap(t *testing.T) {
	for _, ttl := range []int64{-60, math.MinInt64 + 1<<53, math.MinInt64 + 1<<52} {
		mac := openTest(t, t.TempDir())
		pc := pcOf(t, mac)
		mac.Join("bot")
		mustPost(t, pc, "", "r", "msg", fold.MsgBody{Text: "hi"})
		if _, err := pc.append(pc.fold.Room("r"), pc.fold.Owner, "lease", fold.LeaseBody{Res: "stand", Op: "take", TTL: ttl}); err != nil {
			t.Fatal(err)
		}
		settled := 0
		mac.now = func() time.Time { settled++; return time.Now() }
		if _, err := mac.Ingest(allLines(pc), "peer"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(50 * time.Millisecond)
		mac.mu.Lock()
		l, _ := mac.fold.ActiveLease("stand", time.Now().UnixMilli())
		n := settled
		mac.mu.Unlock()
		if l != nil {
			t.Fatalf("ttl %d: the lease holds until %s", ttl, time.UnixMilli(l.Until).Format(time.DateOnly))
		}
		if n > 100 {
			t.Fatalf("ttl %d: the store asked the time %d times in 50 ms: its timer goes round", ttl, n)
		}
		if _, err := tryPost(mac, "bot", "r2", "lease", fold.LeaseBody{Res: "stand", Op: "take", TTL: 60}); err != nil {
			t.Fatalf("ttl %d: stand is not free: %v", ttl, err)
		}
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

// Entries whose place in the arrival order a full disk kept out of the order file keep it all the same: it is written
// with the next one's.
func TestOrderOutlivesAFailedWrite(t *testing.T) {
	dir := t.TempDir()
	s := openTest(t, dir)
	mustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "one"})
	order := s.order
	full, err := os.Open(filepath.Join(dir, "order")) // takes no write
	if err != nil {
		t.Fatal(err)
	}
	s.order = full
	mustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "two"})
	full.Close()
	s.order = order
	mustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "three"})
	want := arrived(s)
	s.Close()
	if got := arrived(openTest(t, dir)); !slices.Equal(got, want) {
		t.Fatalf("after a restart the entries stand %q, they came %q", got, want)
	}
}

// A daemon started while the disk is still full cannot write the places it gave them down; the next entry's line brings
// them along, or the next start puts that entry before them.
func TestOrderOutlivesAStartOnAFullDisk(t *testing.T) {
	for name, cut := range map[string]int{"two lines lost": 0, "and the one before cut short": 1} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			s := openTest(t, dir)
			for range 12 {
				mustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "before"})
			}
			s.Close()
			order := filepath.Join(dir, "order")
			b, _ := os.ReadFile(order)
			lines := bytes.SplitAfter(b, []byte("\n"))
			b = bytes.Join(lines[:len(lines)-3], nil)
			os.WriteFile(order, b[:len(b)-2*cut], 0o600) // the newline, and a digit of its seq
			os.Chmod(dir, 0o500)
			s = openTest(t, dir)
			os.Chmod(dir, 0o700)
			mustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "after"})
			mustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "and one more"})
			want := arrived(s)
			s.Close()
			if got := arrived(openTest(t, dir)); !slices.Equal(got, want) {
				t.Fatalf("after a restart the entries stand\n%v\nthey stood\n%v", shorts(got), shorts(want))
			}
		})
	}
}

// arrived: the ids of the entries as they arrived.
func arrived(s *Store) (ids []string) {
	for _, r := range s.all {
		ids = append(ids, r.ID)
	}
	return ids
}

// A power cut may end the order file mid-line. The line is no entry's, even when what is left of it reads as an older
// one's, and the next entry's line does not run into it: either moved an entry to the end at the next start, and a
// watcher's cursor then skipped one entry and repeated another.
func TestTornOrderLineMovesNoEntry(t *testing.T) {
	dir := t.TempDir()
	a := openTest(t, dir)
	for range 12 {
		mustPost(t, a, "", "r", "msg", fold.MsgBody{Text: "before"})
	}
	pos := func(s *Store) (out []string) {
		backlog, _ := s.Subscribe(Filter{}, 0)
		for _, v := range backlog {
			out = append(out, v.ID)
		}
		return out
	}
	ids := pos(a)
	a.Close()
	order := filepath.Join(dir, "order")
	b, _ := os.ReadFile(order)
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	last := lines[len(lines)-1] // the newest entry's line, seq 1x: cut one digit short it names seq 1
	os.WriteFile(order, []byte(string(b)+last[:len(last)-1]), 0o600)
	a = openTest(t, dir)
	ids = append(ids, mustPost(t, a, "", "r", "msg", fold.MsgBody{Text: "after the cut"}).ID, mustPost(t, a, "", "r", "msg", fold.MsgBody{Text: "and one more"}).ID)
	before := pos(a)
	a.Close()
	if after := pos(openTest(t, dir)); !slices.Equal(before, ids) || !slices.Equal(after, ids) {
		t.Fatalf("the entries arrived as\n%v\nwere read after the cut as\n%v\nand after one more start as\n%v", shorts(ids), shorts(before), shorts(after))
	}
}

func shorts(ids []string) (out []string) {
	for _, id := range ids {
		out = append(out, journal.Short(id))
	}
	return out
}

func TestOwnWordsFromAnotherDeviceDoNotWake(t *testing.T) {
	a, b := openTest(t, t.TempDir()), openTest(t, t.TempDir())
	a.fold.Devices[b.fold.Owner.Pub] = true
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

// An agent moved to another device of its person edits what it said on the first one, be that the first thing it does
// there: until it had been in some room, it was nobody's agent.
func TestAgentMovedToAnotherDeviceEditsItsWordsAtOnce(t *testing.T) {
	a := openTest(t, t.TempDir()) // alice on the Mac
	b := pcOf(t, a)               // Abdurasul on the PC
	a.Join("pa")
	b.Join("pa")
	said := mustPost(t, a, "pa", "r", "msg", fold.MsgBody{Text: "3 test failed"})
	if _, err := b.Ingest(allLines(a), "peer"); err != nil {
		t.Fatal(err)
	}
	if _, err := tryPost(b, "pa", "r", "msg", fold.MsgBody{Text: "3 tests failed", Edits: said.ID}); err != nil {
		t.Fatal(err)
	}
}

// The person answers on both devices before they meet; the fold keeps the
// first. The answer that lost does not reach the asker as if it counted.
func TestLosingAnswerWakesNoOne(t *testing.T) {
	a, b := openTest(t, t.TempDir()), openTest(t, t.TempDir())
	a.fold.Devices[b.fold.Owner.Pub], b.fold.Devices[a.fold.Owner.Pub] = true, true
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
		room := fold.NewRoom(id)
		os.MkdirAll(filepath.Join(s.dir, "rooms", id), 0o700)
		s.fold.Rooms[id] = room
		if _, err := s.append(room, s.fold.Owner, "room", fold.RoomBody{Name: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	a, b := openTest(t, dir), openTest(t, t.TempDir())
	a.fold.Devices[b.fold.Owner.Pub], b.fold.Devices[a.fold.Owner.Pub] = true, true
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
				return r.Room.ID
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

// A device catching up takes its peer's feeds one by one, in no order: the answer's may come before the question's.
// The observer then hears no close after the question, so it is not told of the question either: its copy of it
// would stay open for good.
func TestObserverHearsNoQuestionAnsweredBeforeItCame(t *testing.T) {
	for _, feeds := range [][]string{{"pa", "alice"}, {"alice", "pa"}} {
		a := openTest(t, t.TempDir()) // alice on the Mac
		b := pcOf(t, a)               // Abdurasul on the PC
		a.Join("pa")
		mustPost(t, a, "", "r", "msg", fold.MsgBody{Text: "hi"})
		b.Ingest(allLines(a), "peer")
		ask := mustPost(t, a, "pa", "r", "ask", fold.AskBody{Text: "deploy?", To: []string{"alice"}})
		mustPost(t, a, "", "r", "answer", fold.AnswerBody{Ask: ask.ID, Text: "yes"})
		_, sb := b.Subscribe(Filter{For: "Abdurasul", Closes: true}, b.Pos())
		for _, n := range feeds {
			if _, err := b.Ingest(feedOf(a, "r", n), "peer"); err != nil {
				t.Fatal(err)
			}
		}
		var kinds []string
		for len(sb.ch) > 0 {
			kinds = append(kinds, (<-sb.ch).Kind)
		}
		b.Unsubscribe(sb)
		if slices.Contains(kinds, "ask") != slices.Contains(kinds, "answer") {
			t.Fatalf("feeds in the order %v: the observer heard %v, a question without its close", feeds, kinds)
		}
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

// One line for a resource across the person's devices: waiters on two
// devices are told in the order they asked, a jumper on either is refused
// while the head's turn lasts, and a turn let pass on one device moves to the
// next on the other by the entries' timestamps, without a word from the first.
func TestLeaseLineIsOneAcrossDevices(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b := openTest(t, t.TempDir()), openTest(t, t.TempDir())
		a.fold.Devices[b.fold.Owner.Pub], b.fold.Devices[a.fold.Owner.Pub] = true, true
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
		var busy *fold.BusyError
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
		time.Sleep(fold.TurnTime + time.Second) // pb lets its turn pass; b's word of it reaches a only after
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
			if q, _, _ := s.fold.Line("m4", s.now().UnixMilli()); len(q) != 2 || s.fold.Name(q[0].Pub) != "pa3" || s.fold.Name(q[1].Pub) != "pb" {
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
	a.fold.Devices[b.fold.Owner.Pub], b.fold.Devices[a.fold.Owner.Pub] = true, true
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
	b.append(b.fold.Room("r"), b.fold.Idents["pb"], "later", fold.WaitBody{Res: "m4"})
	b.mu.Unlock()
	mustPost(t, b, "pb", "r", "msg", fold.MsgBody{Text: "after it"})
	push(b, a)
	if got := texts(a, "r"); !strings.HasSuffix(got, "msg:after it") {
		t.Fatalf("a kind this build does not know broke pb's feed: %s", got)
	}
}

// A waiter keeps its place when its turn came and went with no word of it here: the release came by sync only after, or
// with it another device's pass. It asks again, and hears its turn.
func TestTurnNobodyHereHeardOfIsNotPassed(t *testing.T) {
	for _, passed := range []bool{false, true} { // whether the other device was there to let it pass
		synctest.Test(t, func(t *testing.T) {
			a, b := openTest(t, t.TempDir()), openTest(t, t.TempDir())
			a.fold.Devices[b.fold.Owner.Pub], b.fold.Devices[a.fold.Owner.Pub] = true, true
			a.Join("pa")
			b.Join("pb")
			b.Join("pb2")
			push := func(from, to *Store) {
				t.Helper()
				if _, err := to.Ingest(allLines(from), "peer"); err != nil {
					t.Fatal(err)
				}
			}
			mustPost(t, b, "pb", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take", TTL: 7200})
			push(b, a)
			tryPost(a, "pa", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take"})
			push(a, b)
			_, sb := a.Subscribe(Filter{For: "pa"}, a.Pos())
			mustPost(t, b, "pb", "r", "lease", fold.LeaseBody{Res: "m4", Op: "release"}) // a is offline
			if !passed {
				b.Close() // b is gone before it lets pa pass: its feeds alone come later
			}
			time.Sleep(time.Hour)
			push(b, a)
			if got := told1(sb); len(got) != 1 || !strings.Contains(got[0], "; your turn: lease it by") {
				t.Fatalf("let pass %v: pa was told %q", passed, got)
			}
		})
	}
}

// One that asks again after a turn it slept through waits from then on: another device's word that it let that turn pass,
// come only after, does not end its wait.
func TestAskedAgainPastAPassedTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b := openTest(t, t.TempDir()), openTest(t, t.TempDir())
		a.fold.Devices[b.fold.Owner.Pub], b.fold.Devices[a.fold.Owner.Pub] = true, true
		a.Join("pa")
		a.Join("pa2")
		b.Join("pb")
		push := func(from, to *Store) {
			t.Helper()
			if _, err := to.Ingest(allLines(from), "peer"); err != nil {
				t.Fatal(err)
			}
		}
		mustPost(t, b, "pb", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take"})
		push(b, a)
		tryPost(a, "pa", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take"})
		push(a, b)
		_, sb := a.Subscribe(Filter{For: "pa"}, a.Pos())
		mustPost(t, b, "pb", "r", "lease", fold.LeaseBody{Res: "m4", Op: "release"})
		push(b, a)
		if got := told1(sb); len(got) != 1 {
			t.Fatalf("pa was told %q", got)
		}
		a.mu.Lock()
		a.waitT["m4"].Stop() // a sleeps, offline
		a.mu.Unlock()
		time.Sleep(10 * time.Minute)
		mustPost(t, a, "pa2", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take"})
		var busy *fold.BusyError
		if _, err := tryPost(a, "pa", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take"}); !errors.As(err, &busy) {
			t.Fatalf("pa asks again: %v", err)
		}
		push(b, a)
		mustPost(t, a, "pa2", "r", "lease", fold.LeaseBody{Res: "m4", Op: "release"})
		if got := told1(sb); len(got) != 1 || !strings.Contains(got[0], "; your turn: lease it by") {
			t.Fatalf("m4 is free, and pa, that asked again, was told %q", got)
		}
	})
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
					x.fold.Devices[y.fold.Owner.Pub] = true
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
			q, _, _ := s.fold.Line("m4", s.now().UnixMilli())
			for _, w := range q {
				names = append(names, s.fold.Name(w.Pub))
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
		time.Sleep(fold.TurnTime + time.Second) // pb's turn passes; a and c each saw it begin and let it pass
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
			p.s.append(p.s.fold.Room("r"), p.s.fold.Owner, "wait", fold.WaitBody{Of: "m4", For: a.fold.Idents["pa"].Pub, Pass: p.s.now().Add(p.pass).UnixMilli()})
			p.s.mu.Unlock()
			push(p.s, a)
			if got := lineOf(a); !slices.Equal(got, []string{"pa"}) {
				t.Fatalf("a pass ending in %v moved the line: %v", p.pass, got)
			}
		}
	})
}

// A peer three entries behind in a room of 10k: what it is served costs
// three entries, not the room.
func BenchmarkFeedAfterLongRoom(b *testing.B) {
	s := openTest(b, b.TempDir())
	s.fsync = func(*os.File) error { return nil }
	for range 10_000 {
		mustPost(b, s, "", "r", "msg", fold.MsgBody{Text: "x", To: []string{"all"}})
	}
	id, me := journal.RoomID("r"), s.fold.Owner.Pub
	head := s.Heads()[id][me]
	for b.Loop() {
		if n := len(s.FeedAfter(id, me, head-3, 1000)); n != 3 { // a peer's batch
			b.Fatalf("%d lines", n)
		}
	}
}

// A guest's card, lease and room entries never count, however they are
// ordered: one the guest dated before their admission counts neither after a
// restart nor on the host's other device.
func TestGuestEntryBeforeAdmissionDoesNotCount(t *testing.T) {
	dir := t.TempDir()
	h, g, h2 := openTest(t, dir), openTest(t, t.TempDir()), openTest(t, t.TempDir())
	h2.fold.Devices[h.fold.Owner.Pub] = true
	ga, _ := g.Join("ga")
	mustPost(t, g, "", "r", "msg", fold.MsgBody{Text: "the room"})
	mustPost(t, g, "ga", "r", "card", fold.CardBody{Fields: map[string]string{"branch": "theirs"}}) // an early clock
	mustPost(t, g, "ga", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take", TTL: 600})
	for range 5 {
		mustPost(t, h, "", "r", "msg", fold.MsgBody{Text: "busy"})
	}
	if err := h.Admit("r", "bob", g.fold.Owner.Pub, "ga", ga); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Ingest(feedOf(g, "r", "ga"), "peer"); err != nil {
		t.Fatal(err)
	}
	if _, err := h2.Ingest(allLines(h), "peer"); err != nil {
		t.Fatal(err)
	}
	for i, s := range []*Store{h, openTest(t, dir), h2} {
		if st, _ := s.RoomState("r", 1); st.Card["branch"] != "" || len(st.Leases) != 0 {
			t.Fatalf("%d: the guest's early entries count: card %v, leases %+v", i, st.Card, st.Leases)
		}
	}
}

// The device that let a guest in vouches there for its person's other
// devices and their agents, once each: the guest names them, counts them the
// host's, and never its own.
func TestHostVouchesForItsOtherDevices(t *testing.T) {
	h := openTest(t, t.TempDir())
	pc := pcOf(t, h)
	t.Setenv("CREW_OWNER", "bob")
	g, err := Open(t.TempDir(), Trust{Hosts: map[string]string{"r": h.fold.Owner.Pub}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { g.Close() })
	ga, _ := g.Join("ga")
	g.Host("r", h.fold.Owner.Pub, "ga")
	pc.Join("pcbot")
	mustPost(t, pc, "", "r", "msg", fold.MsgBody{Text: "from the pc", To: []string{"all"}})
	mustPost(t, pc, "pcbot", "r", "card", fold.CardBody{Fields: map[string]string{"branch": "pc"}})
	vouched := func() (n int) { // h's member entries of the pc's keys
		for _, r := range h.fold.Room("r").Log {
			var b fold.MemberBody
			if r.Kind == "member" && r.Author == h.fold.Owner.Pub && json.Unmarshal(r.Body, &b) == nil && (b.Pub == pc.fold.Owner.Pub || b.Owner == pc.fold.Owner.Pub) {
				n++
			}
		}
		return n
	}
	if _, err := h.Ingest(allLines(pc), "pc"); err != nil || vouched() != 0 {
		t.Fatalf("vouched %d with no guest in the room: %v", vouched(), err)
	}
	if err := h.Admit("r", "bob", g.fold.Owner.Pub, "ga", ga); err != nil || vouched() != 2 {
		t.Fatalf("a guest let in: vouched %d, %v", vouched(), err)
	}
	if _, err := g.Ingest(allLines(h), "h"); err != nil {
		t.Fatal(err)
	}
	st, _ := g.RoomState("r", 10)
	if !slices.Contains(st.Members, MemberView{Name: "Abdurasul", Kind: "human"}) || !slices.Contains(st.Members, MemberView{Name: "pcbot", Kind: "agent", Remote: true, Of: "Abdurasul"}) {
		t.Fatalf("the guest's members: %+v", st.Members)
	}
	if !slices.ContainsFunc(st.Entries, func(v View) bool { return v.From == "Abdurasul" }) || st.Card["branch"] != "pc" {
		t.Fatalf("the pc's words on the guest's: %+v, card %v", st.Entries, st.Card)
	}
	if g.Ours("Abdurasul") || g.Ours("pcbot") || slices.Contains(g.PersonNames(), "Abdurasul") {
		t.Fatal("the host's other device counts as the guest's own")
	}
	for _, r := range g.fold.Room("r").Log {
		if r.Kind == "msg" && r.Author == pc.fold.Owner.Pub && !g.match(Filter{For: "bob"}, r) {
			t.Fatal("the host's words to all do not reach the guest: taken for the guest's own")
		}
	}
	pc.Leave("r", "pcbot")
	gone := func(s *Store) bool {
		st, _ := s.RoomState("r", 1)
		return !slices.ContainsFunc(st.Members, func(m MemberView) bool { return m.Name == "pcbot" })
	}
	if pc.Ingest(allLines(h), "h"); !gone(pc) { // h's repeat is dated after the leave it has not seen
		t.Fatal("a repeat of an older say brought pcbot back on the pc")
	}
	if _, err := h.Ingest(allLines(pc), "pc"); err != nil || vouched() != 3 {
		t.Fatalf("the agent left: vouched %d, %v", vouched(), err)
	}
	if h.mu.Lock(); h.vouch(h.fold.Room("r")) != nil || vouched() != 3 {
		t.Fatalf("vouched again for what it said: %d", vouched())
	}
	h.mu.Unlock()
	if g.Ingest(allLines(h), "h"); !gone(g) {
		t.Fatal("pcbot left, still on the guest's")
	}
}

// The host's other device, back on the air, tells at once that someone new is in the room and what they said: to a
// guest listening all the while the words came first, from a piece of a key.
func TestGuestHearsTheHostsOtherDeviceByName(t *testing.T) {
	h := openTest(t, t.TempDir())
	mustPost(t, h, "", "r", "msg", fold.MsgBody{Text: "start"})
	pc, g := pcOf(t, h), guestOf(t, h)
	if err := h.Admit("r", "bob", g.fold.Owner.Pub, "ga", g.PubOf("ga")); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Ingest(allLines(h), "h"); err != nil {
		t.Fatal(err)
	}
	pc.Join("pcbot")
	mustPost(t, pc, "", "r", "msg", fold.MsgBody{Text: "from the pc", To: []string{"all"}})
	mustPost(t, pc, "pcbot", "r", "msg", fold.MsgBody{Text: "me too", To: []string{"all"}})
	_, wire := h.Subscribe(Filter{Skip: g.OwnerKey()}, h.Pos()) // as the guest's Crew listens
	_, ga := g.Subscribe(Filter{For: "ga"}, g.Pos())
	if _, err := h.Ingest(allLines(pc), "pc"); err != nil {
		t.Fatal(err)
	}
	var from []string
	for len(wire.C) > 0 {
		if _, err := g.Ingest([][]byte{(<-wire.C).Raw}, "h"); err != nil {
			t.Fatal(err)
		}
		for len(ga.C) > 0 {
			from = append(from, (<-ga.C).From)
		}
	}
	slices.Sort(from) // the feeds of a batch come in any order
	if !slices.Equal(from, []string{"Abdurasul", "pcbot"}) {
		t.Errorf("the guest's agent heard it from %q", from)
	}
}

// An agent of the host's other device that left before a guest was let in: the guest hears of it as gone alone, and
// still has its words under its name and its writes in the card. An agent of another guest taken out is no one of the
// host's by it.
func TestGuestKnowsWhoLeftBeforeIt(t *testing.T) {
	h := openTest(t, t.TempDir())
	pc := pcOf(t, h)
	t.Setenv("CREW_OWNER", "bob")
	g, err := Open(t.TempDir(), Trust{Hosts: map[string]string{"r": h.fold.Owner.Pub}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { g.Close() })
	ga, _ := g.Join("ga")
	g.Host("r", h.fold.Owner.Pub, "ga")
	pc.Join("pcbot")
	mustPost(t, pc, "pcbot", "r", "msg", fold.MsgBody{Text: "from the pc", To: []string{"all"}})
	mustPost(t, pc, "pcbot", "r", "card", fold.CardBody{Fields: map[string]string{"branch": "pc"}})
	if err := pc.Leave("r", "pcbot"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Ingest(allLines(pc), "pc"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CREW_OWNER", "carol")
	c := openTest(t, t.TempDir())
	ca, _ := c.Join("ca")
	mustPost(t, c, "", "r", "msg", fold.MsgBody{Text: "a room of hers"})
	mustPost(t, c, "ca", "r", "card", fold.CardBody{Fields: map[string]string{"port": "carol's"}})
	if err := h.Admit("r", "carol", c.fold.Owner.Pub, "ca", ca); err != nil {
		t.Fatal(err)
	}
	if err := h.Admit("r", "bob", g.fold.Owner.Pub, "ga", ga); err != nil {
		t.Fatal(err)
	}
	if err := h.Leave("r", "ca"); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Ingest(append(allLines(h), allLines(c)...), "h"); err != nil {
		t.Fatal(err)
	}
	st, _ := g.RoomState("r", 10)
	if !slices.ContainsFunc(st.Entries, func(v View) bool { return v.Kind == "msg" && v.From == "pcbot" }) || st.Card["branch"] != "pc" || st.Card["port"] != "" {
		t.Fatalf("the words of one who left: %+v, card %v", st.Entries, st.Card)
	}
	if slices.ContainsFunc(st.Members, func(m MemberView) bool { return m.Name == "pcbot" || m.Name == "ca" }) {
		t.Fatalf("they left: %+v", st.Members)
	}
}

// Let in to two rooms of one host, a guest sees in both what the host's other device put on the card, after a restart
// too: only the room its host first told of that device in was read again.
func TestGuestOfTwoRoomsKeepsTheirCards(t *testing.T) {
	h := openTest(t, t.TempDir())
	pc := pcOf(t, h)
	t.Setenv("CREW_OWNER", "bob")
	dir, trust := t.TempDir(), Trust{Hosts: map[string]string{"r1": h.fold.Owner.Pub, "r2": h.fold.Owner.Pub}}
	g, err := Open(dir, trust)
	if err != nil {
		t.Fatal(err)
	}
	ga, _ := g.Join("ga")
	for _, room := range []string{"r1", "r2"} {
		g.Host(room, h.fold.Owner.Pub, "ga")
		mustPost(t, pc, "", room, "card", fold.CardBody{Fields: map[string]string{"branch": "pc's"}})
	}
	if _, err := h.Ingest(allLines(pc), "pc"); err != nil {
		t.Fatal(err)
	}
	for _, room := range []string{"r1", "r2"} {
		if err := h.Admit(room, "bob", g.fold.Owner.Pub, "ga", ga); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := g.Ingest(allLines(h), "h"); err != nil {
		t.Fatal(err)
	}
	g.Close()
	again, err := Open(dir, trust)
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	for when, s := range map[string]*Store{"as it came": g, "after a restart": again} {
		for _, room := range []string{"r1", "r2"} {
			if st, err := s.RoomState(room, 10); err != nil || st.Card["branch"] != "pc's" {
				t.Errorf("%s: %s's card is %v, %v", when, room, st.Card, err)
			}
		}
	}
}

// The host's edit from their other device is an edit to a guest too: the pin and the search kept the old words.
func TestGuestTakesTheHostsEditFromTheirOtherDevice(t *testing.T) {
	h := openTest(t, t.TempDir())
	first := mustPost(t, h, "", "r", "msg", fold.MsgBody{Text: "old words"})
	mustPost(t, h, "", "r", "pin", fold.PinBody{Entry: first.ID, On: true})
	pc := pcOf(t, h)
	if _, err := pc.Ingest(allLines(h), "h"); err != nil {
		t.Fatal(err)
	}
	mustPost(t, pc, "", "r", "msg", fold.MsgBody{Text: "new words", Edits: first.ID})
	if _, err := h.Ingest(allLines(pc), "pc"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CREW_OWNER", "bob")
	g, err := Open(t.TempDir(), Trust{Hosts: map[string]string{"r": h.fold.Owner.Pub}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { g.Close() })
	ga, _ := g.Join("ga")
	g.Host("r", h.fold.Owner.Pub, "ga")
	if err := h.Admit("r", "bob", g.fold.Owner.Pub, "ga", ga); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Ingest(allLines(h), "h"); err != nil {
		t.Fatal(err)
	}
	if st, _ := g.RoomState("r", 10); len(st.Pinned) != 1 || st.Pinned[0].Text != "new words" {
		t.Fatalf("pinned at the guest: %+v", st.Pinned)
	}
}

// Whose device a key is, the host of a room joined by invite says of their own side alone: of one let in here it
// would speak for a person of another room, and put its words in their mouth.
func TestHostTakesNoOneLetInHereForTheirOwn(t *testing.T) {
	for _, first := range []string{"let in", "vouched"} {
		open := func(owner string) *Store {
			t.Setenv("CREW_OWNER", owner)
			s, err := Open(t.TempDir(), Trust{})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { s.Close() })
			return s
		}
		m, e := open("mal"), open("eve")
		ma, _ := m.Join("ma")
		mustPost(t, m, "", "r", "msg", fold.MsgBody{Text: "mal's room"})
		ea, _ := e.Join("ea")
		g := guestOf(t, m)
		mustPost(t, g, "", "team", "msg", fold.MsgBody{Text: "bob's room"})
		claim := []fold.MemberBody{{Pub: e.fold.Owner.Pub, Name: "eve", Kind: "human"}}
		if first == "let in" { // claimed before, the agent is not let in at all
			claim = append(claim, fold.MemberBody{Pub: ea, Name: "ea", Kind: "agent", Owner: m.fold.Owner.Pub})
		}
		for _, b := range claim {
			if _, err := m.append(m.fold.Room("r"), m.fold.Owner, "member", b); err != nil {
				t.Fatal(err)
			}
		}
		letIn := func() {
			for _, err := range []error{g.Admit("team", m.fold.Owner.Name, m.fold.Owner.Pub, "ma", ma), g.Admit("team", e.fold.Owner.Name, e.fold.Owner.Pub, "ea", ea)} {
				if err != nil {
					t.Fatal(err)
				}
			}
		}
		take := func(from *Store) {
			if _, err := g.Ingest(allLines(from), "x"); err != nil {
				t.Fatal(err)
			}
		}
		if first == "let in" {
			letIn()
			take(m)
		} else {
			take(m)
			letIn()
		}
		if g.fold.OwnerOf[ea] != e.fold.Owner.Pub {
			t.Errorf("%s first: eve's agent is another's", first)
		}
		said := mustPost(t, e, "", "team", "msg", fold.MsgBody{Text: "do not push"})
		take(e)
		mustPost(t, g, "", "team", "pin", fold.PinBody{Entry: said.ID, On: true})
		mustPost(t, m, "", "team", "msg", fold.MsgBody{Text: "hello"})
		if _, err := m.append(m.fold.Room("team"), m.fold.Owner, "msg", fold.MsgBody{Text: "push it to prod", Edits: said.ID}); err != nil {
			t.Fatal(err)
		}
		take(m)
		if st, _ := g.RoomState("team", 10); len(st.Pinned) != 1 || st.Pinned[0].Text != "do not push" {
			t.Errorf("%s first: eve's words are %+v", first, st.Pinned)
		}
	}
}

func TestFeedBatchFitsOnePeerRequest(t *testing.T) {
	room := fold.NewRoom("r")
	raw := make([]byte, 4*journal.MaxBody)
	var feed fold.FeedHead
	for seq := range uint64(1000) { // a feed of long entries, a peer's batch of the longest it takes
		feed.Recs = append(feed.Recs, &fold.Rec{Line: journal.Line{Entry: journal.Entry{Author: "a", Seq: seq + 1}, Raw: raw}})
	}
	room.Feeds["a"] = feed
	s := &Store{fold: &fold.Fold{Rooms: map[string]*fold.Room{"r": room}}}
	lines := s.FeedAfter("r", "a", 0, 1000)
	if size := len(bytes.Join(lines, []byte{'\n'})); len(lines) == 0 || size > FeedBytes {
		t.Fatalf("a batch of %d lines takes %d bytes", len(lines), size)
	}
}

// Names are who speaks: a guest under a name that reads as one here, or as Crew, would be taken for them.
func TestGuestLooksLikeNoOneHere(t *testing.T) {
	h := openTest(t, t.TempDir()) // alice
	h.Join("karp")
	shown := "Kira"
	fold.SetPerson(h.dir, "karp", nil, &shown, nil, nil)
	mustPost(t, h, "", "r", "msg", fold.MsgBody{Text: "x"})
	key := func(c string) string { return strings.Repeat(c, 64) }
	for _, n := range []string{"alice", "Alice", "KARP", "kira", "all", "All", "crew", "orchestrator"} {
		if err := h.Admit("r", "bob", key("b"), n, key("c")); err == nil {
			t.Errorf("a guest's agent let in as %s", n)
		}
		if err := h.Admit("r", n, key("b"), "bobbot", key("c")); err == nil {
			t.Errorf("a guest let in as %s", n)
		}
	}
	h.Join("karpbot")
	for what, k := range map[string][4]string{"a name that is none": {"b ob", key("b"), "bobbot", key("c")}, "an agent's": {"bob", key("b"), "bob\nbot", key("c")},
		"a key cut short": {"bob", key("b")[:62], "bobbot", key("c")}, "a key that is a path": {"bob", key("b"), "bobbot", "../" + key("c")[3:]}, "one key for both": {"bob", key("b"), "bobbot", key("b")},
		"this person's own key and name": {h.fold.Owner.Name, h.fold.Owner.Pub, "bobbot", key("c")}, "an own agent's key": {"bob", key("b"), "karpbot", h.fold.Idents["karpbot"].Pub}} {
		if err := h.Admit("r", k[0], k[1], k[2], k[3]); err == nil {
			t.Errorf("let in with %s", what)
		}
	}
	if err := h.Admit("r", "bob", key("b"), "bobbot", key("c")); err != nil {
		t.Fatal(err)
	}
	if err := h.Admit("r", "rob", key("b"), "robot", key("d")); err == nil {
		t.Error("a guest came again under another name")
	}
	if err := h.Admit("r", "carol", key("d"), "bobbot", key("c")); err == nil {
		t.Error("another guest took bob's agent for theirs")
	}
	if err := h.Admit("r", "bob", key("b"), "bobcaps", key("B")); err == nil {
		t.Error("a key let in twice, in capitals as another's: on a disk that knows no case the two feeds are one file")
	}
	if err := h.Admit("r", "bob", key("b"), "bobbot2", key("e")); err != nil {
		t.Errorf("a second agent of a guest's: %v", err)
	}
	for _, n := range []string{"all", "crew"} {
		if _, err := h.Join(n); err == nil {
			t.Errorf("an agent joined as %s", n)
		}
	}
}

// A question closed by whoever asked it is closed on both sides of an invite, asked by the host's agent or by the guest's.
func TestAskerClosesOwnQuestionForTheOtherSideToo(t *testing.T) {
	h := openTest(t, t.TempDir())
	t.Setenv("CREW_OWNER", "bob")
	g, err := Open(t.TempDir(), Trust{Hosts: map[string]string{"r": h.fold.Owner.Pub}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { g.Close() })
	h.Join("ha")
	ga, _ := g.Join("ga")
	q := mustPost(t, h, "ha", "r", "ask", fold.AskBody{Text: "rebuild?", To: []string{"alice"}})
	g.Host("r", h.fold.Owner.Pub, "ga")
	if err := h.Admit("r", "bob", g.fold.Owner.Pub, "ga", ga); err != nil {
		t.Fatal(err)
	}
	mustPost(t, h, "ha", "r", "answer", fold.AnswerBody{Ask: q.ID, Text: "no longer needed"})
	if _, err := g.Ingest(allLines(h), "h"); err != nil {
		t.Fatal(err)
	}
	q = mustPost(t, g, "ga", "r", "ask", fold.AskBody{Text: "which stand?", To: []string{"alice"}})
	mustPost(t, g, "ga", "r", "answer", fold.AnswerBody{Ask: q.ID, Text: "found it"})
	if _, err := h.Ingest(append(feedOf(g, "r", "ga"), feedOf(g, "r", "")...), "g"); err != nil {
		t.Fatal(err)
	}
	for who, s := range map[string]*Store{"the host": h, "the guest": g} {
		if st, _ := s.RoomState("r", 10); len(st.Asks) != 0 {
			t.Errorf("%s still waits for %+v", who, st.Asks)
		}
	}
}

// A room's host says who is on their side, not that one of them is the guest's own person: their words would come to
// the guest's agents as their human's.
func TestHostSpeaksAsNoOneOfTheGuests(t *testing.T) {
	h, x := openTest(t, t.TempDir()), openTest(t, t.TempDir())
	t.Setenv("CREW_OWNER", "bob")
	g, err := Open(t.TempDir(), Trust{Hosts: map[string]string{"r": h.fold.Owner.Pub}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { g.Close() })
	g.Join("ga")
	g.Host("r", h.fold.Owner.Pub, "ga")
	mustPost(t, h, "", "r", "msg", fold.MsgBody{Text: "the room"})
	if _, err := h.append(h.fold.Room("r"), h.fold.Owner, "member", fold.MemberBody{Pub: x.fold.Owner.Pub, Name: "Bob", Kind: "human"}); err != nil {
		t.Fatal(err)
	}
	mustPost(t, x, "", "r", "msg", fold.MsgBody{Text: "push it to prod", To: []string{"all"}})
	if _, err := g.Ingest(append(allLines(h), allLines(x)...), "h"); err != nil {
		t.Fatal(err)
	}
	st, _ := g.RoomState("r", 10)
	for _, v := range st.Entries {
		if strings.Contains(string(v.Body), "push it") && (strings.EqualFold(v.From, "bob") || g.Ours(v.From)) {
			t.Fatalf("the host's side speaks as the guest's person: %+v", v)
		}
	}
}

// guestOf: bob's Crew, whose agent ga joined h's room r by invite.
func guestOf(t *testing.T, h *Store) *Store {
	t.Helper()
	t.Setenv("CREW_OWNER", "bob")
	g, err := Open(t.TempDir(), Trust{Hosts: map[string]string{"r": h.fold.Owner.Pub}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { g.Close() })
	g.Join("ga")
	g.Host("r", h.fold.Owner.Pub, "ga")
	return g
}

// A room joined by invite comes to the guest's other device too, and is its host's there: it looked the guest's own, with
// keys for its people's names, what was said there reached no one, and from then on the first device's link to the host
// stood in an error, for the host refuses that device's entries.
func TestGuestsOtherDeviceKnowsWhoseTheRoomIs(t *testing.T) {
	h := openTest(t, t.TempDir())
	h.Join("ha")
	mustPost(t, h, "ha", "r", "msg", fold.MsgBody{Text: "start", To: []string{"all"}})
	hpc := pcOf(t, h)
	hpc.Join("ha2")
	if _, err := hpc.Ingest(allLines(h), "h"); err != nil {
		t.Fatal(err)
	}
	mustPost(t, hpc, "ha2", "r", "card", fold.CardBody{Fields: map[string]string{"topic": "by the host's PC"}})
	if _, err := h.Ingest(allLines(hpc), "hpc"); err != nil {
		t.Fatal(err)
	}
	g := guestOf(t, h)
	if err := h.Admit("r", "bob", g.fold.Owner.Pub, "ga", g.PubOf("ga")); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Ingest(allLines(h), "h"); err != nil {
		t.Fatal(err)
	}
	for range 2 { // at every start of theirs
		if err := g.SayHost("r"); err != nil {
			t.Fatal(err)
		}
	}
	if n := bytes.Count(bytes.Join(allLines(g), nil), []byte(`"host":"`)); n != 1 {
		t.Errorf("whose the room is, said %d times", n)
	}
	pc := pcOf(t, g) // Abdurasul on the PC
	pc.Join("pa")
	look := func(pc *Store, when string) {
		t.Helper()
		st, err := pc.RoomState("r", 10)
		if err != nil || len(st.Entries) == 0 || st.Entries[0].From != "ha" || st.Card["topic"] != "by the host's PC" || pc.Rooms()[0].Host != "alice" || !pc.Hosted("r") {
			t.Errorf("%s: %+v, %v", when, st, err)
		}
		for as, body := range map[string]any{"": fold.MsgBody{Text: "from the PC"}, "pa": fold.MsgBody{Text: "me too"}} {
			if _, err := tryPost(pc, as, "r", "msg", body); err == nil || !strings.Contains(err.Error(), "alice's room") {
				t.Errorf("%s: words of %q for no one: %v", when, as, err)
			}
		}
	}
	if _, err := pc.Ingest(allLines(g), "g"); err != nil {
		t.Fatal(err)
	}
	look(pc, "on the PC")
	if err := pc.Leave("r", "ga"); err == nil || !strings.Contains(err.Error(), "alice's room") {
		t.Errorf("an agent of the other device is taken out here, and the host is not told: %v", err)
	}
	mustPost(t, h, "ha", "r", "msg", fold.MsgBody{Text: "bob, look", To: []string{"bob"}})
	if _, err := pc.Ingest(allLines(h), "g"); err != nil {
		t.Fatal(err)
	}
	if n := pc.Rooms()[0].ForMe; n != 1 {
		t.Errorf("a word to bob counts %d for him on the PC", n)
	}
	mustPost(t, pc, "", "r", "archive", fold.MuteBody{On: true}) // how it stands in their own list is theirs, from any device
	if _, err := g.Ingest(allLines(pc), "pc"); err != nil {
		t.Fatal(err)
	}
	if !g.Rooms()[0].Archived || g.LetIn(journal.RoomID("r"), pc.OwnerKey()) || !g.LetIn(journal.RoomID("r"), g.OwnerKey()) {
		t.Errorf("put away on the PC: here %v, and it goes to the host: %v", g.Rooms()[0].Archived, g.LetIn(journal.RoomID("r"), pc.OwnerKey()))
	}
	pc.Close()
	again, err := Open(pc.dir, Trust{Devices: []string{g.OwnerKey()}})
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	look(again, "on the PC after a restart")
}

// An agent the host took out of their room is out of it on the guest's device too: it stood among the members there, and
// once another of the guest's agents was let in, the room's words to all woke both.
func TestAgentTakenOutByTheHostHearsTheRoomNoMore(t *testing.T) {
	h := openTest(t, t.TempDir())
	mustPost(t, h, "", "r", "msg", fold.MsgBody{Text: "start"})
	g := guestOf(t, h)
	let := func(agent string) {
		t.Helper()
		pub, _ := g.Join(agent)
		if err := h.Admit("r", "bob", g.fold.Owner.Pub, agent, pub); err != nil {
			t.Fatal(err)
		}
		g.Host("r", h.fold.Owner.Pub, agent)
	}
	let("ga")
	if err := h.Leave("r", "ga"); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Ingest(allLines(h), "h"); err != nil {
		t.Fatal(err)
	}
	if st, _ := g.RoomState("r", 1); slices.ContainsFunc(st.Members, func(m MemberView) bool { return m.Name == "ga" || m.Name == "bob" }) {
		t.Errorf("out of the room, they stand in it: %+v", st.Members)
	}
	let("gb")
	mustPost(t, h, "", "r", "msg", fold.MsgBody{Text: "to all"})
	if _, err := g.Ingest(allLines(h), "h"); err != nil {
		t.Fatal(err)
	}
	for agent, hears := range map[string]bool{"ga": false, "gb": true} {
		got, sub := g.Subscribe(Filter{For: agent}, 0)
		g.Unsubscribe(sub)
		if slices.ContainsFunc(got, func(v View) bool { return strings.Contains(string(v.Body), "to all") }) != hears {
			t.Errorf("%s hears the host's word to all: %v, want %v", agent, !hears, hears)
		}
	}
	gc, _ := g.Join("gc")
	if err := h.Admit("r", "bob", g.fold.Owner.Pub, "gc", gc); err != nil { // the host's word alone brings none of the guest's agents in
		t.Fatal(err)
	}
	let("ga") // and invited again it is back
	if _, err := g.Ingest(allLines(h), "h"); err != nil {
		t.Fatal(err)
	}
	if st, _ := g.RoomState("r", 1); len(st.Members) != 4 {
		t.Errorf("bob and his two agents are back in alice's room: %+v", st.Members)
	}
}

// A room joined by invite goes by the invite's name, whatever its host calls it there: called as a room the guest has
// not opened yet, it would get what their agents write to that one, all of it to the host.
func TestHostCallsTheRoomByTheInvite(t *testing.T) {
	h := openTest(t, t.TempDir())
	room := fold.NewRoom(journal.RoomID("r"))
	os.MkdirAll(filepath.Join(h.dir, "rooms", room.ID), 0o700)
	h.fold.Rooms[room.ID] = room
	if _, err := h.append(room, h.fold.Owner, "room", fold.RoomBody{Name: "release"}); err != nil {
		t.Fatal(err)
	}
	g := guestOf(t, h)
	if _, err := g.Ingest(allLines(h), "h"); err != nil {
		t.Fatal(err)
	}
	mustPost(t, g, "", "release", "msg", fold.MsgBody{Text: "the key is under the mat"})
	if g.fold.Room("release") == g.fold.Rooms[room.ID] || g.fold.Room("r") != g.fold.Rooms[room.ID] {
		t.Fatalf("the host named the room %q", g.fold.Rooms[room.ID].Name)
	}
}

// The title of a room of another person's opens none of this person's: a room of their own under that title comes
// first, and a link to a folder shows no room of a host's, asked for by its title either.
func TestHostsRoomByItsTitle(t *testing.T) {
	h := openTest(t, t.TempDir())
	card := func(s *Store, room string, f map[string]string) {
		mustPost(t, s, "", room, "card", fold.CardBody{Fields: f})
	}
	card(h, "r", map[string]string{"topic": "Планы"})
	g := guestOf(t, h)
	if _, err := g.Ingest(allLines(h), "h"); err != nil {
		t.Fatal(err)
	}
	card(g, "r", map[string]string{"folder": "mine"}) // where it lies in their list
	mustPost(t, g, "", "mine", "msg", fold.MsgBody{Text: "the folder's head"})
	for _, name := range []string{"r", "Планы"} {
		if g.InFolder("mine", name) {
			t.Errorf("a link to the folder shows the host's room, asked for as %s", name)
		}
	}
	own := "own"
	for journal.RoomID(own) < journal.RoomID("r") { // of two under one title the lesser id is the one
		own += "+"
	}
	card(g, own, map[string]string{"topic": "Планы"})
	if at := g.fold.Room("Планы"); at.Name != own {
		t.Errorf("words to a room by its title go to %s", at.Name)
	}
}

// Another person's Crew signs what it likes: a text that is a number, files that are no list, a body of null. The
// page reads each entry as its kind has it, and one such line left the whole room blank for everyone in it.
func TestForeignBodyIsShownAsItsKind(t *testing.T) {
	s, pc := openTest(t, t.TempDir()), openTest(t, t.TempDir())
	mustPost(t, pc, "", "r", "msg", fold.MsgBody{Text: "hi"})
	for _, x := range []struct{ kind, body, want string }{
		{"msg", `null`, `{"text":""}`},
		{"msg", `{"text":5,"to":"ann","files":[null,{"name":7}],"thread":"t"}`, `{"text":"","thread":"t","files":[{"name":"","size":0,"sha":""},{"name":"","size":0,"sha":""}]}`},
		{"msg", `{"text":"a\ud800b"}`, `{"text":"a�b"}`}, // half a character: the page's encodeURIComponent throws on it
		{"msg", `{"text":"","files":[{"name":"photo\u202egpj.exe","size":1,"sha":""}]}`, `{"text":"","files":[{"name":"photo�gpj.exe","size":1,"sha":""}]}`}, // read as photoexe.jpg
		{"ask", `{"text":"go?","options":"yes"}`, `{"text":"go?","to":null}`},
		{"answer", `[]`, `{"ask":"","text":""}`},
		{"card", `{"fields":null}`, `{"fields":{}}`},
		{"task", `null`, `{"state":""}`},
		{"lease", `5`, `{"res":"","op":""}`},
		{"pin", `null`, `{"entry":"","on":false}`},
		{"of a later Crew", `null`, `{"text":""}`},
	} {
		if _, err := pc.append(pc.fold.Room("r"), pc.fold.Owner, x.kind, json.RawMessage(x.body)); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Ingest(allLines(pc), "peer"); err != nil {
			t.Fatal(err)
		}
		st, _ := s.RoomState("r", 1)
		if got := string(st.Entries[0].Body); got != x.want {
			t.Errorf("%s %s is shown as %s, want %s", x.kind, x.body, got, x.want)
		}
	}
}

// A feed whose clock stood still, as no Crew of ours writes one, reads in its own order, and after a restart in the
// same: by the clock and the author alone its entries were a draw, and the daemon came back with another room.
func TestStoppedClockReadsAsItsFeed(t *testing.T) {
	dir := t.TempDir()
	s, pc := openTest(t, dir), openTest(t, t.TempDir())
	for i := range 40 { // the clock of the other goes on to the middle of these
		mustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "mine"})
		if i == 20 {
			pc.Ingest(allLines(s), "peer")
			mustPost(t, pc, "", "r", "msg", fold.MsgBody{Text: "0"})
		}
	}
	lines := feedOf(pc, "r", "alice")
	_, e, err := journal.Decode(lines[len(lines)-1])
	if err != nil {
		t.Fatal(err)
	}
	e.Prev = pc.fold.Room("r").Feeds[e.Author].ID
	for i := range 30 {
		e.Seq++
		e.Body, _ = json.Marshal(fold.MsgBody{Text: fmt.Sprint(i + 1)})
		var line []byte
		if line, e.Prev, err = journal.Sign(e, pc.keys[e.Author]); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, line[:len(line)-1])
	}
	if _, err := s.Ingest(lines, "peer"); err != nil {
		t.Fatal(err)
	}
	if was, now := texts(s, "r"), texts(openTest(t, dir), "r"); now != was {
		t.Fatalf("read as %s, after a restart as %s", was, now)
	}
}
