import type { L0Backdrop, L0BackdropCamera } from '../components/StageL0Viewer.vue'
import { assetDomain } from './world-catalog.ts'
import type { AssetFile, AssetOpen } from './world-model.ts'

const IMAGE_EXT_RE = /\.(png|webp|jpe?g)$/i
const NOTE_EXT_RE = /\.(md|txt)$/i

// Visibility controls the lifetime of the canvas independently of the user's selected mode.
export function createScenePreview() {
  return {
    hidden: false,
    mode: 'still' as 'still' | 'l0',
    get mounted() { return !this.hidden && this.mode === 'l0' },
    open(has3D: boolean) { this.mode = has3D ? 'l0' : 'still' },
  }
}

export interface SceneCameraEntry {
  id: string
  label: string
  focalLabel: string
  imageFile?: AssetFile
}

export interface SceneAssetInspection {
  isEmptySetScene: boolean
  hasSetPackage: boolean
  has3DPreview: boolean
  packageLabel: string
  bboxLabel: string
  coordSysLabel: string
  routeLabel: string
  operatorLabel: string
  spzSummary: string
  glbSummary: string
  gateSummary: string
  lightingSummary: string
  spatialNotes: string
  tiers: { l0: boolean; l1: boolean; l2: boolean }
  setJsonFile?: AssetFile
  rigJsonFile?: AssetFile
  lineageJsonFile?: AssetFile
  noteFile?: AssetFile
  roamFiles?: (Omit<import('./mesh-roam').Entry, 'url'> & { file?: AssetFile })[]
  sceneGlbFile?: AssetFile
  sceneSpzFile?: AssetFile
  downloadTargetFile?: AssetFile
  cameras: SceneCameraEntry[]
  l0Cameras: L0BackdropCamera[]
  l0Splat: Pick<L0Backdrop, 'photoreal_splat' | 'splat_transform' | 'splat_options'>
  fileSizes: Record<string, number>
}

function asObj(value: unknown): Record<string, unknown> | null {
  return value && typeof value === 'object' && !Array.isArray(value) ? (value as Record<string, unknown>) : null
}

function parseJson(raw?: string | null): Record<string, unknown> | null {
  if (!raw || typeof raw !== 'string') return null
  try {
    return asObj(JSON.parse(raw))
  } catch {
    return null
  }
}

function isNums(value: unknown, length: number): value is number[] {
  return Array.isArray(value) && value.length === length && value.every(n => typeof n === 'number' && Number.isFinite(n))
}

export function formatByteSize(bytes?: number | null): string {
  if (typeof bytes !== 'number' || !Number.isFinite(bytes) || bytes < 0) return ''
  if (bytes < 1024) return `${bytes} B`
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KiB`
  return `${(bytes / (1024 * 1024)).toFixed(1)} MiB`
}

function cleanPath(p: string): string {
  return p.replace(/^\.?\/*/, '').trim()
}

export function isSceneDetailAsset(manifest: AssetOpen['manifest']): boolean {
  if (assetDomain(manifest.asset_type)?.key !== 'scene') return false
  const hasLearningDoc = manifest.domain_documents?.some(d => d.document_type === 'reference-learning')
  return !hasLearningDoc
}

function extractBboxLabel(setDoc: Record<string, unknown> | null, has3D: boolean): string {
  const bounds = asObj(setDoc?.room_bounds)
  if (bounds) {
    if (Array.isArray(bounds.size_m) && bounds.size_m.length === 3 && bounds.size_m.every(n => typeof n === 'number' && Number.isFinite(n))) {
      const [w, d, h] = bounds.size_m as [number, number, number]
      return `${Number(w.toFixed(2))} × ${Number(d.toFixed(2))} × ${Number(h.toFixed(2))} m`
    }
    const bbox = asObj(bounds.bbox_blender_m)
    const min = bbox?.min, max = bbox?.max
    if (Array.isArray(min) && Array.isArray(max) && min.length === 3 && max.length === 3 && min.every(n => typeof n === 'number') && max.every(n => typeof n === 'number')) {
      const dims = [0, 1, 2].map(i => Math.abs((max[i] as number) - (min[i] as number)))
      return `${Number(dims[0].toFixed(2))} × ${Number(dims[1].toFixed(2))} × ${Number(dims[2].toFixed(2))} m`
    }
  }
  return has3D ? 'glTF 2.0 米制空间' : '未标定三维尺度'
}

export function inspectSceneAsset(
  asset: AssetOpen,
  opts?: { setJson?: string | null; rigJson?: string | null; lineageJson?: string | null; noteText?: string | null }
): SceneAssetInspection {
  const { manifest } = asset
  const files = manifest.files || []
  const byPath = new Map<string, AssetFile>()
  for (const f of files) {
    const clean = cleanPath(f.path)
    if (clean) byPath.set(clean, f)
  }

  const setJsonFile = files.find(f => /(?:^|\/)set\.json$/i.test(cleanPath(f.path)) || f.role === 'set_package' || f.role === 'set_manifest')
  const rigJsonFile = files.find(f => /(?:^|\/)stage_rig\.json$/i.test(cleanPath(f.path)))
  const lineageJsonFile = files.find(f => /(?:^|\/)(?:lineage|provenance)\.json$/i.test(cleanPath(f.path)))
  const noteFile = files.find(f => NOTE_EXT_RE.test(cleanPath(f.path)))
  const sceneGlbFile = files.find(f => /\.glb$/i.test(cleanPath(f.path)))
  const sceneSpzFile = files.find(f => /\.spz$/i.test(cleanPath(f.path)) || f.role === 'splat' || f.role === 'world_splat')
  const imageFiles = files.filter(f => f.role !== 'mesh_roam_data' && IMAGE_EXT_RE.test(cleanPath(f.path)))

  const setDoc = parseJson(opts?.setJson)
  const rigDoc = parseJson(opts?.rigJson)
  const lineageDoc = parseJson(opts?.lineageJson) || asObj(setDoc?.lineage)

  const fileSizes: Record<string, number> = {}
  const prefix = setJsonFile ? cleanPath(setJsonFile.path).replace(/(?:^|\/)set\.json$/i, '') : ''
  if (Array.isArray(setDoc?.files)) {
    for (const raw of setDoc.files) {
      const entry = asObj(raw)
      const rel = typeof entry?.path === 'string' ? cleanPath(entry.path) : ''
      const sz = typeof entry?.size === 'number' ? entry.size : typeof entry?.size_bytes === 'number' ? entry.size_bytes : null
      if (rel && sz !== null && Number.isFinite(sz)) {
        fileSizes[rel] = sz
        if (prefix) fileSizes[`${prefix}/${rel}`] = sz
      }
    }
  }
  const rigBackdrop = asObj(rigDoc?.backdrop)
  for (const key of ['scene_glb', 'scene_spz']) {
    const entry = asObj(rigBackdrop?.[key])
    const rel = typeof entry?.path === 'string' ? cleanPath(entry.path) : ''
    if (rel && typeof entry?.size_bytes === 'number' && Number.isFinite(entry.size_bytes)) {
      fileSizes[rel] = entry.size_bytes
    }
  }

  const has3DPreview = !!sceneGlbFile || !!sceneSpzFile
  const roamFiles = setDoc?.schema_version === '1.2' && Array.isArray(setDoc.files)
    && setDoc.files.some(f => f?.role === 'mesh_roam' && f.path === 'roam/roam.json')
    ? setDoc.files.slice(0, 33).map(item => {
        const { path, role, size, sha256 } = item || {}
        const full = prefix ? prefix + '/' + path : path
        const matches = files.filter(f => f.path === full)
        return { path, role, size, sha256, file: matches.length === 1 ? matches[0] : undefined }
      }) : undefined
  const hasSetPackage = has3DPreview || !!setJsonFile || !!rigJsonFile
  const schemaVer = typeof setDoc?.schema_version === 'string' ? setDoc.schema_version : ''
  const packageLabel = hasSetPackage
    ? schemaVer
      ? `set-package v${schemaVer}`
      : sceneSpzFile
        ? 'set-package v1.2'
        : rigJsonFile
          ? 'stage-rig v1.0'
          : 'set-package'
    : '静态场景参考'

  const bboxLabel = extractBboxLabel(setDoc, has3DPreview)
  const coordSysLabel = has3DPreview ? 'glTF 2.0 Y-up 右手系米制' : '二维平面构图参考'

  const rawRoute = typeof lineageDoc?.route === 'string' ? lineageDoc.route : ''
  const routeLabel = rawRoute
    ? rawRoute
    : sceneGlbFile && sceneSpzFile
      ? 'World Factory 双层片场（3DGS + PBR）'
      : sceneSpzFile
        ? 'World Factory 3DGS 神经渲染'
        : sceneGlbFile
          ? '三维网格片场（glTF 2.0 PBR）'
          : manifest.source.relation === 'curated_in'
            ? '参考收录场景'
            : '静态场景与美术参考'

  const setSource = asObj(setDoc?.source)
  const operatorLabel =
    (typeof lineageDoc?.operator === 'string' && lineageDoc.operator) ||
    (typeof lineageDoc?.engine_version === 'string' && lineageDoc.engine_version) ||
    (typeof setSource?.render_engine === 'string' && typeof setSource?.blender_version === 'string'
      ? `Blender ${setSource.blender_version} · ${setSource.render_engine}`
      : typeof setSource?.render_engine === 'string'
        ? setSource.render_engine
        : rigJsonFile
          ? 'world-stage-ue5 / Cycles 管线'
          : manifest.source.relation === 'produced_in'
            ? '项目生产沉淀'
            : '数字世界资产收录')

  const spzSize = sceneSpzFile ? formatByteSize(fileSizes[cleanPath(sceneSpzFile.path)]) : ''
  const gaussians = typeof lineageDoc?.exported_gaussians === 'number' && lineageDoc.exported_gaussians > 0
    ? `${(lineageDoc.exported_gaussians / 10000).toFixed(1)} 万高斯点`
    : ''
  const spzSummary = sceneSpzFile
    ? [cleanPath(sceneSpzFile.path), gaussians, spzSize].filter(Boolean).join(' · ')
    : '未包含（纯网格或静态参考）'

  const glbSize = sceneGlbFile ? formatByteSize(fileSizes[cleanPath(sceneGlbFile.path)]) : ''
  const glbSummary = sceneGlbFile
    ? [cleanPath(sceneGlbFile.path), glbSize || 'glTF 2.0 网格'].filter(Boolean).join(' · ')
    : '无三维网格'

  const psnr = typeof lineageDoc?.psnr === 'number' ? `PSNR ${lineageDoc.psnr.toFixed(1)} dB` : ''
  const ssim = typeof lineageDoc?.ssim === 'number' ? `SSIM ${lineageDoc.ssim.toFixed(2)}` : ''
  const gateSummary = [psnr, ssim, hasSetPackage ? '固定空景版本已核验' : '静态参考已入库'].filter(Boolean).join(' · ')

  const cameras: SceneCameraEntry[] = []
  const usedImageIds = new Set<string>()
  if (Array.isArray(setDoc?.cameras)) {
    for (const raw of setDoc.cameras) {
      const c = asObj(raw)
      const id = typeof c?.id === 'string' && c.id ? c.id : typeof c?.object_name === 'string' ? c.object_name : ''
      if (!id) continue
      const label = typeof c?.label === 'string' && c.label ? c.label : id
      const proj = c?.projection === 'ORTHO' ? 'ORTHO 正交' : ''
      const lens = typeof c?.lens_mm === 'number' ? `${Number(c.lens_mm.toFixed(1))}mm` : ''
      const focalLabel = [proj, lens].filter(Boolean).join(' · ') || '标准机位'
      const refRel = typeof c?.reference_image === 'string' ? cleanPath(c.reference_image) : ''
      const img =
        (roamFiles && typeof c?.thumbnail === 'string' && byPath.get(prefix ? prefix + '/' + c.thumbnail : c.thumbnail)) ||
        (refRel && (byPath.get(refRel) || (prefix ? byPath.get(`${prefix}/${refRel}`) : undefined))) ||
        imageFiles.find(f => {
          const base = cleanPath(f.path).split('/').pop() || ''
          return new RegExp(`^(?:CAM_)?${id.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')}\\.`, 'i').test(base)
        })
      if (img) usedImageIds.add(img.file_id)
      cameras.push({ id, label, focalLabel, ...(img ? { imageFile: img } : {}) })
    }
  }

  const l0Cameras: L0BackdropCamera[] = []
  if (Array.isArray(rigDoc?.cameras)) {
    for (const raw of rigDoc.cameras) {
      const c = asObj(raw)
      const id = typeof c?.camera_id === 'string' ? c.camera_id : ''
      if (!id) continue
      const pos = c?.position_m, rot = c?.rotation_xyzw
      if (Array.isArray(pos) && pos.length === 3 && pos.every(n => typeof n === 'number') && Array.isArray(rot) && rot.length === 4 && rot.every(n => typeof n === 'number')) {
        l0Cameras.push({
          camera_id: id,
          position_m: pos as [number, number, number],
          rotation_xyzw: rot as [number, number, number, number],
          ...(typeof c?.sensor_height_mm === 'number' ? { sensor_height_mm: c.sensor_height_mm } : {}),
          ...(typeof c?.focal_length_mm === 'number' ? { focal_length_mm: c.focal_length_mm } : {}),
          ...(typeof c?.clip_near_m === 'number' ? { clip_near_m: c.clip_near_m } : {}),
          ...(typeof c?.clip_far_m === 'number' ? { clip_far_m: c.clip_far_m } : {}),
        })
      }
      if (!cameras.some(existing => existing.id === id)) {
        const label = typeof c?.label === 'string' && c.label ? c.label : id
        const focalLabel = typeof c?.focal_length_mm === 'number' ? `${Number(c.focal_length_mm.toFixed(1))}mm` : '预设机位'
        cameras.push({ id, label, focalLabel })
      }
    }
  }

  if (!l0Cameras.length && Array.isArray(setDoc?.cameras)) {
    for (const raw of setDoc.cameras) {
      const c = asObj(raw)
      if (typeof c?.id !== 'string' || !isNums(c.position, 3) || !isNums(c.target, 3)) continue
      l0Cameras.push({
        camera_id: c.id,
        position_m: c.position as [number, number, number],
        target_m: c.target as [number, number, number],
        ...(typeof c.fov_y_deg === 'number' ? { fov_y_deg: c.fov_y_deg } : {}),
        ...(typeof c.clip_near_m === 'number' ? { clip_near_m: c.clip_near_m } : {}),
        ...(typeof c.clip_far_m === 'number' ? { clip_far_m: c.clip_far_m } : {}),
      })
    }
  }

  const splatEntry = Array.isArray(setDoc?.files)
    ? setDoc.files.map(asObj).find(f => f?.role === 'splat')
    : Object.values(asObj(setDoc?.files) || {}).map(asObj).find(f => f?.role === 'splat')
  const l0Splat: SceneAssetInspection['l0Splat'] = {}
  if (schemaVer === '1.2' && splatEntry && sceneSpzFile) {
    l0Splat.photoreal_splat = true
    const transform = Array.isArray(splatEntry.transform) ? splatEntry.transform.flat() : null
    if (isNums(transform, 16)) l0Splat.splat_transform = transform
    const options = asObj(splatEntry.render_options)
    if (options) l0Splat.splat_options = options as SceneAssetInspection['l0Splat']['splat_options']
  }

  if (cameras.length === 0 && imageFiles.length > 0) {
    imageFiles.forEach((img, index) => {
      const base = (cleanPath(img.path).split('/').pop() || `预览 ${index + 1}`).replace(/\.[^.]+$/, '')
      cameras.push({
        id: index === 0 ? 'C1' : `C${index + 1}`,
        label: base === 'poster' ? '主封面视角' : base,
        focalLabel: img.role === 'thumbnail' ? '封面预览' : '参考画面',
        imageFile: img,
      })
      usedImageIds.add(img.file_id)
    })
  } else if (cameras.length > 0 && !cameras.some(c => c.imageFile) && imageFiles.length > 0) {
    cameras[0] = { ...cameras[0], imageFile: imageFiles[0] }
  }

  const lightingPresets = Array.isArray(setDoc?.lighting_presets)
    ? setDoc.lighting_presets.map(p => asObj(p)?.label || asObj(p)?.id).filter((v): v is string => typeof v === 'string' && !!v)
    : []
  const rigLights = Array.isArray(rigDoc?.lights) ? rigDoc.lights.length : 0
  const lightingSummary = lightingPresets.length
    ? lightingPresets.join(' / ')
    : rigLights > 0
      ? `舞台灯光绑定 ${rigLights} 组可控光源`
      : has3DPreview
        ? '中性查看基准照明（可在项目或 L1 影棚派生剧情打光）'
        : '按参考画面环境照明'

  const docDesc =
    (typeof setDoc?.description === 'string' && setDoc.description.trim()) ||
    (typeof opts?.noteText === 'string' && opts.noteText.trim()) ||
    (typeof setDoc?.title === 'string' && setDoc.title.trim() !== manifest.name.trim() ? setDoc.title.trim() : '')
  const subjectsLine = manifest.subjects.length ? `空间特征与标签：${manifest.subjects.join('、')}。` : ''
  const spatialNotes = docDesc
    ? `${docDesc}${subjectsLine ? ' ' + subjectsLine : ''}`
    : `${subjectsLine || manifest.name + '。'}${hasSetPackage ? '世界空景固定版本仅包含空间几何、材质与空景机位，不含剧集登场人物与剧情时段状态。' : '当前版本为静态场景参考资产，可直接引用到项目作为美术与布景依据。'}`

  return {
    isEmptySetScene: manifest.asset_type !== 'prop',
    hasSetPackage,
    has3DPreview,
    packageLabel,
    bboxLabel,
    coordSysLabel,
    routeLabel,
    operatorLabel,
    spzSummary,
    glbSummary,
    gateSummary,
    lightingSummary,
    spatialNotes,
    tiers: {
      l0: has3DPreview,
      l1: !!sceneGlbFile,
      l2: !!sceneGlbFile,
    },
    setJsonFile,
    rigJsonFile,
    lineageJsonFile,
    noteFile,
    roamFiles,
    sceneGlbFile,
    sceneSpzFile,
    downloadTargetFile: sceneGlbFile || sceneSpzFile || setJsonFile || rigJsonFile,
    cameras,
    l0Cameras,
    l0Splat,
    fileSizes,
  }
}
