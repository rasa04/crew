package store

import (
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/journal"
)

// dice deals out a fuzzer's bytes as choices; past their end every choice is the first.
type dice struct{ b []byte }

func (d *dice) n(max int) int {
	if len(d.b) == 0 || max < 2 {
		return 0
	}
	x := int(d.b[0])
	d.b = d.b[1:]
	return x % max
}

func pick[T any](d *dice, of ...T) T { return of[d.n(len(of))] }

// body: one of kind, its fields of any shape; ids are entries to name, pubs keys, rooms names.
func (d *dice) body(kind string, ids, pubs, rooms []string) json.RawMessage {
	str := func() any {
		return pick[any](d, "x", "", "@alice y", 5, nil, "main4", "constructor", "\u202e", []string{"a"}, map[string]int{"a": 1}, "all", "bot", "alice", "@cat hi\n> @bot", true, " r1 ", strings.Repeat("ы", 200), json.RawMessage(`"\ud800"`), "a\x00b\nc")
	}
	of := func(from []string) any {
		if len(from) == 0 || d.n(8) == 0 {
			return str()
		}
		return from[len(from)-1-d.n(min(len(from), 40))]
	}
	list := func() any {
		switch d.n(5) {
		case 0:
			return str()
		case 1:
			return nil
		}
		return []any{str(), str()}
	}
	num := func() any {
		return pick[any](d, 60, 0, -1, 600, "7", 1.5, 1e300, nil, int64(1)<<62, -int64(1)<<62, time.Now().UnixMilli())
	}
	b := map[string]any{}
	switch kind {
	case "msg":
		b = map[string]any{"text": str(), "to": list(), "thread": of(ids), "files": []any{map[string]any{"sha": strings.Repeat("a", 64), "name": str(), "size": num()}}, "edits": of(ids)}
	case "ask":
		b = map[string]any{"text": str(), "to": list(), "options": list(), "replaces": of(ids)}
	case "answer":
		b = map[string]any{"text": str(), "ask": of(ids)}
	case "card":
		b = map[string]any{"fields": pick[any](d, map[string]any{"topic": str(), "folder": pick[any](d, "r1", "r2", "x/y", str()), "work": pick(d, "run", "wait x", "ok")}, nil, "x", map[string]any{"todo": str(), "constructor": str()}, map[string]any{"responsible": str(), "": str()})}
	case "task":
		b = map[string]any{"text": str(), "task": of(ids), "state": pick[any](d, "working", "completed", "odd", 1), "progress": str()}
	case "lease":
		b = map[string]any{"res": pick[any](d, "main4", "x", str()), "op": pick(d, "take", "release", "take", "odd"), "ttl": num(), "note": str()}
	case "wait":
		b = map[string]any{"res": pick(d, "main4", ""), "pass": num(), "of": pick(d, "", "main4"), "for": of(pubs)}
	case "member":
		b = map[string]any{"pub": of(pubs), "name": pick(d, "bot", "x", "pc", "alice"), "kind": pick(d, "human", "agent", "odd"), "owner": of(pubs), "left": d.n(2) == 1, "guest": d.n(2) == 1, "vouch": d.n(3) == 1}
	case "mute", "archive":
		b = map[string]any{"on": pick[any](d, true, false, "x")}
	case "pin":
		b = map[string]any{"entry": of(ids), "on": d.n(3) > 0}
	case "room":
		b = map[string]any{"name": of(rooms)}
	}
	for _, k := range slices.Sorted(maps.Keys(b)) { // fields gone, and a body that is no object
		if d.n(7) == 0 {
			delete(b, k)
		}
	}
	raw, _ := json.Marshal(b)
	if d.n(25) == 0 {
		raw = json.RawMessage(pick(d, "null", "[]", `"x"`, "5", "{}"))
	}
	return raw
}

var fuzzKinds = []string{"msg", "ask", "answer", "card", "task", "lease", "wait", "member", "mute", "archive", "pin", "room", "odd"}

// FuzzIngest: entries of this person's other device, a guest, their agent and a stranger, with bodies of any shape,
// fold into the same rooms in whatever order and batches they come, and after a restart.
func FuzzIngest(f *testing.F) {
	log.SetOutput(io.Discard)
	for i := range 8 {
		f.Add([]byte(strings.Repeat(fmt.Sprintf("%c\x01\x02\x03\x04\x05\x06\x07\x08\x09", 'a'+i), 8)))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		d := &dice{data}
		t.Setenv("CREW_OWNER", "alice")
		home := t.TempDir()
		open := func(dir string) *Store {
			s, err := Open(dir, Trust{})
			if err != nil {
				t.Fatal(err)
			}
			s.SetFlow(testTrack, nil)
			return s
		}
		s0 := open(home)
		me := s0.fold.Owner.Pub
		s0.Close()
		type who struct {
			key  ed25519.PrivateKey
			pub  string
			name string
			kind string
			own  string
		}
		var ws []*who
		for i, n := range []string{"pc", "guest", "bot", "stranger", "pcbot"} {
			k := ed25519.NewKeyFromSeed([]byte(strings.Repeat(string(rune('a'+i)), 32)))
			ws = append(ws, &who{key: k, pub: hex.EncodeToString(k.Public().(ed25519.PublicKey)), name: n, kind: pick(&dice{[]byte{byte(i)}}, "human", "human", "agent", "human", "agent")})
		}
		ws[2].own, ws[4].own = ws[1].pub, ws[0].pub
		pubs := []string{me}
		for _, w := range ws {
			pubs = append(pubs, w.pub)
		}
		rooms := []string{"r1", "r2"}
		type feed struct {
			seq  uint64
			prev string
			raw  [][]byte
		}
		feeds := map[[2]int]*feed{}
		var ids []string
		var lines [][]byte
		lamport, base := uint64(1), time.Now().Add(-time.Hour).UnixMilli()
		add := func(r, w int, kind string, body json.RawMessage, ts int64) {
			k := [2]int{r, w}
			if feeds[k] == nil {
				feeds[k] = &feed{}
			}
			fd := feeds[k]
			e := journal.Entry{V: 1, Room: journal.RoomID(rooms[r]), Author: ws[w].pub, Seq: fd.seq + 1, Prev: fd.prev, Lamport: lamport, TS: ts, Kind: kind, Body: body}
			line, id, err := journal.Sign(e, ws[w].key)
			if err != nil {
				return
			}
			fd.seq, fd.prev = e.Seq, id
			line = line[:len(line)-1]
			fd.raw = append(fd.raw, line)
			lines, ids = append(lines, line), append(ids, id)
		}
		js := func(v any) json.RawMessage { b, _ := json.Marshal(v); return b }
		for r := range rooms {
			add(r, 0, "room", js(fold.RoomBody{Name: rooms[r]}), base)
			lamport++
			for _, w := range ws[:3] {
				add(r, 0, "member", js(fold.MemberBody{Pub: w.pub, Name: w.name, Kind: w.kind, Owner: w.own, Guest: w.name != "pc"}), base)
				lamport++
			}
			add(r, 0, "member", js(fold.MemberBody{Pub: ws[4].pub, Name: ws[4].name, Kind: ws[4].kind, Owner: ws[4].own}), base)
			lamport++
		}
		clock := [3]uint64{lamport, lamport, lamport}
		for step := 0; len(d.b) > 0 && step < 60; step++ {
			r, w := d.n(2), d.n(len(ws))
			dev := []int{0, 1, 1, 2, 0}[w]
			if d.n(3) > 0 { // it has synced
				clock[dev] = slices.Max(clock[:])
			}
			clock[dev]++
			lamport = clock[dev]
			ts := base + int64(step)*pick[int64](d, 1000, 60000, 0, -1000)
			if d.n(20) == 0 {
				ts = pick[int64](d, 0, -9e18, 1)
			}
			kind := pick(d, fuzzKinds...)
			body := d.body(kind, ids, pubs, rooms)
			switch o := ws[d.n(len(ws))]; kind { // as a Crew writes them: whose a key is stays so, and a room has one name
			case "member":
				if d.n(9) > 0 || w == 0 {
					body = js(fold.MemberBody{Pub: o.pub, Name: o.name, Kind: o.kind, Owner: o.own, Left: d.n(2) == 1, Guest: !strings.HasPrefix(o.name, "pc"), Vouch: d.n(3) == 1})
				}
			case "room":
				body = js(fold.RoomBody{Name: rooms[r]})
			}
			add(r, w, kind, body, ts)
		}
		a := home + "-a"
		b := home + "-b"
		for _, dir := range []string{a, b} {
			if err := os.CopyFS(dir, os.DirFS(home)); err != nil {
				t.Fatal(err)
			}
		}
		defer os.RemoveAll(a)
		defer os.RemoveAll(b)
		run := func(dir string) *Store {
			s := open(dir)
			s.fold.Devices[ws[0].pub] = true
			for _, room := range s.fold.Rooms {
				s.fold.Rebuild(room)
			}
			return s
		}
		// One takes the entries as they were written, one by one; the other feed by feed, in batches, some twice.
		s1 := run(a)
		for _, l := range lines {
			if _, err := s1.Ingest([][]byte{l}, "p"); err != nil {
				t.Fatalf("%v\n%s", err, l)
			}
		}
		s2 := run(b)
		order := make([]*feed, 0, len(feeds))
		for r := range rooms {
			for w := range ws {
				if fd := feeds[[2]int{r, w}]; fd != nil {
					order = append(order, fd)
				}
			}
		}
		slices.Reverse(order)
		for len(order) > 0 {
			fd := order[0]
			n := min(len(fd.raw), 1+int(fd.seq%7))
			if _, err := s2.Ingest(fd.raw[:n], "p"); err != nil {
				t.Fatal(err)
			}
			s2.Ingest(fd.raw[:n], "p")
			if order, fd.raw = order[1:], fd.raw[n:]; len(fd.raw) > 0 {
				order = append(order, fd)
			}
		}
		x1, x2 := snap(s1), snap(s2)
		if x1 != x2 {
			t.Errorf("another order of the same entries gives another room:\n%s", differ(x1, x2))
		}
		s1.Close()
		s2.Close()
		s3, err := Open(a, Trust{Devices: []string{ws[0].pub}})
		if err != nil {
			t.Fatal(err)
		}
		s3.SetFlow(testTrack, nil)
		defer s3.Close()
		if x3 := snap(s3); x3 != x1 {
			t.Errorf("after a restart the room is another:\n%s", differ(x1, x3))
		}
	})
}

// differ: the lines one has and the other has not.
func differ(a, b string) string {
	n := map[string]int{}
	for _, l := range strings.Split(a, "\n") {
		n[l]++
	}
	var out strings.Builder
	for _, l := range strings.Split(b, "\n") {
		if n[l]--; n[l] < 0 {
			fmt.Fprintf(&out, "+ %s\n", l)
		}
	}
	for _, l := range strings.Split(a, "\n") {
		if n[l] > 0 {
			n[l]--
			fmt.Fprintf(&out, "- %s\n", l)
		}
	}
	if out.Len() == 0 { // the same lines, elsewhere
		x, y := strings.Split(a, "\n"), strings.Split(b, "\n")
		for i := range x {
			if x[i] != y[i] {
				fmt.Fprintf(&out, "- %s\n+ %s\n", x[i], y[i])
			}
		}
	}
	return out.String()
}

// snap: what a store shows of its rooms, positions left out: they are the device's own.
func snap(s *Store) string {
	var out strings.Builder
	for _, r := range s.Rooms() {
		name := r.Name
		st, err := s.RoomState(name, 1000)
		if err != nil {
			continue
		}
		for i := range st.Entries {
			st.Entries[i].Pos, st.Entries[i].Raw = 0, nil
		}
		b, _ := json.MarshalIndent(st, "", " ")
		out.Write(b)
		out.WriteString("\n")
		s.mu.Lock()
		r := s.fold.Room(name)
		fmt.Fprintf(&out, "members %v muted %v archived %v pinned %v\n", r.Members, r.Muted, r.Archived, r.Pinned)
		s.mu.Unlock()
	}
	rs := s.Rooms()
	slices.SortFunc(rs, func(a, b RoomInfo) int { return strings.Compare(a.Name, b.Name) })
	b, _ := json.MarshalIndent(rs, "", " ")
	out.Write(b)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, res := range []string{"main4", "x"} {
		now := s.now().UnixMilli() / 100000 * 100000
		t := s.fold.TurnOf(res, now)
		fmt.Fprintf(&out, "\nturn %s head %d end %d why %s line", res, t.Head, t.End, t.Why)
		for _, w := range t.Line {
			fmt.Fprintf(&out, " %s/%s/%d", w.Pub[:8], w.Room.Name, w.TS)
		}
	}
	fmt.Fprintf(&out, "\nnames %v\nkinds %v\nowners %v\nother %v\n", s.fold.Names, s.fold.Kinds, s.fold.OwnerOf, s.fold.Other)
	return out.String()
}

// FuzzPost: whatever a session or the page posts, a refusal leaves no trace, what was taken reads back the same after a
// restart, and another device of this person takes all of it: one entry it refused would stop that feed for good.
func FuzzPost(f *testing.F) {
	log.SetOutput(io.Discard)
	for i := range 8 {
		f.Add([]byte(strings.Repeat(fmt.Sprintf("\x01%c\x02\x03\x04\x05\x06\x07\x08\x09", 'a'+i), 12)))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		d := &dice{data}
		dir := t.TempDir()
		s, pc := openTest(t, dir), openTest(t, t.TempDir())
		pc.fold.Devices[s.fold.Owner.Pub] = true
		at := time.Now().Add(-12 * time.Hour)
		s.now = func() time.Time { return at }
		var pubs, ids []string
		for _, n := range []string{"bot", "cat"} {
			pub, err := s.Join(n)
			if err != nil {
				t.Fatal(err)
			}
			pubs = append(pubs, pub)
		}
		rooms := []string{"r1", "r2", "", " r1 ", "a/b\\c", "\u202ex", strings.Repeat("щ", 300), "R1", "a\nb"}
		for step := 0; len(d.b) > 0 && step < 30; step++ {
			at = at.Add(pick(d, time.Second, time.Minute, 0, 20*time.Minute))
			kind := pick(d, fuzzKinds...)
			q := PostReq{As: pick(d, "", "bot", "cat", "nobody"), Room: pick(d, rooms...), Kind: kind, Body: d.body(kind, ids, pubs, rooms)}
			was := snap(s)
			v, err := s.Post(q)
			if err == nil {
				ids = append(ids, v.ID)
			} else if busy := (*fold.BusyError)(nil); !errors.As(err, &busy) && snap(s) != was { // a lease refused puts its asker in line
				t.Fatalf("%+v %s was refused (%v) and left a trace:\n%s", q, q.Body, err, differ(was, snap(s)))
			}
		}
		for i, l := range allLines(s) {
			if _, err := pc.Ingest([][]byte{l}, "p"); err != nil && !strings.Contains(err.Error(), "waits") {
				t.Fatalf("line %d is refused by the other device: %v\n%s", i, err, l)
			}
		}
		lines := regexp.MustCompile(`(?m)^turn .*\n`) // who waits for what moves on as it opens, by the clock of the wall
		x := lines.ReplaceAllString(snap(s), "")
		s.Close()
		s2 := openTest(t, dir)
		s2.now = func() time.Time { return at }
		if y := lines.ReplaceAllString(snap(s2), ""); y != x {
			t.Errorf("after a restart the room is another:\n%s", differ(x, y))
		}
	})
}
