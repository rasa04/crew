package platform

import (
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"testing"
)

// ErrLocked: another process holds the lock.
var ErrLocked = errors.New("locked")

// LoadJSON reads a settings file into v; a missing one leaves v as it was.
// One that does not parse goes aside to .bad, said in the log: the next save
// must not write over what it held unseen.
func LoadJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err == nil {
		if err = json.Unmarshal(b, v); err != nil {
			log.Printf("%s does not parse, moved to .bad: %v", path, err)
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
