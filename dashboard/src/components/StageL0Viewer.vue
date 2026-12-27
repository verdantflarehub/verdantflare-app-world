<script setup lang="ts">
// L0 client-side walkthrough: renders the set revision's backdrop/scene.glb and the far-field
// scene.spz (Spark Gaussian splats) in the browser with zero server GPU, starting from the rig's
// main camera. three.js and Spark are loaded on demand so they stay out of the main bundle.
import { nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'

export interface L0BackdropCamera {
  camera_id: string
  position_m: [number, number, number]
  rotation_xyzw?: [number, number, number, number]
  /** Set package cameras aim at a point instead of carrying a quaternion. */
  target_m?: [number, number, number]
  fov_y_deg?: number
  sensor_height_mm?: number
  focal_length_mm?: number
  clip_near_m?: number
  clip_far_m?: number
}
export interface L0Backdrop {
  roam?: import('../platform/mesh-roam').RoamSource
  fallback?: () => Promise<Pick<L0Backdrop, 'scene_glb_url' | 'scene_spz_url'>>
  scene_glb_url: string
  scene_spz_url?: string
  cameras: L0BackdropCamera[]
  /** Set package v1.2: scene.spz is the whole photoreal set, shown alone as in the Viewer app. */
  photoreal_splat?: boolean
  splat_transform?: number[]
  splat_options?: { maxPixelRadius?: number; clipXY?: number; [key: string]: number | boolean | undefined }
}

const props = defineProps<{ load: () => Promise<L0Backdrop>; cameraId?: string }>()
const emit = defineEmits<{ (e: 'ready', info: { glb: boolean; spz: boolean }): void; (e: 'view', id: string, label: string): void }>()

const canvasEl = ref<HTMLCanvasElement | null>(null)
const wrapEl = ref<HTMLElement | null>(null)
const phase = ref<'loading' | 'ready' | 'error'>('loading')
const detail = ref('正在读取固定片场包…')
const progress = ref({ glb: 0, spz: 0 })
const hasSpz = ref(false)
const hasGlb = ref(true)

let disposed = false
let frame = 0
let resizeObs: ResizeObserver | null = null
let cleanup: (() => void) | null = null
let resetView: ((cameraId?: string) => void) | null = null

function pct(v: number) { return Math.round(v * 100) }
function backToMainCamera() { resetView?.(roaming.value ? undefined : props.cameraId) }
watch(() => props.cameraId, id => resetView?.(id))

const legacy = ref(false)
const roaming = ref(false)
const exterior = ref<import('../platform/mesh-roam').ExteriorControl>()
onMounted(() => start())
async function start(previous?: L0Backdrop, reason = '') {
  try {
    const backdrop = previous ?? await props.load()
    if (disposed) return
    if (!previous && backdrop.roam && canvasEl.value) {
      const controller = new AbortController()
      cleanup = () => controller.abort()
      hasGlb.value = false
      roaming.value = true
      const fallback = (cause: unknown) => {
        if (disposed || controller.signal.aborted) return
        controller.abort()
        resetView = null
        emit('view', '', '')
        legacy.value = true
        exterior.value = undefined
        roaming.value = false
        phase.value = 'loading'
        const message = cause instanceof Error && /[一-龥]/.test(cause.message) ? cause.message : '模型漫游暂时无法加载'
        detail.value = message + '，正在切换显示方式…'
        void nextTick(() => start(backdrop, message))
      }
      try {
        const { startRoam } = await import('../platform/mesh-roam-render')
        if (disposed) return
        resetView = await startRoam(canvasEl.value, backdrop.roam, controller.signal,
          text => { if (!controller.signal.aborted) detail.value = text }, fallback,
          (id, label) => emit('view', id, label), state => { exterior.value = state })
        if (controller.signal.aborted) return
        phase.value = 'ready'
        detail.value = ''
        emit('ready', { glb: true, spz: false })
      } catch (cause) { fallback(cause) }
      return
    }
    if (previous && backdrop.fallback) Object.assign(backdrop, await backdrop.fallback())
    if (!backdrop.scene_glb_url && !backdrop.scene_spz_url) throw Error(reason + '，请重新打开场景重试')
    if (disposed) return
    detail.value = '正在加载端侧渲染器…'
    const THREE = await import('three')
    const { GLTFLoader } = await import('three/examples/jsm/loaders/GLTFLoader.js')
    const { OrbitControls } = await import('three/examples/jsm/controls/OrbitControls.js')
    const spark = backdrop.scene_spz_url ? await import('@sparkjsdev/spark').catch(() => null) : null
    if (disposed || !canvasEl.value || !wrapEl.value) return

    const renderer = new THREE.WebGLRenderer({ canvas: canvasEl.value, antialias: true, powerPreference: 'high-performance' })
    renderer.setPixelRatio(Math.min(window.devicePixelRatio || 1, 2))
    renderer.outputColorSpace = THREE.SRGBColorSpace
    const photoreal = !!spark && (!!previous || !!backdrop.photoreal_splat) && !!backdrop.scene_spz_url
    renderer.toneMapping = photoreal ? THREE.NoToneMapping : THREE.ACESFilmicToneMapping
    const scene = new THREE.Scene()
    scene.background = new THREE.Color(0x0d1210)
    scene.add(new THREE.HemisphereLight(0xdfe8ff, 0x2a2520, 1.1))
    const sun = new THREE.DirectionalLight(0xfff1dd, 1.6)
    sun.position.set(8, 20, 6)
    scene.add(sun)

    const mainCam = backdrop.cameras.find(c => c.camera_id === 'cam_dolly_main') || backdrop.cameras[0]
    const vfovOf = (c?: L0BackdropCamera) => c?.fov_y_deg
      || (c?.focal_length_mm && c?.sensor_height_mm ? (2 * Math.atan(c.sensor_height_mm / 2 / c.focal_length_mm) * 180) / Math.PI : 45)
    const camera = new THREE.PerspectiveCamera(vfovOf(mainCam), 16 / 9, mainCam?.clip_near_m || 0.1, mainCam?.clip_far_m || 2000)
    const controls = new OrbitControls(camera, canvasEl.value)
    controls.enableDamping = true
    if (photoreal) {
      // Inside a room, orbiting a distant target swings the camera through walls: look around in place.
      controls.rotateSpeed = -0.35
      controls.enableZoom = false
      canvasEl.value.addEventListener('wheel', event => {
        event.preventDefault()
        camera.fov = Math.min(80, Math.max(20, camera.fov + event.deltaY * 0.03))
        camera.updateProjectionMatrix()
      }, { passive: false })
    }
    resetView = cameraId => {
      const cam = backdrop.cameras.find(c => c.camera_id === cameraId) || mainCam
      if (cam) {
        camera.position.set(...cam.position_m)
        if (cam.rotation_xyzw) camera.quaternion.set(...cam.rotation_xyzw)
        else if (cam.target_m) camera.lookAt(...cam.target_m)
        camera.fov = vfovOf(cam)
        camera.updateProjectionMatrix()
      } else {
        camera.position.set(0, 1.6, 6)
        camera.lookAt(0, 1.2, 0)
      }
      const forward = new THREE.Vector3(0, 0, -1).applyQuaternion(camera.quaternion)
      controls.target.copy(camera.position).addScaledVector(forward, photoreal ? 0.1 : 8)
      controls.update()
    }
    resetView(props.cameraId)

    const sparkRenderer = spark && new spark.SparkRenderer({ ...(photoreal ? backdrop.splat_options : {}), renderer })
    if (sparkRenderer) scene.add(sparkRenderer)

    const resize = () => {
      const w = wrapEl.value?.clientWidth || 1, h = wrapEl.value?.clientHeight || 1
      renderer.setSize(w, h, false)
      camera.aspect = w / h
      camera.updateProjectionMatrix()
    }
    resize()
    resizeObs = new ResizeObserver(resize)
    resizeObs.observe(wrapEl.value)

    const loads: Promise<unknown>[] = []
    let glbOk = false, spzOk = false
    const loadGlb = () => new Promise<void>((resolve, reject) => {
      hasGlb.value = true
      detail.value = '正在下载 scene.glb…'
      new GLTFLoader().load(backdrop.scene_glb_url, gltf => {
        if (!disposed) scene.add(gltf.scene)
        glbOk = true
        progress.value = { ...progress.value, glb: 1 }
        resolve()
      }, ev => {
        if (ev.total) progress.value = { ...progress.value, glb: ev.loaded / ev.total }
      }, err => reject(err))
    })
    // The photoreal splat stands alone; the mesh is only its fallback, so skip that download.
    hasGlb.value = !photoreal
    if (photoreal) detail.value = '正在下载 scene.spz…'
    else if (backdrop.scene_glb_url) loads.push(loadGlb())
    let splat: import('@sparkjsdev/spark').SplatMesh | null = null
    if (backdrop.scene_spz_url && spark) {
      hasSpz.value = true
      splat = new spark.SplatMesh({ url: backdrop.scene_spz_url, fileType: spark.SplatFileType.SPZ })
      const transform = backdrop.splat_transform
      if (photoreal && transform?.length === 16) {
        splat.applyMatrix4(new THREE.Matrix4().fromArray(transform).transpose()) // row-major contract
      }
      scene.add(splat)
      const splatLoad = splat.initialized.then(() => { spzOk = true; progress.value = { ...progress.value, spz: 1 } })
      loads.push(photoreal && backdrop.scene_glb_url
        ? splatLoad.catch(async cause => {
            if (!disposed) {
              if (splat) scene.remove(splat)
              renderer.toneMapping = THREE.ACESFilmicToneMapping
              await loadGlb()
            }
            throw cause
          })
        : splatLoad)
    }

    const tick = () => {
      if (disposed) return
      controls.update()
      renderer.render(scene, camera)
      frame = requestAnimationFrame(tick)
    }
    frame = requestAnimationFrame(tick)

    cleanup = () => {
      cancelAnimationFrame(frame)
      resizeObs?.disconnect()
      controls.dispose()
      splat?.dispose?.()
      sparkRenderer?.dispose()
      scene.traverse(obj => {
        const mesh = obj as unknown as { geometry?: { dispose(): void }; material?: { dispose(): void } | { dispose(): void }[] }
        mesh.geometry?.dispose()
        const mats = Array.isArray(mesh.material) ? mesh.material : mesh.material ? [mesh.material] : []
        mats.forEach(m => m.dispose())
      })
      renderer.dispose()
      renderer.forceContextLoss()
    }

    const results = await Promise.allSettled(loads)
    if (disposed) return
    const failed = results.filter(r => r.status === 'rejected')
    if (!glbOk && !spzOk) throw (failed[0] as PromiseRejectedResult | undefined)?.reason || new Error('片场包加载失败')
    phase.value = 'ready'
    detail.value = reason ? reason + '，已切换到' + (spzOk ? '实景预览' : '普通模型') : failed.length ? '部分片场文件未能加载，已显示可用内容。' : ''
    emit('ready', { glb: glbOk, spz: spzOk })
  } catch (cause) {
    if (disposed) return
    phase.value = 'error'
    detail.value = cause instanceof Error ? cause.message : 'L0 端侧预览加载失败。'
  }
}

onBeforeUnmount(() => {
  disposed = true
  cleanup?.()
})

defineExpose({ resetView: backToMainCamera, selectView: (id: string) => resetView?.(id) })
</script>

<template>
  <div ref="wrapEl" class="l0-viewer">
    <canvas :key="Number(legacy)" :class="{ roaming }" ref="canvasEl" class="l0-canvas" :aria-label="roaming ? '模型漫游（拖动环顾，WASD 行走，左右方括号切换机位）' : 'L0 端侧漫游三维视图（拖动旋转、右键平移、滚轮缩放）'" />
    <div v-if="phase !== 'ready'" class="l0-status" role="status">
      <strong>{{ phase === 'error' ? 'L0 预览不可用' : '正在载入 L0 端侧漫游' }}</strong>
      <span>{{ detail }}</span>
      <span v-if="phase === 'loading'"><template v-if="hasGlb">scene.glb {{ pct(progress.glb) }}%</template><template v-if="hasGlb && hasSpz"> · scene.spz {{ pct(progress.spz) }}%</template></span>
    </div>
    <div v-else-if="detail" class="l0-status l0-status-soft" role="status">{{ detail }}</div>
    <div v-if="phase === 'ready' && exterior" class="l0-sky" role="group" aria-label="窗外画质">
      <span aria-live="polite">{{ exterior.level === '无外景' ? '无外景' : exterior.level === '加载中' ? '外景加载中' : '窗外' }}</span>
      <button v-for="level in (['4K', '8K'] as const)" :key="level" type="button"
        :disabled="exterior.level === '加载中' || (level === '8K' && !exterior.high)"
        :aria-pressed="level === exterior.level" @click="exterior.select(level)">{{ level }}</button>
    </div>
    <button v-if="phase === 'ready'" type="button" class="l0-reset" @click="backToMainCamera">回到主机位</button>
  </div>
</template>

<style scoped>
.l0-viewer { position: absolute; inset: 0; }
.l0-canvas { width: 100%; height: 100%; display: block; touch-action: none; }
.roaming { object-fit: contain; }
.l0-status { position: absolute; left: 50%; top: 50%; transform: translate(-50%, -50%); display: flex; flex-direction: column; gap: 6px; align-items: center; padding: 14px 18px; border-radius: 8px; background: rgba(8, 12, 10, 0.82); font-size: 13px; text-align: center; max-width: 80%; }
.l0-status-soft { top: auto; bottom: 48px; transform: translateX(-50%); }
.l0-sky { position: absolute; right: 12px; top: 12px; z-index: 5; display: flex; align-items: center; gap: 4px; padding: 3px 4px 3px 10px; background: #101814d9; color: white; border-radius: 7px; font-size: 12px; }
.l0-sky button { padding: 5px 8px; border-radius: 4px; color: inherit; background: transparent; border: none; cursor: pointer; }
.l0-sky button[aria-pressed=true] { color: #11231b; background: #bef0d7; }
.l0-sky button:disabled { opacity: .55; cursor: default; }
.l0-sky + .l0-reset { bottom: 66px; }
.l0-reset { position: absolute; right: 12px; bottom: 12px; padding: 6px 12px; border-radius: 6px; border: 1px solid rgba(255, 255, 255, 0.3); background: rgba(10, 14, 12, 0.78); color: inherit; cursor: pointer; font-size: 12px; }
</style>
