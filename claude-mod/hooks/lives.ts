// Random lives of a session against the mod: an orchestrator and up to sixty agents, `crew watch`, the daemon and Claude
// Code itself are played here on a clock of their own, and hours pass in milliseconds. What happens is drawn from a seed
// (born), so a life that failed is lived again and cut down to the few things that fail it (shorten). The judge knows
// what was said to whom and what each model has read; of the mod it sees only what the engine and the daemon see.
// lives.test.ts lives a few in the usual run; `LIVES=2000 node claude-mod/lives.mjs` many.

export type Act = { at: number; do: string; who?: string; to?: string[]; say?: string; ms?: number; role?: string; tool?: string; on?: boolean; n?: number }
export type Life = { seed: number; names: number; hours: number; acts: Act[] }
export type Verdict = { faults: string[]; runs: Record<string, number>; toAgents: number; toMain: number; turns: number; wasted: number; events: number; sends: number }

const SEC = 1000, MIN = 60 * SEC, HOUR = 60 * MIN

function random(seed: number) {
  let a = seed >>> 0
  const next = () => {
    a = (a + 0x6d2b79f5) >>> 0
    let t = Math.imul(a ^ (a >>> 15), 1 | a)
    t = (t + Math.imul(t ^ (t >>> 7), 61 | t)) ^ t
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296
  }
  return { next, int: (n: number) => Math.floor(next() * n), pick: <T>(l: readonly T[]) => l[Math.floor(next() * l.length)], chance: (p: number) => next() < p }
}

// What people and agents write, and whether it must stop the agent it is addressed to: marked by hand.
const HUMAN: [string, boolean][] = [['посмотри, когда будет время', false], ['стоп, не туда', true], ['глянь лог срочно', true], ['не срочно, можно завтра', false], ['я отменил ту сборку', false], ['останови сборку', true],
  ['stop-host.sh падает', false], ['хватит, дальше сам', true], ['это на стопроцентно готово?', false], ['ок', false], ['как дела с задачей?', false], ['сделай ещё тест', false]]
const AGENT: [string, boolean][] = [['стоп, стенд занят', true], ['e2e 310 останови: стенд чужой', true], ['прогнал всё, на сборку времени уже не хватит, завтра', false], ['отчёт: фича «отмена» готова, 12 тестов прошли, хватит ли этого, решать тебе', false],
  ['срочно: прод лежит', true], ['готово, смотри MR', false], ['стенд свободен', false], ['нашёл две ошибки, строки ниже', false]]
const HUMAN_NAME = 'rasa', SELF = 'boss'
const TOOLS = ['WebSearch', 'mcp__beholder__call_tool', 'Write'], ROLES = ['tester', 'builder', 'editor']
const TROUBLE = ['down', 'mute', 'watchdie', 'lag', 'reload', 'compact', 'clear', 'resume', 'join', 'leave', 'sleep', 'clock', 'role', 'off', 'esc', 'limit', 'fall', 'second', 'helper', 'long'] as const

// born draws a life: work and words all day, and of the troubles a few kinds, so that each has lives of its own.
export function born(seed: number, only?: readonly string[], hours = 8): Life {
  const r = random(seed), names = r.pick([1, 2, 3, 4, 5, 6, 8, 12, 20, 60]), acts: Act[] = []
  const end = hours * HOUR, who = () => `a${1 + r.int(names)}`
  const add = (n: number, act: () => Omit<Act, 'at'>) => { for (let i = 0; i < n; i++) acts.push({ at: r.int(end), ...act() }) }
  add(10 + r.int(60), () => {
    const human = r.chance(0.4), from = human ? 'rasa' : who()
    const to = r.chance(0.1) ? ['all'] : r.chance(0.15) ? ['boss'] : [...new Set(Array.from({ length: r.chance(0.85) ? 1 : 3 }, who))]
    const [say, on] = r.pick(human ? HUMAN : AGENT)
    return { do: 'say', who: from, to, say, on }
  })
  for (const a of acts.slice()) if (r.chance(0.3)) { // people write in bursts
    const [say, on] = r.pick(a.who === HUMAN_NAME ? HUMAN : AGENT)
    acts.push({ ...a, at: a.at + r.int(3 * SEC), say, on })
  }
  add(2 + r.int(3 * Math.min(names, 12)), () => ({ do: 'assign', who: who(), n: 1 + r.int(12) }))
  add(r.int(6), () => ({ do: 'human' }))
  const kinds = only ?? TROUBLE.filter(() => r.chance(0.25))
  for (const k of kinds) {
    add(1 + r.int(k === 'limit' || k === 'resume' || k === 'clear' ? 2 : 4), () => ({
      do: k, who: who(),
      ms: k === 'long' ? (3 + r.int(7)) * MIN : k === 'limit' ? (10 + r.int(110)) * MIN : k === 'sleep' ? (1 + r.int(200)) * MIN : k === 'clock' ? (r.int(241) - 120) * MIN : k === 'down' || k === 'mute' ? (1 + r.int(r.chance(0.3) ? 600 : 40)) * SEC : (1 + r.int(120)) * SEC,
      role: r.pick(ROLES), tool: r.pick(TOOLS), on: r.chance(0.5),
    }))
  }
  return { seed, names, hours, acts: acts.sort((a, b) => a.at - b.at) }
}

type Fired = { at: number; n: number; fn?: () => void }
type Agent = {
  id: string; name: string; type: string; status: string; parentId?: string
  seen: boolean // whether the mod is told of its steps: not of a run its own call began
  inbox: string[]; unread: string[]; steps: number; tokens: number; run: number; fall?: boolean
  listed: boolean; dead: boolean; born: number; r: ReturnType<typeof random>
}
type Event = { n: number; pos: number; at: number; from: string; to: string[]; all: boolean; line: string; urgent: boolean; read: Map<string, number>; left: Set<string>; by: Map<string, string>; given: number; told?: boolean }
type Hook = { event: string; tool?: string; fn: (...a: any[]) => any; rescue?: (...a: any[]) => any }

const said429 = (at: string) => `You've hit your 5-hour limit · resets ${at} (Asia/Tashkent)`

// loaded: a load of the module, till over: what it had under way then is answered no more.
const loaded = () => { let end!: () => void; const over = new Promise<void>(done => { end = done }); return { gone: false, over, end } }

export async function live(life: Life, register: (on: any) => void, log?: (line: string) => void): Promise<Verdict> {
  const r = random(life.seed ^ 0x5eed)
  const RealDate = globalThis.Date, realTimeout = globalThis.setTimeout, RealMap = globalThis.Map, RealSet = globalThis.Set
  const START = RealDate.parse('2026-01-05T04:00:00Z')
  let now = 0, skew = 0, ops = 0, fired = 0
  const wall = () => START + now + skew
  const iso = (ms: number) => new RealDate(ms).toISOString()
  const clockOf = (ms: number) => iso(ms).slice(11, 16)
  const v: Verdict = { faults: [], runs: {}, toAgents: 0, toMain: 0, turns: 0, wasted: 0, events: 0, sends: 0 }
  const say = (line: string) => log?.(`${(now / MIN).toFixed(2).padStart(7)} ${line}`)
  const fault = (kind: string, text: string) => { v.faults.push(`${kind}: ${text} (${(now / MIN).toFixed(1)} min)`); say(`FAULT ${kind}: ${text}`) }

  // The clock: what is due, in order.
  let due: Fired[] = []
  const at = (ms: number, fn: () => void): Fired => {
    const f: Fired = { at: now + Math.max(0, ms), n: fired++, fn }
    let i = due.length
    while (i > 0 && (due[i - 1].at > f.at)) i--
    due.splice(i, 0, f)
    return f
  }
  const wait = (ms: number) => new Promise<void>(done => { at(ms, done) })
  const lat = () => 10 + r.int(50) + (r.chance(0.02) ? r.int(1500) : 0)

  // The daemon: what was said, by position, and how far each name's reader says it is.
  const log0: Event[] = [], byN = new RealMap<string, Event>()
  let up = true, mute = false, upSince = 0, pos = 100, lagTill = 0
  const awaited: (() => void)[] = []
  const known = new RealMap<string, { heard: number; since: number; role?: string; roleAt: number }>()
  const shown = new RealMap<string, { until: number }>()
  const off = new RealMap<string, Set<string>>(), offAt = new RealMap<string, number>()
  type Conn = { name: string; push: (e: Event) => void; closed: (code: 'down' | 'left') => void }
  const conns = new RealSet<Conn>()

  function post(from: string, to: string[], text: string, urgent: boolean) {
    const all = to[0] === 'all', names = all ? [...known.keys()].filter(n => n !== from) : to.filter(n => n !== from && known.has(n))
    if (names.length === 0) return
    pos += 1 + r.int(400)
    const n = log0.length + 1, line = `${clockOf(wall())} [room-1] ${from} → ${all ? 'all' : to.join(', ')}: ${text} e${n}.`
    const e: Event = { n, pos, at: now, from, to: names, all, line, urgent, read: new RealMap(), left: new RealSet(), by: new RealMap(), given: Infinity }
    log0.push(e)
    byN.set(String(n), e)
    v.events++
    say(`say ${line}`)
    for (const c of [...conns]) if (names.includes(c.name)) c.push(e)
    if (urgent) for (const n of names) if (n !== SELF) at(90 * SEC, () => judgeStop(e, n))
  }
  // The judge of stops: an urgent message reaches an agent at work at once, whatever command it is in.
  function judgeStop(e: Event, name: string) {
    if (e.read.has(name) || e.left.has(name) || !known.has(name) || !up || Math.max(upSince, loadedAt, limitTill, lagTill) > e.at) return
    if (under(name).some(a => a.status === 'running' && a.born < e.at)) fault('stop', `${name}, at work, has not read the urgent e${e.n} in a minute and a half`)
  }
  const untold = (name: string) => log0.filter(e => e.to.includes(name) && e.pos > (known.get(name)?.heard ?? 0) && e.at >= (known.get(name)?.since ?? 0))
  function setUp(on: boolean) {
    if (up === on) return
    up = on
    say(on ? 'daemon up' : `daemon ${mute ? 'silent' : 'down'}`)
    if (on) { upSince = now; for (const f of awaited.splice(0)) f() } else {
      for (const [name, t] of stood) if (now - t < 35 * SEC) stood.set(name, Infinity) // the end of its work may be told only now
      if (!mute) for (const c of [...conns]) c.closed('down')
    }
  }
  // asked: a command's way to the daemon: twenty seconds for one that is down, as the client waits, and no end to one that is silent.
  const asked = async (limit: number) => {
    await wait(lat())
    const began = now
    while (!up) {
      const left = Math.min(limit, mute ? Infinity : 20 * SEC) - (now - began)
      if (left <= 0) { if (limit <= now - began) throw new Error('timed out'); return false }
      await new Promise<void>(done => { awaited.push(done); if (left < Infinity) at(left, done) })
    }
    return true
  }

  // Claude Code: the agents, the session's own loop, and the module's hooks.
  const agents: Agent[] = []
  let sid = 'S1', files = new RealMap<string, string>(), limitTill = -1, load = 0, dead = loaded(), hooks: Hook[] = [], sizes: { size: number }[] = [], loadedAt = 0
  const watches = new RealSet<{ kill: (code: number | null) => void }>()
  const stood = new RealMap<string, number>() // name → since when it works or rests, for the page's judge
  let starts = 0 // till when the process started again takes no command
  // waits: a command waits for the turn to end, and goes with the process it was typed in.
  const waits = (a: Act) => {
    const wait = main.busy || main.queue.length > 0 || now < starts, run = main.run
    if (wait) at(SEC, () => { if (main.run === run) void perform(a) })
    return wait
  }
  const longs = new RealMap<string, number>() // name → the length of its next command, when told
  const main = { queue: [] as { text: string; in?: () => void }[], unread: [] as string[], doing: [] as string[], busy: false, stopped: false, run: 0 }
  const limited = () => now < limitTill
  const resets = () => { const d = clockOf(START + limitTill + skew + 5 * HOUR), h = Number(d.slice(0, 2)); return `${h % 12 || 12}:${d.slice(3)}${h < 12 ? 'am' : 'pm'}` }
  const atWork = (a: Agent): boolean => a.status === 'running' || a.status === 'pending' || agents.some(x => x.parentId === a.id && atWork(x))
  const ownerName = (a: Agent) => a.parentId !== undefined ? agents.find(x => x.id === a.parentId)!.name : a.type === 'Explore' ? SELF : a.name
  const under = (name: string) => agents.filter(a => a.parentId === undefined && a.name === name)

  const dispatch = async (event: string, e: any, core: (e: any) => any): Promise<any> => {
    const mine = hooks.filter(h => h.event === event && (h.tool === undefined || h.tool === e.tool)), $ = dead.gone ? undefined : api, me = dead
    const run = async (i: number, e: any): Promise<any> => {
      if (i === mine.length) return core(e)
      let passed: Promise<any> | undefined, done = false
      const next = (e2: any) => passed ??= run(i + 1, e2)
      try {
        return await Promise.race([mine[i].fn($, e, next), me.over.then(() => done ? undefined : passed ?? next(e))]) // a hook gone with its module holds nothing up
      } catch (err) {
        if (mine[i].rescue !== undefined) return mine[i].rescue!($, e, next)
        say(`hook ${event} threw ${err}`)
        return passed ?? next(e) // the engine skips a hook that throws
      } finally {
        done = true
      }
    }
    return run(0, e)
  }
  const stepped = async (agentId?: string) => {
    for (const h of hooks.filter(h => h.event === 'turn.step')) for await (const _ of h.fn(api, { agentId }, async function* () {})) void _
  }

  // given: a text the mod handed over, to an agent or to the session.
  const given = (text: string) => { for (const [, n] of text.matchAll(/ e(\d+)\./g)) { const e = byN.get(n); if (e !== undefined) e.given = Math.min(e.given, now) } }

  // read: a model has read this text as name. One event for one name is read once, and in the order it was said.
  const lastRead = new RealMap<string, number>()
  // spill: what was handed over and not read as its conversation ended is its successor's, to find in the room.
  const spill = (text: string, name: string) => { for (const [, n] of text.matchAll(/ e(\d+)\./g)) { const e = byN.get(n); for (const x of e?.to ?? []) if (x === name || name === SELF) e!.left.add(x) } }
  // again: a module gone before it could tell the daemon leaves the event to the next to say again: no one knew it had.
  const again = (e: Event) => loadedAt > e.given && loadedAt - Math.max(e.given, upSince) < MIN
  function read(name: string, by: string, text: string) {
    for (const [, n] of text.matchAll(/ e(\d+)\./g)) {
      const e = byN.get(n)
      if (e === undefined) continue
      if (name === SELF) e.told = true
      if (!e.to.includes(name) || (name === SELF && e.all)) continue // one to all the session's own name leaves to its agents
      if (e.read.has(name)) {
        if (again(e)) continue
        fault('twice', `${name} read e${n} again, first ${((now - e.read.get(name)!) / MIN).toFixed(1)} min ago`)
        continue
      }
      e.read.set(name, now)
      e.by.set(name, by)
      const last = lastRead.get(by) ?? 0
      if (e.pos < last && e.told !== true) fault('order', `${name} read e${n} after a later one`)
      lastRead.set(by, Math.max(last, e.pos))
    }
  }

  function start(name: string, type: string, prompt: string, steps: number, by: { parentId?: string; mod?: boolean } = {}): Agent {
    const a: Agent = { id: `g${agents.length + 1}`, name, type, status: 'running', seen: !by.mod, parentId: by.parentId, inbox: [prompt], unread: [], steps, tokens: 0, run: 0, listed: true, dead: false, born: now, r: random(life.seed * 31 + [...`${name}/${agents.filter(x => x.name === name).length}`].reduce((h, c) => (h * 131 + c.charCodeAt(0)) >>> 0, 7)) }
    a.tokens = 60_000 + a.r.int(40_000)
    agents.push(a)
    moved(ownerName(a))
    files.set(`${sid}/subagents/agent-${a.id}.meta.json`, JSON.stringify({ description: name, agentType: type }))
    say(`${name} starts as ${a.id}${by.mod ? ' by the mod' : ''}`)
    void turn(a, ++a.run)
    return a
  }
  function wake(a: Agent, seen: boolean) {
    a.status = 'running'
    moved(ownerName(a))
    a.listed = true
    a.seen = seen
    a.steps = 1 + a.r.int(4)
    void turn(a, ++a.run)
  }
  // turn: an agent's loop: it reads what came, calls tools short and long, and ends.
  async function turn(a: Agent, run: number) {
    const mine = () => a.run === run && a.status === 'running'
    for (;;) {
      a.unread.push(...a.inbox.splice(0))
      if (a.seen) await stepped(a.id)
      await wait(2 * SEC + a.r.int(20 * SEC))
      if (!mine()) return
      if (limited() || a.fall) {
        const why = limited() ? `${said429(resets())} (error type rate_limit, HTTP 429, request id req_1)` : 'Connection error.'
        a.fall = false
        return ended(a, 'failed', why)
      }
      v.turns++
      if (a.parentId === undefined) for (const t of a.unread) read(a.name, a.id, t)
      a.unread = []
      a.tokens += 3_000 + a.r.int(6_000)
      if (--a.steps <= 0 && a.inbox.length === 0) break
      const what = a.r.next(), tool = what < 0.3 ? a.r.pick(TOOLS) : 'Bash'
      if (a.seen && a.parentId === undefined) {
        const denied = (await dispatch('tool.call', { tool, agentId: a.id, command: 'go test ./...' }, () => ({ result: {} }))).deny !== undefined
        judgeRights(a, tool, denied)
        if (!mine()) return
      }
      if (what > 0.95 && a.parentId === undefined) start('look around', 'Explore', 'find it', 1 + a.r.int(3), { parentId: a.id })
      const long = longs.get(a.name)
      longs.delete(a.name)
      await wait(long ?? (what > 0.85 ? (1 + a.r.int(9)) * MIN : a.r.int(30 * SEC))) // ten minutes is the longest a command holds its agent
      if (!mine()) return
    }
    ended(a, 'completed', a.r.chance(0.6) ? 'готово' : 'сделал всё, что просили, отчёт в комнате и ещё пара слов')
  }
  function ended(a: Agent, status: string, words: string) {
    a.status = status
    moved(ownerName(a))
    a.run++
    say(`${a.name} ${a.id} ${status}: ${words.slice(0, 60)}`)
    if (a.seen) void dispatch('turn.complete', { agentId: a.id, reason: status === 'completed' ? 'answer' : 'error' }, () => ({ text: words }))
    const run = a.run
    at((5 + a.r.int(60)) * MIN, () => { if (a.run === run && a.status !== 'running') { a.listed = false; a.dead ||= a.status === 'killed' } })
    if (a.parentId !== undefined) return
    const text = status === 'completed' && a.r.chance(0.5)
      ? `<agent-message from="${a.id}">\n[Subagent hand-back]\nThe report follows:\n${words}\n</agent-message>`
      : `<task-notification>\n<task-id>${a.id}</task-id>\n<status>${status}</status>\n<summary>Agent "${a.name}" ${status}: ${words}</summary>${status === 'completed' ? `<result>${words}</result>` : ''}\n</task-notification>`
    at(a.r.int(200), () => { void enter(text) })
  }
  function deliver(to: string, text: string, seen: boolean): boolean {
    const a = agents.find(x => x.id === to)
    if (a === undefined) return false
    if (a.dead) return r.chance(0.5) // a send that lands nowhere, and mostly says so no more than a queued one
    a.inbox.push(text)
    if (!atWork(a) || a.status !== 'running') {
      if (a.listed) wake(a, seen)
      else at(r.int(2 * SEC), () => { if (a.status !== 'running' && !a.dead) wake(a, seen) })
    }
    return true
  }

  // enter: a prompt that is not the mod's own goes through its hook and into the session's queue.
  async function enter(text: string) {
    const got = await dispatch('prompt.submit', { text }, e => { main.queue.push({ text: e.text }); at(0, () => void pump()); return { text: e.text } })
    if (got?.drop === undefined && /<status>killed</.test(text)) fault('stop', `the session was told of a stop the mod made: ${/Agent "(\w+)"/.exec(text)?.[1]}`)
    if (got?.drop !== undefined) say(`dropped: ${got.drop}`)
  }
  async function pump() {
    if (main.busy || main.queue.length === 0) return
    main.busy = true
    moved(SELF)
    const run = ++main.run, mine = () => main.run === run
    let failed = false
    for (;;) {
      for (const p of main.queue.splice(0)) { main.unread.push(p.text); p.in?.() }
      await stepped()
      await wait(3 * SEC + r.int(20 * SEC))
      if (!mine()) return
      if (limited()) { failed = true; v.wasted++; break }
      v.turns++
      const texts = main.unread.splice(0)
      for (const t of texts) read(SELF, 'main', t)
      for (main.doing = texts; texts.length > 0; texts.shift()) { await act(texts[0]); if (!mine()) return }
      const long = longs.get(SELF) ?? 0
      longs.delete(SELF)
      if (long > 0) await wait(long)
      if (!mine()) return
      if (main.queue.length === 0) break
    }
    // Claude Code goes on by itself with a turn the limit cut, once it is over («set to continue automatically»).
    if (failed) at(limitTill - now + r.int(MIN), () => { if (!main.busy && main.unread.length > 0 && !main.stopped) { main.queue.push({ text: 'continue' }); void pump() } })
    if (failed) await dispatch('classic.StopFailure', { hook_event_name: 'StopFailure', error: 'rate_limit', last_assistant_message: said429(resets()) }, e => e)
    void dispatch('turn.complete', { reason: failed ? 'error' : 'answer' }, () => ({ text: '' }))
    main.busy = false
    moved(SELF)
    at(0, () => void pump())
  }
  const spawn = async (name: string, prompt: string, steps: number) => {
    await dispatch('tool.call', { tool: 'Agent', description: name, prompt, subagent_type: `crew-agent-${ROLES[Number(name.slice(1)) % 3]}` }, async e => {
      await wait(lat())
      const s = await dispatch('agent.spawn', { description: name, prompt: e.prompt, subagentType: e.subagent_type }, e2 => ({ agentId: start(name, e2.subagentType, e2.prompt, steps).id }))
      return { result: { agentId: s.agentId } }
    })
  }
  const send = (to: string, message: string) => dispatch('tool.call', { tool: 'SendMessage', to, message }, async e => { await wait(lat()); return { result: { success: deliver(e.to, e.message, true) } } })
  // act: the orchestrator does what its rules say of a prompt it has read.
  async function act(text: string) {
    const whose = /^Crew for (.+): hand them/m.exec(text)?.[1].split(', ')
    for (const name of whose ?? []) {
      const lines = text.split('\n').filter(l => [...l.matchAll(/ e(\d+)\./g)].some(([, n]) => byN.get(n)?.to.includes(name)))
      const a = under(name).filter(x => x.listed && ['running', 'waiting', 'pending'].includes(x.status)).at(-1)
      if (a !== undefined) await send(a.id, `events:\n${lines.join('\n')}`)
      else await spawn(name, `Read your journal; then these events:\n${lines.join('\n')}`, 2 + r.int(4))
    }
    const put = /^put (\w+) to work for (\d+)/.exec(text)
    if (put !== null && known.has(put[1])) {
      const a = under(put[1]).filter(x => x.listed && !x.dead).at(-1)
      if (a !== undefined && r.chance(0.7)) await send(a.id, 'your next task')
      else await spawn(put[1], 'your task', Number(put[2]))
    }
    // One that fell is taken up again by its id: at once after a lost connection, once the limit is over after that. The
    // orchestrator takes up all it read of, and those the mod names.
    const fell = /<task-id>(\w+)<\/task-id>\n<status>failed/.exec(text)?.[1]
    for (const id of new RealSet([...fell === undefined ? [] : [fell], ...[...text.matchAll(/\((g\d+)\)/g)].map(m => m[1])])) {
      const a = agents.find(x => x.id === id)
      if (a?.status === 'failed' && !a.dead) await send(id, 'go on where you stopped')
    }
  }

  // The mod's $: what a hooks module calls of the engine. A module unloaded gets no more answers.
  const mod = () => {
    const me = dead
    const op = <A extends unknown[], T>(f: (...a: A) => T | Promise<T>) => async (...a: A): Promise<T> => {
      ops++
      if (me.gone) return new Promise<T>(() => {})
      const got = await f(...a)
      ops++
      return me.gone ? new Promise<T>(() => {}) : got
    }
    const count = (verb: string) => { v.runs[verb] = (v.runs[verb] ?? 0) + 1 }
    return {
      clock: {
        now: () => Promise.resolve(wall()),
        after: (ms: number, fn: () => void) => { ops++; const f = at(ms, () => { ops++; if (!me.gone) fn() }); return { cancel: () => { f.fn = undefined } } },
        sleep: (ms: number) => { ops++; return new Promise<void>((done, no) => { at(ms, () => { ops++; if (me.gone) no(new Error('unloaded')); else done() }) }) },
      },
      env: { get: op((k: string) => k === 'HOME' ? '/home' : undefined) },
      ui: { status: () => {}, toast: () => {}, notify: op(() => ({})) },
      command: { register: op(() => {}) },
      config: { list: op(() => [{ key: 'model', options: ['default', 'opus'] }]) },
      tool: {
        list: op(() => TOOLS.map(name => ({ name, description: name }))),
        call: op(async (e: any) => {
          await wait(lat())
          if (e.tool === 'TaskStop') {
            const a = agents.find(x => x.id === e.task_id)
            if (a === undefined || !atWork(a)) return { isError: true }
            say(`mod stops ${a.name} ${a.id}`)
            if (!log0.some(ev => ev.urgent && ev.to.includes(a.name) && (!ev.read.has(a.name) || again(ev)))) fault('stop', `${a.name} was stopped with nothing urgent said to it`)
            ended(a, 'killed', 'stopped')
            return { result: {} }
          }
          v.toAgents += e.message.length
          v.sends++
          given(e.message)
          say(`mod → ${e.to}: ${e.message.split('\n').slice(1).join(' ⏎ ').slice(0, 200)}`)
          return { result: { success: deliver(e.to, e.message, false) } }
        }),
      },
      agent: {
        list: op(() => agents.filter(a => a.listed).map(a => ({ id: a.id, description: a.name, type: a.type, status: a.status, ...(a.parentId === undefined ? {} : { parentId: a.parentId }), tokenCount: a.tokens }))),
        spawn: op(async (e: any) => { await wait(lat()); given(e.prompt); v.toAgents += e.prompt.length; return { agentId: start(e.description, e.subagentType, e.prompt, 2 + r.int(4), { mod: true }).id } }),
        register: op((e: any) => ({ agent: `crew:${e.name}` })),
      },
      prompt: {
        submit: (e: { text: string }) => {
          ops++
          if (me.gone) return new Promise(() => {})
          if (main.stopped) return Promise.resolve({ drop: 'stopped' })
          say(`mod → session: ${e.text.replace(/\n/g, ' ⏎ ').slice(0, 240)}`)
          v.toMain += e.text.length
          given(e.text)
          return new Promise(done => { main.queue.push({ text: e.text, in: () => { ops++; if (!me.gone) done({ text: e.text }) } }); at(0, () => void pump()) })
        },
      },
      session: {
        id: op(() => sid), root: op(() => '/w'),
        usage: op(() => ({ startedAt: START, context: { tokens: 100_000, window: 1_000_000 }, rateLimits: [{ kind: 'five_hour', percentUsed: limited() ? 100 : 40, resetsAt: iso(START + skew + (limited() ? limitTill : now + 2 * HOUR)) }] })),
        compact: op(async () => { if (main.busy) throw new Error('a turn runs'); return {} }),
      },
      fs: {
        exists: op(() => true),
        read: op((p: string) => {
          const f = files.get(p.replace(/^.*\/projects\/-w\//, ''))
          if (f !== undefined) return f
          const role = /crew-agent-(\w+)\.md$/.exec(p)?.[1]
          if (role !== undefined && p.startsWith('/home')) return `---\nname: crew-agent-${role}\ndescription: ${role}\nautoCompactWindow: 300000\n---\nYou are a ${role}.`
          throw new Error(`ENOENT ${p}`)
        }),
        write: op((p: string, text: string) => { files.set(p.replace(/^.*\/projects\/-w\//, ''), text) }),
        list: op(() => agents.filter(a => files.has(`${sid}/subagents/agent-${a.id}.meta.json`)).map(a => ({ name: `agent-${a.id}.meta.json`, mtimeMs: a.born }))),
      },
      process: {
        run: async (argv: string[], o: { timeoutMs?: number } = {}) => {
          ops++
          if (me.gone) return new Promise<never>(() => {})
          count(argv[1])
          const out = await crew(argv.slice(1), o.timeoutMs ?? 30 * SEC).finally(() => { ops++ })
          return me.gone ? new Promise<never>(() => {}) : { exitCode: out === undefined ? 1 : 0, stdout: out ?? '', stderr: '' }
        },
        spawn: ({ argv, env }: { argv: string[]; env?: Record<string, string> }) => {
          ops++
          count(argv[1])
          if (env?.CREW_ACKS !== '1') fault('watch', 'a watch started without acknowledgements')
          return watch(argv[3].split(','), me)
        },
      },
    }
  }
  let api: any

  async function crew([verb, ...args]: string[], limit: number): Promise<string | undefined> {
    if (verb === 'context') {
      await wait(lat())
      return String(agents.find(a => args[0].includes(`agent-${a.id}.`))?.tokens ?? 0)
    }
    if (!await asked(limit)) return undefined
    switch (verb) {
      case 'heard':
        for (let i = 0; i < args.length; i += 2) {
          const k = known.get(args[i]), to = Number(args[i + 1])
          if (k === undefined) continue
          say(`heard ${args[i]} ${log0.filter(e => e.to.includes(args[i]) && e.pos > k.heard && e.pos <= to).map(e => `e${e.n}`).join(' ')}`)
          for (const e of log0) if (e.to.includes(args[i]) && e.pos > k.heard && e.pos <= to && e.at >= k.since && !holds(e, args[i])) fault('heard', `${args[i]} was said to have heard e${e.n}, which nobody gave it`)
          k.heard = Math.max(k.heard, Math.min(to, pos))
        }
        return ''
      case 'busy': shown.set(args[0], { until: args[1] === '--off' ? 0 : now + 10 * MIN }); say(`busy ${args.slice(0, 3).join(' ')}`); return ''
      case 'person': {
        if (args[0] === undefined) return JSON.stringify({ name: HUMAN_NAME, gender: 'he' })
        const p = known.get(args[0]), role = /^role=(.+)/.exec(args[1] ?? '')?.[1]
        if (role !== undefined && p !== undefined && p.role === undefined) { p.role = role; p.roleAt = now }
        return JSON.stringify({ gender: 'he', role: p?.role })
      }
      case 'agents': return JSON.stringify({ off: Object.fromEntries([...off].map(([k, s]) => [k, [...s]])) })
      case 'rights': return '{}'
      case 'harness': return '{}'
      case 'rooms': return ''
    }
    throw new Error(`crew ${verb}: the model does not know it`)
  }
  // holds: name's reader has the event, read or before it, or left with its conversation; or the session has it to hand over.
  const holds = (e: Event, name: string) => e.read.has(name) || e.left.has(name) || e.told || [...main.unread, ...main.queue.map(q => q.text)].some(t => t.includes(` e${e.n}.`)) ||
    agents.some(a => a.name === name && [...a.inbox, ...a.unread].some(t => t.includes(` e${e.n}.`))) || (e.all && name === SELF)

  // watch: `crew watch`: a line an event, after its position; what is not heard comes again on every new connection.
  function watch(names: string[], me: { gone: boolean }) {
    const chunks: { stream: string; text: string }[] = [], mine = new RealSet<Conn>()
    let wakeUp: (() => void) | undefined, over: { code: number | null } | undefined, resolve!: (r: { code: number | null }) => void
    const result = new Promise<{ code: number | null }>(done => { resolve = done })
    const put = (stream: string, text: string) => {
      const send = () => { if (over !== undefined) return; chunks.push({ stream, text }); ops++; wakeUp?.() }
      const late = Math.max(lagTill - now, 0) + 1 + r.int(20)
      if (stream === 'stdout' && text.length > 20 && r.chance(0.1)) { // a line comes in two halves
        const cut = 1 + r.int(text.length - 1), rest = text.slice(cut)
        text = text.slice(0, cut)
        order(late, send)
        order(late + r.int(300), () => { if (over === undefined) { chunks.push({ stream, text: rest }); ops++; wakeUp?.() } })
      } else order(late, send)
    }
    let last = 0
    const order = (ms: number, fn: () => void) => { last = Math.max(last, now + ms); at(last - now, fn) } // a pipe keeps its order
    const end = (code: number | null) => {
      if (over !== undefined) return
      over = { code }
      for (const c of mine) conns.delete(c)
      watches.delete(proc)
      ops++
      wakeUp?.()
      if (!me.gone) resolve(over)
    }
    let left = names.length
    const connect = async (name: string, pause: number) => {
      await wait(20 + r.int(100))
      if (over !== undefined) return
      if (!up && !mute) { at(pause, () => { void connect(name, Math.min(pause * 2, 30 * SEC)) }); return }
      if (!up) { awaited.push(() => { void connect(name, SEC) }); return }
      const refuse = () => {
        put('stderr', `crew: ${names.length > 1 ? `${name}: ` : ''}${name} left Crew\n`)
        if (--left === 0) order(40, () => end(0))
      }
      if (!known.has(name)) return refuse()
      const c: Conn = {
        name,
        push: e => put('stdout', `${names.length > 1 ? `${name}\t` : ''}${e.pos}\t${e.line}\n`),
        closed: why => { conns.delete(c); mine.delete(c); if (why === 'left') refuse(); else at(SEC, () => { void connect(name, 2 * SEC) }) },
      }
      conns.add(c)
      mine.add(c)
      for (const e of untold(name)) c.push(e)
    }
    const proc = { kill: end }
    watches.add(proc)
    for (const n of names) void connect(n, SEC)
    return {
      result,
      async *[Symbol.asyncIterator]() {
        for (;;) {
          while (chunks.length > 0) yield chunks.shift()!
          if (me.gone) return
          if (over !== undefined) return
          await new Promise<void>(done => { wakeUp = done })
          wakeUp = undefined
        }
      },
    }
  }

  // plug loads the module afresh, as a start of the session and /reload-plugins do.
  function plug() {
    dead.gone = true
    dead.end()
    dead = loaded()
    for (const w of [...watches]) w.kill(null)
    hooks = []
    sizes = []
    loadedAt = now
    load++
    api = mod()
    globalThis.Map = class extends RealMap { constructor(...a: any[]) { super(...a); if (sizes.length < 60) sizes.push(this) } } as any
    globalThis.Set = class extends RealSet { constructor(...a: any[]) { super(...a); if (sizes.length < 60) sizes.push(this) } } as any
    register((event: string, a: any, b?: any) => {
      const h: Hook = { event, tool: typeof a === 'function' ? undefined : a.tool ?? a.command, fn: typeof a === 'function' ? a : b }
      hooks.push(h)
      return { catch: (f: any) => { h.rescue = f } }
    })
    globalThis.Map = RealMap
    globalThis.Set = RealSet
  }
  const joinTool = (name: string) => dispatch('tool.call', { tool: 'mcp__crew__join', name }, async () => {
    if (!await asked(30 * SEC).catch(() => false)) return { isError: true }
    if (!known.has(name)) known.set(name, { heard: pos, since: now, roleAt: now })
    return { result: {} }
  })

  // The rights judge: once a role, a switch, the module and the daemon have stood for a minute, a tool switched off is
  // refused to the role and to nobody else.
  function judgeRights(a: Agent, tool: string, denied: boolean) {
    const p = known.get(a.name), role = p?.role
    if (role === undefined || !up || Math.min(now - upSince, now - p!.roleAt, now - (offAt.get(role) ?? -Infinity), now - loadedAt, now - a.born) < MIN) return
    const want = off.get(role)?.has(tool) ?? false
    if (want !== denied) fault('rights', `${a.name}, a ${role}, ${denied ? 'was refused' : 'was let run'} ${tool}, which is ${want ? 'off' : 'on'} for it`)
  }

  // The page's judge: what stood for two minutes, since a moment the daemon could be told of it, is what the page shows.
    const moved = (name: string) => { stood.set(name, up ? now : Infinity) }
  function judgePage() {
    for (const name of known.keys()) {
      const work = name === SELF ? main.busy || agents.some(a => a.parentId === undefined && a.type === 'Explore' && atWork(a)) : under(name).some(atWork)
      if (name === SELF && agents.some(a => a.parentId === undefined && a.type !== 'Explore' && !known.has(a.name) && atWork(a))) { moved(SELF); continue } // one whose name left Crew: the session's or nobody's
      const since = Math.max(stood.get(name) ?? 0, upSince, loadedAt, known.get(name)!.since)
      if (now - since < 2 * MIN || !up || limited() || lagTill > now) continue
      const on = (shown.get(name)?.until ?? 0) > now
      if (on !== work && !judged.has(name + work)) { judged.add(name + work); fault('page', `${name} ${work ? 'works' : 'rests'} for ${((now - since) / MIN).toFixed(0)} min and the page shows it ${on ? 'at work' : 'at rest'}`) }
    }
    if (now < end + 2 * HOUR) at(30 * SEC, judgePage)
  }
  const judged = new RealSet<string>()

  const end = life.hours * HOUR
  async function perform(a: Act) {
    if (a.do !== 'say') say(`-- ${a.do} ${a.who ?? ''} ${a.ms === undefined ? '' : `${(a.ms / MIN).toFixed(1)} min`}`)
    switch (a.do) {
      case 'say': return post(a.who!, a.to!, a.say!, a.on === true)
      case 'assign': main.stopped = false; return void enter(`put ${a.who} to work for ${a.n}`)
      case 'human': main.stopped = false; return void enter('how is it going?')
      case 'second': return void (known.has(a.who!) && !limited() && !main.stopped && spawn(a.who!, 'your task', a.n ?? 3))
      case 'esc': main.stopped = true; main.run++; main.busy = false
        for (const t of main.doing.splice(0)) spill(t, SELF) // the person cut it as it was handing these over
        return void dispatch('turn.complete', { reason: 'aborted' }, () => ({ text: '' }))
      case 'down': case 'mute': if (!up) return; mute = a.do === 'mute'; setUp(false); return void at(a.ms!, () => { setUp(true); mute = false })
      case 'watchdie': { const w = [...watches]; return w[r.int(w.length)]?.kill(1) }
      case 'lag': lagTill = now + a.ms!; return
      case 'reload': if (waits(a)) return
        plug(); return void at(200, () => { void dispatch('session.start', { source: 'reload' }, () => ({})) })
      case 'compact': return void (main.busy || dispatch('session.compact', {}, () => ({})))
      case 'clear': if (waits(a)) return
        // Cut by the limit, and now gone from the conversation, the notices of the agents that fell on it too.
        for (const t of main.unread.splice(0)) spill(t, SELF)
        for (const x of agents) if (x.status === 'failed') for (const t of [...x.inbox, ...x.unread]) spill(t, x.name)
        return void dispatch('session.load', {}, () => { sid = `S${1 + Number(sid.slice(1))}`; return { id: sid } })
      case 'resume': // the process ends, its agents with it, and is started again on the same conversation
        main.run++
        main.busy = false
        main.queue = []
        for (const x of agents) for (const t of [...x.inbox.splice(0), ...x.unread.splice(0)]) spill(t, x.name)
        // The files of one started before a /clear are in the folder of the session before: it shows at work till its mark runs out.
        for (const x of agents) if ((atWork(x) || now - (stood.get(ownerName(x)) ?? 0) < MIN) && !files.has(`${sid}/subagents/agent-${x.id}.meta.json`)) stood.set(ownerName(x), now + 10 * MIN)
        for (const x of agents) { x.run++; if (atWork(x)) x.status = 'killed'; x.listed = false; x.dead = true }
        plug()
        starts = now + 6 * SEC
        return void at(5 * SEC, () => { void dispatch('session.start', { source: 'resume' }, () => ({})) })
      case 'join': return void joinTool(a.who!)
      case 'leave': return void dispatch('tool.call', { tool: 'mcp__crew__leave', names: [a.who!] }, async () => {
        if (!await asked(30 * SEC).catch(() => false)) return { isError: true }
        for (const e of log0) if (!e.read.has(a.who!)) e.left.add(a.who!)
        known.delete(a.who!)
        for (const c of [...conns]) if (c.name === a.who) c.closed('left')
        return { result: {} }
      })
      case 'sleep': case 'clock': skew += a.ms!; if (a.do === 'sleep') for (const c of [...conns]) c.closed('down'); return
      case 'role': { const p = known.get(a.who!); if (p !== undefined) { p.role = a.role; p.roleAt = now } return }
      case 'off': { const s = off.get(a.role!) ?? new RealSet(); off.set(a.role!, s); offAt.set(a.role!, now); if (a.on) s.delete(a.tool!); else s.add(a.tool!); return }
      case 'limit': limitTill = Math.max(limitTill, now + a.ms!); return
      case 'helper': return void start('look around', 'Explore', 'find it', a.n ?? 2, a.who === SELF ? {} : { parentId: under(a.who!).filter(atWork).at(-1)?.id })
      case 'long': longs.set(a.who!, a.ms!); return
      case 'fall': { const x = under(a.who!).filter(atWork).at(-1); if (x !== undefined) x.fall = true; return }
    }
    throw new Error(`no such act: ${a.do}`)
  }

  globalThis.Date = class extends RealDate { constructor(...a: any[]) { if (a.length === 0) super(wall()); else super(...(a as [number])) } static now() { return wall() } } as any
  globalThis.setTimeout = ((fn: () => void, ms: number) => { const me = dead; at(ms, () => { ops++; if (!me.gone) fn() }); return 0 }) as any
  // settle runs what the last event set going, until the module asks the engine for nothing more.
  const settle = async () => { for (let quiet = 0; quiet < 40;) { const was = ops; await null; quiet = ops === was ? quiet + 1 : 0 } }
  try {
    plug()
    void dispatch('session.start', { source: 'startup' }, () => ({}))
    at(SEC, () => { void (async () => { for (const n of [SELF, ...Array.from({ length: life.names }, (_, i) => `a${i + 1}`)]) await joinTool(n) })() })
    for (const a of life.acts) if (5 * SEC + a.at < end) at(5 * SEC + a.at, () => { void perform(a) })
    at(MIN, judgePage)
    // The day over, all is well again and nothing more is said: what is still unread in two hours is lost.
    at(end, () => { say('-- the day is over'); setUp(true); lagTill = 0; if (main.stopped) { main.stopped = false; void enter('how is it going?') } })
    while (due.length > 0 && due[0].at <= end + 2 * HOUR) {
      const f = due.shift()!
      now = f.at
      f.fn?.()
      await settle()
    }
    for (const e of log0) for (const n of e.to) {
      if (e.read.has(n) || e.left.has(n) || !known.has(n) || known.get(n)!.since > e.at || (n === SELF && e.all)) continue
      const a = under(n).find(x => [...x.unread, ...x.inbox].some(t => t.includes(` e${e.n}.`)))
      fault('lost', `${n} never read e${e.n}${a === undefined ? '' : `, given to ${a.id}, ${a.status}`}${known.get(n)!.heard >= e.pos ? ', told heard' : ''}`)
    }
    const big = sizes.filter(s => s.size > 3 * (life.names + 1) + agents.length + 20)
    if (big.length > 0) fault('grows', `the module keeps ${big.map(s => s.size).join(', ')} for ${life.names} names and ${agents.length} agents ever`)
    if (watches.size > life.names + 1) fault('grows', `${watches.size} watches for ${life.names} names`)
  } finally {
    dead.gone = true
    globalThis.Date = RealDate
    globalThis.setTimeout = realTimeout
    globalThis.Map = RealMap
    globalThis.Set = RealSet
  }
  return v
}

// shorten cuts a failed life down to the acts that still fail it the same way.
export async function shorten(life: Life, register: (on: any) => void, kind: string): Promise<Life> {
  const fails = async (acts: Act[]) => (await live({ ...life, acts }, register)).faults.some(f => f.startsWith(kind + ':'))
  let acts = life.acts
  for (let size = Math.ceil(acts.length / 2), was = Infinity; size > 1 || acts.length < was; size = Math.max(1, Math.floor(size / 2))) {
    if (size === 1) was = acts.length
    for (let i = 0; i < acts.length;) {
      const less = [...acts.slice(0, i), ...acts.slice(i + size)]
      if (await fails(less)) acts = less
      else i += size
    }
  }
  return { ...life, acts }
}
