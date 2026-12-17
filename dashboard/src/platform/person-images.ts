import type { AssetOpen } from './world-model'
export function personImages({ asset_type, files }: AssetOpen['manifest']) {
  if (asset_type !== 'character-image' && asset_type !== 'character') return []
  return files.filter(f => f.role === 'reference' && /\.(png|webp|jpe?g)$/i.test(f.path))
}

/** Only explicitly deposited identity notes may accompany the gallery. */
export function personNotes({ asset_type, files }: AssetOpen['manifest']) {
  return asset_type === 'character-image' || asset_type === 'character'
    ? files.filter(f => f.role === 'identity_notes' && /\.(txt|md)$/i.test(f.path))
    : []
}

// Preserve unstructured notes. Match a section only when its heading names the
// current reference unambiguously, never by the order of files in the manifest.
export function identitySections(text: string, path: string) {
  const sections = text.replace(/\r\n?/g, '\n').trim().split(/\n{3,}/).map(section => {
    const [title, ...blocks] = section.split('\n\n')
    const fields = blocks.map(block => {
      const [label, ...value] = block.split('\n')
      return {label, value:value.join('\n')}
    })
    return {title, fields}
  })
  const name = path.split('/').pop()?.replace(/\.[^.]+$/, '')
  if (!sections.every(s => s.title && !s.title.includes('\n') && s.fields.length && s.fields.every(f => f.label && f.value))) return []
  const match = sections.filter(s => s.title === name)
  return match.length === 1 ? match : sections
}
