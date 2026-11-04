package agent

// The page shows how much of today's Claude Code input came from the prompt
// cache on this machine: every session and subagent, from their transcripts.
// A falling share means contexts are being written again, which is what
// burns the plan's limits.

import (
	"bufio"
	"bytes"
	"encoding/json"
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

var usageCache struct {
	sync.Mutex
	day Usage
}

const usageEvery = 5 * time.Minute

// Today counts today at most once per usageEvery.
// ponytail: rereads every transcript touched today, a second or so for a
// busy day; keep per-file offsets if days grow past a few gigabytes.
func Today() Usage {
	usageCache.Lock()
	defer usageCache.Unlock()
	now := time.Now()
	if d := usageCache.day; d.Day == now.Format("2006-01-02") && now.UnixMilli()-d.At < usageEvery.Milliseconds() {
		return d
	}
	usageCache.day = countUsage(claudeDirs(), now)
	return usageCache.day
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

func countUsage(dirs []string, now time.Time) Usage {
	start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	d := Usage{Day: now.Format("2006-01-02"), At: now.UnixMilli()}
	seen := map[string]bool{} // a reply is written once per content block, with the same usage
	done := map[string]bool{}
	for _, dir := range dirs {
		if done[dir] {
			continue
		}
		done[dir] = true
		filepath.WalkDir(dir, func(path string, e os.DirEntry, err error) error {
			if err != nil || e.IsDir() || filepath.Ext(path) != ".jsonl" {
				return nil
			}
			if info, err := e.Info(); err != nil || info.ModTime().Before(start) {
				return nil
			}
			countFile(path, start, seen, &d)
			return nil
		})
	}
	if all := d.Read + d.Write + d.Fresh; all > 0 {
		d.Hit = float64(d.Read) / float64(all)
	}
	return d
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
}

func countFile(path string, start time.Time, seen map[string]bool, d *Usage) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 1<<20)
	for {
		line, err := r.ReadBytes('\n')
		if bytes.Contains(line, usageKey) {
			var rec struct {
				Timestamp time.Time `json:"timestamp"`
				RequestID string    `json:"requestId"`
				Message   struct {
					ID    string      `json:"id"`
					Usage *tokenUsage `json:"usage"`
				} `json:"message"`
			}
			if json.Unmarshal(line, &rec) == nil && rec.Message.Usage != nil && !rec.Timestamp.Before(start) {
				key := rec.Message.ID + "|" + rec.RequestID
				if !seen[key] {
					seen[key] = true
					u := rec.Message.Usage
					d.Read, d.Write, d.Fresh = d.Read+u.Read, d.Write+u.Write, d.Fresh+u.Input
				}
			}
		}
		if err != nil {
			return
		}
	}
}
