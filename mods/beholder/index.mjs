// Crew's mod for Beholder (its harness, DSH), as Crew's mod for Claude Code is
// there: what Crew says to the names an agent joined reaches that agent, or
// the subagent working under the name (its description); a subagent under a
// Crew name starts with its role's rules: a plugin's role from where Claude
// Code installed the plugin, Crew's own agent from Crew's folder with what the
// plugins add to it; a resting subagent wakes for its events; the page shows an
// agent at work while it works; the names an agent joined come back with its
// session after a restart, and go when it leaves Crew. A Cordis plugin loaded
// by its path from the profile's cordis.patch.yml; no dependencies.
//
// ponytail: no model or context window from the page (Beholder runs its own
// models), no successor past a context mark, no skill rights; added when
// Beholder's agents need them.
import { spawn, execFile } from 'node:child_process'
import { randomUUID } from 'node:crypto'
import { createInterface } from 'node:readline'
import { readFileSync, writeFileSync, renameSync, mkdirSync, existsSync } from 'node:fs'
import { homedir } from 'node:os'
import { join, dirname } from 'node:path'
import { fileURLToPath } from 'node:url'

export const name = 'crew'
export const inject = ['agents']

const SOURCE = Object.freeze({ kind: 'plugin', plugin: 'crew' })
const GATHER_MS = 100 // lines that come together go together
const BEAT_MS = 30_000 // how often a step at work says so; crew busy lasts 10 minutes
const OWN = join(dirname(fileURLToPath(import.meta.url)), '..', '..', '.claude', 'agents') // Crew's own role, the default agent's, in Crew's folder
const ROLES_KEPT = 500 // subagents whose role is remembered across restarts: the oldest go past it

// message: a user message of the plugin's, as Beholder's agents take it.
export const message = text => Object.freeze({ id: randomUUID(), role: 'user', content: [{ type: 'text', text }], source: SOURCE })

// split: a watch line for several names starts with the name and a tab; for one, it is that name's.
export function split(line, names) {
  const tab = line.indexOf('\t')
  if (names.length > 1 && tab > 0 && names.includes(line.slice(0, tab))) return [line.slice(0, tab), line.slice(tab + 1)]
  return [names[0], line]
}

// place takes the position off a line of a watch under CREW_ACKS=1; 0 for one without: a notice, an older crew's.
export function place(line) {
  const [, at, rest] = /^(\d+)\t(.*)$/s.exec(line) ?? []
  return at === undefined ? [0, line] : [Number(at), rest]
}

// frame: lines for the agent that joined the name, or for the subagent working as it.
export function frame(lines, name, toSubagent) {
  const head = toSubagent ? `Crew → ${name} (answer with send; nothing to do: one word):` : `Crew for ${name}:`
  return [head, ...lines].join('\n')
}

// front: an agent file's or a skill's frontmatter skills and its body.
export function front(text) {
  const m = /^---\r?\n([\s\S]*?)\r?\n---[ \t]*(?:\r?\n|$)([\s\S]*)$/.exec(text)
  if (!m) return { skills: [], body: text.trim() }
  const skills = []
  let list = false
  for (const l of m[1].split(/\r?\n/)) {
    const item = /^\s*-\s+(.+)$/.exec(l)
    if (list && item) { skills.push(item[1].trim().replace(/^["']|["']$/g, '')); continue }
    const kv = /^([\w-]+):\s*(.*)$/.exec(l)
    if (!kv) continue
    list = kv[1] === 'skills'
    if (list && kv[2]) skills.push(...kv[2].replace(/^\[|\]$/g, '').split(',').map(s => s.trim().replace(/^["']|["']$/g, '')).filter(Boolean))
  }
  return { skills, body: m[2].trim() }
}

const read = p => { try { return readFileSync(p, 'utf8') } catch { return null } }

// roleText: a Crew role's rules as its subagent starts with them — the role
// file crew-agent-<role>.md, Crew's own (own) or a plugin's installed for
// Claude Code, then each skill it preloads, then the files the plugins add to
// Crew's own agent (rules, as crew rules prints them); null with no such role.
export function roleText(role, config = process.env.CLAUDE_CONFIG_DIR || join(homedir(), '.claude'), own = OWN, rules = []) {
  let inst = {}
  try { inst = JSON.parse(read(join(config, 'plugins', 'installed_plugins.json')) ?? '{}').plugins ?? {} } catch {}
  const homes = Object.values(inst).flat().map(i => i.installPath).filter(Boolean)
  const file = [own, ...homes.map(h => join(h, 'agents'))].map(d => join(d, `crew-agent-${role}.md`)).find(existsSync)
  if (!file) return null
  const { skills, body } = front(read(file))
  const parts = [`Your role in Crew, ${role} (${file}):\n\n${body}`]
  for (const s of skills) {
    const short = s.includes(':') ? s.split(':').pop() : s
    const path = [join(config, 'skills', short, 'SKILL.md'), ...homes.map(h => join(h, 'skills', short, 'SKILL.md'))].find(existsSync)
    parts.push(path ? `Skill ${short}:\n\n${front(read(path)).body}` : `Skill ${short}, a part of your rules, is not installed here: you work without it. Say so in your first message to the room.`)
  }
  for (const r of rules) {
    const text = read(r)
    if (text !== null) parts.push(`Rules a Crew plugin adds to your role (${r}):\n\n${front(text).body}`)
  }
  return parts.join('\n\n---\n\n')
}

// Saved: the names each session's agent joined, by session id, so they come back with it. With cap, the ids
// kept at most: the oldest go first. add answers what kept the file from being written, if anything.
export function saved(path, cap = Infinity) {
  let all = {}
  try { all = JSON.parse(read(path) ?? '{}') } catch {}
  return {
    of: id => all[id] ?? [],
    add(id, name) {
      if ((all[id] ??= []).includes(name)) return
      all[id].push(name)
      for (const old of Object.keys(all).slice(0, -cap)) delete all[old]
      return write()
    },
    // drop: names that left Crew, whichever session joined them.
    drop(gone) {
      for (const id of Object.keys(all)) {
        all[id] = all[id].filter(n => !gone.includes(n))
        if (all[id].length === 0) delete all[id]
      }
      write()
    },
  }
  function write() {
    try { // whole or not at all: a full disk would leave the file empty, and every session deaf after a restart
      mkdirSync(dirname(path), { recursive: true })
      writeFileSync(path + '.tmp', JSON.stringify(all))
      renameSync(path + '.tmp', path)
    } catch (e) {
      return String(e)
    }
  }
}

export function apply(ctx, config = {}) {
  const crew = config.crewBin || 'crew'
  const home = process.env.DSH_HOME || join(homedir(), '.beholder')
  const keep = saved(join(home, 'storages', 'crew.json'))
  const roles = saved(join(home, 'storages', 'crew-roles.json'), ROLES_KEPT) // a subagent's id → the role it was given
  const names = new Map() // a Crew name → the agent that joined it
  const self = new Map() // an agent's id → the name it joined first: its own
  const labels = new Map() // a subagent's id → its description
  const beats = new Map() // a name → when it last said it was at work
  const said = new Map() // a name → its last busy report: the next goes after it, so an --off never overtakes
  const pending = new Map() // a name → its events of this moment
  const given = new Map() // a name → position → the event its watch gave there, the last hundred: a watch started again, or its daemon, gives what is not handled once more
  const hands = new Map() // a name → the handing over under way, the next goes after it
  const notes = new Map() // an agent's id → the trouble it is told of at its next step: it wakes nobody
  let watch = null, timer = null, again = null, failed = 0
  const log = text => ctx.logger?.warn?.(`crew: ${text}`)
  const busy = (n, on) => said.set(n, (said.get(n) ?? Promise.resolve()).then(() =>
    new Promise(done => execFile(crew, ['busy', n, ...(on ? ['--for', '10m'] : ['--off'])], { timeout: 10_000 }, () => done()))))

  const own = (agent, name) => {
    names.set(name, agent)
    if (!self.has(agent.id)) self.set(agent.id, name)
  }

  // label: a subagent's description, which is its Crew name when it works under one.
  const label = async agent => {
    if (labels.has(agent.id)) return labels.get(agent.id)
    const parent = agent.session?.header?.parentSession, subs = ctx.get?.('subagents')
    if (!parent || !subs) return undefined
    try {
      const kid = (await subs.listChildren(parent)).find(c => c.id === agent.id)
      if (kid?.label !== undefined) labels.set(agent.id, kid.label) // a one-shot child is listed from its first step: a miss is asked again
      return kid?.label
    } catch {
      return undefined
    }
  }
  // nameOf: the Crew name an agent works under, if any.
  const nameOf = async agent => self.get(agent.id) ?? (n => names.has(n) ? n : undefined)(await label(agent))
  // roleOf: the role the page gave a name; none set, Crew's default agent; null when crew could not say.
  const roleOf = who => new Promise(done => execFile(crew, ['person', who], { timeout: 10_000 }, (err, out) => {
    try { done(err ? null : JSON.parse(out).role || 'default') } catch { done(null) }
  }))

  // rulesOf: the files the installed plugins add to Crew's own agent, as crew rules prints them.
  const rulesOf = () => new Promise(done => execFile(crew, ['rules'], { timeout: 10_000 }, (err, out) => done(err ? [] : out.split('\n').filter(Boolean))))

  // child: owner's subagent working under the name, live or resting, if any.
  const child = async (owner, who) => {
    const subs = ctx.get?.('subagents')
    if (!subs || owner.id === undefined) return null
    try {
      return (await subs.listChildren(owner.id)).find(c => c.kind === 'child' && c.label === who) ?? null
    } catch {
      return null
    }
  }

  // forget: a name gone from here; back, it goes on from what crew knows handled.
  const forget = who => { names.delete(who); given.delete(who); pending.delete(who) }
  // drop: names this app no longer speaks for, whichever agent joined them.
  const drop = gone => {
    for (const g of gone) forget(g)
    for (const [id, g] of self) if (gone.includes(g)) self.delete(id)
  }

  const deliver = () => {
    timer = null
    for (const [who, events] of pending) hands.set(who, (hands.get(who) ?? Promise.resolve()).then(() => hand(who, events)).catch(e => log(`could not hand ${who} its events: ${e}`)))
    pending.clear()
  }

  // hand gives who its events, then tells crew they are handled: until then they come again to the name's next watch.
  const hand = async (who, events) => {
    const owner = names.get(who), lines = events.map(e => e.text)
    if (!owner) return
    let kid = self.get(owner.id) === who ? null : await child(owner, who)
    const live = kid && ctx.get?.('agents')?.get(kid.id)
    if (kid && !live && kid.mode !== 'continuable') kid = null // a one-shot child that ended takes nothing: its owner does
    try {
      if (live) live.steer(message(frame(lines, who, true)))
      else if (kid) await ctx.get('subagents').prompt({ // a resting child wakes for it
        requestId: randomUUID(), parentSessionId: owner.id, childSessionId: kid.id,
        mode: 'continuable', delivery: 'queue', content: [{ type: 'text', text: frame(lines, who, true) }],
      }, AbortSignal.timeout(30_000))
    } catch (e) {
      log(`could not hand ${who} its events: ${e}`)
      kid = null // nor may they be lost: Crew sends them once, so their owner gets them
    }
    try {
      if (!kid) owner.steer(message(frame(lines, who, false))) // an idle agent starts a turn on it
    } catch (e) {
      log(`could not hand ${who} its events: ${e}`)
      return
    }
    const at = Math.max(...events.map(e => e.at))
    if (at > 0) tellHeard(who, at)
  }
  // Untold, the daemon down or silent, what the agent has read would come to it again after a restart of the app.
  const tellHeard = (who, at) => execFile(crew, ['heard', who, String(at)], { timeout: 10_000 }, e => {
    if (e) setTimeout(tellHeard, 5_000, who, at).unref()
  })

  const listen = () => {
    watch?.kill()
    watch = null
    if (names.size === 0) return
    const list = [...names.keys()]
    // --session: the app's process, the one crew mcp runs under, so a join again stays this app's.
    const began = Date.now()
    let why = 'crew watch fails'
    const w = spawn(crew, ['watch', '--for', list.join(','), '--session', String(process.pid)], { stdio: ['ignore', 'pipe', 'pipe'], env: { ...process.env, CREW_ACKS: '1' } })
    watch = w
    createInterface({ input: w.stdout }).on('line', line => {
      const [who, rest] = split(line, list), [at, text] = place(rest)
      if (!names.has(who)) return
      if (!given.has(who)) given.set(who, new Map())
      const got = given.get(who)
      if (at > 0 && got.get(at) === text) return
      failed = 0
      if (at > 0) {
        if (at <= Math.max(...got.keys())) got.clear() // never given, behind the last: an older copy of ~/.crew was put back, and its numbers run on from there
        if (got.set(at, text).size > 100) got.delete(got.keys().next().value)
      }
      if (!pending.has(who)) pending.set(who, [])
      pending.get(who).push({ at, text })
      timer ??= setTimeout(deliver, GATHER_MS)
    })
    createInterface({ input: w.stderr }).on('line', line => {
      log(why = line)
      // Another session's now: asked for again and again, it would come back here the moment that session restarts.
      const taken = /(\S+) is taken by another session/.exec(line)?.[1]
      if (taken && watch === w) {
        if (names.has(taken)) notes.set(names.get(taken).id, `Crew: ${line.replace(/^crew: /, '')}: its events no longer come here. If it is yours, join as ${taken} again.`)
        drop([taken])
      }
    })
    w.on('error', e => log(why = `crew watch: ${e.message}`)) // it did not start; unheard, the error would end the app
    w.on('close', code => {
      if (watch !== w) return
      watch = null
      if (code === 0) return
      again = setTimeout(() => { if (!watch) listen() }, 5_000) // a blip, or it was killed: listen again
      failed = Date.now() - began < 60_000 ? failed + 1 : 1
      if (failed === 3) for (const a of new Set(names.values())) notes.set(a.id, `Crew: events do not come to this session (${why.replace(/^crew: /, '')}): read your rooms yourself, and tell your human.`)
    })
  }

  // A join that went through: the name is the joining agent's from now on, and after a restart.
  // The join's answer says to run crew watch: the agent is told the mod listens instead.
  ctx.on('tools/post-execute', async (exec, result, next) => {
    const n = exec.arguments?.name
    if (exec.name === 'mcp__crew__join' && !result.isError && exec.agent && typeof n === 'string') {
      const was = names.get(n)
      if (was && was.id !== exec.agent.id) { // to the daemon this app is one session: it refuses none of its agents the other's name
        drop([n])
        keep.drop([n])
        if (exec.agent.session?.header?.parentSession !== was.id) notes.set(was.id, `Crew: another session of this app joined as ${n}: you are not ${n} any more, its events no longer come here. Carry on without that name.`)
      }
      own(exec.agent, n)
      const unsaved = keep.add(exec.agent.id, n)
      listen()
      const d = await next()
      if (d.kind !== 'accept') return d
      const mine = [...names].filter(([, a]) => a === exec.agent).map(([k]) => k).join(', ')
      return { ...d, additionalContexts: [...(d.additionalContexts ?? []),
        message(`The crew mod delivers events for ${mine} into this session as they come: do not run crew watch or a wait loop for Crew.${unsaved ? ` The name was not saved (${unsaved}): after a restart of the app join again.` : ''}`)] }
    }
    // A leave: the names go, here and after a restart; none named, every one the app's crew mcp joined.
    if (exec.name === 'mcp__crew__leave' && !result.isError) {
      const given = String(exec.arguments?.names ?? '').split(/[\s,"[\]]+/).filter(Boolean) // a list, or as crew takes it too: "eva", '["eva"]'
      const gone = given.length > 0 ? given : [...names.keys()]
      drop(gone)
      keep.drop(gone)
      listen()
    }
    return next()
  })
  // A session back after a restart listens again as the names its agent joined.
  ctx.on('agent/created', ({ agent }) => {
    const back = keep.of(agent.id)
    if (back.length === 0) return
    for (const n of back) own(agent, n)
    listen()
  })
  ctx.on('agent/disposed', ({ agent }) => {
    rest(agent)
    labels.delete(agent.id)
    let gone = false
    for (const [n, a] of names) if (a === agent) { forget(n); gone = true }
    self.delete(agent.id)
    notes.delete(agent.id)
    if (gone) listen()
  })
  // At work while it steps, not once it stops. A subagent under a Crew name
  // gets its role's rules before its first step's messages, once: the step
  // waits for them, which subagent/start (not awaited) could not promise.
  ctx.on('agent/pre-step', async (payload, next) => {
    let d = await next()
    const a = payload.agent
    if (d.kind === 'enter' && notes.has(a.id)) {
      d = { ...d, messages: [message(notes.get(a.id)), ...d.messages] }
      notes.delete(a.id)
    }
    const n = await nameOf(a)
    if (!n) return d
    if (Math.abs(Date.now() - (beats.get(n) ?? 0)) >= BEAT_MS) {
      beats.set(n, Date.now())
      busy(n, true)
    }
    if (d.kind !== 'enter' || self.get(a.id) === n || roles.of(a.id).length > 0) return d
    const role = await roleOf(n)
    const text = role && (roleText(role, undefined, config.ownAgents, role === 'default' ? await rulesOf() : []) ??
      `Your role in Crew is ${role}, and no file of its rules is installed here: you work without them. Say so in your first message to the room.`)
    if (role) roles.add(a.id, role)
    return text ? { ...d, messages: [message(text), ...d.messages] } : d
  })
  // rest: it is at work no more. Its status says so, whichever way the turn ended: agent/turn-stopping never comes
  // for one cancelled, or failed on a limit.
  const rest = agent => void nameOf(agent).then(n => { if (n && beats.delete(n)) busy(n, false) })
  ctx.on('agent/status', ({ agent, status }) => { if (status === 'idle') rest(agent) })
  ctx.effect(() => () => {
    const w = watch
    watch = null // its end is ours: not to be started again
    w?.kill()
    clearTimeout(timer)
    clearTimeout(again)
  })
}
