# Backlog

What Crew does not do yet, easiest first. A ceiling in the code is marked `ponytail:` at its line, with what lifts it.

## Medium: half a day to a day

1. The `Veche-*` sync headers go to a device that does not tell its build (`setHeader` in `internal/peer/peer.go`): drop them once every device runs a build that tells it.

## Hard: days, or a design first

2. Fresh context for agents: an agent past a threshold of its context, between steps, starts again from its journal and its room's card. Re-reading long contexts is most of the usage.
3. A device joins with one code, as a guest joins a room: no hand-edited `peers.json`.
4. The host's other devices show unnamed on a guest's side (`internal/fold/room.go:203`): either the inviting device vouches for the host's other devices in ordinary member entries, or devices' keys get certificates signed by their person (item 7).
5. A write synced from another device is not checked against rights (`internal/fold/rights.go:9`): rights would go into the log as an entry the human signs, so every device judges a write by the rights in force at its place. Not needed while all agents write from one device.
6. One mutex, everything in memory (`internal/store/store.go:161`): fine for megabytes a year; split by room near a million entries in one.
7. A person is a human name, and people are not synced (`internal/fold/roster.go:62`, `internal/fold/people.go:6`): several people in one Crew need certificates of their devices' keys.

## Kept as is

- GitHub CI stays off (`.github/workflows/test.yml`); the tests run before every push by hand.
- Share links are plain HTTP (`internal/api/share.go:14`), for colleagues on the same network; device sync goes over Tailscale only.
- An agent is told from a human by Claude Code's and Codex's environment (`internal/cli/cli.go:1136`); another harness sets `CREW_AGENT=1`.
- What a loop run leaves running lives on, as under cron (`internal/loop/loop.go:456`).
- A referenced file deleted by hand while the daemon runs is fetched again after its restart.
