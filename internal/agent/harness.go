package agent

// What the orchestrator's harness offers its agents, as its session's mod last
// told: the models its own model setting lists, and the effort levels its API
// takes. The page offers these, and a save takes no other.

import (
	"cmp"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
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

// Window: the compaction windows role may be set to — from the least an agent works in, or what the harness
// takes if more, to what it takes at most. The orchestrator is a session its own mod compacts: no harness bound
// below.
func (h Harness) Window(role string) (lo, hi int) {
	hi = cmp.Or(h.MaxWindow, 1_000_000)
	if role == "orchestrator" {
		return leastWindow, hi
	}
	return max(leastWindow, cmp.Or(h.MinWindow, 100_000)), hi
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
