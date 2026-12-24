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

// A write that failed leaves no temp file behind: on a full disk every save would add one more.
func TestWriteFileThatFailsLeavesNoTemp(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "settings.json")
	os.MkdirAll(filepath.Join(p, "in"), 0o700) // a folder that is not empty stands where the file goes: nothing replaces it
	if err := WriteFile(p, []byte("{}")); err == nil {
		t.Fatal("written over a folder")
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "*.tmp")); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
}
