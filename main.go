package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rasa04/crew/internal/agent"
	"github.com/rasa04/crew/internal/blob"
	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/journal"
	"github.com/rasa04/crew/internal/loop"
	"github.com/rasa04/crew/internal/platform"
	"github.com/rasa04/crew/internal/store"
	"github.com/rasa04/crew/internal/watcher"
)

const usage = `crew — a chat where people, agents and loops work together.

Usage:
  crew ui                                   open the web page
  crew rooms                                rooms with open questions, leases, tasks
  crew read ROOM [--n 30]                   card, leases, questions, tasks and recent entries
  crew send ROOM TEXT [--to a,b] [--thread ID] [--file a.png,b.pdf]
  crew ask ROOM TEXT --to NAME[,NAME] [--options yes,no] [--replaces ID]
  crew answer ID TEXT
  crew card ROOM [key=value ...]            show the card, or set fields (empty value clears)
  crew task ROOM STATE [TEXT] [--id ID] [--progress 3/10]
  crew lease ROOM [RES] [--ttl 30m] [--note TEXT] [--wait]
                                             exit 1 if someone else holds it; --wait until it frees
  crew release ROOM [RES]
  crew name                                 a new agent's handle and name: a person's name, the handle spelled from it
  crew person NAME [avatar=FILE] [display=TEXT] [gender=she|he] [role=WORD]
                                             how this device's page shows NAME, an agent's gender and role; empty takes it off
  crew tester [NAME [login=… password=… account=… note=…]]
                                             testers' users on a stand; NAME --env prints E2E_LOGIN, E2E_PASSWORD, E2E_ACCOUNT for eval
  crew rights                               who may set a track's step, take a resource, run a skill (set on the page)
  crew agents [model=ID] [effort=high] [explore=ID|inherit] [context=ROLE:TOKENS]
                                             what Claude Code subagents under Crew names run on, a role's context window, and Explore
  crew busy NAME [--for 3m] [--off] [--tokens N] [--transcript FILE] [--window N]
                                             mark an agent of this device as working, with its context; its session's mod does it
  crew mute ROOM | unmute ROOM              stop being woken by a room; writing there again unmutes
  crew archive ROOM | unarchive ROOM        put a room away on all your devices; back when you write there, and while a question there waits on you
  crew share ROOM [--hours 8]               a read-only link to the room for someone on your network
  crew share stop ROOM | crew shares       revoke its links | list live links
  crew watch [--for NAME[,NAME...]] [--room ROOM] [--session PID]
                                             one line per event, for Monitor or a terminal; several names: each line
                                             after its name and a tab; PID: the agent session
                                             it prints to (from a Monitor: $PPID), so that session's later join is its own
  crew on --for NAME [--room ROOM] [--pid PID] -- CMD ARGS
                                             run CMD per event, {} replaced by the line (wakes Codex: codex queue);
                                             it ends with process PID, the session it wakes
  crew loop ROOM NAME --every 2m [--slowest 15m] [--until RE] [--max 24h] [--timeout 10m] [--to a,b] -- CMD ARGS
                                             run CMD on a schedule as NAME; post its output to --to
                                             (default: you) when it changes; stop when it matches RE;
                                             a run longer than --timeout (2h at most) is cut and fails
  crew loop stop NAME | crew loops         stop a loop | list this device's loops
  crew gitlab MR_URL                        what changed on a merge request since the last look, a line a change, in Russian:
                                             state, pipeline, failed jobs, threads, 🔒 when frozen
  crew jira TICKET_URL                      the same for a ticket: status, its audit and devtest, others' newest comment;
                                             in a loop both keep where things stand in watch/LOOP.now (crew loops shows it)
  crew task TICKET_URL [MR_URL...]          both for a task in one loop: its MRs every run, the ticket every 10 minutes or when
                                             the loop is asked; in a loop, also the MRs its room's card names in mr
  crew prepush REMOTE_URL < refs            for git's pre-push hook: refuses a branch whose MR has "аудит ок" or the deployer's ".", or whose ticket is in a release; a task's push clears its AI audit, build and e2e
  crew asking < input                       for a session's PermissionRequest hook: the page says which agent waits on the prompt
  crew join NAME                            create an agent identity
  crew mcp                                  MCP server on stdio (Claude Code, Codex)
  crew peer                                 this device's key, peers and their state
  crew peer listen ADDR|off                 accept peers on ADDR (e.g. a tailnet IP:7879)
  crew peer allow PUB | dial ADDR PUB | drop PUB
  crew gc [--yes]                           files no entry or avatar names, older than a day: their count and size; --yes deletes them
  crew stop                                 stop the daemon (the next command starts it)
  crew serve                                run the daemon (other commands start it)

Writes go out as the local human unless --as NAME or CREW_AS names a joined agent.
Task states: submitted, working, input-required, completed, failed, canceled.
Data lives in $CREW_HOME or ~/.crew.`

func main() {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "crew:", err)
		os.Exit(1)
	}
}

// flagsOf: the flags each command takes, --as besides: another command's
// flag would be taken for nothing (crew lease --for 2h leases for 30m).
var flagsOf = map[string][]string{
	"read": {"n"}, "send": {"file", "to", "thread"}, "ask": {"options", "replaces", "to"}, "task": {"id", "progress"},
	"lease": {"note", "ttl", "wait"}, "tester": {"env"}, "busy": {"for", "off", "tokens", "transcript", "window"},
	"share": {"hours"}, "watch": {"for", "room", "session"}, "on": {"for", "pid", "room"},
	"loop": {"every", "max", "slowest", "timeout", "to", "until"}, "gc": {"yes"},
}

// listFlags take several values, given once with commas or as many times.
var listFlags = []string{"file", "for", "options", "to"}

// parseArgs splits positionals from --flags, which may appear anywhere.
func parseArgs(args []string) ([]string, map[string]string, error) {
	var pos []string
	fl := map[string]string{}
	set := func(k, v string) error {
		if old, ok := fl[k]; ok {
			if !slices.Contains(listFlags, k) {
				return fmt.Errorf("--%s given twice", k)
			}
			v = old + "," + v
		}
		fl[k] = v
		return nil
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		k, ok := strings.CutPrefix(a, "--")
		if !ok || k == "" {
			pos = append(pos, a)
			continue
		}
		v := "true"
		if name, val, ok := strings.Cut(k, "="); ok {
			k, v = name, val
		} else if i+1 < len(args) && !strings.HasPrefix(args[i+1], "--") && k != "wait" && k != "off" && k != "env" { // --wait, --off and --env take no value
			v = args[i+1]
			i++
		}
		if err := set(k, v); err != nil {
			return nil, nil, err
		}
	}
	return pos, fl, nil
}

// kv reads key=value arguments; allowed, when given, are the keys there may be.
func kv(args []string, allowed ...string) (map[string]string, error) {
	m := map[string]string{}
	for _, a := range args {
		k, v, ok := strings.Cut(a, "=")
		if !ok || len(allowed) > 0 && !slices.Contains(allowed, k) {
			if len(allowed) == 0 {
				return nil, fmt.Errorf("%q: fields go as key=value", a)
			}
			return nil, fmt.Errorf("%q: one of %s=…", a, strings.Join(allowed, "=…, "))
		}
		m[k] = v
	}
	return m, nil
}

// said joins a command's words into what it says. ⏎ is how read and watch
// print a line break, so it is one again: text copied from them keeps its lines.
func said(words []string) string {
	return strings.NewReplacer(" ⏎ ", "\n", "⏎", "\n").Replace(strings.Join(words, " "))
}

func list(s string) []string {
	var out []string
	for p := range strings.SplitSeq(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func run(args []string) error {
	if len(args) == 0 {
		fmt.Println(usage)
		return nil
	}
	cmd := args[0]
	var tail []string // after "--": a command of its own, not ours to parse
	if i := slices.Index(args, "--"); i > 0 {
		args, tail = args[:i], args[i+1:]
	}
	pos, fl, err := parseArgs(args[1:])
	if err != nil {
		return err
	}
	for k := range fl {
		if k != "as" && !slices.Contains(flagsOf[cmd], k) { // a typo of --until must not start a loop that never stops
			return fmt.Errorf("crew %s takes no --%s; see crew help", cmd, k)
		}
	}
	dir := platform.Home()
	switch cmd {
	case "help", "-h", "--help":
		fmt.Println(usage)
		return nil
	case "version", "--version":
		fmt.Println("crew", platform.Version())
		return nil
	case "serve":
		// A second daemon has nothing to do: exit cleanly, so a service
		// manager that restarts failures does not retry forever.
		if err := serve(dir); errors.Is(err, platform.ErrLocked) {
			fmt.Fprintln(os.Stderr, "crew:", err)
		} else if err != nil {
			return err
		}
		return nil
	case "gitlab":
		return gitlabCmd(dir, pos)
	case "task", "jira":
		if cmd == "task" && (len(pos) == 0 || !strings.Contains(pos[0], "://")) {
			break // crew task ROOM STATE: a task's progress, below
		}
		return jiraCmd(dir, cmd, pos)
	case "prepush":
		return prepushCmd(dir, pos)
	case "asking":
		return askingCmd(dir)
	case "mcp":
		return runMCP(dir)
	case "gc":
		return gcCmd(dir, fl["yes"] != "")
	}
	c, err := dial(dir)
	if err != nil {
		return err
	}
	as := cmp.Or(fl["as"], platform.Getenv("AS"))
	writes := map[string]bool{"send": true, "ask": true, "answer": true, "card": true, "task": true, "lease": true, "release": true, "mute": true, "unmute": true, "loop": true, "archive": true, "unarchive": true}
	if writes[cmd] && !(cmd == "card" && len(pos) == 1) && as == "" && inAgent() { // reading a card is anyone's
		return errors.New("this shell belongs to an agent session: pass --as <your session name> (after crew join); the human writes from a terminal or the page")
	}
	switch cmd {
	case "ui":
		token, err := os.ReadFile(filepath.Join(dir, "ui.token"))
		if err != nil {
			return err
		}
		return platform.OpenURL("http://" + uiListenAddr() + "/?t=" + url.QueryEscape(strings.TrimSpace(string(token))))
	case "join":
		return joinCmd(c, pos)
	case "rooms":
		return roomsCmd(c)
	case "read":
		return readCmd(c, pos, fl)
	case "send":
		return sendCmd(c, as, pos, fl)
	case "ask":
		if err := need(cmd, pos, 2); err != nil {
			return err
		}
		return wrote(c.write(as, pos[0], "ask", fold.AskBody{Text: said(pos[1:]), To: list(fl["to"]), Options: list(fl["options"]), Replaces: fl["replaces"]}))
	case "answer":
		if err := need(cmd, pos, 2); err != nil {
			return err
		}
		return wrote(c.write(as, "", "answer", fold.AnswerBody{Ask: pos[0], Text: said(pos[1:])}))
	case "card":
		return cardCmd(c, as, pos)
	case "task":
		if err := need(cmd, pos, 2); err != nil {
			return err
		}
		return wrote(c.write(as, pos[0], "task", fold.TaskBody{Task: fl["id"], State: pos[1], Progress: fl["progress"], Text: said(pos[2:])}))
	case "lease", "release":
		return leaseCmd(c, cmd, as, pos, fl)
	case "name":
		return nameCmd(c)
	case "person":
		return personCmd(c, pos)
	case "tester":
		return testerCmd(c, pos, fl)
	case "rights":
		var r fold.Rights
		if err := c.get("/api/rights", &r); err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(r)
	case "agents":
		return agentsCmd(c, pos)
	case "busy":
		return busyCmd(c, pos, fl)
	case "mute", "unmute", "archive", "unarchive":
		return muteCmd(c, cmd, as, pos)
	case "watch":
		return watchFor(c, as, fl)
	case "on":
		return onCmd(c, fl, tail)
	case "loop":
		if len(pos) == 2 && pos[0] == "stop" && len(tail) == 0 {
			return loopStop(c, as, pos[1])
		}
		return loopCmd(c, as, pos, fl, tail)
	case "loops":
		return loopsCmd(c, dir)
	case "share", "shares":
		return shareCmd(c, cmd, pos, fl)
	case "stop":
		return c.post("/api/stop", nil, nil)
	case "peer":
		// A peer gets every room and says who a participant is: like a share, the human's call.
		if len(pos) > 0 && inAgent() {
			return errors.New("choosing peers is the human's decision: run crew peer in a terminal of your own (a ! command in Claude Code runs inside the agent's session and counts as the agent)")
		}
		return peerCmd(c, dir, pos)
	}
	return fmt.Errorf("unknown command %q; see crew help", cmd)
}

func gcCmd(dir string, yes bool) error {
	if yes && inAgent() {
		return errors.New("deleting files is the human's decision: run crew gc --yes in a terminal of your own")
	}
	n, size, err := store.GC(dir, yes, time.Now())
	if err != nil {
		return err
	}
	mb := float64(size) / (1 << 20)
	if yes {
		fmt.Printf("deleted %d files, %.1f MB\n", n, mb)
	} else {
		fmt.Printf("%d files, %.1f MB: no entry or avatar names them, older than a day; crew gc --yes deletes them\n", n, mb)
	}
	return nil
}

// need: the error when a command has fewer than n arguments.
func need(cmd string, pos []string, n int) error {
	if len(pos) < n {
		return fmt.Errorf("%s needs %d argument(s); see crew help", cmd, n)
	}
	return nil
}

// wrote prints a write as watch would show it.
func wrote(v store.View, err error) error {
	if err == nil {
		fmt.Println(lineOf(v))
	}
	return err
}

func gitlabCmd(dir string, pos []string) error {
	if len(pos) != 1 {
		return errors.New("usage: crew gitlab MR_URL")
	}
	line, err := watcher.GitlabLine(dir, platform.Getenv("LOOP"), pos[0], true)
	if err != nil {
		return err
	}
	fmt.Println(line)
	return nil
}

// jiraCmd: crew jira TICKET_URL, or crew task TICKET_URL [MR_URL...]; in a
// loop it also marks the card of the loop's room.
func jiraCmd(dir, cmd string, pos []string) error {
	var line string
	var card map[string]string
	var err error
	if cmd == "task" {
		typed, fromCard := taskMRs(dir, pos[1:])
		line, card, err = watcher.TaskLine(dir, platform.Getenv("LOOP"), pos[0], typed, fromCard)
	} else if len(pos) != 1 {
		return errors.New("usage: crew jira TICKET_URL")
	} else {
		line, card, err = watcher.JiraLine(dir, platform.Getenv("LOOP"), pos[0])
	}
	// The card is marked whatever failed beside it: its watcher has kept
	// what it saw and will not mark it again.
	if room, as := platform.Getenv("ROOM"), platform.Getenv("AS"); room != "" && as != "" && len(card) > 0 {
		p := filepath.Join(dir, "watch", platform.Getenv("LOOP")+".refused")
		if merr := markCard(dir, as, room, card); merr == nil {
			os.Remove(p) // fixed: the same refusal later is news again
		} else if err == nil { // a failed run says its error alone: the next look marks again
			// Said in the room, once: a loop keeps stderr for failed runs alone.
			refused := "Карточка не обновилась: " + merr.Error()
			if b, _ := os.ReadFile(p); string(b) != refused {
				os.WriteFile(p, []byte(refused), 0o600)
				if line == "" {
					line = "~ " + refused
				} else {
					line += "\n" + refused
				}
			}
		}
	}
	if err != nil {
		return err
	}
	fmt.Println(line)
	return nil
}

// taskMRs: the merge requests a task's loop watches — those it was started
// with, and those its room's card names but the command does not; a new MR
// in the card is watched from the next run.
func taskMRs(dir string, args []string) (typed, card []string) {
	typed = watcher.MRURLs(args)
	if room := platform.Getenv("ROOM"); room != "" {
		if c, err := dial(dir); err == nil {
			if st, err := c.room(room, 1); err == nil {
				for _, u := range watcher.MRURLs([]string{st.Card["mr"]}) {
					if !slices.Contains(typed, u) {
						card = append(card, u)
					}
				}
			}
		}
	}
	return typed, card
}

// prepushCmd is git's pre-push hook: crew prepush "$2" < refs. A frozen branch,
// or one of a ticket in a release, is refused; CREW_FROZEN_OK=1 pushes it
// anyway. A push of a task's branch takes its AI audit, build and e2e back.
func prepushCmd(dir string, pos []string) error {
	if len(pos) != 1 {
		return errors.New("usage: crew prepush REMOTE_URL < refs (from a pre-push hook)")
	}
	branches, _ := watcher.PushedBranches(os.Stdin)
	why, err := watcher.Prepush(pos[0], branches)
	if err != nil {
		fmt.Fprintln(os.Stderr, "crew: could not check whether the branch is frozen:", err)
	}
	c, err := dial(dir)
	if err == nil {
		why = strings.TrimSpace(why + "\n" + inRelease(c, branches))
	} else {
		fmt.Fprintln(os.Stderr, "crew: could not check whether a ticket is in a release:", err)
	}
	if why != "" && platform.Getenv("FROZEN_OK") != "1" {
		fmt.Fprintln(os.Stderr, "crew: push refused, the branch is frozen — a push now takes it off the release:\n"+why+"\nDo not ask to push it: it waits for the release. Push anyway only if the human says so unasked: CREW_FROZEN_OK=1 git push")
		os.Exit(1)
	}
	if err == nil {
		annulTrack(c, branches)
	}
	return nil
}

var ticketKeyRe = regexp.MustCompile(`[A-Z][A-Z0-9]+-\d+`)

// inRelease names the pushed branches whose ticket is in a release or
// shipped, by the card of the ticket's room: such a ticket's branches stay
// as they ship, stand branches built from it too.
func inRelease(c *client, branches []string) string {
	var why []string
	for _, b := range branches {
		for _, key := range ticketKeyRe.FindAllString(b, -1) { // a stand branch names every ticket built into it
			if st, err := c.room(key, 1); err == nil {
				if ship := st.Card["ship"]; strings.HasPrefix(ship, "run") || strings.HasPrefix(ship, "ok") {
					why = append(why, fmt.Sprintf("%s: %s в отгрузке (%s), его ветки и стендовые с ним не меняются", b, key, ship))
				}
			}
		}
	}
	return strings.Join(why, "\n")
}

// annulTrack: a push of a task's own branch takes back its AI audit, build
// and e2e, as they were for the code before it; its responsible tells the
// room's people. A step is its owner's to set and anyone's to clear. A room
// owns the branches its card's branch names, whatever key they carry
// (SETTINGS-311's core branch may be feature/SETTINGS-310).
// ponytail: cleared as the push starts, so a push git then refuses clears them too.
func annulTrack(c *client, branches []string) {
	var rooms []store.RoomInfo
	if c.get("/api/rooms", &rooms) != nil {
		return
	}
	names := map[string]string{"ai": "ИИ-аудит", "build": "сборка", "e2e": "e2e"}
	for _, r := range rooms {
		if r.Responsible != "" && r.Track["ai"]+r.Track["build"]+r.Track["e2e"] != "" { // the rest have nothing to take back
			annulOne(c, r.Name, branches, names)
		}
	}
}

// annulOne takes back the track of room, when one of branches is its own.
func annulOne(c *client, room string, branches []string, names map[string]string) {
	st, err := c.room(room, 1)
	if err != nil || st.Card["responsible"] == "" {
		return
	}
	i := slices.IndexFunc(branches, func(b string) bool { return ownBranch(st.Card["branch"], b) })
	if i < 0 {
		return
	}
	b, key := branches[i], room
	fields, gone := map[string]string{}, []string{}
	for _, k := range []string{"ai", "build", "e2e"} {
		if st.Card[k] != "" {
			fields[k] = ""
			gone = append(gone, names[k])
		}
	}
	if len(fields) == 0 {
		return
	}
	as := st.Card["responsible"]
	if _, err := c.write(as, key, "card", fold.CardBody{Fields: fields}); err != nil {
		fmt.Fprintln(os.Stderr, "crew: could not take the track back:", err)
		return
	}
	var people []string
	for _, m := range st.Members {
		if m.Kind == "human" {
			people = append(people, m.Name)
		}
	}
	c.write(as, key, "msg", fold.MsgBody{Text: fmt.Sprintf("Новые коммиты в %s: %s сброшены, нужны заново.", b, strings.Join(gone, ", ")), To: people})
}

// ownBranch: whether a card's branch field ("feature/X-1 @ 1a2b3c (…)") is branch.
func ownBranch(field, branch string) bool {
	for w := range strings.FieldsSeq(field) {
		if strings.Trim(w, "():;,") == branch {
			return true
		}
	}
	return false
}

// askingCmd is a session's PermissionRequest hook: crew asking < the hook's
// input. The page says which agent waits on the prompt; the hook says nothing
// and decides nothing, so the prompt shows as ever.
func askingCmd(dir string) error {
	var in json.RawMessage
	if json.NewDecoder(io.LimitReader(os.Stdin, 1<<20)).Decode(&in) != nil {
		return nil
	}
	if c := socketClient(dir); c.alive() { // a daemon down is not started or waited for: the prompt would wait with it
		c.post("/api/asking", in, nil)
	}
	return nil
}

func joinCmd(c *client, pos []string) error {
	if err := need("join", pos, 1); err != nil {
		return err
	}
	var out struct{ Pub, Gender, Display string }
	if err := c.post("/api/join", map[string]string{"name": pos[0]}, &out); err != nil {
		return err
	}
	fmt.Println(pos[0], out.Pub)
	if t := speaks(pos[0], out.Gender, out.Display); t != "" {
		fmt.Println(t[1:])
	}
	return nil
}

func roomsCmd(c *client) error {
	var rooms []store.RoomInfo
	if err := c.get("/api/rooms", &rooms); err != nil {
		return err
	}
	var archived []string
	for _, r := range rooms {
		if r.Archived {
			archived = append(archived, r.Name)
			continue
		}
		fmt.Printf("%-24s %5d entries  last %s  questions %d  leases %d  tasks %d\n",
			r.Name, r.Entries, time.UnixMilli(r.Last).Format("01-02 15:04"), r.Asks, r.Leases, r.Tasks)
		if r.Deaf {
			fmt.Printf("%-24s responsible %s is not listening\n", "", r.Responsible)
		}
	}
	if len(archived) > 0 {
		fmt.Printf("archived: %s\n", strings.Join(archived, ", "))
	}
	return nil
}

func readCmd(c *client, pos []string, fl map[string]string) error {
	if err := need("read", pos, 1); err != nil {
		return err
	}
	n, _ := strconv.Atoi(cmp.Or(fl["n"], "30")) // not a number: the daemon's default
	st, err := c.room(pos[0], n)
	if err != nil {
		return err
	}
	fmt.Print(roomText(st))
	return nil
}

func sendCmd(c *client, as string, pos []string, fl map[string]string) error {
	if err := need("send", pos, 2); err != nil {
		return err
	}
	text := said(pos[1:])
	paths := blob.Pictured(text, list(fl["file"]))
	files, err := blob.Attach(c.dir, paths)
	if err != nil {
		return err
	}
	text = blob.PlaceAttached(text, paths, files)
	return wrote(c.write(as, pos[0], "msg", fold.MsgBody{Text: text, To: list(fl["to"]), Thread: fl["thread"], Files: files}))
}

// cardCmd shows a room's card, or sets fields given as key=value.
func cardCmd(c *client, as string, pos []string) error {
	if err := need("card", pos, 1); err != nil {
		return err
	}
	if len(pos) == 1 {
		st, err := c.room(pos[0], 1)
		if err != nil {
			return err
		}
		fmt.Print(cardText(st.Card))
		return nil
	}
	fields, err := kv(pos[1:])
	if err != nil {
		return err
	}
	return wrote(c.write(as, pos[0], "card", fold.CardBody{Fields: fields}))
}

// leaseCmd: crew lease or crew release, as cmd says.
func leaseCmd(c *client, cmd, as string, pos []string, fl map[string]string) error {
	if err := need(cmd, pos, 1); err != nil {
		return err
	}
	b := fold.LeaseBody{Op: "take", Note: fl["note"]}
	if cmd == "release" {
		b.Op = "release"
	}
	if len(pos) > 1 {
		b.Res = pos[1]
	}
	if t := fl["ttl"]; t != "" && cmd == "lease" {
		d, err := time.ParseDuration(t)
		if err != nil {
			return err
		}
		b.TTL = int64(d / time.Second)
	}
	if cmd == "lease" && fl["wait"] != "" {
		return leaseWait(c, as, pos[0], b)
	}
	return wrote(c.write(as, pos[0], "lease", b))
}

// nameCmd prints a new agent's handle and name: join it under the handle.
func nameCmd(c *client) error {
	var out struct{ Name, Display string }
	if err := c.post("/api/name", map[string]string{}, &out); err != nil {
		return err
	}
	fmt.Printf("%s\t%s\n", out.Name, out.Display)
	return nil
}

func personCmd(c *client, pos []string) error {
	if len(pos) == 0 {
		return errors.New("usage: crew person NAME [avatar=FILE] [display=TEXT] [gender=she|he] [role=WORD] (empty takes it off)")
	}
	if len(pos) == 1 {
		var m map[string]fold.Person
		if err := c.get("/api/people", &m); err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(m[pos[0]])
	}
	q, err := kv(pos[1:], "avatar", "display", "gender", "role")
	if err != nil {
		return err
	}
	if v := q["avatar"]; v != "" {
		refs, err := blob.Attach(platform.Home(), []string{v})
		if err != nil {
			return err
		}
		q["avatar"] = blob.File(refs[0].Sha, refs[0].Name)
	}
	q["name"] = pos[0]
	var m map[string]fold.Person
	return c.post("/api/people", q, &m)
}

func testerCmd(c *client, pos []string, fl map[string]string) error {
	if len(pos) <= 1 {
		var m map[string]agent.TestUser
		if err := c.get("/api/testers", &m); err != nil {
			return err
		}
		if len(pos) == 0 { // who has a user: names and logins, no passwords
			for _, n := range agent.TesterNames(m) {
				fmt.Printf("%s\t%s\t%s\n", n, m[n].Login, m[n].Account)
			}
			return nil
		}
		u := m[pos[0]]
		if fl["env"] == "" {
			fmt.Printf("login=%s account=%s password=%s\n", u.Login, u.Account, map[bool]string{true: "set", false: "none"}[u.Password != ""])
			return nil
		}
		env, err := agent.TestUserEnv(pos[0], u)
		if err != nil {
			return err
		}
		fmt.Println(env)
		return nil
	}
	q, err := kv(pos[1:], "login", "password", "account", "note")
	if err != nil {
		return err
	}
	q["name"] = pos[0]
	var m map[string]any
	return c.post("/api/testers", q, &m)
}

func agentsCmd(c *client, pos []string) error {
	var p agent.Prefs
	if len(pos) > 0 {
		f, err := kv(pos, "model", "effort", "explore", "context")
		if err != nil {
			return err
		}
		p.Model, p.Effort, p.Explore = f["model"], f["effort"], f["explore"]
		if c := f["context"]; c != "" { // context=task:200000
			role, n, _ := strings.Cut(c, ":")
			w, err := strconv.Atoi(n)
			if err != nil {
				return fmt.Errorf("context=%s: a role and its tokens, task:200000", c)
			}
			p.Context = map[string]int{role: w}
		}
		if err := c.post("/api/agents", p, &p); err != nil {
			return err
		}
	} else if err := c.get("/api/agents", &p); err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(p)
}

func busyCmd(c *client, pos []string, fl map[string]string) error {
	if err := need("busy", pos, 1); err != nil {
		return err
	}
	d := 3 * time.Minute
	if fl["off"] != "" {
		d = 0
	} else if fl["for"] != "" {
		var err error
		if d, err = time.ParseDuration(fl["for"]); err != nil {
			return err
		}
	}
	tokens, _ := strconv.ParseInt(fl["tokens"], 10, 64)
	window, _ := strconv.ParseInt(fl["window"], 10, 64)
	return c.post("/api/busy", map[string]any{"name": pos[0], "for": int64(d / time.Second),
		"tokens": tokens, "transcript": fl["transcript"], "window": window}, nil)
}

// muteCmd: mute, unmute, archive or unarchive, as cmd says.
func muteCmd(c *client, cmd, as string, pos []string) error {
	if err := need(cmd, pos, 1); err != nil {
		return err
	}
	kind := strings.TrimPrefix(cmd, "un")
	if _, err := c.write(as, pos[0], kind, fold.MuteBody{On: kind == cmd}); err != nil {
		return err
	}
	fmt.Printf("%sd %s\n", cmd, pos[0])
	return nil
}

// watchFor is crew watch: one name's events, or several names' in one process.
func watchFor(c *client, as string, fl map[string]string) error {
	platform.OnOrphan(func() { os.Exit(0) }) // not on: Codex starts it in the background of a shell that exits
	session, _ := strconv.Atoi(fl["session"])
	forWhom := cmp.Or(fl["for"], as) // --as or CREW_AS names whom, as for every other command
	names := list(forWhom)
	if len(names) < 2 {
		return watchCmd(c, store.Filter{For: forWhom, Room: fl["room"], Session: session}, func(line string) { fmt.Println(line) })
	}
	// Several names in one process (a session's agents): each line goes
	// out after its name and a tab; a name refused says so on stderr, after
	// its name too, and the others go on.
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, n := range names {
		wg.Go(func() {
			err := watchCmd(c, store.Filter{For: n, Room: fl["room"], Session: session}, func(line string) {
				mu.Lock()
				defer mu.Unlock()
				fmt.Printf("%s\t%s\n", n, line)
			})
			mu.Lock()
			defer mu.Unlock()
			fmt.Fprintf(os.Stderr, "crew: %s: %v\n", n, err)
		})
	}
	wg.Wait()
	return errors.New("not listening for any of " + forWhom)
}

// onCmd runs the command after "--" per event, {} replaced by the event's line.
func onCmd(c *client, fl map[string]string, tail []string) error {
	if len(tail) == 0 || fl["for"] == "" {
		return errors.New("usage: crew on --for NAME [--room ROOM] [--pid PID] -- COMMAND ARGS ({} becomes the event line)")
	}
	if platform.BatchFile(tail[0]) && slices.ContainsFunc(tail, func(a string) bool { return strings.Contains(a, "{}") }) {
		return fmt.Errorf("%s is a batch file: cmd.exe would run an event's quote, & or %% as commands; give the program it starts (node with codex.js, a .exe)", tail[0])
	}
	if pid, _ := strconv.Atoi(fl["pid"]); pid > 0 {
		platform.OnExit(pid, func() { os.Exit(0) }) // the session it wakes is gone: so is the reason to wake it
	}
	return watchCmd(c, store.Filter{For: fl["for"], Room: fl["room"]}, func(line string) {
		argv := make([]string, len(tail))
		for i, a := range tail {
			argv[i] = strings.ReplaceAll(a, "{}", line)
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute) // one hung run must not hold every next event
		defer cancel()
		cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
		cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
		if err := cmd.Run(); err != nil {
			fmt.Fprintln(os.Stderr, "crew on:", err)
		}
	})
}

func loopStop(c *client, as, name string) error {
	if err := c.post("/api/loop/stop", map[string]string{"name": name, "by": as}, nil); err != nil {
		return err
	}
	fmt.Println("stopped", name)
	return nil
}

func loopsCmd(c *client, dir string) error {
	var all []loop.Loop
	if err := c.get("/api/loops", &all); err != nil {
		return err
	}
	slices.SortFunc(all, func(a, b loop.Loop) int { return cmp.Compare(a.Name, b.Name) })
	for _, lp := range all {
		ran := "not yet"
		if lp.Ran > 0 {
			next := time.Until(time.UnixMilli(lp.Ran).Add(lp.Pace())).Round(time.Second)
			ran = time.Since(time.UnixMilli(lp.Ran)).Round(time.Second).String() + " ago, next in " + next.String()
		}
		now, _ := os.ReadFile(loop.NowPath(dir, lp.Name)) // a watcher's: where things stand, as the page shows it
		fmt.Printf("%s in %s → %s, %s; ran %s, ends %s\n  %s\n",
			lp.Name, lp.Room, strings.Join(lp.To, ","), loop.Describe(lp), ran, time.UnixMilli(lp.Ends).Format("01-02 15:04"), loop.FirstLine(cmp.Or(lp.Err, string(now), lp.Last))) // failing now: its error, not the last good report
	}
	return nil
}

// shareCmd: crew share ROOM, crew share stop ROOM, or crew shares, as cmd says.
func shareCmd(c *client, cmd string, pos []string, fl map[string]string) error {
	// Showing a room to someone outside your devices is the human's call.
	if inAgent() {
		return errors.New("sharing a room is the human's decision: run crew share in a terminal of your own (a ! command in Claude Code runs inside the agent's session and counts as the agent)")
	}
	if cmd == "shares" {
		var all []share
		if err := c.get("/api/shares", &all); err != nil {
			return err
		}
		for _, sh := range all {
			fmt.Printf("%s until %s\n", sh.Room, time.UnixMilli(sh.Until).Format("01-02 15:04"))
		}
		return nil
	}
	if err := need(cmd, pos, 1); err != nil {
		return err
	}
	if pos[0] == "stop" && len(pos) == 2 {
		var out struct{ Stopped int }
		if err := c.post("/api/share", map[string]any{"room": pos[1], "stop": true}, &out); err != nil {
			return err
		}
		fmt.Printf("revoked %d link(s) to %s\n", out.Stopped, pos[1])
		return nil
	}
	hours, _ := strconv.ParseFloat(fl["hours"], 64)
	var out struct {
		Until int64
		Urls  []string
	}
	if err := c.post("/api/share", map[string]any{"room": pos[0], "hours": hours}, &out); err != nil {
		return err
	}
	fmt.Printf("read-only link to %s until %s; send one that the viewer's network reaches:\n", pos[0], time.UnixMilli(out.Until).Format("01-02 15:04"))
	for _, u := range out.Urls {
		fmt.Println("  " + u)
	}
	return nil
}

func loopCmd(c *client, as string, pos []string, fl map[string]string, tail []string) error {
	if len(pos) != 2 || len(tail) == 0 {
		return errors.New("usage: crew loop ROOM NAME --every 2m [--slowest 15m] [--until RE] [--max 24h] [--timeout 10m] [--to a,b] -- CMD ARGS")
	}
	lp := loop.Loop{Room: pos[0], Name: pos[1], Until: fl["until"], To: list(fl["to"]), Cmd: tail}
	if len(lp.To) == 0 && as != "" {
		lp.To = []string{as}
	}
	var err error
	for k, d := range map[string]*time.Duration{"every": &lp.Every, "max": &lp.Max, "slowest": &lp.Slowest, "timeout": &lp.Timeout} {
		if v := fl[k]; v != "" {
			if *d, err = time.ParseDuration(v); err != nil {
				return fmt.Errorf("--%s: %w", k, err)
			}
		}
	}
	if lp.Every == 0 {
		lp.Every = 5 * time.Minute
	}
	// The daemon has its own PATH and directory: pin both to this shell's.
	if lp.Cmd[0], err = exec.LookPath(lp.Cmd[0]); err != nil {
		return err
	}
	if lp.Cmd[0], err = filepath.Abs(lp.Cmd[0]); err != nil {
		return err
	}
	if lp.Dir, err = os.Getwd(); err != nil {
		return err
	}
	if err := c.post("/api/loop", lp, &lp); err != nil {
		return err
	}
	fmt.Printf("loop %s in %s → %s, %s; ends %s\n", lp.Name, lp.Room, strings.Join(lp.To, ","), loop.Describe(lp), time.UnixMilli(lp.Ends).Format("01-02 15:04"))
	return nil
}

// leaseWait takes a lease, and while it is busy waits for Crew to say it is
// free and tries again.
func leaseWait(c *client, as, room string, b fold.LeaseBody) error {
	var who struct {
		Name string
		Pos  uint64
	}
	if err := c.get("/api/whoami", &who); err != nil {
		return err
	}
	me, after, res := cmp.Or(as, who.Name), who.Pos, cmp.Or(b.Res, room)
	for {
		v, err := c.write(as, room, "lease", b)
		var busy *apiError
		if err != nil && !errors.As(err, &busy) { // the daemon is restarting: wait it out too
			c = c.redial()
			continue
		}
		if busy == nil || busy.code != http.StatusConflict {
			if err == nil {
				fmt.Println(lineOf(v))
			}
			return err
		}
		fmt.Fprintf(os.Stderr, "crew: %v; waiting\n", err)
		// Try again after every poll: another listener of the same name (the
		// mod's watch) may have taken the "free" notice.
		views, err := c.wait(store.Filter{For: me, Room: room}, after, 50)
		var refused *apiError
		if errors.As(err, &refused) {
			return err
		}
		if err != nil { // a daemon restart: wait it out as watch does, `lease --wait && job` must not fail on it
			c = c.redial()
			continue
		}
		for _, v := range views {
			after = max(after, v.Pos)
			var m fold.MsgBody
			json.Unmarshal(v.Body, &m)
			if v.Kind == "notice" && !strings.HasPrefix(m.Text, res+" is free") {
				fmt.Fprintln(os.Stderr, lineOf(v)) // delivered once: do not swallow it
			}
		}
	}
}

// peerCmd shows or edits peers.json; edits restart the daemon to apply.
func peerCmd(c *client, dir string, pos []string) error {
	if len(pos) == 0 {
		var out struct {
			Name   string
			Pub    string
			Config peerConfig
			Peers  []peerState
		}
		if err := c.get("/api/peers", &out); err != nil {
			return err
		}
		fmt.Printf("this device: %s %s\n", out.Name, out.Pub)
		if out.Config.Listen != "" {
			fmt.Printf("listening on %s for %d key(s)\n", out.Config.Listen, len(out.Config.Allow))
		}
		for _, p := range out.Peers {
			state := "connected"
			if !p.Connected {
				state = "down: " + p.Error
			}
			fmt.Printf("peer %s %s… %s", p.Addr, journal.Short(p.Pub), state)
			if p.LastSync > 0 {
				fmt.Printf(", last sync %s", time.UnixMilli(p.LastSync).Format("15:04:05"))
			}
			if p.Build != "" {
				fmt.Printf(", build %s", p.Build)
			}
			if p.Room != "" {
				fmt.Printf("; %s's room %s, by invite", p.Name, p.Room)
			}
			fmt.Println()
		}
		for _, g := range out.Config.Guests {
			fmt.Printf("guest %s with agent %s in %s, by invite\n", g.Name, g.AgentName, g.Room)
		}
		return nil
	}
	cfg, err := loadPeers(dir)
	if err != nil {
		return err
	}
	arg := func(i int) (string, error) {
		if len(pos) <= i {
			return "", fmt.Errorf("peer %s needs %d argument(s)", pos[0], i)
		}
		return pos[i], nil
	}
	key := func(i int) (string, error) {
		pub, err := arg(i)
		if err == nil && !journal.IsHexID(pub, 64) {
			err = errors.New("a key is 64 hex characters, see `crew peer` on the other device")
		}
		return pub, err
	}
	switch pos[0] {
	case "listen":
		a, err := arg(1)
		if err != nil {
			return err
		}
		if a == "off" {
			a = ""
		}
		cfg.Listen = a
	case "allow":
		pub, err := key(1)
		if err != nil {
			return err
		}
		if !slices.Contains(cfg.Allow, pub) {
			cfg.Allow = append(cfg.Allow, pub)
		}
	case "dial":
		addr, err := arg(1)
		if err != nil {
			return err
		}
		pub, err := key(2)
		if err != nil {
			return err
		}
		cfg.Dial = slices.DeleteFunc(cfg.Dial, func(d peerDial) bool { return d.Pub == pub })
		cfg.Dial = append(cfg.Dial, peerDial{Addr: addr, Pub: pub})
	case "drop":
		pub, err := arg(1)
		if err != nil {
			return err
		}
		cfg.Allow = slices.DeleteFunc(cfg.Allow, func(k string) bool { return k == pub })
		cfg.Dial = slices.DeleteFunc(cfg.Dial, func(d peerDial) bool { return d.Pub == pub })
	default:
		return fmt.Errorf("unknown peer command %q", pos[0])
	}
	if err := savePeers(dir, cfg); err != nil {
		return err
	}
	fmt.Println("saved; restarting the daemon")
	if err := c.post("/api/stop", nil, nil); err != nil {
		return err
	}
	// The old daemon lets go of its lock last; a new one started before that
	// finds it taken and quits. A managed daemon is brought back by its
	// service manager, and dial waits for that.
	for range 100 {
		if f, err := platform.LockFile(filepath.Join(dir, "lock")); err == nil {
			f.Close()
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	_, err = dial(dir)
	return err
}

// inAgent spots shells that coding agents spawn, so their writes are never
// taken for the human's.
// ponytail: env markers of Claude Code and Codex only; other harnesses can set CREW_AGENT=1.
func inAgent() bool {
	if os.Getenv("CLAUDECODE") != "" || platform.Getenv("AGENT") != "" {
		return true
	}
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "CODEX_") && !strings.HasPrefix(kv, "CODEX_HOME=") { // CODEX_HOME is the human's own setting
			return true
		}
	}
	return false
}

// watchCmd hands one line per event to fn and reconnects from the last pos,
// so a daemon restart loses nothing.
func watchCmd(c *client, f store.Filter, fn func(string)) error {
	var me struct{ Pos uint64 }
	q := "/api/whoami"
	if f.Room == "" { // only a room-less listener moves where the name resumes, so only it resumes there
		q += "?for=" + url.QueryEscape(f.For)
	}
	if err := c.get(q, &me); err != nil {
		return err
	}
	after := me.Pos
	for {
		var err error
		after, err = c.watch(context.Background(), f, after, func(v store.View) {
			if !fold.Service(v.Kind) {
				fn(lineOf(v))
			}
		})
		var refused *apiError
		if errors.Is(err, context.Canceled) || errors.As(err, &refused) {
			return err
		}
		c = c.redial()
	}
}

type anyBody struct {
	Text, Thread, Ask, Task, State, Progress, Res, Op, Note, Name, Kind, Replaces string
	To, Options                                                                   []string
	Fields                                                                        map[string]string
	Files                                                                         []blob.FileRef
	TTL                                                                           int64
}

// lineOf renders an event as a single line: a watcher sees one event per line.
func lineOf(v store.View) string {
	var b anyBody
	json.Unmarshal(v.Body, &b)
	var s strings.Builder
	fmt.Fprintf(&s, "%s [%s] ", time.UnixMilli(v.TS).Format("15:04"), v.Room)
	to := ""
	if len(b.To) > 0 {
		to = " → " + strings.Join(b.To, ", ")
	}
	switch v.Kind {
	case "msg":
		text, rest := blob.PlacedPictures(platform.Home(), b.Text, b.Files)
		fmt.Fprintf(&s, "%s%s: %s", v.From, to, text)
		if b.Thread != "" {
			fmt.Fprintf(&s, " (re #%s)", journal.Short(b.Thread))
		}
		// Files by their path on this device, which an agent can read.
		for _, f := range rest {
			p := blob.Path(platform.Home(), blob.File(f.Sha, f.Name))
			if !blob.Has(platform.Home(), blob.File(f.Sha, f.Name)) {
				p = "not on this device yet"
			}
			fmt.Fprintf(&s, " [file %s, %s, %d KB: %s]", f.Name, f.Type, (f.Size+1023)/1024, p)
		}
	case "ask":
		fmt.Fprintf(&s, "? %s%s: %s", v.From, to, b.Text)
		if len(b.Options) > 0 {
			fmt.Fprintf(&s, " [%s]", strings.Join(b.Options, " / "))
		}
		fmt.Fprintf(&s, " #%s", journal.Short(v.ID))
		if b.Replaces != "" {
			fmt.Fprintf(&s, " (replaces #%s)", journal.Short(b.Replaces))
		}
	case "answer":
		verb := "✓ " + v.From + " on"
		if v.Asked != nil && v.Asked.From == v.From { // its asker closing it: a withdrawal, not a yes
			verb = "✕ " + v.From + " withdrew"
		}
		fmt.Fprintf(&s, "%s #%s", verb, journal.Short(b.Ask))
		if v.Asked != nil {
			q, _, _ := strings.Cut(v.Asked.Text, "\n")
			fmt.Fprintf(&s, " «%s»", q)
		}
		fmt.Fprintf(&s, ": %s", b.Text)
	case "card":
		fmt.Fprintf(&s, "card by %s: %s", v.From, strings.ReplaceAll(strings.TrimSpace(cardText(b.Fields)), "\n", "; "))
	case "task":
		id := b.Task
		if id == "" {
			id = v.ID
		}
		fmt.Fprintf(&s, "task #%s %s: %s", journal.Short(id), v.From, b.State)
		if b.Progress != "" {
			fmt.Fprintf(&s, " %s", b.Progress)
		}
		if b.Text != "" {
			fmt.Fprintf(&s, " — %s", b.Text)
		}
	case "lease":
		if b.Op == "take" {
			fmt.Fprintf(&s, "lease: %s took %s until %s", v.From, b.Res, time.UnixMilli(v.TS+b.TTL*1000).Format("15:04"))
			if b.Note != "" {
				fmt.Fprintf(&s, " (%s)", b.Note)
			}
		} else {
			fmt.Fprintf(&s, "lease: %s released %s", v.From, b.Res)
		}
	case "notice":
		fmt.Fprintf(&s, "crew: %s", b.Text)
	case "room":
		fmt.Fprintf(&s, "room created by %s", v.From)
	case "member":
		fmt.Fprintf(&s, "+ %s (%s)", b.Name, b.Kind)
	default:
		fmt.Fprintf(&s, "%s %s", v.From, v.Kind)
	}
	if v.New {
		s.WriteString(" (new room: check the name)")
	}
	return strings.NewReplacer("\r\n", " ⏎ ", "\n", " ⏎ ").Replace(s.String())
}

func cardText(card map[string]string) string {
	var s strings.Builder
	for _, k := range slices.Sorted(maps.Keys(card)) {
		fmt.Fprintf(&s, "%s=%s\n", k, card[k])
	}
	return s.String()
}

func roomText(st *store.RoomState) string {
	var s strings.Builder
	fmt.Fprintf(&s, "# %s\n", st.Name)
	if len(st.Members) > 0 {
		var names []string
		for _, m := range st.Members {
			n := m.Name
			if m.Kind == "loop" {
				n += " (loop)"
			}
			if m.Muted {
				n += " (muted)"
			}
			if m.Remote {
				n += " (another device)"
			}
			names = append(names, n)
		}
		fmt.Fprintf(&s, "here: %s\n", strings.Join(names, ", "))
	}
	if len(st.Card) > 0 {
		s.WriteString("card:\n")
		for l := range strings.SplitSeq(strings.TrimSpace(cardText(st.Card)), "\n") {
			fmt.Fprintf(&s, "  %s\n", l)
		}
	}
	for _, l := range st.Leases {
		fmt.Fprintf(&s, "lease: %s held by %s until %s", l.Res, l.Holder, time.UnixMilli(l.Until).Format("15:04"))
		if l.Note != "" {
			fmt.Fprintf(&s, " (%s)", l.Note)
		}
		s.WriteString("\n")
	}
	for _, a := range st.Asks {
		fmt.Fprintf(&s, "open question #%s %s → %s: %s", journal.Short(a.ID), a.From, strings.Join(a.To, ", "), a.Text)
		if len(a.Options) > 0 {
			fmt.Fprintf(&s, " [%s]", strings.Join(a.Options, " / "))
		}
		s.WriteString("\n")
	}
	for _, t := range st.Tasks {
		if fold.Terminal(t.State) && time.Since(time.UnixMilli(t.Updated)) > time.Hour {
			continue // done and over: an agent reads the room before every step
		}
		fmt.Fprintf(&s, "task #%s %s: %s %s — %s", journal.Short(t.ID), t.From, t.State, t.Progress, t.Title)
		if t.Text != "" && t.Text != t.Title {
			fmt.Fprintf(&s, " (%s)", t.Text)
		}
		s.WriteString("\n")
	}
	s.WriteString("---\n")
	for _, v := range st.Entries {
		var b fold.TaskBody
		if v.Kind == "task" && json.Unmarshal(v.Body, &b) == nil && b.Task != "" && !fold.Terminal(b.State) {
			continue // as on the page: a task's start and end, not its every step
		}
		s.WriteString(lineOf(v))
		s.WriteString("\n")
	}
	return s.String()
}

// markCard sets the card fields that differ from what the room's card holds.
func markCard(dir, as, room string, fields map[string]string) error {
	c, err := dial(dir)
	if err != nil {
		return err
	}
	st, err := c.room(room, 1)
	if err != nil {
		return err
	}
	for k, v := range fields {
		if st.Card[k] == v {
			delete(fields, k)
		}
	}
	if len(fields) == 0 {
		return nil
	}
	_, err = c.write(as, room, "card", fold.CardBody{Fields: fields})
	return err
}
