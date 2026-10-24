# Backlog

What Crew does not do yet, easiest first. A ceiling in the code is marked `ponytail:` at its line, with what lifts it.

## Hard: days, or a design first

3. The host's other devices show unnamed on a guest's side (`internal/fold/room.go:203`): either the inviting device vouches for the host's other devices in ordinary member entries, or devices' keys get certificates signed by their person (item 6).
4. A write synced from another device is not checked against rights (`internal/fold/rights.go:9`): rights would go into the log as an entry the human signs, so every device judges a write by the rights in force at its place. Not needed while all agents write from one device.
6. A person is a human name, and people are not synced (`internal/fold/roster.go:62`, `internal/fold/people.go:6`): several people in one Crew need certificates of their devices' keys.

## Kept as is

- GitHub CI stays off (`.github/workflows/test.yml`); the tests run before every push by hand.
- Share links are plain HTTP (`internal/api/share.go:14`), for colleagues on the same network; device sync goes over Tailscale only.
- An agent is told from a human by Claude Code's and Codex's environment (`internal/cli/cli.go:1161`); another harness sets `CREW_AGENT=1`.
- What a loop run leaves running lives on, as under cron (`internal/loop/loop.go:456`).
- A referenced file deleted by hand while the daemon runs is fetched again after its restart.
- One mutex, everything in memory (`internal/store/store.go`, measured by `BenchmarkScale`): a lock per room would spare a write one fsync at most; memory runs out first, near 2 GB at 1.1–1.5M entries, years away at ~1000 entries a day.
