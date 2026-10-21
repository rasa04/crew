package main

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The commands of the help text, from a human's terminal, against a daemon.
func TestRunCommands(t *testing.T) {
	_, c := startTest(t)
	t.Setenv("CREW_HOME", c.dir)
	for _, k := range []string{"CLAUDECODE", "CREW_AGENT", "CREW_AS", "CREW_LOOP", "CREW_ROOM"} {
		t.Setenv(k, "")
	}
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "CODEX_") {
			t.Setenv(k, "")
			os.Unsetenv(k)
		}
	}
	t.Setenv("CODEX_HOME", t.TempDir()) // the human's own Codex setting: not an agent's shell
	out := func(args ...string) (string, error) {
		r, w, _ := os.Pipe()
		stdout := os.Stdout
		os.Stdout = w
		err := run(args)
		os.Stdout = stdout
		w.Close()
		b, _ := io.ReadAll(r)
		return string(b), err
	}
	for _, c := range []struct {
		args []string
		want string // in the output, or in the error
	}{
		{[]string{"send", "r", "hi", "there"}, ": hi there"},
		{[]string{"task", "r", "working", "checklist", "run", "--progress", "3/12"}, ": working 3/12 — checklist run"},
		{[]string{"card", "r", "branch=X-1"}, "card by"},
		{[]string{"card", "r"}, "branch=X-1"},
		{[]string{"lease", "r", "stand", "--ttl", "5m", "--note", "deploy"}, "took stand"},
		{[]string{"release", "r", "stand"}, "released stand"},
		{[]string{"read", "r", "--n", "5"}, "# r"},
		{[]string{"rooms"}, "r "},
		{[]string{"mute", "r"}, "muted r"},
		{[]string{"loop", "r", "x", "--evry", "20s", "--", "echo", "hi"}, "crew loop takes no --evry"},
		{[]string{"lease", "r", "stand", "--for", "2h"}, "crew lease takes no --for"}, // another command's flag: the lease would be 30 min
		{[]string{"ask", "r", "ship?", "--to", "bob", "--file", "a.png"}, "crew ask takes no --file"},
		{[]string{"lease", "r", "stand", "--ttl", "1h", "--ttl", "2h"}, "--ttl given twice"},
		{[]string{"send", "r", "to two", "--to", "nobody", "--to", "alice"}, `unknown recipient "nobody"`}, // a list flag twice is one list
		{[]string{"task"}, "task needs 2 argument(s)"},
		{[]string{"nope"}, `unknown command "nope"`},
	} {
		got, err := out(c.args...)
		if err != nil {
			got += err.Error()
		}
		if !strings.Contains(got, c.want) {
			t.Errorf("crew %s: %q, want %q in it", strings.Join(c.args, " "), got, c.want)
		}
	}
}

// Only a host that cannot be dialed is offline; one that answers wrongly is an error to report.
func TestFetchOfflineOnlyWhenTheDialFails(t *testing.T) {
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := l.Addr().String()
	l.Close()
	req, _ := http.NewRequest(http.MethodGet, "http://"+addr+"/x", nil)
	if _, err := fetch(req, &struct{}{}, nil); err == nil || !offlineRe.MatchString(err.Error()) {
		t.Fatalf("a refused dial: %v", err)
	}
	srv := httptest.NewTLSServer(http.NotFoundHandler()) // a certificate this client does not trust
	defer srv.Close()
	req, _ = http.NewRequest(http.MethodGet, srv.URL, nil)
	if _, err := fetch(req, &struct{}{}, nil); err == nil || offlineRe.MatchString(err.Error()) {
		t.Fatalf("a TLS failure taken for no connection: %v", err)
	}
}

// crew watch --as names whom it listens for, as --as does for every other
// command: ignored, the watch printed every event of every room.
func TestWatchAsIsWhomItListensFor(t *testing.T) {
	_, c := startTest(t)
	t.Setenv("CREW_HOME", c.dir)
	for _, c := range []struct {
		args []string
		env  string
	}{{[]string{"watch", "--as", "nobody"}, ""}, {[]string{"watch"}, "nobody"}} {
		t.Setenv("CREW_AS", c.env)
		done := make(chan error, 1)
		go func() { done <- run(c.args) }()
		select {
		case err := <-done:
			if err == nil || !strings.Contains(err.Error(), "nobody") {
				t.Fatalf("%v CREW_AS=%s: %v", c.args, c.env, err)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("%v CREW_AS=%s listened to everything", c.args, c.env)
		}
	}
}

// A permission prompt's hook (crew asking) neither starts the daemon nor
// waits for a managed one to come back: the prompt would wait with it.
func TestAskingHookDoesNotWaitForTheDaemon(t *testing.T) {
	dir, _ := os.MkdirTemp("", "va")
	defer os.RemoveAll(dir)
	t.Setenv("CREW_HOME", dir)
	os.WriteFile(filepath.Join(dir, "managed"), []byte("test"), 0o600)
	in, _ := os.CreateTemp(dir, "in")
	in.WriteString(`{"transcript_path":"/x/s.jsonl","tool_name":"Bash","tool_input":{"command":"ls"}}`)
	in.Seek(0, 0)
	stdin := os.Stdin
	os.Stdin = in
	defer func() { os.Stdin = stdin }()
	t0 := time.Now()
	if err := run([]string{"asking"}); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(t0); d > time.Second {
		t.Fatalf("the hook waited %s for a daemon that is down", d)
	}
}

func TestSaidKeepsLines(t *testing.T) {
	if got := said([]string{"план ⏎ 1. ядро ⏎ 2. v3", "и⏎всё"}); got != "план\n1. ядро\n2. v3 и\nвсё" {
		t.Fatalf("%q", got)
	}
}
