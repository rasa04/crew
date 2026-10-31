// Package agent is what this device knows of its agents besides what they
// say in rooms: whether each works now and on what, what they cost, what
// Claude Code runs them on (agents.json), what the plugins' settings hold
// (settings/), and the name an agent is given as it joins. None of it is
// signed or synced.
package agent

// The model and effort Claude Code subagents run on when they start under a
// Crew name, by role where the page set one for it, the compaction window of
// each role's agents, and the model of
// Explore, Claude Code's code search, in a session in Crew: the human picks
// them on the page, the crew mod applies them as a subagent starts. Kept per
// device, beside its other settings.

import (
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"sync"

	"github.com/rasa04/crew/internal/flow"
	"github.com/rasa04/crew/internal/platform"
)

type Prefs struct {
	Model   string `json:"model"`
	Effort  string `json:"effort"`
	Explore string `json:"explore"` // a model, or "inherit": the model of the session that starts it
	// Context: by role (crew-<role> agents), the tokens at which its agents
	// compact their conversation; a role left out keeps its agent file's.
	Context map[string]int `json:"context,omitempty"`
	// Models, Efforts: by role, in place of Model and Effort for its agents.
	Models  map[string]string `json:"models,omitempty"`
	Efforts map[string]string `json:"efforts,omitempty"`
}

// Models by full id: an alias moves to the next release on its own.
var (
	agentModels  = []string{"claude-opus-5-5", "claude-sonnet-5-5", "claude-haiku-5-5"}
	agentEfforts = []string{"low", "medium", "high", "xhigh", "max"}
	agentRole    = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
)

// The compaction windows Claude Code takes for an agent.
const minWindow, maxWindow = 100_000, 1_000_000

func agentPrefsPath(dir string) string { return filepath.Join(dir, "agents.json") }

var prefsMu sync.Mutex // the page and the terminal can save at once

func LoadPrefs(dir string) Prefs {
	p := Prefs{Model: agentModels[0], Effort: "high", Explore: "claude-haiku-5-5"} // a search needs no Opus
	platform.LoadJSON(agentPrefsPath(dir), &p)
	if !slices.Contains(agentModels, p.Model) { // an alias saved before ids, or a retired model
		p.Model = agentModels[0]
	}
	if p.Explore != "inherit" && !slices.Contains(agentModels, p.Explore) {
		p.Explore = "claude-haiku-5-5"
	}
	return p
}

// SavePrefs changes the fields q sets.
func SavePrefs(dir string, q Prefs) (Prefs, error) {
	prefsMu.Lock()
	defer prefsMu.Unlock()
	p := LoadPrefs(dir)
	if q.Model != "" {
		if !slices.Contains(agentModels, q.Model) {
			return p, fmt.Errorf("model %q: one of %v", q.Model, agentModels)
		}
		p.Model = q.Model
	}
	if q.Effort != "" {
		if !slices.Contains(agentEfforts, q.Effort) {
			return p, fmt.Errorf("effort %q: one of %v", q.Effort, agentEfforts)
		}
		p.Effort = q.Effort
	}
	if q.Explore != "" {
		if q.Explore != "inherit" && !slices.Contains(agentModels, q.Explore) {
			return p, fmt.Errorf("explore %q: inherit or one of %v", q.Explore, agentModels)
		}
		p.Explore = q.Explore
	}
	for role, n := range q.Context {
		if !agentRole.MatchString(role) || n < minWindow || n > maxWindow {
			return p, fmt.Errorf("context %s=%d: a role and %d to %d tokens", role, n, minWindow, maxWindow)
		}
	}
	if len(q.Context) > 0 {
		p.Context = maps.Clone(p.Context)
		if p.Context == nil {
			p.Context = map[string]int{}
		}
		maps.Copy(p.Context, q.Context)
	}
	for _, x := range []struct {
		got   map[string]string
		to    *map[string]string
		kinds []string
	}{{q.Models, &p.Models, agentModels}, {q.Efforts, &p.Efforts, agentEfforts}} {
		for role, v := range x.got {
			if !agentRole.MatchString(role) || !slices.Contains(x.kinds, v) {
				return p, fmt.Errorf("%s=%s: a role and one of %v", role, v, x.kinds)
			}
		}
		if len(x.got) > 0 {
			*x.to = maps.Clone(*x.to)
			if *x.to == nil {
				*x.to = map[string]string{}
			}
			maps.Copy(*x.to, x.got)
		}
	}
	if q.Model == "" && q.Effort == "" && q.Explore == "" && len(q.Context) == 0 && len(q.Models) == 0 && len(q.Efforts) == 0 {
		return p, errors.New("nothing to set: model, effort, explore, context, models or efforts")
	}
	return p, platform.SaveJSON(agentPrefsPath(dir), p)
}

// WithStarts: p with each plugin role's start as its file gives it, where the
// page set none of its own for the role: the mod starts the role's agents on
// it, and the page shows it as the role's.
func WithStarts(p Prefs, plugins []flow.Plugin) Prefs {
	p.Models, p.Efforts, p.Context = maps.Clone(p.Models), maps.Clone(p.Efforts), maps.Clone(p.Context)
	for _, pl := range plugins {
		for r, s := range pl.Starts {
			if slices.Contains(agentModels, s.Model) {
				p.Models = fill(p.Models, r, s.Model)
			}
			if slices.Contains(agentEfforts, s.Effort) {
				p.Efforts = fill(p.Efforts, r, s.Effort)
			}
			if s.Context >= minWindow && s.Context <= maxWindow {
				p.Context = fill(p.Context, r, s.Context)
			}
		}
	}
	return p
}

func fill[V any](m map[string]V, k string, v V) map[string]V {
	if m == nil {
		m = map[string]V{}
	}
	if _, ok := m[k]; !ok {
		m[k] = v
	}
	return m
}
