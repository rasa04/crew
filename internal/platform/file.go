package platform

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// ErrLocked: another process holds the lock.
var ErrLocked = errors.New("locked")

// What broke with nobody there to be told: once each, till the daemon takes it on (Alarms).
var alarms struct {
	sync.Mutex
	said map[string]bool
	left []string
}

// Alarm logs what broke, and keeps it for the daemon to tell: nobody reads a log.
func Alarm(format string, args ...any) {
	text := fmt.Sprintf(format, args...)
	alarms.Lock()
	defer alarms.Unlock()
	if alarms.said[text] {
		return
	}
	if alarms.said == nil {
		alarms.said = map[string]bool{}
	}
	alarms.said[text] = true
	alarms.left = append(alarms.left, text)
	log.Print(text)
}

// Alarms: those not taken yet.
func Alarms() []string {
	alarms.Lock()
	defer alarms.Unlock()
	left := alarms.left
	alarms.left = nil
	return left
}

// Untold keeps for later the alarms nobody was there to hear.
func Untold(a []string) {
	alarms.Lock()
	defer alarms.Unlock()
	alarms.left = append(a, alarms.left...)
}

// LoadJSON reads a settings file into v; a missing one, or one that is null,
// leaves v as it was: null made a map no one could write into.
// One that does not parse goes aside to .bad, an Alarm: the next save must not
// write over what it held unseen.
func LoadJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err == nil && string(bytes.TrimSpace(b)) != "null" {
		if err = json.Unmarshal(b, v); err != nil {
			Alarm("%s does not parse, moved to .bad, begun anew without it: %v", path, err)
			os.Rename(path, path+".bad")
		}
	}
	return err
}

// ReadJSON is LoadJSON for what is shown to be changed, and saved over: a missing file reads as an empty one, one that
// does not parse went aside. One that is there and cannot be read (no file handles left, held by another program on
// Windows) is an error: taken for empty, what it holds would be lost with the next save.
func ReadJSON(path string, v any) error {
	err := LoadJSON(path, v)
	if errors.As(err, new(*fs.PathError)) && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// SaveJSON writes a settings file whole or not at all.
func SaveJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return WriteFile(path, b)
}

// Sync makes what was written to f durable, the drive's own flush included (F_FULLFSYNC on macOS, 5-20 ms). Under
// go test it is Flush: a test's files outlive its process, not the machine, and that flush was most of the tests' time.
func Sync(f *os.File) error {
	if testing.Testing() {
		return Flush(f)
	}
	return f.Sync()
}

// WriteFile writes through a temp file of its own, synced before the rename:
// a crash leaves the old file whole, a power loss no empty one, and two
// writers of one file never share a temp.
func WriteFile(path string, b []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err == nil {
		err = Sync(f)
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = Replace(f.Name(), path)
	}
	if err != nil {
		os.Remove(f.Name())
	}
	return err
}
