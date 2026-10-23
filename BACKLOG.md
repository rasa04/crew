# Backlog

What Crew does not do yet, easiest first. A ceiling in the code is marked `ponytail:` at its line, with what lifts it.

## Easy: an hour or two

1. GitHub CI is disabled (`.github/workflows/test.yml`): enable it once the account's billing allows.

## Medium: half a day to a day

2. Devices do not tell each other their build, so the `Veche-*` sync headers stay for builds older than the rename (`sync.go:296`): exchange the build first, then drop them.
3. Only the dialing side asks again for a file a round failed to fetch (`missingFiles` in `blobs.go`): the listener asking too needs a request back to the dialer.
4. The queue for a resource is kept by the device holding the waiters (`lease.go:109`): agents of two devices waiting on one resource are not lined up together.
5. A push to the phone when an agent waits on its human.
6. A summary per task and per agent: time and usage spent, where agents get stuck.

## Hard: days, or a design first

7. Fresh context for agents: an agent past a threshold of its context, between steps, starts again from its journal and its room's card. Re-reading long contexts is most of the usage.
8. A device joins with one code, as a guest joins a room: no hand-edited `peers.json`.
9. The host's other devices show unnamed on a guest's side (`store.go:582`): either the inviting device vouches for the host's other devices in ordinary member entries, or devices' keys get certificates signed by their person (item 12).
10. A write synced from another device is not checked against rights (`rights.go:9`): rights would go into the log as an entry the human signs, so every device judges a write by the rights in force at its place. Not needed while all agents write from one device.
11. One mutex, everything in memory (`store.go:338`): fine for megabytes a year; split by room near a million entries in one.
12. A person is a human name, and people are not synced (`store.go:1753`, `people.go:6`): several people in one Crew need certificates of their devices' keys.

## Kept as is

- Share links are plain HTTP (`share.go:14`), for colleagues on the same network; device sync goes over Tailscale only.
- An agent is told from a human by Claude Code's and Codex's environment (`main.go:1005`); another harness sets `CREW_AGENT=1`.
- What a loop run leaves running lives on, as under cron (`loop.go:425`).
- A referenced file deleted by hand while the daemon runs is fetched again after its restart.
