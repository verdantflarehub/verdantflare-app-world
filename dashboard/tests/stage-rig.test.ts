import test from 'node:test'
import assert from 'node:assert/strict'
import { pickKeyLight, globeIds, cameraIds, globeSequenceSteps, readStoredSession, writeStoredSession, isTerminalState, stageStorageKey } from '../src/platform/stage-rig.ts'

// Light/camera ids of the Bistro stage rig (revision 01a274a9…) as returned by world.stage.status.
const bistroLights = {
  key_top: { kind: 'directional', intensity: 12000, kelvin: 5600, enabled: true },
  awning_globe_02: { kind: 'point' }, awning_globe_01: { kind: 'point' }, awning_globe_03: { kind: 'point' },
  fill_cool: { kind: 'spot' }, cal_vehicle_1: { kind: 'point' }, cal_vehicle_2: { kind: 'point' },
}
const bistroCameras = { cam_wide_cut: {}, cam_dolly_main: {} }

test('controls address the ids the rig declares', () => {
  assert.equal(pickKeyLight(bistroLights), 'key_top')
  assert.deepEqual(globeIds(bistroLights), ['awning_globe_01', 'awning_globe_02', 'awning_globe_03'])
  assert.deepEqual(cameraIds(bistroCameras), ['cam_dolly_main', 'cam_wide_cut'])
})

test('key light falls back to the first directional light, then the first light', () => {
  assert.equal(pickKeyLight({ sun: { kind: 'directional' }, a_fill: { kind: 'spot' } }), 'sun')
  assert.equal(pickKeyLight({ b: { kind: 'point' }, a: { kind: 'spot' } }), 'a')
  assert.equal(pickKeyLight({}), '')
  assert.equal(pickKeyLight(null), '')
})

test('globe sequence lights near to far with plain intensity', () => {
  const steps = globeSequenceSteps(globeIds(bistroLights))
  assert.deepEqual(steps.map(s => [s.light_id, s.start_frame]), [['awning_globe_01', 30], ['awning_globe_02', 120], ['awning_globe_03', 210]])
  assert.ok(steps.every(s => s.target_intensity === 400 && s.enabled && !('target_intensity_cd' in s)))
})

test('stored session survives a refresh and is scoped to project and revision', () => {
  const m = new Map<string, string>()
  const storage = { getItem: (k: string) => m.get(k) ?? null, setItem: (k: string, v: string) => { m.set(k, v) }, removeItem: (k: string) => { m.delete(k) } }
  writeStoredSession(storage, { projectId: 'p', revisionId: 'r', sessionId: 'stg_1', openKey: 'open-1', savedAt: 1 }, 'p', 'r')
  assert.equal(readStoredSession(storage, 'p', 'r')?.sessionId, 'stg_1')
  assert.equal(readStoredSession(storage, 'p', 'other'), null)
  m.set(stageStorageKey('p', 'x'), '{bad json')
  assert.throws(() => readStoredSession(storage, 'p', 'x'))
  writeStoredSession(storage, null, 'p', 'r')
  assert.equal(readStoredSession(storage, 'p', 'r'), null)
  assert.throws(() => readStoredSession(undefined, 'p', 'r'))
})

test('terminal states leave L1', () => {
  assert.ok(isTerminalState('closed') && isTerminalState('failed') && isTerminalState('sealing'))
  assert.ok(!isTerminalState('streaming') && !isTerminalState('cooking') && !isTerminalState(undefined))
})
