import type { SavedView, SavedViewMutationInput } from '@/types/flow'
import { DEFAULT_VIEW_COLOR, DEFAULT_VIEW_ICON } from '@/components/views/view-icon-picker'
export function savedViewEdits(view: SavedView, opened: SavedViewMutationInput, draft: SavedViewMutationInput, move?: Pick<SavedView, 'scope' | 'teamId'>) {
  const patch: SavedViewMutationInput = move ? { scope: move.scope, teamId: move.teamId ?? '' } : {}
  const current = { name: view.name.trim(), description: (view.description ?? '').trim(), icon: view.icon ?? DEFAULT_VIEW_ICON, color: (view.color ?? DEFAULT_VIEW_COLOR).toLowerCase() }
  for (const key of ['name', 'description', 'icon', 'color'] as const) if (draft[key] !== current[key]) patch[key] = draft[key]
  if (JSON.stringify(opened.filters) !== JSON.stringify(draft.filters)) patch.filters = draft.filters
  const direction = view.resource === 'projects' ? 'orderingDirection' : 'orderDirection'
  const changes = displayEdits(opened.display, draft.display, direction)
  if (view.resource !== 'projects' && changes.properties) {
    const properties = mergeProperties(view.display.properties, opened.display?.properties, draft.display?.properties)
    if (properties) changes.properties = properties
    else delete changes.properties
  }
  if (Object.keys(changes).length) patch.display = { ...view.display, ...changes }
  return patch
}

export function displayEdits(opened: SavedView['display'] = {}, draft: SavedView['display'] = {}, direction: string) {
  const changes: SavedView['display'] = {}
  const pairs = [['ordering', direction], ['grouping', 'labelGroupId'], ['subGrouping', 'subLabelGroupId']]
  for (const key of Object.keys({ ...opened, ...draft })) {
    const left = opened[key], right = draft[key]
    if ((key === 'properties' || key === 'hiddenGroupIds') && Array.isArray(left) && Array.isArray(right)) {
      const before = new Set(left)
      if (before.size === new Set(right).size && right.every(item => before.has(item))) continue
    }
    if ((left === undefined && right === false) || (left === false && right === undefined)) continue
    if (JSON.stringify(left) === JSON.stringify(right)) continue
    const level = key === 'labelGroupId' ? 'grouping' : key === 'subLabelGroupId' ? 'subGrouping' : undefined
    if (level && draft[level] !== 'labelGroup' && draft[level] !== 'Label group') continue
    for (const field of pairs.find(pair => pair.includes(key)) ?? [key]) changes[field] = draft[field]
  }
  return changes
}

// Apply only toggled columns, keeping the order of the latest shared display.
function mergeProperties(shared: unknown, before: unknown, after: unknown) {
  if (!Array.isArray(shared) || !Array.isArray(before) || !Array.isArray(after)) return
  const result = new Set<string>(shared)
  for (const key of before) if (!after.includes(key)) result.delete(key)
  for (const key of after) if (!before.includes(key)) result.add(key)
  if (result.size !== shared.length || shared.some(key => !result.has(key))) return [...result]
}

export function remainingIssueDisplay(defaults: SavedView['display'], opened: SavedView['display'], draft: SavedView['display'], shared: SavedView['display']) {
  const personal = displayEdits(defaults, opened, 'orderDirection')
  for (const key of Object.keys(displayEdits(opened, draft, 'orderDirection'))) delete personal[key]
  const properties = mergeProperties(shared.properties, defaults.properties, draft.properties)
  if (properties) personal.properties = properties
  else delete personal.properties
  return personal
}
