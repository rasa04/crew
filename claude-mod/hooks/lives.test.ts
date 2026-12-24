import { expect, test as kit } from 'claude-code/testing'

import { type Act, live } from './lives'
import { register } from './register'

// A short life of a session (lives.ts), told act by act at its minute: what the judge finds wrong in it.
const test = (name: string, run: () => Promise<void>) => kit(name, { timeoutMs: 25_000 }, run)
const faults = async (names: number, ...acts: [number, Omit<Act, 'at'>][]) =>
  (await live({ seed: 1, names, hours: 1, acts: acts.map(([min, a]) => ({ at: min * 60_000, ...a })) }, register)).faults

test('a name is shown at work past the end of its helper, and of a second agent under it', async () => {
  const long = { do: 'long', who: 'a1', ms: 9 * 60_000 }
  expect(await faults(1, [1, { do: 'assign', who: 'a1', n: 2 }], [1.3, long], [2.5, { do: 'helper', who: 'a1', n: 1 }])).toEqual([])
  expect(await faults(1, [1, { do: 'assign', who: 'a1', n: 2 }], [1.3, long], [2.5, { do: 'second', who: 'a1', n: 1 }])).toEqual([])
  expect(await faults(1, [1, { do: 'long', who: 'boss', ms: 9 * 60_000 }], [1.1, { do: 'human' }], [2.5, { do: 'helper', who: 'boss', n: 1 }])).toEqual([])
})
