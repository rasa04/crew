package fold

// How the page shows a name: a picture in place of its drawn face, a display
// name in place of the handle people tag, and an agent's gender and role.
// Kept per device, beside its other settings.
// ponytail: not synced; another device shows the handle and the drawn face
// until set there, until people ride the peer sync.

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/rasa04/crew/internal/blob"
	"github.com/rasa04/crew/internal/platform"
)

type Person struct {
	Avatar  string `json:"avatar,omitempty"`  // a blob file
	Display string `json:"display,omitempty"` // shown instead of the handle; @handle still tags
	Gender  string `json:"gender,omitempty"`  // an agent's: "she" or "he", how its face is drawn and how it speaks of itself in Russian
	Role    string `json:"role,omitempty"`    // an agent's specialization, the kind of agent it runs as (tester, builder…)
}

var (
	picFileRe = regexp.MustCompile(`\.(png|jpe?g|gif|webp)$`)
	roleRe    = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
)

func PeoplePath(dir string) string { return filepath.Join(dir, "people.json") }

func LoadPeople(dir string) map[string]Person {
	m := map[string]Person{}
	platform.LoadJSON(PeoplePath(dir), &m)
	return m
}

var peopleMu sync.Mutex // the page, the terminal and an agent's join can save at once

// EditPeople changes people.json by f, one change at a time: the file as
// it is goes in, and goes back unless f fails.
func EditPeople(dir string, f func(map[string]Person) error) (map[string]Person, error) {
	peopleMu.Lock()
	defer peopleMu.Unlock()
	m := LoadPeople(dir)
	if err := f(m); err != nil {
		return m, err
	}
	return m, platform.SaveJSON(PeoplePath(dir), m)
}

// SetPerson changes what avatar, display, gender and role set; nil leaves it, empty takes it off.
func SetPerson(dir, name string, avatar, display, gender, role *string) (map[string]Person, error) {
	peopleMu.Lock()
	defer peopleMu.Unlock()
	m := LoadPeople(dir)
	if name == "" {
		return m, errors.New("whose: a name")
	}
	p := m[name]
	if avatar != nil {
		if *avatar != "" && (!blob.Re.MatchString(*avatar) || !picFileRe.MatchString(*avatar) || !blob.Has(dir, *avatar)) {
			return m, fmt.Errorf("%q is not a picture uploaded here (png, jpeg, gif, webp)", *avatar)
		}
		p.Avatar = *avatar
	}
	if display != nil {
		p.Display = strings.TrimSpace(*display)
		if len([]rune(p.Display)) > 40 {
			return m, errors.New("a display name of 40 characters at most")
		}
		for k, o := range m { // the page shows display names alone: two alike pass for one
			if k != name && p.Display != "" && (strings.EqualFold(o.Display, p.Display) || strings.EqualFold(k, p.Display)) {
				return m, fmt.Errorf("%q is shown for %s already", p.Display, k)
			}
		}
	}
	if gender != nil {
		if *gender != "" && *gender != "she" && *gender != "he" {
			return m, errors.New(`gender: "she" or "he"`)
		}
		p.Gender = *gender
	}
	if role != nil {
		if *role != "" && !roleRe.MatchString(*role) {
			return m, errors.New("role: a word in lower case, like tester")
		}
		p.Role = *role
	}
	if p == (Person{}) {
		delete(m, name)
	} else {
		m[name] = p
	}
	return m, platform.SaveJSON(PeoplePath(dir), m)
}
