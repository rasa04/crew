package main

// Pictures people put for a name: the page shows them instead of the drawn
// face. Kept per device, beside its other settings.
// ponytail: not synced; another device shows the drawn face until its own is
// set there, until avatars ride the peer sync.

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
)

var picFileRe = regexp.MustCompile(`\.(png|jpe?g|gif|webp)$`)

func avatarsPath(dir string) string { return filepath.Join(dir, "avatars.json") }

// loadAvatars maps a name to the blob file it shows.
func loadAvatars(dir string) map[string]string {
	m := map[string]string{}
	if b, err := os.ReadFile(avatarsPath(dir)); err == nil {
		json.Unmarshal(b, &m)
	}
	return m
}

// setAvatar shows file for name; an empty file brings the drawn face back.
func setAvatar(dir, name, file string) (map[string]string, error) {
	prefsMu.Lock()
	defer prefsMu.Unlock()
	m := loadAvatars(dir)
	switch {
	case name == "":
		return m, errors.New("whose avatar: a name")
	case file == "":
		delete(m, name)
	case !blobRe.MatchString(file) || !picFileRe.MatchString(file) || !hasBlob(dir, file):
		return m, fmt.Errorf("%q is not a picture uploaded here (png, jpeg, gif, webp)", file)
	default:
		m[name] = file
	}
	b, _ := json.MarshalIndent(m, "", "  ")
	tmp := avatarsPath(dir) + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return m, err
	}
	return m, os.Rename(tmp, avatarsPath(dir))
}
