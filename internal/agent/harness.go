package agent

// What the orchestrator's harness offers its agents, as its session's mod last
// told: the models its own model setting lists, and the effort levels its API
// takes. The page offers these, and a save takes no other.

import (
	"bufio"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rasa04/crew/internal/platform"
)

type Harness struct {
	Name    string   `json:"name"`
	Models  []string `json:"models"`
	Efforts []string `json:"efforts"`
	// MinWindow, MaxWindow: the compaction windows it takes for an agent, the
	// most capped by its model's window.
	MinWindow int   `json:"minWindow,omitempty"`
	MaxWindow int   `json:"maxWindow,omitempty"`
	At        int64 `json:"at"` // ms, when the mod told
}

var harnessName = regexp.MustCompile(`^[a-z0-9][a-z0-9.:\[\]_-]{0,63}$`)

func harnessPath(dir string) string { return filepath.Join(dir, "harness.json") }

func LoadHarness(dir string) Harness {
	var h Harness
	platform.LoadJSON(harnessPath(dir), &h)
	return h
}

// SaveHarness keeps what a mod told, its names checked: a model or an effort a word, forty at most.
func SaveHarness(dir string, h Harness) (Harness, error) {
	if !harnessName.MatchString(h.Name) || len(h.Models) == 0 || len(h.Models) > 40 || len(h.Efforts) > 40 {
		return h, errors.New("a harness: a name, and one to forty models")
	}
	for _, v := range slices.Concat(h.Models, h.Efforts) {
		if !harnessName.MatchString(v) {
			return h, fmt.Errorf("%q is no model or effort", v)
		}
	}
	if h.MinWindow < 0 || h.MaxWindow < 0 || h.MaxWindow > 0 && h.MaxWindow < h.MinWindow || h.MaxWindow > 10_000_000 {
		return h, fmt.Errorf("windows %d to %d: the least first, ten million at most", h.MinWindow, h.MaxWindow)
	}
	h.At = time.Now().UnixMilli()
	prefsMu.Lock()
	defer prefsMu.Unlock()
	return h, platform.SaveJSON(harnessPath(dir), h)
}

// Window: the compaction windows a role may be set to — from what the harness takes at least (Claude Code
// 100k when it has not said) but never under the least an agent works in, to what it takes at most.
func (h Harness) Window() (lo, hi int) {
	return max(leastWindow, cmp.Or(h.MinWindow, 100_000)), cmp.Or(h.MaxWindow, 1_000_000)
}

// ModelNames, EffortNames: the harness's, else what every Claude Code takes.
func (h Harness) ModelNames() []string {
	if len(h.Models) > 0 {
		return h.Models
	}
	return []string{"opus", "sonnet", "haiku"}
}

func (h Harness) EffortNames() []string {
	if len(h.Efforts) > 0 {
		return h.Efforts
	}
	return agentEfforts
}

// Resolved: the full id each model name last started an agent on (opus → claude-opus-5-5), as Claude Code's own
// records say: a subagent's meta file holds the name it was started under, its transcript the model that answered.
// The newest start of each name tells, so a harness update shows with the first agent started after it; a name no
// agent was started under of late is not in it. Looked up at most once a minute.
func Resolved() map[string]string {
	resolvedCache.Lock()
	defer resolvedCache.Unlock()
	if time.Since(resolvedCache.at) > time.Minute {
		resolvedCache.m, resolvedCache.at = resolvedIn(claudeDirs(), time.Now()), time.Now()
	}
	return resolvedCache.m
}

var resolvedCache struct {
	sync.Mutex
	m  map[string]string
	at time.Time
}

// resolvedSpan: how far back a start still tells what a name resolves to.
const resolvedSpan = 14 * 24 * time.Hour

func resolvedIn(dirs []string, now time.Time) map[string]string {
	type start struct {
		path string
		at   time.Time
	}
	newest := map[string]start{}
	for _, dir := range slices.Compact(slices.Sorted(slices.Values(dirs))) {
		metas, _ := filepath.Glob(filepath.Join(dir, "*", "*", "subagents", "agent-*.meta.json"))
		for _, p := range metas {
			fi, err := os.Stat(p)
			if err != nil || now.Sub(fi.ModTime()) > resolvedSpan {
				continue
			}
			var meta struct {
				Model string `json:"model"`
			}
			platform.LoadJSON(p, &meta)
			if name := strings.TrimSuffix(meta.Model, "[1m]"); name != "" && !strings.HasPrefix(name, "claude-") && fi.ModTime().After(newest[name].at) {
				newest[name] = start{strings.TrimSuffix(p, ".meta.json") + ".jsonl", fi.ModTime()}
			}
		}
	}
	out := map[string]string{}
	for name, s := range newest {
		if id := firstModel(s.path); id != "" {
			out[name] = id
		}
	}
	return out
}

// firstModel: the model of a transcript's first reply; "" when it has none yet (an error's reply names no model).
func firstModel(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 1<<20)
	for {
		line, err := r.ReadBytes('\n')
		if err != nil {
			return ""
		}
		var rec struct {
			Message struct {
				Model string `json:"model"`
			} `json:"message"`
		}
		if json.Unmarshal(line, &rec) == nil && strings.HasPrefix(rec.Message.Model, "claude-") {
			return rec.Message.Model
		}
	}
}
