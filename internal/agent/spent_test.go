package agent

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rasa04/crew/internal/store"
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

	var b Busy
	known := func(n string) bool { return n == "eva" }
	rooms := map[string]store.Led{"ABC-1": {Agent: "eva", From: noon.Add(-time.Hour - time.Second).UnixMilli()}}
	all, files := countSpent([]string{dir, dir}, rooms, known, &b, nil, noon)
	room := SpentView{Work: 5 * 60000, In: 16, Write: 140, Read: 3000, Out: 34}
	room.Cost = 16 + 140*5/4 + 3000/10 + 34*5
	room.Unpriced = 16 + 140 + 3000 + 34 // a test's models have no price
	if got := all.Rooms["ABC-1"]; got != room {
		t.Fatalf("room: %+v, want %+v", got, room)
	}
	// A room eva leads from -40 takes what she did after: the earlier room's count ends there.
	two := map[string]store.Led{"ABC-1": rooms["ABC-1"], "ABC-2": {Agent: "eva", From: noon.Add(-40 * time.Minute).UnixMilli()}}
	split, _ := countSpent([]string{dir}, two, known, &b, files, noon)
	if a, b := split.Rooms["ABC-1"], split.Rooms["ABC-2"]; a.In != 15 || b.In != 1 || a.Work+b.Work != room.Work {
		t.Fatalf("split: %+v and %+v", a, b)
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

	// What was read outlives the daemon: the next one reads no transcript
	// again, so one written anew at the same length changes nothing.
	kept := filepath.Join(t.TempDir(), "spent.gob")
	sp := Spend{}
	sp.Keep(kept) // no file yet
	want := sp.count([]string{dir}, rooms, known, &b, noon)
	if err := sp.Save(); err != nil {
		t.Fatal(err)
	}
	raw, _ = os.ReadFile(a1)
	os.WriteFile(a1, []byte(strings.Repeat("x", len(raw))), 0o600)
	var next Spend
	next.Keep(kept)
	if got := next.count([]string{dir}, rooms, known, &b, noon); got.Rooms["ABC-1"] != want.Rooms["ABC-1"] || got.Agents["eva"] != want.Agents["eva"] {
		t.Fatalf("after a restart: %+v, want %+v", got, want)
	}
	if next.dirty {
		t.Fatal("nothing new was read, yet it is to be written again")
	}
	// A file of another version is not read.
	os.WriteFile(kept, []byte("old"), 0o600)
	var none Spend
	none.Keep(kept)
	if none.load(); len(none.files) != 0 {
		t.Fatalf("read %d files of a broken file", len(none.files))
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

// A reply is written block by block, its first lines with the output as it began: what it took is on its last, also
// when that comes after a count, or after a restart.
func TestSpentTakesTheWholeOutput(t *testing.T) {
	at := time.Now().UTC().Format(time.RFC3339Nano)
	line := func(out int) string {
		return fmt.Sprintf(`{"type":"assistant","timestamp":"%s","requestId":"r","message":{"id":"x","usage":{"input_tokens":10,"output_tokens":%d}}}`+"\n", at, out)
	}
	dir, kept := t.TempDir(), filepath.Join(t.TempDir(), "spent.gob")
	p := filepath.Join(dir, "p", "s", "subagents", "agent-a.jsonl")
	os.MkdirAll(filepath.Dir(p), 0o700)
	os.WriteFile(strings.TrimSuffix(p, ".jsonl")+".meta.json", []byte(`{"description":"eva"}`), 0o600)
	text := ""
	for _, c := range []struct{ line, want int }{{3, 3}, {3, 3}, {700, 700}, {900, 900}} {
		text += line(c.line)
		os.WriteFile(p, []byte(text), 0o600)
		var sp Spend // each time a daemon started anew
		sp.Keep(kept)
		got := sp.count([]string{dir}, nil, func(n string) bool { return n == "eva" }, &Busy{}, time.Now()).Agents["eva"]
		if got.Out != int64(c.want) || got.In != 10 {
			t.Fatalf("out %d in %d, want %d and 10", got.Out, got.In, c.want)
		}
		if err := sp.Save(); err != nil {
			t.Fatal(err)
		}
	}
}

// Fast mode and web searches cost more, as the transcript says of each reply.
func TestSpentFastAndSearches(t *testing.T) {
	testRates = map[string]Rate{"m": {In: 1e-6, Out: 5e-6}}
	defer func() { testRates = nil }()
	line := func(id, usage string) string {
		return fmt.Sprintf(`{"type":"assistant","timestamp":"%s","message":{"id":"%s","model":"m","usage":{"input_tokens":1000000%s}}}`+"\n", time.Now().UTC().Format(time.RFC3339Nano), id, usage)
	}
	p := filepath.Join(t.TempDir(), "s.jsonl")
	os.WriteFile(p, []byte(line("a", "")+line("b", `,"speed":"standard","server_tool_use":{"web_search_requests":0}`)+
		line("c", `,"speed":"fast"`)+line("d", `,"speed":null,"server_tool_use":{"web_search_requests":50,"web_fetch_requests":2}`)), 0o600)
	if v := spentIn([]spentFile{readSpent(p, spentFile{})}, 0, time.Now().UnixMilli()); math.Abs(v.USD-(1+1+2+1.5)) > 1e-9 {
		t.Fatalf("$%v, want $5.5", v.USD)
	}
}
