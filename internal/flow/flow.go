// Package flow is a development flow a Crew plugin brings: the steps of a
// task's track and how its status reads, the pipeline rooms every task
// passes through, the outside services its commands reach, what it asks the
// human to set on this device, and the rules it adds to Crew's agent. Crew has none of its own: with no plugin there is no
// track.
package flow

import (
	"cmp"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/rasa04/crew/internal/platform"
)

// File: where a plugin keeps its flow, at its root.
const File = "crew-flow.json"

// Step: a step of the track, a card field of a task's room; its words by
// language, short where room is tight, its glyph one of the page's. Slow: it
// takes days by design (settling on production): a task on it is not stuck,
// and the steps it runs beside count as it.
type Step struct {
	Step  string            `json:"step"`
	Label map[string]string `json:"label,omitempty"`
	Short map[string]string `json:"short,omitempty"` // where room is tight
	Icon  string            `json:"icon,omitempty"`
	Slow  bool              `json:"slow,omitempty"`
}

// Pipe: a pipeline room, its card as Crew sets it up.
type Pipe struct {
	Room        string `json:"room"`
	Step        string `json:"step"`
	Topic       string `json:"topic,omitempty"`
	How         string `json:"how,omitempty"`
	Responsible string `json:"responsible,omitempty"`
}

// Say: how a task's status reads when its furthest step is in a state:
// words by language ({note} the step's note, {count} its n/m), and its tone
// (ok, run, wait, fail, due, merged); a tone left out is the state's.
type Say struct {
	Words map[string]string `json:"words"`
	Tone  string            `json:"tone,omitempty"`
}

// Together: steps that run side by side; the one behind tells, and both done
// is the next step waiting.
type Together struct {
	Steps []string          `json:"steps"`
	Label map[string]string `json:"label,omitempty"` // both under way
}

// Secret: a token a connection needs, from the environment or a file in the home.
type Secret struct {
	Env  string `json:"env,omitempty"`
	File string `json:"file,omitempty"`
}

// Connection: an outside service the plugin's commands reach, and the tokens it needs.
type Connection struct {
	Name    string   `json:"name"`
	Secrets []Secret `json:"secrets"`
}

// Field: a value of a setting: its words, the variable an agent's shell gets
// it in, and whether it is a secret the page never gets back.
type Field struct {
	Key    string            `json:"key"`
	Label  map[string]string `json:"label,omitempty"`
	Env    string            `json:"env,omitempty"`
	Secret bool              `json:"secret,omitempty"`
}

// Setting: what a plugin asks the human to set on this device, a record of
// its fields for each agent of a role (a tester's user on a test stand).
type Setting struct {
	Key    string            `json:"key"`
	Role   string            `json:"role"`
	Label  map[string]string `json:"label,omitempty"`
	Note   map[string]string `json:"note,omitempty"`
	Fields []Field           `json:"fields"`
}

// Plugin: a Crew plugin as the settings page shows it: its settings, and the
// roles its agents run as, one an agents/crew-agent-<role>.md of it, with how
// that file starts them.
type Plugin struct {
	Name     string               `json:"name"`
	Version  string               `json:"version,omitempty"`
	Settings []Setting            `json:"settings"`
	Roles    []string             `json:"roles"` // in the order its flow file names them, the rest after
	Words    []RoleWords          `json:"words"`
	Starts   map[string]RoleStart `json:"starts"`
	// The shared resources its agents lease and the skills they run: their rights are set under the plugin, not
	// among Crew's own.
	Resources []string `json:"resources"`
	Skills    []string `json:"skills"`
}

// RoleWords: how the page names a plugin's role, one agent and several, by language.
type RoleWords struct {
	Role  string            `json:"role"`
	Label map[string]string `json:"label,omitempty"`
	Many  map[string]string `json:"many,omitempty"`
}

// RoleStart: the model, effort and window a role's file starts its agents on;
// what the file leaves out, Claude Code's own.
type RoleStart struct {
	Model   string `json:"model,omitempty"`
	Effort  string `json:"effort,omitempty"`
	Context int    `json:"context,omitempty"`
}

// startOf reads a role file's front matter, the lines between its first two ---.
func startOf(path string) RoleStart {
	var r RoleStart
	head, _, _ := strings.Cut(strings.TrimPrefix(string(read(path)), "---\n"), "\n---")
	for line := range strings.SplitSeq(head, "\n") {
		k, v, _ := strings.Cut(line, ":")
		switch v = strings.Trim(strings.TrimSpace(v), `"'`); k {
		case "model":
			r.Model = v
		case "effort":
			r.Effort = v
		case "autoCompactWindow":
			r.Context, _ = strconv.Atoi(v)
		}
	}
	return r
}

// CardField: a field a plugin's task cards hold, its words by language; the page shows them after the branch
// and the MR, in the plugins' order.
type CardField struct {
	Field string            `json:"field"`
	Label map[string]string `json:"label,omitempty"`
}

type Flow struct {
	Track     []Step                    `json:"track"`
	Card      []CardField               `json:"card"`
	Pipeline  []Pipe                    `json:"pipeline"`
	Says      map[string]map[string]Say `json:"says"` // step → state (or *) → how the status reads
	Together  []Together                `json:"together"`
	Connect   []Connection              `json:"connections"`
	Agent     []string                  `json:"agent"`               // the plugin's md files Crew's agent, the default one, reads on top of its role: from the plugin's root, absolute once loaded
	Settings  []Setting                 `json:"settings,omitempty"`  // a plugin's own; once loaded, under its plugin
	Words     []RoleWords               `json:"roles,omitempty"`     // its roles' words, in its order; once loaded, under its plugin
	Resources []string                  `json:"resources,omitempty"` // the resources its agents lease; once loaded, under its plugin
	Skills    []string                  `json:"skills,omitempty"`    // the skills its agents run; once loaded, under its plugin
	Plugins   []Plugin                  `json:"plugins"`             // filled by Load: the plugins the flow came from
}

// Load: the flows of the Crew plugins Claude Code has installed under its
// config dir, one after another in the plugins' order; an empty flow with none.
func Load(config string) Flow {
	var inst struct {
		Plugins map[string][]struct{ InstallPath string }
	}
	list := filepath.Join(config, "plugins", "installed_plugins.json")
	if b := read(list); len(b) > 0 {
		if err := json.Unmarshal(b, &inst); err != nil {
			platform.Alarm("no Crew plugin is read, the track, the pipeline and the roles are gone: %s: %v", list, err)
		}
	}
	out, seen := Flow{Track: []Step{}, Card: []CardField{}, Pipeline: []Pipe{}, Says: map[string]map[string]Say{}, Together: []Together{}, Connect: []Connection{}, Agent: []string{}, Plugins: []Plugin{}}, map[string]bool{}
	for _, key := range slices.Sorted(maps.Keys(inst.Plugins)) {
		for _, i := range inst.Plugins[key] {
			var f Flow
			b := read(filepath.Join(i.InstallPath, File))
			if seen[i.InstallPath] || len(b) == 0 {
				continue
			}
			if err := json.Unmarshal(b, &f); err != nil {
				platform.Alarm("plugin %s is left out, its track, pipeline and roles too: %s: %v", key, filepath.Join(i.InstallPath, File), err)
				continue
			}
			seen[i.InstallPath] = true
			for n := range f.Together { // a list the file left out is an empty one: on a null the page drew nothing at all
				f.Together[n].Steps = append([]string{}, f.Together[n].Steps...)
			}
			for n := range f.Settings {
				f.Settings[n].Fields = append([]Field{}, f.Settings[n].Fields...)
			}
			out.Track = append(out.Track, f.Track...)
			out.Card = append(out.Card, f.Card...)
			out.Pipeline = append(out.Pipeline, f.Pipeline...)
			maps.Copy(out.Says, f.Says)
			out.Together = append(out.Together, f.Together...)
			out.Connect = append(out.Connect, f.Connect...)
			for _, a := range f.Agent {
				out.Agent = append(out.Agent, filepath.Join(i.InstallPath, a))
			}
			var man struct{ Name, Version string }
			json.Unmarshal(read(filepath.Join(i.InstallPath, ".claude-plugin", "plugin.json")), &man)
			files, _ := filepath.Glob(filepath.Join(i.InstallPath, "agents", "crew-agent-*.md"))
			roles, starts := []string{}, map[string]RoleStart{}
			for _, p := range files {
				r := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(p), "crew-agent-"), ".md")
				roles, starts[r] = append(roles, r), startOf(p)
			}
			rank := func(r string) int { // the flow file's order, the roles it leaves out after
				i := slices.IndexFunc(f.Words, func(w RoleWords) bool { return w.Role == r })
				return cmp.Or(i+1, len(f.Words)+1)
			}
			slices.SortStableFunc(roles, func(a, b string) int { return cmp.Compare(rank(a), rank(b)) })
			out.Plugins = append(out.Plugins, Plugin{cmp.Or(man.Name, strings.Split(key, "@")[0]), man.Version, append([]Setting{}, f.Settings...), roles, append([]RoleWords{}, f.Words...), starts,
				append([]string{}, f.Resources...), append([]string{}, f.Skills...)})
		}
	}
	return out
}

func read(p string) []byte { b, _ := os.ReadFile(p); return b }

// Guest: the flow as a share link's reader gets it, what its page draws a room with: the track, the card's words,
// the pipeline's steps in order, how a status reads, the roles' words. Nothing of this device goes along: no
// connections, settings, rules' paths, resources, skills, pipeline rooms, or what agents start on.
func (f Flow) Guest() Flow {
	out := Flow{Track: f.Track, Card: f.Card, Pipeline: []Pipe{}, Says: f.Says, Together: f.Together, Connect: []Connection{}, Agent: []string{}, Plugins: []Plugin{}}
	for _, p := range f.Pipeline {
		out.Pipeline = append(out.Pipeline, Pipe{Step: p.Step})
	}
	for _, p := range f.Plugins {
		out.Plugins = append(out.Plugins, Plugin{Name: p.Name, Settings: []Setting{}, Roles: p.Roles, Words: p.Words, Starts: map[string]RoleStart{}, Resources: []string{}, Skills: []string{}})
	}
	return out
}

// Installed: the flow as the plugins installed now give it, read afresh: a plugin updated is seen without a restart.
func Installed() Flow { return Load(Config()) }

// OwnStart: as a plugin, the window Crew's own role, a task's developer, takes from its file in this repository,
// found as the skill finds it, by the skill's link. Only the window: its model and effort are the page's for all.
func OwnStart(config string) Plugin {
	link, err := filepath.EvalSymlinks(filepath.Join(config, "skills", "crew"))
	if err != nil {
		return Plugin{}
	}
	s := startOf(filepath.Join(filepath.Dir(link), ".claude", "agents", "crew-agent-default.md"))
	return Plugin{Starts: map[string]RoleStart{"default": {Context: s.Context}}}
}

// Config: Claude Code's config dir, $CLAUDE_CONFIG_DIR or ~/.claude.
func Config() string {
	home, _ := os.UserHomeDir()
	return cmp.Or(os.Getenv("CLAUDE_CONFIG_DIR"), filepath.Join(home, ".claude"))
}

// Ready: whether every token the connection needs is there, in the
// environment or in its file under home.
func (c Connection) Ready(home string) bool {
	for _, s := range c.Secrets {
		v := ""
		if s.Env != "" {
			v = os.Getenv(s.Env)
		}
		if v == "" && s.File != "" {
			v = string(read(filepath.Join(home, s.File)))
		}
		if strings.TrimSpace(v) == "" {
			return false
		}
	}
	return true
}

// Setting: the setting of that key, from whichever plugin brings it.
func (f Flow) Setting(key string) (Setting, bool) {
	for _, p := range f.Plugins {
		for _, s := range p.Settings {
			if s.Key == key {
				return s, true
			}
		}
	}
	return Setting{}, false
}

// Label: a step's words in lang, else in English, else its name.
func (f Flow) Label(step, lang string) string {
	for _, s := range f.Track {
		if s.Step == step {
			return cmp.Or(s.Label[lang], s.Label["en"], step)
		}
	}
	return step
}
