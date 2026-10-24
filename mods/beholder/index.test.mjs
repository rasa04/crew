// node --test mods/beholder/index.test.mjs
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { split, frame, message } from './index.mjs'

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
