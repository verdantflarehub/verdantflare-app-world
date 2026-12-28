<script setup lang="ts">
import { computed, onMounted, onBeforeUnmount, ref, shallowRef, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { useHost } from '../platform/host'
import StageL0Viewer, { type L0Backdrop, type L0BackdropCamera } from '../components/StageL0Viewer.vue'
import {
  createStageClient,
  StageRequestError,
  type EnhancerMode,
  type EnhancerSpec,
  type LookReproducibility,
  type StageSeatRole,
  type StageSessionView,
  type StageTelemetry,
  type StageTier,
} from '../platform/stage-client'
import {
  cameraIds,
  cameraLabel,
  globeIds,
  globeSequenceSteps,
  isTerminalState,
  pickKeyLight,
  readStoredSession,
  writeStoredSession,
  type RigCamera,
  type RigLight,
} from '../platform/stage-rig'
import {
  isReplayTerminal,
  readStoredReplay,
  replayMedia,
  replayProgressText,
  writeStoredReplay,
  type ReplayOutput,
  type ReplayStatusView,
} from '../platform/stage-replay'

const route = useRoute()
const router = useRouter()
const { appSDK: sdk } = useHost()

const assetId = computed(() => {
  const p = typeof route.params.assetId === 'string' ? route.params.assetId : ''
  const q = typeof route.query.asset === 'string' ? route.query.asset : ''
  return p || q
})
const assetVersionId = computed(() => {
  const p = typeof route.params.assetVersionId === 'string' ? route.params.assetVersionId : ''
  const q = typeof route.query.version === 'string' ? route.query.version : ''
  return p || q
})
const revision = computed(() => typeof route.query.revision === "string" ? route.query.revision : assetVersionId.value)
const projectId = computed(() => {
  const q = typeof route.query.project === 'string' ? route.query.project : ''
  return q || ''
})
const setId = computed(() => (typeof route.query.set === 'string' && route.query.set ? route.query.set : 'default'))

const tier = ref<StageTier>('L0')
const busy = ref(false)
const statusNotice = ref('')
const errorMessage = ref('')
const session = shallowRef<StageSessionView | null>(null)
const seatRole = ref<StageSeatRole>('director')
const seatGeneration = ref(1)
const pcGeneration = ref(0)
const renegotiations = ref(0)
const historyResetPulse = ref(false)

const enhMode = ref<EnhancerMode>('on')
const passes = ref<1 | 2>(1)
const intensity = ref(0.85)
const localTone = ref(0.0)
const localStructure = ref(0.25)
const splitX = ref(0.52)
const transport = ref<'e0' | 'e1' | 'e2'>('e1')
const enhancerRevision = ref(1)
const fallbackActive = ref(false)
const fallbackReason = ref('')
const cooldownRemainingSec = ref(0)

const activeCamera = ref('')
const rigLights = shallowRef<Record<string, RigLight>>({})
const rigCameras = shallowRef<Record<string, RigCamera>>({})
const keyLightId = computed(() => pickKeyLight(rigLights.value))
const rigGlobeIds = computed(() => globeIds(rigLights.value))
const rigCameraIds = computed(() => cameraIds(rigCameras.value))
const GLOBE_ON_INTENSITY = 400
const STATUS_POLL_MS = 5000
const COLD_START_WAIT_MS = 300_000
let statusTimer: ReturnType<typeof setInterval> | null = null
const storage = (() => { try { return typeof window !== 'undefined' ? window.localStorage : undefined } catch { return undefined } })()
const kelvin = ref(4200)
const ev100 = ref(0.65)
const topLightLocked = ref(true)
const globes = ref<boolean[]>([])
const seqRunning = ref(false)

const lookReproducibility = ref<LookReproducibility>('l2_cycles_plus_dlss5')
const recordedTakeId = ref('')
const recordedTakeSha256 = ref('')
const replayJobId = ref('')
const replayStatus = ref<'idle' | 'queued' | 'completed'>('idle')
const replayView = ref<ReplayStatusView | null>(null)
const replayVideoUrl = ref('')
const replayFrameUrls = ref<{ index: number; frameId?: number; url: string }[]>([])
let replayTimer: ReturnType<typeof setInterval> | null = null

const telemetry = ref<StageTelemetry>({
  fps: 60.0,
  frame_id: 0,
  ue_render_ms: 9.85,
  dlss5_ms: 3.05,
  bus_compose_ms: 0.84,
  nvenc_ms: 1.18,
})

const videoEl = ref<HTMLVideoElement | null>(null)
const viewportEl = ref<HTMLElement | null>(null)
const draggingSplit = ref(false)

let stageClient: ReturnType<typeof createStageClient> | null = null
let activePeer: Awaited<ReturnType<ReturnType<typeof createStageClient>['connectWebRTC']>> | null = null
let commandSeq = 0

function makeIdempotencyKey(prefix: string): string {
  commandSeq++
  return `${prefix}-${assetVersionId.value.slice(0, 8) || 'set'}-${Date.now()}-${commandSeq}`
}

interface BackdropFileView { path: string; content_ref: { store_id: string; artifact_id: string; version_id: string } }
interface BackdropView { scene_glb: BackdropFileView; scene_spz?: BackdropFileView; cameras: L0BackdropCamera[] }

async function backdropFileURL(file: BackdropFileView): Promise<string> {
  const res = (await sdk.capabilities.call('artifact.read', {
    mode: 'download',
    content_ref: file.content_ref,
    access: { project_id: projectId.value, project_revision_id: revision.value },
  })) as { content_path?: unknown }
  const path = res?.content_path
  if (typeof path !== 'string' || !path.startsWith('/studio/')) throw new Error(`片场文件 ${file.path} 的下载地址无效。`)
  return path
}

/** L0: resolve the rig's backdrop files and hand same-origin download paths to the client viewer. */
async function loadL0Backdrop(): Promise<L0Backdrop> {
  if (!projectId.value || !assetVersionId.value) throw new Error('L0 预览需要项目与固定片场版本。')
  const view = await ensureClient().call<BackdropView>('stage.backdrop', {
    project_id: projectId.value,
    set_revision_id: revision.value,
  })
  const [glb, spz] = await Promise.all([backdropFileURL(view.scene_glb), view.scene_spz ? backdropFileURL(view.scene_spz) : Promise.resolve(undefined)])
  return { scene_glb_url: glb, scene_spz_url: spz, cameras: view.cameras || [] }
}

const effectiveMode = computed<EnhancerMode>(() => (fallbackActive.value ? 'off' : enhMode.value))
const splitPercent = computed(() => Math.round(splitX.value * 100))
const totalFrameMs = computed(() => {
  const t = telemetry.value
  return (t.ue_render_ms + (effectiveMode.value === 'off' ? 0 : t.dlss5_ms) + t.bus_compose_ms + t.nvenc_ms).toFixed(2)
})

const backRoute = computed(() => {
  if (assetId.value && assetVersionId.value) {
    return `/scene?asset=${encodeURIComponent(assetId.value)}&version=${encodeURIComponent(assetVersionId.value)}`
  }
  return '/scene'
})

function ensureClient() {
  if (!stageClient || stageClient.disposed) {
    stageClient = createStageClient(sdk)
  }
  return stageClient
}

function applySessionSnapshot(view: StageSessionView) {
  if (session.value?.stage_session_id !== view.stage_session_id) collision.value = view.collision
  session.value = view
  seatRole.value = view.seat_role || 'director'
  seatGeneration.value = view.seat_generation || 1
  activePeer?.split.updateSeat(seatRole.value, seatGeneration.value)
  if (view.enhancer) {
    applyEnhancerSnapshot(view.enhancer)
  }
  if (view.telemetry) {
    telemetry.value = view.telemetry
  }
  if (view.lights && Object.keys(view.lights).length) {
    rigLights.value = view.lights
    globes.value = globeIds(view.lights).map(id => !!view.lights![id]?.enabled && (view.lights![id]?.intensity ?? 0) > 0)
  }
  if (view.cameras && Object.keys(view.cameras).length) rigCameras.value = view.cameras
  if (view.camera?.camera_id) activeCamera.value = view.camera.camera_id
}

function leaveLiveStage(notice: string) {
  stopStatusPoll()
  activePeer?.closeLocalPeer()
  activePeer = null
  if (videoEl.value) videoEl.value.srcObject = null
  session.value = null
  writeStoredSession(storage, null, projectId.value, revision.value)
  if (tier.value === 'L1') tier.value = 'L0'
  statusNotice.value = notice
}

async function pollStatus() {
  const current = session.value
  if (!current) return
  try {
    const view = await ensureClient().call<StageSessionView>('stage.status', { stage_session_id: current.stage_session_id })
    if (session.value?.stage_session_id !== current.stage_session_id) return
    if (isTerminalState(view.state)) {
      leaveLiveStage('L1 实时影棚会话已在别处关闭或结束，已回到 L0。')
      return
    }
    applySessionSnapshot(view)
  } catch (cause) {
    if (relaunchIfExpired(cause)) return
    if (cause instanceof StageRequestError && ['STAGE_SESSION_CLOSED', 'STAGE_SESSION_NOT_FOUND', 'STAGE_SESSION_CLOSING'].includes(cause.code)) {
      leaveLiveStage('L1 实时影棚会话已关闭，已回到 L0。')
    }
  }
}

function startStatusPoll() {
  stopStatusPoll()
  statusTimer = setInterval(() => { void pollStatus() }, STATUS_POLL_MS)
}

function stopStatusPoll() {
  if (statusTimer) clearInterval(statusTimer)
  statusTimer = null
}

function applyEnhancerSnapshot(enh: EnhancerSpec) {
  enhMode.value = enh.mode
  passes.value = enh.passes
  intensity.value = enh.intensity
  localTone.value = enh.local_tone
  localStructure.value = enh.local_structure
  splitX.value = Math.min(0.95, Math.max(0.05, enh.split_x || 0.52))
  transport.value = enh.transport || 'e1'
  enhancerRevision.value = enh.revision || enhancerRevision.value
  fallbackActive.value = enh.active_mode === 'degraded_bypass' || !!enh.fallback_active
  fallbackReason.value = enh.fallback_reason || ''
  cooldownRemainingSec.value = enh.cooldown_remaining_sec ?? 0
}

let relaunching = false
/** Studio retires a dashboard session (410) on any binding change or lookup failure; a fresh page
 * load opens a new one and the stored-session rejoin reattaches to a live L1 session. */
function relaunchIfExpired(cause: unknown): boolean {
  if (!(cause instanceof StageRequestError) || (cause.code !== 'DASHBOARD_SESSION_EXPIRED' && cause.status !== 410)) return false
  if (!relaunching) {
    relaunching = true
    stopStatusPoll()
    statusNotice.value = '工作台控制台会话已过期，正在重新打开工作台（实时影棚会话保持不变）…'
    setTimeout(() => {
      try { (window.top || window).location.reload() } catch { window.location.reload() }
    }, 1500)
  }
  return true
}

function formatError(cause: unknown): string {
  if (relaunchIfExpired(cause)) return '工作台控制台会话已过期，正在重新打开工作台…'
  if (cause instanceof StageRequestError && cause.code === 'STAGE_RUNTIME_BUSY') return '片场已开满，请到 World MCP 的实例页关闭一个片场后重试。'
  if (cause instanceof StageRequestError) return `${cause.message} (${cause.code})`
  if (cause instanceof Error && cause.name === 'AbortError') return '页面已隐藏或会话已切换，请求已取消。'
  return cause instanceof Error ? cause.message : '实时片场请求暂时不可用。'
}

async function openLiveStage() {
  if (busy.value) return
  disconnected.value = false
  if (!projectId.value || !revision.value) {
    errorMessage.value = '进入 L1 5090 实时影棚需指定有效的项目上下文与固定场景资产版本。'
    return
  }
  busy.value = true
  errorMessage.value = ''
  statusNotice.value = '正在检查片场包并连接画面…'
  try {
    const client = ensureClient()
    // After a page refresh the previous session may still be streaming: replay its open key to take it over.
    let openKey = makeIdempotencyKey('open')
    const stored = readStoredSession(storage, projectId.value, revision.value)
    if (stored && !route.query.session) {
      try {
        const prior = await client.call<StageSessionView>('stage.status', { stage_session_id: stored.sessionId })
        if (!isTerminalState(prior.state)) {
          openKey = stored.openKey
          statusNotice.value = '检测到本页面先前开启且仍在推流的 L1 会话，正在接管…'
        }
      } catch {
        // stale record: open a new session
      }
    }
    let existing = typeof route.query.session === 'string' ? route.query.session : ''
    if (!existing) {
      const slots = await client.call<{ occupied: number; capacity: number; hidden: number; items: Array<{ project_id: string; set_revision_id: string; session_id: string; state: string }> }>('stage.list', {})
      existing = slots.items.find(s => s.project_id === projectId.value && s.set_revision_id === revision.value && !['failed','sealing'].includes(s.state))?.session_id || ''
      if (!existing && slots.occupied >= slots.capacity) {
        const names = slots.items.filter(s => s.state !== 'failed').map(s => '来源修订 ' + s.set_revision_id.slice(0, 8))
        if (slots.hidden) names.push('其他项目的片场 × ' + slots.hidden)
        throw new Error('片场已开满。' + names.join('、') + '。请到 World MCP 实例页关闭一个片场后重试。')
      }
      if (!existing && slots.items.some(s => s.project_id === projectId.value && s.set_revision_id === revision.value && s.state === 'sealing'))
        throw new Error('这个片场正在关闭，请稍后重试。')
    }
    const opened = existing
      ? await client.call<StageSessionView>('stage.status', { stage_session_id: existing })
      : await client.call<StageSessionView>('stage.open', {
      idempotency_key: openKey,
      project_id: projectId.value,
      asset_id: assetId.value || undefined,
      set_revision_id: revision.value,
      set_id: setId.value,
      initial_enhancer: {
        mode: enhMode.value,
        preset: 'honest_tench',
        passes: passes.value,
        intensity: intensity.value,
        local_tone: localTone.value,
        local_structure: localStructure.value,
        split_x: splitX.value,
        transport: 'e1',
      },
    })
    applySessionSnapshot(opened)
    if (!existing) writeStoredSession(storage, { projectId: projectId.value, revisionId: revision.value, sessionId: opened.stage_session_id, openKey, savedAt: Date.now() }, projectId.value, revision.value)
    tier.value = 'L1'
    // A cold start (image pull, cook) can outlast the open call: poll until the session streams.
    let current: StageSessionView = opened
    const startedAt = Date.now()
    while (current.state !== 'streaming' && !isTerminalState(current.state) && Date.now() - startedAt < COLD_START_WAIT_MS) {
      statusNotice.value = `5090 L1 影棚冷启动中（${current.state}，已等待 ${Math.round((Date.now() - startedAt) / 1000)} 秒）…`
      await new Promise(resolve => setTimeout(resolve, 2000))
      current = await client.call<StageSessionView>('stage.status', { stage_session_id: opened.stage_session_id })
    }
    if (current.state !== 'streaming') {
      throw new Error(isTerminalState(current.state) ? `L1 会话启动失败（${current.state}）。` : 'L1 影棚冷启动超时，请稍后重试。')
    }
    // The open view may predate the rig being loaded; status carries the declared lights and cameras.
    applySessionSnapshot(current)

    await activePeer?.closeSignalingAndPeer()
    activePeer = await client.connectWebRTC({
      stageSessionId: opened.stage_session_id,
      initialSeatRole: seatRole.value,
      initialSeatGeneration: seatGeneration.value,
      rtcConfig: opened.rtc_config,
      onRemoteStream: stream => {
        if (videoEl.value && typeof MediaStream !== 'undefined' && stream instanceof MediaStream) {
          videoEl.value.srcObject = stream
        }
      },
      onSeatUpdate: (role, gen) => {
        seatRole.value = role
        seatGeneration.value = gen
      },
      onWalk: enabled => { collision.value = enabled },
      onChannelError: err => {
        if (err.code === 'STAGE_DISCONNECTED') {
          held.clear()
          disconnected.value = true
          leaveLiveStage('片场已断线，请重新进入')
        }
        errorMessage.value = formatError(err)
      },
    })
    renegotiations.value = activePeer.renegotiationCount
    pcGeneration.value = activePeer.pcGeneration
    startStatusPoll()
    statusNotice.value = '实时片场已连接。'
  } catch (cause) {
    errorMessage.value = formatError(cause)
    statusNotice.value = ''
  } finally {
    busy.value = false
  }
}

async function switchTier(targetTier: StageTier) {
  errorMessage.value = ''
  if (targetTier === 'L0') {
    disconnected.value = false
    tier.value = 'L0'
    return
  }
  if (targetTier === 'L1') {
    if (!session.value || session.value.state === 'closed' || session.value.state === 'failed') {
      await openLiveStage()
    } else {
      tier.value = 'L1'
    }
    return
  }
  tier.value = 'L2'
}

async function syncEnhancer(overrides: Partial<EnhancerSpec> = {}, historyReset = false) {
  if (!session.value || busy.value) return
  if (seatRole.value !== 'director') {
    errorMessage.value = '只读观察席禁止修改实时 DLSS 5 增强器参数（DIRECTOR_SEAT_REQUIRED）。'
    return
  }
  errorMessage.value = ''
  const nextMode = overrides.mode ?? enhMode.value
  const nextPasses = overrides.passes ?? passes.value
  const nextIntensity = overrides.intensity ?? intensity.value
  const nextTone = overrides.local_tone ?? localTone.value
  const nextStructure = overrides.local_structure ?? localStructure.value
  const nextSplit = overrides.split_x ?? splitX.value
  try {
    const client = ensureClient()
    const res = await client.call<{ enhancer?: EnhancerSpec; telemetry?: StageTelemetry; history_reset?: boolean }>('stage.enhancer.set', {
      idempotency_key: makeIdempotencyKey('enh'),
      stage_session_id: session.value.stage_session_id,
      expected_revision: enhancerRevision.value,
      spec: {
        mode: nextMode,
        preset: 'honest_tench',
        passes: nextPasses,
        intensity: Number(nextIntensity),
        local_tone: Number(nextTone),
        local_structure: Number(nextStructure),
        split_x: Number(nextSplit),
        transport: transport.value,
      },
    })
    if (res.enhancer) applyEnhancerSnapshot(res.enhancer)
    if (res.telemetry) telemetry.value = res.telemetry
    renegotiations.value = activePeer?.renegotiationCount ?? 0
    if (historyReset || res.history_reset) {
      historyResetPulse.value = true
      setTimeout(() => { historyResetPulse.value = false }, 1600)
    }
  } catch (cause) {
    errorMessage.value = formatError(cause)
  }
}

function updateSplitXFromRatio(rawRatio: number, commit = false) {
  if (effectiveMode.value !== 'split') return
  if (seatRole.value !== 'director') {
    errorMessage.value = '只读观察席禁止改写 split_x（403 DIRECTOR_SEAT_REQUIRED）。'
    return
  }
  const clamped = Math.min(0.95, Math.max(0.05, rawRatio))
  splitX.value = clamped
  try {
    if (activePeer) {
      activePeer.split.queueSplitX(clamped)
      if (commit) activePeer.split.flushNow()
    }
    if (commit && session.value) {
      void syncEnhancer({ split_x: clamped })
    }
  } catch (cause) {
    errorMessage.value = formatError(cause)
  }
}

function onDividerPointerDown(event: PointerEvent) {
  if (seatRole.value !== 'director' || effectiveMode.value !== 'split') {
    errorMessage.value = '只读观察席禁止改写 split_x（403 DIRECTOR_SEAT_REQUIRED）。'
    return
  }
  draggingSplit.value = true
  ;(event.currentTarget as HTMLElement | null)?.setPointerCapture?.(event.pointerId)
}

function onDividerPointerMove(event: PointerEvent) {
  if (!draggingSplit.value || !viewportEl.value) return
  const rect = viewportEl.value.getBoundingClientRect()
  if (rect.width <= 0) return
  updateSplitXFromRatio((event.clientX - rect.left) / rect.width, false)
}

function onDividerPointerUp(event: PointerEvent) {
  if (!draggingSplit.value) return
  draggingSplit.value = false
  if (viewportEl.value) {
    const rect = viewportEl.value.getBoundingClientRect()
    if (rect.width > 0) {
      updateSplitXFromRatio((event.clientX - rect.left) / rect.width, true)
      return
    }
  }
  updateSplitXFromRatio(splitX.value, true)
}

function onDividerKeyDown(event: KeyboardEvent) {
  if (event.key !== 'ArrowLeft' && event.key !== 'ArrowRight') return
  event.preventDefault()
  const delta = event.key === 'ArrowLeft' ? -0.02 : 0.02
  updateSplitXFromRatio(splitX.value + delta, true)
}

async function selectCamera(cameraId: string) {
  activeCamera.value = cameraId
  if (!session.value) return
  errorMessage.value = ''
  try {
    const client = ensureClient()
    await client.call('stage.set_camera', {
      idempotency_key: makeIdempotencyKey('cam'),
      stage_session_id: session.value.stage_session_id,
      command_seq: ++commandSeq,
      camera_id: cameraId,
      history_reset: true,
    })
    historyResetPulse.value = true
    setTimeout(() => { historyResetPulse.value = false }, 1600)
  } catch (cause) {
    errorMessage.value = formatError(cause)
  }
}

async function applyMainLight() {
  if (!session.value || !keyLightId.value) return
  errorMessage.value = ''
  try {
    const client = ensureClient()
    await client.call('stage.control_light', {
      idempotency_key: makeIdempotencyKey('light'),
      stage_session_id: session.value.stage_session_id,
      command_seq: ++commandSeq,
      light_id: keyLightId.value,
      kelvin: kelvin.value,
    })
  } catch (cause) {
    errorMessage.value = formatError(cause)
  }
}

async function toggleAwningGlobe(index: number) {
  const lightId = rigGlobeIds.value[index]
  if (!lightId) return
  const next = [...globes.value]
  next[index] = !next[index]
  globes.value = next
  if (!session.value) return
  try {
    const client = ensureClient()
    await client.call('stage.control_light', {
      idempotency_key: makeIdempotencyKey(`globe${index + 1}`),
      stage_session_id: session.value.stage_session_id,
      command_seq: ++commandSeq,
      light_id: lightId,
      enabled: next[index],
      intensity: next[index] ? GLOBE_ON_INTENSITY : 0,
      kelvin: 2850,
    })
  } catch (cause) {
    errorMessage.value = formatError(cause)
  }
}

async function runSequentialGlobes() {
  if (seqRunning.value || !rigGlobeIds.value.length) return
  seqRunning.value = true
  errorMessage.value = ''
  try {
    if (session.value) {
      const client = ensureClient()
      await client.call('stage.sequence_lights', {
        idempotency_key: makeIdempotencyKey('seqlights'),
        stage_session_id: session.value.stage_session_id,
        command_seq: ++commandSeq,
        lock_top_light: true,
        fps: 60,
        steps: globeSequenceSteps(rigGlobeIds.value, GLOBE_ON_INTENSITY),
      })
    }
    globes.value = rigGlobeIds.value.map(() => true)
    statusNotice.value = '遮阳棚 3 盏暖光球灯已按镜头推轨帧序逐盏点亮（顶灯旋转已锁死）。'
  } catch (cause) {
    errorMessage.value = formatError(cause)
  } finally {
    seqRunning.value = false
  }
}

async function recordTake() {
  if (!session.value || busy.value) return
  busy.value = true
  errorMessage.value = ''
  try {
    const client = ensureClient()
    const res = await client.call<{ take_id: string; take_sha256?: string }>('stage.record_take', {
      idempotency_key: makeIdempotencyKey('take'),
      stage_session_id: session.value.stage_session_id,
      fps: 24,
      frame_count: 48,
      look_reproducibility: lookReproducibility.value,
    })
    recordedTakeId.value = res.take_id
    recordedTakeSha256.value = res.take_sha256 || ''
    statusNotice.value = `引擎中立米制 Take Log (${res.take_id}) 已封存，坐标系 glTF 2.0 Y-up 米制 + 四元数 slerp。`
  } catch (cause) {
    errorMessage.value = formatError(cause)
  } finally {
    busy.value = false
  }
}

async function submitReplayL2() {
  if (!recordedTakeId.value || busy.value) return
  busy.value = true
  errorMessage.value = ''
  try {
    const client = ensureClient()
    const res = await client.call<{ replay_job_id: string; status?: string }>('stage.replay_render', {
      idempotency_key: makeIdempotencyKey('replay'),
      project_id: projectId.value,
      take_id: recordedTakeId.value,
      look_reproducibility: lookReproducibility.value,
    })
    replayJobId.value = res.replay_job_id
    replayStatus.value = res.status === 'completed' ? 'completed' : 'queued'
    writeStoredReplay(storage, assetVersionId.value, res.replay_job_id)
    tier.value = 'L2'
    statusNotice.value = `L2 离线无损母带回放任务 (${res.replay_job_id}) 已提交（${lookReproducibility.value}）。`
    startReplayPoll()
  } catch (cause) {
    errorMessage.value = formatError(cause)
  } finally {
    busy.value = false
  }
}

/** Replay outputs are committed as a project revision (replays/<job>/), read with that revision scope. */
async function replayOutputURL(out: ReplayOutput, revisionId: string): Promise<string> {
  const res = (await sdk.capabilities.call('artifact.read', {
    mode: 'download',
    content_ref: { ...out.content_ref },
    access: { project_id: projectId.value, project_revision_id: revisionId },
  })) as { content_path?: unknown }
  const path = res?.content_path
  if (typeof path !== 'string' || !path.startsWith('/studio/')) throw new Error(`回放产物 ${out.name} 的下载地址无效。`)
  return path
}

/** Studio content handles refuse Range requests, so <video> cannot stream them; read the whole file once and play a blob URL. */
async function replayVideoObjectURL(path: string): Promise<string> {
  const response = await fetch(path, { credentials: 'same-origin', redirect: 'error', cache: 'no-store' })
  if (!response.ok) throw new Error(`回放母带读取失败（HTTP ${response.status}）。`)
  const blob = await response.blob()
  return URL.createObjectURL(blob.type ? blob : new Blob([blob], { type: 'video/mp4' }))
}

async function refreshReplay() {
  if (!replayJobId.value || !projectId.value) return
  try {
    const view = await ensureClient().call<ReplayStatusView>('stage.replay_status', { project_id: projectId.value, replay_job_id: replayJobId.value })
    replayView.value = view
    replayStatus.value = view.state === 'done' ? 'completed' : 'queued'
    if (isReplayTerminal(view.state)) {
      stopReplayPoll()
      if (view.state === 'done' && !replayVideoUrl.value) {
        const media = replayMedia(view)
        const rev = view.outputs?.project_revision_id || ''
        if (!rev) throw new Error('回放成品尚未提交为项目修订。')
        if (media.video) replayVideoUrl.value = await replayVideoObjectURL(await replayOutputURL(media.video, rev))
        replayFrameUrls.value = await Promise.all(media.keyframes.map(async k => ({ index: k.index ?? 0, frameId: k.frame_id, url: await replayOutputURL(k, rev) })))
      }
    }
  } catch (cause) {
    errorMessage.value = formatError(cause)
  }
}

function startReplayPoll() {
  stopReplayPoll()
  void refreshReplay()
  replayTimer = setInterval(() => void refreshReplay(), 10_000)
}

function stopReplayPoll() {
  if (replayTimer) clearInterval(replayTimer)
  replayTimer = null
}

async function closeLiveStageManually() {
  if (!session.value || busy.value || seatRole.value !== 'director') return
  if (session.value.hold && !window.confirm('确定取消保持并关闭片场吗？')) return
  busy.value = true
  errorMessage.value = ''
  const targetSessionId = session.value.stage_session_id
  try {
    await activePeer?.closeSignalingAndPeer()
    activePeer = null
    if (videoEl.value) videoEl.value.srcObject = null
    const client = ensureClient()
    await client.call('stage.close', {
      idempotency_key: makeIdempotencyKey('close'),
      stage_session_id: targetSessionId,
      reason: 'manual_user_close',
      release_hold: true,
    })
    session.value = null
    stopStatusPoll()
    writeStoredSession(storage, null, projectId.value, revision.value)
    tier.value = 'L0'
    statusNotice.value = '正在关闭片场并释放显卡。'
  } catch (cause) {
    errorMessage.value = formatError(cause)
  } finally {
    busy.value = false
  }
}

watch([assetId, assetVersionId], () => {
  errorMessage.value = ''
})

const stopContext = sdk.context.subscribe(() => {
  // Only an actual organization/context switch with live state needs teardown and a notice.
  if (!session.value && !activePeer) return
  stopStatusPoll()
  activePeer?.closeLocalPeer()
  activePeer = null
  if (videoEl.value) videoEl.value.srcObject = null
  session.value = null
  errorMessage.value = '会话组织或上下文已切换，旧 WebRTC 连接已安全销毁。'
})

{
  // Reattach to the last L2 job of this set revision after a refresh.
  const stored = readStoredReplay(storage, assetVersionId.value)
  if (stored) {
    replayJobId.value = stored
    startReplayPoll()
  }
}

const disconnected = ref(false)
const collision = ref<boolean>()
const held = new Set<string>()
let dx = 0, dy = 0, seq = Date.now() * 1000, lastTouch = 0
function walk(stop = false) {
  if (stop) held.clear()
  if (seatRole.value !== 'director' || tier.value !== 'L1' || !activePeer) { held.clear(); dx = dy = 0; return }
  if (!activePeer.walk([...held], dx, dy, ++seq, seatGeneration.value)) {
    held.clear()
    statusNotice.value = '片场连接已断开，请重新进入'
  } else if (Date.now() - lastTouch > 15000 && session.value) {
    lastTouch = Date.now()
    void ensureClient().call('stage.status', { stage_session_id: session.value.stage_session_id, keepalive: true }).catch(() => held.clear())
  }
  dx = dy = 0
}
function key(event: KeyboardEvent) {
  if (seatRole.value !== 'director' || tier.value !== 'L1' || event.ctrlKey || event.metaKey || event.altKey) return
  if (event.type === "keydown" && event.target instanceof HTMLElement && event.target.matches('input,textarea,select,[contenteditable]')) return
  const k = event.key.toLowerCase()
  if (['[',']'].includes(k) && event.type === 'keydown' && !event.repeat) {
    const ids = rigCameraIds.value
    if (ids.length) void selectCamera(ids[(ids.indexOf(activeCamera.value) + (k === '[' ? -1 : 1) + ids.length) % ids.length])
  }
  if (!['w','a','s','d','shift'].includes(k)) return
  if (event.type === 'keyup') { held.delete(k); walk() }
  else held.add(k)
}
function drag(e: PointerEvent) {
  if (seatRole.value === "director" && e.buttons === 1) { dx += e.movementX * .15; dy += e.movementY * .15 }
}
function stopWalk() { walk(true) }
let timer = 0
onMounted(() => {
  window.addEventListener('keydown', key)
  window.addEventListener('keyup', key)
  window.addEventListener('blur', stopWalk)
  timer = window.setInterval(() => { if (held.size || dx || dy) walk() }, 33)
  if (route.query.enter === '1' || route.query.session) void openLiveStage()
})
onBeforeUnmount(() => {
  stopWalk()
  window.clearInterval(timer)
  window.removeEventListener('keydown', key)
  window.removeEventListener('keyup', key)
  window.removeEventListener('blur', stopWalk)
  stopReplayPoll()
  if (replayVideoUrl.value.startsWith('blob:')) URL.revokeObjectURL(replayVideoUrl.value)
  stopStatusPoll()
  stopContext()
  activePeer?.closeLocalPeer()
  activePeer = null
  stageClient?.dispose()
  stageClient = null
})
</script>

<template>
  <main class="main live-stage-page">
    <nav class="stage-crumb" aria-label="面包屑">
      <RouterLink to="/">数字世界</RouterLink><span>/</span>
      <RouterLink to="/scene">场景</RouterLink><span>/</span>
      <RouterLink :to="backRoute">固定场景版本</RouterLink><span>/</span>
      <span aria-current="page">云端实时活片场</span>
    </nav>

    <header class="heading">
      <div class="heading-left">
        <span class="eyebrow">WORLD · LIVE CLOUD STAGE (L0 / L1 / L2)</span>
        <h1>云端实时活片场（world-stage-ue5 + DLSS 5）</h1>
        <p>支持 L0 端侧零算力看景、L1 5090 1080p 实时影棚（单流 split_x 同轴对比卷轴与逐盏开灯）及 L2 外观一致母带回放。</p>
      </div>
      <div class="heading-actions">
        <span class="stage-seat-badge" :data-seat="seatRole">
          {{ seatRole === 'director' ? '当前席位：导演主控席（可拖 split_x）' : '当前席位：只读观察席（禁写 split_x）' }}
        </span>
        <button
          v-if="session && seatRole === 'director' && session.state !== 'closed'"
          type="button"
          class="btn"
          :disabled="busy"
          @click="closeLiveStageManually"
        >
          {{ session.hold ? '取消保持并关闭' : '关闭片场' }}
        </button>
        <button type="button" class="btn" @click="router.push(backRoute)">{{ assetId ? '返回资产详情' : '返回场景' }}</button>
      </div>
    </header>

    <div v-if="errorMessage" class="state error-state" role="alert">
      <strong>片场操作提示</strong>
      <span>{{ errorMessage }}</span>
    </div>
    <div v-else-if="statusNotice" class="stage-notice" role="status">{{ statusNotice }}</div>

    <section class="ls-shell" aria-label="三级算力弹性片场工作台">
      <div class="ls-topbar">
        <div class="ls-tiers" role="tablist" aria-label="三级算力弹性片场模式">
          <button type="button" :class="{ active: tier === 'L0' }" @click="switchTier('L0')">
            L0 端侧漫游（SparkJS · 0 GPU）
          </button>
          <button type="button" :class="{ active: tier === 'L1' }" :disabled="busy" @click="switchTier('L1')">
            L1 5090 实时影棚（1080p WebRTC）
          </button>
          <button type="button" :class="{ active: tier === 'L2' }" @click="switchTier('L2')">
            L2 离线母带回放（Cycles + DLSS 5）
          </button>
        </div>
      </div>

      <div v-if="disconnected && tier === 'L0'" class="ls-stage-wrap ls-disconnected">
        <strong>画面连接已断开</strong>
        <span>片场仍在运行时，可从原来的位置继续。</span>
        <button class="btn primary" :disabled="busy" @click="openLiveStage">重新连接</button>
      </div>
      <div v-else-if="tier === 'L0'" class="ls-stage-wrap ls-l0">
        <StageL0Viewer v-if="projectId && assetVersionId" :key="projectId + assetVersionId" :load="loadL0Backdrop" />
        <span class="ls-corner-tag left">L0 WebGL2 / SparkJS 端侧漫游 · 服务端 GPU 0 MiB</span>
        <div class="ls-l0-callout">
          <span>固定片场包：{{ setId }} · 版本 {{ assetVersionId ? assetVersionId.slice(0, 8) + '…' : '待选定' }} · 拖动旋转 / 右键平移 / 滚轮缩放</span>
          <button type="button" class="btn primary" :disabled="busy" @click="openLiveStage">
            {{ busy ? '正在启动 5090 L1 影棚…' : '开启 L1 5090 实时影棚（1920x1080） →' }}
          </button>
        </div>
      </div>

      <template v-else-if="tier === 'L1'">
        <div v-if="fallbackActive" class="ls-fallback-bar" role="status">
          <span>
            <strong>enhancer.fallback 已触发零断流降级（Auto-Bypass）</strong>：
            检测到 <code>{{ fallbackReason || 'dlss5_timeout_or_sidecar_exit' }}</code>，
            <code>vf-frame-bus</code> 已在当前帧自动切回 <code>E0 原生直通</code>（迟滞冷却
            {{ cooldownRemainingSec || 10 }}s，WebRTC 重协商 <strong>{{ renegotiations }} 次</strong>）。
          </span>
          <button
            type="button"
            class="btn primary"
            :disabled="busy || cooldownRemainingSec > 0 || seatRole !== 'director'"
            @click="syncEnhancer({ mode: enhMode }, true)"
          >
            {{ cooldownRemainingSec > 0 ? `冷却中 (${cooldownRemainingSec}s)` : '恢复 DLSS 5 增强 (HistoryReset=1)' }}
          </button>
        </div>

        <div
          ref="viewportEl"
          class="ls-stage-wrap"
          @pointermove="onDividerPointerMove"
          @pointerup="onDividerPointerUp"
          @pointercancel="onDividerPointerUp"
        >
          <div style="position:absolute;z-index:3;bottom:12px;left:12px;padding:6px 10px;background:#101916db;color:white;border-radius:8px;pointer-events:none">
            {{ effectiveMode === 'off' ? 'UE5 原生' : 'UE5 + DLSS 5' }} · {{ seatRole === 'director' ? 'WASD 行走 · Shift 加速 · 拖动转头 · [ ] 切机位' : '只读' }}{{ collision === false ? ' · 可穿墙' : '' }}
          </div>
          <video @pointermove="drag" ref="videoEl" class="ls-video" autoplay playsinline muted />
          <span class="ls-corner-tag left">
            {{ effectiveMode === 'on' ? '整幅增强' : effectiveMode === 'split' ? '左侧原生画面' : '原生画面' }}
            <template v-if="historyResetPulse"> · HistoryReset=1 已下发</template>
          </span>
          <span class="ls-corner-tag right">
            <template v-if="effectiveMode !== 'off'">
              {{ effectiveMode === 'split' ? '右：' : '当前：' }}DLSS 5 honest_tench ({{ passes }}-Pass · Tone
              {{ localTone.toFixed(2) }} · Struct {{ localStructure.toFixed(2) }})
            </template>
            <template v-else>E0 直通档（DLSS 5 旁路关闭）</template>
          </span>

          <div
            v-if="effectiveMode === 'split'"
            class="ls-divider"
            role="slider"
            tabindex="0"
            aria-label="同轴对比卷轴 split_x"
            :aria-valuemin="5"
            :aria-valuemax="95"
            :aria-valuenow="splitPercent"
            :data-readonly="seatRole !== 'director'"
            :style="{ left: splitPercent + '%' }"
            @pointerdown="onDividerPointerDown"
            @keydown="onDividerKeyDown"
          >
            <span class="ls-divider-knob">⇄ split_x {{ splitX.toFixed(2) }}</span>
          </div>

          <div class="ls-hud-bottom">
            <span>
              单流同帧 <code>frame_id #{{ telemetry.frame_id }}</code> ·
              <code>pc_generation={{ pcGeneration }}</code>（重协商 {{ renegotiations }} 次） ·
              <code>DepthInverted=1</code> · <code>1920x1080</code>
            </span>
            <span>
              <strong>{{ telemetry.fps.toFixed(1) }} FPS</strong>（总 {{ totalFrameMs }} ms = UE
              {{ telemetry.ue_render_ms.toFixed(2) }} ms + DLSS5
              {{ (effectiveMode === 'off' ? 0 : telemetry.dlss5_ms).toFixed(2) }} ms + Bus[{{ transport.toUpperCase() }}]
              {{ telemetry.bus_compose_ms.toFixed(2) }} ms + NVENC {{ telemetry.nvenc_ms.toFixed(2) }} ms）
            </span>
          </div>
        </div>

        <div class="ls-grid">
          <section class="ls-card" aria-label="实时 DLSS 5 神经增强控制">
            <div class="ls-card-head">
              <h2>实时 DLSS 5 神经增强（world.stage.enhancer.set）</h2>
              <span class="version-pill">传输：{{ transport.toUpperCase() }} /dev/shm DMA（E2 零拷贝预留）</span>
            </div>
            <div class="ls-row">
              <div class="ls-seg" role="group" aria-label="增强模式">
                <button
                  type="button"
                  :class="{ active: effectiveMode === 'off' }"
                  :disabled="seatRole !== 'director'"
                  @click="enhMode = 'off'; syncEnhancer({ mode: 'off' })"
                >
                  Off · E0 直通
                </button>
                <button
                  type="button"
                  :class="{ active: effectiveMode === 'on' }"
                  :disabled="seatRole !== 'director'"
                  @click="enhMode = 'on'; syncEnhancer({ mode: 'on' }, true)"
                >
                  On · 整帧增强
                </button>
                <button
                  type="button"
                  :class="{ active: effectiveMode === 'split' }"
                  :disabled="seatRole !== 'director'"
                  @click="enhMode = 'split'; syncEnhancer({ mode: 'split' }, true)"
                >
                  Split · 同轴对比卷轴
                </button>
              </div>
              <div class="ls-seg" role="group" aria-label="推理遍数">
                <button
                  type="button"
                  :class="{ active: passes === 1 }"
                  :disabled="seatRole !== 'director'"
                  @click="passes = 1; syncEnhancer({ passes: 1 }, true)"
                >
                  1-Pass
                </button>
                <button
                  type="button"
                  :class="{ active: passes === 2 }"
                  :disabled="seatRole !== 'director'"
                  @click="passes = 2; syncEnhancer({ passes: 2 }, true)"
                >
                  2-Pass (Pass2 Tone=0)
                </button>
              </div>
            </div>

            <label class="ls-slider-row">
              <span>Intensity 强度</span>
              <input
                v-model.number="intensity"
                type="range"
                min="0"
                max="1"
                step="0.01"
                :disabled="seatRole !== 'director'"
                @change="syncEnhancer({ intensity })"
              >
              <output>{{ intensity.toFixed(2) }}</output>
            </label>
            <label class="ls-slider-row">
              <span>LocalTone 局部影调</span>
              <input
                v-model.number="localTone"
                type="range"
                min="0"
                max="1"
                step="0.01"
                :disabled="seatRole !== 'director'"
                @change="syncEnhancer({ local_tone: localTone })"
              >
              <output>{{ localTone.toFixed(2) }}</output>
            </label>
            <label class="ls-slider-row">
              <span>LocalStructure 微结构</span>
              <input
                v-model.number="localStructure"
                type="range"
                min="0"
                max="1"
                step="0.01"
                :disabled="seatRole !== 'director'"
                @change="syncEnhancer({ local_structure: localStructure })"
              >
              <output>{{ localStructure.toFixed(2) }}</output>
            </label>
            <label class="ls-slider-row">
              <span>DataChannel split_x</span>
              <input
                type="range"
                min="0.05"
                max="0.95"
                step="0.01"
                :value="splitX"
                :disabled="effectiveMode !== 'split' || seatRole !== 'director'"
                @input="updateSplitXFromRatio(Number(($event.target as HTMLInputElement).value), false)"
                @change="updateSplitXFromRatio(Number(($event.target as HTMLInputElement).value), true)"
              >
              <output>{{ splitX.toFixed(2) }}</output>
            </label>
          </section>

          <section class="ls-card" aria-label="电影级灯光时序与 Take Log 录制">
            <div class="ls-card-head">
              <h2>灯光时序、机位切镜与米制 Take Log（world.stage.*）</h2>
              <span class="version-pill">{{ topLightLocked ? '顶灯固定已锁死' : '顶灯自由旋转' }}</span>
            </div>
            <div class="ls-row">
              <div class="ls-seg" role="group" aria-label="预设机位切换">
                <button
                  v-for="cam in rigCameraIds"
                  :key="cam"
                  type="button"
                  :class="{ active: activeCamera === cam }"
                  :disabled="seatRole !== 'director'"
                  :title="cam"
                  @click="selectCamera(cam)"
                >
                  机位 {{ cameraLabel(cam) }}
                </button>
                <span v-if="!rigCameraIds.length" class="version-pill">等待片场 rig 机位</span>
              </div>
              <button
                type="button"
                class="btn"
                :disabled="seqRunning || seatRole !== 'director' || !rigGlobeIds.length"
                @click="runSequentialGlobes"
              >
                {{ seqRunning ? '正在逐盏点亮…' : `▶ 预演遮阳棚 ${rigGlobeIds.length} 球灯逐盏点亮` }}
              </button>
            </div>

            <div class="ls-globes">
              <button
                v-for="(gid, idx) in rigGlobeIds"
                :key="gid"
                type="button"
                class="btn"
                :class="{ primary: globes[idx] }"
                :disabled="seatRole !== 'director'"
                :title="gid"
                @click="toggleAwningGlobe(idx)"
              >
                {{ globes[idx] ? '●' : '○' }} 球灯 {{ idx + 1 }}
              </button>
              <span v-if="!rigGlobeIds.length" class="version-pill">该片场 rig 未声明遮阳棚球灯</span>
            </div>

            <label class="ls-slider-row">
              <span>主光色温 Kelvin<template v-if="keyLightId"> · {{ keyLightId }}</template></span>
              <input
                v-model.number="kelvin"
                type="range"
                min="2700"
                max="8000"
                step="100"
                :disabled="seatRole !== 'director' || !keyLightId"
                @change="applyMainLight"
              >
              <output>{{ kelvin }}K</output>
            </label>
            <div class="ls-slider-row">
              <span>手动曝光 EV100</span>
              <span class="version-pill">Stage Rig v1 固定锁死（防曝光呼吸）</span>
              <output>{{ ev100 >= 0 ? '+' : '' }}{{ ev100.toFixed(2) }}</output>
            </div>

            <div class="ls-row">
              <select v-model="lookReproducibility" aria-label="L2 母带外观复现策略">
                <option value="l2_cycles_plus_dlss5">L2 外观：Cycles 4096spp + 同参 DLSS 5</option>
                <option value="l2_raw_cycles">L2 外观：纯物理 Cycles 4096spp</option>
              </select>
              <div class="heading-actions">
                <button type="button" class="btn" :disabled="busy || !session" @click="recordTake">
                  {{ recordedTakeId ? '✓ 重录 Take Log' : '● 录制 Take Log' }}
                </button>
                <button
                  type="button"
                  class="btn primary"
                  :disabled="busy || !recordedTakeId"
                  @click="submitReplayL2"
                >
                  提交 L2 母带回放 →
                </button>
              </div>
            </div>
          </section>
        </div>
      </template>

      <div v-else class="ls-l2-panel">
        <div class="ls-card">
          <div class="ls-card-head">
            <h2>L2 离线无损母带回放（take_sequence 1920x1080）</h2>
            <span class="version-pill">
              {{ lookReproducibility === 'l2_cycles_plus_dlss5' ? 'Cycles 4096 spp + 同参 world-dlss5' : '纯物理 Cycles 4096 spp' }}
            </span>
          </div>
          <p>
            封存 Take Log：<code>{{ recordedTakeId || '尚未录制' }}</code>
            <template v-if="recordedTakeSha256"> · SHA-256：<code>{{ recordedTakeSha256.slice(0, 16) }}…</code></template>
          </p>
          <p>
            坐标系：<code>glTF 2.0 Y-up 右手系米制 + 四元数 slerp</code> · 外观复现轨：<code>{{ lookReproducibility }}</code>
            <template v-if="replayJobId"> · 回放作业：<code>{{ replayJobId }}</code></template>
          </p>
          <p v-if="replayView" class="ls-replay-progress" :data-state="replayView.state">{{ replayProgressText(replayView) }}</p>
          <video v-if="replayVideoUrl" class="ls-replay-video" :src="replayVideoUrl" controls playsinline aria-label="L2 母带成片"></video>
          <div v-if="replayFrameUrls.length" class="ls-replay-frames" aria-label="首中末关键帧">
            <figure v-for="f in replayFrameUrls" :key="f.index">
              <img :src="f.url" :alt="`L2 关键帧 ${f.index}`" />
              <figcaption>第 {{ f.index }} 帧 · 源帧 {{ f.frameId }}</figcaption>
            </figure>
          </div>
          <div class="heading-actions">
            <button type="button" class="btn primary" @click="switchTier('L1')">返回 L1 实时影棚继续排演</button>
          </div>
        </div>
      </div>
    </section>
  </main>
</template>

<style scoped>
.live-stage-page { display: flex; flex-direction: column; gap: 16px; }
.stage-crumb { display: flex; gap: 8px; font-size: 13px; opacity: 0.8; flex-wrap: wrap; }
.stage-seat-badge { font-size: 12px; padding: 6px 10px; border-radius: 999px; border: 1px solid currentColor; opacity: 0.85; }
.stage-seat-badge[data-seat="observer"] { opacity: 0.65; }
.stage-notice { padding: 10px 14px; border-radius: 8px; border: 1px solid rgba(120, 160, 140, 0.4); font-size: 13px; }
.ls-shell { display: flex; flex-direction: column; gap: 14px; }
.ls-replay-progress { font-size: 13px; }
.ls-replay-progress[data-state="failed"] { color: #c0392b; }
.ls-replay-video { width: 100%; max-height: 540px; background: #000; border-radius: 8px; }
.ls-replay-frames { display: grid; grid-template-columns: repeat(3, 1fr); gap: 8px; }
.ls-replay-frames img { width: 100%; border-radius: 6px; display: block; }
.ls-replay-frames figcaption { font-size: 12px; opacity: 0.75; margin-top: 4px; }
.ls-topbar { display: flex; justify-content: space-between; align-items: center; flex-wrap: wrap; gap: 10px; }
.ls-tiers { display: flex; gap: 6px; flex-wrap: wrap; }
.ls-tiers button, .ls-seg button { padding: 6px 12px; border-radius: 6px; border: 1px solid rgba(128, 128, 128, 0.35); background: transparent; color: inherit; cursor: pointer; font-size: 13px; }
.ls-tiers button.active, .ls-seg button.active { background: rgba(42, 122, 92, 0.18); border-color: rgba(42, 122, 92, 0.75); font-weight: 600; }
.ls-fallback-bar { display: flex; justify-content: space-between; align-items: center; gap: 12px; padding: 10px 14px; border-radius: 8px; background: rgba(217, 140, 20, 0.14); border: 1px solid rgba(217, 140, 20, 0.6); font-size: 13px; flex-wrap: wrap; }
.ls-stage-wrap { position: relative; aspect-ratio: 16 / 9; background: #0d1210; color: #e7efe9; border-radius: 10px; overflow: hidden; display: flex; align-items: center; justify-content: center; user-select: none; }
.ls-disconnected {display:flex;align-items:center;justify-content:center;flex-direction:column;gap:16px;color:#f2faf8}
.ls-video { width: 100%; height: 100%; object-fit: contain; background: #090c0b; }
.ls-l0-callout { position: absolute; left: 12px; bottom: 12px; display: flex; gap: 10px; align-items: center; flex-wrap: wrap; padding: 6px 10px; border-radius: 8px; background: rgba(8, 12, 10, 0.78); font-size: 12px; max-width: calc(100% - 160px); }
.ls-center-callout { max-width: 540px; text-align: center; display: flex; flex-direction: column; gap: 10px; align-items: center; padding: 24px; }
.ls-corner-tag { position: absolute; top: 12px; padding: 4px 10px; border-radius: 6px; background: rgba(10, 14, 12, 0.78); font-size: 12px; pointer-events: none; }
.ls-corner-tag.left { left: 12px; }
.ls-corner-tag.right { right: 12px; }
.ls-divider { position: absolute; top: 0; bottom: 38px; width: 2px; background: #7de0b6; cursor: ew-resize; transform: translateX(-1px); }
.ls-divider[data-readonly="true"] { cursor: not-allowed; opacity: 0.55; }
.ls-divider-knob { position: absolute; top: 50%; left: 50%; transform: translate(-50%, -50%); white-space: nowrap; padding: 4px 10px; border-radius: 999px; background: rgba(12, 18, 15, 0.9); border: 1px solid #7de0b6; font-size: 12px; }
.ls-hud-bottom { position: absolute; left: 0; right: 0; bottom: 0; padding: 8px 14px; background: rgba(8, 12, 10, 0.82); display: flex; justify-content: space-between; flex-wrap: wrap; gap: 8px; font-size: 12px; }
.ls-grid { display: grid; grid-template-columns: repeat(auto-fit, minmax(340px, 1fr)); gap: 14px; }
.ls-card { padding: 14px; border-radius: 10px; border: 1px solid rgba(128, 128, 128, 0.25); display: flex; flex-direction: column; gap: 10px; }
.ls-card-head { display: flex; justify-content: space-between; align-items: center; gap: 8px; flex-wrap: wrap; }
.ls-card-head h2 { font-size: 15px; margin: 0; }
.ls-row { display: flex; justify-content: space-between; align-items: center; gap: 8px; flex-wrap: wrap; }
.ls-seg { display: flex; gap: 4px; flex-wrap: wrap; }
.ls-globes { display: flex; gap: 8px; flex-wrap: wrap; }
.ls-slider-row { display: grid; grid-template-columns: 150px 1fr 56px; align-items: center; gap: 10px; font-size: 13px; }
.ls-slider-row output { text-align: right; font-variant-numeric: tabular-nums; }
</style>
