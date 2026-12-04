<script setup lang="ts">
import { onBeforeUnmount, ref, watch } from 'vue'
import { useHost } from '../platform/host'
import { buildWorldViewerOpenTarget } from '../platform/set-viewer-entry'

interface Job {
  job_id: string
  route: string
  state: string
  stage: string
  attempt: number
  expected_revision_id?: string
  published_revision_id?: string
  asset_id?: string
  asset_version_id?: string
  files?: {path: string; size: number}[]
}
const { appSDK } = useHost()
const project = ref(appSDK.context.get().projectId)
const jobs = ref<Job[]>([])
const message = ref('')
const busy = ref(false)
let generation = 0
const stop = appSDK.context.subscribe(context => { project.value = context.projectId })
onBeforeUnmount(() => { stop(); generation++ })

async function request(path: string, body: Record<string,string>) {
  const response = await appSDK.app.request({method: 'POST', path: '/api/v1/world/' + path, body})
  if (response.status !== 200) throw new Error('请求失败（HTTP ' + response.status + '）')
  return response.data
}
async function refresh() {
  const current = ++generation
  message.value = ''
  jobs.value = []
  busy.value = Boolean(project.value)
  if (!project.value) return
  try {
    const data = await request('job/list', { project_id: project.value }) as unknown as {items: Job[]}
    if (current !== generation) return
    if (!Array.isArray(data.items)) throw new Error('作业列表响应无效')
    jobs.value = data.items
  } catch (err) {
    if (current === generation) message.value = String(err)
  } finally {
    if (current === generation) busy.value = false
  }
}
async function act(job: Job, action: 'cancel'|'publish'|'viewer') {
  if (busy.value) return
  const current = generation
  busy.value = true
  try {
    if (action === 'viewer') {
      const target = buildWorldViewerOpenTarget({assetId: job.asset_id!, versionId: job.asset_version_id!})
      await appSDK.capabilities.call('navigation.openApp', {...target})
    } else {
      const args: Record<string,string> = {job_id: job.job_id}
      if (action === 'publish') {
        args.expected_revision_id = job.expected_revision_id!
        args.idempotency_key = 'publish-' + job.job_id
      }
      await request(action === 'publish' ? 'publish' : 'job/cancel', args)
      if (current === generation) await refresh()
    }
  } catch (err) {
    if (current === generation) message.value = String(err)
  } finally {
    if (current === generation) busy.value = false
  }
}
watch(project, refresh, {immediate: true})
</script>

<template>
  <main>
    <h1>3D 重建作业</h1>
    <p v-if="!project">请先选择项目。</p>
    <template v-else>
      <p>项目 {{ project }} <button :disabled="busy" @click="refresh">刷新</button></p>
      <p v-if="message" role="alert">{{ message }}</p>
      <p v-else-if="busy" role="status">处理中…</p>
      <p v-else-if="!jobs.length">当前项目暂无重建作业。</p>
      <article v-for="job in jobs" :key="job.job_id">
        <h2>{{ job.job_id }}</h2>
        <p>{{ job.route }} · {{ job.state }} / {{ job.stage }} · 第 {{ job.attempt }} 次尝试</p>
        <ul><li v-for="file in job.files" :key="file.path">{{ file.path }} · {{ file.size.toLocaleString() }} B</li></ul>
        <button v-if="['queued','acquiring','running','validating'].includes(job.state)" :disabled="busy" @click="act(job,'cancel')">取消作业</button>
        <button v-if="job.state === 'succeeded' && !job.published_revision_id" :disabled="busy || !job.expected_revision_id" @click="act(job,'publish')">发布版本</button>
        <button v-if="job.asset_id && job.asset_version_id" :disabled="busy" @click="act(job,'viewer')">打开查看器</button>
      </article>
    </template>
  </main>
</template>
