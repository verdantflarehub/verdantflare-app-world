// Offline Set Package 1.2 mesh-roam checks. Run with Node 24, passing the directory containing set.json.
import assert from 'node:assert/strict'
import { createHash } from 'node:crypto'
import { readdir, readFile, lstat } from 'node:fs/promises'
import { join, resolve } from 'node:path'
import { checkPanorama, entries, validate } from '../src/platform/mesh-roam.ts'

if (!process.argv[2]) throw Error('Usage: node scripts/validate-mesh-roam.mjs PACKAGE_DIR')
const root = resolve(process.argv[2])
const files = new Set()
let total = 0
async function walk(prefix = '') {
  for (const entry of await readdir(join(root, prefix), { withFileTypes: true })) {
    const path = prefix + entry.name
    assert(!entry.isSymbolicLink(), path)
    if (entry.isDirectory()) await walk(path + '/')
    else {
      assert(entry.isFile(), path)
      files.add(path)
      total += (await lstat(join(root, path))).size
      assert(files.size <= 32 && total <= 160 * 1024 ** 2, 'Package exceeds the file or byte limit')
    }
  }
}
await walk()
async function bytes(path) {
  assert(files.has(path), path)
  return readFile(join(root, path))
}
const json = async path => JSON.parse(await bytes(path))
const hash = data => createHash('sha256').update(data).digest('hex')
const doc = await json('set.json')
assert.equal(doc.schema_version, '1.2')
assert.equal(doc.kind, 'world_empty')
const get = entries(doc.files.map(item => ({ ...item, url: item.path })))
const expected = new Set(['set.json', ...doc.files.map(item => item.path)])
if (files.has('quality.json')) {
  expected.add('quality.json')
  const quality = await json('quality.json')
  const binding = quality.files.find(item => item.name === 'set.json')
  const manifest = await bytes('set.json')
  assert.equal(binding.sha256, hash(manifest))
  assert.equal(binding.size, manifest.length)
}
assert.deepEqual(files, expected)
for (const file of doc.files) {
  const data = await bytes(file.path)
  assert.equal(file.size, data.length, file.path)
  assert.equal(file.sha256, hash(data), file.path)
}
const roam = await json(get('roam/roam.json', 'mesh_roam').path)
validate(roam, 8192, doc.cameras.map(camera => camera.id))
assert.equal(doc.default_camera_id, roam.views[0].id)
for (const camera of doc.cameras) {
  const png = await bytes(get(camera.thumbnail, 'reference').path)
  assert.equal(png.readUInt32BE(16), 1280)
  assert.equal(png.readUInt32BE(20), 720)
}
const model = get('scene.glb', 'model')
assert.equal(model.sha256, roam.model.sha256)
const rig = await json(get('stage-rig.json', 'stage_rig').path)
for (const key of ['path', 'size', 'sha256']) assert.equal(rig.backdrop.scene_glb[key], model[key])
const glb = await bytes(model.path)
assert.equal(glb.toString('ascii', 0, 4), 'glTF')
assert.equal(glb.readUInt32LE(4), 2)
assert.equal(glb.readUInt32LE(8), glb.length)
const scene = JSON.parse(glb.toString('utf8', 20, 20 + glb.readUInt32LE(12)))
assert(![...scene.buffers, ...(scene.images ?? [])].some(item => item.uri))
const data = name => get('roam/' + name, 'mesh_roam_data').path
for (const name of [...roam.lightmap.files, ...roam.probes.map(p => p.path), roam.color.lut]) data(name)
if (roam.detail_uv) data(roam.detail_uv.path)
if (roam.collision) {
  const path = roam.collision === '../collision.json' ? get('collision.json', 'collision').path : data(roam.collision)
  const collision = await json(path)
  assert(Array.isArray(collision.static) && Array.isArray(collision.doors_ready))
}
if (roam.exterior) {
  const { high, low, windows } = roam.exterior
  checkPanorama(await bytes(data(low)), 4096)
  checkPanorama(await bytes(data(high)), 8192)
  for (const [mesh, primitive] of windows) {
    const part = scene.meshes[mesh].primitives[primitive]
    assert.equal(scene.materials[part.material].name, roam.reflection.glass)
  }
}
console.log(JSON.stringify({ ok: true, count: files.size, total, cameras: doc.cameras.length,
  windows: roam.exterior?.windows.length ?? 0, sha256: hash(await bytes('set.json')) }))
