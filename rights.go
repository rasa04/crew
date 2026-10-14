package main

// Rights: who of the agents may set a step of a task's track, take a
// resource, or run a skill: a role (tester, the agents doing it), or a name,
// which may end in * (tester* is tester, tester-2…); what no rule names is
// anyone's, and the human may do anything. Set on the
// page only, so an agent cannot widen its own; the daemon holds card fields
// and leases to them, the veche mod skills. Kept per device beside the other
// settings.
// ponytail: a write synced from another device is not checked here; it was
// on its own device, against that device's rights.

import (
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
)

type rights struct {
	Card  map[string][]string `json:"card,omitempty"`  // card field → who sets it
	Lease map[string][]string `json:"lease,omitempty"` // resource → who takes it
	Skill map[string][]string `json:"skill,omitempty"` // skill → who runs it
}

func rightsPath(dir string) string { return filepath.Join(dir, "rights.json") }

func loadRights(dir string) rights {
	var r rights
	if b, err := os.ReadFile(rightsPath(dir)); err == nil {
		json.Unmarshal(b, &r)
	}
	return r
}

func saveRights(dir string, r rights) error {
	for _, m := range []map[string][]string{r.Card, r.Lease, r.Skill} {
		for k, who := range m {
			var keep []string
			for _, w := range who {
				if w = strings.TrimSpace(w); w != "" {
					if _, err := path.Match(w, ""); err != nil {
						return fmt.Errorf("%s: bad name pattern %q", k, w)
					}
					keep = append(keep, w)
				}
			}
			if k == "" || len(keep) == 0 {
				delete(m, k)
			} else {
				m[k] = keep
			}
		}
	}
	prefsMu.Lock()
	defer prefsMu.Unlock()
	b, _ := json.MarshalIndent(r, "", "  ")
	tmp := rightsPath(dir) + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, rightsPath(dir))
}

// allowed: whether name, an agent doing role, may do what a rule lists who
// may; nil rule, anyone.
func allowed(who []string, name, role string) bool {
	if who == nil {
		return true
	}
	for _, w := range who {
		if ok, _ := path.Match(w, name); ok || role != "" && w == role {
			return true
		}
	}
	return false
}

func refusal(what string, who []string) error {
	return fmt.Errorf("%s is %s's to do, not yours: ask %s", what, strings.Join(who, ", "), "@"+strings.TrimSuffix(who[0], "*"))
}
