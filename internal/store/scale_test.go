package store

import (
	"bufio"
	"cmp"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/journal"
)

// BenchmarkScale times what the page and agents do on a store with one room
// of CREW_SCALE entries (default 100000; a comma list runs each) and 50 rooms
// of 1000, the store writing as the daemon does, fsync included; CREW_REAL=<dir>
// also times a copy of that store. Not in -short.
//
//	CREW_SCALE=100000,1000000 go test ./internal/store -run '^$' -bench Scale -benchtime 3s
func BenchmarkScale(b *testing.B) {
	if testing.Short() {
		b.Skip("scale: not in -short")
	}
	for n := range strings.SplitSeq(cmp.Or(os.Getenv("CREW_SCALE"), "100000"), ",") {
		big, err := strconv.Atoi(n)
		if err != nil {
			b.Fatal(err)
		}
		b.Run(n, func(b *testing.B) {
			dir := b.TempDir()
			t := time.Now()
			scaleFixture(b, dir, big, 50, 1000)
			b.Logf("fixture of %d entries in %v", big+50*1000, time.Since(t).Round(time.Millisecond))
			scaleRun(b, dir, Trust{}, "big", "s07")
		})
	}
	if dir := os.Getenv("CREW_REAL"); dir != "" {
		b.Run("real", func(b *testing.B) {
			cp := b.TempDir()
			if err := os.CopyFS(cp, os.DirFS(dir)); err != nil {
				b.Fatal(err)
			}
			trust := trustOf(b, cp)
			s, err := Open(cp, trust)
			if err != nil {
				b.Fatal(err)
			}
			rooms := s.Rooms()
			s.Close()
			slices.SortFunc(rooms, func(a, b RoomInfo) int { return b.Entries - a.Entries })
			scaleRun(b, cp, trust, rooms[0].Name, rooms[len(rooms)/2].Name)
		})
	}
}

// scaleRun times, on the store in dir, its Open and what the page asks on
// each event (rooms, asks, the open room's 300 entries) and an agent's
// writes, idle and while another writer keeps posting into the big room.
func scaleRun(b *testing.B, dir string, trust Trust, big, small string) {
	b.Run("open", func(b *testing.B) {
		var heap uint64
		for range b.N {
			before := liveHeap()
			s, err := Open(dir, trust)
			if err != nil {
				b.Fatal(err)
			}
			b.StopTimer()
			heap = liveHeap() - before
			s.Close()
			b.StartTimer()
		}
		b.ReportMetric(float64(heap)/1e6, "heap-MB")
	})
	s, err := Open(dir, trust)
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	s.fsync = (*os.File).Sync                  // as the daemon writes: a test's store spares the drive its flush
	text := strings.Repeat("lorem ipsum ", 80) // ~1 KB, a typical message
	post := func(room string) func() {
		return func() {
			if _, err := tryPost(s, "", room, "msg", fold.MsgBody{Text: text, To: []string{"all"}}); err != nil {
				b.Fatal(err)
			}
		}
	}
	reply := func() { // a reply walks the room for the short id it names (resolve)
		st, _ := s.RoomState(big, 1)
		if _, err := tryPost(s, "", big, "msg", fold.MsgBody{Text: "ok", Thread: st.Entries[0].ID[:8]}); err != nil {
			b.Fatal(err)
		}
	}
	for _, n := range []string{"helper", "helper2"} {
		if _, err := s.Join(n); err != nil {
			b.Fatal(err)
		}
	}
	talk := func() { // an agent no human spoke to here looks for such words through the whole room
		if _, err := tryPost(s, "helper", big, "msg", fold.MsgBody{Text: "ok", To: []string{"helper2"}}); err != nil {
			b.Fatal(err)
		}
	}
	reads := []struct {
		name string
		f    func()
	}{
		{"rooms", func() { s.Rooms() }},
		{"asks", func() { s.OpenAsks(s.Owner()) }},
		{"state-big", func() { s.RoomState(big, 300) }},
		{"state-small", func() { s.RoomState(small, 300) }},
		{"post-small", post(small)},
		{"reply-big", reply},
		{"talk-big", talk},
	}
	for _, r := range reads {
		b.Run(r.name, func(b *testing.B) { latency(b, r.f) })
	}
	for _, r := range reads[:5] {
		b.Run(r.name+"/loaded", func(b *testing.B) {
			stop, done := make(chan struct{}), make(chan struct{})
			go func() { // another agent writing into the big room as fast as the store takes it
				defer close(done)
				for {
					select {
					case <-stop:
						return
					default:
						if _, err := tryPost(s, "", big, "msg", fold.MsgBody{Text: text, To: []string{"all"}}); err != nil {
							b.Error(err) // not Fatal: this is not the benchmark's goroutine
							return
						}
					}
				}
			}()
			latency(b, r.f)
			close(stop)
			<-done
		})
	}
	b.Run("state-big/pinned", func(b *testing.B) { // the page's read of a room with a message pinned to its top
		v, err := tryPost(s, "", big, "msg", fold.MsgBody{Text: text, To: []string{"all"}})
		if err == nil {
			_, err = tryPost(s, "", big, "pin", fold.PinBody{Entry: v.ID, On: true})
		}
		if err != nil {
			b.Fatal(err)
		}
		latency(b, reads[2].f)
	})
}

// latency runs f in the loop and reports its median and 99th percentile.
func latency(b *testing.B, f func()) {
	var ds []time.Duration
	for b.Loop() {
		t := time.Now()
		f()
		ds = append(ds, time.Since(t))
	}
	slices.Sort(ds)
	ms := func(d time.Duration) float64 { return float64(d) / 1e6 }
	b.ReportMetric(ms(ds[len(ds)/2]), "p50-ms")
	b.ReportMetric(ms(ds[len(ds)*99/100]), "p99-ms")
}

func liveHeap() uint64 {
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}

// scaleFixture writes into dir a store as the daemon would leave it: the
// human and seven agents, a room "big" of big entries and rooms s00… of
// small entries each, of kinds as a real store has them, signed straight
// into the feeds: Post would take minutes for a million.
func scaleFixture(b *testing.B, dir string, big, rooms, small int) {
	s := openTest(b, dir)
	ids := []*fold.Ident{s.fold.Owner}
	for i := range 7 {
		if _, err := s.Join(fmt.Sprintf("a%d", i)); err != nil {
			b.Fatal(err)
		}
		ids = append(ids, s.fold.Idents[fmt.Sprintf("a%d", i)])
	}
	s.Close()
	// People as a store of that size has them: a room's state names its members by them.
	if _, err := fold.EditPeople(dir, func(m map[string]fold.Person) error {
		for i := range 100 {
			m[fmt.Sprintf("a%d", i)] = fold.Person{Display: fmt.Sprintf("Agent %d", i), Gender: "she", Role: "builder"}
		}
		return nil
	}); err != nil {
		b.Fatal(err)
	}
	order, err := os.OpenFile(filepath.Join(dir, "order"), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		b.Fatal(err)
	}
	defer order.Close()
	g := &gen{b: b, dir: dir, ids: ids, keys: s.keys, order: bufio.NewWriter(order), rng: rand.New(rand.NewPCG(1, 2)),
		ts: time.Now().Add(-time.Duration(big+rooms*small) * time.Second).UnixMilli()}
	g.room("big", big)
	for i := range rooms {
		g.room(fmt.Sprintf("s%02d", i), small)
	}
	if err := g.order.Flush(); err != nil {
		b.Fatal(err)
	}
}

type gen struct {
	b       *testing.B
	dir     string
	ids     []*fold.Ident
	keys    map[string]ed25519.PrivateKey
	order   *bufio.Writer
	rng     *rand.Rand
	lamport uint64
	ts      int64
}

// words: text to cut messages from.
var words = strings.Repeat("the build on main4 passed; e2e next, then the audit. ", 40)

// room writes a room of n entries: a msg 200-2000 bytes in four of five,
// the rest cards, tasks, questions and their answers, leases.
func (g *gen) room(name string, n int) {
	id := journal.RoomID(name)
	if err := os.MkdirAll(filepath.Join(g.dir, "rooms", id), 0o700); err != nil {
		g.b.Fatal(err)
	}
	owner := g.ids[0]
	heads := map[string]journal.Head{}
	es := make([]journal.Entry, 0, n)
	add := func(by *fold.Ident, kind string, body any) string {
		bb, _ := json.Marshal(body)
		h := heads[by.Pub]
		g.lamport++
		e := journal.Entry{V: 1, Room: id, Author: by.Pub, Seq: h.Seq + 1, Prev: h.ID, Lamport: g.lamport, TS: g.ts + int64(g.lamport)*1000, Kind: kind, Body: bb}
		raw, _ := json.Marshal(e) // an entry's id is the hash of it as signed (journal.Sign)
		sum := sha256.Sum256(raw)
		heads[by.Pub] = journal.Head{Seq: e.Seq, ID: hex.EncodeToString(sum[:])}
		es = append(es, e)
		return heads[by.Pub].ID
	}
	add(owner, "room", fold.RoomBody{Name: name})
	for _, m := range g.ids {
		add(owner, "member", fold.MemberBody{Pub: m.Pub, Name: m.Name, Kind: m.Kind, Owner: owner.Pub})
	}
	var asks, tasks []string
	holder := (*fold.Ident)(nil)
	for i := len(es); i < n; i++ {
		by, to := g.ids[i%len(g.ids)], g.ids[(i+1)%len(g.ids)].Name
		switch k := i % 100; {
		case k < 80:
			rcpt := []string{to}
			if k%4 == 0 {
				rcpt = []string{"all"}
			}
			add(by, "msg", fold.MsgBody{Text: words[:200+g.rng.IntN(1800)], To: rcpt})
		case k < 88:
			f := map[string]string{"wait": words[:40]}
			if k%2 == 0 {
				f = map[string]string{"build": "ok main4", "branch": "feature/x"}
			}
			add(by, "card", fold.CardBody{Fields: f})
		case k < 93:
			if i%3 == 0 || len(tasks) == 0 {
				tasks = append(tasks, add(by, "task", fold.TaskBody{State: "working", Text: words[:120]}))
			} else {
				add(by, "task", fold.TaskBody{Task: tasks[len(tasks)-1-g.rng.IntN(min(len(tasks), 10))], State: "completed", Progress: "done"})
			}
		case k < 96:
			asks = append(asks, add(by, "ask", fold.AskBody{Text: words[:300], To: []string{to}}))
		case k < 99:
			if len(asks) > 0 {
				add(by, "answer", fold.AnswerBody{Ask: asks[0], Text: words[:100]})
				asks = asks[1:]
			}
		default:
			if holder == nil {
				add(by, "lease", fold.LeaseBody{Res: "m4-" + name, Op: "take", TTL: 600})
				holder = by
			} else {
				add(holder, "lease", fold.LeaseBody{Res: "m4-" + name, Op: "release"})
				holder = nil
			}
		}
	}
	// Signing is most of the work: side by side.
	lines := make([][]byte, len(es))
	var wg sync.WaitGroup
	for w := range runtime.GOMAXPROCS(0) {
		wg.Go(func() {
			for i := w; i < len(es); i += runtime.GOMAXPROCS(0) {
				line, _, err := journal.Sign(es[i], g.keys[es[i].Author])
				if err != nil {
					g.b.Error(err)
					return
				}
				lines[i] = line
			}
		})
	}
	wg.Wait()
	feeds := map[string]*bufio.Writer{}
	for i, e := range es {
		w := feeds[e.Author]
		if w == nil {
			f, err := os.Create(filepath.Join(g.dir, "rooms", id, e.Author+".jsonl"))
			if err != nil {
				g.b.Fatal(err)
			}
			defer f.Close()
			w = bufio.NewWriterSize(f, 1<<20)
			feeds[e.Author] = w
		}
		w.Write(lines[i])
		fmt.Fprintf(g.order, "%s %s %d\n", id, e.Author, e.Seq)
	}
	for _, w := range feeds {
		if err := w.Flush(); err != nil {
			g.b.Fatal(err)
		}
	}
}
