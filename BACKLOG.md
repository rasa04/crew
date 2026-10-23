# Backlog

What Crew knowingly does not do yet. Each ceiling is marked `ponytail:` at its line in the code, with what lifts it.

## Storage

- Files sent in rooms are never collected (`blobs.go:6`): free the disk by deleting one by hand on each device; collect the unreferenced ones once the disk matters.
- Feed writes have no fsync (`feed.go:109`), and signatures are not checked again on load (`feed.go:170`): after a power loss the arrival order may need a rebuild.
- One mutex, everything in memory (`store.go:338`): fine for megabytes a year; split by room near a million entries in one.
- Who works is saved only when the daemon stops (`busy.go:8`): a `kill -9` loses it until the agents report again.
- Read cursors have no age limit (`store.go:1646`).

## People and rights

- A person is a human name, and people are not synced (`store.go:1753`, `people.go:6`): several people in one Crew need certificates of their devices' keys.
- A write synced from another device is not checked against this device's rights (`rights.go:9`).
- Guests: an entry ordered before their admission counts as a stranger's (`store.go:525`); the host's other devices show unnamed on the guest's side (`store.go:555`).
- An agent is told from a human by Claude Code's and Codex's environment (`main.go:1005`); another harness sets `CREW_AGENT=1`.

## Sync and sharing

- Share links are plain HTTP (`share.go:14`), meant for colleagues on the same network; device sync goes over Tailscale only.
- A file a round failed to fetch is asked again only by the dialing side (`blobs.go:229`), and each round walks every entry to find such files; a guest's file check walks the room's log per file (`share.go:453`).
- The largest file must arrive within the peer read timeout, about 0.7 Mbit/s (`sync.go:759`).
- Names left from Veche: the `Veche-*` sync headers (`sync.go:296`), `veche.sock` (`server.go:130`), the page's `veche.` settings keys (`ui.html`): drop each once no device, process or browser uses it.

## Loops and watchers

- One loop run gets 10 minutes (`loop.go:30`); what a run leaves running lives on, as under cron (`loop.go:425`).
- A lease two devices granted apart is released by the loser's device: one that never syncs again holds it until its ttl (`lease.go:52`).
- Everyone waiting on a resource hears at once and the first take wins (`lease.go:75`): a queue when agents start fighting over a stand.
- The same failed command reported again after a fix goes unsaid (`main.go:384`).
- The mod's event timers (`GATHER_MS`, `BATCH_MS` in `claude-mod/hooks/register.ts`) are fixed: an event test takes 150 ms at least.
- The mod reads Claude Code's transcript layout for an agent's context (`register.ts:390`) and a subset of YAML in agent files (`register.ts:274`).
