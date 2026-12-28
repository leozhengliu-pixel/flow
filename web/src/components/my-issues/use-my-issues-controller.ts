import { ApiError } from '@/lib/api-client'
import { normalizeStoredFilters } from '@/components/issue-explorer/advanced-filter'
import { useCallback, useMemo, useRef, useState } from 'react'
import type { MyIssuesBulkAction } from './my-issues-bulk-action-bar'
import type { MyIssuesDetailsSummary, MyIssuesSummaryItem } from './my-issues-details-pane'
import { consolidateFilters, issueFiltersToQueryAst, toggleFilterOption, updateFilterOperator, updateFilterValues, type IssueQueryAstNode, type MyIssuesAppliedFilter, type MyIssuesFilterOperator } from './my-issues-filter-types'
import type { MyIssuesGroupData, MyIssuesRowData } from './my-issues-list'
import { useMyIssuesSelection } from './use-my-issues-state'
import type { MyIssuesDisplayOptions, MyIssuesProperty, MyIssuesView } from './my-issues-surface'
import { matchesExplorerFilter } from '@/components/issue-explorer/issue-explorer-model'
import { statusGroupIndex } from '@/lib/status-groups'
import { buildIssueGroups, needsScopedIssueDisplay, type IssueGroupingContext } from '@/components/issue-explorer/issue-grouping'
import { useLocalDay } from './use-milestone-overdue'
import { useDepsSnapshot } from '@/hooks/use-deps-snapshot'
import { useScopedIssueRecords } from '@/hooks/use-scoped-issue-records'
import { useIssueRecordGroups } from '@/hooks/use-issue-record-groups'
import type { BootstrapData, Issue } from '@/types/flow'

export interface MyIssuesControllerAdapter {
  navigate: (href: string) => void
  persistDisplay: (view: MyIssuesView, options: MyIssuesDisplayOptions) => Promise<void>
  persistFilters?: (view: MyIssuesView, filters: MyIssuesAppliedFilter[]) => Promise<void>
  executeBulk: (action: MyIssuesBulkAction, issueIds: string[], value?: string) => Promise<MyIssuesRowData[] | void>
  estimateDrill?: (rows: MyIssuesRowData[], value: number) => Promise<Iterable<string>>
  optimisticBulk?: (action: MyIssuesBulkAction, issues: MyIssuesRowData[], value?: string) => MyIssuesRowData[]
}

export interface MyIssuesControllerOptions {
  workspaceSlug: string
  initialView: MyIssuesView
  initialGroups: MyIssuesGroupData[]
  initialDisplay: MyIssuesDisplayOptions
  initialFilters?: MyIssuesAppliedFilter[]
  adapter: MyIssuesControllerAdapter
  drillRows?: MyIssuesRowData[]
  /** Workspace context for status order, cycle and release groupings. */
  groupingContext?: IssueGroupingContext
  pagedDisplay?: { data: BootstrapData; groupsForIssues: (issues: Issue[], hierarchy: Issue[], showTree: boolean) => MyIssuesGroupData[] }
}

export function myIssuesMembership(view: MyIssuesView, data: BootstrapData): IssueQueryAstNode {
  const viewerId = data.viewer.id
  const membership = { field: { assigned: 'assignee', created: 'creator', subscribed: 'subscribers', activity: 'myActivity', shared: 'sharedWith' }[view], values: [viewerId] }
  if (view !== 'shared') return membership
  const memberTeams = new Set(data.teamMembers.filter(member => member.userId === viewerId).map(member => member.teamId))
  const sharedTeams = data.teams.filter(team => team.private && !memberTeams.has(team.id)).map(team => team.id)
  return sharedTeams.length ? { or: [membership, { and: [{ field: 'team', values: sharedTeams }, { field: 'sharedWith', operator: 'isNotEmpty' }] }] } : membership
}

export function useMyIssuesController({ workspaceSlug, initialView, initialGroups, initialDisplay, initialFilters = [], adapter, drillRows, groupingContext, pagedDisplay }: MyIssuesControllerOptions) {
  const [view, setView] = useState(initialView)
  const [groups, setGroups] = useState(initialGroups)
  const [filters, setFilters] = useState(() => readFilters(workspaceSlug, initialView, initialFilters, groupingContext?.data?.teams))
  const [display, setDisplay] = useState(() => readDisplay(workspaceSlug, initialView, initialDisplay))
  const [detailsOpen, setDetailsOpenState] = useState(() => readBoolean(`${workspaceSlug}:my-issues:details-open`, false))
  const [detailsWidth, setDetailsWidthState] = useState(() => readNumber(`${workspaceSlug}:my-issues:details-width`, 350))
  const [displaySaveState, setDisplaySaveState] = useState<'idle' | 'saving' | 'saved' | 'error'>('idle')
  const [filterSaveState, setFilterSaveState] = useState<'idle' | 'saving' | 'saved' | 'error'>('idle')
  const [bulkLoading, setBulkLoading] = useState(false)
  const [bulkError, setBulkError] = useState<string>()
  const displayRequest = useRef(0)
  const data = pagedDisplay?.data
  const groupsForIssues = pagedDisplay?.groupsForIssues
  const membership = data ? myIssuesMembership(view, data) : undefined
  const showAllSubIssues = Boolean(membership && display.nestedSubIssues && display.showSubIssues && !drillRows)
  // "Show all" includes relatives outside the tab's membership. Keep cursor
  // pagination for flat workspaces and load the tab's tree only when needed.
  const hierarchyGroups = useIssueRecordGroups(data, showAllSubIssues && membership ? {
    groupBy: 'none',
    filter: { and: [membership, { or: [{ field: 'parent', operator: 'isNotEmpty' }, { field: 'hasSubIssues', operator: 'isNotEmpty' }] }] },
  } : undefined)
  const showTree = Boolean(hierarchyGroups?.some(group => group.count > 0))
  const useScopedDisplay = Boolean(pagedDisplay && !drillRows && (showTree || needsScopedIssueDisplay(display)))
  const day = useLocalDay(useScopedDisplay && !showTree && filters.some(filter => ['dates', 'releases', 'ai', 'advanced'].includes(filter.field)))
  const cutoff = useDepsSnapshot([day, display, filters, view, workspaceSlug, JSON.stringify(membership)], Date.now)
  const scopedDisplay = useScopedIssueRecords(data, {
    archived: display.showArchived ? 'all' : 'false',
    includeViewerActivity: view === 'activity' || display.ordering === 'myActivity' || display.grouping === 'activityDate' || display.subGrouping === 'activityDate' || display.properties.has('myActivity') || undefined,
    filter: data && membership && !showTree ? { and: [issueFiltersToQueryAst(filters, { data, now: cutoff }), membership] } : membership,
  }, undefined, useScopedDisplay, showTree ? 'tree' : true)
  const incomingGroups = useMemo(() => useScopedDisplay && groupsForIssues ? groupsForIssues(scopedDisplay.issues, scopedDisplay.hierarchy, showTree) : initialGroups, [useScopedDisplay, groupsForIssues, scopedDisplay.issues, scopedDisplay.hierarchy, initialGroups, showTree])
  const [seenInitialGroups, setSeenInitialGroups] = useState(incomingGroups)
  if (seenInitialGroups !== incomingGroups) {
    setSeenInitialGroups(incomingGroups)
    setGroups(incomingGroups)
  }
  const visibleGroups = useMemo(() => projectGroups(drillRows ? [{ id: 'insights', label: 'Issues', issues: drillRows }] : !pagedDisplay || showTree ? applyFilters(groups, filters, groupingContext) : groups, display, groupingContext), [display, filters, groups, drillRows, groupingContext, pagedDisplay, showTree])
  const visibleSelection = useMyIssuesSelection(visibleGroups, !pagedDisplay || useScopedDisplay)
  const summary = useMemo(() => deriveSummary(visibleGroups), [visibleGroups])
  const counts = useMemo(() => ({ [view]: new Set(visibleGroups.flatMap(group => group.issues.map(issue => issue.id))).size }) as Partial<Record<MyIssuesView, number>>, [view, visibleGroups])

  const changeView = (next: MyIssuesView) => {
    if (next === view) return
    setView(next)
    visibleSelection.clearSelection()
    adapter.navigate(myIssuesViewHref(workspaceSlug, next))
  }

  const changeDisplay = useCallback((next: MyIssuesDisplayOptions) => {
    setDisplay(next)
    writeDisplay(workspaceSlug, view, next)
    setDisplaySaveState('saving')
    const request = ++displayRequest.current
    adapter.persistDisplay(view, next).then(() => { if (request === displayRequest.current) setDisplaySaveState('saved') }).catch(() => { if (request === displayRequest.current) setDisplaySaveState('error') })
  }, [adapter, view, workspaceSlug])

  const setDetailsOpen = useCallback((open: boolean) => {
    setDetailsOpenState(open)
    writeValue(`${workspaceSlug}:my-issues:details-open`, String(open))
  }, [workspaceSlug])

  const setDetailsWidth = useCallback((width: number) => {
    setDetailsWidthState(width)
    writeValue(`${workspaceSlug}:my-issues:details-width`, String(width))
  }, [workspaceSlug])

  const saveFilters = async () => {
    if (!adapter.persistFilters) return
    setFilterSaveState('saving')
    try { await adapter.persistFilters(view, filters); writeFilters(workspaceSlug, view, filters); setFilterSaveState('saved') } catch { setFilterSaveState('error') }
  }

  const executeBulk = async (action: MyIssuesBulkAction, value?: string, remove?: () => Promise<void | null>) => {
    const issues = visibleSelection.selectedIssues
    if (!issues.length || bulkLoading) return
    if (remove) {
      setBulkLoading(true)
      try { if (await remove().catch(() => null) !== null) visibleSelection.finishBulk() }
      finally { setBulkLoading(false) }
      return
    }
    const snapshot = groups
    setBulkLoading(true); setBulkError(undefined)
    if (adapter.optimisticBulk) setGroups(replaceIssues(groups, adapter.optimisticBulk(action, issues, value)))
    try {
      if (drillRows && action === 'estimate' && value && adapter.estimateDrill) {
        return visibleSelection.finishBulk(await adapter.estimateDrill(issues, Number(value)))
      }
      const saved = await adapter.executeBulk(action, issues.map(issue => issue.id), value)
      if (saved) setGroups(current => replaceIssues(current, saved))
      visibleSelection.finishBulk()
    } catch (error) {
      if (error instanceof ApiError && error.code === 'VERSION_CONFLICT' && Array.isArray(error.current)) return
      setGroups(snapshot)
      setBulkError(error instanceof Error ? error.message : 'Could not update selected issues')
    } finally { setBulkLoading(false) }
  }

  return {
    view, groups, visibleGroups, filters, display, detailsOpen, detailsWidth, summary, counts, scopedDisplay, useScopedDisplay, showTree,
    selectedIds: visibleSelection.selectedIds, selectedIssues: visibleSelection.selectedIssues,
    previewIssue: visibleSelection.previewIssue, displaySaveState, filterSaveState, bulkLoading, bulkError,
    viewHref: (next: MyIssuesView) => myIssuesViewHref(workspaceSlug, next),
    changeView, changeDisplay, replaceGroups: setGroups, setDetailsOpen, setDetailsWidth,
    addFilter: (filter: MyIssuesAppliedFilter) => { setFilters(current => { const next = [...current, filter]; writeFilters(workspaceSlug, view, next); return next }); setFilterSaveState('idle') },
    toggleFilter: (field: MyIssuesAppliedFilter['field'], fieldLabel: string, option: { id: string; label: string; color?: string }) => { setFilters(current => { const next = toggleFilterOption(current, field, fieldLabel, option); writeFilters(workspaceSlug, view, next); return next }); setFilterSaveState('idle') },
    changeFilterOperator: (id: string, operator: MyIssuesFilterOperator) => { setFilters(current => { const next = updateFilterOperator(current, id, operator); writeFilters(workspaceSlug, view, next); return next }); setFilterSaveState('idle') },
    changeFilterValues: (id: string, options: { id: string; label: string; color?: string }[]) => { setFilters(current => { const next = updateFilterValues(current, id, options); writeFilters(workspaceSlug, view, next); return next }); setFilterSaveState('idle') },
    setFilterTree: (id: string, tree: NonNullable<MyIssuesAppliedFilter['tree']>) => { setFilters(current => { const next = current.map(filter => filter.id === id ? { ...filter, tree } : filter); writeFilters(workspaceSlug, view, next); return next }); setFilterSaveState('idle') },
    removeFilter: (id: string) => { setFilters(current => { const next = current.filter(filter => filter.id !== id); writeFilters(workspaceSlug, view, next); return next }); setFilterSaveState('idle') },
    clearFilters: () => { setFilters([]); writeFilters(workspaceSlug, view, []); setFilterSaveState('idle') }, saveFilters,
    pruneIssue: visibleSelection.pruneIssue, selectIssue: visibleSelection.selectIssue, selectIssues: visibleSelection.selectIssues, clearSelection: visibleSelection.clearSelection,
    openPreview: visibleSelection.openPreview, closePreview: visibleSelection.closePreview,
    finishBulk: visibleSelection.finishBulk, executeBulk, clearBulkError: () => setBulkError(undefined),
  }
}

export function myIssuesViewHref(workspaceSlug: string, view: MyIssuesView) { return `/${workspaceSlug}/my-issues/${view}` }

function applyFilters(groups: MyIssuesGroupData[], filters: MyIssuesAppliedFilter[], context?: IssueGroupingContext) {
  // A Status value matches its whole status group (the same status in another team's workflow).
  const statusGroups = context?.data?.states.length && context.data.teams ? statusGroupIndex(context.data) : undefined
  const now = Date.now()
  return groups.map(group => ({ ...group, issues: group.issues.filter(issue => filters.every(filter => matchesExplorerFilter(issue, filter, now, statusGroups))) })).filter(group => group.issues.length)
}

function projectGroups(groups: MyIssuesGroupData[], display: MyIssuesDisplayOptions, context?: IssueGroupingContext): MyIssuesGroupData[] {
  // Rows can appear in several source groups (for example multi-label); project each issue once.
  const seen = new Set<string>()
  let issues = groups.flatMap(group => group.issues).filter(issue => !seen.has(issue.id) && Boolean(seen.add(issue.id)))
  if (!display.nestedSubIssues) issues = issues.filter(issue => issue.viewMatch !== false)
  return buildIssueGroups(issues, display, context)
}

function displayKey(workspace: string, view: MyIssuesView) { return `${workspace}:my-issues:${view}:display` }
function filterKey(workspace: string, view: MyIssuesView) { return `${workspace}:my-issues:${view}:filters` }
function readDisplay(workspace: string, view: MyIssuesView, fallback: MyIssuesDisplayOptions): MyIssuesDisplayOptions {
  try {
    const raw = globalThis.localStorage?.getItem(displayKey(workspace, view))
    if (!raw) return fallback
    const value = JSON.parse(raw) as Omit<MyIssuesDisplayOptions, 'properties'> & { properties?: MyIssuesDisplayOptions['properties'] | string[] }
    const properties = Array.isArray(value.properties) ? value.properties.filter(isDisplayProperty) : [...fallback.properties]
    return { ...fallback, ...value, layout: value.grouping === 'focus' ? 'list' : value.layout, properties: new Set<MyIssuesProperty>(properties) }
  } catch { return fallback }
}
function writeDisplay(workspace: string, view: MyIssuesView, value: MyIssuesDisplayOptions) {
  writeValue(displayKey(workspace, view), JSON.stringify({ ...value, properties: [...value.properties] }))
}
function readFilters(workspace: string, view: MyIssuesView, fallback: MyIssuesAppliedFilter[], teams?: readonly { id: string; name: string }[]): MyIssuesAppliedFilter[] {
  try {
    const value = JSON.parse(globalThis.localStorage?.getItem(filterKey(workspace, view)) ?? 'null')
    if (!Array.isArray(value)) return fallback
    let repaired = false
    const filters = value.filter(isAppliedFilter).map(filter => {
      // The old Teams summary handler stored a team ID as a Priority value.
      const team = filter.field === 'priority' && !/^[0-4]$/.test(filter.value) ? teams?.find(team => team.id === filter.value) : undefined
      if (!team) return filter
      repaired = true
      return { ...filter, field: 'team' as const, fieldLabel: 'Team', valueLabel: team.name }
    })
    const normalized = consolidateFilters(normalizeStoredFilters(filters))
    if (repaired) writeFilters(workspace, view, normalized)
    return normalized
  } catch { return fallback }
}
function writeFilters(workspace: string, view: MyIssuesView, value: MyIssuesAppliedFilter[]) { writeValue(filterKey(workspace, view), JSON.stringify(value)) }
function isAppliedFilter(value: unknown): value is MyIssuesAppliedFilter {
  if (!value || typeof value !== 'object') return false
  const filter = value as Partial<MyIssuesAppliedFilter>
  return typeof filter.id === 'string' && typeof filter.field === 'string' && typeof filter.fieldLabel === 'string' && (filter.operator === 'is' || filter.operator === 'isNot') && typeof filter.value === 'string' && typeof filter.valueLabel === 'string'
}
function readBoolean(key: string, fallback: boolean) { try { const value = globalThis.localStorage?.getItem(key); return value == null ? fallback : value === 'true' } catch { return fallback } }
function readNumber(key: string, fallback: number) { try { const value = Number(globalThis.localStorage?.getItem(key)); return Number.isFinite(value) && value > 0 ? value : fallback } catch { return fallback } }
function writeValue(key: string, value: string) { try { globalThis.localStorage?.setItem(key, value) } catch { /* Persistence is best-effort in private browsing. */ } }
function isDisplayProperty(value: unknown): value is MyIssuesProperty { return typeof value === 'string' && DISPLAY_PROPERTIES.has(value as MyIssuesProperty) }
const DISPLAY_PROPERTIES = new Set<MyIssuesProperty>(['id', 'status', 'assignee', 'priority', 'project', 'cycle', 'dueDate', 'milestone', 'sla', 'estimate', 'release', 'labels', 'links', 'customers', 'customerRevenue', 'timeInStatus', 'myActivity', 'created', 'updated', 'pullRequests'])
function replaceIssues(groups: MyIssuesGroupData[], replacements: MyIssuesRowData[]) {
  const byId = new Map(replacements.map(issue => [issue.id, issue]))
  return groups.map(group => ({ ...group, issues: group.issues.map(issue => byId.get(issue.id) ?? issue) }))
}
function deriveSummary(groups: MyIssuesGroupData[]): MyIssuesDetailsSummary {
  const issues = groups.flatMap(group => group.issues)
  return {
    labels: countItems(issues.flatMap(issue => issue.labels ?? []).map(item => ({ id: item.id, label: item.name, color: item.color }))),
    priority: countItems(issues.map(issue => ({ id: String(issue.priority), label: ['No priority', 'Urgent', 'High', 'Medium', 'Low'][issue.priority] }))),
    projects: countItems(issues.filter(issue => issue.project).map(issue => ({ id: issue.project!.id, label: issue.project!.name, color: issue.project!.color }))),
    teams: countItems(issues.filter(issue => issue.teamId).map(issue => ({ id: issue.teamId!, label: issue.teamName ?? issue.teamId! }))),
  }
}
function countItems(items: Omit<MyIssuesSummaryItem, 'count'>[]) {
  const values = new Map<string, MyIssuesSummaryItem>()
  for (const item of items) values.set(item.id, { ...item, count: (values.get(item.id)?.count ?? 0) + 1 })
  return [...values.values()].sort((a, b) => b.count - a.count || a.label.localeCompare(b.label))
}
