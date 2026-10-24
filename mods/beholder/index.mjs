// Crew's mod for Beholder (its harness, DSH): what Crew says to the names an
// agent joined reaches that agent, or the subagent working under the name, as
// Crew's mod for Claude Code does there. A Cordis plugin loaded by its path
// from the profile's cordis.patch.yml; no dependencies.
//
// ponytail: names live as long as the app; persisting them across a restart,
// marking agents busy and choosing their model are the Claude Code mod's
// extras, added here when Beholder runs Crew's agents.
import { spawn } from 'node:child_process'
import { randomUUID } from 'node:crypto'
import { createInterface } from 'node:readline'

export const name = 'crew'
export const inject = ['agents']

const SOURCE = Object.freeze({ kind: 'plugin', plugin: 'crew' })
const GATHER_MS = 100 // lines that come together go together

// message: a user message of the plugin's, as Beholder's agents take it.
export const message = text => Object.freeze({ id: randomUUID(), role: 'user', content: [{ type: 'text', text }], source: SOURCE })

// split: a watch line for several names starts with the name and a tab; for one, it is that name's.
export function split(line, names) {
  const tab = line.indexOf('\t')
  if (names.length > 1 && tab > 0 && names.includes(line.slice(0, tab))) return [line.slice(0, tab), line.slice(tab + 1)]
  return [names[0], line]
}

// frame: lines for the agent that joined the name, or for the subagent working as it.
export function frame(lines, name, toSubagent) {
  const head = toSubagent ? `Crew → ${name} (answer with send; nothing to do: one word):` : `Crew for ${name}:`
  return [head, ...lines].join('\n')
}

export function apply(ctx, config = {}) {
  const crew = config.crewBin || 'crew'
  const names = new Map() // a Crew name → the agent that joined it
  let watch = null
  const pending = new Map() // name → lines gathered
  let timer = null

  const deliver = async () => {
    timer = null
    const batch = [...pending]
    pending.clear()
    for (const [who, lines] of batch) {
      const owner = names.get(who)
      if (!owner) continue
      const child = await subagent(owner, who)
      const to = child ?? owner
      try {
        to.steer(message(frame(lines, who, !!child))) // an idle agent starts a turn on it
      } catch (e) {
        ctx.logger?.warn?.(`crew: could not hand ${who} its events: ${e}`)
      }
    }
  }

  // subagent: the live child of owner whose description is the name, if any.
  const subagent = async (owner, who) => {
    const subs = ctx.get?.('subagents'), agents = ctx.get?.('agents')
    if (!subs || !agents || owner.id === undefined) return null
    try {
      const kid = (await subs.listChildren(owner.id)).find(c => c.label === who && c.activity !== 'closed')
      return kid ? agents.get(kid.id) ?? null : null
    } catch {
      return null
    }
  }

  const listen = () => {
    watch?.kill()
    watch = null
    if (names.size === 0) return
    const list = [...names.keys()]
    // --session: the app's process, the one crew mcp runs under, so a join again stays this app's.
    watch = spawn(crew, ['watch', '--for', list.join(','), '--session', String(process.pid)], { stdio: ['ignore', 'pipe', 'pipe'] })
    createInterface({ input: watch.stdout }).on('line', line => {
      const [who, text] = split(line, list)
      if (!pending.has(who)) pending.set(who, [])
      pending.get(who).push(text)
      timer ??= setTimeout(deliver, GATHER_MS)
    })
    watch.on('exit', code => { if (code) ctx.logger?.warn?.(`crew: crew watch ended with ${code}`) })
  }

  // A join that went through: the name is the joining agent's from now on.
  ctx.on('tools/post-execute', (exec, result, next) => {
    if (exec.name === 'mcp__crew__join' && !result.isError && exec.agent && typeof exec.arguments?.name === 'string') {
      names.set(exec.arguments.name, exec.agent)
      listen()
    }
    return next()
  })
  ctx.effect(() => () => { watch?.kill(); clearTimeout(timer) })
}
