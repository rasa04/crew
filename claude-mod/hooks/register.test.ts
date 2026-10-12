import { expect, test } from 'claude-code/testing'

import { frame, split } from './register'

test('split keeps the unfinished line for the next chunk', () => {
  expect(split('08:01 [r] a: one\n08:02 [r] b: tw')).toEqual([['08:01 [r] a: one'], '08:02 [r] b: tw'])
  expect(split('o\n\n')).toEqual([['o'], ''])
})

test('a prompt says who the events are from', () => {
  const text = frame(['08:01 [main4] app-1c → me: built'])
  expect(text.startsWith('Veche: new events for you.')).toBe(true)
  expect(text.endsWith('- 08:01 [main4] app-1c → me: built')).toBe(true)
})

test('joining starts the watch and every printed event becomes a prompt', async ($, on) => {
  const submitted: string[] = []
  on('tool.call', { tool: 'mcp__veche__join' }, () => ({ result: { content: [{ type: 'text', text: 'Joined as w-1.' }] } }))
  on('process.spawn', async function* (_$, e) {
    expect(e.argv).toEqual(['veche', 'watch', '--for', 'w-1'])
    yield { stream: 'stdout', text: '08:01 [r1] rasa → w-1: hi\n08:01 [r1] bot → w-1: ' }
    yield { stream: 'stdout', text: 'ping\n' }
    return { value: { code: 0, signal: null } }
  })
  on('prompt.submit', ($, e) => {
    submitted.push(e.text)
    return { text: e.text }
  })
  const ran = await $.tool.call({ tool: 'mcp__veche__join', name: 'w-1' })
  expect(ran.context?.at(-1)).toContain('do not start a Monitor')
  await new Promise(resolve => setTimeout(resolve, 400))
  expect(submitted).toEqual([frame(['08:01 [r1] rasa → w-1: hi', '08:01 [r1] bot → w-1: ping'])])
})

test('a second name in the session gets its own watch, and its events say whose they are', async ($, on) => {
  const submitted: string[] = []
  const spawned: string[][] = []
  on('tool.call', { tool: 'mcp__veche__join' }, () => ({ result: { content: [{ type: 'text', text: 'Joined.' }] } }))
  on('process.spawn', async function* (_$, e) {
    spawned.push(e.argv)
    if (e.argv[3] === 'sub-1') yield { stream: 'stdout', text: '09:00 [t-1] rasa → sub-1: fix it\n' }
    await new Promise(resolve => setTimeout(resolve, 200))
    return { value: { code: 0, signal: null } }
  })
  on('prompt.submit', ($, e) => {
    submitted.push(e.text)
    return { text: e.text }
  })
  await $.tool.call({ tool: 'mcp__veche__join', name: 'boss' })
  const ran = await $.tool.call({ tool: 'mcp__veche__join', name: 'sub-1' })
  expect(ran.context?.at(-1)).toContain('passes as')
  await new Promise(resolve => setTimeout(resolve, 400))
  expect(spawned).toEqual([['veche', 'watch', '--for', 'boss'], ['veche', 'watch', '--for', 'sub-1']])
  expect(submitted).toEqual([frame(['09:00 [t-1] rasa → sub-1: fix it'], ['sub-1'])])
  expect(submitted[0]).toContain('hand them to the subagent working as sub-1')
})

test('an event for several names of the session comes once, for its agents', async ($, on) => {
  const submitted: string[] = []
  const all = '16:22 [T-1] rasa → all: check it\n'
  on('tool.call', { tool: 'mcp__veche__join' }, () => ({ result: { content: [{ type: 'text', text: 'Joined.' }] } }))
  on('process.spawn', async function* (_$, e) {
    await new Promise(resolve => setTimeout(resolve, 100))
    if (e.argv[3] !== 'b-2') yield { stream: 'stdout', text: all }
    if (e.argv[3] === 'boss') yield { stream: 'stdout', text: '16:23 [ops] rasa → boss: and you\n' }
    await new Promise(resolve => setTimeout(resolve, 1000))
    if (e.argv[3] === 'b-2') yield { stream: 'stdout', text: all } // a late copy, as after a reconnect
    return { value: { code: 0, signal: null } }
  })
  on('prompt.submit', ($, e) => {
    submitted.push(e.text)
    return { text: e.text }
  })
  for (const name of ['boss', 'a-1', 'b-2']) await $.tool.call({ tool: 'mcp__veche__join', name })
  await new Promise(resolve => setTimeout(resolve, 1600))
  expect(submitted).toEqual([
    frame(['16:22 [T-1] rasa → all: check it'], ['a-1']),
    frame(['16:23 [ops] rasa → boss: and you']),
  ])
})
