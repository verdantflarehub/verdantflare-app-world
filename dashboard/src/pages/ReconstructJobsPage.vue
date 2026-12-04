<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { useHost } from '../platform/host'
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
  title?: string
  engine_version?: string
  total_seconds?: number | null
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
const activeTab = ref<'tasks' | 'models' | 'mcp'>('tasks')
const selectedProject = ref<string>(appSDK.context.get().projectId || 'all')
const selectedStatus = ref<string>('all')
const selectedRoute = ref<string>('all')
const searchQuery = ref<string>('')

const jobs = ref<Job[]>([])
const total = ref<number>(0)
const counts = ref<Record<string, number>>({})
const projects = ref<string[]>([])
const loading = ref<boolean>(false)
const busy = ref<boolean>(false)
const errorMessage = ref<string>('')
let generation = 0

const stopContext = appSDK.context.subscribe(ctx => {
  if (ctx.projectId && selectedProject.value === 'all') {
    selectedProject.value = ctx.projectId
  }
})
onBeforeUnmount(() => {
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

const routeMeta: Record<string, { model: string; label: string; badge: string }> = {
  route_a: { model: 'HY-WorldMirror-2.0', label: '本地 5090', badge: '3DGS .spz' },
  route_b: { model: 'Multi-View Projection', label: '本地 5090', badge: 'Dual-UV Mesh' },
  route_c: { model: 'Custom Reconstruct', label: '本地 5090', badge: 'Set Package' },
}

const mcpTools = [
  { name: 'world.reconstruct', desc: '提交 3D 场景重建作业（route_a / route_b / route_c），按幂等键防重复扣费并绑定项目修订输入。' },
  { name: 'world.job_status', desc: '查询重建作业状态、阶段进度、重试次数与已发布修订号。' },
  { name: 'world.job_cancel', desc: '安全取消排队中或运行中的 3D 重建作业并触发 GPU 显存租约回收。' },
  { name: 'world.job_result', desc: '获取已通过 set-package v1.2 审计的重建结果与产物文件清单。' },
  { name: 'world.publish', desc: '将重建产物原子提交至项目修订并签发可追溯资产版本。' },
]

const modelCatalog = [
  {
    id: 'route_a',
    name: 'HY-WorldMirror-2.0',
    tag: '主生产管线 · Route A',
    vram: '10,240 MiB VRAM',
    output: '.spz (3DGS) + set-package v1.2',
    runtime: 'world-reconstruct-v0.1.0 · RTX 5090',
    desc: '多视角参考图与空间先验联合重建高保真 3D Gaussian Splatting 写实片场层，自动校验打包规范并落盘。',
  },
  {
    id: 'dual_uv',
    name: 'Blender Dual-UV Baker',
    tag: '几何与光照烘焙',
    vram: '共享 RTX 5090',
    output: 'scene.glb (Dual-UV 4K Baked)',
    runtime: 'Blender 4.x Headless · Linux K8s',
    desc: '与 3DGS 写实层配对生成可碰撞、可布光的 Dual-UV 高精 Mesh 物理底模，支持导演九机位核对。',
  },
  {
    id: 'route_b',
    name: 'Multi-View Projection',
    tag: '预留扩展 · Route B',
    vram: '12,288 MiB VRAM',
    output: 'UV-Projected Mesh Texture',
    runtime: 'Phase 2 槽位',
    desc: '面向多机位重投影自动贴图的扩展引擎槽位，与 Route A 共享统一作业表与 GPU 租约治理。',
  },
]

const statusChips = [
  { key: 'all', label: '全部状态' },
  { key: 'queued', label: '⏳ 排队中' },
  { key: 'running', label: '⚡ 重建中' },
  { key: 'succeeded', label: '✓ 已完成' },
  { key: 'failed', label: '✕ 失败' },
  { key: 'cancelled', label: '已取消' },
]

const totalAllCount = computed(() => {
  const c = counts.value
  return (c.queued || 0) + (c.running || 0) + (c.succeeded || 0) + (c.failed || 0) + (c.cancelled || 0)
})

function displayTitle(job: Job): string {
  const raw = (job.title || job.idempotency_key || job.job_id).trim()
  const m = /^wf-r\d+-([a-zA-Z0-9_]+)-\d+$/.exec(raw)
  if (m) return m[1]
  return raw
}

function formatTime(iso: string): string {
  if (!iso) return '—'
  const d = new Date(iso)
  return Number.isNaN(d.getTime()) ? iso : d.toLocaleString()
}

function formatDuration(sec?: number | null): string {
  if (sec == null || !Number.isFinite(sec) || sec <= 0) return '—'
  return sec >= 60 ? `${Math.floor(sec / 60)}m ${Math.round(sec % 60)}s` : `${Math.round(sec)}s`
}

function shortId(id: string): string {
  return id.length > 20 ? `${id.slice(0, 8)}…${id.slice(-6)}` : id
}

function stageHint(job: Job): string {
  if (job.state === 'succeeded') return '3D 重建已完成 · 可预览或发布为项目片场包'
  if (job.state === 'running' || job.state === 'acquiring' || job.state === 'validating') return `进行中 · 当前阶段：${job.stage || job.state}`
  if (job.state === 'failed') return `失败原因：${job.stage || '执行异常'}`
  if (job.state === 'queued') return '排队等待 RTX 5090 GPU 准入租约'
  return `状态：${statusLabels[job.state] || job.state}`
}

async function request<T>(path: string, body: Record<string, string>): Promise<T> {
  const response = await appSDK.app.request({ method: 'POST', path: '/api/v1/world/' + path, body })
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
  } catch (err) {
    if (current === generation) {
      errorMessage.value = err instanceof Error ? err.message : String(err)
    }
  } finally {
    if (current === generation) loading.value = false
  }
}

async function act(job: Job, action: 'cancel' | 'publish' | 'viewer') {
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

watch([selectedProject, selectedStatus, selectedRoute, searchQuery], () => {
  void refresh()
})

onMounted(() => {
  void refresh()
})
</script>

<template>
  <div class="wm-shell">
    <header class="wm-header">
      <div class="wm-brand">
        <span class="wm-logo" aria-hidden="true">◆</span>
        <span class="wm-brand-name">World MCP</span>
        <span class="wm-version-pill">v0.1.78</span>
      </div>
      <div class="wm-metrics">
        <span class="wm-metric-pill">任务 {{ totalAllCount }}</span>
        <span class="wm-metric-pill">管线 {{ modelCatalog.length }}</span>
        <span class="wm-metric-pill">MCP {{ mcpTools.length }}</span>
        <button type="button" class="btn" :disabled="loading" @click="refresh">{{ loading ? '刷新中…' : '刷新' }}</button>
      </div>
    </header>

    <div class="wm-workspace">
      <aside class="wm-nav" aria-label="World MCP 导航">
        <p class="wm-nav-label">WORKSPACE</p>
        <button
          v-for="item in [['tasks', '01 / 任务'], ['models', '02 / 模型管线'], ['mcp', '03 / MCP 服务']]"
          :key="item[0]"
          type="button"
          class="wm-nav-btn"
          :class="{ selected: activeTab === item[0] }"
          @click="activeTab = item[0] as typeof activeTab"
        >
          {{ item[1] }}
        </button>
      </aside>

      <main class="wm-main">
        <section v-if="activeTab === 'tasks'" class="wm-section">
          <div class="wm-head">
            <div>
              <h1>3D 重建任务</h1>
              <p class="wm-muted">数字世界与神经渲染片场重建任务 · 共 {{ total }} 条</p>
            </div>
          </div>

          <div class="wm-toolbar">
            <label class="wm-field wm-search">
              <span>任务 / 场景 / 项目</span>
              <input v-model="searchQuery" type="search" placeholder="搜索任务编号、场景标识或阶段…" />
            </label>
            <label class="wm-field">
              <span>重建路线</span>
              <select v-model="selectedRoute">
                <option value="all">全部路线</option>
                <option value="route_a">Route A · WorldMirror 2.0</option>
                <option value="route_b">Route B · Multi-View Projection</option>
                <option value="route_c">Route C · Custom</option>
              </select>
            </label>
            <label class="wm-field">
              <span>所属项目</span>
              <select v-model="selectedProject">
                <option value="all">全部项目 ({{ projects.length }})</option>
                <option v-for="pid in projects" :key="pid" :value="pid">{{ shortId(pid) }}</option>
              </select>
            </label>
          </div>

          <div class="wm-chips">
            <button
              v-for="chip in statusChips"
              :key="chip.key"
              type="button"
              class="wm-chip"
              :class="{ active: selectedStatus === chip.key }"
              @click="selectedStatus = chip.key"
            >
              <span>{{ chip.label }}</span>
              <span v-if="chip.key !== 'all'" class="wm-chip-count">{{ counts[chip.key] || 0 }}</span>
            </button>
          </div>

          <p v-if="errorMessage" class="wm-alert" role="alert">
            {{ errorMessage }}
            <button type="button" class="btn" @click="refresh">重试</button>
          </p>

          <p v-if="loading && !jobs.length" class="wm-empty">正在读取 3D 重建任务…</p>
          <p v-else-if="!jobs.length" class="wm-empty">暂无符合条件的 3D 重建任务。</p>

          <div v-else class="wm-grid">
            <article v-for="job in jobs" :key="job.job_id" class="wm-card">
              <div class="wm-card-banner" :class="job.state">
                <div class="wm-card-identity">
                  <strong>{{ routeMeta[job.route]?.model || job.engine_version || 'WorldMirror 2.0' }}</strong>
                  <span class="wm-sep">×</span>
                  <span>{{ routeMeta[job.route]?.label || '本地 5090' }}</span>
                </div>
                <span class="wm-status-pill" :class="job.state">{{ statusLabels[job.state] || job.state }}</span>
                <div class="wm-card-center-hint">{{ stageHint(job) }}</div>
                <div class="wm-card-times">
                  <span>{{ formatTime(job.updated_at) }}</span>
                  <span>总耗时 {{ formatDuration(job.total_seconds) }}</span>
                </div>
              </div>

              <div class="wm-card-body">
                <div class="wm-card-title" :title="job.title || job.job_id">{{ displayTitle(job) }}</div>
                <p class="wm-card-sub" :title="job.job_id">
                  ID: {{ shortId(job.job_id) }} · 项目: {{ shortId(job.project_id) }}
                </p>
                <p class="wm-card-stage">阶段：{{ job.stage || '—' }} · 第 {{ job.attempt }} 次尝试</p>

                <div class="wm-card-footer">
                  <div class="wm-tags">
                    <span class="wm-tag">{{ routeMeta[job.route]?.badge || job.route }}</span>
                    <span v-if="job.input_count" class="wm-tag">{{ job.input_count }} 项输入</span>
                    <span v-if="job.published_revision_id" class="wm-tag published">已发布</span>
                  </div>
                  <div class="wm-actions">
                    <button
                      v-if="['queued', 'acquiring', 'running', 'validating'].includes(job.state)"
                      type="button"
                      class="btn"
                      :disabled="busy"
                      @click="act(job, 'cancel')"
                    >
                      取消
                    </button>
                    <button
                      v-if="job.state === 'succeeded' && !job.published_revision_id && job.expected_revision_id"
                      type="button"
                      class="btn primary"
                      :disabled="busy"
                      @click="act(job, 'publish')"
                    >
                      发布
                    </button>
                    <button
                      v-if="job.asset_id && job.asset_version_id"
                      type="button"
                      class="btn"
                      :disabled="busy"
                      @click="act(job, 'viewer')"
                    >
                      片场查看器
                    </button>
                  </div>
                </div>
              </div>
            </article>
          </div>
        </section>

        <section v-else-if="activeTab === 'models'" class="wm-section">
          <div class="wm-head">
            <div>
              <h1>模型与重建管线</h1>
              <p class="wm-muted">RTX 5090 本地 3D 数字世界重建引擎与产物契约</p>
            </div>
          </div>
          <div class="wm-grid">
            <article v-for="m in modelCatalog" :key="m.id" class="wm-info-card">
              <div class="wm-info-top">
                <h3>{{ m.name }}</h3>
                <span class="wm-tag">{{ m.tag }}</span>
              </div>
              <p class="wm-card-stage">{{ m.desc }}</p>
              <div class="wm-tags">
                <span class="wm-tag">{{ m.vram }}</span>
                <span class="wm-tag">{{ m.output }}</span>
                <span class="wm-tag">{{ m.runtime }}</span>
              </div>
            </article>
          </div>
        </section>

        <section v-else class="wm-section">
          <div class="wm-head">
            <div>
              <h1>World MCP 服务</h1>
              <p class="wm-muted">独立一等公民 3D 重建 MCP 接口 · 已连接至 app-world 业务总线</p>
            </div>
          </div>
          <div class="wm-tool-list">
            <article v-for="tool in mcpTools" :key="tool.name" class="wm-info-card">
              <div class="wm-info-top">
                <code class="wm-tool-name">{{ tool.name }}</code>
                <span class="wm-status-pill succeeded">已注册</span>
              </div>
              <p class="wm-card-stage">{{ tool.desc }}</p>
            </article>
          </div>
        </section>
      </main>
    </div>
  </div>
</template>

<style scoped>
.wm-shell { width: 100%; min-width: 0; color: var(--ink); }
.wm-header {
  display: flex; align-items: center; justify-content: space-between; gap: 16px;
  padding: 14px 24px; border-bottom: 1px solid var(--line); background: var(--panel);
}
.wm-brand { display: flex; align-items: center; gap: 10px; }
.wm-logo { color: var(--accent); font-size: 16px; }
.wm-brand-name { font-size: 15px; font-weight: 650; }
.wm-version-pill, .wm-metric-pill {
  display: inline-flex; align-items: center; padding: 3px 10px; border-radius: 999px;
  font-size: 12px; color: var(--muted); background: var(--subtle); border: 1px solid var(--line);
}
.wm-metrics { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; }

.wm-workspace { display: grid; grid-template-columns: 184px minmax(0, 1fr); min-height: calc(100vh - 60px); }
.wm-nav {
  padding: 20px 14px; border-right: 1px solid var(--line); background: var(--panel);
  display: flex; flex-direction: column; gap: 6px;
}
.wm-nav-label { font-size: 11px; letter-spacing: .08em; color: var(--muted); padding: 0 10px 8px; }
.wm-nav-btn {
  text-align: left; padding: 9px 12px; border-radius: 8px; font-size: 13px; color: var(--muted);
}
.wm-nav-btn:hover { background: var(--subtle); color: var(--ink); }
.wm-nav-btn.selected { background: var(--subtle); color: var(--ink); font-weight: 600; border: 1px solid var(--line); }

.wm-main { padding: 24px 28px 48px; min-width: 0; }
.wm-section { max-width: 1440px; margin: 0 auto; }
.wm-head { display: flex; align-items: flex-end; justify-content: space-between; gap: 16px; margin-bottom: 18px; }
.wm-head h1 { font-size: 24px; font-weight: 650; line-height: 1.25; }
.wm-muted { color: var(--muted); font-size: 13px; margin-top: 4px; }

.wm-toolbar {
  display: grid; grid-template-columns: minmax(220px, 1.4fr) minmax(180px, 1fr) minmax(180px, 1fr);
  gap: 12px; margin-bottom: 14px;
}
.wm-field { display: flex; flex-direction: column; gap: 5px; font-size: 12px; color: var(--muted); }
.wm-field input, .wm-field select {
  border: 1px solid var(--line); border-radius: 8px; padding: 8px 11px;
  background: var(--panel); color: var(--ink); font-size: 13px;
}

.wm-chips { display: flex; flex-wrap: wrap; gap: 8px; margin-bottom: 18px; }
.wm-chip {
  display: inline-flex; align-items: center; gap: 6px; padding: 6px 12px; border-radius: 999px;
  border: 1px solid var(--line); background: var(--panel); color: var(--muted); font-size: 12px;
}
.wm-chip.active { background: var(--subtle); color: var(--ink); border-color: var(--accent); font-weight: 600; }
.wm-chip-count { opacity: .8; font-variant-numeric: tabular-nums; }

.wm-alert {
  display: flex; align-items: center; justify-content: space-between; gap: 12px;
  padding: 10px 14px; border-radius: 10px; border: 1px solid var(--danger);
  color: var(--danger); background: var(--panel); margin-bottom: 16px; font-size: 13px;
}
.wm-empty { padding: 48px 20px; text-align: center; color: var(--muted); }

.wm-grid { display: grid; grid-template-columns: repeat(auto-fill, minmax(320px, 1fr)); gap: 16px; }
.wm-card {
  display: flex; flex-direction: column; border: 1px solid var(--line); border-radius: 12px;
  background: var(--panel); overflow: hidden;
}
.wm-card-banner {
  position: relative; min-height: 136px; padding: 12px;
  display: flex; flex-direction: column; justify-content: space-between;
  background: linear-gradient(135deg, rgba(16, 185, 129, .14), rgba(15, 23, 42, .08));
  border-bottom: 1px solid var(--line);
}
.wm-card-banner.failed { background: linear-gradient(135deg, rgba(239, 68, 68, .12), rgba(15, 23, 42, .06)); }
.wm-card-banner.running, .wm-card-banner.acquiring, .wm-card-banner.validating {
  background: linear-gradient(135deg, rgba(245, 158, 11, .16), rgba(15, 23, 42, .06));
}
.wm-card-identity {
  display: inline-flex; align-items: center; gap: 6px; width: fit-content; max-width: 72%;
  padding: 3px 9px; border-radius: 999px; font-size: 11px;
  background: var(--panel); border: 1px solid var(--line); color: var(--ink);
}
.wm-sep { opacity: .5; }
.wm-status-pill {
  position: absolute; right: 12px; top: 12px;
  display: inline-flex; align-items: center; padding: 3px 9px; border-radius: 999px;
  font-size: 11px; font-weight: 600; background: var(--panel); border: 1px solid var(--line); color: var(--muted);
}
.wm-status-pill.succeeded { color: var(--accent); border-color: var(--accent); }
.wm-status-pill.failed { color: var(--danger); border-color: var(--danger); }
.wm-status-pill.running, .wm-status-pill.acquiring, .wm-status-pill.validating { color: #d97706; border-color: #d97706; }

.wm-card-center-hint { font-size: 12px; color: var(--muted); margin: 14px 0; line-height: 1.45; }
.wm-card-times {
  display: flex; justify-content: space-between; gap: 8px; font-size: 11px; color: var(--muted);
}

.wm-card-body { padding: 14px; display: flex; flex-direction: column; gap: 6px; flex: 1; }
.wm-card-title { font-size: 15px; font-weight: 650; color: var(--ink); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.wm-card-sub { font-size: 12px; color: var(--muted); font-family: ui-monospace, SFMono-Regular, Menlo, monospace; }
.wm-card-stage { font-size: 12px; color: var(--muted); line-height: 1.5; }
.wm-card-footer {
  margin-top: auto; padding-top: 10px; border-top: 1px solid var(--line);
  display: flex; align-items: center; justify-content: space-between; gap: 8px; flex-wrap: wrap;
}
.wm-tags { display: flex; flex-wrap: wrap; gap: 6px; }
.wm-tag {
  display: inline-flex; padding: 2px 8px; border-radius: 6px; font-size: 11px;
  background: var(--subtle); color: var(--muted); border: 1px solid var(--line);
}
.wm-tag.published { color: var(--accent); border-color: var(--accent); }
.wm-actions { display: flex; gap: 6px; }

.wm-info-card {
  padding: 16px; border-radius: 12px; border: 1px solid var(--line); background: var(--panel);
  display: flex; flex-direction: column; gap: 10px;
}
.wm-info-top { display: flex; align-items: center; justify-content: space-between; gap: 10px; position: relative; }
.wm-info-top .wm-status-pill { position: static; }
.wm-tool-list { display: grid; grid-template-columns: repeat(auto-fill, minmax(360px, 1fr)); gap: 14px; }
.wm-tool-name { font-size: 14px; font-weight: 650; color: var(--ink); }

@media (max-width: 860px) {
  .wm-workspace { grid-template-columns: 1fr; }
  .wm-nav { flex-direction: row; border-right: 0; border-bottom: 1px solid var(--line); overflow-x: auto; }
  .wm-nav-label { display: none; }
  .wm-toolbar { grid-template-columns: 1fr; }
}
</style>
