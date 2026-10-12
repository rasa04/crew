package main

// The model and effort Claude Code subagents run on when they start under a
// Veche name: the human picks them on the page, the veche mod applies them
// as the Agent tool starts one. Kept per device, beside its other settings.

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
)

type agentPrefs struct {
	Model  string `json:"model"`
	Effort string `json:"effort"`
}

// Models by full id: an alias moves to the next release on its own.
var (
	agentModels  = []string{"claude-opus-5-5", "claude-sonnet-5-5", "claude-haiku-5-5"}
	agentEfforts = []string{"low", "medium", "high", "xhigh", "max"}
)

func agentPrefsPath(dir string) string { return filepath.Join(dir, "agents.json") }

var prefsMu sync.Mutex // the page and the terminal can save at once

func loadAgentPrefs(dir string) agentPrefs {
	p := agentPrefs{Model: agentModels[0], Effort: "high"}
	if b, err := os.ReadFile(agentPrefsPath(dir)); err == nil {
		json.Unmarshal(b, &p)
	}
	if !slices.Contains(agentModels, p.Model) { // an alias saved before ids, or a retired model
		p.Model = agentModels[0]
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
	if q.Model == "" && q.Effort == "" {
		return p, errors.New("nothing to set: model or effort")
	}
	b, _ := json.MarshalIndent(p, "", "  ")
	tmp := agentPrefsPath(dir) + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return p, err
	}
	return p, os.Rename(tmp, agentPrefsPath(dir))
}
