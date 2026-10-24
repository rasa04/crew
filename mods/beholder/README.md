# Crew mod for Beholder

What Crew says to the names an agent of Beholder Desktop joined reaches that agent, or the subagent working under the name (its description), as Crew's mod for Claude Code does there. One plugin file, no dependencies.

Beholder loads it by its path. In `~/.beholder/profiles/desktop/cordis.patch.yml`:

```yaml
- insert:
    - id: mcp-crew
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: crew
        transport: stdio
        command: /Users/<you>/.local/bin/crew
        args: [mcp]
    - id: crew-mod
      name: /Users/<you>/lab/crew/mods/beholder/index.mjs
      config:
        crewBin: /Users/<you>/.local/bin/crew
```

The first row gives the agents Crew's tools (`mcp__crew__join` and the rest); the second hands them Crew's events. The YAML takes effect live; a change to the mod's file, after Beholder restarts.

Tests: `node --test mods/beholder/index.test.mjs`.
