// node --test mods/beholder/index.test.mjs
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { mkdtempSync, mkdirSync, writeFileSync, readFileSync, existsSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { split, frame, message, front, roleText, saved, apply } from './index.mjs'

test('a line for one of several names goes to that name; for one name, to it', () => {
  assert.deepEqual(split('eva\t10:01 [r] kim → eva: hi', ['eva', 'tim']), ['eva', '10:01 [r] kim → eva: hi'])
  assert.deepEqual(split('10:01 [r] kim: a\ttab', ['eva']), ['eva', '10:01 [r] kim: a\ttab'])
  assert.deepEqual(split('bob\tx', ['eva', 'tim']), ['eva', 'bob\tx'])
})

test('events framed for the joining agent or the subagent under the name', () => {
  assert.equal(frame(['a', 'b'], 'eva', true), 'Crew → eva (answer with send; nothing to do: one word):\na\nb')
  assert.equal(frame(['a'], 'eva', false), 'Crew for eva:\na')
})

test('a message is a frozen user message of the plugin', () => {
  const m = message('hi')
  assert.equal(m.role, 'user')
  assert.deepEqual(m.content, [{ type: 'text', text: 'hi' }])
  assert.equal(m.source.plugin, 'crew')
  assert.ok(Object.isFrozen(m) && m.id)
})

test('frontmatter skills, as a list or inline, and the body', () => {
  assert.deepEqual(front('---\nname: a\nskills:\n  - crew\n  - "x"\n---\nbody\n'), { skills: ['crew', 'x'], body: 'body' })
  assert.deepEqual(front('---\nskills: [a, b]\n---\nb'), { skills: ['a', 'b'], body: 'b' })
  assert.deepEqual(front('no front'), { skills: [], body: 'no front' })
})

test("a role's rules: its file from an installed plugin, then the skills it preloads", () => {
  const cfg = mkdtempSync(join(tmpdir(), 'crew-mod-'))
  const plug = join(cfg, 'cache', 'ctx')
  mkdirSync(join(plug, 'agents'), { recursive: true })
  mkdirSync(join(cfg, 'plugins'), { recursive: true })
  mkdirSync(join(cfg, 'skills', 'crew'), { recursive: true })
  writeFileSync(join(cfg, 'plugins', 'installed_plugins.json'), JSON.stringify({ plugins: { 'ctx@m': [{ installPath: plug }] } }))
  writeFileSync(join(plug, 'agents', 'crew-agent-tester.md'), '---\nname: crew-agent-tester\nskills:\n  - crew\n---\nТестер.')
  writeFileSync(join(cfg, 'skills', 'crew', 'SKILL.md'), '---\nname: crew\n---\nCrew rules.')
  const t = roleText('tester', cfg)
  assert.match(t, /Your role in Crew, tester/)
  assert.match(t, /Тестер\./)
  assert.match(t, /Skill crew:\n\nCrew rules\./)
  assert.equal(roleText('nobody', cfg), null)
  writeFileSync(join(plug, 'agents', 'crew-agent-tester.md'), '---\nskills: [crew, ctx:stand]\n---\nТестер.')
  assert.match(roleText('tester', cfg), /Skill stand, a part of your rules, is not installed here: you work without it\. Say so/)
})

test("Crew's own agent: its file in Crew's folder, its skills, then the files the plugins add to it", () => {
  const cfg = mkdtempSync(join(tmpdir(), 'crew-mod-'))
  const own = join(cfg, 'crew', '.claude', 'agents')
  mkdirSync(own, { recursive: true })
  mkdirSync(join(cfg, 'skills', 'crew'), { recursive: true })
  writeFileSync(join(own, 'crew-agent-default.md'), '---\nname: crew-agent-default\nskills:\n  - crew\n---\nOne task, one room.')
  writeFileSync(join(cfg, 'skills', 'crew', 'SKILL.md'), 'Crew rules.')
  writeFileSync(join(cfg, 'track.md'), '---\nname: track\n---\nWalk the track.')
  const t = roleText('default', cfg, own, [join(cfg, 'track.md'), join(cfg, 'gone.md')])
  assert.match(t, /^Your role in Crew, default .*\n\nOne task, one room\./s)
  assert.match(t, /Skill crew:\n\nCrew rules\./)
  assert.match(t, /Rules a Crew plugin adds to your role \(.*track\.md\):\n\nWalk the track\.$/s)
  assert.doesNotMatch(t, /gone\.md/) // a file that is not there adds nothing
  assert.equal(roleText('default', cfg, join(cfg, 'nowhere')), null)
  assert.match(roleText('default'), /^Your role in Crew, default /) // Crew's own file, found from where the mod sits
})

test('the names a session joined are kept and come back', () => {
  const p = join(mkdtempSync(join(tmpdir(), 'crew-mod-')), 'st', 'crew.json')
  const s = saved(p)
  s.add('s1', 'orchestrator')
  s.add('s1', 'eva')
  s.add('s1', 'eva')
  assert.deepEqual(saved(p).of('s1'), ['orchestrator', 'eva'])
  assert.deepEqual(saved(p).of('s2'), [])
  s.add('s2', 'tim')
  s.drop(['eva', 'tim'])
  assert.deepEqual(saved(p).of('s1'), ['orchestrator'])
  assert.deepEqual(saved(p).of('s2'), [])
  const few = saved(join(mkdtempSync(join(tmpdir(), 'crew-mod-')), 'roles.json'), 2) // at most two ids: the oldest goes
  for (const id of ['a', 'b', 'c']) few.add(id, 'tester')
  assert.deepEqual([few.of('a'), few.of('b'), few.of('c')], [[], ['tester'], ['tester']])
})

// apply against a stand-in Beholder and a stand-in crew: a join listens, an
// event goes to the joining agent or wakes the resting subagent under the
// name, a subagent's first step starts with its role, a leave lets go.
test('events reach the owner or the subagent under the name; roles come first; a leave lets go', async t => {
  const tmp = mkdtempSync(join(tmpdir(), 'crew-mod-'))
  const bin = join(tmp, 'crew')
  writeFileSync(bin, `#!/bin/sh
case "$1" in
  watch) sleep 0.3; printf 'boss\\t09:00 [r] kim → boss: hi\\neva\\t09:01 [r] kim → eva: go\\n'; exec sleep 5 ;;
  person) case "$2" in tim) echo '{}' ;; pam) echo '{"role":"analyst"}' ;; *) echo '{"role":"tester"}' ;; esac ;;
  rules) echo "${tmp}/track.md" ;;
  busy) echo "$@" >> "${tmp}/busy" ;;
esac
`, { mode: 0o755 })
  const plug = join(tmp, 'claude', 'ctx')
  mkdirSync(join(plug, 'agents'), { recursive: true })
  mkdirSync(join(tmp, 'claude', 'plugins'), { recursive: true })
  writeFileSync(join(tmp, 'claude', 'plugins', 'installed_plugins.json'), JSON.stringify({ plugins: { 'ctx@m': [{ installPath: plug }] } }))
  writeFileSync(join(plug, 'agents', 'crew-agent-tester.md'), 'Тестер.')
  mkdirSync(join(tmp, 'own'))
  writeFileSync(join(tmp, 'own', 'crew-agent-default.md'), 'Одна задача.')
  writeFileSync(join(tmp, 'track.md'), 'Иди по треку.')
  const env = { DSH_HOME: process.env.DSH_HOME, CLAUDE_CONFIG_DIR: process.env.CLAUDE_CONFIG_DIR }
  process.env.DSH_HOME = join(tmp, 'dsh')
  process.env.CLAUDE_CONFIG_DIR = join(tmp, 'claude')
  t.after(() => Object.assign(process.env, env))

  const hooks = {}, steered = [], prompted = []
  const live = new Map()
  const children = [{ kind: 'child', id: 'c1', label: 'eva', mode: 'continuable', activity: 'inactive' }, { kind: 'child', id: 'c2', label: 'tim', mode: 'continuable', activity: 'inactive' }, { kind: 'child', id: 'c3', label: 'pam', mode: 'continuable', activity: 'inactive' }]
  let dispose
  const ctx = {
    on: (ev, fn) => { hooks[ev] = fn },
    effect: fn => { dispose = fn() },
    logger: { warn() {} },
    get: s => s === 'agents' ? { get: id => live.get(id) }
      : s === 'subagents' ? { listChildren: async () => children, prompt: async r => { prompted.push(r); return { messageId: 'm' } } }
      : undefined,
  }
  apply(ctx, { crewBin: bin, ownAgents: join(tmp, 'own') })
  t.after(() => dispose())
  const boss = { id: 'boss', steer: m => steered.push(m.content[0].text) }
  const post = exec => hooks['tools/post-execute'](exec, { isError: false }, async () => ({ kind: 'accept' }))
  await post({ name: 'mcp__crew__join', arguments: { name: 'boss' }, agent: boss })
  const joined = await post({ name: 'mcp__crew__join', arguments: { name: 'eva' }, agent: boss }) // the orchestrator joins its subagent's name
  assert.equal(joined.additionalContexts[0].content[0].text, 'The crew mod delivers events for boss, eva into this session as they come: do not run crew watch or a wait loop for Crew.')

  for (let i = 0; i < 1000 && prompted.length === 0; i++) await new Promise(r => setTimeout(r, 20))
  assert.deepEqual(steered, ['Crew for boss:\n09:00 [r] kim → boss: hi'])
  assert.equal(prompted[0].childSessionId, 'c1')
  assert.equal(prompted[0].parentSessionId, 'boss')
  assert.equal(prompted[0].content[0].text, 'Crew → eva (answer with send; nothing to do: one word):\n09:01 [r] kim → eva: go')

  const eva = { id: 'c1', session: { header: { parentSession: 'boss' } } }
  live.set('c1', eva)
  const step = () => hooks['agent/pre-step']({ agent: eva }, async () => ({ kind: 'enter', messages: [message('task')] }))
  const first = await step()
  assert.match(first.messages[0].content[0].text, /^Your role in Crew, tester .*\n\nТестер\.$/s)
  assert.equal(first.messages[1].content[0].text, 'task')
  assert.equal((await step()).messages.length, 1) // once

  // A subagent with no role of a plugin's is Crew's own agent: its file from Crew's folder, then what the plugins add to it.
  await post({ name: 'mcp__crew__join', arguments: { name: 'tim' }, agent: boss })
  const tim = { id: 'c2', session: { header: { parentSession: 'boss' } } }
  live.set('c2', tim)
  const own = await hooks['agent/pre-step']({ agent: tim }, async () => ({ kind: 'enter', messages: [message('task')] }))
  assert.match(own.messages[0].content[0].text, /^Your role in Crew, default .*\n\nОдна задача\.\n\n---\n\nRules a Crew plugin adds to your role \(.*track\.md\):\n\nИди по треку\.$/s)
  assert.deepEqual(JSON.parse(readFileSync(join(tmp, 'dsh', 'storages', 'crew-roles.json'), 'utf8')), { c1: ['tester'], c2: ['default'] })

  // One of a role whose plugin is not here starts without its rules, and is told so.
  await post({ name: 'mcp__crew__join', arguments: { name: 'pam' }, agent: boss })
  const pam = { id: 'c3', session: { header: { parentSession: 'boss' } } }
  live.set('c3', pam)
  const bare = await hooks['agent/pre-step']({ agent: pam }, async () => ({ kind: 'enter', messages: [message('task')] }))
  assert.match(bare.messages[0].content[0].text, /^Your role in Crew is analyst, and no file of its rules is installed here: /)
  for (let i = 0; i < 1000 && !wrote(join(tmp, 'busy')); i++) await new Promise(r => setTimeout(r, 20))
  assert.match(readFileSync(join(tmp, 'busy'), 'utf8'), /^busy eva --for 10m$/m)

  hooks['agent/status']({ agent: eva, status: 'idle' }) // however its turn ended
  hooks['agent/disposed']({ agent: tim }) // its session closed mid-turn
  const off = () => (readFileSync(join(tmp, 'busy'), 'utf8').match(/^busy \w+ --off$/gm) ?? []).sort()
  for (let i = 0; i < 1000 && off().length < 2; i++) await new Promise(r => setTimeout(r, 20))
  assert.deepEqual(off(), ['busy eva --off', 'busy tim --off'])

  await post({ name: 'mcp__crew__leave', arguments: {} })
  assert.deepEqual(JSON.parse(readFileSync(join(tmp, 'dsh', 'storages', 'crew.json'), 'utf8')), {})
})

// harness: apply against a stand-in Beholder, with crew's stand-in at bin.
function harness(t, bin, subagents = {}, { live = {}, kept } = {}) {
  const home = process.env.DSH_HOME
  process.env.DSH_HOME = mkdtempSync(join(tmpdir(), 'crew-mod-'))
  if (kept) saved(join(process.env.DSH_HOME, 'storages', 'crew.json')).add(...kept)
  t.after(() => { if (home === undefined) delete process.env.DSH_HOME; else process.env.DSH_HOME = home })
  const hooks = {}, steered = [], logged = []
  let dispose
  apply({
    on: (ev, fn) => { hooks[ev] = fn },
    effect: fn => { dispose = fn() },
    logger: { warn: l => logged.push(l) },
    get: s => ({ subagents, agents: { get: id => live[id] } })[s],
  }, { crewBin: bin })
  t.after(() => dispose())
  const boss = { id: 'boss', steer: m => steered.push(m.content[0].text) }
  const join_ = (name, agent = boss) => hooks['tools/post-execute']({ name: 'mcp__crew__join', arguments: { name }, agent }, { isError: false }, async () => ({ kind: 'accept' }))
  const step = async (agent = boss) => (await hooks['agent/pre-step']({ agent }, async () => ({ kind: 'enter', messages: [] }))).messages.map(m => m.content[0].text) // what the next step starts with
  return { join: join_, step, steered, logged, hooks, boss, dispose: () => dispose() }
}

// talker: a stand-in crew that notes every command it is given but the watches', their names and session alone, and
// says each of lines from a watch.
function talker(...lines) {
  const tmp = mkdtempSync(join(tmpdir(), 'crew-mod-')), bin = join(tmp, 'crew')
  writeFileSync(join(tmp, 'lines'), lines.map(l => l + '\n').join(''))
  writeFileSync(bin, `#!/bin/sh
echo "$*" >> "${tmp}/ran"
case "$1" in watch) cat "${tmp}/lines"; exec sleep 5 ;; person) echo '{}' ;; esac
`, { mode: 0o755 })
  return { bin, ran: () => existsSync(join(tmp, 'ran')) ? readFileSync(join(tmp, 'ran'), 'utf8').trim().split('\n') : [] }
}
const watches = c => c.ran().filter(l => l.startsWith('watch'))

// until: ok() within twenty seconds of real time, the timers under test being mocked: a busy machine takes more than two to start a process.
// wrote: a whole line stands in the file: the shell makes the file first, and echo writes in it a moment later.
const wrote = f => existsSync(f) && readFileSync(f, 'utf8').endsWith('\n')
async function until(ok) {
  for (const end = Date.now() + 20000; !ok() && Date.now() < end;) await new Promise(r => setImmediate(r))
  assert.ok(ok())
}

test('a watch that was killed, or never started, is started again; one the mod ended is not', async t => {
  t.mock.timers.enable({ apis: ['setTimeout'] })
  const tmp = mkdtempSync(join(tmpdir(), 'crew-mod-')), bin = join(tmp, 'crew')
  const runs = () => existsSync(join(tmp, 'runs')) ? readFileSync(join(tmp, 'runs'), 'utf8').length : 0
  const h = harness(t, bin)
  await h.join('boss')
  await until(() => h.logged.some(l => l.includes('ENOENT'))) // no crew here yet: said, not thrown
  writeFileSync(bin, `#!/bin/sh
[ "$1" = watch ] || exit 0
printf x >> "${tmp}/runs"
[ "$(wc -c < "${tmp}/runs")" -gt 1 ] && exec sleep 5
kill -9 $$
`, { mode: 0o755 })
  await until(() => { t.mock.timers.tick(5_000); return runs() === 1 })
  await until(() => { t.mock.timers.tick(5_000); return runs() === 2 }) // killed: no exit code
  h.dispose()
  const quiet = Date.now() + 300
  await until(() => { t.mock.timers.tick(5_000); return Date.now() > quiet })
  assert.equal(runs(), 2)
})

test('a name another session took is let go, not asked for every five seconds', async t => {
  t.mock.timers.enable({ apis: ['setTimeout'] })
  const tmp = mkdtempSync(join(tmpdir(), 'crew-mod-')), bin = join(tmp, 'crew')
  writeFileSync(bin, `#!/bin/sh
[ "$1" = watch ] || exit 0
printf x >> "${tmp}/runs"
echo 'crew: boss is taken by another session on this device' >&2
exit 1
`, { mode: 0o755 })
  const h = harness(t, bin)
  await h.join('boss')
  await until(() => h.logged.some(l => l.includes('taken')))
  const quiet = Date.now() + 500
  await until(() => { t.mock.timers.tick(5_000); return Date.now() > quiet })
  assert.equal(readFileSync(join(tmp, 'runs'), 'utf8'), 'x')
  // The agent, told at its join that events come here, is told they no longer do: once, and with no wake of its own.
  assert.deepEqual(await h.step(), ['Crew: boss is taken by another session on this device: its events no longer come here. If it is yours, join as boss again.'])
  assert.deepEqual([await h.step(), h.steered], [[], []])
})

test('names come back with their session after a restart, and go as it leaves them or closes', async t => {
  const c = talker(), h = harness(t, c.bin, {}, { kept: ['boss', 'boss'] }), at = ` --session ${process.pid}`
  const leave = (names, isError = false) => h.hooks['tools/post-execute']({ name: 'mcp__crew__leave', arguments: { names }, agent: h.boss }, { isError }, async () => ({ kind: 'accept' }))
  h.hooks['agent/created']({ agent: { id: 'other' } })
  h.hooks['agent/created']({ agent: h.boss })
  await until(() => watches(c).length === 1)
  await h.join('eva')
  await until(() => watches(c).length === 2)
  await leave(['boss'], true) // refused: nobody left
  await leave('eva') // a list of one, as a model may send it, and crew takes it
  await until(() => watches(c).length === 3)
  await h.join('tim')
  await until(() => watches(c).length === 4)
  assert.deepEqual(watches(c), ['watch --for boss' + at, 'watch --for boss,eva' + at, 'watch --for boss' + at, 'watch --for boss,tim' + at])
  assert.deepEqual(saved(join(process.env.DSH_HOME, 'storages', 'crew.json')).of('boss'), ['boss', 'tim'])
  h.hooks['agent/disposed']({ agent: h.boss })
  await h.join('eva', { id: 'other' })
  await until(() => watches(c).length === 5)
  assert.equal(watches(c)[4], 'watch --for eva' + at)
})

test('a subagent at work hears at its next step; one that ended for good, its owner', async t => {
  const c = talker('boss\t3\t09:00 [r] kim → boss: hi', 'eva\t4\t09:01 [r] kim → eva: go', 'tim\t5\t09:02 [r] kim → tim: go')
  const heard = [], prompted = []
  const h = harness(t, c.bin, {
    listChildren: async () => [{ kind: 'child', id: 'c1', label: 'eva', mode: 'one-shot' }, { kind: 'child', id: 'c2', label: 'tim', mode: 'one-shot' }],
    prompt: async r => { prompted.push(r) },
  }, { live: { c1: { id: 'c1', steer: m => heard.push(m.content[0].text) } } })
  h.hooks['tools/post-execute']({ name: 'mcp__crew__join', arguments: { name: 'ann' }, agent: h.boss }, { isError: true }, async () => ({ kind: 'accept' })) // refused: not joined
  for (const n of ['boss', 'eva', 'tim']) await h.join(n)
  await until(() => h.steered.length > 1 && heard.length > 0)
  assert.deepEqual([h.steered, heard, prompted], [['Crew for boss:\n09:00 [r] kim → boss: hi', 'Crew for tim:\n09:02 [r] kim → tim: go'], ['Crew → eva (answer with send; nothing to do: one word):\n09:01 [r] kim → eva: go'], []])
  assert.ok(watches(c).every(w => !w.includes('ann')))
})

test('the agent that joined gets no role of a subagent, and is at work till it idles', async t => {
  const c = talker(), h = harness(t, c.bin, { listChildren: async () => [] })
  await h.join('boss')
  assert.deepEqual(await h.step(), [])
  const stop = await h.hooks['agent/pre-step']({ agent: h.boss }, async () => ({ kind: 'stop' }))
  assert.deepEqual(stop, { kind: 'stop' })
  await until(() => c.ran().includes('busy boss --for 10m'))
  h.hooks['agent/status']({ agent: h.boss, status: 'running' })
  await new Promise(r => setTimeout(r, 100))
  assert.ok(!c.ran().includes('busy boss --off'))
  h.hooks['agent/status']({ agent: h.boss, status: 'idle' })
  h.hooks['agent/status']({ agent: h.boss, status: 'idle' })
  await until(() => c.ran().includes('busy boss --off'))
  await new Promise(r => setTimeout(r, 100))
  assert.deepEqual(c.ran().filter(l => !l.startsWith('watch')), ['busy boss --for 10m', 'busy boss --off'])
})

test('a name joined by a second session of the app is its own from then on, and the first is told', async t => {
  const tmp = mkdtempSync(join(tmpdir(), 'crew-mod-')), bin = join(tmp, 'crew')
  writeFileSync(bin, `#!/bin/sh
[ "$1" = busy ] && echo "$@" >> "${tmp}/busy"
[ "$1" = watch ] && [ -e "${tmp}/second" ] && { printf '7\\t09:01 [r] kim → boss: go\\n'; exec sleep 5; }
`, { mode: 0o755 })
  const h = harness(t, bin), got = [], second = { id: 'second', steer: m => got.push(m.content[0].text) }
  await h.join('boss')
  writeFileSync(join(tmp, 'second'), '')
  await h.join('boss', second)
  await until(() => got.length > 0)
  assert.deepEqual([got, h.steered], [['Crew for boss:\n09:01 [r] kim → boss: go'], []])
  assert.deepEqual(await h.step(), ['Crew: another session of this app joined as boss: you are not boss any more, its events no longer come here. Carry on without that name.'])
  assert.deepEqual(await h.step(second), [])
  await until(() => wrote(join(tmp, 'busy')))
  assert.equal(readFileSync(join(tmp, 'busy'), 'utf8'), 'busy boss --for 10m\n') // the second's alone
  const kept = saved(join(process.env.DSH_HOME, 'storages', 'crew.json')) // and after a restart it is still one session's
  assert.deepEqual([kept.of('boss'), kept.of('second')], [[], ['boss']])
})

test('a watch that keeps failing is told its agents at their next step', async t => {
  t.mock.timers.enable({ apis: ['setTimeout'] })
  const tmp = mkdtempSync(join(tmpdir(), 'crew-mod-')), bin = join(tmp, 'crew')
  const runs = () => existsSync(join(tmp, 'runs')) ? readFileSync(join(tmp, 'runs'), 'utf8').length : 0
  writeFileSync(bin, `#!/bin/sh
[ "$1" = watch ] || exit 0
printf x >> "${tmp}/runs"
echo 'crew: unknown command "watch"' >&2
exit 1
`, { mode: 0o755 })
  const h = harness(t, bin)
  await h.join('boss')
  await until(() => runs() === 1)
  assert.deepEqual(await h.step(), []) // a blip is nobody's trouble
  await until(() => { t.mock.timers.tick(5_000); return runs() === 4 })
  assert.deepEqual(await h.step(), ['Crew: events do not come to this session (unknown command "watch"): read your rooms yourself, and tell your human.'])
})

test('names that cannot be written are said at the join, and what was saved stays whole', async t => {
  const bin = join(mkdtempSync(join(tmpdir(), 'crew-mod-')), 'crew')
  const h = harness(t, bin), dir = join(process.env.DSH_HOME, 'storages')
  assert.doesNotMatch((await h.join('boss')).additionalContexts[0].content[0].text, /not saved/)
  mkdirSync(join(dir, 'crew.json.tmp')) // stands for a disk that takes no more
  assert.match((await h.join('eva')).additionalContexts[0].content[0].text, /The name was not saved \(.*\): after a restart of the app join again\.$/)
  assert.deepEqual(saved(join(dir, 'crew.json')).of('boss'), ['boss'])
})

test('events a subagent could not take go to its owner', async t => {
  const bin = join(mkdtempSync(join(tmpdir(), 'crew-mod-')), 'crew')
  writeFileSync(bin, `#!/bin/sh
[ "$1" = watch ] && [ "$3" = boss,eva ] && { printf 'eva\t09:01 [r] kim → eva: go\n'; exec sleep 5; }
`, { mode: 0o755 })
  const h = harness(t, bin, {
    listChildren: async () => [{ kind: 'child', id: 'c1', label: 'eva', mode: 'continuable', activity: 'inactive' }],
    prompt: async () => { throw new Error('its model is gone') },
  })
  await h.join('boss')
  await h.join('eva')
  await until(() => h.steered.length > 0)
  assert.deepEqual(h.steered, ['Crew for eva:\n09:01 [r] kim → eva: go'])
})

test('events whose positions start over come to an agent that heard later ones: an older copy of ~/.crew was put back', async t => {
  const tmp = mkdtempSync(join(tmpdir(), 'crew-mod-')), bin = join(tmp, 'crew')
  writeFileSync(bin, `#!/bin/sh
[ "$1" = watch ] && { printf '20\\t09:00 [r] kim → boss: before\\n8\\t09:01 [r] kim → boss: after\\n9\\t09:02 [r] kim → boss: and that\\n'; exec sleep 5; }
`, { mode: 0o755 })
  const h = harness(t, bin)
  await h.join('boss')
  await until(() => h.steered.length > 0)
  assert.deepEqual(h.steered, ['Crew for boss:\n09:00 [r] kim → boss: before\n09:01 [r] kim → boss: after\n09:02 [r] kim → boss: and that'])
})

test('an event is told handled once its agent has it; a watch started again on a join brings the rest, nothing twice', async t => {
  const tmp = mkdtempSync(join(tmpdir(), 'crew-mod-')), bin = join(tmp, 'crew')
  const heard = () => existsSync(join(tmp, 'heard')) ? readFileSync(join(tmp, 'heard'), 'utf8') : ''
  writeFileSync(bin, `#!/bin/sh
case "$1 $3" in
  "watch boss") printf "$CREW_ACKS"'5\t09:00 [r] kim → boss: one\n'; exec sleep 5 ;;
  "watch boss,eva") printf 'boss\t15\t09:00 [r] kim → boss: one\nboss\t16\t09:01 [r] kim → boss: two\nboss\t0\t09:01 [r] crew: free\n'; exec sleep 5 ;;
  heard*) echo "$2 $3" >> "${tmp}/heard" ;;
esac
`, { mode: 0o755 })
  const h = harness(t, bin)
  await h.join('boss')
  await until(() => heard() === 'boss 15\n')
  await h.join('eva')
  await until(() => heard() === 'boss 15\nboss 16\n')
  assert.deepEqual(h.steered, ['Crew for boss:\n09:00 [r] kim → boss: one', 'Crew for boss:\n09:01 [r] kim → boss: two\n09:01 [r] crew: free'])
})

test('what is not handled yet, given again by a watch whose daemon started anew, comes once', async t => {
  const tmp = mkdtempSync(join(tmpdir(), 'crew-mod-')), bin = join(tmp, 'crew')
  writeFileSync(bin, `#!/bin/sh
two() { printf '20\\t09:00 [r] kim → boss: one\\n21\\t09:01 [r] kim → boss: two\\n'; }
[ "$1" = watch ] && { two; sleep 0.6; two; printf '22\\t09:02 [r] kim → boss: three\\n'; exec sleep 5; }
`, { mode: 0o755 })
  const h = harness(t, bin)
  await h.join('boss')
  await until(() => h.steered.length > 1)
  assert.deepEqual(h.steered, ['Crew for boss:\n09:00 [r] kim → boss: one\n09:01 [r] kim → boss: two', 'Crew for boss:\n09:02 [r] kim → boss: three'])
})

test('what its agent has is told handled again, till the daemon hears it', async t => {
  const tmp = mkdtempSync(join(tmpdir(), 'crew-mod-')), bin = join(tmp, 'crew'), wait = globalThis.setTimeout
  t.after(() => { globalThis.setTimeout = wait })
  globalThis.setTimeout = (f, ms, ...a) => wait(f, ms === 5_000 ? 50 : ms, ...a)
  writeFileSync(bin, `#!/bin/sh
case "$1" in
  watch) printf '5\\t09:00 [r] kim → boss: one\\n'; exec sleep 5 ;;
  heard) echo "$2 $3" >> "${tmp}/heard"; [ $(wc -l < "${tmp}/heard") -gt 2 ] ;;
esac
`, { mode: 0o755 })
  const h = harness(t, bin), heard = () => existsSync(join(tmp, 'heard')) ? readFileSync(join(tmp, 'heard'), 'utf8') : ''
  await h.join('boss')
  await until(() => heard() === 'boss 5\nboss 5\nboss 5\n')
  await new Promise(resolve => wait(resolve, 200))
  assert.equal(heard(), 'boss 5\nboss 5\nboss 5\n')
})
