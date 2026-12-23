package agent

// What the orchestrator's harness offers its agents, as its session's mod last
// told: the models its own model setting lists, and the effort levels its API
// takes. The page offers these, and a save takes no other.

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rasa04/crew/internal/platform"
)

type Harness struct {
	Name    string   `json:"name"`
	Models  []string `json:"models"`
	Efforts []string `json:"efforts"`
	// MinWindow, MaxWindow: the compaction windows it takes for an agent, the
	// most capped by its model's window.
	MinWindow int `json:"minWindow,omitempty"`
	MaxWindow int `json:"maxWindow,omitempty"`
	// Tools: what its session's agents can call, by name, for the page to switch off by role; About: what
	// each does, in the tool's own words, cut short.
	Tools []string          `json:"tools,omitempty"`
	About map[string]string `json:"about,omitempty"`
	// Roles: by role, what its agents have of tools. Its agent file's word — Tools, the only ones it names (none,
	// all of them), No, the ones it takes away — and Got, what the harness offered an agent of the role when one
	// last started: the file says nothing of the tools a harness keeps for its main loop, or gives agents alone.
	// Each a name or a pattern (mcp__crew__*): the page shows a role only what its agents have.
	Roles map[string]RoleTools `json:"roles,omitempty"`
	At    int64                `json:"at"` // ms, when the mod told
}

type RoleTools struct {
	Tools []string `json:"tools,omitempty"`
	No    []string `json:"no,omitempty"`
	Got   []string `json:"got,omitempty"`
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
	if len(h.Tools) > maxHarnessTools || slices.ContainsFunc(h.Tools, func(t string) bool { return !toolName.MatchString(t) }) {
		return h, fmt.Errorf("tools: names, %d at most", maxHarnessTools)
	}
	for r, rt := range h.Roles {
		if !agentRole.MatchString(r) || len(h.Roles) > 100 || len(rt.Got) > maxHarnessTools || slices.ContainsFunc(slices.Concat(rt.Tools, rt.No, rt.Got), func(t string) bool { return !toolName.MatchString(t) }) {
			return h, fmt.Errorf("roles: %s: a role and its file's tools by name or pattern", r)
		}
	}
	for t, a := range h.About { // of its tools alone, each a few lines
		if r := []rune(a); !slices.Contains(h.Tools, t) {
			delete(h.About, t)
		} else if len(r) > maxAbout {
			h.About[t] = string(r[:maxAbout-1]) + "…"
		}
	}
	h.At = time.Now().UnixMilli()
	prefsMu.Lock()
	defer prefsMu.Unlock()
	if len(h.Tools) == 0 { // a mod from before it told them: the last told stand
		was := LoadHarness(dir)
		h.Tools, h.About, h.Roles = was.Tools, was.About, was.Roles
	}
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

// Models: what Claude Code's own records say of its models. Resolved: the full id each model name last started
// or resumed an agent on (opus → claude-opus-5-5) — a subagent's meta file holds the name it was started under, its transcript
// the model that answered; the newest start of each name tells, so a harness update shows with the first agent
// started after it, and a name no agent was started under of late is not in it. Seen: the full ids that answered
// of late, an agent started under one or a session run on one: a model newer than its name resolves to is offered
// by its id. Looked up at most once a minute.
func Models() (resolved map[string]string, seen []string) {
	if testing.Testing() { // a test reads no transcripts of the machine it runs on
		return testResolved, nil
	}
	modelsCache.Lock()
	defer modelsCache.Unlock()
	if time.Since(modelsCache.at) > time.Minute {
		modelsCache.resolved, modelsCache.seen = modelsIn(claudeDirs(), time.Now())
		modelsCache.at = time.Now()
	}
	return modelsCache.resolved, modelsCache.seen
}

var testResolved map[string]string // what the names resolve to in a test

var modelsCache struct {
	sync.Mutex
	resolved map[string]string
	seen     []string
	at       time.Time
}

// modelsSpan: how far back a start still tells what a name resolves to, and a model in use is still offered.
const modelsSpan = 14 * 24 * time.Hour

var modelID = regexp.MustCompile(`"model":"(claude-[a-z0-9.-]+)"`)

func modelsIn(dirs []string, now time.Time) (map[string]string, []string) {
	type start struct {
		path string
		at   time.Time
	}
	newest, ids := map[string]start{}, map[string]bool{}
	recent := func(p string) (time.Time, bool) {
		fi, err := os.Stat(p)
		if err != nil || now.Sub(fi.ModTime()) > modelsSpan {
			return time.Time{}, false
		}
		return fi.ModTime(), true
	}
	for _, dir := range slices.Compact(slices.Sorted(slices.Values(dirs))) {
		metas, _ := filepath.Glob(filepath.Join(dir, "*", "*", "subagents", "agent-*.meta.json"))
		for _, p := range metas {
			at, ok := recent(p)
			if !ok {
				continue
			}
			var meta struct {
				Model string `json:"model"`
			}
			b, _ := os.ReadFile(p) // the harness's own file, maybe half written now: not LoadJSON, which would set it aside
			json.Unmarshal(b, &meta)
			switch name := strings.TrimSuffix(meta.Model, "[1m]"); {
			case strings.HasPrefix(name, "claude-"):
				ids[name] = true // started under an id: it answers to it
			case name != "" && at.After(newest[name].at):
				newest[name] = start{strings.TrimSuffix(p, ".meta.json") + ".jsonl", at}
			}
		}
		// A session's own model is in its last replies: the tail of its transcript, not the whole of it.
		sessions, _ := filepath.Glob(filepath.Join(dir, "*", "*.jsonl"))
		for _, p := range sessions {
			if _, ok := recent(p); !ok {
				continue
			}
			for _, m := range modelID.FindAllSubmatch(tail(p, 64<<10), -1) {
				ids[string(m[1])] = true
			}
		}
	}
	resolved := map[string]string{}
	for name, s := range newest {
		if id := lastModel(s.path); id != "" {
			resolved[name] = id
			ids[id] = true
		}
	}
	return resolved, slices.Sorted(maps.Keys(ids))
}

// tail: the last n bytes of a file.
func tail(path string, n int64) []byte {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	if fi, err := f.Stat(); err == nil && fi.Size() > n {
		f.Seek(-n, io.SeekEnd)
	}
	b, _ := io.ReadAll(io.LimitReader(f, n))
	return b
}

// lastModel: the model of a transcript's last reply, not its first: an agent resumed after a harness update answers
// on the new one. "" when it has none yet (an error's reply names no model).
func lastModel(path string) string {
	id := ""
	for line := range bytes.Lines(tail(path, 1<<20)) {
		var rec struct {
			Message struct {
				Model string `json:"model"`
			} `json:"message"`
		}
		if json.Unmarshal(line, &rec) == nil && strings.HasPrefix(rec.Message.Model, "claude-") {
			id = rec.Message.Model
		}
	}
	return id
}
