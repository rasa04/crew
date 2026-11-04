package agent

// What a task costs: how long the agent that leads its room has been at
// work since the room began, and the tokens its model took meanwhile, read
// from that agent's Claude Code transcripts on this machine. Counted for the
// page alone: nothing is written or synced.

import (
	"bufio"
	"cmp"
	"encoding/json"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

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

// spentFile: what a transcript said up to off. Claude Code only appends to
// one, so what is read is not read again.
type spentFile struct {
	off   int64      // bytes read, whole lines
	spans [][2]int64 // ms: runs of entries no more than spentGap apart
	took  []spentReply
	seen  map[string]bool // the replies taken: one is written once per content block, with the same usage
}

type spentReply struct {
	at    int64
	u     tokenUsage
	model string
	key   string // message id | request id: a resumed session's file repeats the replies before it
}

var spentCache struct {
	sync.Mutex
	files map[string]spentFile
	all   SpentAll
}

// leads: what Spent reads of the store, the rooms its agents lead and who
// those agents are.
type leads interface {
	LedRooms() map[string]store.Led
	LocalAgent(name string) bool
}

// Spent counts at most once per spentEvery.
func Spent(s leads, b *Busy) SpentAll {
	spentCache.Lock()
	defer spentCache.Unlock()
	now := time.Now()
	if now.UnixMilli()-spentCache.all.At < spentEvery.Milliseconds() {
		return spentCache.all
	}
	var files map[string]spentFile
	spentCache.all, files = countSpent(claudeDirs(), s.LedRooms(), s.LocalAgent, b, spentCache.files, now)
	spentCache.files = files
	return spentCache.all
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
	for room, l := range rooms {
		all.Rooms[room] = spentIn(of[l.Agent], l.From, all.At)
	}
	return all, files
}

// spentIn sums what files say between from and to. Spans that overlap, an
// agent's and those of the subagents it waits on, count once; so does a
// reply in two files, a session's and its resumed copy's.
func spentIn(files []spentFile, from, to int64) SpentView {
	var v SpentView
	var spans [][2]int64
	took, table := map[string]bool{}, rates() // of the replies in the window alone
	for _, f := range files {
		for _, sp := range f.spans {
			if a, z := max(sp[0], from), min(sp[1], to); a < z {
				spans = append(spans, [2]int64{a, z})
			}
		}
		for _, r := range f.took {
			if r.at >= from && r.at <= to && !took[r.key] {
				took[r.key] = true
				v.In, v.Write, v.Read, v.Out = v.In+r.u.Input, v.Write+r.u.Write, v.Read+r.u.Read, v.Out+r.u.Out
				if rate, ok := rateOf(table, r.model); ok {
					v.USD += usd(rate, r.u)
				} else {
					v.Unpriced += r.u.Input + r.u.Write + r.u.Read + r.u.Out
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
	if err != nil || fi.Size() == out.off {
		return out
	}
	f, err := os.Open(path)
	if err != nil {
		return out
	}
	defer f.Close()
	if fi.Size() < out.off || out.seen == nil {
		out = spentFile{seen: map[string]bool{}}
	}
	f.Seek(out.off, io.SeekStart)
	gap := spentGap.Milliseconds()
	r := bufio.NewReaderSize(f, 1<<20)
	for {
		line, err := r.ReadBytes('\n')
		if err != nil { // the last line, not yet whole: read it next time
			return out
		}
		out.off += int64(len(line))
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
		if n := len(out.spans); n == 0 || at-out.spans[n-1][1] > gap {
			out.spans = append(out.spans, [2]int64{at, at})
		} else {
			out.spans[n-1][1] = max(out.spans[n-1][1], at)
		}
		if key := rec.Message.ID + "|" + rec.RequestID; rec.Message.Usage != nil && !out.seen[key] {
			out.seen[key] = true
			out.took = append(out.took, spentReply{at, *rec.Message.Usage, rec.Message.Model, key})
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
