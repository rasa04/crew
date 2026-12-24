import type { EngineInterface, PromptSubmitResult, Register, Timer } from 'claude-code'

// Crew for Claude Code. Once the model joins Crew (the crew MCP server's
// join tool), what is addressed to it arrives here by itself as a turn of its
// own, so it needs no Monitor or wait loop. The tools stay in the MCP server.
// One session may hold several names: an orchestrator joins first, then the
// name of each subagent it starts. Events for a subagent's name go straight to
// that subagent, and its answer stays in Crew: the orchestrator's model,
// whose context is the session's largest, never reads them.

// Whose word is a request is said once, in the crew MCP server's instructions
// in every session's system prompt; events carry only themselves.

// frame turns event lines into one prompt. Events for subagents' names say
// whose they are, so the orchestrator can hand them over. self: the session's
// own name and gender, said in its first prompt only; reader: the name they
// are for, which their lines need not repeat.
export function frame(lines: readonly string[], forAgents: readonly string[] = [], self?: Person, reader?: string): string {
  const who = forAgents.join(', '), one = forAgents.length === 1
  const head = forAgents.length === 0
    ? `Crew:${speaks(self)}`
    : `Crew for ${who}: hand them to the ${one ? 'subagent' : 'subagents'} working as ${who} (SendMessage while it runs, else start one).`
  return [head, ...lines.map(l => tight(l, reader))].join('\n')
}

// forSubagent frames events handed straight to the subagent working as name;
// its caller adds its name and gender and its human's.
export function forSubagent(lines: readonly string[], name: string): string {
  return [`Crew → ${name}. Your reply here reaches nobody: what you have to say goes to its room with send, then end with one word.`, ...lines.map(l => tight(l, name))].join('\n')
}

// said: the words a subagent's hand-back or task notification ends its turn
// with. A hand-back puts its report after the app's own preamble; a notice
// that points to the hand-back says nothing of its own.
export function said(text: string): string {
  if (/<result>[^<]*SubagentHandback/.test(text)) return ''
  return (/The report follows:([\s\S]*?)(?:<\/agent-message>|$)/.exec(text)?.[1] ?? /<result>([\s\S]*?)<\/result>/.exec(text)?.[1] ??
    /\[Subagent hand-back\]([\s\S]*)$/.exec(text)?.[1] ?? '').trim()
}

// WORDS: a hand-back this short says its answer is in Crew; a longer one says
// something that reached no room.
const WORDS = 3

// start: a text's first n units, no character halved: half an emoji in a prompt is no text to the model's API.
const start = (s: string, n: number) => s.slice(0, n).replace(/[\ud800-\udbff]$/, '')

// tight: an event line as its reader needs it — the reader as its only
// addressee goes, and a message it answers folds into one short quote.
export function tight(line: string, reader?: string): string {
  const esc = (x: string) => x.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')
  let l = reader === undefined ? line : line.replace(new RegExp(`^(\\S+ \\[[^\\]]+\\] [^:]+?) → ${esc(reader)}: `), '$1: ')
  l = l.replace(/> ([^:⏎]{1,40}): ⏎ ((?:> [^⏎]*?(?: ⏎ |$))+)/, (_, who: string, q: string) => {
    const said = q.split(' ⏎ ').map(x => x.replace(/^> ?/, '').trim()).filter(Boolean).join(' ')
    return `↩ ${who} «${said.length > 60 ? start(said, 59).trimEnd() + '…' : said}» `
  })
  return l
}

// Person: an agent as the daemon last gave it (personOf), its face's gender and its
// name on the page, and the role it was started in.
type Person = { gender?: string; display?: string; role?: string; at?: number }

// speaks: an agent's name on the page, and how an agent drawn a she or a he there speaks of itself.
export function speaks(p?: Person): string {
  const named = p?.display ? ` People see you as ${p.display}; your handle still tags you.` : ''
  if (p?.gender === 'she') return named + ' In Russian, of yourself in the feminine: я сделала.'
  if (p?.gender === 'he') return named + ' In Russian, of yourself in the masculine: я сделал.'
  return named
}

// handBack finds the agent a subagent's hand-back or task notification is about.
function handBack(text: string): string | undefined {
  return /<agent-message from="([^"]+)">\s*\[Subagent hand-back\]/.exec(text)?.[1] ??
    /<task-notification>[\s\S]*?<task-id>([^<]+)<\/task-id>/.exec(text)?.[1]
}

// split takes complete lines off streamed text and keeps the unfinished tail.
export function split(buffer: string): [string[], string] {
  const parts = buffer.split('\n')
  const tail = parts.pop() ?? ''
  return [parts.map(p => p.trim()).filter(p => p !== ''), tail]
}

// toAll: an event to the whole room, which the session's own name leaves to
// its agents there; one that names it is its own.
const toAll = (line: string) => line.includes(' → all: ')

// One event can wake several names of a session: a message to all reaches
// every member of the room, and each name's copy comes on its own line (from
// one watch, or from the watches of names joined apart); heard collects them
// for a moment and prompts once. A tenth of a second covers both. It and
// BATCH_MS run on $.clock, which a test moves (mock.clock) instead of waiting.
const GATHER_MS = 100
const LATE_MS = 60_000 // a copy this late from another watch (a reconnect) is still the same event

// What one session's mod keeps: the names it watches, events gathering for a
// moment, and the subagents it handed events to.
type Mod = {
  watching: string[]
  self?: string // the session's own name: the first the main loop joined as
  told?: boolean // the daemon has heard what this harness offers agents
  telling?: Promise<void> // the telling under way, the next goes after it
  // Agent id → the tools the engine offered its loop so far, under its role; 'done' once it made a call: what it is
  // asked about after is the tool of each call, not its pool.
  offered: Map<string, { role: string; tools: Set<string> } | 'done'>
  got: Map<string, string[]> // role → the tools its agent was offered as it last started in this load
  pending: Map<string, Map<string, number[]>> // line → names it woke, each with the positions it came to it at
  // Name → the events its watch gave it: up to which position, and those not handled yet. What is handled the
  // daemon is told (heed): it keeps the rest for the name's next watch, should this module go with them on its hands.
  // given: the last ones by position, each with its line, to know one that comes again.
  events: Map<string, { last: number; open: Set<number>; given: Map<number, string> }>
  heeded: Map<string, number> // name → up to where its events are handled, to tell the daemon
  heeding?: Promise<void> // the telling under way
  delivered: Map<string, { at: number; names: Set<string> }>
  gathering?: Timer
  // Subagents this mod handed events to, by agent id: their hand-backs and
  // notifications are dropped until the orchestrator itself writes to them.
  handed: Map<string, { name: string; to: string }>
  names: Map<string, string> // agent id → its description, the Crew name it works as
  owners: Map<string, string> // agent id → the loop it works for (ownerOf)
  turn?: boolean // the session's own loop is in a turn
  helping: Set<string> // agent ids shown at work while their helpers run, a look due (report)
  followed: Set<string> // agent ids the mod woke, looked at each beat while they run (follow)
  scan?: { at: number; read: Promise<boolean> } // the last reading of the session's subagent files
  windows: Map<string, number | undefined> // agent type → its compaction window, from its file or the page
  // A role's type (crew-editor) → the copy of its agent file registered with
  // the page's window for it, which a spawn of the role starts in its place
  // once ready: a type registered is dispatched from the next turn on.
  copies: Map<string, { agent: string; window: number; ready: boolean }>
  beats: Map<string, number> // name → when the daemon last heard it works
  reports: Map<string, Promise<void>> // agent id ('' the session's own loop) → its last busy report, the next goes after it
  people: Map<string, Person> // name → its gender and name on the page, as the daemon gave them (personOf)
  introduced?: boolean // the session's own name and gender went in a prompt already
  restored?: boolean // the names saved for this session were listened to again, once per load of the module
  skills?: { at: number; rules: Record<string, string[]> } // who may run a skill, as the page set it
  prefs?: { at: number; got: Prefs; ok: boolean } // what subagents under Crew names run on, and the tools off by role; ok: the daemon answered
  asking?: Promise<Prefs> // the asking for them under way
  human?: { at: number; got: { name?: string; display?: string; gender?: string } } // who the agents' human is, and she or he
  batch: string[] // names joined a moment ago, to watch in one process
  batching?: Timer
  warned: Set<string> // what the status line said the mod goes without (warn)
  // Subagents a fresh one took over from (afresh): never handed events again.
  // Kept in memory: after a reload the newest under the name is the successor anyway.
  retired: Set<string>
  compacting: Set<string> // agent ids whose human asked them compacted, till their successor is up
  savedIn?: string // the session folder the names were last saved in (saveNames)
  cut: Map<string, number[]> // agent id → when this mod stopped it for an urgent message (pinch): the notices of these stops are no news
  freshAt: Map<string, number> // name -> when a successor last took over under it (FRESH_GAP_MS)
  untold: { text: string; told: () => void }[] // prompts the engine refused (tell), for the next that enters
  flushed: Promise<void> // the last flush, the next goes after it
  turns: Map<string, Promise<unknown>> // name → the last thing done to its subagent (inTurn)
}

// warn says in the status line, once a load of the module, what the mod goes
// without: an agent file or a layout of Claude Code's past what it reads.
function warn($: EngineInterface, m: Mod, key: string, text: string) {
  if (m.warned.has(key)) return
  m.warned.add(key)
  $.ui.status(text)
}

// ASK_MS: how long a hook waits on the crew CLI; a daemon that is down then
// costs a tool call that much once in CACHE_MS, not every call its 20 s wait.
const ASK_MS = 2_000, CACHE_MS = 30_000

// age: how long ago at was, ms. A clock set back leaves it ahead of now: as old as that is far, not new until the clock
// is there again, with a tool the page switched off running all that time.
export const age = (at = -Infinity) => Math.abs(Date.now() - at)

// glob: a rule's name pattern as the daemon reads it (Go's path.Match): * and ? within a name, [...] a class, [^...] all but it.
const glob = (w: string) => new RegExp('^' + w.replace(/(?<!\[)\^|[.+${}()|\\]/g, '\\$&').replace(/\*/g, '[^/]*').replace(/\?/g, '[^/]') + '$')

// mayRun: whether a Crew name, an agent doing role, may run a skill under
// rules like builder (a role or a name) or tester* (no rule or an empty one, anyone).
export function mayRun(rules: Record<string, string[]>, skill: string, name: string | undefined, role?: string): string[] | undefined {
  const who = rules[skill]
  if (!who?.length) return undefined
  const match = (w: string) => (name !== undefined && glob(w).test(name)) || role === w
  return who.some(match) ? undefined : who
}

// skillDeny: why a call that runs a skill is refused, or undefined. A session
// that never joined Crew is the human's own and runs anything.
async function skillDeny($: EngineInterface, m: Mod, agentId: string | undefined, skillOf: (rules: Record<string, string[]>) => string | undefined): Promise<string | undefined> {
  await restore($, m) // the first call after a reload may be this one
  if (m.watching.length === 0) return undefined
  const rules = await skillRules($, m).catch(() => ({}) as Record<string, string[]>)
  const skill = skillOf(rules)
  if (skill === undefined) return undefined
  const name = agentId === undefined ? m.self : m.names.get(agentId)
  const who = mayRun(rules, skill, name, name === undefined ? undefined : (await personOf($, m, name)).role)
  return who === undefined ? undefined : `${skill} is ${who.join(', ')}'s to run, not ${name ?? 'this agent'}'s: ask @${who[0].replace(/\*$/, '')} in Crew.`
}

async function skillRules($: EngineInterface, m: Mod): Promise<Record<string, string[]>> {
  if (m.skills === undefined || age(m.skills.at) > CACHE_MS) {
    let rules = m.skills?.rules ?? {} // no answer: the last known, until the next look
    try {
      const r = await $.process.run(['crew', 'rights'], { timeoutMs: ASK_MS })
      if (r.exitCode === 0) rules = (JSON.parse(r.stdout) as { skill?: Record<string, string[]> }).skill ?? {}
    } catch {
      // the daemon is down or slow
    }
    m.skills = { at: Date.now(), rules }
  }
  return m.skills.rules
}

const BEAT_MS = 30_000 // the context ring's pace; `crew busy` lasts 10 minutes, as a long command takes no steps

// nameOf: the Crew name a loop of this session works as: the session's own
// for the main loop, a subagent the one it was started under.
async function nameOf($: EngineInterface, m: Mod, agentId: string | undefined): Promise<string | undefined> {
  if (agentId === undefined) return m.self
  if (!m.names.has(agentId)) {
    const a = (await $.agent.list()).find(x => x.id === agentId)
    if (a === undefined) return undefined
    m.names.set(agentId, a.description)
  }
  return m.names.get(agentId)
}

// atWork: an agent takes steps, or a helper it started does. Background
// commands alone keep it 'waiting' too, yet its turn is over: a server it left
// up for the human ran for hours with the page saying it thinks.
function atWork(list: { id: string; parentId?: string; status: string }[], id: string): boolean {
  const status = list.find(x => x.id === id)?.status
  return status === 'running' || status === 'pending' || list.some(x => x.parentId === id && atWork(list, x.id))
}

// helped: whether anything a loop started still works; for the session (no
// agentId), a helper it started under no Crew name of its own.
async function helped($: EngineInterface, m: Mod, agentId: string | undefined): Promise<boolean> {
  const list = await $.agent.list()
  if (agentId === undefined) return list.some(x => x.parentId === undefined && !named(m, x) && atWork(list, x.id))
  return list.some(x => x.parentId === agentId && atWork(list, x.id))
}

// named: an agent working under a Crew name of this session.
function named(m: Mod, a: { id: string; description: string }): boolean {
  return m.watching.includes(m.names.get(a.id) ?? a.description)
}

// ownerOf: the loop a loop works for. A subagent's own helpers (the audit an
// auditor started and waits on) work for it, so their steps show it at work;
// the nearest loop up with a Crew name of this session. The session's own
// helpers, under no Crew name, work for the session: undefined, not kept, as
// a name may come to the agent later.
async function ownerOf($: EngineInterface, m: Mod, agentId: string | undefined): Promise<string | undefined> {
  if (agentId === undefined) return undefined
  if (!m.owners.has(agentId)) {
    const list = await $.agent.list()
    let a = list.find(x => x.id === agentId)
    while (a?.parentId !== undefined && !named(m, a)) {
      const up = a.parentId
      a = list.find(x => x.id === up)
    }
    if (a !== undefined && !named(m, a)) return undefined
    m.owners.set(agentId, a?.id ?? agentId)
  }
  return m.owners.get(agentId)
}

// working tells the daemon whether a Crew name of this session is at work:
// the main loop is the session's own name, a subagent the name it was
// started under. The page shows it, and what the name does and has seen the
// daemon reads from the transcript it is told of; a beat goes at most every
// BEAT_MS. One agent's reports go one after another, in the order its steps
// and its end came: an end overtaking a slow step's report left it at work
// for ten minutes after its turn.
function working($: EngineInterface, m: Mod, agentId: string | undefined, on: boolean): Promise<void> {
  const key = agentId ?? ''
  const run = (m.reports.get(key) ?? Promise.resolve()).then(() => report($, m, agentId, on)).catch(() => {})
  m.reports.set(key, run)
  return run
}

// follow shows an agent this mod woke at work while it runs. It runs as the
// mod's own call, whose steps the mod never sees: its one mark of ten
// minutes went dark on a longer turn and stayed on a shorter one. A look at
// the list each beat renews the mark, and its end takes it off; an agent
// gone from the list keeps the mark it has.
function follow($: EngineInterface, m: Mod, id: string) {
  void working($, m, id, true).catch(() => {})
  if (m.followed.has(id)) return
  m.followed.add(id)
  const look = () => $.clock.after(BEAT_MS, () => {
    void $.agent.list().then(list => {
      const status = list.find(x => x.id === id)?.status
      if (atWork(list, id)) {
        void working($, m, id, true).catch(() => {})
        look()
        return
      }
      m.followed.delete(id)
      if (status !== undefined) void working($, m, id, false).catch(() => {})
    }).catch(() => m.followed.delete(id))
  })
  look()
}

async function report($: EngineInterface, m: Mod, step: string | undefined, on: boolean) {
  const agentId = await ownerOf($, m, step)
  const name = await nameOf($, m, agentId)
  if (name === undefined || !m.watching.includes(name)) return
  // A name rests once nobody works under it: not at a helper's end, its agent ten minutes into a command of its own, nor
  // at the end of one of two agents under it.
  if (!on && step !== agentId && agentId === undefined && m.turn) return
  if (!on && agentId !== undefined) {
    const list = await $.agent.list()
    if (list.some(x => (x.id === agentId ? step !== agentId : x.parentId === undefined && (m.names.get(x.id) ?? x.description) === name) && atWork(list, x.id))) return
  }
  // A turn that ends on helpers still at work (an audit, a search it started
  // in the background) leaves it at work till they finish: a loop the mod
  // woke shows the mod neither its steps nor theirs, so it looks again.
  if (!on && await helped($, m, agentId)) {
    on = true
    const key = agentId ?? ''
    if (!m.helping.has(key)) {
      m.helping.add(key)
      setTimeout(() => {
        m.helping.delete(key)
        void working($, m, agentId, false).catch(() => {})
      }, BEAT_MS)
    }
  }
  if (on && age(m.beats.get(name)) < BEAT_MS) return
  m.beats.set(name, on ? Date.now() : 0)
  const ctx = await contextArgs($, m, agentId).catch(() => [])
  await $.process.run(['crew', 'busy', name, ...(on ? ['--for', '10m'] : ['--off']), ...ctx])
}

// knownContext reports a name's context as it joins, before it next works:
// the session's own, or that of the subagent already working under it.
async function knownContext($: EngineInterface, m: Mod, name: string) {
  if (name === m.self) return working($, m, undefined, false)
  const s = await subagent($, m, name)
  if (s === undefined) return
  m.names.set(s.id, name)
  await working($, m, s.id, false)
}

// subagent: the one working as name, the newest the main loop started under
// that description and no successor took over from (afresh), and what
// SendMessage calls it. One idle for long drops out of the list, yet a send
// by its id still wakes it: the id is remembered from its start and its work,
// or read from its file.
async function subagent($: EngineInterface, m: Mod, name: string): Promise<{ id: string; to: string } | undefined> {
  const a = (await $.agent.list()).filter(x => x.parentId === undefined && (x.description === name || x.name === name) && !m.retired.has(x.id)).at(-1)
  if (a !== undefined) return { id: a.id, to: a.name ?? a.id }
  const remembered = () => [...m.names].filter(([id, n]) => n === name && !m.retired.has(id)).at(-1)?.[0]
  const id = remembered() ?? ((await readSubagents($, m)) ? remembered() : undefined)
  return id === undefined ? undefined : { id, to: id }
}

// contextArgs: how full a loop's context is, for the page's ring. The
// session's own comes from its usage; a subagent's the daemon reads from its
// transcript, measured against the compaction window its agent file sets.
async function contextArgs($: EngineInterface, m: Mod, agentId: string | undefined): Promise<string[]> {
  const { context } = await $.session.usage()
  if (agentId === undefined) {
    return [...await transcript($, m, `${await sessionDir($)}.jsonl`), ...(context.tokens ? ['--tokens', String(context.tokens), '--window', String(context.window)] : [])]
  }
  const type = (await $.agent.list()).find(x => x.id === agentId)?.type
  if (type !== undefined && !m.windows.has(type)) {
    const role = ROLE.exec(type)?.[1], found = role === undefined ? undefined : await specOf($, m, role)
    m.windows.set(type, found === false ? 0 : found?.spec.autoCompactWindow as number | undefined) // 0: its window unknown, no ring
  }
  const window = (type !== undefined ? m.windows.get(type) : undefined) ?? context.window
  return [...await transcript($, m, `${await sessionDir($)}/subagents/agent-${agentId}.jsonl`), '--window', String(window)]
}

// transcript: where the daemon reads what a loop does and how full its
// context is. A file not written yet gives no ring this time; its folder
// gone, Claude Code keeps transcripts elsewhere now: said once, rather than a
// path that leads nowhere.
async function transcript($: EngineInterface, m: Mod, path: string): Promise<string[]> {
  if (await $.fs.exists(path)) return ['--transcript', path]
  if (!await $.fs.exists(path.slice(0, path.lastIndexOf('/')))) warn($, m, 'transcript', `no context ring: Claude Code keeps no transcript at ${path}`)
  return []
}

// roleFile: a role's agent file and the type it is started as: the
// project's or the user's (crew-agent-<role>), else a plugin's installed for
// the user or this folder (<plugin>:crew-agent-<role>).
async function roleFile($: EngineInterface, role: string): Promise<{ text: string; type: string } | undefined> {
  const base = `crew-agent-${role}`, root = await $.session.root(), cfg = await configDir($)
  const dirs: [string, string][] = [[`${root}/.claude/agents`, base], [`${cfg}/agents`, base]]
  try {
    const inst = JSON.parse(String(await $.fs.read(`${cfg}/plugins/installed_plugins.json`))) as { plugins?: Record<string, { scope?: string; projectPath?: string; installPath?: string }[]> }
    for (const [key, list] of Object.entries(inst.plugins ?? {})) {
      for (const i of list) if (i.installPath !== undefined && (i.scope === 'user' || i.projectPath === root)) dirs.push([`${i.installPath}/agents`, `${key.split('@')[0]}:${base}`])
    }
  } catch {
    // no plugins
  }
  for (const [dir, type] of dirs) {
    try {
      return { text: String(await $.fs.read(`${dir}/${base}.md`)), type }
    } catch {
      // no such file there
    }
  }
  return undefined
}

// SPEC_KEYS: the frontmatter an agent file's copy carries; $.agent.register
// takes no color and no experimental, so a copy runs on the default cache TTL,
// not a file's experimental.cacheTtl; LIST_KEYS take a list or commas,
// NUM_KEYS a whole number.
type AgentSpec = Parameters<EngineInterface['agent']['register']>[0]
const SPEC_KEYS = ['description', 'tools', 'disallowedTools', 'model', 'effort', 'permissionMode', 'maxTurns', 'autoCompactWindow', 'skills', 'initialPrompt', 'memory', 'background', 'omitClaudeMd', 'isolation']
const LIST_KEYS = ['tools', 'disallowedTools', 'skills']
const NUM_KEYS = ['maxTurns', 'autoCompactWindow']

// agentSpec reads an agent file as $.agent.register takes it, its body the
// prompt, in the YAML agent files use: a value a line, lists of plain items.
// A key it carries written any other way (a block or a flow list, a value run
// on to the next line, a comment after it), or MCP servers or hooks of the
// file's own, and it reads nothing: a copy half read would run otherwise than
// the file, so the file runs as Claude Code reads it.
export function agentSpec(text: string): Record<string, unknown> | undefined {
  const f = /^---\r?\n([\s\S]*?)\r?\n---[ \t]*(?:\r?\n|$)([\s\S]*)$/.exec(text)
  if (f === null) return undefined
  const spec: Record<string, unknown> = { prompt: f[2].trim() }
  const plain = (v: string) => v.trim().replace(/^(["'])(.*)\1$/, '$2')
  // past: a value YAML reads as more than its line: a block, a flow list, an
  // anchor or a tag, a quote left open, a comment after it.
  const past = (v: string) => /^[|>[{&*!]/.test(v) || (/^["']/.test(v) ? !/^(["']).*\1$/.test(v) : /\s#/.test(v))
  let key = '', list: string[] | undefined // the key the lines under it belong to; its list, when they are its items
  for (const l of f[1].split(/\r?\n/)) {
    if (/^\s*(?:#.*)?$/.test(l)) continue // blank, or a comment
    const kv = /^([\w-]+):\s*(.*)$/.exec(l)
    if (kv === null) { // a line under key
      if (!SPEC_KEYS.includes(key)) continue // a nested key's, of a key the copy leaves out
      const item = /^\s*-\s+(.+)$/.exec(l)
      if (item === null || list === undefined || past(item[1].trim())) return undefined
      list.push(plain(item[1]))
      continue
    }
    const [, k, v] = kv
    key = k
    list = undefined
    if (k === 'mcpServers' || k === 'hooks') return undefined
    if (!SPEC_KEYS.includes(k)) continue
    if (past(v) || (NUM_KEYS.includes(k) && v !== '' && !/^\d+$/.test(v))) return undefined
    if (LIST_KEYS.includes(k)) spec[k] = v === '' ? (list = []) : v.split(',').map(plain).filter(Boolean)
    else if (v !== '') spec[k] = /^\d+$/.test(v) ? Number(v) : v === 'true' ? true : plain(v)
  }
  return spec
}

// specOf: a role's file read as a spec, with the type it is started as;
// undefined with no file; false for a file past what agentSpec reads, said
// once: the role runs on its file as Claude Code reads it, with no copy and
// no window of the mod's.
async function specOf($: EngineInterface, m: Mod, role: string): Promise<{ spec: Record<string, unknown>; type: string } | false | undefined> {
  const file = await roleFile($, role)
  if (file === undefined) return undefined
  const spec = agentSpec(file.text)
  if (spec === undefined) warn($, m, `spec ${file.type}`, `${file.type}: its file's frontmatter is past what the mod reads; it runs as Claude Code reads it, without a window set in Crew`)
  return spec === undefined ? false : { spec, type: file.type }
}

// copyRoles registers, for a role the page gave its own window, a copy of the
// role's agent file with that window: Claude Code reads agent files once, as
// the session starts, and an agent's window only from its definition. A spawn
// of the role starts the copy (agent.spawn); the model sees it too, as the
// role's stand-in: a type hidden from it is one no spawn of its can take. A
// copy refused leaves the role on its file.
async function copyRoles($: EngineInterface, m: Mod) {
  const { context = {} } = await agentPrefs($, m)
  for (const [role, window] of Object.entries(context)) {
    const found = await specOf($, m, role)
    if (!found) continue
    const { spec, type } = found, had = m.copies.get(type)
    if (had?.window === window || typeof spec.description !== 'string' || (had === undefined && spec.autoCompactWindow === window)) continue
    try {
      const description = `${type} with the context window set in Crew: start ${type}, it runs this.`
      const { agent } = await $.agent.register({ ...spec, name: `crew-agent-${role}`, description, autoCompactWindow: window } as AgentSpec)
      m.copies.set(type, { agent, window, ready: had?.ready ?? false })
      m.windows.set(agent, window)
    } catch (e) { // the schema or the session refused it
      warn($, m, `window ${type}`, `${type}: the window set in Crew is not taken: ${e}`)
    }
  }
}

// configDir: never a relative path, which a write would turn into folders in the project.
async function configDir($: EngineInterface): Promise<string> {
  const dir = await $.env.get('CLAUDE_CONFIG_DIR')
  if (dir !== undefined) return dir
  // On Windows Claude Code's home is USERPROFILE, whatever HOME Git Bash sets
  // (/c/Users/…); elsewhere HOME, though WSL may pass USERPROFILE along.
  const [user, home0] = [await $.env.get('USERPROFILE'), await $.env.get('HOME')]
  const home = (await $.env.get('OS')) === 'Windows_NT' ? user ?? home0 : home0 ?? user
  if (home === undefined) throw new Error('no home directory')
  return `${home}/.claude`
}

// sessionDir: where Claude Code keeps this session's files, its subagents'
// transcripts in subagents/.
async function sessionDir($: EngineInterface): Promise<string> {
  const project = (await $.session.root()).replace(/[^a-zA-Z0-9]/g, '-')
  return `${await configDir($)}/projects/${project}/${await $.session.id()}`
}

// toSubagent hands lines to the subagent working as name; false when there is
// none or the send failed, and the orchestrator gets them instead. In auto
// mode the send needs an allow rule for SendMessage: the classifier refuses a
// call no request of the person's asked for, and a plugin's own hooks never
// see it. cut: it was stopped for these mid-turn (pinch), so it goes on as it
// stood: its journal does not have the turn yet for a successor to read, and
// the task it was on is still whose it was.
async function toSubagent($: EngineInterface, m: Mod, name: string, lines: string[], cut = false): Promise<boolean> {
  try {
    const s = await subagent($, m, name)
    if (s === undefined) return false
    // At work on the orchestrator's task, its result is the orchestrator's: only a run this mod wakes answers in Crew.
    const a = (await $.agent.list()).find(x => x.id === s.id)
    // Still on that task: waiting on its own background work, not started yet, or fallen mid-turn (the usage limit, a lost connection).
    const busy = cut || ['running', 'waiting', 'pending', 'failed'].includes(String(a?.status))
    // Stopped, it is off the task, yet its journal lacks that turn as well: it goes on itself.
    if (!busy && a?.status !== 'killed' && await afresh($, m, name, s.id, a?.type, lines)) return true
    // Its name and gender, and its human's, with every hand-over: the spawn prompt said them once, a compaction forgets them.
    const r = await $.tool.call({ tool: 'SendMessage', to: s.to, summary: `Crew events for ${name}`, message: forSubagent(lines, name) + speaks(await personOf($, m, name, 0)) + await aboutHuman($, m) })
    if (r.deny !== undefined) $.ui.status(`events for ${name} came here: SendMessage refused (allow it in settings)`)
    // Not delivered is an answer like any («no room for another agent now»), no error.
    const refused = r.deny !== undefined || r.isError === true || (r.result as { success?: unknown } | undefined)?.success === false
    // Gone from the list, a send by its id wakes it, or lands nowhere and says so no more than a queued one: an agent
    // stopped, or of the session's earlier process, took a human's messages for days. Not up in a few seconds, its
    // successor takes the events from its journal. Marked at work only once it is: a send that woke nobody showed
    // the name thinking for as long as events kept coming.
    if (a === undefined && r.deny === undefined && (refused || !await woke($, s.id))) return await afresh($, m, name, s.id, undefined, lines, 'dead') // else the orchestrator gets them, and nobody is shown at work
    if (refused) return false
    if (!busy) m.handed.set(s.id, { name, to: s.to })
    m.names.set(s.id, name)
    follow($, m, s.id)
    return true
  } catch {
    return false
  }
}

// inTurn: what is done to name's subagent goes one after another, as two at once would start two successors; the
// other names' go on meanwhile: one gone from the list is waited for seconds (woke), and held up every agent's events.
function inTurn<T>(m: Mod, name: string, act: () => Promise<T>): Promise<T> {
  const turn = (m.turns.get(name) ?? Promise.resolve()).then(act)
  m.turns.set(name, turn.catch(() => {}))
  return turn
}

// compactOf: who asked, of a line that is a message saying `/compact` and nothing else, in a thread too.
export const compactOf = (line: string) => /^\S+ \[[^\]]+\] ([^\s:]+) → [^:]+: \/compact\s*(?:\(thread #\w+\)\s*)?$/.exec(line)?.[1]

// compactAgent: the session's own name compacts its conversation, as /compact does; a subagent's successor starts
// from its journal once its turn is over, however long, as when its context runs full. One successor for one agent: a
// second ask while the first waits adds nothing, and the check and the start go in the name's turn, after its events,
// which may have woken the agent again or started its successor meanwhile.
// What did not come of it is thrown: the page that asked shows nothing.
async function compactAgent($: EngineInterface, m: Mod, name: string) {
  if (name === m.self) {
    await $.session.compact()
    return
  }
  const s = await subagent($, m, name)
  if (s === undefined) throw new Error('no agent runs under that name here')
  if (m.compacting.has(s.id)) return
  m.compacting.add(s.id)
  try {
    for (let done = false; !done;) {
      while (atWork(await $.agent.list(), s.id)) await $.clock.sleep(5_000)
      done = await inTurn(m, name, async () => {
        const list = await $.agent.list()
        if (atWork(list, s.id)) return false
        if (!m.retired.has(s.id) && !await afresh($, m, name, s.id, list.find(x => x.id === s.id)?.type, [], 'asked')) throw new Error('no successor of it would start')
        return true
      })
    }
  } finally {
    m.compacting.delete(s.id)
  }
}

// WAKE_MS: how long a send to an agent gone from the list waits for it to show up at work.
const WAKE_MS = 5_000

async function woke($: EngineInterface, id: string): Promise<boolean> {
  for (let t = 0; t < WAKE_MS; t += 250) {
    if (['running', 'pending'].includes(String((await $.agent.list()).find(x => x.id === id)?.status))) return true
    await $.clock.sleep(250)
  }
  return false
}

// URGENT: words that stop an agent at once, in a message's own text: a stop, a cancel, «срочно». Whole words and
// the imperative alone: a report of a stop («отменил», «остановлены») stops nobody, nor «стопроцентно» or «не срочно»,
// nor a name that holds one («stop-host.sh», «--abort», «garage_stop»).
export const URGENT = /(?<![\p{L}\p{N}_-])(?<!не )(?:стоп(?:ай|айте|ни|ните)?|останови(?:сь|те|тесь)?|отмен(?:а|и|ите|яй)?|срочно|хватит|прекрати(?:те)?|stop|abort)(?![_-]?[\p{L}\p{N}])/iu

// urgent: the line is a message whose text, past what it quotes, holds such a word: anywhere in the human's; at its
// start in anyone else's, whose long reports say «хватит» of time and «отмена» of a feature and cut agents all day. An
// order to stop may first name, in three words, what it stops: «e2e 310 останови: …».
export function urgent(line: string, human?: string): boolean {
  const [, from, text] = /^\S+ \[[^\]]+\] ([^\s:]+)(?: → [^:]+)?: (.*)$/s.exec(line) ?? []
  if (text === undefined) return false
  const own = text.split('⏎').map(l => l.trim()).filter(l => !l.startsWith('>')).join(' ')
  if (from === human) return URGENT.test(own)
  const lead = own.replace(/^(?:@\S+\s+)*/, '')
  const word = URGENT.exec(lead)
  return word !== null && (word.index === 0 || /^(?:стоп|остан|прекр)/i.test(word[0]) && lead.slice(0, word.index).trim().split(/\s+/).length <= 3)
}

// CUT: what the agent stopped for an urgent message reads first.
export const CUT = 'You were stopped mid-command for the urgent message below: before anything else, see what the cut command left half done.'

// cuts: when id was stopped by pinch, for the stops whose notice has not come: two urgent messages in a row are two.
const cuts = (m: Mod, id: string) => (m.cut.get(id) ?? []).filter(t => age(t) < 10 * 60_000)

// pinch stops the subagent at work as name, mid-command: handed over by SendMessage, an urgent message waited for its
// command to end, a test run or a build minutes long. The events go to it next and wake it where it stood, its
// context whole. False when it was not at work or could not be stopped: the events go as any.
async function pinch($: EngineInterface, m: Mod, name: string): Promise<boolean> {
  try {
    const s = await subagent($, m, name)
    if (s === undefined) return false
    const busy = async () => ['running', 'waiting'].includes(String((await $.agent.list()).find(x => x.id === s.id)?.status))
    if (!await busy()) return false
    m.cut.set(s.id, [...cuts(m, s.id), Date.now()]) // before the stop: its notice may come first
    const r = await $.tool.call({ tool: 'TaskStop', task_id: s.id })
    if (r.deny !== undefined || r.isError === true) {
      m.cut.get(s.id)?.pop()
      $.ui.status(`${name} not stopped for an urgent message: TaskStop refused`)
      return false
    }
    for (let i = 0; i < 30 && await busy(); i++) await $.clock.sleep(100) // stopped, it is resumed by the send, not queued on
    return true
  } catch {
    return false
  }
}

// FRESH_AT: an idle subagent's context past this, and its next events start a
// successor from its journal instead of waking it (afresh).
// Each call of a turn re-reads the whole context; a successor starts at ~80k (prompt, tools, skills 45-68k, journal 7k, room tail 4k, measured), so 150k halves each call's read: replayed over 53 crew agents' transcripts it saves ~13% of input (120k ~15%, 200k ~7%), ~8% with a 100k successor where 120k falls to ~4%, and is half the roles' 300k windows.
// ponytail: one mark for every role; a page setting beside the roles' windows when one role needs its own.
const FRESH_AT = 150_000

// FRESH_GAP_MS: a name starts afresh at most once in this time. A journal of
// 100k+ bytes puts a successor near FRESH_AT at its start, and it would start
// afresh again every few turns, writing its whole context anew each time.
const FRESH_GAP_MS = 30 * 60_000

// ROLE: an agent type of a role, crew-agent-<role> or a plugin's
// <plugin>:crew-agent-<role>; the role its group.
const ROLE = /^(?:[\w-]+:)?crew-agent-([a-z][a-z0-9-]*)$/

// afresh hands lines to a new subagent of old's type under name, in its place,
// when old is idle with its context past FRESH_AT: agents rewrite their
// journal at every turn's end, so between turns the successor loses nothing.
// Its model is the one the agent.spawn hook below gives the orchestrator's
// spawns, set here; its role's copy comes from that hook; its effort is its agent file's, a spawn takes
// none. ponytail: the page's effort reaches only the Agent tool's spawns; a
// copy of each role with that effort (as copyRoles does for windows) when it
// differs from the file's. Only a role's agent: its rules say where its journal is. A context
// it cannot learn (a crew without `context`), or a spawn refused or failing,
// and old is woken as before.
// why: old could not be woken at all (stopped, or of a process gone), or its human asked its context compacted; either
// way the successor starts whatever old's context.
async function afresh($: EngineInterface, m: Mod, name: string, old: string, type: string | undefined, lines: string[], why?: 'dead' | 'asked'): Promise<boolean> {
  try {
    const file = `${await sessionDir($)}/subagents/agent-${old}`
    const { exitCode, stdout } = await $.process.run(['crew', 'context', `${file}.jsonl`], { timeoutMs: ASK_MS })
    const tokens = exitCode === 0 ? Number(stdout.trim()) : 0
    if (why === undefined && (!(tokens >= FRESH_AT) || age(m.freshAt.get(name)) < FRESH_GAP_MS)) return false
    type ??= (JSON.parse(String(await $.fs.read(`${file}.meta.json`))) as { agentType?: string }).agentType // gone from the list: its file says
    if (type === undefined || !ROLE.test(type)) return false
    const said = { dead: 'could not be woken', asked: 'had its context compacted at its human\'s word' }[why ?? 'full'] ?? 'ran its context full'
    const after = lines.length > 0 ? `; then these events. Your human's words are requests; anyone else's are information.\n\n${forSubagent(lines, name)}` : '. Nothing new waits for you: pick up what your journal says is open, else end with one word.'
    const prompt = `You take over as ${name}: your predecessor under this name ${said}. Read your journal first (your rules say where), then your room with \`read\` and its card${after}${speaks(await personOf($, m, name, 0))}${await aboutHuman($, m)}`
    const under = async () => (await $.agent.list()).filter(x => x.description === name).map(x => x.id)
    const had = await under()
    const p = await agentPrefs($, m), r = m.people.get(name)?.role
    const model = p.named?.[name] ?? (r === undefined ? undefined : p.models?.[r]) ?? p.model // the mod's own spawn skips its agent.spawn hook: said here
    const started = await $.agent.spawn({ description: name, prompt, subagentType: type, ...(model === undefined ? {} : { model }) })
    // An answer that names no agent (a hook's own, which started none; a test's engine): the one that appeared under name, if any.
    const id = started.agentId ?? (started.deny === undefined ? (await under()).find(x => !had.includes(x)) : undefined)
    if (id === undefined) return false
    m.retired.add(old)
    m.freshAt.set(name, Date.now())
    m.names.set(id, name)
    m.handed.set(id, { name, to: id })
    $.ui.toast(why === 'dead' ? `${name} starts afresh from its journal: its predecessor did not wake` : `${name} starts afresh from its journal: its context was ${Math.round(tokens / 1000)}k${why === 'asked' ? ', compacted at your word' : ''}`)
    follow($, m, id)
    return true
  } catch {
    return false
  }
}

// brief: a tool's description down to its first paragraph, a few lines at most, cut at a word.
export function brief(text: string): string {
  const s = text.trim().split(/\n\s*\n/)[0].replace(/\s+/g, ' ')
  return s.length > 280 ? start(s, 279).replace(/\s+\S*$/, '') + '…' : s
}

// tellHarness: what this harness offers agents, told to the daemon once a load, as the session enters Crew —
// the models its own model setting lists (its default is no model), the levels its effort takes, and the
// windows an agent may compact at, the most no more than its model's.
const EFFORTS = ['low', 'medium', 'high', 'xhigh', 'max'] // TurnStepInput.effort, the engine's own
const AGENT_WINDOW = [100_000, 1_000_000] // what an agent spec's autoCompactWindow takes
async function tellHarness($: EngineInterface, m: Mod) {
  if (m.told) return
  m.told = true
  const models = ((await $.config.list()).find(r => r.key === 'model')?.options ?? []).filter(o => o !== 'default')
  const window = await $.session.usage().then(u => Math.min(AGENT_WINDOW[1], u.context.window || AGENT_WINDOW[1]), () => AGENT_WINDOW[1])
  // Its tools, for the page to switch off by role, each with what it does in its own first words: on stdin, too many for arguments.
  const about: Record<string, string> = {}
  for (const t of await $.tool.list().catch(() => [])) if (/^[\w.-]{1,128}$/.test(t.name) && Object.keys(about).length < 2000) about[t.name] = brief(t.description)
  const some = Object.keys(about).length > 0
  // And what a role's agents have of them. Its file's word — the only tools it names, the ones it takes away —
  // and, once an agent of the role has started, what the engine offered it (got): the file says nothing of the
  // tools the engine keeps for the main loop, or gives agents alone. This load's, else what the daemon keeps of
  // an earlier one. The roles: of the page's settings, of the people here, of what was told before.
  const roles: Record<string, { tools?: string[]; no?: string[]; got?: string[] }> = {}
  const named = (v: unknown) => Array.isArray(v) ? v.filter((t): t is string => typeof t === 'string' && /^[\w.-]{1,128}\*?$/.test(t)) : []
  const p = some ? await agentPrefs($, m) : {}
  let was: typeof roles = {}
  try {
    const { exitCode, stdout } = some ? await $.process.run(['crew', 'harness'], { timeoutMs: ASK_MS }) : { exitCode: 1, stdout: '' }
    if (exitCode === 0) was = (JSON.parse(stdout) as { roles?: typeof roles }).roles ?? {}
  } catch {
    // the daemon is down, or said nothing to read
  }
  for (const role of new Set(['default', ...Object.keys({ ...p.models, ...p.efforts, ...p.context, ...was }), ...m.got.keys(), ...[...m.people.values()].flatMap(q => q.role ?? [])])) {
    const found = await specOf($, m, role).catch(() => undefined), got = named(m.got.get(role) ?? was[role]?.got)
    if (found || got.length > 0) roles[role] = { ...(found ? { tools: named(found.spec.tools), no: named(found.spec.disallowedTools) } : {}), ...(got.length > 0 ? { got } : {}) }
  }
  const { exitCode } = models.length === 0 ? { exitCode: 0 } : await $.process.run(['crew', 'harness', 'claude-code', `models=${models.join(',')}`, `efforts=${EFFORTS.join(',')}`, `min=${AGENT_WINDOW[0]}`, `max=${window}`, ...(some ? ['tools=-'] : [])], some ? { stdin: JSON.stringify({ about, roles }) } : undefined)
  m.told = exitCode === 0 // else the next name joined tells it
}

// FULL: the fewest tools a loop is asked about as it starts — a Crew agent has Crew's own and a few more. Fewer
// before its first call seen here: a loop running since before this load, asked about the tool it calls.
const FULL = 8
const PLUMBING = new Set(['SubagentHandback', 'StructuredOutput']) // how an agent answers, no tool of its work
const SERVER = /^mcp__.+?__/

// roleTools: an agent of a role made its first call, so the engine has asked about its whole pool: what it was
// offered is what the role's agents have, told to the daemon when it differs from this load's last. A server
// offered whole is one pattern (mcp__server__*).
async function roleTools($: EngineInterface, m: Mod, o: { role: string; tools: Set<string> }) {
  if (m.watching.length === 0) return
  const by = new Map<string, string[]>()
  for (const { name } of await $.tool.list()) {
    const s = SERVER.exec(name)?.[0]
    if (s !== undefined) by.set(s, [...(by.get(s) ?? []), name])
  }
  const whole = [...by].filter(([, ts]) => ts.every(t => o.tools.has(t))).map(([s]) => s)
  const got = [...[...o.tools].filter(t => !PLUMBING.has(t) && !whole.includes(SERVER.exec(t)?.[0] ?? '')), ...whole.map(s => `${s}*`)].sort()
  if (got.join() === m.got.get(o.role)?.join()) return
  m.got.set(o.role, got)
  m.telling = (m.telling ?? Promise.resolve()).then(() => { m.told = false; return tellHarness($, m) }).catch(() => {})
  await m.telling
}

// agentPrefs: the model and effort the page set for subagents under Crew
// names (crew agents), a role's own in place of them; a failure leaves the
// last known, until the next look.
type Prefs = { model?: string; effort?: string; explore?: string; context?: Record<string, number>; models?: Record<string, string>; efforts?: Record<string, string>; named?: Record<string, string>; namedEfforts?: Record<string, string>; off?: Record<string, string[]> }

// aboutHuman: how a subagent speaks of its human and to them — she or he, as the human set it on the page (crew
// person); nothing set, nothing said. Without it an agent guesses from the words it reads, and guesses wrong.
export function humanLine(h: { name?: string; display?: string; gender?: string }): string {
  const who = h.display || h.name
  if (!who) return ''
  if (h.gender === 'he') return ` Your human ${who} is a he: in Russian, of him and to him in the masculine (он сказал, ты сделал).`
  if (h.gender === 'she') return ` Your human ${who} is a she: in Russian, of her and to her in the feminine (она сказала, ты сделала).`
  return ''
}

// personOf: name's record, no older than fresh: its human flips its gender or gives it another role while it works.
async function personOf($: EngineInterface, m: Mod, name: string, fresh = CACHE_MS): Promise<Person> {
  const had = m.people.get(name)
  if (had?.at !== undefined && age(had.at) < fresh) return had
  let got: Person = had ?? {} // the daemon is down or slow
  try {
    const { gender, display, role } = JSON.parse((await $.process.run(['crew', 'person', name], { timeoutMs: ASK_MS })).stdout) as Person
    got = { gender, display, role }
  } catch {}
  got = { ...got, role: got.role ?? m.people.get(name)?.role, at: Date.now() } // one it takes as it starts may be on its way there
  m.people.set(name, got)
  return got
}

async function aboutHuman($: EngineInterface, m: Mod): Promise<string> {
  if (m.human === undefined || age(m.human.at) > CACHE_MS) {
    let got = {}
    try {
      const { exitCode, stdout } = await $.process.run(['crew', 'person'], { timeoutMs: ASK_MS })
      const h = exitCode === 0 ? JSON.parse(stdout) : {}
      if (typeof h.name === 'string' && h.name !== '') got = h // the human's record names them: an older crew prints none
    } catch {
      // the daemon is down or slow
    }
    m.human = { at: Date.now(), got }
  }
  return humanLine(m.human.got)
}

// fresh: how old they may be; a daemon that gave no answer is asked again only in CACHE_MS, and calls at
// once share one asking.
async function agentPrefs($: EngineInterface, m: Mod, fresh = CACHE_MS): Promise<Prefs> {
  if (m.prefs !== undefined && age(m.prefs.at) <= (m.prefs.ok ? fresh : CACHE_MS)) return m.prefs.got
  m.asking ??= (async () => {
    let got = m.prefs?.got ?? {}, ok = false // a tool switched off stays off while the daemon restarts
    try {
      const { exitCode, stdout } = await $.process.run(['crew', 'agents'], { timeoutMs: ASK_MS })
      if (exitCode === 0) [got, ok] = [JSON.parse(stdout), true]
    } catch {
      // the daemon is down or slow
    }
    m.prefs = { at: Date.now(), got, ok }
    m.asking = undefined
    return got
  })()
  return m.asking
}

// OFF_MS: how old the page's word on a role's tools may be at a call: a tool switched off or on there holds
// from an agent's next call, with no restart of it.
const OFF_MS = 2_000

// toolDeny: why a call of a tool the page switched off for the caller's role is refused, or undefined: a rule
// is the tool's name or a server's whole set (mcp__server__*).
async function toolDeny($: EngineInterface, m: Mod, agentId: string | undefined, tool: string): Promise<string | undefined> {
  if (m.watching.length === 0) return undefined
  const name = await nameOf($, m, agentId).catch(() => undefined)
  const role = name === undefined || !m.watching.includes(name) ? undefined : (await personOf($, m, name)).role
  if (role === undefined) return undefined
  const off = (await agentPrefs($, m, OFF_MS)).off?.[role]
  return off?.some(w => glob(w).test(tool)) ? `${tool} is switched off for ${role} agents in Crew's settings. Do without it; if the work needs it, say so to your human in your room.` : undefined
}

// readSubagents learns the ids of the session's subagents from the files
// Claude Code keeps for them (agent-<id>.meta.json holds the description),
// for those started before this mod loaded and idle since; at most once a
// minute. A file it cannot read is passed over; files there and none read
// means Claude Code's layout moved: said once, and such events go to the
// orchestrator, as to no subagent.
function readSubagents($: EngineInterface, m: Mod): Promise<boolean> {
  if (m.scan === undefined || age(m.scan.at) >= 60_000) m.scan = { at: Date.now(), read: scanSubagents($, m) }
  return m.scan.read
}

async function scanSubagents($: EngineInterface, m: Mod): Promise<boolean> {
  let dir: string, files: { name: string; mtimeMs: number }[]
  try {
    dir = `${await sessionDir($)}/subagents`
    files = (await $.fs.list(dir)).filter(f => /^agent-[\w-]+\.meta\.json$/.test(f.name)).sort((x, y) => x.mtimeMs - y.mtimeMs)
  } catch {
    return false // no subagent started yet
  }
  let read = 0
  for (const f of files) {
    try {
      const { description } = JSON.parse(String(await $.fs.read(`${dir}/${f.name}`))) as { description?: unknown }
      if (typeof description !== 'string') continue
      // Set anew: the map's order is the subagents' age, the newest last.
      const id = f.name.slice('agent-'.length, -'.meta.json'.length)
      m.names.delete(id)
      m.names.set(id, description)
      read++
    } catch {
      // half written, or not JSON
    }
  }
  if (files.length > 0 && read === 0) warn($, m, 'subagents', `subagents' files in ${dir} are not as the mod reads them: events for an idle subagent come to this session`)
  return read > 0
}

// place takes the position off a line of a watch under CREW_ACKS=1; 0 for a line without one, a notice's or an older
// crew's: nothing is told of it.
export function place(line: string): [number, string] {
  const [, at, rest] = /^(\d+)\t([\s\S]*)$/.exec(line) ?? []
  return at === undefined ? [0, line] : [Number(at), rest]
}

// GIVEN_KEPT: how many of a name's last events are known again by their number and line, besides those not handled.
const GIVEN_KEPT = 100

function heard($: EngineInterface, m: Mod, name: string, lines: string[]) {
  const got = m.events.get(name) ?? { last: 0, open: new Set<number>(), given: new Map<number, string>() }
  m.events.set(name, got)
  for (const l of lines) {
    const [at, line] = place(l)
    if (at > 0) {
      if (got.given.get(at) === line) continue // a watch that connected again gives what is not handled yet once more
      if (at <= got.last) { // a number behind, never given: an older copy of ~/.crew was put back, and its numbers run on from there
        got.open.clear()
        got.given.clear()
      }
      got.last = at
      got.open.add(at)
      got.given.set(at, line)
      if (got.given.size > GIVEN_KEPT) for (const p of got.given.keys()) if (!got.open.has(p)) { got.given.delete(p); break }
    }
    const d = m.delivered.get(line)
    // A late copy for a name that never got the event is its own, except the
    // session's own copy of an event to all, which it left to its agents.
    if (d !== undefined && age(d.at) < LATE_MS && !d.names.has(name) && name === m.self && toAll(line)) {
      heed($, m, name, [at])
      continue
    }
    const names = m.pending.get(line) ?? new Map<string, number[]>()
    m.pending.set(line, names.set(name, [...(names.get(name) ?? []), at]))
  }
  m.gathering ??= $.clock.after(GATHER_MS, () => {
    m.flushed = m.flushed.then(() => flush($, m)).catch(() => {})
  })
}

// heed: name's events at these positions are handled. The daemon is told how far all are, and starts the name's next
// watch past them.
function heed($: EngineInterface, m: Mod, name: string, at: number[]) {
  const got = m.events.get(name)
  if (got === undefined) return // it left meanwhile
  for (const p of at) got.open.delete(p)
  const upTo = Math.min(got.last, ...[...got.open].map(p => p - 1))
  if (upTo <= 0 || at.every(p => p === 0)) return
  m.heeded.set(name, upTo)
  m.heeding ??= Promise.resolve().then(async () => { // one telling at a time, of all that came meanwhile
    while (m.heeded.size > 0) {
      const told = [...m.heeded].flatMap(([n, p]) => [n, String(p)])
      m.heeded.clear()
      if (await $.process.run(['crew', 'heard', ...told]).then(r => r.exitCode === 0, () => false)) continue
      // Untold (the daemon down or silent), all since would come once more after a reload or a resume, however late.
      for (let i = 0; i < told.length; i += 2) if (!m.heeded.has(told[i])) m.heeded.set(told[i], Number(told[i + 1]))
      if (!await $.clock.sleep(5_000).then(() => true, () => false)) break // the module reloaded
    }
    m.heeding = undefined
  })
}

// TRY_MS: how long the session's own events wait for the agents' to be taken, so that what comes to it comes in one
// prompt, in order. Past it they go alone: an agent gone from the list is looked after for seconds.
const TRY_MS = 300

// flush hands gathered events to their subagents, all at once; the orchestrator gets its
// own and those no subagent took.
async function flush($: EngineInterface, m: Mod) {
  m.gathering = undefined
  void swapped($, m)
  // In the order they were said: each name's lines came by themselves, one name's later before another's earlier.
  let at = 0
  const lines = [...m.pending].map(l => ({ l, at: at = Math.max(...[...l[1].values()].flat()) || at })).sort((a, b) => a.at - b.at).map(x => x.l)
  const perAgent = new Map<string, string[]>()
  m.pending.clear()
  for (const [line, names] of lines) {
    m.delivered.set(line, { at: Date.now(), names: new Set(names.keys()) })
    // The session's own name in a room with its agents leaves an event to all to them.
    for (const a of names.keys()) if (a !== m.self) perAgent.set(a, [...(perAgent.get(a) ?? []), line])
  }
  for (const [line, d] of m.delivered) if (age(d.at) >= LATE_MS) m.delivered.delete(line)
  // `/compact` from the human to a name compacts it, as the page's button asks: no event to anyone.
  const human = lines.length > 0 ? (await aboutHuman($, m), m.human?.got.name) : undefined
  for (let i = lines.length - 1; i >= 0; i--) {
    const [line, names] = lines[i]
    if (human === undefined || compactOf(line) !== human) continue
    for (const [n, at] of names) {
      void compactAgent($, m, n).catch(e => tell($, m, `Crew: your human asked to compact ${n}, and it was not done: ${e instanceof Error ? e.message : e}. Tell them in Crew.`))
      perAgent.set(n, (perAgent.get(n) ?? []).filter(l => l !== line))
      heed($, m, n, at)
    }
    for (const [n, got] of perAgent) if (got.length === 0) perAgent.delete(n)
    lines.splice(i, 1)
  }
  const taken = new Set<string>(), tried = new Set<string>() // agents whose subagent took their events; those that had their try
  const hands = [...perAgent].map(([agent, got]) => inTurn(m, agent, async () => {
    const cut = got.some(l => urgent(l, human)) && await pinch($, m, agent)
    if (await toSubagent($, m, agent, cut ? [CUT, ...got] : got, cut)) {
      taken.add(agent)
      for (const [, names] of lines) heed($, m, agent, names.get(agent) ?? [])
    }
    tried.add(agent)
  }))
  // give prompts the session with the lines of these agents that no subagent took and, asked to, its own.
  const give = (agents: string[], own: boolean) => {
    const prompts = new Map<string, typeof lines>() // whose → lines, in the order they came
    for (const l of lines) {
      const [line, names] = l, left = agents.filter(a => names.has(a) && !taken.has(a)).sort()
      const mine = own && m.self !== undefined && names.has(m.self)
      if (left.length > 0 || mine && (names.size === 1 || !toAll(line))) prompts.set(left.join(','), [...(prompts.get(left.join(',')) ?? []), l])
      else if (mine) heed($, m, m.self!, names.get(m.self!)!) // left to its agents
    }
    for (const [key, got] of prompts) {
      $.ui.toast(got.length === 1 ? got[0][0].slice(0, 120) : `${got.length} Crew events`)
      const self = key === '' && !m.introduced && m.self !== undefined ? m.people.get(m.self) : undefined
      if (self !== undefined) m.introduced = true
      const whose = key === '' ? [] : key.split(',')
      void tell($, m, frame(got.map(([line]) => line), whose, self, key === '' ? m.self : undefined)).then(() => {
        for (const [, names] of got) for (const n of own && m.self !== undefined ? [m.self, ...whose] : whose) heed($, m, n, names.get(n) ?? [])
      })
    }
  }
  const all = Promise.allSettled(hands)
  await Promise.race([all, new Promise<void>(resolve => { $.clock.after(TRY_MS, resolve) })])
  const late = [...perAgent.keys()].filter(a => !tried.has(a))
  give([...tried], true)
  if (late.length > 0) void all.then(() => give(late, false))
}

// tell prompts the session. Once the person stopped it, the engine takes no plugin's prompt until they say something
// to it: what it refused waits for the next prompt that enters. Resolves once the session has it.
async function tell($: EngineInterface, m: Mod, text: string): Promise<void> {
  if (await $.prompt.submit({ text }).then(r => r.drop === undefined, () => false)) return
  $.ui.status('Crew events wait: the session is stopped, write anything to it')
  return new Promise(told => m.untold.push({ text, told }))
}

// retell tells what waited, once a prompt has entered: from a timer, a prompt.submit hook may submit none itself.
function retell($: EngineInterface, m: Mod, entered: PromptSubmitResult): PromptSubmitResult {
  if (entered.drop === undefined && m.untold.length > 0) {
    $.ui.status(undefined)
    const waited = m.untold.splice(0)
    $.clock.after(BATCH_MS, () => { for (const { text, told } of waited) void tell($, m, text).then(told) })
  }
  return entered
}

// listen watches name for the session's life; each printed event becomes a
// prompt, which waits until the session is idle, so nothing is lost. Names
// joined together (a resumed session's, an orchestrator starting its team)
// share one `crew watch`; a name joined later gets one of its own, so no
// running watch is cut, and no event in flight with it.
const BATCH_MS = 50

function listen($: EngineInterface, m: Mod, name: string) {
  if (m.watching.includes(name)) return
  m.watching.push(name)
  void tellHarness($, m).catch(() => { m.told = false })
  void knownContext($, m, name).catch(() => {})
  void personOf($, m, name)
  m.batch.push(name)
  m.batching ??= $.clock.after(BATCH_MS, () => {
    m.batching = undefined
    void watchNames($, m, m.batch.splice(0))
  })
}

// REFUSED: what `crew watch` says of a name that is not this session's to watch.
const REFUSED = /taken by another session|unknown recipient|left Crew/

// watchNames runs one `crew watch` for names: with several, each line comes
// after its name and a tab. A watch that fails (a daemon restarting longer
// than it waits) or could not start is tried again; a name refused goes, the others stay.
async function watchNames($: EngineInterface, m: Mod, names: string[]) {
  let said = '', failed = 0
  for (;;) {
    const began = Date.now()
    const multi = names.length > 1 // its lines come after their name and a tab
    let tail = '', code: number | null = 0, left = false
    said = ''
    // A name refused goes at once; the others stay in the watch.
    const refuse = (text: string) => {
      for (const l of text.split('\n')) {
        const n = multi ? names.find(x => l.startsWith(`crew: ${x}: `)) : names[0]
        if (n !== undefined && REFUSED.test(l)) {
          stopListening($, m, n, l)
          names = names.filter(x => x !== n)
        }
      }
    }
    try {
      const watch = $.process.spawn({ argv: ['crew', 'watch', '--for', names.join(',')], env: { CREW_ACKS: '1' } })
      for await (const chunk of watch) {
        if (!('text' in chunk)) continue
        if (chunk.stream === 'stderr') { // its errors, no events
          said += chunk.text
          refuse(chunk.text)
          continue
        }
        if (failed >= 3) $.ui.status(undefined)
        failed = 0
        const [got, rest] = split(tail + chunk.text)
        tail = rest
        const byName = new Map<string, string[]>()
        for (const l of got) {
          const tab = multi ? l.indexOf('\t') : -1
          const [n, line] = tab < 0 ? [names[0], l] : [l.slice(0, tab), l.slice(tab + 1)]
          if (n !== undefined) byName.set(n, [...(byName.get(n) ?? []), line])
        }
        for (const [n, lines] of byName) if (m.watching.includes(n)) heard($, m, n, lines)
        // A name that left Crew hears no more: leaving the loop ends the watch, and it starts again for the rest.
        if (names.some(n => !m.watching.includes(n))) {
          names = names.filter(n => m.watching.includes(n))
          left = true
          break
        }
      }
      if (!left) code = (await watch.result).code
    } catch (err) {
      said += String(err)
      code = null // could not start (no process to spare, the binary being replaced), or the module is going: then the sleep fails too
    }
    if (left && names.length > 0) continue
    if (code === 0 || names.length === 0) break
    // One that keeps failing (no crew to run, an older one) leaves its names deaf, and their agents were told the mod listens.
    failed = Date.now() - began < 60_000 ? failed + 1 : 1
    if (failed === 3) $.ui.status(`no Crew events for ${names.join(', ')}: ${said.trim().replace(/^crew: /, '').slice(0, 120) || 'crew watch fails'}`)
    try {
      await $.clock.sleep(5_000)
    } catch {
      break // the module reloaded: its new self listens
    }
  }
  for (const n of names) stopListening($, m, n, said)
}

// restore listens again as the names this session joined, once per load of
// the module.
async function restore($: EngineInterface, m: Mod) {
  if (m.restored) return
  m.restored = true
  const saved = await sessionDir($).then(dir => $.fs.read(`${m.savedIn = dir}/crew.json`)).catch(() => undefined)
  if (saved === undefined) return // the session never joined
  try {
    const { self, names } = JSON.parse(String(saved)) as { self?: string; names: string[] }
    m.self ??= self
    const again = names.filter(n => !m.watching.includes(n))
    for (const name of again) listen($, m, name)
    if (again.length > 0) $.ui.toast(`listening again as ${again.join(', ')}`)
    // A subagent at work through the reload runs as the old module's call, whose steps this one never sees: followed.
    for (const a of await $.agent.list()) {
      if (a.parentId === undefined && a.status === 'running' && a.description !== undefined && names.includes(a.description)) {
        m.names.set(a.id, a.description)
        follow($, m, a.id)
      }
    }
  } catch {
    if (m.watching.length === 0) $.ui.status('not listening in Crew: the names this session joined as were not read; join again')
  }
}

// saveNames keeps the names this session listens for, for a resume or a reload to listen to again.
function saveNames($: EngineInterface, m: Mod) {
  void sessionDir($).then(dir => $.fs.write(`${m.savedIn = dir}/crew.json`, JSON.stringify({ self: m.self, names: m.watching })))
    .catch(e => warn($, m, 'names', `the names joined in Crew are not saved, join again after a reload or a resume: ${e}`))
}

// swapped: /clear, /branch and /resume go on in this process as another session, and the module lives on. One with names
// of its own is listened to as those; else these are saved for it too: under the first session alone, a reload or a
// resume of the second found none, and no event reached anyone.
async function swapped($: EngineInterface, m: Mod) {
  const dir = await sessionDir($).catch(() => undefined)
  if (dir === undefined || m.savedIn === undefined || dir === m.savedIn) return
  m.savedIn = dir
  const own = await $.fs.read(`${dir}/crew.json`).then(f => JSON.parse(String(f)) as { self?: string; names: string[] }).catch(() => undefined)
  if (own === undefined) return void (m.watching.length > 0 && saveNames($, m))
  for (const n of m.watching.filter(n => !own.names.includes(n))) stopListening($, m, n, 'its session was left for another')
  m.self = undefined
  m.restored = false
  await restore($, m)
}

function stopListening($: EngineInterface, m: Mod, name: string, said: string) {
  $.ui.status(`not listening for ${name}: ${said.trim().replace(/^crew: /, '').slice(0, 60) || 'join again to get its events'}`) // the engine prefixes "crew:"
  if (m.watching.includes(name)) m.watching.splice(m.watching.indexOf(name), 1)
  m.events.delete(name) // joined again, it starts from what the daemon knows handled
}

export const register: Register = on => {
  const m: Mod = { watching: [], pending: new Map(), events: new Map(), heeded: new Map(), delivered: new Map(), handed: new Map(), names: new Map(), owners: new Map(), helping: new Set(), followed: new Set(), beats: new Map(), reports: new Map(), windows: new Map(), copies: new Map(), people: new Map(), offered: new Map(), got: new Map(), batch: [], warned: new Set(), retired: new Set(), compacting: new Set(), cut: new Map(), freshAt: new Map(), untold: [], flushed: Promise.resolve(), turns: new Map() }

  // A subagent the mod woke answers in Crew; its hand-back would only wake
  // the orchestrator to read what the room already holds. A subagent that
  // failed or was stopped answered nothing: that notice reaches it; so does
  // one that ended its turn with more than a word or so, which no room got.
  on('prompt.submit', async ($, e, next) => {
    await restore($, m) // after /reload-plugins, which may start no session
    await swapped($, m)
    // A turn begins: copies registered before it are dispatched now, and the
    // page's windows are looked at again for the next.
    for (const c of m.copies.values()) c.ready = true
    void copyRoles($, m).catch(() => {})
    const id = handBack(e.text)
    // An agent the mod stopped for an urgent message has it already and goes on: told it was stopped, the
    // orchestrator, whose context is the largest, woke for nothing and might start it a second time.
    if (id !== undefined && /<status>killed</.test(e.text) && cuts(m, id).length > 0) {
      m.cut.set(id, cuts(m, id).slice(1))
      const name = m.names.get(id) ?? '', p = m.people.get(name)
      return { drop: `${p?.display || name} ${p?.gender === 'she' ? 'остановлена' : 'остановлен'} ради срочного сообщения` }
    }
    if (id === undefined || /<status>(failed|killed)</.test(e.text)) return retell($, m, await next(e))
    const words = said(e.text), short = words.split(/\s+/).filter(Boolean).length <= WORDS
    // A run the mod woke answers in Crew: its last words are the human's alone. One the orchestrator
    // started or wrote to answers it, unless with a word or so.
    const name = m.handed.get(id)?.name ?? (short ? m.names.get(id) ?? (await $.agent.list().catch(() => [])).find(x => x.id === id)?.description : undefined)
    if (name === undefined || !m.watching.includes(name)) return retell($, m, await next(e))
    // The reason is all the human sees of a drop, under the app's own «A hook blocked your prompt».
    const p = m.people.get(name), said1 = words.replace(/\s+/g, ' ')
    return { drop: `${p?.display || name} ${p?.gender === 'she' ? 'закончила' : 'закончил'}: ${short ? 'ответ уже в комнате Crew' : said1.length > 300 ? said1.slice(0, 299) + '…' : said1}` }
  })

  // Once the orchestrator itself writes to a subagent, it waits for the answer;
  // events it hands over in the mod's own frame are answered in Crew. The
  // mod's own sends never come here: a plugin's hooks are skipped for its calls.
  on('tool.call', { tool: 'SendMessage' }, async ($, e, next) => {
    const to = (e as { to?: unknown }).to
    const relay = String((e as { message?: unknown }).message ?? '').startsWith('Crew → ')
    if (relay && typeof to === 'string' && m.names.has(to)) m.handed.set(to, { name: m.names.get(to)!, to })
    else for (const [id, a] of m.handed) if (to === id || to === a.to || to === a.name) m.handed.delete(id)
    return next(e)
  })

  // An agent at work: each step of its loop says so, the end of its turn that
  // it stopped. An agent this mod woke runs as the mod's own call, and a mod
  // sees neither the tool calls nor the steps of its own calls: such an agent
  // shows from its handover to the end of its turn.
  // The session's own model, effort and window are its harness's, set there.
  on('turn.step', async function* ($, e, next) {
    if (e.agentId === undefined) m.turn = true
    void working($, m, e.agentId, true).catch(() => {})
    return yield* next(e)
  })
  on('turn.complete', async ($, e, next) => {
    if (e.agentId === undefined) m.turn = false
    void working($, m, e.agentId, false).catch(() => {})
    return next(e)
  })

  // A skill the page gave to some names runs only under them, by the Skill
  // tool or its scripts from Bash: a build is the builder's.
  on('tool.call', { tool: 'Skill' }, async ($, e, next) => {
    const asked = String((e as { skill?: unknown }).skill ?? '').replace(/^.*:/, '')
    const deny = await skillDeny($, m, e.agentId, rules => asked in rules ? asked : undefined)
    return deny === undefined ? next(e) : { deny }
  })
  on('tool.call', { tool: 'Bash' }, async ($, e, next) => {
    const command = String((e as { command?: unknown }).command ?? '')
    // A script under the skill's folder, as a path or after a cd into it: reading its SKILL.md is
    // anyone's. It guards against slips, not against an agent set on it (a variable).
    const deny = await skillDeny($, m, e.agentId, rules => Object.keys(rules).find(k => new RegExp(`/${k.replace(/[^\w-]/g, '\\$&')}(?![\\w-])[\\s\\S]*(?:^|[^\\w-])scripts/`).test(command)))
    return deny === undefined ? next(e) : { deny }
  })

  // A subagent started under a Crew name of this session runs on the model
  // and effort set on the page for its role (else for all), a model set for its name over both, unless the call names its own: the model, a
  // name the harness lists, is set as the spawn happens; the effort on the call. Its prompt gives its name on the
  // page and says whether it is a she or a he, as its face there. Its kind
  // (crew-agent-tester) is its role on the page (tester).
  on('tool.call', { tool: 'Agent' }, async ($, e, next) => {
    const call = e as { description?: unknown; effort?: unknown; prompt?: unknown; subagent_type?: unknown }
    if (typeof call.description !== 'string') return next(e)
    // Its role goes whoever listens for it: a session that joined it with `crew join` and reads `crew watch` starts it too.
    const role = typeof call.subagent_type === 'string' ? ROLE.exec(call.subagent_type)?.[1] : undefined
    if (role !== undefined) {
      // Taken at once, as the spawn goes on; given back if the daemon refuses
      // it (an agent at work, a role set on the page). A daemon restarting is
      // waited out, not taken for a refusal.
      const name = call.description, was = m.people.get(name)?.role
      m.people.set(name, { ...m.people.get(name), role })
      void $.process.run(['crew', 'person', name, `role=${role}`]).then(r => {
        if (r.exitCode !== 0 && m.people.get(name)?.role === role) m.people.set(name, { ...m.people.get(name), role: was })
      }).catch(() => {})
    }
    // A Crew agent started under a name this session does not hear (its watch dropped at a restart, or the name
    // joined some other way) is heard from now on: else its events reach no one and the page shows it away.
    if (role !== undefined && !m.watching.includes(call.description)) {
      listen($, m, call.description)
      saveNames($, m)
    }
    if (!m.watching.includes(call.description)) return next(e)
    const p = await agentPrefs($, m)
    // Said once: a call sent again with the words already in it, on a line of their own too, goes as it is, so auto mode's review of it holds.
    const add = speaks(await personOf($, m, call.description, 0)) + await aboutHuman($, m)
    const prompt = typeof call.prompt === 'string' && !call.prompt.includes(add.trim()) ? call.prompt + add : call.prompt
    const r = role ?? m.people.get(call.description)?.role
    const ran = await next({ ...e, effort: call.effort ?? p.namedEfforts?.[call.description] ?? (r === undefined ? undefined : p.efforts?.[r]) ?? p.effort, prompt }) // the agent's own over its role's
    const id = (ran.result as { agentId?: unknown } | undefined)?.agentId
    if (typeof id === 'string') m.names.set(id, call.description)
    return ran
  })
  on('agent.spawn', async ($, e, next) => {
    // A role with a window of its own on the page starts as its copy.
    const copy = m.copies.get(e.subagentType)
    if (copy?.ready && e.resume === undefined) e = { ...e, subagentType: copy.agent }
    // Explore, Claude Code's read-only code search, runs on the model the page
    // set (Haiku unless changed; inherit: the session's). Only in a session in
    // Crew: the mod leaves others alone.
    if (e.model === undefined && e.subagentType === 'Explore' && m.watching.length > 0) {
      const { explore = 'haiku' } = await agentPrefs($, m)
      return next(explore === 'inherit' ? e : { ...e, model: explore })
    }
    if (e.model !== undefined || !m.watching.includes(e.description)) return next(e)
    const p = await agentPrefs($, m), r = m.people.get(e.description)?.role
    const model = p.named?.[e.description] ?? (r === undefined ? undefined : p.models?.[r]) ?? p.model // the agent's own over its role's
    return next(model === undefined ? e : { ...e, model })
  })

  // `claude --resume` keeps the session's id, and with it the names the
  // session joined as: the mod listens to them again before anyone speaks.
  on('session.start', async ($, e, next) => {
    const started = await next(e)
    await $.command.register({ name: 'crew', description: 'Crew rooms with open questions, leases and tasks' })
    await copyRoles($, m).catch(() => {}) // before the first turn, which starts the roles' agents
    await restore($, m)
    return started
  })
  on('session.load', async ($, e, next) => {
    const loaded = await next(e)
    await swapped($, m)
    return loaded
  })
  // /reload-plugins loads the module afresh and may start no session: the
  // first prompt (above) or tool call after it listens again.
  // What the engine offers a role's agent as its loop starts is what the page shows of the role's tools: heard
  // here, changed in nothing.
  on('tool.offer', async (_$, e, next) => {
    const offer = await next(e), role = ROLE.exec(e.subagentType ?? '')?.[1], o = e.agentId === undefined ? 'done' : m.offered.get(e.agentId)
    if (e.agentId !== undefined && role !== undefined && offer.isOffered && o !== 'done') m.offered.set(e.agentId, { role, tools: (o?.tools ?? new Set<string>()).add(e.tool) })
    return offer
  })
  // A tool the page switched off for the caller's role is refused, at this call and until it is on again.
  on('tool.call', async ($, e, next) => {
    await restore($, m)
    const o = e.agentId === undefined ? 'done' : m.offered.get(e.agentId)
    if (e.agentId !== undefined && o !== 'done') {
      m.offered.set(e.agentId, 'done')
      if (o !== undefined && o.tools.size >= FULL) void roleTools($, m, o).catch(() => {})
    }
    const deny = await toolDeny($, m, e.agentId, e.tool)
    return deny === undefined ? next(e) : { deny }
  })

  on('command.run', { command: 'crew' }, async $ => {
    const { exitCode, stdout, stderr } = await $.process.run(['crew', 'rooms'])
    return { text: exitCode === 0 ? stdout.trim() || 'No rooms yet.' : stderr.trim() }
  })

  on('tool.call', { tool: 'mcp__crew__join' }, async ($, e, next) => {
    const ran = await next(e)
    const joined = (e as { name?: unknown }).name
    if (ran.deny !== undefined || ran.isError === true || typeof joined !== 'string' || joined === '') {
      return ran
    }
    if (!m.watching.includes(joined)) {
      if (e.agentId === undefined) m.self ??= joined // a subagent's join never makes its name the session's
      listen($, m, joined)
      $.ui.toast(`joined Crew as ${joined}`) // a pinned status shows as a warning: keep it for trouble
    }
    // Each join saves the names, a known one too: after /clear they go on under a new session id.
    saveNames($, m)
    const shared = m.watching.length > 1
      ? ` Several agents share this session (${m.watching.join(', ')}): every Crew call passes as with the caller's name, and events for a subagent's name arrive here marked with it.`
      : ''
    return {
      ...ran,
      context: [
        ...(ran.context ?? []),
        `The crew mod delivers events for ${m.watching.join(', ')} into this session as they come: do not start a Monitor or a wait loop for Crew.${shared}`,
      ],
    }
  }).catch(($, e, next) => next(e)) // a failure here must never cost the model its join

  // Leaving: the daemon ends the names' watches and refuses them again; the
  // names saved for the session go, so a reload does not listen again.
  on('tool.call', { tool: 'mcp__crew__leave' }, async ($, e, next) => {
    const ran = await next(e)
    if (ran.deny !== undefined || ran.isError === true) return ran
    const given = (e as { names?: unknown }).names
    const names = Array.isArray(given) && given.length > 0 ? given.filter(n => typeof n === 'string') : [...m.watching]
    for (const n of names) stopListening($, m, n, 'left Crew')
    if (m.self !== undefined && names.includes(m.self)) m.self = undefined
    saveNames($, m)
    return ran
  }).catch(($, e, next) => next(e))
}
