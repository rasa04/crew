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
  await new Promise(resolve => setTimeout(resolve, 50))
  expect(submitted).toEqual([frame(['08:01 [r1] rasa → w-1: hi']), frame(['08:01 [r1] bot → w-1: ping'])])
})
