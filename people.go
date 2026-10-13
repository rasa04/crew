package main

// How the page shows a name: a picture in place of its drawn face and a
// display name beside the handle people tag. Kept per device, beside its
// other settings.
// ponytail: not synced; another device shows the handle and the drawn face
// until set there, until people ride the peer sync.

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

type person struct {
	Avatar  string `json:"avatar,omitempty"`  // a blob file
	Display string `json:"display,omitempty"` // shown instead of the handle; @handle still tags
	Gender  string `json:"gender,omitempty"`  // an agent's: "she" or "he", how its face is drawn and how it speaks of itself in Russian
}

var picFileRe = regexp.MustCompile(`\.(png|jpe?g|gif|webp)$`)

func peoplePath(dir string) string { return filepath.Join(dir, "people.json") }

func loadPeople(dir string) map[string]person {
	m := map[string]person{}
	if b, err := os.ReadFile(peoplePath(dir)); err == nil {
		json.Unmarshal(b, &m)
	}
	return m
}

// setPerson changes what avatar, display and gender set; nil leaves it, empty takes it off.
func setPerson(dir, name string, avatar, display, gender *string) (map[string]person, error) {
	prefsMu.Lock()
	defer prefsMu.Unlock()
	m := loadPeople(dir)
	if name == "" {
		return m, errors.New("whose: a name")
	}
	p := m[name]
	if avatar != nil {
		if *avatar != "" && (!blobRe.MatchString(*avatar) || !picFileRe.MatchString(*avatar) || !hasBlob(dir, *avatar)) {
			return m, fmt.Errorf("%q is not a picture uploaded here (png, jpeg, gif, webp)", *avatar)
		}
		p.Avatar = *avatar
	}
	if display != nil {
		p.Display = strings.TrimSpace(*display)
		if len([]rune(p.Display)) > 40 {
			return m, errors.New("a display name of 40 characters at most")
		}
	}
	if gender != nil {
		if *gender != "" && *gender != "she" && *gender != "he" {
			return m, errors.New(`gender: "she" or "he"`)
		}
		p.Gender = *gender
	}
	if p == (person{}) {
		delete(m, name)
	} else {
		m[name] = p
	}
	return m, savePeople(dir, m)
}

// genderOf gives an agent the gender fewer agents here have, the first time
// it joins, so they come out even; it keeps it after.
func genderOf(dir, name string) (string, error) {
	prefsMu.Lock()
	defer prefsMu.Unlock()
	m := loadPeople(dir)
	if g := m[name].Gender; g != "" {
		return g, nil
	}
	n := 0 // she minus he
	for _, p := range m {
		n += map[string]int{"she": 1, "he": -1}[p.Gender]
	}
	p := m[name]
	p.Gender = "she"
	if n > 0 {
		p.Gender = "he"
	}
	m[name] = p
	return p.Gender, savePeople(dir, m)
}

func savePeople(dir string, m map[string]person) error {
	b, _ := json.MarshalIndent(m, "", "  ")
	tmp := peoplePath(dir) + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, peoplePath(dir))
}
