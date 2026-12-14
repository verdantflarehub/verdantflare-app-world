import type { AssetItem } from './world-model.ts'

/** A subject groups visible designs only. It never changes ownership or the fixed asset used in a work. */
export function personSections(items: AssetItem[]) {
  const groups = new Map<string, {key: string; label: string; cards: AssetItem[]}>()
  for (const item of items) {
    const person = item.subjects.length === 1 ? item.subjects[0].trim() : ''
    const key = person ? 'person:' + person : 'asset:' + item.asset_id
    const group = groups.get(key) ?? {key, label: person, cards: []}
    group.cards.push(item)
    groups.set(key, group)
  }
  return [...groups.values()]
}
