// Package flow is a development flow a Crew plugin brings: the steps of a
// task's track, the pipeline rooms every task passes through, the steps a
// push of a task's branch takes back. Crew has none of its own: with no
// plugin there is no track.
package flow

import (
	"cmp"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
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

type Flow struct {
	Track    []Step   `json:"track"`
	Pipeline []Pipe   `json:"pipeline"`
	Clears   []string `json:"clears"` // the steps a push of a task's branch takes back: they were for the code before it
}

// Load: the flows of the Crew plugins Claude Code has installed under its
// config dir, one after another in the plugins' order; an empty flow with none.
func Load(config string) Flow {
	var inst struct {
		Plugins map[string][]struct{ InstallPath string }
	}
	b, _ := os.ReadFile(filepath.Join(config, "plugins", "installed_plugins.json"))
	json.Unmarshal(b, &inst)
	out, seen := Flow{Track: []Step{}, Pipeline: []Pipe{}, Clears: []string{}}, map[string]bool{}
	for _, key := range slices.Sorted(maps.Keys(inst.Plugins)) {
		for _, i := range inst.Plugins[key] {
			var f Flow
			if seen[i.InstallPath] || json.Unmarshal(read(filepath.Join(i.InstallPath, File)), &f) != nil {
				continue
			}
			seen[i.InstallPath] = true
			out.Track = append(out.Track, f.Track...)
			out.Pipeline = append(out.Pipeline, f.Pipeline...)
			out.Clears = append(out.Clears, f.Clears...)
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

// Label: a step's words in lang, else in English, else its name.
func (f Flow) Label(step, lang string) string {
	for _, s := range f.Track {
		if s.Step == step {
			return cmp.Or(s.Label[lang], s.Label["en"], step)
		}
	}
	return step
}
