<script setup lang="ts">
import { onBeforeUnmount, ref } from 'vue'
import { useHost } from '../platform/host'
import { publicationIdentity } from '../platform/publication-client'
import { describeQuote, operations, type Operation } from '../platform/world-budget'

const { appSDK } = useHost()
const identity = publicationIdentity(appSDK.context.get())
const dialog = ref<HTMLDialogElement>()
const title = ref(''), detail = ref(''), failure = ref('')
const quote = ref<ReturnType<typeof describeQuote>>()
let hidden = false, disposed = false
let pending: { controller: AbortController; resolve: (ok: boolean) => void } | undefined
function valid() {
  return !hidden && !disposed && publicationIdentity(appSDK.context.get()) === identity
}
function finish(ok = false) {
  const request = pending
  pending = undefined
  request?.controller.abort()
  dialog.value?.close()
  request?.resolve(ok && valid() && !!quote.value)
}
function ask(tool: Operation, input: Record<string, unknown>, summary: string): Promise<boolean> {
  if (!valid() || pending || !dialog.value) return Promise.resolve(false)
  title.value = operations[tool]
  detail.value = summary
  failure.value = ''
  quote.value = undefined
  const body = JSON.parse(JSON.stringify({ tool, arguments: input }))
  dialog.value.showModal()
  return new Promise(resolve => {
    const controller = new AbortController()
    pending = { controller, resolve }
    const signal = controller.signal
    void Promise.resolve().then(async () => {
      if (signal.aborted) return
      const reply = await appSDK.app.request({ method:'POST', path:'/api/v1/world/budget', body }, { signal })
      if (signal.aborted || !valid()) return
      if (reply.status !== 200) throw Error()
      quote.value = describeQuote(tool, body.arguments, reply.data)
    }).catch(() => {
      if (!signal.aborted) failure.value = '无法核对本次消耗，尚未提交。请取消后重新查询。'
    })
  })
}
const stop = appSDK.lifecycle.subscribe(e => {
  hidden = e === 'hidden'
  if (e === 'dispose') disposed = true
  if (!valid()) finish()
})
const context = appSDK.context.subscribe(() => { if (!valid()) finish() })
onBeforeUnmount(() => { disposed = true; finish(); stop(); context() })
defineExpose({ ask, cancel: () => finish() })
</script>

<template>
  <dialog ref="dialog" aria-labelledby="world-cost" @cancel.prevent="finish()" @keydown.stop @keyup.stop>
    <h2 id="world-cost">{{ title }}</h2>
    <p>{{ detail }}</p>
    <p role="status">{{ failure || quote?.text || '正在查询消耗…' }}</p>
    <footer>
      <button type="button" class="btn" autofocus @click="finish()">取消</button>
      <button v-if="quote" type="button" class="btn primary" @click="finish(true)">{{ quote.unknown ? '费用未确定，仍确认' : '确认' }}{{ title }}</button>
    </footer>
  </dialog>
</template>

<style scoped>
dialog{width:min(26rem,88vw);box-sizing:border-box;border:1px solid #8886;border-radius:16px;padding:1.3rem;overflow-wrap:anywhere;color:CanvasText;background:Canvas}
dialog::backdrop{background:#0008}
h2{font-size:1.15rem;margin:0}
p{line-height:1.6}
footer{display:flex;justify-content:flex-end;gap:.6rem;flex-wrap:wrap}
button{white-space:normal}
</style>
