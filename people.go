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

// setPerson changes what avatar and display set; nil leaves it, empty takes it off.
func setPerson(dir, name string, avatar, display *string) (map[string]person, error) {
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
	if p == (person{}) {
		delete(m, name)
	} else {
		m[name] = p
	}
	b, _ := json.MarshalIndent(m, "", "  ")
	tmp := peoplePath(dir) + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return m, err
	}
	return m, os.Rename(tmp, peoplePath(dir))
}
