// Package cli is crew's command line: Run takes the arguments after the
// program's name, as cmd/crew hands them over.
package cli

import (
	"github.com/rasa04/crew/internal/flow"
	"github.com/rasa04/crew/internal/mcp"

	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	"github.com/rasa04/crew/internal/api"
	"github.com/rasa04/crew/internal/blob"
	"github.com/rasa04/crew/internal/client"
	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/journal"
	"github.com/rasa04/crew/internal/loop"
	"github.com/rasa04/crew/internal/peer"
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
  crew context TRANSCRIPT                   how full a Claude Code transcript's context is: its last reply's input tokens, 0 unknown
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
  crew loop NAME -- CMD ARGS                give a running loop another command; its pace, what it said and saw stay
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
  crew peer invite                          a code another device of yours joins by: once, within 15 minutes
  crew peer join CODE                       join the device that gave CODE; its other devices count as yours too
  crew peer allow PUB | dial ADDR PUB | drop PUB
  crew scheme [--root DIR]                  what a card's scheme=auto:DIR draws, as JSON: the rules agents under DIR load and use,
                                             Crew's packages, the devices; DIR defaults to the current one
  crew gc [--yes]                           files no entry or avatar names, older than a day: their count and size; --yes deletes them
  crew stop                                 stop the daemon (the next command starts it)
  crew serve                                run the daemon (other commands start it)

Writes go out as the local human unless --as NAME or CREW_AS names a joined agent.
Task states: submitted, working, input-required, completed, failed, canceled.
Data lives in $CREW_HOME or ~/.crew.`

// A command is one of crew's. A local one runs without the daemon; the rest
// dial it first, and a write among them is refused in an agent's shell
// that does not name itself. flags are those it takes, --as besides:
// another command's flag would be taken for nothing (crew lease --for 2h
// leases for 30m).
type command struct {
	flags []string
	local bool
	write bool
	run   func(x call) error
}

// call is a command line as Run reads it: the command's name, its
// positionals and flags, what follows "--" (a command of its own, not ours
// to parse) and the data directory; past the dial, the daemon's client and
// whom a write goes out as.
type call struct {
	name string
	pos  []string
	fl   map[string]string
	tail []string
	dir  string
	c    *client.Client
	as   string
}

// commands: crew's, by name; Run turns down an unknown one once the daemon
// is dialed.
var commands = map[string]command{
	"help":      {local: true, run: help},
	"-h":        {local: true, run: help},
	"--help":    {local: true, run: help},
	"version":   {local: true, run: version},
	"--version": {local: true, run: version},
	"serve": {local: true, run: func(x call) error {
		// A second daemon has nothing to do: exit cleanly, so a service
		// manager that restarts failures does not retry forever.
		if err := api.Serve(x.dir); errors.Is(err, platform.ErrLocked) {
			fmt.Fprintln(os.Stderr, "crew:", err)
		} else if err != nil {
			return err
		}
		return nil
	}},
	"gitlab":  {local: true, run: func(x call) error { return gitlabCmd(x.dir, x.pos) }},
	"jira":    {local: true, run: func(x call) error { return jiraCmd(x.dir, x.name, x.pos) }},
	"prepush": {local: true, run: func(x call) error { return prepushCmd(x.dir, x.pos) }},
	"asking":  {local: true, run: func(x call) error { return askingCmd(x.dir) }},
	"mcp":     {local: true, run: func(x call) error { return mcp.Run(x.dir) }},
	"gc":      {flags: []string{"yes"}, local: true, run: func(x call) error { return gcCmd(x.dir, x.fl["yes"] != "") }},
	// The mod asks before it wakes an idle subagent: one past its fresh-start mark starts anew from its journal.
	"context": {local: true, run: func(x call) error {
		if err := need(x.name, x.pos, 1); err != nil {
			return err
		}
		fmt.Println(agent.LastContext(x.pos[0]))
		return nil
	}},
	"ui": {run: func(x call) error {
		token, err := os.ReadFile(filepath.Join(x.dir, "ui.token"))
		if err != nil {
			return err
		}
		return platform.OpenURL("http://" + api.UIAddr() + "/?t=" + url.QueryEscape(strings.TrimSpace(string(token))))
	}},
	"join":  {run: func(x call) error { return joinCmd(x.c, x.pos) }},
	"rooms": {run: func(x call) error { return roomsCmd(x.c) }},
	"read":  {flags: []string{"n"}, run: func(x call) error { return readCmd(x.c, x.pos, x.fl) }},
	"send":  {flags: []string{"file", "to", "thread"}, write: true, run: func(x call) error { return sendCmd(x.c, x.as, x.pos, x.fl) }},
	"ask": {flags: []string{"options", "replaces", "to"}, write: true, run: func(x call) error {
		if err := need(x.name, x.pos, 2); err != nil {
			return err
		}
		return wrote(x.c.Write(x.as, x.pos[0], "ask", fold.AskBody{Text: said(x.pos[1:]), To: list(x.fl["to"]), Options: list(x.fl["options"]), Replaces: x.fl["replaces"]}))
	}},
	"answer": {write: true, run: func(x call) error {
		if err := need(x.name, x.pos, 2); err != nil {
			return err
		}
		return wrote(x.c.Write(x.as, "", "answer", fold.AnswerBody{Ask: x.pos[0], Text: said(x.pos[1:])}))
	}},
	"card": {write: true, run: func(x call) error { return cardCmd(x.c, x.as, x.pos) }},
	"task": {flags: []string{"id", "progress"}, write: true, run: func(x call) error {
		if err := need(x.name, x.pos, 2); err != nil {
			return err
		}
		return wrote(x.c.Write(x.as, x.pos[0], "task", fold.TaskBody{Task: x.fl["id"], State: x.pos[1], Progress: x.fl["progress"], Text: said(x.pos[2:])}))
	}},
	"lease":   {flags: []string{"note", "ttl", "wait"}, write: true, run: lease},
	"release": {write: true, run: lease},
	"name":    {run: func(x call) error { return nameCmd(x.c) }},
	"person":  {run: func(x call) error { return personCmd(x.c, x.pos) }},
	"tester":  {flags: []string{"env"}, run: func(x call) error { return testerCmd(x.c, x.pos, x.fl) }},
	"rights": {run: func(x call) error {
		var r fold.Rights
		if err := x.c.Get("/api/rights", &r); err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(r)
	}},
	"scheme": {flags: []string{"root"}, run: func(x call) error {
		root := x.fl["root"]
		if !strings.HasPrefix(root, "~") { // the daemon's own directory is not this shell's
			root, _ = filepath.Abs(root)
		}
		var raw json.RawMessage
		if err := x.c.Get("/api/scheme?root="+url.QueryEscape(root), &raw); err != nil {
			return err
		}
		var b bytes.Buffer
		json.Indent(&b, raw, "", "  ")
		fmt.Println(b.String())
		return nil
	}},
	"agents":    {run: func(x call) error { return agentsCmd(x.c, x.pos) }},
	"busy":      {flags: []string{"for", "off", "tokens", "transcript", "window"}, run: func(x call) error { return busyCmd(x.c, x.pos, x.fl) }},
	"mute":      {write: true, run: mute},
	"unmute":    {write: true, run: mute},
	"archive":   {write: true, run: mute},
	"unarchive": {write: true, run: mute},
	"watch":     {flags: []string{"for", "room", "session"}, run: func(x call) error { return watchFor(x.c, x.as, x.fl) }},
	"on":        {flags: []string{"for", "pid", "room"}, run: func(x call) error { return onCmd(x.c, x.fl, x.tail) }},
	"loop": {flags: []string{"every", "max", "slowest", "timeout", "to", "until"}, write: true, run: func(x call) error {
		if len(x.pos) == 2 && x.pos[0] == "stop" && len(x.tail) == 0 {
			return loopStop(x.c, x.as, x.pos[1])
		}
		if len(x.pos) == 1 && len(x.tail) > 0 && !slices.ContainsFunc([]string{"every", "max", "slowest", "timeout", "to", "until"}, func(k string) bool { return x.fl[k] != "" }) {
			return loopRepoint(x.c, x.pos[0], x.tail)
		}
		return loopCmd(x.c, x.as, x.pos, x.fl, x.tail)
	}},
	"loops":  {run: func(x call) error { return loopsCmd(x.c, x.dir) }},
	"share":  {flags: []string{"hours"}, run: share},
	"shares": {run: share},
	"stop":   {run: func(x call) error { return x.c.Post("/api/stop", nil, nil) }},
	"peer": {run: func(x call) error {
		// A peer gets every room and says who a participant is: like a share, the human's call.
		if len(x.pos) > 0 && inAgent() {
			return errors.New("choosing peers is the human's decision: run crew peer in a terminal of your own (a ! command in Claude Code runs inside the agent's session and counts as the agent)")
		}
		return peerCmd(x.c, x.dir, x.pos)
	}},
}

func help(call) error {
	fmt.Println(usage)
	return nil
}

func version(call) error {
	fmt.Println("crew", platform.Version())
	return nil
}

func lease(x call) error { return leaseCmd(x.c, x.name, x.as, x.pos, x.fl) }
func mute(x call) error  { return muteCmd(x.c, x.name, x.as, x.pos) }
func share(x call) error { return shareCmd(x.c, x.name, x.pos, x.fl) }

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

func Run(args []string) error {
	if len(args) == 0 {
		fmt.Println(usage)
		return nil
	}
	x := call{name: args[0]}
	if i := slices.Index(args, "--"); i > 0 {
		args, x.tail = args[:i], args[i+1:]
	}
	var err error
	if x.pos, x.fl, err = parseArgs(args[1:]); err != nil {
		return err
	}
	cmd, known := commands[x.name]
	for k := range x.fl {
		if k != "as" && !slices.Contains(cmd.flags, k) { // a typo of --until must not start a loop that never stops
			return fmt.Errorf("crew %s takes no --%s; see crew help", x.name, k)
		}
	}
	x.dir = platform.Home()
	// crew task TICKET_URL [MR_URL...] watches a task as crew jira does a
	// ticket, with no daemon; crew task ROOM STATE is a write, below. One
	// name, two commands: a case here, not a row of the table.
	if x.name == "task" && len(x.pos) > 0 && strings.Contains(x.pos[0], "://") {
		return jiraCmd(x.dir, x.name, x.pos)
	}
	if cmd.local {
		return cmd.run(x)
	}
	if x.c, err = client.Dial(x.dir); err != nil {
		return err
	}
	x.as = cmp.Or(x.fl["as"], platform.Getenv("AS"))
	if cmd.write && !(x.name == "card" && len(x.pos) == 1) && x.as == "" && inAgent() { // reading a card is anyone's
		return errors.New("this shell belongs to an agent session: pass --as <your session name> (after crew join); the human writes from a terminal or the page")
	}
	if !known {
		return fmt.Errorf("unknown command %q; see crew help", x.name)
	}
	return cmd.run(x)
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
		fmt.Println(client.Line(v))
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
		if c, err := client.Dial(dir); err == nil {
			if st, err := c.Room(room, 1); err == nil {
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
	c, err := client.Dial(dir)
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
func inRelease(c *client.Client, branches []string) string {
	var why []string
	for _, b := range branches {
		for _, key := range ticketKeyRe.FindAllString(b, -1) { // a stand branch names every ticket built into it
			if st, err := c.Room(key, 1); err == nil {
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
func annulTrack(c *client.Client, branches []string) {
	var rooms []store.RoomInfo
	if c.Get("/api/rooms", &rooms) != nil {
		return
	}
	f := flow.Load(flow.Config())
	if len(f.Clears) == 0 { // no Crew plugin's flow takes anything back
		return
	}
	for _, r := range rooms {
		if r.Responsible != "" && slices.ContainsFunc(f.Clears, func(k string) bool { return r.Track[k] != "" }) { // the rest have nothing to take back
			annulOne(c, r.Name, branches, f)
		}
	}
}

// annulOne takes back the track of room, when one of branches is its own.
func annulOne(c *client.Client, room string, branches []string, f flow.Flow) {
	st, err := c.Room(room, 1)
	if err != nil || st.Card["responsible"] == "" {
		return
	}
	i := slices.IndexFunc(branches, func(b string) bool { return ownBranch(st.Card["branch"], b) })
	if i < 0 {
		return
	}
	b, key := branches[i], room
	fields, gone := map[string]string{}, []string{}
	for _, k := range f.Clears {
		if st.Card[k] != "" {
			fields[k] = ""
			gone = append(gone, f.Label(k, "ru"))
		}
	}
	if len(fields) == 0 {
		return
	}
	as := st.Card["responsible"]
	if _, err := c.Write(as, key, "card", fold.CardBody{Fields: fields}); err != nil {
		fmt.Fprintln(os.Stderr, "crew: could not take the track back:", err)
		return
	}
	var people []string
	for _, m := range st.Members {
		if m.Kind == "human" {
			people = append(people, m.Name)
		}
	}
	c.Write(as, key, "msg", fold.MsgBody{Text: fmt.Sprintf("Новые коммиты в %s: %s сброшены, нужны заново.", b, strings.Join(gone, ", ")), To: people})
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
	if c := client.Socket(dir); c.Alive() { // a daemon down is not started or waited for: the prompt would wait with it
		c.Post("/api/asking", in, nil)
	}
	return nil
}

func joinCmd(c *client.Client, pos []string) error {
	if err := need("join", pos, 1); err != nil {
		return err
	}
	var out struct{ Pub, Gender, Display string }
	if err := c.Post("/api/join", map[string]string{"name": pos[0]}, &out); err != nil {
		return err
	}
	fmt.Println(pos[0], out.Pub)
	if t := mcp.Speaks(pos[0], out.Gender, out.Display); t != "" {
		fmt.Println(t[1:])
	}
	return nil
}

func roomsCmd(c *client.Client) error {
	var rooms []store.RoomInfo
	if err := c.Get("/api/rooms", &rooms); err != nil {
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

func readCmd(c *client.Client, pos []string, fl map[string]string) error {
	if err := need("read", pos, 1); err != nil {
		return err
	}
	n, _ := strconv.Atoi(cmp.Or(fl["n"], "30")) // not a number: the daemon's default
	st, err := c.Room(pos[0], n)
	if err != nil {
		return err
	}
	fmt.Print(client.RoomText(st))
	return nil
}

func sendCmd(c *client.Client, as string, pos []string, fl map[string]string) error {
	if err := need("send", pos, 2); err != nil {
		return err
	}
	text := said(pos[1:])
	paths := blob.Pictured(text, list(fl["file"]))
	files, err := blob.Attach(c.Dir, paths)
	if err != nil {
		return err
	}
	text = blob.PlaceAttached(text, paths, files)
	return wrote(c.Write(as, pos[0], "msg", fold.MsgBody{Text: text, To: list(fl["to"]), Thread: fl["thread"], Files: files}))
}

// cardCmd shows a room's card, or sets fields given as key=value.
func cardCmd(c *client.Client, as string, pos []string) error {
	if err := need("card", pos, 1); err != nil {
		return err
	}
	if len(pos) == 1 {
		st, err := c.Room(pos[0], 1)
		if err != nil {
			return err
		}
		fmt.Print(client.CardText(st.Card))
		return nil
	}
	fields, err := kv(pos[1:])
	if err != nil {
		return err
	}
	return wrote(c.Write(as, pos[0], "card", fold.CardBody{Fields: fields}))
}

// leaseCmd: crew lease or crew release, as cmd says.
func leaseCmd(c *client.Client, cmd, as string, pos []string, fl map[string]string) error {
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
	return wrote(c.Write(as, pos[0], "lease", b))
}

// nameCmd prints a new agent's handle and name: join it under the handle.
func nameCmd(c *client.Client) error {
	var out struct{ Name, Display string }
	if err := c.Post("/api/name", map[string]string{}, &out); err != nil {
		return err
	}
	fmt.Printf("%s\t%s\n", out.Name, out.Display)
	return nil
}

func personCmd(c *client.Client, pos []string) error {
	if len(pos) == 0 {
		return errors.New("usage: crew person NAME [avatar=FILE] [display=TEXT] [gender=she|he] [role=WORD] (empty takes it off)")
	}
	if len(pos) == 1 {
		var m map[string]fold.Person
		if err := c.Get("/api/people", &m); err != nil {
			return err
		}
		p := m[pos[0]]
		p.At = 0 // when it changed is the devices' to trade by
		return json.NewEncoder(os.Stdout).Encode(p)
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
	return c.Post("/api/people", q, &m)
}

func testerCmd(c *client.Client, pos []string, fl map[string]string) error {
	if len(pos) <= 1 {
		var m map[string]agent.TestUser
		if err := c.Get("/api/testers", &m); err != nil {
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
	return c.Post("/api/testers", q, &m)
}

func agentsCmd(c *client.Client, pos []string) error {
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
		if err := c.Post("/api/agents", p, &p); err != nil {
			return err
		}
	} else if err := c.Get("/api/agents", &p); err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(p)
}

func busyCmd(c *client.Client, pos []string, fl map[string]string) error {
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
	return c.Post("/api/busy", map[string]any{"name": pos[0], "for": int64(d / time.Second),
		"tokens": tokens, "transcript": fl["transcript"], "window": window}, nil)
}

// muteCmd: mute, unmute, archive or unarchive, as cmd says.
func muteCmd(c *client.Client, cmd, as string, pos []string) error {
	if err := need(cmd, pos, 1); err != nil {
		return err
	}
	kind := strings.TrimPrefix(cmd, "un")
	if _, err := c.Write(as, pos[0], kind, fold.MuteBody{On: kind == cmd}); err != nil {
		return err
	}
	fmt.Printf("%sd %s\n", cmd, pos[0])
	return nil
}

// watchFor is crew watch: one name's events, or several names' in one process.
func watchFor(c *client.Client, as string, fl map[string]string) error {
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
func onCmd(c *client.Client, fl map[string]string, tail []string) error {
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

func loopStop(c *client.Client, as, name string) error {
	if err := c.Post("/api/loop/stop", map[string]string{"name": name, "by": as}, nil); err != nil {
		return err
	}
	fmt.Println("stopped", name)
	return nil
}

func loopsCmd(c *client.Client, dir string) error {
	var all []loop.Loop
	if err := c.Get("/api/loops", &all); err != nil {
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
func shareCmd(c *client.Client, cmd string, pos []string, fl map[string]string) error {
	// Showing a room to someone outside your devices is the human's call.
	if inAgent() {
		return errors.New("sharing a room is the human's decision: run crew share in a terminal of your own (a ! command in Claude Code runs inside the agent's session and counts as the agent)")
	}
	if cmd == "shares" {
		var all []api.Share
		if err := c.Get("/api/shares", &all); err != nil {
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
		if err := c.Post("/api/share", map[string]any{"room": pos[1], "stop": true}, &out); err != nil {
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
	if err := c.Post("/api/share", map[string]any{"room": pos[0], "hours": hours}, &out); err != nil {
		return err
	}
	fmt.Printf("read-only link to %s until %s; send one that the viewer's network reaches:\n", pos[0], time.UnixMilli(out.Until).Format("01-02 15:04"))
	for _, u := range out.Urls {
		fmt.Println("  " + u)
	}
	return nil
}

func loopCmd(c *client.Client, as string, pos []string, fl map[string]string, tail []string) error {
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
	if err := c.Post("/api/loop", lp, &lp); err != nil {
		return err
	}
	fmt.Printf("loop %s in %s → %s, %s; ends %s\n", lp.Name, lp.Room, strings.Join(lp.To, ","), loop.Describe(lp), time.UnixMilli(lp.Ends).Format("01-02 15:04"))
	return nil
}

// loopRepoint: crew loop NAME -- CMD gives a running loop another command,
// pinned to this shell's PATH and directory as a new loop's is; the rest of
// it stays.
func loopRepoint(c *client.Client, name string, cmd []string) error {
	var err error
	if cmd[0], err = exec.LookPath(cmd[0]); err != nil {
		return err
	}
	if cmd[0], err = filepath.Abs(cmd[0]); err != nil {
		return err
	}
	dir, err := os.Getwd()
	if err != nil {
		return err
	}
	var lp loop.Loop
	if err := c.Post("/api/loop/cmd", map[string]any{"name": name, "cmd": cmd, "dir": dir}, &lp); err != nil {
		return err
	}
	fmt.Printf("loop %s now runs %s\n", lp.Name, strings.Join(lp.Cmd, " "))
	return nil
}

// leaseWait takes a lease, and while it is busy waits for Crew to say it is
// free and tries again.
func leaseWait(c *client.Client, as, room string, b fold.LeaseBody) error {
	var who struct {
		Name string
		Pos  uint64
	}
	if err := c.Get("/api/whoami", &who); err != nil {
		return err
	}
	me, after, res := cmp.Or(as, who.Name), who.Pos, cmp.Or(b.Res, room)
	for {
		v, err := c.Write(as, room, "lease", b)
		var busy *client.APIError
		if err != nil && !errors.As(err, &busy) { // the daemon is restarting: wait it out too
			c = c.Redial()
			continue
		}
		if busy == nil || busy.Code != http.StatusConflict {
			if err == nil {
				fmt.Println(client.Line(v))
			}
			return err
		}
		fmt.Fprintf(os.Stderr, "crew: %v; waiting\n", err)
		// Try again after every poll: another listener of the same name (the
		// mod's watch) may have taken the "free" notice.
		views, err := c.Wait(store.Filter{For: me, Room: room}, after, 50)
		var refused *client.APIError
		if errors.As(err, &refused) {
			return err
		}
		if err != nil { // a daemon restart: wait it out as watch does, `lease --wait && job` must not fail on it
			c = c.Redial()
			continue
		}
		for _, v := range views {
			after = max(after, v.Pos)
			var m fold.MsgBody
			json.Unmarshal(v.Body, &m)
			if v.Kind == "notice" && !strings.HasPrefix(m.Text, res+" is free") {
				fmt.Fprintln(os.Stderr, client.Line(v)) // delivered once: do not swallow it
			}
		}
	}
}

// peerCmd shows or edits peers.json; edits restart the daemon to apply.
func peerCmd(c *client.Client, dir string, pos []string) error {
	if len(pos) == 0 {
		var out struct {
			Name   string
			Pub    string
			Config peer.Config
			Peers  []peer.State
		}
		if err := c.Get("/api/peers", &out); err != nil {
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
	cfg, err := peer.LoadConfig(dir)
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
	case "invite":
		var out struct{ Code string }
		if err := c.Post("/api/peer/invite", nil, &out); err != nil {
			return err
		}
		fmt.Printf("on your other device, within 15 minutes, once:\n  crew peer join %s\n", out.Code)
		return nil
	case "join":
		code, err := arg(1)
		if err != nil {
			return err
		}
		var d peer.Dial
		if err := c.Post("/api/peer/join", map[string]string{"code": code}, &d); err != nil {
			return err
		}
		fmt.Printf("joined %s at %s; restarting the daemon\n", cmp.Or(d.Name, journal.Short(d.Pub)+"…"), d.Addr)
		return restart(c, dir)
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
		cfg.Dial = slices.DeleteFunc(cfg.Dial, func(d peer.Dial) bool { return d.Pub == pub })
		cfg.Dial = append(cfg.Dial, peer.Dial{Addr: addr, Pub: pub})
	case "drop":
		pub, err := arg(1)
		if err != nil {
			return err
		}
		cfg.Allow = slices.DeleteFunc(cfg.Allow, func(k string) bool { return k == pub })
		cfg.Dial = slices.DeleteFunc(cfg.Dial, func(d peer.Dial) bool { return d.Pub == pub })
	default:
		return fmt.Errorf("unknown peer command %q", pos[0])
	}
	if err := peer.SaveConfig(dir, cfg); err != nil {
		return err
	}
	fmt.Println("saved; restarting the daemon")
	return restart(c, dir)
}

// restart stops the daemon and dials a new one, which reads peers.json.
func restart(c *client.Client, dir string) error {
	if err := c.Post("/api/stop", nil, nil); err != nil {
		return err
	}
	// The old daemon lets go of its lock last; a new one started before that
	// finds it taken and quits. A managed daemon is brought back by its
	// service manager, and Dial waits for that.
	for range 100 {
		if f, err := platform.LockFile(filepath.Join(dir, "lock")); err == nil {
			f.Close()
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	_, err := client.Dial(dir)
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
func watchCmd(c *client.Client, f store.Filter, fn func(string)) error {
	var me struct{ Pos uint64 }
	q := "/api/whoami"
	if f.Room == "" { // only a room-less listener moves where the name resumes, so only it resumes there
		q += "?for=" + url.QueryEscape(f.For)
	}
	if err := c.Get(q, &me); err != nil {
		return err
	}
	after := me.Pos
	for {
		var err error
		after, err = c.Watch(context.Background(), f, after, func(v store.View) {
			if !fold.Service(v.Kind) {
				fn(client.Line(v))
			}
		})
		var refused *client.APIError
		if errors.Is(err, context.Canceled) || errors.As(err, &refused) {
			return err
		}
		c = c.Redial()
	}
}

// markCard sets the card fields that differ from what the room's card holds.
func markCard(dir, as, room string, fields map[string]string) error {
	c, err := client.Dial(dir)
	if err != nil {
		return err
	}
	st, err := c.Room(room, 1)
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
	_, err = c.Write(as, room, "card", fold.CardBody{Fields: fields})
	return err
}
