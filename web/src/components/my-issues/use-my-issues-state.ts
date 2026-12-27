import { useMemo, useRef, useState } from 'react'
import { useLatestRef } from '@/hooks/use-latest-ref'
import type { MyIssuesGroupData, MyIssuesRowData } from './my-issues-list'

export interface MyIssuesSelectionState {
  selectedIds: ReadonlySet<string>
  selectedIssues: MyIssuesRowData[]
  previewIssue?: MyIssuesRowData
  previewIssueId?: string
  clearSelection: () => void
  closePreview: () => void
  openPreview: (issue: MyIssuesRowData) => void
  selectIssue: (issueId: string, selected: boolean, range: boolean) => void
  selectIssues: (ids: readonly string[]) => void
  setSelectedIds: (ids: Iterable<string>) => void
}

export function useMyIssuesSelection(groups: MyIssuesGroupData[], pruneHidden = true): MyIssuesSelectionState {
  const visibleIssues = useMemo(() => groups.flatMap(group => group.issues), [groups])
  // Store all positions for issues that appear in multiple groups.
  const visibleIds = useMemo(() => {
    const positions = new Map<string, number | number[]>()
    visibleIssues.forEach(({ id }, index) => {
      const prior = positions.get(id)
      if (Array.isArray(prior)) prior.push(index)
      else positions.set(id, prior === undefined ? index : [prior, index])
    })
    return positions
  }, [visibleIssues])
  const [selectedIds, updateSelectedIds] = useState<Set<string>>(() => new Set())
  const latestSelection = useLatestRef(selectedIds)
  // A completed bulk edit owns only the selection it started with.
  const replaceSelection = (ids: Iterable<string>) => {
    const next = new Set(ids)
    updateSelectedIds(current => current === selectedIds ? next : current)
  }
  const [previewIssueId, setPreviewIssueId] = useState<string | undefined>(undefined)
  const rangeAnchor = useRef<string | undefined>(undefined)

  // Selection and preview drop rows that are no longer visible (compared during render rather than in an effect).
  const [seenPrune, setSeenPrune] = useState<{ pruneHidden: boolean; visibleIds: typeof visibleIds }>()
  if (!seenPrune || seenPrune.pruneHidden !== pruneHidden || seenPrune.visibleIds !== visibleIds) {
    setSeenPrune({ pruneHidden, visibleIds })
    if (pruneHidden) {
      const next = new Set([...selectedIds].filter(id => visibleIds.has(id)))
      if (!sameSet(selectedIds, next)) updateSelectedIds(next)
      if (previewIssueId && !visibleIds.has(previewIssueId)) setPreviewIssueId(undefined)
    }
  }

  const selectIssue = (issueId: string, selected: boolean, range: boolean) => {
    updateSelectedIds(current => {
      const next = new Set(current)
      if (range && rangeAnchor.current) {
        const anchorIndex = visibleIssues.findIndex(issue => issue.id === rangeAnchor.current)
        const issueIndex = visibleIssues.findIndex(issue => issue.id === issueId)
        if (anchorIndex >= 0 && issueIndex >= 0) {
          const [start, end] = anchorIndex < issueIndex ? [anchorIndex, issueIndex] : [issueIndex, anchorIndex]
          for (const issue of visibleIssues.slice(start, end + 1)) {
            if (selected) next.add(issue.id)
            else next.delete(issue.id)
          }
        }
      } else if (selected) {
        next.add(issueId)
      } else {
        next.delete(issueId)
      }
      return next
    })
    rangeAnchor.current = issueId
  }

  const selectedIssues = useMemo(() => [...selectedIds].flatMap(id => visibleIds.get(id) ?? [])
    .sort((a, b) => a - b).map(index => visibleIssues[index]), [selectedIds, visibleIds, visibleIssues])
  const preview = previewIssueId === undefined ? undefined : visibleIds.get(previewIssueId)
  return {
    selectedIds,
    selectedIssues,
    previewIssue: preview === undefined ? undefined : visibleIssues[Array.isArray(preview) ? preview[0] : preview],
    previewIssueId,
    clearSelection: () => {
      if (latestSelection.current !== selectedIds) return
      replaceSelection([])
      rangeAnchor.current = undefined
    },
    closePreview: () => setPreviewIssueId(undefined),
    openPreview: issue => setPreviewIssueId(issue.id),
    selectIssue,
    selectIssues: ids => {
      if (!ids.length) return
      updateSelectedIds(current => new Set([...current, ...ids]))
      rangeAnchor.current = ids.at(-1)
    },
    setSelectedIds: replaceSelection,
  }
}

function sameSet(a: ReadonlySet<string>, b: ReadonlySet<string>) { return a.size === b.size && [...a].every(value => b.has(value)) }
