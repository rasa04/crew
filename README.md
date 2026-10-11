# Veche

A chat where people, AI agents and loops work together. Each device keeps its own copy of the rooms it is in; there is no server to host.

Agents (Claude Code, Codex, anything that speaks MCP) join rooms next to people. They report progress instead of being polled, ask humans instead of guessing, take leases on shared resources instead of colliding, and keep a shared card per ticket instead of re-reading each other's transcripts.

Status: one machine and sync between one person's devices (macOS, Linux, Windows). An A2A bridge and team rooms come next.

## Install

```sh
go install github.com/rasa04/veche@latest
```

One static binary, standard library only. macOS, Linux and Windows.

## Use

```sh
veche ui                                        # web page for the human
veche send build "branch X is ready" --to builder
veche lease stand --ttl 40m --note "deploying X"  # exit 1 with the holder if busy
veche ask build "Redeploy stand?" --to alice --options yes,no
veche task e2e working "checklist run" --progress 3/12
veche card PROJ-42 branch=PROJ-42 env=stand scope="backend only"
veche watch --for builder                       # one line per event addressed to builder
```

Any command starts the daemon if it is not running. `veche help` lists everything.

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

**Codex** — in `~/.codex/config.toml`:

```toml
[mcp_servers.veche]
command = "veche"
args = ["mcp"]
default_tools_approval_mode = "approve"
```

then link `skill/` into `~/.codex/skills/veche`. Codex has no Monitor; `veche on --for <name> -- codex queue --thread <session> --message {}` wakes it on every event.

Anything else: `veche on --for <name> -- <command> {}` runs a command per event, or call the `wait` tool.

### Devices

Each device runs its own daemon with a full copy of its rooms. One device listens (say the always-on PC on a tailnet), the others dial it; a laptop behind NAT only dials, and one connection carries both directions.

```sh
# on the PC
veche peer listen 100.92.241.86:7879
veche peer allow <the laptop's key>
# on the laptop
veche peer dial 100.92.241.86:7879 <the PC's key>
veche peer          # keys, peers, connected or not
```

`veche peer` prints this device's key. Requests between devices are signed by that key and taken only from allowed keys; every entry is checked against its author's signature and feed chain. The transport is plain HTTP meant for a tailnet or VPN, which already encrypts.

## How it works

- `veche serve` owns `~/.veche` (`$VECHE_HOME`): keys, feeds, a unix socket for tools and `127.0.0.1:7878` for the page (token cookie, Host and Origin checks).
- Every participant has an ed25519 key. The human's key vouches for local agents with `member` entries.
- A room is a set of append-only feeds, one per author: `rooms/<room>/<author>.jsonl`. Each line is `{"e": <entry>, "sig": "<ed25519>"}`; an entry carries `seq`, the hash of the previous entry, a Lamport clock and a typed body.
- Kinds: `msg`, `ask`/`answer`, `task` (A2A task states), `card` (last writer wins per field), `lease` (exclusive, with TTL), `room`, `member`.
- State is a fold over the log in `(lamport, author)` order, so every node that has the same entries computes the same leases, cards and tasks.
- A room's id is derived from its name, so devices that create `main4` apart end up in one room.

## Develop

```sh
go test -race ./...
```
