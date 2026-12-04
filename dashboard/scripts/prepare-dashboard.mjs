import { createHash } from 'node:crypto'
import { readdir, readFile, writeFile } from 'node:fs/promises'
import { fileURLToPath, pathToFileURL } from 'node:url'
import { join } from 'node:path'

const hash = bytes => createHash('sha256').update(bytes).digest('hex')
const versionPattern = /^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)$/

/** Central dashboard-v1 metadata. No fabricated release digests or runtime addresses. */
export function metadata(appId, version, entries) {
  if (!['project', 'world', 'world-mcp'].includes(appId) || !versionPattern.test(version)) throw Error('INVALID_RELEASE_IDENTITY')
  if (!Array.isArray(entries) || !entries.length || entries.length > 256) throw Error('INVALID_ASSET_COUNT')
  const files = {}
  for (const entry of [...entries].sort((a, b) => a.path.localeCompare(b.path, 'en'))) {
    if (!/^[a-zA-Z0-9][a-zA-Z0-9._/-]*\.(html|js|css)$/.test(entry.path) || entry.path.split('/').some(part => !part || part === '.' || part === '..') || Object.hasOwn(files, entry.path)) throw Error('INVALID_ASSET_PATH')
    if (!(entry.bytes instanceof Uint8Array) || entry.bytes.byteLength > 4 * 1024 * 1024) throw Error('INVALID_ASSET_SIZE')
    files[entry.path] = hash(entry.bytes)
  }
  if (!Object.hasOwn(files, 'index.html')) throw Error('ENTRY_NOT_FOUND')
  const index = Buffer.from(JSON.stringify({ schemaVersion: 1, files }))
  if (index.byteLength > 64 * 1024) throw Error('INDEX_TOO_LARGE')
  const policyRef = appId === 'project' ? 'project-dashboard-v1' : (appId === 'world-mcp' ? 'world-mcp-jobs-v1' : 'world-set-review-v1')
  const declaration = Buffer.from(JSON.stringify({ schemaVersion: 1, appId, appVersion: version, dashboard: {
    entryRef: 'dashboard/index.html', artifactDigest: 'sha256:' + hash(index),
    adapter: 'wujie', sdkMajor: 1, minimumSdkVersion: '1.1.0',
    requiredCapabilities: ['app.request', 'navigation.request'],
    optionalCapabilities: appId === 'project' ? ['artifact.read', 'navigation.openApp'] : ['artifact.read', 'artifact.write', 'navigation.openApp'],
    appApiPolicyRef: policyRef, keepAlive: true,
  } }))
  if (appId === 'world-mcp') {
    return { index, declaration, navigation: null }
  }
  const children = appId === 'world' ? [
    ['character', '人物', '/character'], ['pose', '姿势', '/pose'], ['costume', '服装', '/costume'], ['scene', '场景', '/scene'],
    ['sound', '声音', '/sound'], ['music', '音乐', '/music'],
    ['shot', '镜头', '/shot'], ['script', '剧本', '/script'], ['knowledge', '知识', '/knowledge'],
    ['collections', '收录内容', '/collections'], ['learn', '拆解作品', '/learn'],
  ].map(([entryId, title, route], order) => ({ entryId, title, route, accessRuleRef: 'world-read', order })) : undefined
  const navigation = Buffer.from(JSON.stringify({ schemaVersion: children ? 2 : 1, appId, appVersion: version, artifactDigest: 'sha256:' + hash(index), entry: {
    entryId: 'main', title: appId === 'project' ? '项目' : '数字世界', iconRef: appId === 'project' ? 'folder' : 'globe', route: '/', accessRuleRef: appId + '-read', ...(children ? { children } : {}),
  } }))
  return { index, declaration, navigation }
}

async function main(appId, explicitVersion) {
  const output = fileURLToPath(new URL('../dist/', import.meta.url))
  let targetVersion = explicitVersion ? explicitVersion.trim() : ''
  if (!targetVersion) {
    const pkg = JSON.parse(await readFile(new URL('../package.json', import.meta.url), 'utf8'))
    const version = (await readFile(new URL('../../VERSION', import.meta.url), 'utf8')).trim()
    if (version !== pkg.version) throw Error('RELEASE_VERSION_MISMATCH')
    targetVersion = pkg.version
  }
  const entries = []
  async function walk(directory, prefix = '') {
    for (const entry of await readdir(directory, { withFileTypes: true })) {
      const name = prefix + entry.name, path = join(directory, entry.name)
      if (entry.isSymbolicLink()) throw Error('SYMLINK_NOT_ALLOWED')
      if (entry.isDirectory()) await walk(path, name + '/')
      else if (entry.isFile()) entries.push({ path: name, bytes: await readFile(path) })
      else throw Error('INVALID_ASSET')
    }
  }
  await walk(output)
  const result = metadata(appId, targetVersion, entries)
  await writeFile(join(output, 'asset-index.json'), result.index, { flag: 'wx' })
  await writeFile(join(output, 'dashboard-declaration.json'), result.declaration, { flag: 'wx' })
  if (result.navigation) {
    await writeFile(join(output, 'navigation-declaration.json'), result.navigation, { flag: 'wx' })
  }
  process.stdout.write('Dashboard release metadata prepared.\n')
}

if (process.argv[1] && pathToFileURL(process.argv[1]).href === import.meta.url) {
  main(process.argv[2], process.argv[3]).catch(error => { process.stderr.write(error.message + '\n'); process.exitCode = 1 })
}
