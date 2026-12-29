<script setup lang="ts">
import { computed, onMounted, onBeforeUnmount, ref, shallowRef, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { readAsset } from '../platform/world-model'
import { callTool } from '../platform/mcp'
import WorldBudget from '../components/WorldBudget.vue'
import { useHost } from '../platform/host'
import {
  createStageClient,
  StageRequestError,
  type EnhancerMode,
  type EnhancerSpec,
  type LookReproducibility,
  type StageSeatRole,
  type StageSessionView,
  type StageTelemetry,
} from '../platform/stage-client'
import {
  cameraIds,
  cameraLabel,

  isTerminalState,

  readStoredSession,
  verifySession,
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

const budget = ref<InstanceType<typeof WorldBudget>>()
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
const rigCameraIds = computed(() => cameraIds(rigCameras.value))
const GLOBE_ON_INTENSITY = 400
const STATUS_POLL_MS = 5000
const COLD_START_WAIT_MS = 300_000
let statusTimer: ReturnType<typeof setInterval> | null = null
const storage = (() => { try { return typeof window !== 'undefined' ? window.localStorage : undefined } catch { return undefined } })()
const lookReproducibility = ref<LookReproducibility>('l2_cycles_plus_dlss5')
const recordedTakeId = ref('')
const recordedTakeSha256 = ref('')
const replayJobId = ref('')
const replayStatus = ref<'idle' | 'queued' | 'completed'>('idle')
const replayView = ref<ReplayStatusView | null>(null)
const replayVideoUrl = ref('')
const replayFrameUrls = ref<{ index: number; frameId?: number; url: string }[]>([])
let replayTimer: ReturnType<typeof setInterval> | null = null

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

const effectiveMode = computed<EnhancerMode>(() => (fallbackActive.value ? 'off' : enhMode.value))
const splitPercent = computed(() => Math.round(splitX.value * 100))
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
  telemetry.value = view.telemetry
  if (view.lights && Object.keys(view.lights).length) {
    rigLights.value = view.lights
    if (!view.lights[lightId.value]) lightId.value = Object.keys(view.lights)[0]
    for (const [id, item] of Object.entries(view.lights)) {
      if (item.intensity && !baseIntensity[id]) baseIntensity[id] = item.intensity
    }
  }
  if (view.cameras && Object.keys(view.cameras).length) rigCameras.value = view.cameras
  if (view.camera?.camera_id) activeCamera.value = view.camera.camera_id
}

function leaveLiveStage(notice: string) {
  stopStatusPoll()
  activePeer?.closeLocalPeer()
  activePeer = null
  if (videoEl.value) videoEl.value.srcObject = null
  if (session.value) forgetSession(session.value.stage_session_id)
  session.value = null
  statusNotice.value = notice
}

async function pollStatus() {
  const current = session.value
  if (!current) return
  try {
    const view = await ensureClient().call<StageSessionView>('stage.status', { stage_session_id: current.stage_session_id })
    if (session.value?.stage_session_id !== current.stage_session_id) return
    verifySession(view, projectId.value, revision.value, current.stage_session_id)
    if (view.state === 'sealing') { invalidateQuote(); applySessionSnapshot(view); return }
    if (isTerminalState(view.state)) {
      leaveLiveStage('片场已关闭。')
      return
    }
    applySessionSnapshot(view)
  } catch (cause) {
    if (relaunchIfExpired(cause)) return
    invalidateQuote()
    errorMessage.value = '暂时无法确认原片场，请重查。'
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

// Cancellation alone cannot recall a confirmation whose promise already resolved.
let quoteRevision = 0
function invalidateQuote() {
  quoteRevision++
  budget.value?.cancel()
}

let relaunching = false
/** Studio retires a dashboard session (410) on any binding change or lookup failure; a fresh page
 * load opens a new one and the stored-session rejoin reattaches to a live L1 session. */
function relaunchIfExpired(cause: unknown): boolean {
  if (!(cause instanceof StageRequestError) || (cause.code !== 'DASHBOARD_SESSION_EXPIRED' && cause.status !== 410)) return false
  if (!relaunching) {
    relaunching = true
    invalidateQuote()
    stopStatusPoll()
    statusNotice.value = '正在重新打开工作台…'
    setTimeout(() => {
      try { (window.top || window).location.reload() } catch { window.location.reload() }
    }, 1500)
  }
  return true
}

function formatError(cause: unknown): string {
  if (relaunchIfExpired(cause)) return '工作台控制台会话已过期，正在重新打开工作台…'
  if (cause instanceof StageRequestError && cause.code === 'STAGE_RUNTIME_BUSY') return '片场已开满，请到 World MCP 的实例页关闭一个片场后重试。'
  if (cause instanceof StageRequestError) return cause.status === 403 ? '你没有操作此片场的权限。' : '片场暂时不可用，请稍后重试。'
  if (cause instanceof Error && cause.name === 'AbortError') return '页面已隐藏或会话已切换，请求已取消。'
  return cause instanceof Error ? cause.message : '实时片场请求暂时不可用。'
}

watch([() => route.fullPath, () => session.value?.stage_session_id, () => session.value?.state,
  seatRole, seatGeneration, enhancerRevision, recordedTakeId, lookReproducibility],
  invalidateQuote, { flush: 'sync' })

function forgetSession(id: string) {
  if (readStoredSession(storage, projectId.value, revision.value)?.sessionId === id)
    writeStoredSession(storage, null, projectId.value, revision.value)
}

async function openLiveStage() {
  if (busy.value) return
  disconnected.value = false
  if (!projectId.value || !revision.value) {
    errorMessage.value = '缺少场景来源，请返回场景重新打开。'
    return
  }
  busy.value = true
  errorMessage.value = ''
  statusNotice.value = '正在检查片场包并连接画面…'
  try {
    const client = ensureClient()
    const project = projectId.value, rev = revision.value, path = route.fullPath
    const stored = readStoredSession(storage, project, rev)
    const requested = route.query.session
    if (requested !== undefined && (typeof requested !== 'string' || !requested.trim()))
      throw Error('原会话编号无效。')
    let existing = requested || stored?.sessionId || ''
    if (!existing) {
      const slots = await client.call<{ occupied: number; capacity: number; hidden: number; items: Array<{ name?: string; project_id: string; set_revision_id: string; session_id: string; state: string }> }>('stage.list', {})
      if (path !== route.fullPath) return
      const matches = slots.items.filter(s => s.project_id === project && s.set_revision_id === rev)
      if (matches.some(s => s.state === 'sealing')) throw Error('这个片场正在关闭，请稍后重查。')
      const active = matches.filter(s => !['closed','failed'].includes(s.state))
      if (active.length > 1 || active.some(s => !s.session_id?.trim()) ||
          !Number.isSafeInteger(slots.capacity) || !Number.isSafeInteger(slots.occupied) || slots.occupied < 0)
        throw Error('片场列表不完整，请重查。')
      existing = active[0]?.session_id || ''
      if (!existing && stored) throw Error('原开场结果尚未确认，请稍后重查。不会重复申请。')
      if (!existing && slots.occupied >= slots.capacity) {
        const names = slots.items.filter(s => s.state !== 'failed').map(s => s.name || '暂无')
        if (slots.hidden) names.push('其他项目的片场 × ' + slots.hidden)
        throw new Error('片场已开满。' + names.join('、') + '。请到 World MCP 实例页关闭一个片场后重试。')
      }
    }
    let opened: StageSessionView
    if (existing) {
      opened = await client.call<StageSessionView>('stage.status', { stage_session_id: existing })
    } else {
      const args = {
        project_id: project, set_revision_id: rev,
        initial_enhancer: {
          mode: enhMode.value, preset: 'honest_tench', passes: passes.value, intensity: intensity.value,
          local_tone: localTone.value, local_structure: localStructure.value, split_x: splitX.value, transport: 'e1',
        },
      }
      statusNotice.value = ''
      if (relaunching) return
      const revisionAtQuote = quoteRevision
      if (!await budget.value?.ask('world.stage.open', args, [sceneName.value || rev, '增强模式 ' + enhMode.value].join(' · '))) return
      if (revisionAtQuote !== quoteRevision) return
      if (path !== route.fullPath || readStoredSession(storage, project, rev)) throw Error('片场记录已变化，请重查。')
      const openKey = makeIdempotencyKey('open')
      const intent = { ...args, asset_id: assetId.value || undefined, set_id: setId.value, idempotency_key: openKey }
      writeStoredSession(storage, { projectId: project, revisionId: rev, sessionId: '', openKey, intent, savedAt: Date.now() }, project, rev)
      if (readStoredSession(storage, project, rev)?.openKey !== openKey) throw Error('片场恢复记录写入失败。')
      opened = await client.call<StageSessionView>('stage.open', intent)
      verifySession(opened, project, rev)
      if (readStoredSession(storage, project, rev)?.openKey !== openKey) throw Error('片场记录已变化，请重查。')
      writeStoredSession(storage, { projectId: project, revisionId: rev, sessionId: opened.stage_session_id, openKey, savedAt: Date.now() }, project, rev)
    }
    if (path !== route.fullPath) return
    verifySession(opened, project, rev, existing)
    if (!requested && stored && !stored.sessionId && readStoredSession(storage, project, rev)?.openKey === stored.openKey)
      writeStoredSession(storage, { ...stored, sessionId: opened.stage_session_id }, project, rev)
    if (opened.state === 'sealing') throw Error('原片场正在关闭，请稍后重查。')
    if (isTerminalState(opened.state)) {
      forgetSession(opened.stage_session_id)
      throw Error('原片场已结束。若需新开，请从场景重新进入。')
    }
    applySessionSnapshot(opened)
    // A cold start (image pull, cook) can outlast the open call: poll until the session streams.
    let current: StageSessionView = opened
    const startedAt = Date.now()
    while (current.state !== 'streaming' && !isTerminalState(current.state) && Date.now() - startedAt < COLD_START_WAIT_MS) {
      applySessionSnapshot(current)
      statusNotice.value = current.progress || (current.state === 'cooking' ? '正在打包场景' : current.state === 'acquiring' ? '等待显卡' : '正在准备片场')
      await new Promise(resolve => setTimeout(resolve, 2000))
      if (session.value?.stage_session_id !== opened.stage_session_id) return
      current = await client.call<StageSessionView>('stage.status', { stage_session_id: opened.stage_session_id })
      if (path !== route.fullPath) return
      verifySession(current, project, rev, opened.stage_session_id)
    }
    if (session.value?.stage_session_id !== opened.stage_session_id) return
    if (current.state !== 'streaming') {
      throw new Error(isTerminalState(current.state) ? '片场启动失败，请重试。' : '启动时间较长，请在实例页查看进度。')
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
          leaveLiveStage('片场仍在运行时，可以从原来的位置继续。')
          return
        }
        errorMessage.value = formatError(err)
      },
    })
    renegotiations.value = activePeer.renegotiationCount
    pcGeneration.value = activePeer.pcGeneration
    startStatusPoll()
    statusNotice.value = ''
  } catch (cause) {
    errorMessage.value = formatError(cause)
    if (session.value?.state === 'streaming') disconnected.value = true
    statusNotice.value = ''
  } finally {
    busy.value = false
  }
}

async function syncEnhancer(overrides: Partial<EnhancerSpec> = {}, historyReset = false) {
  if (!session.value || busy.value) return
  if (seatRole.value !== 'director') {
    errorMessage.value = '只读时不能调整画面。'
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
    const args = {
      session_id: session.value.stage_session_id,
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
    }
    if (relaunching) return
    const revisionAtQuote = quoteRevision
    if (!await budget.value?.ask('world.stage.enhancer.set', args, '增强模式 ' + nextMode + ' · 强度 ' + nextIntensity)) return
    if (revisionAtQuote !== quoteRevision) return
    if (!canDrive.value || args.session_id !== session.value?.stage_session_id || args.expected_revision !== enhancerRevision.value) return
    const res = await client.call<{ enhancer?: EnhancerSpec; telemetry?: StageTelemetry; history_reset?: boolean }>('stage.enhancer.set', {
      ...args, idempotency_key: makeIdempotencyKey('enh'),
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
    errorMessage.value = '只读时不能调整画面对比。'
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
    errorMessage.value = '只读时不能调整画面对比。'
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

async function recordTake() {
  if (!session.value || busy.value) return
  busy.value = true
  errorMessage.value = ''
  try {
    const client = ensureClient()
    const args = {
      session_id: session.value.stage_session_id,
      frame_count: 48,
      look_reproducibility: lookReproducibility.value,
    }
    if (relaunching) return
    const revisionAtQuote = quoteRevision
    if (!await budget.value?.ask('world.stage.record_take', args, '24 帧/秒 · 最近 48 帧 · ' + lookReproducibility.value)) return
    if (revisionAtQuote !== quoteRevision) return
    if (!canDrive.value || args.session_id !== session.value?.stage_session_id) return
    const res = await client.call<{ take_id: string; take_sha256?: string }>('stage.record_take', {
      ...args, idempotency_key: makeIdempotencyKey('take'),
    })
    recordedTakeId.value = res.take_id
    recordedTakeSha256.value = res.take_sha256 || ''
    statusNotice.value = '已录制当前机位。'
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
    const args = {
      project_id: projectId.value,
      take_id: recordedTakeId.value,
      look_reproducibility: lookReproducibility.value,
    }
    if (relaunching) return
    const revisionAtQuote = quoteRevision
    if (!await budget.value?.ask('world.stage.replay_render', args, recordedTakeId.value + ' · ' + lookReproducibility.value)) return
    if (revisionAtQuote !== quoteRevision) return
    if (!canDrive.value || args.take_id !== recordedTakeId.value) return
    const res = await client.call<{ replay_job_id: string; status?: string }>('stage.replay_render', {
      ...args, idempotency_key: makeIdempotencyKey('replay'),
    })
    replayJobId.value = res.replay_job_id
    replayStatus.value = res.status === 'completed' ? 'completed' : 'queued'
    writeStoredReplay(storage, assetVersionId.value, res.replay_job_id)

    statusNotice.value = '离线回放已提交。'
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
  if (!session.value || seatRole.value !== 'director') return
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
    forgetSession(targetSessionId)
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
  errorMessage.value = '当前账号或项目已切换，请重新进入。'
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
  if (seatRole.value !== 'director' || !live.value || !activePeer) { held.clear(); dx = dy = 0; return }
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
  if (!canDrive.value || event.ctrlKey || event.metaKey || event.altKey) return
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
  void resolveName()
  if (route.query.enter === '1' || route.query.session) void openLiveStage()
})
onBeforeUnmount(() => {
  invalidateQuote()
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

const sceneName = ref('')
const telemetry = ref<StageTelemetry>()
const confirmClose = ref(false)
const live = computed(() => session.value?.state === 'streaming' && !disconnected.value)
const canDrive = computed(() => live.value && seatRole.value === 'director')
const stateText = computed(() => errorMessage.value.includes('已开满') ? '片场已开满' : disconnected.value ? '已断线' : live.value ? '运行中' : session.value?.state === 'sealing' ? '正在关闭' : errorMessage.value ? '启动失败' : busy.value ? '准备中' : '未运行')
const modes = [{ id: 'off', label: '关闭' }, { id: 'on', label: '开启' }, { id: 'split', label: '左右对比' }] as const
const lightId = ref('')
const baseIntensity: Record<string, number> = Object.create(null)
const light = computed(() => rigLights.value[lightId.value])
const brightness = computed(() => {
  const v = light.value?.intensity, base = baseIntensity[lightId.value]
  return v == null || !base ? null : Math.round(v / base * 100)
})
async function resolveName() {
  if (!assetId.value || !assetVersionId.value) return
  try {
    const data = await callTool('world.get', { asset_id: assetId.value, asset_version_id: assetVersionId.value })
    sceneName.value = readAsset(data, assetId.value, assetVersionId.value).manifest.name
  } catch { sceneName.value = '' }
}
const cameraNames: Record<string,string> = { living:'客厅', kitchen:'厨房', bedA:'卧室 A', bedB:'卧室 B', bathA:'卫生间 A', bathB:'卫生间 B', balcony:'阳台' }
function cameraName(id: string) { return cameraNames[id] || cameraLabel(id) }
async function changeLight(field: 'enabled'|'intensity'|'kelvin', event: Event) {
  if (!canDrive.value || !session.value || busy.value) return
  const input = event.target as HTMLInputElement
  const id = lightId.value
  const value = field === 'enabled' ? input.checked : field === 'intensity' ? input.valueAsNumber * baseIntensity[id] / 100 : input.valueAsNumber
  busy.value = true
  try {
    await ensureClient().call('stage.control_light', { idempotency_key: makeIdempotencyKey('light'), stage_session_id: session.value.stage_session_id, light_id: id, [field]: value })
    await pollStatus()
  } catch (cause) { errorMessage.value = formatError(cause) }
  finally { busy.value = false }
}
async function viewInstances() {
  try { await sdk.capabilities.call('navigation.openApp', { appId: 'world-mcp', path: '/reconstruct-jobs?tab=instances' }) }
  catch { errorMessage.value = '暂时无法打开实例页。' }
}
async function fullscreen() {
  try { await viewportEl.value?.requestFullscreen() }
  catch { errorMessage.value = '当前窗口无法全屏。' }
}
</script>
<template>
  <WorldBudget ref="budget" />
  <main class="stage-page">
    <nav class="trail"><button @click="router.push('/scene')">数字世界</button> / <button @click="router.push(backRoute)">场景</button> / 实时片场</nav>
    <div class="stage-head">
      <div class="summary">
        <h1>{{ sceneName || '暂无' }}</h1>
        <span class="flag" :class="{ live }">{{ stateText }}</span>
        <span v-if="live">{{ telemetry?.fps ? telemetry.fps.toFixed(1) + ' 帧/秒' : '帧率 暂无' }}</span>
        <span v-if="live">显存 暂无</span>
        <span v-if="live">{{ seatRole === 'director' ? '你正在操作' : '只读观看' }}</span>
      </div>
      <div class="actions">
        <button @click="router.push(backRoute)">返回场景</button>
        <button @click="viewInstances">查看实例</button>
        <button v-if="live" @click="fullscreen">全屏</button>
        <button v-if="live" :disabled="!canDrive || busy" @click="confirmClose = true">关闭片场</button>
      </div>
    </div>
    <p v-if="errorMessage && live" role="alert">{{ errorMessage }}</p>
    <div class="layout">
      <div class="screen" :class="{ live }" ref="viewportEl" tabindex="0" aria-label="片场画面" @pointermove="onDividerPointerMove" @pointerup="onDividerPointerUp" @pointercancel="onDividerPointerUp">
        <video v-show="live" ref="videoEl" autoplay playsinline muted @pointermove="drag" />
        <template v-if="live">
          <div class="badge">{{ effectiveMode === 'off' ? 'UE5 原生' : effectiveMode === 'split' ? '左侧 UE5 原生' : 'UE5 + DLSS 5' }}</div>
          <div v-if="effectiveMode === 'split'" class="badge right">右侧 UE5 + DLSS 5</div>
          <div v-if="effectiveMode === 'split'" class="divider" role="slider" tabindex="0" aria-label="左右对比" :aria-valuenow="splitPercent" :style="{left: splitPercent + '%'}" @pointerdown="onDividerPointerDown" @keydown="onDividerKeyDown"><span>↔</span></div>
          <div class="keys">
            <template v-if="canDrive"><span><kbd>W A S D</kbd> 走动</span><span><kbd>Shift</kbd> 加速</span><span>拖动画面转头</span><span><kbd>[ ]</kbd> 切机位</span></template>
            <span v-else>你可以观看，不能操作片场。</span>
            <span v-if="collision === false" class="warn">此片场可穿墙</span>
          </div>
        </template>
        <div v-else class="message" role="status">
          <strong>{{ disconnected ? '画面连接已断开' : stateText }}</strong>
          <p>{{ errorMessage || statusNotice }}</p>
          <button v-if="!busy && session?.state !== 'sealing'" @click="openLiveStage">{{ disconnected ? '重新连接' : errorMessage ? '重试' : '用 UE5 打开' }}</button>
          <button v-if="busy && session && seatRole === 'director' && session.state !== 'sealing'" @click="confirmClose = true">取消</button>
        </div>
      </div>
      <small v-if="live && (!canDrive || collision === false)" class="phone-help">{{ !canDrive ? '你可以观看，不能操作片场。' : '此片场可穿墙' }}</small>
      <aside>
        <section>
          <h2>DLSS 5</h2>
          <div class="modes"><button v-for="mode in modes" :key="mode.id" :aria-pressed="effectiveMode === mode.id" :disabled="!canDrive || fallbackActive || busy" @click="syncEnhancer({ mode: mode.id }, true)">{{ mode.label }}</button></div>
          <div v-if="fallbackActive" class="fault" role="alert">DLSS 5 出现故障，已自动改为 UE5 原生画面。<button :disabled="!canDrive || busy || cooldownRemainingSec > 0" @click="syncEnhancer({ mode: 'on' }, true)">恢复 DLSS 5</button></div>
        </section>
        <section>
          <h2>机位</h2>
          <div class="cams"><button v-for="cam in rigCameraIds" :key="cam" :aria-pressed="activeCamera === cam" :disabled="!canDrive" @click="selectCamera(cam)">{{ cameraName(cam) }}</button></div>
          <small v-if="!rigCameraIds.length">暂无</small>
        </section>
        <section>
          <h2>灯光</h2>
          <template v-if="light">
            <select v-model="lightId" aria-label="选择灯光" :disabled="!canDrive"><option v-for="(_, id) in rigLights" :key="id" :value="id">{{ id }}{{ rigLights[id].enabled === false ? '（已关）' : '' }}</option></select>
            <label><input type="checkbox" :checked="light.enabled" :disabled="!canDrive || busy" @change="changeLight('enabled', $event)"> 开灯</label>
            <label>亮度 <output>{{ brightness == null ? '暂无' : brightness + '%' }}</output><input type="range" min="0" max="150" :value="brightness" :disabled="!canDrive || busy || brightness == null" @change="changeLight('intensity', $event)"></label>
            <label>色温 <output>{{ light.kelvin ? light.kelvin + ' K' : '暂无' }}</output><input type="range" min="2500" max="6500" step="100" :value="light.kelvin" :disabled="!canDrive || busy || !light.kelvin" @change="changeLight('kelvin', $event)"></label>
          </template>
          <small v-else>暂无</small><small>只影响本次运行，关闭后恢复。</small>
        </section>
        <section>
          <h2>录制</h2>
          <div class="actions"><button :disabled="!canDrive || busy" @click="recordTake">录制当前机位</button><button v-if="recordedTakeId" :disabled="busy || !canDrive" @click="submitReplayL2">离线回放</button></div>
          <small v-if="recordedTakeId">{{ replayJobId ? '回放已提交' : '已录制当前机位' }}</small>
          <video v-if="replayVideoUrl" :src="replayVideoUrl" controls playsinline />
          <img v-for="frame in replayFrameUrls" :key="frame.index" :src="frame.url" alt="回放画面">
        </section>
      </aside>
    </div>
    <div v-if="confirmClose" class="veil" @click.self="confirmClose = false">
      <section role="dialog" aria-modal="true" aria-label="关闭片场">
        <h2>关闭{{ sceneName || '片场' }}？</h2>
        <p>所有观看者都会断开连接。{{ session?.hold ? '保持时间也将取消。' : '' }}灯光和机位调整不会写回场景。</p>
        <div class="actions"><button @click="confirmClose = false">继续使用</button><button @click="confirmClose = false; closeLiveStageManually()">关闭片场</button></div>
      </section>
    </div>
  </main>
</template>

<style scoped>
.phone-help{display:none}
.stage-page {padding:18px 24px; color:var(--ink); font-size:13px; --edge:var(--line,#d4dcd9); --teal:#006b63; --surface:var(--panel,#fff)}
.trail,.summary,.stage-head,.actions,.keys {display:flex;align-items:center;flex-wrap:wrap;gap:10px}
.trail {font-size:12px;color:var(--muted);margin-bottom:22px}
.trail button {border:0;padding:0;background:none}
.stage-head {justify-content:space-between;margin:6px 0 12px}
h1,h2,p {margin:0}
h1 {font-size:22px;overflow-wrap:anywhere}
h2 {font-size:14px;font-weight:600}
.summary,small {color:var(--muted);font-size:12px}
.summary h1 {color:var(--ink)}
.flag {padding:4px 9px;border-radius:16px;background:var(--surface)}
.flag.live,button[aria-pressed=true] {background:#def5ef;color:var(--teal);border-color:#67aba1}
button,select {font:inherit;color:inherit;border:1px solid var(--edge);background:var(--surface);border-radius:8px;padding:8px 13px;cursor:pointer;overflow-wrap:anywhere}
button:enabled:hover {border-color:var(--teal)}
button:disabled {opacity:.53;cursor:default}
.layout {display:grid;grid-template-columns:minmax(0,1fr) 272px;gap:16px;align-items:start}
.screen {position:relative;aspect-ratio:16/9;border-radius:12px;background:#0e1714;color:white;overflow:hidden;user-select:none;touch-action:none}
.screen video {display:block;width:100%;height:100%;object-fit:contain;cursor:grab}
.badge,.keys {position:absolute;left:12px;background:#09110ed9;padding:7px 12px;border-radius:8px;font-size:12px;pointer-events:none}
.badge {top:12px}
.right {left:auto;right:12px}
.keys {bottom:12px;right:auto;max-width:calc(100% - 24px)}
kbd {border:1px solid #ffffff55;border-radius:4px;padding:1px 4px;font:inherit}
.warn {color:#ffdf98}
.divider {position:absolute;top:0;bottom:0;border-left:2px solid white;cursor:ew-resize;display:grid;align-content:center}
.divider span {background:white;border-radius:50%;padding:7px;color:#111;transform:translateX(-50%)}
.message {position:absolute;inset:0;display:grid;place-content:center;justify-items:center;gap:12px;text-align:center;padding:18px;overflow:auto}
.message button {color:var(--ink,#16352f)}
aside {padding:0 14px;border-radius:12px;background:var(--surface);border:1px solid var(--edge);min-width:0}
section {display:grid;gap:9px;padding:13px 0}
section+section {border-top:1px solid var(--edge)}
.modes,.cams {display:grid;gap:6px;grid-template-columns:repeat(3,minmax(0,1fr))}
.cams {grid-template-columns:repeat(2,minmax(0,1fr));max-height:200px;overflow:auto}
aside button {padding:7px 3px}
select,aside video,aside img,input[type=range] {width:100%;min-width:0}
input {accent-color:var(--teal)}
output {float:right}
.fault,[role=alert] {padding:10px;color:#815108;background:#fff3d8;border-radius:8px;line-height:1.6}
.veil {position:fixed;inset:0;background:#00171250;display:flex;justify-content:flex-end;z-index:10}
.veil section {background:var(--surface);padding:24px;align-content:start;gap:18px;max-width:390px}
@media(max-width:1180px){
 .layout{grid-template-columns:minmax(0,1fr)}
 aside{display:grid;grid-template-columns:repeat(2,minmax(0,1fr));gap:0 24px}
}
@media(max-width:680px){
 aside{grid-template-columns:minmax(0,1fr)}
 .screen:not(.live){aspect-ratio:auto;min-height:300px}
 .keys{display:none}
 .phone-help{display:block}
 .summary {flex-wrap:wrap}
}
@media(max-width:900px){.stage-page{padding:12px}.actions{gap:6px}.actions button{padding:7px 9px}.keys{font-size:10px;gap:5px;left:6px;bottom:6px;padding:6px}.summary{gap:7px}.badge{font-size:11px}}
</style>
