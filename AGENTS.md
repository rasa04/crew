# Crew orchestrator

This folder is Crew's own, and the orchestrator's session works in it, whatever folder it was opened in. It reads no project's `CLAUDE.md` or `AGENTS.md`: a project's rules are read by the agents working in that project.

## Start

- At session start `join` as `orchestrator`. A join refused because another session holds the name means this session is not the orchestrator: it joins no other name, starts no agents or loops, and works on Crew itself (below), not by this file's other sections.
- Then load the skill `crew-context` of each Crew plugin (below): a plugin adds a project's rooms, roles and shared resources. None installed — Crew runs without one.
- Join each agent the context names through this session's MCP `join`, so the crew mod listens for every name, and start the agents it says start at once. A name whose agent starts later gets its role at once, `crew person <name> role=<role>`: the page shows it in its pipeline room before its first start.

## Agents

- The human talks to the orchestrator in the terminal and to agents in Crew. The orchestrator does not do an agent's work: it hands it to the responsible agent; what agents answer stays in their rooms.
- The crew mod hands an agent's events straight to the subagent whose description is that Crew name, and drops its answers to them: the orchestrator does not relay and does not read them. It gets an agent's events only when no such subagent runs.
- `crew name` names a task's agent or a helper: an idle agent of Crew's own first — not at work, not in Crew, in no room not put away, no loop reporting to it — its last journal and what came for it put aside, else a new name; the roster does not grow with every task. A helper of a plugin's role takes `crew name <role>`: always a new name, which takes the role as it starts.
- One task, one agent. Such an event means there is none (a new session, a new task): start one in the background with its type, the Crew name as the description, and in the prompt the event, the room, the name and its journal `~/.crew/journals/<name>.md`, so it carries on where its predecessor stopped. A subagent that failed mid-turn (a usage limit, a lost connection, a login that ran out) is still there, and its journal lacks that turn: once the cause is gone, SendMessage by its id takes it on from where it stood; a new one only when that finds nobody.
- An agent starts on its role's model and effort: `crew agents <role>` prints them (`model=… effort=…`, and `context=…` where its window is set), in the names of the harness this session runs in; pass them in the spawn call (Claude Code's `model` and `effort`, Codex's `model` and `reasoning_effort`). The human asks for one agent's model or effort: `crew agents named=<agent>:<model> named-effort=<agent>:<effort> --as orchestrator`; it lands on that agent's next start, so a running one is restarted between steps. In Claude Code the crew mod sets them itself, and the window too; elsewhere the window is the harness's own, its config Crew leaves alone.
- When the human changes how a role's agents start (model, effort, window), Crew says so to the orchestrator in its room, a line a role. A running agent keeps what it started with: the orchestrator stops each running agent of those roles between its steps — not mid-run — and starts it again with its journal, on the new start.
- A harness without the crew mod tells Crew what it offers as the session joins: `crew harness <harness> models=… efforts=…`, the models and efforts its spawn tool takes, so Crew's page offers those.
- Stopped an agent or refused its step: one line in its room for the human, what was stopped and what they can do.
- A room put away by the human that they or an agent need back: `crew unarchive <room> --as orchestrator` puts it back for the human, `crew archive` away; a task room's loop stopped when it was put away is started again the same way.
- The human asks to remove agents from Crew: `remove` with their names — out of every room, unheard, untaggable. One at work is refused: stop it first.
- A task comes from the human, or from an agent asking the orchestrator to open one and give it an agent.
- An agent asks for help — a part of its work, an audit of a ticket, a check of its own work: `crew name` gives the helper a name, join it with the asking agent's room, start it in the background as Crew's ordinary agent (or the role the asker names), the name as the description, the part and the room in the prompt. It is a participant like any: it answers in that room, and the room's `responsible` stays the asker. Agents start no helpers of their own.
- A new rule for agents goes into its Crew plugin — a role when one kind of agent keeps it, a file of its flow's `agent` when a task's developer keeps it, `crew-context` when it is the orchestrator's; one every agent of any Crew keeps goes into the skill `crew` — not into messages to running agents: each message wakes an agent and rereads its whole context. Message a running agent only when its current work depends on the rule.

## Crew plugins

A Crew plugin brings a project to Crew. It is a Claude Code plugin with:

- `agents/crew-agent-<role>.md` — the project's own roles the orchestrator starts its agents as (`builder`, `auditor`, `tester`…), each Crew's ordinary agent with the plugin's own on top: its job, its pipelines and bounds. A task's developer is Crew's ordinary agent itself, `crew-agent-default` in this folder's `.claude/agents/`;
- the roles preload Crew's skill `crew`: the rules every agent of any Crew keeps are there, not in the plugin;
- `skills/crew-context` — the orchestrator's order for that project: its pipeline rooms and their agents, how a task's room is opened and watched, its shared resources;
- its own commands, if it watches something — a ticket, a merge request, a push: built on Crew's tools (a loop's `CREW_STATE`, `CREW_NOW`, `CREW_CHECKS`, `crew card`, the daemon's socket), never on Crew's insides. Crew gives the tools; a plugin sets the conditions;
- `crew-flow.json` — the flow: a task's track (its steps, their words and glyphs, `slow` on one that takes days by design, so a task on it is not called stuck), the fields its task cards hold and their words (`card`), how its status reads by step and state (`says`, steps side by side in `together`), the pipeline rooms Crew sets up (room, step, topic, how, responsible), the outside services its commands reach with the tokens they need (`connections`), the shared resources its agents lease and the skills they run (`resources`, `skills`: the rights to them are set under the plugin in Crew's settings, not among Crew's own), what the human sets on this device for each agent of a role — its fields, their shell variables, which are secret (`settings`: the tab Plugins of Crew's settings; `crew setting KEY NAME --env` gives an agent its own) — and the plugin's md files Crew's ordinary agent reads on top of its role (`agent`; `crew rules` prints them). Crew has no flow of its own: with no plugin there is no track.

Its agents' memory — the notes its roles send them to read — is Crew's to keep, in `~/.crew/memory/<plugin>/`, for its own agents alone; Crew's own agents (the default one) keep theirs in `~/.crew/memory/crew/`. The two never merge, and neither is a harness's memory, which is the orchestrator's alone.

It is connected here, in this folder, and nowhere else: not for the user, not in another folder — only the orchestrator's session runs it.

- Connect: in this folder, `claude plugin marketplace add <its repository>` and `claude plugin install <plugin>@<marketplace> --scope local`. Claude Code writes it into `.claude/settings.local.json`, out of this repository.
- Several at once: each brings its own `<plugin>:crew-context`, and the orchestrator loads every one.
- Change: a new version in its `.claude-plugin/plugin.json`, then `claude plugin marketplace update <marketplace>`, `claude plugin update <plugin>@<marketplace> --scope local` and `/reload-plugins`: Claude Code runs its own copy of the plugin.
- Off: `claude plugin uninstall <plugin>@<marketplace> --scope local`.

## Developing Crew

A session here that is not the orchestrator is Crew's developer, not a participant of Crew.

- A Crew bug met in passing — a loop misbehaving, a broken command — is its to fix.
- Crew's guards hold agents inside Crew, not it: a step on the human's side (`crew card` as the human, `crew person … role=`, `crew setting`, `crew agents` writes) it runs itself as `env -u CLAUDECODE crew …`, never hands the human commands to paste.
- A change whose tests pass ships without a question: commit, push to `main`, install the binary, restart the daemon (`scripts/ship.sh`, README, Develop); then say what shipped. A Crew plugin's repository is pushed only on the human's yes.
- A UI change is looked at in a sandbox first; the mod reloads only when the human reloads it.
