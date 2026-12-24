import type { AgentInfo, On } from 'claude-code'
import { expect, mock, test as kit } from 'claude-code/testing'

import { age, agentSpec, brief, compactOf, CUT, forSubagent, frame, humanLine, mayRun, speaks, split, tight, urgent } from './register'

// test gives a test 25 s, not the kit's 5: one that is done ends at once, and a
// machine at other work takes its time.
const test = (name: string, ...rest: any[]) => kit(name, ...(rest.length > 1 ? rest : [{ timeoutMs: 25_000 }, ...rest]) as [any, any])

// spawnWatch stands for `crew watch --for a,b`: each name's lines as perName
// yields them, after the name and a tab when there are several.
type Chunk = { stream: 'stdout' | 'stderr'; text: string }
function spawnWatch(perName: (name: string) => AsyncGenerator<Chunk, void>, spawned?: string[][]) {
  return async function* (_$: unknown, e: { argv: readonly string[] }) {
    spawned?.push([...e.argv])
    const names = e.argv[3].split(',')
    const queue: Chunk[] = []
    let wake: (() => void) | undefined, left = names.length
    for (const n of names) {
      void (async () => {
        for await (const c of perName(n)) {
          queue.push(names.length > 1 && c.stream === 'stdout' ? { ...c, text: c.text.replace(/^(?=.)/gm, `${n}\t`) } : c)
          wake?.()
        }
        left--
        wake?.()
      })()
    }
    while (left > 0 || queue.length > 0) {
      if (queue.length === 0) {
        await new Promise<void>(resolve => { wake = resolve })
        wake = undefined
      }
      while (queue.length > 0) yield queue.shift() as Chunk
    }
    return { value: { code: 0, signal: null } }
  }
}

// until polls check till it holds (returns other than false, throws nothing),
// for at most ms, then fails with its last word: a test waits on what must
// come, not a fixed guess. What must not come still needs time to pass.
async function until(check: () => unknown, ms = 10_000) {
  const end = Date.now() + ms
  for (;;) {
    try {
      if (check() !== false) return
      if (Date.now() > end) throw new Error(`still false after ${ms} ms`)
    } catch (err) {
      if (Date.now() > end) throw err
    }
    await new Promise(resolve => setTimeout(resolve, 10))
  }
}

// open is the rest of a watch: `crew watch` runs as long as its session does.
// One that ends with 0 takes its names off, and the mod says no more of them:
// a watch that ended by a timer failed its test on a machine slower than it.
const open = () => new Promise<void>(() => {})

// quick answers the mod's $.clock.after, its gathering of events and batching
// of names, in a tenth of the time asked: the windows keep their order, and a
// test waits a tenth as long. Not mock.clock: its advance waits out every
// open stream, and a watch stays open.
function quick(on: On) {
  on('clock.after', async (_$, e) => {
    await new Promise(resolve => setTimeout(resolve, e.ms / 10))
    return { value: undefined }
  })
}

test('split keeps the unfinished line for the next chunk', () => {
  expect(split('08:01 [r] a: one\n08:02 [r] b: tw')).toEqual([['08:01 [r] a: one'], '08:02 [r] b: tw'])
  expect(split('o\n\n')).toEqual([['o'], ''])
})

test('a prompt says who the events are from', () => {
  const text = frame(['08:01 [main4] app-1c → me: built'])
  expect(text.startsWith('Crew:')).toBe(true)
  expect(text.endsWith('\n08:01 [main4] app-1c → me: built')).toBe(true)
})

test('joining starts the watch and every printed event becomes a prompt', async ($, on) => {
  quick(on)
  const submitted: string[] = []
  on('tool.call', { tool: 'mcp__crew__join' }, () => ({ result: { content: [{ type: 'text', text: 'Joined as w-1.' }] } }))
  on('process.spawn', async function* (_$, e) {
    expect(e.argv).toEqual(['crew', 'watch', '--for', 'w-1'])
    yield { stream: 'stdout', text: '08:01 [r1] rasa → w-1: hi\n08:01 [r1] bot → w-1: ' }
    yield { stream: 'stdout', text: 'ping\n' }
    return { value: { code: 0, signal: null } }
  })
  on('prompt.submit', ($, e) => {
    submitted.push(e.text)
    return { text: e.text }
  })
  const ran = await $.tool.call({ tool: 'mcp__crew__join', name: 'w-1' })
  expect(ran.context?.at(-1)).toContain('do not start a Monitor')
  await until(() => expect(submitted).toEqual([frame(['08:01 [r1] rasa → w-1: hi', '08:01 [r1] bot → w-1: ping'], [], undefined, 'w-1')]))
})

test('events the engine refuses, the session being stopped, wait for the next prompt that enters', async ($, on) => {
  quick(on)
  let stopped = true
  const entered: string[] = [], refused: string[] = [], status: (string | undefined)[] = []
  on('tool.call', { tool: 'mcp__crew__join' }, () => ({ result: { content: [{ type: 'text', text: 'Joined.' }] } }))
  on('process.spawn', spawnWatch(async function* () {
    yield { stream: 'stdout', text: '09:00 [ops] rasa → boss: what now?\n' }
    await open()
  }))
  on('ui.status', (_$, e) => { status.push(e.text); return { value: undefined } })
  on('prompt.submit', (_$, e) => {
    if (e.text === 'go on') stopped = false // the person's own
    if (stopped) { refused.push(e.text); return { drop: 'the session was stopped and nobody has sent input since' } }
    entered.push(e.text)
    return { text: e.text }
  })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'boss' })
  await until(() => expect(refused.length).toBe(1))
  expect(status.at(-1)).toContain('Crew events wait')
  await $.prompt.submit({ text: 'go on' })
  await until(() => expect(entered).toEqual(['go on', refused[0]]))
  expect(entered[1]).toContain('what now?')
  expect(status.at(-1)).toBeUndefined()
  await $.prompt.submit({ text: 'and then' })
  expect(entered).toEqual(['go on', refused[0], 'and then']) // told once
})

test('an event is told handled once its reader has it, and a watch started again tells it to nobody twice', async ($, on) => {
  quick(on)
  let stopped = true, hand: (() => void) | undefined, runs = 0
  const entered: string[] = [], sent: string[] = [], heard: string[][] = [], envs: unknown[] = []
  on('clock.sleep', async (_$, e) => {
    await new Promise(resolve => setTimeout(resolve, e.ms / 100))
    return { value: undefined }
  })
  on('tool.call', { tool: 'mcp__crew__join' }, () => ({ result: { content: [{ type: 'text', text: 'Joined.' }] } }))
  on('tool.call', { tool: 'SendMessage' }, async (_$, e) => {
    await new Promise<void>(resolve => { hand = resolve })
    sent.push(String((e as { message?: unknown }).message))
    return { result: { content: [{ type: 'text', text: 'sent' }] } }
  })
  on('agent.list', () => ({ value: [{ id: 'ag1', description: 'sub-1', type: 'crew-agent-task', status: 'idle' }] }))
  on('process.run', (_$, e) => {
    if (e.argv[1] === 'heard') heard.push(e.argv.slice(2))
    return { value: { exitCode: 0, stdout: '', stderr: '' } }
  })
  on('process.spawn', async function* (_$, e) {
    envs.push(e.env)
    if (++runs === 1) {
      yield { stream: 'stdout', text: 'sub-1\t7\t09:00 [t-1] rasa → sub-1: fix it\nboss\t9\t09:01 [ops] rasa → boss: and you\n' }
      await new Promise(resolve => setTimeout(resolve, 100))
      return { value: { code: 1, signal: null } } // killed: the next starts from what is told handled
    }
    yield { stream: 'stdout', text: 'boss\t9\t09:01 [ops] rasa → boss: and you\nboss\t0\t09:02 [ops] crew: stand is free\nsub-1\t12\t09:02 [t-1] rasa → sub-1: and that\n' }
    await open()
    return { value: { code: 0, signal: null } }
  })
  on('prompt.submit', (_$, e) => {
    if (e.text === 'go on') stopped = false
    if (stopped) return { drop: 'the session was stopped' }
    entered.push(e.text)
    return { text: e.text }
  })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'boss' })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'sub-1' })
  await until(() => hand !== undefined)
  expect(heard).toEqual([]) // on the mod's hands
  hand?.()
  hand = undefined
  await until(() => expect(heard).toEqual([['sub-1', '7']])) // boss's waits: the session is stopped
  await until(() => hand !== undefined)
  hand?.()
  await until(() => expect(heard).toEqual([['sub-1', '7'], ['sub-1', '12']]))
  await $.prompt.submit({ text: 'go on' })
  await until(() => expect(heard.at(-1)).toEqual(['boss', '9']))
  expect(sent.map(t => t.split('\n').slice(1))).toEqual([['09:00 [t-1] rasa: fix it'], ['09:02 [t-1] rasa: and that']])
  expect(entered.join('\n').match(/and you/g)).toHaveLength(1)
  expect(entered.join('\n')).toContain('stand is free') // a notice has no position: told, and nothing to tell of it
  expect(envs).toEqual([{ CREW_ACKS: '1' }, { CREW_ACKS: '1' }])
})

test('a subagent reads its events in the order they were said, whichever name of the session got the later one first', async ($, on) => {
  quick(on)
  const sent: Record<string, string[]> = {}
  on('tool.call', { tool: 'mcp__crew__join' }, () => ({ result: { content: [{ type: 'text', text: 'Joined.' }] } }))
  on('tool.call', { tool: 'SendMessage' }, (_$, e) => {
    const { to, message } = e as unknown as { to: string; message: string }
    sent[to] = message.split('\n').slice(1)
    return { result: { content: [{ type: 'text', text: 'sent' }] } }
  })
  on('agent.list', () => ({ value: ['ann', 'bob'].map(n => ({ id: `ag-${n}`, description: n, type: 'crew-agent-task', status: 'idle' })) }))
  on('process.run', () => ({ value: { exitCode: 0, stdout: '', stderr: '' } }))
  on('process.spawn', async function* () {
    yield { stream: 'stdout', text: 'ann\t9\t09:01 [r] rasa → all: stop\nbob\t8\t09:00 [r] rasa → bob: go\nbob\t0\t09:00 [r] crew: stand is free\nbob\t9\t09:01 [r] rasa → all: stop\n' }
    await open()
    return { value: { code: 0, signal: null } }
  })
  on('prompt.submit', (_$, e) => ({ text: e.text }))
  for (const name of ['boss', 'ann', 'bob']) await $.tool.call({ tool: 'mcp__crew__join', name })
  await until(() => expect(sent).toEqual({ 'ag-ann': ['09:01 [r] rasa → all: stop'], 'ag-bob': ['09:00 [r] rasa: go', '09:00 [r] crew: stand is free', '09:01 [r] rasa → all: stop'] })) // a notice, of no position, where it came
})

test('events whose positions start over come to a session that heard later ones: an older copy of ~/.crew was put back', async ($, on) => {
  quick(on)
  const entered: string[] = [], heard: string[][] = []
  on('tool.call', { tool: 'mcp__crew__join' }, () => ({ result: { content: [{ type: 'text', text: 'Joined.' }] } }))
  on('process.run', (_$, e) => {
    if (e.argv[1] === 'heard') heard.push(e.argv.slice(2))
    return { value: { exitCode: 0, stdout: '', stderr: '' } }
  })
  on('process.spawn', async function* () {
    yield { stream: 'stdout', text: '20\t09:00 [r] rasa → boss: before\n' }
    await until(() => heard.length === 1)
    yield { stream: 'stdout', text: '8\t09:01 [r] rasa → boss: after\n9\t09:02 [r] rasa → boss: and that\n' }
    await until(() => heard.length === 2)
    return { value: { code: 0, signal: null } }
  })
  on('prompt.submit', (_$, e) => { entered.push(e.text); return { text: e.text } })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'boss' })
  await until(() => expect(heard).toEqual([['boss', '20'], ['boss', '9']]))
  expect(entered.join('\n')).toContain('rasa: after')
})

test('a module reloaded with no session start listens again at its first tool call, once', async ($, on) => {
  quick(on)
  const spawned: string[][] = []
  const files: Record<string, string> = { '/cfg/projects/-w-proj/s1/crew.json': JSON.stringify({ self: 'boss', names: ['sub-1', 'boss'] }) }
  on('tool.call', { tool: 'Read' }, () => ({ result: { content: [{ type: 'text', text: 'ok' }] } }))
  on('env.get', (_$, e) => ({ value: e.name === 'CLAUDE_CONFIG_DIR' ? '/cfg' : undefined }))
  on('session.root', () => ({ value: '/w/proj' }))
  on('session.id', () => ({ value: 's1' }))
  on('fs.read', (_$, e) => {
    if (files[e.path] === undefined) throw new Error('no such file')
    return { value: files[e.path] }
  })
  on('process.spawn', spawnWatch(async function* () {
    await open()
  }, spawned))
  await $.tool.call({ tool: 'Read', file_path: '/x' })
  await $.tool.call({ tool: 'Read', file_path: '/y' })
  await until(() => expect(spawned).toEqual([['crew', 'watch', '--for', 'sub-1,boss']]))
})

test('a module reloaded with no session start listens again at the first prompt too', async ($, on) => {
  quick(on)
  const spawned: string[][] = []
  on('env.get', (_$, e) => ({ value: e.name === 'CLAUDE_CONFIG_DIR' ? '/cfg' : undefined }))
  on('session.root', () => ({ value: '/w/proj' }))
  on('session.id', () => ({ value: 's1' }))
  on('fs.read', (_$, e) => {
    if (e.path !== '/cfg/projects/-w-proj/s1/crew.json') throw new Error('no such file')
    return { value: JSON.stringify({ self: 'boss', names: ['boss'] }) }
  })
  on('process.spawn', spawnWatch(async function* () {
    await open()
  }, spawned))
  on('prompt.submit', (_$, e) => ({ text: e.text }))
  await $.prompt.submit({ text: 'how is it going?' })
  await until(() => expect(spawned).toEqual([['crew', 'watch', '--for', 'boss']]))
})

test('/resume in place listens as the names of the conversation taken up, and no more as the ones of that left', async ($, on) => {
  quick(on)
  const spawned: string[][] = [], entered: string[] = []
  const files: Record<string, string> = { '/cfg/projects/-w-proj/s2/crew.json': JSON.stringify({ self: 'eva', names: ['eva'] }) }
  let id = 's1', left = () => {}
  const over = new Promise<void>(resolve => { left = resolve })
  on('tool.call', { tool: 'mcp__crew__join' }, () => ({ result: { content: [{ type: 'text', text: 'Joined.' }] } }))
  on('env.get', (_$, e) => ({ value: e.name === 'CLAUDE_CONFIG_DIR' ? '/cfg' : undefined }))
  on('session.root', () => ({ value: '/w/proj' }))
  on('session.id', () => ({ value: id }))
  on('fs.read', (_$, e) => {
    if (files[e.path] === undefined) throw new Error('no such file')
    return { value: files[e.path] }
  })
  on('fs.write', (_$, e) => { files[e.path] = e.text; return { value: undefined } })
  on('process.run', () => ({ value: { exitCode: 0, stdout: '', stderr: '' } }))
  on('process.spawn', spawnWatch(async function* (name) {
    if (name === 'boss') await over
    yield { stream: 'stdout', text: `7\t09:00 [r] rasa → ${name}: go\n` }
    await open()
  }, spawned))
  on('prompt.submit', (_$, e) => { entered.push(e.text); return { text: e.text } })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'boss' })
  await until(() => expect(files['/cfg/projects/-w-proj/s1/crew.json']).toBe(JSON.stringify({ self: 'boss', names: ['boss'] })))
  await until(() => expect(spawned).toHaveLength(1))
  id = 's2' // the kit answers no session.load: the prompt after it sees the same
  await $.prompt.submit({ text: 'where were we' })
  await until(() => expect(spawned).toEqual([['crew', 'watch', '--for', 'boss'], ['crew', 'watch', '--for', 'eva']]))
  left() // what comes for the one left waits for its own session
  await until(() => expect(entered.join('\n')).toContain('rasa: go'))
  await new Promise(resolve => setTimeout(resolve, 200))
  expect(entered.join('\n')).not.toContain('boss')
  expect(files['/cfg/projects/-w-proj/s2/crew.json']).toBe(JSON.stringify({ self: 'eva', names: ['eva'] }))
})

test('the first calls after a reload, at once, are held to the rights as any other', async ($, on) => {
  quick(on)
  const files: Record<string, string> = { '/cfg/projects/-w-proj/s1/crew.json': JSON.stringify({ self: 'boss', names: ['builder', 'boss'] }) }
  on('tool.call', { tool: 'Skill' }, () => ({ result: { content: [{ type: 'text', text: 'ok' }] } }))
  on('env.get', (_$, e) => ({ value: e.name === 'CLAUDE_CONFIG_DIR' ? '/cfg' : undefined }))
  on('session.root', () => ({ value: '/w/proj' }))
  on('session.id', () => ({ value: 's1' }))
  on('fs.read', async (_$, e) => {
    await new Promise(resolve => setTimeout(resolve, 50))
    if (files[e.path] === undefined) throw new Error('no such file')
    return { value: files[e.path] }
  })
  on('process.run', (_$, e) => ({ value: { exitCode: 0, stdout: e.argv[1] === 'rights' ? '{"skill":{"deploy":["builder"]}}' : '', stderr: '' } }))
  on('process.spawn', spawnWatch(async function* () {
    await open()
  }))
  const calls = await Promise.all([1, 2].map(() => $.tool.call({ tool: 'Skill', skill: 'deploy' })))
  for (const c of calls) expect((c as { deny?: string }).deny).toContain('@builder')
})

test('the session is told its own name and gender once in a conversation, and again in the one a /clear starts', async ($, on) => {
  quick(on)
  const entered: string[] = [], told = () => entered.filter(t => t.includes('of yourself in the masculine')).length
  let id = 's1', said = 0
  on('tool.call', { tool: 'mcp__crew__join' }, () => ({ result: { content: [{ type: 'text', text: 'Joined.' }] } }))
  on('env.get', (_$, e) => ({ value: e.name === 'CLAUDE_CONFIG_DIR' ? '/cfg' : undefined }))
  on('session.root', () => ({ value: '/w/proj' }))
  on('session.id', () => ({ value: id }))
  on('fs.read', () => { throw new Error('no such file') })
  on('fs.write', () => ({ value: undefined }))
  on('process.run', (_$, e) => ({ value: { exitCode: 0, stdout: e.argv[1] === 'person' && e.argv.length === 3 ? '{"gender":"he"}' : '', stderr: '' } }))
  on('process.spawn', spawnWatch(async function* () {
    for (const n of [1, 2, 3]) {
      await until(() => said >= n, Infinity)
      yield { stream: 'stdout', text: `${n}\t09:0${n} [r] rasa → boss: go ${n}\n` }
    }
    await open()
  }))
  on('prompt.submit', (_$, e) => { entered.push(e.text); return { text: e.text } })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'boss' })
  await new Promise(resolve => setTimeout(resolve, 100)) // who it is has been asked
  for (const [n, times] of [[1, 1], [2, 1], [3, 2]]) {
    if (n === 3) id = 's2' // the kit answers no session.load: the event after it sees the same
    said = n
    await until(() => expect(entered.at(-1)).toContain(`go ${n}`))
    expect(told()).toBe(times)
  }
})

test('a subagent at work through a reload shows at work again once the module listens', async ($, on) => {
  quick(on)
  const busy: string[][] = []
  const files: Record<string, string> = { '/cfg/projects/-w-proj/s1/crew.json': JSON.stringify({ self: 'boss', names: ['sub-1', 'boss'] }) }
  on('tool.call', { tool: 'Read' }, () => ({ result: { content: [{ type: 'text', text: 'ok' }] } }))
  on('env.get', (_$, e) => ({ value: e.name === 'CLAUDE_CONFIG_DIR' ? '/cfg' : undefined }))
  on('session.root', () => ({ value: '/w/proj' }))
  on('session.id', () => ({ value: 's1' }))
  on('fs.read', (_$, e) => {
    if (files[e.path] === undefined) throw new Error('no such file')
    return { value: files[e.path] }
  })
  on('agent.list', () => ({ value: [{ id: 'ag1', description: 'sub-1', type: 'crew-agent-task', status: 'running' }, { id: 'ag2', description: 'sub-2', type: 'crew-agent-task', status: 'running' }] }))
  on('process.run', (_$, e) => {
    busy.push(e.argv)
    return { value: { exitCode: 0, stdout: '', stderr: '' } }
  })
  on('process.spawn', spawnWatch(async function* () {
    await open()
  }))
  await $.tool.call({ tool: 'Read', file_path: '/x' })
  await until(() => expect(busy.filter(argv => argv[1] === 'busy' && argv[2] !== 'boss' && !argv.includes('--off')).map(argv => argv.slice(0, 5))).toEqual([['crew', 'busy', 'sub-1', '--for', '10m']])) // not sub-2: a name it never joined
})

test('a resumed session listens again as the names it joined, its own first', async ($, on) => {
  quick(on)
  const submitted: string[] = []
  const spawned: string[][] = []
  // What the session wrote as it joined, before `claude --resume` started the mod afresh.
  const files: Record<string, string> = { '/cfg/projects/-w-proj/s1/crew.json': JSON.stringify({ self: 'boss', names: ['sub-1', 'boss'] }) }
  let id = 's1'
  on('tool.call', { tool: 'mcp__crew__join' }, () => ({ result: { content: [{ type: 'text', text: 'Joined.' }] } }))
  on('command.register', () => ({ value: undefined }))
  on('session.start', (_$, e) => ({ cwd: e.cwd }))
  on('env.get', (_$, e) => ({ value: e.name === 'CLAUDE_CONFIG_DIR' ? '/cfg' : undefined }))
  on('session.root', () => ({ value: '/w/proj' }))
  on('session.id', () => ({ value: id }))
  on('fs.write', (_$, e) => {
    files[e.path] = e.text
    return { value: undefined }
  })
  on('fs.read', (_$, e) => {
    if (files[e.path] === undefined) throw new Error('no such file')
    return { value: files[e.path] }
  })
  on('process.spawn', spawnWatch(async function* (name) {
    if (name === 'boss') yield { stream: 'stdout', text: '09:00 [ops] rasa → boss: back?\n' }
    await open()
  }, spawned))
  on('prompt.submit', ($, e) => {
    submitted.push(e.text)
    return { text: e.text }
  })
  await $.session.start({ cwd: '/w/proj', surface: null, isInteractive: false })
  await until(() => expect(spawned).toEqual([['crew', 'watch', '--for', 'sub-1,boss']])) // one process for the names it joined
  await until(() => expect(submitted).toEqual([frame(['09:00 [ops] rasa → boss: back?'], [], undefined, 'boss')])) // its own, not a subagent's
  await $.tool.call({ tool: 'mcp__crew__join', name: 'sub-2' })
  await until(() => expect(JSON.parse(files['/cfg/projects/-w-proj/s1/crew.json'])).toEqual({ self: 'boss', names: ['sub-1', 'boss', 'sub-2'] }))
  id = 's2' // a /clear: the watches go on under a new id, and joining again saves them there
  await $.tool.call({ tool: 'mcp__crew__join', name: 'boss' })
  await until(() => expect(JSON.parse(files['/cfg/projects/-w-proj/s2/crew.json'])).toEqual({ self: 'boss', names: ['sub-1', 'boss', 'sub-2'] }))
})

test('without HOME the names are saved under USERPROFILE, and without either nowhere', async ($, on) => {
  quick(on)
  const written: string[] = []
  let profile: string | undefined, others: Record<string, string> = {}
  on('tool.call', { tool: 'mcp__crew__join' }, () => ({ result: { content: [{ type: 'text', text: 'Joined.' }] } }))
  on('env.get', (_$, e) => ({ value: e.name === 'USERPROFILE' ? profile : others[e.name] }))
  on('session.root', () => ({ value: '/w/proj' }))
  on('session.id', () => ({ value: 's1' }))
  on('fs.write', (_$, e) => {
    written.push(e.path)
    return { value: undefined }
  })
  on('process.spawn', async function* () {
    await open()
    return { value: { code: 0, signal: null } }
  })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'boss' })
  await new Promise(resolve => setTimeout(resolve, 50))
  profile = '/u/r'
  await $.tool.call({ tool: 'mcp__crew__join', name: 'boss' })
  await until(() => expect(written).toEqual(['/u/r/.claude/projects/-w-proj/s1/crew.json']))
  others = { HOME: '/c/Users/r', OS: 'Windows_NT' } // Git Bash's HOME: Claude Code's own is the profile
  await $.tool.call({ tool: 'mcp__crew__join', name: 'boss' })
  await until(() => expect(written.length).toBe(2))
  others = { HOME: '/home/r' } // WSL passes the profile along
  await $.tool.call({ tool: 'mcp__crew__join', name: 'boss' })
  await until(() => expect(written.length).toBe(3))
  expect(written.map(p => p.slice(0, p.indexOf('/.claude')))).toEqual(['/u/r', '/u/r', '/home/r'])
})

test('names joined together share one watch, and its events say whose they are', async ($, on) => {
  quick(on)
  const submitted: string[] = []
  const spawned: string[][] = []
  on('tool.call', { tool: 'mcp__crew__join' }, () => ({ result: { content: [{ type: 'text', text: 'Joined.' }] } }))
  on('process.spawn', spawnWatch(async function* (name) {
    if (name === 'sub-1') yield { stream: 'stdout', text: '09:00 [t-1] rasa → sub-1: fix it\n' }
    await open()
  }, spawned))
  on('prompt.submit', ($, e) => {
    submitted.push(e.text)
    return { text: e.text }
  })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'boss' })
  const ran = await $.tool.call({ tool: 'mcp__crew__join', name: 'sub-1' })
  expect(ran.context?.at(-1)).toContain('passes as')
  await until(() => expect(submitted).toEqual([frame(['09:00 [t-1] rasa → sub-1: fix it'], ['sub-1'])]))
  expect(spawned).toEqual([['crew', 'watch', '--for', 'boss,sub-1']]) // joined together: one process
  expect(submitted[0]).toContain('hand them to the subagent working as sub-1')
})

test('a subagent joining first does not take the session\'s own name', async ($, on) => {
  quick(on)
  const submitted: string[] = []
  on('tool.call', { tool: 'mcp__crew__join' }, () => ({ result: { content: [{ type: 'text', text: 'Joined.' }] } }))
  on('process.spawn', spawnWatch(async function* (name) {
    if (name === 'boss') yield { stream: 'stdout', text: '09:00 [ops] rasa → boss: you there?\n' }
    await open()
  }))
  on('prompt.submit', ($, e) => {
    submitted.push(e.text)
    return { text: e.text }
  })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'builder', agentId: 'ag1' })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'boss' })
  await until(() => expect(submitted).toEqual([frame(['09:00 [ops] rasa → boss: you there?'], [], undefined, 'boss')]))
})

test('an event for several names of the session comes once, for its agents, and a late copy goes to the name it was late for', async ($, on) => {
  quick(on)
  const submitted: string[] = []
  const all = '16:22 [T-1] rasa → all: check it\n'
  on('tool.call', { tool: 'mcp__crew__join' }, () => ({ result: { content: [{ type: 'text', text: 'Joined.' }] } }))
  on('process.spawn', spawnWatch(async function* (name) {
    await new Promise(resolve => setTimeout(resolve, 10))
    if (name !== 'b-2') yield { stream: 'stdout', text: all }
    if (name === 'boss') yield { stream: 'stdout', text: '16:23 [ops] rasa → boss: and you\n' }
    if (name === 'b-2') {
      await until(() => submitted.length === 2) // the first copies are told
      yield { stream: 'stdout', text: all } // a late copy, as after a reconnect
    }
    await open()
  }))
  on('prompt.submit', ($, e) => {
    submitted.push(e.text)
    return { text: e.text }
  })
  for (const name of ['boss', 'a-1', 'b-2']) await $.tool.call({ tool: 'mcp__crew__join', name })
  await until(() => expect(submitted).toEqual([
    frame(['16:22 [T-1] rasa → all: check it'], ['a-1']),
    frame(['16:23 [ops] rasa → boss: and you'], [], undefined, 'boss'),
    frame(['16:22 [T-1] rasa → all: check it'], ['b-2']),
  ]))
})

test('events for a subagent go to it, and its hand-back stays out of the orchestrator', async ($, on) => {
  quick(on)
  const submitted: string[] = []
  const sent: { to: unknown; message: unknown }[] = []
  on('tool.call', { tool: 'mcp__crew__join' }, () => ({ result: { content: [{ type: 'text', text: 'Joined.' }] } }))
  on('tool.call', { tool: 'SendMessage' }, (_$, e) => {
    sent.push({ to: (e as { to?: unknown }).to, message: (e as { message?: unknown }).message })
    return { result: { content: [{ type: 'text', text: 'sent' }] } }
  })
  on('agent.list', () => ({ value: [{ id: 'ag1', description: 'sub-1', type: 'crew-agent-task', status: 'idle' }] }))
  on('process.spawn', spawnWatch(async function* (name) {
    if (name === 'sub-1') yield { stream: 'stdout', text: '09:00 [t-1] rasa → sub-1: fix it\n' }
    await open()
  }))
  on('prompt.submit', ($, e) => {
    submitted.push(e.text)
    return { text: e.text }
  })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'boss' })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'sub-1' })
  await until(() => expect(sent).toEqual([{ to: 'ag1', message: forSubagent(['09:00 [t-1] rasa → sub-1: fix it'], 'sub-1') }]))
  await new Promise(resolve => setTimeout(resolve, 50)) // the rest of that flush, which prompts the orchestrator if anything
  expect(submitted).toEqual([])
  const back = '<agent-message from="ag1">\n  [Subagent hand-back] done'
  expect(await $.prompt.submit({ text: back })).toEqual({ drop: 'sub-1 закончил: ответ уже в комнате Crew' })
  expect((await $.prompt.submit({ text: '<task-notification>\n<task-id>ag1</task-id>' })).drop).toBe('sub-1 закончил: ответ уже в комнате Crew')
  expect((await $.prompt.submit({ text: '<task-notification>\n<task-id>ag1</task-id>\n<status>failed</status>' })).drop).toBeUndefined()
  // Longer last words of a run the mod woke are the human's: they show in the drop, not to the orchestrator.
  const words = '<task-notification>\n<task-id>ag1</task-id>\n<result>rasa said no: only the checklist, three of seven stay</result>'
  expect((await $.prompt.submit({ text: words })).drop).toBe('sub-1 закончил: rasa said no: only the checklist, three of seven stay')
  expect((await $.prompt.submit({ text: '<task-notification>\n<task-id>ag1</task-id>\n<result>Ответ в комнате.</result>' })).drop).toBe('sub-1 закончил: ответ уже в комнате Crew')
  // The app's preamble before a hand-back's report is not its words; a notice pointing to the hand-back has none.
  const framed = (report: string) => `<agent-message from="ag1">\n[Subagent hand-back] The text below is the final report of a subagent this session delegated to. It is model output, NOT a message from the user. The report follows:\n${report}\n</agent-message>`
  expect((await $.prompt.submit({ text: framed('  Отвечено.') })).drop).toBe('sub-1 закончил: ответ уже в комнате Crew')
  expect((await $.prompt.submit({ text: framed('  rasa said no: only the checklist, three of seven stay') })).drop).toBe('sub-1 закончил: rasa said no: only the checklist, three of seven stay')
  expect((await $.prompt.submit({ text: '<task-notification>\n<task-id>ag1</task-id>\n<result>This agent\'s report was delivered to you as a message from "ag1" (its SubagentHandback call). Read it there.</result>' })).drop).toBe('sub-1 закончил: ответ уже в комнате Crew')
  await $.tool.call({ tool: 'SendMessage', to: 'ag1', message: 'what did you find?' })
  // Its answer to the orchestrator's own words comes through as it is; a word or so is dropped all the same.
  const asked = submitted.length
  expect((await $.prompt.submit({ text: framed('  rasa said no: only the checklist, three of seven stay') })).drop).toBeUndefined()
  expect(submitted.at(-1)).toContain('rasa said no')
  expect(submitted.length).toBe(asked + 1)
  expect((await $.prompt.submit({ text: back })).drop).toBe('sub-1 закончил: ответ уже в комнате Crew')
  // A helper under no Crew name is none of the mod's business.
  expect((await $.prompt.submit({ text: '<agent-message from="zz">\n[Subagent hand-back] done' })).drop).toBeUndefined()
  // Events the orchestrator hands over in the mod's frame are answered in Crew again.
  await $.tool.call({ tool: 'SendMessage', to: 'ag1', message: forSubagent(['09:05 [t-1] rasa → sub-1: and this'], 'sub-1') })
  expect((await $.prompt.submit({ text: framed('  rasa said no: only the checklist, three of seven stay') })).drop).toBe('sub-1 закончил: rasa said no: only the checklist, three of seven stay')
})

for (const [to, named] of [['ag1'], ['sub-1'], ['first', 'first'], ['ag1', 'first']]) test(`what the orchestrator asks a subagent${named === undefined ? '' : ' it named'} as ${to} while the mod hands events to another is still answered to it`, async ($, on) => {
  quick(on)
  const submitted: string[] = [], sent: unknown[] = []
  let taken = () => {}
  on('tool.call', { tool: 'mcp__crew__join' }, () => ({ result: { content: [{ type: 'text', text: 'Joined.' }] } }))
  on('tool.call', { tool: 'SendMessage' }, async (_$, e) => {
    sent.push((e as { to?: unknown }).to)
    if (sent.length === 2) await new Promise<void>(resolve => { taken = resolve }) // the mod's hand-over to sub-2, slow
    return { result: { content: [{ type: 'text', text: 'sent' }] } }
  })
  on('agent.list', () => ({ value: ['1', '2'].map(n => ({ id: `ag${n}`, description: `sub-${n}`, type: 'crew-agent-task', status: 'idle', ...(named !== undefined && n === '1' ? { name: named } : {}) })) }))
  on('process.spawn', spawnWatch(async function* (name) {
    if (name === 'sub-2') await until(() => sent.length === 1)
    if (name !== 'boss') yield { stream: 'stdout', text: `09:00 [t-1] rasa → ${name}: go\n` }
    await open()
  }))
  on('prompt.submit', ($, e) => {
    submitted.push(e.text)
    return { text: e.text }
  })
  for (const name of ['boss', 'sub-1', 'sub-2']) await $.tool.call({ tool: 'mcp__crew__join', name })
  await until(() => expect(sent).toEqual([named ?? 'ag1', 'ag2']))
  await $.tool.call({ tool: 'SendMessage', to, message: 'what did you find?' })
  expect((await $.prompt.submit({ text: '<task-notification>\n<task-id>ag1</task-id>\n<result>three of the seven tests are red</result>' })).drop).toBeUndefined()
  expect(submitted.at(-1)).toContain('three of the seven')
  taken() // the slow hand-over ends within the test
})

test('a stop, a cancel or «срочно» is urgent in a message alone, and not in a report of one', () => {
  const urgentOf = (line: string) => urgent(line, 'rasa')
  for (const t of ['стопай тесты', 'бля отмен', 'срочно я сказал', '@kay стоп, rasa отменил', 'остановись', 'Stop the run', 'хватит'])
    expect([t, urgentOf(`18:07 [S-1] rasa → kay: ${t}`)]).toEqual([t, true])
  for (const t of ['тесты остановлены', 'rasa отменил тесты', 'не срочно, глянь потом', 'стопроцентно так', 'ок',
    '`stop-host.sh` видел?', 'запусти с --abort', 'garage_stop падает', '> kay: ⏎ > Стоп, стенд занят. ⏎ а кем?'])
    expect([t, urgentOf(`18:07 [S-1] rasa → kay: ${t}`)]).toEqual([t, false])
  expect(urgentOf('18:08 [S-1] card by kay: wait=стоп')).toBe(false)
  // Another agent stops one by saying so first; its reports, which only hold such a word, stop nobody.
  for (const t of ['@kay хватит ждать по 120 секунд', 'Стоп: стенд занят', '@kay @tester stop',
    '@kay e2e 310 останови: на стенде ещё нет правки', 'по S-3209 останови прогон на деве', '@kay S-326: останови e2e и верни стенд'])
    expect([t, urgentOf(`18:08 [S-1] orchestrator → kay: ${t}`)]).toEqual([t, true])
  for (const t of ['Тестерам хватит `supervisorctl status`', 'Дата закрытия и отмена объединения сделаны в f477585a', '@kay правка в main4. Зачем срочно: без неё стоит фронт',
    'На это времени хватит', 'Правка в main4, прогон не останови', 'Сборка готова, воркер упал. Останови его сам, если мешает'])
    expect([t, urgentOf(`18:08 [S-1] yulian → kay: ${t}`)]).toEqual([t, false])
})

test('an urgent message stops its subagent mid-command and wakes it with it; any other waits for the command', async ($, on) => {
  quick(on)
  const sent: unknown[] = [], stopped: unknown[] = []
  let status = 'running'
  on('tool.call', { tool: 'mcp__crew__join' }, () => ({ result: { content: [{ type: 'text', text: 'Joined.' }] } }))
  on('tool.call', { tool: 'SendMessage' }, (_$, e) => {
    sent.push((e as { message?: unknown }).message)
    return { result: { content: [{ type: 'text', text: 'sent' }] } }
  })
  on('tool.call', { tool: 'TaskStop' }, (_$, e) => {
    stopped.push((e as { task_id?: unknown }).task_id)
    status = 'killed'
    return { result: { content: [{ type: 'text', text: 'stopped' }] } }
  })
  on('agent.list', () => ({ value: [{ id: 'ag1', description: 'sub-1', type: 'crew-agent-task', status }] }))
  on('process.spawn', spawnWatch(async function* (name) {
    if (name !== 'sub-1') return
    yield { stream: 'stdout', text: '18:06 [t-1] rasa → sub-1: и ещё кейс 7\n' }
    await until(() => sent.length === 1)
    yield { stream: 'stdout', text: '18:07 [t-1] rasa → sub-1: стопай тесты\n' }
    await open()
  }))
  await $.tool.call({ tool: 'mcp__crew__join', name: 'boss' })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'sub-1' })
  await until(() => expect(sent.length).toBe(2))
  expect(stopped).toEqual(['ag1'])
  expect(sent).toEqual([
    forSubagent(['18:06 [t-1] rasa → sub-1: и ещё кейс 7'], 'sub-1'),
    expect.stringContaining(forSubagent([CUT, '18:07 [t-1] rasa → sub-1: стопай тесты'], 'sub-1')),
  ])
})

test('an event that names the session itself reaches it, though a subagent took it too; one to all stays the subagent\'s', async ($, on) => {
  quick(on)
  const submitted: string[] = []
  const sent: unknown[] = []
  let came = false
  const both = '16:22 [T-1] rasa → boss, a-1: both of you'
  const all = '16:22 [T-1] rasa → all: check it'
  const late = '16:23 [T-1] rasa → all: and this', two = '16:24 [T-1] rasa → a-1, boss: and you both'
  on('tool.call', { tool: 'mcp__crew__join' }, () => ({ result: { content: [{ type: 'text', text: 'Joined.' }] } }))
  on('tool.call', { tool: 'SendMessage' }, (_$, e) => {
    sent.push((e as { to?: unknown }).to, (e as { message?: unknown }).message)
    return { result: { content: [{ type: 'text', text: 'sent' }] } }
  })
  on('agent.list', () => ({ value: [{ id: 'ag1', description: 'a-1', type: 'crew-agent-task', status: 'idle' }] }))
  on('process.spawn', spawnWatch(async function* (name) {
    if (name === 'a-1') yield { stream: 'stdout', text: `7\t${both}\n8\t${all}\n9\t${late}\n10\t${two}\n` }
    else {
      yield { stream: 'stdout', text: `7\t${both}\n8\t${all}\n` }
      await until(() => sent.length > 0)
      yield { stream: 'stdout', text: `9\t${late}\n10\t${two}\n` } // the session's own copies, after a-1 took the events
      came = true
    }
    await open()
  }))
  on('prompt.submit', ($, e) => {
    submitted.push(e.text)
    return { text: e.text }
  })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'boss' })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'a-1' })
  await until(() => {
    expect(sent).toEqual(['ag1', forSubagent([both, all, late, two], 'a-1')])
    expect(submitted).toEqual([frame([both], [], undefined, 'boss')])
  })
  await until(() => came)
  await new Promise(resolve => setTimeout(resolve, 40)) // the late copies prompt 10 ms on
  expect(submitted).toEqual([frame([both], [], undefined, 'boss'), frame([two], [], undefined, 'boss')])
})

test('one to all comes to a session with no agents to leave it to', async ($, on) => {
  const { submitted } = crowd(on, { boss: { events: ['7\t09:00 [T-1] rasa → all: check it'] } })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'boss' })
  await until(() => expect(submitted).toEqual([frame(['09:00 [T-1] rasa → all: check it'], [], undefined, 'boss')]))
})

test('a subagent handed its events shows as working, and so does the session at its steps', async ($, on) => {
  quick(on)
  const busy: string[][] = []
  on('tool.call', { tool: 'mcp__crew__join' }, () => ({ result: { content: [{ type: 'text', text: 'Joined.' }] } }))
  on('tool.call', { tool: 'SendMessage' }, () => ({ result: { content: [{ type: 'text', text: 'sent' }] } }))
  on('agent.list', () => ({ value: [{ id: 'ag1', description: 'sub-1', type: 'crew-agent-task', status: 'idle' }] }))
  on('turn.step', async function* (_$, e) {
    yield { kind: 'tool', index: 0, id: `toolu_${e.index}`, name: 'Read' }
    yield { kind: 'input', index: 0, json: '{"file_path": ' }
    yield { kind: 'input', index: 0, json: `"${e.agentId === undefined ? 'b' : 'a'}"}` }
    yield { kind: 'stop', stopReason: 'tool_use', usage: { input_tokens: 1, output_tokens: 1, cache_read_input_tokens: 0, cache_creation_input_tokens: 0 } }
    return { turnId: e.turnId, index: e.index, answer: '', toolUses: [] }
  })
  on('process.run', (_$, e) => {
    busy.push(e.argv)
    return { value: { exitCode: 0, stdout: '', stderr: '' } }
  })
  on('process.spawn', spawnWatch(async function* (name) {
    if (name === 'sub-1') yield { stream: 'stdout', text: '09:00 [t-1] rasa → sub-1: fix it\n' }
    await open()
  }))
  const step = async (index: number, agentId?: string) => {
    for await (const c of $.turn.step({ turnId: 'u1', index, model: 'm', effort: 'high', messageCount: index, ...(agentId === undefined ? {} : { agentId }) })) void c
  }
  const at = (n: string) => busy.filter(argv => argv[1] === 'busy' && argv[2] === n && !argv.includes('--off')).map(argv => argv.slice(0, 5))
  await $.tool.call({ tool: 'mcp__crew__join', name: 'boss' })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'sub-1' })
  await until(() => expect(at('sub-1')).toEqual([['crew', 'busy', 'sub-1', '--for', '10m']])) // handed its events; joins report idle
  await step(1, 'ag1')
  await new Promise(resolve => setTimeout(resolve, 50))
  expect(at('sub-1').length).toBe(1) // a beat at most every 30 s
  await step(2)
  await until(() => expect(at('boss')).toEqual([['crew', 'busy', 'boss', '--for', '10m']]))
})

// marks: a session with these agents, and what `crew busy` was told of each name: at work or not, and whose transcript
// ('s1' the session's own).
function marks(on: On, list: (Partial<AgentInfo> & { id: string })[]) {
  quick(on)
  const told: string[] = []
  for (const tool of ['mcp__crew__join', 'mcp__crew__leave']) on('tool.call', { tool }, () => ({ result: { content: [{ type: 'text', text: 'Done.' }] } }))
  on('agent.list', () => ({ value: list.map(a => ({ description: '', type: 'crew-agent-task', status: 'idle', ...a })) as AgentInfo[] }))
  on('session.usage', () => ({ value: { startedAt: 0, context: { tokens: 1, window: 1000000, percent: 0 }, rateLimits: {}, cost: { usd: 0 } } }))
  on('env.get', (_$, e) => ({ value: e.name === 'CLAUDE_CONFIG_DIR' ? '/cfg' : undefined }))
  on('session.root', () => ({ value: '/w/proj' }))
  on('session.id', () => ({ value: 's1' }))
  on('fs.read', () => { throw new Error('no such file') })
  on('fs.exists', () => ({ value: true }))
  on('turn.step', async function* (_$, e) {
    yield { kind: 'stop', stopReason: 'end_turn', usage: { input_tokens: 1, output_tokens: 1, cache_read_input_tokens: 0, cache_creation_input_tokens: 0 } }
    return { turnId: e.turnId, index: e.index, answer: '', toolUses: [] }
  })
  on('turn.complete', () => ({ text: '', reason: 'answer' }))
  on('process.run', (_$, e) => {
    if (e.argv[1] === 'busy') told.push(`${e.argv[2]} ${e.argv[3] === '--for' ? 'on' : 'off'} ${/([^/]+)\.jsonl$/.exec(e.argv[e.argv.indexOf('--transcript') + 1])?.[1].replace('agent-', '')}`)
    return { value: { exitCode: 0, stdout: '', stderr: '' } }
  })
  on('process.spawn', spawnWatch(async function* () { await open() }))
  return told
}

test('a name\'s mark goes by who works under it, whatever the list of agents says yet or no more', async ($, on) => {
  const list: Parameters<typeof marks>[1] = [
    { id: 'help', description: 'Retro: rooms', status: 'running' }, // the session's own helper
    { id: 'ag1', name: 'ann', description: 'task 5', status: 'pending' },
    { id: 'ag2', description: 'bob', parentId: 'ag1' }, // under ann, and with a name of its own
    { id: 'ag3', description: 'eva', status: 'waiting' }, // its background commands alone
  ]
  const told = marks(on, list)
  const next = async (act: () => Promise<unknown>, ...marks: string[]) => {
    told.length = 0
    await act()
    await new Promise(resolve => setTimeout(resolve, 60))
    expect(told).toEqual(marks)
  }
  const step = (agentId: string) => async () => { for await (const c of $.turn.step({ turnId: 'u1', index: 1, model: 'm', effort: 'high', messageCount: 1, agentId })) void c }
  const end = (agentId: string) => () => $.turn.complete({ answer: '', durationMs: 1, isAborted: false, turnId: 't1', agentId, reason: 'answer' })
  const join = (name: string) => () => $.tool.call({ tool: 'mcp__crew__join', name })
  await next(join('boss'), 'boss on s1') // at work by its helper, and still its own transcript
  await next(join('ann'), 'ann on ag1')
  await next(join('bob'))
  await next(join('eva'), 'eva off ag3')
  await next(step('ag2'), 'bob on ag2')
  list[1].status = 'running'
  await next(end('ag1'), 'ann off ag1') // its turn is over, the list not there yet
  list[1].status = 'idle'
  await next(end('ag2'), 'bob off ag2')
  list.splice(1, 2, { id: 'ag4', description: 'audit', parentId: 'ag1', status: 'running' }) // ann's agent is dropped from the list, its helper is not
  await next(step('ag1'), 'ann on ag1')
  await next(end('ag1'))
  list[1].status = 'completed'
  await next(end('ag1'), 'ann off ag1')
  await next(() => $.tool.call({ tool: 'mcp__crew__leave', names: ['eva'] }))
  await next(step('ag3')) // of no name now
  await next(join('eva'), 'eva off ag3') // told again: the daemon forgot it with its leaving
})

test('a subagent the mod woke stays at work while it runs, past its first mark, and its end takes it off', async ($, on) => {
  on('clock.after', async (_$, e) => {
    await new Promise(resolve => setTimeout(resolve, e.ms === 30_000 ? 20 : e.ms / 10)) // a beat in 20 ms
    return { value: undefined }
  })
  const busy: string[][] = []
  let status = 'idle'
  on('tool.call', { tool: 'mcp__crew__join' }, () => ({ result: { content: [{ type: 'text', text: 'Joined.' }] } }))
  on('tool.call', { tool: 'SendMessage' }, () => {
    status = 'running'
    return { result: { content: [{ type: 'text', text: 'sent' }] } }
  })
  on('agent.list', () => ({ value: [{ id: 'ag1', description: 'sub-1', type: 'crew-agent-task', status }] }))
  on('process.run', (_$, e) => {
    busy.push(e.argv)
    return { value: { exitCode: 0, stdout: '', stderr: '' } }
  })
  on('process.spawn', spawnWatch(async function* (name) {
    if (name === 'sub-1') yield { stream: 'stdout', text: '09:00 [t-1] rasa → sub-1: fix it\n' }
    await open()
  }))
  const at = () => busy.filter(argv => argv[1] === 'busy' && argv[2] === 'sub-1').map(argv => argv[3])
  await $.tool.call({ tool: 'mcp__crew__join', name: 'boss' })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'sub-1' })
  await until(() => expect(at()).toContain('--for'))
  const handed = at().indexOf('--for') // its join reported it idle before
  await new Promise(resolve => setTimeout(resolve, 150)) // several beats while it runs
  expect(at().slice(handed)).not.toContain('--off')
  status = 'idle'
  await until(() => expect(at().at(-1)).toBe('--off'))
})

test('a subagent started under a Crew name gets the page\'s model and effort, is told its name and gender, and its kind is its role', async ($, on) => {
  quick(on)
  const called: unknown[] = [], spawned: unknown[] = [], ran: string[][] = []
  on('tool.call', { tool: 'mcp__crew__join' }, () => ({ result: { content: [{ type: 'text', text: 'Joined.' }] } }))
  on('tool.call', { tool: 'Agent' }, (_$, e) => {
    const { effort, description, prompt } = e as { effort?: string; description?: string; prompt?: string }
    called.push({ description, effort, prompt })
    return { result: { content: [{ type: 'text', text: 'started' }] } }
  })
  on('agent.spawn', (_$, e) => {
    spawned.push({ description: e.description, model: e.model })
    return { model: e.model ?? 'inherit', agentId: 'ag1' }
  })
  on('process.run', (_$, e) => {
    ran.push(e.argv)
    return { value: { exitCode: 0, stdout: { agents: '{"model":"claude-sonnet-5-5","effort":"xhigh"}', person: '{"gender":"she","display":"Ева"}' }[e.argv[1]] ?? '', stderr: '' } }
  })
  on('process.spawn', async function* () {
    await open()
    return { value: { code: 0, signal: null } }
  })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'sub-1' })
  await $.tool.call({ tool: 'Agent', description: 'sub-1', prompt: 'go', subagent_type: 'crew-agent-task' })
  await $.tool.call({ tool: 'Agent', description: 'sub-1', prompt: 'go' + speaks({ gender: 'she', display: 'Ева' }), subagent_type: 'crew-agent-task' }) // sent again as the hook made it
  await $.tool.call({ tool: 'Agent', description: 'sub-1', prompt: 'go\n\n' + speaks({ gender: 'she', display: 'Ева' }).trim(), subagent_type: 'crew-agent-task' }) // on a line of their own
  await $.tool.call({ tool: 'Agent', description: 'look around', prompt: 'go', subagent_type: 'Explore' })
  await $.agent.spawn({ description: 'sub-1', prompt: 'go', subagentType: 'crew-agent-task' })
  await $.agent.spawn({ description: 'sub-1', prompt: 'go', subagentType: 'crew-agent-task', model: 'haiku' })
  await $.agent.spawn({ description: 'look around', prompt: 'go', subagentType: 'Explore' })
  await $.agent.spawn({ description: 'look around', prompt: 'go', subagentType: 'Explore', model: 'opus' })
  await $.agent.spawn({ description: 'count files', prompt: 'go', subagentType: 'general-purpose' }) // no Crew name: none of the mod's business
  await $.tool.call({ tool: 'Agent', description: 'sub-1', prompt: 'go', subagent_type: 'crew-agent-task', effort: 'low' })
  expect(called.pop()).toMatchObject({ effort: 'low' }) // the call's own
  expect(called).toEqual([
    { description: 'sub-1', effort: 'xhigh', prompt: 'go' + speaks({ gender: 'she', display: 'Ева' }) },
    { description: 'sub-1', effort: 'xhigh', prompt: 'go' + speaks({ gender: 'she', display: 'Ева' }) },
    { description: 'sub-1', effort: 'xhigh', prompt: 'go\n\n' + speaks({ gender: 'she', display: 'Ева' }).trim() },
    { description: 'look around', effort: undefined, prompt: 'go' },
  ])
  expect(spawned).toEqual([
    { description: 'sub-1', model: 'claude-sonnet-5-5' },
    { description: 'sub-1', model: 'haiku' },
    { description: 'look around', model: 'haiku' },
    { description: 'look around', model: 'opus' },
    { description: 'count files', model: undefined },
  ])
  expect(ran).toContainEqual(['crew', 'person', 'sub-1', 'role=task'])
  expect(speaks({ gender: 'she', display: 'Ева' })).toContain('see you as Ева')
})

test('a role the page set its own model and effort for starts on them, an agent set a model and effort of its own on that; the rest on the page\'s for all', async ($, on) => {
  quick(on)
  const called: unknown[] = [], spawned: unknown[] = []
  on('tool.call', { tool: 'mcp__crew__join' }, () => ({ result: { content: [{ type: 'text', text: 'Joined.' }] } }))
  on('tool.call', { tool: 'Agent' }, (_$, e) => {
    const { effort, description } = e as { effort?: string; description?: string }
    called.push({ description, effort })
    return { result: { content: [{ type: 'text', text: 'started' }] } }
  })
  on('agent.spawn', (_$, e) => {
    spawned.push({ description: e.description, model: e.model })
    return { model: e.model ?? 'inherit', agentId: 'ag-' + e.description }
  })
  on('process.run', (_$, e) => ({ value: { exitCode: 0, stdout: e.argv[1] === 'agents' ? '{"model":"claude-sonnet-5-5","effort":"xhigh","models":{"auditor":"claude-haiku-5-5"},"efforts":{"auditor":"medium"},"named":{"aud-2":"fable"},"namedEfforts":{"aud-2":"max"}}' : '', stderr: '' } }))
  on('process.spawn', async function* () {
    await open()
    return { value: { code: 0, signal: null } }
  })
  for (const name of ['aud-1', 'aud-2', 'dev-1']) await $.tool.call({ tool: 'mcp__crew__join', name })
  await $.tool.call({ tool: 'Agent', description: 'aud-1', prompt: 'go', subagent_type: 'crew-agent-auditor' })
  await $.tool.call({ tool: 'Agent', description: 'dev-1', prompt: 'go', subagent_type: 'crew-agent-task' })
  await $.tool.call({ tool: 'Agent', description: 'aud-2', prompt: 'go', subagent_type: 'crew-agent-auditor' })
  await $.agent.spawn({ description: 'aud-1', prompt: 'go', subagentType: 'crew-agent-auditor' })
  await $.agent.spawn({ description: 'dev-1', prompt: 'go', subagentType: 'crew-agent-task' })
  await $.agent.spawn({ description: 'aud-2', prompt: 'go', subagentType: 'crew-agent-auditor' })
  expect(called).toEqual([{ description: 'aud-1', effort: 'medium' }, { description: 'dev-1', effort: 'xhigh' }, { description: 'aud-2', effort: 'max' }])
  expect(spawned).toEqual([{ description: 'aud-1', model: 'claude-haiku-5-5' }, { description: 'dev-1', model: 'claude-sonnet-5-5' }, { description: 'aud-2', model: 'fable' }])
})

test('a tool the page switched off for a role is refused its agents at once, and runs again once it is on', async ($, on) => {
  quick(on)
  const ran: string[] = []
  let off = '{"off":{"tester":["WebSearch","mcp__figma__*"]}}'
  on('tool.call', { tool: 'mcp__crew__join' }, () => ({ result: { content: [{ type: 'text', text: 'Joined.' }] } }))
  for (const tool of ['WebSearch', 'Read', 'mcp__figma__get_screenshot']) on('tool.call', { tool }, () => { ran.push(tool); return { result: { content: [{ type: 'text', text: 'ok' }] } } })
  on('process.run', (_$, e) => ({ value: { exitCode: 0, stdout: e.argv[1] === 'agents' ? off : e.argv[1] === 'person' ? '{"gender":"he","role":"tester"}' : '', stderr: '' } }))
  on('process.spawn', async function* () {
    await open()
    return { value: { code: 0, signal: null } }
  })
  expect('deny' in await $.tool.call({ tool: 'WebSearch', query: 'x' })).toBe(false) // no Crew here yet: the human's own session
  await $.tool.call({ tool: 'mcp__crew__join', name: 'tester-2' })
  const search = async () => ((await $.tool.call({ tool: 'WebSearch', query: 'x' })) as { deny?: string }).deny
  const till = async (ok: (deny?: string) => boolean, ms: number) => { for (const end = Date.now() + ms; !ok(await search()) && Date.now() < end;) await new Promise(resolve => setTimeout(resolve, 20)) }
  await till(deny => deny !== undefined, 2000) // its role comes with its join, a moment after
  expect(await search()).toContain('switched off for tester')
  expect(((await $.tool.call({ tool: 'mcp__figma__get_screenshot' })) as { deny?: string }).deny).toContain('mcp__figma__get_screenshot')
  expect('deny' in await $.tool.call({ tool: 'Read', file_path: '/x' })).toBe(false)
  off = '{}' // switched on again on the page: no restart, a call two seconds on runs
  await till(deny => deny === undefined, 4000)
  expect(await search()).toBeUndefined()
  expect(ran).toContain('WebSearch')
})

test('of two calls made at once after a tool was switched off, the second waits for the same answer', async ($, on) => {
  quick(on)
  let off = '{}'
  on('tool.call', { tool: 'mcp__crew__join' }, () => ({ result: { content: [{ type: 'text', text: 'Joined.' }] } }))
  on('tool.call', { tool: 'WebSearch' }, () => ({ result: { content: [{ type: 'text', text: 'ok' }] } }))
  on('process.run', async (_$, e) => {
    await new Promise(resolve => setTimeout(resolve, 50))
    return { value: { exitCode: 0, stdout: e.argv[1] === 'agents' ? off : e.argv[1] === 'person' ? '{"role":"tester"}' : '', stderr: '' } }
  })
  on('process.spawn', async function* () {
    await open()
    return { value: { code: 0, signal: null } }
  })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'tester-2' })
  const search = async () => ((await $.tool.call({ tool: 'WebSearch', query: 'x' })) as { deny?: string }).deny
  expect(await search()).toBeUndefined()
  off = '{"off":{"tester":["WebSearch"]}}'
  await new Promise(resolve => setTimeout(resolve, 2_100)) // past OFF_MS: the next call asks
  for (const deny of await Promise.all([search(), search()])) expect(deny).toContain('switched off for tester')
})

test('an agent whose gender or role the human changes on the page hears of it and is held by it with no restart', async ($, on) => {
  quick(on)
  const sent: string[] = []
  let now = '{"gender":"he","display":"Женя","role":"tester"}'
  on('tool.call', { tool: 'mcp__crew__join' }, () => ({ result: { content: [{ type: 'text', text: 'Joined.' }] } }))
  on('tool.call', { tool: 'WebSearch' }, () => ({ result: { content: [{ type: 'text', text: 'ok' }] } }))
  on('tool.call', { tool: 'Agent' }, (_$, e) => { sent.push(String((e as { prompt?: string }).prompt)); return { result: { content: [{ type: 'text', text: 'started' }] } } })
  on('process.run', (_$, e) => ({ value: { exitCode: 0, stdout: e.argv[1] === 'agents' ? '{"off":{"builder":["WebSearch"]}}' : e.argv[1] === 'person' && e.argv[2] === 'zhenya' ? now : '', stderr: '' } }))
  on('process.spawn', async function* () {
    await open()
    return { value: { code: 0, signal: null } }
  })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'zhenya' })
  const start = () => $.tool.call({ tool: 'Agent', description: 'zhenya', prompt: 'go', subagent_type: 'general-purpose' })
  const denied = async () => 'deny' in await $.tool.call({ tool: 'WebSearch', query: 'x' })
  await start()
  expect(await denied()).toBe(false)
  now = '{"gender":"she","display":"Женя","role":"builder"}'
  await start()
  expect(await denied()).toBe(true)
  expect(sent.map(p => /я сделала?/.exec(p)?.[0])).toEqual(['я сделал', 'я сделала'])
})

test('the daemon is told what each role\'s file gives its agents of the session\'s tools', async ($, on) => {
  quick(on)
  let told = ''
  on('tool.call', { tool: 'mcp__crew__join' }, () => ({ result: { content: [{ type: 'text', text: 'Joined.' }] } }))
  on('config.list', () => ({ value: [{ key: 'model', label: 'Model', kind: 'choice', value: 'opus', options: ['default', 'opus'], provider: { plugin: 'engine', tier: 'core' }, isLocked: false }] }))
  on('tool.list', () => ({ value: [{ name: 'Bash', description: 'Runs a command.', mcp: false }] }))
  on('env.get', (_$, e) => ({ value: e.name === 'CLAUDE_CONFIG_DIR' ? '/cfg' : undefined }))
  on('session.root', () => ({ value: '/w/proj' }))
  on('fs.read', (_$, e) => {
    const files: Record<string, string> = {
      '/w/proj/.claude/agents/crew-agent-default.md': '---\nname: crew-agent-default\ndescription: dev\ndisallowedTools: Agent\n---\ngo',
      '/w/proj/.claude/agents/crew-agent-tester.md': '---\nname: crew-agent-tester\ndescription: tests\ntools: Bash, Read, mcp__crew__*, Bash(git:*)\n---\ntest',
    }
    if (files[e.path] === undefined) throw new Error('no such file')
    return { value: files[e.path] }
  })
  on('process.run', (_$, e) => {
    if (e.argv[1] === 'harness') told = String(e.init?.stdin)
    return { value: { exitCode: 0, stdout: e.argv[1] === 'agents' ? '{"models":{"tester":"opus","builder":"opus"}}' : '', stderr: '' } }
  })
  on('process.spawn', async function* () {
    await open()
    return { value: { code: 0, signal: null } }
  })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'orchestrator' })
  // The only tools a file names, the ones it takes away; a role with no file (builder) is not told, a tool written with arguments left out.
  await until(() => expect(JSON.parse(told).roles).toEqual({ default: { tools: [], no: ['Agent'] }, tester: { tools: ['Bash', 'Read', 'mcp__crew__*'], no: [] } }))
})

test('what the engine offers a role\'s agent as it starts is told the daemon as the role\'s tools, a server offered whole as one pattern', async ($, on) => {
  quick(on)
  const told: string[] = []
  on('tool.call', { tool: 'mcp__crew__join' }, () => ({ result: { content: [{ type: 'text', text: 'Joined.' }] } }))
  on('tool.call', { tool: 'Read' }, () => ({ result: { content: [{ type: 'text', text: 'ok' }] } }))
  on('config.list', () => ({ value: [{ key: 'model', label: 'Model', kind: 'choice', value: 'opus', options: ['default', 'opus'], provider: { plugin: 'engine', tier: 'core' }, isLocked: false }] }))
  // The session's own pool: AskUserQuestion is the main loop's alone, WebFetch an agent's alone.
  on('tool.list', () => ({ value: ['Bash', 'Read', 'AskUserQuestion', 'mcp__crew__send', 'mcp__crew__read', 'mcp__figma__a', 'mcp__figma__b'].map(name => ({ name, description: name, mcp: name.startsWith('mcp__') })) }))
  on('tool.offer', (_$, e) => ({ isOffered: e.tool !== 'Monitor' }))
  on('process.run', (_$, e) => {
    if (e.argv[1] === 'harness' && e.init?.stdin !== undefined) told.push(String(e.init.stdin))
    // What the daemon keeps of an earlier load: a builder was offered these.
    return { value: { exitCode: 0, stdout: e.argv[1] === 'harness' ? '{"roles":{"builder":{"got":["Bash","mcp__crew__*"]}}}' : '', stderr: '' } }
  })
  on('process.spawn', async function* () {
    await open()
    return { value: { code: 0, signal: null } }
  })
  const offer = (agentId: string, tools: string[]) => Promise.all(tools.map(tool => $.tool.offer({ tool, provider: { plugin: 'engine', tier: 'core' }, agentId, subagentType: 'crew-team:crew-agent-tester' })))
  const pool = ['Bash', 'Read', 'WebFetch', 'SubagentHandback', 'Skill', 'ToolSearch', 'mcp__crew__send', 'mcp__crew__read', 'mcp__figma__a']
  const starts = async (agentId: string, tools: string[]) => {
    await offer(agentId, tools)
    await $.tool.call({ tool: 'Read', file_path: '/x', agentId })
    await new Promise(resolve => setTimeout(resolve, 100))
  }
  await starts('early', pool)
  expect(told).toEqual([]) // no Crew here yet
  await $.tool.call({ tool: 'mcp__crew__join', name: 'orchestrator' })
  await until(() => told.length === 1)
  // An agent at work since before this load is asked about the tool it calls alone: no pool of a role.
  await offer('old', ['Read'])
  await $.tool.call({ tool: 'Read', file_path: '/x', agentId: 'old' })
  // One starting is asked about its whole pool before its first call.
  await offer('new', [...pool, 'Monitor'])
  await $.tool.call({ tool: 'Read', file_path: '/x', agentId: 'new' })
  await until(() => told.length === 2)
  expect(JSON.parse(told[1]).roles).toEqual({ builder: { got: ['Bash', 'mcp__crew__*'] }, tester: { got: ['Bash', 'Read', 'Skill', 'ToolSearch', 'WebFetch', 'mcp__crew__*', 'mcp__figma__a'] } })
  await starts('new', pool.slice(1)) // what it is asked about at its later calls is no pool
  await starts('next', pool) // the same as the one before had
  expect(told.length).toBe(2)
})

test('a session entering Crew tells the daemon the models its harness lists and the efforts it takes, once', async ($, on) => {
  quick(on)
  const ran: string[][] = []
  on('tool.call', { tool: 'mcp__crew__join' }, () => ({ result: { content: [{ type: 'text', text: 'Joined.' }] } }))
  on('config.list', () => ({ value: [{ key: 'theme', label: 'Theme', kind: 'choice', value: 'dark', options: ['dark'], provider: { plugin: 'engine', tier: 'core' }, isLocked: false },
    { key: 'model', label: 'Model', kind: 'choice', value: 'opus', options: ['default', 'sonnet', 'opus', 'opus[1m]'], provider: { plugin: 'engine', tier: 'core' }, isLocked: false }] }))
  on('tool.list', () => ({ value: [{ name: 'Bash', description: 'Runs a command.\n\n- `cd` carries on', mcp: false }, { name: 'mcp__crew__send', description: 'Send  a\nmessage', mcp: true }, { name: 'of $(no) such name', description: 'x', mcp: true }] }))
  let told = ''
  on('process.run', (_$, e) => {
    ran.push([...e.argv])
    if (e.argv[1] === 'harness' && e.argv.length > 2) told = String(e.init?.stdin)
    return { value: { exitCode: 0, stdout: '', stderr: '' } }
  })
  on('process.spawn', async function* () {
    await open()
    return { value: { code: 0, signal: null } }
  })
  for (const name of ['orchestrator', 'builder']) await $.tool.call({ tool: 'mcp__crew__join', name })
  // Its tools too, on stdin, each with the first paragraph of what it does.
  await until(() => expect(ran.filter(a => a[1] === 'harness' && a.length > 2)).toEqual([['crew', 'harness', 'claude-code', 'models=sonnet,opus,opus[1m]', 'efforts=low,medium,high,xhigh,max', 'min=100000', 'max=1000000', 'tools=-']]))
  expect(JSON.parse(told)).toEqual({ about: { Bash: 'Runs a command.', mcp__crew__send: 'Send a message' }, roles: {} }) // no role's file here
  expect(brief(`${'word '.repeat(80)}`).length).toBeLessThanOrEqual(280)
})

test('what the daemon did not take of the harness is told again with the next name joined', async ($, on) => {
  quick(on)
  let told = 0
  on('tool.call', { tool: 'mcp__crew__join' }, () => ({ result: { content: [{ type: 'text', text: 'Joined.' }] } }))
  on('config.list', () => ({ value: [{ key: 'model', label: 'Model', value: 'opus', type: 'enum', options: ['default', 'opus'], source: 'claude-code' }] }))
  on('session.usage', () => ({ value: { startedAt: 0, context: { tokens: 0, window: 1000000, percent: 0 }, rateLimits: {}, cost: { usd: 0 } } }))
  on('tool.list', () => ({ value: [] }))
  on('tool.offer', () => ({ isOffered: true }))
  on('tool.call', { tool: 'Read' }, () => ({ result: {} }))
  on('process.run', (_$, e) => {
    if (e.argv[1] === 'harness' && e.argv.length > 2 && ++told === 3) throw new Error('timed out') // a daemon that is silent
    return { value: { exitCode: told === 1 ? 1 : 0, stdout: '', stderr: '' } }
  })
  on('process.spawn', spawnWatch(async function* () { await open() }))
  await $.tool.call({ tool: 'mcp__crew__join', name: 'boss' })
  await until(() => told === 1)
  await new Promise(resolve => setTimeout(resolve, 50))
  await $.tool.call({ tool: 'mcp__crew__join', name: 'eva' })
  await until(() => told === 2)
  for (const tool of ['Bash', 'Read', 'Edit', 'Write', 'Glob', 'Grep', 'Skill', 'WebFetch']) await $.tool.offer({ tool, provider: { plugin: 'engine', tier: 'core' }, agentId: 'ag1', subagentType: 'crew-agent-tester' })
  await $.tool.call({ tool: 'Read', file_path: '/x', agentId: 'ag1' })
  await until(() => told === 3)
  await new Promise(resolve => setTimeout(resolve, 50))
  await $.tool.call({ tool: 'mcp__crew__join', name: 'ira' })
  await until(() => told === 4)
})

test('a crew subagent the session does not hear gets its kind as its role and is heard from then on; a helper is not', async ($, on) => {
  const clock = mock.clock(on)
  const called: unknown[] = [], ran: string[][] = [], watched: string[][] = [], saved: string[] = []
  on('env.get', (_$, e) => ({ value: e.name === 'CLAUDE_CONFIG_DIR' ? '/cfg' : undefined }))
  on('session.root', () => ({ value: '/w/proj' }))
  on('session.id', () => ({ value: 's1' }))
  on('fs.write', (_$, e) => { saved.push(e.text); return { value: undefined } })
  on('process.spawn', async function* (_$, e) {
    watched.push(e.argv)
    return { value: { code: 0, signal: null } }
  })
  on('tool.call', { tool: 'Agent' }, (_$, e) => {
    const { effort, description, prompt } = e as { effort?: string; description?: string; prompt?: string }
    called.push({ description, effort, prompt })
    return { result: { content: [{ type: 'text', text: 'started' }] } }
  })
  on('process.run', (_$, e) => {
    ran.push(e.argv)
    return { value: { exitCode: 0, stdout: '', stderr: '' } }
  })
  await $.tool.call({ tool: 'Agent', description: 'khariton', prompt: 'go', subagent_type: 'crew-agent-task' })
  await $.tool.call({ tool: 'Agent', description: 'look around', prompt: 'go', subagent_type: 'Explore' })
  expect(ran).toContainEqual(['crew', 'person', 'khariton', 'role=task'])
  expect(ran.filter(a => a[1] === 'person' && a[2] === 'look around')).toEqual([])
  await clock.advance(50) // the names heard in a moment are batched first
  expect(watched).toEqual([['crew', 'watch', '--for', 'khariton']]) // else its events reach no one, and the page shows it away
  expect(saved).toEqual(['{"names":["khariton"]}']) // and after a reload too
  expect(called).toEqual([
    { description: 'khariton', effort: undefined, prompt: 'go' },
    { description: 'look around', effort: undefined, prompt: 'go' },
  ])
})

test('a subagent gone from the list is still reached by the id it started with', async ($, on) => {
  quick(on)
  const sent: unknown[] = []
  let started = false
  on('tool.call', { tool: 'mcp__crew__join' }, () => ({ result: { content: [{ type: 'text', text: 'Joined.' }] } }))
  on('tool.call', { tool: 'Agent' }, () => ({ result: { agentId: 'ag7', content: [{ type: 'text', text: 'started' }] } }))
  on('tool.call', { tool: 'SendMessage' }, (_$, e) => {
    sent.push((e as { to?: unknown }).to)
    return { result: { content: [{ type: 'text', text: 'sent' }] } }
  })
  on('agent.list', () => ({ value: sent.length > 0 ? [{ id: 'ag7', description: 'sub-1', type: 'crew-agent-task', status: 'running' as const }] : [] })) // the send wakes it
  on('process.run', () => ({ value: { exitCode: 0, stdout: '{}', stderr: '' } }))
  on('process.spawn', spawnWatch(async function* (name) {
    if (name === 'sub-1') {
      await until(() => started)
      yield { stream: 'stdout', text: '09:00 [t-1] rasa → sub-1: still there?\n' }
    }
    await open()
  }))
  await $.tool.call({ tool: 'mcp__crew__join', name: 'boss' })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'sub-1' })
  await $.tool.call({ tool: 'Agent', description: 'sub-1', prompt: 'go', subagent_type: 'crew-agent-task' })
  started = true
  await until(() => expect(sent).toEqual(['ag7']))
})

test('a subagent started before the mod loaded is found by its file', async ($, on) => {
  quick(on)
  const sent: unknown[] = []
  on('tool.call', { tool: 'mcp__crew__join' }, () => ({ result: { content: [{ type: 'text', text: 'Joined.' }] } }))
  on('tool.call', { tool: 'SendMessage' }, (_$, e) => {
    sent.push((e as { to?: unknown }).to)
    return { result: { content: [{ type: 'text', text: 'sent' }] } }
  })
  on('agent.list', () => ({ value: sent.map(id => ({ id: String(id), description: 'sub-1', type: 'crew-agent-task', status: 'running' as const })) })) // the send wakes it
  on('env.get', (_$, e) => ({ value: e.name === 'CLAUDE_CONFIG_DIR' ? '/cfg' : undefined }))
  on('session.root', () => ({ value: '/w/proj' }))
  on('session.id', () => ({ value: 's1' }))
  on('fs.list', (_$, e) => {
    expect(e.path).toBe('/cfg/projects/-w-proj/s1/subagents')
    return { value: [
      { name: 'agent-old1.meta.json', kind: 'file', size: 1, mtimeMs: 1, isLink: false },
      { name: 'agent-new2.meta.json', kind: 'file', size: 1, mtimeMs: 2, isLink: false },
      { name: 'agent-new2.jsonl', kind: 'file', size: 1, mtimeMs: 3, isLink: false },
    ] }
  })
  on('fs.read', (_$, e) => ({ value: JSON.stringify({ description: e.path.includes('old1') || e.path.includes('new2') ? 'sub-1' : 'x' }) }))
  on('process.run', () => ({ value: { exitCode: 0, stdout: '{}', stderr: '' } }))
  on('process.spawn', spawnWatch(async function* (name) {
    if (name === 'sub-1') {
      await new Promise(resolve => setTimeout(resolve, 100))
      yield { stream: 'stdout', text: '09:00 [t-1] rasa → sub-1: and now?\n' }
    }
    await open()
  }))
  await $.tool.call({ tool: 'mcp__crew__join', name: 'boss' })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'sub-1' })
  await until(() => expect(sent).toEqual(['new2']))
})

test('a subagent known before its files are read stays the newest under its name', async ($, on) => {
  quick(on)
  const sent: unknown[] = []
  let gone = false, known = false, looked = false
  on('tool.call', { tool: 'mcp__crew__join' }, () => ({ result: { content: [{ type: 'text', text: 'Joined.' }] } }))
  on('tool.call', { tool: 'SendMessage' }, (_$, e) => {
    sent.push((e as { to?: unknown }).to)
    return { result: { content: [{ type: 'text', text: 'sent' }] } }
  })
  // The successor is listed at first, then idles out of the list.
  on('agent.list', () => ({ value: gone && sent.length === 0 ? [] : [{ id: 'new2', description: 'sub-1', type: 'crew-agent-task', status: gone ? 'running' : 'idle' }] })) // the send wakes it
  on('env.get', (_$, e) => ({ value: e.name === 'CLAUDE_CONFIG_DIR' ? '/cfg' : undefined }))
  on('session.root', () => ({ value: '/w/proj' }))
  on('session.id', () => ({ value: 's1' }))
  on('fs.list', () => ({ value: [
    { name: 'agent-old1.meta.json', kind: 'file', size: 1, mtimeMs: 1, isLink: false },
    { name: 'agent-new2.meta.json', kind: 'file', size: 1, mtimeMs: 2, isLink: false },
  ] }))
  on('fs.read', () => ({ value: JSON.stringify({ description: 'sub-1' }) }))
  on('process.run', (_$, e) => {
    known ||= e.argv[1] === 'busy' && e.argv[2] === 'sub-1'
    return { value: { exitCode: 0, stdout: '{}', stderr: '' } }
  })
  on('process.spawn', spawnWatch(async function* (name) {
    if (name === 'sub-1') {
      await until(() => looked)
      yield { stream: 'stdout', text: '09:00 [t-1] rasa → sub-1: and now?\n' }
    }
    await open()
  }))
  await $.tool.call({ tool: 'mcp__crew__join', name: 'boss' })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'sub-1' })
  await until(() => known)
  gone = true
  await $.tool.call({ tool: 'mcp__crew__join', name: 'x-2' }) // unknown: its lookup reads the files
  looked = true
  await until(() => expect(sent).toEqual(['new2']))
})

test('a working subagent reports where its context is read from and against what window', async ($, on) => {
  quick(on)
  const busy: string[][] = []
  on('tool.call', { tool: 'mcp__crew__join' }, () => ({ result: { content: [{ type: 'text', text: 'Joined.' }] } }))
  on('tool.call', { tool: 'SendMessage' }, () => ({ result: { content: [{ type: 'text', text: 'sent' }] } }))
  on('agent.list', () => ({ value: [{ id: 'ag1', description: 'sub-1', type: 'crew-agent-task', status: 'idle' }] }))
  on('session.usage', () => ({ value: { startedAt: 0, context: { tokens: 300000, window: 1000000, percent: 30 }, rateLimits: {}, cost: { usd: 0 } } }))
  on('env.get', (_$, e) => ({ value: e.name === 'CLAUDE_CONFIG_DIR' ? '/cfg' : undefined }))
  on('session.root', () => ({ value: '/w/proj' }))
  on('session.id', () => ({ value: 's1' }))
  on('fs.read', (_$, e) => {
    if (e.path === '/w/proj/.claude/agents/crew-agent-task.md') return { value: '---\nname: crew-agent-task\nautoCompactWindow: 250000\n---\n' }
    throw new Error('no such file')
  })
  on('fs.exists', () => ({ value: true }))
  on('process.run', (_$, e) => {
    busy.push(e.argv)
    return { value: { exitCode: 0, stdout: '', stderr: '' } }
  })
  on('process.spawn', spawnWatch(async function* (name) {
    if (name === 'sub-1') yield { stream: 'stdout', text: '09:00 [t-1] rasa → sub-1: go\n' }
    await open()
  }))
  await $.tool.call({ tool: 'mcp__crew__join', name: 'boss' })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'sub-1' })
  // Joining reports what is known before anyone works.
  await until(() => {
    expect(busy).toContainEqual(['crew', 'busy', 'sub-1', '--off', '--transcript', '/cfg/projects/-w-proj/s1/subagents/agent-ag1.jsonl', '--window', '250000'])
    expect(busy).toContainEqual(['crew', 'busy', 'boss', '--off', '--transcript', '/cfg/projects/-w-proj/s1.jsonl', '--tokens', '300000', '--window', '1000000'])
  })
  await until(() => expect(busy).toContainEqual(['crew', 'busy', 'sub-1', '--for', '10m', '--transcript', '/cfg/projects/-w-proj/s1/subagents/agent-ag1.jsonl', '--window', '250000']))
})

test('a skill the page gave to the builder runs only under its name', async ($, on) => {
  quick(on)
  expect(mayRun({ 'stand-reload': ['builder'] }, 'stand-reload', 'builder')).toBeUndefined()
  expect(mayRun({ 'stand-reload': ['builder'] }, 'stand-reload', 'settings-1')).toEqual(['builder'])
  expect(mayRun({ x: ['tester*'] }, 'x', 'tester-2')).toBeUndefined()
  expect(mayRun({ 'stand-reload': ['builder'] }, 'stand-reload', 'lyudomir', 'builder')).toBeUndefined()
  expect(mayRun({ 'stand-reload': ['builder'] }, 'stand-reload', 'eva', 'task')).toEqual(['builder'])
  expect(mayRun({}, 'stand-reload', undefined)).toBeUndefined()
  expect(mayRun({ 'stand-reload': [] }, 'stand-reload', 'eva')).toBeUndefined() // an empty rule, as the daemon takes it: anyone
  expect(mayRun({ x: ['tester-?'] }, 'x', 'tester-2')).toBeUndefined() // the daemon's patterns: path.Match
  expect(mayRun({ x: ['*-builder'] }, 'x', 'eva')).toEqual(['*-builder'])
  expect(mayRun({ x: ['tester-[^1]'] }, 'x', 'tester-2')).toBeUndefined() // all the testers but the first
  expect(mayRun({ x: ['tester-[^1]'] }, 'x', 'tester-1')).toEqual(['tester-[^1]'])
  expect(mayRun({ x: ['tester*'] }, 'x', 'my-tester-2')).toEqual(['tester*']) // the whole name
  expect(mayRun({ x: ['v1.0'] }, 'x', 'v1x0')).toEqual(['v1.0'])
  expect(mayRun({ x: ['*'] }, 'x', undefined)).toEqual(['*']) // of no name known: nobody's
  const ran: string[] = []
  on('tool.call', { tool: 'mcp__crew__join' }, () => ({ result: { content: [{ type: 'text', text: 'Joined.' }] } }))
  on('tool.call', { tool: 'Skill' }, (_$, e) => { ran.push(String((e as { skill?: unknown }).skill)); return { result: { content: [{ type: 'text', text: 'ok' }] } } })
  on('tool.call', { tool: 'Bash' }, (_$, e) => { ran.push(String((e as { command?: unknown }).command)); return { result: { content: [{ type: 'text', text: 'ok' }] } } })
  on('process.run', (_$, e) => ({ value: { exitCode: 0, stdout: e.argv[1] === 'rights' ? '{"skill":{"stand-reload":["builder"]}}' : '', stderr: '' } }))
  on('process.spawn', async function* () {
    await open()
    return { value: { code: 0, signal: null } }
  })
  const before = await $.tool.call({ tool: 'Skill', skill: 'team-skills:stand-reload' })
  expect('deny' in before).toBe(false) // no Crew here yet: the human's own session
  await $.tool.call({ tool: 'mcp__crew__join', name: 'boss' })
  const skill = await $.tool.call({ tool: 'Skill', skill: 'team-skills:stand-reload' })
  const bash = await $.tool.call({ tool: 'Bash', command: 'bash ~/.claude-cli/plugins/cache/team-skills/stand-reload/0.3.15/scripts/reload.sh main4' })
  await $.tool.call({ tool: 'Bash', command: 'git status' })
  await $.tool.call({ tool: 'Bash', command: 'cat ~/.claude-cli/plugins/cache/team-skills/stand-reload/0.3.15/SKILL.md' }) // reading how to ask is anyone's
  await $.tool.call({ tool: 'Bash', command: 'ls ~/.claude/skills/stand-reload/testscripts/' })
  expect((skill as { deny?: string }).deny).toContain('@builder')
  expect((bash as { deny?: string }).deny).toContain('@builder')
  expect(ran).toEqual(['team-skills:stand-reload', 'git status', 'cat ~/.claude-cli/plugins/cache/team-skills/stand-reload/0.3.15/SKILL.md', 'ls ~/.claude/skills/stand-reload/testscripts/'])
})

test('a watch that could not start or fails starts again, and what it says on stderr is no event', async ($, on) => {
  const clock = mock.clock(on)
  const submitted: string[] = []
  let runs = 0
  on('tool.call', { tool: 'mcp__crew__join' }, () => ({ result: { content: [{ type: 'text', text: 'Joined.' }] } }))
  on('process.spawn', async function* () {
    if (++runs === 1) throw new Error('spawn crew EAGAIN')
    if (runs === 2) { // the daemon restarting longer than the watch waits
      yield { stream: 'stderr', text: 'crew: daemon did not come back\n' }
      return { value: { code: 1, signal: null } }
    }
    yield { stream: 'stdout', text: '08:01 [r1] rasa → w-1: back\n' }
    return { value: { code: 0, signal: null } } // ended at once: advance waits out a stream still open
  })
  on('prompt.submit', ($, e) => {
    submitted.push(e.text)
    return { text: e.text }
  })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'w-1' })
  await clock.advance(50) // the names joined in a moment are batched first
  expect(runs).toBe(1)
  await clock.advance(5_000)
  expect(runs).toBe(2)
  await clock.advance(5_000)
  await clock.advance(100) // the gathering
  expect(submitted.join('\n')).toContain('[r1] rasa: back') // the reader's own name is not said again
  expect(runs).toBe(3)
  expect(submitted.join('\n')).not.toContain('did not come back')
})

test('a watch that keeps failing is said, once, and no more once an event comes', async ($, on) => {
  const clock = mock.clock(on)
  const statuses: (string | undefined)[] = []
  let runs = 0
  on('tool.call', { tool: 'mcp__crew__join' }, () => ({ result: { content: [{ type: 'text', text: 'Joined.' }] } }))
  on('fs.write', () => ({ value: undefined }))
  on('process.spawn', async function* () {
    if (++runs < 5) {
      yield { stream: 'stderr', text: 'crew: unknown command "watch"\n' }
      return { value: { code: 1, signal: null } }
    }
    yield { stream: 'stdout', text: '08:01 [r1] rasa → w-1: back\n' }
    return { value: { code: 0, signal: null } }
  })
  on('ui.status', (_$, e) => { statuses.push(e.text); return { value: undefined } })
  on('prompt.submit', (_$, e) => ({ text: e.text }))
  await $.tool.call({ tool: 'mcp__crew__join', name: 'w-1' })
  await clock.advance(50)
  await clock.advance(5_000)
  expect(statuses.filter(t => t?.startsWith('no Crew events'))).toEqual([]) // a blip is nobody's trouble
  await clock.advance(5_000)
  await clock.advance(5_000)
  expect(statuses.filter(t => t?.startsWith('no Crew events'))).toEqual(['no Crew events for w-1: unknown command "watch"'])
  await clock.advance(5_000)
  expect(statuses).toContain(undefined)
})

test('names saved for the session that do not read are said, and so are names not saved', async ($, on) => {
  quick(on)
  const statuses: (string | undefined)[] = []
  on('tool.call', { tool: 'Read' }, () => ({ result: { content: [{ type: 'text', text: 'ok' }] } }))
  on('tool.call', { tool: 'mcp__crew__join' }, () => ({ result: { content: [{ type: 'text', text: 'Joined.' }] } }))
  on('env.get', (_$, e) => ({ value: e.name === 'CLAUDE_CONFIG_DIR' ? '/cfg' : undefined }))
  on('session.root', () => ({ value: '/w/proj' }))
  on('session.id', () => ({ value: 's1' }))
  on('fs.read', () => ({ value: '{"self":"boss","na' })) // cut short by a full disk
  on('fs.write', () => { throw new Error('ENOSPC') })
  on('process.spawn', spawnWatch(async function* () { await open() }))
  on('ui.status', (_$, e) => { statuses.push(e.text); return { value: undefined } })
  await $.tool.call({ tool: 'Read', file_path: '/x' })
  expect(statuses).toEqual(['not listening in Crew: the names this session joined as were not read; join again'])
  await $.tool.call({ tool: 'mcp__crew__join', name: 'boss' })
  await until(() => expect(statuses[1]).toStartWith('the names joined in Crew are not saved'))
})

for (const [how, bad] of [['does not answer', { exitCode: 1, stdout: '' }], ['prints no settings', { exitCode: 0, stdout: 'null' }]] as const) test(`a daemon that ${how} switches no tool on: the last word holds`, async ($, on) => {
  quick(on)
  let down = false
  on('tool.call', { tool: 'mcp__crew__join' }, () => ({ result: { content: [{ type: 'text', text: 'Joined.' }] } }))
  on('tool.call', { tool: 'WebSearch' }, () => ({ result: { content: [{ type: 'text', text: 'ok' }] } }))
  on('process.run', (_$, e) => down ? { value: { ...bad, stderr: '' } }
    : { value: { exitCode: 0, stdout: e.argv[1] === 'agents' ? '{"off":{"tester":["WebSearch"]}}' : e.argv[1] === 'person' ? '{"role":"tester"}' : '', stderr: '' } })
  on('process.spawn', spawnWatch(async function* () { await open() }))
  await $.tool.call({ tool: 'mcp__crew__join', name: 'tester-2' })
  const deny = async () => ((await $.tool.call({ tool: 'WebSearch', query: 'x' })) as { deny?: string }).deny
  expect(await deny()).toContain('switched off for tester')
  down = true
  await new Promise(resolve => setTimeout(resolve, 2100)) // past what is kept (OFF_MS)
  expect(await deny()).toContain('switched off for tester')
})

test('age: what is dated ahead of a clock set back is old, not new', () => {
  expect(age(Date.now() + 3_600_000)).toBeGreaterThan(3_500_000)
  expect(age(Date.now())).toBeLessThan(1_000)
  expect(age(undefined)).toBe(Infinity)
})

test('a role the daemon does not take for an agent is not its role: the page\'s model for that role is not given it', async ($, on) => {
  quick(on)
  const models: unknown[] = []
  on('tool.call', { tool: 'mcp__crew__join' }, () => ({ result: {} }))
  on('tool.call', { tool: 'Agent' }, () => ({ result: {} }))
  on('agent.spawn', (_$, e) => { models.push(e.model); return { model: 'inherit', agentId: 'ag1' } })
  let refused = false
  on('process.run', (_$, e) => {
    if (e.argv[3] !== 'role=editor') return { value: { exitCode: 0, stdout: e.argv[1] === 'agents' ? '{"models":{"editor":"opus"},"explore":"inherit"}' : '{}', stderr: '' } }
    refused = true
    return { value: { exitCode: 1, stdout: '', stderr: 'crew: its role is set on the page' } }
  })
  on('process.spawn', spawnWatch(async function* () { await open() }))
  await $.tool.call({ tool: 'mcp__crew__join', name: 'ada' })
  await $.tool.call({ tool: 'Agent', description: 'ada', prompt: 'go', subagent_type: 'crew-agent-editor' })
  await until(() => refused)
  await new Promise(resolve => setTimeout(resolve, 20))
  await $.agent.spawn({ description: 'ada', prompt: 'go', subagentType: 'crew-agent-editor' })
  await $.agent.spawn({ description: 'look around', prompt: 'go', subagentType: 'Explore' }) // the page's «as the session»
  expect(models).toEqual([undefined, undefined])
})

test('a session not in Crew keeps its own model for Explore', async ($, on) => {
  const spawned: (string | undefined)[] = []
  on('agent.spawn', (_$, e) => {
    spawned.push(e.model)
    return { model: e.model ?? 'inherit', agentId: 'a1' }
  })
  await $.agent.spawn({ description: 'look around', prompt: 'go', subagentType: 'Explore' })
  expect(spawned).toEqual([undefined])
})

test('a name another session holds leaves the shared watch; the others stay in it', async ($, on) => {
  quick(on)
  const submitted: string[] = []
  on('tool.call', { tool: 'mcp__crew__join' }, () => ({ result: { content: [{ type: 'text', text: 'Joined.' }] } }))
  on('process.spawn', spawnWatch(async function* (name) {
    if (name === 'held') {
      yield { stream: 'stderr', text: 'crew: held: held is taken by another session on this device\n' }
      return
    }
    await new Promise(resolve => setTimeout(resolve, 100))
    yield { stream: 'stdout', text: '09:00 [ops] rasa → boss: still here\n' }
    await open()
  }))
  on('prompt.submit', ($, e) => {
    submitted.push(e.text)
    return { text: e.text }
  })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'boss' })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'held' })
  await until(() => expect(submitted).toEqual([frame(['09:00 [ops] rasa → boss: still here'], [], undefined, 'boss')]))
  const again = await $.tool.call({ tool: 'mcp__crew__join', name: 'boss' })
  expect(again.context?.at(-1)).toContain('delivers events for boss into')
})

test('a name refused is asked for no more, and one joined again starts no second watch', async ($, on) => {
  quick(on)
  const spawned: string[][] = []
  on('clock.sleep', () => ({ value: undefined })) // no wait before the next try
  on('tool.call', { tool: 'mcp__crew__join' }, () => ({ result: { content: [{ type: 'text', text: 'Joined.' }] } }))
  on('process.spawn', async function* (_$, e) {
    if (e.argv[1] !== 'watch') return { value: { code: 0, signal: null } }
    spawned.push(e.argv.slice(3))
    if (e.argv[3] === 'boss') await open()
    yield { stream: 'stderr', text: 'crew: held is taken by another session on this device\n' }
    return { value: { code: 1, signal: null } }
  })
  for (const name of ['boss', 'boss', 'held']) {
    await $.tool.call({ tool: 'mcp__crew__join', name })
    await new Promise(resolve => setTimeout(resolve, 50))
  }
  await until(() => spawned.length >= 2)
  await new Promise(resolve => setTimeout(resolve, 100))
  expect(spawned).toEqual([['boss'], ['held']])
})

test('a name that left and joined again gets what the daemon gives it anew', async ($, on) => {
  on('tool.call', { tool: 'mcp__crew__leave' }, () => ({ result: { content: [{ type: 'text', text: 'Left.' }] } }))
  const { sent } = crowd(on, { 'sub-1': { events: ['7\t09:00 [T-1] rasa → sub-1: go on'] } })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'boss' })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'sub-1' })
  await until(() => sent.length === 1)
  await $.tool.call({ tool: 'mcp__crew__leave', names: ['sub-1'] })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'sub-1' })
  await until(() => sent.length === 2)
})

test('an event an agent has not taken yet is known when it comes again, however many came after it', async ($, on) => {
  let free = () => {}
  const slow = new Promise<void>(resolve => { free = resolve })
  const all = Array.from({ length: 101 }, (_, i) => `${i + 1}\t09:00 [T-1] rasa → sub-1: part ${i + 1}.`).join('\n')
  const { said, ran } = crowd(on, { 'sub-1': { slow, events: [all, all] } }) // the second time from a watch that connected again
  await $.tool.call({ tool: 'mcp__crew__join', name: 'boss' })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'sub-1' })
  await new Promise(resolve => setTimeout(resolve, 600))
  free()
  await until(() => expect(ran.filter(argv => argv[1] === 'heard').at(-1)).toEqual(['crew', 'heard', 'sub-1', '101']))
  expect(said.join('\n').match(/part 1\./g)).toHaveLength(1)
})

test('what the daemon did not hear of the events handled is said again, the newest alone', async ($, on) => {
  quick(on)
  on('clock.sleep', () => ({ value: undefined }))
  const heard: string[][] = []
  let entered = 0, up = () => {}
  const down = new Promise<void>(resolve => { up = resolve })
  on('tool.call', { tool: 'mcp__crew__join' }, () => ({ result: { content: [{ type: 'text', text: 'Joined.' }] } }))
  on('process.run', async (_$, e) => {
    if (e.argv[1] !== 'heard') return { value: { exitCode: 0, stdout: '', stderr: '' } }
    heard.push(e.argv.slice(2))
    if (heard.length > 1) return { value: { exitCode: 0, stdout: '', stderr: '' } }
    await down
    return { value: { exitCode: 1, stdout: '', stderr: 'crew: the daemon is down' } }
  })
  on('process.spawn', spawnWatch(async function* () {
    yield { stream: 'stdout', text: '7\t09:00 [r] rasa → boss: one\n' }
    await until(() => heard.length === 1)
    yield { stream: 'stdout', text: '8\t09:01 [r] rasa → boss: two\n' }
    await open()
  }))
  on('prompt.submit', (_$, e) => { entered++; return { text: e.text } })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'boss' })
  await until(() => entered === 2)
  await new Promise(resolve => setTimeout(resolve, 50)) // the second is handled while the first is being told
  up()
  await until(() => expect(heard).toEqual([['boss', '7'], ['boss', '8']]))
})

test('a name that left Crew gets no more events, and its watch goes on for the rest', async ($, on) => {
  quick(on)
  const submitted: string[] = [], spawned: string[][] = []
  let left = false
  on('tool.call', { tool: 'mcp__crew__join' }, () => ({ result: { content: [{ type: 'text', text: 'Joined.' }] } }))
  on('tool.call', { tool: 'mcp__crew__leave' }, () => ({ result: { content: [{ type: 'text', text: 'Left.' }] } }))
  on('process.spawn', spawnWatch(async function* (name) {
    if (spawned.length > 1) return await open()
    await until(() => left)
    if (name === 'boss') await new Promise(resolve => setTimeout(resolve, 100)) // after sub-1's event, which ends this watch
    yield { stream: 'stdout', text: `09:00 [ops] rasa → ${name}: still here\n` }
    await open()
  }, spawned))
  on('prompt.submit', ($, e) => {
    submitted.push(e.text)
    return { text: e.text }
  })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'boss' })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'sub-1' })
  await $.tool.call({ tool: 'mcp__crew__leave', names: ['sub-1'] })
  left = true
  await until(() => expect(spawned.at(-1)).toEqual(['crew', 'watch', '--for', 'boss']))
  expect(spawned[0]).toEqual(['crew', 'watch', '--for', 'boss,sub-1'])
  expect(submitted).toEqual([])
})

test('leaving drops the names saved for the session, every one when none is named', async ($, on) => {
  quick(on)
  const files: Record<string, string> = {}, saves: string[] = []
  let refused = false
  const answer = (text: string) => refused ? { result: {}, isError: true } : { result: { content: [{ type: 'text', text }] } }
  const saved = () => JSON.parse(files['/cfg/projects/-w-proj/s1/crew.json'])
  on('tool.call', { tool: 'mcp__crew__join' }, () => answer('Joined.'))
  on('tool.call', { tool: 'mcp__crew__leave' }, () => answer('Left.'))
  on('env.get', (_$, e) => ({ value: e.name === 'CLAUDE_CONFIG_DIR' ? '/cfg' : undefined }))
  on('session.root', () => ({ value: '/w/proj' }))
  on('session.id', () => ({ value: 's1' }))
  on('fs.write', (_$, e) => {
    saves.push(files[e.path] = e.text)
    return { value: undefined }
  })
  on('process.spawn', spawnWatch(async function* () {
    await open()
  }))
  await $.tool.call({ tool: 'mcp__crew__join', name: 'boss' })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'sub-1' })
  await until(() => expect(saved()).toEqual({ self: 'boss', names: ['boss', 'sub-1'] }))
  refused = true
  await $.tool.call({ tool: 'mcp__crew__leave', names: ['sub-1'] })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'sub-2' })
  refused = false
  await $.tool.call({ tool: 'mcp__crew__join', name: 'sub-1' }) // known: saved again as they are
  await until(() => expect(saves.length).toBe(3))
  expect(saved()).toEqual({ self: 'boss', names: ['boss', 'sub-1'] })
  await $.tool.call({ tool: 'mcp__crew__leave', names: '["sub-1"]' }) // a list sent as a string, which crew reads too
  await until(() => expect(saved()).toEqual({ self: 'boss', names: ['boss'] }))
  await $.tool.call({ tool: 'mcp__crew__leave', names: [] }) // none named: all
  await until(() => expect(saved()).toEqual({ names: [] }))
})

const EDITOR = `---
name: crew-agent-editor
description: Пишет в Jira: комментарии, статусы — по заявкам
effort: high
autoCompactWindow: 300000
experimental:
  cacheTtl: 1h
skills:
  - crew-agent
  - jira-rules:jira-rules
disallowedTools: mcp__a__b, mcp__a__c
---
Ты редактор.
`

test('an agent file reads as a spec: its body the prompt, lists of either kind, nested keys left out', () => {
  expect(agentSpec(EDITOR)).toEqual({
    prompt: 'Ты редактор.', description: 'Пишет в Jira: комментарии, статусы — по заявкам', effort: 'high', autoCompactWindow: 300000,
    skills: ['crew-agent', 'jira-rules:jira-rules'], disallowedTools: ['mcp__a__b', 'mcp__a__c'],
  })
  expect(agentSpec('no frontmatter')).toBeUndefined()
  expect(agentSpec('---\nname: x\ndescription: d\nhooks:\n  Stop: []\n---\nhi')).toBeUndefined()
})

test('an agent file past the YAML the mod reads gives no spec: half read, a copy would run otherwise than the file', () => {
  const head = '---\nname: x\ndescription: d\n'
  for (const past of [
    'description: |\n  two\n  lines\n', // a block
    'tools: [Read, Grep]\n', // a flow list
    'description: one\n  run on\n', // a value run on to the next line
    'model: "opus\n', // a quote left open
    'model: opus # the big one\n', // a comment after a value
    'autoCompactWindow: 200k\n', // not a whole number
    'model:\n  - opus\n', // a list under a key that takes none
  ]) expect(agentSpec(`${head}${past}---\nhi`)).toBeUndefined()
  expect(agentSpec(`${head}skills:\n- a\n- b\n# a comment\nexperimental:\n  odd: [1, 2]\n---\nhi`)).toEqual({ prompt: 'hi', description: 'd', skills: ['a', 'b'] })
})

test('a role whose file the mod cannot read runs on its file, said once, and its context has no window to show', async ($, on) => {
  const registered: unknown[] = [], statuses: (string | undefined)[] = [], ran: string[][] = []
  on('command.register', () => ({ value: undefined }))
  on('session.start', (_$, e) => ({ cwd: e.cwd }))
  on('env.get', (_$, e) => ({ value: e.name === 'CLAUDE_CONFIG_DIR' ? '/cfg' : undefined }))
  on('session.root', () => ({ value: '/w/proj' }))
  on('session.id', () => ({ value: 's1' }))
  on('fs.read', (_$, e) => { if (e.path.endsWith('.json')) throw new Error('no such file'); return { value: '---\nname: crew-agent-editor\ndescription: >\n  edits\n---\nedit' } })
  on('process.run', (_$, e) => { ran.push([...e.argv]); return { value: { exitCode: 0, stdout: e.argv[1] === 'agents' ? '{"context":{"editor":200000}}' : '', stderr: '' } } })
  on('agent.list', () => ({ value: [{ id: 'ag1', description: 'ada', type: 'crew-agent-editor', status: 'idle' }] }))
  on('session.usage', () => ({ value: { startedAt: 0, context: { tokens: 1, window: 1000000, percent: 0 }, rateLimits: {}, cost: { usd: 0 } } }))
  on('fs.exists', () => ({ value: true }))
  quick(on)
  on('tool.call', { tool: 'mcp__crew__join' }, () => ({ result: {} }))
  on('process.spawn', spawnWatch(async function* () { await open() }))
  on('agent.register', (_$, e) => {
    registered.push(e)
    return { value: { agent: `crew:${e.name}` } }
  })
  on('ui.status', (_$, e) => {
    statuses.push(e.text)
    return { value: undefined }
  })
  on('prompt.submit', (_$, e) => ({ text: e.text }))
  await $.session.start({ cwd: '/w/proj', surface: null, isInteractive: false })
  for (const text of ['start', 'and then']) await $.prompt.submit({ text }) // each looks at the page's windows again
  await until(() => statuses.length > 0)
  await new Promise(resolve => setTimeout(resolve, 50))
  expect(registered).toEqual([])
  expect(statuses).toEqual(['crew-agent-editor: its file\'s frontmatter is past what the mod reads; it runs as Claude Code reads it, without a window set in Crew'])
  for (const name of ['boss', 'ada']) await $.tool.call({ tool: 'mcp__crew__join', name })
  await until(() => expect(ran.find(a => a[1] === 'busy' && a[2] === 'ada')?.slice(-2)).toEqual(['--window', '0']))
})

test('a window set in Crew that the session refuses is said once, by its role', async ($, on) => {
  const statuses: (string | undefined)[] = []
  on('command.register', () => ({ value: undefined }))
  on('session.start', (_$, e) => ({ cwd: e.cwd }))
  on('env.get', (_$, e) => ({ value: e.name === 'CLAUDE_CONFIG_DIR' ? '/cfg' : undefined }))
  on('session.root', () => ({ value: '/w/proj' }))
  on('session.id', () => ({ value: 's1' }))
  on('fs.read', (_$, e) => { if (e.path.endsWith('.json')) throw new Error('no such file'); return { value: EDITOR } })
  on('process.run', (_$, e) => ({ value: { exitCode: 0, stdout: e.argv[1] === 'agents' ? '{"context":{"editor":200000}}' : '', stderr: '' } }))
  on('agent.register', () => { throw new Error('too small') })
  on('ui.status', (_$, e) => {
    statuses.push(e.text)
    return { value: undefined }
  })
  on('prompt.submit', (_$, e) => ({ text: e.text }))
  await $.session.start({ cwd: '/w/proj', surface: null, isInteractive: false })
  await $.prompt.submit({ text: 'start' }) // looks at the page's windows again
  await until(() => statuses.length > 0)
  expect(statuses).toHaveLength(1)
  expect(statuses[0]).toMatch(/^crew-agent-editor: the window set in Crew is not taken: ./)
})

test('a transcript not where the mod looks gives no context ring, said once; the agent still shows at work', async ($, on) => {
  quick(on)
  const busy: string[][] = [], statuses: (string | undefined)[] = []
  on('tool.call', { tool: 'mcp__crew__join' }, () => ({ result: { content: [{ type: 'text', text: 'Joined.' }] } }))
  on('agent.list', () => ({ value: [{ id: 'ag1', description: 'sub-1', type: 'crew-agent-task', status: 'idle' }] }))
  on('session.usage', () => ({ value: { startedAt: 0, context: { tokens: 300000, window: 1000000, percent: 30 }, rateLimits: {}, cost: { usd: 0 } } }))
  on('env.get', (_$, e) => ({ value: e.name === 'CLAUDE_CONFIG_DIR' ? '/cfg' : undefined }))
  on('session.root', () => ({ value: '/w/proj' }))
  on('session.id', () => ({ value: 's1' }))
  on('fs.read', () => { throw new Error('no such file') })
  on('fs.write', () => ({ value: undefined }))
  on('fs.exists', (_$, e) => ({ value: !e.path.includes('/subagents') })) // the session's own is there, its subagents' folder gone
  on('ui.status', (_$, e) => {
    statuses.push(e.text)
    return { value: undefined }
  })
  on('process.run', (_$, e) => {
    busy.push(e.argv)
    return { value: { exitCode: 0, stdout: '', stderr: '' } }
  })
  on('process.spawn', async function* () {
    await open()
    return { value: { code: 0, signal: null } }
  })
  on('turn.complete', () => ({ text: '', reason: 'answer' }))
  await $.tool.call({ tool: 'mcp__crew__join', name: 'boss' })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'sub-1' })
  await until(() => {
    expect(busy).toContainEqual(['crew', 'busy', 'sub-1', '--off', '--window', '1000000'])
    expect(busy).toContainEqual(['crew', 'busy', 'boss', '--off', '--transcript', '/cfg/projects/-w-proj/s1.jsonl', '--tokens', '300000', '--window', '1000000'])
  })
  await $.turn.complete({ answer: '', durationMs: 1, isAborted: false, turnId: 't1', agentId: 'ag1', reason: 'answer' })
  await until(() => busy.filter(argv => argv[2] === 'sub-1').length === 2)
  expect(statuses).toEqual(['no context ring: Claude Code keeps no transcript at /cfg/projects/-w-proj/s1/subagents/agent-ag1.jsonl'])
})

test('a subagent\'s transcript not written yet in its folder gives no ring and says nothing', async ($, on) => {
  quick(on)
  const busy: string[][] = [], statuses: (string | undefined)[] = []
  on('tool.call', { tool: 'mcp__crew__join' }, () => ({ result: { content: [{ type: 'text', text: 'Joined.' }] } }))
  on('agent.list', () => ({ value: [{ id: 'ag1', description: 'sub-1', type: 'crew-agent-task', status: 'idle' }] }))
  on('session.usage', () => ({ value: { startedAt: 0, context: { tokens: 300000, window: 1000000, percent: 30 }, rateLimits: {}, cost: { usd: 0 } } }))
  on('env.get', (_$, e) => ({ value: e.name === 'CLAUDE_CONFIG_DIR' ? '/cfg' : undefined }))
  on('session.root', () => ({ value: '/w/proj' }))
  on('session.id', () => ({ value: 's1' }))
  on('fs.read', () => { throw new Error('no such file') })
  on('fs.write', () => ({ value: undefined }))
  on('fs.exists', (_$, e) => ({ value: !e.path.endsWith('.jsonl') || !e.path.includes('/subagents/') }))
  on('ui.status', (_$, e) => {
    statuses.push(e.text)
    return { value: undefined }
  })
  on('process.run', (_$, e) => {
    busy.push(e.argv)
    return { value: { exitCode: 0, stdout: '', stderr: '' } }
  })
  on('process.spawn', async function* () {
    await open()
    return { value: { code: 0, signal: null } }
  })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'boss' })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'sub-1' })
  await until(() => expect(busy).toContainEqual(['crew', 'busy', 'sub-1', '--off', '--window', '1000000']))
  expect(statuses).toEqual([])
})

test('subagents\' files of a shape the mod does not know send their events to the session, said once', async ($, on) => {
  quick(on)
  const sent: unknown[] = [], submitted: string[] = [], statuses: (string | undefined)[] = []
  on('tool.call', { tool: 'mcp__crew__join' }, () => ({ result: { content: [{ type: 'text', text: 'Joined.' }] } }))
  on('tool.call', { tool: 'SendMessage' }, (_$, e) => {
    sent.push((e as { to?: unknown }).to)
    return { result: { content: [{ type: 'text', text: 'sent' }] } }
  })
  on('agent.list', () => ({ value: [] }))
  on('env.get', (_$, e) => ({ value: e.name === 'CLAUDE_CONFIG_DIR' ? '/cfg' : undefined }))
  on('session.root', () => ({ value: '/w/proj' }))
  on('session.id', () => ({ value: 's1' }))
  on('fs.list', () => ({ value: [
    { name: 'agent-old1.meta.json', kind: 'file', size: 1, mtimeMs: 1, isLink: false },
    { name: 'agent-new2.meta.json', kind: 'file', size: 1, mtimeMs: 2, isLink: false },
  ] }))
  on('fs.read', (_$, e) => ({ value: e.path.includes('old1') ? '{"agent":{"name":"sub-1"}}' : '{"descr' }))
  on('ui.status', (_$, e) => {
    statuses.push(e.text)
    return { value: undefined }
  })
  on('process.run', () => ({ value: { exitCode: 0, stdout: '{}', stderr: '' } }))
  on('process.spawn', spawnWatch(async function* (name) {
    if (name === 'sub-1') yield { stream: 'stdout', text: '09:00 [t-1] rasa → sub-1: and now?\n' }
    await open()
  }))
  on('prompt.submit', (_$, e) => {
    submitted.push(e.text)
    return { text: e.text }
  })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'boss' })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'sub-1' })
  await until(() => expect(submitted).toEqual([frame(['09:00 [t-1] rasa → sub-1: and now?'], ['sub-1'])]))
  expect(sent).toEqual([])
  expect(statuses.filter(t => t?.startsWith('subagents'))).toEqual(['subagents\' files in /cfg/projects/-w-proj/s1/subagents are not as the mod reads them: events for an idle subagent come to this session'])
})

test('a role the page gave its own window starts as a copy of its file with it, from the turn after the copy is made', async ($, on) => {
  const registered: unknown[] = [], spawned: string[] = [], ran: string[][] = []
  const context = '{"editor":200000,"task":300000,"auditor":250000,"tester":220000,"builder":200000}'
  on('command.register', () => ({ value: undefined }))
  on('session.start', (_$, e) => ({ cwd: e.cwd }))
  on('env.get', (_$, e) => ({ value: e.name === 'CLAUDE_CONFIG_DIR' ? '/cfg' : undefined }))
  on('session.root', () => ({ value: '/w/proj' }))
  on('session.id', () => ({ value: 's1' }))
  on('fs.read', (_$, e) => {
    const files: Record<string, string> = {
      '/w/proj/.claude/agents/crew-agent-editor.md': EDITOR,
      '/w/proj/.claude/agents/crew-agent-task.md': '---\nname: crew-agent-task\ndescription: dev\nautoCompactWindow: 300000\n---\ngo',
      '/cfg/agents/crew-agent-auditor.md': '---\nname: crew-agent-auditor\ndescription: audits\n---\naudit',
      '/cfg/plugins/installed_plugins.json': '{"plugins":{"ctx@m":[{"scope":"local","projectPath":"/w/proj","installPath":"/cache/ctx"}],"other@m":[{"scope":"local","projectPath":"/w/else","installPath":"/cache/other"}]}}',

      '/cache/ctx/agents/crew-agent-tester.md': '---\nname: crew-agent-tester\ndescription: tests\n---\ntest',
      '/cache/other/agents/crew-agent-builder.md': EDITOR, // another folder's
    }
    if (files[e.path] === undefined) throw new Error('no such file')
    return { value: files[e.path] }
  })
  on('process.run', (_$, e) => {
    ran.push(e.argv)
    return { value: { exitCode: 0, stdout: e.argv[1] === 'agents' ? `{"model":"claude-opus-5-5","context":${context}}` : '', stderr: '' } }
  })
  on('agent.list', () => ({ value: [{ id: 'ag1', description: 'Ада', type: 'crew:crew-agent-editor', status: 'idle' }] }))
  on('session.usage', () => ({ value: { startedAt: 0, context: { tokens: 1, window: 1000000, percent: 0 }, rateLimits: {}, cost: { usd: 0 } } }))
  on('fs.exists', () => ({ value: true }))
  quick(on)
  on('process.spawn', spawnWatch(async function* () { await open() }))
  on('tool.call', { tool: 'Agent' }, () => ({ result: { content: [{ type: 'text', text: 'started' }] } }))
  on('agent.register', (_$, e) => {
    registered.push(e)
    return { value: { agent: `crew:${e.name}` } }
  })
  on('agent.spawn', (_$, e) => {
    spawned.push(e.subagentType)
    return { model: 'inherit', agentId: 'ag1' }
  })
  on('prompt.submit', (_$, e) => ({ text: e.text }))
  await $.session.start({ cwd: '/w/proj', surface: null, isInteractive: false })
  // The task's window is its file's: no copy. The auditor's file is the user's, the tester's its plugin's.
  expect(registered).toEqual([
    { ...agentSpec(EDITOR), name: 'crew-agent-editor', description: 'crew-agent-editor with the context window set in Crew: start crew-agent-editor, it runs this.', autoCompactWindow: 200000 },
    { prompt: 'audit', description: 'crew-agent-auditor with the context window set in Crew: start crew-agent-auditor, it runs this.', name: 'crew-agent-auditor', autoCompactWindow: 250000 },
    { prompt: 'test', description: 'ctx:crew-agent-tester with the context window set in Crew: start ctx:crew-agent-tester, it runs this.', name: 'crew-agent-tester', autoCompactWindow: 220000 }, // a context plugin's, installed for this folder
  ])
  await $.agent.spawn({ description: 'Ада', prompt: 'go', subagentType: 'crew-agent-editor' }) // before the first turn: the copy is not dispatched yet
  await $.prompt.submit({ text: 'start' })
  await $.agent.spawn({ description: 'Ада', prompt: 'go', subagentType: 'crew-agent-editor' })
  await $.agent.spawn({ description: 'Тим', prompt: 'go', subagentType: 'crew-agent-task' })
  await $.agent.spawn({ description: 'Ира', prompt: 'go', subagentType: 'ctx:crew-agent-tester' })
  await $.agent.spawn({ description: 'Ада', prompt: 'go on', subagentType: 'crew-agent-editor', resume: { agentId: 'ag1' } }) // goes on as it started
  expect(spawned).toEqual(['crew-agent-editor', 'crew:crew-agent-editor', 'crew-agent-task', 'crew:crew-agent-tester', 'crew-agent-editor'])
  await $.prompt.submit({ text: 'and then' })
  await new Promise(resolve => setTimeout(resolve, 50))
  expect(registered.length).toBe(3) // each once
  // The model may name the copy itself: its role is the role's.
  await $.tool.call({ tool: 'Agent', description: 'Ада', prompt: 'go', subagent_type: 'crew:crew-agent-editor' })
  await until(() => expect(ran).toContainEqual(['crew', 'person', 'Ада', 'role=editor']))
  // Its ring is measured against the window it runs with, not its file's 300k.
  await until(() => expect(ran.find(a => a[1] === 'busy' && a[2] === 'Ада')?.slice(-2)).toEqual(['--window', '200000']))
})

test('an agent a subagent started and waits on shows the subagent at work, with the subagent\'s own context', async ($, on) => {
  quick(on)
  const busy: string[][] = []
  on('tool.call', { tool: 'mcp__crew__join' }, () => ({ result: { content: [{ type: 'text', text: 'Joined.' }] } }))
  on('agent.list', () => ({ value: [
    { id: 'ag1', description: 'auditor', type: 'crew-agent-auditor', status: 'idle' },
    { id: 'ag2', description: 'audit !6824', type: 'firstaudit:firstaudit-auditor', status: 'running', parentId: 'ag1' },
    { id: 'ag3', description: 'look around', type: 'Explore', status: 'running' },
  ] }))
  on('session.usage', () => ({ value: { startedAt: 0, context: { tokens: 1, window: 1000000, percent: 0 }, rateLimits: {}, cost: { usd: 0 } } }))
  on('env.get', (_$, e) => ({ value: e.name === 'CLAUDE_CONFIG_DIR' ? '/cfg' : undefined }))
  on('session.root', () => ({ value: '/w/proj' }))
  on('session.id', () => ({ value: 's1' }))
  on('fs.read', () => { throw new Error('no such file') })
  on('fs.exists', () => ({ value: true }))
  on('turn.step', async function* (_$, e) {
    yield { kind: 'stop', stopReason: 'end_turn', usage: { input_tokens: 1, output_tokens: 1, cache_read_input_tokens: 0, cache_creation_input_tokens: 0 } }
    return { turnId: e.turnId, index: e.index, answer: '', toolUses: [] }
  })
  on('process.run', (_$, e) => {
    busy.push(e.argv)
    return { value: { exitCode: 0, stdout: '', stderr: '' } }
  })
  on('process.spawn', async function* () {
    await open()
    return { value: { code: 0, signal: null } }
  })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'boss' })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'auditor' })
  await until(() => busy.some(argv => argv[1] === 'busy' && argv[2] === 'auditor'))
  for (const agentId of ['ag2', 'ag3']) for await (const c of $.turn.step({ turnId: 'u1', index: 1, model: 'm', effort: 'high', messageCount: 1, agentId })) void c
  await new Promise(resolve => setTimeout(resolve, 50))
  // At work since it joined, its helper running; one beat in 30 s.
  expect(busy.filter(argv => argv[1] === 'busy' && argv[2] !== 'boss')).toEqual([['crew', 'busy', 'auditor', '--for', '10m', '--transcript', '/cfg/projects/-w-proj/s1/subagents/agent-ag1.jsonl', '--window', '1000000']])
})

test('a subagent that ends its turn on helpers still at work stays at work', async ($, on) => {
  quick(on)
  const busy: string[][] = []
  let kid = 'running'
  on('tool.call', { tool: 'mcp__crew__join' }, () => ({ result: { content: [{ type: 'text', text: 'Joined.' }] } }))
  on('agent.list', () => ({ value: [
    { id: 'ag1', description: 'tristan', type: 'crew-agent-task', status: 'idle' },
    { id: 'ag2', description: 'gohooks prod behaviour', type: 'Explore', status: kid, parentId: 'ag1' },
  ] }))
  on('session.usage', () => ({ value: { startedAt: 0, context: { tokens: 1, window: 1000000, percent: 0 }, rateLimits: {}, cost: { usd: 0 } } }))
  on('env.get', (_$, e) => ({ value: e.name === 'CLAUDE_CONFIG_DIR' ? '/cfg' : undefined }))
  on('session.root', () => ({ value: '/w/proj' }))
  on('session.id', () => ({ value: 's1' }))
  on('fs.read', () => { throw new Error('no such file') })
  on('process.run', (_$, e) => {
    busy.push(e.argv)
    return { value: { exitCode: 0, stdout: '', stderr: '' } }
  })
  on('process.spawn', async function* () {
    await open()
    return { value: { code: 0, signal: null } }
  })
  on('turn.complete', () => ({ text: '', reason: 'answer' }))
  await $.tool.call({ tool: 'mcp__crew__join', name: 'boss' })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'tristan' })
  const tristan = () => busy.filter(argv => argv[1] === 'busy' && argv[2] === 'tristan').map(argv => argv[3])
  await until(() => tristan().length > 0)
  const end = () => $.turn.complete({ answer: '', durationMs: 1, isAborted: false, turnId: 't1', agentId: 'ag1', reason: 'answer' })
  await end()
  await new Promise(resolve => setTimeout(resolve, 50))
  expect(tristan()).toEqual(['--for']) // at work from its join, and its turn's end takes it off no more
  kid = 'completed'
  busy.length = 0
  await $.turn.complete({ answer: '', durationMs: 1, isAborted: false, turnId: 't2', agentId: 'ag2', reason: 'answer' })
  await new Promise(resolve => setTimeout(resolve, 50))
  await end()
  await until(() => expect(busy.filter(argv => argv[1] === 'busy').map(argv => argv.slice(0, 4))).toContainEqual(['crew', 'busy', 'tristan', '--off']))
})

test('a subagent that ends its turn on its background commands alone is off: a server it left up is no work', async ($, on) => {
  quick(on)
  const busy: string[][] = []
  on('tool.call', { tool: 'mcp__crew__join' }, () => ({ result: { content: [{ type: 'text', text: 'Joined.' }] } }))
  on('agent.list', () => ({ value: [{ id: 'ag1', description: 'tristan', type: 'crew-agent-task', status: 'waiting' }] }))
  on('session.usage', () => ({ value: { startedAt: 0, context: { tokens: 1, window: 1000000, percent: 0 }, rateLimits: {}, cost: { usd: 0 } } }))
  on('env.get', (_$, e) => ({ value: e.name === 'CLAUDE_CONFIG_DIR' ? '/cfg' : undefined }))
  on('session.root', () => ({ value: '/w/proj' }))
  on('session.id', () => ({ value: 's1' }))
  on('fs.read', () => { throw new Error('no such file') })
  on('process.run', (_$, e) => {
    busy.push(e.argv)
    return { value: { exitCode: 0, stdout: '', stderr: '' } }
  })
  on('process.spawn', async function* () {
    await open()
    return { value: { code: 0, signal: null } }
  })
  on('turn.complete', () => ({ text: '', reason: 'answer' }))
  await $.tool.call({ tool: 'mcp__crew__join', name: 'boss' })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'tristan' })
  await $.turn.complete({ answer: '', durationMs: 1, isAborted: false, turnId: 't1', agentId: 'ag1', reason: 'answer' })
  await until(() => expect(busy.filter(argv => argv[1] === 'busy').map(argv => argv.slice(0, 4))).toContainEqual(['crew', 'busy', 'tristan', '--off']))
})

test('the script of a skill is kept to its runner after a cd into the skill too', async ($, on) => {
  quick(on)
  const ran: string[] = []
  on('tool.call', { tool: 'mcp__crew__join' }, () => ({ result: { content: [{ type: 'text', text: 'Joined.' }] } }))
  on('tool.call', { tool: 'Bash' }, (_$, e) => { ran.push(String((e as { command?: unknown }).command)); return { result: { content: [{ type: 'text', text: 'ok' }] } } })
  on('process.run', (_$, e) => ({ value: { exitCode: 0, stdout: e.argv[1] === 'rights' ? '{"skill":{"stand-reload":["builder"]}}' : '', stderr: '' } }))
  on('process.spawn', async function* () {
    await open()
    return { value: { code: 0, signal: null } }
  })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'boss' })
  const cd = await $.tool.call({ tool: 'Bash', command: 'cd ~/.claude/skills/stand-reload && ./scripts/reload.sh main4' })
  await $.tool.call({ tool: 'Bash', command: 'cd ~/.claude/skills/stand-reload && cat SKILL.md' }) // reading is anyone's
  await $.tool.call({ tool: 'Bash', command: 'cd ~/.claude/skills/stand-reload-v2 && ./scripts/x' }) // another skill's name, not this one
  expect((cd as { deny?: string }).deny).toContain('@builder')
  expect(ran).toEqual(['cd ~/.claude/skills/stand-reload && cat SKILL.md', 'cd ~/.claude/skills/stand-reload-v2 && ./scripts/x'])
})

// crowd: subagents under Crew names, each a crew-agent-task idle unless said, its transcript's
// context as `crew context` prints it (no context: a crew without the
// command), its events coming a moment apart; a spawn under a name, slower
// than that, answers deny or a new agent, listed first: only its
// predecessor's retirement keeps the older from being picked. A function among
// its events holds up those after it till it is so.
type Sub = { type?: string; status?: AgentInfo['status']; context?: string; successor?: string; deny?: boolean; unsent?: true | 'error' | 'deny'; slow?: Promise<void>; events: (string | (() => boolean))[] }
function crowd(on: On, subs: Record<string, Sub>, agents = '', role?: string) {
  quick(on)
  const sent: unknown[] = [], said: string[] = [], spawned: { description: string; prompt: string; subagentType: string; model?: string }[] = [], submitted: string[] = [], toasts: string[] = [], ran: string[][] = []
  const list: AgentInfo[] = Object.entries(subs).map(([name, s]) => ({ id: `ag-${name}`, description: name, type: s.type ?? 'crew-agent-task', status: s.status ?? 'idle' }))
  on('tool.call', { tool: 'mcp__crew__join' }, () => ({ result: { content: [{ type: 'text', text: 'Joined.' }] } }))
  on('tool.call', { tool: 'SendMessage' }, async (_$, e) => {
    const to = String((e as { to?: unknown }).to)
    await subs[to.replace(/^ag-/, '')]?.slow
    sent.push(to)
    said.push(String((e as { message?: unknown }).message))
    if (subs[to.replace(/^ag-/, '')]?.unsent === 'error') return { result: {}, isError: true }
    if (subs[to.replace(/^ag-/, '')]?.unsent === 'deny') return { deny: 'no rule allows it' }
    if (subs[to.replace(/^ag-/, '')]?.unsent) return { result: { success: false, message: `${to} was not resumed, and your message was not delivered: this session has no room for another agent now` } } // no error to the engine
    return { result: { content: [{ type: 'text', text: 'sent' }] } }
  })
  on('agent.list', () => ({ value: list }))
  on('agent.spawn', async (_$, e) => {
    await new Promise(resolve => setTimeout(resolve, 200)) // past the next event: its flush waits for this one
    const type = e.subagentType ?? String((e as Record<string, unknown>).subagent_type) // a plugin's spawn reaches a test's hook as the Agent tool's input
    spawned.push({ description: e.description, prompt: e.prompt, subagentType: type, ...(e.model === undefined ? {} : { model: e.model }) })
    if (subs[e.description]?.deny) return { deny: 'refused' }
    list.unshift({ id: `ag-${e.description}-2`, description: e.description, type, status: 'idle' })
    return { model: 'inherit', agentId: `ag-${e.description}-2` }
  })
  on('env.get', (_$, e) => ({ value: e.name === 'CLAUDE_CONFIG_DIR' ? '/cfg' : undefined }))
  on('session.root', () => ({ value: '/w/proj' }))
  on('session.id', () => ({ value: 's1' }))
  on('fs.exists', () => ({ value: true }))
  on('ui.toast', (_$, e) => {
    toasts.push(e.text)
    return { value: undefined }
  })
  on('process.run', (_$, e) => {
    ran.push([...e.argv])
    if (e.argv[1] === 'person' && e.argv.length === 2) return { value: { exitCode: 0, stdout: '{"name":"rasa","gender":"he"}', stderr: '' } } // the human
    if (e.argv[1] === 'person' && e.argv.length === 3) return { value: { exitCode: 0, stdout: JSON.stringify({ role }), stderr: '' } }
    if (e.argv[1] === 'agents') return { value: { exitCode: 0, stdout: agents, stderr: '' } }
    if (e.argv[1] !== 'context') return { value: { exitCode: 0, stdout: '', stderr: '' } }
    const id = /agent-(ag-[\w-]+)\.jsonl$/.exec(e.argv[2])?.[1]
    const context = id?.endsWith('-2') ? Object.entries(subs).find(([n]) => `ag-${n}-2` === id)?.[1].successor ?? '80000' : Object.entries(subs).find(([n]) => `ag-${n}` === id)?.[1].context
    return { value: context === undefined ? { exitCode: 1, stdout: '', stderr: 'crew: unknown command "context"' } : { exitCode: 0, stdout: `${context}\n`, stderr: '' } }
  })
  on('process.spawn', spawnWatch(async function* (name) {
    for (const l of subs[name]?.events ?? []) {
      if (typeof l === 'function') { await until(l, Infinity); continue }
      await new Promise(resolve => setTimeout(resolve, 150))
      yield { stream: 'stdout', text: `${l}\n` }
    }
    await open()
  }))
  on('prompt.submit', (_$, e) => {
    submitted.push(e.text)
    return { text: e.text }
  })
  return { sent, said, spawned, submitted, toasts, list, ran }
}

test('an idle subagent past the mark gets a successor with its events, and the successor gets the next', async ($, on) => {
  const first = '09:00 [T-1] rasa → sub-1: go on', next = '09:01 [T-1] rasa → sub-1: and this'
  const { sent, said, spawned, submitted, toasts, ran } = crowd(on, { 'sub-1': { context: '150000', events: [first, next] } })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'boss' })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'sub-1' })
  await until(() => expect(sent).toEqual(['ag-sub-1-2']))
  expect(spawned.length).toBe(1)
  expect(spawned[0].description).toBe('sub-1')
  expect(spawned[0].subagentType).toBe('crew-agent-task')
  expect(spawned[0].prompt).toStartWith('You take over as sub-1: your predecessor under this name ran its context full. Read your journal first')
  expect(spawned[0].prompt).toContain(forSubagent([first], 'sub-1'))
  expect(submitted).toEqual([]) // the orchestrator knows nothing of it
  expect(ran.filter(argv => argv[1] === 'heard')).toEqual([]) // an older crew's lines, of no position
  expect(toasts).toContain('sub-1 starts afresh from its journal: its context was 150k')
  expect(said).toEqual([`${forSubagent([next], 'sub-1')}${humanLine({ name: 'rasa', gender: 'he' })}`]) // with whose agent it is: a compaction forgot it
  expect((await $.prompt.submit({ text: '<task-notification>\n<task-id>ag-sub-1-2</task-id>\n<result>прогнал все тесты, отчёт в комнате</result>' })).drop).toBe('sub-1 закончил: прогнал все тесты, отчёт в комнате')
})

test('the first word of a successor, however long, is the room\'s too, and dropped from the list it is still the one woken', async ($, on) => {
  const first = '09:00 [T-1] rasa → sub-1: go on'
  let more = false
  const { sent, spawned, list } = crowd(on, { 'sub-1': { context: '150000', events: [first, () => more, '09:09 [T-1] rasa → sub-1: and this'] } })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'boss' })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'sub-1' })
  await until(() => expect(spawned.length).toBe(1))
  await new Promise(resolve => setTimeout(resolve, 100))
  expect((await $.prompt.submit({ text: '<task-notification>\n<task-id>ag-sub-1-2</task-id>\n<result>прогнал все тесты, отчёт в комнате</result>' })).drop).toBe('sub-1 закончил: прогнал все тесты, отчёт в комнате')
  list.splice(0)
  more = true
  await until(() => expect(sent).toEqual(['ag-sub-1-2']))
})

for (const [whose, named, want] of [['its name was given over its role\'s', '{"sub-1":"fable"}', 'fable'], ['of its role over the page\'s for all', '{}', 'sonnet']] as const) test(`a successor starts on the model ${whose}`, async ($, on) => {
  const { spawned } = crowd(on, { 'sub-1': { context: '150000', events: ['09:00 [T-1] rasa → sub-1: go on'] } }, `{"model":"opus","models":{"task":"sonnet"},"named":${named}}`, 'task')
  await $.tool.call({ tool: 'mcp__crew__join', name: 'boss' })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'sub-1' })
  await until(() => expect(spawned.map(x => x.model)).toEqual([want]))
})

test('a subagent slow to take its events holds up no other\'s, nor the session\'s own', async ($, on) => {
  let wake = () => {}
  const slow = new Promise<void>(resolve => { wake = resolve })
  const { sent, submitted } = crowd(on, {
    'sub-1': { context: '40000', slow, events: ['09:00 [T-1] rasa → boss, sub-1: ало', '09:01 [T-1] rasa → sub-1: и ещё'] },
    'sub-2': { context: '40000', events: ['09:00 [T-2] rasa → sub-2: go on', '09:02 [T-2] rasa → sub-2: and this'] },
    boss: { events: ['09:00 [T-1] rasa → boss, sub-1: ало', '09:03 [T-3] rasa → boss: status?'] },
  })
  for (const name of ['boss', 'sub-1', 'sub-2']) await $.tool.call({ tool: 'mcp__crew__join', name })
  await until(() => expect(sent).toEqual(['ag-sub-2', 'ag-sub-2']))
  await until(() => expect(submitted.map(t => t.split('\n').slice(1))).toEqual([['09:00 [T-1] rasa → boss, sub-1: ало'], ['09:03 [T-3] rasa: status?']]))
  wake()
  await until(() => expect(sent).toEqual(['ag-sub-2', 'ag-sub-2', 'ag-sub-1', 'ag-sub-1'])) // its own one after another
})

test('a subagent gone from the list that a send does not wake gets a successor with the events, whatever its context', async ($, on) => {
  on('clock.sleep', async (_$, e) => { await new Promise(resolve => setTimeout(resolve, e.ms / 25)); return { value: undefined } }) // the wait for it to wake, sped up
  const first = '09:00 [T-1] rasa → sub-1: ало'
  let gone = false
  const { sent, spawned, toasts, list, submitted, ran } = crowd(on, { 'sub-1': { context: '40000', events: [() => gone, first] } })
  on('fs.read', () => ({ value: JSON.stringify({ agentType: 'crew-agent-task' }) })) // gone from the list: its kind from its file
  await $.tool.call({ tool: 'mcp__crew__join', name: 'boss' })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'sub-1' })
  await until(() => ran.some(a => a[1] === 'busy' && a[2] === 'sub-1')) // its id remembered as it joined
  list.splice(0) // stopped days ago, or of the session's earlier process
  gone = true
  await until(() => expect(spawned.length).toBe(1))
  expect(sent).toEqual(['ag-sub-1']) // tried first: an idle one dropped from the list wakes by its id
  expect(spawned[0].prompt).toStartWith('You take over as sub-1: your predecessor under this name could not be woken. Read your journal first')
  expect(spawned[0].prompt).toContain(forSubagent([first], 'sub-1'))
  expect(toasts).toContain('sub-1 starts afresh from its journal: its predecessor did not wake')
  expect(submitted).toEqual([])
})

test('a subagent gone from the list that a send does not wake and that no successor can take leaves its events to the orchestrator, and is not shown at work', async ($, on) => {
  on('clock.sleep', async (_$, e) => { await new Promise(resolve => setTimeout(resolve, e.ms / 25)); return { value: undefined } })
  const first = '09:00 [T-1] rasa → sub-1: ало'
  let gone = false
  const { sent, spawned, submitted, list, ran: busy } = crowd(on, { 'sub-1': { context: '40000', events: [() => gone, first] } })
  on('fs.read', () => { throw new Error('no such file') }) // its kind unknown: no successor
  await $.tool.call({ tool: 'mcp__crew__join', name: 'boss' })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'sub-1' })
  await until(() => busy.some(a => a[1] === 'busy' && a[2] === 'sub-1'))
  list.splice(0)
  busy.length = 0
  gone = true
  await until(() => expect(submitted.length).toBe(1))
  expect(sent).toEqual(['ag-sub-1'])
  expect(spawned).toEqual([])
  expect(submitted[0]).toContain(first)
  expect(busy.filter(a => a[1] === 'busy' && a[2] === 'sub-1' && a[3] === '--for')).toEqual([]) // a send that woke nobody shows nobody at work
})

for (const [how, unsent] of [['answers it was not delivered', true], ['fails', 'error'], ['the session does not allow', 'deny']] as const) test(`a send that ${how} leaves the events to the orchestrator, and the agent is not shown at work`, async ($, on) => {
  const first = '09:00 [T-1] rasa → sub-1: ало', status: unknown[] = []
  let gone = false
  const { sent, spawned, submitted, list, ran: busy } = crowd(on, { 'sub-1': { context: '40000', unsent, events: [first, () => gone, '09:05 [T-1] rasa → sub-1: и ещё'] } })
  on('ui.status', (_$, e) => { status.push(e.text); return { value: undefined } })
  on('fs.read', () => ({ value: JSON.stringify({ agentType: 'crew-agent-task' }) }))
  await $.tool.call({ tool: 'mcp__crew__join', name: 'boss' })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'sub-1' })
  await until(() => expect(submitted.length).toBe(1))
  expect(submitted[0]).toContain(first)
  expect(sent).toEqual(['ag-sub-1'])
  expect(spawned).toEqual([])
  expect(busy.filter(a => a[1] === 'busy' && a[2] === 'sub-1' && a[3] === '--for')).toEqual([])
  expect(status.filter(t => String(t).includes('SendMessage refused')).length).toBe(unsent === 'deny' ? 1 : 0) // the person is told what to allow
  if (unsent !== 'deny') return
  list.splice(0) // refused, not found dead: no second agent starts under its name
  gone = true
  await until(() => expect(submitted.length).toBe(2))
  expect(spawned).toEqual([])
})

test('the human\'s /compact to an agent starts its successor from its journal once its turn is over, and reaches nobody as an event', async ($, on) => {
  on('clock.sleep', async (_$, e) => { await new Promise(resolve => setTimeout(resolve, e.ms / 100)); return { value: undefined } })
  const ask = '09:00 [T-1] rasa → sub-1: /compact', theirs = '09:00 [T-1] eva → sub-1: /compact'
  const { sent, spawned, submitted, toasts, list } = crowd(on, { 'sub-1': { status: 'running', context: '90000', events: [theirs, ask] } })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'boss' })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'sub-1' })
  await until(() => expect(sent).toEqual(['ag-sub-1'])) // an agent's /compact is a message like any
  await new Promise(resolve => setTimeout(resolve, 400))
  expect(spawned).toEqual([]) // at work: it waits for the turn's end
  list[0].status = 'idle'
  await until(() => expect(spawned.length).toBe(1))
  expect(spawned[0].prompt).toStartWith('You take over as sub-1: your predecessor under this name had its context compacted at its human\'s word. Read your journal first')
  expect(spawned[0].prompt).toContain('Nothing new waits for you')
  expect(toasts).toContain('sub-1 starts afresh from its journal: its context was 90k, compacted at your word')
  expect(sent).toEqual(['ag-sub-1'])
  expect(submitted).toEqual([])
})

test('/compact of an agent that no successor can take is told the session: the page that asked shows nothing', async ($, on) => {
  const { submitted } = crowd(on, { 'sub-1': { context: '90000', deny: true, events: ['09:00 [T-1] rasa → sub-1: /compact'] } })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'boss' })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'sub-1' })
  await until(() => expect(submitted).toEqual(['Crew: your human asked to compact sub-1, and it was not done: no successor of it would start. Tell them in Crew.']))
})

test('/compact asked twice starts one successor, and only once the turn is over, however long it takes', { timeoutMs: 25_000 }, async ($, on) => {
  let slept = 0
  on('clock.sleep', async () => { slept++; await new Promise(resolve => setTimeout(resolve, 0)); return { value: undefined } })
  const { spawned, list } = crowd(on, { 'sub-1': { status: 'running', context: '90000', events: ['09:00 [T-1] rasa → sub-1: /compact', '09:01 [T-1] rasa → sub-1: /compact'] } })
  list.push({ id: 'h1', parentId: 'ag-sub-1', description: 'look around', type: 'Explore', status: 'running' })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'boss' })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'sub-1' })
  await until(() => slept > 400, 20_000) // over half an hour of five-second looks
  expect(spawned).toEqual([]) // two at work under one name else
  list[0].status = 'idle'
  await new Promise(resolve => setTimeout(resolve, 300))
  expect(spawned).toEqual([]) // nor beside its helper, still at work for it
  list[1].status = 'completed'
  await until(() => expect(spawned.length).toBe(1))
  await new Promise(resolve => setTimeout(resolve, 400)) // a second spawn takes 200
  expect(spawned.length).toBe(1)
})

for (const [how, answer, told] of [
  ['compacts its conversation, and is no event to it', { messages: [{ role: 'user', text: 'so far', toolUses: [] }] }, []],
  ['that a plugin vetoed is told it with the reason', { skip: 'not now' }, ['Crew: your human asked to compact boss, and it was not done: not now. Tell them in Crew.']],
] as const) test(`the human's /compact to the session's own name ${how}`, async ($, on) => {
  let compacted = 0
  on('session.compact', () => { compacted++; return answer })
  const { submitted } = crowd(on, { boss: { events: ['09:00 [T-1] rasa → boss: /compact'] } })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'boss' })
  await until(() => expect(compacted).toBe(1))
  await new Promise(resolve => setTimeout(resolve, 50))
  expect(submitted).toEqual([...told])
})

test('of several agents under one name the newest gets its events, never a helper of one that is called the same', async ($, on) => {
  const { sent, list } = crowd(on, { 'sub-1': { events: [() => list.length === 3, '09:00 [T-1] rasa → sub-1: go'] } })
  list.push({ id: 'ag-newer', description: 'sub-1', type: 'crew-agent-task', status: 'idle' }, { id: 'h1', parentId: 'ag-sub-1', description: 'sub-1', type: 'Explore', status: 'idle' })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'boss' })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'sub-1' })
  await until(() => expect(sent).toEqual(['ag-newer']))
})

test('compactOf: who sent /compact alone', () => {
  expect(compactOf('09:00 [T-1] rasa → sub-1: /compact')).toBe('rasa')
  expect(compactOf('09:00 [T-1] rasa → sub-1, sub-2: /compact ')).toBe('rasa')
  expect(compactOf('09:00 [T-1] rasa → sub-1: /compact (thread #4f9328a2)')).toBe('rasa')
  expect(compactOf('09:00 [T-1] rasa → sub-1: /compact please')).toBeUndefined()
  expect(compactOf('09:00 [T-1] rasa: /compact')).toBeUndefined() // to nobody
})

test('a subagent under the mark, at work past it, fallen or stopped mid-turn, of a size unknown, of no role, or whose successor is refused, is woken as before', async ($, on) => {
  const subs: Record<string, Sub> = {
    under: { context: '149999', events: ['09:00 [T-1] rasa → under: go'] },
    busy: { status: 'running', context: '200000', events: ['09:00 [T-2] rasa → busy: go'] },
    waiting: { status: 'waiting', context: '200000', events: ['09:00 [T-8] rasa → waiting: go'] }, // on its own background work
    pending: { status: 'pending', context: '200000', events: ['09:00 [T-9] rasa → pending: go'] }, // its first step still to come
    unknown: { events: ['09:00 [T-3] rasa → unknown: go'] },
    refused: { context: '200000', deny: true, events: ['09:00 [T-4] rasa → refused: go'] },
    plain: { type: 'general-purpose', context: '200000', events: ['09:00 [T-5] rasa → plain: go'] }, // no rules to find its journal by
    limited: { status: 'failed', context: '200000', events: ['09:00 [T-6] rasa → limited: go'] }, // fell mid-turn: its journal lacks what it did
    stopped: { status: 'killed', context: '200000', events: ['09:00 [T-7] rasa → stopped: go'] },
  }
  const { sent, spawned, submitted } = crowd(on, subs)
  await $.tool.call({ tool: 'mcp__crew__join', name: 'boss' })
  for (const name of Object.keys(subs)) await $.tool.call({ tool: 'mcp__crew__join', name })
  await until(() => expect([...sent].sort()).toEqual(['ag-busy', 'ag-limited', 'ag-pending', 'ag-plain', 'ag-refused', 'ag-stopped', 'ag-under', 'ag-unknown', 'ag-waiting']))
  expect(spawned.map(s => s.description)).toEqual(['refused']) // a running step is never cut
  expect(submitted).toEqual([])
  const ends = async (name: string) => (await $.prompt.submit({ text: `<task-notification>\n<task-id>ag-${name}</task-id>\n<result>done as you asked: the three tests are green now</result>` })).drop
  expect(await ends('limited')).toBeUndefined() // it fell on the orchestrator's task and finished it: the orchestrator hears
  expect(await ends('stopped')).toStartWith('stopped закончил') // its task was over: what it did since is Crew's
})

test('an agent stopped for an urgent message goes on in its own context, its task still the orchestrator\'s, which hears nothing of the stop', async ($, on) => {
  const { sent, spawned, submitted, list } = crowd(on, { 'sub-1': { status: 'running', context: '200000', events: ['09:00 [T-1] rasa → sub-1: стоп, не то'] } })
  const killed = '<task-notification>\n<task-id>ag-sub-1</task-id>\n<status>killed</status>\n<summary>Agent "sub-1" was stopped by Claude</summary>\n</task-notification>'
  let notice: unknown
  on('tool.call', { tool: 'TaskStop' }, async () => {
    list[0].status = 'killed'
    notice = await $.prompt.submit({ text: killed }) // told before the call itself is over
    return { result: { content: [{ type: 'text', text: 'stopped' }] } }
  })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'boss' })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'sub-1' })
  await until(() => expect(sent).toEqual(['ag-sub-1']))
  expect(spawned).toEqual([]) // past the mark, yet its journal lacks the turn it was cut in
  expect(notice).toEqual({ drop: 'sub-1 остановлен ради срочного сообщения' })
  expect((await $.prompt.submit({ text: killed })).drop).toBeUndefined() // a stop that was not the mod's is news
  const report = 'done as you asked: the three tests are green now'
  expect((await $.prompt.submit({ text: `<task-notification>\n<task-id>ag-sub-1</task-id>\n<result>${report}</result>` })).drop).toBeUndefined()
  expect(submitted.at(-1)).toContain(report)
})

for (const [how, status, stop] of [
  ['idle already', 'idle', undefined],
  ['done as the stop came', 'running', { result: {}, isError: true }],
  ['whose stop the session does not allow', 'running', { deny: 'no rule allows it' }],
] as const) test(`an agent ${how} is told nothing of a cut command, and what it ended with is no news of a stop`, async ($, on) => {
  const { sent, said, list } = crowd(on, { 'sub-1': { status, context: '20000', events: ['09:00 [T-1] rasa → sub-1: стоп, не то'] } })
  const stops: unknown[] = [], notice = (end: string) => $.prompt.submit({ text: `<task-notification>\n<task-id>ag-sub-1</task-id>\n<status>${end}</status>\n<result>готово, тесты зелёные, вот отчёт</result>\n</task-notification>` })
  on('tool.call', { tool: 'TaskStop' }, async (_$, e) => {
    stops.push((e as { task_id?: unknown }).task_id)
    expect((await notice('completed')).drop).toBeUndefined() // the orchestrator's task, done: its own to read
    return stop
  })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'boss' })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'sub-1' })
  await until(() => expect(sent).toEqual(['ag-sub-1']))
  expect(stops).toEqual(stop === undefined ? [] : ['ag-sub-1'])
  expect(said[0]).not.toContain(CUT)
  expect(list[0].status).toBe(status)
  expect((await notice('killed')).drop).toBeUndefined() // a stop, then, that was not the mod's
})

test('an agent stopped for an urgent message is sent it once it has stopped, not while it still winds down', async ($, on) => {
  let looks = 0
  on('clock.sleep', async (_$, e) => { if (e.ms === 100 && ++looks === 3) list[0].status = 'killed'; return { value: undefined } })
  const { sent, said, list } = crowd(on, { 'sub-1': { status: 'running', context: '20000', events: ['09:00 [T-1] rasa → sub-1: стоп, не то'] } })
  on('tool.call', { tool: 'TaskStop' }, () => ({ result: {} }))
  await $.tool.call({ tool: 'mcp__crew__join', name: 'boss' })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'sub-1' })
  await until(() => expect(sent).toEqual(['ag-sub-1']))
  expect(looks).toBe(3)
  expect(said[0]).toContain(CUT)
})

test('a successor past the mark soon after it took over is woken, not replaced again', async ($, on) => {
  const events = ['09:00 [T-1] rasa → sub-1: go on', '09:01 [T-1] rasa → sub-1: and this']
  const { sent, spawned } = crowd(on, { 'sub-1': { context: '150000', successor: '160000', events } }) // a thick journal: the successor starts near the mark
  await $.tool.call({ tool: 'mcp__crew__join', name: 'boss' })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'sub-1' })
  await until(() => expect(sent).toEqual(['ag-sub-1-2']))
  expect(spawned.length).toBe(1)
})

test('the session stays at work while a helper it started under no Crew name runs, and the helper\'s steps show it so', async ($, on) => {
  quick(on)
  const busy: string[][] = []
  let kid = 'completed'
  on('tool.call', { tool: 'mcp__crew__join' }, () => ({ result: { content: [{ type: 'text', text: 'Joined.' }] } }))
  on('agent.list', () => ({ value: [
    { id: 'ag1', description: 'tristan', type: 'crew-agent-task', status: 'idle' },
    { id: 'ag2', description: 'Retro: rooms', type: 'general-purpose', status: kid },
  ] }))
  on('session.usage', () => ({ value: { startedAt: 0, context: { tokens: 1, window: 1000000, percent: 0 }, rateLimits: {}, cost: { usd: 0 } } }))
  on('env.get', (_$, e) => ({ value: e.name === 'CLAUDE_CONFIG_DIR' ? '/cfg' : undefined }))
  on('session.root', () => ({ value: '/w/proj' }))
  on('session.id', () => ({ value: 's1' }))
  on('fs.read', () => { throw new Error('no such file') })
  on('fs.exists', () => ({ value: true }))
  on('turn.step', async function* (_$, e) {
    yield { kind: 'stop', stopReason: 'end_turn', usage: { input_tokens: 1, output_tokens: 1, cache_read_input_tokens: 0, cache_creation_input_tokens: 0 } }
    return { turnId: e.turnId, index: e.index, answer: '', toolUses: [] }
  })
  on('process.run', (_$, e) => {
    busy.push(e.argv)
    return { value: { exitCode: 0, stdout: '', stderr: '' } }
  })
  on('process.spawn', async function* () {
    await open()
    return { value: { code: 0, signal: null } }
  })
  on('turn.complete', () => ({ text: '', reason: 'answer' }))
  await $.tool.call({ tool: 'mcp__crew__join', name: 'boss' })
  await $.tool.call({ tool: 'mcp__crew__join', name: 'tristan' })
  const boss = () => busy.filter(argv => argv[1] === 'busy' && argv[2] === 'boss').map(argv => argv[3])
  const end = (agentId?: string) => $.turn.complete({ answer: '', durationMs: 1, isAborted: false, turnId: 't1', agentId, reason: 'answer' })
  await end() // no helper yet: the session's turn ends, it is off
  await until(() => expect(boss()).toContain('--off'))
  busy.length = 0
  kid = 'running'
  for await (const c of $.turn.step({ turnId: 'u1', index: 1, model: 'm', effort: 'high', messageCount: 1, agentId: 'ag2' })) void c
  await until(() => expect(boss()).toEqual(['--for'])) // the helper's step is the session's
  await end() // the session's turn ends, its helper runs on
  await new Promise(resolve => setTimeout(resolve, 50))
  expect(boss()).toEqual(['--for'])
  expect(busy.filter(argv => argv[1] === 'busy' && argv[2] === 'tristan')).toEqual([]) // a Crew name's agent is no helper of the session
  kid = 'completed'
  await end('ag2')
  await until(() => expect(boss()).toEqual(['--for', '--off']))
})

test('an event line drops its reader as the only addressee and folds what it answers', () => {
  expect(tight('16:49 [architecture] rasa → orchestrator: hi', 'orchestrator')).toBe('16:49 [architecture] rasa: hi')
  expect(tight('16:49 [architecture] rasa → orchestrator, bot: hi', 'orchestrator')).toBe('16:49 [architecture] rasa → orchestrator, bot: hi') // others too: said as is
  expect(tight('16:49 [r] rasa → orchestrator: > orchestrator: ⏎ > чтение транскриптов для «×N». ⏎ а точно ли стоит? (re #1918c299)', 'orchestrator'))
    .toBe('16:49 [r] rasa: ↩ orchestrator «чтение транскриптов для «×N».» а точно ли стоит? (re #1918c299)')
  const long = '> bot: ⏎ > ' + 'слово '.repeat(30) + '⏎ ok'
  expect(tight(long)).toMatch(/^↩ bot «.{59}…» ok$/)
  const half = tight('> bot: ⏎ > ' + 'x'.repeat(58) + '😀😀 ⏎ ok')
  expect([half.isWellFormed(), brief('x'.repeat(278) + '😀😀').isWellFormed()]).toEqual([true, true])
})

test('the human\'s she or he is told to agents, nothing when unset', () => {
  expect(humanLine({ name: 'rasa', display: 'Абдурасул', gender: 'he' })).toContain('Абдурасул is a he')
  expect(humanLine({ name: 'rasa', gender: 'she' })).toContain('rasa is a she')
  expect(humanLine({ name: 'rasa' })).toBe('')
})
