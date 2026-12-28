import type { SavedView, SavedViewMutationInput } from '@/types/flow'
import { DEFAULT_VIEW_COLOR, DEFAULT_VIEW_ICON } from '@/components/views/view-icon-picker'
export function savedViewEdits(view: SavedView, opened: SavedViewMutationInput, draft: SavedViewMutationInput, move?: Pick<SavedView, 'scope' | 'teamId'>) {
  const patch: SavedViewMutationInput = move ? { scope: move.scope, teamId: move.teamId ?? '' } : {}
  const current = { name: view.name.trim(), description: (view.description ?? '').trim(), icon: view.icon ?? DEFAULT_VIEW_ICON, color: (view.color ?? DEFAULT_VIEW_COLOR).toLowerCase() }
  for (const key of ['name', 'description', 'icon', 'color'] as const) if (draft[key] !== current[key]) patch[key] = draft[key]
  if (JSON.stringify(opened.filters) !== JSON.stringify(draft.filters)) patch.filters = draft.filters
  for (const key of Object.keys({ ...opened.display, ...draft.display }))
    if (JSON.stringify(opened.display?.[key]) !== JSON.stringify(draft.display?.[key])) (patch.display ??= { ...view.display })[key] = draft.display?.[key]
  return patch
}
