// Package flow is a development flow a Crew plugin brings: the steps of a
// task's track and how its status reads, the pipeline rooms every task
// passes through, the outside services its commands reach, and the rules it
// adds to Crew's agent. Crew has none of its own: with no plugin there is no
// track.
package flow

import (
	"cmp"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// File: where a plugin keeps its flow, at its root.
const File = "crew-flow.json"

// Step: a step of the track, a card field of a task's room; its words by
// language, short where room is tight, its glyph one of the page's.
type Step struct {
	Step  string            `json:"step"`
	Label map[string]string `json:"label,omitempty"`
	Short map[string]string `json:"short,omitempty"` // where room is tight
	Icon  string            `json:"icon,omitempty"`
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

type Flow struct {
	Track    []Step                    `json:"track"`
	Pipeline []Pipe                    `json:"pipeline"`
	Says     map[string]map[string]Say `json:"says"` // step → state (or *) → how the status reads
	Together []Together                `json:"together"`
	Connect  []Connection              `json:"connections"`
	Agent    []string                  `json:"agent"` // the plugin's md files Crew's agent, the default one, reads on top of its role: from the plugin's root, absolute once loaded
}

// Load: the flows of the Crew plugins Claude Code has installed under its
// config dir, one after another in the plugins' order; an empty flow with none.
func Load(config string) Flow {
	var inst struct {
		Plugins map[string][]struct{ InstallPath string }
	}
	b, _ := os.ReadFile(filepath.Join(config, "plugins", "installed_plugins.json"))
	json.Unmarshal(b, &inst)
	out, seen := Flow{Track: []Step{}, Pipeline: []Pipe{}, Says: map[string]map[string]Say{}, Together: []Together{}, Connect: []Connection{}, Agent: []string{}}, map[string]bool{}
	for _, key := range slices.Sorted(maps.Keys(inst.Plugins)) {
		for _, i := range inst.Plugins[key] {
			var f Flow
			if seen[i.InstallPath] || json.Unmarshal(read(filepath.Join(i.InstallPath, File)), &f) != nil {
				continue
			}
			seen[i.InstallPath] = true
			out.Track = append(out.Track, f.Track...)
			out.Pipeline = append(out.Pipeline, f.Pipeline...)
			maps.Copy(out.Says, f.Says)
			out.Together = append(out.Together, f.Together...)
			out.Connect = append(out.Connect, f.Connect...)
			for _, a := range f.Agent {
				out.Agent = append(out.Agent, filepath.Join(i.InstallPath, a))
			}
		}
	}
	return out
}

func read(p string) []byte { b, _ := os.ReadFile(p); return b }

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

// Label: a step's words in lang, else in English, else its name.
func (f Flow) Label(step, lang string) string {
	for _, s := range f.Track {
		if s.Step == step {
			return cmp.Or(s.Label[lang], s.Label["en"], step)
		}
	}
	return step
}
