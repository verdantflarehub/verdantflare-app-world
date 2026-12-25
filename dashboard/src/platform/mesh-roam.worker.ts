import { decode } from './mesh-roam'
self.onmessage = async ({ data: { source, limit } }) => {
  const controller = new AbortController()
  try {
    const result = await decode(source, limit, controller.signal, (progress) => self.postMessage({ progress }))
    const { glb, lut, rgba, probes, detail } = result
    self.postMessage(
      { result },
      { transfer: [glb, lut, rgba, ...probes, ...(detail ? [detail] : [])].map((v) => v.buffer) },
    )
  } catch (e) {
    controller.abort()
    self.postMessage({ error: e instanceof Error ? e.message : '漫游解码失败' })
  }
}
