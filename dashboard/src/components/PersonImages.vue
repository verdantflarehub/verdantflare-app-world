<script setup lang="ts">
import { computed, ref, watch, onBeforeUnmount } from 'vue'
import { identitySections, personNotes } from '../platform/person-images'
import { assetFileURL, assetFileText } from '../platform/asset-media'
import type { AssetOpen, AssetFile } from '../platform/world-model'
import { useHost } from '../platform/host'
import { createReadClient } from '../platform/client'

const props = defineProps<{ asset: AssetOpen; files: AssetFile[] }>()
const client = createReadClient(useHost().appSDK, 'world')
const position = ref(0), urls = ref<Record<number, string>>({})
let active = true
const notes = personNotes(props.asset.manifest)
const texts = ref<string[]>([]), loading = ref(false), failed = ref(false)
const profiles = computed(() => texts.value.map(text => ({
  text, sections:identitySections(text, props.files[position.value]?.path || ''),
})))
async function readNotes() {
  if (!notes.length || loading.value) return
  loading.value = true
  failed.value = false
  const {asset_id, asset_version_id} = props.asset
  try {
    const content = await Promise.all(notes.map(file => assetFileText(client.call, {asset_id, asset_version_id}, file)))
    if (active) texts.value = content
  } catch { if (active) failed.value = true }
  finally { if (active) loading.value = false }
}
void readNotes()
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
      <div v-if="files.length > 1">
        <button class="btn" aria-label="上一张" :disabled="!position" @click="position--">‹</button>
        <span aria-live="polite">{{ position + 1 }} / {{ files.length }}</span>
        <button class="btn" aria-label="下一张" :disabled="position === files.length - 1" @click="position++">›</button>
      </div>
    </header>
    <div :class="{profile:notes.length && files.length, biography:!files.length}">
    <div v-if="files.length" class="gallery">
    <figure>
      <img v-if="urls[position]" :key="position" :src="urls[position]" :alt="asset.manifest.name + ' · ' + (position + 1)" @error="urls[position] = ''">
      <button v-else-if="urls[position] === ''" class="btn" @click="load(position, true)">重新加载图片</button>
      <span v-else role="status">正在读取图片…</span>
    </figure>
    <div v-if="files.length > 1" class="strip">
      <button v-for="(file,i) in group" :key="file.file_id" :aria-label="'第 ' + (start+i+1) + ' 张'" :aria-pressed="position === start+i" @click="position=start+i">
        <img v-if="urls[start+i]" :src="urls[start+i]" alt=""><span v-else>{{ start+i+1 }}</span>
      </button>
    </div>
    </div>
    <aside v-if="notes.length" aria-label="人物设定" aria-live="polite">
      <span v-if="loading" role="status">正在读取人物设定…</span>
      <button v-else-if="failed" class="btn" @click="readNotes">重新读取人物设定</button>
      <template v-for="(profile,index) in profiles" :key="index">
        <p v-if="!profile.sections.length">{{ profile.text }}</p>
        <template v-for="(section,n) in profile.sections" :key="n">
          <h3 v-if="section.title !== asset.manifest.name">{{ section.title }}</h3>
          <dl><div v-for="(field,i) in section.fields" :key="i">
            <dt>{{ field.label }}</dt><dd>{{ field.value }}</dd>
          </div></dl>
        </template>
      </template>
    </aside>
    </div>
  </section>
</template>
<style scoped>
.portraits {margin:20px 0}
.profile {display:grid;grid-template-columns:minmax(0,1.25fr) minmax(320px,1fr);gap:clamp(20px,3vw,44px)}
.gallery,aside {min-width:0}
.biography {max-width:68ch}
aside {font-size:14px;line-height:1.7;overflow-wrap:anywhere}
aside h3 {margin:0 0 12px;font-size:17px}
aside dl {margin:0 0 20px}
aside dl div {display:grid;grid-template-columns:6em minmax(0,1fr);gap:12px;padding:9px 0;border-top:1px solid var(--line)}
aside dt {opacity:.76}
aside dd,aside p {margin:0;white-space:pre-wrap}
@media(max-width:900px){.profile {grid-template-columns:minmax(0,1fr)}}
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
