// Package golden is what the behaviour locks of every package share: the
// files under the module's testdata/golden a test's output must match, and
// testdata/fixture, a data directory the build before the move to packages
// wrote (made-up people, a clock inside a synctest bubble). go test -update
// rewrites the golden files: only for a change meant to show there.
package golden

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

var update = flag.Bool("update", false, "rewrite testdata/golden")

// Dir: the module's testdata, whichever package's test asks.
var Dir = func() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..", "testdata")
}()

// Now: the bubble's clock as the golden files saw the fixture, after all it
// holds.
var Now = time.Date(2000, 1, 1, 6, 0, 0, 0, time.UTC)

// Rooms: the fixture's rooms, as the golden files list them.
var Rooms = []string{"TASK-1", "dans", "e2e", "joint", "main4", "noisy", "old"}

// Check: got is the golden file name, line for line.
func Check(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join(Dir, "golden", name)
	if *update {
		os.MkdirAll(filepath.Dir(path), 0o700)
		if err := os.WriteFile(path, []byte(got), 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		g, w := strings.Split(got, "\n"), strings.Split(string(want), "\n")
		for i := range max(len(g), len(w)) {
			if i >= len(g) || i >= len(w) || g[i] != w[i] {
				t.Fatalf("%s differs at line %d:\n got: %.400s\nwant: %.400s", path, i+1, at(g, i), at(w, i))
			}
		}
	}
}

func at(lines []string, i int) string {
	if i < len(lines) {
		return lines[i]
	}
	return "(end)"
}

// CopyFixture puts a copy of the fixture in dir, to open and change.
func CopyFixture(t testing.TB, dir string) {
	t.Helper()
	if err := os.CopyFS(dir, os.DirFS(filepath.Join(Dir, "fixture"))); err != nil {
		t.Fatal(err)
	}
}

// JSONLine: v in one line of JSON.
func JSONLine(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "error: " + err.Error()
	}
	return string(b)
}

// RoundTrip reads the fixture's settings file name into v and writes it
// again: it comes out as it was, no field renamed, dropped or added.
func RoundTrip(t *testing.T, name string, v any) {
	t.Helper()
	want, err := os.ReadFile(filepath.Join(Dir, "fixture", name))
	if err != nil {
		t.Fatal(err)
	}
	d := json.NewDecoder(bytes.NewReader(want))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	if got, _ := json.MarshalIndent(v, "", "  "); !bytes.Equal(got, want) {
		t.Errorf("%s written again:\n%s\nwant:\n%s", name, got, want)
	}
}
