package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/store/storetest"
	"github.com/rasa04/crew/internal/watcher"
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

// A watcher's card refusal is said once; marked again after a fix, the same
// refusal later is news again.
func TestCardRefusalSaidAgainAfterAFix(t *testing.T) {
	d, c := startTest(t)
	storetest.MustPost(t, d.store, "", "r", "msg", fold.MsgBody{Text: "hi"})
	if _, err := d.store.JoinLoop("w"); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{"JIRA_EMAIL": "me@x", "JIRA_TOKEN": "tok", "CREW_ROOM": "r", "CREW_AS": "w", "CREW_LOOP": "w", "CREW_ASKED": ""} {
		t.Setenv(k, v)
	}
	status := "К выполнению"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/_edge/tenant_info":
			w.Write([]byte(`{"cloudId":"c1"}`))
		case "/c1/3/issue/T-7":
			w.Write([]byte(`{"key":"T-7","fields":{"status":{"name":"` + status + `","statusCategory":{"key":"new"}},"assignee":{"accountId":"me"},"issuelinks":[]}}`))
		case "/c1/2/issue/T-7/comment":
			w.Write([]byte(`{"comments":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	api := watcher.JiraAPI
	watcher.JiraAPI = func(cloud string) string { return srv.URL + "/" + cloud + "/" }
	defer func() { watcher.JiraAPI = api }()
	look := func() string {
		t.Helper()
		r, w, _ := os.Pipe()
		stdout := os.Stdout
		os.Stdout = w
		err := jiraCmd(c.dir, "jira", []string{srv.URL + "/browse/T-7"})
		os.Stdout = stdout
		w.Close()
		b, _ := io.ReadAll(r)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	refuse := func(on bool) {
		t.Helper()
		r := fold.Rights{}
		if on {
			r.Card = map[string][]string{"todo": {"nobody"}}
		}
		if err := fold.SaveRights(c.dir, r); err != nil {
			t.Fatal(err)
		}
	}
	const refused = "Карточка не обновилась: setting the card's todo is nobody's"
	refuse(true)
	if got := look(); !strings.Contains(got, refused) {
		t.Fatalf("the refusal unsaid: %q", got)
	}
	if got := look(); strings.Contains(got, refused) {
		t.Fatalf("the refusal said twice: %q", got)
	}
	refuse(false)
	if got := look(); strings.Contains(got, refused) {
		t.Fatalf("marked, yet refused: %q", got)
	}
	refuse(true)
	status = "Открыт" // the card's todo changes, and is refused as before
	if got := look(); !strings.Contains(got, refused) {
		t.Fatalf("the same refusal after a fix went unsaid: %q", got)
	}
}

func TestTaskMRsFromArgsDeduped(t *testing.T) {
	t.Setenv("CREW_ROOM", "")
	got, _ := taskMRs(t.TempDir(), []string{"https://g/x/-/merge_requests/1/diffs", "https://g/x/-/merge_requests/1", "[!2](https://g/y/-/merge_requests/2) влит"})
	if strings.Join(got, " ") != "https://g/x/-/merge_requests/1 https://g/y/-/merge_requests/2" {
		t.Fatalf("%q", got)
	}
}

func TestOwnBranchIsTheCardsBranchAlone(t *testing.T) {
	for field, want := range map[string]bool{
		"feature/SETTINGS-274 @ ea14afb2dca (без кеша)":           true,
		"feature/SETTINGS-274":                                    true,
		"стек: feature/SETTINGS-273 → master; SETTINGS-274 → 273": false,
		"SETTINGS-274-m4 @ b6ec5936ff3":                           false,
		"":                                                        false,
	} {
		if got := ownBranch(field, "feature/SETTINGS-274"); got != want {
			t.Errorf("%q: %v", field, got)
		}
	}
}
