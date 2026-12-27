type Vec = [number, number, number]
type Box = [Vec, Vec]
type Pair = [number, number]
export interface Manifest {
  schema_version: string
  model: { path: string; sha256: string }
  lightmap: {
    size: Pair
    files: string[]
    rows_per_file: number
    tex_coord: number
    format: string
    encoding: string
  }
  probes: { path: string; center: Vec; box: Box; size: number; format: string; filter?: string }[]
  reflection: {
    inner_box: Box
    fade_z: Pair
    fade_x: Pair
    exit_x: Pair
    blend_x: Pair
    glass: string
    opacity: number
    backing: string
    tint: Vec
  }
  mirrors: { center: Vec; normal: Vec; size: Pair }[]
  detail_uv?: { path: string; vertices: number; material: string; borders: number[][] }
  color: { lut: string; background: string; exposure_ev: number }
  views: { id: string; label: string; position: Vec; target: Vec; fov_y: number }[]
  collision?: string
  exterior?: {
    center: Vec
    low: string
    high: string
    windows: [number, number][] // glTF mesh and primitive indices
    opacity: number
  }
}
export type Entry = { path: string; role: string; size: number; sha256: string; url: string }
type RoamPackage = { files: Entry[]; cameraIds: string[] }
export type RoamSource = () => Promise<RoamPackage & { exteriorURL?: (path: string) => Promise<string> }>
export type Quality = '4K' | '8K'
export interface ExteriorControl {
  level: Quality | '无外景' | '加载中'
  high: boolean
  select: (level: Quality) => void
}

export function preferredQuality(limit: number, memoryGiB?: number): Quality {
  return limit >= 8192 && (memoryGiB ?? 0) >= 8 ? '8K' : '4K'
}

export function walkStep(keys: ReadonlySet<string>, rotation: { y: number }, dt: number) {
  const x = +keys.has('KeyD') - +keys.has('KeyA')
  const z = +keys.has('KeyS') - +keys.has('KeyW')
  const scale = dt / Math.max(1, Math.hypot(x, z))
  const sin = Math.sin(rotation.y), cos = Math.cos(rotation.y)
  return { x: (x * cos + z * sin) * scale, z: (z * cos - x * sin) * scale }
}

export function viewIndex(views: Manifest['views'], id?: string) {
  return Math.max(0, views.findIndex(view => view.id === id))
}
const MiB = 1024 * 1024
function check(ok: unknown, msg = '漫游文件格式有误'): asserts ok {
  if (!ok) throw Error(msg)
}
const number = (x: number, max = 10000) => Number.isFinite(x) && Math.abs(x) <= max
const int = (x: number, max: number) => Number.isInteger(x) && x > 0 && x <= max
const vec = (v: number[], n = 3) => Array.isArray(v) && v.length === n && v.every((x) => number(x))
const box = (v: Box) =>
  Array.isArray(v) && v.length === 2 && v.every((x) => vec(x)) && v[0].every((x, i) => x < v[1][i])
const label = (x: string) => typeof x === 'string' && /^[\p{L}\p{N} ·_.()-]{1,96}$/u.test(x)
function fields(value: object, allowed: string) {
  const keys = allowed.split(' ')
  check(
    value &&
      typeof value === 'object' &&
      !Array.isArray(value) &&
      Object.keys(value).every((k) => keys.includes(k)),
  )
}
export function validate(m: Manifest, limit: number, cameraIds?: readonly string[]) {
  check(m.schema_version === '1.0', '暂不支持这个漫游版本')
  const { lightmap: l, probes, mirrors, views, reflection: f, detail_uv: d, color: c } = m
  fields(m, 'schema_version model lightmap probes mirrors detail_uv color views collision reflection exterior')
  fields(m.model, 'path sha256')
  fields(l, 'size files rows_per_file tex_coord format encoding')
  fields(c, 'lut background exposure_ev')
  fields(f, 'inner_box fade_z fade_x exit_x blend_x glass opacity backing tint')
  if (d !== undefined) fields(d, 'path vertices material borders')
  check(m.model.path === '../scene.glb' && /^[a-f0-9]{64}$/.test(m.model.sha256))
  check(l.tex_coord === 1 && l.format === 'rgb16f-le' && l.encoding === 'zlib-row-rgb-v1')
  check(vec(l.size, 2) && l.size.every((x) => int(x, 8192)) && int(l.rows_per_file, l.size[1]))
  check(Math.max(...l.size, 2304) <= limit ||
    (m.exterior && limit >= 4096 && l.size.every(n => n % 2 === 0)), '显卡支持的贴图尺寸太小')
  check(
    Array.isArray(l.files) &&
      l.files.length <= 32 &&
      l.files.length === Math.ceil(l.size[1] / l.rows_per_file),
  )
  check(
    Array.isArray(probes) &&
      probes.length === 2 &&
      probes.every((p) => p.size === 256 && p.format === 'rgba16f-le-zlib' && vec(p.center) && box(p.box)),
  )
  check(box(f.inner_box) && [f.fade_z, f.fade_x, f.exit_x, f.blend_x].every((v) => vec(v, 2) && v[0] < v[1]))
  check(
    label(f.glass) &&
      label(f.backing) &&
      vec(f.tint) &&
      f.tint.every((x) => x >= 0 && x <= 1) &&
      number(f.opacity, 1) &&
      f.opacity >= 0,
  )
  check(
    Array.isArray(mirrors) &&
      mirrors.length <= 7 &&
      mirrors.every(
        (t) =>
          vec(t.center) &&
          vec(t.normal) &&
          Math.abs(Math.hypot(...t.normal) - 1) < 0.001 &&
          vec(t.size, 2) &&
          t.size.every((x) => x > 0 && x <= 100),
      ),
  )
  if (d !== undefined)
    check(
      int(d.vertices, 1000000) &&
        label(d.material) &&
        Array.isArray(d.borders) &&
        d.borders.length === 2 &&
        d.borders.every((v) => vec(v, 4) && v.every((x, i) => !i || x > v[i - 1])),
    )
  check(number(c.exposure_ev, 16) && /^#[0-9a-f]{6}$/i.test(c.background))
  check(
    Array.isArray(views) &&
      int(views.length, 32) &&
      views.every(
        (v) =>
          label(v.id) &&
          label(v.label) &&
          /\p{Script=Han}/u.test(v.label) &&
          vec(v.position) &&
          vec(v.target) &&
          number(v.fov_y, 150) &&
          v.fov_y >= 5,
      ) &&
      new Set(views.map((v) => v.id)).size === views.length,
  )
  if (cameraIds) {
    check(views.length === cameraIds.length && views.every((v, i) => v.id === cameraIds[i]), '漫游机位与场景不一致')
  }
  for (const p of probes) {
    fields(p, 'path center box size format filter')
    check(p.filter === undefined || p.filter === 'PMREM')
  }
  for (const t of mirrors) fields(t, 'center normal size')
  for (const v of views) fields(v, 'id label position target fov_y')
  const names = [...l.files, ...probes.map((p) => p.path), ...(d ? [d.path] : [])]
  check(
    names.every((n) => typeof n === 'string' && /^[\w-]{1,80}\.z$/.test(n)) &&
      typeof c.lut === 'string' &&
      /^[\w-]{1,80}\.png$/.test(c.lut),
  )
  if (m.collision !== undefined) check(m.collision === 'collision.json' || m.collision === '../collision.json')
  if (m.exterior !== undefined) {
    const e = m.exterior
    fields(e, 'center low high windows opacity')
    check(vec(e.center) && number(e.opacity, 1) && e.opacity >= 0 && e.opacity <= f.opacity)
    check([e.low, e.high].every(n => typeof n === 'string' && /^[\w-]{1,80}\.jpg$/.test(n)))
    check(e.low.toLowerCase() !== e.high.toLowerCase())
    check(Array.isArray(e.windows) && int(e.windows.length, 4096) &&
      e.windows.every(pair => vec(pair, 2) && pair.every(i => Number.isInteger(i) && i >= 0)) &&
      new Set(e.windows.map(pair => pair.join(':'))).size === e.windows.length)
  }
  check(new Set(names.map((n) => n.toLowerCase())).size === names.length)
}
export function entries(files: Entry[]) {
  check(
    int(files.length, 32) &&
      files.every(
        (f) =>
          typeof f.path === 'string' &&
          /^[a-z0-9_.-]+(?:\/[a-z0-9_.-]+)*$/i.test(f.path) &&
          !f.path.split('/').some((part) => part === '.' || part === '..') &&
          int(f.size, f.path === 'scene.glb' ? 48 * MiB : 160 * MiB) &&
          /^[a-f0-9]{64}$/.test(f.sha256),
      ),
  )
  check(
    files.reduce((s, f) => s + f.size, 0) <= 160 * MiB &&
      new Set(files.map((f) => f.path.toLowerCase())).size === files.length,
  )
  return (path: string, role: string) => {
    const e = files.find((x) => x.path === path && x.role === role)
    check(e?.url, '缺少漫游文件')
    return e
  }
}
export async function bounded(stream: ReadableStream<Uint8Array>, length: number) {
  const reader = stream.getReader(),
    result = new Uint8Array(length)
  let at = 0
  try {
    while (true) {
      const { value, done } = await reader.read()
      if (done) break
      check(at + value.length <= length, '文件解码超出限制')
      result.set(value, at)
      at += value.length
    }
    check(at === length, '文件不完整')
    return result
  } finally {
    void reader.cancel().catch(() => {})
  }
}
// Bound image allocation before handing untrusted compressed bytes to the browser.
export function checkPanorama(bytes: Uint8Array, width: number) {
  const data = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength)
  check(bytes.length >= 4 && data.getUint16(0) === 0xffd8)
  let i = 2
  while (i + 4 <= bytes.length && bytes[i] === 0xff) {
    const marker = bytes[i + 1]
    const length = data.getUint16(i + 2)
    check(length >= 2 && i + length + 2 <= bytes.length)
    if (marker === 0xc0 || marker === 0xc2) {
      check(length >= 8 && data.getUint16(i + 5) === width / 2 && data.getUint16(i + 7) === width)
      return
    }
    if (marker === 0xda) break
    i += length + 2
  }
  throw Error('外景图片无效')
}

export async function verifiedBytes(e: Entry, signal: AbortSignal) {
  const res = await fetch(e.url, { signal, credentials: 'same-origin', redirect: 'error' })
  check(res.ok && res.body, '漫游文件下载失败')
  const data = await bounded(res.body, e.size)
  const hash = await crypto.subtle.digest('SHA-256', data)
  check(
    Array.from(new Uint8Array(hash), (n) => n.toString(16).padStart(2, '0')).join('') === e.sha256,
    '漫游文件校验失败',
  )
  return data
}
type Collider = [string, Vec, Vec]
export async function decode(
  { files, cameraIds }: RoamPackage,
  limit: number,
  signal: AbortSignal,
  report: (s: string) => void,
) {
  const get = entries(files)
  let count = 0
  async function download(e: Entry, max = 48 * MiB) {
    check(e.size <= max)
    const data = await verifiedBytes(e, signal)
    report('已核对 ' + ++count + ' 个漫游文件')
    return data
  }
  const json = async (e: Entry, max: number) => JSON.parse(new TextDecoder().decode(await download(e, max)))
  const m: Manifest = await json(get('roam/roam.json', 'mesh_roam'), MiB)
  validate(m, limit, cameraIds)
  // Validate the complete dependency list before allocating the lightmap.
  const model = get('scene.glb', 'model')
  check(model.sha256 === m.model.sha256, '模型和漫游版本不一致')
  const asset = (name: string) => get('roam/' + name, 'mesh_roam_data')
  for (const name of [...m.lightmap.files, m.color.lut, ...m.probes.map((p) => p.path)]) asset(name)
  if (m.detail_uv) asset(m.detail_uv.path)
  async function inflate(name: string, n: number) {
    const data = await download(asset(name))
    return bounded(new Blob([data]).stream().pipeThrough(new DecompressionStream('deflate')), n)
  }
  const l = m.lightmap,
    [width, height] = l.size
  // On 4K-only devices retain every second texel without allocating an 8K GPU texture.
  const step = Math.max(width, height) > limit ? 2 : 1
  async function lighting() {
    // zlib-row-rgb-v1: inflate little-endian uint16 triples (a,b,c), top row first.
    // Reset RGB each row, add (a+b,b,c+b) modulo 65536 and reinterpret as half floats.
    const rgba = new Uint16Array(width * height * 4 / (step * step))
    // Keep at most two strips in flight. Each strip writes its own output rows.
    async function strip(k: number) {
      const name = l.files[k]
      let row = k * l.rows_per_file
      const rows = Math.min(l.rows_per_file, height - k * l.rows_per_file)
      const d = new Uint16Array((await inflate(name, rows * width * 6)).buffer)
      for (let i = 0; i < d.length;) {
        signal.throwIfAborted()
        let r = 0,
          g = 0,
          b = 0
        let j = Math.floor(row / step) * (width / step) * 4
        for (let x = 0; x < width; x++, i += 3) {
          const green = d[i + 1]
          r += d[i] + green
          g += green
          b += d[i + 2] + green
          if (row % step || x % step) continue
          rgba[j++] = r
          rgba[j++] = g
          rgba[j++] = b
          rgba[j++] = 15360
        }
        row++
        if (typeof document !== 'undefined' && row % 128 === 0)
          await new Promise((resolve) => setTimeout(resolve, 0))
      }
    }
    for (let k = 0; k < l.files.length; k += 2) {
      await Promise.all([strip(k), k + 1 < l.files.length ? strip(k + 1) : undefined])
    }
    return rgba
  }
  let walls: Collider[] = [],
    radius = 0
  if (m.collision) {
    const c = await json(m.collision === '../collision.json' ? get('collision.json', 'collision') : asset(m.collision), 4 * MiB)
    check(
      Array.isArray(c.static) &&
        Array.isArray(c.doors_ready) &&
        number(c.half_width, 2) &&
        c.half_width > 0 &&
        number(c.height, 5) &&
        c.height > 0,
    )
    walls = c.static.concat(c.doors_ready)
    radius = c.half_width
    check(
      walls.length <= 20000 &&
        walls.every((v) => Array.isArray(v) && vec(v[1]) && vec(v[2]) && v[1].every((x, i) => x <= v[2][i])),
    )
    walls = walls.filter(([, lo, hi]) => hi[1] > 0.001 && lo[1] < c.height)
  }
  const [glb, lut, probes, detail, rgba] = await Promise.all([
    download(model),
    download(asset(m.color.lut), MiB),
    Promise.all(m.probes.map((p) => inflate(p.path, 6 * p.size * p.size * 8))),
    m.detail_uv ? inflate(m.detail_uv.path, m.detail_uv.vertices * 32) : undefined,
    lighting(),
  ])
  const png = new DataView(lut.buffer)
  check(png.getUint32(16) === 2304 && png.getUint32(20) === 48)
  return { m, glb, lut, probes, detail, rgba, walls, radius, step }
}
export type Decoded = Awaited<ReturnType<typeof decode>>
export async function loadRoam(
  source: RoamPackage,
  limit: number,
  signal: AbortSignal,
  report: (s: string) => void,
): Promise<Decoded> {
  signal.throwIfAborted()
  // The host serves dashboard files with a sandbox CSP that also governs a worker loaded by URL and
  // blocks its downloads. An inlined blob worker inherits the page policy, and needs absolute URLs.
  source = { ...source, files: source.files.map((f) => ({ ...f, url: f.url && new URL(f.url, location.href).href })) }
  let worker: Worker | undefined
  try {
    const { default: RoamWorker } = await import('./mesh-roam.worker?worker&inline')
    signal.throwIfAborted()
    worker = new RoamWorker()
  } catch {
    signal.throwIfAborted()
    return decode(source, limit, signal, report)
  }
  const job = worker
  let stopped = false
  const stop = () => {
    if (!stopped) job.terminate()
    stopped = true
  }
  try {
    return await new Promise<Decoded>((resolve, reject) => {
      signal.addEventListener(
        'abort',
        () => {
          stop()
          reject(signal.reason)
        },
        { once: true },
      )
      const onPage = () => {
        if (stopped) return
        stop()
        decode(source, limit, signal, report).then(resolve, reject)
      }
      job.onerror = (e) => {
        e.preventDefault()
        onPage()
      }
      job.onmessage = ({ data }) => {
        if (data.progress) report(data.progress)
        // Our own checks speak Chinese; anything else is a worker environment problem worth a retry here.
        else if (data.error) /\p{Script=Han}/u.test(data.error) ? reject(Error(data.error)) : onPage()
        else resolve(data.result)
      }
      job.postMessage({ source, limit })
    })
  } finally {
    stop()
  }
}
