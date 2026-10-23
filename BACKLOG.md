# Backlog

What Crew does not do yet, easiest first. A ceiling in the code is marked `ponytail:` at its line, with what lifts it.

## Easy: an hour or two

1. Read cursors have no age limit (`store.go:1646`).
2. The same failed command reported again after a fix goes unsaid (`main.go:384`): clear the saved refusal on success.
3. One loop run gets 10 minutes (`loop.go:30`): a per-loop timeout.
4. Who works is saved only when the daemon stops (`busy.go:8`): a `kill -9` loses it until the agents report again; save it as it changes.
5. The largest file must arrive within the peer read timeout, about 0.7 Mbit/s (`sync.go:759`): scale the timeout by the file's size.
6. The mod's event timers (`GATHER_MS`, `BATCH_MS` in `claude-mod/hooks/register.ts`) are fixed: an event test takes 150 ms at least; make them injectable.
7. GitHub CI is disabled (`.github/workflows/test.yml`): enable it once the account's billing allows.

## Medium: half a day to a day

8. Everyone waiting on a resource hears at once and the first take wins (`lease.go:75`): a queue, now that the builder and three testers share main4.
9. Names left from Veche: the `Veche-*` sync headers (`sync.go:296`), `veche.sock` (`server.go:130`), the page's `veche.` settings keys (`ui.html`): drop each once no device, process or browser uses it.
10. A file a round failed to fetch is asked again only by the dialing side (`blobs.go:229`); each round walks every entry to find such files, and a guest's file check walks the room's log per file (`share.go:453`): index files by room.
11. Feed writes have no fsync (`feed.go:109`), and signatures are not checked again on load (`feed.go:170`).
12. A lease two devices granted apart is released by the loser's device: one that never syncs again holds it until its ttl (`lease.go:52`).
13. Guests: an entry ordered before their admission counts as a stranger's (`store.go:525`); the host's other devices show unnamed on the guest's side (`store.go:555`).
14. The mod reads Claude Code's transcript layout for an agent's context (`register.ts:390`) and a subset of YAML in agent files (`register.ts:274`): it breaks when either changes.
15. Files sent in rooms are never collected (`blobs.go:6`): collect the ones no entry references, on every device.
16. A push to the phone when an agent waits on its human.
17. A summary per task and per agent: time and usage spent, where agents get stuck.

## Hard: days, or a design first

18. Fresh context for agents: an agent past a threshold of its context, between steps, starts again from its journal and its room's card. Re-reading long contexts is most of the usage.
19. A device joins with one code, as a guest joins a room: no hand-edited `peers.json`.
20. A write synced from another device is not checked against this device's rights (`rights.go:9`).
21. One mutex, everything in memory (`store.go:338`): fine for megabytes a year; split by room near a million entries in one.
22. A person is a human name, and people are not synced (`store.go:1753`, `people.go:6`): several people in one Crew need certificates of their devices' keys.

## Kept as is

- Share links are plain HTTP (`share.go:14`), for colleagues on the same network; device sync goes over Tailscale only.
- An agent is told from a human by Claude Code's and Codex's environment (`main.go:1005`); another harness sets `CREW_AGENT=1`.
- What a loop run leaves running lives on, as under cron (`loop.go:425`).
