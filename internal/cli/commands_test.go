package cli

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rasa04/crew/internal/client"
	"github.com/rasa04/crew/internal/flow"
	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/loop"
	"github.com/rasa04/crew/internal/store/storetest"
)

// humanShell: the environment of the human's own terminal against c's daemon, whatever shell the tests run in.
func humanShell(t *testing.T, c *client.Client) {
	t.Helper()
	t.Setenv("CREW_HOME", c.Dir)
	humanEnv(t)
}

func humanEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{"CLAUDECODE", "CREW_AGENT", "CREW_AS", "CREW_LOOP", "CREW_ROOM"} {
		t.Setenv(k, "")
	}
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "CODEX_") {
			t.Setenv(k, "")
			os.Unsetenv(k)
		}
	}
}

// run gives a command's output, its error's words after it.
func run(t *testing.T, args ...string) string {
	t.Helper()
	got, err := stdout(t, func() error { return Run(args) })
	if err != nil {
		got += "error: " + err.Error()
	}
	return got
}

// expect runs a command and fails unless its output, or its error, says want.
func expect(t *testing.T, want string, args ...string) string {
	t.Helper()
	got := run(t, args...)
	if !strings.Contains(got, want) {
		t.Fatalf("crew %s: %q, want %q in it", strings.Join(args, " "), got, want)
	}
	return got
}

var shortID = regexp.MustCompile(`#([0-9a-f]{8})`)

// An agent's life from the human's terminal: named, joined, marked at work, written to, removed.
func TestAgentCommands(t *testing.T) {
	d, c := startTest(t)
	humanShell(t, c)
	expect(t, "crew — a chat", "help")
	expect(t, "crew ", "version")
	expect(t, `unknown command "jion"`, "jion", "eva", "--as", "x") // a typo names itself, whatever its flags

	name := strings.Fields(expect(t, "\t", "name"))[0] // handle, a tab, the name people see
	if d.Store.Known(name) {
		t.Fatalf("crew name joined %s: it only names", name)
	}
	if pub := strings.Fields(expect(t, "eva ", "join", "eva")); len(pub) < 2 || pub[1] != d.Store.PubOf("eva") {
		t.Fatalf("join printed %q, not eva's key", pub)
	}
	expect(t, "join needs 1 argument(s)", "join")

	expect(t, "", "busy", "eva", "--for", "1m", "--tokens", "5000", "--window", "200000")
	var busy struct {
		Busy map[string]any
		Ctx  map[string]struct{ Tokens, Window int64 }
	}
	if err := c.Get("/api/busy", &busy); err != nil || busy.Busy["eva"] == nil || busy.Ctx["eva"].Tokens != 5000 || busy.Ctx["eva"].Window != 200000 {
		t.Fatalf("busy %+v %v", busy, err)
	}
	expect(t, "", "busy", "eva", "--off")
	var after struct{ Busy map[string]any } // a new one: decoding into the old keeps its keys
	if c.Get("/api/busy", &after); after.Busy["eva"] != nil {
		t.Fatalf("still busy after --off: %+v", after.Busy)
	}
	expect(t, "not an agent of this device", "busy", "nobody")
	expect(t, "--for soon: a time with its unit", "busy", "eva", "--for", "soon")
	expect(t, "--ttl 5: a time with its unit", "lease", "r", "--ttl", "5")

	id := shortID.FindStringSubmatch(expect(t, "ship?", "ask", "r", "ship?", "--to", "eva", "--options", "yes,no"))
	if id == nil {
		id = shortID.FindStringSubmatch(run(t, "read", "r"))
	}
	if id == nil {
		t.Fatal("no question id in what ask or read printed")
	}
	expect(t, "yes", "answer", id[1], "yes", "--as", "eva")
	expect(t, "answer needs 2 argument(s)", "answer", id[1])

	for _, none := range []string{"", " , "} { // a script's variable that is not set: done to nobody is not done
		expect(t, "name the agents to leave", "leave", none)
		expect(t, "name the agents to remove", "remove", none)
	}
	expect(t, "eva removed", "remove", "eva")
	expect(t, "was removed from Crew", "send", "r", "@eva are you there")
	expect(t, "no agent of this device to remove", "remove", "alice")
	expect(t, "the orchestrator is not removed", "remove", "orchestrator")
	t.Setenv("CREW_AGENT", "1")
	expect(t, "the human's or the orchestrator's", "remove", "eva")
}

// A command that writes as the human is refused in an agent's shell that names nobody, each of them: what it wrote
// would read as the human's word. Reading a card is anyone's.
func TestAnAgentsShellWritesAsNoHuman(t *testing.T) {
	_, c := startTest(t)
	humanShell(t, c)
	expect(t, "hi", "send", "r", "hi")
	t.Setenv("CREW_AGENT", "1")
	for _, args := range [][]string{
		{"send", "r", "x"}, {"ask", "r", "x"}, {"answer", "00000000", "x"}, {"card", "r", "mr=1"}, {"task", "r", "x"},
		{"lease", "stand"}, {"release", "stand"}, {"mute", "r"}, {"unmute", "r"}, {"archive", "r"}, {"unarchive", "r"},
		{"room", "new", "a room"}, {"pin", "r", "00000000"}, {"unpin", "r", "00000000"}, {"loop", "r", "ci", "--", "true"},
	} {
		expect(t, "pass --as", args...)
	}
	if got := run(t, "card", "r"); strings.Contains(got, "error:") {
		t.Fatalf("an agent's shell reads no card: %q", got)
	}
	t.Setenv("CREW_AGENT", "")
	t.Setenv("CODEX_SANDBOX", "seatbelt") // a Codex shell says it is one by variables of its own alone
	expect(t, "pass --as", "send", "r", "x")
}

// A word more than a command takes is refused, not dropped: a name of two words without quotes would do the first
// word's work and say nothing of the second.
func TestAWordTooManyIsRefused(t *testing.T) {
	_, c := startTest(t) // the refusal comes before a daemon is dialed; one that fails here must not start its own
	humanShell(t, c)
	for line, most := range map[string]string{
		"join a b": "1", "leave a b": "1", "remove a b": "1", "read a b": "1", "busy a b": "1", "name a b": "1", "context a b": "1", "tree a b": "1",
		"mute a b": "1", "unmute a b": "1", "archive a b": "1", "unarchive a b": "1",
		"lease a b c": "2", "release a b c": "2", "pin a b c": "2", "unpin a b c": "2", "share a b c": "2", "loop a b c": "2", "peer a b c d": "3",
		"rooms a": "0", "loops a": "0", "leases a": "0", "shares a": "0", "on a": "0", "gc a": "0", "ui a": "0", "password a": "0",
		"rights a": "0", "rules a": "0", "scheme a": "0",
	} {
		args := strings.Fields(line)
		if err := Run(args); err == nil || !strings.Contains(err.Error(), "crew "+args[0]+" takes "+most+" argument(s) at most") {
			t.Errorf("crew %s: %v", line, err)
		}
	}
}

// The password other devices sign in to the page by: the human types it twice the same in a terminal of their own.
// An agent's shell sets none: every session of the page would end, and the agent would hold the way in.
func TestPasswordIsTheHumans(t *testing.T) {
	_, c := startTest(t)
	humanShell(t, c)
	typed := func(lines string) {
		t.Helper()
		in, err := os.CreateTemp(t.TempDir(), "in")
		if err != nil {
			t.Fatal(err)
		}
		in.WriteString(lines)
		in.Seek(0, 0)
		stdin := os.Stdin
		os.Stdin = in
		t.Cleanup(func() { os.Stdin = stdin; in.Close() })
	}
	user := func() string {
		t.Helper()
		var acct struct{ User string }
		if err := c.Get("/api/account", &acct); err != nil {
			t.Fatal(err)
		}
		return acct.User
	}
	typed("rasa\na word long enough\nanother word\n")
	expect(t, "the two passwords differ", "password")
	if got := user(); got != "" {
		t.Fatalf("two passwords that differ set the account of %q", got)
	}
	typed("rasa\na word long enough\na word long enough\n")
	expect(t, "set: sign in as rasa", "password")
	t.Setenv("CREW_AGENT", "1")
	typed("eve\nan agent's own word\nan agent's own word\n")
	expect(t, "the password to Crew is the human's", "password")
	if got := user(); got != "rasa" {
		t.Fatalf("an agent's shell set the account: it is %q's now", got)
	}
}

// A room's commands past the first test's: a room by its title, pins, putting away, the tree.
func TestRoomCommands(t *testing.T) {
	d, c := startTest(t)
	humanShell(t, c)
	room := strings.TrimSpace(expect(t, "", "room", "new", "Release", "notes"))
	if !regexp.MustCompile(`^[0-9a-f]{12}$`).MatchString(room) {
		t.Fatalf("room new printed %q, not a room's id", room)
	}
	if got := d.Store.Card(room, "topic"); got != "Release notes" {
		t.Fatalf("the room's title is %q", got)
	}
	expect(t, "topic=Release notes", "card", "Release notes") // found by its title too
	expect(t, "tasks 0 — Release notes", "rooms")             // its id alone says nothing
	expect(t, "needs one", "room", "new", " ")                // it opened a room without a title
	expect(t, "usage: crew room new TITLE", "room", "old", "x")
	expect(t, "at most 64 characters", "room", "new", strings.Repeat("я", 65))

	id := shortID.FindStringSubmatch(expect(t, "keep this", "send", room, "keep this"))
	if id == nil {
		t.Fatal("send printed no id")
	}
	expect(t, "pinned #"+id[1]+" in "+room, "pin", room, id[1])
	if st, err := d.Store.RoomState(room, 10); err != nil || len(st.Pinned) != 1 || st.Pinned[0].Text != "keep this" {
		t.Fatalf("pinned %+v %v", st, err)
	}
	expect(t, "unpinned #"+id[1], "unpin", room, "#"+id[1])
	if st, _ := d.Store.RoomState(room, 10); len(st.Pinned) != 0 {
		t.Fatalf("still pinned: %+v", st.Pinned)
	}
	expect(t, "pin needs 2 argument(s)", "pin", room)

	expect(t, "keep this", "read", room, "--thread", id[1])
	expect(t, room, "tree")
	expect(t, "archived "+room, "archive", room)
	if rs := d.Store.Rooms(); len(rs) != 1 || !rs[0].Archived {
		t.Fatalf("not put away: %+v", rs)
	}
	// Put away, it is counted in the list, not named: a year's names came with every call. Named when asked.
	if got := expect(t, "archived: 1, crew rooms --archived lists them", "rooms"); strings.Contains(got, room) {
		t.Fatalf("crew rooms names a room put away: %q", got)
	}
	expect(t, "tasks 0 — Release notes", "rooms", "--archived")
	expect(t, "unarchived "+room, "unarchive", room)
	expect(t, "muted "+room, "mute", room)
	expect(t, "unmuted "+room, "unmute", room)
	if rs := d.Store.Rooms(); rs[0].Archived || rs[0].Muted {
		t.Fatalf("still away or muted: %+v", rs[0])
	}
}

// Loops and links from the human's terminal, and what an agent's shell is refused.
func TestLoopAndShareCommands(t *testing.T) {
	t.Setenv("CREW_SHARE_ADDR", "127.0.0.1:0")
	_, c := startTest(t)
	humanShell(t, c)
	expect(t, ": hi", "send", "r", "hi")
	expect(t, "eva ", "join", "eva")

	expect(t, "loop tick in r → eva, ", "loop", "r", "tick", "--every", "1h", "--max", "2h", "--to", "eva", "--", "echo", "hi")
	expect(t, "tick in r → eva, ", "loops")
	expect(t, "loop tick now runs ", "loop", "tick", "--", "echo", "other")
	expect(t, "echo other", "loops") // its command, before its first report
	// Its new command is looked up by this shell's PATH too: the daemon has its own.
	expect(t, "executable file not found", "loop", "tick", "--", "no-such-command-of-crew")
	expect(t, "usage: crew loop ROOM NAME", "loop", "r")
	expect(t, "usage: crew loop ROOM NAME", "loop", "tick", "--every", "1m", "--", "echo", "third") // a new command takes no new pace: said, not dropped
	expect(t, "echo other", "loops")
	expect(t, "--every soon: a time with its unit", "loop", "r", "bad", "--every", "soon", "--", "echo", "hi")
	expect(t, "executable file not found", "loop", "r", "bad", "--", "no-such-command-of-crew")
	expect(t, "a line of shell goes as: -- sh -c", "loop", "r", "bad", "--", "echo hi | cat") // one word of a whole line
	expect(t, "stopped tick", "loop", "stop", "tick")
	expect(t, "error: ", "loop", "stop", "tick") // gone: nothing to stop
	// With no --to, whoever started it hears it.
	expect(t, "loop mine in r → eva, ", "loop", "r", "mine", "--as", "eva", "--", "echo", "hi")
	expect(t, "stopped mine", "loop", "stop", "mine")

	link := expect(t, "read-only link to r until ", "share", "r", "--hours", "1")
	if !strings.Contains(link, "http://") {
		t.Fatalf("share printed no address: %q", link)
	}
	expect(t, "r until ", "shares")
	if err := c.Post("/api/share", map[string]any{"room": "r", "invite": true}, nil); err != nil { // as the page makes one
		t.Fatal(err)
	}
	expect(t, ", an invite", "shares")
	expect(t, "revoked 1 link(s) and 1 invite(s) to r", "share", "stop", "r")
	if got := run(t, "shares"); got != "" {
		t.Fatalf("a revoked link is still listed: %q", got)
	}
	expect(t, "share needs 1 argument(s)", "share")
	expect(t, "--hours 2h: a number of hours", "share", "r", "--hours", "2h") // it gave a link for eight
	expect(t, "--hours -1: a number of hours", "share", "r", "--hours", "-1")
	if got := run(t, "shares"); got != "" {
		t.Fatalf("a refused link is live: %q", got)
	}

	expect(t, "0 files, 0.0 MB", "gc")
	expect(t, "deleted 0 files", "gc", "--yes")

	t.Setenv("CREW_AGENT", "1")
	expect(t, "sharing a room is the human's decision", "share", "r")
	expect(t, "deleting files is the human's decision", "gc", "--yes")
	expect(t, "pass --as", "send", "r", "as whom?")
}

// plugin installs a Crew plugin for the daemon the test starts next: a role with a start of its own, a setting,
// a track, a pipeline room, a connection and a rules file.
func plugin(t *testing.T) string {
	t.Helper()
	cfg := t.TempDir()
	dir := filepath.Join(cfg, "cache", "ctx")
	for _, d := range []string{filepath.Join(cfg, "plugins"), filepath.Join(dir, ".claude-plugin"), filepath.Join(dir, "agents")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for p, body := range map[string]string{
		filepath.Join(cfg, "plugins", "installed_plugins.json"): `{"plugins":{"ctx@m":[{"installPath":"` + dir + `"}]}}`,
		filepath.Join(dir, ".claude-plugin", "plugin.json"):     `{"name":"ctx","version":"1.2.3"}`,
		filepath.Join(dir, "agents", "crew-agent-tester.md"):    "---\nname: crew-agent-tester\nmodel: sonnet\neffort: high\nautoCompactWindow: 300000\n---\n",
		filepath.Join(dir, flow.File): `{"settings":[{"key":"testers","role":"tester","fields":[{"key":"login","env":"E2E_LOGIN"},{"key":"password","env":"E2E_PASSWORD","secret":true}]}],
			"track":[{"step":"ai"},{"step":"e2e"}],"card":[{"field":"stand"}],"pipeline":[{"room":"e2e","step":"e2e","topic":"E2E runs","responsible":"tester"}],
			"connections":[{"name":"Jira","secrets":[{"env":"CREW_TEST_NO_SUCH_TOKEN","file":".crew-test-no-such-token"}]}],"agent":["rules/track.md"]}`,
	} {
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	return dir
}

// What a Crew plugin brings, as the commands show it: its pipeline room, its rules, its settings and connections.
func TestPluginCommands(t *testing.T) {
	dir := plugin(t)
	d, c := startTest(t)
	humanShell(t, c)
	if got := d.Store.Card("e2e", "step") + " " + d.Store.Card("e2e", "responsible") + " " + d.Store.Card("e2e", "topic"); got != "e2e tester E2E runs" {
		t.Fatalf("the pipeline room's card: %q", got)
	}
	expect(t, "card by", "card", "T-1", "ai=run", "stand=main4", "a=1", "b=2", "c=3", "d=4", "e=5") // the plugin's step and field, and five of the room's own
	expect(t, "error: ", "card", "T-1", "f=6")                                                      // a sixth is refused: stand is not counted among them
	if rs := d.Store.Rooms(); len(rs) == 0 || rs[0].Name != "T-1" || rs[0].Track["ai"] != "run" || rs[0].Moved == 0 {
		t.Fatalf("the plugin's track on the room: %+v", rs)
	}
	expect(t, filepath.Join(dir, "rules", "track.md"), "rules")

	expect(t, "ctx\ttesters\ttester", "setting")
	expect(t, "no plugin has the setting nope", "setting", "nope")
	expect(t, "", "setting", "testers", "tester", "login=bob", "password=s3cret")
	if got := run(t, "setting", "testers"); got != "tester\tlogin=bob password=set\n" { // a secret only whether it is set
		t.Fatalf("setting testers: %q", got)
	}
	if got := run(t, "setting", "testers", "tester"); got != "login=bob password=set\n" {
		t.Fatalf("setting testers tester: %q", got)
	}
	env := expect(t, "E2E_LOGIN=", "setting", "testers", "tester", "--env")
	if !strings.Contains(env, "bob") || !strings.Contains(env, "E2E_PASSWORD=") || !strings.Contains(env, "s3cret") {
		t.Fatalf("--env: %q", env)
	}
	expect(t, "error: ", "setting", "testers", "tester", "token=x") // no such field
	var seen map[string]map[string]map[string]string
	if err := c.Get("/api/settings", &seen); err != nil || seen["testers"]["tester"]["password"] != "s3cret" { // the socket reads them whole: an agent's command needs the secret
		t.Fatalf("settings over the socket: %v %v", seen, err)
	}
	var conns []struct {
		Name, Files string
		Ready       bool
	}
	if err := c.Get("/api/connections", &conns); err != nil || len(conns) != 1 || conns[0].Name != "Jira" || conns[0].Ready || conns[0].Files != "~/.crew-test-no-such-token" {
		t.Fatalf("connections %+v %v", conns, err)
	}
	var fl flow.Flow
	if err := c.Get("/api/flow", &fl); err != nil || len(fl.Track) != 2 || len(fl.Plugins) != 1 || fl.Plugins[0].Version != "1.2.3" {
		t.Fatalf("flow %+v %v", fl, err)
	}

	start := expect(t, "effort=high", "agents", "tester") // the role file's start, for the spawn call
	if !strings.Contains(start, "context=300000") {
		t.Fatalf("agents tester: %q", start)
	}
	if got := run(t, "agents", "orchestrator"); got != "" { // a session starts on its own harness's
		t.Fatalf("agents orchestrator: %q", got)
	}
	t.Setenv("CREW_AGENT", "1")
	expect(t, "plugin settings are the human's", "setting", "testers", "tester", "login=eve")
}

// What agents start on: the human sets it, the orchestrator one agent's for its human, and the orchestrator hears
// of a change in the room it answers for.
func TestAgentsCommand(t *testing.T) {
	_, c := startTest(t)
	humanShell(t, c)
	expect(t, "orchestrator ", "join", "orchestrator")
	expect(t, "card by", "card", "ops", "responsible=orchestrator")
	expect(t, `"model"`, "agents")
	expect(t, `"eva":"opus"`, "agents", "named=eva:opus", "named-effort=eva:high")
	expect(t, `"eva":"high"`, "agents")
	said := expect(t, "агенты стартуют иначе", "read", "ops")
	if !strings.Contains(said, "eva") {
		t.Fatalf("the orchestrator was not told whose start changed: %q", said)
	}
	expect(t, "context=tester:lots: a role and its tokens", "agents", "context=tester:lots")
	expect(t, "error: ", "agents", "colour=red")
	expect(t, `"tester":250000`, "agents", "context=tester:250000")
	expect(t, `"model":"sonnet"`, "agents", "model=sonnet")
	expect(t, "model=sonnet", "agents", "tester")

	t.Setenv("CREW_AGENT", "1")
	expect(t, "what agents start on is the human's", "agents", "named=eva:sonnet")
	expect(t, "what agents start on is the human's", "agents", "model=sonnet", "--as", "orchestrator")
	expect(t, "what agents start on is the human's", "agents", "named=eva:sonnet", "model=sonnet", "--as", "orchestrator")
	expect(t, `"eva":"sonnet"`, "agents", "named=eva:sonnet", "--as", "orchestrator")
	expect(t, `"eva":"sonnet"`, "agents") // reading is anyone's
	if got := run(t, "agents", "named=eva:none", "--as", "orchestrator"); !strings.HasPrefix(got, "{") || strings.Contains(got, `"eva":"sonnet"`) {
		t.Errorf("named=eva:none: %s", got)
	}
	run(t, "harness", "codex", "models=gpt-5") // the session is another harness's now, and it has no model of that name
	if got := run(t, "agents", "tester"); strings.Contains(got, "model=") {
		t.Errorf("a model the harness does not know goes into its spawn call: %q", got)
	}
}

// How a participant is shown: the human sets an agent's look and role from a terminal; an agent's shell does
// not change a role, and nobody dresses up as the human.
func TestPersonCommand(t *testing.T) {
	_, c := startTest(t)
	humanShell(t, c)
	expect(t, "eva ", "join", "eva")
	expect(t, `"name":"alice"`, "person")
	expect(t, "", "person", "eva", "display=Ева", "gender=she", "role=tester")
	got := expect(t, `"display":"Ева"`, "person", "eva")
	if !strings.Contains(got, `"gender":"she"`) || !strings.Contains(got, `"role":"tester"`) {
		t.Fatalf("person eva: %q", got)
	}
	expect(t, "is the human's name", "person", "eva", "display=Alice")
	expect(t, "whose display? crew person NAME display=Ева", "person", "display=Ева")
	expect(t, "the human's own look changes on the page", "person", "alice", "display=Boss")
	expect(t, "error: ", "person", "eva", "colour=red")
	expect(t, "", "person", "eva", "role=") // empty takes it off
	if got := run(t, "person", "eva"); strings.Contains(got, `"role"`) {
		t.Fatalf("the role stayed: %q", got)
	}
	expect(t, "", "person", "eva", "role=auditor")
	t.Setenv("CREW_AGENT", "1")
	expect(t, "eva's role changes on the page", "person", "eva", "role=builder")
	expect(t, "", "person", "eva", "display=Eve") // its look is its own to change
}

// Past "--" there are no flags, only words: a message lost all of them, and one that starts with -- could not be sent.
func TestTextPastTwoDashes(t *testing.T) {
	_, c := startTest(t)
	humanShell(t, c)
	expect(t, ": run it with --all now", "send", "r", "run it", "--", "with", "--all", "now")
	expect(t, ": --all breaks it", "send", "r", "--", "--all breaks it")
}

// A flag whose value was left out was taken as "true": the loop ran until its output said "true", the message went to an agent of that name.
func TestFlagWithoutItsValue(t *testing.T) {
	_, c := startTest(t)
	humanShell(t, c)
	expect(t, "--until needs a value", "loop", "r", "ci", "--until", "--max", "3h", "--", "echo", "hi")
	expect(t, "--note needs a value", "lease", "r", "--note")
	expect(t, "--note=VALUE", "lease", "r", "--note", "--wait")
	expect(t, "--dry", "lease", "r", "--note=--dry", "--wait")
	if got := expect(t, "crew send takes no --files; usage:\n  crew send ROOM TEXT", "send", "r", "hi", "--files", "x.png"); strings.Contains(got, "crew ask") || !strings.Contains(got, "--edits: TEXT is") {
		t.Errorf("not the help of send alone: %s", got)
	}
	for _, args := range [][]string{{"loops", "--help"}, {"help", "loops"}} {
		if got := run(t, args...); got != "usage:\n  crew loop stop NAME | crew loops         stop a loop | list this device's loops\n" {
			t.Errorf("%v: %q", args, got)
		}
	}
	expect(t, "crew — a chat", "help", "nothing-of-crew")
	expect(t, "min=200k: a number of tokens", "harness", "codex", "min=200k") // it set none
	expect(t, `--as "": names no one`, "send", "r", "hi", "--as", "")         // the human said it
	expect(t, `--to "": names no one`, "send", "r", "hi", "--to=")
	expect(t, `--pid "": a process's number`, "on", "--for", "eva", "--pid", "", "--", "no-such-command-of-crew")
	expect(t, "usage: crew on --for NAME", "on", "--", "no-such-command-of-crew") // for no one, it would listen as no one
}

// An argument past those a command takes was dropped in silence: crew remove eva bob removed eva alone, crew watch eva
// printed every event of every room, crew stop ci stopped the daemon.
func TestArgumentTooMany(t *testing.T) {
	d, c := startTest(t)
	humanShell(t, c)
	for _, n := range []string{"eva", "bob"} {
		expect(t, n+" ", "join", n)
	}
	expect(t, `"bob" is one too many`, "remove", "eva", "bob")
	if d.Store.Left("eva") {
		t.Fatal("eva removed by a command that was refused")
	}
	expect(t, `"eva" is one too many`, "watch", "eva")
	expect(t, `"ci" is one too many`, "stop", "ci")
	expect(t, `"notes" is one too many`, "read", "Release", "notes")
	expect(t, "usage: crew share", "share", "Release", "notes")
	expect(t, "one argument too many", "peer", "allow", strings.Repeat("a", 64), strings.Repeat("b", 64))
}

// A loop held by a host that does not answer said «next in -23m56s»: nothing told it from a dead one.
func TestLoopsSayWhyOneIsLate(t *testing.T) {
	_, c := startTest(t)
	humanShell(t, c)
	expect(t, ": hi", "send", "r", "hi")
	expect(t, "loop far in r", "loop", "r", "far", "--", "sh", "-c", "echo 'crew: нет связи с 127.0.0.1:1' >&2; exit 1")
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		var all []loop.Loop
		if c.Get("/api/loops", &all); len(all) == 1 && all[0].Offline != "" {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("it holds for no host: %+v", all)
		}
	}
	expect(t, ", waits for 127.0.0.1:1 to answer, ends", "loops")
}

// A loop brought to another computer, its command's folder left behind, looked well in crew loops for the half an hour
// before the room heard that it fails.
func TestLoopsSayThatOneFails(t *testing.T) {
	_, c := startTest(t)
	humanShell(t, c)
	expect(t, ": hi", "send", "r", "hi")
	expect(t, "loop bad in r", "loop", "r", "bad", "--", "sh", "-c", "exit 1")
	storetest.Eventually(t, "it to have run", func() bool {
		var all []loop.Loop
		return c.Get("/api/loops", &all) == nil && len(all) == 1 && all[0].Ran > 0
	})
	expect(t, ", fails since ", "loops")
}

// crew on: its command missing for a moment, as an update puts a new one in place, runs once it is there: the event was
// taken for handed over, and lost.
func TestOnRunsAgainWhatCouldNotStart(t *testing.T) {
	d, c := startTest(t)
	c.Post("/api/join", map[string]any{"name": "eva"}, nil)
	defer func(was time.Duration) { onAgain = was }(onAgain)
	onAgain = 5 * time.Millisecond
	cmd, heard := filepath.Join(t.TempDir(), "wake"), filepath.Join(t.TempDir(), "heard")
	os.WriteFile(cmd, []byte("#!/bin/sh\necho \"$1\" >> "+heard+"\n"), 0o755)
	done := make(chan error, 1)
	on := func(cmd string) {
		done <- onCmd(client.Socket(d.Dir), map[string]string{"for": "eva"}, []string{cmd, "{}"})
	}
	go on(cmd + "-typo")
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a command that is not there: no word of it")
		}
	case <-time.After(20 * time.Second):
		t.Error("a command that is not there listens")
	}
	go on(cmd)
	for len(d.Store.Listeners()) == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	from := d.Store.Resume("eva")
	os.Rename(cmd, cmd+".new")
	c.Write("", "r", "msg", fold.MsgBody{Text: "deploy", To: []string{"eva"}})
	time.Sleep(500 * time.Millisecond) // it has tried more than ten times by now
	if at := d.Store.Resume("eva"); at != from {
		t.Errorf("its command has not run, and the event is heard: from %d to %d", from, at)
	}
	os.Rename(cmd+".new", cmd)
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if b, _ := os.ReadFile(heard); strings.Contains(string(b), "deploy") {
			break
		} else if time.Now().After(end) {
			t.Fatalf("heard %q", b)
		}
	}
	c.Post("/api/drop", map[string]any{"name": "eva"}, nil) // ends it
	<-done
}

// crew on does not run again a command that ran and failed: it may have done its work, and would do it twice.
func TestOnRunsOnceWhatRanAndFailed(t *testing.T) {
	d, c := startTest(t)
	c.Post("/api/join", map[string]any{"name": "eva"}, nil)
	defer func(was time.Duration) { onAgain = was }(onAgain)
	onAgain = 5 * time.Millisecond
	cmd, ran := filepath.Join(t.TempDir(), "wake"), filepath.Join(t.TempDir(), "ran")
	os.WriteFile(cmd, []byte("#!/bin/sh\necho \"$1\" >> "+ran+"\nexit 1\n"), 0o755)
	done := make(chan error, 1)
	go func() { done <- onCmd(client.Socket(d.Dir), map[string]string{"for": "eva"}, []string{cmd, "{}"}) }()
	storetest.Eventually(t, "crew on", func() bool { return len(d.Store.Listeners()) > 0 })
	for _, text := range []string{"one", "two"} {
		c.Write("", "r", "msg", fold.MsgBody{Text: text, To: []string{"eva"}})
	}
	var b []byte
	storetest.Eventually(t, "both events", func() bool { // the second there, the first is done with
		b, _ = os.ReadFile(ran)
		return strings.Contains(string(b), "two")
	})
	if strings.Count(string(b), "\n") != 2 {
		t.Errorf("a command that ran and failed is run again: %q", b)
	}
	c.Post("/api/drop", map[string]any{"name": "eva"}, nil) // ends it
	<-done
}

// crew on holds its name for the session it wakes: put in the background by a shell that exits, it told of none, and a
// second session joined as the orchestrator of the first one's events.
func TestOnHoldsTheNameForItsSession(t *testing.T) {
	d, c := startTest(t)
	c.Post("/api/join", map[string]any{"name": "eva"}, nil)
	done, me := make(chan error, 1), os.Getpid()
	go func() {
		done <- onCmd(client.Socket(d.Dir), map[string]string{"for": "eva", "pid": strconv.Itoa(me)}, []string{"true"})
	}()
	storetest.Eventually(t, "crew on", func() bool { return len(d.Store.Listeners()) > 0 })
	if d.Store.HeldElsewhere("eva", me) || !d.Store.HeldElsewhere("eva", me+1) {
		t.Errorf("held elsewhere for its own session: %v, for another: %v", d.Store.HeldElsewhere("eva", me), d.Store.HeldElsewhere("eva", me+1))
	}
	c.Post("/api/drop", map[string]any{"name": "eva"}, nil) // ends it
	<-done
}

// The tool read calls its count limit, the command --n: an agent that knows one asks the other the same way (97 reads of
// 1437 in a month said --limit, 5 --last) and was refused.
func TestReadTakesTheToolsWordForHowMany(t *testing.T) {
	_, c := startTest(t)
	humanShell(t, c)
	for _, text := range []string{"one", "two", "three"} {
		expect(t, text, "send", "r", text)
	}
	for _, flag := range []string{"--n", "--limit", "--last"} {
		if got := expect(t, "three", "read", "r", flag, "1"); strings.Contains(got, ": two") {
			t.Errorf("read %s 1: %q", flag, got)
		}
	}
	expect(t, "--n given twice", "read", "r", "--limit", "1", "--n", "2")
	expect(t, "crew send takes no --limit", "send", "r", "x", "--limit", "1")
}
