# Backlog

What Crew does not do yet, easiest first. A ceiling in the code is marked `ponytail:` or `shortcut:` at its line, with what lifts it.

## To do

- The orchestrator's spent day starts over after `/clear`: `busy.json` keeps one transcript a name, it needs the day's list.
- The day's usage is counted anew after every start of the daemon, 7 s of a core on 1.3 GB of transcripts: keep how far each is counted, as `spent.gob` does for rooms.
- A thread, a search and a short id walk the whole room, 26 ms at a million entries: an index by thread when a room gets there.
- Every event in the open room reads its 300 entries again, 20 KB packed: on a slow line send the new ones only.
- A file cut off on its way to the device that listens starts over; the one that dials goes on from where it was cut. Over a link that carries 2 MB between two breaks no file above that ever gets there. The way there needs a new request: pieces, each signed, and the listener keeping what came.
- Crew's mod for Codex: Claude Code has `claude-mod`, Beholder `mods/beholder`; Codex has none, so an agent there gets no Crew events and no role rules.

## Questions for the human

1. Several people in one Crew, as a team rather than guests in one room (`SameHuman` in `internal/fold/roster.go`): today a person is a human name, and only one person's devices sync whole rooms. Is it wanted? If yes, the design: each person gets a key of their own; it signs a certificate for every device key of theirs, and the certificates ride the sync as entries. Every device then knows who a key is by its certificate, not by a login name, so two people named alike stay apart, a join reaches all your devices at once (`internal/peer/invite.go`, the ponytail at `join`) and a device can be revoked. Rights and people already ride the sync between devices; they would go by person. Days of work; nothing in today's use needs it.

## Kept as is

- GitHub CI stays off (`.github/workflows/test.yml`); the tests run before every push by hand.
- Share links are plain HTTP (`internal/api/share.go`), for colleagues on the same network; device sync goes over Tailscale only.
- An agent is told from a human by Claude Code's and Codex's environment (`inAgent` in `internal/cli/cli.go`); another harness sets `CREW_AGENT=1`.
- What a loop run leaves running lives on, as under cron (`exec` in `internal/loop/loop.go`).
- A referenced file deleted by hand while the daemon runs is fetched again after its restart.
- One mutex, everything in memory (`internal/store/store.go`, measured by `BenchmarkScale`): a lock per room would spare a write one fsync at most; memory runs out first, near 2 GB at 1.1–1.5M entries, years away at ~1000 entries a day.
