import type { AssetOpen } from './world-model'
export function personImages({ asset_type, files }: AssetOpen['manifest']) {
  if (asset_type !== 'character-image') return []
  return files.filter(f => f.role === 'reference' && /\.(png|webp|jpe?g)$/i.test(f.path))
}
