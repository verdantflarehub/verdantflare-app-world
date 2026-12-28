import test from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { join } from 'node:path'

const vuePath = join(import.meta.dirname, '..', 'src', 'pages', 'ReconstructJobsPage.vue')

test('World MCP ReconstructJobsPage preserves tasks default tab, maps all 4 local operators to navigation.openApp, omits non-operator buttons, and adds zero Pod counters', () => {
  const src = readFileSync(vuePath, 'utf8')

  assert.match(src, /const activeTab = ref<'tasks' \| 'instances' \| 'models' \| 'mcp'>\('tasks'\)/)

  const expectedOperators: Array<[string, string]> = [
    ['HY-WorldMirror-2.0', 'world-mirror'],
    ['World 3DGS', 'world-3dgs'],
    ['World DLSS 5', 'world-dlss5'],
    ['World Capture', 'world-capture'],
    ['World Live Stage UE5', 'world-stage-ue5'],
  ]
  for (const [modelName, appId] of expectedOperators) {
    const escaped = modelName.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')
    const block = new RegExp(`name:\\s*'${escaped}',\\s*operatorAppId:\\s*'${appId}'`)
    assert.match(src, block, `Expected ${modelName} -> ${appId}`)
  }

  // Built-in non-independent pipeline card must explicitly set operatorAppId: null
  assert.match(src, /name:\s*'Blender Dual-UV Baker',\s*operatorAppId:\s*null/)

  // Conditional button rendering and single navigation.openApp call to { appId, path: '/' }
  assert.match(src, /v-if="m\.operatorAppId"/)
  assert.match(src, /打开算子/)
  assert.match(src, /appSDK\.capabilities\.call\('navigation\.openApp',\s*\{\s*appId,\s*path:\s*'\/'\s*\}\)/)

  // Route D experimental filter label
  assert.match(src, /<option value="route_d">Route D 实拍重建（实验）<\/option>/)

  // D1: zero Pod / replica counters added
  assert.equal(/\bpods?\b/i.test(src), false, 'ReconstructJobsPage must not display Pod counts')
})
