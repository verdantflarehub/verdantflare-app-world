import assert from 'node:assert/strict'
import test from 'node:test'
import { createScenePreview, formatByteSize, inspectSceneAsset, isSceneDetailAsset } from '../src/platform/scene-asset.ts'
import { detectWorldSetPackage } from '../src/platform/set-viewer-entry.ts'
import type { AssetOpen } from '../src/platform/world-model.ts'

const ref = (n: number) => ({
  store_id: '01a23baf-0000-7000-8000-000000000010',
  artifact_id: `01a23baf-0000-7000-8000-${String(n).padStart(12, '0')}`,
  version_id: `01a23baf-0001-7000-8000-${String(n).padStart(12, '0')}`,
})

test('isSceneDetailAsset routes non-learning scene assets to SceneAssetDetail and preserves learning scenes', () => {
  const worldFactoryScene: AssetOpen['manifest'] = {
    schema_version: 1,
    kind: 'asset-version',
    asset_id: '01a23baf-0000-7000-8000-000000000001',
    name: 'E1 电影级写实教室',
    asset_type: 'scene',
    subjects: ['60FPS实时WebGL2', 'AAA电影级'],
    files: [{ file_id: '01a23baf-0000-7000-8000-000000000101', path: 'scene.glb', role: 'model', content_ref: ref(1) }],
    source: {
      project_id: '01a23baf-0000-7000-8000-000000000201',
      project_revision_id: '01a23baf-0000-7000-8000-000000000202',
      relation: 'produced_in',
    },
    depends_on: [],
  }
  assert.equal(isSceneDetailAsset(worldFactoryScene), true)

  const learningScene: AssetOpen['manifest'] = {
    schema_version: 2,
    kind: 'asset-version',
    asset_id: '01a23baf-0000-7000-8000-000000000002',
    name: '拆解场景参考',
    asset_type: 'scene',
    subjects: [],
    files: [{ file_id: '01a23baf-0000-7000-8000-000000000102', path: 'learning.json', role: 'learning_document', content_ref: ref(2) }],
    source: {
      kind: 'world_draft',
      draft_id: '01a23baf-0000-7000-8000-000000000301',
      draft_revision_id: '01a23baf-0000-7000-8000-000000000302',
      relation: 'curated_in',
    },
    domain_documents: [{ document_type: 'reference-learning', file_id: '01a23baf-0000-7000-8000-000000000102' }],
    depends_on: [],
  }
  assert.equal(isSceneDetailAsset(learningScene), false)

  const characterManifest: AssetOpen['manifest'] = {
    ...worldFactoryScene,
    asset_type: 'character',
  }
  assert.equal(isSceneDetailAsset(characterManifest), false)
})

test('inspectSceneAsset parses World Factory dual-layer set-package v1.2, cameras and metric room bounds', () => {
  const asset: AssetOpen = {
    asset_id: '01a23baf-0000-7000-8000-000000000001',
    asset_version_id: '01a23baf-7c94-7e11-94b0-6d81f02e91c4',
    manifest: {
      schema_version: 1,
      kind: 'asset-version',
      asset_id: '01a23baf-0000-7000-8000-000000000001',
      name: 'E1 电影级写实教室',
      asset_type: 'scene',
      subjects: ['AAA电影级', 'AgX混合光追'],
      files: [
        { file_id: '01a23baf-0000-7000-8000-000000000101', path: 'set.json', role: 'set_package', content_ref: ref(1) },
        { file_id: '01a23baf-0000-7000-8000-000000000102', path: 'backdrop/scene.glb', role: 'model', content_ref: ref(2) },
        { file_id: '01a23baf-0000-7000-8000-000000000103', path: 'backdrop/scene.spz', role: 'world_splat', content_ref: ref(3) },
        { file_id: '01a23baf-0000-7000-8000-000000000104', path: 'cameras/CAM_C1.webp', role: 'camera_reference', content_ref: ref(4) },
      ],
      source: {
        project_id: '01a23baf-0000-7000-8000-000000000201',
        project_revision_id: '01a23baf-0000-7000-8000-000000000202',
        relation: 'produced_in',
      },
      depends_on: [],
    },
  }

  const pkg = detectWorldSetPackage(asset.manifest.files)
  assert.ok(pkg)
  assert.equal(pkg.sceneGlbFile?.path, 'backdrop/scene.glb')
  assert.equal(pkg.sceneSpzFile?.path, 'backdrop/scene.spz')

  const setJson = JSON.stringify({
    schema_version: '1.2',
    description: '现代教室空景，5×4K 去光照实木地板。',
    room_bounds: { size_m: [12.4, 8.6, 3.4] },
    lineage: {
      route: 'Route B · World 3DGS',
      operator: '5090 OptiX Cycles + gsplat',
      exported_gaussians: 1420000,
      psnr: 29.8,
      ssim: 0.94,
    },
    cameras: [
      { id: 'C1', label: '讲台主视', lens_mm: 35, reference_image: 'cameras/CAM_C1.webp' },
      { id: 'TOP', label: '正交俯视', projection: 'ORTHO' },
    ],
    lighting_presets: [{ id: 'daylight', label: '侧窗天光阵列' }],
    files: [
      { path: 'backdrop/scene.glb', size: 48444211 },
      { path: 'backdrop/scene.spz', size: 40265318 },
    ],
  })

  const info = inspectSceneAsset(asset, { setJson })
  assert.equal(info.hasSetPackage, true)
  assert.equal(info.has3DPreview, true)
  assert.equal(info.packageLabel, 'set-package v1.2')
  assert.equal(info.bboxLabel, '12.4 × 8.6 × 3.4 m')
  assert.equal(info.routeLabel, 'Route B · World 3DGS')
  assert.equal(info.operatorLabel, '5090 OptiX Cycles + gsplat')
  assert.match(info.spzSummary, /142\.0 万高斯点/)
  assert.match(info.spzSummary, /38\.4 MiB/)
  assert.match(info.glbSummary, /46\.2 MiB/)
  assert.match(info.gateSummary, /PSNR 29\.8 dB/)
  assert.deepEqual(info.tiers, { l0: true, l1: true, l2: true })
  assert.equal(info.cameras.length, 2)
  assert.equal(info.cameras[0].imageFile?.path, 'cameras/CAM_C1.webp')
  assert.equal(info.lightingSummary, '侧窗天光阵列')
})

test('inspectSceneAsset degrades cleanly for static image-only scene reference', () => {
  const asset: AssetOpen = {
    asset_id: '01a23baf-0000-7000-8000-000000000009',
    asset_version_id: '01a23baf-0000-7000-8000-000000000099',
    manifest: {
      schema_version: 1,
      kind: 'asset-version',
      asset_id: '01a23baf-0000-7000-8000-000000000009',
      name: '基础展台 · 布景参考',
      asset_type: 'scene',
      subjects: ['布景参考'],
      files: [{ file_id: '01a23baf-0000-7000-8000-000000000901', path: 'poster.webp', role: 'thumbnail', content_ref: ref(9) }],
      source: {
        project_id: '01a23baf-0000-7000-8000-000000000201',
        project_revision_id: '01a23baf-0000-7000-8000-000000000202',
        relation: 'curated_in',
      },
      depends_on: [],
    },
  }
  const info = inspectSceneAsset(asset)
  assert.equal(info.hasSetPackage, false)
  assert.equal(info.has3DPreview, false)
  assert.equal(info.packageLabel, '静态场景参考')
  assert.deepEqual(info.tiers, { l0: false, l1: false, l2: false })
  assert.equal(info.cameras.length, 1)
  assert.equal(formatByteSize(1536), '1.5 KiB')
})

test('inspectSceneAsset feeds the L0 view from set.json when the package carries no stage_rig.json', () => {
  const files = ['set.json', 'scene.glb', 'scene.spz', 'stage-rig.json'].map((name, n) => ({
    file_id: `f${n}`, path: `blender/A4/${name}`, role: 'output', content_ref: ref(n + 1),
  }))
  const asset = {
    asset_id: 'a', asset_version_id: 'v',
    manifest: { schema_version: 1, kind: 'asset-version', asset_id: 'a', name: '两居室', asset_type: 'scene', subjects: [], files, source: {}, depends_on: [] },
  } as unknown as AssetOpen
  const camera = { id: 'living', label: '客厅', position: [4.8, 1.65, 3.8], target: [6, 1.24, 1], fov_y_deg: 58.7, clip_near_m: 0.05 }
  const identity = [[1, 0, 0, 0], [0, 1, 0, 0], [0, 0, 1, 0], [0, 0, 0, 1]]
  const doc = {
    schema_version: '1.2',
    cameras: [camera, { id: 'broken', position: [1, 2], target: [0, 0, 0] }],
    files: [{ path: 'scene.spz', role: 'splat', transform: identity, render_options: { maxPixelRadius: 2048 } }],
  }
  const info = inspectSceneAsset(asset, { setJson: JSON.stringify(doc) })
  assert.deepEqual(info.l0Cameras, [{ camera_id: 'living', position_m: [4.8, 1.65, 3.8], target_m: [6, 1.24, 1], fov_y_deg: 58.7, clip_near_m: 0.05 }])
  assert.deepEqual(info.l0Splat, { photoreal_splat: true, splat_transform: identity.flat(), splat_options: { maxPixelRadius: 2048 } })
  assert.deepEqual(inspectSceneAsset(asset, { setJson: JSON.stringify({ ...doc, schema_version: '1.1' }) }).l0Splat, {})
})

test('hiding unmounts the preview and reactivation preserves 3D or still selection', () => {
  const preview = createScenePreview()
  preview.open(true)
  for (const mode of ['l0', 'still'] as const) {
    preview.mode = mode
    preview.hidden = true
    assert.equal(preview.mounted, false)
    preview.hidden = true
    preview.hidden = false
    assert.equal(preview.mode, mode)
    assert.equal(preview.mounted, mode === 'l0')
  }
  preview.open(false)
  assert.equal(preview.mounted, false)
})
