# Backlog

What Crew does not do yet, easiest first. A ceiling in the code is marked `ponytail:` at its line, with what lifts it.

## Medium: half a day to a day

1. A turn let pass is written by the waiter's own device only (`settle` in `lease.go`): while that device is off, its waiter holds the others up two minutes at every release for a day; any device writing the pass would end it.
2. A push subscription that the browser renews (`pushsubscriptionchange`) is not followed: notifications stop until turned on again in Settings.
3. What a task cost counts an answer once per transcript file, not across a resumed session's files; transcripts the mod reported are forgotten on a daemon restart (subagents are found by their meta files anyway).
4. The `Veche-*` sync headers go to a device that does not tell its build (`setHeader` in `sync.go`): drop them once every device runs a build that tells it.

## Hard: days, or a design first

5. Fresh context for agents: an agent past a threshold of its context, between steps, starts again from its journal and its room's card. Re-reading long contexts is most of the usage.
6. A device joins with one code, as a guest joins a room: no hand-edited `peers.json`.
7. The host's other devices show unnamed on a guest's side (`store.go:592`): either the inviting device vouches for the host's other devices in ordinary member entries, or devices' keys get certificates signed by their person (item 10).
8. A write synced from another device is not checked against rights (`rights.go:9`): rights would go into the log as an entry the human signs, so every device judges a write by the rights in force at its place. Not needed while all agents write from one device.
9. One mutex, everything in memory (`store.go:338`): fine for megabytes a year; split by room near a million entries in one.
10. A person is a human name, and people are not synced (`store.go:1753`, `people.go:6`): several people in one Crew need certificates of their devices' keys.

## Kept as is

- GitHub CI stays off (`.github/workflows/test.yml`); the tests run before every push by hand.
- Share links are plain HTTP (`share.go:14`), for colleagues on the same network; device sync goes over Tailscale only.
- An agent is told from a human by Claude Code's and Codex's environment (`main.go:1005`); another harness sets `CREW_AGENT=1`.
- What a loop run leaves running lives on, as under cron (`loop.go:425`).
- A referenced file deleted by hand while the daemon runs is fetched again after its restart.
