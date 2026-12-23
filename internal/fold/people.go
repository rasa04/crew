package fold

// How the page shows a name: a picture in place of its drawn face, a display
// name in place of the handle people tag, and an agent's gender and role.
// Kept beside the device's other settings, and traded with the person's
// other devices as they sync: per name, the record edited last wins.
// ponytail: the whole file each minute, by the devices' clocks; trade what
// changed, by a Lamport clock, if people grow to hundreds or clocks drift.

import (
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rasa04/crew/internal/blob"
	"github.com/rasa04/crew/internal/platform"
)

type Person struct {
	Avatar  string `json:"avatar,omitempty"`  // a blob file
	Display string `json:"display,omitempty"` // shown instead of the handle; @handle still tags
	Gender  string `json:"gender,omitempty"`  // an agent's: "she" or "he", how its face is drawn and how it speaks of itself in Russian
	Role    string `json:"role,omitempty"`    // an agent's specialization, the kind of agent it runs as (tester, builder…)
	Had     string `json:"had,omitempty"`     // the roles it had before, by commas: what it wrote by their rights stays written (voids)
	At      int64  `json:"at,omitempty"`      // ms, its last edit: of a name's records on two devices the later wins (MergePeople)
}

var (
	picFileRe = regexp.MustCompile(`\.(png|jpe?g|gif|webp)$`)
	roleRe    = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
)

func PeoplePath(dir string) string { return filepath.Join(dir, "people.json") }

func LoadPeople(dir string) map[string]Person {
	m, _ := readPeople(dir)
	return m
}

func readPeople(dir string) (map[string]Person, error) {
	m := map[string]Person{}
	err := platform.ReadJSON(PeoplePath(dir), &m)
	return m, err
}

var peopleMu sync.Mutex // the page, the terminal and an agent's join can save at once

// EditPeople changes people.json by f, one change at a time: the file as
// it is goes in, and goes back unless f fails. What f changed is dated after
// the record it replaces, a person taken off too: the other devices take it.
// A role it gave up stays in Had.
func EditPeople(dir string, f func(map[string]Person) error) (map[string]Person, error) {
	peopleMu.Lock()
	defer peopleMu.Unlock()
	m, err := readPeople(dir)
	if err != nil {
		return m, err
	}
	was := maps.Clone(m)
	if err := f(m); err != nil {
		return m, err
	}
	now := time.Now().UnixMilli()
	for name, p := range m {
		old := was[name]
		if p.At, p.Had = old.At, old.Had; p != old {
			p.At = max(now, old.At+1) // after the record it replaces, whatever the clocks
			p.hadToo(old.Role)
			m[name] = p
		} else if p == (Person{}) {
			delete(m, name) // never set
		}
	}
	return m, saveSettings(PeoplePath(dir), m)
}

// hadToo keeps roles, by commas, among those p had before.
func (p *Person) hadToo(roles string) {
	for r := range strings.SplitSeq(roles, ",") {
		if r != "" && r != p.Role && !slices.Contains(strings.Split(p.Had, ","), r) {
			p.Had = strings.TrimPrefix(p.Had+","+r, ",")
		}
	}
}

// SetPerson changes what avatar, display, gender and role set; nil leaves it, empty takes it off.
func SetPerson(dir, name string, avatar, display, gender, role *string) (map[string]Person, error) {
	return EditPeople(dir, func(m map[string]Person) error {
		if name == "" {
			return errors.New("whose: a name")
		}
		p := m[name]
		if avatar != nil {
			if *avatar != "" && (!blob.Re.MatchString(*avatar) || !picFileRe.MatchString(*avatar) || !blob.Has(dir, *avatar)) {
				return fmt.Errorf("%q is not a picture uploaded here (png, jpeg, gif, webp)", *avatar)
			}
			p.Avatar = *avatar
		}
		if display != nil {
			p.Display = strings.TrimSpace(*display)
			if len([]rune(p.Display)) > 40 {
				return errors.New("a display name of 40 characters at most")
			}
			for k, o := range m { // the page shows display names alone: two alike pass for one
				if k != name && p.Display != "" && (strings.EqualFold(o.Display, p.Display) || strings.EqualFold(k, p.Display)) {
					return fmt.Errorf("%q is shown for %s already", p.Display, k)
				}
			}
		}
		if gender != nil {
			if *gender != "" && *gender != "she" && *gender != "he" {
				return errors.New(`gender: "she" or "he"`)
			}
			p.Gender = *gender
		}
		if role != nil {
			if *role != "" && !roleRe.MatchString(*role) {
				return errors.New("role: a word in lower case, like tester")
			}
			p.Role = *role
		}
		m[name] = p
		return nil
	})
}

// MergePeople takes in another device's people: per name the record edited
// later wins, and a record of a name this device has none of, whatever its
// date; the roles either says it had stay in Had, for a Crew that knows no Had
// edits a record without it. A record SetPerson would refuse stays out.
func MergePeople(dir string, theirs map[string]Person) (map[string]Person, error) {
	peopleMu.Lock()
	defer peopleMu.Unlock()
	m, err := readPeople(dir)
	if err != nil {
		return m, err
	}
	took := false
	for name, p := range theirs {
		if !NameRe.MatchString(name) || !p.valid() {
			continue
		}
		cur, ok := m[name]
		won, lost := cur, p
		if !ok || p.At > cur.At {
			won, lost = p, cur
		}
		if won.hadToo(lost.Had + "," + lost.Role); won != cur {
			m[name], took = won, true
		}
	}
	if !took {
		return m, nil
	}
	return m, saveSettings(PeoplePath(dir), m)
}

// valid: what SetPerson takes, but for the picture being on this device.
func (p Person) valid() bool {
	return p != (Person{}) && (p.Avatar == "" || blob.Re.MatchString(p.Avatar) && picFileRe.MatchString(p.Avatar)) &&
		len([]rune(p.Display)) <= 40 && (p.Gender == "" || p.Gender == "she" || p.Gender == "he") &&
		(p.Role == "" || roleRe.MatchString(p.Role)) && (p.Had == "" || !slices.ContainsFunc(strings.Split(p.Had, ","), func(r string) bool { return !roleRe.MatchString(r) }))
}
