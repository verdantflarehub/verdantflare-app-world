import type { AppSDK, Context, Json, Unsubscribe } from './types.ts'

export type StageTier = 'L0' | 'L1' | 'L2'
export type StageSeatRole = 'director' | 'observer'
export type EnhancerMode = 'off' | 'on' | 'split'
export type EnhancerTransport = 'e0' | 'e1' | 'e2'
export type LookReproducibility = 'l2_raw_cycles' | 'l2_cycles_plus_dlss5'

export const STAGE_ACTION_ROUTES = {
  'stage.list': '/api/v1/world/stage/list',
  'stage.open': '/api/v1/world/stage/open',
  'stage.status': '/api/v1/world/stage/status',
  'stage.control_light': '/api/v1/world/stage/control_light',
  'stage.sequence_lights': '/api/v1/world/stage/sequence_lights',
  'stage.set_camera': '/api/v1/world/stage/set_camera',
  'stage.enhancer.set': '/api/v1/world/stage/enhancer/set',
  'stage.webrtc.session': '/api/v1/world/stage/webrtc/session',
  'stage.webrtc.ice': '/api/v1/world/stage/webrtc/ice',
  'stage.webrtc.close': '/api/v1/world/stage/webrtc/close',
  'stage.record_take': '/api/v1/world/stage/record_take',
  'stage.close': '/api/v1/world/stage/close',
  'stage.replay_render': '/api/v1/world/stage/replay_render',
  'stage.replay_status': '/api/v1/world/stage/replay_status',
  'stage.backdrop': '/api/v1/world/stage/backdrop',
} as const

export type StageActionName = keyof typeof STAGE_ACTION_ROUTES

const FORBIDDEN_IDENTITY_KEYS = ['organization_id', 'subject_id', 'user_id', 'token', 'endpoint'] as const
const FORBIDDEN_INTERNAL_ENDPOINT_RE = /(?:^|\b)(?:10\.\d{1,3}\.\d{1,3}\.\d{1,3}|172\.(?:1[6-9]|2\d|3[01])\.\d{1,3}\.\d{1,3}|192\.168\.\d{1,3}\.\d{1,3}|127\.0\.0\.1)(?::\d+)?|:30010\b|\.svc\.cluster\.local\b/i
const MAX_SIGNALING_BODY_BYTES = 64 * 1024

export class StageRequestError extends Error {
  readonly code: string
  readonly status: number
  constructor(code: string, status: number, message?: string) {
    super(message || code)
    this.name = 'StageRequestError'
    this.code = code
    this.status = status
  }
}

export interface EnhancerSpec {
  mode: EnhancerMode
  active_mode?: EnhancerMode | 'degraded_bypass'
  preset: 'honest_tench'
  passes: 1 | 2
  intensity: number
  local_tone: number
  local_structure: number
  split_x: number
  transport: EnhancerTransport
  revision: number
  fallback_active?: boolean
  fallback_reason?: string
  cooldown_remaining_sec?: number
  e2_status?: string
}

export interface StageTelemetry {
  fps: number
  frame_id: number
  ue_render_ms: number
  dlss5_ms: number
  bus_compose_ms: number
  nvenc_ms: number
  history_reset_count?: number
}

export interface StageRTCConfig {
  iceTransportPolicy?: 'all' | 'relay'
  iceServers?: Array<{ urls: string | string[]; username?: string; credential?: string }>
}

export interface StageSessionView {
  progress?: string
  collision?: boolean
  hold?: { hold_until?: string }
  stage_session_id: string
  project_id: string
  set_revision_id: string
  state: 'queued' | 'cooking' | 'acquiring' | 'streaming' | 'sealing' | 'closed' | 'failed'
  seat_role: StageSeatRole
  seat_generation: number
  enhancer: EnhancerSpec
  capabilities?: {
    enhancer?: {
      available: boolean
      supported_transports: EnhancerTransport[]
      e2_status?: string
    }
  }
  telemetry?: StageTelemetry
  rtc_config?: StageRTCConfig
  /** Rig lights and cameras declared by the session's stage rig (world.stage status/open view). */
  lights?: Record<string, { kind?: string; enabled?: boolean; intensity?: number; kelvin?: number }>
  cameras?: Record<string, { camera_id?: string; focal_length_mm?: number }>
  camera?: { camera_id?: string }
}

export interface DataChannelLike {
  readonly label: string
  readonly readyState: string
  onmessage: ((event: { data: unknown }) => void) | null
  onopen?: (() => void) | null
  onclose?: (() => void) | null
  send(data: string): void
  close(): void
}

export interface PeerConnectionLike {
  onicecandidate: ((event: { candidate: { candidate: string; sdpMid?: string | null; sdpMLineIndex?: number | null } | null }) => void) | null
  ontrack: ((event: { streams: readonly unknown[]; track?: unknown }) => void) | null
  onnegotiationneeded?: (() => void) | null
  createDataChannel(label: string, init?: { ordered?: boolean; maxRetransmits?: number }): DataChannelLike
  addTransceiver?(trackOrKind: string, init?: { direction?: 'recvonly' | 'sendrecv' | 'sendonly' | 'inactive' }): void
  createOffer(): Promise<{ type: 'offer'; sdp: string }>
  setLocalDescription(desc: { type: 'offer'; sdp: string }): Promise<void>
  setRemoteDescription(desc: { type: 'answer'; sdp: string }): Promise<void>
  addIceCandidate?(candidate: { candidate: string; sdpMid?: string | null; sdpMLineIndex?: number | null }): Promise<void>
  readonly iceGatheringState?: string
  readonly localDescription?: { sdp: string } | null
  addEventListener?(type: 'icegatheringstatechange', listener: () => void): void
  removeEventListener?(type: 'icegatheringstatechange', listener: () => void): void
  close(): void
}

// The stage runtime (aiortc) does not apply trickled candidates, so the offer must
// carry the browser's relay candidates. Gathering against the TURN relay finishes in
// well under a second; the bound keeps a slow TURN from blocking the session open.
const ICE_GATHER_TIMEOUT_MS = 3000

function waitForIceGathering(pc: PeerConnectionLike, timeoutMs = ICE_GATHER_TIMEOUT_MS): Promise<void> {
  if (pc.iceGatheringState === undefined || pc.iceGatheringState === 'complete' || !pc.addEventListener) {
    return Promise.resolve()
  }
  return new Promise(resolve => {
    const done = () => {
      clearTimeout(timer)
      pc.removeEventListener?.('icegatheringstatechange', check)
      resolve()
    }
    const check = () => {
      if (pc.iceGatheringState === 'complete') done()
    }
    const timer = setTimeout(done, timeoutMs)
    pc.addEventListener!('icegatheringstatechange', check)
  })
}

export type PeerConnectionFactory = (config?: StageRTCConfig) => PeerConnectionLike

const scopeIdentity = (ctx: Readonly<Context>) =>
  JSON.stringify([ctx.userId, ctx.organizationId, ctx.stationId, ctx.projectId, ctx.appId, ctx.installationId, ctx.contextRevision])

const cancelledError = () => new DOMException('页面已隐藏或组织会话上下文已切换。', 'AbortError')

function extractErrorCode(data: unknown, status: number): { code: string; message: string } {
  if (data && typeof data === 'object') {
    const rec = data as Record<string, unknown>
    const errObj = rec.error && typeof rec.error === 'object' ? (rec.error as Record<string, unknown>) : rec
    const code = typeof errObj.code === 'string' && errObj.code ? errObj.code : ''
    if (code === 'STAGE_RUNTIME_BUSY') {
      return { code, message: '实时片场正被其他会话占用，请稍后重试。' }
    }
    const msg = typeof errObj.message === 'string' && errObj.message ? errObj.message : ''
    if (code || msg) {
      return {
        code: code || (status === 403 ? 'PERMISSION_DENIED' : status === 409 ? 'REVISION_CONFLICT' : 'STAGE_REQUEST_FAILED'),
        message: msg || code,
      }
    }
  }
  if (status === 401) return { code: 'UNAUTHORIZED', message: '当前会话已失效，请重新登录。' }
  if (status === 403) return { code: 'PERMISSION_DENIED', message: '当前身份无权访问或控制该实时片场。' }
  if (status === 409) return { code: 'REVISION_CONFLICT', message: '片场参数版本冲突，请重读最新状态后再试。' }
  if (status === 422) return { code: 'INVALID_STAGE_RIG', message: '片场材质或参数未通过 Stage Rig v1 校验。' }
  if (status === 503) return { code: 'STAGE_BACKEND_UNAVAILABLE', message: '5090 实时影棚服务暂不可用，请稍后重试。' }
  return { code: 'STAGE_REQUEST_FAILED', message: '实时片场请求失败，请重试。' }
}

/** Rejects any response that leaks internal Pod/Cluster IPs or :30010 UE Remote Control endpoints. */
export function assertSafeStagePayload(payload: unknown): void {
  const serialized = JSON.stringify(payload ?? null)
  if (!serialized) return
  // Strip SDP payloads only for IP checks? No: signaling answers may contain public/TURN candidates,
  // so check non-SDP URL/endpoint fields specifically and always forbid :30010 & .svc.cluster.local anywhere!
  if (/:30010\b|\.svc\.cluster\.local\b/i.test(serialized)) {
    throw new StageRequestError('UNSAFE_UPSTREAM_ENDPOINT', 502, '响应包含受禁的内部容器地址，已阻断连接。')
  }
  if (payload && typeof payload === 'object') {
    const visit = (node: unknown, keyName = ''): void => {
      if (!node) return
      if (typeof node === 'string') {
        const isSdpOrTurn =
          keyName === 'sdp' ||
          keyName === 'answer_sdp' ||
          keyName === 'candidate' ||
          (keyName === 'urls' && /^turns?:/i.test(node))
        if (!isSdpOrTurn && FORBIDDEN_INTERNAL_ENDPOINT_RE.test(node)) {
          throw new StageRequestError('UNSAFE_UPSTREAM_ENDPOINT', 502, '响应包含受禁的内部容器地址，已阻断连接。')
        }
        return
      }
      if (Array.isArray(node)) {
        for (const item of node) visit(item, keyName)
        return
      }
      if (typeof node === 'object') {
        for (const [k, v] of Object.entries(node as Record<string, unknown>)) visit(v, k)
      }
    }
    visit(payload)
  }
}

export interface SplitXChannelOptions {
  intervalMs?: number
  initialSeatRole: StageSeatRole
  initialSeatGeneration: number
  onSeatUpdate?: (role: StageSeatRole, seatGeneration: number) => void
  onWalk?: (collision: boolean) => void
  onChannelError?: (error: StageRequestError) => void
}

/**
 * 60 Hz latest-value coalesced split_x DataChannel controller ("vf-stage-control").
 * Enforces director seat ownership and monotonic seq/seat_generation without DB writes.
 */
export function createSplitXChannelController(channelGetter: () => DataChannelLike | null, options: SplitXChannelOptions) {
  const intervalMs = Math.max(4, options.intervalMs ?? 16)
  let seatRole: StageSeatRole = options.initialSeatRole
  let seatGeneration = options.initialSeatGeneration
  let seq = 0
  let lastSentAt = 0
  let pendingX: number | null = null
  let timer: ReturnType<typeof setTimeout> | null = null
  let disposed = false

  function clearTimer() {
    if (timer !== null) {
      clearTimeout(timer)
      timer = null
    }
    pendingX = null
  }

  function transmit(x: number) {
    if (disposed || seatRole !== 'director') return
    const ch = channelGetter()
    if (!ch || ch.readyState !== 'open') return
    lastSentAt = Date.now()
    const nextSeq = ++seq
    // The runtime dispatches on `type` (split_x / split.set) and answers with split.ack or type: error.
    ch.send(JSON.stringify({ type: 'split_x', x: Number(x.toFixed(4)), seq: nextSeq, seat_generation: seatGeneration }))
  }

  function updateSeat(nextRole: StageSeatRole, nextGeneration: number) {
    if (nextGeneration < seatGeneration) return
    const revoked = seatRole === 'director' && (nextRole !== 'director' || nextGeneration > seatGeneration)
    seatRole = nextRole
    seatGeneration = nextGeneration
    if (revoked && seatRole !== 'director') clearTimer()
    options.onSeatUpdate?.(seatRole, seatGeneration)
  }

  function attachChannel(ch: DataChannelLike) {
    ch.onmessage = event => {
      if (disposed || typeof event.data !== 'string') return
      try {
        const msg = JSON.parse(event.data) as Record<string, unknown>
        const kind = msg.type ?? msg.op
        if (kind === 'walk.ack') options.onWalk?.(msg.collision === true)
        if (kind === 'error' && msg.code === 'DIRECTOR_SEAT_REQUIRED') {
          const gen = typeof msg.seat_generation === 'number' ? msg.seat_generation : seatGeneration + 1
          updateSeat('observer', gen)
          options.onChannelError?.(new StageRequestError('DIRECTOR_SEAT_REQUIRED', 403, '只读观察席禁止改写 split_x。'))
        } else if (kind === 'seat_sync' && (msg.seat_role === 'director' || msg.seat_role === 'observer')) {
          const gen = typeof msg.seat_generation === 'number' ? msg.seat_generation : seatGeneration
          updateSeat(msg.seat_role, gen)
        }
      } catch {
        // Ignore malformed non-JSON datachannel frames
      }
    }
  }

  function queueSplitX(x: number): number {
    if (disposed) throw cancelledError()
    if (seatRole !== 'director') {
      throw new StageRequestError('DIRECTOR_SEAT_REQUIRED', 403, '只读观察席禁止改写 split_x。')
    }
    if (!Number.isFinite(x) || x < 0.05 || x > 0.95) {
      throw new StageRequestError('INVALID_SPLIT_X', 422, 'split_x 必须位于 [0.05, 0.95] 有限区间内。')
    }
    const clamped = Math.min(0.95, Math.max(0.05, x))
    const elapsed = Date.now() - lastSentAt
    if (elapsed >= intervalMs && timer === null) {
      transmit(clamped)
    } else {
      pendingX = clamped
      if (timer === null) {
        const wait = Math.max(1, intervalMs - Math.max(0, elapsed))
        timer = setTimeout(() => {
          timer = null
          if (pendingX !== null && !disposed && seatRole === 'director') {
            const latest = pendingX
            pendingX = null
            transmit(latest)
          }
        }, wait)
      }
    }
    return clamped
  }

  function flushNow(): number | null {
    if (disposed || seatRole !== 'director' || pendingX === null) return null
    const latest = pendingX
    clearTimer()
    transmit(latest)
    return latest
  }

  function dispose() {
    if (disposed) return
    disposed = true
    clearTimer()
  }

  return {
    get seatRole() { return seatRole },
    get seatGeneration() { return seatGeneration },
    get seq() { return seq },
    attachChannel,
    updateSeat,
    queueSplitX,
    flushNow,
    dispose,
  }
}

export interface ConnectWebRTCOptions {
  stageSessionId: string
  initialSeatRole: StageSeatRole
  initialSeatGeneration: number
  rtcConfig?: StageRTCConfig
  splitIntervalMs?: number
  peerFactory?: PeerConnectionFactory
  onRemoteStream?: (stream: unknown) => void
  onSeatUpdate?: (role: StageSeatRole, seatGeneration: number) => void
  onWalk?: (collision: boolean) => void
  onChannelError?: (error: StageRequestError) => void
}

function defaultPeerFactory(config?: StageRTCConfig): PeerConnectionLike {
  const Ctor = (globalThis as unknown as { RTCPeerConnection?: new (cfg?: unknown) => PeerConnectionLike }).RTCPeerConnection
  if (!Ctor) throw new StageRequestError('WEBRTC_UNSUPPORTED', 501, '当前浏览器环境不支持 WebRTC 实时串流。')
  return new Ctor(config)
}

/**
 * Explicit Stage write & bounded JSON WebRTC signaling client for World dashboard.
 * Keeps createReadClient strictly read-only while enforcing org/context isolation and PC cleanup.
 */
export function createStageClient(sdk: AppSDK) {
  const ctx = sdk.context.get()
  if (ctx.appId !== 'world' && ctx.appId !== 'world-mcp') {
    throw new Error('应用身份不匹配。')
  }
  const initialIdentity = scopeIdentity(ctx)
  let disposed = false
  let hidden = false
  let requestEpoch = 0
  let scopeEpoch = 0
  const controllers = new Set<AbortController>()
  const subscriptions: Unsubscribe[] = []
  const activePeers = new Set<() => void>()

  function abortInFlight() {
    requestEpoch++
    for (const c of controllers) c.abort()
    controllers.clear()
  }

  function teardownAllPeers() {
    scopeEpoch++
    for (const closePeer of [...activePeers]) closePeer()
    activePeers.clear()
  }

  function dispose() {
    if (disposed) return
    disposed = true
    abortInFlight()
    teardownAllPeers()
    subscriptions.splice(0).forEach(stop => stop())
  }

  subscriptions.push(
    sdk.lifecycle.subscribe(event => {
      if (event === 'dispose') {
        dispose()
      } else {
        // Per CP0 A03 & Section 5.4: hiding cancels in-flight UI requests without terminating backend session.
        hidden = event === 'hidden'
        if (hidden) abortInFlight()
      }
    })
  )

  subscriptions.push(
    sdk.context.subscribe(next => {
      if (scopeIdentity(next) !== initialIdentity) {
        dispose()
      }
    })
  )

  async function call<T = Record<string, unknown>>(action: StageActionName, args: Record<string, unknown>): Promise<T> {
    if (disposed || hidden) throw cancelledError()
    if (!Object.hasOwn(STAGE_ACTION_ROUTES, action)) {
      throw new StageRequestError('UNSUPPORTED_STAGE_ACTION', 400, '当前页面不支持此片场操作。')
    }
    for (const forbidden of FORBIDDEN_IDENTITY_KEYS) {
      if (Object.hasOwn(args, forbidden)) {
        throw new StageRequestError('FORBIDDEN_CLIENT_IDENTITY', 400, '页面不得指定身份或服务地址。')
      }
    }
    const serialized = JSON.stringify(args)
    if (action.startsWith('stage.webrtc.') && serialized.length > MAX_SIGNALING_BODY_BYTES) {
      throw new StageRequestError('SIGNALING_PAYLOAD_TOO_LARGE', 413, 'WebRTC 信令负载超出有界 JSON 上限。')
    }
    const controller = new AbortController()
    const myReqEpoch = requestEpoch
    const myScopeEpoch = scopeEpoch
    controllers.add(controller)
    try {
      const body = JSON.parse(serialized) as Json
      const response = await sdk.app.request(
        { method: 'POST', path: STAGE_ACTION_ROUTES[action], body },
        { signal: controller.signal }
      )
      if (disposed || hidden || myReqEpoch !== requestEpoch || myScopeEpoch !== scopeEpoch || controller.signal.aborted) {
        throw cancelledError()
      }
      if (!Number.isInteger(response.status) || response.status < 200 || response.status >= 300) {
        const err = extractErrorCode(response.data, response.status)
        throw new StageRequestError(err.code, response.status, err.message)
      }
      assertSafeStagePayload(response.data)
      return response.data as T
    } finally {
      controllers.delete(controller)
    }
  }

  async function connectWebRTC(options: ConnectWebRTCOptions) {
    if (disposed || hidden) throw cancelledError()
    const myScopeEpoch = scopeEpoch
    const factory = options.peerFactory || defaultPeerFactory
    const pc = factory(options.rtcConfig)
    let peerClosed = false
    let webrtcSessionId = ''
    let renegotiationCount = 0
    let pcGeneration = 0 // server-counted PeerConnection generation for this viewer (A23)
    let dataChannel: DataChannelLike | null = null

    const splitController = createSplitXChannelController(() => dataChannel, {
      intervalMs: options.splitIntervalMs ?? 16,
      initialSeatRole: options.initialSeatRole,
      initialSeatGeneration: options.initialSeatGeneration,
      onSeatUpdate: options.onSeatUpdate,
      onWalk: options.onWalk,
      onChannelError: options.onChannelError,
    })

    const closeLocalPeer = () => {
      if (peerClosed) return
      peerClosed = true
      activePeers.delete(closeLocalPeer)
      splitController.dispose()
      try {
        dataChannel?.close()
      } catch {
        // Ignore close errors
      }
      dataChannel = null
      pc.onicecandidate = null
      pc.ontrack = null
      try {
        pc.close()
      } catch {
        // Ignore close errors
      }
    }
    activePeers.add(closeLocalPeer)

    try {
      pc.addTransceiver?.('video', { direction: 'recvonly' })
      dataChannel = pc.createDataChannel('vf-stage-control', { ordered: true })
      splitController.attachChannel(dataChannel)
      dataChannel.onclose = () => {
        if (!peerClosed && !disposed && myScopeEpoch === scopeEpoch)
          options.onChannelError?.(new StageRequestError('STAGE_DISCONNECTED', 503, '片场已断线，请重新进入'))
      }

      pc.ontrack = event => {
        if (peerClosed || disposed || myScopeEpoch !== scopeEpoch) return
        const stream = event.streams?.[0] ?? event.track
        if (stream) options.onRemoteStream?.(stream)
      }

      let initialNegotiated = false
      pc.onnegotiationneeded = () => {
        if (initialNegotiated && !peerClosed) renegotiationCount++
      }

      pc.onicecandidate = event => {
        if (peerClosed || disposed || hidden || myScopeEpoch !== scopeEpoch || !event.candidate || !webrtcSessionId) return
        void call('stage.webrtc.ice', {
          stage_session_id: options.stageSessionId,
          webrtc_session_id: webrtcSessionId,
          candidate: {
            candidate: event.candidate.candidate,
            sdp_mid: event.candidate.sdpMid ?? '',
            sdp_mline_index: event.candidate.sdpMLineIndex ?? 0,
          },
        }).catch(() => {
          // Late ICE candidates after close/hide are safely ignored
        })
      }

      const offer = await pc.createOffer()
      if (peerClosed || disposed || hidden || myScopeEpoch !== scopeEpoch) {
        closeLocalPeer()
        throw cancelledError()
      }
      await pc.setLocalDescription(offer)
      await waitForIceGathering(pc)
      if (peerClosed || disposed || hidden || myScopeEpoch !== scopeEpoch) {
        closeLocalPeer()
        throw cancelledError()
      }
      const offerSdp = pc.localDescription?.sdp || offer.sdp

      const answerPayload = await call<{
        webrtc_session_id: string
        answer_sdp: string
        seat_role?: StageSeatRole
        seat_generation?: number
        pc_generation?: number
        ice_candidates?: Array<{ candidate: string; sdp_mid?: string; sdp_mline_index?: number }>
      }>('stage.webrtc.session', {
        stage_session_id: options.stageSessionId,
        offer_sdp: offerSdp,
      })

      if (peerClosed || disposed || hidden || myScopeEpoch !== scopeEpoch) {
        closeLocalPeer()
        throw cancelledError()
      }

      webrtcSessionId = String(answerPayload.webrtc_session_id || 'wrtc_default')
      if (typeof answerPayload.pc_generation === 'number' && answerPayload.pc_generation > 0) pcGeneration = answerPayload.pc_generation
      if (answerPayload.seat_role === 'director' || answerPayload.seat_role === 'observer') {
        splitController.updateSeat(
          answerPayload.seat_role,
          typeof answerPayload.seat_generation === 'number' ? answerPayload.seat_generation : options.initialSeatGeneration
        )
      }

      await pc.setRemoteDescription({ type: 'answer', sdp: String(answerPayload.answer_sdp || '') })
      initialNegotiated = true

      if (Array.isArray(answerPayload.ice_candidates) && pc.addIceCandidate) {
        for (const cand of answerPayload.ice_candidates) {
          if (peerClosed || disposed || myScopeEpoch !== scopeEpoch) break
          await pc.addIceCandidate({
            candidate: cand.candidate,
            sdpMid: cand.sdp_mid ?? null,
            sdpMLineIndex: cand.sdp_mline_index ?? 0,
          })
        }
      }

      return {
        get webrtcSessionId() { return webrtcSessionId },
        get closed() { return peerClosed },
        get renegotiationCount() { return renegotiationCount },
        get pcGeneration() { return pcGeneration },
        split: splitController,
        walk(keys: string[], dx: number, dy: number, seq: number, seat: number) {
          if (dataChannel?.readyState !== 'open') return false
          dataChannel.send(JSON.stringify({ type: 'walk', keys, dx, dy, seq, seat_generation: seat }))
          return true
        },
        async closeSignalingAndPeer() {
          const sid = webrtcSessionId
          closeLocalPeer()
          if (sid && !disposed && !hidden && myScopeEpoch === scopeEpoch) {
            await call('stage.webrtc.close', {
              stage_session_id: options.stageSessionId,
              webrtc_session_id: sid,
            }).catch(() => {})
          }
        },
        closeLocalPeer,
      }
    } catch (err) {
      closeLocalPeer()
      throw err
    }
  }

  return {
    get disposed() { return disposed },
    call,
    connectWebRTC,
    teardownAllPeers,
    dispose,
  }
}
