// Package cli is crew's command line: Run takes the arguments after the
// program's name, as cmd/crew hands them over.
package cli

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rasa04/crew/internal/agent"
	"github.com/rasa04/crew/internal/api"
	"github.com/rasa04/crew/internal/browser"
	"github.com/rasa04/crew/internal/client"
	"github.com/rasa04/crew/internal/flow"
	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/mcp"
	"github.com/rasa04/crew/internal/platform"
	"github.com/rasa04/crew/internal/store"
)

const usage = `crew — a chat where people, agents and loops work together.

Usage (crew COMMAND --help: that command's alone):
  crew ui                                   open the web page
  crew password                             set the username and password other devices sign in to the page by
  crew rooms [--archived]                   rooms with open questions, leases, tasks; those put away are counted, --archived lists them
  crew tree [ROOM]                          rooms as their folders hold them; a room: its branch, the rooms over it and under it
  crew read ROOM [--n 30] [--thread ID]     card, leases, questions, tasks and recent entries; a thread whole
  crew send ROOM TEXT [--to a,b] [--thread ID] [--file a.png,b.pdf] [--edits ID]
                                             --edits: TEXT is the new text of your own earlier message ID
  crew ask ROOM TEXT [--to NAME[,NAME]] [--options yes,no] [--replaces ID] [--thread ID]
  crew answer ID TEXT
  crew card ROOM [key=value ...]            show the card, or set fields (empty value clears)
  crew room new TITLE                       open a room known by its title alone: prints its id, which the page does not show; ROOM takes either
  crew task ROOM STATE [TEXT] [--id ID] [--progress 3/10]
  crew lease ROOM [RES] [--ttl 30m] [--note TEXT] [--wait]
                                             exit 1 if someone else holds it; --wait until it frees
  crew release ROOM [RES]
  crew leases                               who holds what now, in every room
  crew name [ROLE]                          an agent's handle and name: for Crew's own, an idle one first, its journal put aside;
                                             for a plugin's ROLE, or none idle, a new one
  crew rules                                the md files the Crew plugins add to Crew's agent, the default one, on top of its role: one path a line
  crew person NAME [avatar=FILE] [display=TEXT] [gender=she|he] [role=WORD]
                                             how this device's page shows NAME, an agent's gender and role; empty takes it off
  crew person                               the human: name, the name shown, she or he — how agents speak of and to them
  crew setting [KEY [NAME [FIELD=VALUE…]]]  what a plugin's setting holds for each agent of its role; NAME --env prints its fields
                                             as the plugin names them, for eval; empty takes one off
  crew rights                               who may set a track's step, take a resource, run a skill (set on the page)
  crew harness [NAME models=A,B efforts=X,Y min=N max=N tools=A,B|-]
                                             what the orchestrator's harness offers agents, the windows it takes, its tools; its mod tells
                                             (tools=-: JSON on stdin, what each tool does and what each role's file gives of them)
  crew agents [model=NAME] [effort=high] [explore=NAME|inherit] [context=ROLE:TOKENS] [off=ROLE:TOOL,TOOL] [named=AGENT:MODEL] [named-effort=AGENT:EFFORT]
                                             what Claude Code subagents under Crew names run on, a role's context window, and Explore;
                                             off: the tools ROLE's agents may not call (mcp__server__* a server's), from their next call; none, all again
                                             named, named-effort: AGENT starts on MODEL, EFFORT over its role's; none, its role's again;
                                             the human's, these two the orchestrator's too (--as orchestrator)
  crew agents ROLE                          the model and effort (and window) ROLE's agents start on, for the spawn call
  crew busy NAME [--for 3m] [--off] [--tokens N] [--transcript FILE] [--window N]
                                             mark an agent of this device as working, with its context; its session's mod does it
  crew context TRANSCRIPT                   how full a Claude Code transcript's context is: its last reply's input tokens, 0 unknown
  crew mute ROOM | unmute ROOM              stop being woken by a room; writing there again unmutes
  crew archive ROOM | unarchive ROOM        put a room away on all your devices; back when you write there, and while a question there waits on you; the orchestrator does it for its human
  crew pin ROOM ID | unpin ROOM ID          pin a message or question (its id or a prefix) to the room's top, or take it off
  crew share ROOM [--hours 8]               a read-only link to the room for someone on your network
  crew share stop ROOM | crew shares       revoke its links and invites | list live ones
  crew watch [--for NAME[,NAME...]] [--room ROOM] [--session PID]
                                             one line per event, for Monitor or a terminal; several names: each line
                                             after its name and a tab; PID: the agent session
                                             it prints to (from a Monitor: $PPID), so that session's later join is its own,
                                             and the watch ends with it;
                                             under CREW_ACKS=1 a line comes after its position and a tab too, and what
                                             crew heard has not named comes again to the name's next watch
  crew heard NAME POS [NAME POS...]         NAME's events are handled up to the one at POS (a mod's, after CREW_ACKS=1 crew watch)
  crew on --for NAME [--room ROOM] [--pid PID] -- CMD ARGS
                                             run CMD per event, {} replaced by the line (wakes Codex: codex queue);
                                             it ends with process PID, the session it wakes
  crew loop ROOM NAME --every 2m [--slowest 15m] [--until RE] [--max 24h] [--timeout 10m] [--to a,b] -- CMD ARGS
                                             run CMD on a schedule as NAME; post its output to --to
                                             (default: you) when it changes; stop when it matches RE;
                                             a run longer than --timeout (2h at most) is cut and fails
  crew loop stop NAME | crew loops         stop a loop | list this device's loops
  crew loop NAME -- CMD ARGS                give a running loop another command; its pace, what it said and saw stay
                                             CMD gets CREW_LOOP, CREW_ROOM, CREW_AS, CREW_LAST (its last report that was
                                             kept), CREW_ASKED (someone asked for a look), and where to keep what
                                             it saw (CREW_STATE), where things stand (CREW_NOW, crew loops shows it)
                                             and what it asks when (CREW_CHECKS);
                                             "нет связи с HOST" as its last error holds the loop until HOST answers
  crew browser up|down|ls | CMD …       a headless browser of Playwright's per agent: crew browser for its commands
  crew asking < input                       for a session's PermissionRequest hook: the page says which agent waits on the prompt
  crew join NAME                            create an agent identity
  crew leave NAME[,NAME...]                 its watches here end, and start again only after it joins
  crew remove NAME[,NAME...]                removes agents from Crew, as the page does: out of every room, unheard, untaggable; a join brings one back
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
  crew version                              the build this command is

Writes go out as the local human unless --as NAME or CREW_AS names a joined agent.
-- ends the flags: crew send ROOM -- TEXT, for a TEXT that starts with --.
Task states: submitted, working, input-required, completed, failed, canceled.
Data lives in $CREW_HOME or ~/.crew.`

// A command is one of crew's. A local one runs without the daemon; the rest
// dial it first, and a write among them is refused in an agent's shell
// that does not name itself. flags are those it takes, --as besides:
// another command's flag would be taken for nothing (crew lease --for 2h
// leases for 30m). min is how many positionals it needs, args how many it
// takes, words any number of them: one too many is refused, or crew remove eva
// bob removes eva alone and crew stop ci, meant for the loop ci, stops the daemon.
type command struct {
	min   int
	args  int
	flags []string
	local bool
	write bool
	run   func(x call) error
}

const words = -1

// call is a command line as Run reads it: the command's name, its
// positionals and flags, for on and loop what follows "--" (a command of its
// own, not ours to parse) and the data directory; past the dial, the daemon's
// client and whom a write goes out as.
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
	"help":      {args: words, local: true, run: help},
	"-h":        {args: words, local: true, run: help},
	"--help":    {args: words, local: true, run: help},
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
	"asking": {args: words, local: true, run: func(x call) error { return askingCmd(x.dir) }},
	"mcp":    {local: true, run: func(x call) error { return mcp.Run(x.dir) }},
	"gc":     {flags: []string{"yes"}, local: true, run: func(x call) error { return gcCmd(x.dir, x.fl["yes"] != "") }},
	"rules": {local: true, run: func(call) error {
		for _, p := range flow.Installed().Agent {
			fmt.Println(p)
		}
		return nil
	}},
	// The mod asks before it wakes an idle subagent: one past its fresh-start mark starts anew from its journal.
	"context": {min: 1, args: 1, local: true, run: func(x call) error {
		fmt.Println(agent.LastContext(x.pos[0]))
		return nil
	}},
	"password": {run: func(x call) error { return passwordCmd(x.c) }},
	"ui": {run: func(x call) error {
		var me struct {
			Page string
			Off  string `json:"page_off"`
		}
		if err := x.c.Get("/api/whoami", &me); err != nil {
			return err
		}
		if me.Off != "" { // another program answers there: it is not to get the token
			return fmt.Errorf("the page is off: %s; free that address, or give the daemon another in CREW_UI_ADDR, then crew stop and crew ui", me.Off)
		}
		at := cmp.Or(me.Page, api.UILocal()) // a daemon older than this command does not say where
		if other := notCrew(at); other != "" {
			return fmt.Errorf("another program answers at %s, where Crew's page is: free that address, or give the daemon another in CREW_UI_ADDR, then crew stop and crew ui", other)
		}
		page, tokenFile := "http://"+at+"/?t=", filepath.Join(x.dir, "ui.token")
		token, err := os.ReadFile(tokenFile)
		if err != nil {
			return err
		}
		if err := platform.OpenURL(page + url.QueryEscape(strings.TrimSpace(string(token)))); err != nil {
			return fmt.Errorf("no browser opened (%w); the page's address: echo \"%s$(cat '%s')\"", err, page, tokenFile)
		}
		return nil
	}},
	"join":   {min: 1, args: 1, run: func(x call) error { return joinCmd(x.c, x.pos) }},
	"leave":  {min: 1, args: 1, run: func(x call) error { return leaveCmd(x.c, x.pos) }},
	"remove": {min: 1, args: 1, run: func(x call) error { return removeCmd(x.c, x.pos) }},
	"rooms":  {flags: []string{"archived"}, run: func(x call) error { return roomsCmd(x.c, x.fl["archived"] != "") }},
	"tree": {args: 1, run: func(x call) error {
		var rooms []store.RoomInfo
		if err := x.c.Get("/api/rooms", &rooms); err != nil {
			return err
		}
		at := ""
		if len(x.pos) > 0 {
			at = x.pos[0]
		}
		s, err := client.TreeText(rooms, at)
		fmt.Print(s)
		return err
	}},
	"read": {min: 1, args: 1, flags: []string{"n", "thread"}, run: func(x call) error { return readCmd(x.c, x.pos, x.fl) }},
	"send": {min: 2, args: words, flags: []string{"file", "to", "thread", "edits"}, write: true, run: func(x call) error { return sendCmd(x.c, x.as, x.pos, x.fl) }},
	"ask": {min: 2, args: words, flags: []string{"options", "replaces", "to", "thread"}, write: true, run: func(x call) error {
		return wrote(x.c.Write(x.as, x.pos[0], "ask", fold.AskBody{Text: said(x.pos[1:]), To: list(x.fl["to"]), Options: list(x.fl["options"]), Replaces: x.fl["replaces"], Thread: x.fl["thread"]}))
	}},
	"answer": {min: 2, args: words, write: true, run: func(x call) error {
		return wrote(x.c.Write(x.as, "", "answer", fold.AnswerBody{Ask: x.pos[0], Text: said(x.pos[1:])}))
	}},
	"card": {min: 1, args: words, write: true, run: func(x call) error { return cardCmd(x.c, x.as, x.pos) }},
	"task": {min: 2, args: words, flags: []string{"id", "progress"}, write: true, run: func(x call) error {
		return wrote(x.c.Write(x.as, x.pos[0], "task", fold.TaskBody{Task: x.fl["id"], State: x.pos[1], Progress: x.fl["progress"], Text: said(x.pos[2:])}))
	}},
	"lease":   {min: 1, args: 2, flags: []string{"note", "ttl", "wait"}, write: true, run: lease},
	"release": {min: 1, args: 2, write: true, run: lease},
	"leases":  {run: func(x call) error { return leasesCmd(x.c) }},
	"name":    {args: 1, run: func(x call) error { return nameCmd(x.c, x.pos) }},
	"person":  {args: words, run: func(x call) error { return personCmd(x.c, x.pos) }},
	"setting": {args: words, flags: []string{"env"}, run: func(x call) error { return settingCmd(x.c, x.pos, x.fl) }},
	"harness": {args: words, run: func(x call) error {
		var h agent.Harness
		if len(x.pos) == 0 {
			if err := x.c.Get("/api/harness", &h); err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(h)
		}
		q, err := kv(x.pos[1:], "models", "efforts", "min", "max", "tools")
		if err != nil {
			return err
		}
		var lo, hi int
		for k, n := range map[string]*int{"min": &lo, "max": &hi} {
			if v := q[k]; v != "" {
				if *n, err = strconv.Atoi(v); err != nil {
					return fmt.Errorf("%s=%s: a number of tokens, digits alone", k, v)
				}
			}
		}
		tools := list(q["tools"])
		var told struct { // tools=-: on stdin, what each tool does and what each role's file gives of them
			About map[string]string          `json:"about"`
			Roles map[string]agent.RoleTools `json:"roles"`
		}
		if q["tools"] == "-" {
			if err := json.NewDecoder(os.Stdin).Decode(&told); err != nil {
				return fmt.Errorf(`tools=-: JSON on stdin, {"about": {tool: what it does}, "roles": {role: {"tools": […], "no": […]}}}: %w`, err)
			}
			tools = slices.Sorted(maps.Keys(told.About))
		}
		return x.c.Post("/api/harness", agent.Harness{Name: x.pos[0], Models: list(q["models"]), Efforts: list(q["efforts"]), MinWindow: lo, MaxWindow: hi, Tools: tools, About: told.About, Roles: told.Roles}, &h)
	}},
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
	"agents":    {args: words, run: func(x call) error { return agentsCmd(x.c, x.as, x.pos) }},
	"busy":      {min: 1, args: 1, flags: []string{"for", "off", "tokens", "transcript", "window"}, run: func(x call) error { return busyCmd(x.c, x.pos, x.fl) }},
	"mute":      {min: 1, args: 1, write: true, run: mute},
	"unmute":    {min: 1, args: 1, write: true, run: mute},
	"archive":   {min: 1, args: 1, write: true, run: mute},
	"unarchive": {min: 1, args: 1, write: true, run: mute},
	"room":      {args: words, write: true, run: func(x call) error { return roomCmd(x.c, x.as, x.pos) }},
	"pin":       {min: 2, args: 2, write: true, run: pin},
	"unpin":     {min: 2, args: 2, write: true, run: pin},
	"watch":     {flags: []string{"for", "room", "session"}, run: func(x call) error { return watchFor(x.c, x.as, x.fl) }},
	"heard":     {args: words, run: func(x call) error { return heardCmd(x.c, x.pos) }},
	"on":        {flags: []string{"for", "pid", "room"}, run: func(x call) error { return onCmd(x.c, x.fl, x.tail) }},
	"loop": {args: 2, flags: []string{"every", "max", "slowest", "timeout", "to", "until"}, write: true, run: func(x call) error {
		if len(x.pos) == 2 && x.pos[0] == "stop" && len(x.tail) == 0 {
			return loopStop(x.c, x.as, x.pos[1])
		}
		if len(x.pos) == 1 && len(x.tail) > 0 && !slices.ContainsFunc([]string{"every", "max", "slowest", "timeout", "to", "until"}, func(k string) bool { return x.fl[k] != "" }) {
			return loopRepoint(x.c, x.pos[0], x.tail)
		}
		return loopCmd(x.c, x.as, x.pos, x.fl, x.tail)
	}},
	"loops":  {run: func(x call) error { return loopsCmd(x.c, x.dir) }},
	"share":  {min: 1, args: 2, flags: []string{"hours"}, run: share},
	"shares": {run: share},
	"stop":   {local: true, run: func(x call) error { return stopCmd(x.dir) }},
	"peer": {args: 3, run: func(x call) error {
		// A peer gets every room and says who a participant is: like a share, the human's call.
		if len(x.pos) > 0 && inAgent() {
			return errors.New("choosing peers is the human's decision: run crew peer in a terminal of your own (a ! command in Claude Code runs inside the agent's session and counts as the agent)")
		}
		return peerCmd(x.c, x.dir, x.pos)
	}},
}

func help(x call) error {
	if len(x.pos) > 0 && helpOf(x.pos[0]) != helpOf("") {
		fmt.Println(helpOf(x.pos[0]))
	} else {
		fmt.Println(usage)
	}
	return nil
}

func version(call) error {
	fmt.Println("crew", platform.Version())
	return nil
}

func lease(x call) error { return leaseCmd(x.c, x.name, x.as, x.pos, x.fl) }
func mute(x call) error  { return muteCmd(x.c, x.name, x.as, x.pos) }
func pin(x call) error   { return pinCmd(x.c, x.name, x.as, x.pos) }
func share(x call) error { return shareCmd(x.c, x.name, x.pos, x.fl) }

// listFlags take several values, given once with commas or as many times.
var listFlags = []string{"file", "for", "options", "to"}

// noValue: the flags that say all by being there.
var noValue = []string{"archived", "env", "help", "off", "wait", "yes"}

// guessed: a flag by the name an agent gives it, the tool's among them (read's count is its limit), each the one meant.
var guessed = map[string]map[string]string{"read": {"limit": "n", "last": "n"}}

// parseArgs splits command name's positionals from its --flags, which may appear anywhere; takes are those it has, --as besides.
func parseArgs(name string, takes, args []string) ([]string, map[string]string, error) {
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
		k, v, given := strings.Cut(k, "=")
		k = cmp.Or(guessed[name][k], k)
		if k != "as" && k != "help" && !slices.Contains(takes, k) { // a typo of --until must not start a loop that never stops
			return nil, nil, fmt.Errorf("crew %s takes no --%s; %s", name, k, helpOf(name))
		}
		if !given && slices.Contains(noValue, k) {
			v = "true"
		} else if !given {
			if i++; i == len(args) || strings.HasPrefix(args[i], "--") { // --until --max 3h must not loop until "true"
				return nil, nil, fmt.Errorf("--%s needs a value; one that starts with -- goes as --%s=VALUE", k, k)
			}
			v = args[i]
		}
		if v == "" && slices.Contains([]string{"as", "for", "to"}, k) { // --as "$UNSET" would write as the human, --to tag no one
			return nil, nil, fmt.Errorf("--%s \"\": names no one", k)
		}
		if _, err := strconv.Atoi(v); err != nil && slices.Contains([]string{"pid", "session"}, k) { // --pid "$UNSET": read as none, it would outlive its session
			return nil, nil, fmt.Errorf("--%s %q: a process's number", k, v)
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

// duration reads the flag k's time.
func duration(k, v string) (time.Duration, error) {
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("--%s %s: a time with its unit, 90s, 30m or 2h", k, v)
	}
	return d, nil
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
	if err := platform.Homed(); err != nil {
		return err
	}
	if len(args) == 0 {
		fmt.Println(usage)
		return nil
	}
	if args[0] == "browser" { // its steps carry words of their own: they are not Crew's flags
		return browser.Cmd(platform.Home(), args[1:])
	}
	x := call{name: args[0]}
	if i := slices.Index(args, "--"); i > 0 {
		args, x.tail = args[:i], args[i+1:]
	}
	cmd, known := commands[x.name]
	if !known { // before the daemon is dialed: a typo starts none
		return fmt.Errorf("unknown command %q; see crew help", x.name)
	}
	var err error
	if x.pos, x.fl, err = parseArgs(x.name, cmd.flags, args[1:]); err != nil {
		return err
	}
	if x.fl["help"] != "" {
		fmt.Println(helpOf(x.name))
		return nil
	}
	if x.name != "on" && x.name != "loop" { // the two that run what follows "--"; for the rest it only ends the flags
		x.pos, x.tail = append(x.pos, x.tail...), nil
	}
	if cmd.args != words && len(x.pos) > cmd.args {
		return fmt.Errorf("crew %s takes %d argument(s) at most, %q is one too many; a name of several words goes in quotes; %s", x.name, cmd.args, x.pos[cmd.args], helpOf(x.name))
	}
	if len(x.pos) < cmd.min {
		return fmt.Errorf("%s needs %d argument(s); %s", x.name, cmd.min, helpOf(x.name))
	}
	x.dir = platform.Home()
	if cmd.local {
		return cmd.run(x)
	}
	if x.fl["as"] != "" || x.fl["for"] != "" || x.name == "busy" || x.name == "heard" { // for a name that joined: a session's reports come on while a person puts a copy of the folder back
		if _, err := os.Stat(x.dir); errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%s is gone, moved away or removed; no new one is started for one that joined there", x.dir)
		}
	}
	if x.c, err = client.Dial(x.dir); err != nil {
		return err
	}
	x.as = cmp.Or(x.fl["as"], platform.Getenv("AS"))
	if cmd.write && !(x.name == "card" && len(x.pos) == 1) && x.as == "" && inAgent() { // reading a card is anyone's
		return errors.New("this shell belongs to an agent session: pass --as <your session name> (after crew join); the human writes from a terminal or the page")
	}
	return cmd.run(x)
}

// notCrew: which of the addresses a browser opens the page at another program answers, "" when none: listening on every
// interface, Crew comes up beside a program that holds this port on localhost alone, and that one is who localhost reaches.
func notCrew(page string) string {
	host, port, _ := net.SplitHostPort(page)
	hosts := []string{host}
	if host == "localhost" {
		hosts = []string{"127.0.0.1", "::1"}
	}
	here := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{}} // by no proxy of the shell's
	for _, h := range hosts {
		at := net.JoinHostPort(h, port)
		var login struct{ In *bool }
		resp, err := here.Get("http://" + at + "/api/login")
		if op := new(net.OpError); errors.As(err, &op) && op.Op == "dial" {
			continue // nobody there
		}
		if err == nil {
			err = json.NewDecoder(resp.Body).Decode(&login)
			resp.Body.Close()
		}
		if err != nil || login.In == nil {
			return at
		}
	}
	return ""
}

// helpOf: what crew help says of one command.
func helpOf(name string) string {
	its := regexp.MustCompile(`^  crew ([^|]*\| (crew )?)?` + regexp.QuoteMeta(name) + `( |$)`)
	var s strings.Builder
	in := false
	for line := range strings.Lines(usage) {
		if !strings.HasPrefix(line, strings.Repeat(" ", 40)) { // no line that goes on about the command above
			in = its.MatchString(line)
		}
		if in {
			s.WriteString(line)
		}
	}
	return "usage:\n" + strings.TrimRight(s.String(), "\n")
}

// wrote prints a write as watch would show it.
func wrote(v store.View, err error) error {
	if err == nil {
		fmt.Println(client.Wrote(v))
	}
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
