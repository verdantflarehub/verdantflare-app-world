<script setup lang="ts">
import { computed, ref, watch, onBeforeUnmount } from 'vue'
import { assetFileURL } from '../platform/asset-media'
import type { AssetOpen, AssetFile } from '../platform/world-model'
import { useHost } from '../platform/host'
import { createReadClient } from '../platform/client'

const props = defineProps<{ asset: AssetOpen; files: AssetFile[] }>()
const client = createReadClient(useHost().appSDK, 'world')
const position = ref(0), urls = ref<Record<number, string>>({})
let active = true
const start = computed(() => Math.floor(position.value / 6) * 6)
const group = computed(() => props.files.slice(start.value, start.value + 6))
async function load(index: number, refresh = false) {
  if (index in urls.value && !refresh) return
  const { asset_id, asset_version_id } = props.asset
  if (refresh) delete urls.value[index]
  try {
    const url = await assetFileURL(client.call, {asset_id, asset_version_id}, props.files[index], refresh)
    if (active) urls.value[index] = url
  } catch { if (active) urls.value[index] = '' }
}
watch(start, offset => group.value.forEach((_, i) => void load(offset + i)), { immediate: true })
onBeforeUnmount(() => { active = false; client.dispose() })
</script>
<template>
  <section class="portraits" aria-label="人物形象">
    <header>
      <h2>{{ asset.manifest.name }}</h2>
      <div>
        <button class="btn" aria-label="上一张" :disabled="!position" @click="position--">‹</button>
        <span aria-live="polite">{{ position + 1 }} / {{ files.length }}</span>
        <button class="btn" aria-label="下一张" :disabled="position === files.length - 1" @click="position++">›</button>
      </div>
    </header>
    <figure>
      <img v-if="urls[position]" :key="position" :src="urls[position]" :alt="asset.manifest.name + ' · ' + (position + 1)" @error="urls[position] = ''">
      <button v-else-if="urls[position] === ''" class="btn" @click="load(position, true)">重新加载图片</button>
      <span v-else role="status">正在读取图片…</span>
    </figure>
    <div class="strip">
      <button v-for="(file,i) in group" :key="file.file_id" :aria-label="'第 ' + (start+i+1) + ' 张'" :aria-pressed="position === start+i" @click="position=start+i">
        <img v-if="urls[start+i]" :src="urls[start+i]" alt=""><span v-else>{{ start+i+1 }}</span>
      </button>
    </div>
  </section>
</template>
<style scoped>
.portraits {margin:20px 0}
header,header div,.strip {display:flex;align-items:center;gap:10px}
header {justify-content:space-between;flex-wrap:wrap;margin-bottom:14px}
header h2 {margin:0;font-size:18px;overflow-wrap:anywhere}
header div {font-variant-numeric:tabular-nums;font-size:13px}
header button {font-size:20px;width:36px;height:36px;padding:0}
figure {display:grid;place-items:center;height:clamp(300px,52vh,650px);margin:0;background:var(--subtle);border-radius:14px;overflow:hidden}
img {width:100%;height:100%;object-fit:contain;display:block;min-height:0}
figure img {height:clamp(300px,52vh,650px)}
.strip {justify-content:center;margin:12px auto}
.strip button {width:min(14%,88px);aspect-ratio:1;border:1px solid var(--line);padding:3px;background:var(--subtle);border-radius:10px;overflow:hidden;cursor:pointer;color:inherit}
.strip button[aria-pressed=true] {outline:2px solid var(--accent);outline-offset:1px}
</style>
