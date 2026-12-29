import { object } from './draft-model.ts'

export const operations = {
  'world.analyze': '完整拆解',
  'world.stage.open': '开启影棚',
  'world.stage.enhancer.set': '调整画面增强',
  'world.stage.sequence_lights': '执行灯光序列',
  'world.stage.record_take': '录制镜头',
  'world.stage.replay_render': '渲染回放',
}
export type Operation = keyof typeof operations

function invalid(): never { throw Error('报价与本次操作不一致，请重新询价。') }
function decimal(value: unknown) {
  if (typeof value !== 'string' || !/^\d+(\.\d+)?$/.test(value)) invalid()
  return value
}

const privateBasisKeys = new Set([
  'prompt', 'negativeprompt', 'accountid', 'channelaccountid', 'token', 'apikey',
  'password', 'accesstoken', 'refreshtoken', 'authorization', 'platformpoints'
])

function checkBasis(basis: Record<string, unknown>) {
  const pending: unknown[] = [basis]
  while (pending.length) {
    const value = pending.pop()
    if (!value || typeof value !== 'object') continue
    for (const [key, child] of Object.entries(value)) {
      if (privateBasisKeys.has(key.toLowerCase().replace(/[-_]/g, ''))) invalid()
      if (child && typeof child === 'object') pending.push(child)
    }
  }
}

function amount(value: unknown, analysis: boolean) {
  const item = object(value)
  if (Object.keys(item).length !== 3 || item.source !== (analysis ? 'google' : 'world') ||
      item.unit !== (analysis ? 'USD' : 'gpu_minutes')) invalid()
  return item.amount === null ? null : decimal(item.amount)
}

export function describeQuote(tool: Operation, input: Record<string, unknown>, reply: unknown) {
  const q = object(reply), basis = object(q.basis)
  if (Object.keys(q).length !== 7 || q.tool !== tool || basis.count !== 1 || !Array.isArray(q.items) ||
      typeof q.estimated_at !== 'string' || !/^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d+)?Z$/.test(q.estimated_at) ||
      !Number.isFinite(Date.parse(q.estimated_at)) || (q.reason !== null && (typeof q.reason !== 'string' || !q.reason.trim())) ||
      (q.status !== 'partial' && 'observation_subtotal' in basis)) invalid()
  checkBasis(basis)
  const analysis = tool === 'world.analyze'
  if (analysis && (basis.mode !== 'submit' || basis.model_id !== input.model_id ||
      !Array.isArray(input.prompt_targets) || basis.prompt_target_count !== input.prompt_targets.length)) invalid()
  if (tool === 'world.stage.record_take' && basis.frame_count !== input.frame_count) invalid()
  if (tool === 'world.stage.replay_render' && (basis.quality_profile !== 'master' || !Number.isSafeInteger(basis.frame_count) || Number(basis.frame_count) < 1)) invalid()
  if (q.status === 'free') {
    if (analysis || q.items.length || q.reason !== null || q.points !== null) invalid()
    return { unknown: false, text: '站内 GPU · 本次免费' }
  }
  if (q.status !== 'unknown' && q.status !== 'partial' && q.status !== 'estimated') invalid()
  const amounts = q.items.map(item => amount(item, analysis))
  const unknown = q.status !== 'estimated'
  if (unknown && q.reason === null) invalid()
  let text = (analysis ? 'Google · ' : 'World · ') + (unknown ? '整单费用未知' : '预计 ' + decimal(amounts[0])) +
    (analysis ? ' USD' : ' gpu_minutes')
  if (q.status === 'partial') {
    const subtotal = amount(basis.observation_subtotal, true)
    if (!analysis || subtotal === null || amounts.length !== 2 || !amounts.includes(null) || !amounts.includes(subtotal)) invalid()
    text += '。仅观察阶段预计 ' + subtotal + ' USD'
  } else if (amounts.length !== 1 || (amounts[0] === null) !== unknown) invalid()
  if (unknown) text += analysis ? '。关联、提示词和成果整理的批次尚未确定。' : '。尚未确认本次 GPU 用量。'
  if (q.points !== null) text += ' · ' + decimal(q.points) + ' 积分'
  return { unknown, text }
}
