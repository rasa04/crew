import { expect, test as kit } from 'claude-code/testing'

import { type Act, born, live } from './lives'
import { register } from './register'

// A short life of a session (lives.ts), told act by act at its minute: what the judge finds wrong in it.
const test = (name: string, run: () => Promise<void>) => kit(name, { timeoutMs: 25_000 }, run)
const faults = async (names: number, ...acts: [number, Omit<Act, 'at'>][]) =>
  (await live({ seed: 1, names, hours: 1, acts: acts.map(([min, a]) => ({ at: min * 60_000, ...a })) }, register)).faults
const say = (who: string, to: string, text: string, on = false) => ({ do: 'say', who, to: [to], say: text, on })

test('a name is shown at work past the end of its helper, and of a second agent under it', async () => {
  const long = { do: 'long', who: 'a1', ms: 9 * 60_000 }
  expect(await faults(1, [1, { do: 'assign', who: 'a1', n: 2 }], [1.3, long], [2.5, { do: 'helper', who: 'a1', n: 1 }])).toEqual([])
  expect(await faults(1, [1, { do: 'assign', who: 'a1', n: 2 }], [1.3, long], [2.5, { do: 'second', who: 'a1', n: 1 }])).toEqual([])
  expect(await faults(1, [1, { do: 'long', who: 'boss', ms: 9 * 60_000 }], [1.1, { do: 'human' }], [2.5, { do: 'helper', who: 'boss', n: 1 }])).toEqual([])
})

test('what waits for its reader comes once when the watch connects again and gives it again', async () => {
  // Two for the session in a long command of its own, and the daemon started anew meanwhile, as an install does.
  expect(await faults(1, [1, { do: 'long', who: 'boss', ms: 8 * 60_000 }], [1.1, { do: 'human' }], [2, say('rasa', 'boss', 'ок')], [2.5, say('rasa', 'boss', 'смотри MR')],
    [4, { do: 'down', ms: 20_000 }])).toEqual([])
})

test('what its reader took while the daemon was down is told handled once it is up: a reload an hour later brings none of it again', async () => {
  expect(await faults(1, [1, { do: 'long', who: 'boss', ms: 8 * 60_000 }], [1.1, { do: 'human' }], [3, say('rasa', 'boss', 'ок')],
    [5, { do: 'down', ms: 10 * 60_000 }], [50, { do: 'reload' }])).toEqual([])
})

test('the session hears of neither stop when two urgent messages follow at once', async () => {
  expect(await faults(1, [1, { do: 'assign', who: 'a1', n: 3 }], [1.5, { do: 'long', who: 'a1', ms: 9 * 60_000 }],
    [3, say('rasa', 'a1', 'стоп, не туда', true)], [3.003, say('rasa', 'a1', 'срочно: прод лежит', true)])).toEqual([])
})

test('the human is known as such through a restart of the daemon: «срочно» anywhere in their words stops the agent', async () => {
  // The daemon goes as the session starts another agent, asks who the human is and gets no answer; back, it brings their word.
  expect(await faults(2, [1, { do: 'assign', who: 'a1', n: 3 }], [1.5, { do: 'long', who: 'a1', ms: 9 * 60_000 }], [3, { do: 'assign', who: 'a2', n: 2 }],
    [3.03, { do: 'down', ms: 30_000 }], [3.6, say('rasa', 'a1', 'глянь лог срочно', true)])).toEqual([])
})

test('a session cleared, then its plugins reloaded, still hears its events', async () => {
  expect(await faults(1, [1, { do: 'clear' }], [2, { do: 'human' }], [5, { do: 'reload' }], [6, say('rasa', 'boss', 'ок')])).toEqual([])
  expect(await faults(1, [1, { do: 'clear' }], [2, say('rasa', 'boss', 'ок')], [5, { do: 'reload' }], [6, say('rasa', 'a1', 'смотри MR')])).toEqual([])
  expect(await faults(1, [1, { do: 'clear' }], [5, { do: 'reload' }], [6, say('rasa', 'boss', 'ок')])).toEqual([])
})

test('a name at work is shown so again once a daemon that was down is up, in the middle of a long command too', async () => {
  expect(await faults(1, [1, { do: 'assign', who: 'a1', n: 30 }], [4, { do: 'down', ms: 11 * 60_000 }], [5, { do: 'long', who: 'a1', ms: 10 * 60_000 }])).toEqual([])
})

test('three hours of work cost the daemon a word every few minutes, not every half a minute', async () => {
  const { faults, runs } = await live({ seed: 1, names: 1, hours: 1, acts: [{ at: 60_000, do: 'assign', who: 'a1', n: 200 }] }, register)
  expect(faults).toEqual([])
  expect(runs.busy).toBeLessThan(60)
})

// Every trouble at once, a day of them in an hour; many longer days: lives.mjs.
const ALL = 'down,mute,watchdie,lag,reload,compact,clear,resume,join,leave,sleep,clock,role,off,esc,fall,second,helper,long,limit'.split(',')
test('random hours of a session: each event read once and in order, a stop where it was said, rights held, the page true', async () => {
  for (let seed = 1; seed <= 24; seed++) expect([seed, ...(await live(born(seed, ALL, 1), register)).faults]).toEqual([seed])
  expect((await live(born(765), register)).faults).toEqual([]) // a helper's end and a look at its agent, told at once
})
