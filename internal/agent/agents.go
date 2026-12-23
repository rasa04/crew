// Package agent is what this device knows of its agents besides what they
// say in rooms: whether each works now and on what, what they cost, what
// Claude Code runs them on (agents.json), what the plugins' settings hold
// (settings/), and the name an agent is given as it joins. None of it is
// signed or synced.
package agent

// The model and effort Claude Code subagents run on when they start under a
// Crew name — a role's where one is set for it, else the one for all (crew
// agents model=…) — the compaction window of each role's agents, and the model
// of Explore, Claude Code's code search, in a session in Crew: the human picks
// them on the page, the crew mod applies them as a subagent starts. Kept per
// device, beside its other settings.

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/rasa04/crew/internal/flow"
	"github.com/rasa04/crew/internal/platform"
)

type Prefs struct {
	Model   string `json:"model"`
	Effort  string `json:"effort"`
	Explore string `json:"explore"` // a model, or "inherit": the model of the session that starts it
	// Context: by role (crew-agent-<role> agents), the tokens at which its agents
	// compact their conversation; a role left out keeps its agent file's.
	Context map[string]int `json:"context,omitempty"`
	// Models, Efforts: by role, in place of Model and Effort for its agents.
	Models  map[string]string `json:"models,omitempty"`
	Efforts map[string]string `json:"efforts,omitempty"`
	// Named: by an agent's Crew name, the model it starts on over its role's: the role's lead on a smarter one.
	Named map[string]string `json:"named,omitempty"`
	// NamedEfforts: by an agent's Crew name, the effort it starts on over its role's.
	NamedEfforts map[string]string `json:"namedEfforts,omitempty"`
	// Off: by role, the tools its agents may not call, each a tool's name or a server's whole set
	// (mcp__server__*). The mod asks at every call, so a change holds from an agent's next call, with no restart.
	Off map[string][]string `json:"off,omitempty"`
}

// Models by the names the orchestrator's harness lists them under (Harness): its aliases, each the latest of
// its line. A full id saved before them reads as its alias.
var (
	agentEfforts = []string{"low", "medium", "high", "xhigh", "max"}
	agentRole    = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
	toolName     = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}\*?$`) // Bash, mcp__crew__send, mcp__crew__*
	// settable: a role whose agents start on what the page sets; the orchestrator, a session, starts on its harness's.
	settable = func(role string) bool { return agentRole.MatchString(role) && role != "orchestrator" }
	byID     = map[string]string{"claude-opus-5-5": "opus", "claude-sonnet-5-5": "sonnet", "claude-haiku-5-5": "haiku"}
)

func alias(m string) string { return cmp.Or(byID[m], m) }

// picked: a saved id as its alias, unless the alias starts another model by now: then the id is what the human wants.
func picked(m string) string {
	a := byID[m]
	if a == "" { // most of them: Models reads transcripts
		return m
	}
	if now, _ := Models(); now[a] != "" && now[a] != m {
		return m
	}
	return a
}

// The least window an agent works in: below it a turn's own reading fills it.
const leastWindow = 64_000

// The most tools a role is refused and a harness tells, and the most runes that say what one does.
const maxTools, maxHarnessTools, maxAbout = 400, 2000, 300

func agentPrefsPath(dir string) string { return filepath.Join(dir, "agents.json") }

var prefsMu sync.Mutex // the page and the terminal can save at once

func LoadPrefs(dir string) (Prefs, error) {
	p := Prefs{Model: "opus", Effort: "high", Explore: "haiku"} // a search needs no Opus
	if err := platform.ReadJSON(agentPrefsPath(dir), &p); err != nil {
		return p, err
	}
	p.Model, p.Explore = picked(p.Model), picked(p.Explore)
	for _, ms := range []map[string]string{p.Models, p.Named} {
		for k, m := range ms {
			ms[k] = picked(m)
		}
	}
	return p, nil
}

// SavePrefs changes the fields q sets.
func SavePrefs(dir string, q Prefs) (Prefs, error) {
	prefsMu.Lock()
	defer prefsMu.Unlock()
	p, err := LoadPrefs(dir)
	if err != nil {
		return p, err
	}
	models, efforts := LoadHarness(dir).ModelNames(), LoadHarness(dir).EffortNames()
	if _, seen := Models(); len(seen) > 0 { // a full id that answered of late is a model to start on too
		models = append(slices.Clone(models), seen...)
	}
	if q.Model != "" {
		if !slices.Contains(models, q.Model) {
			return p, fmt.Errorf("model %q: one of %v", q.Model, models)
		}
		p.Model = q.Model
	}
	if q.Effort != "" {
		if !slices.Contains(efforts, q.Effort) {
			return p, fmt.Errorf("effort %q: one of %v", q.Effort, efforts)
		}
		p.Effort = q.Effort
	}
	if q.Explore != "" {
		if q.Explore != "inherit" && !slices.Contains(models, q.Explore) {
			return p, fmt.Errorf("explore %q: inherit or one of %v", q.Explore, models)
		}
		p.Explore = q.Explore
	}
	h := LoadHarness(dir)
	for role, n := range q.Context {
		if lo, hi := h.Window(); !settable(role) || n != 0 && (n < lo || n > hi) {
			return p, fmt.Errorf("context %s=%d: an agents' role and %d to %d tokens, 0 to drop it", role, n, lo, hi)
		}
	}
	if len(q.Context) > 0 {
		p.Context = maps.Clone(p.Context)
		if p.Context == nil {
			p.Context = map[string]int{}
		}
		for role, n := range q.Context { // 0: the role's own again, its file's or its session's
			if n == 0 {
				delete(p.Context, role)
			} else {
				p.Context[role] = n
			}
		}
	}
	for _, x := range []struct {
		got   map[string]string
		to    *map[string]string
		kinds []string
	}{{q.Models, &p.Models, models}, {q.Efforts, &p.Efforts, efforts}, {q.Named, &p.Named, models}, {q.NamedEfforts, &p.NamedEfforts, efforts}} { // a name is checked as a role is: a handle of the same shape
		for role, v := range x.got {
			if !settable(role) || v != "" && !slices.Contains(x.kinds, v) {
				return p, fmt.Errorf("%s=%s: an agent or a role and one of %v, or none for what it had", role, v, x.kinds)
			}
		}
		if len(x.got) > 0 {
			*x.to = maps.Clone(*x.to)
			if *x.to == nil {
				*x.to = map[string]string{}
			}
			for role, v := range x.got { // none: the role's own again, its file's or the one for all
				if v == "" {
					delete(*x.to, role)
				} else {
					(*x.to)[role] = v
				}
			}
		}
	}
	for role, ts := range q.Off {
		if !settable(role) || len(ts) > maxTools || slices.ContainsFunc(ts, func(t string) bool { return !toolName.MatchString(t) }) {
			return p, fmt.Errorf("off %s: an agents' role and its tools by name, mcp__server__* for a server's, %d at most", role, maxTools)
		}
	}
	if len(q.Off) > 0 {
		p.Off = maps.Clone(p.Off)
		if p.Off == nil {
			p.Off = map[string][]string{}
		}
		for role, ts := range q.Off { // none: every tool again
			if len(ts) == 0 {
				delete(p.Off, role)
			} else {
				p.Off[role] = slices.Compact(slices.Sorted(slices.Values(ts)))
			}
		}
	}
	if q.Model == "" && q.Effort == "" && q.Explore == "" && len(q.Context) == 0 && len(q.Models) == 0 && len(q.Efforts) == 0 && len(q.Named) == 0 && len(q.NamedEfforts) == 0 && len(q.Off) == 0 {
		return p, errors.New("nothing to set: model, effort, explore, context, models, efforts, named, namedEfforts or off")
	}
	return p, platform.SaveJSON(agentPrefsPath(dir), p)
}

// WithStarts: p with each plugin role's start as its file gives it, where the
// page set none of its own for the role: the mod starts the role's agents on
// it, and the page shows it as the role's.
func WithStarts(p Prefs, plugins []flow.Plugin, h Harness) Prefs {
	p.Models, p.Efforts, p.Context = maps.Clone(p.Models), maps.Clone(p.Efforts), maps.Clone(p.Context)
	for _, pl := range plugins {
		for r, s := range pl.Starts {
			if m := alias(s.Model); slices.Contains(h.ModelNames(), m) {
				p.Models = fill(p.Models, r, m)
			}
			if slices.Contains(h.EffortNames(), s.Effort) {
				p.Efforts = fill(p.Efforts, r, s.Effort)
			}
			if lo, hi := h.Window(); s.Context >= lo && s.Context <= hi {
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

// Restarts: what changed in how each role's agents start, from p to q (each as WithStarts gives it) — its model,
// effort or window — a line a role: "default" a task's agent, "all" every role without its own. A running agent
// keeps what it started with; these are the ones to start again.
func Restarts(p, q Prefs) []string {
	roles := map[string]bool{"default": true}
	for _, m := range []map[string]string{p.Models, q.Models, p.Efforts, q.Efforts} {
		for r := range m {
			roles[r] = true
		}
	}
	for _, m := range []map[string]int{p.Context, q.Context} {
		for r := range m {
			roles[r] = true
		}
	}
	start := func(x Prefs, r string) [3]string {
		c := ""
		if n := x.Context[r]; n > 0 {
			c = fmt.Sprint(n)
		}
		return [3]string{cmp.Or(x.Models[r], x.Model), cmp.Or(x.Efforts[r], x.Effort), c}
	}
	own := func(r string, i int) bool { // a value of the role's own, before or after: else «all» says it
		return [3]bool{p.Models[r] != "" || q.Models[r] != "", p.Efforts[r] != "" || q.Efforts[r] != "", true}[i]
	}
	var out []string
	if p.Model != q.Model || p.Effort != q.Effort {
		out = append(out, fmt.Sprintf("all: %s/%s → %s/%s", p.Model, p.Effort, q.Model, q.Effort))
	}
	for _, r := range slices.Sorted(maps.Keys(roles)) {
		a, b := start(p, r), start(q, r)
		var said []string
		for i, what := range []string{"model", "effort", "window"} {
			if a[i] != b[i] && own(r, i) {
				said = append(said, fmt.Sprintf("%s %s → %s", what, cmp.Or(a[i], "—"), cmp.Or(b[i], "—")))
			}
		}
		if len(said) > 0 {
			out = append(out, r+": "+strings.Join(said, ", "))
		}
	}
	names := map[string]bool{}
	for _, m := range []map[string]string{p.Named, q.Named, p.NamedEfforts, q.NamedEfforts} {
		for n := range m {
			names[n] = true
		}
	}
	for _, n := range slices.Sorted(maps.Keys(names)) {
		var said []string
		for _, x := range []struct {
			what string
			a, b map[string]string
		}{{"model", p.Named, q.Named}, {"effort", p.NamedEfforts, q.NamedEfforts}} {
			if a, b := x.a[n], x.b[n]; a != b {
				said = append(said, fmt.Sprintf("%s %s → %s", x.what, cmp.Or(a, "its role's"), cmp.Or(b, "its role's")))
			}
		}
		if len(said) > 0 {
			out = append(out, "agent "+n+": "+strings.Join(said, ", "))
		}
	}
	return out
}
