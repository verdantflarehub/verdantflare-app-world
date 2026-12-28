import type { AssetSource } from './world-model.ts'
import type { createStageClient } from './stage-client.ts'

type Client = ReturnType<typeof createStageClient>
type Entry = { project_id: string; set_revision_id: string; state: string }
export type StageBadge = '可用 UE5 打开' | '准备中' | 'UE5 运行中'

export async function stageEntries(client: Client): Promise<Entry[]> {
  const list = await client.call<{items: Entry[]}>('stage.list', {})
  return list.items
}

export async function sceneStage(client: Client, source: AssetSource, entries: Entry[]): Promise<StageBadge> {
  if (source.kind === 'world_draft') throw new Error('草稿没有可用的 UE5 来源修订')
  const active = entries.find(row => row.project_id === source.project_id && row.set_revision_id === source.project_revision_id && row.state !== 'failed')
  if (active?.state === 'streaming') return 'UE5 运行中'
  if (active?.state === 'sealing') throw new Error('片场正在关闭，请稍后再试')
  if (active) return '准备中'
  try {
    await client.call('stage.backdrop', { project_id: source.project_id, set_revision_id: source.project_revision_id })
    return '可用 UE5 打开'
  } catch {
    throw new Error('无法读取来源场景的灯光机位或模型，请检查片场包及读取权限')
  }
}
