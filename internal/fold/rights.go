package fold

// Rights: who of the agents may set a step of a task's track, take a
// resource, or run a skill: a role (tester, the agents doing it), or a name,
// which may end in * (tester* is tester, tester-2…); what no rule names is
// anyone's, and the human may do anything. Set on the page only, so an agent
// cannot widen its own; the daemon holds card fields and leases to them, the
// crew mod skills. Each save is a version, dated, traded with the person's
// other devices as people.json is: an agent's card or lease entry, written on
// any of them, folds only if the version in force at its time lets it.
// ponytail: roles have no history: an entry is judged by its author's role as
// people.json has it when its room folds; date roles if one changed under
// older entries matters.

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rasa04/crew/internal/platform"
)

type Rights struct {
	Card  map[string][]string `json:"card,omitempty"`  // card field → who sets it
	Lease map[string][]string `json:"lease,omitempty"` // resource → who takes it
	Skill map[string][]string `json:"skill,omitempty"` // skill → who runs it
}

// RightsVersion is rights as the human saved them, and when (ms).
type RightsVersion struct {
	Rights
	At int64 `json:"at,omitempty"`
}

// rightsFile is rights.json: the newest version on top, where builds before
// versions read their rules, and the ones before it, oldest first.
type rightsFile struct {
	RightsVersion
	Before []RightsVersion `json:"before,omitempty"`
}

var rightsMu sync.Mutex // the page and a peer can save at once

// settingsGen counts saves of rights.json and people.json: the fold reads
// them again when it moved (Fold.judging).
var settingsGen atomic.Uint64

func saveSettings(path string, v any) error {
	defer settingsGen.Add(1)
	return platform.SaveJSON(path, v)
}

// readSettings reads a settings file into v, a missing one as an empty one. One that is there and cannot be read (no
// file handles left, held by another program on Windows) is an error: saved over, it would lose what it holds.
func readSettings(path string, v any) error {
	err := platform.LoadJSON(path, v)
	if errors.As(err, new(*fs.PathError)) && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil // one that does not parse went aside
}

func rightsPath(dir string) string { return filepath.Join(dir, "rights.json") }

// RightsVersions reads the versions of rights, oldest first.
func RightsVersions(dir string) []RightsVersion {
	rightsMu.Lock()
	defer rightsMu.Unlock()
	vs, _ := versions(dir)
	return vs
}

// versions: RightsVersions under rightsMu. Rules saved before versions come as one
// dated now, and are written back so: what was written before them stays as
// it was folded, unchecked.
func versions(dir string) ([]RightsVersion, error) {
	var f rightsFile
	if err := readSettings(rightsPath(dir), &f); err != nil {
		return nil, err
	}
	if f.At == 0 {
		if len(f.Card)+len(f.Lease)+len(f.Skill) == 0 {
			return nil, nil
		}
		f.At = time.Now().UnixMilli()
		saveSettings(rightsPath(dir), f)
	}
	return append(f.Before, f.RightsVersion), nil
}

func saveVersions(dir string, vs []RightsVersion) error {
	return saveSettings(rightsPath(dir), rightsFile{RightsVersion: vs[len(vs)-1], Before: vs[:len(vs)-1]})
}

// LoadRights: the rules saved last.
func LoadRights(dir string) Rights {
	vs := RightsVersions(dir)
	if len(vs) == 0 {
		return Rights{}
	}
	return vs[len(vs)-1].Rights
}

// InForce: the rules of the newest version dated at or before ts; none
// before the first.
func InForce(vs []RightsVersion, ts int64) Rights {
	i, found := slices.BinarySearchFunc(vs, ts, func(v RightsVersion, ts int64) int { return cmp.Compare(v.At, ts) })
	if found {
		return vs[i].Rights
	}
	if i == 0 {
		return Rights{}
	}
	return vs[i-1].Rights
}

// SaveRights saves r as the newest version, dated after the one before it
// whatever the clocks, and gives its date.
func SaveRights(dir string, r Rights) (int64, error) {
	if err := r.clean(); err != nil {
		return 0, err
	}
	rightsMu.Lock()
	defer rightsMu.Unlock()
	vs, err := versions(dir)
	if err != nil {
		return 0, err
	}
	at := time.Now().UnixMilli()
	if len(vs) > 0 {
		at = max(at, vs[len(vs)-1].At+1)
	}
	return at, saveVersions(dir, append(vs, RightsVersion{r, at}))
}

// MergeRights takes in another device's versions this one lacks; of two
// dated alike, the greater as JSON, on every device. One SaveRights would
// refuse stays out. It gives the earliest date it took, 0 for none.
func MergeRights(dir string, theirs []RightsVersion) (int64, error) {
	rightsMu.Lock()
	defer rightsMu.Unlock()
	vs, err := versions(dir)
	if err != nil {
		return 0, err
	}
	from := int64(0)
	for _, v := range theirs {
		if v.At <= 0 || v.clean() != nil {
			continue
		}
		i, found := slices.BinarySearchFunc(vs, v.At, func(v RightsVersion, at int64) int { return cmp.Compare(v.At, at) })
		if found {
			a, _ := json.Marshal(vs[i])
			if b, _ := json.Marshal(v); bytes.Compare(b, a) <= 0 {
				continue
			}
			vs[i] = v
		} else {
			vs = slices.Insert(vs, i, v)
		}
		if from == 0 || v.At < from {
			from = v.At
		}
	}
	if from == 0 {
		return 0, nil
	}
	return from, saveVersions(dir, vs)
}

// clean trims the names, drops rules naming nobody and refuses a bad pattern.
func (r Rights) clean() error {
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
	return nil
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

// judging: the versions of rights and the people this device has, read again
// once either was saved. Those that cannot be read now stay as they were: no
// rights would let any agent do anything.
func (f *Fold) judging() ([]RightsVersion, map[string]Person) {
	if g := settingsGen.Load(); f.people == nil || g != f.judged {
		rightsMu.Lock()
		vs, err := versions(f.dir)
		rightsMu.Unlock()
		people, perr := readPeople(f.dir)
		if f.judged = g; err != nil || perr != nil {
			f.judged-- // and tried again at the next
		}
		if f.judged == g || f.people == nil {
			f.rights, f.people = vs, people
		}
	}
	return f.rights, f.people
}

// People: the people this device has, as judging keeps them: not read from the disk at each call.
func (f *Fold) People() map[string]Person {
	_, people := f.judging()
	return people
}

// forbids: why name, of kind, may not do what, by the rules rule picks from
// the rights in force at each of ts; nil when it may. Agents and loops are
// held to them; a human may do anything.
func (f *Fold) forbids(kind, name, what string, rule func(Rights) []string, ts ...int64) error {
	if kind != "agent" && kind != "loop" {
		return nil
	}
	vs, people := f.judging()
	for _, t := range ts {
		if who := rule(InForce(vs, t)); !Allowed(who, name, people[name].Role) {
			return Refusal(what, who)
		}
	}
	return nil
}

// voids: whether the rights in force at r's time forbid its author what
// rule picks, wherever it was written; another person's card and leases keep
// to Apply's rule for guests instead. A role the author had before counts: it
// was refused as it wrote if it had no right to, and a tester taken off the
// team, or put on another role, took its results out of the cards with it.
func (f *Fold) voids(r *Rec, rule func(Rights) []string) bool {
	name := f.Names[r.Author]
	if f.Other[r.Author] || f.forbids(f.Kinds[r.Author], name, "", rule, r.TS) == nil {
		return false
	}
	vs, people := f.judging()
	who := rule(InForce(vs, r.TS))
	return !slices.ContainsFunc(strings.Split(people[name].Had, ","), func(role string) bool { return Allowed(who, name, role) })
}
