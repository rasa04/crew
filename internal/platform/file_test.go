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
