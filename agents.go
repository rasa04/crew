package main

// The model and effort Claude Code subagents run on when they start under a
// Veche name, and the model of Explore, Claude Code's code search, in a
// session in Veche: the human picks them on the page, the veche mod applies
// them as a subagent starts. Kept per device, beside its other settings.

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sync"
)

type agentPrefs struct {
	Model   string `json:"model"`
	Effort  string `json:"effort"`
	Explore string `json:"explore"` // a model, or "inherit": the model of the session that starts it
}

// Models by full id: an alias moves to the next release on its own.
var (
	agentModels  = []string{"claude-opus-5-5", "claude-sonnet-5-5", "claude-haiku-5-5"}
	agentEfforts = []string{"low", "medium", "high", "xhigh", "max"}
)

func agentPrefsPath(dir string) string { return filepath.Join(dir, "agents.json") }

var prefsMu sync.Mutex // the page and the terminal can save at once

// loadJSON reads a settings file into v; a missing one leaves v as it was.
// One that does not parse goes aside to .bad, said in the log: the next save
// must not write over what it held unseen.
func loadJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err == nil {
		if err = json.Unmarshal(b, v); err != nil {
			log.Printf("%s does not parse, moved to .bad: %v", path, err)
			os.Rename(path, path+".bad")
		}
	}
	return err
}

// saveJSON writes a settings file whole or not at all.
func saveJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return writeFile(path, b)
}

// writeFile writes through a temp file of its own, synced before the rename:
// a crash leaves the old file whole, a power loss no empty one, and two
// writers of one file never share a temp.
func writeFile(path string, b []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		os.Remove(f.Name())
	}
	return err
}

func loadAgentPrefs(dir string) agentPrefs {
	p := agentPrefs{Model: agentModels[0], Effort: "high", Explore: "claude-haiku-5-5"} // a search needs no Opus
	loadJSON(agentPrefsPath(dir), &p)
	if !slices.Contains(agentModels, p.Model) { // an alias saved before ids, or a retired model
		p.Model = agentModels[0]
	}
	if p.Explore != "inherit" && !slices.Contains(agentModels, p.Explore) {
		p.Explore = "claude-haiku-5-5"
	}
	return p
}

// saveAgentPrefs changes the fields q sets.
func saveAgentPrefs(dir string, q agentPrefs) (agentPrefs, error) {
	prefsMu.Lock()
	defer prefsMu.Unlock()
	p := loadAgentPrefs(dir)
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
	if q.Model == "" && q.Effort == "" && q.Explore == "" {
		return p, errors.New("nothing to set: model, effort or explore")
	}
	return p, saveJSON(agentPrefsPath(dir), p)
}
