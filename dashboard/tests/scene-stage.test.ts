import test from 'node:test'
import assert from 'node:assert/strict'
import { sceneStage } from '../src/platform/scene-stage.ts'

test('scene badges require an accessible package or a live session of the exact source', async () => {
  const source = { project_id: 'p', project_revision_id: 'r', relation: 'produced_in' }
  const row = { project_id:'p', set_revision_id:'r', state:'streaming' }
  let calls = 0
  const client = { call: async () => { calls++ } } as unknown as Parameters<typeof sceneStage>[0]
  assert.equal(await sceneStage(client, source, [row]), 'UE5 运行中')
  assert.equal(await sceneStage(client, source, [{...row, state:'acquiring'}]), '准备中')
  assert.equal(calls, 0)
  assert.equal(await sceneStage(client, source, [{...row, project_id:'private'}]), '可用 UE5 打开')
  assert.equal(calls, 1)
  await assert.rejects(sceneStage(client, source, [{...row, state:'sealing'}]), /关闭/)
  const denied = { call: async () => { throw new Error() } } as unknown as typeof client
  await assert.rejects(sceneStage(denied, source, []), /读取/)
})
