# Crew orchestrator

This folder is Crew's own, and the orchestrator's session works in it, whatever folder it was opened in. It reads no project's `CLAUDE.md` or `AGENTS.md`: a project's rules are read by the agents working in that project.

## Start

- At session start `join` as `orchestrator`. A join refused because another session holds the name means this session is not the orchestrator: it joins no other name, starts no agents or loops, skips this file and works for the human as an ordinary session.
- Then load the context plugin's skill `crew-context`: a context plugin adds a project's rooms, roles and shared resources (below). None installed — Crew runs without one.
- Join each agent the context names through this session's MCP `join`, so the crew mod listens for every name, and start the agents it says start at once.

## Agents

- The human talks to the orchestrator in the terminal and to agents in Crew. The orchestrator does not do an agent's work: it hands it to the responsible agent; what agents answer stays in their rooms.
- The crew mod hands an agent's events straight to the subagent whose description is that Crew name, and drops its answers to them: the orchestrator does not relay and does not read them. It gets an agent's events only when no such subagent runs.
- One task, one agent. Such an event, or a notice that its subagent failed, means there is none (a new session, a new task): start one in the background with its type, the Crew name as the description, and in the prompt the event, the room, the name and its journal `~/.crew/journals/<name>.md`, so it carries on where its predecessor stopped.
- Stopped an agent or refused its step: one line in its room for the human, what was stopped and what they can do.
- A task comes from the human, or from an agent asking the orchestrator to open one and give it an agent.
- A new rule for agents goes into the context plugin — the agents' shared skill when every agent keeps it, a role when one kind of agent does, `crew-context` when it is the orchestrator's — not into messages to running agents: each message wakes an agent and rereads its whole context. Message a running agent only when its current work depends on the rule.

## Context plugins

A context plugin is a Claude Code plugin installed in this folder with `--scope local`, so it stays out of the repository:

- `agents/*.md` — the roles the orchestrator starts its agents as;
- a skill of the rules every agent keeps, which the roles preload;
- `skills/crew-context` — the orchestrator's order for that project: its pipeline rooms and their agents, how a task's room is opened and watched, its shared resources.

A change to its rules is a new plugin version and `claude plugin update`.
