package store

// The files entries name: those not on this device yet, for a round to
// bring, and those nothing names any more (crew gc).

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/rasa04/crew/internal/blob"
	"github.com/rasa04/crew/internal/fold"
)

// MissingFiles: the files entries of the rooms carried name that are not on
// this device, for a round to ask again; those that came meanwhile drop out.
// A dialer asks its peer for them; a listener lists them in its heads answer,
// for the dialer to put. ponytail: asked once a round, and a round lasts while
// the connection holds: a file no peer had then waits for the next one.
func (s *Store) MissingFiles(carried func(room string) bool) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for f := range s.fold.Missing {
		if blob.Has(s.dir, f) {
			delete(s.fold.Missing, f)
		} else if s.named(f, carried) {
			out = append(out, f)
		}
	}
	return out
}

// NamedIn keeps of files those an entry of a carried room names: a name that
// came from a peer is a file name here only then.
func (s *Store) NamedIn(files []string, carried func(room string) bool) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.DeleteFunc(files, func(f string) bool { return !s.named(f, carried) })
}

func (s *Store) named(f string, carried func(room string) bool) bool {
	for id, room := range s.fold.Rooms {
		if _, ok := room.Files[f]; ok && carried(id) {
			return true
		}
	}
	return false
}

// GC finds the blobs nothing names, no line of any room's feed and no
// person's avatar, that are older than a day: a file comes before the entry
// naming it (the page uploads, then sends; a peer sends files first). yes
// deletes them. It reads the files, not the daemon, so it runs either way.
func GC(dir string, yes bool, now time.Time) (n int, size int64, err error) {
	used := map[string]bool{}
	feeds, err := filepath.Glob(filepath.Join(dir, "rooms", "*", "*.jsonl*")) // a damaged one's .bad too
	if err != nil {
		return 0, 0, err
	}
	for _, p := range feeds {
		b, err := os.ReadFile(p)
		if err != nil {
			return 0, 0, err // what it names is unknown: nothing goes
		}
		for line := range bytes.SplitSeq(b, []byte{'\n'}) {
			for _, f := range blob.Of(line) {
				used[f] = true
			}
		}
	}
	// By name in the file, not by its fields: one that does not parse, or set
	// aside as .bad, still keeps its pictures.
	people, _ := os.ReadFile(fold.PeoplePath(dir))
	bad, _ := os.ReadFile(fold.PeoplePath(dir) + ".bad")
	people = append(people, bad...)
	files, err := os.ReadDir(filepath.Join(dir, "blobs"))
	if errors.Is(err, fs.ErrNotExist) {
		return 0, 0, nil
	}
	for _, f := range files {
		info, ierr := f.Info()
		if ierr != nil || !info.Mode().IsRegular() || used[f.Name()] || bytes.Contains(people, []byte(f.Name())) || now.Sub(info.ModTime()) < 24*time.Hour {
			continue
		}
		if yes {
			if err := os.Remove(blob.Path(dir, f.Name())); err != nil {
				return n, size, err
			}
		}
		n, size = n+1, size+info.Size()
	}
	return n, size, err
}

// RoomHasBlob tells whether an entry of the room, from since on, names the file.
func (s *Store) RoomHasBlob(name, file string, since int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	room := s.fold.Room(name)
	if room == nil {
		return false
	}
	at, ok := room.Files[file]
	return ok && at >= since
}

// MarkMissing: a file cut short by a crash, set aside, is to be fetched again.
func (s *Store) MarkMissing(file string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fold.Missing[file] = true
}
