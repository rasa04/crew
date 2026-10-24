package cli

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rasa04/crew/internal/api"
	"github.com/rasa04/crew/internal/client"
	"github.com/rasa04/crew/internal/flow"
	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/store"
	"github.com/rasa04/crew/internal/store/storetest"
	"github.com/rasa04/crew/internal/watcher"
)

// TestMain lets client.Dial start this binary as the daemon, as it starts crew.
// Times print in UTC: the golden files hold them.
func TestMain(m *testing.M) {
	time.Local = time.UTC
	os.Setenv("CLAUDE_CONFIG_DIR", os.TempDir()+"/crew-test-no-claude") // no Crew plugin of this machine's: no flow
	if len(os.Args) == 2 && os.Args[1] == "serve" {
		if err := Run(os.Args[1:]); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func startTest(t *testing.T) (*api.Daemon, *client.Client) {
	t.Helper()
	return startAs(t, "alice")
}

// startAs starts a daemon of its own person.
func startAs(t *testing.T, owner string) (*api.Daemon, *client.Client) {
	t.Helper()
	// Short path: unix socket paths are capped at 104 bytes on macOS.
	dir, err := os.MkdirTemp("", "vc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("CREW_OWNER", owner)
	t.Setenv("CREW_UI_ADDR", "127.0.0.1:0")
	d, err := api.Start(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Close)
	c, err := client.Dial(dir)
	if err != nil {
		t.Fatal(err)
	}
	return d, c
}

// The commands of the help text, from a human's terminal, against a daemon.
func TestRunCommands(t *testing.T) {
	_, c := startTest(t)
	t.Setenv("CREW_HOME", c.Dir)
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
		err := Run(args)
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
	t.Setenv("CREW_HOME", c.Dir)
	for _, c := range []struct {
		args []string
		env  string
	}{{[]string{"watch", "--as", "nobody"}, ""}, {[]string{"watch"}, "nobody"}} {
		t.Setenv("CREW_AS", c.env)
		done := make(chan error, 1)
		go func() { done <- Run(c.args) }()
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
	if err := Run([]string{"asking"}); err != nil {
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
	storetest.MustPost(t, d.Store, "", "r", "msg", fold.MsgBody{Text: "hi"})
	if _, err := d.Store.JoinLoop("w"); err != nil {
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
		err := jiraCmd(c.Dir, "jira", []string{srv.URL + "/browse/T-7"})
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
		if _, err := fold.SaveRights(c.Dir, r); err != nil {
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

func TestLeaseWaitTakesWhenFree(t *testing.T) {
	_, c := startTest(t)
	for _, n := range []string{"a1", "a2"} {
		if err := c.Post("/api/join", map[string]string{"name": n}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.Write("a1", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take", TTL: 600}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- leaseWait(c, "a2", "r", fold.LeaseBody{Res: "m4", Op: "take", TTL: 600}) }()
	time.Sleep(200 * time.Millisecond)
	if _, err := c.Write("a1", "r", "lease", fold.LeaseBody{Res: "m4", Op: "release"}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("lease --wait did not take the freed lease")
	}
	var st store.RoomState
	if err := c.Get("/api/room?name=r&limit=1", &st); err != nil || len(st.Leases) != 1 || st.Leases[0].Holder != "a2" {
		t.Fatalf("leases %v %+v", err, st.Leases)
	}
}

func TestLeaseWaitOutlivesARestart(t *testing.T) {
	d, c := startTest(t)
	for _, n := range []string{"a1", "a2"} {
		if err := c.Post("/api/join", map[string]string{"name": n}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.Write("a1", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take", TTL: 600}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- leaseWait(c, "a2", "r", fold.LeaseBody{Res: "m4", Op: "take", TTL: 600}) }()
	time.Sleep(200 * time.Millisecond)
	d.Close()
	d2, err := api.Start(d.Dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d2.Close)
	if _, err := c.Write("a1", "r", "lease", fold.LeaseBody{Res: "m4", Op: "release"}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("lease --wait did not take the freed lease")
	}
}

func TestAgentCannotEditPeers(t *testing.T) {
	_, c := startTest(t)
	t.Setenv("CREW_HOME", c.Dir)
	t.Setenv("CLAUDECODE", "1")
	for _, args := range [][]string{{"peer", "allow", strings.Repeat("a", 64)}, {"peer", "invite"}, {"peer", "join", "CREWDEV1.e30"}} {
		if err := Run(args); err == nil || !strings.Contains(err.Error(), "the human's decision") {
			t.Fatalf("an agent shell ran crew %s: %v", strings.Join(args, " "), err)
		}
	}
}

func TestPeerEditRestartsDaemon(t *testing.T) {
	d, c := startTest(t)
	t.Setenv("CREW_HOME", c.Dir)
	gone := make(chan struct{})
	go func() { <-d.Done(); d.Close(); close(gone) }() // what Serve does
	if err := peerCmd(c, c.Dir, []string{"listen", "off"}); err != nil {
		t.Fatal(err)
	}
	<-gone
	defer c.Post("/api/stop", nil, nil)
	if !c.Alive() {
		t.Fatal("a peer edit left the daemon down")
	}
}

func TestWatchUnknownNameFails(t *testing.T) {
	_, c := startTest(t)
	done := make(chan error, 1)
	go func() { done <- watchCmd(c, store.Filter{For: "no-such"}, func(string) {}) }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "no-such") {
			t.Fatalf("err %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("watch of an unknown name listens to nothing")
	}
}

func TestPushOfATaskBranchTakesItsTrackBackAndARelease(t *testing.T) {
	cfg := t.TempDir() // a Crew plugin's flow says what a push takes back
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	plug := filepath.Join(cfg, "ctx")
	os.MkdirAll(filepath.Join(cfg, "plugins"), 0o755)
	os.MkdirAll(plug, 0o755)
	os.WriteFile(filepath.Join(cfg, "plugins", "installed_plugins.json"), []byte(`{"plugins":{"ctx@m":[{"installPath":`+strconv.Quote(plug)+`}]}}`), 0o644)
	os.WriteFile(filepath.Join(plug, flow.File), []byte(`{"track":[{"step":"ai","label":{"ru":"ИИ-аудит"}},{"step":"build","label":{"ru":"сборка"}},{"step":"e2e"}],"clears":["ai","build","e2e"]}`), 0o644)
	d, c := startTest(t)
	for _, n := range []string{"dev", "auditor"} {
		if err := c.Post("/api/join", map[string]string{"name": n}, nil); err != nil {
			t.Fatal(err)
		}
	}
	fold.SaveRights(d.Dir, fold.Rights{Card: map[string][]string{"ai": {"auditor"}}})
	c.Write("", "TT-1", "card", fold.CardBody{Fields: map[string]string{"responsible": "dev", "branch": "feature/TT-1 @ 1a2b", "build": "ok"}})
	c.Write("auditor", "TT-1", "card", fold.CardBody{Fields: map[string]string{"ai": "ok"}})
	c.Write("", "TT-2", "card", fold.CardBody{Fields: map[string]string{"ship": "run в релизе QA-1"}})
	if why := inRelease(c, []string{"feature/TT-1", "TT-2-m4"}); strings.Contains(why, "TT-1") || !strings.Contains(why, "TT-2-m4: TT-2 в отгрузке") {
		t.Fatalf("in release: %q", why)
	}
	if why := inRelease(c, []string{"stand/TT-1-TT-2"}); !strings.Contains(why, "TT-2 в отгрузке") { // a stand branch built from two tickets
		t.Fatalf("a stand branch of a ticket in a release, named second: %q", why)
	}
	annulTrack(c, []string{"TT-1-m4"}) // a stand branch is not the task's own
	if st, _ := c.Room("TT-1", 5); st.Card["ai"] != "ok" {
		t.Fatalf("a stand branch took the track back: %v", st.Card)
	}
	annulTrack(c, []string{"feature/PHP-8-TT-1"}) // not the task's own branch, whichever its keys
	if st, _ := c.Room("TT-1", 5); st.Card["ai"] != "ok" {
		t.Fatalf("another branch took the track back: %v", st.Card)
	}
	c.Write("", "TT-3", "card", fold.CardBody{Fields: map[string]string{"responsible": "dev", "branch": "fix/PHP-8-TT-3", "build": "ok"}})
	if annulTrack(c, []string{"fix/PHP-8-TT-3"}); func() string { st, _ := c.Room("TT-3", 5); return st.Card["build"] }() != "" {
		t.Fatal("the task's own branch, its key named second, kept its build")
	}
	c.Write("", "TT-4", "card", fold.CardBody{Fields: map[string]string{"responsible": "dev", "branch": "ядро feature/TT-5, v3 feature/TT-4", "build": "ok"}})
	if annulTrack(c, []string{"feature/TT-5"}); func() string { st, _ := c.Room("TT-4", 5); return st.Card["build"] }() != "" {
		t.Fatal("a branch named after another ticket, the room's own by its card, kept its build")
	}
	annulTrack(c, []string{"feature/TT-1"})
	st, _ := c.Room("TT-1", 5)
	if st.Card["ai"] != "" || st.Card["build"] != "" || st.Card["branch"] == "" {
		t.Fatalf("after the push: %v", st.Card)
	}
	if last := st.Entries[len(st.Entries)-1]; last.From != "dev" || !strings.Contains(string(last.Body), "ИИ-аудит, сборка сброшены") {
		t.Fatalf("said: %s %s", last.From, last.Body)
	}
}
