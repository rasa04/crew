package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/store"
	"github.com/rasa04/crew/internal/store/storetest"
)

func TestSpent(t *testing.T) {
	now := time.Now()
	noon := time.Date(now.Year(), now.Month(), now.Day(), 12, 0, 0, 0, now.Location()) // all of it today, whenever this runs
	at := func(m float64) string {
		return noon.Add(time.Duration(m * float64(time.Minute))).UTC().Format(time.RFC3339Nano)
	}
	turn := func(m float64) string {
		return `{"type":"user","timestamp":"` + at(m) + `","message":{"content":"go"}}` + "\n"
	}
	reply := func(m float64, id string, in, write, read, out int) string {
		return fmt.Sprintf(`{"type":"assistant","timestamp":"%s","requestId":"r%s","message":{"id":"%s","usage":{"input_tokens":%d,"cache_creation_input_tokens":%d,"cache_read_input_tokens":%d,"output_tokens":%d}}}`+"\n", at(m), id, id, in, write, read, out)
	}
	dir := t.TempDir()
	sub := filepath.Join(dir, "p", "s", "subagents")
	os.MkdirAll(sub, 0o700)
	write := func(id, meta, body string) string {
		p := filepath.Join(sub, "agent-"+id+".jsonl")
		os.WriteFile(strings.TrimSuffix(p, ".jsonl")+".meta.json", []byte(meta), 0o600)
		os.WriteFile(p, []byte(body), 0o600)
		return p
	}
	// eva's own: work from -60 to -58 and from -30 to -29 (three minutes), one
	// reply written in two blocks; a request's copy is no turn.
	a1 := write("a1", `{"description":"eva"}`, turn(-60)+reply(-59, "x", 10, 100, 1000, 20)+reply(-59, "x", 10, 100, 1000, 20)+turn(-58)+
		`{"type":"api-request-blob","timestamp":"`+at(-45)+`"}`+"\n"+turn(-30)+reply(-29, "y", 1, 0, 2000, 4))
	// a subagent eva started works on from -58.5 to -56: two minutes more, the overlap once
	write("a2", `{"description":"Explore it","parentAgentId":"a1"}`, turn(-58.5)+reply(-56, "z", 5, 40, 0, 10))
	// a subagent no agent here started, in a session no mod reported: no one's
	write("a3", `{"description":"stray"}`, reply(-50, "w", 1000, 0, 0, 0))
	// what eva did before the room began is not the room's
	write("a4", `{"description":"eva"}`, turn(-200)+reply(-199, "v", 7, 0, 0, 0))

	var b busyMap
	known := func(n string) bool { return n == "eva" }
	rooms := map[string]store.Led{"ABC-1": {Agent: "eva", From: noon.Add(-time.Hour - time.Second).UnixMilli()}}
	all, files := countSpent([]string{dir, dir}, rooms, known, &b, nil, noon)
	room := spentView{Work: 5 * 60000, In: 16, Write: 140, Read: 3000, Out: 34}
	room.Cost = 16 + 140*5/4 + 3000/10 + 34*5
	if got := all.Rooms["ABC-1"]; got != room {
		t.Fatalf("room: %+v, want %+v", got, room)
	}
	day := all.Agents["eva"]
	if day.In != 23 || day.Work != room.Work+60000 || len(all.Agents) != 1 {
		t.Fatalf("eva's day: %+v; agents %v", day, all.Agents)
	}
	if len(files) != 3 { // a3 is no one's: not read
		t.Fatalf("files read: %d", len(files))
	}

	// A file is read on from where it stopped: what was read is not read
	// again, a line still being written waits to be whole.
	raw, _ := os.ReadFile(a1)
	os.WriteFile(a1, []byte(strings.Replace(string(raw), `"input_tokens":10`, `"input_tokens":90`, 1)), 0o600)
	f, _ := os.OpenFile(a1, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(reply(-20, "u", 100, 0, 0, 0) + `{"type":"assistant","timestamp":"` + at(-19))
	f.Close()
	all, files = countSpent([]string{dir}, rooms, known, &b, files, noon)
	if got := all.Rooms["ABC-1"]; got.In != 116 || got.Work != room.Work {
		t.Fatalf("after an append: %+v", got)
	}
	f, _ = os.OpenFile(a1, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(`","message":{"id":"t","usage":{"input_tokens":1000}}}` + "\n")
	f.Close()
	if all, _ = countSpent([]string{dir}, rooms, known, &b, files, noon); all.Rooms["ABC-1"].In != 1116 {
		t.Fatalf("the line made whole: %+v", all.Rooms["ABC-1"])
	}
}

// A resumed session's file starts with the replies of the one it resumed:
// each counts once.
func TestSpentResumedCountsOnce(t *testing.T) {
	at := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339Nano)
	reply := func(id string, in int) string {
		return fmt.Sprintf(`{"type":"assistant","timestamp":"%s","requestId":"r%s","message":{"id":"%s","usage":{"input_tokens":%d}}}`+"\n", at, id, id, in)
	}
	dir := t.TempDir()
	first, resumed := filepath.Join(dir, "s1.jsonl"), filepath.Join(dir, "s2.jsonl")
	os.WriteFile(first, []byte(reply("x", 10)), 0o600)
	os.WriteFile(resumed, []byte(reply("x", 10)+reply("y", 5)), 0o600)
	if v := spentIn([]spentFile{readSpent(first, spentFile{}), readSpent(resumed, spentFile{})}, 0, time.Now().UnixMilli()); v.In != 15 {
		t.Fatalf("input %d, want 15", v.In)
	}
}

func TestLedRoomsAndMoved(t *testing.T) {
	s := storetest.Open(t, t.TempDir())
	s.Join("eva")
	storetest.MustPost(t, s, "", "ABC-1", "card", fold.CardBody{Fields: map[string]string{"responsible": "eva", "topic": "x"}})
	storetest.MustPost(t, s, "", "people", "card", fold.CardBody{Fields: map[string]string{"responsible": "alice"}}) // a human leads: no agent's costs
	if l := s.LedRooms(); len(l) != 1 || l["ABC-1"].Agent != "eva" || l["ABC-1"].From == 0 {
		t.Fatalf("led: %+v", l)
	}
	moved := func() int64 {
		for _, r := range s.Rooms() {
			if r.Name == "ABC-1" {
				return r.Moved
			}
		}
		return -1
	}
	if m := moved(); m != 0 {
		t.Fatalf("no track, moved %d", m)
	}
	v := storetest.MustPost(t, s, "eva", "ABC-1", "card", fold.CardBody{Fields: map[string]string{"work": "run"}})
	storetest.MustPost(t, s, "eva", "ABC-1", "card", fold.CardBody{Fields: map[string]string{"wait": "the build"}}) // not a step
	if m := moved(); m != v.TS {
		t.Fatalf("moved %d, want %d", m, v.TS)
	}
}
