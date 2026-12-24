package agent

// What a task costs: how long the agent that leads its room has been at
// work since the room began, and the tokens its model took meanwhile, read
// from that agent's Claude Code transcripts on this machine. Counted for the
// page alone: nothing is synced, and what is written is what was read of the
// transcripts, so a restart does not read them all again.

import (
	"bufio"
	"cmp"
	"encoding/gob"
	"encoding/json"
	"hash/fnv"
	"io"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unique"

	"github.com/rasa04/crew/internal/platform"
	"github.com/rasa04/crew/internal/store"
)

// spentGap: entries of a transcript further apart than this are a pause, not
// work. An agent at work writes at every step; one that waits on events
// writes nothing.
const spentGap = 5 * time.Minute

// spentEvery: how often the transcripts are looked at again; a file
// unchanged since is not read again anyway.
const spentEvery = time.Minute

type SpentView struct {
	Work  int64 `json:"work"`  // ms at work
	In    int64 `json:"in"`    // input tokens not from the cache
	Write int64 `json:"write"` // written to the cache
	Read  int64 `json:"read"`  // read from it
	Out   int64 `json:"out"`   // output
	Cost  int64 `json:"cost"`  // all of them weighed against input: a read 0.1, a write 1.25, output 5
	// USD: what they cost, by each reply's model at its price (prices.go); Unpriced: tokens of a model with no price
	// known, which USD leaves out.
	USD      float64 `json:"usd,omitempty"`
	Unpriced int64   `json:"unpriced,omitempty"`
}

type SpentAll struct {
	Rooms  map[string]SpentView `json:"rooms"`  // a room an agent here leads: that agent, since the room began
	Agents map[string]SpentView `json:"agents"` // each agent here, today
	At     int64                `json:"at"`
	Priced bool                 `json:"priced"` // the price table is in: a dollar figure missing is a model it has not
}

// spentFile: what a transcript said up to Off. Claude Code only appends to
// one, so what is read is not read again.
type spentFile struct {
	Off   int64      // bytes read, whole lines
	Spans [][2]int64 // ms: runs of entries no more than spentGap apart
	Took  []spentReply
	seen  map[uint64]int // reply → its place in Took: one is written once per content block, its output whole in the last
}

type spentReply struct {
	At    int64
	U     tokenUsage
	Model string
	Key   uint64 // of message id | request id: a resumed session's file repeats the replies before it
}

// replyKey: 64 bits of a reply's ids, the same in every run. Two of a
// device's replies share one once in billions of devices; it would cost one
// reply's tokens.
func replyKey(id, request string) uint64 {
	h := fnv.New64a()
	io.WriteString(h, id+"|"+request)
	return h.Sum64()
}

// Spend holds what the transcripts said between counts and, in a file of the
// Crew home, over a restart: a busy month of them is gigabytes, ten seconds
// and more to read anew.
type Spend struct {
	mu    sync.Mutex
	files map[string]spentFile
	all   SpentAll
	file  string    // where it is kept, once Keep named it
	read  bool      // the file was taken up
	saved time.Time // when it was last written
	dirty bool      // something was read since
}

// spentSaveEvery: how often what was read is written while agents work. A
// daemon killed between two writes reads that stretch of the transcripts
// again, megabytes; the file is megabytes too, so no oftener.
const spentSaveEvery = time.Hour

// spentSaved is the file: V is spentVersion, and a file of another is not read.
type spentSaved struct {
	V     int
	Files map[string]spentFile
}

const spentVersion = 2

// Keep names the file: what Save left there is taken up at the first count,
// not at the daemon's start, and the next ones are written there.
func (sp *Spend) Keep(path string) {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	sp.file = path
}

func (sp *Spend) load() {
	sp.read = true
	f, err := os.Open(sp.file)
	if err != nil {
		return
	}
	defer f.Close()
	var was spentSaved
	if gob.NewDecoder(bufio.NewReader(f)).Decode(&was) != nil || was.V != spentVersion {
		return
	}
	for p, sf := range was.Files {
		sf.seen = make(map[uint64]int, len(sf.Took))
		for i, r := range sf.Took {
			sf.seen[r.Key] = i
			sf.Took[i].Model = unique.Make(r.Model).Value() // one string per model, not per reply
		}
		was.Files[p] = sf
	}
	sp.files, sp.saved = was.Files, time.Now()
}

// Save writes what was read since the last write.
func (sp *Spend) Save() error {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	return sp.save()
}

func (sp *Spend) save() error {
	if sp.file == "" || !sp.dirty {
		return nil
	}
	tmp := sp.file + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	w := bufio.NewWriter(f)
	err = gob.NewEncoder(w).Encode(spentSaved{spentVersion, sp.files})
	if err == nil {
		err = w.Flush()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	sp.dirty, sp.saved = false, time.Now()
	return platform.Replace(tmp, sp.file)
}

// leads: what Spent reads of the store, the rooms its agents lead and who
// those agents are.
type leads interface {
	LedRooms() map[string]store.Led
	LocalAgent(name string) bool
}

// Count counts at most once per spentEvery, and at once when the price table
// has come since the last count.
func (sp *Spend) Count(s leads, b *Busy) SpentAll {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	now := time.Now()
	if now.Sub(time.UnixMilli(sp.all.At)).Abs() < spentEvery && sp.all.Priced == (rates() != nil) { // ahead of now: the clock was set back
		return sp.all
	}
	return sp.count(claudeDirs(), s.LedRooms(), s.LocalAgent, b, now)
}

func (sp *Spend) count(dirs []string, rooms map[string]store.Led, known func(string) bool, b *Busy, now time.Time) SpentAll {
	if !sp.read {
		sp.load()
	}
	was := sp.files
	sp.all, sp.files = countSpent(dirs, rooms, known, b, was, now)
	sp.dirty = sp.dirty || len(sp.files) != len(was)
	for p, f := range sp.files {
		sp.dirty = sp.dirty || f.Off != was[p].Off
	}
	if now.Sub(sp.saved) > spentSaveEvery {
		if err := sp.save(); err != nil {
			log.Printf("spent: %v", err)
		}
	}
	return sp.all
}

// countSpent: each known agent's day so far, and each led room's agent since
// the room began, from the transcripts under dirs; old is what was read of
// them before, and the files it gives back are what is read now.
func countSpent(dirs []string, rooms map[string]store.Led, known func(string) bool, b *Busy, old map[string]spentFile, now time.Time) (SpentAll, map[string]spentFile) {
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	after := today.UnixMilli()
	for _, l := range rooms {
		after = min(after, l.From)
	}
	files := map[string]spentFile{} // of the files looked at now, so the ones gone are forgotten
	of := map[string][]spentFile{}
	for name, paths := range b.transcriptsOf(dirs, known, time.UnixMilli(after)) {
		for _, p := range paths {
			f := readSpent(p, old[p])
			files[p] = f
			of[name] = append(of[name], f)
		}
	}
	all := SpentAll{Rooms: map[string]SpentView{}, Agents: map[string]SpentView{}, At: now.UnixMilli(), Priced: rates() != nil}
	for name, fs := range of {
		if v := spentIn(fs, today.UnixMilli(), all.At); v.Work > 0 || v.Cost > 0 {
			all.Agents[name] = v
		}
	}
	// An agent leading several rooms, an epic's and then its subtask's, spends each moment in one: a room's count
	// ends where the next room it leads began.
	// shortcut: two rooms led side by side give the newer all after its start; split by the agent's own entries if that happens.
	for room, l := range rooms {
		to := all.At
		for _, o := range rooms {
			if o.Agent == l.Agent && o.From > l.From {
				to = min(to, o.From)
			}
		}
		all.Rooms[room] = spentIn(of[l.Agent], l.From, to)
	}
	return all, files
}

// spentIn sums what files say between from and to. Spans that overlap, an
// agent's and those of the subagents it waits on, count once; so does a
// reply in two files, a session's and its resumed copy's.
func spentIn(files []spentFile, from, to int64) SpentView {
	var v SpentView
	var spans [][2]int64
	took, table := map[uint64]bool{}, rates() // of the replies in the window alone
	for _, f := range files {
		for _, sp := range f.Spans {
			if a, z := max(sp[0], from), min(sp[1], to); a < z {
				spans = append(spans, [2]int64{a, z})
			}
		}
		for _, r := range f.Took {
			if r.At >= from && r.At <= to && !took[r.Key] {
				took[r.Key] = true
				v.In, v.Write, v.Read, v.Out = v.In+r.U.Input, v.Write+r.U.Write, v.Read+r.U.Read, v.Out+r.U.Out
				if rate, ok := rateOf(table, r.Model); ok {
					v.USD += usd(rate, r.U)
				} else {
					v.Unpriced += r.U.Input + r.U.Write + r.U.Read + r.U.Out
				}
			}
		}
	}
	slices.SortFunc(spans, func(a, b [2]int64) int { return cmp.Compare(a[0], b[0]) })
	end := from
	for _, sp := range spans {
		if a := max(sp[0], end); sp[1] > a {
			v.Work += sp[1] - a
		}
		end = max(end, sp[1])
	}
	v.Cost = v.In + v.Write*5/4 + v.Read/10 + v.Out*5
	return v
}

// readSpent reads on from where out stopped: when each turn was written, and
// what each model reply took. A file grown shorter was written anew and is
// read from its start.
// ponytail: decodes every new line, tool output too; paid once per write, not
// per page.
func readSpent(path string, out spentFile) spentFile {
	fi, err := os.Stat(path)
	if err != nil || fi.Size() == out.Off {
		return out
	}
	f, err := os.Open(path)
	if err != nil {
		return out
	}
	defer f.Close()
	if fi.Size() < out.Off || out.seen == nil {
		out = spentFile{seen: map[uint64]int{}}
	}
	f.Seek(out.Off, io.SeekStart)
	gap := spentGap.Milliseconds()
	r := bufio.NewReaderSize(f, 1<<20)
	for {
		line, err := r.ReadBytes('\n')
		if err != nil { // the last line, not yet whole: read it next time
			return out
		}
		out.Off += int64(len(line))
		var rec struct {
			Type      string    `json:"type"`
			Timestamp time.Time `json:"timestamp"`
			RequestID string    `json:"requestId"`
			Message   struct {
				ID    string      `json:"id"`
				Model string      `json:"model"`
				Usage *tokenUsage `json:"usage"`
			} `json:"message"`
		}
		// The turns alone: a copy of a request (api-request-blob) repeats them.
		if json.Unmarshal(line, &rec) != nil || rec.Type != "assistant" && rec.Type != "user" || rec.Timestamp.IsZero() {
			continue
		}
		at := rec.Timestamp.UnixMilli()
		if n := len(out.Spans); n == 0 || at-out.Spans[n-1][1] > gap {
			out.Spans = append(out.Spans, [2]int64{at, at})
		} else {
			out.Spans[n-1][1] = max(out.Spans[n-1][1], at)
		}
		if u := rec.Message.Usage; u != nil {
			key := replyKey(rec.Message.ID, rec.RequestID)
			if i, ok := out.seen[key]; ok {
				out.Took[i].U.Out = max(out.Took[i].U.Out, u.Out)
				continue
			}
			out.seen[key] = len(out.Took)
			out.Took = append(out.Took, spentReply{at, *u, unique.Make(rec.Message.Model).Value(), key})
		}
	}
}

// transcriptsOf: each agent's Claude Code transcripts under dirs touched
// since after: the session its mod reported, each subagent started under its
// Crew name, and the subagents those started in turn (AskerOf).
func (b *Busy) transcriptsOf(dirs []string, known func(string) bool, after time.Time) map[string][]string {
	out := map[string][]string{}
	add := func(name, p string) {
		if p = filepath.Clean(p); name != "" && !slices.Contains(out[name], p) {
			out[name] = append(out[name], p)
		}
	}
	fresh := func(p string) bool { fi, err := os.Stat(p); return err == nil && !fi.ModTime().Before(after) }
	b.mu.Lock()
	paths := maps.Clone(b.paths)
	b.mu.Unlock()
	for name, p := range paths {
		if fresh(p) {
			add(name, p)
		}
	}
	for _, dir := range slices.Compact(slices.Sorted(slices.Values(dirs))) {
		subs, _ := filepath.Glob(filepath.Join(dir, "*", "*", "subagents", "agent-*.jsonl"))
		for _, p := range subs {
			if !fresh(p) {
				continue
			}
			id := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(p), "agent-"), ".jsonl")
			add(b.AskerOf(filepath.Dir(filepath.Dir(p))+".jsonl", id, known), p)
		}
	}
	return out
}
