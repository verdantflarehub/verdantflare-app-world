import { Reflector } from 'three/examples/jsm/objects/Reflector.js'
import * as T from 'three'
import { GLTFLoader } from 'three/examples/jsm/loaders/GLTFLoader.js'

import { checkPanorama, loadRoam, preferredQuality, verifiedBytes, viewIndex, walkStep,
  type ExteriorControl, type Quality, type RoamSource } from './mesh-roam'

export async function startRoam(
  canvas: HTMLCanvasElement,
  source: RoamSource,
  signal: AbortSignal,
  report: (text: string) => void,
  fail: (cause: unknown) => void,
  onView: (id: string, label: string) => void,
  onExterior?: (state: ExteriorControl) => void,
) {
  const r = new T.WebGLRenderer({ canvas, antialias: true, powerPreference: 'high-performance' })
  const resources = new Set<{ dispose(): void }>()
  function own<A extends { dispose(): void }>(resource: A) {
    resources.add(resource)
    return resource
  }
  let frame = 0
  signal.addEventListener(
    'abort',
    () => {
      cancelAnimationFrame(frame)
      for (const item of resources) item.dispose()
      resources.clear()
      r.dispose()
      r.forceContextLoss()
    },
    { once: true },
  )
  canvas.addEventListener('webglcontextlost', () => fail(Error('显卡连接已中断')), { signal })
  r.setSize(1280, 720, false)
  const gl = r.getContext()
  let shaderFailed = false
  r.debug.onShaderError = () => {
    shaderFailed = true
  }
  if (!gl.getExtension('EXT_color_buffer_float')) throw Error('显卡不支持高精度光照')
  const { exteriorURL, ...pkg } = await source()
  const {
    m: manifest, step: lightStep,
    rgba,
    glb,
    lut: png,
    probes,
    detail,
    walls,
    radius,
  } = await loadRoam(pkg, r.capabilities.maxTextureSize, signal, report)
  signal.throwIfAborted()
  report('正在绘制房间…')
  const {
    views,
    reflection: f,
    detail_uv: profile,
    lightmap: {
      size: [width, height],
    },
  } = manifest
  const cam = new T.PerspectiveCamera(views[0].fov_y, 16 / 9, 0.035, 60),
    scene = new T.Scene()
  scene.background = new T.Color(manifest.color.background)
  const manager = new T.LoadingManager()
  manager.setURLModifier((url) => {
    if (!url.startsWith('blob:')) throw Error('模型中存在外部资源')
    return url
  })
  const url = URL.createObjectURL(new Blob([png], { type: 'image/png' }))
  const [g, lut] = await Promise.all([
    new GLTFLoader(manager).parseAsync(glb.buffer, ''),
    new T.TextureLoader().loadAsync(url).finally(() => URL.revokeObjectURL(url)),
  ])
  signal.throwIfAborted()
  own(lut)
  const lm = own(new T.DataTexture(rgba, width / lightStep, height / lightStep, T.RGBAFormat, T.HalfFloatType))
  lm.minFilter = lm.magFilter = T.LinearFilter
  // On context loss the viewer falls back, so static buffers never need re-upload.
  lm.onUpdate = () => { lm.image.data = null }
  lm.needsUpdate = true
  lut.minFilter = lut.magFilter = T.LinearFilter
  lut.generateMipmaps = false
  lut.needsUpdate = true
  const pm = new T.PMREMGenerator(r)
  const [probe, probeB] = probes.map((data, i) => {
    const size = manifest.probes[i].size,
      stride = size * size * 4,
      words = new Uint16Array(data.buffer)
    const tex = new T.CubeTexture(
      Array.from(
        { length: 6 },
        (_, j) =>
          new T.DataTexture(
            words.subarray(j * stride, (j + 1) * stride),
            size,
            size,
            T.RGBAFormat,
            T.HalfFloatType,
          ),
      ),
    )
    tex.type = T.HalfFloatType
    tex.needsUpdate = true
    try {
      return { value: own(pm.fromCubemap(tex)).texture }
    } finally {
      tex.dispose()
      tex.images = []
    }
  })
  pm.dispose()
  const doorData = new Float32Array(detail?.buffer ?? new ArrayBuffer(0))
  const [left, right] = manifest.probes
  const params = {
    centerA: left.center,
    centerB: right.center,
    loA: left.box[0],
    hiA: left.box[1],
    loB: right.box[0],
    hiB: right.box[1],
    innerLo: f.inner_box[0],
    innerHi: f.inner_box[1],
    fadeX: f.fade_x,
    fadeZ: f.fade_z,
    exitX: f.exit_x,
    blendX: f.blend_x,
    borderA: profile?.borders[0] ?? [0, 0, 0, 0],
    borderB: profile?.borders[1] ?? [0, 0, 0, 0],
    exposure: 2 ** manifest.color.exposure_ev,
  }
  const uniforms = Object.fromEntries(Object.entries(params).map(([key, value]) => [key, { value }]))
  const panes: T.IUniform<number>[] = []
  const windows = new Set(manifest.exterior?.windows.map(pair => pair.join(':')))
  scene.add(g.scene)
  g.scene.traverse((o) => {
    if (!(o instanceof T.Mesh)) return
    const m = o.material as T.MeshStandardMaterial,
      geo = o.geometry.index ? o.geometry.toNonIndexed() : o.geometry
    geo.setAttribute('lightuv', geo.attributes.uv1)
    o.geometry = geo
    own(geo)
    own(m)
    if (m.map) own(m.map)
    if (!geo.attributes.uv1) throw Error('模型缺少光照坐标')
    if (m.name === f.backing) {
      o.material = new T.MeshBasicMaterial({ color: new T.Color(...f.tint), side: T.DoubleSide })
      o.userData.backing = true
      return
    }
    if (m.name === profile?.material) {
      const stride = new T.InterleavedBuffer(doorData, 8)
      if (doorData.length !== geo.attributes.position.count * 8) throw Error('细节坐标与模型不匹配')
      geo.setAttribute('profile', new T.InterleavedBufferAttribute(stride, 4, 0))
      geo.setAttribute('planeN', new T.InterleavedBufferAttribute(stride, 4, 4))
    } else {
      const empty = new T.BufferAttribute(new Float32Array(geo.attributes.position.count * 4), 4)
      geo.setAttribute('profile', empty)
      geo.setAttribute('planeN', empty)
    }
    // The mirror mask shares these buffers. Cache bounds before dropping CPU arrays.
    if (!geo.boundingSphere) geo.computeBoundingSphere()
    for (const attr of Object.values(geo.attributes) as (T.BufferAttribute | T.InterleavedBufferAttribute)[]) {
      const buffer = attr instanceof T.InterleavedBufferAttribute ? attr.data : attr
      buffer.onUpload(() => { buffer.array = buffer.array.slice(0, 0) })
    }
    if (m.map) m.map.anisotropy = 8
    o.material = new T.ShaderMaterial({
      side: T.DoubleSide,
      transparent: m.transparent || m.name === f.glass,
      depthWrite: m.name !== f.glass,
      uniforms: {
        lm: { value: lm },
        lut: { value: lut },
        base: { value: m.color },
        img: { value: m.map },
        useMap: { value: !!m.map },
        metal: { value: m.metalness },
        rough: { value: m.roughness },
        em: { value: m.emissive.clone().multiplyScalar(m.emissiveIntensity) },
        alpha: { value: m.name === f.glass ? f.opacity : m.opacity },
        probe,
        probeB,
        ...uniforms,
      },
      // Centroid keeps antialiased edge samples inside their lightmap chart; otherwise edges show dark dots.
      vertexShader: `attribute vec2 lightuv;attribute vec4 profile,planeN;varying vec4 rail,pn;varying vec2 vUv;centroid varying vec2 b;varying vec3 N,P;void main(){rail=profile;pn=planeN;vUv=uv;b=lightuv;N=mat3(modelMatrix)*normal;P=(modelMatrix*vec4(position,1.)).xyz;gl_Position=projectionMatrix*viewMatrix*vec4(P,1.);}`,
      fragmentShader: `varying vec4 rail,pn;uniform sampler2D img,lm,lut;uniform samplerCube probe,probeB;
 vec4 textureCubeUV(samplerCube t,vec3 d,float a){return textureLod(t,vec3(-d.x,d.yz),5.*a*(2.-a));}
 uniform vec3 base,em;uniform float metal,rough,alpha;uniform bool useMap;uniform vec3 centerA,centerB,loA,hiA,loB,hiB,innerLo,innerHi;uniform vec2 fadeX,fadeZ,exitX,blendX;uniform vec4 borderA,borderB;uniform float exposure;varying vec2 vUv;centroid varying vec2 b;varying vec3 N,P;
 vec3 corrected(vec3 d,vec3 p,vec3 origin,vec3 outerLo,vec3 outerHi){
 float k=smoothstep(fadeZ.x,fadeZ.y,p.z)*smoothstep(fadeX.x,fadeX.y,p.x)*(1.-smoothstep(exitX.x,exitX.y,p.x));
 vec3 lo=mix(outerLo,innerLo,k);
 vec3 hi=mix(outerHi,innerHi,k);
 vec3 t=(mix(lo,hi,step(vec3(0.),d))-p)/(d+vec3(.000001));
 return normalize(p+d*max(.0,min(t.x,min(t.y,t.z)))-origin);}
 vec3 agx(vec3 c){vec3 p=clamp((log2(max(c,vec3(.000061035)) )+14.)/20.,0.,1.)*47.;float y=floor(p.y);vec2 a=(p.xz+.5)/48.;return mix(texture2D(lut,vec2((a.x+y)/48.,a.y)).rgb,texture2D(lut,vec2((a.x+min(47.,y+1.))/48.,a.y)).rgb,fract(p.y));}
 void main(){vec3 al=base;if(useMap)al*=texture2D(img,vUv).rgb;
 vec3 l=b.x<0.?vec3(.65):texture2D(lm,b).rgb;
 vec3 normal=N;
 if(pn.w>.5){
  vec4 borders=pn.w>1.5?borderB:borderA;
  float inside=min(rail.w-abs(rail.z),max(min(P.y-borders.x,borders.y-P.y),min(P.y-borders.z,borders.w-P.y)));
  float pixel=max(.0003,fwidth(inside));
  float seam=(1.-smoothstep(.0,.003+pixel,abs(inside)))*min(1.,.004/pixel);
  vec3 leaf=texture2D(lm,rail.xy).rgb;
  l=mix(leaf,l,.14)*(1.-.24*seam);
  normal=mix(pn.xyz,N,.18);
 }
 vec3 col=al*l*(1.-metal)+em;
 {vec3 n=normalize(normal)*(gl_FrontFacing?1.:-1.);vec3 v=normalize(cameraPosition-P);vec3 d=normalize(mix(reflect(-v,n),n,pow(rough,4.)));
 float a=clamp(rough,.0525,1.);
 vec3 env=mix(textureCubeUV(probe,corrected(d,P,centerA,loA,hiA),a).rgb,textureCubeUV(probeB,corrected(d,P,centerB,loB,hiB),a).rgb,smoothstep(blendX.x,blendX.y,P.x));
 float ndv=clamp(dot(v,n),0.,1.);
 vec3 f=mix(vec3(.04),al,metal);
 vec4 t=a*vec4(-1.,-.0275,-.572,.022)+vec4(1.,.0425,1.04,-.04);
 float w=min(t.x*t.x,exp2(-9.28*ndv))*t.x+t.y;
 vec2 ab=vec2(-1.04,1.04)*w+t.zw;
 vec3 spec=f*ab.x+ab.y;
 vec3 irradiance=mix(textureCubeUV(probe,n,1.).rgb,textureCubeUV(probeB,n,1.).rgb,smoothstep(blendX.x,blendX.y,P.x));
 float ao=clamp(l.g/max(max(irradiance.g,env.g)+irradiance.g,.0001),0.,1.);
 float visibility=clamp(pow(ndv+ao,exp2(-16.*a-1.))-1.+ao,0.,1.);
 env*=visibility;
 col=(1.-spec)*al*l*(1.-metal)+env*spec+em;
 col=agx(col*exposure);}
 gl_FragColor=vec4(col,alpha);}`,
    })
    const ref = g.parser.associations.get(o) as { meshes?: number; primitives?: number } | undefined
    if (m.name === f.glass && ref && windows.has(ref.meshes + ':' + ref.primitives)) {
      panes.push(o.material.uniforms.alpha)
    }
  })
  type Mirror = Reflector & { mask: T.Mesh; facing: T.Vector3 }
  const mirrors: Mirror[] = []

  const maskScene = new T.Scene(),
    solid = new T.MeshBasicMaterial({ color: 0, side: T.DoubleSide })
  const maskTarget = new T.WebGLRenderTarget(1280, 720, {
    minFilter: T.NearestFilter,
    magFilter: T.NearestFilter,
  })
  const pixels = new Uint8Array(1280 * 720 * 4),
    ids = new Uint8Array(256)
  g.scene.updateMatrixWorld(true)
  g.scene.traverse((o) => {
    if (o instanceof T.Mesh && !o.userData.backing && !o.material.transparent) {
      const blocker = new T.Mesh(o.geometry, solid)
      blocker.matrixAutoUpdate = false
      blocker.matrix.copy(o.matrixWorld)
      maskScene.add(blocker)
    }
  })
  const frustum = new T.Frustum(),
    pv = new T.Matrix4(),
    lastView = new T.Matrix4()
  const checkMirrors = () => {
    cam.updateMatrixWorld()
    pv.multiplyMatrices(cam.projectionMatrix, cam.matrixWorldInverse)
    if (!lastView.equals(pv)) {
      lastView.copy(pv)
      frustum.setFromProjectionMatrix(pv)
      ids.fill(0)
      let any = false
      for (const obj of mirrors) {
        obj.updateMatrixWorld()
        obj.mask.visible =
          cam.position.clone().sub(obj.position).dot(obj.facing) > 0 && frustum.intersectsObject(obj)
        any = any || obj.mask.visible
      }
      if (any) {
        const old = r.getRenderTarget()
        r.setRenderTarget(maskTarget)
        r.render(maskScene, cam)
        r.readRenderTargetPixels(maskTarget, 0, 0, 1280, 720, pixels)
        r.setRenderTarget(old)
        for (let j = 0; j < pixels.length; j += 4) ids[pixels[j]] = 1
      }
    }
    for (const [i, obj] of mirrors.entries()) {
      obj.visible = !!ids[32 * (i + 1)]
    }
  }
  for (const spec of manifest.mirrors) {
    const obj = new Reflector(new T.PlaneGeometry(...spec.size), {
      textureWidth: 1280,
      textureHeight: 720,
      multisample: 2,
      clipBias: 0.0001,
    }) as Mirror
    own(obj)
    const material = obj.material as T.ShaderMaterial
    material.fragmentShader = material.fragmentShader.replace('blendOverlay( base.rgb, color )', 'base.rgb')
    obj.position.set(...spec.center)
    obj.facing = new T.Vector3(...spec.normal)
    obj.quaternion.setFromUnitVectors(new T.Vector3(0, 0, 1), obj.facing)
    const render = obj.onBeforeRender
    obj.onBeforeRender = function (...args) {
      if (args[2] !== cam) return
      for (const m of mirrors) m.visible = false
      try {
        render.apply(this, args)
      } finally {
        checkMirrors()
      }
    }
    obj.mask = new T.Mesh(
      obj.geometry,
      new T.MeshBasicMaterial({ color: new T.Color((32 * (mirrors.length + 1)) / 255, 0, 0) }),
    )
    obj.mask.position.copy(obj.position)
    obj.mask.rotation.copy(obj.rotation)
    maskScene.add(obj.mask)
    mirrors.push(obj)
    scene.add(obj)
  }
  const target = new T.WebGLRenderTarget(2560, 1440, { samples: 4, type: T.HalfFloatType })
  const resolve = new T.Scene(),
    flat = new T.OrthographicCamera(-1, 1, 1, -1, 0, 1)
  resolve.add(
    new T.Mesh(
      new T.PlaneGeometry(2, 2),
      new T.ShaderMaterial({
        uniforms: { src: { value: target.texture } },
        vertexShader: 'varying vec2 st;void main(){st=uv;gl_Position=vec4(position.xy,0.,1.);}',
        fragmentShader:
          'uniform sampler2D src;varying vec2 st;void main(){vec2 s=vec2(1.05)/vec2(2560.,1440.);float noise=fract(52.982*fract(dot(gl_FragCoord.xy,vec2(.06711,.005837))))-.5;gl_FragColor=vec4(vec3(noise/255.),0.)+.25*(texture2D(src,st+s)+texture2D(src,st-s)+texture2D(src,st+vec2(s.x,-s.y))+texture2D(src,st+vec2(-s.x,s.y)));}',
      }),
    ),
  )
  function draw() {
    checkMirrors()
    r.setRenderTarget(target)
    r.render(scene, cam)
    r.setRenderTarget(null)
    r.render(resolve, flat)
  }
  own(maskTarget)
  own(target)
  for (const root of [scene, maskScene, resolve])
    root.traverse((obj) => {
      if (obj instanceof T.Mesh) {
        own(obj.geometry)
        if (!(obj instanceof Reflector)) own(obj.material)
      }
    })
  let current = 0
  function select(i: number) {
    current = i
    const view = views[i]
    onView(view.id, view.label)
    cam.rotation.order = 'YXZ'
    cam.position.set(...view.position)
    cam.lookAt(...view.target)
    cam.fov = view.fov_y
    cam.updateProjectionMatrix()
  }
  const keys = new Set<string>()
  window.addEventListener(
    'keydown',
    (e) => {
      if (
        e.ctrlKey ||
        e.metaKey ||
        e.altKey ||
        e.target instanceof HTMLInputElement ||
        e.target instanceof HTMLTextAreaElement
      )
        return
      if (e.code === 'BracketRight') select((current + 1) % views.length)
      if (e.code === 'BracketLeft') select((current + views.length - 1) % views.length)
      if (/^[1-8]$/.test(e.key) && +e.key <= views.length) select(+e.key - 1)
      keys.add(e.code)
    },
    { signal },
  )
  window.addEventListener('keyup', (e) => keys.delete(e.code), { signal })
  window.addEventListener('blur', () => keys.clear(), { signal })
  canvas.addEventListener('pointerdown', (e) => canvas.setPointerCapture(e.pointerId), { signal })
  canvas.addEventListener(
    'pointermove',
    (e) => {
      if (e.buttons) {
        cam.rotation.y -= e.movementX * 0.003
        cam.rotation.x = T.MathUtils.clamp(cam.rotation.x - e.movementY * 0.003, -1.45, 1.45)
      }
    },
    { signal },
  )
  let last = performance.now()
  function loop(t: number) {
    try {
      const dt = Math.min(0.05, (t - last) / 1000)
      last = t
      const step = walkStep(keys, cam.rotation, dt)
      const pos = cam.position
      for (const axis of ['x', 'z'] as const) {
        if (!step[axis]) continue
        const before = pos[axis]
        pos[axis] += step[axis]
        if (
          walls.some(
            ([, lo, hi]) =>
              pos.x > lo[0] - radius &&
              pos.x < hi[0] + radius &&
              pos.z > lo[2] - radius &&
              pos.z < hi[2] + radius,
          )
        )
          pos[axis] = before
      }
      draw()
      if (shaderFailed || gl.isContextLost() || gl.getError() !== gl.NO_ERROR)
        throw Error('显卡无法绘制漫游画面')
      frame = requestAnimationFrame(loop)
    } catch (e) {
      fail(e)
    }
  }
  select(0)
  draw()
  if (shaderFailed || gl.isContextLost() || gl.getError() !== gl.NO_ERROR) throw Error('显存不足或贴图不可用')
  frame = requestAnimationFrame(loop)
  const sky = manifest.exterior
  if (sky && r.capabilities.maxTextureSize >= 4096) {
    const pano = { value: null as T.Texture | null }
    const dome = new T.Mesh(own(new T.SphereGeometry(60, 128, 64)), own(new T.ShaderMaterial({
      side: T.BackSide, depthWrite: false, uniforms: { pano },
      vertexShader: `varying vec3 direction;
        void main(){
          direction=position;
          gl_Position=projectionMatrix*modelViewMatrix*vec4(position,1.);
          gl_Position.z=gl_Position.w;
        }`,
      fragmentShader: `uniform sampler2D pano;
        varying vec3 direction;
        void main(){
          vec3 v=normalize(direction);
          vec2 uv=vec2(.5+atan(v.x,-v.z)/6.2831853,.5-asin(clamp(v.y,-1.,1.))/3.14159265);
          // Take the shortest horizontal derivative across longitude 180.
          vec2 dx=dFdx(uv),dy=dFdy(uv);
          dx.x-=floor(dx.x+.5); dy.x-=floor(dy.x+.5);
          vec3 c=textureGrad(pano,uv,dx,dy).rgb;
          gl_FragColor=vec4(min(pow(c,vec3(.62)),vec3(.96)),1.);
        }`,
    })))
    dome.position.set(...sky.center)
    dome.frustumCulled = false
    dome.visible = false
    scene.add(dome)
    const high = r.capabilities.maxTextureSize >= 8192
    let busy = false
    let currentLevel: Quality | undefined
    const show = (level: ExteriorControl['level']) => onExterior?.({ level, high, select: switchSky })
    function clearSky() {
      dome.visible = false
      for (const pane of panes) pane.value = f.opacity
      pano.value?.dispose()
      pano.value = null
      currentLevel = undefined
    }
    signal.addEventListener('abort', clearSky, { once: true })
    async function switchSky(level: Quality) {
      if (!sky || busy || signal.aborted || level === currentLevel || (!high && level === '8K')) return
      busy = true
      show('加载中')
      // Release the old mip chain before allocating a different tier.
      clearSky()
      for (const tier of level === '8K' ? ['8K', '4K'] as const : ['4K'] as const) {
        let texture: T.Texture | undefined
        try {
          const path = 'roam/' + (tier === '8K' ? sky.high : sky.low)
          const entry = pkg.files.find(file => file.path === path && file.role === 'mesh_roam_data')
          if (!entry || entry.size > 48 * 1024 * 1024) continue
          const url = exteriorURL ? await exteriorURL(path) : entry.url
          if (!url) continue
          const bytes = await verifiedBytes({ ...entry, url }, signal)
          const width = tier === '8K' ? 8192 : 4096
          checkPanorama(bytes, width)
          const bitmap = await createImageBitmap(new Blob([bytes], { type: 'image/jpeg' }))
          try {
            signal.throwIfAborted()
            if (bitmap.width !== width || bitmap.height !== width / 2) continue
            texture = new T.Texture(bitmap)
            texture.flipY = false
            texture.wrapS = T.RepeatWrapping
            texture.needsUpdate = true
            r.initTexture(texture)
            if (gl.getError() !== gl.NO_ERROR) throw Error('外景纹理不可用')
            pano.value = texture
            dome.visible = true
            for (const pane of panes) pane.value = sky.opacity
            currentLevel = tier
            break
          } finally {
            bitmap.close()
          }
        } catch {
          texture?.dispose()
          if (signal.aborted) return
        }
      }
      busy = false
      if (!signal.aborted) show(currentLevel ?? '无外景')
    }
    const memory = (navigator as Navigator & { deviceMemory?: number }).deviceMemory
    void switchSky(preferredQuality(r.capabilities.maxTextureSize, memory))
  }
  return (id?: string) => select(viewIndex(views, id))
}
