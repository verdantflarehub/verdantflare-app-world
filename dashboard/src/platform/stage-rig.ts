// Stage Rig helpers for the live-stage workbench: controls address the lights and cameras the session's
// rig actually declares (status/open view), never hard-coded ids.

export interface RigLight { kind?: string; enabled?: boolean; intensity?: number; kelvin?: number }
export interface RigCamera { camera_id?: string; focal_length_mm?: number }

/** Key light: `key_top` when declared, else the first directional light, else the first light. */
export function pickKeyLight(lights: Readonly<Record<string, RigLight>> | null | undefined): string {
  const ids = Object.keys(lights || {}).sort()
  if (!ids.length) return ''
  if (ids.includes('key_top')) return 'key_top'
  return ids.find(id => lights![id]?.kind === 'directional') || ids[0]
}

/** Awning globes in rig order (near to far by id): ids starting with `awning_globe`. */
export function globeIds(lights: Readonly<Record<string, RigLight>> | null | undefined): string[] {
  return Object.keys(lights || {}).filter(id => id.startsWith('awning_globe')).sort()
}

/** Rig cameras in stable id order. */
export function cameraIds(cameras: Readonly<Record<string, RigCamera>> | null | undefined): string[] {
  return Object.keys(cameras || {}).sort()
}

export function cameraLabel(id: string): string {
  const known: Record<string, string> = { cam_dolly_main: '主推轨', cam_wide_cut: '广角切' }
  return known[id] || id
}

/** Sequential near-to-far globe cues for world.stage.sequence_lights (frames at the call's fps). */
export function globeSequenceSteps(ids: readonly string[], intensity = 400, kelvin = 2850, firstFrame = 30, gapFrames = 90) {
  return ids.map((light_id, i) => ({
    light_id, start_frame: firstFrame + i * gapFrames, end_frame: firstFrame + i * gapFrames + 30,
    target_intensity: intensity, kelvin, enabled: true,
  }))
}

export interface StoredStageSession { projectId: string; revisionId: string; sessionId: string; openKey: string; intent?: Record<string, unknown>; savedAt: number }

export function stageStorageKey(projectId: string, revisionId: string): string {
  return `vf.world.stage.session.${projectId}.${revisionId}`
}

export function readStoredSession(storage: Pick<Storage, 'getItem'> | undefined, projectId: string, revisionId: string): StoredStageSession | null {
  if (!storage || !projectId || !revisionId) throw Error('无法读取原片场记录，请恢复浏览器存储后重查。')
  try {
    const raw = storage.getItem(stageStorageKey(projectId, revisionId))
    if (raw === null) return null
    const v = JSON.parse(raw) as StoredStageSession
    if (v.projectId !== projectId || v.revisionId !== revisionId || typeof v.sessionId !== 'string' ||
        typeof v.openKey !== 'string' || !v.openKey.trim() ||
        (!v.sessionId.trim() && (v.sessionId !== '' || v.intent?.project_id !== projectId ||
         v.intent.set_revision_id !== revisionId || v.intent.idempotency_key !== v.openKey))) throw Error()
    return v
  } catch {
    throw Error('无法核对原片场记录，已停止新开。')
  }
}

export function writeStoredSession(storage: Pick<Storage, 'setItem' | 'removeItem'> | undefined, v: StoredStageSession | null, projectId: string, revisionId: string): void {
  if (!storage) throw Error('无法保存片场恢复记录。')
  try {
    if (v) storage.setItem(stageStorageKey(projectId, revisionId), JSON.stringify(v))
    else storage.removeItem(stageStorageKey(projectId, revisionId))
  } catch {
    throw Error('无法更新片场恢复记录，请检查浏览器存储。')
  }
}

export function verifySession(view: {stage_session_id:string; project_id:string; set_revision_id:string; state:string}, project:string, revision:string, expected?:string) {
  if (!view?.stage_session_id?.trim() || expected && view.stage_session_id !== expected ||
      view.project_id !== project || view.set_revision_id !== revision ||
      !['queued','cooking','acquiring','streaming','sealing','closed','failed'].includes(view.state))
    throw Error('片场状态与原会话不一致，请重新查询。')
}

/** Session states that mean the page must leave L1. */
export function isTerminalState(state: string | undefined): boolean {
  return state === 'closed' || state === 'failed' || state === 'sealing'
}
