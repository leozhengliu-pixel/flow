import { sessionWrite } from '@/lib/api-client'
import { useBulkChoices } from '@/lib/issue-label-choices'
import { isIssueChoice } from '@/lib/labels'
import { useRowPickerOptions } from '@/components/issue-explorer/use-row-picker-options'
import { useCallback, useEffect, useMemo, useRef, useState, type ReactNode } from 'react'
import { IssueRowActionsProvider } from './issue-row-actions'
import { availableIssueGroupings, unavailableDisplayProperties } from './display-property-availability'
import { useDesktopLayout } from '@/hooks/use-desktop-layout'
import { useStableCallback } from '@/hooks/use-latest-ref'
import { useDepsSnapshot } from '@/hooks/use-deps-snapshot'
import { focusCasesKey, groupSummaries, labelGroupOptions, pagedDisplayQuery, showDrillMatches, type IssueGroupSummary } from '@/components/issue-explorer/issue-grouping'
import { boundedIssueSequence } from '@/lib/navigation-context'
import { inaccessible } from '@/lib/realtime-entity-sync'
import { ISSUE_QUERY_INVALIDATED, type IssueQueryInvalidation } from '@/components/issue-explorer/paged-issue-invalidation'
import { PagedIssueList } from '@/components/issue-explorer/paged-issue-list'
import { issueFiltersToQueryAst } from './my-issues-filter-types'
import type { BootstrapData, Issue, IssueUpdateInput } from '@/types/flow'
import type { IssueConversionKind } from '@/components/issue/issue-options-menu'
import { MyIssuesBulkActionBar, type MyIssuesBulkAction, type MyIssuesBulkActionOption } from './my-issues-bulk-action-bar'
import { MyIssuesDetailsPane, type MyIssuesSummaryItem, type MyIssuesSummaryTab } from './my-issues-details-pane'
import { MyIssuesFilterBar, type MyIssuesAppliedFilter } from './my-issues-filter-bar'
import { MyIssuesAssignedEmpty } from './my-issues-assigned-empty'
import { MyIssuesList, type MyIssuesContextAction, type MyIssuesCreateContext, type MyIssuesEditableProperty, type MyIssuesGroupData, type MyIssuesRowData } from './my-issues-list'
import { defaultMyIssuesDisplayOptions, desktopDisplayDefaults, issueDisplayEqual } from './my-issues-display-defaults'
import { MyIssuesSurface, type MyIssuesDisplayOptions, type MyIssuesFilterKey, type MyIssuesFilterOption, type MyIssuesView } from './my-issues-surface'
import { myIssuesMembership, useMyIssuesController } from './use-my-issues-controller'
import { assigneeUpdate } from '@/lib/agent-members'
import { workflowStatusOptions } from '@/lib/team-workflow'
import { createExplorerRowCache, explorerUpdateForProperty, explorerBulkOptions, applyExplorerFilters, deleteIssueSelection, executeExplorerBulkAction, explorerBoardGroupUpdate, explorerDueDateOptions as dueDateOptions, explorerEstimateBulkOptions, teamEstimateChanges, explorerPropertyOptions, cycleChipName, issueToExplorerRow } from '@/components/issue-explorer/issue-explorer-model'
import { useI18n } from '@/i18n/i18n'
import { InsightHiddenNotice, SavedViewInsightsPanel, type SavedViewInsightsConfig } from '@/components/issue-explorer/saved-view-panels'
import { IssueBoard } from '@/components/issue-explorer/issue-board'
import type { SavedView } from '@/types/flow'
import { confirmAction } from '@/components/ui/action-dialog-service'
import { fetchIssueRecord } from '@/lib/api'
import { toast } from '@/lib/toast'
import { IssuesSplitLayout, IssueViewSplitPage } from '@/components/issues-split-view'
import { MyIssuesSummaryCard } from './my-issues-summary-card'
import { useIssueViewSummary } from './use-issue-view-summary'
import { AdvancedFilterChip } from '@/components/issue-explorer/advanced-filter-editor'
import { createAdvancedFilter } from '@/components/issue-explorer/advanced-filter'

export interface MyIssuesPageProps {
  data: BootstrapData
  windowedList?: boolean
  initialView?: MyIssuesView
  loading?: boolean
  error?: string
  workspaceSlug?: string
  onClearError?: () => void
  onCreateIssue?: (context?: MyIssuesCreateContext) => void
  onDeleteIssues: (issueIds: string[], versions?: Record<string, number>) => Promise<void>
  onNavigateView?: (view: MyIssuesView, href: string) => void
  onOpenIssue: (issue: Issue, sequence?: string[]) => void
  onOpenSidebar?: () => void
  /** Full issue view for the split layout / preview pane. */
  renderIssuePreview?: (issue: Issue, onClose: () => void) => ReactNode
  onPersistDisplay?: (view: MyIssuesView, options: MyIssuesDisplayOptions) => Promise<void>
  onPersistFilters?: (view: MyIssuesView, filters: MyIssuesAppliedFilter[]) => Promise<void>
  onUpdateIssue: (issueId: string, input: IssueUpdateInput) => Promise<Issue>
  onUpdateIssues: (issueIds: string[], input: IssueUpdateInput, rows?: Pick<Issue, 'id' | 'version'>[]) => Promise<Issue[]>
  onConvertIssue?: (issue: Issue, kind: IssueConversionKind) => Promise<void>
}

const FILTER_LABELS: Partial<Record<MyIssuesFilterKey, string>> = { ai:'AI filter',advanced:'Advanced filter',status:'Status',assignee:'Assignee',agent:'Agent',agentSession:'Agent Session',creator:'Creator',priority:'Priority',labels:'Labels',relations:'Relations',triageIntelligence:'Triage Intelligence',suggestedLabel:'Suggested label',dates:'Dates',projectMilestone:'Project milestone',project:'Project',projectProperties:'Project properties',initiative:'Initiative',cycle:'Cycle',addedToCycle:'Added to cycle',releases:'Releases',customers:'Customers',subscribers:'Subscribers',externalSource:'External source',autoClosed:'Auto-closed',content:'Content',links:'Links',template:'Template' }

export function MyIssuesPage({ data, windowedList, initialView = 'assigned', loading = false, error, workspaceSlug = data.workspace.urlKey, onClearError, onCreateIssue, onDeleteIssues, onNavigateView, onOpenIssue, onOpenSidebar, renderIssuePreview, onPersistDisplay, onPersistFilters, onUpdateIssue, onUpdateIssues, onConvertIssue }: MyIssuesPageProps) {
  const { t } = useI18n()
  const [collapsedGroups, setCollapsedGroups] = useState<Set<string>>(new Set())
  const [projectedView, setProjectedView] = useState(initialView)
  const [pagedIssues, setPagedIssues] = useState<Issue[]>([])
  const [pagedPreview, setPagedPreview] = useState<Issue>()
  const [pagedTotal, setPagedTotal] = useState<number>()
  const [pagedGroups, setPagedGroups] = useState<IssueGroupSummary[]>([])
  const [filterOpenSignal, setFilterOpenSignal] = useState(0)
  const [openAdvancedId, setOpenAdvancedId] = useState<string>()
  const [insightsOpen,setInsightsOpen]=useState(false)
  const [drillSnapshot, setDrillRows] = useState<MyIssuesRowData[]>()
  const projectDrill = useMemo(() => {
    const rows = new Map(drillSnapshot?.map(row => [row.id, row]))
    const project = createExplorerRowCache((issue, hierarchy, data) => {
      const row = rows.get(issue.id)!
      const updated = issueToExplorerRow(issue, workspaceSlug, hierarchy, data)
      return { ...updated, viewMatch: row.viewMatch, myActivityAt: updated.myActivityAt ?? row.myActivityAt }
    })
    return (data: BootstrapData) => {
      if (!drillSnapshot?.length) return drillSnapshot
      const newer = data.issues.filter(issue => {
        const row = rows.get(issue.id)
        return row && issue.team.id === row.teamId && (issue.version ?? 0) > (row.version ?? 0)
      })
      const projected = new Map(project(newer, data).map(row => [row.id, row]))
      return drillSnapshot.map(row => projected.get(row.id) ?? row)
    }
  }, [drillSnapshot, workspaceSlug])
  const drillRows = useMemo(() => projectDrill(data), [data, projectDrill])
  const [insightsConfig,setInsightsConfig]=useState<Record<string,unknown>>(()=>readInsights(`${workspaceSlug}:my-issues:${initialView}:insights`))
  const [previewIssueId, setPreviewIssueId] = useState<string>()
  const [mutationErrors, setMutationErrors] = useState<Map<string, string>>(new Map())
  // The query snapshots below read the latest bootstrap data but rebuild only when filters/view change, not on every data refresh (which would refetch the paged list).
  const mutationSequence = useRef(new Map<string, number>())
  const mutationQueues = useRef(new Map<string, Promise<Issue>>())
  const retryUpdates = useRef(new Map<string, IssueUpdateInput>())
  const sourceIssues = useMemo(() => data.issueCollectionPaged ? pagedIssues : issuesForView(data, projectedView), [data, projectedView, pagedIssues])
  const sourceIssueIds = useMemo(() => new Set(sourceIssues.map(issue => issue.id)), [sourceIssues])
  const hierarchyIssues = useMemo(() => data.issueCollectionPaged ? sourceIssues : issuesWithHierarchyContext(sourceIssues, data.issues), [data.issueCollectionPaged, data.issues, sourceIssues])
  const pagedRows = useMemo(() => createMyIssuesRowCache(workspaceSlug), [workspaceSlug])
  const scopedRows = useMemo(() => createMyIssuesRowCache(workspaceSlug), [workspaceSlug])
  const initialGroups = useMemo(() => groupIssues(hierarchyIssues, workspaceSlug, data, sourceIssueIds,
    data.issueCollectionPaged ? pagedRows(hierarchyIssues, data) : undefined), [data, hierarchyIssues, pagedRows, sourceIssueIds, workspaceSlug])
  const groupsForIssues = useCallback((issues: Issue[], hierarchy: Issue[], showTree: boolean) => {
    const rows = showTree ? issuesWithHierarchyContext(issues, hierarchy) : issues
    const snapshot = { ...data, issues: hierarchy }
    return groupIssues(rows, workspaceSlug, snapshot, new Set(issues.map(issue => issue.id)), scopedRows(rows, snapshot))
  }, [workspaceSlug, data, scopedRows])
  const pagedDisplay = useMemo(() => data.issueCollectionPaged ? { data, groupsForIssues } : undefined, [data, groupsForIssues])
  const groupingContext = useMemo(() => ({ data }), [data])
  const desktop = useDesktopLayout()
  const displayDefaults = useMemo(() => desktop ? { ...defaultMyIssuesDisplayOptions, ...desktopDisplayDefaults() } : defaultMyIssuesDisplayOptions, [desktop])
  const controller = useMyIssuesController({
    drillRows,
    workspaceSlug,
    initialView,
    initialGroups,
    initialDisplay: displayDefaults,
    groupingContext,
    pagedDisplay,
    adapter: {
      navigate: href => onNavigateView?.(viewFromHref(href), href),
      persistDisplay: (view, options) => onPersistDisplay?.(view, options) ?? Promise.resolve(),
      persistFilters: onPersistFilters,
      estimateDrill: async (rows, value) => {
        const selected = new Map(rows.map(row => [row.id, row]))
        const changes = teamEstimateChanges(data, [...selected.values()], value)
        const versions = rows.filter((row): row is MyIssuesRowData & { version: number } => row.version !== undefined)
          .map(({ id, teamId, version }) => {
            const latest = issuesById.get(id)
            return { id, version: latest && latest.team.id === teamId ? Math.max(version, latest.version ?? 0) : version }
          })
        const results = await Promise.allSettled(changes.map(({ ids, estimate }) => onUpdateIssues(ids, { estimate }, versions)))
        for (const result of results) if (result.status === 'fulfilled') for (const issue of result.value) selected.delete(issue.id)
        if (selected.size) toast.error(t('Could not update estimates ({count} failed)').replace('{count}', () => String(selected.size)))
        return selected.keys()
      },
      executeBulk: async (action, ids, value) => (await executeExplorerBulkAction({ action, ids, value, data, issuesById, onUpdateIssue, onUpdateIssues: bulkUpdate, onDeleteIssues }))?.map(issue => toRow(issue, workspaceSlug, data, issueMatchesView(issue, data, projectedView))),
    },
  })
  const usesPagedList = data.issueCollectionPaged && !controller.useScopedDisplay && !drillRows
  const issueRecords = controller.showTree ? controller.scopedDisplay.hierarchy : controller.useScopedDisplay ? controller.scopedDisplay.issues : sourceIssues
  const issuesById = new Map([...issueRecords, ...data.issues].map(issue => [issue.id, issue]))
  const bulkUpdate = data.issueCollectionPaged ? (ids: string[], input: IssueUpdateInput) => onUpdateIssues(ids, input, issueRecords) : onUpdateIssues
  const { pickerOptions, rowOptions, filterOptions } = useRowPickerOptions(data, issueRecords)
  // Focus buckets depend on the current cycles, triage teams and SLA risk: the query changes only when they do.
  const focusKey = focusCasesKey(controller.display, data)
  const defaultLabelGroupId = labelGroupOptions(data)[0]?.id
  const membership = myIssuesMembership(projectedView, data)
  const membershipKey = JSON.stringify(membership)
  const myIssuesPagedQuery = useDepsSnapshot([controller.display, controller.filters, membershipKey, projectedView, focusKey, defaultLabelGroupId], () => {
    const { sort, direction, groupBy, groupCases, labelGroupId, archived, conditions } = pagedDisplayQuery(controller.display, Date.now(), [], focusKey ? data : undefined, defaultLabelGroupId)
    return { archived, groupBy, groupCases, labelGroupId, sort, direction, includeViewerActivity: projectedView === 'activity' || controller.display.properties.has('myActivity') || undefined, filter: { and: [issueFiltersToQueryAst(controller.filters, { data }), membership, ...conditions] } }
  })
  const summaryQuery = usesPagedList && controller.detailsOpen && !previewIssueId ? myIssuesPagedQuery : undefined
  const remoteSummary = useIssueViewSummary(data, summaryQuery)
  const summaryLoading = Boolean(summaryQuery && !remoteSummary)
  const summary = remoteSummary ?? controller.summary

  const addFilter = (field: MyIssuesFilterKey, option?: MyIssuesFilterOption) => {
    const fieldLabel = field === 'team' ? 'Team' : FILTER_LABELS[field]
    if (!fieldLabel || !option) return
    controller.addFilter({ id: `${field}-${option.id}-${Date.now()}`, field, fieldLabel, operator: 'is', value: option.id, valueLabel: option.label, color: option.color })
  }
  const savedRow = useStableCallback((issue: Issue) => toRow(issue, workspaceSlug, data, issueMatchesView(issue, data, projectedView)))
  const bulkChoices = useBulkChoices(), latestBulk = useRef(0)
  const updateOne = async (row: MyIssuesRowData, input: IssueUpdateInput) => {
    if (isIssueChoice(input)) return onUpdateIssue(row.id, input)
    const sequence = (mutationSequence.current.get(row.id) ?? 0) + 1
    mutationSequence.current.set(row.id, sequence)
    retryUpdates.current.set(row.id, input)
    const snapshot = row
    controller.replaceGroups(current => replaceRow(current, optimisticRow(row, input, data)))
    setMutationErrors(current => withoutKey(current, row.id))
    const prior = mutationQueues.current.get(row.id)
    const request = (prior ? prior.catch(() => undefined) : Promise.resolve()).then(sessionWrite(() => onUpdateIssue(row.id, input)))
    mutationQueues.current.set(row.id, request)
    try {
      const updated = await request
      if (mutationSequence.current.get(row.id) === sequence) {
        const confirmed = savedRow(updated)
        controller.replaceGroups(current => replaceRow(current, confirmed))
        retryUpdates.current.delete(row.id)
      }
      return updated
    } catch (failure) {
      if (mutationSequence.current.get(row.id) === sequence) {
        controller.replaceGroups(current => replaceRow(current, snapshot))
        setMutationErrors(current => withKey(current, row.id, failure instanceof Error ? failure.message : 'Could not update issue'))
      }
      throw failure
    } finally {
      if (mutationQueues.current.get(row.id) === request) mutationQueues.current.delete(row.id)
    }
  }
  const changeProperty = (row: MyIssuesRowData, property: MyIssuesEditableProperty, value: string | string[]) => {
    const update = explorerUpdateForProperty(property, value)
    if (update) void updateOne(row, update).catch(() => undefined)
  }
  const contextAction = async (row: MyIssuesRowData, action: MyIssuesContextAction, value?: string) => {
    if (action === 'delete') {
      if (await confirmAction(`Delete ${row.identifier}?`,{description:'This cannot be undone.',confirmLabel:'Delete'})) await onDeleteIssues([row.id])
      return
    }
    if (action === 'copy' || action === 'copyUrl') { await navigator.clipboard.writeText(`${location.origin}${row.href ?? issueUrl(workspaceSlug, row.identifier)}`); return }
    if (action === 'copyId') { await navigator.clipboard.writeText(row.identifier); return }
    if (action === 'copyTitle') { await navigator.clipboard.writeText(row.title); return }
    const update = updateForAction(action, value)
    if (update) await updateOne(row, update)
  }
  const moveIssue = (row: MyIssuesRowData, sourceGroupId: string, targetGroupId: string, targetIndex: number) => {
    const targetGroup = controller.visibleGroups.find(group => group.id === targetGroupId)
    if (!targetGroup) return
    const targetIssues = targetGroup.issues.filter(issue => issue.id !== row.id)
    const before = targetIssues[targetIndex]
    const after = targetIssues[targetIndex - 1]
    const sortOrder = before
      ? (before.sortOrder ?? 0) - 1
      : after
        ? (after.sortOrder ?? 0) + 1
        : (row.sortOrder ?? 0)
    const grouping = controller.display.grouping
    const groupUpdate = sourceGroupId === targetGroupId ? {} : explorerBoardGroupUpdate(row, grouping, targetGroupId, data, controller.display.labelGroupId)
    if (!Object.keys(groupUpdate).length && sourceGroupId !== targetGroupId) return
    const update: IssueUpdateInput = { ...groupUpdate, sortOrder }
    if (isIssueChoice(update)) return void onUpdateIssue(row.id, update).catch(() => {})
    const snapshot = controller.groups
    const optimistic = optimisticRow(row, update, data)
    controller.replaceGroups(current => reorderMyIssuesGroups(current, optimistic, grouping, targetGroupId, targetIndex))
    void onUpdateIssue(row.id, update).then(updated => {
      controller.replaceGroups(current => reorderMyIssuesGroups(current, toRow(updated, workspaceSlug, data, issueMatchesView(updated, data, projectedView)), grouping, targetGroupId, targetIndex))
    }).catch(() => controller.replaceGroups(() => snapshot))
  }
  const summaryFilter = (tab: MyIssuesSummaryTab, item: MyIssuesSummaryItem) => {
    const field = tab === 'labels' ? 'labels' : tab === 'projects' ? 'project' : tab === 'teams' ? 'team' : 'priority'
    addFilter(field, { id: item.id, label: item.label, color: item.color })
  }
  const displayedGroups = controller.visibleGroups
  // Empty status columns come from the shared grouping engine (showEmptyGroups).
  const boardGroups = displayedGroups
  const allInsightRows=useMemo(()=>insightsOpen?applyExplorerFilters(issuesForView(data,projectedView,true),controller.filters,data).map(issue=>issueToExplorerRow(issue,workspaceSlug,data.issues,data)):[],[controller.filters,data,insightsOpen,projectedView,workspaceSlug])
  const insightRows = useMemo(() => allInsightRows.filter(row => !row.archivedAt), [allInsightRows])
  const insightQuery = useDepsSnapshot([controller.filters, membershipKey, myIssuesPagedQuery.includeViewerActivity, data.projects, data.labels, data.releases, data.states, data.teams, data.teamSettings, data.users, data.viewer.id], () => (now: number) => ({
    includeViewerActivity: myIssuesPagedQuery.includeViewerActivity,
    filter: { and: [issueFiltersToQueryAst(controller.filters, { data, now }), membership] },
  }))
  const insightsView:SavedView={id:`my-issues-${controller.view}`,name:({assigned:'Assigned to me',created:'Created by me',subscribed:'Subscribed',activity:'Activity',shared:'Shared with me'} as const)[controller.view],description:'',resource:'issues',scope:'personal',ownerId:data.viewer.id,view:'all',filters:controller.filters,display:{},insights:insightsConfig,createdAt:'',updatedAt:''}
  const split = controller.display.layout === 'split'
  const listGroups = useMemo(() => displayedGroups.filter(group => !controller.display.hiddenGroupIds.includes(group.id) && !controller.display.hiddenGroupIds.includes(group.parentGroupId ?? '')), [displayedGroups, controller.display.hiddenGroupIds])
  const splitRowIds = useMemo(() => listGroups.flatMap(group => group.issues.map(issue => issue.id)), [listGroups])
  const [resumeDrill, setResumeDrill] = useState<string>()
  const forcedEvent = useRef<string>(undefined)
  useEffect(() => {
    if (!data.issueCollectionPaged) return
    const invalidate = (event: Event) => {
      const { workspaceKey, force, reconnect, removedIssueIds, eventId } = (event as CustomEvent<IssueQueryInvalidation>).detail
      if (workspaceKey !== workspaceSlug) return
      const removed = removedIssueIds?.includes(previewIssueId ?? resumeDrill ?? '')
      if (force && eventId && forcedEvent.current === eventId && !removed) return
      if (force) forcedEvent.current = eventId
      // Outside a drill the mounted preview verifies visibility on reconnect.
      if (!removed && (!force || reconnect && !drillSnapshot)) return
      setResumeDrill(reconnect && !removed ? previewIssueId ?? resumeDrill : undefined)
      setPreviewIssueId(undefined)
      setPagedPreview(undefined)
      if (drillSnapshot) { setDrillRows([]); setPagedIssues([]) }
    }
    window.addEventListener(ISSUE_QUERY_INVALIDATED, invalidate)
    return () => window.removeEventListener(ISSUE_QUERY_INVALIDATED, invalidate)
  }, [data.issueCollectionPaged, workspaceSlug, previewIssueId, resumeDrill, drillSnapshot])
  if (resumeDrill && (!drillRows || splitRowIds.length)) setResumeDrill(undefined)
  if (split && !usesPagedList && (!previewIssueId || !splitRowIds.includes(previewIssueId)) && splitRowIds[0]) {
    setPreviewIssueId(resumeDrill && splitRowIds.includes(resumeDrill) ? resumeDrill : splitRowIds[0])
  }
  useEffect(() => {
    if (!split || usesPagedList) return
    const onKey = (event: KeyboardEvent) => {
      if (event.metaKey || event.ctrlKey || event.altKey || (event.target instanceof Element && event.target.closest('input,textarea,[contenteditable=true],[role=textbox],[role=dialog]'))) return
      const key = event.key.toLowerCase()
      const step = key === 'j' || key === 'arrowdown' ? 1 : key === 'k' || key === 'arrowup' ? -1 : 0
      if (!step) return
      event.preventDefault()
      const next = splitRowIds[Math.max(0, Math.min(splitRowIds.length - 1, splitRowIds.indexOf(previewIssueId ?? '') + step))]
      if (next) setPreviewIssueId(next)
    }
    addEventListener('keydown', onKey)
    return () => removeEventListener('keydown', onKey)
  }, [previewIssueId, split, splitRowIds, usesPagedList])
  const splitProperties = useMemo(() => new Set([...controller.display.properties].filter(property => property === 'id' || property === 'status' || property === 'priority' || property === 'assignee')), [controller.display.properties])
  const cachedPreview = previewIssueId ? issuesById.get(previewIssueId) ?? (pagedPreview?.id === previewIssueId ? pagedPreview : undefined) : undefined
  const drillRow = split && drillRows && previewIssueId && splitRowIds.includes(previewIssueId) ? drillRows.find(row => row.id === previewIssueId) : undefined
  const loadedPreview = (cachedPreview?.version ?? 0) < (drillRow?.version ?? 0) ? undefined : cachedPreview
  const missingId = loadedPreview ? undefined : drillRow?.id
  const [drillPreview, setDrillPreview] = useState<Issue>()
  if (drillPreview && (drillPreview.id !== missingId || (drillPreview.version ?? 0) < (drillRow?.version ?? 0))) setDrillPreview(undefined)
  useEffect(() => {
    if (!missingId) return
    const request = new AbortController()
    void fetchIssueRecord(missingId, request.signal, workspaceSlug).then(issue => {
      if (!request.signal.aborted) setDrillPreview(issue)
    }).catch(error => {
      if (request.signal.aborted) return
      if (inaccessible(error)) window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: workspaceSlug, removedIssueIds: [missingId] } }))
      toast.error('Could not load issue')
    })
    return () => request.abort()
  }, [missingId, drillRow?.version, workspaceSlug])
  const previewIssue = drillRows && !drillRow ? undefined : loadedPreview ?? (drillPreview?.id === missingId ? drillPreview : undefined)
  const previewRow = previewIssue ? toRow(previewIssue, workspaceSlug, data, issueMatchesView(previewIssue, data, projectedView)) : drillRow
  const openRow = (row: MyIssuesRowData) => {
    // The issue's list position spans every visible group.
    const sequence = boundedIssueSequence(displayedGroups.flatMap(group => group.issues.map(issue => issue.id)), row.id)
    const issue = issuesById.get(row.id)
    if (controller.detailsOpen || split) {
      setPreviewIssueId(row.id)
      return
    }
    if (issue) onOpenIssue(issue, sequence)
    else void fetchIssueRecord(row.id, undefined, workspaceSlug).then(issue => onOpenIssue(issue, sequence)).catch(() => toast.error('Could not load issue'))
  }

  const myIssuesGroupings = [...availableIssueGroupings(data, 'myIssues'), ...(controller.view === 'activity' ? ['activityDate' as const] : [])]
  return <IssueRowActionsProvider value={{ data, issuesById, onUpdateIssue, onDeleteIssues, onOpenIssue: issue => onOpenIssue?.(issue), onCreateIssue, onConvertIssue }}>
    <MyIssuesSurface
      activeView={controller.view}
      detailsOpen={controller.detailsOpen}
      insightsOpen={insightsOpen}
      displayOptions={controller.display}
      displayMenuProps={{
        availableGroupings: myIssuesGroupings,
        toggles: ['triage'],
        hiddenProperties: desktop ? unavailableDisplayProperties(data, undefined, { activity: controller.view === 'activity' }) : undefined,
        phoneIssueMenu: true,
        myIssuesPhoneMenu: true,
        groups: usesPagedList ? pagedGroups : groupSummaries(displayedGroups),
        labelGroupOptions: labelGroupOptions(data),
        modified: !issueDisplayEqual(controller.display, displayDefaults),
        onReset: () => controller.changeDisplay(displayDefaults),
        resetLabel: 'Reset to default',
      }}
      filterOpenSignal={filterOpenSignal}
      filters={controller.filters}
      filterOptions={filterOptions}
      issueCountScope={controller.showTree ? undefined : { data, query: { archived: myIssuesPagedQuery.archived, filter: membership } }}
      viewCounts={usesPagedList ? { [controller.view]: pagedTotal } : controller.counts}
      viewHref={controller.viewHref}
      onDetailsOpenChange={open=>{controller.setDetailsOpen(open);if(open)setInsightsOpen(false);else setPreviewIssueId(undefined)}}
      onInsightsOpenChange={open=>{setInsightsOpen(open);if(open){controller.setDetailsOpen(false);setInsightsConfig(readInsights(`${workspaceSlug}:my-issues:${controller.view}:insights`))}}}
      onDisplayOptionsChange={controller.changeDisplay}
      onFilterSelect={addFilter}
      onAdvancedFilter={() => { const chip = createAdvancedFilter(); setOpenAdvancedId(chip.id); controller.addFilter(chip) }}
      onFilterToggle={(field, option) => { const fieldLabel = FILTER_LABELS[field]; if (fieldLabel) controller.toggleFilter(field, fieldLabel, option) }}
      onOpenSidebar={onOpenSidebar}
      onCreateIssue={onCreateIssue ? () => onCreateIssue() : undefined}
      onViewChange={view => { setProjectedView(view); controller.changeView(view) }}
      filterBar={<MyIssuesFilterBar
        filters={controller.filters}
        filterOptions={filter => filterOptions(filter.field)}
        saveState={controller.filterSaveState}
        onAdd={() => setFilterOpenSignal(value => value + 1)}
        onClear={controller.clearFilters}
        onOperatorChange={controller.changeFilterOperator}
        onRemove={controller.removeFilter}
        onSave={onPersistFilters ? controller.saveFilters : undefined}
        onValuesChange={controller.changeFilterValues}
        renderFilter={filter => filter.field === 'advanced' ? <AdvancedFilterChip key={filter.id} defaultOpen={filter.id === openAdvancedId} filter={filter} filterOptions={filterOptions} onChange={tree => controller.setFilterTree(filter.id, tree)} onOpenChange={open => { if (!open) setOpenAdvancedId(undefined) }} onRemove={() => controller.removeFilter(filter.id)}/> : undefined}
      />}
    >
      <IssuesSplitLayout
        detailsOpen={(controller.detailsOpen && Boolean(previewRow)) || split}
        aside={controller.detailsOpen && !previewRow && !split && !insightsOpen && !summaryLoading ? <MyIssuesSummaryCard summary={summary} onItemSelect={summaryFilter}/> : undefined}
        list={<>
      {usesPagedList ? <PagedIssueList
        data={data}
        onLoadedIssuesChange={setPagedIssues}
        onTotalChange={setPagedTotal}
        onGroupSummariesChange={setPagedGroups}
        layout={controller.display.layout === 'board' ? 'board' : 'list'}
        showEmptyGroups={controller.display.showEmptyGroups}
        groupOrder={controller.display.groupOrder}
        emptyGroups={displayedGroups.filter(group => !group.issues.length)}
        hiddenGroupIds={controller.display.hiddenGroupIds}
        onHideGroup={id => controller.changeDisplay({ ...controller.display, hiddenGroupIds: [...controller.display.hiddenGroupIds, id] })}
        onShowGroup={id => controller.changeDisplay({ ...controller.display, hiddenGroupIds: controller.display.hiddenGroupIds.filter(value => value !== id) })}
        onMoveIssueRecord={(issue, input) => onUpdateIssue(issue.id, input)}
        query={myIssuesPagedQuery}
        emptyState={desktop && controller.view === 'assigned' && !controller.filters.length ? <MyIssuesAssignedEmpty onCreateIssue={onCreateIssue ? () => onCreateIssue() : undefined}/> : undefined}
        collapsedGroupIds={collapsedGroups}
        displayProperties={split || (controller.detailsOpen && previewIssueId) ? splitProperties : controller.display.properties}
        nestedSubIssues={controller.display.nestedSubIssues}
        propertyOptions={pickerOptions}
        selectedIds={controller.selectedIds}
        activeIssueId={split ? previewIssueId : undefined}
        keyboardPreview={split}
        mutationErrors={mutationErrors}
        onOpenIssueRecord={split || controller.detailsOpen ? issue => { setPagedPreview(issue); setPreviewIssueId(issue.id) } : onOpenIssue}
        onCreateIssue={group => onCreateIssue?.(group.createContext)}
        onGroupCollapsedChange={(id, collapsed) => setCollapsedGroups(current => { const next = new Set(current); if (collapsed) next.add(id); else next.delete(id); return next })}
        onPropertyChange={changeProperty}
        onPruneIssue={controller.pruneIssue}
        onSelectIssue={controller.selectIssue}
        onSelectIssues={controller.selectIssues}
        onContextAction={(row, action) => { void contextAction(row, action) }}
        onRetryMutation={row => { const input = retryUpdates.current.get(row.id); if (input) void updateOne(row, input).catch(() => undefined) }}
      /> : controller.display.layout === 'board' && !controller.scopedDisplay.loading && !controller.scopedDisplay.error ? <IssueBoard
        groups={boardGroups}
        showEmptyGroups={controller.display.showEmptyGroups}
        hiddenGroupIds={controller.display.hiddenGroupIds}
        properties={controller.display.properties}
        propertyOptions={pickerOptions}
        selectedIds={controller.selectedIds}
        onCreateIssue={group => onCreateIssue?.(group.createContext ?? (stateIdForGroup(group, data) ? { stateId: stateIdForGroup(group, data) } : undefined))}
        onHideGroup={groupId => controller.changeDisplay({ ...controller.display, hiddenGroupIds: [...new Set([...controller.display.hiddenGroupIds, groupId])] })}
        onShowGroup={groupId => controller.changeDisplay({ ...controller.display, hiddenGroupIds: controller.display.hiddenGroupIds.filter(id => id !== groupId) })}
        onMove={moveIssue}
        onOpenIssue={openRow}
        onPropertyChange={changeProperty}
        onSelectIssue={controller.selectIssue}
      /> : <MyIssuesList
        windowed={windowedList}
        emptyState={desktop && controller.view === 'assigned' && !controller.filters.length ? <MyIssuesAssignedEmpty onCreateIssue={onCreateIssue ? () => onCreateIssue() : undefined}/> : undefined}
        groups={listGroups}
        loading={loading || controller.scopedDisplay.loading}
        error={error ?? controller.scopedDisplay.error}
        selectedIds={controller.selectedIds}
        activeIssueId={split ? previewIssueId : undefined}
        collapsedGroupIds={collapsedGroups}
        displayProperties={split || (controller.detailsOpen && previewIssueId) ? splitProperties : controller.display.properties}
        nestedSubIssues={controller.display.nestedSubIssues}
        propertyOptions={pickerOptions}
        mutationErrors={mutationErrors}
        onClearError={!error && controller.scopedDisplay.error ? controller.scopedDisplay.retry : onClearError}
        onCreateIssue={group => onCreateIssue?.(group.createContext ?? (stateIdForGroup(group, data) ? { stateId: stateIdForGroup(group, data) } : undefined))}
        onGroupCollapsedChange={(id, collapsed) => setCollapsedGroups(current => { const next = new Set(current); if (collapsed) next.add(id); else next.delete(id); return next })}
        onOpenIssue={openRow}
        onPropertyChange={changeProperty}
        onRetryMutation={row => { const input = retryUpdates.current.get(row.id); if (input) void updateOne(row, input).catch(() => undefined) }}
        onSelectIssue={controller.selectIssue}
        onSelectIssues={controller.selectIssues}
        onContextAction={(row, action) => { void contextAction(row, action) }}
        hideGroupHeaders={controller.display.grouping === 'none'}
      />}
        </>}
        detail={
          <IssueViewSplitPage
            workspaceSlug={workspaceSlug}
            origin={{ type: 'myIssues', view: controller.view }}
            selectedIssue={previewRow}
            preview={previewIssue && renderIssuePreview ? renderIssuePreview(previewIssue, () => setPreviewIssueId(undefined)) : undefined}
            summary={previewRow || summaryLoading ? undefined : summary}
            onClose={() => { if (previewIssueId) setPreviewIssueId(undefined); else controller.setDetailsOpen(false) }}
            onSummaryItemSelect={summaryFilter}
          />
        }
        fallbackDetail={
          <MyIssuesDetailsPane
            open={controller.detailsOpen}
            width={controller.detailsWidth}
            onWidthChange={controller.setDetailsWidth}
            onClose={() => { if (previewIssueId) setPreviewIssueId(undefined); else controller.setDetailsOpen(false) }}
            selectedIssue={previewRow}
            summary={summary}
            loading={summaryLoading}
            onSummaryItemSelect={summaryFilter}
          />
        }
      />
      {drillRows && <InsightHiddenNotice hidden={drillRows.length - new Set(splitRowIds).size} onShow={() => controller.changeDisplay(showDrillMatches(controller.display, drillRows))}/>}
      {insightsOpen && <SavedViewInsightsPanel
        allRows={allInsightRows}
        data={data}
        rows={insightRows}
        query={data.issueCollectionPaged ? insightQuery : undefined}
        onDrillChange={setDrillRows}
        onOpenIssue={openRow}
        view={insightsView}
        onClose={() => setInsightsOpen(false)}
        viewTitle={t('My issues')}
        canSetDefault={false}
        filterControl={{ filters: controller.filters, options: filterOptions, onToggle: (field, option) => { const fieldLabel = FILTER_LABELS[field]; if (fieldLabel) controller.toggleFilter(field, fieldLabel, option) }, onAdvanced: () => { const chip = createAdvancedFilter(); setOpenAdvancedId(chip.id); controller.addFilter(chip) } }}
        onSave={async (config: SavedViewInsightsConfig) => {
          const value = config as unknown as Record<string, unknown>
          setInsightsConfig(value)
          try { localStorage.setItem(`${workspaceSlug}:my-issues:${controller.view}:insights`, JSON.stringify(value)) } catch {}
        }}
      />}
    </MyIssuesSurface>
    <MyIssuesBulkActionBar selectedIssues={controller.selectedIssues} destructiveActions={['archive', 'delete']} loading={controller.bulkLoading} error={controller.bulkError} actionOptions={action => action === 'labels' ? explorerBulkOptions(action, rowOptions(), { data, teamIds: controller.selectedIssues.map(row => row.teamId) }) : action === 'status' ? workflowStatusOptions(data, controller.selectedIssues.map(issue => issue.teamId), rowOptions().status) : action === 'estimate' ? explorerEstimateBulkOptions(data, controller.selectedIssues.map(issue => issue.teamId)) : bulkOptions(action, rowOptions())} onAction={(action, rows, value) => {
      const submission = ++latestBulk.current
      if (bulkChoices(action, rows, value, failed => { if (submission === latestBulk.current) controller.finishBulk(failed) })) return
      void controller.executeBulk(action, value, action === 'delete' ? () => deleteIssueSelection(rows, onDeleteIssues) : undefined) }} onClear={controller.clearSelection}/>
  </IssueRowActionsProvider>
}

function issuesForView(data: BootstrapData, view: MyIssuesView, includeArchived = false) {
  const active = data.issues.filter(issue => includeArchived || !issue.archivedAt)
  return active.filter(issue => issueMatchesView(issue, data, view))
}

function issueMatchesView(issue: Issue, data: BootstrapData, view: MyIssuesView) {
  if (view === 'created') return issue.creator.id === data.viewer.id
  if (view === 'subscribed') return issue.subscriberIds.includes(data.viewer.id)
  if (view === 'activity') return Boolean(data.activities[issue.id]?.some(activity => activity.actor.id === data.viewer.id))
  if (view === 'shared') return isSharedWithViewer(issue, data)
  return issue.assignee?.id === data.viewer.id
}

/** The reference app "Shared with me": issues granted to the viewer directly, or visible only through a share. */
function isSharedWithViewer(issue: Issue, data: BootstrapData) {
  if (issue.permissions?.some(permission => permission.subjectType === 'user' && permission.subjectId === data.viewer.id)) return true
  const memberOf = data.teamMembers.some(member => member.teamId === issue.team.id && member.userId === data.viewer.id)
  return !memberOf && Boolean(issue.permissions?.length) && data.teams.find(team => team.id === issue.team.id)?.private === true
}

function issuesWithHierarchyContext(primary: Issue[], issues: Issue[]) {
  const byId=new Map(issues.map(issue=>[issue.id,issue])),children=new Map<string,Issue[]>(),included=new Set(primary.map(issue=>issue.id))
  for(const issue of issues){if(!issue.parentId)continue;const siblings=children.get(issue.parentId)??[];siblings.push(issue);children.set(issue.parentId,siblings)}
  const addDescendants=(id:string)=>{for(const child of children.get(id)??[]){if(child.archivedAt||included.has(child.id))continue;included.add(child.id);addDescendants(child.id)}}
  for(const issue of primary){addDescendants(issue.id);let parentId=issue.parentId;while(parentId){const parent=byId.get(parentId);if(!parent||parent.archivedAt||included.has(parent.id))break;included.add(parent.id);parentId=parent.parentId}}
  return issues.filter(issue=>included.has(issue.id)&&!issue.archivedAt)
}

function createMyIssuesRowCache(workspaceSlug: string) {
  return createExplorerRowCache((issue, hierarchy, current) => toRow(issue, workspaceSlug, current, true, hierarchy))
}

function groupIssues(issues: Issue[], workspaceSlug: string, data: BootstrapData, viewMatches: ReadonlySet<string>, projected?: MyIssuesRowData[]): MyIssuesGroupData[] {
  const groups = new Map<string, MyIssuesGroupData>()
  for (const [index, issue] of issues.entries()) {
    const id = issue.state.type === 'started' ? 'other-active' : issue.state.id
    const group = groups.get(id) ?? { id, label: issue.state.type === 'started' ? 'Other active' : issue.state.name, translatableLabel: issue.state.type === 'started' || undefined, stateType: issue.state.type, state: issue.state, createContext: issue.state.type === 'started' ? undefined : { stateId: issue.state.id }, issues: [] }
    const row = projected?.[index] ?? toRow(issue, workspaceSlug, data)
    group.issues.push(viewMatches.has(issue.id) ? row : { ...row, viewMatch: false })
    groups.set(id, group)
  }
  return [...groups.values()]
}

function toRow(issue: Issue, workspaceSlug: string, data: BootstrapData, viewMatch = true, hierarchy = data.issues): MyIssuesRowData {
  const sla=data.issueSlas.find(item=>item.issueId===issue.id&&item.status!=='removed');const rule=sla?data.slaRules.find(item=>item.id===sla.ruleId):undefined
  return { ...issueToExplorerRow(issue,workspaceSlug,hierarchy,data), viewMatch, sla:sla?{...sla,ruleName:rule?.name}:undefined }
}

function bulkOptions(action: MyIssuesBulkAction, options: ReturnType<typeof explorerPropertyOptions>): MyIssuesBulkActionOption[] | undefined {
  if (action === 'status') return options.status
  if (action === 'priority') return options.priority
  if (action === 'assign') return options.assignee
  if (action === 'project') return options.project
  if (action === 'labels') return options.labels
  if (action === 'dueDate') return dueDateOptions()
  if (action === 'subscribers') return options.assignee.filter(option => option.id && !option.agent)
}

function updateForAction(action: MyIssuesBulkAction | MyIssuesContextAction, value?: string): IssueUpdateInput | undefined {
  if (value == null) return
  if (action === 'status') return { stateId: value }
  if (action === 'priority') return { priority: Number(value) }
  if (action === 'assign' || action === 'assignee') return assigneeUpdate(value)
  if (action === 'project') return { projectId: value }
  if (action === 'cycle') return { cycleId: value }
  if (action === 'dueDate') return { dueDate: value }
}

function optimisticRow(row: MyIssuesRowData, input: IssueUpdateInput, data: BootstrapData): MyIssuesRowData {
  return {
    ...row,
    state: input.stateId === undefined ? row.state : data.states.find(state => state.id === input.stateId) ?? row.state,
    priority: input.priority === undefined ? row.priority : clampPriority(input.priority),
    assignee: input.assigneeId === undefined ? row.assignee : input.assigneeId ? (() => { const user = data.users.find(item => item.id === input.assigneeId); return user ? { id: user.id, name: user.displayName, avatarUrl: user.avatarUrl } : row.assignee })() : undefined,
    delegate: input.delegateId === undefined ? row.delegate : input.delegateId ? (() => { const user = data.users.find(item => item.id === input.delegateId); return user ? { id: user.id, name: user.displayName, avatarUrl: user.avatarUrl } : row.delegate })() : undefined,
    project: input.projectId === undefined ? row.project : input.projectId ? data.projects.find(project => project.id === input.projectId) : undefined,
    cycleId: input.cycleId === undefined ? row.cycleId : input.cycleId || undefined,
    cycleName: input.cycleId === undefined ? row.cycleName : cycleChipName(data.cycles.find(cycle => cycle.id === input.cycleId)),
    dueDate: input.dueDate === undefined ? row.dueDate : input.dueDate || undefined,
    labels: input.labelIds === undefined ? row.labels : input.labelIds.map(id => data.labels.find(label => label.id === id)).filter((label): label is NonNullable<typeof label> => Boolean(label)),
    sortOrder: input.sortOrder === undefined ? row.sortOrder : input.sortOrder,
    updatedAt: new Date().toISOString(),
  }
}

function replaceRow(groups: MyIssuesGroupData[], row: MyIssuesRowData) { return groups.map(group => ({ ...group, issues: group.issues.map(issue => issue.id === row.id ? row : issue) })) }
function reorderMyIssuesGroups(groups: MyIssuesGroupData[], row: MyIssuesRowData, grouping: MyIssuesDisplayOptions['grouping'], targetGroupId: string, targetIndex: number) {
  const replaced = groups.map(group => ({ ...group, issues: group.issues.filter(issue => issue.id !== row.id) }))
  const target = replaced.find(group => group.id === targetGroupId || false)
  if (target) {
    const issues = [...target.issues]
    issues.splice(Math.max(0, Math.min(targetIndex, issues.length)), 0, row)
    target.issues = issues
    return replaced
  }
  if (replaced[0]) replaced[0].issues = [...replaced[0].issues, row]
  return replaced
}
function withoutKey(map: Map<string, string>, key: string) { const next = new Map(map); next.delete(key); return next }
function withKey(map: Map<string, string>, key: string, value: string) { const next = new Map(map); next.set(key, value); return next }
function readInsights(key:string):Record<string,unknown>{try{const value=JSON.parse(localStorage.getItem(key)??'{}');return value&&typeof value==='object'&&!Array.isArray(value)?value:{}}catch{return {}}}


function stateIdForGroup(group: MyIssuesGroupData, data: BootstrapData) { return group.createContext?.stateId ?? (group.id === 'focus-active' ? data.states.find(state => state.type === 'started')?.id : data.states.find(state => state.id === group.id)?.id) }
function viewFromHref(href: string): MyIssuesView { return (href.split('/').at(-1) as MyIssuesView) ?? 'assigned' }
function issueUrl(workspaceSlug: string, identifier: string) { return `${location.origin}/${workspaceSlug}/issue/${identifier}` }
function clampPriority(value: number): 0 | 1 | 2 | 3 | 4 { return Math.max(0, Math.min(4, value)) as 0 | 1 | 2 | 3 | 4 }
