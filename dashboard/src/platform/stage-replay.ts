/** L2 replay job view helpers (world.stage.replay_status). */

export type ReplayState = 'queued' | 'leasing' | 'rendering' | 'enhancing' | 'publishing' | 'done' | 'failed'

export type ReplayContentRef = { store_id: string; artifact_id: string; version_id: string }

export interface ReplayOutput {
  name: string
  media_type: string
  content_ref: ReplayContentRef
  sha256: string
  bytes: number
  frame_id?: number
  index?: number
}

export interface ReplayStatusView {
  replay_job_id: string
  state: ReplayState
  frames_done: number
  frame_count: number
  awaiting_l1_release?: boolean
  failure_reason?: string
  outputs?: { outputs?: ReplayOutput[]; frame_count?: number; fps?: number; project_revision_id?: string }
}

export const REPLAY_STATE_LABEL: Record<ReplayState, string> = {
  queued: '排队中',
  leasing: '申请 5090 并拉起 Cycles',
  rendering: 'Cycles 渲染中',
  enhancing: '离线 DLSS 5 增强中',
  publishing: '写入项目',
  done: '已完成',
  failed: '失败',
}

export function isReplayTerminal(state: string | undefined): boolean {
  return state === 'done' || state === 'failed'
}

export function replayProgressText(v: ReplayStatusView): string {
  if (v.state === 'queued' && v.awaiting_l1_release) return '等待 L1 实时影棚释放同一张卡'
  if (v.state === 'rendering' && v.frame_count > 0) return `${REPLAY_STATE_LABEL.rendering} ${v.frames_done}/${v.frame_count} 帧`
  if (v.state === 'failed') return `${REPLAY_STATE_LABEL.failed}：${v.failure_reason || '未知原因'}`
  return REPLAY_STATE_LABEL[v.state] || v.state
}

/** Master video and key frames (sorted by take index) from a finished job. */
export function replayMedia(v: ReplayStatusView): { video?: ReplayOutput; keyframes: ReplayOutput[] } {
  const outs = v.outputs?.outputs || []
  return {
    video: outs.find(o => o.name === 'master_mp4' && o.media_type === 'video/mp4'),
    keyframes: outs.filter(o => o.name.startsWith('keyframe_') && o.media_type === 'image/png').sort((a, b) => (a.index ?? 0) - (b.index ?? 0)),
  }
}

const KEY_PREFIX = 'vf.world.stage.replay.'

export function readStoredReplay(storage: Pick<Storage, 'getItem'> | undefined, setRevisionId: string): string {
  if (!storage || !setRevisionId) return ''
  const v = storage.getItem(KEY_PREFIX + setRevisionId) || ''
  return /^rpl_[0-9a-f]{32}$/.test(v) ? v : ''
}

export function writeStoredReplay(storage: Pick<Storage, 'setItem'> | undefined, setRevisionId: string, jobId: string): void {
  if (storage && setRevisionId && /^rpl_[0-9a-f]{32}$/.test(jobId)) storage.setItem(KEY_PREFIX + setRevisionId, jobId)
}
