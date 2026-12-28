<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { useRoute } from 'vue-router'
import { read, useHost } from '../platform/host'
import { assetFileURL } from '../platform/asset-media'
import type { AssetFile } from '../platform/world-model'
import { buildWorldViewerOpenTarget } from '../platform/set-viewer-entry'

interface JobFile {
  path: string
  size?: number
  role?: string
}

interface Job {
  job_id: string
  project_id: string
  route: string
  state: string
  stage: string
  attempt: number
  idempotency_key?: string
  input_digest?: string
  input_count?: number
  prior_revision_id?: string
  expected_revision_id?: string
  published_revision_id?: string
  updated_at: string
  created_at?: string
  completed_at?: string
  title?: string
  engine_version?: string
  total_seconds?: number | null
  peak_vram_mib?: number | null
  exported_gaussians?: number | null
  spz_bytes?: number | null
  spz_path?: string
  spz_sha256?: string
  input_preview?: string
  output_preview?: string
  asset_id?: string
  asset_version_id?: string
  files?: JobFile[]
}

interface ListResponse {
  items: Job[]
  total: number
  counts: Record<string, number>
  projects: string[]
}

const { appSDK } = useHost()
const activeTab = ref<'tasks' | 'instances' | 'models' | 'mcp'>('tasks')
const viewMode = ref<'gallery' | 'table'>('gallery')
const selectedProject = ref<string>(appSDK.context.get().projectId || 'all')
const selectedStatus = ref<string>('all')
const selectedRoute = ref<string>('all')
const searchQuery = ref<string>('')
const modelQuery = ref<string>('')
const modelCategory = ref<string>('all')
const openMenuId = ref<string | null>(null)
const detailJob = ref<Job | null>(null)
const showCleanupModal = ref<boolean>(false)
const cleanStale = ref<boolean>(true)
const cleanFailed = ref<boolean>(false)
const pendingDelete = ref<Job | null>(null)
const expandedModel = ref<Record<string, boolean>>({})

const jobs = ref<Job[]>([])
const total = ref<number>(0)
const counts = ref<Record<string, number>>({})
const projects = ref<string[]>([])
const loading = ref<boolean>(false)
const busy = ref<boolean>(false)
const errorMessage = ref<string>('')
const lastSync = ref<string>('')
let generation = 0

const stopContext = appSDK.context.subscribe(ctx => {
  if (ctx.projectId && selectedProject.value === 'all') {
    selectedProject.value = ctx.projectId
  }
})

function closeMenus() {
  openMenuId.value = null
}

onMounted(() => {
  document.addEventListener('click', closeMenus)
  void refresh()
})

onBeforeUnmount(() => {
  document.removeEventListener('click', closeMenus)
  stopContext()
  generation++
})

const statusLabels: Record<string, string> = {
  queued: '排队中',
  acquiring: '申请 GPU 中',
  running: '重建中',
  validating: '审计校验中',
  succeeded: '已完成',
  failed: '失败',
  cancelling: '取消中',
  cancelled: '已取消',
}

const routeMeta: Record<string, { model: string; channel: string; code: string; ext: string }> = {
  route_a: { model: 'HY-WorldMirror-2.0', channel: '本地', code: '3DGS', ext: '.spz' },
  route_b: { model: 'Multi-View Projection', channel: '本地', code: 'PROJ', ext: '.glb' },
  route_c: { model: 'Custom Reconstruct', channel: '本地', code: 'PKG', ext: 'v1.2' },
  route_d: { model: 'World Capture (实拍实验)', channel: '本地', code: 'CAPTURE', ext: '.spz' },
}

const statusChips = [
  { key: 'all', label: '全部状态', icon: '' },
  { key: 'queued', label: '排队中', icon: '⏳' },
  { key: 'running', label: '重建中', icon: '⚡' },
  { key: 'succeeded', label: '已完成', icon: '✓' },
  { key: 'failed', label: '失败', icon: '✕' },
  { key: 'cancelled', label: '已取消', icon: '' },
]

interface ModelCatalogItem {
  id: string
  category: string
  name: string
  operatorAppId: string | null
  desc: string
  badge: string
  vram: string
  output: string
  adapterStatus: string
  ready: boolean
  chips: string[]
  specDetail: string
}

const modelCatalog: ModelCatalogItem[] = [
  {
    id: 'worldmirror2',
    category: '3D 场景重建',
    name: 'HY-WorldMirror-2.0',
    operatorAppId: 'world-mirror',
    desc: '多视角参考图与空间先验联合重建高保真 3D Gaussian Splatting 写实片场层，自动通过 set-package v1.2 审计。',
    badge: '3DGS 神经渲染',
    vram: '10,240 MiB VRAM',
    output: 'set-package v1.2 (.spz)',
    adapterStatus: '执行适配已就绪',
    ready: true,
    chips: ['Route A', '.spz', 'RTX 5090'],
    specDetail: '引擎镜像 world-reconstruct-v0.1.0，经 station-runtime GPU 租约准入，单卡峰值预算 10,240 MiB，单 .spz 上限 128 MiB。',
  },
  {
    id: 'world_3dgs',
    category: '3D 场景重建',
    name: 'World 3DGS',
    operatorAppId: 'world-3dgs',
    desc: '5090 OptiX Cycles Dual-UV 与 gsplat 迭代 3DGS 双层片场模型算子（路线 B · AAA），联合交付写实高斯层与物理网格底模。',
    badge: 'Cycles + 3DGS',
    vram: '24,576 MiB VRAM',
    output: 'set-package v1.2 (.spz + .glb)',
    adapterStatus: '执行适配已就绪',
    ready: true,
    chips: ['Route B', '.spz', 'Dual-UV'],
    specDetail: '经 station-runtime GPU 租约按需调度，执行 OptiX 光追烘焙与 gsplat 迭代重建并通过 G0–G5 双层片场审计。',
  },
  {
    id: 'world_dlss5',
    category: '神经渲染增强',
    name: 'World DLSS 5',
    operatorAppId: 'world-dlss5',
    desc: 'RTX 5090 DLSS 5 (honest_tench) Sim2Real 停帧、6-Cam BEV 与 1080p Take Log 逐帧神经渲染增强算子（路线 C）。',
    badge: 'DLSS 5 Sim2Real',
    vram: '16,384 MiB VRAM',
    output: '1080p Enhanced Frames',
    adapterStatus: '执行适配已就绪',
    ready: true,
    chips: ['Route C', 'DLSS 5', 'RTX 5090'],
    specDetail: '支持单帧停帧增强、六机位环视增强与 L2 封存 Take 稠密相机轨迹逐帧确定性回放增强。',
  },
  {
    id: 'world_capture',
    category: '3D 场景重建',
    name: 'World Capture',
    operatorAppId: 'world-capture',
    desc: '实拍照片与视频 GLOMAP 位姿 + 官方 gsplat 30,000 步 3DGS + Screened Poisson 网格底稿与可选去光照算子（路线 D · 实验）。',
    badge: 'Real-Capture 3DGS',
    vram: '10,240 MiB VRAM',
    output: 'scene.spz + mesh_draft',
    adapterStatus: '实验适配已就绪',
    ready: true,
    chips: ['Route D', '.spz', '实验'],
    specDetail: '经 station-runtime GPU 租约按需调度，仅接受 real_capture 来源清单，产出同子模型考题指标、写实高斯层与未修模网格底稿。',
  },
  {
    id: 'world_stage_ue5',
    category: '实时活片场',
    name: 'World Live Stage UE5',
    operatorAppId: 'world-stage-ue5',
    desc: 'RTX 5090 数字世界 L1 云端实时活片场运行时算子（UE5.5.4 Nanite + Hardware Lumen + 原生 Frame Bus 可插拔实时 DLSS 5）。',
    badge: 'UE5.5.4 Live Stage',
    vram: '28,672 MiB VRAM',
    output: 'WebRTC Stream + Take Log',
    adapterStatus: '执行适配已就绪',
    ready: true,
    chips: ['L1 Stage', 'Lumen', 'Nanite'],
    specDetail: '经受控会话租约按需连接 UE5.5.4 实时调灯、切机位、split_x 同轴对比卷轴与封存 Take 录制。',
  },
  {
    id: 'dual_uv',
    category: '几何与光照烘焙',
    name: 'Blender Dual-UV Baker',
    operatorAppId: null,
    desc: '与 3DGS 写实层配对生成可碰撞、可布光的 Dual-UV 高精 Mesh 物理底模，支持片场查看器九机位核对。',
    badge: 'Dual-UV Mesh',
    vram: '共享 RTX 5090',
    output: 'scene.glb (4K Baked)',
    adapterStatus: '中枢内建管线·已就绪',
    ready: true,
    chips: ['Dual-UV', '.glb', '4K'],
    specDetail: '无头 Blender 4.x 内建管线在 Linux K8s 5090 节点执行双层 UV 展开与光线追踪烘焙，交付可编辑物理底模。',
  },
]

const mcpTools = [
  { name: 'world.reconstruct', method: 'POST /api/v1/world/reconstruct', desc: '提交 3D 场景重建作业（route_a / route_b / route_c / route_d），按幂等键防重复扣费并绑定项目修订输入。' },
  { name: 'world.job_status', method: 'POST /api/v1/world/job/status', desc: '查询重建作业状态、阶段进度、重试次数与已发布修订号。' },
  { name: 'world.job_cancel', method: 'POST /api/v1/world/job/cancel', desc: '安全取消排队中或运行中的 3D 重建作业并触发 GPU 显存租约回收。' },
  { name: 'world.job_result', method: 'POST /api/v1/world/job/result', desc: '获取已通过 set-package v1.2 审计的重建结果与产物文件清单。' },
  { name: 'world.publish', method: 'POST /api/v1/world/publish', desc: '将重建产物原子提交至项目修订并签发可追溯资产版本。' },
]

const breadcrumbLabel = computed(() => {
  if (activeTab.value === 'instances') return '实例'
  if (activeTab.value === 'models') return '模型'
  if (activeTab.value === 'mcp') return 'MCP'
  return '任务'
})

const avgDurationLabel = computed(() => {
  const vals = jobs.value.map(j => j.total_seconds).filter((v): v is number => typeof v === 'number' && v > 0)
  if (!vals.length) return '—'
  const avg = vals.reduce((a, b) => a + b, 0) / vals.length
  return formatDuration(avg)
})

const filteredModels = computed(() => {
  const q = modelQuery.value.trim().toLowerCase()
  return modelCatalog.filter(m => {
    if (modelCategory.value !== 'all' && m.category !== modelCategory.value) return false
    if (!q) return true
    return (m.name + ' ' + m.desc + ' ' + m.category + ' ' + m.badge).toLowerCase().includes(q)
  })
})

function displayTitle(job: Job): string {
  const raw = (job.title || job.idempotency_key || job.job_id).trim()
  const m = /^wf-r\d+-([a-zA-Z0-9_]+)-\d+$/.exec(raw)
  if (m) return m[1]
  return raw
}

function displayDesc(job: Job): string {
  const engine = routeMeta[job.route]?.model || job.engine_version || 'HY-WorldMirror-2.0'
  if (job.state === 'succeeded') {
    return `${engine} 3D 场景重建已完成 · 阶段 ${job.stage || 'completed'} · 产物支持 set-package v1.2 审计与片场查看器预览。`
  }
  if (job.state === 'failed') {
    return `${engine} 3D 场景重建失败 · 原因：${job.stage || '执行异常'} · 项目 ${shortId(job.project_id)}。`
  }
  if (job.state === 'running' || job.state === 'acquiring' || job.state === 'validating') {
    return `${engine} 3D 场景重建进行中 · 当前阶段：${job.stage || job.state} · 第 ${job.attempt} 次尝试。`
  }
  return `${engine} 3D 场景重建任务 · 阶段 ${job.stage || job.state} · 项目 ${shortId(job.project_id)}。`
}

function formatTime(iso: string): string {
  if (!iso) return '—'
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return iso
  const pad = (n: number) => String(n).padStart(2, '0')
  return `${d.getFullYear()}/${d.getMonth() + 1}/${d.getDate()} ${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`
}

function formatDuration(sec?: number | null): string {
  if (sec == null || !Number.isFinite(sec) || sec <= 0) return '—'
  return sec >= 60 ? `${Math.floor(sec / 60)}m${Math.round(sec % 60)}s` : `${Math.round(sec)}s`
}

function shortId(id: string): string {
  return id.length > 18 ? `${id.slice(0, 8)}…${id.slice(-6)}` : id
}

function formatGaussians(n?: number | null): string {
  if (!n || n <= 0) return ''
  return n >= 1000 ? `${Math.round(n / 1000)}K GS` : `${n} GS`
}

function formatBytes(b?: number | null): string {
  if (!b || b <= 0) return ''
  if (b >= 1024 * 1024) return `${(b / (1024 * 1024)).toFixed(1)}MB`
  return `${Math.round(b / 1024)}KB`
}

function formatVram(mib?: number | null): string {
  if (!mib || mib <= 0) return ''
  return `${(mib / 1024).toFixed(1)}GB`
}

function cardCoverImage(job: Job): string {
  if (job.state === 'succeeded' && job.output_preview) return job.output_preview
  if (job.input_preview) return job.input_preview
  return ''
}

function cardPlaceholderText(job: Job): string {
  if (job.state === 'succeeded') return '已完成 · 暂无渲染截图'
  if (job.state === 'queued') return '开始前 · 排队等待 RTX 5090 准入'
  if (job.state === 'running' || job.state === 'acquiring' || job.state === 'validating') return '运行中 · 正在重建 3D 场景，完成后生成真实截图'
  if (job.state === 'failed') return `任务失败 · 无重建截图（${job.stage || '执行异常'}）`
  return '任务已取消 · 无重建截图'
}

function openDetail(job: Job) {
  closeMenus()
  detailJob.value = job
}

const canCleanup = computed(() => (counts.value.stale || 0) > 0 || (counts.value.failed || 0) > 0)
const cleanupSelectedCount = computed(() =>
  (cleanStale.value ? (counts.value.stale || 0) : 0) + (cleanFailed.value ? (counts.value.failed || 0) : 0),
)

function openCleanupModal() {
  const s = counts.value.stale || 0
  const f = counts.value.failed || 0
  cleanStale.value = s > 0
  cleanFailed.value = s === 0 && f > 0
  showCleanupModal.value = true
}

async function confirmCleanup() {
  if (busy.value || (!cleanStale.value && !cleanFailed.value)) return
  const current = generation
  busy.value = true
  errorMessage.value = ''
  try {
    await request('job/cleanup', {
      project_id: selectedProject.value,
      clean_stale: cleanStale.value,
      clean_failed: cleanFailed.value,
      clean_cancelled: false,
    })
    showCleanupModal.value = false
    if (current === generation) await refresh()
  } catch (err) {
    if (current === generation) errorMessage.value = err instanceof Error ? err.message : String(err)
  } finally {
    if (current === generation) busy.value = false
  }
}

function askDelete(job: Job) {
  closeMenus()
  pendingDelete.value = job
}

async function confirmDelete() {
  const job = pendingDelete.value
  if (!job || busy.value) return
  const current = generation
  busy.value = true
  errorMessage.value = ''
  try {
    await request('job/delete', { job_id: job.job_id })
    pendingDelete.value = null
    if (detailJob.value?.job_id === job.job_id) detailJob.value = null
    if (current === generation) await refresh()
  } catch (err) {
    pendingDelete.value = null
    if (current === generation) errorMessage.value = err instanceof Error ? err.message : String(err)
  } finally {
    if (current === generation) busy.value = false
  }
}

function toggleMenu(jobId: string) {
  openMenuId.value = openMenuId.value === jobId ? null : jobId
}

async function copyText(text: string) {
  closeMenus()
  try {
    await navigator.clipboard.writeText(text)
  } catch {
    // ignore clipboard restrictions
  }
}

async function request<T>(path: string, body: Record<string, unknown>): Promise<T> {
  const response = await appSDK.app.request({ method: 'POST', path: '/api/v1/world/' + path, body: body as Record<string, string> })
  if (response.status !== 200) throw new Error(`请求失败（HTTP ${response.status}）`)
  return response.data as unknown as T
}

async function refresh() {
  const current = ++generation
  loading.value = true
  errorMessage.value = ''
  try {
    const data = await request<ListResponse>('job/list', {
      project_id: selectedProject.value,
      status: selectedStatus.value,
      route: selectedRoute.value,
      q: searchQuery.value.trim(),
    })
    if (current !== generation) return
    jobs.value = Array.isArray(data.items) ? data.items : []
    total.value = typeof data.total === 'number' ? data.total : jobs.value.length
    counts.value = data.counts || {}
    projects.value = Array.isArray(data.projects) ? data.projects : []
    lastSync.value = formatTime(new Date().toISOString())
  } catch (err) {
    if (current === generation) {
      errorMessage.value = err instanceof Error ? err.message : String(err)
    }
  } finally {
    if (current === generation) loading.value = false
  }
}

async function act(job: Job, action: 'cancel' | 'publish' | 'viewer') {
  closeMenus()
  if (busy.value) return
  const current = generation
  busy.value = true
  errorMessage.value = ''
  try {
    if (action === 'viewer') {
      const target = buildWorldViewerOpenTarget({ assetId: job.asset_id!, versionId: job.asset_version_id! })
      await appSDK.capabilities.call('navigation.openApp', { ...target })
    } else if (action === 'publish') {
      await request('publish', {
        job_id: job.job_id,
        expected_revision_id: job.expected_revision_id || job.prior_revision_id || '',
        idempotency_key: 'publish-' + job.job_id,
      })
      if (current === generation) await refresh()
    } else {
      await request('job/cancel', { job_id: job.job_id })
      if (current === generation) await refresh()
    }
  } catch (err) {
    if (current === generation) errorMessage.value = err instanceof Error ? err.message : String(err)
  } finally {
    if (current === generation) busy.value = false
  }
}

async function openOperator(appId?: string | null) {
  if (!appId) return
  await appSDK.capabilities.call('navigation.openApp', { appId, path: '/' })
}

watch([selectedProject, selectedStatus, selectedRoute, searchQuery], () => {
  void refresh()
})
interface StageInstance {
  name?: string
  asset_id?: string
  asset_version_id?: string
  preview?: AssetFile
  cover?: string
  fps?: number
  progress?: string
  vram_mib?: number
  session_id: string
  project_id: string
  set_revision_id: string
  state: string
  gpu_uuids?: string[]
  hold_until?: string
  can_enter: boolean
  can_close: boolean
  can_retry?: boolean
  reason?: string
}
const dismissed = ref(new Set<string>())
interface StageList { hidden: number; items: StageInstance[]; capacity: number; occupied: number }
const instances = ref<StageList>()
const instanceQuery = ref('')
const instanceFilter = ref('')
const instanceError = ref('')
const instanceBusy = ref(false)
const label = (row: StageInstance) => row.state === 'streaming' ? '运行中' : row.state === 'sealing' ? '正在关闭' : row.state === 'failed' ? '启动失败' : '准备中'
const visibleStages = computed(() => instances.value?.items.filter(row => !dismissed.value.has(row.session_id) &&
  (!instanceFilter.value || instanceFilter.value === label(row)) &&
  (row.name || '暂无').toLowerCase().includes(instanceQuery.value.trim().toLowerCase())) ?? [])
const showHidden = computed(() => instances.value?.hidden && !instanceQuery.value.trim() && ['', '运行中'].includes(instanceFilter.value))
function countStages(state: string) {
  const count = instances.value?.items.filter(row => !dismissed.value.has(row.session_id) && label(row) === state).length || 0
  return count + (state === '运行中' ? instances.value?.hidden || 0 : 0)
}
function stageNote(row: StageInstance) {
  if (row.state === 'failed') {
    const reasons: Record<string, string> = { gpu_uuid_mismatch:'显卡分配异常', lease_rejected:'未能申请显卡', runtime_exited:'片场已停止', warm_rejected:'未能启动片场' }
    return reasons[row.reason || ''] || '片场未能启动'
  }
  if (row.hold_until) return '保持到 ' + new Date(row.hold_until).toLocaleString()
  if (row.state === 'streaming') return row.can_close ? '闲置后自动关闭' : '你可以观看此片场'
  if (row.state === 'sealing') return '正在释放显卡'
  return row.progress || '正在准备片场'
}
async function loadStageCover(row: StageInstance) {
  if (!row.preview || !row.asset_id || !row.asset_version_id) return
  try {
    row.cover = await assetFileURL(read, { asset_id: row.asset_id, asset_version_id: row.asset_version_id }, row.preview)
  } catch { row.cover = undefined }
}
async function openScene(row: StageInstance) {
  if (!row.asset_id || !row.asset_version_id) return
  const path = '/scene?' + new URLSearchParams({ asset:row.asset_id, version:row.asset_version_id })
  try { await appSDK.capabilities.call('navigation.openApp', { appId:'world', path }) }
  catch { instanceError.value = '暂时无法打开场景详情' }
}
async function loadStages() {
  if (instanceBusy.value) return
  instanceBusy.value = true
  instanceError.value = ''
  try {
    const response = await appSDK.app.request({ method: 'POST', path: '/api/v1/world/stage/list', body: {} })
    if (response.status !== 200) throw new Error(response.status === 403 ? '没有查看片场的权限' : '读取实例失败，请刷新重试')
    instances.value = response.data as unknown as StageList
    for (const item of instances.value.items) void loadStageCover(item)
  } catch (e) {
    instances.value = undefined
    instanceError.value = e instanceof Error ? e.message : '读取实例失败'
  } finally { instanceBusy.value = false }
}
watch(activeTab, tab => { if (tab === 'instances') void loadStages() })
const instanceRoute = useRoute()
watch(() => instanceRoute.query.tab, tab => {
  if (tab === 'instances') activeTab.value = 'instances'
}, { immediate:true })
async function enterStage(row?: StageInstance) {
  const path = row ? '/live-stage?' + new URLSearchParams({ project: row.project_id, version: row.asset_version_id || row.set_revision_id,
    revision: row.set_revision_id, ...(row.asset_id ? { asset: row.asset_id } : {}), ...(row.can_retry ? { enter: "1" } : { session: row.session_id }) }) : '/scene'
  try { await appSDK.capabilities.call('navigation.openApp', { appId: 'world', path }) }
  catch { instanceError.value = '无法打开数字世界，请检查应用权限' }
}
async function closeStage(row: StageInstance) {
  if (!row.can_close || instanceBusy.value) return
  if (!window.confirm(row.hold_until ? '这个片场设置了保持时间。确定取消保持并关闭吗？' : row.can_enter ? '关闭片场后，所有观看者都会断开连接。确定关闭吗？' : '确定取消启动片场吗？')) return
  instanceBusy.value = true
  try {
    await request('stage/close', { stage_session_id: row.session_id, reason: 'manual_user_close', release_hold: true, idempotency_key: crypto.randomUUID() })
  } catch { instanceError.value = '关闭失败，请刷新核对席位和片场状态'; return }
  finally { instanceBusy.value = false }
  await loadStages()
}
</script>

<template>
  <div class="vmp-page">
    <header class="vmp-head">
      <div class="vmp-breadcrumb">
        <span>World MCP</span>
        <span class="vmp-bc-sep">/</span>
        <span class="vmp-bc-cur">{{ breadcrumbLabel }}</span>
      </div>
      <h1 class="vmp-title">World MCP</h1>
      <p class="vmp-subtitle">统一 3D 世界与神经渲染重建工具，安装后查看能力，按需连接本地 RTX 5090 重建服务。</p>
    </header>

    <div class="vmp-tabs-bar">
      <nav class="vmp-tabs" aria-label="World MCP 页签">
        <button type="button" class="vmp-tab" :class="{ active: activeTab === 'tasks' }" @click="activeTab = 'tasks'">任务</button>
        <button type="button" class="vmp-tab" :class="{ active: activeTab === 'instances' }" @click="activeTab = 'instances'">实例</button>
        <button type="button" class="vmp-tab" :class="{ active: activeTab === 'models' }" @click="activeTab = 'models'">模型</button>
        <button type="button" class="vmp-tab" :class="{ active: activeTab === 'mcp' }" @click="activeTab = 'mcp'">MCP</button>
      </nav>
      <button type="button" class="vmp-refresh-pill" :disabled="activeTab === 'instances' ? instanceBusy : loading" @click="activeTab === 'instances' ? loadStages() : refresh()" >
        {{ (activeTab === 'instances' ? instanceBusy : loading) ? '同步中…' : '刷新数据' }}
      </button>
    </div>

    <!-- 01. 任务 Tab -->
    <section v-if="activeTab === 'tasks'" class="vmp-section">
      <div class="vmp-meta-lines">
        <p>任务状态同步：{{ lastSync || '—' }} · 数据按当前筛选统计。</p>
        <p>平均处理耗时：{{ avgDurationLabel }} · 数量按路线、项目和关键词汇总。</p>
      </div>

      <div class="vmp-toolbar">
        <label class="vmp-field vmp-field-search">
          <span>任务名称 / 场景</span>
          <input v-model="searchQuery" type="search" placeholder="搜索名称、场景标识或任务编号…" />
        </label>
        <label class="vmp-field vmp-field-select">
          <span>路线</span>
          <select v-model="selectedRoute">
            <option value="all">全部路线</option>
            <option value="route_a">Route A · HY-WorldMirror-2.0</option>
            <option value="route_b">Route B · Multi-View Projection</option>
            <option value="route_c">Route C · Custom</option>
            <option value="route_d">Route D 实拍重建（实验）</option>
          </select>
        </label>
        <label class="vmp-field vmp-field-select">
          <span>所属项目</span>
          <select v-model="selectedProject">
            <option value="all">全部项目</option>
            <option v-for="pid in projects" :key="pid" :value="pid">{{ shortId(pid) }}</option>
          </select>
        </label>
        <div class="vmp-toolbar-right">
          <div class="vmp-view-switch" role="group" aria-label="视图模式">
            <button type="button" :class="{ active: viewMode === 'gallery' }" @click="viewMode = 'gallery'">画廊模式</button>
            <button type="button" :class="{ active: viewMode === 'table' }" @click="viewMode = 'table'">工单表格</button>
          </div>
          <button
            type="button"
            class="vmp-cleanup-btn"
            :class="{ amber: (counts.stale || 0) > 0 }"
            :disabled="!canCleanup"
            @click="openCleanupModal"
          >
            清理
          </button>
        </div>
      </div>

      <div class="vmp-chips">
        <button
          v-for="chip in statusChips"
          :key="chip.key"
          type="button"
          class="vmp-chip"
          :class="{ active: selectedStatus === chip.key }"
          @click="selectedStatus = chip.key"
        >
          <span v-if="chip.icon" class="vmp-chip-icon">{{ chip.icon }}</span>
          <span>{{ chip.label }}</span>
          <span v-if="chip.key !== 'all'" class="vmp-chip-count">{{ counts[chip.key] || 0 }}</span>
        </button>
      </div>

      <p v-if="errorMessage" class="vmp-alert" role="alert">
        <span>{{ errorMessage }}</span>
        <button type="button" class="vmp-refresh-pill" @click="refresh">重试</button>
      </p>

      <p v-if="loading && !jobs.length" class="vmp-empty">正在读取任务…</p>
      <p v-else-if="!jobs.length" class="vmp-empty">暂无符合条件的 3D 重建任务。</p>

      <!-- 画廊模式 -->
      <div v-else-if="viewMode === 'gallery'" class="vmp-grid">
        <article
          v-for="job in jobs"
          :key="job.job_id"
          class="vmp-card clickable"
          :class="{ 'menu-open': openMenuId === job.job_id }"
          tabindex="0"
          @click="openDetail(job)"
          @keydown.enter="openDetail(job)"
        >
          <div class="vmp-thumb" :class="job.state">
            <img
              v-if="cardCoverImage(job)"
              :src="cardCoverImage(job)"
              :alt="job.state === 'succeeded' ? `${displayTitle(job)} 运行后真实渲染截图` : `${displayTitle(job)} 开始前输入参考图`"
              class="vmp-thumb-img"
            />
            <div v-else class="vmp-thumb-empty">
              <span class="vmp-thumb-phase">{{ job.state === 'queued' ? '开始前' : job.state === 'running' ? '运行中' : '运行后' }}</span>
              <span class="vmp-thumb-hint">{{ cardPlaceholderText(job) }}</span>
            </div>

            <div class="vmp-thumb-top">
              <div class="vmp-identity-pill">
                <strong>{{ routeMeta[job.route]?.model || 'HY-WorldMirror-2.0' }}</strong>
                <span class="vmp-x">×</span>
                <svg class="vmp-local-icon" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" aria-hidden="true">
                  <rect x="3" y="4" width="18" height="12" rx="2" />
                  <path d="M8 20h8m-4-4v4" />
                </svg>
                <span>{{ routeMeta[job.route]?.channel || '本地' }}</span>
              </div>
              <span class="vmp-status-badge" :class="job.state">{{ statusLabels[job.state] || job.state }}</span>
            </div>

            <div class="vmp-thumb-bottom">
              <span>{{ formatTime(job.updated_at) }}</span>
              <span>运行 {{ formatDuration(job.total_seconds) }}</span>
            </div>
          </div>

          <div class="vmp-card-body">
            <div class="vmp-card-title" :title="job.title || job.job_id">{{ displayTitle(job) }}</div>
            <p class="vmp-card-desc" :title="displayDesc(job)">{{ displayDesc(job) }}</p>
            <div class="vmp-card-foot">
              <div class="vmp-tags">
                <span class="vmp-tag">{{ routeMeta[job.route]?.code || '3DGS' }}</span>
                <span v-if="formatGaussians(job.exported_gaussians)" class="vmp-tag">{{ formatGaussians(job.exported_gaussians) }}</span>
                <span v-if="formatBytes(job.spz_bytes)" class="vmp-tag">{{ formatBytes(job.spz_bytes) }}</span>
                <span v-else class="vmp-tag">{{ routeMeta[job.route]?.ext || '.spz' }}</span>
                <span v-if="formatVram(job.peak_vram_mib)" class="vmp-tag">{{ formatVram(job.peak_vram_mib) }}</span>
                <span v-else class="vmp-tag">{{ job.route === 'route_a' ? 'Route A' : job.route }}</span>
                <span v-if="job.published_revision_id" class="vmp-tag accent">已发布</span>
              </div>
              <div class="vmp-more-wrap">
                <button type="button" class="vmp-more-btn" aria-label="更多操作" @click.stop="toggleMenu(job.job_id)">···</button>
                <div v-if="openMenuId === job.job_id" class="vmp-menu" role="menu" @click.stop>
                  <button type="button" class="vmp-menu-item" role="menuitem" @click="openDetail(job)">
                    查看前后对比详情
                  </button>
                  <button
                    v-if="job.asset_id && job.asset_version_id"
                    type="button"
                    class="vmp-menu-item"
                    role="menuitem"
                    @click="act(job, 'viewer')"
                  >
                    在片场查看器打开
                  </button>
                  <button
                    v-if="job.state === 'succeeded' && !job.published_revision_id && job.expected_revision_id"
                    type="button"
                    class="vmp-menu-item"
                    role="menuitem"
                    @click="act(job, 'publish')"
                  >
                    发布为片场包
                  </button>
                  <button
                    v-if="['queued', 'acquiring', 'running', 'validating'].includes(job.state)"
                    type="button"
                    class="vmp-menu-item danger"
                    role="menuitem"
                    @click="act(job, 'cancel')"
                  >
                    取消重建任务
                  </button>
                  <button type="button" class="vmp-menu-item" role="menuitem" @click="copyText(job.job_id)">
                    复制任务编号
                  </button>
                  <button type="button" class="vmp-menu-item danger" role="menuitem" @click="askDelete(job)">
                    删除任务
                  </button>
                </div>
              </div>
            </div>
          </div>
        </article>
      </div>

      <!-- 工单表格模式 -->
      <div v-else class="vmp-table-wrap">
        <table class="vmp-table">
          <thead>
            <tr>
              <th>任务名称</th>
              <th>模型 / 路线</th>
              <th>状态</th>
              <th>阶段 / 原因</th>
              <th>所属项目</th>
              <th>耗时</th>
              <th>更新时间</th>
              <th>操作</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="job in jobs" :key="job.job_id">
              <td>
                <div class="vmp-td-title">{{ displayTitle(job) }}</div>
                <div class="vmp-td-sub">{{ shortId(job.job_id) }}</div>
              </td>
              <td>{{ routeMeta[job.route]?.model || 'HY-WorldMirror-2.0' }} · 本地</td>
              <td><span class="vmp-status-badge inline" :class="job.state">{{ statusLabels[job.state] || job.state }}</span></td>
              <td class="vmp-td-mono">{{ job.stage || '—' }}</td>
              <td class="vmp-td-mono">{{ shortId(job.project_id) }}</td>
              <td>{{ formatDuration(job.total_seconds) }}</td>
              <td>{{ formatTime(job.updated_at) }}</td>
              <td>
                <button
                  v-if="['queued', 'acquiring', 'running', 'validating'].includes(job.state)"
                  type="button"
                  class="vmp-refresh-pill"
                  :disabled="busy"
                  @click="act(job, 'cancel')"
                >
                  取消
                </button>
                <button
                  v-else-if="job.asset_id && job.asset_version_id"
                  type="button"
                  class="vmp-refresh-pill"
                  :disabled="busy"
                  @click="act(job, 'viewer')"
                >
                  查看器
                </button>
                <span v-else class="vmp-td-sub">—</span>
              </td>
            </tr>
          </tbody>
        </table>
      </div>
    </section>

    <!-- 实例 -->
    <section v-else-if="activeTab === 'instances'" class="vmp-section st-list">
      <p>正在占用显卡的 UE5 片场。用完请关闭，显卡才会让出来。</p>
      <header>
        <label>片场名称<input v-model="instanceQuery" placeholder="搜索片场" type="search"></label>
        <div v-if="instances" class="st-capacity" role="status">
          <strong><i v-for="n in instances.capacity" :key="n" :class="{used: n <= instances.occupied}"></i> 已开 {{ instances.occupied }} / {{ instances.capacity }}</strong>
          <small>{{ instances.occupied >= instances.capacity ? '已开满' : '还能开 ' + (instances.capacity - instances.occupied) + ' 个' }}</small>
        </div>
      </header>
      <nav class="st-filters" aria-label="筛选状态">
        <button v-for="s in ['', '运行中','准备中','正在关闭','启动失败']" :key="s"
          :aria-pressed="instanceFilter === s" @click="instanceFilter = s">
          {{ s || '全部状态' }}
          <span v-if="s && instances">{{ countStages(s) }}</span>
        </button>
      </nav>
      <p v-if="instanceError" role="alert">{{ instanceError }}</p>
      <p v-if="instanceBusy" role="status">正在读取实例…</p>
      <template v-else-if="instances">
        <div v-if="!instances.occupied && !instances.items.some(row => !dismissed.has(row.session_id))" class="empty-stages">
          <h3>没有正在运行的片场</h3><p>去数字世界的“场景”里挑一个，点“用 UE5 打开”。</p><button class="btn" @click="enterStage()">去场景</button>
        </div>
        <article v-for="row in visibleStages" :key="row.session_id">
          <button class="cover" :disabled="!row.asset_id" :aria-label="'查看' + (row.name || '场景')" @click="openScene(row)">
            <img v-if="row.cover" :src="row.cover" alt="" @error="row.cover = undefined"><span v-else>暂无</span>
          </button>
          <div class="st-name">
            <button v-if="row.asset_id" class="scene-link" @click="openScene(row)">{{ row.name || '暂无' }}</button>
            <strong v-else>{{ row.name || '暂无' }}</strong>
            <span class="st-state" :data-state="row.state">{{ label(row) }}</span>
            <p>{{ stageNote(row) }}</p>
          </div>
          <dl>
            <div><dt>显卡</dt><dd>{{ row.gpu_uuids?.[0] ? 'GPU · ' + row.gpu_uuids[0].slice(-8) : '暂无' }}</dd></div>
            <div><dt>显存</dt><dd>{{ row.vram_mib != null ? row.vram_mib + ' MiB' : '暂无' }}</dd></div>
            <div><dt>帧率</dt><dd>{{ row.fps ? row.fps.toFixed(1) + ' 帧/秒' : '暂无' }}</dd></div>
          </dl>
          <div class="st-actions">
            <template v-if="row.state === 'failed'">
              <button :disabled="!row.can_retry" @click="enterStage(row)">重试</button>
              <button @click="dismissed.add(row.session_id)">清除</button>
            </template>
            <template v-else-if="row.state !== 'sealing'">
              <button :class="{primary:row.can_enter}" @click="enterStage(row)">{{ row.can_enter ? '进入片场' : '查看进度' }}</button>
              <button :disabled="!row.can_close" @click="closeStage(row)">{{ row.can_enter ? '关闭' : '取消' }}</button>
            </template>
          </div>
        </article>
        <article v-if="showHidden"><div class="cover"></div><div class="st-name"><strong>其他项目的片场</strong><span class="st-state" data-state="streaming">运行中</span><p>你没有查看权限</p></div></article>
        <div v-else-if="!visibleStages.length && (instances.occupied || instances.items.some(row => !dismissed.has(row.session_id)))" class="empty-stages">没有符合条件的实例</div>
      </template>
    </section>
    <section v-else-if="activeTab === 'models'" class="vmp-section">
      <div class="vmp-meta-lines">
        <p>任务状态同步：{{ lastSync || '—' }} · 数据按当前筛选统计。</p>
        <p>按模型或渠道查看用途、规格与资料状态。</p>
      </div>

      <div class="vmp-toolbar">
        <label class="vmp-field vmp-field-select">
          <span>查看方式</span>
          <select disabled>
            <option>按渠道查看</option>
          </select>
        </label>
        <label class="vmp-field vmp-field-search">
          <span>搜索模型</span>
          <input v-model="modelQuery" type="search" placeholder="模型名称或用途" />
        </label>
        <label class="vmp-field vmp-field-select">
          <span>业务</span>
          <select v-model="modelCategory">
            <option value="all">全部业务</option>
            <option value="3D 场景重建">3D 场景重建</option>
            <option value="神经渲染增强">神经渲染增强</option>
            <option value="实时活片场">实时活片场</option>
            <option value="几何与光照烘焙">几何与光照烘焙</option>
          </select>
        </label>
        <label class="vmp-field vmp-field-select">
          <span>渠道</span>
          <select disabled>
            <option>全部渠道</option>
          </select>
        </label>
      </div>

      <p class="vmp-catalog-count">{{ filteredModels.length }} 个模型卡片 · {{ modelCatalog.length }} 条目录能力 · 1 个渠道</p>

      <div class="vmp-channel-box">
        <div class="vmp-channel-head">
          <div class="vmp-channel-title">
            <span class="vmp-channel-icon-box" aria-hidden="true">
              <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" width="14" height="14">
                <rect x="3" y="4" width="18" height="12" rx="2" />
                <path d="M8 20h8m-4-4v4" />
              </svg>
            </span>
            <strong>本地</strong>
          </div>
          <div class="vmp-channel-pills">
            <span class="vmp-soft-pill">已审核规格</span>
            <span class="vmp-soft-pill">{{ filteredModels.length }} 个模型</span>
            <span class="vmp-soft-pill">RTX 5090 节点按需调度</span>
          </div>
        </div>

        <div class="vmp-model-grid">
          <article v-for="m in filteredModels" :key="m.id" class="vmp-model-card" :data-model-id="m.id">
            <div class="vmp-model-cat">{{ m.category }}</div>
            <h3 class="vmp-model-name">{{ m.name }}</h3>
            <p class="vmp-model-desc">{{ m.desc }}</p>
            <div><span class="vmp-model-badge">{{ m.badge }}</span></div>

            <div class="vmp-model-kv">
              <span>显存预算</span>
              <strong>{{ m.vram }}</strong>
            </div>
            <div class="vmp-model-kv">
              <span>输出规范</span>
              <strong>{{ m.output }}</strong>
            </div>

            <div class="vmp-model-status" :class="{ muted: !m.ready }">{{ m.adapterStatus }}</div>

            <div class="vmp-model-foot">
              <span v-if="!m.operatorAppId" class="vmp-model-foot-label">输出规格</span>
              <div class="vmp-tags">
                <span v-for="c in m.chips" :key="c" class="vmp-tag">{{ c }}</span>
              </div>
              <button
                v-if="m.operatorAppId"
                type="button"
                class="vmp-open-operator-btn"
                :data-open-operator="m.operatorAppId"
                @click.stop="openOperator(m.operatorAppId)"
              >
                打开算子 ↗
              </button>
            </div>

            <button type="button" class="vmp-spec-toggle" @click="expandedModel[m.id] = !expandedModel[m.id]">
              {{ expandedModel[m.id] ? '▾' : '▸' }} 能力规格与审核状态
            </button>
            <p v-if="expandedModel[m.id]" class="vmp-spec-detail">{{ m.specDetail }}</p>
          </article>
        </div>
      </div>
    </section>

    <!-- 03. MCP Tab -->
    <section v-else class="vmp-section">
      <div class="vmp-meta-lines">
        <p>服务状态：已连接 · app-world 业务总线（5 项一等公民单点工具）。</p>
        <p>所有工具遵循幂等键、项目修订边界与 set-package v1.2 审计门禁。</p>
      </div>

      <div class="vmp-channel-box">
        <div class="vmp-channel-head">
          <div class="vmp-channel-title">
            <strong>World MCP Server</strong>
          </div>
          <div class="vmp-channel-pills">
            <span class="vmp-status-badge inline succeeded">已连接</span>
            <span class="vmp-soft-pill">{{ mcpTools.length }} 项 MCP 工具</span>
          </div>
        </div>

        <div class="vmp-mcp-grid">
          <article v-for="t in mcpTools" :key="t.name" class="vmp-model-card">
            <div class="vmp-model-kv">
              <code class="vmp-mcp-code">{{ t.name }}</code>
              <span class="vmp-status-badge inline succeeded">已注册</span>
            </div>
            <p class="vmp-model-desc">{{ t.desc }}</p>
            <div class="vmp-td-sub">{{ t.method }}</div>
          </article>
        </div>
      </div>
    </section>

    <!-- 任务详情：开始前 vs 运行后 对比弹窗 -->
    <div v-if="detailJob" class="vmp-modal-backdrop" role="dialog" aria-modal="true" @click.self="detailJob = null">
      <div class="vmp-modal">
        <div class="vmp-modal-head">
          <div class="vmp-modal-title-wrap">
            <h2>{{ displayTitle(detailJob) }}</h2>
            <span class="vmp-status-badge inline" :class="detailJob.state">{{ statusLabels[detailJob.state] || detailJob.state }}</span>
          </div>
          <button type="button" class="vmp-refresh-pill" @click="detailJob = null">关闭</button>
        </div>

        <div class="vmp-compare-grid">
          <section class="vmp-compare-pane">
            <div class="vmp-pane-head">
              <span class="vmp-pane-pill">开始前</span>
              <strong>输入参考与先验配置</strong>
            </div>
            <div class="vmp-pane-media">
              <img v-if="detailJob.input_preview" :src="detailJob.input_preview" alt="开始前输入参考图" class="vmp-pane-img" />
              <div v-else class="vmp-pane-empty">未附带开始前输入参考图（{{ detailJob.input_count || 0 }} 项先验输入）</div>
            </div>
            <dl class="vmp-kv-list">
              <div><dt>任务编号</dt><dd>{{ detailJob.job_id }}</dd></div>
              <div><dt>所属项目</dt><dd>{{ detailJob.project_id }}</dd></div>
              <div><dt>重建路线</dt><dd>{{ routeMeta[detailJob.route]?.model || 'HY-WorldMirror-2.0' }}（{{ detailJob.route }}）</dd></div>
              <div><dt>先验输入</dt><dd>{{ detailJob.input_count || 0 }} 项 · {{ shortId(detailJob.input_digest || '—') }}</dd></div>
            </dl>
          </section>

          <section class="vmp-compare-pane">
            <div class="vmp-pane-head">
              <span class="vmp-pane-pill after" :class="detailJob.state">运行后</span>
              <strong>真实渲染截图与 3D 产物</strong>
            </div>
            <div class="vmp-pane-media">
              <img v-if="detailJob.state === 'succeeded' && detailJob.output_preview" :src="detailJob.output_preview" alt="运行后真实渲染截图" class="vmp-pane-img" />
              <div v-else class="vmp-pane-empty">{{ cardPlaceholderText(detailJob) }}</div>
            </div>
            <dl class="vmp-kv-list">
              <div><dt>当前阶段</dt><dd>{{ detailJob.stage || detailJob.state }}</dd></div>
              <div><dt>运行耗时</dt><dd>{{ formatDuration(detailJob.total_seconds) }}</dd></div>
              <div><dt>导出高斯数</dt><dd>{{ detailJob.exported_gaussians ? detailJob.exported_gaussians.toLocaleString() : '—' }}</dd></div>
              <div><dt>SPZ 体积 / 显存</dt><dd>{{ formatBytes(detailJob.spz_bytes) || '—' }} / {{ formatVram(detailJob.peak_vram_mib) || '—' }}</dd></div>
              <div v-if="detailJob.spz_sha256"><dt>SPZ SHA256</dt><dd>{{ shortId(detailJob.spz_sha256) }}</dd></div>
            </dl>
          </section>
        </div>

        <div class="vmp-modal-foot">
          <button type="button" class="vmp-refresh-pill" @click="copyText(detailJob.job_id)">复制任务编号</button>
          <div class="vmp-modal-actions">
            <button
              v-if="['queued', 'acquiring', 'running', 'validating'].includes(detailJob.state)"
              type="button"
              class="vmp-refresh-pill danger"
              :disabled="busy"
              @click="act(detailJob, 'cancel')"
            >
              取消重建任务
            </button>
            <button
              v-if="detailJob.state === 'succeeded' && !detailJob.published_revision_id && detailJob.expected_revision_id"
              type="button"
              class="btn primary"
              :disabled="busy"
              @click="act(detailJob, 'publish')"
            >
              发布为片场包
            </button>
            <button
              v-if="detailJob.asset_id && detailJob.asset_version_id"
              type="button"
              class="btn primary"
              :disabled="busy"
              @click="act(detailJob, 'viewer')"
            >
              在片场查看器打开
            </button>
          </div>
        </div>
      </div>
    </div>

    <!-- 清理任务弹窗（对齐 Video MCP / Image MCP） -->
    <div v-if="showCleanupModal" class="vmp-modal-backdrop" role="dialog" aria-modal="true" @click.self="showCleanupModal = false">
      <div class="vmp-modal vmp-modal-sm">
        <div class="vmp-modal-head">
          <div class="vmp-modal-title-wrap">
            <h2>清理任务</h2>
          </div>
          <button type="button" class="vmp-refresh-pill" @click="showCleanupModal = false">关闭</button>
        </div>

        <p class="vmp-cleanup-desc">请选择需要批量统一清理的 3D 重建任务类别：</p>
        <div class="vmp-cleanup-options">
          <label class="vmp-cleanup-card" :class="{ 'checked-amber': cleanStale }">
            <input v-model="cleanStale" type="checkbox" />
            <div class="vmp-cleanup-body">
              <div class="vmp-cleanup-top">
                <span class="vmp-cleanup-title">超时 / 卡死任务 <span class="vmp-default-pill">默认勾选</span></span>
                <span class="vmp-count-badge amber">{{ counts.stale || 0 }} 项</span>
              </div>
              <div class="vmp-cleanup-sub">清理排队或运行超过 30 分钟仍未收敛的超时、断连或僵尸重建任务记录。</div>
            </div>
          </label>

          <label class="vmp-cleanup-card" :class="{ 'checked-danger': cleanFailed }">
            <input v-model="cleanFailed" type="checkbox" />
            <div class="vmp-cleanup-body">
              <div class="vmp-cleanup-top">
                <span class="vmp-cleanup-title">已失败任务</span>
                <span class="vmp-count-badge danger">{{ counts.failed || 0 }} 项</span>
              </div>
              <div class="vmp-cleanup-sub">一并批量清理移除当前列表中所有状态为「失败」的重建任务记录。</div>
            </div>
          </label>
        </div>

        <div class="vmp-modal-foot">
          <span class="vmp-cleanup-hint">共 {{ cleanupSelectedCount }} 项待清理</span>
          <div class="vmp-modal-actions">
            <button type="button" class="vmp-refresh-pill" @click="showCleanupModal = false">取消</button>
            <button
              type="button"
              class="btn primary"
              :disabled="busy || cleanupSelectedCount === 0"
              @click="confirmCleanup"
            >
              {{ busy ? '清理中…' : '确认清理' }}
            </button>
          </div>
        </div>
      </div>
    </div>

    <!-- 单任务删除确认弹窗 -->
    <div v-if="pendingDelete" class="vmp-modal-backdrop" role="dialog" aria-modal="true" @click.self="pendingDelete = null">
      <div class="vmp-modal vmp-modal-sm">
        <div class="vmp-modal-head">
          <div class="vmp-modal-title-wrap">
            <h2>删除任务</h2>
          </div>
          <button type="button" class="vmp-refresh-pill" @click="pendingDelete = null">关闭</button>
        </div>
        <p class="vmp-cleanup-desc">确认删除任务「{{ displayTitle(pendingDelete) }}」（{{ shortId(pendingDelete.job_id) }}）吗？此操作不可恢复。</p>
        <div class="vmp-modal-foot">
          <span />
          <div class="vmp-modal-actions">
            <button type="button" class="vmp-refresh-pill" @click="pendingDelete = null">取消</button>
            <button type="button" class="vmp-refresh-pill danger" :disabled="busy" @click="confirmDelete">
              {{ busy ? '删除中…' : '确认删除' }}
            </button>
          </div>
        </div>
      </div>
    </div>
  </div>
</template>

<style scoped>
.vmp-page {
  width: 100%;
  min-width: 0;
  /* Studio supplies the embedded page gutters. */
  padding: 0;
  color: var(--ink, #17231e);
}

.vmp-head { margin-bottom: 14px; }
.vmp-breadcrumb { display: flex; align-items: center; gap: 6px; font-size: 12px; color: var(--muted, #6b7a73); margin-bottom: 6px; }
.vmp-bc-sep { opacity: .6; }
.vmp-bc-cur { color: var(--ink, #17231e); font-weight: 500; }
.vmp-title { font-size: 26px; font-weight: 700; letter-spacing: -.4px; line-height: 1.2; color: var(--ink, #17231e); }
.vmp-subtitle { margin-top: 6px; font-size: 13px; color: var(--muted, #6b7a73); }

@media (max-width: 1600px) {
  body[data-theme=light] .vmp-head {
    background-image: linear-gradient(90deg, #322f2ea6 560px, transparent 800px), var(--fusion-heading);
  }
}
body[data-theme=light] .vmp-head :is(.vmp-breadcrumb, .vmp-bc-cur, .vmp-subtitle) {
  color: #faf8f4;
  text-shadow: 0 1px 4px #26222075;
}

.vmp-tabs-bar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 16px;
  border-bottom: 1px solid var(--line, #e2e8e5);
  margin-bottom: 14px;
}
.vmp-tabs { display: flex; align-items: center; gap: 22px; }
.vmp-tab {
  position: relative;
  padding: 8px 2px 10px;
  font-size: 13px;
  font-weight: 500;
  color: var(--muted, #6b7a73);
}
.vmp-tab:hover { color: var(--ink, #17231e); }
.vmp-tab.active {
  color: var(--accent, #14966e);
  font-weight: 600;
}
.vmp-tab.active::after {
  content: '';
  position: absolute;
  left: 0;
  right: 0;
  bottom: -1px;
  height: 2px;
  border-radius: 2px;
  background: var(--accent, #14966e);
}

.vmp-refresh-pill {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  padding: 5px 12px;
  border-radius: 999px;
  border: 1px solid var(--line, #dbe3df);
  background: var(--panel, #ffffff);
  color: var(--muted, #5c6b64);
  font-size: 12px;
}
.vmp-refresh-pill:hover:not(:disabled) { color: var(--ink, #17231e); border-color: var(--accent, #14966e); }

.vmp-meta-lines {
  display: flex;
  flex-direction: column;
  gap: 3px;
  margin-bottom: 14px;
  font-size: 12px;
  color: var(--muted, #6b7a73);
}

.vmp-toolbar {
  display: flex;
  align-items: flex-end;
  gap: 12px;
  flex-wrap: wrap;
  margin-bottom: 14px;
}
.vmp-field {
  display: flex;
  flex-direction: column;
  gap: 5px;
  font-size: 11px;
  color: var(--muted, #6b7a73);
}
.vmp-field-search { flex: 1 1 260px; max-width: 360px; }
.vmp-field-select { flex: 0 1 190px; min-width: 150px; }
.vmp-field input,
.vmp-field select {
  height: 34px;
  padding: 0 12px;
  border: 1px solid var(--line, #dce3df);
  border-radius: 8px;
  background: var(--panel, #ffffff);
  color: var(--ink, #17231e);
  font-size: 13px;
}
.vmp-toolbar-right {
  margin-left: auto;
  display: flex;
  align-items: center;
  gap: 8px;
}
.vmp-view-switch {
  display: inline-flex;
  border: 1px solid var(--line, #dce3df);
  border-radius: 8px;
  background: var(--panel, #ffffff);
  padding: 2px;
}
.vmp-view-switch button {
  padding: 5px 11px;
  border-radius: 6px;
  font-size: 12px;
  color: var(--muted, #6b7a73);
}
.vmp-view-switch button.active {
  background: var(--subtle, #edf2ef);
  color: var(--ink, #17231e);
  font-weight: 600;
}

.vmp-chips {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 8px;
  margin-bottom: 16px;
}
.vmp-chip {
  display: inline-flex;
  align-items: center;
  gap: 5px;
  height: 28px;
  padding: 0 12px;
  border-radius: 999px;
  border: 1px solid var(--line, #dce3df);
  background: var(--panel, #ffffff);
  color: var(--muted, #5d6c65);
  font-size: 12px;
}
.vmp-chip.active {
  background: rgba(20, 150, 110, 0.1);
  border-color: rgba(20, 150, 110, 0.45);
  color: var(--accent, #14966e);
  font-weight: 600;
}
.vmp-chip-icon { font-size: 11px; }
.vmp-chip-count { font-variant-numeric: tabular-nums; opacity: .85; }

.vmp-alert {
  display: flex;
  align-items: center;
  justify-content: space-between;
  padding: 10px 14px;
  border-radius: 10px;
  border: 1px solid var(--danger, #dc2626);
  background: var(--panel, #ffffff);
  color: var(--danger, #dc2626);
  font-size: 13px;
  margin-bottom: 14px;
}
.vmp-empty { padding: 48px 16px; text-align: center; color: var(--muted, #6b7a73); font-size: 13px; }

/* 6-column responsive gallery grid matching Video MCP */
.vmp-grid {
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(238px, 1fr));
  gap: 14px;
}
.vmp-card {
  position: relative;
  display: flex;
  flex-direction: column;
  border: 1px solid var(--line, #e1e7e4);
  border-radius: 12px;
  background: var(--panel, #ffffff);
  overflow: visible;
  transition: border-color .15s ease, box-shadow .15s ease;
}
.vmp-card:hover {
  border-color: rgba(20, 150, 110, 0.35);
  box-shadow: 0 4px 16px rgba(15, 23, 20, 0.06);
}
.vmp-card.clickable { cursor: pointer; }
.vmp-card.menu-open { z-index: 25; }

.vmp-thumb {
  position: relative;
  aspect-ratio: 16 / 10;
  border-radius: 11px 11px 0 0;
  overflow: hidden;
  background: #172126;
}
.vmp-thumb-img {
  position: absolute;
  inset: 0;
  width: 100%;
  height: 100%;
  object-fit: cover;
  display: block;
}
.vmp-thumb-empty {
  position: absolute;
  inset: 0;
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  gap: 6px;
  padding: 28px 14px 24px;
  text-align: center;
  background: linear-gradient(145deg, #1b2429 0%, #131a1e 100%);
  color: rgba(235, 242, 239, 0.85);
}
.vmp-thumb-phase {
  padding: 2px 8px;
  border-radius: 999px;
  font-size: 10px;
  font-weight: 600;
  background: rgba(255, 255, 255, 0.1);
  color: rgba(255, 255, 255, 0.85);
}
.vmp-thumb-hint { font-size: 11px; line-height: 1.4; color: rgba(203, 213, 209, 0.78); }
.vmp-thumb-top {
  position: relative;
  z-index: 2;
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 6px;
  padding: 8px 9px 0;
}
.vmp-identity-pill {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  max-width: 72%;
  padding: 3px 8px;
  border-radius: 6px;
  background: rgba(14, 21, 25, 0.78);
  color: #f1f5f4;
  font-size: 10.5px;
  line-height: 1.3;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.vmp-x { opacity: .65; }
.vmp-local-icon { width: 12px; height: 12px; flex: none; opacity: .9; }

.vmp-status-badge {
  display: inline-flex;
  align-items: center;
  padding: 2px 8px;
  border-radius: 999px;
  font-size: 10.5px;
  font-weight: 600;
  background: rgba(255, 255, 255, 0.92);
  color: #4b5a53;
  white-space: nowrap;
}
.vmp-status-badge.inline { border: 1px solid var(--line, #dce3df); }
.vmp-status-badge.succeeded { background: rgba(230, 248, 240, 0.95); color: #0f8a63; }
.vmp-status-badge.failed { background: rgba(254, 236, 236, 0.95); color: #c83232; }
.vmp-status-badge.running,
.vmp-status-badge.acquiring,
.vmp-status-badge.validating { background: rgba(254, 245, 227, 0.96); color: #b7791f; }

.vmp-thumb-bottom {
  position: absolute;
  left: 0;
  right: 0;
  bottom: 0;
  z-index: 2;
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 6px;
  padding: 18px 9px 7px;
  background: linear-gradient(to top, rgba(10, 15, 18, 0.85), transparent);
  color: rgba(241, 245, 244, 0.92);
  font-size: 10.5px;
  font-variant-numeric: tabular-nums;
}

.vmp-card-body {
  padding: 11px 12px 10px;
  display: flex;
  flex-direction: column;
  gap: 5px;
  flex: 1;
}
.vmp-card-title {
  font-size: 13.5px;
  font-weight: 650;
  color: var(--ink, #17231e);
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.vmp-card-desc {
  font-size: 11.5px;
  line-height: 1.45;
  color: var(--muted, #6b7a73);
  display: -webkit-box;
  -webkit-line-clamp: 2;
  -webkit-box-orient: vertical;
  overflow: hidden;
  min-height: 33px;
}
.vmp-card-foot {
  margin-top: auto;
  padding-top: 8px;
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 6px;
}
.vmp-tags { display: flex; flex-wrap: wrap; gap: 4px; }
.vmp-tag {
  display: inline-flex;
  align-items: center;
  padding: 1px 6px;
  border-radius: 4px;
  border: 1px solid var(--line, #e2e7e5);
  background: var(--subtle, #f5f7f6);
  color: var(--muted, #5c6b64);
  font-size: 10.5px;
}
.vmp-tag.accent { border-color: rgba(20, 150, 110, 0.4); color: var(--accent, #14966e); background: rgba(20, 150, 110, 0.08); }

.vmp-more-wrap { position: relative; flex: none; }
.vmp-more-btn {
  width: 24px;
  height: 22px;
  border-radius: 6px;
  border: 1px solid var(--line, #e2e7e5);
  background: var(--panel, #ffffff);
  color: var(--muted, #5c6b64);
  font-size: 12px;
  line-height: 1;
}
.vmp-more-btn:hover { background: var(--subtle, #edf2ef); color: var(--ink, #17231e); }
.vmp-menu {
  position: absolute;
  right: 0;
  bottom: calc(100% + 4px);
  z-index: 30;
  min-width: 144px;
  padding: 5px;
  border-radius: 10px;
  border: 1px solid var(--line, #dce3df);
  background: var(--panel, #ffffff);
  box-shadow: 0 8px 24px rgba(15, 23, 20, 0.12);
}
.vmp-menu-item {
  display: block;
  width: 100%;
  text-align: left;
  padding: 7px 10px;
  border-radius: 6px;
  font-size: 12px;
  color: var(--ink, #17231e);
}
.vmp-menu-item:hover { background: var(--subtle, #edf2ef); }
.vmp-menu-item.danger { color: var(--danger, #dc2626); }

/* Table view */
.vmp-table-wrap {
  border: 1px solid var(--line, #e1e7e4);
  border-radius: 12px;
  background: var(--panel, #ffffff);
  overflow-x: auto;
}
.vmp-table { width: 100%; border-collapse: collapse; font-size: 12.5px; }
.vmp-table th, .vmp-table td { padding: 10px 12px; text-align: left; border-bottom: 1px solid var(--line, #edf1ef); }
.vmp-table th { font-size: 11.5px; font-weight: 600; color: var(--muted, #6b7a73); background: var(--subtle, #f7faf8); }
.vmp-td-title { font-weight: 600; color: var(--ink, #17231e); }
.vmp-td-sub { font-size: 11px; color: var(--muted, #6b7a73); font-family: ui-monospace, SFMono-Regular, Menlo, monospace; }
.vmp-td-mono { font-family: ui-monospace, SFMono-Regular, Menlo, monospace; font-size: 11.5px; color: var(--muted, #5c6b64); }

/* Models & MCP channel box matching Video MCP */
.vmp-catalog-count { font-size: 12px; color: var(--muted, #6b7a73); margin-bottom: 12px; }
.vmp-channel-box {
  border: 1px solid var(--line, #e1e7e4);
  border-radius: 14px;
  background: var(--panel, #ffffff);
  padding: 16px 18px 20px;
}
.vmp-channel-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  flex-wrap: wrap;
  padding-bottom: 14px;
  margin-bottom: 16px;
  border-bottom: 1px solid var(--line, #edf1ef);
}
.vmp-channel-title { display: flex; align-items: center; gap: 8px; font-size: 15px; }
.vmp-channel-icon-box {
  width: 26px;
  height: 26px;
  border-radius: 7px;
  border: 1px solid var(--line, #dce3df);
  background: var(--subtle, #f5f8f6);
  display: inline-flex;
  align-items: center;
  justify-content: center;
  color: var(--accent, #14966e);
}
.vmp-channel-pills { display: flex; align-items: center; gap: 6px; flex-wrap: wrap; }
.vmp-soft-pill {
  display: inline-flex;
  padding: 3px 10px;
  border-radius: 999px;
  border: 1px solid var(--line, #e2e7e5);
  background: var(--subtle, #f6f8f7);
  color: var(--muted, #5c6b64);
  font-size: 11px;
}

.vmp-model-grid {
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(255px, 1fr));
  gap: 14px;
}
.vmp-mcp-grid {
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(300px, 1fr));
  gap: 14px;
}
.vmp-model-card {
  display: flex;
  flex-direction: column;
  gap: 9px;
  padding: 15px;
  border-radius: 12px;
  border: 1px solid var(--line, #e4eae7);
  background: var(--panel, #ffffff);
}
.vmp-model-cat { font-size: 11px; color: var(--muted, #76857e); }
.vmp-model-name { font-size: 15px; font-weight: 700; color: var(--ink, #17231e); line-height: 1.25; }
.vmp-model-desc { font-size: 12px; line-height: 1.5; color: var(--muted, #5c6b64); }
.vmp-model-badge {
  display: inline-flex;
  padding: 2px 8px;
  border-radius: 5px;
  background: rgba(20, 150, 110, 0.12);
  color: var(--accent, #14966e);
  font-size: 11px;
  font-weight: 600;
}
.vmp-model-kv {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  font-size: 11.5px;
  color: var(--muted, #6b7a73);
}
.vmp-model-kv strong { color: var(--ink, #17231e); font-weight: 600; }
.vmp-model-status {
  padding: 8px 10px;
  border-radius: 8px;
  border: 1px solid var(--line, #e2e7e5);
  background: var(--subtle, #f7faf8);
  font-size: 11.5px;
  color: var(--ink, #17231e);
}
.vmp-model-status.muted { color: var(--muted, #6b7a73); }
.vmp-model-foot {
  margin-top: auto;
  padding-top: 8px;
  border-top: 1px solid var(--line, #edf1ef);
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}
.vmp-model-foot-label { font-size: 11px; color: var(--muted, #6b7a73); }
.vmp-open-operator-btn {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  height: 26px;
  padding: 0 10px;
  border-radius: 6px;
  font-size: 11.5px;
  font-weight: 600;
  background: rgba(20, 150, 110, 0.12);
  color: var(--accent, #14966e);
  border: 1px solid rgba(20, 150, 110, 0.3);
  transition: all 0.14s ease;
  white-space: nowrap;
  flex: none;
}
.vmp-open-operator-btn:hover {
  background: var(--accent, #14966e);
  color: #ffffff;
  border-color: var(--accent, #14966e);
}
.vmp-spec-toggle {
  text-align: left;
  font-size: 11.5px;
  font-weight: 500;
  color: var(--accent, #14966e);
  padding-top: 2px;
}
.vmp-spec-detail { font-size: 11.5px; line-height: 1.5; color: var(--muted, #5c6b64); }
.vmp-mcp-code { font-size: 13.5px; font-weight: 700; color: var(--ink, #17231e); }

/* Before / After detail modal */
.vmp-modal-backdrop {
  position: fixed;
  inset: 0;
  z-index: 60;
  background: rgba(15, 23, 20, 0.45);
  display: flex;
  align-items: center;
  justify-content: center;
  padding: 20px;
}
.vmp-modal {
  width: min(980px, 100%);
  max-height: 90vh;
  overflow-y: auto;
  border-radius: 16px;
  border: 1px solid var(--line, #dce3df);
  background: var(--panel, #ffffff);
  box-shadow: 0 20px 60px rgba(15, 23, 20, 0.2);
  padding: 20px 22px;
}
.vmp-modal-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  padding-bottom: 14px;
  border-bottom: 1px solid var(--line, #edf1ef);
  margin-bottom: 16px;
}
.vmp-modal-title-wrap { display: flex; align-items: center; gap: 10px; }
.vmp-modal-title-wrap h2 { font-size: 18px; font-weight: 700; }
.vmp-compare-grid {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 16px;
}
.vmp-compare-pane {
  border: 1px solid var(--line, #e2e7e5);
  border-radius: 12px;
  padding: 14px;
  background: var(--subtle, #f7faf8);
  display: flex;
  flex-direction: column;
  gap: 12px;
}
.vmp-pane-head { display: flex; align-items: center; gap: 8px; font-size: 13px; }
.vmp-pane-pill {
  padding: 2px 8px;
  border-radius: 999px;
  font-size: 11px;
  font-weight: 600;
  background: rgba(100, 116, 139, 0.14);
  color: #475569;
}
.vmp-pane-pill.after.succeeded { background: rgba(20, 150, 110, 0.14); color: #0f8a63; }
.vmp-pane-pill.after.failed { background: rgba(220, 38, 38, 0.14); color: #c83232; }
.vmp-pane-pill.after.running { background: rgba(245, 158, 11, 0.16); color: #b7791f; }
.vmp-pane-media {
  aspect-ratio: 16 / 10;
  border-radius: 10px;
  overflow: hidden;
  background: #172126;
  display: flex;
  align-items: center;
  justify-content: center;
}
.vmp-pane-img { width: 100%; height: 100%; object-fit: cover; display: block; }
.vmp-pane-empty { padding: 16px; text-align: center; font-size: 12px; color: rgba(226, 232, 230, 0.8); }
.vmp-kv-list { display: flex; flex-direction: column; gap: 6px; font-size: 12px; }
.vmp-kv-list > div { display: flex; justify-content: space-between; gap: 10px; }
.vmp-kv-list dt { color: var(--muted, #6b7a73); flex: none; }
.vmp-kv-list dd { color: var(--ink, #17231e); font-family: ui-monospace, SFMono-Regular, Menlo, monospace; text-align: right; word-break: break-all; }
.vmp-modal-foot {
  margin-top: 16px;
  padding-top: 14px;
  border-top: 1px solid var(--line, #edf1ef);
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
}
.vmp-modal-actions { display: flex; gap: 8px; }
.vmp-refresh-pill.danger { color: var(--danger, #dc2626); border-color: rgba(220, 38, 38, 0.35); }
.vmp-cleanup-btn {
  height: 34px;
  padding: 0 14px;
  border-radius: 8px;
  border: 1px solid var(--line, #dce3df);
  background: var(--panel, #ffffff);
  color: var(--ink, #17231e);
  font-size: 12.5px;
  font-weight: 500;
}
.vmp-cleanup-btn:hover:not(:disabled) { background: var(--subtle, #edf2ef); }
.vmp-cleanup-btn.amber { border-color: rgba(217, 119, 6, 0.5); color: #b45309; background: rgba(254, 243, 199, 0.55); }
.vmp-modal-sm { width: min(520px, 100%); }
.vmp-cleanup-desc { font-size: 13px; color: var(--muted, #5c6b64); margin-bottom: 14px; line-height: 1.5; }
.vmp-cleanup-options { display: flex; flex-direction: column; gap: 10px; }
.vmp-cleanup-card {
  display: flex;
  align-items: flex-start;
  gap: 10px;
  padding: 12px 14px;
  border-radius: 10px;
  border: 1px solid var(--line, #dce3df);
  background: var(--subtle, #f7faf8);
  cursor: pointer;
}
.vmp-cleanup-card.checked-amber { border-color: rgba(217, 119, 6, 0.55); background: rgba(254, 243, 199, 0.35); }
.vmp-cleanup-card.checked-danger { border-color: rgba(220, 38, 38, 0.45); background: rgba(254, 226, 226, 0.3); }
.vmp-cleanup-card input { margin-top: 3px; }
.vmp-cleanup-body { flex: 1; display: flex; flex-direction: column; gap: 4px; }
.vmp-cleanup-top { display: flex; align-items: center; justify-content: space-between; gap: 8px; }
.vmp-cleanup-title { font-size: 13px; font-weight: 600; color: var(--ink, #17231e); display: inline-flex; align-items: center; gap: 6px; }
.vmp-default-pill { font-size: 10.5px; padding: 1px 6px; border-radius: 999px; background: rgba(217, 119, 6, 0.14); color: #b45309; font-weight: 500; }
.vmp-count-badge { font-size: 11.5px; font-weight: 600; padding: 2px 8px; border-radius: 999px; }
.vmp-count-badge.amber { background: rgba(217, 119, 6, 0.14); color: #b45309; }
.vmp-count-badge.danger { background: rgba(220, 38, 38, 0.12); color: #c83232; }
.vmp-cleanup-sub { font-size: 11.5px; color: var(--muted, #6b7a73); line-height: 1.45; }
.vmp-cleanup-hint { font-size: 12px; color: var(--muted, #6b7a73); }

@media (max-width: 720px) {
  .vmp-toolbar-right { margin-left: 0; }
  .vmp-compare-grid { grid-template-columns: 1fr; }
}
</style>

<style scoped>
.st-list header,.st-list article { display:flex; align-items:center; gap:14px; flex-wrap:wrap; padding:18px; border-bottom:1px solid var(--line,#dfe5e3); }

.st-list header { justify-content:space-between; padding:6px 0; border:0 }
.st-list label,.st-capacity {display:grid; gap:7px}
.st-list label {width:min(360px,100%)}
.st-capacity {text-align:right}
.st-capacity i {display:inline-block;width:15px;height:8px;border-radius:3px;border:1px solid #82938e;margin-right:3px}
.st-capacity i.used {background:#006d62;border-color:#006d62}
.st-list .st-filters {display:flex;flex-wrap:wrap;gap:8px;margin:12px 0 18px}
.st-list .st-filters button {border-radius:30px;cursor:pointer}
.st-list .st-filters [aria-pressed=true] {background:#ddf6f2;color:#005c58;border-color:#19817a}
.st-list article {border:1px solid var(--line,#ccd6d1);border-radius:12px;margin:10px 0}
.st-list p { margin:10px 0; line-height:1.6 }
.st-list input,.st-list select,.st-list button { border:1px solid var(--line,#ccd6d1); border-radius:8px; padding:8px 14px; color:inherit; background:transparent }
.st-list .primary { background:#176a52; color:white }
.st-list article {display:grid;grid-template-columns:140px minmax(150px,1fr) minmax(280px,1fr) 185px;gap:18px;padding:12px}
.st-list .cover {width:100%;padding:0;aspect-ratio:16/9;overflow:hidden;border-radius:8px;background:var(--line,#e4e8e7);display:grid;place-items:center}
.cover img {width:100%;height:100%;object-fit:cover}
.st-list .scene-link {border:0;font-size:16px;font-weight:600;padding:0;text-align:left;overflow-wrap:anywhere}
.st-list .scene-link:hover {text-decoration:underline}
.st-state {display:inline-block;font-size:12px;padding:3px 8px;border-radius:18px;background:#fff2d8;color:#754c10;margin-left:8px}
.st-state[data-state=streaming] {background:#def4ed;color:#06665a}
.st-state[data-state=failed] {background:#ffe8e5;color:#982e28}
.st-list dl {display:grid;grid-template-columns:1.25fr 1fr 1fr;gap:8px;margin:0}
.st-list dd {margin:6px 0 0;overflow-wrap:anywhere}
.st-list dt,.st-name p {color:var(--muted);font-size:12px}
.st-actions {display:flex;gap:8px;justify-content:flex-end}
.st-list button:disabled{opacity:.55;cursor:default}
.empty-stages {text-align:center;padding:38px 0}
@media(max-width:980px){
  .st-list article{grid-template-columns:100px minmax(0,1fr);gap:10px}
  .st-list dl,.st-actions{grid-column:1/-1}
  .st-actions{justify-content:stretch}
  .st-actions button{flex:1}
  .st-list .st-filters button{padding:6px 9px}
  .st-list .st-capacity{display:flex;align-items:center;gap:12px}
}
</style>
