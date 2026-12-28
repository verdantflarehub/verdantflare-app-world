import test from 'node:test'
import assert from 'node:assert/strict'
import {
  assertSafeStagePayload,
  createSplitXChannelController,
  createStageClient,
  STAGE_ACTION_ROUTES,
  StageRequestError,
  type DataChannelLike,
  type PeerConnectionLike,
} from '../src/platform/stage-client.ts'
import { canonicalRoute, liveStagePath } from '../src/platform/route-links.ts'
import type { AppSDK, Context, Json, Lifecycle } from '../src/platform/types.ts'

const ASSET_ID = '01900000-0000-7000-8000-000000000011'
const VERSION_ID = '01900000-0000-7000-8000-000000000022'
const PROJECT_ID = '01900000-0000-7000-8000-000000000033'

function createStageFixture() {
  const lifecycle = new Set<(event: Lifecycle) => void>()
  const contexts = new Set<(context: Context) => void>()
  let context: Context = {
    userId: 'user-a',
    organizationId: 'org-a',
    stationId: 'station-a',
    projectId: PROJECT_ID,
    appId: 'world',
    installationId: 'inst-world-a',
    contextRevision: 'rev-1',
  }
  const requests: Array<{ path: string; body: Json; signal?: AbortSignal }> = []
  let handler: (path: string, body: Json) => Promise<{ status: number; data: Json; requestId: string }> = async () => ({
    status: 200,
    data: { ok: true },
    requestId: 'req-1',
  })
  const sdk: AppSDK = {
    version: '1.1.0',
    context: {
      get: () => context,
      subscribe: fn => {
        contexts.add(fn)
        return () => contexts.delete(fn)
      },
    },
    lifecycle: {
      subscribe: fn => {
        lifecycle.add(fn)
        return () => lifecycle.delete(fn)
      },
    },
    theme: { get: () => 'dark', subscribe: () => () => {} },
    navigation: { get: () => ({ path: '/', revision: 1 }), subscribe: () => () => {}, request: async () => {} },
    capabilities: { call: async () => ({}) },
    app: {
      request: async (input, options) => {
        requests.push({ path: input.path, body: input.body, signal: options?.signal })
        return handler(input.path, input.body)
      },
    },
  }
  return {
    sdk,
    requests,
    emitLifecycle(event: Lifecycle) {
      for (const fn of lifecycle) fn(event)
    },
    switchOrg(nextOrg = 'org-b') {
      context = { ...context, organizationId: nextOrg, contextRevision: 'rev-2' }
      for (const fn of contexts) fn(context)
    },
    setHandler(next: typeof handler) {
      handler = next
    },
  }
}

function createMockPeer() {
  const sentFrames: string[] = []
  let closed = false
  let remoteDescriptions = 0
  const channel: DataChannelLike = {
    label: 'vf-stage-control',
    readyState: 'open',
    onmessage: null,
    send(data: string) {
      sentFrames.push(data)
    },
    close() {
      ;(channel as { readyState: string }).readyState = 'closed'
    },
  }
  const pc: PeerConnectionLike = {
    onicecandidate: null,
    ontrack: null,
    onnegotiationneeded: null,
    createDataChannel(label: string) {
      assert.equal(label, 'vf-stage-control')
      return channel
    },
    addTransceiver() {},
    async createOffer() {
      return { type: 'offer', sdp: 'v=0\r\no=- 1 1 IN IP4 0.0.0.0\r\n' }
    },
    async setLocalDescription() {},
    async setRemoteDescription() {
      remoteDescriptions++
    },
    async addIceCandidate() {},
    close() {
      closed = true
    },
  }
  return {
    pc,
    channel,
    sentFrames,
    isClosed: () => closed,
    getRemoteDescriptions: () => remoteDescriptions,
  }
}

test('live stage route links bind exact UUIDv7 fixed asset versions', () => {
  const route = liveStagePath({ assetId: ASSET_ID, versionId: VERSION_ID, projectId: PROJECT_ID, setId: 'bistro' })
  assert.equal(
    route,
    `/scene/${ASSET_ID}/versions/${VERSION_ID}/stage?project=${PROJECT_ID}&set=bistro`
  )
  assert.equal(canonicalRoute('world', route), route)
  assert.equal(canonicalRoute('world', `/live-stage?asset=${ASSET_ID}&version=${VERSION_ID}`), `/live-stage?asset=${ASSET_ID}&version=${VERSION_ID}`)
  assert.throws(() => liveStagePath({ assetId: ASSET_ID, versionId: 'latest' }))
  assert.throws(() => canonicalRoute('world', '/scene/not-a-uuid/versions/latest/stage'))
})

test('stage.open explains a code-only Studio runtime conflict', async () => {
  const f = createStageFixture()
  f.setHandler(async () => ({ status: 409, data: { code: 'STAGE_RUNTIME_BUSY' }, requestId: 'req-1' }))
  const client = createStageClient(f.sdk)
  await assert.rejects(
    client.call('stage.open', { set_revision_id: VERSION_ID }),
    (err: unknown) => err instanceof StageRequestError && err.status === 409 &&
      err.code === 'STAGE_RUNTIME_BUSY' && err.message.includes('其他会话占用')
  )
  client.dispose()
})

test('stage client exposes exact 14 stage routes, blocks spoofed identity, and rejects internal :30010 payload leaks', async () => {
  assert.equal(Object.keys(STAGE_ACTION_ROUTES).length, 15)
  assert.equal(STAGE_ACTION_ROUTES["stage.list"], "/api/v1/world/stage/list")
  assert.equal(STAGE_ACTION_ROUTES['stage.enhancer.set'], '/api/v1/world/stage/enhancer/set')
  assert.equal(STAGE_ACTION_ROUTES['stage.backdrop'], '/api/v1/world/stage/backdrop')
  assert.equal(STAGE_ACTION_ROUTES['stage.replay_status'], '/api/v1/world/stage/replay_status')
  const f = createStageFixture()
  const client = createStageClient(f.sdk)

  await assert.rejects(
    client.call('stage.open', { organization_id: 'spoofed-org', set_revision_id: VERSION_ID }),
    (err: unknown) => err instanceof StageRequestError && err.code === 'FORBIDDEN_CLIENT_IDENTITY'
  )

  assert.throws(
    () => assertSafeStagePayload({ upstream: 'http://127.0.0.1:30010/remote/object/property' }),
    (err: unknown) => err instanceof StageRequestError && err.code === 'UNSAFE_UPSTREAM_ENDPOINT'
  )
  assert.throws(
    () => assertSafeStagePayload({ pod: 'https://world-stage-ue5.verdantflare-app.svc.cluster.local:8080' }),
    (err: unknown) => err instanceof StageRequestError && err.code === 'UNSAFE_UPSTREAM_ENDPOINT'
  )

  client.dispose()
})

test('split_x DataChannel coalesces burst updates to latest value and blocks observer or revoked seat', async () => {
  const sent: Array<{ type: string; x: number; seq: number; seat_generation: number }> = []
  const channel: DataChannelLike = {
    label: 'vf-stage-control',
    readyState: 'open',
    onmessage: null,
    send(raw: string) {
      sent.push(JSON.parse(raw))
    },
    close() {},
  }
  const seatEvents: Array<[string, number]> = []
  const ctrl = createSplitXChannelController(() => channel, {
    intervalMs: 25,
    initialSeatRole: 'director',
    initialSeatGeneration: 3,
    onSeatUpdate: (role, gen) => seatEvents.push([role, gen]),
  })
  ctrl.attachChannel(channel)

  // First drag fires immediately; rapid follow-up drags coalesce into a single latest frame
  ctrl.queueSplitX(0.2)
  ctrl.queueSplitX(0.35)
  ctrl.queueSplitX(0.58)
  ctrl.queueSplitX(0.74)
  assert.equal(sent.length, 1)
  assert.deepEqual(sent[0], { type: 'split_x', x: 0.2, seq: 1, seat_generation: 3 })

  await new Promise(resolve => setTimeout(resolve, 45))
  assert.equal(sent.length, 2)
  assert.deepEqual(sent[1], { type: 'split_x', x: 0.74, seq: 2, seat_generation: 3 })

  // Dynamic seat transfer / revocation over DataChannel revokes write immediately
  channel.onmessage?.({ data: JSON.stringify({ op: 'seat_sync', seat_role: 'observer', seat_generation: 4 }) })
  assert.equal(ctrl.seatRole, 'observer')
  assert.equal(ctrl.seatGeneration, 4)
  assert.deepEqual(seatEvents.at(-1), ['observer', 4])

  assert.throws(
    () => ctrl.queueSplitX(0.5),
    (err: unknown) => err instanceof StageRequestError && err.code === 'DIRECTOR_SEAT_REQUIRED' && err.status === 403
  )
  assert.equal(sent.length, 2)
  ctrl.dispose()
})

test('split_x DataChannel demotes the seat on the runtime error frame (type: error)', () => {
  const channel: DataChannelLike = { label: 'vf-stage-control', readyState: 'open', onmessage: null, send() {}, close() {} }
  const errors: unknown[] = []
  const ctrl = createSplitXChannelController(() => channel, {
    intervalMs: 25,
    initialSeatRole: 'director',
    initialSeatGeneration: 1,
    onChannelError: err => errors.push(err),
  })
  ctrl.attachChannel(channel)
  channel.onmessage?.({ data: JSON.stringify({ type: 'error', code: 'DIRECTOR_SEAT_REQUIRED' }) })
  assert.equal(ctrl.seatRole, 'observer')
  assert.equal(errors.length, 1)
  ctrl.dispose()
})

test('offer waits for ICE gathering and carries relay candidates because the stage runtime ignores trickle', async () => {
  const f = createStageFixture()
  const client = createStageClient(f.sdk)
  const mock = createMockPeer()
  const relay = 'a=candidate:1 1 udp 16785407 192.0.2.10 49238 typ relay raddr 0.0.0.0 rport 0'
  const listeners = new Set<() => void>()
  const pc = mock.pc as PeerConnectionLike & { iceGatheringState: string; localDescription: { sdp: string } | null }
  pc.iceGatheringState = 'new'
  pc.localDescription = null
  pc.addEventListener = (_type, fn) => listeners.add(fn)
  pc.removeEventListener = (_type, fn) => listeners.delete(fn)
  pc.setLocalDescription = async desc => {
    pc.localDescription = { sdp: desc.sdp }
    pc.iceGatheringState = 'gathering'
    setTimeout(() => {
      pc.localDescription = { sdp: desc.sdp + relay + '\r\n' }
      pc.iceGatheringState = 'complete'
      for (const fn of [...listeners]) fn()
    }, 20)
  }
  f.setHandler(async () => ({
    status: 200,
    data: { webrtc_session_id: 'wrtc-1', answer_sdp: 'v=0\r\n', seat_role: 'director', seat_generation: 1 },
    requestId: 'sig-ok',
  }))

  const peer = await client.connectWebRTC({
    stageSessionId: 'sess-gather',
    initialSeatRole: 'director',
    initialSeatGeneration: 1,
    peerFactory: () => pc,
  })

  const signaling = f.requests.find(r => r.path === '/api/v1/world/stage/webrtc/session')
  assert.ok(signaling)
  assert.match(String((signaling.body as { offer_sdp: string }).offer_sdp), / typ relay /)
  assert.equal(listeners.size, 0)
  await peer.closeSignalingAndPeer()
  client.dispose()
})

test('org switch tears down PeerConnection and drops late WebRTC answer & media tracks', async () => {
  const f = createStageFixture()
  const client = createStageClient(f.sdk)
  const mock = createMockPeer()
  const tracksReceived: unknown[] = []

  let resolveSignaling!: (res: { status: number; data: Json; requestId: string }) => void
  f.setHandler((path) => {
    assert.equal(path, '/api/v1/world/stage/webrtc/session')
    return new Promise(done => {
      resolveSignaling = done
    })
  })

  const connectPromise = client.connectWebRTC({
    stageSessionId: 'sess-org-a',
    initialSeatRole: 'director',
    initialSeatGeneration: 1,
    peerFactory: () => mock.pc,
    onRemoteStream: stream => tracksReceived.push(stream),
  })

  // Wait a microtask so createOffer + setLocalDescription reach app.request
  await new Promise(resolve => setTimeout(resolve, 10))
  assert.equal(f.requests.length, 1)

  // Switch organization while signaling is in flight
  f.switchOrg('org-b')
  assert.equal(mock.isClosed(), true)

  resolveSignaling({
    status: 200,
    data: { webrtc_session_id: 'wrtc-stale', answer_sdp: 'v=0\r\n', seat_role: 'director', seat_generation: 1 },
    requestId: 'late-sdp',
  })

  await assert.rejects(connectPromise, { name: 'AbortError' })
  assert.equal(mock.getRemoteDescriptions(), 0)
  mock.pc.ontrack?.({ streams: [{ id: 'late-stream' }] })
  assert.equal(tracksReceived.length, 0)
})

test('hidden tab aborts in-flight read without terminating backend session, and manual close cleans up PeerConnection', async () => {
  const f = createStageFixture()
  const client = createStageClient(f.sdk)
  const mock = createMockPeer()

  f.setHandler(async path => {
    if (path === '/api/v1/world/stage/webrtc/session') {
      return {
        status: 200,
        data: { webrtc_session_id: 'wrtc-1', answer_sdp: 'v=0\r\n', seat_role: 'director', seat_generation: 1 },
        requestId: 'sig-ok',
      }
    }
    return { status: 200, data: { state: 'closed' }, requestId: 'ok' }
  })

  const peer = await client.connectWebRTC({
    stageSessionId: 'sess-1',
    initialSeatRole: 'director',
    initialSeatGeneration: 1,
    peerFactory: () => mock.pc,
  })
  assert.equal(peer.renegotiationCount, 0)

  // Hiding cancels in-flight status poll but does NOT emit stage.close (per CP0 A03)
  let resolvePoll!: (res: { status: number; data: Json; requestId: string }) => void
  f.setHandler(() => new Promise(done => { resolvePoll = done }))
  const poll = client.call('stage.status', { stage_session_id: 'sess-1' })
  f.emitLifecycle('hidden')
  resolvePoll({ status: 200, data: { state: 'streaming' }, requestId: 'late-poll' })
  await assert.rejects(poll, { name: 'AbortError' })
  assert.equal(f.requests.some(r => r.path === '/api/v1/world/stage/close'), false)
  assert.equal(peer.closed, false)

  // Returning active + explicit manual close tears down signaling & backend session
  f.emitLifecycle('active')
  f.setHandler(async () => ({ status: 200, data: { closed: true }, requestId: 'close-ok' }))
  await peer.closeSignalingAndPeer()
  await client.call('stage.close', { idempotency_key: 'close-1', stage_session_id: 'sess-1', reason: 'manual_user_close' })
  assert.equal(mock.isClosed(), true)
  assert.equal(f.requests.some(r => r.path === '/api/v1/world/stage/webrtc/close'), true)
  assert.equal(f.requests.some(r => r.path === '/api/v1/world/stage/close'), true)
  client.dispose()
})
