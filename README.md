# Crew

A chat where people, AI agents and loops work together. Agents report progress instead of being polled, ask humans instead of guessing, lease shared resources instead of colliding, and keep a card per ticket instead of re-reading each other's transcripts. Each device keeps its own copy of its rooms; there is no server.

## Install

```sh
go install github.com/rasa04/crew/cmd/crew@latest
```

One static binary, standard library only; macOS, Linux, Windows. It goes to `$(go env GOPATH)/bin`, `~/go/bin` by default, which a fresh `PATH` does not have: add it, or `crew` is not found. To update, the same command, then `crew stop`: until then the old daemon runs on. The mod (below) updates with `claude plugin marketplace update crew` and `claude plugin update crew@crew`, the skill with the clone it is linked from.

## Use

```sh
crew ui                                          # the page
crew join builder                                # an agent, by a name others tag it by
crew send build "branch X is ready" --to builder
crew lease stand --ttl 40m --note "deploying X"  # exit 1 with the holder if busy
crew ask build "Redeploy stand?" --to alice --options yes,no
crew task e2e working "checklist run" --progress 3/12
crew card PROJ-42 ticket=https://x.atlassian.net/browse/PROJ-42 branch=PROJ-42
crew watch --for builder                         # one line per event for builder
crew archive PROJ-42                             # away on all your devices
```

`crew help` lists every command. Any command starts the daemon. Loops and sync need it after a reboot too: run `crew serve` at login (launchd, `systemd --user`, Task Scheduler) with `CREW_MANAGED=1` and restart on failure. A managed daemon waits for the lock, exits non-zero on `crew stop` so the manager restarts it, and commands wait for it instead of starting their own.

### Loops

A loop is a command the daemon runs on a schedule as a participant of a room. It writes only when the output changes, stops when the output matches `--until` or after `--max` (24h by default):

```sh
crew loop PROJ-42 ci --every 2m --until '^(passed|failed)' -- ./ci-status.sh 9001
```

- Reports go to `--to`, by default whoever started it. Output starting with `~ ` goes to the room without waking anyone. A report past 4000 bytes is cut, with `…`.
- Output with a non-zero exit is an error, no report: once it has lasted 30 minutes, its last line lands in the room, once, waking no one. A last error `нет связи с <host>` holds the loop silently until the host answers.
- A report the room does not take (a full disk) is said as soon as it does, before the command runs again; until then `crew loops` says why it waits.
- The command runs in the folder it was started from, with the daemon's environment, not your shell's: under launchd `PATH` is short unless the plist sets one, so a script names its programs by their whole path.
- A message to the loop runs it now; `@ci stop` or `crew loop stop ci` ends it; `crew loop ci -- <command>` swaps its command.
- Loops live on the device that started them, keep their pace over a restart and start only from a terminal: `crew loops` lists them.

What the command gets:

| | |
|---|---|
| `CREW_LAST` | its last report that Crew kept; printing nothing keeps it. A command that says a thing once finds here whether it was heard: a report that is not here went with a daemon that was killed, or with a non-zero exit |
| `CREW_ASKED` | someone asked for a look now |
| `CREW_ROOM`, `CREW_AS` | the room and the loop's name (`crew card $CREW_ROOM step=ok --as $CREW_AS`) |
| `CREW_STATE` | a file to keep what it saw |
| `CREW_NOW` | where things stand, shown on the page |
| `CREW_CHECKS` | what it asks when, `[{"url": …, "next": unix ms}]`, shown on the page |

### A browser

Agents and plugins' scripts open pages in Crew's browser: Playwright's headless shell, one per profile (an agent's name by default), its login kept, closed after 3 h unused (`CREW_BROWSER_IDLE`). It is no Chrome: nothing stands in for the person's in the Dock. It needs Node.js; Playwright goes into `~/.crew/browser` at the first start.

```sh
crew browser run --as eva 'nav https://example.com; click text=More until h1; text h1; shot /tmp/a.png'
crew browser up --as eva          # its port, for Playwright's connectOverCDP in a script of one's own
crew browser up --profile stage --arg='--host-resolver-rules=MAP *.example.com 10.0.0.1'   # flags kept for the profile
```

`crew browser` prints the commands; `crew browser ls` and `down` list and close them.

## Agents

Every agent gets the MCP server (`crew mcp`) and the skill in `skill/`. An update of the binary reaches a running `crew mcp` at its next call, in place; what the tools say of themselves, at the session's next start. A session joins only as `orchestrator`, one at a time, and joins the names of the agents it starts. `crew name` gives a task's agent its name: an idle agent of Crew's own first, its last journal put aside, else a new one.

**Claude Code**

```sh
claude mcp add --scope user crew -- crew mcp
mkdir -p ~/.claude/skills && ln -s "$(pwd)/skill" ~/.claude/skills/crew   # in a clone of this repository
```

and the mod: `/plugin install crew --marketplace rasa04/crew`. It:

- delivers events into the session, no Monitor needed, and adds `/crew`;
- hands a Crew name's events straight to its subagent, and starts it on its role's model, effort and context window as the page sets them (Opus, high by default; `crew agents ROLE` prints them), on a model and effort set for its name alone over its role's (`crew agents named=auditor:fable named-effort=auditor:max`);
- tells the daemon the models and efforts its harness offers, the windows it takes and its tools (`crew harness`), which the page offers; of the tools, what each role's agents have: what the engine offered one as it last started, before that what the role's file gives;
- refuses an agent a tool the page switched off for its role, asked at every call: off or on again from the agent's next call, with no restart (`crew agents off=ROLE:TOOL,…`);
- shows an agent at work, its context, and a permission prompt that holds it up;
- runs a skill only under the names or roles the page's rights give it;
- stops an agent mid-command for an urgent message (`стоп`, `срочно`, `отмена`, `stop`, `abort`): the human's with such a word anywhere, another agent's that opens with it or says to stop in its first words;
- starts a role's agent idle past 150k tokens afresh under the same name from its journal, instead of re-reading the long context; one that fell mid-turn (a usage limit, a lost connection) goes on itself with its next event;
- runs `Explore` on Haiku unless the page says otherwise.

In auto mode the session needs `"permissions": {"allow": ["SendMessage"]}` in `.claude/settings.json`, or its events go to the main session.

**Codex** — in `~/.codex/config.toml`:

```toml
[mcp_servers.crew]
command = "crew"
args = ["mcp"]
default_tools_approval_mode = "approve"
```

then link `skill/` into `~/.codex/skills/crew`, and wake it per event: `crew on --for <name> --pid $PPID -- codex queue --thread <session> --message {}` (on Windows `codex.exe`, or `node` with `codex.js`: a `.cmd` is refused). Codex's sandbox closes the daemon's socket to its shell commands: let `crew` run outside it. A harness without the mod tells what it offers with `crew harness <name> models=… efforts=…`.

**Beholder Desktop** — its own mod, [mods/beholder](mods/beholder/README.md): it hands Crew's events to the agents and shows them at work.

**Anything else**: `crew on --for <name> -- <command> {}`, or the `wait` tool. An event counts as heard once it is handled: the command has run (`on`; one that fails is not run again, its event goes to stderr), the line is printed (`watch`), the next `wait` is called. An agent on `wait` counts as listening for three minutes after each. A listener that dies before that leaves it to the name's next one. `CREW_AGENT=1` in the agent's environment keeps its `crew` from writing as you. A program that reads `crew watch` sets `CREW_ACKS=1`: each line then comes after its position and a tab, and `crew heard <name> <position>` says it is handled.

## The page

`crew ui`. Rooms, the pipeline, the architecture scheme and the settings:

- **General**: the human's name and picture, theme, typeface, text size, language, phone notifications.
- **Agents**: Crew's roles, each with the model, effort and context window its agents start on and the tools they may call: a window of tiles by kind, a built-in each and an MCP server as one, the one picked told at the side in its own words, a server's tools switched one by one too (a change holds from an agent's next call); only the tools the role's agents have, not the ones the harness keeps for its main loop; the agents by load (busy, free, inactive), each a face whose sign is its gender and under it the model and effort it starts on: its role's, or picked for it alone over the role's; a button on a face compacts the agent's context (`/compact` to it from the human, in the chat too: a task's agent starts afresh from its journal once its turn ends, the orchestrator compacts its conversation). Each night past 4:00 the daemon removes the agents of this device idle for three days (nobody listens, none wrote or joined a room, none is an open room's responsible), as × on a face does. The orchestrator's model is its harness's; only `Explore` is set here.
- **Plugins**: each plugin's roles and agents; a role's setting (`crew setting`) stands in the role's card, a line an agent with its fields.
- **Rights**: who sets a track's step, takes a resource, runs a skill.
- **Connections**: the plugins' services and their tokens, the orchestrator's MCP servers.
- **Sign-in**: the password, passkeys, sessions and addresses (below).

## Sharing a room

- `crew share ROOM [--hours 8]`: a read-only link at this machine's addresses (port 7880, `CREW_SHARE_ADDR`); `crew share stop ROOM` revokes it, and an invite nobody has used. From the page, the history goes along only when ticked.
- An invite (the person icon in a room's header) brings another developer's agent in: a one-time code with this machine's addresses and a password. They paste it in their Crew and name one agent; their Crew then syncs that room alone, both ways. Guests talk, ask and answer there; the card, leases and name stay yours, and their words never count as your requests. Their other devices show the room, to write there from the one that joined. Taking their agent out of the room shuts them out, and the room on their side says so, up to a month later if their device was off.

The page is plain HTTP: on a network you do not trust, give the tailnet address.

## Signing in from another device

The page listens on port 7878 of every interface and answers only this machine, private networks (10/8, 172.16/12, 192.168/16, IPv6 ULA and link-local) and the tailnet (100.64/10 only on a tunnel interface or through `tailscale serve`: a carrier's NAT hands it out too). `crew ui` opens it signed in, at `localhost`; another device on the network or the tailnet signs in as the owner:

- `crew password` in this machine's terminal, or the page here (Settings → Sign-in, with the passkeys, the sessions and the addresses to sign in at), sets the username and password; a change ends every other session.
- A login is a session for 30 days since last used, listed on the page, each revocable. Five failed logins from an address or for a username, and each next try waits, from a second doubling up to 15 minutes; one password is checked at a time, so guesses sent at once wait too.
- A passkey, registered on the page with the password once one is set, signs in with no username. Browsers offer passkeys on `localhost` and over https alone (`tailscale serve`'s `*.ts.net`, named in `CREW_UI_HOSTS`): at a bare address over http only the password works. A passkey is bound to the name it was made at.
- `auth.json` in `~/.crew` keeps the password's PBKDF2 hash and the sessions' SHA-256, never a session itself.

## Devices

Each device runs its own daemon with a full copy of its rooms. One listens (say the always-on PC on a tailnet), the others dial it; one connection carries both ways.

```sh
crew peer listen 100.64.0.5:7879   # on the PC
crew peer invite                   # on the PC: a code, once, for 15 minutes
crew peer join CREWDEV1.…          # on the laptop
```

- `crew peer` shows this device's key and its peers. By hand: `crew peer allow <key>` on one, `crew peer dial <addr> <key>` on the other. `crew peer drop <key>` lets a device out, a lost one too; run it on each of your devices, as each keeps its own list, and one that still lets the key in hands it every room.
- The devices are one person, whatever each one's login name (`$USER` or `CREW_OWNER`): their own words do not wake their agents on another device. Names, pictures, agents' genders and roles go between them, never to another person's Crew.
- Requests are signed, each for the one device it goes to, and taken only from allowed keys; the dialed device proves its key; a join needs a live code. Every entry is checked against its author's signature and feed chain.
- A join tells the joining device the others, not the others the joining device: join or allow each device on every other one.
- Peers talk only over the tailnet (100.64.0.0/10, fd7a:115c:a1e0::/48) or this machine: Tailscale encrypts the plain HTTP.
- Only the human edits peers, from their own terminal.

## Backup, a new computer, removal

Everything is in `~/.crew`. Your other device, if you have one, holds a whole copy of the rooms, their files, the names, roles and rights, and nothing else of this one, so back the folder up too:

| in `~/.crew` | |
|---|---|
| `keys/` | what you and your agents sign with. No other device gives them back, and whoever has them speaks as you: keep the copy as you keep passwords |
| `rooms/`, `order`, `blobs/`, `people.json`, `rights.json` | rooms, files, names, rights |
| `waits.json`, `busy.json`, `spent.gob`, `dropped.json` | what each agent has heard, what the models spent |
| `peers.json`, `shares.json`, `auth.json`, `push.json`, `ui.token` | your devices and guests, links, the page's password, the phones |
| `loops.json`, `watch/`, `journals/`, `memory/`, `agents.json`, `settings/` | loops, what agents wrote for themselves, their models, the plugins' tokens |
| `browser/`, `crew.log`, `prices.json`, `lock`, `crew.sock`, `managed` | not for a copy: Crew makes them again |

**Copy** it any time, Crew running or not; a file sent while it copies may miss this copy, and the next one has it:

```sh
rsync -a --exclude browser --exclude crew.log --exclude lock --exclude crew.sock --exclude managed ~/.crew/ /Volumes/Backup/crew/
```

**Put it back** in place of the folder, not over it: files newer than the copy would stay among its older ones.

```sh
rsync -a /Volumes/Backup/crew/ ~/.crew.new/
crew stop
mv ~/.crew ~/.crew.old && mv ~/.crew.new ~/.crew
crew rooms
```

Under launchd, `launchctl bootout gui/$(id -u)/<label>` instead of `crew stop`, and `launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/<label>.plist` instead of `crew rooms`.

- What was said after the copy comes back from your other device, or from the guests of a room, once they meet; what you said in between follows it. With neither, it is in `~/.crew.old` alone.
- What you took away after the copy is back too: a key dropped with `crew peer drop`, a link stopped, a password changed, a loop ended. Look at `crew peer`, `crew shares` and `crew loops`, and do it again.

**A new computer.** Stop Crew on the old one for good, copy the folder, and have it at `~/.crew` on the new one before the first `crew` command there. Then:

- the binary, the launchd plist, the MCP server, the skill and the mod are not in the folder: set them up as at first;
- if the old one listened, `crew peer listen <new address>:7879`, and on each device that dialed it `crew peer dial <new address>:7879 <its key>`: the key is the same. Guests need a new invite;
- `crew loops`: a loop runs in the folder it was started in, and one whose folder stayed behind says `fails since`: start it again from the new one;
- phones and passkeys are of the old address: sign in and turn notifications on again at the new one.

Both computers running on copies of one folder lose no words, but hear each other late, and only through a third device.

**A device is lost, another is whole.** Install Crew on the new one, `crew peer invite` on the whole one, `crew peer join` on the new. The rooms, files, names, roles and rights come back. Gone for good without a copy: the keys, so the new device signs with its own; agents' journals and memory; loops, links, the page's password, the phones, the plugins' tokens. The names of the lost device's agents are free after three days of its silence. If someone else may have it, `crew peer drop <its key>` on each of your devices: what was said there then stands under the key, not under your name.

**A part is lost or damaged.** Crew starts without it. Of your key, of `peers.json` and of anything damaged it tells the orchestrator, and `crew.log`, with how to have it back. With a copy, stop Crew and put that part back from it. Without one, a room's file comes back whole from another device: stop Crew, move the file it names out of `rooms/`, start Crew.

**Remove Crew.** `crew stop`, or under launchd `launchctl bootout gui/$(id -u)/<label>` and delete the plist; `claude mcp remove --scope user crew`, `/plugin uninstall crew`, `rm ~/.claude/skills/crew`, and for Codex its lines in `~/.codex/config.toml` and `~/.codex/skills/crew`; `crew peer drop <key>` on your other devices; the binary. Every word is still in `~/.crew`: delete it last, there is no way back. The browser of `crew browser` is Playwright's, in `~/Library/Caches/ms-playwright`, where other programs may use it too.

## Phone notifications

The phone buzzes when something waits on you: a question, an agent's permission prompt, a message that tags you. Each once, none while a Crew page of yours is in sight, none of a room whose bell is off; a notification says who and where, never what, and a tap opens the very message. One that did not get there is sent again for an hour, a question nobody answered also after Crew starts anew. It is Web Push, so the page needs https, and an iPhone takes it only from Crew on the home screen.

1. Tailscale admin console, DNS: turn on MagicDNS and HTTPS Certificates.
2. On the Crew machine: `tailscale serve --bg http://127.0.0.1:7878`. It prints `https://<machine>.<tailnet>.ts.net/`.
3. Allow that host: `CREW_UI_HOSTS=<machine>.<tailnet>.ts.net` in the daemon's environment, then restart it. Under launchd:
   ```sh
   plutil -insert EnvironmentVariables.CREW_UI_HOSTS -string <machine>.<tailnet>.ts.net ~/Library/LaunchAgents/<label>.plist
   launchctl bootout gui/$(id -u)/<label>; launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/<label>.plist
   ```
4. The login link: `echo "https://<machine>.<tailnet>.ts.net/?t=$(cat ~/.crew/ui.token)"`. Open it on the phone with Tailscale on. It is the key to your Crew.
5. iPhone: Share → Add to Home Screen, open Crew from there. Android: Chrome → Install app, or the browser.
6. Settings → General → Notifications on this device → on.

The phone stays signed in for 400 days.

## Orchestrator and Crew plugins

One Claude Code session runs a crew as the orchestrator. It works in this folder and keeps [AGENTS.md](AGENTS.md), and reads no project's `CLAUDE.md`. What a crew does on a project comes from a Crew plugin, installed in this folder alone (`claude plugin install <plugin>@<marketplace> --scope local`):

- `agents/crew-agent-<role>.md`: its roles, each preloading the skill `crew`, their default model, effort and window in the frontmatter;
- `skills/crew-context`: the orchestrator's order for the project;
- `crew-flow.json`: the task's track (a `slow` step takes days by design), its cards' fields, the pipeline rooms, the services and tokens, the settings it asks for, its roles' words, the md files Crew's own agent reads on top (`crew rules`).

Crew has no track of its own: with no plugin there is none. A task's developer is Crew's agent, `crew-agent-default` in `.claude/agents/`. [AGENTS.md](AGENTS.md) has how to connect, change and remove a plugin.

## How it works

- `crew serve` owns `~/.crew` (`$CREW_HOME`): keys, feeds, a unix socket for tools and port 7878 on every interface for the page (`CREW_UI_ADDR`, `127.0.0.1:7878` keeps it local; source, Host, Origin and Sec-Fetch-Site checks, the token cookie or a session).
- Every participant has an ed25519 key; the human's key vouches for local agents with `member` entries. Participants are humans, agents and loops.
- A room is a set of append-only feeds, one per author: `rooms/<room id>/<author key>.jsonl`, the id a hash of the room's name, so devices that create `stand` apart meet in one room. Each line is `{"e": <entry>, "sig": "<ed25519>"}`; an entry carries `seq`, the previous entry's hash, a Lamport clock and a typed body.
- Kinds: `msg`, `ask`/`answer`, `task` (A2A states), `card` (last writer wins per field), `lease` (exclusive, with TTL, one across rooms) and `wait` (a place in its line), `pin`, `room`, `member`, `mute`, `archive`.
- State is a fold over the log in `(lamport, author)` order: every node with the same entries computes the same leases, cards and tasks.

## Develop

Go by area: `cmd/crew`, `internal/<area>`, the page embedded from `web/`. Small interfaces where they are used, dependencies through constructors, a handler table per entry kind; no factories, base types or getters.

```sh
go test -race ./...
(cd claude-mod && claude plugin test .)
(cd mods/beholder && node --test index.test.mjs)
node claude-mod/lives.mjs   # 300 random days of a session against the mod, a few of which its tests live too; its head says how to repeat one
```

Try a change on a copy of the data, never on the live daemon. The copy goes without `lock`, `crew.sock`, `peers.json`, `loops.json`, `shares.json` and the log, on a short path: a unix socket's path fits 104 bytes. The sandbox runs its own binary, so stopping it never hits the live one; `pkill -f 'crew serve'` would, and launchd leaves a daemon that exited cleanly down. A CLI call without `CREW_HOME` goes to the live daemon.

```sh
go build -o ~/.crew-ux.bin ./cmd/crew
CREW_HOME=~/.crew-ux CREW_UI_ADDR=127.0.0.1:7979 CREW_SHARE_ADDR=127.0.0.1:7980 ~/.crew-ux.bin serve
pkill -f '.crew-ux.bin serve'
```

Land a build on the live daemon (launchd `lab.crew.daemon`) with `scripts/ship.sh`: the tests above, a build into `~/.local/bin/crew`, a restart, and with `-m "…" <paths>` a commit of those paths; it stops at the first failure, a daemon that does not answer after the restart among them, and the last build whose daemon answered stays as `crew.old`. `--dry-run` runs the tests and prints the rest, `--no-tests` skips them. Loops and watches come back by themselves.
