import test from 'node:test'
import assert from 'node:assert/strict'
import { isReplayTerminal, readStoredReplay, replayMedia, replayProgressText, writeStoredReplay, type ReplayStatusView } from '../src/platform/stage-replay.ts'

const ref = { store_id: 's', artifact_id: 'a', version_id: 'v' }

test('replay progress text covers waiting, rendering and failure', () => {
  const base: ReplayStatusView = { replay_job_id: 'rpl_' + '0'.repeat(32), state: 'queued', frames_done: 0, frame_count: 0 }
  assert.equal(replayProgressText({ ...base, awaiting_l1_release: true }), '等待 L1 实时影棚释放同一张卡')
  assert.equal(replayProgressText({ ...base, state: 'rendering', frames_done: 28, frame_count: 51 }), 'Cycles 渲染中 28/51 帧')
  assert.equal(replayProgressText({ ...base, state: 'failed', failure_reason: 'CYCLES_FAILED: x' }), '失败：CYCLES_FAILED: x')
  assert.ok(isReplayTerminal('done') && isReplayTerminal('failed') && !isReplayTerminal('rendering'))
})

test('replay media picks the master video and orders key frames', () => {
  const v: ReplayStatusView = {
    replay_job_id: 'rpl_' + '1'.repeat(32), state: 'done', frames_done: 51, frame_count: 51,
    outputs: { outputs: [
      { name: 'render_receipt', media_type: 'application/json', content_ref: ref, sha256: 'x', bytes: 1 },
      { name: 'keyframe_0050', media_type: 'image/png', content_ref: ref, sha256: 'x', bytes: 1, index: 50, frame_id: 733 },
      { name: 'master_mp4', media_type: 'video/mp4', content_ref: ref, sha256: 'x', bytes: 1 },
      { name: 'keyframe_0000', media_type: 'image/png', content_ref: ref, sha256: 'x', bytes: 1, index: 0, frame_id: 608 },
    ] },
  }
  const m = replayMedia(v)
  assert.equal(m.video?.name, 'master_mp4')
  assert.deepEqual(m.keyframes.map(k => k.index), [0, 50])
})

test('stored replay id is validated per set revision', () => {
  const map = new Map<string, string>()
  const st = { getItem: (k: string) => map.get(k) ?? null, setItem: (k: string, v: string) => void map.set(k, v) }
  writeStoredReplay(st, 'rev-1', 'not-a-job')
  assert.equal(readStoredReplay(st, 'rev-1'), '')
  writeStoredReplay(st, 'rev-1', 'rpl_' + 'a'.repeat(32))
  assert.equal(readStoredReplay(st, 'rev-1'), 'rpl_' + 'a'.repeat(32))
  assert.equal(readStoredReplay(st, 'rev-2'), '')
})
