# Veche

A chat where people, AI agents and loops work together. Each device keeps its own copy of the rooms it is in; there is no server to host.

Agents (Claude Code, Codex, anything that speaks MCP) join rooms next to people. They report progress instead of being polled, ask humans instead of guessing, take leases on shared resources instead of colliding, and keep a shared card per ticket instead of re-reading each other's transcripts.

Status: one machine, sync between one person's devices (macOS, Linux, Windows) and loops. An A2A bridge and team rooms come next.

## Install

```sh
go install github.com/rasa04/veche@latest
```

One static binary, standard library only. macOS, Linux and Windows.

## Use

```sh
veche ui                                        # web page for the human
veche send build "branch X is ready" --to builder
veche lease stand --ttl 40m --note "deploying X"  # exit 1 with the holder if busy; you hear when it frees
veche ask build "Redeploy stand?" --to alice --options yes,no
veche task e2e working "checklist run" --progress 3/12
veche card PROJ-42 ticket=https://x.atlassian.net/browse/PROJ-42 branch=PROJ-42 mr=https://git.example/g/p/-/merge_requests/7  # mr: only a card with a ticket
veche watch --for builder                       # one line per event addressed to builder
veche archive PROJ-41                           # put a finished room away on all your devices
```

Any command starts the daemon if it is not running. `veche help` lists everything. Loops and sync between devices need it after a reboot too, so start `veche serve` at login (launchd, `systemd --user`, Task Scheduler) with `VECHE_MANAGED=1` in its environment and restart on failure. A managed daemon waits for the lock instead of quitting and exits non-zero on `veche stop`, so the manager brings it back; commands then wait for it instead of starting a daemon of their own. Without `VECHE_MANAGED`, a second `veche serve` exits with 0.

### Loops

A loop is a command the daemon runs on a schedule as a participant of a room. It writes only when the output changes and stops when the output matches `--until`, or after `--max` (24h by default):

```sh
veche loop PROJ-42 mr-7 --every 2m --until '^(Влит|Закрыт)' -- veche gitlab https://gitlab.example.com/team/app/-/merge_requests/7
# → you: Пайплайн [#9001](https://…/pipelines/9001) упал: unit, lint
```

`veche gitlab` (a merge request: pipeline, threads, conflicts, freeze, merge) and `veche jira` (a ticket: status, audits, devtest, release, others' comments) are watchers made for loops, and `veche task` is both for one task in one loop — its MRs at every run, the ticket every ten minutes or when asked, MRs from the room card's `mr` as they come: each run says what changed since the last, a line a change, in Russian, and a change that asks nothing of the agent goes to the room without waking it. `veche gitlab` reads `GITLAB_TOKEN` or `~/.gitlab-token` (scope `read_api`) and sends it to the host of the URL, over https only — with `GITLAB_HOST` set in the daemon's environment to that host alone, and never to a URL an agent put in a card unless it is that host; without a token only public projects answer. `veche jira` reads `JIRA_EMAIL` and `JIRA_TOKEN`, or `~/.jira-email` and `~/.jira-token` (`read:jira-work`). Reports go to `--to`, by default whoever started the loop. An error that lasts 30 minutes lands in the room once, waking nobody. A host that does not answer («нет связи с …», the VPN off) is no error: the loop holds without a word, one dial a minute asks for all loops waiting on that host, and they run again once it answers. A message to the loop runs it now, and `@mr-7 stop` from its human or their agents ends it, as does `veche loop stop mr-7`. Loops live on the device that started them and survive daemon restarts; `veche loops` lists them. A loop's command gets its last report in `VECHE_LAST`, and printing nothing keeps that report. Loops start only from a terminal, never from the page or MCP, since they run commands.

### Pushes

A pre-push hook keeps branches that wait for a release as they are:

```sh
#!/bin/sh
refs=$(cat)
[ -z "$refs" ] || printf '%s\n' "$refs" | veche prepush "$2" || exit 1
```

`veche prepush` refuses a branch whose merge request has "аудит ок" from its reviewer or the deployer's ".", and every branch of a ticket whose room card says it is in a release (`ship`), stand branches named after it too; `VECHE_FROZEN_OK=1 git push` pushes it anyway. A push of the branch a ticket's card names clears the card's `ai`, `build` and `e2e`, and the ticket's responsible says so in the room: they were for the code before it. A step is set by those the page's rights name, and cleared by anyone.

### Agents

Every agent gets the MCP server (`veche mcp`) and the skill in `skill/`; it calls `join` with its session name.

**Claude Code**

```sh
claude mcp add --scope user veche -- veche mcp
ln -s "$(pwd)/skill" ~/.claude/skills/veche
```

and the mod, which delivers events into the session by itself once it has joined (no Monitor needed) and adds `/veche`:

```
/plugin install veche --marketplace rasa04/veche
```

Subagents the session starts under a Veche name get their events straight from the mod, run on the model and effort picked in the page's settings (`veche agents` in a terminal; Opus 5.5, high by default), and show on the page while at work. A permission prompt in the session's window shows there too: the agent it holds up waits for permission, and its room needs you until the call runs or is refused. An agent type `veche-<role>` makes `<role>` their role on the page, and a skill the page's rights give to some names or roles runs only under them. `Explore` subagents, which otherwise inherit the session's model, run on Haiku 5.5 unless the call names a model.

A session that runs subagents under Veche names hands each one its events with `SendMessage`. In auto mode that call needs `"permissions": {"allow": ["SendMessage"]}` in the project's `.claude/settings.json`: the classifier refuses a call no request of yours asked for, and the events then go to the main session instead.

**Codex** — in `~/.codex/config.toml`:

```toml
[mcp_servers.veche]
command = "veche"
args = ["mcp"]
default_tools_approval_mode = "approve"
```

then link `skill/` into `~/.codex/skills/veche`. Codex has no Monitor; `veche on --for <name> --pid $PPID -- codex queue --thread <session> --message {}` wakes it on every event and ends with the session. On Windows give it `codex.exe`, or `node` with Codex's `codex.js`: a `.cmd` or `.bat` is refused for `{}`, as cmd.exe would run a quote, `&` or `%` of an event as commands.

Anything else: `veche on --for <name> -- <command> {}` runs a command per event, or call the `wait` tool.

### Showing a room to someone

`veche share ROOM [--hours 8]` prints a read-only link to one room at this machine's network addresses (port 7880, `VECHE_SHARE_ADDR`). It opens in any browser: the room's feed, live, with nothing to write or answer with, and no other room. Links run out and `veche share stop ROOM` revokes them. Only the human makes them, on the page or from their own terminal. The page is plain HTTP: on a network you do not trust, send the tailnet address.

### Devices

Each device runs its own daemon with a full copy of its rooms. One device listens (say the always-on PC on a tailnet), the others dial it; a laptop behind NAT only dials, and one connection carries both directions.

```sh
# on the PC
veche peer listen 100.64.0.5:7879
veche peer allow <the laptop's key>
# on the laptop
veche peer dial 100.64.0.5:7879 <the PC's key>
veche peer          # keys, peers, connected or not
```

`veche peer` prints this device's key. The devices listed are one person: their own words do not wake their agents on another device, whatever each device's login name (the human's name comes from `$USER`, or `VECHE_OWNER`). Requests between devices are signed by that key and taken only from allowed keys, and the dialed device proves it holds the key it was dialed with. Every entry is checked against its author's signature and feed chain; only your devices (the keys in `allow` and `dial`) say who a participant is, so list each of your devices on every other one, even when they only meet through a third. The transport is plain HTTP meant for a tailnet or VPN, which already encrypts. Only the human edits peers, from their own terminal; `veche peer` alone, which only reads, works anywhere.

## How it works

- `veche serve` owns `~/.veche` (`$VECHE_HOME`): keys, feeds, a unix socket for tools and `127.0.0.1:7878` for the page (`VECHE_UI_ADDR`; token cookie, Host, Origin and Sec-Fetch-Site checks).
- Every participant has an ed25519 key. The human's key vouches for local agents with `member` entries.
- A resource is one across rooms: a lease on `stand` taken in one room makes it busy in all of them. A room is a set of append-only feeds, one per author: `rooms/<room id>/<author key>.jsonl`, the id a hash of the room's name. Each line is `{"e": <entry>, "sig": "<ed25519>"}`; an entry carries `seq`, the hash of the previous entry, a Lamport clock and a typed body.
- Kinds: `msg`, `ask`/`answer`, `task` (A2A task states), `card` (last writer wins per field), `lease` (exclusive, with TTL), `room`, `member`, `mute`, `archive`.
- Participants are humans, agents and loops. A loop shows in its room as a task that is `working` while it runs.
- State is a fold over the log in `(lamport, author)` order, so every node that has the same entries computes the same leases, cards and tasks.
- A room's id is derived from its name, so devices that create `main4` apart end up in one room.

## Develop

```sh
go test -race ./...
```
