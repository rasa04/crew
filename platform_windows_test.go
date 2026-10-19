package main

import (
	"os"
	"path/filepath"
	"testing"
)

// A batch file takes no event text: cmd.exe would run a quote, & or % in it.
func TestBatchFileIsTold(t *testing.T) {
	q := filepath.Join(t.TempDir(), "q.cmd")
	if err := os.WriteFile(q, []byte("@echo %*\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !batchFile(q) || batchFile(os.Args[0]) {
		t.Fatalf("q.cmd: %v, the test's .exe: %v", batchFile(q), batchFile(os.Args[0]))
	}
}
