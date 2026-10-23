package fold

// Rights: who of the agents may set a step of a task's track, take a
// resource, or run a skill: a role (tester, the agents doing it), or a name,
// which may end in * (tester* is tester, tester-2…); what no rule names is
// anyone's, and the human may do anything. Set on the page only, so an agent
// cannot widen its own; the daemon holds card fields and leases to them, the
// crew mod skills. Kept per device beside the other settings.
// ponytail: a write synced from another device is not checked here; it was
// on its own device, against that device's rights.

import (
	"fmt"
	"path"
	"path/filepath"
	"strings"
	"sync"

	"github.com/rasa04/crew/internal/platform"
)

type Rights struct {
	Card  map[string][]string `json:"card,omitempty"`  // card field → who sets it
	Lease map[string][]string `json:"lease,omitempty"` // resource → who takes it
	Skill map[string][]string `json:"skill,omitempty"` // skill → who runs it
}

var rightsMu sync.Mutex // the page can save twice at once

func rightsPath(dir string) string { return filepath.Join(dir, "rights.json") }

func LoadRights(dir string) Rights {
	var r Rights
	platform.LoadJSON(rightsPath(dir), &r)
	return r
}

func SaveRights(dir string, r Rights) error {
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
	rightsMu.Lock()
	defer rightsMu.Unlock()
	return platform.SaveJSON(rightsPath(dir), r)
}

// Allowed: whether name, an agent doing role, may do what a rule lists who
// may; a rule naming no one (none, or [] written by hand), anyone.
func Allowed(who []string, name, role string) bool {
	if len(who) == 0 {
		return true
	}
	for _, w := range who {
		if ok, _ := path.Match(w, name); ok || role != "" && w == role {
			return true
		}
	}
	return false
}

func Refusal(what string, who []string) error {
	return fmt.Errorf("%s is %s's to do, not yours: ask @%s", what, strings.Join(who, ", "), strings.TrimSuffix(who[0], "*"))
}
