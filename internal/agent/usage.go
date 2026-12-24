package agent

// The page shows how much of today's Claude Code input came from the prompt
// cache on this machine: every session and subagent, from their transcripts.
// A falling share means contexts are being written again, which is what
// burns the plan's limits.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

type Usage struct {
	Day   string  `json:"day"`
	Hit   float64 `json:"hit"`   // share of input tokens read from the cache
	Read  int64   `json:"read"`  // input tokens read from the cache
	Write int64   `json:"write"` // written to it
	Fresh int64   `json:"fresh"` // neither
	At    int64   `json:"at"`    // when it was counted, ms
}

// usageCache: today's count, and how far into each transcript it has read: a
// transcript only grows, so a count reads what was added since the last one.
var usageCache usageDay

type usageDay struct {
	sync.Mutex
	day  Usage
	offs map[string]int64 // path → bytes counted, whole lines
	seen map[uint64]bool  // a reply is written once per content block, with the same usage
}

const usageEvery = 5 * time.Minute

// Today counts today at most once per usageEvery.
func Today() Usage {
	usageCache.Lock()
	defer usageCache.Unlock()
	now := time.Now()
	if d := usageCache.day; d.Day == now.Format(time.DateOnly) && now.Sub(time.UnixMilli(d.At)).Abs() < usageEvery {
		return d
	}
	return usageCache.count(claudeDirs(), now)
}

// claudeDirs: the projects directories of Claude Code profiles on this
// machine: ~/.claude and any ~/.claude-* a CLAUDE_CONFIG_DIR points at, which
// a daemon under a service manager does not see in its environment.
func claudeDirs() []string {
	h, _ := os.UserHomeDir()
	dirs, _ := filepath.Glob(filepath.Join(h, ".claude*", "projects"))
	if c := os.Getenv("CLAUDE_CONFIG_DIR"); c != "" && !slices.Contains(dirs, filepath.Join(c, "projects")) {
		dirs = append(dirs, filepath.Join(c, "projects"))
	}
	return dirs
}

// count adds to the day what the transcripts under dirs got since the last
// count; a new day starts from nothing.
func (c *usageDay) count(dirs []string, now time.Time) Usage {
	start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	if day := now.Format(time.DateOnly); c.day.Day != day {
		c.day, c.offs, c.seen = Usage{Day: day}, map[string]int64{}, map[uint64]bool{}
	}
	d := &c.day
	d.At = now.UnixMilli()
	for _, dir := range slices.Compact(slices.Sorted(slices.Values(dirs))) {
		filepath.WalkDir(dir, func(path string, e os.DirEntry, err error) error {
			if err != nil || e.IsDir() || filepath.Ext(path) != ".jsonl" {
				return nil
			}
			if info, err := e.Info(); err != nil || info.ModTime().Before(start) || info.Size() == c.offs[path] {
				return nil
			}
			c.offs[path] = countFile(path, c.offs[path], start, c.seen, d)
			return nil
		})
	}
	if all := d.Read + d.Write + d.Fresh; all > 0 {
		d.Hit = float64(d.Read) / float64(all)
	}
	return *d
}

// Only the model's replies carry usage; the rest (tool output, images) is
// most of a transcript's bytes and is never parsed.
var usageKey = []byte(`"usage"`)

// tokenUsage: a model reply's tokens as a transcript logs them.
type tokenUsage struct {
	Input int64 `json:"input_tokens"`
	Write int64 `json:"cache_creation_input_tokens"`
	Read  int64 `json:"cache_read_input_tokens"`
	Out   int64 `json:"output_tokens"`
	// Creation: the cache writes by how long they are kept; one kept an hour costs more.
	Creation struct {
		H1 int64 `json:"ephemeral_1h_input_tokens"`
	} `json:"cache_creation"`
	Fast  fastSpeed `json:"speed"` // the reply came in fast mode, which costs more
	Tools struct {
		Search int64 `json:"web_search_requests"`
	} `json:"server_tool_use"`
}

// context: the tokens a reply answered over, cached or not.
func (u tokenUsage) context() int64 { return u.Input + u.Write + u.Read }

type fastSpeed bool

func (f *fastSpeed) UnmarshalJSON(b []byte) error {
	*f = string(b) == `"fast"`
	return nil
}

// countFile reads path on from off and says how far it got: the last line,
// when not yet whole, is left for the next count. A file grown shorter was
// written anew and is read from its start; seen keeps its replies from
// counting twice.
func countFile(path string, off int64, start time.Time, seen map[uint64]bool, d *Usage) int64 {
	f, err := os.Open(path)
	if err != nil {
		return off
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || fi.Size() < off {
		off = 0
	}
	f.Seek(off, io.SeekStart)
	r := bufio.NewReaderSize(f, 1<<20)
	for {
		line, err := r.ReadBytes('\n')
		if err != nil {
			return off
		}
		off += int64(len(line))
		if !bytes.Contains(line, usageKey) {
			continue
		}
		var rec struct {
			Timestamp time.Time `json:"timestamp"`
			RequestID string    `json:"requestId"`
			Message   struct {
				ID    string      `json:"id"`
				Usage *tokenUsage `json:"usage"`
			} `json:"message"`
		}
		if json.Unmarshal(line, &rec) == nil && rec.Message.Usage != nil && !rec.Timestamp.Before(start) {
			if key := replyKey(rec.Message.ID, rec.RequestID); !seen[key] {
				seen[key] = true
				u := rec.Message.Usage
				d.Read, d.Write, d.Fresh = d.Read+u.Read, d.Write+u.Write, d.Fresh+u.Input
			}
		}
	}
}
