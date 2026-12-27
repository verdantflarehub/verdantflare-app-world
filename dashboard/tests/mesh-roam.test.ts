import test from 'node:test'
import assert from 'node:assert/strict'
import { deflateSync } from 'node:zlib'
import { bounded, checkPanorama, entries, preferredQuality, validate, viewIndex, walkStep, type Manifest } from '../src/platform/mesh-roam.ts'
import { detectWorldSetPackage } from '../src/platform/set-viewer-entry.ts'

function sample(): Manifest {
  return {
    schema_version: '1.0',
    model: { path: '../scene.glb', sha256: 'a'.repeat(64) },
    lightmap: {
      tex_coord: 1,
      size: [8192, 8192],
      format: 'rgb16f-le',
      encoding: 'zlib-row-rgb-v1',
      rows_per_file: 4096,
      files: ['a.z', 'b.z'],
    },
    probes: ['left.z', 'right.z'].map((path) => ({
      path,
      size: 256,
      format: 'rgba16f-le-zlib',
      center: [0, 0, 0],
      box: [
        [-2, -2, -2],
        [2, 2, 2],
      ],
    })),
    mirrors: [],
    reflection: {
      inner_box: [
        [-1, -1, -1],
        [1, 1, 1],
      ],
      fade_z: [0, 1],
      fade_x: [0, 1],
      exit_x: [1, 2],
      blend_x: [0, 1],
      glass: 'glass',
      backing: 'mirror',
      opacity: 0.5,
      tint: [0, 0, 0],
    },
    color: { background: '#bbbbbb', exposure_ev: 0, lut: 'tone.png' },
    views: [{ id: 'room', label: '房间 · 入口', position: [0, 1, 0], target: [1, 1, 1], fov_y: 55 }],
  }
}
test('roam checks versions, device limits, decoded size and finite data', () => {
  const m = sample()
  validate(m, 8192)
  assert.throws(() => validate(m, 4096), /尺寸/)
  assert.throws(() => validate({ ...m, schema_version: '2' }, 8192), /版本/)
  for (const n of [0, 8193, 1.5, Infinity]) {
    const bad = sample()
    bad.lightmap.size[0] = n
    assert.throws(() => validate(bad, 16384))
  }
  m.views[0].target[2] = NaN
  assert.throws(() => validate(m, 8192))
})
test('roam rejects external, duplicate and executable references', () => {
  for (const name of [
    '../a.z',
    '/a.z',
    'a\\b.z',
    'https://example.org/b.z',
    'data:x',
    'x.js',
    'B.z',
    'right.z',
    '%2e.z',
  ]) {
    const m = sample()
    m.lightmap.files[0] = name
    assert.throws(() => validate(m, 8192))
  }
  assert.throws(() => validate(Object.assign(sample(), { script: 'x' }), 8192))
  const file = {
    role: 'model',
    path: 'scene.glb',
    size: 48 * 1024 * 1024,
    sha256: 'a'.repeat(64),
    url: '/controlled',
  }
  assert.throws(() => entries([file, file]))
  assert.throws(() => entries([{ ...file, size: file.size + 1 }]))
  assert.throws(() => entries([file])('roam/x.z', 'mesh_roam_data'), /缺少/)
})
test('inflate rejects overrun and truncation', async () => {
  const stream = () =>
    new Blob([deflateSync(new Uint8Array(65536))]).stream().pipeThrough(new DecompressionStream('deflate'))
  await assert.rejects(bounded(stream(), 8), /超出/)
  await assert.rejects(bounded(stream(), 65537), /不完整/)
  assert.equal((await bounded(stream(), 65536)).length, 65536)
})
test('entry discovery scopes the roam role to the matching package', () => {
  const files = ['set.json', 'scene.glb', 'roam/roam.json'].map((name, i) => ({
    path: 'sets/room/' + name,
    file_id: String(i),
    role: i === 2 ? 'mesh_roam' : 'model',
    content_ref: { store_id: 's', artifact_id: 'a', version_id: 'v' },
  }))
  assert.equal(detectWorldSetPackage(files)?.meshRoamFile, files[2])
  files[2].path = 'sets/other/roam/roam.json'
  assert.equal(detectWorldSetPackage(files)?.meshRoamFile, undefined)
})

test('roam views follow the user camera list and reset to its first entry', () => {
  const m = sample()
  const ids = ['living', 'kitchen', ...Array.from({ length: 11 }, (_, i) => 'room' + i)]
  m.views = ids.map((id, i) => ({ ...m.views[0], id, label: i ? '房间' + i : '客厅' }))
  validate(m, 8192, ids)
  assert.equal(m.views[viewIndex(m.views)].id, 'living')
  assert.equal(viewIndex(m.views, 'kitchen'), 1)
  assert.equal(viewIndex(m.views, 'unknown'), 0)
  assert.throws(() => validate(m, 8192, [...ids].reverse()))
  assert.throws(() => validate(m, 8192, ids.slice(1)))
  m.views[0].label = 'approach'
  assert.throws(() => validate(m, 8192, ids))
  m.views = Array.from({ length: 32 }, (_, i) => ({ ...m.views[1], id: 'v' + i }))
  validate(m, 8192)
  m.views.push({ ...m.views[0], id: 'extra' })
  assert.throws(() => validate(m, 8192))
  assert.throws(() => validate({ ...m, views: [] }, 8192))
})

test('looking down and diagonal walking preserve horizontal speed and heading', () => {
  const down = { x: -1.45, y: Math.PI / 2 }
  const level = { ...down, x: 0 }
  const front = walkStep(new Set(['KeyW']), down, 0.05)
  assert.deepEqual(front, walkStep(new Set(['KeyW']), level, 0.05))
  assert.equal(front.x, -0.05)
  assert.ok(Math.abs(front.z) < 1e-12)
  const diagonal = walkStep(new Set(['KeyW', 'KeyD']), down, 0.05)
  assert.ok(Math.abs(Math.hypot(diagonal.x, diagonal.z) - 0.05) < 1e-12)
  assert.ok(diagonal.x < 0 && diagonal.z < 0)
})

test('optional panorama tiers have distinct package-local paths and explicit glTF window IDs', () => {
  const m = sample()
  m.exterior = { low: 'sky-4.jpg', high: 'sky-8.jpg', center: [0, 1.5, -2], windows: [[0, 1]], opacity: .025 }
  m.collision = '../collision.json'
  validate(m, 8192)
  validate(m, 4096)
  assert.throws(() => validate(m, 2048))
  for (const patch of [
    { high: 'SKY-4.jpg' }, { low: '../a.jpg' }, { low: 'https://host/a.jpg' }, { low: 'a.png' },
    { center: [1, 2, Infinity] }, { windows: [] }, { windows: [[0, 1], [0, 1]] },
    { windows: [[0, -1]] }, { windows: [[.5, 1]] }, { windows: [[1]] }, { opacity: .6 }, { code: 'x' },
  ]) {
    assert.throws(() => validate({ ...m, exterior: { ...m.exterior, ...patch } } as Manifest, 8192))
  }
  assert.throws(() => validate({ ...m, collision: '../../collision.json' }, 8192))
})

test('prefer 4K with a small texture limit or unknown memory budget', () => {
  assert.equal(preferredQuality(4096, 8), '4K')
  assert.equal(preferredQuality(8192), '4K')
  assert.equal(preferredQuality(16384, 4), '4K')
  assert.equal(preferredQuality(8192, 8), '8K')
})

test('reject malformed and oversized panoramas before bitmap allocation', () => {
  const header = Uint8Array.of(255, 216, 255, 224, 0, 2, 255, 192, 0, 8, 8, 8, 0, 16, 0, 0)
  checkPanorama(header, 4096)
  header[7] = 194
  checkPanorama(header, 4096)
  assert.throws(() => checkPanorama(header, 8192))
  assert.throws(() => checkPanorama(header.subarray(0, 13), 4096))
  header[5] = 0
  assert.throws(() => checkPanorama(header, 4096))
})
