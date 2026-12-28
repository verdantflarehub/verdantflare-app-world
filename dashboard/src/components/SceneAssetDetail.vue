<script setup lang="ts">
import { computed, onBeforeUnmount, reactive, ref, toRef, watch } from 'vue'
import { assetFileText, assetFileURL, slot } from '../platform/asset-media'
import { createStageClient } from '../platform/stage-client'
import { createReadClient } from '../platform/client'
import { useHost } from '../platform/host'
import { publicationIdentity } from '../platform/publication-client'
import { closeSamplePreview, openSamplePreview } from '../platform/sample-preview'
import { createScenePreview, formatByteSize, inspectSceneAsset } from '../platform/scene-asset'
import { controlledReviewPath } from '../platform/set-review'
import {
  buildWorldViewerOpenTarget,
  classifyViewerOpenError,
  detectWorldSetPackage,
  type ViewerLaunchOutcome,
} from '../platform/set-viewer-entry'
import { assetTypeLabel } from '../platform/world-catalog'
import type { AssetFile, AssetOpen } from '../platform/world-model'
import StageL0Viewer, { type L0Backdrop } from './StageL0Viewer.vue'
import WorldTrail, { type TrailItem } from './WorldTrail.vue'

const props = defineProps<{ asset: AssetOpen; parents: TrailItem[] }>()
const emit = defineEmits<{
  'use-project': []
  'open-source': []
  'open-review': []
  'open-live-stage': []
}>()

const { appSDK } = useHost()
const client = createReadClient(appSDK, 'world')
const identity = publicationIdentity(appSDK.context.get())
const previewOwner = {}
const stageReason = ref('')
watch(() => props.asset, async (asset, _, cleanup) => {
  const source = asset.manifest.source
  if (source.kind === 'world_draft') {
    stageReason.value = '草稿没有可用的 UE5 来源修订'
    return
  }
  stageReason.value = '正在检查灯光机位文件…'
  const probe = createStageClient(appSDK)
  cleanup(() => probe.dispose())
  try {
    await probe.call('stage.backdrop', { project_id: source.project_id, set_revision_id: source.project_revision_id })
    if (!probe.disposed) stageReason.value = ''
  } catch {
    if (!probe.disposed) stageReason.value = '无法读取来源修订的灯光机位或模型，请检查片场包及读取权限'
  }
}, { immediate: true })

const rawSetJson = ref<string | null>(null)
const rawRigJson = ref<string | null>(null)
const rawLineageJson = ref<string | null>(null)
const rawNoteText = ref<string | null>(null)
const imageUrls = ref<Record<string, string>>({})
const activeCamIdx = ref(0)
const viewer = ref<InstanceType<typeof StageL0Viewer> | null>(null)
const roamView = ref({ id: '', label: '' })
function showView(id: string, label: string) {
  roamView.value = { id, label }
  const index = info.value.cameras.findIndex(camera => camera.id === id)
  if (index >= 0) activeCamIdx.value = index
}
const preview = reactive(createScenePreview())
const heroMode = toRef(preview, 'mode')
const viewerState = ref<ViewerLaunchOutcome | 'idle'>('idle')
const viewerBusy = ref(false)
const downloadingId = ref('')
const actionError = ref('')

let alive = true
let revoked = false
let generation = 0
let metadataLoad: Promise<void> = Promise.resolve()
let abortController = new AbortController()

const shortID = (value: string) => (value ? `${value.slice(0, 8)}…` : '—')
const cleanPath = (value: string) => value.replace(/^\.?\/*/, '').trim()

const detectedPackage = computed(() => detectWorldSetPackage(props.asset.manifest.files))
const info = computed(() =>
  inspectSceneAsset(props.asset, {
    setJson: rawSetJson.value,
    rigJson: rawRigJson.value,
    lineageJson: rawLineageJson.value,
    noteText: rawNoteText.value,
  })
)

const activeCamera = computed(() => {
  const list = info.value.cameras
  if (!list.length) return undefined
  return list[Math.min(activeCamIdx.value, list.length - 1)]
})

const activeImageFile = computed(() => {
  if (activeCamera.value?.imageFile) return activeCamera.value.imageFile
  return props.asset.manifest.files.find(f => /\.(png|webp|jpe?g)$/i.test(f.path))
})

const activeImageUrl = computed(() => {
  const file = activeImageFile.value
  return file ? imageUrls.value[file.file_id] || '' : ''
})

function valid(gen: number) {
  return alive && !preview.hidden && !revoked && gen === generation && !abortController.signal.aborted
}

async function ensureImageUrl(file: AssetFile | undefined) {
  if (!file || file.file_id in imageUrls.value) return
  const gen = generation
  try {
    const url = await assetFileURL(
      client.call,
      { asset_id: props.asset.asset_id, asset_version_id: props.asset.asset_version_id },
      file
    )
    if (valid(gen)) imageUrls.value = { ...imageUrls.value, [file.file_id]: url }
  } catch {
    if (valid(gen)) imageUrls.value = { ...imageUrls.value, [file.file_id]: '' }
  }
}

async function loadMetadata() {
  if (!alive || preview.hidden || revoked) return
  abortController.abort()
  abortController = new AbortController()
  const gen = ++generation
  rawSetJson.value = null
  rawRigJson.value = null
  rawLineageJson.value = null
  rawNoteText.value = null
  imageUrls.value = {}
  activeCamIdx.value = 0
  showView('', '')
  actionError.value = ''
  viewerState.value = 'idle'

  const base = inspectSceneAsset(props.asset)
  const scope = { asset_id: props.asset.asset_id, asset_version_id: props.asset.asset_version_id }

  await Promise.allSettled([
    base.setJsonFile
      ? assetFileText(client.call, scope, base.setJsonFile).then(t => {
          if (valid(gen)) rawSetJson.value = t
        })
      : Promise.resolve(),
    base.rigJsonFile
      ? assetFileText(client.call, scope, base.rigJsonFile).then(t => {
          if (valid(gen)) rawRigJson.value = t
        })
      : Promise.resolve(),
    base.lineageJsonFile
      ? assetFileText(client.call, scope, base.lineageJsonFile).then(t => {
          if (valid(gen)) rawLineageJson.value = t
        })
      : Promise.resolve(),
    base.noteFile
      ? assetFileText(client.call, scope, base.noteFile).then(t => {
          if (valid(gen)) rawNoteText.value = t
        })
      : Promise.resolve(),
  ])

  if (!valid(gen)) return
  for (const cam of info.value.cameras) {
    if (cam.imageFile) void ensureImageUrl(cam.imageFile)
  }
  if (activeImageFile.value) void ensureImageUrl(activeImageFile.value)
}

function selectCamera(index: number) {
  if (index === activeCamIdx.value && info.value.roamFiles) viewer.value?.selectView(info.value.cameras[index].id)
  activeCamIdx.value = index
  const cam = info.value.cameras[index]
  if (cam?.imageFile) {
    void ensureImageUrl(cam.imageFile)
    if (!info.value.has3DPreview || heroMode.value === 'still') {
      heroMode.value = 'still'
    }
  }
}

async function resolveControlledDownloadUrl(file: AssetFile): Promise<string> {
  const access = { asset_id: props.asset.asset_id, asset_version_id: props.asset.asset_version_id }
  const { signal } = abortController
  const res = (await slot(async () => {
    signal.throwIfAborted()
    return appSDK.capabilities.call('artifact.read', { mode: 'download', content_ref: file.content_ref, access }, { signal })
  })) as { content_path?: unknown }
  return controlledReviewPath(res?.content_path)
}

async function loadL0FromAsset(): Promise<L0Backdrop> {
  // Cameras and splat options come from set.json, which is still loading when the hero mounts.
  await metadataLoad
  const glbFile = info.value.sceneGlbFile
  const spzFile = info.value.sceneSpzFile
  if (!glbFile && !spzFile) throw new Error('当前场景版本未包含可端侧漫游的 scene.glb 或 scene.spz。')
  const files = info.value.roamFiles
  const cameraIds = info.value.cameras.map(camera => camera.id)
  const gen = generation
  const fallback = async () => {
    if (!valid(gen)) throw Error('场景已关闭')
    const [glb, spz] = await Promise.allSettled([
      glbFile ? resolveControlledDownloadUrl(glbFile) : Promise.resolve(''),
      spzFile ? resolveControlledDownloadUrl(spzFile) : Promise.resolve(undefined),
    ])
    return {
      scene_glb_url: glb.status === 'fulfilled' ? glb.value : '',
      scene_spz_url: spz.status === 'fulfilled' ? spz.value : undefined,
    }
  }
  return {
    ...(files ? {
      scene_glb_url: '', fallback,
      roam: async () => {
        if (!valid(gen)) throw Error('场景已关闭')
        if (files.length > 32) throw Error('漫游文件数量超限')
        const resolved = await Promise.all(files.map(async ({ file, path, role, size, sha256 }) => ({
          path, role, size, sha256,
          url: file && !/\.jpg$/i.test(path) && (['mesh_roam', 'mesh_roam_data', 'model'].includes(role) ||
            (role === 'collision' && !files.some(item => item.path === 'roam/collision.json')))
            ? await resolveControlledDownloadUrl(file) : '',
        })))
        return {
          files: resolved, cameraIds,
          exteriorURL: async (path: string) => {
            const entry = files.find(item => item.role === 'mesh_roam_data' && item.path === path)
            if (!valid(gen) || !entry?.file) throw Error('外景文件不可用')
            return resolveControlledDownloadUrl(entry.file)
          },
        }
      },
    } : await fallback()),
    cameras: info.value.l0Cameras,
    ...info.value.l0Splat,
  }
}

async function downloadFileDirect(file: AssetFile | undefined) {
  if (!file || downloadingId.value) return
  const gen = generation
  downloadingId.value = file.file_id
  actionError.value = ''
  try {
    const url = await resolveControlledDownloadUrl(file)
    if (!valid(gen)) return
    const anchor = document.createElement('a')
    anchor.href = url
    anchor.download = cleanPath(file.path).split('/').pop() || 'set-package'
    anchor.rel = 'noopener'
    document.body.appendChild(anchor)
    anchor.click()
    anchor.remove()
  } catch (cause) {
    if (valid(gen)) actionError.value = cause instanceof Error ? cause.message : '片场文件暂时无法下载，请重试。'
  } finally {
    if (valid(gen)) downloadingId.value = ''
  }
}

async function openViewer(cameraId?: string) {
  const pkg = detectedPackage.value
  if (!pkg || viewerBusy.value) return
  const gen = generation
  viewerBusy.value = true
  viewerState.value = 'idle'
  actionError.value = ''
  try {
    const target = buildWorldViewerOpenTarget({
      assetId: props.asset.asset_id,
      versionId: props.asset.asset_version_id,
      setId: pkg.setId,
      cameraId: cameraId || activeCamera.value?.id || 'C1',
    })
    await appSDK.capabilities.call('navigation.openApp', target, { signal: abortController.signal })
    if (valid(gen)) viewerState.value = 'opened'
  } catch (cause) {
    if (valid(gen)) viewerState.value = classifyViewerOpenError(cause)
  } finally {
    if (valid(gen)) viewerBusy.value = false
  }
}

async function openViewerAppCenter() {
  try {
    await appSDK.navigation.request({ target: 'appcenter', path: '/?app=viewer' })
  } catch {
    // Ignore host navigation rejection
  }
}

async function openLightbox() {
  const file = activeImageFile.value
  if (!file) return
  const gen = generation
  actionError.value = ''
  try {
    await ensureImageUrl(file)
    const url = imageUrls.value[file.file_id]
    if (!url || !valid(gen)) return
    const res = await fetch(url, { credentials: 'same-origin', signal: abortController.signal })
    if (!res.ok) throw new Error('无法读取高清预览原图。')
    const blob = await res.blob()
    if (!valid(gen)) return
    const camTitle = activeCamera.value ? ` · ${activeCamera.value.id} (${activeCamera.value.label})` : ''
    await openSamplePreview(appSDK, previewOwner, blob, `${props.asset.manifest.name}${camTitle}`)
  } catch (cause) {
    if (valid(gen)) actionError.value = cause instanceof Error ? cause.message : '当前无法打开全局灯箱预览。'
  }
}

function fileSizeText(file: AssetFile): string {
  return formatByteSize(info.value.fileSizes[cleanPath(file.path)])
}

watch(
  () => [props.asset.asset_id, props.asset.asset_version_id],
  () => {
    preview.open(inspectSceneAsset(props.asset).has3DPreview)
    metadataLoad = loadMetadata()
  },
  { immediate: true }
)

const stopLifecycle = appSDK.lifecycle.subscribe(event => {
  if (event === 'hidden' || event === 'dispose') {
    preview.hidden = true
    generation++
    abortController.abort()
    closeSamplePreview(appSDK, previewOwner)
    viewerBusy.value = false
    downloadingId.value = ''
  }
  if (event === 'active' && preview.hidden) {
    preview.hidden = false
    if (!revoked) metadataLoad = loadMetadata()
  }
})

const stopContext = appSDK.context.subscribe(ctx => {
  if (publicationIdentity(ctx) === identity) return
  revoked = true
  heroMode.value = 'still'
  generation++
  abortController.abort()
  closeSamplePreview(appSDK, previewOwner)
  actionError.value = '会话已变化，请重新打开数字世界。'
})

onBeforeUnmount(() => {
  alive = false
  generation++
  abortController.abort()
  closeSamplePreview(appSDK, previewOwner)
  stopLifecycle()
  stopContext()
  client.dispose()
})
</script>

<template>
  <section class="wf-scene-detail" aria-label="场景资产详情">
    <WorldTrail :items="[...parents, { label: asset.manifest.name }]" />

    <header class="wf-scene-head">
      <div class="wf-title-block">
        <h1>{{ asset.manifest.name }}</h1>
        <div class="wf-meta-row">
          <span v-if="info.isEmptySetScene && info.hasSetPackage" class="wf-pill ok">
            <span class="dot" aria-hidden="true" />空景 · 无人物
          </span>
          <span v-else class="wf-pill">{{ assetTypeLabel(asset.manifest.asset_type) }}</span>
          <span class="wf-pill">{{ info.packageLabel }}</span>
          <span class="wf-pill mono">固定版本 {{ shortID(asset.asset_version_id) }}</span>
          <span v-if="info.has3DPreview">{{ info.bboxLabel }}</span>
          <span v-if="info.cameras.length">空景机位 {{ info.cameras.length }}</span>
        </div>
      </div>

      <div class="wf-head-actions">
        <button class="btn" @click="emit('open-review')">片场审阅 →</button>
        <button
          v-if="info.downloadTargetFile"
          class="btn"
          :disabled="!!downloadingId"
          @click="downloadFileDirect(info.downloadTargetFile)"
        >
          {{ downloadingId === info.downloadTargetFile.file_id ? '正在读取片场包…' : '下载片场包' }}
        </button>
        <button class="btn" @click="emit('use-project')">选择项目并引用</button>
        <button :disabled="!!stageReason" class="btn wf-btn-stage" @click="emit('open-live-stage')">
          用 UE5 打开
        </button>
        <small v-if="stageReason">{{ stageReason }}</small>
        <button
          v-if="detectedPackage"
          class="btn primary"
          :disabled="viewerBusy"
          @click="openViewer()"
        >
          在片场查看器中打开
        </button>
        <button v-else class="btn primary" @click="emit('use-project')">引用到项目</button>
      </div>
    </header>

    <div v-if="actionError" class="wf-banner error" role="alert">
      <span>{{ actionError }}</span>
    </div>

    <div v-if="viewerState === 'not_installed'" class="wf-banner" role="status">
      <div>
        <strong>当前工作站尚未安装「片场查看器 (viewer)」</strong>
        <p>安装后可在浏览器全屏三维环绕、漫游并核对实拍机位；当前仍可直接浏览端侧 L0 空景或一键下载片场包。</p>
      </div>
      <button class="btn primary" @click="openViewerAppCenter">前往应用中心安装</button>
    </div>
    <div v-else-if="viewerState === 'forbidden'" class="wf-banner error" role="alert">
      <strong>无访问权限</strong>
      <span>当前会话无权打开片场查看器或读取此固定资产版本。</span>
    </div>

    <div class="wf-scene-grid">
      <div class="wf-scene-main">
        <section class="wf-hero-stage" aria-label="场景主展台">
          <div class="wf-hero-top">
            <div class="wf-hero-top-left">
              <div v-if="info.has3DPreview && activeImageFile" class="wf-mode-switch" role="tablist" aria-label="展台预览模式">
                <button
                  type="button"
                  :class="{ active: heroMode === 'l0' }"
                  :aria-selected="heroMode === 'l0'"
                  @click="heroMode = 'l0'"
                >
                  {{ info.roamFiles ? '模型漫游' : 'L0 SparkJS 端侧漫游 · $0' }}
                </button>
                <button
                  type="button"
                  :class="{ active: heroMode === 'still' }"
                  :aria-selected="heroMode === 'still'"
                  @click="heroMode = 'still'"
                >
                  主机位基准静帧
                </button>
              </div>
              <span v-else-if="info.has3DPreview" class="wf-optical-badge">{{ info.roamFiles ? '模型漫游' : 'L0 SparkJS 端侧漫游 · $0' }}</span>
              <span v-if="heroMode === 'l0' && roamView.label" class="wf-optical-badge">{{ roamView.label }}</span>
              <span v-else-if="activeCamera" class="wf-optical-badge">
                {{ activeCamera.id }} · {{ activeCamera.label }} · {{ activeCamera.focalLabel }}
              </span>
            </div>
            <div v-if="activeImageFile && (!info.has3DPreview || heroMode === 'still')" class="wf-hero-top-right">
              <button type="button" class="wf-zoom-btn" @click="openLightbox">⤢ 放大预览</button>
            </div>
          </div>

          <div class="wf-hero-media">
            <StageL0Viewer
              v-if="info.has3DPreview && preview.mounted"
              :key="`${asset.asset_id}:${asset.asset_version_id}`"
              ref="viewer"
              @view="showView"
              :load="loadL0FromAsset"
              :camera-id="activeCamera?.id"
            />
            <img
              v-else-if="activeImageUrl"
              :src="activeImageUrl"
              :alt="`${asset.manifest.name}${activeCamera ? ' · ' + activeCamera.label : ''}`"
            />
            <div v-else class="wf-hero-placeholder">
              <svg viewBox="0 0 24 24" width="36" height="36" fill="none" stroke="currentColor" stroke-width="1.4" aria-hidden="true">
                <path d="M3 21V8l9-5 9 5v13M8 21v-7h8v7M3 10h18" />
              </svg>
              <strong>{{ asset.manifest.name }}</strong>
              <span>{{ info.hasSetPackage ? '三维片场包已就绪，可切入 L0 漫游或在片场查看器中打开' : '静态场景资产（无内嵌栅格预览图）' }}</span>
            </div>
          </div>

          <div class="wf-hero-bottom">
            <span>
              {{
                info.has3DPreview && heroMode === 'l0'
                  ? (roamView.id ? '拖动环顾，WASD 行走，左右方括号切换机位' : '可在本机查看三维场景')
                  : info.hasSetPackage
                    ? '固定片场包基准渲染参考 · 与三维几何同轴对齐'
                    : '场景空间与美术参考 · 放大走宿主全局灯箱'
              }}
            </span>
            <button
              v-if="detectedPackage"
              type="button"
              class="wf-inline-open"
              :disabled="viewerBusy"
              @click="openViewer(activeCamera?.id)"
            >
              锁定 {{ activeCamera?.id || 'C1' }} 在片场查看器中打开 ↗
            </button>
          </div>
        </section>

        <div v-if="info.cameras.length > 1" class="wf-cam-strip" role="group" aria-label="空景机位切换">
          <button
            v-for="(cam, idx) in info.cameras"
            :key="cam.id"
            type="button"
            class="wf-cam-thumb"
            :class="{ active: heroMode === 'l0' && roamView.id ? cam.id === roamView.id : idx === activeCamIdx }"
            :aria-pressed="heroMode === 'l0' && roamView.id ? cam.id === roamView.id : idx === activeCamIdx"
            @click="selectCamera(idx)"
          >
            <span class="wf-cam-thumb-art">
              <img v-if="cam.imageFile && imageUrls[cam.imageFile.file_id]" :src="imageUrls[cam.imageFile.file_id]" :alt="cam.label" />
              <span v-else class="wf-cam-glyph">{{ cam.id }}</span>
            </span>
            <span class="wf-cam-thumb-meta">
              <code>{{ cam.id }}</code>
              <span>{{ cam.label }}</span>
            </span>
          </button>
        </div>

        <section class="wf-panel" aria-label="空间设定与材质光照说明">
          <div class="wf-panel-head">
            <h2>空间设定与材质光照说明</h2>
            <small>{{ info.isEmptySetScene ? '世界空景不含人物与剧情时段' : '资产说明' }}</small>
          </div>
          <p class="wf-prose">{{ info.spatialNotes }}</p>
          <p class="wf-prose muted">基础照明：{{ info.lightingSummary }}</p>
        </section>

        <details class="wf-panel wf-files-drawer">
          <summary>
            <span>已保存文件清单（{{ asset.manifest.files.length }} 项）</span>
            <small>展开查看固定版本文件与一键下载</small>
          </summary>
          <ul class="wf-files-list">
            <li v-for="file in asset.manifest.files" :key="file.file_id">
              <div class="wf-file-info">
                <code>{{ file.path }}</code>
                <small>{{ file.role }}{{ fileSizeText(file) ? ' · ' + fileSizeText(file) : '' }} · {{ shortID(file.file_id) }}</small>
              </div>
              <button
                type="button"
                class="btn wf-file-dl"
                :disabled="!!downloadingId"
                @click="downloadFileDirect(file)"
              >
                {{ downloadingId === file.file_id ? '读取中…' : '下载' }}
              </button>
            </li>
          </ul>
        </details>
      </div>

      <aside class="wf-scene-rail" aria-label="World Factory 片场包规格与项目引用">
        <section class="wf-panel">
          <div class="wf-panel-head">
            <h2>World Factory 片场包规格</h2>
            <small>{{ info.packageLabel }}</small>
          </div>
          <dl class="wf-kv">
            <dt>生产路线</dt>
            <dd>{{ info.routeLabel }}</dd>
            <dt>执行来源</dt>
            <dd>{{ info.operatorLabel }}</dd>
            <dt>写实高斯层</dt>
            <dd>{{ info.spzSummary }}</dd>
            <dt>物理网格层</dt>
            <dd>{{ info.glbSummary }}</dd>
            <dt>空间与坐标</dt>
            <dd>
              {{ info.bboxLabel }}
              <small class="wf-sub">{{ info.coordSysLabel }}</small>
            </dd>
            <dt>质量与门禁</dt>
            <dd>{{ info.gateSummary }}</dd>
            <dt>三级片场</dt>
            <dd class="wf-tier-badges">
              <span class="wf-tier-badge" :class="{ off: !info.tiers.l0 }">L0 漫游 {{ info.tiers.l0 ? '✓' : '—' }}</span>
              <span class="wf-tier-badge" :class="{ off: !info.tiers.l1 }">L1 影棚 {{ info.tiers.l1 ? '✓' : '—' }}</span>
              <span class="wf-tier-badge" :class="{ off: !info.tiers.l2 }">L2 母带 {{ info.tiers.l2 ? '✓' : '—' }}</span>
            </dd>
          </dl>
        </section>

        <section class="wf-panel">
          <div class="wf-panel-head">
            <h2>被项目引用</h2>
            <span v-if="info.isEmptySetScene" class="wf-pill ok">空景复用</span>
          </div>
          <p class="wf-rail-note">
            项目引用此固定版本后，在项目内派生时段状态与戏份布景，不反写数字世界基线。
          </p>
          <div v-if="asset.manifest.source.kind !== 'world_draft'" class="wf-ref-card">
            <div>
              <strong>来源／关联项目 {{ shortID(asset.manifest.source.project_id) }}</strong>
              <small>
                固定项目修订 {{ shortID(asset.manifest.source.project_revision_id) }} ·
                {{ asset.manifest.source.relation === 'produced_in' ? '项目制作沉淀' : '参考收录关联' }}
              </small>
            </div>
            <button type="button" class="btn" @click="emit('open-source')">查看项目 →</button>
          </div>
          <div v-else class="wf-ref-card">
            <div>
              <strong>数字世界独立工作区沉淀</strong>
              <small>草稿修订 {{ shortID(asset.manifest.source.draft_revision_id) }} · 可直接引入任意项目</small>
            </div>
          </div>
          <button type="button" class="btn wf-rail-btn" @click="emit('use-project')">在其他项目中引用此版本</button>
        </section>

        <section class="wf-panel">
          <div class="wf-panel-head">
            <h2>版本与来源证据</h2>
            <small>不可变 CAS</small>
          </div>
          <dl class="wf-kv">
            <dt>资产类型</dt>
            <dd>场景 · {{ assetTypeLabel(asset.manifest.asset_type) }}</dd>
            <dt>主体标签</dt>
            <dd>{{ asset.manifest.subjects.join('、') || '未标主体' }}</dd>
            <dt>资产 ID</dt>
            <dd><code>{{ shortID(asset.asset_id) }}</code></dd>
            <dt>固定版本</dt>
            <dd><code>{{ shortID(asset.asset_version_id) }}</code></dd>
          </dl>
        </section>
      </aside>
    </div>
  </section>
</template>

<style scoped>
.wf-scene-detail { display: flex; flex-direction: column; gap: 14px; min-width: 0; color: var(--ink); }
.wf-scene-head { display: flex; align-items: flex-start; justify-content: space-between; gap: 14px 20px; flex-wrap: wrap; padding: 2px 0 4px; }
body[data-theme='light'] header.wf-scene-head { background: transparent; background-image: none; padding: 2px 0 4px; border-radius: 0; }
body[data-theme='light'] header.wf-scene-head h1 { color: var(--ink); text-shadow: none; }
.wf-title-block { min-width: 0; flex: 1 1 380px; }
.wf-title-block h1 { font-size: 24px; font-weight: 650; letter-spacing: -0.02em; line-height: 1.3; margin: 0 0 8px; color: var(--ink); overflow-wrap: anywhere; }
.wf-meta-row { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; font-size: 12px; color: var(--muted); font-variant-numeric: tabular-nums; }
.wf-pill { display: inline-flex; align-items: center; gap: 5px; padding: 3px 9px; border-radius: 999px; font-size: 11.5px; background: var(--shell-button); border: 1px solid var(--line); color: var(--ink); font-weight: 500; white-space: nowrap; flex-shrink: 0; }
.wf-pill.ok { background: color-mix(in srgb, var(--accent) 12%, transparent); border-color: color-mix(in srgb, var(--accent) 36%, var(--line)); color: var(--accent); font-weight: 600; }
.wf-pill.mono { font-family: ui-monospace, SFMono-Regular, Consolas, monospace; font-size: 11px; color: var(--muted); }
.wf-pill .dot { width: 6px; height: 6px; border-radius: 50%; background: currentColor; }
.wf-head-actions { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; }
.wf-head-actions .btn { min-height: 36px; padding: 6px 12px; font-size: 12.5px; white-space: nowrap; }
.wf-btn-stage { background: color-mix(in srgb, var(--accent) 12%, var(--shell-panel)); color: var(--accent); border-color: color-mix(in srgb, var(--accent) 42%, var(--line)); font-weight: 600; }
.wf-banner { display: flex; align-items: center; justify-content: space-between; gap: 12px; flex-wrap: wrap; padding: 14px 16px; border-radius: 12px; border: 1px solid var(--line); background: var(--shell-panel); font-size: 12.5px; }
.wf-banner p { margin: 4px 0 0; color: var(--muted); }
.wf-banner.error { border-color: color-mix(in srgb, var(--danger) 45%, var(--line)); color: var(--danger); }
.wf-scene-grid { display: grid; grid-template-columns: minmax(0, 1fr) 316px; gap: 20px; align-items: start; }
.wf-scene-main { display: flex; flex-direction: column; gap: 14px; min-width: 0; }
.wf-scene-rail { display: flex; flex-direction: column; gap: 14px; min-width: 0; position: sticky; top: 16px; }
.wf-hero-stage { position: relative; aspect-ratio: 16 / 9; width: 100%; border-radius: 12px; overflow: hidden; background: #101916; border: 1px solid var(--line-strong, var(--line)); }
.wf-hero-media { width: 100%; height: 100%; display: grid; place-items: center; }
.wf-hero-media :deep(> *) { width: 100%; height: 100%; }
.wf-hero-media img { width: 100%; height: 100%; object-fit: contain; display: block; background: #0d1412; }
.wf-hero-placeholder { display: flex; flex-direction: column; align-items: center; justify-content: center; gap: 10px; padding: 24px; text-align: center; color: #b7c8c0; font-size: 12.5px; }
.wf-hero-placeholder strong { color: #eef4f1; font-size: 15px; }
.wf-hero-top { position: absolute; top: 12px; left: 12px; right: 12px; display: flex; align-items: center; justify-content: space-between; gap: 10px; flex-wrap: wrap; z-index: 4; pointer-events: none; }
.wf-hero-top-left, .wf-hero-top-right { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; pointer-events: auto; }
.wf-mode-switch { display: inline-flex; padding: 3px; border-radius: 999px; background: rgba(14, 22, 19, 0.82); border: 1px solid rgba(255, 255, 255, 0.18); backdrop-filter: blur(8px); }
.wf-mode-switch button { border: 0; background: transparent; color: #c9d6cf; padding: 4px 10px; border-radius: 999px; font-size: 11.5px; }
.wf-mode-switch button.active { background: #08695f; color: #fff; font-weight: 600; }
.wf-optical-badge { padding: 4px 10px; border-radius: 999px; font-size: 11.5px; font-family: ui-monospace, SFMono-Regular, Consolas, monospace; background: rgba(14, 22, 19, 0.78); color: #e7f0ec; border: 1px solid rgba(255, 255, 255, 0.16); backdrop-filter: blur(6px); }
.wf-zoom-btn { border: 1px solid rgba(255, 255, 255, 0.22); background: rgba(14, 22, 19, 0.8); color: #eef4f0; border-radius: 8px; padding: 5px 10px; font-size: 12px; backdrop-filter: blur(6px); }
.wf-zoom-btn:hover { border-color: #76d7b0; color: #fff; }
.wf-hero-bottom { position: absolute; left: 12px; right: 12px; bottom: 12px; display: flex; align-items: center; justify-content: space-between; gap: 10px; flex-wrap: wrap; padding: 7px 12px; border-radius: 10px; background: rgba(14, 22, 19, 0.82); color: #d7e2dd; font-size: 11.5px; border: 1px solid rgba(255, 255, 255, 0.14); backdrop-filter: blur(8px); z-index: 4; }
.wf-inline-open { color: #8ee3c2; font-size: 11.5px; font-weight: 600; padding: 0; background: transparent; border: 0; }
.wf-cam-strip { display: grid; grid-template-columns: repeat(4, minmax(0, 1fr)); gap: 10px; }
.wf-cam-thumb { display: flex; flex-direction: column; text-align: left; padding: 0; border-radius: 10px; overflow: hidden; border: 1.5px solid var(--line); background: var(--shell-panel); color: var(--ink); }
.wf-cam-thumb:hover { border-color: var(--accent); }
.wf-cam-thumb.active { border-color: var(--accent); box-shadow: 0 0 0 2px var(--accent-glow); }
.wf-cam-thumb-art { aspect-ratio: 16 / 9; width: 100%; background: #131d19; display: grid; place-items: center; overflow: hidden; }
.wf-cam-thumb-art img { width: 100%; height: 100%; object-fit: cover; display: block; }
.wf-cam-glyph { font-family: ui-monospace, SFMono-Regular, Consolas, monospace; font-size: 12px; color: #9ec8b8; }
.wf-cam-thumb-meta { display: flex; align-items: center; justify-content: space-between; gap: 6px; padding: 6px 9px; font-size: 11.5px; width: 100%; }
.wf-cam-thumb-meta code { font-size: 11px; color: var(--accent); font-weight: 600; }
.wf-cam-thumb-meta span { color: var(--muted); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.wf-panel { padding: 16px 18px; border-radius: 12px; background: var(--shell-panel); border: 1px solid var(--line); min-width: 0; }
.wf-panel-head { display: flex; align-items: center; justify-content: space-between; gap: 8px; margin-bottom: 10px; }
.wf-panel-head h2 { margin: 0; font-size: 14.5px; font-weight: 650; color: var(--ink); }
.wf-panel-head small { font-size: 11.5px; color: var(--muted); }
.wf-prose { font-size: 13.5px; line-height: 1.75; color: var(--ink); margin: 0; overflow-wrap: anywhere; }
.wf-prose.muted { margin-top: 8px; font-size: 12.5px; color: var(--muted); }
.wf-kv { display: grid; grid-template-columns: 84px minmax(0, 1fr); gap: 8px 10px; margin: 0; font-size: 12.5px; line-height: 1.5; }
.wf-kv dt { color: var(--muted); }
.wf-kv dd { margin: 0; color: var(--ink); font-variant-numeric: tabular-nums; overflow-wrap: anywhere; }
.wf-kv code { font-size: 11.5px; padding: 1px 5px; border-radius: 4px; background: var(--shell-button); border: 1px solid var(--line); }
.wf-sub { display: block; color: var(--muted); font-size: 11.5px; margin-top: 2px; }
.wf-tier-badges { display: flex; gap: 6px; flex-wrap: wrap; }
.wf-tier-badge { padding: 2px 7px; border-radius: 6px; font-size: 11px; font-weight: 600; background: color-mix(in srgb, var(--accent) 12%, transparent); color: var(--accent); border: 1px solid color-mix(in srgb, var(--accent) 28%, var(--line)); }
.wf-tier-badge.off { background: var(--shell-button); color: var(--muted); border-color: var(--line); font-weight: 400; }
.wf-rail-note { margin: 0 0 10px; font-size: 12px; color: var(--muted); line-height: 1.6; }
.wf-ref-card { display: flex; align-items: center; justify-content: space-between; gap: 10px; padding: 10px 12px; border-radius: 9px; background: var(--shell-button); border: 1px solid var(--line); font-size: 12.5px; }
.wf-ref-card strong { display: block; font-size: 13px; color: var(--ink); margin-bottom: 2px; }
.wf-ref-card small { display: block; font-size: 11.5px; color: var(--muted); line-height: 1.45; }
.wf-ref-card .btn { flex-shrink: 0; white-space: nowrap; }
.wf-rail-btn { width: 100%; margin-top: 10px; min-height: 34px; font-size: 12.5px; }
.wf-files-drawer summary { cursor: pointer; font-size: 13px; font-weight: 600; color: var(--ink); display: flex; align-items: center; justify-content: space-between; gap: 10px; list-style: none; }
.wf-files-drawer summary::-webkit-details-marker { display: none; }
.wf-files-drawer summary small { color: var(--muted); font-weight: 400; font-size: 12px; }
.wf-files-list { list-style: none; padding: 0; margin: 12px 0 0; display: grid; gap: 6px; }
.wf-files-list li { display: flex; align-items: center; justify-content: space-between; gap: 10px; padding: 8px 10px; border-radius: 8px; background: var(--shell-button); border: 1px solid var(--line); font-size: 12px; }
.wf-file-info { min-width: 0; display: grid; gap: 2px; }
.wf-file-info code { font-size: 11.5px; color: var(--ink); overflow-wrap: anywhere; }
.wf-file-info small { color: var(--muted); font-size: 11px; }
.wf-file-dl { flex-shrink: 0; padding: 4px 10px; font-size: 11.5px; }
@media (max-width: 1080px) {
  .wf-scene-grid { grid-template-columns: minmax(0, 1fr); }
  .wf-scene-rail { position: static; }
}
@media (max-width: 680px) {
  .wf-cam-strip { grid-template-columns: repeat(2, minmax(0, 1fr)); }
}
</style>
