package agent

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestBusyComesAndGoes(t *testing.T) {
	var b Busy
	b.Set("a", time.Minute)
	b.Set("b", time.Minute)
	b.Set("b", 0)
	b.Set("c", -time.Second)
	got := b.List()
	if _, ok := got["a"]; !ok || len(got) != 1 {
		t.Fatalf("busy = %v, want only a", got)
	}
	b.SetContext("a", ContextUse{10, 100})
	dir := t.TempDir()
	p, tr := filepath.Join(dir, "busy.json"), filepath.Join(dir, "a.jsonl")
	os.WriteFile(tr, nil, 0o600)
	b.SetTranscript("a", tr)
	b.SetTranscript("gone", filepath.Join(dir, "gone.jsonl")) // deleted before the restart
	b.SetContext("gone", ContextUse{20, 100})
	if err := b.Save(p); err != nil {
		t.Fatal(err)
	}
	var back Busy
	back.Load(p)
	if _, ok := back.List()["a"]; !ok || back.Contexts()["a"] != (ContextUse{10, 100}) || len(back.Contexts()) != 1 || len(back.paths) != 1 || back.paths["a"] != tr {
		t.Fatalf("not kept over a restart: %v %v %v", back.List(), back.Contexts(), back.paths)
	}
	b.until["a"] = time.Now().Add(-time.Second).UnixMilli()
	if got := b.List(); len(got) != 0 {
		t.Fatalf("expired busy still listed: %v", got)
	}
}

// An agent waiting on the human to let a call run still waits after a restart, and the page still says so; once
// the call has its result, the prompt goes.
func TestAskingOutlastsARestart(t *testing.T) {
	dir := t.TempDir()
	p, tr := filepath.Join(dir, "busy.json"), filepath.Join(dir, "a.jsonl")
	os.WriteFile(tr, []byte(`{"type":"assistant","timestamp":"2026-11-03T01:56:08Z","message":{"content":[{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"python3 - <<EOF"}}]}}`+"\n"), 0o600)
	var b Busy
	b.SetAsking("auditor", AskingNow{Text: PromptText("Bash", map[string]any{"command": "python3 - <<EOF"}), At: time.Now().Add(-10 * time.Second).UnixMilli(), Path: tr})
	if err := b.Save(p); err != nil {
		t.Fatal(err)
	}
	var back Busy
	back.Load(p)
	back.ReadTranscripts()
	if a, ok := back.Asking()["auditor"]; !ok || a.Path != tr {
		t.Fatalf("the prompt was lost over a restart: %v", back.Asking())
	}
	f, _ := os.OpenFile(tr, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(`{"type":"user","timestamp":"2026-11-03T02:03:54Z","message":{"content":[{"type":"tool_result","tool_use_id":"t1","content":"done"}]}}` + "\n")
	f.Close()
	back.ReadTranscripts()
	if len(back.Asking()) != 0 {
		t.Fatalf("a prompt with its call's result still waits: %v", back.Asking())
	}
}

// A kill -9 keeps what was reported a moment before it, and reports at every
// tool call do not write busy.json at every one.
func TestBusySavedAsItChanges(t *testing.T) {
	old := busySaveEvery
	busySaveEvery = 50 * time.Millisecond
	defer func() { busySaveEvery = old }()
	p := filepath.Join(t.TempDir(), "busy.json")
	var b Busy
	b.Load(p)
	b.Set("gone", time.Minute)
	b.Set("gone", 0)
	writes, last := 0, os.FileInfo(nil)
	for start := time.Now(); time.Since(start) < 300*time.Millisecond; time.Sleep(time.Millisecond) {
		b.Set("a", time.Minute)
		b.SetContext("a", ContextUse{10, 100})
		if fi, err := os.Stat(p); err == nil && (last == nil || !os.SameFile(fi, last)) {
			writes, last = writes+1, fi
		}
	}
	if writes > 8 { // ~300 reports, a write per 50 ms at most
		t.Fatalf("%d writes for reports in 300 ms", writes)
	}
	b.Set("b", time.Minute)
	b.Set("brief", 100*time.Millisecond) // runs out while the daemon is down
	time.Sleep(150 * time.Millisecond)
	var back Busy // the daemon killed: no save on stop
	got := back.List()
	for end := time.Now().Add(20 * time.Second); len(got) != 2 && time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		back = Busy{}
		back.Load(p)
		got = back.List()
	}
	if _, ok := got["b"]; !ok || len(got) != 2 || back.Contexts()["a"] != (ContextUse{10, 100}) {
		t.Fatalf("after a kill: busy %v, ctx %v; want a and b alone", got, back.Contexts())
	}
}

func TestDoingLastsTheTurn(t *testing.T) {
	var b Busy
	b.Set("a", time.Minute)
	b.setDoing("a", DoingNow{Text: "$ kubectl get pods"})
	b.setDoing("b", DoingNow{Text: "$ ls"}) // not busy: not shown
	if got := b.Doings(); len(got) != 1 || got["a"].Text != "$ kubectl get pods" {
		t.Fatalf("doings = %v", got)
	}
	b.Set("a", 0) // its turn ended
	b.Set("a", time.Minute)
	if got := b.Doings(); len(got) != 0 {
		t.Fatalf("a finished call still shown: %v", got)
	}
}

func TestLastContextReadsTheLastResponse(t *testing.T) {
	p := filepath.Join(t.TempDir(), "agent-x.jsonl")
	os.WriteFile(p, []byte(`{"type":"assistant","message":{"usage":{"input_tokens":5,"cache_creation_input_tokens":10,"cache_read_input_tokens":100}}}
{"type":"user","message":{"content":"next"}}
{"type":"assistant","message":{"usage":{"input_tokens":2,"cache_creation_input_tokens":300,"cache_read_input_tokens":120000}}}
{"type":"user","message":{"content":"tool result, no usage"}}
{"type":"assistant","message":{"model":"<synthetic>","usage":{"input_tokens":0,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}}}
`), 0o600)
	if got := LastContext(p); got != 120302 {
		t.Fatalf("LastContext = %d, want 120302", got)
	}
	if got := LastContext(filepath.Join(t.TempDir(), "none.jsonl")); got != 0 {
		t.Fatalf("a missing transcript gave %d", got)
	}
}

func TestSeenAtTheStepAfterTheHandover(t *testing.T) {
	var b Busy
	b.saw("a", 50) // a fresh daemon: nothing handed yet
	b.Handed("a", "e1", 100)
	b.Handed("b", "e1", 100)
	b.Handed("a", "e2", 300) // came after the handover: the next step takes it
	b.saw("a", 200)
	if got, _ := b.SeenSince(-1); !slices.Equal(got["e1"], []string{"a"}) || got["e2"] != nil {
		t.Fatalf("after a's step: %v", got)
	}
	b.saw("b", 200)
	b.saw("a", 400)
	b.saw("a", 400) // a step that was handed nothing new changes nothing
	if got, _ := b.SeenSince(-1); !slices.Equal(got["e1"], []string{"a", "b"}) || !slices.Equal(got["e2"], []string{"a"}) {
		t.Fatalf("after both: %v", got)
	}
	_, at := b.SeenSince(-1)
	if got, _ := b.SeenSince(at); got != nil {
		t.Fatalf("a page that has it is sent it again: %v", got)
	}
	b.saw("a", 500) // handed nothing since
	b.Handed("b", "e2", 600)
	b.saw("b", 700)
	if got, now := b.SeenSince(at); now == at || len(got) != 2 || !slices.Equal(got["e2"], []string{"a", "b"}) {
		t.Fatalf("one more saw it: %v", got)
	}
}

func TestTranscriptSaysWhatAnAgentDoesAndHasSeen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.jsonl")
	lines := []string{
		`{"type":"user","timestamp":"2026-10-19T09:00:00Z","message":{"role":"user","content":"The coordinator sent a message while you were working:\nCrew → a. Your reply here reaches nobody: …\n14:00 [r] rasa: go"}}`,
		`{"type":"assistant","timestamp":"2026-10-19T09:00:02Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"mcp__crew__send","input":{"text":"on it"}}]}}`,
		`{"type":"assistant","timestamp":"2026-10-19T09:00:03Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"t2","name":"Bash","input":{"command":"go  test ."}}]}}`,
		`{"type":"user","timestamp":"2026-10-19T09:00:04Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"sent"}]}}`,
	}
	os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600)
	got := readTranscript(path, transcriptRead{}).now
	if got.doing.Text != "$ go test ." || got.doing.At != time.Date(2026, 10, 19, 9, 0, 3, 0, time.UTC).UnixMilli() {
		t.Fatalf("doing = %+v", got.doing)
	}
	if got.took != time.Date(2026, 10, 19, 9, 0, 0, 0, time.UTC).UnixMilli() {
		t.Fatalf("took = %d", got.took)
	}
	done := append(lines, `{"type":"user","timestamp":"2026-10-19T09:00:09Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t2","content":"ok"}]}}`,
		`{"type":"api-request-blob","hash":"h","message":{"role":"assistant","content":[{"type":"tool_use","id":"t2","name":"Bash","input":{"command":"go test ."}}]}}`) // a request's copy, after its result
	os.WriteFile(path, []byte(strings.Join(done, "\n")), 0o600)
	if got := readTranscript(path, transcriptRead{}).now; got.doing.Text != "" || len(got.open) != 0 {
		t.Fatalf("a finished call still shown: %+v", got)
	}
}

// A call cut off (its session killed, a limit hit) never gets its result: the
// agent's next reply ends it, for the page and for a prompt on it. Calls made
// side by side come in one reply, a line each, their results in between.
func TestACutCallEndsAtTheNextReply(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.jsonl")
	call := func(reply, id, cmd string) string {
		return `{"type":"assistant","timestamp":"2026-12-15T18:31:21Z","message":{"id":"` + reply + `","role":"assistant","content":[{"type":"tool_use","id":"` + id + `","name":"Bash","input":{"command":"` + cmd + `"}}]}}` + "\n"
	}
	result := `{"type":"user","timestamp":"2026-12-15T18:31:22Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}}` + "\n"
	os.WriteFile(path, []byte(call("m1", "t1", "one")+result+call("m1", "t2", "two")+call("m1", "t3", "three")), 0o600)
	if got := readTranscript(path, transcriptRead{}).now; len(got.open) != 2 || got.doing.Text != "$ three" {
		t.Fatalf("side by side: %+v", got)
	}
	os.WriteFile(path, []byte(call("m1", "t2", "two")+`{"type":"assistant","timestamp":"2026-12-15T18:46:51Z","message":{"id":"m2","role":"assistant","content":[{"type":"text","text":"back"}]}}`+"\n"), 0o600)
	if got := readTranscript(path, transcriptRead{}).now; len(got.open) != 0 || got.doing.Text != "" {
		t.Fatalf("a cut call still shown: %+v", got)
	}
}

// The mod's events as they stand in transcripts: a prompt of their own, the end
// of a successor's first prompt, a line queued to an agent at work.
func TestTranscriptKnowsTheModsEvents(t *testing.T) {
	for want, lines := range map[bool][]string{
		true: {
			`{"type":"user","timestamp":"2026-11-27T14:13:35Z","message":{"role":"user","content":"The crew plugin sent a message:\nCrew:\n19:13 [r] rasa: go"}}`,
			`{"type":"user","timestamp":"2026-11-27T14:13:35Z","message":{"role":"user","content":"The crew plugin sent a message:\nCrew: People see you as Рем; your handle still tags you.\n19:13 [r] rasa: go"}}`,
			`{"type":"user","timestamp":"2026-11-27T14:13:35Z","message":{"role":"user","content":[{"type":"text","text":"You take over as a.\n\nCrew → a. Your reply here reaches nobody: …"}]}}`,
			`{"type":"attachment","timestamp":"2026-11-27T14:13:35Z","attachment":{"type":"queued_command","prompt":"Crew → a. Your reply here reaches nobody: …"}}`,
		},
		false: {
			`{"type":"user","timestamp":"2026-11-27T14:13:35Z","message":{"role":"user","content":"Your name in Crew: a. Crew → page"}}`,
			`{"type":"user","timestamp":"2026-11-27T14:13:35Z","message":{"role":"user","content":"Crew for b: hand them to the subagent working as b"}}`, // b's, not the session's own
			`{"type":"attachment","timestamp":"2026-11-27T14:13:35Z","attachment":{"type":"invoked_skills","prompt":"Crew: rooms"}}`,
		},
	} {
		for _, l := range lines {
			path := filepath.Join(t.TempDir(), "agent.jsonl")
			os.WriteFile(path, []byte(l+"\n"), 0o600)
			if got := readTranscript(path, transcriptRead{}).now.took != 0; got != want {
				t.Errorf("took events = %v, want %v: %s", got, want, l)
			}
		}
	}
}

// The words handedRe looks for are the mod's own: changed there alone, no
// message was ever marked seen.
func TestTheModOpensEventsAsTheDaemonExpects(t *testing.T) {
	mod, err := os.ReadFile("../../claude-mod/hooks/register.ts")
	if err != nil {
		t.Fatal(err)
	}
	for _, head := range []string{"`Crew:${speaks(self)}`", "`Crew → ${name}. "} {
		if !strings.Contains(string(mod), head) || !handedRe.MatchString(strings.Trim(head, "`")) {
			t.Errorf("the mod does not open its events with %s, or handedRe does not know it", head)
		}
	}
}

// A turn over before a page looked still says what it took in.
func TestSeenAfterAShortTurn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.jsonl")
	at := time.Now()
	os.WriteFile(path, []byte(`{"type":"user","timestamp":"`+at.Format(time.RFC3339Nano)+`","message":{"role":"user","content":"Crew → a. …"}}`+"\n"), 0o600)
	var b Busy
	b.SetTranscript("a", path)
	b.Handed("a", "e1", at.UnixMilli()-100)
	b.ReadTranscripts() // a's turn is over: it is not busy
	if got, _ := b.SeenSince(-1); !slices.Equal(got["e1"], []string{"a"}) {
		t.Fatalf("seen = %v", got)
	}
}

func TestDoingTextShowsTheCallAndHidesSecrets(t *testing.T) {
	for in, want := range map[[2]string]string{
		{"Bash", "kubectl -n nfs-logs  get pods"}:                             "$ kubectl -n nfs-logs get pods",
		{"Bash", "mysql -pS3cret -h db"}:                                      "$ mysql -p••• -h db",
		{"Bash", `curl -H "Authorization: Bearer abc.def" --data password=x`}: `$ curl -H "Authorization: Bearer •••" --data password=•••`,
		{"Bash", "mkdir -p dir && git push"}:                                  "$ mkdir -p dir && git push",
		{"Read", "/a/b/store.go"}:                                             "Read store.go",
		{"mcp__claude_ai_Atlassian_MCP__getJiraIssue", ""}:                    "Atlassian MCP · getJiraIssue",
		{"mcp__crew__send", ""}:                                               "",
		{"SubagentHandback", ""}:                                              "",
	} {
		if got := doingText(in[0], map[string]any{"command": in[1], "file_path": in[1]}); got != want {
			t.Errorf("%v: %q, want %q", in, got, want)
		}
	}
}

// A transcript unchanged since its last read is not read again; a changed one is.
func TestTranscriptReadOnlyWhenItChanged(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.jsonl")
	call := `{"type":"assistant","timestamp":"2026-10-19T09:00:03Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"t2","name":"Bash","input":{"command":"go test ."}}]}}` + "\n"
	os.WriteFile(path, []byte(call), 0o600)
	at := time.Now().Add(-time.Minute)
	os.Chtimes(path, at, at)
	var b Busy
	b.Set("a", time.Minute)
	b.SetTranscript("a", path)
	b.ReadTranscripts()
	os.WriteFile(path, []byte(strings.Repeat(" ", len(call))), 0o600) // the same size and time: taken as unchanged
	os.Chtimes(path, at, at)
	b.ReadTranscripts()
	if b.doing["a"].Text != "$ go test ." {
		t.Fatalf("read again: %+v", b.doing["a"])
	}
	os.Chtimes(path, time.Now(), time.Now())
	b.ReadTranscripts()
	if b.doing["a"].Text != "" {
		t.Fatalf("a changed transcript not read: %+v", b.doing["a"])
	}
}

// Of a transcript that grew only what it grew by is read: a page asks every
// 2 s, and an agent at work writes all the time. A line caught half-written
// is read whole the next time.
func TestTranscriptGoesOnFromWhereItWasRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.jsonl")
	took := `{"type":"user","timestamp":"2026-10-19T09:00:00Z","message":{"role":"user","content":"Crew → a. …"}}` + "\n"
	call := func(id, cmd string) string {
		return `{"type":"assistant","timestamp":"2026-10-19T09:00:03Z","message":{"id":"m1","role":"assistant","content":[{"type":"tool_use","id":"` + id + `","name":"Bash","input":{"command":"` + cmd + `"}}]}}` + "\n"
	}
	result := `{"type":"user","timestamp":"2026-10-19T09:00:04Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t2","content":"ok"}]}}` + "\n"
	var b Busy
	b.Set("a", time.Minute)
	b.SetTranscript("a", path)
	b.Handed("a", "e1", 1)
	step := func(text, doing string) {
		t.Helper()
		os.WriteFile(path, []byte(text), 0o600)
		b.ReadTranscripts()
		if got := b.doing["a"].Text; got != doing {
			t.Fatalf("doing %q, want %q", got, doing)
		}
	}
	read := took + call("t1", "one")
	step(read, "$ one")
	if got, _ := b.SeenSince(-1); len(got["e1"]) != 1 {
		t.Fatal("what it took in is not seen")
	}
	past := took + call("t1", "xxx") // read before: not looked at again
	half := call("t2", "two")
	step(past+half[:40], "$ one")
	step(past+half, "$ two")
	step(past+half+result, "$ one")
	step(call("t3", "three"), "$ three") // shorter: written anew
}

// A prompt holds up the Crew agent whose call it is, or whose subagent's
// call (a firstaudit run under the auditor), until the call has a result.
func TestAskingLastsUntilTheCallHasAResult(t *testing.T) {
	main := filepath.Join(t.TempDir(), "s.jsonl")
	sub := strings.TrimSuffix(main, ".jsonl") + "/subagents/"
	os.MkdirAll(sub, 0o700)
	os.WriteFile(sub+"agent-a1.meta.json", []byte(`{"description":"auditor"}`), 0o600)
	os.WriteFile(sub+"agent-a2.meta.json", []byte(`{"description":"Аудит !1","parentAgentId":"a1"}`), 0o600)
	call := `{"type":"assistant","timestamp":"2026-10-19T09:00:00Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"audit_post.py --publish"}}]}}`
	os.WriteFile(sub+"agent-a2.jsonl", []byte(call+"\n"), 0o600)
	var b Busy
	b.SetTranscript("orchestrator", main)
	known := func(n string) bool { return n == "auditor" }
	if n := b.AskerOf(main, "a2", known); n != "auditor" {
		t.Fatalf("asker = %q, want auditor", n)
	}
	if n := b.AskerOf(main, "", known); n != "orchestrator" {
		t.Fatalf("the session's own prompt: %q", n)
	}
	text := PromptText("Bash", map[string]any{"command": "audit_post.py --publish"})
	b.SetAsking("auditor", AskingNow{text, "orchestrator", time.Now().Add(-time.Minute).UnixMilli(), SubagentPath(main, "a2")})
	b.ReadTranscripts()
	if a := b.Asking()["auditor"]; a.Text != "$ audit_post.py --publish" || a.Host != "orchestrator" {
		t.Fatalf("waiting on its prompt: %+v", b.Asking())
	}
	os.WriteFile(sub+"agent-a2.jsonl", []byte(call+"\n"+`{"type":"user","timestamp":"2026-10-19T09:14:00Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}}`+"\n"), 0o600)
	b.ReadTranscripts()
	if len(b.Asking()) != 0 {
		t.Fatalf("let run, still asking: %+v", b.Asking())
	}
	b.SetAsking("auditor", AskingNow{text, "", time.Now().UnixMilli(), filepath.Join(sub, "gone.jsonl")})
	b.ReadTranscripts()
	if len(b.Asking()) != 1 {
		t.Fatal("a prompt just reported, its call not yet written, is kept for its first seconds")
	}
	b.Set("auditor", 0)
	if len(b.Asking()) != 0 {
		t.Fatal("a turn over leaves no prompt")
	}
}

// The ring goes by the transcript, reply by reply: the agent's session reports it every few minutes alone. What the
// session says of itself meanwhile (compacted) stands till the next reply, and a limit's own line counts nothing.
func TestContextRingGoesByTheTranscript(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.jsonl")
	reply := func(id string, tokens int) string {
		return fmt.Sprintf(`{"type":"assistant","timestamp":"2026-10-19T09:00:03Z","message":{"id":"%s","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":2,"cache_creation_input_tokens":0,"cache_read_input_tokens":%d}}}`+"\n", id, tokens)
	}
	var b Busy
	b.Set("a", time.Minute)
	b.SetTranscript("a", path)
	b.SetContext("a", ContextUse{1000, 250000})
	text := ""
	step := func(more string, want int64) {
		t.Helper()
		text += more
		os.WriteFile(path, []byte(text), 0o600)
		b.ReadTranscripts()
		if got := b.Contexts()["a"]; got != (ContextUse{want, 250000}) {
			t.Fatalf("%+v, want %d", got, want)
		}
	}
	step(reply("m1", 2000), 2002)
	step(reply("m2", 90000), 90002)
	step(reply("m3", -2), 90002)
	b.SetContext("a", ContextUse{20000, 250000})
	step(`{"type":"user","timestamp":"2026-10-19T09:00:04Z","message":{"role":"user","content":"go on"}}`+"\n", 20000)
	step(reply("m4", 21000), 21002)
}

// An agent the usage limit stopped is at rest for its session, and only its transcript says why it does nothing and till
// when. Its next reply, or the hour come, says it no more.
func TestUsageLimitIsReadTillTheNextReply(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.jsonl")
	now := time.Now().UTC().Truncate(time.Second)
	line := func(at time.Time, said string, tokens int) string {
		return fmt.Sprintf(`{"type":"assistant","timestamp":"%s","message":{"id":"m%d","role":"assistant","content":[{"type":"text","text":"%s"}],"usage":{"input_tokens":%d}}}`+"\n", at.Format(time.RFC3339), at.Unix(), said, tokens)
	}
	reset := now.Add(2 * time.Hour).Truncate(time.Hour)
	hit := "You've hit your 5-hour limit · resets " + reset.Format("3pm") + " (UTC)"
	var b Busy
	b.SetTranscript("a", path)
	step := func(text string, want map[string]int64) {
		t.Helper()
		os.WriteFile(path, []byte(text), 0o600)
		b.ReadTranscripts()
		if got := b.Limits(); !maps.Equal(got, want) {
			t.Fatalf("%v, want %v", got, want)
		}
	}
	step(line(now, "ok", 5), nil)
	step(line(now, "ok", 5)+line(now, hit, 0), map[string]int64{"a": reset.UnixMilli()})
	step(line(now, "ok", 5)+line(now, hit, 0)+line(now, "on it again", 5), nil)
	step(line(now, hit, 5), nil) // an agent's own words of a limit
	step(line(now.Add(-5*time.Hour), "You've hit your 5-hour limit · resets "+now.Add(-4*time.Hour).Format("3:04pm")+" (UTC)", 0), nil)
	at := time.Date(2026, 12, 24, 0, 44, 0, 0, time.UTC)
	for said, want := range map[string]string{
		"You've hit your 5-hour limit · resets 6:40am (Asia/Tashkent)":       "2026-12-24T01:40:00Z",
		"You've hit your 5-hour limit · resets 3am (Asia/Tashkent)":          "2026-12-24T22:00:00Z",
		"You've hit your weekly limit · resets Dec 27 at 3pm (UTC)":          "2026-12-27T15:00:00Z",
		"You've hit your Fable limit · resets Jan 2, 3:30pm (Asia/Tashkent)": "2027-01-02T10:30:00Z",
	} {
		if got := time.UnixMilli(limitEnd(said, at)).UTC().Format(time.RFC3339); got != want {
			t.Errorf("%s: %s, want %s", said, got, want)
		}
	}
	if limitEnd("You've hit your monthly spend limit", at) != 0 {
		t.Error("an end made up")
	}
}
