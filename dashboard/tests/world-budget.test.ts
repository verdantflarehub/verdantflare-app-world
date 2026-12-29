import test from 'node:test'
import assert from 'node:assert/strict'
import { describeQuote } from '../src/platform/world-budget.ts'
import { verifySession } from '../src/platform/stage-rig.ts'

const input = { model_id: 'm', prompt_targets: [{}] }
const quote = {
  tool: 'world.analyze', status: 'partial', points: null, reason: 'later batches unknown',
  estimated_at: '2026-12-29T00:00:00Z',
  basis: { count: 1, mode: 'submit', model_id: 'm', prompt_target_count: 1,
    observation_subtotal: { source: 'google', unit: 'USD', amount: '0.000050' } },
  items: [{ source: 'google', unit: 'USD', amount: '0.000050' }, { source: 'google', unit: 'USD', amount: null }],
}

test('observation subtotal keeps native precision and never becomes a total', () => {
  const view = describeQuote('world.analyze', input, quote)
  assert.equal(view.unknown, true)
  assert.match(view.text, /整单费用未知.*仅观察阶段预计 0\.000050 USD/)
  assert.equal(view.text.split('0.000050').length, 2)
  assert.deepEqual(describeQuote('world.analyze', input, { ...quote, items: [...quote.items].reverse() }), view)
  assert.throws(() => describeQuote('world.analyze', { ...input, model_id: 'other' }, quote))
  assert.throws(() => describeQuote('world.analyze', input, { ...quote, items: [] }))
})

test('partial requires a matching Google subtotal and one unpriced remainder', () => {
  const [part, rest] = quote.items
  for (const items of [[rest], [part], [rest, rest], [part, part], [part, rest, rest],
    [{ ...part, amount: '1' }, rest], [part, { ...rest, unit: 'credits' }], [{ ...part, source: 'world' }, rest]]) {
    assert.throws(() => describeQuote('world.analyze', input, { ...quote, items }))
  }
  const zero = { ...part, amount: '0' }
  const result = describeQuote('world.analyze', input, { ...quote, items: [zero, rest],
    basis: { ...quote.basis, observation_subtotal: zero } })
  assert.equal(result.unknown, true)
  assert.match(result.text, /仅观察阶段预计 0 USD/)
})

test('nested private fields invalidate the receipt before confirmation', () => {
  for (const key of ['negative_prompt', 'API-Key', 'account_id', 'platform_points']) {
    const basis = { ...quote.basis, extra: [{ [key]: 'hidden' }] }
    assert.throws(() => describeQuote('world.analyze', input, { ...quote, basis }), /报价与本次操作不一致/)
  }
})

test('free GPU receipt must match the operation and frame count', () => {
  const free = { ...quote, tool: 'world.stage.record_take', basis: { count: 1, frame_count: 48 }, status: 'free', items: [], reason: null }
  assert.equal(describeQuote('world.stage.record_take', {frame_count:48}, free).unknown, false)
  assert.throws(() => describeQuote('world.stage.record_take', {frame_count:96}, free))
  assert.throws(() => describeQuote('world.stage.open', {}, free))
  for (const extra of [{ points: '0' }, { estimated_at: '2026-12-29' }, { platform_points: null }]) {
    assert.throws(() => describeQuote('world.stage.record_take', {frame_count:48}, {...free, ...extra}))
  }
})

test('session identity binds project, revision and original number', () => {
  const view = { project_id:'p', set_revision_id:'r', stage_session_id:'s', state:'streaming' }
  verifySession(view,'p','r','s')
  for (const field of Object.keys(view)) assert.throws(() => verifySession({...view,[field]:'other'},'p','r','s'))
})
