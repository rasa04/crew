package platform

import (
	"os"
	"path/filepath"
	"testing"
)

// A settings file that holds null reads as no file: unmarshalled, it left a map nil, and the first write into it was a
// panic of the daemon.
func TestLoadJSONTakesNullForNoFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "settings.json")
	os.WriteFile(p, []byte(" null\n"), 0o600)
	m := map[string]int{}
	if err := LoadJSON(p, &m); err != nil || m == nil {
		t.Fatalf("%v, a map of nil: %v", err, m == nil)
	}
}

// ReadJSON tells a file that is there and cannot be read from one that is not: taken for empty, what it holds was
// written over by the next save.
func TestReadJSONRefusesWhatItCannotRead(t *testing.T) {
	var m map[string]int
	if err := ReadJSON(t.TempDir(), &m); err == nil { // a folder stands for it: there, and not to be read
		t.Error("a file that cannot be read is taken for an empty one")
	}
	if err := ReadJSON(filepath.Join(t.TempDir(), "none.json"), &m); err != nil {
		t.Errorf("a missing file: %v", err)
	}
}
