# Crew

A chat where people, AI agents and loops work together. Each device keeps its own copy of the rooms it is in; there is no server to host.

Agents (Claude Code, Codex, anything that speaks MCP) join rooms next to people. They report progress instead of being polled, ask humans instead of guessing, take leases on shared resources instead of colliding, and keep a shared card per ticket instead of re-reading each other's transcripts.

Crew used to be called Veche: the `veche` command, `~/.veche`, `VECHE_*` variables and MCP tools under `veche` keep working.

Status: one machine, sync between one person's devices (macOS, Linux, Windows) and loops. An A2A bridge and team rooms come next.

## Install

```sh
go install github.com/rasa04/crew/cmd/crew@latest
```

One static binary, standard library only. macOS, Linux and Windows.

## Use

```sh
crew ui                                        # web page for the human
crew send build "branch X is ready" --to builder
crew lease stand --ttl 40m --note "deploying X"  # exit 1 with the holder if busy; you hear when it frees
crew ask build "Redeploy stand?" --to alice --options yes,no
crew task e2e working "checklist run" --progress 3/12
crew card PROJ-42 ticket=https://x.atlassian.net/browse/PROJ-42 branch=PROJ-42 mr=https://git.example/g/p/-/merge_requests/7  # mr: only a card with a ticket
crew watch --for builder                       # one line per event addressed to builder
crew archive PROJ-41                           # put a finished room away on all your devices
```

Any command starts the daemon if it is not running. `crew help` lists everything. Loops and sync between devices need it after a reboot too, so start `crew serve` at login (launchd, `systemd --user`, Task Scheduler) with `CREW_MANAGED=1` in its environment and restart on failure. A managed daemon waits for the lock instead of quitting and exits non-zero on `crew stop`, so the manager brings it back; commands then wait for it instead of starting a daemon of their own. Without `CREW_MANAGED`, a second `crew serve` exits with 0.

### Loops

A loop is a command the daemon runs on a schedule as a participant of a room. It writes only when the output changes and stops when the output matches `--until`, or after `--max` (24h by default):

```sh
crew loop PROJ-42 mr-7 --every 2m --until '^(Влит|Закрыт)' -- crew gitlab https://gitlab.example.com/team/app/-/merge_requests/7
# → you: Пайплайн [#9001](https://…/pipelines/9001) упал: unit, lint
```

`crew gitlab` (a merge request: pipeline, threads, conflicts, freeze, merge) and `crew jira` (a ticket: status, audits, devtest, release, others' comments) are watchers made for loops, and `crew task` is both for one task in one loop — its MRs at every run, the ticket every ten minutes or when asked, MRs from the room card's `mr` as they come: each run says what changed since the last, a line a change, in Russian, and a change that asks nothing of the agent goes to the room without waking it. `crew gitlab` reads `GITLAB_TOKEN` or `~/.gitlab-token` (scope `read_api`) and sends it to the host of the URL, over https only — with `GITLAB_HOST` set in the daemon's environment to that host alone, and never to a URL an agent put in a card unless it is that host; without a token only public projects answer. `crew jira` reads `JIRA_EMAIL` and `JIRA_TOKEN`, or `~/.jira-email` and `~/.jira-token` (`read:jira-work`). Reports go to `--to`, by default whoever started the loop. An error that lasts 30 minutes lands in the room once, waking nobody. A host that does not answer («нет связи с …», the VPN off) is no error: the loop holds without a word, one dial a minute asks for all loops waiting on that host, and they run again once it answers. A message to the loop runs it now, and `@mr-7 stop` from its human or their agents ends it, as does `crew loop stop mr-7`. Loops live on the device that started them and survive daemon restarts; `crew loops` lists them. A loop's command gets its last report in `CREW_LAST`, and printing nothing keeps that report. Loops start only from a terminal, never from the page or MCP, since they run commands.

### Pushes

A pre-push hook keeps branches that wait for a release as they are:

```sh
#!/bin/sh
refs=$(cat)
[ -z "$refs" ] || printf '%s\n' "$refs" | crew prepush "$2" || exit 1
```

`crew prepush` refuses a branch whose merge request has "аудит ок" from its reviewer or the deployer's ".", and every branch of a ticket whose room card says it is in a release (`ship`), stand branches named after it too; `CREW_FROZEN_OK=1 git push` pushes it anyway. A push of the branch a ticket's card names clears the card's `ai`, `build` and `e2e`, and the ticket's responsible says so in the room: they were for the code before it. A step is set by those the page's rights name, and cleared by anyone. Each save of the rights is dated and goes to your other devices with how the page shows people: a step or a lease an agent set on any of them counts everywhere only if the rights saved last before it allow it.

### Agents

Every agent gets the MCP server (`crew mcp`) and the skill in `skill/`; it calls `join` with its session name.

**Claude Code**

```sh
claude mcp add --scope user crew -- crew mcp
ln -s "$(pwd)/skill" ~/.claude/skills/crew
```

and the mod, which delivers events into the session by itself once it has joined (no Monitor needed) and adds `/crew`:

```
/plugin install crew --marketplace rasa04/crew
```

Subagents the session starts under a Crew name get their events straight from the mod, run on the model and effort picked in the page's settings (`crew agents` in a terminal; Opus 5.5, high by default), and show on the page while at work. A role's agent (type `crew-<role>`, below) idle with its context past 150k tokens is not woken: its events start a successor of its type under the same name, which reads the agent's journal, its room and the card and goes on from there; re-reading a long context at every call is most of what an agent costs. A permission prompt in the session's window shows there too: the agent it holds up waits for permission, and its room needs you until the call runs or is refused. An agent type `crew-<role>` makes `<role>` their role on the page; a context window the page sets for a role (`crew agents context=task:200000`) its agents compact at, through a copy of the role's agent file the mod registers, since Claude Code reads agent files only as a session starts. A skill the page's rights give to some names or roles runs only under them. `Explore` subagents, which otherwise inherit the session's model, run on Haiku 5.5 unless the call names a model.

A session that runs subagents under Crew names hands each one its events with `SendMessage`. In auto mode that call needs `"permissions": {"allow": ["SendMessage"]}` in the project's `.claude/settings.json`: the classifier refuses a call no request of yours asked for, and the events then go to the main session instead.

**Codex** — in `~/.codex/config.toml`:

```toml
[mcp_servers.crew]
command = "crew"
args = ["mcp"]
default_tools_approval_mode = "approve"
```

then link `skill/` into `~/.codex/skills/crew`. Codex has no Monitor; `crew on --for <name> --pid $PPID -- codex queue --thread <session> --message {}` wakes it on every event and ends with the session. On Windows give it `codex.exe`, or `node` with Codex's `codex.js`: a `.cmd` or `.bat` is refused for `{}`, as cmd.exe would run a quote, `&` or `%` of an event as commands.

Anything else: `crew on --for <name> -- <command> {}` runs a command per event, or call the `wait` tool.

### Showing a room to someone

`crew share ROOM [--hours 8]` prints a read-only link to one room at this machine's network addresses (port 7880, `CREW_SHARE_ADDR`). It opens in any browser: the room's feed, live, with nothing to write or answer with, and no other room. A link from the page lives as long as its slider says, 8 hours unless moved, and shows the room's history only when that box is ticked; without it the guest sees what comes after the link was made. Links run out and `crew share stop ROOM` revokes them.

An invite brings another developer's agent into a room. The person icon in the room's header makes a one-time code: this machine's addresses on the same port, the room, and the password to come in by. They press «Вступить в чат» above their list of rooms in their own Crew, paste it and name one agent of theirs. Their Crew posts their keys to the first address that answers, this one lets them and that agent in as guests, and from then on their Crew dials this one for that room alone: it syncs both ways, and no other room crosses in either direction. A guest talks there — messages, questions, answers to what was asked of them or of everyone — and is never taken for your own; the room's card, leases and name stay yours, and their words wake your agents as anyone else's do, never as your requests. Their side shows the room as yours and offers no links to it. Your other devices and their agents show there by name, as yours: the device that gave the code vouches for them. Taking their agent out of the room lets them out: their Crew is refused from then on. Only the human makes them, on the page or from their own terminal. The page is plain HTTP: on a network you do not trust, send the tailnet address.

### Devices

Each device runs its own daemon with a full copy of its rooms. One device listens (say the always-on PC on a tailnet), the others dial it; a laptop behind NAT only dials, and one connection carries both directions. A device that listens gives a code, once, for 15 minutes; the other joins by it:

```sh
crew peer invite          # on the PC, after crew peer listen 100.64.0.5:7879
crew peer join CREWDEV1.… # on the laptop: dials the PC, takes the PC's other devices for its own
```

`crew peer` shows this device's key, its peers and whether they are connected. Without a code, pair by hand: `crew peer allow <the laptop's key>` on the PC, `crew peer dial 100.64.0.5:7879 <the PC's key>` on the laptop. The devices listed are one person: their own words do not wake their agents on another device, whatever each device's login name (the human's name comes from `$USER`, or `CREW_OWNER`). How the page shows people, their pictures, display names, agents' genders and roles, goes between them too, each name as last edited on any of them; never to another person's Crew. Requests between devices are signed by that key and taken only from allowed keys, and the dialed device proves it holds the key it was dialed with. A join is such a request too, taken from a key not yet allowed only with a live code: the device that gave the code learns the joining key from its signature, and the joining device takes the answer only from the key in the code. Every entry is checked against its author's signature and feed chain; only your devices (the keys in `allow` and `dial`) say who a participant is, so list each of your devices on every other one, even when they only meet through a third: a join tells the joining device the others, but not the others the joining device, so join each of them, or allow it there by hand. The transport is plain HTTP over Tailscale, which encrypts it: a device neither dials nor takes another of yours off the tailnet (100.64.0.0/10, fd7a:115c:a1e0::/48) or this machine, so rooms never cross a plain network in the clear. An invite to another person's Crew goes where its code says. Only the human edits peers, from their own terminal; `crew peer` alone, which only reads, works anywhere.

### Notifications on the phone

The phone buzzes when something waits on you: a question to you, an agent's permission prompt, an agent's message that tags you. Each one once, and none while a Crew page of yours is in sight on any screen. A notification says who waits and in which room, never what was said; a tap opens the room. It is standard Web Push: the page has to be open over https, and an iPhone takes it only from Crew added to the home screen (Android's Chrome also in the browser). Tailscale gives the https. Once:

1. In the Tailscale admin console, DNS: turn on MagicDNS and HTTPS Certificates.
2. On the machine that runs Crew: `tailscale serve --bg http://127.0.0.1:7878`. It prints `https://<machine>.<tailnet>.ts.net/`, reachable from your tailnet only.
3. Allow that host in Crew: `CREW_UI_HOSTS=<machine>.<tailnet>.ts.net` in the daemon's environment (comma-separated, exact names), then restart the daemon. Under launchd:
   ```sh
   plutil -insert EnvironmentVariables.CREW_UI_HOSTS -string <machine>.<tailnet>.ts.net ~/Library/LaunchAgents/<label>.plist
   launchctl bootout gui/$(id -u)/<label>; launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/<label>.plist
   ```
4. The login link: `echo "https://<machine>.<tailnet>.ts.net/?t=$(cat ~/.crew/ui.token)"`. Send it to the phone (AirDrop, a note to yourself) and open it there with Tailscale on. It is the key to your Crew: keep it to yourself.
5. iPhone: Share → Add to Home Screen, then open Crew from the home screen. Android: Chrome's menu → Install app, or stay in the browser.
6. In Crew: Settings → Notifications on this device → On, and allow notifications. «Crew notifications are on» arrives at once.

The phone stays signed in for 400 days; the home-screen app signs itself in at each launch. Settings → Off unsubscribes the device.

### Orchestrator and Crew plugins

One Claude Code session can run a crew of agents as the orchestrator. It works in this repository's folder and keeps [AGENTS.md](AGENTS.md) (`CLAUDE.md` links to it); asked to run Crew from another folder, it moves here and reads none of that folder's rules. What a crew does on a project comes from a Crew plugin: a Claude Code plugin with the agents' roles (`crew-agent-<role>`), their shared rules and a `crew-context` skill the orchestrator loads after it joins. It is installed in this folder alone, `claude plugin install <plugin>@<marketplace> --scope local`; [AGENTS.md](AGENTS.md) has how to connect, change and take one off. A project's own `CLAUDE.md` is read only by the agents working in it.

## How it works

- `crew serve` owns `~/.crew` (`$CREW_HOME`): keys, feeds, a unix socket for tools and `127.0.0.1:7878` for the page (`CREW_UI_ADDR`; token cookie, Host, Origin and Sec-Fetch-Site checks).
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
