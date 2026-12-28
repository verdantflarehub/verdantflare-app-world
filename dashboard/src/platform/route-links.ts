const uuid = /^[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/
type Domain = 'project' | 'world'
export interface AppTarget { appId: Domain; path: string }
const resultPath = /^(\/(?:learn|character|scene|sound|music|shot|script|knowledge))?\/item\/([a-zA-Z0-9][a-zA-Z0-9_.-]{0,127})$/
export function resultRouteBase(path: string): string { const m=resultPath.exec(path);return m?m[1]||'/':path }
export function resultRouteKey(path: string): string { return resultPath.exec(path)?.[2]||'' }
const invalid = (): never => { throw new Error('应用地址无效。') }
function parsed(path: string): URL {
  if (typeof path !== 'string' || path.length > 4096 || !path.startsWith('/') || path.startsWith('//') || /[\\#\r\n]/.test(path)) invalid()
  const url = new URL(path, 'https://app.invalid')
  if (url.origin !== 'https://app.invalid' || url.pathname !== path.split('?')[0]) invalid()
  url.searchParams.forEach((_value, key) => { if (url.searchParams.getAll(key).length !== 1) invalid() })
  return url
}
export function projectTarget(project: string, revision: string): AppTarget {
  if (!uuid.test(project) || !uuid.test(revision)) invalid()
  return { appId: 'project', path: '/projects?' + new URLSearchParams({ project, revision }) }
}
export function worldTarget(asset: string, version: string): AppTarget {
  if (!uuid.test(asset) || !uuid.test(version)) invalid()
  return { appId: 'world', path: '/?' + new URLSearchParams({ asset, version }) }
}
export function useAssetTarget(asset: string, version: string): AppTarget {
  if (!uuid.test(asset) || !uuid.test(version)) invalid()
  return { appId: 'project', path: '/use-asset?' + new URLSearchParams({ asset, version }) }
}
export function liveStagePath(params: { assetId: string; versionId: string; projectId?: string; setId?: string }): string {
  if (!uuid.test(params.assetId) || !uuid.test(params.versionId)) invalid()
  if (params.projectId && !uuid.test(params.projectId)) invalid()
  if (params.setId && !/^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$/.test(params.setId)) invalid()
  const query = new URLSearchParams()
  if (params.projectId) query.set('project', params.projectId)
  if (params.setId && params.setId !== 'default') query.set('set', params.setId)
  const suffix = query.toString()
  return `/scene/${params.assetId}/versions/${params.versionId}/stage` + (suffix ? `?${suffix}` : '')
}
/** Compatibility consumes an application-relative path; the host selects installation. */
export function canonicalRoute(domain: Domain, path: string): string {
  const url = parsed(path)
  const mode = url.searchParams.get('mode')
  const files = url.searchParams.get('view') === 'files'
  if (domain === 'project') {
    if (!['/', '/projects', '/workspace', '/use-asset'].includes(url.pathname) || (mode && mode !== 'projects')) invalid()
    if (files) url.pathname = uuid.test(url.searchParams.get('project') || '') ? '/workspace' : '/projects'
    else if (url.pathname === '/') url.pathname = '/projects'
  } else {
    const reviewDetail = /^\/scene\/[0-9a-f-]{36}\/versions\/[0-9a-f-]{36}\/review$/.test(url.pathname) && url.pathname.split('/').filter(Boolean).filter((_,i)=>i===1||i===3).every(v=>uuid.test(v))
    const stageDetail = /^\/scene\/[0-9a-f-]{36}\/versions\/[0-9a-f-]{36}\/stage$/.test(url.pathname) && url.pathname.split('/').filter(Boolean).filter((_,i)=>i===1||i===3).every(v=>uuid.test(v))
    const liveStageQuery = url.pathname === '/live-stage' && (uuid.test(url.searchParams.get('asset') || '') || (uuid.test(url.searchParams.get('project') || '') && (url.searchParams.get('enter') === '1' || /^stg_[a-f0-9]{32}$/.test(url.searchParams.get('session') || '')))) && uuid.test(url.searchParams.get('version') || '')
    const collectionDetail = url.pathname.startsWith('/collections/') && uuid.test(url.pathname.slice('/collections/'.length))
    const resultDetail = resultPath.test(url.pathname)
    const referenceDetail = /^\/(pose|costume|shot)\/asset\/[0-9a-f-]{36}$/.test(url.pathname) && uuid.test(url.pathname.split('/')[3]) && uuid.test(url.searchParams.get('version') || '')
    const learningPage = url.pathname === '/learn' || resultDetail && resultRouteBase(url.pathname) === '/learn'
    if (learningPage && url.searchParams.has('learning') && (!uuid.test(url.searchParams.get('learning') || '') || !uuid.test(url.searchParams.get('revision') || '') || url.searchParams.has('task') || url.searchParams.has('draft'))) invalid()
    if (resultDetail && (resultRouteBase(url.pathname)==='/learn' ? !uuid.test(url.searchParams.get('task')||'') && !url.searchParams.has('learning') : !uuid.test(url.searchParams.get('asset')||'') || !uuid.test(url.searchParams.get('version')||''))) invalid()
    if ((!['/', '/world', '/projects', '/publish', '/reconstruct-jobs', '/collections', '/learn', '/character', '/pose', '/costume', '/scene', '/sound', '/music', '/shot', '/script', '/knowledge'].includes(url.pathname) && !collectionDetail && !reviewDetail && !stageDetail && !liveStageQuery && !resultDetail && !referenceDetail) || (mode && mode !== 'world') || (url.pathname === '/projects' && mode !== 'world')) invalid()
    if (['/', '/world', '/projects'].includes(url.pathname)) url.pathname = '/'
  }
  url.searchParams.delete('mode')
  if (files) url.searchParams.delete('view')
  return url.pathname + url.search
}
/** Preinstalled compatibility; the legacy host mode still keeps its original page. */
export function legacyStudioTarget(path: string): AppTarget | null {
  const url = parsed(path)
  if (url.pathname !== '/projects') return null
  const appId = url.searchParams.get('mode') === 'world' ? 'world' : 'project'
  return { appId, path: canonicalRoute(appId, path) }
}
