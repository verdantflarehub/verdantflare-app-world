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

export interface StoredStageSession { projectId: string; revisionId: string; sessionId: string; openKey: string; savedAt: number }

export function stageStorageKey(projectId: string, revisionId: string): string {
  return `vf.world.stage.session.${projectId}.${revisionId}`
}

export function readStoredSession(storage: Pick<Storage, 'getItem'> | undefined, projectId: string, revisionId: string): StoredStageSession | null {
  if (!storage || !projectId || !revisionId) return null
  try {
    const raw = storage.getItem(stageStorageKey(projectId, revisionId))
    if (!raw) return null
    const v = JSON.parse(raw) as StoredStageSession
    if (v.projectId !== projectId || v.revisionId !== revisionId || typeof v.sessionId !== 'string' || typeof v.openKey !== 'string') return null
    return v
  } catch {
    return null
  }
}

export function writeStoredSession(storage: Pick<Storage, 'setItem' | 'removeItem'> | undefined, v: StoredStageSession | null, projectId: string, revisionId: string): void {
  if (!storage || !projectId || !revisionId) return
  try {
    if (v) storage.setItem(stageStorageKey(projectId, revisionId), JSON.stringify(v))
    else storage.removeItem(stageStorageKey(projectId, revisionId))
  } catch {
    // storage unavailable (private mode / sandbox): rejoin after refresh is best effort
  }
}

/** Session states that mean the page must leave L1. */
export function isTerminalState(state: string | undefined): boolean {
  return state === 'closed' || state === 'failed' || state === 'sealing'
}
