import { useBulkChoices } from '@/lib/issue-label-choices'
import { isIssueChoice } from '@/lib/labels'
import { sessionWrite, withReadCancellation } from '@/lib/api-client'
import { ClientStorage } from '@/lib/client-storage'
import { accessReadWindow } from '@/lib/inbox-unread'
import { onlyRemoteIssues } from '@/store/apply-realtime-patch'
import { useRowPickerOptions } from '@/components/issue-explorer/use-row-picker-options'
import { startTransition, useCallback, useEffect, useInsertionEffect, useLayoutEffect, useMemo, useRef, useState, useSyncExternalStore, type ReactNode } from 'react'
import { IssueRowActionsProvider } from '@/components/my-issues/issue-row-actions'
import { availableIssueGroupings, unavailableDisplayProperties } from '@/components/my-issues/display-property-availability'
import { DESKTOP_LAYOUT_QUERY } from '@/lib/layout-breakpoints'
import { useActionGroupsForSelection } from '@/hooks/use-action-groups-for-selection'
import { useStableCallback } from '@/hooks/use-latest-ref'
import { useLocalDay } from '@/components/my-issues/use-milestone-overdue'
import { useDepsSnapshot } from '@/hooks/use-deps-snapshot'
import { useResetOnChange } from '@/hooks/use-reset-on-change'
import { clearSelectedModels, setSelectedModels } from '@/lib/selected-models-store'
import { boundedIssueSequence } from '@/lib/navigation-context'
import { teamHierarchy } from '@/lib/team-hierarchy'
import type { BootstrapData, Issue, IssueUpdateInput, SavedView, SavedViewMutationInput, Team } from '@/types/flow'
import type { IssueConversionKind } from '@/components/issue/issue-options-menu'
import { settingsPath, type TeamIssuesRouteView } from '@/lib/app-routes'
import { toggleFavoriteFor } from '@/lib/favorites'
import { MyIssuesBulkActionBar } from '@/components/my-issues/my-issues-bulk-action-bar'
import { MyIssuesDetailsPane, type MyIssuesDetailsSummary, type MyIssuesSummaryItem, type MyIssuesSummaryTab } from '@/components/my-issues/my-issues-details-pane'
import { MyIssuesFilterBar, type MyIssuesAppliedFilter } from '@/components/my-issues/my-issues-filter-bar'
import { MyIssuesList, type MyIssuesContextAction, type MyIssuesCreateContext, type MyIssuesEditableProperty, type MyIssuesGroupData, type MyIssuesRowData } from '@/components/my-issues/my-issues-list'
import { defaultMyIssuesDisplayOptions, desktopDisplayDefaults, issueDisplayEqual } from '@/components/my-issues/my-issues-display-defaults'
import type { MyIssuesDisplayOptions, MyIssuesFilterKey, MyIssuesFilterOption, MyIssuesProperty } from '@/components/my-issues/my-issues-surface'
import { useMyIssuesSelection } from '@/components/my-issues/use-my-issues-state'
import { issueFiltersToQueryAst, toggleFilterOption, updateFilterOperator, updateFilterValues } from '@/components/my-issues/my-issues-filter-types'
import { loadingDrillRows } from './use-insight-source'
import { PagedIssueList } from './paged-issue-list'
import { orderingCommandLabel, useRegisterDisplayCommands } from '@/components/command/display-commands'
import { fetchIssueRecord, listIssueRecords, updateStructuredTeamSettings } from '@/lib/api'
import { toast } from '@/lib/toast'
import { IssueExplorerSurface } from './issue-explorer-surface'
import { IssueBoard } from './issue-board'
import { displayEdits, remainingIssueDisplay, savedViewEdits } from './saved-view-edits'
import { SavedViewEditor, SavedViewMenu, type SavedViewDraft, type SavedViewTarget } from './saved-view-editor'
import { HiddenByFiltersFooter, NoMatchingIssues, SavedViewBandCommands } from './saved-view-filter-band'
import bandStyles from './saved-view-filter-band.module.css'
import explorerStyles from './issue-explorer.module.css'
import { AdvancedFilterChip } from './advanced-filter-editor'
import { createAdvancedFilter, decodeFiltersParam, encodeFiltersParam, normalizeStoredFilters, savableFilters } from './advanced-filter'
import { suggestView } from './view-suggestions'
import { useI18n } from '@/i18n/i18n'
import { TeamIcon } from '@/components/issue/issue-icons'
import type { ViewEditorControls } from './issue-explorer-surface'
import { InsightHiddenNotice, SavedViewDetailsPanel, SavedViewInsightsPanel, type SavedViewInsightsConfig } from './saved-view-panels'
import { confirmAction } from '@/components/ui/action-dialog-service'
import type { ViewVisual } from '@/components/views/view-icon-picker'
import {
  ISSUE_FILTER_LABELS, applyExplorerFilters, buildExplorerIssueGroups, createExplorerRowCache, displayRowOverrides, executeExplorerBulkAction, explorerBoardGroupUpdate, explorerBulkOptions,
  explorerUpdateForAction, explorerUpdateForProperty, issueToExplorerRow, optimisticExplorerRow,
  stateIdForExplorerGroup, teamEstimateChanges, withMapKey, withoutMapKey,
} from './issue-explorer-model'
import { IssuesSplitLayout, IssueViewSplitPage } from '@/components/issues-split-view'
import { useIsSplitView } from '@/components/split-view'
import { MyIssuesSummaryCard } from '@/components/my-issues/my-issues-summary-card'
import { SkeletonRows } from '@/components/state/state-view'
import { useIssueViewSummary } from '@/components/my-issues/use-issue-view-summary'
import { labelGroupOptions, groupSummaries, needsScopedIssueDisplay, pagedDisplayQuery, showDrillMatches, type IssueGroupSummary } from './issue-grouping'
import { readScopedIssueRecords, useScopedIssueRecords } from '@/hooks/use-scoped-issue-records'
import { isActiveSubscription } from '@/lib/subscription-records'
import { BacklogEmptyState } from './backlog-empty-state'

export interface IssueExplorerPageProps {
  data: BootstrapData
  refreshing?: boolean
  windowedList?: boolean
  initialLabelId?: string
  initialStatusId?: string
  initialInsightFilters?: { teamIds?: string[]; stateIds?: string[]; assigneeIds?: string[]; labelIds?: string[] }
  scope: { kind: 'team'; team: Team } | { kind: 'workspace' }
  view: TeamIssuesRouteView
  /** `/team/:key/board`: the same view with its own board-layout preferences. */
  boardRoute?: boolean
  /** Overrides the localStorage preference scope (label pages, member profiles…). */
  preferenceScope?: string
  /** Titled header for resource-scoped issue views. */
  resourceHeader?: { icon?: ReactNode; title: ReactNode; actions?: ReactNode; tabs?: { id: string; label: string; href: string; active: boolean; onSelect: () => void }[] }
  /** Extra row predicate applied before filters (for example issues of one member). */
  scopeFilter?: (issue: Issue) => boolean
  /** Server query equivalent of `scopeFilter` for paged workspaces. */
  scopeConditions?: Record<string, unknown>[]
  /** Surface defaults on top of the team-view defaults (for example member profiles show triage issues). */
  defaultDisplayOverrides?: Partial<MyIssuesDisplayOptions>
  viewHref: (view: TeamIssuesRouteView) => string
  savedView?: SavedView
  duplicateFrom?: SavedView
  creatingView?: boolean
  editingView?: boolean
  defaultSaveScope?: SavedView['scope']
  savedViews?: SavedView[]
  savedViewHref?: (view: SavedView) => string
  onNavigateView: (view: TeamIssuesRouteView) => void
  onNavigateSavedView?: (view: SavedView) => void
  onCreateSavedView?: (input: SavedViewMutationInput) => Promise<SavedView>
  onUpdateSavedView?: (viewId: string, input: SavedViewMutationInput) => Promise<SavedView>
  onDeleteSavedView?: (view: SavedView) => Promise<void>
  onToggleSavedViewFavorite?: (view: SavedView) => Promise<void>
  onSetSavedViewSubscriptionEvents?: (view: SavedView, events: string[]) => Promise<void>
  /** Public sharing lives in the Views list row menu; the view header menu matches the reference app (no share item). */
  onShareSavedView?: (view: SavedView) => Promise<string | undefined>
  onDuplicateSavedView?: (view: SavedView) => void
  onCancelCreateSavedView?: () => void
  onBeginEditSavedView?: () => void
  onFinishEditSavedView?: () => void
  onNewViewResourceChange?: (resource: 'issues' | 'projects') => void
  onOpenIssue: (issue: Issue, sequence?: string[]) => void
  renderIssuePreview?: (issue: Issue, onClose: () => void) => ReactNode
  onOpenSidebar?: () => void
  onCreateIssue?: (context?: MyIssuesCreateContext) => void
  onUpdateIssue: (issueId: string, input: IssueUpdateInput) => Promise<Issue>
  onUpdateIssues: (issueIds: string[], input: IssueUpdateInput, rows?: Pick<Issue, 'id' | 'version'>[]) => Promise<Issue[]>
  onDeleteIssues: (issueIds: string[], versions?: Record<string, number>) => Promise<void>
  onConvertIssue?: (issue: Issue, kind: IssueConversionKind) => Promise<void>
  /** Replaces the view-summary details panel (member profiles show a profile aside beside the list). */
  detailsPanel?: ReactNode
  /** localStorage key for the details open state; defaults to the scope's key. */
  detailsStorageKey?: string
  /** Replaces the empty list state. */
  emptyState?: ReactNode
  /** Extra class on the explorer container. */
  className?: string
  /** Noun for the insights toolbar button ("Open {label}"); the reference app says "insights" on team/workspace issues and "view insights" on saved views. */
  insightsLabel?: string
}

export function IssueExplorerPage({ boardRoute = false, preferenceScope, resourceHeader, scopeFilter, scopeConditions, defaultDisplayOverrides, data, refreshing = false, windowedList, initialLabelId, initialStatusId, initialInsightFilters, scope, view, viewHref, savedView, duplicateFrom, creatingView = false, editingView = false, defaultSaveScope, savedViews = [], savedViewHref, onNavigateView, onNavigateSavedView, onCreateSavedView, onUpdateSavedView, onDeleteSavedView, onToggleSavedViewFavorite, onSetSavedViewSubscriptionEvents, onDuplicateSavedView, onCancelCreateSavedView, onBeginEditSavedView, onFinishEditSavedView, onNewViewResourceChange, onOpenIssue, renderIssuePreview, onOpenSidebar, onCreateIssue, onUpdateIssue, onUpdateIssues, onDeleteIssues, onConvertIssue, detailsPanel, detailsStorageKey, emptyState, className, insightsLabel }: IssueExplorerPageProps) {
  const storageScope = scope.kind === 'team' ? `team:${scope.team.id}` : 'workspace'
  const preferencesKey = `${data.workspace.urlKey}:issue-explorer:${preferenceScope ?? storageScope}:${boardRoute ? 'board' : view}`
  const sourceView = savedView ?? duplicateFrom
  const [filters, setFilters] = useState<MyIssuesAppliedFilter[]>(() => sourceView ? filtersFromSavedView(sourceView) : initialInsightFilters ? insightPropertyFilters(data, initialInsightFilters) : initialPropertyFilters(data, initialLabelId, initialStatusId) ?? readFilters(`${preferencesKey}:filters`))
  // Saved views keep a personal display layer on top of the view default (the reference app "Reset to view default").
  const teamViewKey = boardRoute ? 'board' : view
  const [teamDefault, setTeamDefault] = useState<Record<string, unknown> | undefined>(() => scope.kind === 'team' ? data.teamSettings?.[scope.team.id]?.issueViewDefaults?.[teamViewKey] : undefined)
  const personalViewKey = savedView ? `${data.workspace.urlKey}:issue-explorer:view:${savedView.id}:display` : undefined
  const [display, setDisplay] = useState<MyIssuesDisplayOptions>(() => personalViewKey ? readPersonalDisplay(personalViewKey, savedView!, view) : duplicateFrom ? displayFromSavedView(duplicateFrom, view) : creatingView ? draftDisplay(view, boardRoute, teamDefault, defaultDisplayOverrides) : readDisplay(`${preferencesKey}:display`, view, boardRoute, teamDefault, defaultDisplayOverrides))
  // The team default follows the server's copy: a page painted from a cached workspace snapshot (or open while
  // another member saves a default) shows the confirmed one. A stored personal display still wins.
  const serverTeamDefault = scope.kind === 'team' ? data.teamSettings?.[scope.team.id]?.issueViewDefaults?.[teamViewKey] : undefined
  useResetOnChange([JSON.stringify(serverTeamDefault ?? null)], () => {
    setTeamDefault(serverTeamDefault)
    if (!personalViewKey && !duplicateFrom && !creatingView) setDisplay(readDisplay(`${preferencesKey}:display`, view, boardRoute, serverTeamDefault, defaultDisplayOverrides))
  })
  const desktop = useSyncExternalStore(subscribeDesktop, isDesktop, () => false)
  const detailsScope = refreshing ? preferenceScope ?? storageScope : storageScope
  const detailsKey = detailsStorageKey ?? `${data.workspace.urlKey}:issue-explorer:${savedView && desktop ? `view:${savedView.id}:desktop` : detailsScope}:details`
  const defaultDetailsOpen = Boolean(savedView && desktop)
  const [detailsPreference, setDetailsPreference] = useState(() => ({ key: detailsKey, open: readBoolean(detailsKey, defaultDetailsOpen) }))
  let storedDetailsOpen = detailsPreference.open
  if (detailsPreference.key !== detailsKey) {
    storedDetailsOpen = readBoolean(detailsKey, defaultDetailsOpen)
    setDetailsPreference({ key: detailsKey, open: storedDetailsOpen })
  }
  const [insightsOpen, setInsightsOpen] = useState(false)
  const [drillRows, setDrillRows] = useState<MyIssuesRowData[]>()
  const [draftInsights, setDraftInsights] = useState<SavedViewInsightsConfig>()
  // "Set default for everyone" on a team issue view: the team's shared Insights default.
  const [teamInsightDefault, setTeamInsightDefault] = useState<Record<string, unknown> | undefined>(() => scope.kind === 'team' ? data.teamSettings?.[scope.team.id]?.issueViewInsights?.[teamViewKey] : undefined)
  const serverTeamInsights = scope.kind === 'team' ? data.teamSettings?.[scope.team.id]?.issueViewInsights?.[teamViewKey] : undefined
  useResetOnChange([JSON.stringify(serverTeamInsights ?? null)], () => setTeamInsightDefault(serverTeamInsights))
  const [detailsWidth, setDetailsWidth] = useState(350)
  const [collapsedGroups, setCollapsedGroups] = useState<Set<string>>(new Set())
  const [filterOpenSignal, setFilterOpenSignal] = useState(0)
  const [mutationErrors, setMutationErrors] = useState<Map<string, string>>(new Map())
  const [rowOverrides, setRowOverrides] = useState<Map<string, MyIssuesRowData>>(new Map())
  const [manualOrder, setManualOrder] = useState<string[]>(() => readOrder(`${preferencesKey}:order`))
  const [previewIssueId, setPreviewIssueId] = useState<string>()
  const [pagedPreview, setPagedPreview] = useState<Issue>()
  const [pagedTotal, setPagedTotal] = useState(0)
  const [pagedIssues, setPagedIssues] = useState<Issue[]>([])
  const [pagedGroups, setPagedGroups] = useState<IssueGroupSummary[]>([])
  const receiveGroups = useCallback((groups: IssueGroupSummary[]) => {
    setPagedGroups(current => groups.length || current.length ? groups : current)
  }, [])
  const [viewEditor, setViewEditor] = useState<'create' | 'edit' | undefined>(creatingView ? 'create' : editingView ? 'edit' : undefined)
  const editVisit = useRef<{ lastDisplayWrite?: string }>({})
  useLayoutEffect(() => () => { editVisit.current = {} }, [viewEditor, personalViewKey])
  const [viewSaving, setViewSaving] = useState(false)
  const [pendingView, setPendingView] = useState<Pick<SavedView, 'name' | 'color' | 'icon'>>()
  // The reference app's new-view page has no details panel.
  const detailsOpen = storedDetailsOpen && !(creatingView || viewEditor === 'create')
  // The reference app: filters added on a saved view (outside edit mode) are temporary — a band with Clear / Save,
  // shareable as `?filter=`; the view's own filters live in the edit card.
  const [extraFilters, setExtraFilters] = useState<MyIssuesAppliedFilter[]>(() => savedView && !editingView && typeof location !== 'undefined' ? decodeFiltersParam(new URLSearchParams(location.search).get('filter')) : [])
  const [openAdvancedId, setOpenAdvancedId] = useState<string>()
  const [editorDraft, setEditorDraft] = useState<SavedViewDraft>()
  const [bandCreateRestore, setBandCreateRestore] = useState<{ filters: MyIssuesAppliedFilter[]; extra: MyIssuesAppliedFilter[] }>()
  const [baseTotal, setBaseTotal] = useState<number>()
  const { locale, t } = useI18n()
  const hydratedSavedViewId = useRef(savedView?.id)
  const mutationSequence = useRef(new Map<string, symbol>())
  const mutationQueues = useRef(new Map<string, Promise<Issue>>())
  const retryUpdates = useRef(new Map<string, IssueUpdateInput>())
  const refreshGeneration = useRef(0)
  // These hold values from the old authorization scope. The toolbar owns its own open state.
  useResetOnChange([refreshing], () => {
    if (!refreshing) return
    setPreviewIssueId(undefined)
    setPagedPreview(undefined)
    setPagedIssues([])
    setPagedGroups([])
    setPagedTotal(0)
    setDrillRows(undefined)
    setRowOverrides(new Map())
    setMutationErrors(new Map())
    setViewEditor(undefined)
    setEditorDraft(undefined)
    setPendingView(undefined)
    setViewSaving(false)
    setOpenAdvancedId(undefined)
    setDraftInsights(undefined)
  })
  useLayoutEffect(() => {
    if (!refreshing) return
    refreshGeneration.current++
    mutationSequence.current.clear()
    retryUpdates.current.clear()
  }, [refreshing])
  const savedViewFavorite = Boolean(savedView && (savedView.favorite || data.favorites.some(item => item.userId === data.viewer.id && item.resourceType === 'view' && item.resourceId === savedView.id)))
  const teamFavorite = Boolean(scope.kind === 'team' && data.favorites.some(item => item.userId === data.viewer.id && item.resourceType === 'team' && item.resourceId === scope.team.id))
  const savedViewSubscribed = Boolean(savedView && (savedView.subscribed || data.subscriptions.some(item => item.userId === data.viewer.id && item.resourceType === 'view' && item.resourceId === savedView.id && isActiveSubscription(item))))
  const savedViewSubscription = savedView ? data.subscriptions.find(item => item.userId === data.viewer.id && item.resourceType === 'view' && item.resourceId === savedView.id) : undefined
  const savedViewSubscriptionEvents = savedViewSubscription?.events?.length ? savedViewSubscription.events : savedViewSubscribed ? ['issue-added', 'issue-completed'] : []


  const showSubTeams = display.showSubTeamIssues !== false
  const scopeTeamIds = useMemo(() => scope.kind === 'team' ? (showSubTeams ? teamHierarchy(data.teams, data.teamSettings).subtree(scope.team.id) : new Set([scope.team.id])) : undefined, [data.teams, data.teamSettings, scope, showSubTeams])
  const scopedDisplay = Boolean(data.issueCollectionPaged) && needsScopedIssueDisplay(display)
  const usesPagedList = data.issueCollectionPaged && !scopedDisplay && !drillRows
  const bandActive = Boolean(savedView && !viewEditor)
  const effectiveFilters = useMemo(() => bandActive && extraFilters.length ? [...filters, ...extraFilters] : filters, [bandActive, extraFilters, filters])
  const rolling = data.issueCollectionPaged && (display.completedWindow.startsWith('past') || effectiveFilters.some(filter => ['dates', 'releases', 'ai', 'advanced'].includes(filter.field)))
  const day = useLocalDay(Boolean(rolling))
  const openedAt = useDepsSnapshot([display, effectiveFilters, preferencesKey, savedView?.id, view, JSON.stringify([storageScope, initialInsightFilters?.teamIds, scopeConditions])], Date.now)
  const cutoff = Math.max(openedAt, day)
  const scopedDisplayQuery = {
    teamId: scope.kind === 'team' ? scope.team.id : initialInsightFilters?.teamIds,
    includeSubTeams: scope.kind === 'team' && showSubTeams,
    archived: display.showArchived ? 'all' as const : 'false' as const,
    includeViewerActivity: display.ordering === 'myActivity' || display.grouping === 'activityDate' || display.subGrouping === 'activityDate' || display.properties.has('myActivity') || undefined,
    filter: { and: [issueFiltersToQueryAst(effectiveFilters, { data, now: cutoff }), ...(scopeConditions ?? []),
      ...(view === 'backlog' ? [{ field: 'status', values: ['backlog'] }] : view === 'active' ? [{ field: 'status', values: ['unstarted', 'started'] }] : [])] },
  }
  const scopedDisplayResult = useScopedIssueRecords(data, scopedDisplayQuery, undefined, scopedDisplay && !drillRows, true)
  const scopedIssues = useMemo(() => filterInsightTeams(issuesForScope(data.issues, scope, view, Boolean(display.showArchived), scopeTeamIds), initialInsightFilters?.teamIds).filter(issue => !scopeFilter || scopeFilter(issue)), [data.issues, display.showArchived, initialInsightFilters?.teamIds, scope, scopeFilter, scopeTeamIds, view])
  const insightIssues = useMemo(() => insightsOpen ? filterInsightTeams(issuesForScope(data.issues, scope, view, true, scopeTeamIds), initialInsightFilters?.teamIds).filter(issue => !scopeFilter || scopeFilter(issue)) : [], [data.issues, initialInsightFilters?.teamIds, insightsOpen, scope, scopeFilter, scopeTeamIds, view])
  const issueRecords = scopedDisplay ? scopedDisplayResult.issues : pagedIssues
  const issuesById = useMemo(() => new Map([...issueRecords, ...data.issues].map(issue => [issue.id, issue])), [data.issues, issueRecords])
  const { pickerOptions, rowOptions, filterOptions } = useRowPickerOptions(data, scopedIssues)
  const visibleIssues = useMemo(() => data.issueCollectionPaged ? issueRecords : applyExplorerFilters(scopedIssues, effectiveFilters, data), [data, effectiveFilters, scopedIssues, issueRecords])
  const [explorerRows] = useState(() => createExplorerRowCache())
  const hierarchyData = useMemo(() => scopedDisplay ? { ...data, issues: scopedDisplayResult.hierarchy } : data, [data, scopedDisplay, scopedDisplayResult.hierarchy])
  const trackStatusTime = display.properties.has('timeInStatus') || display.ordering === 'timeInStatus'
  const displayedOverrides = useMemo(() => displayRowOverrides(rowOverrides, data.labels, data.states), [rowOverrides, data.labels, data.states])
  const baseRows = useMemo(() => explorerRows(visibleIssues, hierarchyData, trackStatusTime).map((row, index) => displayedOverrides.get(visibleIssues[index].id) ?? row), [hierarchyData, explorerRows, displayedOverrides, visibleIssues, trackStatusTime])
  const rows = useMemo(() => drillRows?.map(row => {
    const current = issuesById.get(row.id)
    return current && current.version > (row.version ?? 0)
      ? issueToExplorerRow(current, data.workspace.urlKey, data.issues, data) : row
  }) ?? baseRows, [baseRows, data, drillRows, issuesById])
  const insightRows = useMemo(() => insightsOpen ? applyExplorerFilters(insightIssues, effectiveFilters, data).map(issue => displayedOverrides.get(issue.id) ?? issueToExplorerRow(issue, data.workspace.urlKey,data.issues,data)) : [], [data, effectiveFilters, insightIssues, insightsOpen, displayedOverrides])
  const activeInsightRows = useMemo(() => insightRows.filter(row => !row.archivedAt), [insightRows])
  const groups = useMemo(() => buildExplorerIssueGroups(rows, display, data, view, manualOrder), [data, display, manualOrder, rows, view])
  const summaryRows = useMemo(() => [...new Map(groups.flatMap(group => group.issues).map(row => [row.id, row])).values()], [groups])
  const buildPagedQuery = useCallback((list: MyIssuesAppliedFilter[], now = cutoff) => {
    const triageTeamIds = Object.values(data.teamSettings ?? {}).filter(settings => settings.triageEnabled).map(settings => settings.teamId)
    const { sort, direction, groupBy, groupCases, labelGroupId, archived, conditions } = pagedDisplayQuery(display, now, triageTeamIds, data, labelGroupOptions(data, 'issue', scopeTeamIds ? [...scopeTeamIds] : undefined)[0]?.id)
    if (view === 'backlog') conditions.push({ field: 'status', operator: 'is', values: ['backlog'] })
    if (view === 'active') conditions.push({ field: 'status', operator: 'in', values: ['unstarted', 'started'] })
    const includeSubTeams = scope.kind === 'team' && display.showSubTeamIssues !== false
    return { teamId: scope.kind === 'team' ? scope.team.id : initialInsightFilters?.teamIds, includeSubTeams, archived, groupBy, groupCases, labelGroupId, sort, direction, includeViewerActivity: display.properties.has('myActivity') || undefined, filter: { and: [issueFiltersToQueryAst(list, { data, now }), ...conditions, ...(scopeConditions ?? [])] } }
  }, [cutoff, data, display, initialInsightFilters?.teamIds, scope, scopeConditions, scopeTeamIds, view])
  const pagedQuery = useMemo(() => buildPagedQuery(effectiveFilters), [buildPagedQuery, effectiveFilters])
  // Compare the same scope and display settings, clearing only personal filters, never the saved view's filters.
  const clearableFilters = bandActive ? extraFilters : filters
  const workspaceKey = data.workspace.urlKey
  const baseQuery = clearableFilters.length && data.issueCollectionPaged
    ? JSON.stringify({ ...buildPagedQuery(bandActive ? filters : []), groupBy: undefined, limit: 1, includeTotal: true }) : undefined
  const baseRequest = useRef<AbortController>(undefined)
  useResetOnChange([baseQuery, workspaceKey, data.workspace.id, data.viewer.id, data.sync?.authzEpoch], () => setBaseTotal(undefined))
  const readBaseTotal = useCallback(async (signal: AbortSignal) => {
    if (!baseQuery || signal.aborted) return
    baseRequest.current?.abort()
    const request = new AbortController()
    baseRequest.current = request
    const current = withReadCancellation(signal, request.signal)
    const page = await listIssueRecords(JSON.parse(baseQuery), current, workspaceKey).catch(() => undefined)
    if (!current.aborted) setBaseTotal(page?.total)
  }, [baseQuery, workspaceKey])
  // Scoped displays and drills have no mounted paged list to schedule this read.
  const previousIssues = useRef(data.issues)
  const scheduleBase = useRef<(foreign: boolean) => void>(undefined)
  useEffect(() => {
    if (usesPagedList || !baseQuery) return
    const abort = new AbortController()
    const edits = accessReadWindow(3000, { quiet: 1100, maximum: 5000 })
    const read = () => { void readBaseTotal(abort.signal) }
    scheduleBase.current = foreign => {
      if (foreign) edits.changed(read)
      else { edits.cancel(); read() }
    }
    read()
    return () => { edits.cancel(); abort.abort(); scheduleBase.current = undefined }
  }, [baseQuery, readBaseTotal, usesPagedList, data.workspace.id, data.viewer.id, data.sync?.authzEpoch])
  useEffect(() => {
    const before = previousIssues.current
    previousIssues.current = data.issues
    if (before !== data.issues) scheduleBase.current?.(onlyRemoteIssues(before, data.issues))
  }, [data.issues])
  const clientBaseCount = useMemo(() => {
    if (!clearableFilters.length || data.issueCollectionPaged) return undefined
    const issues = applyExplorerFilters(scopedIssues, bandActive ? filters : [], data).map(issue => issueToExplorerRow(issue, data.workspace.urlKey, data.issues, data))
    return new Set(buildExplorerIssueGroups(issues, display, data, view).flatMap(group => group.issues.map(issue => issue.id))).size
  }, [bandActive, data, clearableFilters.length, display, filters, scopedIssues, view])
  // Keep the same scope as the list. Insights has its own archived-issues option.
  const insightQuery = useDepsSnapshot([effectiveFilters, view, data.projects, data.labels, data.releases, data.users, data.viewer.id, data.states, data.teams, data.teamSettings,
    scopedDisplayQuery.includeViewerActivity, JSON.stringify([scopedDisplayQuery.teamId, scopedDisplayQuery.includeSubTeams, scopeConditions])], () => (now: number) => ({
    teamId: scopedDisplayQuery.teamId,
    includeSubTeams: scopedDisplayQuery.includeSubTeams,
    includeViewerActivity: scopedDisplayQuery.includeViewerActivity,
    filter: { and: [issueFiltersToQueryAst(effectiveFilters, { data, now }), ...scopedDisplayQuery.filter.and.slice(1)] },
  }))
  const listGroups = useMemo(() => groups.filter(group => !display.hiddenGroupIds.includes(group.id) && !display.hiddenGroupIds.includes(group.parentGroupId ?? '')), [groups, display.hiddenGroupIds])
  const selection = useMyIssuesSelection(listGroups, !usesPagedList)
  const bulkRows = drillRows ? selection.selectedIssues.filter((row): row is MyIssuesRowData & { version: number } => row.version !== undefined) : issueRecords
  const latestBulk = useRef(0)
  const estimateDrillSelection = async (value: number, finish: typeof selection.finishBulk) => {
    const generation = refreshGeneration.current
    const selected = new Map(selection.selectedIssues.map(row => [row.id, row]))
    const changes = teamEstimateChanges(data, [...selected.values()], value)
    const results = await Promise.allSettled(changes.map(({ ids, estimate }) => onUpdateIssues(ids, { estimate }, bulkRows)))
    if (generation !== refreshGeneration.current) return
    for (const result of results) if (result.status === 'fulfilled') for (const issue of result.value) selected.delete(issue.id)
    finish(selected.keys())
    if (selected.size) toast.error(t('Could not update estimates ({count} failed)').replace('{count}', () => String(selected.size)))
  }
  useActionGroupsForSelection(['Issues', 'Projects'])
  useEffect(() => {
    if (selection.selectedIds.size > 0) setSelectedModels(['Issue'])
    else clearSelectedModels()
    return () => clearSelectedModels()
  }, [selection.selectedIds])
  const localSummary = useMemo(() => deriveSummary(groups), [groups])
  const summaryQuery = usesPagedList && detailsOpen && !savedView && !detailsPanel && !previewIssueId ? pagedQuery : undefined
  const remoteSummary = useIssueViewSummary(data, summaryQuery)
  const summaryLoading = Boolean(summaryQuery && !remoteSummary)
  const summary = remoteSummary ?? localSummary
  const heldPreview = previewIssueId ? issuesById.get(previewIssueId) : undefined
  const selectedPageIssue = pagedPreview?.id === previewIssueId ? pagedPreview : undefined
  const previewIssue = selectedPageIssue && (!heldPreview || (heldPreview.isSummary && !selectedPageIssue.isSummary)) ? selectedPageIssue : heldPreview
  const saveTargets = useMemo<SavedViewTarget[]>(() => [
    { scope: 'personal', label: 'Personal' },
    { scope: 'workspace', label: 'Workspace' },
    ...data.teams.map(team => ({ scope: 'team' as const, label: team.name, teamId: team.id, team })),
  ], [data.teams])
  const initialSaveTarget = saveTargets.find(target => target.scope === (sourceView?.scope ?? defaultSaveScope ?? scope.kind) && (target.scope !== 'team' || target.teamId === (sourceView?.teamId ?? (scope.kind === 'team' ? scope.team.id : undefined)))) ?? saveTargets[0]

  // A saved view painted from a cached snapshot (or edited by a member meanwhile) shows the server's filters and
  // layout once they change; an open edit card and the personal display layer keep the user's own choices.
  useResetOnChange([savedView?.id, JSON.stringify(savedView?.filters ?? null), JSON.stringify(savedView?.display ?? null)], () => {
    if (!savedView || viewEditor || hydratedSavedViewId.current !== savedView.id) return
    setFilters(filtersFromSavedView(savedView))
    setDisplay(readPersonalDisplay(`${workspaceKey}:issue-explorer:view:${savedView.id}:display`, savedView, savedView.view))
  })
  useEffect(() => {
    if (!savedView || hydratedSavedViewId.current === savedView.id) return
    hydratedSavedViewId.current = savedView.id
    setFilters(filtersFromSavedView(savedView))
    setDisplay(readPersonalDisplay(`${workspaceKey}:issue-explorer:view:${savedView.id}:display`, savedView, savedView.view))
  }, [savedView, workspaceKey])

  const wide = useIsSplitView()
  const split = wide && display.layout === 'split'
  const previewOnOpen = wide && (split || (detailsOpen && !detailsPanel))
  // Closing the details panel outside the split layout drops the preview (compared during render, not in an effect).
  const [seenPreviewGate, setSeenPreviewGate] = useState({ detailsOpen, split })
  if (seenPreviewGate.detailsOpen !== detailsOpen || seenPreviewGate.split !== split) {
    setSeenPreviewGate({ detailsOpen, split })
    if (!detailsOpen && !split) setPreviewIssueId(undefined)
  }
  // Split layout (the reference app `split`: narrow list beside the selected issue) always has a selection.
  const flatRowIds = useMemo(() => listGroups.flatMap(group => group.issues.map(issue => issue.id)), [listGroups])
  if (split && !usesPagedList && (!previewIssueId || !flatRowIds.includes(previewIssueId)) && flatRowIds[0]) setPreviewIssueId(flatRowIds[0])
  useEffect(() => {
    if (!split || usesPagedList) return
    const onKey = (event: KeyboardEvent) => {
      if (event.metaKey || event.ctrlKey || event.altKey || (event.target instanceof Element && event.target.closest('input,textarea,[contenteditable=true],[role=textbox],[role=dialog]'))) return
      const key = event.key.toLowerCase()
      const step = key === 'j' || key === 'arrowdown' ? 1 : key === 'k' || key === 'arrowup' ? -1 : 0
      if (!step) return
      event.preventDefault()
      const index = flatRowIds.indexOf(previewIssueId ?? '')
      const next = flatRowIds[Math.max(0, Math.min(flatRowIds.length - 1, index + step))]
      if (next) setPreviewIssueId(next)
    }
    addEventListener('keydown', onKey)
    return () => removeEventListener('keydown', onKey)
  }, [previewIssueId, split, flatRowIds, usesPagedList])
  const splitProperties = useMemo(() => new Set([...display.properties].filter(property => property === 'id' || property === 'status' || property === 'priority' || property === 'assignee')), [display.properties])

  const [seenEditing, setSeenEditing] = useState({ creatingView, editingView })
  if (seenEditing.creatingView !== creatingView || seenEditing.editingView !== editingView) {
    setSeenEditing({ creatingView, editingView })
    if (creatingView) setViewEditor('create')
    else if (editingView) setViewEditor('edit')
  }

  // Optimistic row overrides retire once the synced issue carries the same update.
  useResetOnChange([data.issues, issueRecords, rowOverrides], () => {
    if (rowOverrides.size) {
      const next = new Map(rowOverrides)
      for (const issue of [...data.issues, ...issueRecords]) if (next.get(issue.id)?.updatedAt === issue.updatedAt || (next.get(issue.id)?.version ?? 0) < issue.version) next.delete(issue.id)
      if (next.size !== rowOverrides.size) setRowOverrides(next)
    }
  })

  // A saved view's filters belong to the view (changed only through edit / "Save to this view").
  const persistFilters = (next: MyIssuesAppliedFilter[]) => { setFilters(next); if (!sourceView && !creatingView) writeValue(`${preferencesKey}:filters`, JSON.stringify(next)) }
  useEffect(() => {
    if (!savedView || viewEditor || typeof location === 'undefined') return
    const url = new URL(location.href)
    if (extraFilters.length) url.searchParams.set('filter', encodeFiltersParam(extraFilters))
    else url.searchParams.delete('filter')
    if (url.href !== location.href) history.replaceState(history.state, '', url)
  }, [extraFilters, savedView, viewEditor])
  const viewDefault = savedView ? displayFromSavedView(savedView, savedView.view) : creatingView ? draftDisplay(view, boardRoute, teamDefault, defaultDisplayOverrides) : withTeamDefault({ ...defaultDisplay(view, defaultDisplayOverrides), ...(boardRoute ? BOARD_ROUTE_DISPLAY : {}) }, teamDefault)
  const changeDisplay = useStableCallback((next: MyIssuesDisplayOptions) => {
    if (viewSaving) return
    setDisplay(next)
    // Never write through to a shared saved view; "Save as default for view" does that explicitly.
    // A new view draft starts from the defaults every time; only a saved view or team page remembers its display.
    if (creatingView) return
    const value = JSON.stringify(displaySnapshot(next))
    const written = ClientStorage.setString(personalViewKey ?? `${preferencesKey}:display`, value)
    if (viewEditor === 'edit' && personalViewKey) editVisit.current.lastDisplayWrite = written ? value : undefined
  })
  const resetDisplay = useStableCallback(() => {
    if (viewSaving) return
    setDisplay(viewDefault)
    editVisit.current.lastDisplayWrite = undefined
    if (!creatingView) removeValue(personalViewKey ?? `${preferencesKey}:display`)
  })
  const saveDisplayAsViewDefault = savedView && onUpdateSavedView ? () => {
    const submitted = personalViewKey ? ClientStorage.getString(personalViewKey) : undefined
    void onUpdateSavedView(savedView.id, { display: displaySnapshot(display) })
      .then(() => { if (personalViewKey && personalDisplayUnchanged(personalViewKey, submitted)) removeValue(personalViewKey); toast.success('Saved as default for view') })
      .catch(() => toast.error('Could not save view default'))
  } : scope.kind === 'team' ? () => {
    const snapshot = displaySnapshot(display)
    void updateStructuredTeamSettings(scope.team.id, { issueViewDefaults: { [teamViewKey]: snapshot } })
      .then(() => { setTeamDefault(snapshot); removeValue(`${preferencesKey}:display`); toast.success(`Saved as ${scope.team.name} default`) })
      .catch(() => toast.error('Could not save team default'))
  } : undefined
  const saveDefault = useStableCallback(() => { if (!viewSaving) saveDisplayAsViewDefault?.() })
  const canSaveDefault = Boolean(saveDisplayAsViewDefault)
  const menuGroups = useMemo(() => usesPagedList ? pagedGroups : groupSummaries(groups), [usesPagedList, pagedGroups, groups])
  const displayModified = !issueDisplayEqual(display, viewDefault)
  const displayMenuProps = useMemo(() => ({
    phoneIssueMenu: true,
    desktopIssueMenu: desktop,
    hiddenProperties: desktop ? unavailableDisplayProperties(data, scopeTeamIds ? [...scopeTeamIds] : undefined) : undefined,
    hideCompletedIssues: view !== 'all',
    groups: menuGroups,
    labelGroupOptions: labelGroupOptions(data, "issue", scopeTeamIds ? [...scopeTeamIds] : undefined),
    availableGroupings: scope.kind === 'team' ? availableIssueGroupings(data, 'team', scopeTeamIds ? [...scopeTeamIds] : undefined) : undefined,
    toggles: displayToggles(scope.kind === 'team' ? scope.team.id : undefined, data),
    modified: displayModified,
    onReset: displayModified ? resetDisplay : undefined,
    resetLabel: desktop ? 'Reset' : savedView ? 'Reset to view default' : teamDefault ? 'Reset to team default' : 'Reset to default',
    onSaveDefault: displayModified && canSaveDefault ? saveDefault : undefined,
    saveDefaultLabel: desktop && scope.kind === 'team' && !savedView ? 'Set default for everyone' : savedView ? 'Save as default for view' : 'Save as team default',
  }), [desktop, data, scopeTeamIds, view, menuGroups, scope, displayModified, resetDisplay, savedView, teamDefault, canSaveDefault, saveDefault])
  // ⌘K: the reference app's customer display commands (Grouping › Customer, View ordering › By customer count…).
  useRegisterDisplayCommands(!refreshing && data.workspaceSettings.featureFlags['customer-requests'] !== false ? () => [
    { id: 'display-grouping-customer', kind: 'grouping', path: ['Grouping', 'Customer'], value: 'customer', current: display.grouping === 'customer', run: () => changeDisplay({ ...display, grouping: 'customer', subGrouping: display.subGrouping === 'customer' ? 'none' : display.subGrouping }) },
    { id: 'display-subgrouping-customer', kind: 'subGrouping', path: ['Sub-grouping', 'Customer'], value: 'customer', current: display.subGrouping === 'customer', run: () => changeDisplay({ ...display, subGrouping: 'customer', grouping: display.grouping === 'customer' ? 'none' : display.grouping }) },
    { id: 'display-ordering-customer-count', kind: 'ordering', path: ['View ordering', orderingCommandLabel('Customer count')], value: 'customerCount', current: display.ordering === 'customerCount', run: () => changeDisplay({ ...display, ordering: 'customerCount', orderDirection: undefined }) },
    { id: 'display-ordering-customer-revenue', kind: 'ordering', path: ['View ordering', orderingCommandLabel('Customer revenue')], value: 'customerRevenue', current: display.ordering === 'customerRevenue', run: () => changeDisplay({ ...display, ordering: 'customerRevenue', orderDirection: undefined }) },
  ] : undefined)
  const changeDetails = (open: boolean) => { setDetailsPreference({ key: detailsKey, open }); if (open) setInsightsOpen(false); writeValue(detailsKey, String(open)) }
  const changeInsights = (open: boolean) => { setInsightsOpen(open); if (open) { setDetailsPreference({ key: detailsKey, open: false }); setPreviewIssueId(undefined) } }
  const openIssueFromExplorer = (row: MyIssuesRowData) => {
    const issue = issuesById.get(row.id)
    if (!issue) {
      const generation = refreshGeneration.current
      void fetchIssueRecord(row.id, undefined, data.workspace.urlKey).then(issue => {
        if (generation === refreshGeneration.current) onOpenIssue(issue, boundedIssueSequence(rows.map(row => row.id), issue.id))
      }).catch(() => toast.error('Could not load issue'))
      return
    }
    // A custom details panel (profile aside) is not an issue preview pane: rows open the issue.
    if (previewOnOpen) setPreviewIssueId(issue.id)
    // Like the reference app, the issue's `3 / 19` position (and J / K) spans the whole visible list, not just its group.
    else onOpenIssue(issue, boundedIssueSequence(listGroups.flatMap(group => group.issues.map(row => row.id)), issue.id))
  }
  const splitOrigin = savedView
    ? { type: 'customView' as const, customViewId: savedView.id, label: savedView.name }
    : scope.kind === 'team'
      ? { type: 'teamView' as const, teamKey: scope.team.key, viewKind: view }
      : { type: 'issueView' as const, teamKey: data.teams[0]?.key }
  // AI filter applies several filters in one go; chain them on the latest list instead of the render-time snapshot.
  const latestFilters = useRef({ base: filters, extra: extraFilters })
  useInsertionEffect(() => { latestFilters.current = { base: filters, extra: extraFilters } })
  const filterTarget: 'base' | 'extra' = bandActive ? 'extra' : 'base'
  const setListFilters = useStableCallback((list: 'base' | 'extra', next: MyIssuesAppliedFilter[]) => {
    if (viewSaving) return
    latestFilters.current = { ...latestFilters.current, [list]: next }
    if (list === 'extra') setExtraFilters(next)
    else persistFilters(next)
  })
  const updateList = (list: 'base' | 'extra', change: (current: MyIssuesAppliedFilter[]) => MyIssuesAppliedFilter[]) => setListFilters(list, change(latestFilters.current[list]))
  const addFilter = (field: MyIssuesFilterKey, option: MyIssuesFilterOption) => {
    const label = ISSUE_FILTER_LABELS[field]
    if (!label) return
    setListFilters(filterTarget, toggleFilterOption(latestFilters.current[filterTarget], field, label, option))
  }
  const addAdvancedFilter = () => {
    const chip = createAdvancedFilter()
    setOpenAdvancedId(chip.id)
    setListFilters(filterTarget, [...latestFilters.current[filterTarget], chip])
  }
  const renderAdvanced = (list: 'base' | 'extra') => (filter: MyIssuesAppliedFilter) => filter.field !== 'advanced' ? undefined : <AdvancedFilterChip
    key={filter.id}
    defaultOpen={filter.id === openAdvancedId}
    filter={filter}
    filterOptions={filterOptions}
    onChange={tree => updateList(list, current => current.map(item => item.id === filter.id ? { ...item, tree } : item))}
    onOpenChange={open => { if (!open) setOpenAdvancedId(current => current === filter.id ? undefined : current) }}
    onRemove={() => updateList(list, current => current.filter(item => item.id !== filter.id))}
  />
  const filterBarProps = (list: 'base' | 'extra') => {
    const current = list === 'extra' ? extraFilters : filters
    return {
      filters: current,
      filterOptions: (filter: MyIssuesAppliedFilter) => filterOptions(filter.field),
      renderFilter: renderAdvanced(list),
      onAdd: () => setFilterOpenSignal(value => value + 1),
      onClear: () => setListFilters(list, []),
      onOperatorChange: (id: string, operator: MyIssuesAppliedFilter['operator']) => updateList(list, items => updateFilterOperator(items, id, operator)),
      onRemove: (id: string) => updateList(list, items => items.filter(filter => filter.id !== id)),
      onValuesChange: (id: string, options: MyIssuesFilterOption[]) => updateList(list, items => updateFilterValues(items, id, options)),
      ...(list === 'base' ? { onSave: () => setViewEditor('create'), saveLabel: t(desktop ? 'Save' : 'Create new view…') } : {}),
    }
  }

  const bulkChoices = useBulkChoices()
  const updateOne = async (row: MyIssuesRowData, input: IssueUpdateInput) => {
    if (isIssueChoice(input)) return onUpdateIssue(row.id, input)
    const sequence = Symbol()
    mutationSequence.current.set(row.id, sequence); retryUpdates.current.set(row.id, input)
    const snapshot = rowOverrides.get(row.id)
    setRowOverrides(current => new Map(current).set(row.id, optimisticExplorerRow(row, input, data)))
    setMutationErrors(current => withoutMapKey(current, row.id))
    const prior = mutationQueues.current.get(row.id)
    const request = (prior ? prior.catch(() => undefined) : Promise.resolve()).then(sessionWrite(() => onUpdateIssue(row.id, input)))
    mutationQueues.current.set(row.id, request)
    try {
      const updated = await request
      if (mutationSequence.current.get(row.id) === sequence) {
        setRowOverrides(current => new Map(current).set(row.id, issueToExplorerRow(updated, data.workspace.urlKey,data.issues,data)))
        retryUpdates.current.delete(row.id)
      }
      return updated
    } catch (failure) {
      if (mutationSequence.current.get(row.id) === sequence) {
        setRowOverrides(current => { const next = new Map(current); if (snapshot) next.set(row.id, snapshot); else next.delete(row.id); return next })
        setMutationErrors(current => withMapKey(current, row.id, failure instanceof Error ? failure.message : 'Could not update issue'))
      }
      throw failure
    } finally { if (mutationQueues.current.get(row.id) === request) mutationQueues.current.delete(row.id) }
  }
  const changeProperty = (row: MyIssuesRowData, property: MyIssuesEditableProperty, value: string | string[]) => {
    const update = explorerUpdateForProperty(property, value)
    if (!update) return
    void updateOne(row, update).catch(() => undefined)
  }
  const contextAction = async (row: MyIssuesRowData, action: MyIssuesContextAction) => {
    if (action === 'delete') { if (await confirmAction(`Delete ${row.identifier}?`,{description:'This cannot be undone.',confirmLabel:'Delete'})) await onDeleteIssues([row.id]); return }
    if (action === 'copy' || action === 'copyUrl') { await navigator.clipboard.writeText(`${location.origin}${row.href}`); return }
    if (action === 'copyId') { await navigator.clipboard.writeText(row.identifier); return }
    if (action === 'copyTitle') { await navigator.clipboard.writeText(row.title); return }
    const update = explorerUpdateForAction(action)
    if (update) await updateOne(row, update)
  }
  const summaryFilter = (tab: MyIssuesSummaryTab, item: MyIssuesSummaryItem) => addFilter(tab === 'labels' ? 'labels' : tab === 'projects' ? 'project' : 'priority', { id: item.id, label: item.label, color: item.color })
  const moveIssue = (row: MyIssuesRowData, sourceGroupId: string, targetGroupId: string, targetIndex: number) => {
    const targetGroup = groups.find(group => group.id === targetGroupId)
    if (!targetGroup) return
    const visibleOrder = groups.flatMap(group => group.issues).map(issue => issue.id)
    const baseOrder = [...manualOrder, ...visibleOrder.filter(id => !manualOrder.includes(id))]
    const without = baseOrder.filter(id => id !== row.id)
    const targetIssues = targetGroup.issues.filter(issue => issue.id !== row.id)
    const targetIds = targetIssues.map(issue => issue.id)
    const beforeId = targetIds[targetIndex]
    const afterId = targetIds[targetIndex - 1]
    const insertAt = beforeId ? without.indexOf(beforeId) : afterId ? without.indexOf(afterId) + 1 : without.length
    const nextOrder = [...without.slice(0, Math.max(0, insertAt)), row.id, ...without.slice(Math.max(0, insertAt))]
    setManualOrder(nextOrder); writeValue(`${preferencesKey}:order`, JSON.stringify(nextOrder))
    const sortOrder = targetIndex === 0 ? (targetIssues[0]?.sortOrder ?? 1) - 1 : targetIndex >= targetIds.length ? (targetIssues.at(-1)?.sortOrder ?? 0) + 1 : ((targetIssues[targetIndex - 1]?.sortOrder ?? 0) + (targetIssues[targetIndex]?.sortOrder ?? 0)) / 2
    const update: IssueUpdateInput = { sortOrder, ...(sourceGroupId === targetGroupId ? {} : explorerBoardGroupUpdate(row, display.grouping, targetGroupId, data, display.labelGroupId)) }
    void updateOne(row, update).catch(() => undefined)
  }
  const savedViewSnapshot = (): SavedViewMutationInput => ({ resource: 'issues', scope: scope.kind, teamId: scope.kind === 'team' ? scope.team.id : '', ownerId: data.viewer.id, view, filters: savableFilters(filters), display: displaySnapshot(display), ...(draftInsights ? { insights: draftInsights as unknown as Record<string, unknown> } : {}) })
  const previewTarget = initialSaveTarget ?? (scope.kind === 'team' ? { scope: 'team' as const, teamId: scope.team.id, label: scope.team.name, team: scope.team } : { scope: 'workspace' as const, label: data.workspace.name })
  const insightsView: SavedView = savedView ?? { id: creatingView ? '__new-view' : preferencesKey, name: scope.kind === 'team' ? scope.team.name : 'All issues', description: '', resource: 'issues', scope: previewTarget.scope, teamId: previewTarget.scope === 'team' ? previewTarget.teamId : '', ownerId: data.viewer.id, view, filters: effectiveFilters, display: displaySnapshot(display), insights: (draftInsights as unknown as Record<string, unknown> | undefined) ?? teamInsightDefault, createdAt: '', updatedAt: '' }
  const saveViewEditor = async (name: string, description: string, target: SavedViewTarget | undefined, visual: ViewVisual) => {
    if (viewSaving || refreshing) return
    const generation = refreshGeneration.current
    const visit = editVisit.current
    setViewSaving(true)
    try {
      if (viewEditor === 'edit' && savedView && onUpdateSavedView) {
        // Only what the card edits: the owner and resource stay; scope moves only through "Save to".
        const opened = { filters: savableFilters(openedSettings.filters), display: displaySnapshot(openedSettings.display) }
        const draft = { ...savedViewSnapshot(), name, description, ...visual }
        const shared = { ...savedView, display: { ...savedView.display, properties: [...viewDefault.properties] } }
        const patch = savedViewEdits(shared, opened, draft, target === initialSaveTarget ? undefined : target)
        const { lastDisplayWrite } = visit
        if (Object.keys(patch).length) await onUpdateSavedView(savedView.id, patch)

        // Reconcile this save even after leaving, but keep any newer personal display.
        if (personalViewKey && !issueDisplayEqual(openedSettings.display, display)
          && personalDisplayUnchanged(personalViewKey, lastDisplayWrite)) {
          const personal = remainingIssueDisplay(displaySnapshot(openedSettings.viewDefault), opened.display, draft.display!, patch.display ?? shared.display)
          if (Object.keys(personal).length) writeValue(personalViewKey, JSON.stringify(personal))
          else removeValue(personalViewKey)
        }
        if (visit !== editVisit.current) return
      } else if (onCreateSavedView) {
        const destination = target ?? initialSaveTarget
        const origin = window.location.pathname
        setPendingView({ name, ...visual })
        const created = await onCreateSavedView({ ...savedViewSnapshot(), name, description, ...visual, scope: destination.scope, teamId: destination.scope === 'team' ? destination.teamId : '' })
        if (visit !== editVisit.current || generation !== refreshGeneration.current) return
        const insightKey = `flow:saved-view:${insightsView.id}:insights`
        if (draftInsights && ClientStorage.getString(insightKey) === JSON.stringify(draftInsights)) removeValue(insightKey)
        if (onNavigateSavedView && window.location.pathname === origin) {
          startTransition(() => {
            onNavigateSavedView(created)
            setPendingView(undefined)
          })
        } else {
          setPendingView(undefined)
        }
      }
      setViewEditor(undefined)
      setBandCreateRestore(undefined)
      if (viewEditor === 'edit') onFinishEditSavedView?.()
    } catch {
      // The mutation handler reports the failure. Keep the editor and its draft available for retry.
      if (generation === refreshGeneration.current) setPendingView(undefined)
    } finally {
      if (generation === refreshGeneration.current) setViewSaving(false)
    }
  }
  // Band: "Save to this view" merges the temporary filters into the view (nothing else changes).
  const saveBandToView = () => {
    if (!savedView || !onUpdateSavedView || !extraFilters.length) return
    const merged = savableFilters([...filters, ...extraFilters])
    void onUpdateSavedView(savedView.id, { filters: merged }).then(() => { setFilters(merged); setExtraFilters([]) }).catch(() => undefined)
  }
  // Band: "Create new view…" opens the new-view card with the view's filters plus the temporary ones.
  const createViewFromBand = () => {
    setBandCreateRestore({ filters, extra: extraFilters })
    setFilters([...filters, ...extraFilters])
    setExtraFilters([])
    setViewEditor('create')
  }
  const cancelViewEditor = () => {
    if (viewSaving) return
    const mode = viewEditor
    setViewEditor(undefined)
    setEditorDraft(undefined)
    if (bandCreateRestore) { setFilters(bandCreateRestore.filters); setExtraFilters(bandCreateRestore.extra); setBandCreateRestore(undefined) }
    if (mode === 'edit') onFinishEditSavedView?.()
    else if (creatingView) onCancelCreateSavedView?.()
  }
  const clearAllFilters = () => setListFilters(filterTarget, [])
  // The reference app shortcuts: ⌥⇧F clear all filters, ⌥S save to this view, ⌥V create new view, ⌥F favorite view.
  const shortcutActions = useRef({ clearAllFilters, saveBandToView, createViewFromBand, openCreate: () => setViewEditor('create'), favorite: () => { if (savedView && onToggleSavedViewFavorite) void onToggleSavedViewFavorite(savedView) } })
  useInsertionEffect(() => { shortcutActions.current = { clearAllFilters, saveBandToView, createViewFromBand, openCreate: () => setViewEditor('create'), favorite: () => { if (savedView && onToggleSavedViewFavorite) void onToggleSavedViewFavorite(savedView) } } })
  useEffect(() => {
    if (refreshing || viewSaving) return
    const onKey = (event: KeyboardEvent) => {
      if (!event.altKey || event.metaKey || event.ctrlKey || event.defaultPrevented) return
      if ((event.target as HTMLElement | null)?.closest('input,textarea,[contenteditable=true],[role=textbox]')) return
      const actions = shortcutActions.current
      if (event.code === 'KeyF' && event.shiftKey) { event.preventDefault(); actions.clearAllFilters(); return }
      if (event.shiftKey) return
      if (event.code === 'KeyS' && bandActive && extraFilters.length) { event.preventDefault(); actions.saveBandToView() }
      else if (event.code === 'KeyV' && !viewEditor && !creatingView) { event.preventDefault(); if (savedView) { if (extraFilters.length) actions.createViewFromBand() } else actions.openCreate() }
      else if (event.code === 'KeyF' && savedView && !viewEditor) { event.preventDefault(); actions.favorite() }
    }
    addEventListener('keydown', onKey)
    return () => removeEventListener('keydown', onKey)
  }, [bandActive, creatingView, extraFilters.length, refreshing, savedView, viewEditor, viewSaving])
  const editorMode = viewEditor === 'edit' && savedView ? 'edit' : viewEditor ? 'create' : undefined
  // Suggestions follow filter changes: a view being edited keeps its own icon / description until its filters change.
  const openedSettings = useDepsSnapshot([editorMode, savedView?.id], () => ({ filters, display, viewDefault }))
  const filtersChanged = editorMode !== 'edit' || JSON.stringify(savableFilters(filters)) !== JSON.stringify(savableFilters(openedSettings.filters))
  const suggestion = useMemo(() => editorMode && filtersChanged ? suggestView(filters, { states: data.states, locale }) : {}, [data.states, editorMode, filters, filtersChanged, locale])
  const shownSavedView = savedView && editorMode === 'edit' && editorDraft ? { ...savedView, name: editorDraft.name.trim() || savedView.name, description: editorDraft.description, icon: editorDraft.visual.icon, color: editorDraft.visual.color } : savedView
  const visibleCount = usesPagedList ? pagedTotal : summaryRows.length
  const hiddenByFilters = clearableFilters.length ? Math.max(0, (data.issueCollectionPaged ? baseTotal ?? 0 : clientBaseCount ?? 0) - visibleCount) : 0
  const filteredEmptyState = effectiveFilters.length ? <NoMatchingIssues hidden={hiddenByFilters} onClear={clearAllFilters} disabled={viewSaving}/> : undefined
  const viewEmptyState = emptyState ?? filteredEmptyState ?? (desktop && scope.kind === 'team' && view === 'backlog' && !savedView && !creatingView
    ? <BacklogEmptyState onCreateIssue={onCreateIssue ? () => onCreateIssue({ teamId: scope.team.id, stateId: data.states.find(state => state.type === 'backlog' && (!state.teamId || state.teamId === scope.team.id))?.id }) : undefined}/>
    : undefined)
  const editorCard = editorMode && ((controls: ViewEditorControls) => <SavedViewEditor
    key={editorMode === 'edit' ? savedView?.id : duplicateFrom?.id}
    mode={editorMode}
    settingsChanged={() => filtersChanged || (!issueDisplayEqual(display, openedSettings.display) &&
      Object.keys(displayEdits(displaySnapshot(openedSettings.display), displaySnapshot(display), 'orderDirection')).length > 0)}
    ariaLabel={editorMode === 'edit' ? 'Edit view' : 'New view'}
    initialName={editorMode === 'edit' ? savedView!.name : duplicateFrom?.name ?? ''}
    namePlaceholder="All issues"
    suggestedName={suggestion.name}
    suggestedDescription={suggestion.description}
    suggestedIcon={suggestion.icon}
    initialDescription={editorMode === 'edit' ? savedView!.description : duplicateFrom?.description ?? ''}
    initialIcon={editorMode === 'edit' ? savedView!.icon : duplicateFrom?.icon}
    initialColor={editorMode === 'edit' ? savedView!.color : duplicateFrom?.color}
    initialTarget={editorMode === 'edit' ? initialSaveTarget : bandCreateRestore ? saveTargets.find(target => target.scope === 'personal') ?? initialSaveTarget : initialSaveTarget}
    saveTargets={saveTargets}
    saving={viewSaving}
    onCancel={cancelViewEditor}
    onDraftChange={setEditorDraft}
    onSave={(name, description, target, visual) => { void saveViewEditor(name, description, target, visual) }}
    actions={editorMode === 'edit'
      ? <MyIssuesFilterBar {...filterBarProps('base')} className={explorerStyles.cardBar} compact showEmpty wrap commands={<div className={explorerStyles.editorButtons}>{controls.filterButton}{controls.displayButton}</div>}/>
      : <>
          <div className={explorerStyles.editorFilters}>{controls.resourceTabs}<div className={explorerStyles.editorButtons}>{controls.filterButton}{controls.displayButton}</div></div>
          {filters.length > 0 && <MyIssuesFilterBar {...filterBarProps('base')} className={explorerStyles.cardBar} compact wrap commands={<span/>}/>}
        </>}
  />)

  const savedViewMenu = savedView && <SavedViewMenu
    view={savedView}
    users={data.users}
    teams={data.teams}
    subscriptionEvents={savedViewSubscriptionEvents}
    onEdit={() => { setViewEditor('edit'); onBeginEditSavedView?.() }}
    onDuplicate={onDuplicateSavedView ? () => onDuplicateSavedView(savedView) : undefined}
    onUpdate={onUpdateSavedView ? input => { void onUpdateSavedView(savedView.id, input) } : undefined}
    onSetSubscriptionEvents={onSetSavedViewSubscriptionEvents ? events => { void onSetSavedViewSubscriptionEvents(savedView, events) } : undefined}
    onCopy={() => { void navigator.clipboard.writeText(window.location.href) }}
    onExport={drillRows === loadingDrillRows ? undefined : () => {
      if (!usesPagedList) {
        exportIssuesCsv(rows, savedView.name)
        return
      }
      void readScopedIssueRecords(scopedDisplayQuery, workspaceKey)
        .then(issues => exportIssuesCsv(issues.map(issue => issueToExplorerRow(issue, workspaceKey, [], data)), savedView.name))
        .catch(() => toast.error(t('Could not load issues')))
    }}
    onDelete={() => { if (onDeleteSavedView) void confirmAction(`Delete view “${savedView.name}”?`,{confirmLabel:'Delete view'}).then(confirmed=>{if(confirmed)return onDeleteSavedView(savedView)}) }}
  />

  const canSetInsightsDefault = savedView ? Boolean(onUpdateSavedView) : creatingView || scope.kind === 'team' && (['admin', 'owner'].includes(data.viewerRole) || data.teamMembers.some(member => member.teamId === scope.team.id && member.userId === data.viewer.id && member.role === 'owner'))
  const saveInsightsDefault = useStableCallback(async (config: SavedViewInsightsConfig): Promise<void | false> => {
    if (viewSaving) return false
    const value = config as unknown as Record<string, unknown>
    if (savedView && onUpdateSavedView) await onUpdateSavedView(savedView.id, { insights: value })
    else if (scope.kind === 'team' && !creatingView) { await updateStructuredTeamSettings(scope.team.id, { issueViewInsights: { [teamViewKey]: value } }); setTeamInsightDefault(value) }
    else { setDraftInsights(config); return false }
  })
  const rowActions = { data, issuesById, onUpdateIssue, onDeleteIssues, onOpenIssue: (issue: Issue) => onOpenIssue(issue), onCreateIssue, onConvertIssue }
  return <IssueRowActionsProvider value={rowActions}>
    <IssueExplorerSurface
      viewSaving={viewSaving}
      refreshing={refreshing}
      onCreateIssue={onCreateIssue ? () => onCreateIssue(scope.kind === 'team' ? { teamId: scope.team.id } : undefined) : undefined}
      scopeName={scope.kind === 'team' ? scope.team.name : data.workspace.name}
      scopeTeam={scope.kind === 'team' ? scope.team : undefined}
      teamFavorite={teamFavorite}
      onToggleTeamFavorite={scope.kind === 'team' ? () => void toggleFavoriteFor(data, 'team', scope.team.id, undefined, teamFavorite) : undefined}
      teamNotificationsHref={scope.kind === 'team' ? settingsPath(data.workspace.urlKey, 'team', scope.team.key, 'notifications') : undefined}
      creatingView={creatingView}
      scopeHref={scope.kind === 'team' ? `/${data.workspace.urlKey}/team/${scope.team.key}/overview` : undefined}
      activeView={view}
      viewHref={viewHref}
      savedView={savedView}
      pendingView={pendingView}
      favorite={savedViewFavorite}
      savedViews={savedViews}
      savedViewHref={savedViewHref}
      filters={refreshing ? [] : filterTarget === 'extra' ? extraFilters : filters}
      displayOptions={display}
      detailsOpen={detailsOpen}
      insightsOpen={insightsOpen}
      itemCount={visibleCount}
      filterOpenSignal={filterOpenSignal}
      filterOptions={refreshing ? undefined : filterOptions}
      issueCountScope={refreshing ? undefined : { data, query: { teamId: scopedDisplayQuery.teamId, includeSubTeams: scopedDisplayQuery.includeSubTeams, archived: scopedDisplayQuery.archived, filter: { and: [...(scopeConditions ?? []), ...(view === 'backlog' ? [{ field: 'status', values: ['backlog'] }] : view === 'active' ? [{ field: 'status', values: ['unstarted', 'started'] }] : [])] } } }}
      onFilterToggle={addFilter}
      onDisplayOptionsChange={changeDisplay}
      onDetailsOpenChange={changeDetails}
      onInsightsOpenChange={changeInsights}
      onNavigateView={onNavigateView}
      onNewViewResourceChange={onNewViewResourceChange}
      onAddView={refreshing ? undefined : () => setViewEditor('create')}
      onSavedViewSelect={onNavigateSavedView}
      onToggleFavorite={() => { if (savedView && onToggleSavedViewFavorite) void onToggleSavedViewFavorite(savedView) }}
      viewActions={savedViewMenu}
      onOpenSidebar={onOpenSidebar}
      displayMenuProps={displayMenuProps}
      resourceHeader={resourceHeader}
      className={className}
      insightsLabel={insightsLabel ?? (savedView ? 'view insights' : 'insights')}
      viewEditor={editorCard || undefined}
      viewEditorMode={editorMode}
      draftName={editorDraft?.name.trim() || undefined}
      draftPlaceholder={suggestion.name}
      draftVisual={editorDraft?.visual}
      filterActive={bandActive && extraFilters.length > 0}
      onAdvancedFilter={refreshing ? undefined : addAdvancedFilter}
      filterBar={refreshing ? undefined : bandActive
        ? extraFilters.length > 0 && <MyIssuesFilterBar {...filterBarProps('extra')} className={bandStyles.band} compact wrap commands={<SavedViewBandCommands canUpdate={Boolean(onUpdateSavedView)} onClear={() => setExtraFilters([])} onCreate={createViewFromBand} onUpdate={saveBandToView}/>}/>
        : (!editorMode || pendingView) && <MyIssuesFilterBar {...filterBarProps('base')} className={explorerStyles.filterBar}/>}
      footer={bandActive && hiddenByFilters > 0 && (!desktop || visibleCount > 0) && <HiddenByFiltersFooter hidden={hiddenByFilters} onClear={clearAllFilters}/>}
    >
      {refreshing ? <SkeletonRows /> : <><IssuesSplitLayout
        detailsOpen={((detailsOpen && Boolean(previewIssue)) || split) && !insightsOpen}
        // The reference app: with no issue open, details sit beside the list — the view's
        // card stack on saved views, the shared summary card elsewhere (same
        // component as My issues); custom detailsPanel pages keep their own.
        aside={detailsOpen && editorMode !== 'create' && !previewIssue && !split && !insightsOpen && !detailsPanel && !savedView
          ? summaryLoading ? <MyIssuesDetailsPane open loading summary={summary} width={detailsWidth} onWidthChange={setDetailsWidth} onClose={() => changeDetails(false)}/>
            : <MyIssuesSummaryCard summary={summary} onItemSelect={summaryFilter}/>
          : savedView && detailsOpen && !previewIssue && !split && !insightsOpen ? <SavedViewDetailsPanel viewerId={data.viewer.id} viewerRole={data.viewerRole} authzEpoch={data.sync?.authzEpoch}
          inline
          belowFilterBar={Boolean((bandActive && extraFilters.length > 0) || viewEditor)}
          favorite={savedViewFavorite}
          menu={savedViewMenu}
          onClose={() => changeDetails(false)}
          onSummaryItemSelect={viewSaving ? undefined : (dimension, id, label, color) => addFilter(dimension, { id, label, color })}
          teams={data.teams}
          onToggleFavorite={() => { if (onToggleSavedViewFavorite) void onToggleSavedViewFavorite(savedView) }}
          rows={desktop ? summaryRows : rows}
          summaryQuery={usesPagedList ? pagedQuery : undefined}
          summaryRevision={data.issueCollectionRevision}
          summaryIssues={data.issues}
          summaryOptions={pickerOptions}
          team={data.teams.find(team => team.id === savedView.teamId)}
          users={data.users}
          view={shownSavedView!}
          workspace={data.workspace}
        /> : undefined}
        list={<>
      {usesPagedList ? <PagedIssueList
        data={data}
        query={pagedQuery}
        queryAtOpen={cutoff === openedAt ? undefined : buildPagedQuery(effectiveFilters, openedAt)}
        layout={display.layout === 'board' ? 'board' : 'list'}
        emptyGroups={groups.filter(group => !group.issues.length)}
        showEmptyGroups={display.showEmptyGroups}
        groupOrder={display.groupOrder}
        hiddenGroupIds={display.hiddenGroupIds}
        onHideGroup={id => changeDisplay({ ...display, hiddenGroupIds: [...display.hiddenGroupIds, id] })}
        onShowGroup={id => changeDisplay({ ...display, hiddenGroupIds: display.hiddenGroupIds.filter(value => value !== id) })}
        onMoveIssueRecord={(issue, input) => onUpdateIssue(issue.id, input)}
        onTotalChange={setPagedTotal}
        readBaseTotal={baseQuery ? readBaseTotal : undefined}
        onLoadedIssuesChange={issues => setPagedIssues(current => issues.length || current.length ? issues : current)}
        onGroupSummariesChange={desktop ? undefined : receiveGroups}
        emptyState={viewEmptyState}
        collapsedGroupIds={collapsedGroups}
        displayProperties={split || (detailsOpen && previewIssueId) ? splitProperties : display.properties}
        nestedSubIssues={display.nestedSubIssues}
        propertyOptions={pickerOptions}
        selectedIds={selection.selectedIds}
        activeIssueId={split ? previewIssueId : undefined}
        keyboardPreview={split}
        mutationErrors={mutationErrors}
        onOpenIssueRecord={previewOnOpen ? issue => { setPagedPreview(issue); setPreviewIssueId(issue.id) } : onOpenIssue}
        onCreateIssue={group => onCreateIssue?.(scope.kind === 'team' ? { ...group.createContext, teamId: scope.team.id } : group.createContext)}
        onGroupCollapsedChange={(id, collapsed) => setCollapsedGroups(current => { const next = new Set(current); if (collapsed) next.add(id); else next.delete(id); return next })}
        onPropertyChange={changeProperty}
        onPruneIssue={selection.pruneIssue}
        onSelectIssue={selection.selectIssue}
        onSelectIssues={selection.selectIssues}
        onContextAction={(row, action) => { void contextAction(row, action) }}
        onRetryMutation={row => { const input = retryUpdates.current.get(row.id); if (input) void updateOne(row, input).catch(() => undefined) }}
      /> : scopedDisplayResult.loading || scopedDisplayResult.error || display.layout !== 'board' || (desktop && filteredEmptyState && visibleCount === 0) ? <MyIssuesList
        groups={listGroups}
        loading={scopedDisplayResult.loading}
        error={scopedDisplayResult.error}
        onClearError={scopedDisplayResult.retry}
        windowed={windowedList}
        onHideGroup={groupId => changeDisplay({ ...display, hiddenGroupIds: [...new Set([...display.hiddenGroupIds, groupId])] })}
        selectedIds={selection.selectedIds}
        activeIssueId={split ? previewIssueId : undefined}
        collapsedGroupIds={collapsedGroups}
        displayProperties={split || (detailsOpen && previewIssueId) ? splitProperties : display.properties}
        nestedSubIssues={display.nestedSubIssues}
        emptyState={viewEmptyState}
        propertyOptions={pickerOptions}
        mutationErrors={mutationErrors}
        onCreateIssue={group => { const stateId = stateIdForExplorerGroup(group, data); const context = group.createContext ?? (stateId ? { stateId } : undefined); onCreateIssue?.(scope.kind === 'team' ? { ...context, teamId: scope.team.id } : context) }}
        onGroupCollapsedChange={(id, collapsed) => setCollapsedGroups(current => { const next = new Set(current); if (collapsed) next.add(id); else next.delete(id); return next })}
        onOpenIssue={openIssueFromExplorer}
        onPropertyChange={changeProperty}
        onRetryMutation={row => { const input = retryUpdates.current.get(row.id); if (input) void updateOne(row, input).catch(() => undefined) }}
        onSelectIssue={selection.selectIssue}
        onSelectIssues={selection.selectIssues}
        onContextAction={(row, action) => { void contextAction(row, action) }}
      /> : <IssueBoard
        groups={groups}
        showEmptyGroups={display.showEmptyGroups}
        hiddenGroupIds={display.hiddenGroupIds}
        properties={display.properties}
        propertyOptions={pickerOptions}
        selectedIds={selection.selectedIds}
        onCreateIssue={group => { const stateId = stateIdForExplorerGroup(group, data); const context = group.createContext ?? (stateId ? { stateId } : undefined); onCreateIssue?.(scope.kind === 'team' ? { ...context, teamId: scope.team.id } : context) }}
        onHideGroup={groupId => changeDisplay({ ...display, hiddenGroupIds: [...new Set([...display.hiddenGroupIds, groupId])] })}
        onShowGroup={groupId => changeDisplay({ ...display, hiddenGroupIds: display.hiddenGroupIds.filter(id => id !== groupId) })}
        onMove={moveIssue}
        onOpenIssue={openIssueFromExplorer}
        onPropertyChange={changeProperty}
        onSelectIssue={selection.selectIssue}
      />}
        </>}
        detail={
          previewIssue ? (
            <IssueViewSplitPage
              workspaceSlug={data.workspace.urlKey}
              origin={splitOrigin}
              selectedIssue={issueToExplorerRow(previewIssue, data.workspace.urlKey, data.issues, data)}
              preview={renderIssuePreview ? renderIssuePreview(previewIssue, () => setPreviewIssueId(undefined)) : undefined}
              onClose={() => setPreviewIssueId(undefined)}
            />
          ) : savedView ? (
            <SavedViewDetailsPanel viewerId={data.viewer.id} viewerRole={data.viewerRole} authzEpoch={data.sync?.authzEpoch}
              favorite={savedViewFavorite}
              menu={savedViewMenu}
              onClose={() => changeDetails(false)}
              onSummaryItemSelect={viewSaving ? undefined : (dimension, id, label, color) => addFilter(dimension, { id, label, color })}
              teams={data.teams}
              onToggleFavorite={() => { if (onToggleSavedViewFavorite) void onToggleSavedViewFavorite(savedView) }}
              rows={desktop ? summaryRows : rows}
              summaryQuery={usesPagedList ? pagedQuery : undefined}
              summaryRevision={data.issueCollectionRevision}
              summaryIssues={data.issues}
              summaryOptions={pickerOptions}
              team={data.teams.find(team => team.id === savedView.teamId)}
              users={data.users}
              view={shownSavedView!}
              workspace={data.workspace}
            />
          ) : (
            <IssueViewSplitPage
              workspaceSlug={data.workspace.urlKey}
              origin={splitOrigin}
              summary={summaryLoading ? undefined : summary}
              onClose={() => changeDetails(false)}
              onSummaryItemSelect={summaryFilter}
            />
          )
        }
        fallbackDetail={
          <>
            {(!savedView || previewIssue) && (!detailsPanel || previewIssue) && <MyIssuesDetailsPane
              open={detailsOpen}
              width={detailsWidth}
              onWidthChange={setDetailsWidth}
              onClose={() => { if (previewIssueId) setPreviewIssueId(undefined); else changeDetails(false) }}
              selectedIssue={previewIssue ? issueToExplorerRow(previewIssue, data.workspace.urlKey, data.issues, data) : undefined}
              previewContent={previewIssue && renderIssuePreview ? renderIssuePreview(previewIssue, () => setPreviewIssueId(undefined)) : undefined}
              summary={summary}
              loading={summaryLoading}
              onSummaryItemSelect={summaryFilter}
            />}
            {detailsPanel && detailsOpen && !previewIssue && !insightsOpen && detailsPanel}
            {savedView && detailsOpen && !previewIssue && <SavedViewDetailsPanel viewerId={data.viewer.id} viewerRole={data.viewerRole} authzEpoch={data.sync?.authzEpoch}
              favorite={savedViewFavorite}
              menu={savedViewMenu}
              onClose={() => changeDetails(false)}
              onSummaryItemSelect={viewSaving ? undefined : (dimension, id, label, color) => addFilter(dimension, { id, label, color })}
              teams={data.teams}
              onToggleFavorite={() => { if (onToggleSavedViewFavorite) void onToggleSavedViewFavorite(savedView) }}
              rows={desktop ? summaryRows : rows}
              summaryQuery={usesPagedList ? pagedQuery : undefined}
              summaryRevision={data.issueCollectionRevision}
              summaryIssues={data.issues}
              summaryOptions={pickerOptions}
              team={data.teams.find(team => team.id === savedView.teamId)}
              users={data.users}
              view={shownSavedView!}
              workspace={data.workspace}
            />}
          </>
        }
      />
      {drillRows && <InsightHiddenNotice hidden={drillRows.length - new Set(flatRowIds).size} onShow={() => changeDisplay(showDrillMatches(display, drillRows))}/>}
      {insightsView && insightsOpen && <SavedViewInsightsPanel
        allRows={insightRows}
        data={data}
        onClose={() => changeInsights(false)}
        onSave={saveInsightsDefault}
        canSetDefault={canSetInsightsDefault}
        viewSaving={viewSaving}
        viewTitle={savedView ? savedView.name : creatingView ? t('New view') : scope.kind === 'team' ? t(view === 'active' ? 'Active' : view === 'backlog' ? 'Backlog' : 'All issues') : t('All issues')}
        viewIcon={!savedView && scope.kind === 'team' ? <TeamIcon team={scope.team} size={14}/> : undefined}
        filterControl={{ filters: filterTarget === 'extra' ? extraFilters : filters, options: filterOptions, onToggle: addFilter, onAdvanced: addAdvancedFilter }}
        rows={activeInsightRows}
        query={data.issueCollectionPaged ? insightQuery : undefined}
        onDrillChange={setDrillRows}
        onOpenIssue={openIssueFromExplorer}
        view={insightsView}
      />}</>}
    </IssueExplorerSurface>
    {!refreshing && <MyIssuesBulkActionBar selectedIssues={selection.selectedIssues} destructiveActions={['archive', 'delete']} actionOptions={action => explorerBulkOptions(action, rowOptions(), { data, teamIds: selection.selectedIssues.map(issue => issue.teamId) })} onAction={(action, deleteRows, value) => {
      const submission = ++latestBulk.current
      const finish = (failed?: Iterable<string>) => { if (submission === latestBulk.current) selection.finishBulk(failed) }
      if (bulkChoices(action, deleteRows, value, finish)) return
      if (drillRows && action === 'estimate' && value) return void estimateDrillSelection(Number(value), finish)
      void executeExplorerBulkAction({ action, deleteRows, ids: selection.selectedIssues.map(issue => issue.id), value, data, issuesById, onUpdateIssue, onUpdateIssues: data.issueCollectionPaged || drillRows ? (ids, input) => onUpdateIssues(ids, input, bulkRows) : onUpdateIssues, onDeleteIssues }).then(result => { if (result !== null) finish() }, () => {})
    }} onClear={selection.clearSelection}/>}
  </IssueRowActionsProvider>
}

function exportIssuesCsv(rows: MyIssuesRowData[], name: string) {
  const quote = (value: unknown) => `"${String(value ?? '').replaceAll('"', '""')}"`
  const csv = [
    ['Identifier', 'Title', 'Status', 'Priority', 'Assignee', 'Project', 'Due date'],
    ...rows.map(row => [row.identifier, row.title, row.state.name, row.priority, row.assignee?.name ?? '', row.project?.name ?? '', row.dueDate ?? '']),
  ].map(line => line.map(quote).join(',')).join('\n')
  const url = URL.createObjectURL(new Blob([csv], { type: 'text/csv;charset=utf-8' }))
  const link = document.createElement('a')
  link.href = url; link.download = `${name.replace(/[^\p{L}\p{N}]+/gu, '-').replace(/^-|-$/g, '') || 'view'}.csv`; link.click()
  URL.revokeObjectURL(url)
}

function issuesForScope(issues: Issue[], scope: IssueExplorerPageProps['scope'], view: TeamIssuesRouteView, includeArchived = false, scopeTeamIds?: Set<string>) {
  return issues.filter(issue => (includeArchived || !issue.archivedAt) && (scope.kind === 'workspace' || (scopeTeamIds ? scopeTeamIds.has(issue.team.id) : issue.team.id === scope.team.id)) && (view === 'all' || (view === 'backlog' ? issue.state.type === 'backlog' : issue.state.type === 'unstarted' || issue.state.type === 'started')))
}

function deriveSummary(groups: MyIssuesGroupData[]): MyIssuesDetailsSummary {
  const issues = groups.flatMap(group => group.issues)
  return {
    labels: countItems(issues.flatMap(issue => issue.labels ?? []).map(item => ({ id: item.id, label: item.name, color: item.color }))),
    priority: countItems(issues.map(issue => ({ id: String(issue.priority), label: ['No priority', 'Urgent', 'High', 'Medium', 'Low'][issue.priority] }))),
    projects: countItems(issues.filter(issue => issue.project).map(issue => ({ id: issue.project!.id, label: issue.project!.name, color: issue.project!.color }))),
  }
}
function countItems(items: Omit<MyIssuesSummaryItem, 'count'>[]) { const values = new Map<string, MyIssuesSummaryItem>(); for (const item of items) values.set(item.id, { ...item, count: (values.get(item.id)?.count ?? 0) + 1 }); return [...values.values()].sort((a, b) => b.count - a.count) }
/** The board route keeps the reference board default: Manual ordering with empty columns shown. */
const BOARD_ROUTE_DISPLAY = { layout: 'board', showEmptyGroups: true, ordering: 'importance' } as const satisfies Partial<MyIssuesDisplayOptions>
/** The reference app defaults: a list groups by status and orders by priority; team/workspace/custom views hide triage issues (they live in Triage) while a new view draft shows them. */
function defaultDisplay(view: TeamIssuesRouteView, overrides?: Partial<MyIssuesDisplayOptions>): MyIssuesDisplayOptions { return { ...defaultMyIssuesDisplayOptions, ...(isDesktop() ? desktopDisplayDefaults() : {}), grouping: 'status', groupOrder: undefined, ordering: 'priority', completedWindow: view === 'all' ? 'all' : 'none', showTriageIssues: false, ...(isDesktop() ? {} : { properties: new Set(defaultMyIssuesDisplayOptions.properties) }), ...overrides } }
function initialPropertyFilters(data: BootstrapData, labelId?: string, statusId?: string): MyIssuesAppliedFilter[] | undefined {
  const filters: MyIssuesAppliedFilter[] = []
  const label = data.labels.find(item => item.id === labelId)
  if (label) { const value = { value: label.id, valueLabel: label.name, color: label.color }; filters.push({ id: `labels-${label.id}`, field: 'labels', fieldLabel: 'Labels', operator: 'is', ...value, values: [value] }) }
  const state = data.states.find(item => item.id === statusId)
  if (state) { const value = { value: state.id, valueLabel: state.name, color: state.color }; filters.push({ id: `status-${state.id}`, field: 'status', fieldLabel: 'Status', operator: 'is', ...value, values: [value] }) }
  return filters.length ? filters : undefined
}
function insightPropertyFilters(data: BootstrapData, filters: NonNullable<IssueExplorerPageProps['initialInsightFilters']>): MyIssuesAppliedFilter[] {
  const result: MyIssuesAppliedFilter[] = []
  const add = (field: 'status'|'assignee'|'labels', fieldLabel: string, values: Array<{id:string;label:string;color?:string}>) => {
    if (!values.length) return
    const mapped = values.map(item => ({ value:item.id, valueLabel:item.label, color:item.color }))
    result.push({ id:`insight-${field}`, field, fieldLabel, operator:'is', ...mapped[0], values:mapped })
  }
  add('status','Status',(filters.stateIds??[]).map(id=>data.states.find(item=>item.id===id)).filter((item):item is NonNullable<typeof item>=>Boolean(item)).map(item=>({id:item.id,label:item.name,color:item.color})))
  add('assignee','Assignee',(filters.assigneeIds??[]).map(id=>data.users.find(item=>item.id===id)).filter((item):item is NonNullable<typeof item>=>Boolean(item)).map(item=>({id:item.id,label:item.displayName})))
  add('labels','Labels',(filters.labelIds??[]).map(id=>data.labels.find(item=>item.id===id)).filter((item):item is NonNullable<typeof item>=>Boolean(item)).map(item=>({id:item.id,label:item.name,color:item.color})))
  return result
}
function filterInsightTeams(issues: Issue[], teamIds?: string[]) { return teamIds?.length ? issues.filter(issue=>teamIds.includes(issue.team.id)) : issues }
function readFilters(key: string): MyIssuesAppliedFilter[] { try { return normalizeStoredFilters(JSON.parse(localStorage.getItem(key) ?? '[]')) } catch { return [] } }
function draftDisplay(view: TeamIssuesRouteView, board: boolean, teamDefault?: Record<string, unknown>, overrides?: Partial<MyIssuesDisplayOptions>): MyIssuesDisplayOptions { return withTeamDefault({ ...defaultDisplay(view, { showTriageIssues: true, ...overrides }), ...(board ? BOARD_ROUTE_DISPLAY : {}) }, teamDefault) }
function readDisplay(key: string, view: TeamIssuesRouteView, board = false, teamDefault?: Record<string, unknown>, overrides?: Partial<MyIssuesDisplayOptions>): MyIssuesDisplayOptions { const fallback = withTeamDefault({ ...defaultDisplay(view, overrides), ...(board ? BOARD_ROUTE_DISPLAY : {}) }, teamDefault); try { const value = JSON.parse(localStorage.getItem(key) ?? 'null'); return value ? { ...fallback, ...value, properties: new Set(Array.isArray(value.properties) ? value.properties : [...fallback.properties]) } : fallback } catch { return fallback } }
function readBoolean(key: string, fallback: boolean) { try { const value = localStorage.getItem(key); return value == null ? fallback : value === 'true' } catch { return fallback } }
function isDesktop() { return window.matchMedia(DESKTOP_LAYOUT_QUERY).matches }
function subscribeDesktop(notify: () => void) {
  const media = window.matchMedia(DESKTOP_LAYOUT_QUERY)
  media.addEventListener('change', notify)
  return () => media.removeEventListener('change', notify)
}
function writeValue(key: string, value: string) { try { localStorage.setItem(key, value) } catch { /* Preferences are best-effort. */ } }
function removeValue(key: string) { try { localStorage.removeItem(key) } catch { /* Preferences are best-effort. */ } }
function personalDisplayUnchanged(key: string, submitted?: string) {
  return submitted !== undefined && ClientStorage.getString(key) === submitted
}
function readPersonalDisplay(key: string, view: SavedView, routeView: TeamIssuesRouteView): MyIssuesDisplayOptions {
  const fallback = displayFromSavedView(view, routeView)
  try { const value = JSON.parse(localStorage.getItem(key) ?? 'null'); return value ? { ...fallback, ...value, properties: new Set(Array.isArray(value.properties) ? value.properties : [...fallback.properties]) } : fallback } catch { return fallback }
}
function readOrder(key: string): string[] { try { const value = JSON.parse(localStorage.getItem(key) ?? '[]'); return Array.isArray(value) && value.every(item => typeof item === 'string') ? value : [] } catch { return [] } }
function filtersFromSavedView(view: SavedView): MyIssuesAppliedFilter[] { return normalizeStoredFilters(view.filters) }
function displayFromSavedView(view: SavedView, routeView: TeamIssuesRouteView): MyIssuesDisplayOptions {
  const fallback = defaultDisplay(routeView)
  const value = view.display && typeof view.display === 'object' ? view.display : {}
  return { ...fallback, ...value, properties: new Set(Array.isArray(value.properties) ? value.properties as MyIssuesProperty[] : [...fallback.properties]) } as MyIssuesDisplayOptions
}
function withTeamDefault(display: MyIssuesDisplayOptions, teamDefault?: Record<string, unknown>): MyIssuesDisplayOptions {
  if (!teamDefault) return display
  return { ...display, ...teamDefault, properties: new Set(Array.isArray(teamDefault.properties) ? teamDefault.properties as MyIssuesProperty[] : [...display.properties]) } as MyIssuesDisplayOptions
}
function displaySnapshot(display: MyIssuesDisplayOptions): Record<string, unknown> { return { ...display, properties: [...display.properties] } }

/** Display toggles the reference offers: triage when a team in scope uses triage, sub-teams when the team has any. */
function displayToggles(teamId: string | undefined, data: BootstrapData): ('triage' | 'subTeam')[] {
  const settings = data.teamSettings ?? {}
  const teamIds = teamId ? [teamId] : data.teams.map(team => team.id)
  const toggles: ('triage' | 'subTeam')[] = []
  if (teamIds.some(id => settings[id]?.triageEnabled)) toggles.push('triage')
  if (teamId && Object.values(settings).some(item => item?.parentTeamId === teamId)) toggles.push('subTeam')
  return toggles
}
