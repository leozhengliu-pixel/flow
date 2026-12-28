import { DeferredMenu } from '@/components/ui/deferred-menu'
import { useLabelPreview } from '@/lib/issue-label-choices'
import { useWindowedRows } from '@/hooks/use-windowed-rows'
import { LoaderResultCache } from '@/lib/loader-result-cache'
import { registerSessionCacheClearer } from '@/lib/session-cache-registry'
import { useStatusTime } from '@/components/issue-explorer/use-status-time'
import { useDepsSnapshot } from '@/hooks/use-deps-snapshot'
import { useLatestRef, useOptionalAction } from '@/hooks/use-latest-ref'
import { useLabelColors } from '@/hooks/use-label-colors'
import { FlowTooltip, TooltipShortcut } from '@/components/ui/tooltip'
import { createContext, memo, useCallback, useContext, useEffect, useId, useInsertionEffect, useMemo, useRef, useState, type CSSProperties, type KeyboardEvent, type MouseEvent, type ReactNode } from 'react'
import { useI18n } from '@/i18n/i18n'
import { Virtuoso, type Components } from 'react-virtuoso'
import * as ContextMenu from '@radix-ui/react-context-menu'
import * as Popover from '@radix-ui/react-popover'
import { Check, ChevronDown, Clock3, Link2 } from 'lucide-react'
import { PlusIcon } from '@/components/ui/view-action-icons'
import { SubmenuChevron } from '@/components/ui/submenu-chevron'
import { MenuSubmenu } from '@/components/ui/menu-submenu'
import { IssueReleaseChip, type IssueReleaseEntry } from '@/components/issue/issue-release-chip'
import type { MyIssuesProperty } from './my-issues-surface'
import { CalendarIcon, CycleIcon, LabelIcon, NoAssigneeIcon, NoProjectIcon, PriorityIcon, ProjectIcon, StatusIcon, WorkflowStatusGlyph } from '@/components/issue/issue-icons'
import { MilestoneProgressIcon } from '@/components/issue/milestone-progress-icon'
import { useMilestoneOverdue } from './use-milestone-overdue'
import { PropertyMenu, type PropertyMenuKind, type PropertyOption } from '@/components/property/property-menu'
import { LabelHoverPreview } from '@/components/property/label-hover-preview'
import { DueDatePicker } from '@/components/issue/due-date-picker'
import styles from './my-issues-list.module.css'
import { ContextMenuIcon } from './context-menu-icon'
import { IssueRowActionGroups, IssueRowEstimateItem, IssueRowMoreProperties } from './issue-row-actions'
import { useRowDirectory, RowLabelsContext, useIssueRowActions, useIssueRowShortcuts, useTeamEstimateSettings } from './use-issue-row-actions'
import { EstimateChip, EstimateIcon } from '@/components/issue/estimate-icon'
import { formatEstimatePoints, sumEstimatePoints, teamUsesEstimates } from '@/lib/estimates'
import { useListGroupCountMode } from '@/lib/list-group-count-mode'
import { workflowStateName } from '@/lib/team-workflow'
import { useTeamStatusOptions } from './use-team-status-options'
import { useIdentifierColumnWidth } from './identifier-column'
import { teamHasWorkflowState, teamWorkflowStates } from '@/lib/team-workflow'
import { AvatarImage, UserAvatar } from '@/components/ui/user-avatar'
import { avatarColor } from '@/components/issue/avatar-color'
import { usePeopleDirectory } from '@/components/property/people-context'
import { directoryPerson } from '@/lib/people'
import { AgentHover } from '@/components/agent/agent-hover-card'
import { IssueAssigneeSlot } from './issue-assignee-slot'
import { agentHoverProps } from '@/components/agent/agent-hover-props'
import { ASSIGNEE_INVITE_ID, assigneeShortcut } from '@/lib/agent-members'
import { openMemberInvite, viewerCanInvite } from '@/lib/invite-navigation'
import { FlowGlyph } from '@/components/ui/menu-glyphs'
import { IssueSLAIndicator } from '@/components/issue/issue-sla-indicator'
import { SubIssueProgressRing } from '@/components/issue/sub-issue-progress-ring'
import { CheckboxMark } from '@/components/ui/checkbox-mark'
import { LoadingContainer, LoadingListFooter } from '@/components/ui/loading-caret'
import type { ActivityEvent, FeatureSettings, IssueListSLA, TeamSettings } from '@/types/flow'
import { CustomerRevenueRowChip, CustomersRowChip } from '@/components/customer/customer-row-properties'
import { fetchIssueHistory } from '@/lib/api'
import { ApplicationStoreContext, StatusHistoryContext, WorkflowContext } from '@/store/application-store-contexts'
import { StatusHoverPreview } from '@/components/property/issue-property-hover'
import { labelChips, type LabelChip } from '@/lib/labels'
import { PersonHover } from '@/components/property/person-info'
import { isPeopleProperty } from '@/lib/people'
import { RowMenuContext, type RowMenuMoves, usePropertyCommand } from '@/components/property/use-property-command'
import { IssueWidgetAdornments } from '@/components/issues-split-view'
import { EMPTY_LINES, issueGroupLabel, nestedLinesByIssue } from '@/components/issue-explorer/issue-grouping'
import { CODING_STATE_LABELS } from '@/components/coding-sessions/coding-session-model'
import { useOptionalTranslate } from '@/i18n/i18n'
import { usePhoneLayout } from '@/hooks/use-phone-layout'
import { MenuFilter } from '@/components/ui/menu-filter'
import { useDesktopLayout } from '@/hooks/use-desktop-layout'
import { IssueGroupContextMenu, type IssueGroupMenuActions } from './issue-group-context-menu'

export type MyIssuesStateType = 'backlog' | 'unstarted' | 'started' | 'completed' | 'canceled'
export type MyIssuesContextAction = 'status' | 'priority' | 'assignee' | 'dueDate' | 'labels' | 'project' | 'cycle' | 'moreProperties' | 'createRelated' | 'markAs' | 'copy' | 'copyUrl' | 'copyId' | 'copyTitle' | 'convertTo' | 'move' | 'openIn' | 'runLoop' | 'favorite' | 'remind' | 'delete'
export type MyIssuesEditableProperty = 'removeLabel' | 'status' | 'priority' | 'assignee' | 'dueDate' | 'labels' | 'project' | 'cycle'
export interface MyIssuesContextOption { id: string; teamId?: string; /** An agent member: choosing it delegates instead of assigning (hover card shows the "Agent" pill). */ agent?: boolean; /** The agent's handle (lowercase username), shown in its hover card. */ handle?: string; label: string; color?: string; description?: string; issueCount?: number; scope?: string; groupId?: string; groupLabel?: string; groupColor?: string; avatarUrl?: string; kind?: MyIssuesEditableProperty; priority?: 0 | 1 | 2 | 3 | 4; shortcut?: string; stateType?: MyIssuesStateType; /** Replaces the default icon (the delegated agent hung under the assignee). */ icon?: ReactNode; /** Replaces the label text. */ labelContent?: ReactNode }
export interface MyIssuesRowPropertyOptions {
  status: MyIssuesContextOption[]
  priority: MyIssuesContextOption[]
  assignee: MyIssuesContextOption[]
  dueDate: MyIssuesContextOption[]
  labels: MyIssuesContextOption[]
  project: MyIssuesContextOption[]
  hasCycles?: boolean
  cycle?: MyIssuesContextOption[]
}

/** Values inherited from the group where an issue is being created. */
export interface MyIssuesCreateContext {
  title?: string
  description?: string
  teamId?: string
  stateId?: string
  priority?: 0 | 1 | 2 | 3 | 4
  assigneeId?: string
  projectId?: string
  projectMilestoneId?: string
  cycleId?: string
  labelIds?: string[]
  parentId?: string
  /** Prefilled-link extras (see lib/prefilled-issue-url). */
  estimate?: number
  dueDate?: string
  templateId?: string
  /** Relate the new issue to an existing one once it is created. */
  related?: { issueId: string; kind: 'related' | 'parent' | 'blocked' | 'blocking' }
}

export interface MyIssuesRowData {
  id: string
  version?: number
  teamId?: string
  teamName?: string
  identifier: string
  title: string
  description?: string
  href?: string
  priority: 0 | 1 | 2 | 3 | 4
  state: { id: string; teamId?: string; name: string; type: MyIssuesStateType; color: string }
  labels?: { id: string; name: string; color: string; description?:string; issueCount?:number; scope?:string; groupId?: string }[]
  project?: { id: string; name: string; color: string; icon?: string }
  assignee?: { id: string; name: string; avatarUrl?: string; color?: string }
  delegate?: { id: string; name: string; avatarUrl?: string; color?: string }
  creatorId?: string
  creatorName?: string
  creatorAvatarUrl?: string
  isAssignedToViewer?: boolean
  cycleId?: string
  cycleName?: string
  addedToCycle?: string
  agentSessionId?: string
  agentSessionState?: string
  suggestedLabelIds?: string[]
  suggestedAssigneeIds?: string[]
  suggestedProjectIds?: string[]
  suggestedTeamIds?: string[]
  suggestedDuplicateIds?: string[]
  suggestedRelatedIds?: string[]
  externalSource?: string
  autoClosed?: boolean
  autoClosedAt?: string
  triagedAt?: string
  /** In the team's triage queue (triage enabled, backlog, never accepted). */
  triage?: boolean
  templateId?: string
  initiativeIds?: string[]
  projectStatusId?: string
  projectStatusType?: string
  projectPriority?: number
  projectLabelIds?: string[]
  projectLeadId?: string
  projectMilestoneNames?: string[]
  /** Name of the milestone this issue is in (not the project's first milestone). */
  milestoneName?: string
  projectMilestoneId?: string
  milestoneProgress?: number
  rawMilestoneDate?: string
  customerIds?: string[]
  hasUnknownCustomer?: boolean
  customerOwnerIds?: string[]
  customerStatuses?: string[]
  customerTiers?: string[]
  customerRevenues?: number[]
  customerSizes?: number[]
  customerNames?: string[]
  /** Requesting customers (logo pile on the Customers display property). */
  customers?: Array<{ id: string; name: string; logoUrl?: string; annualRevenue?: number }>
  /** Customers with at least one important request. */
  importantCustomerIds?: string[]
  /** The reference app's customerCount: distinct requesting customers (unknown customers count once). */
  customerCount?: number
  /** Workspace revenue format/currency for the Customer revenue property. */
  customerRevenueSettings?: Partial<FeatureSettings>
  releaseIds?: string[]
  releasePipelineIds?: string[]
  releaseStages?: string[]
  releaseStatuses?: string[]
  hasReleasedRelease?: boolean
  /** When each of the issue's releases was released (Releases ▸ Released date matches any). */
  releasedDates?: string[]
  subscriberIds?: string[]
  relationTypes?: string[]
  hasLinks?: boolean
  linkCount?: number
  pullRequestCount?: number
  /** LS-0359 — dominant linked PR lifecycle for row chrome. */
  mixedPullRequestStates?: boolean
  pullRequestLifecycle?: 'open' | 'inReview' | 'approved' | 'merged' | 'closed' | 'draft'
  blockedByCount?: number
  blockingCount?: number
  blockedByIds?: readonly string[]
  blockingIds?: readonly string[]
  releaseCount?: number
  releases?: IssueReleaseEntry[]
  hasContent?: boolean
  estimate?: number
  dueDate?: string
  /** The issue owns a recurring schedule (its due date cannot be removed). */
  recurrence?: string
  sla?: IssueListSLA & { ruleName?: string }
  createdAt: string
  updatedAt: string
  completedAt?: string
  startedAt?: string
  statusChangedAt?: string
  statusIntervals?: { stateId: string; stateType?: string; enteredAt: string; exitedAt?: string }[]
  timeInStatusMinutes?: number
  myActivityAt?: string
  canceledAt?: string
  archivedAt?: string
  parentId?: string
  parent?: { id: string; identifier: string; title: string }
  ancestors?: { id: string; identifier: string; title: string }[]
  subIssueProgress?: { completed: number; total: number }
  subIssues?: MyIssuesRowData[]
  sortOrder?: number
  viewMatch?: boolean
}

export interface MyIssuesGroupData { id: string; label: string; /** The label is generated UI copy, not a user-defined name. */ translatableLabel?: boolean; stateType?: MyIssuesStateType; state?: MyIssuesRowData['state']; createContext?: MyIssuesCreateContext; issues: MyIssuesRowData[]; totalCount?: number; /** Set on sub-groups (display sub-grouping / board rows). */ parentGroupId?: string; parentLabel?: string; /** A label group's name shown before the label ("Group › Label"). */ labelPrefix?: string; /** The label colour shown as a dot before the name (label groupings). */ color?: string; /** A sub-group's primary group (its header in lists, its column on boards). */ parentGroup?: MyIssuesGroupMeta; /** A sub-group's place among every sub-group value (board row order). */ rowOrder?: number }
export type MyIssuesGroupMeta = Omit<MyIssuesGroupData, 'issues' | 'totalCount' | 'parentGroupId' | 'parentLabel' | 'parentGroup' | 'rowOrder'>

export interface MyIssuesListProps {
  groups: MyIssuesGroupData[]
  windowed?: boolean
  loading?: boolean
  error?: string
  selectedIds?: ReadonlySet<string>
  /** Row shown in the split-layout detail pane. */
  activeIssueId?: string
  collapsedGroupIds?: ReadonlySet<string>
  displayProperties?: ReadonlySet<MyIssuesProperty>
  nestedSubIssues?: boolean
  propertyOptions?: MyIssuesRowPropertyOptions
  mutationErrors?: ReadonlyMap<string, string>
  onClearError?: () => void
  onContextAction?: (issue: MyIssuesRowData, action: MyIssuesContextAction) => void
  onCreateIssue?: (group: MyIssuesGroupData) => void
  onGroupCollapsedChange?: (groupId: string, collapsed: boolean) => void
  onHideGroup?: (groupId: string) => void
  onOpenIssue?: (issue: MyIssuesRowData) => void
  onPropertyChange?: (issue: MyIssuesRowData, property: MyIssuesEditableProperty, value: string | string[]) => void | Promise<void>
  onRetryMutation?: (issue: MyIssuesRowData) => void
  onSelectIssues?: (ids: readonly string[]) => void
  onSelectIssue?: (issueId: string, selected: boolean, range: boolean) => void
  createIssueLabel?: string
  loadingMore?: boolean
  onEndReached?: () => void
  /** Replaces the default empty state. */
  emptyState?: ReactNode
  /** A flat list without group headers (e.g. an Insights selection). */
  hideGroupHeaders?: boolean
}

type MyIssuesListEntry =
  | { key: string; kind: 'group'; group: MyIssuesGroupData; collapsed: boolean }
  | { key: string; kind: 'parent'; group: MyIssuesGroupData; collapsed: boolean }
  | { key: string; kind: 'issue'; issue: MyIssuesRowData; nestedLines: readonly boolean[]; groupEnd: boolean }

const VIRTUALIZATION_THRESHOLD = 80
type MyIssuesListContext = { loadingMore: boolean }
const MY_ISSUES_VIRTUAL_COMPONENTS: Components<MyIssuesListEntry, MyIssuesListContext> = { Footer: MyIssuesVirtualFooter }

function MyIssuesVirtualFooter({ context }: { context: MyIssuesListContext }) {
  return context.loadingMore ? <LoadingListFooter label="Loading issues"/> : null
}

export function MyIssuesList({ groups, windowed = false, loading = false, error, selectedIds = EMPTY_SET, activeIssueId, collapsedGroupIds = EMPTY_SET, displayProperties = DEFAULT_PROPERTIES, nestedSubIssues=false, propertyOptions = EMPTY_OPTIONS, mutationErrors = EMPTY_ERRORS, onClearError, onContextAction, onCreateIssue, onGroupCollapsedChange, onHideGroup, onOpenIssue, onPropertyChange, onRetryMutation, onSelectIssue, onSelectIssues, createIssueLabel = 'Create new issue', loadingMore = false, onEndReached, emptyState, hideGroupHeaders = false }: MyIssuesListProps) {
  useIssueRowShortcuts()
  const overdue = useMilestoneOverdue(displayProperties.has('milestone'))
  const actions = useRowActions({ onOpen: onOpenIssue, onSelect: onSelectIssue, onPropertyChange, onContextAction, onRetryMutation })
  const entries = useMemo<MyIssuesListEntry[]>(() => groups.flatMap((group, index) => {
    const collapsed = collapsedGroupIds.has(group.id)
    const header: MyIssuesListEntry = { key: `group:${group.id}`, kind: 'group', group, collapsed }
    const parentCollapsed = Boolean(group.parentGroupId && collapsedGroupIds.has(group.parentGroupId))
    const parent: MyIssuesListEntry[] = group.parentGroupId && groups[index - 1]?.parentGroupId !== group.parentGroupId ? [{ key: `parent:${group.parentGroupId}`, kind: 'parent', group: parentGroupOf(groups, group), collapsed: parentCollapsed }] : []
    if (parentCollapsed) return parent
    if (collapsed) return [...parent, header]
    const nestedLines = nestedSubIssues ? nestedLinesByIssue(group.issues) : EMPTY_LINE_MAP
    return [...(hideGroupHeaders ? [] : [...parent, header]), ...group.issues.map((issue, index) => ({ key: `issue:${group.id}:${issue.id}`, kind: 'issue' as const, issue, nestedLines: nestedLines.get(issue.id) ?? EMPTY_LINES, groupEnd: index === group.issues.length - 1 }))]
  }), [collapsedGroupIds, groups, hideGroupHeaders, nestedSubIssues])
  const [localMoves] = useState<RowMenuMoves>(() => new Map())
  const reloadMoves = useContext(RowMenuContext)?.moves
  // Reloads follow the exact group row. Local moves can follow a unique issue across groups.
  const menuMoves = useMemo(() => {
    const rows = new Map<string, RowMenuMoves | undefined>()
    for (const group of groups) for (const { id } of group.issues) rows.set(id, rows.has(id) ? undefined : localMoves)
    return rows
  }, [groups, localMoves])
  useSelectHoveredRowWithX(entries, selectedIds, onSelectIssue)
  const desktopList = useDesktopLayout()
  const listId = useId()
  const { windowed: virtual, focus } = useWindowedRows(entries.length > (windowed ? 24 : VIRTUALIZATION_THRESHOLD))
  const identifierTarget = windowed ? `${listId}-${virtual ? 'virtual' : 'static'}` : undefined
  const identifiers = useMemo(() => groups.flatMap(group => group.issues.map(issue => issue.identifier)), [groups])
  const identifierColumn = useIdentifierColumnWidth(identifiers, windowed && (loading || error || !identifiers.length) ? '' : identifierTarget)
  const listStyle = { '--issue-identifier-width': identifierColumn.width === undefined ? 'max-content' : `${identifierColumn.width}px` } as CSSProperties
  const groupMenuActions = (group: MyIssuesGroupData): IssueGroupMenuActions => ({
    onCollapseAll: onGroupCollapsedChange ? () => groups.forEach(item => onGroupCollapsedChange(item.id, true)) : undefined,
    onSelectAll: onSelectIssues ? () => onSelectIssues(group.issues.map(issue => issue.id))
      : onSelectIssue ? () => group.issues.forEach(issue => onSelectIssue(issue.id, true, false)) : undefined,
    onHideGroup: onHideGroup ? () => onHideGroup(group.id) : undefined,
  })
  if (loading) return <LoadingContainer loading label="Loading issues"/>
  if (error) return <MyIssuesListError message={error} onRetry={onClearError}/>
  if (!groups.some(group => group.issues.length)) return emptyState ?? <MyIssuesListEmpty/>
  const renderEntry = (entry: MyIssuesListEntry) => entry.kind === 'parent'
    ? <div style={{ paddingBottom: entry.collapsed ? 4 : 2 }}><MyIssuesGroupHeader collapsed={entry.collapsed} createIssueLabel={createIssueLabel} group={entry.group} onCreateIssue={onCreateIssue} onGroupCollapsedChange={onGroupCollapsedChange} {...groupMenuActions(entry.group)}/></div>
    : entry.kind === 'group'
    ? <div style={{ paddingBottom: (entry.collapsed ? desktopList : !entry.group.issues.length) ? 4 : 2 }}><MyIssuesGroupHeader collapsed={entry.collapsed} createIssueLabel={createIssueLabel} group={entry.group} onCreateIssue={onCreateIssue} onGroupCollapsedChange={onGroupCollapsedChange} {...groupMenuActions(entry.group)}/></div>
    : <div style={{ paddingBottom: entry.groupEnd ? 2 : 0 }}><MyIssuesRow menuId={reloadMoves && entry.key} menuMoves={menuMoves.get(entry.issue.id)} reloadMoves={reloadMoves} issue={entry.issue} milestoneOverdue={overdue(entry.issue.rawMilestoneDate)} active={activeIssueId === entry.issue.id} selected={selectedIds.has(entry.issue.id)} displayProperties={displayProperties} nestedLines={entry.nestedLines} propertyOptions={propertyOptions} mutationError={mutationErrors.get(entry.issue.id)} {...actions}/></div>
  if (virtual) return <>{identifierColumn.probe}<Virtuoso {...focus}
    id={identifierTarget}
    className={styles.virtualList}
    role="list"
    aria-label="Issues"
    data={entries}
    computeItemKey={(_index, entry) => entry.key}
    components={MY_ISSUES_VIRTUAL_COMPONENTS}
    context={{ loadingMore }}
    initialItemCount={windowed ? 6 : 0}
    increaseViewportBy={{ top: 176, bottom: windowed ? 176 : 440 }}
    itemContent={(_index, entry) => renderEntry(entry)}
    endReached={() => onEndReached?.()}
    style={windowed ? undefined : listStyle}
  /></>
  return <div {...focus} id={identifierTarget} className={styles.list} role="list" aria-label="Issues" style={windowed ? undefined : listStyle}>
    {identifierColumn.probe}
    {groups.map((group, index) => {
      const collapsed = collapsedGroupIds.has(group.id)
      const nestedLines = nestedSubIssues ? nestedLinesByIssue(group.issues) : EMPTY_LINE_MAP
      const parentHeader = group.parentGroupId && groups[index - 1]?.parentGroupId !== group.parentGroupId
      const parentCollapsed = Boolean(group.parentGroupId && collapsedGroupIds.has(group.parentGroupId))
      const parentGroup = parentHeader ? parentGroupOf(groups, group) : undefined
      if (parentCollapsed && !parentGroup) return null
      return <section className={styles.group} data-collapsed={collapsed || undefined} key={group.id} aria-labelledby={hideGroupHeaders ? undefined : `my-issues-group-${group.id}`} data-subgroup={group.parentGroupId ? true : undefined}>
        {parentGroup && <MyIssuesGroupHeader collapsed={parentCollapsed} createIssueLabel={createIssueLabel} group={parentGroup} onCreateIssue={onCreateIssue} onGroupCollapsedChange={onGroupCollapsedChange} {...groupMenuActions(parentGroup)}/>}
        {!parentCollapsed && !hideGroupHeaders && <MyIssuesGroupHeader collapsed={collapsed} createIssueLabel={createIssueLabel} group={group} onCreateIssue={onCreateIssue} onGroupCollapsedChange={onGroupCollapsedChange} {...groupMenuActions(group)}/>}
        {!collapsed && !parentCollapsed && <div>{group.issues.map(issue => <MyIssuesRow key={issue.id} menuId={reloadMoves && `issue:${group.id}:${issue.id}`} menuMoves={menuMoves.get(issue.id)} reloadMoves={reloadMoves} issue={issue} milestoneOverdue={overdue(issue.rawMilestoneDate)} active={activeIssueId === issue.id} selected={selectedIds.has(issue.id)} displayProperties={displayProperties} nestedLines={nestedLines.get(issue.id)??EMPTY_LINES} propertyOptions={propertyOptions} mutationError={mutationErrors.get(issue.id)} {...actions}/>)}</div>}
      </section>
    })}
  </div>
}

/**
 * The primary group above its sub-groups (the design reference draws it as a full group header): its own label path,
 * colour and status, holding each issue once even when it sits in several sub-groups.
 */
function parentGroupOf(groups: MyIssuesGroupData[], group: MyIssuesGroupData): MyIssuesGroupData {
  const issues = new Map<string, MyIssuesRowData>()
  for (const item of groups) if (item.parentGroupId === group.parentGroupId) for (const issue of item.issues) issues.set(issue.id, issue)
  return { ...group.parentGroup, id: group.parentGroupId!, label: group.parentLabel ?? group.parentGroup?.label ?? '', issues: [...issues.values()] }
}

/** `estimateSum`: the group's estimate total ("Todo 2 △ 8"), shown when the issues' team uses estimates. */
export function MyIssuesGroupHeader({ collapsed, createIssueLabel, group, estimateSum: suppliedEstimate, onCreateIssue, onGroupCollapsedChange, ...actions }: IssueGroupMenuActions & { collapsed: boolean; createIssueLabel: string; group: MyIssuesGroupData; estimateSum?: number; onCreateIssue?: (group: MyIssuesGroupData) => void; onGroupCollapsedChange?: (groupId: string, collapsed: boolean) => void }) {
  const estimateSettingsFor = useTeamEstimateSettings()
  const estimateSum = useMemo(() => suppliedEstimate ?? sumEstimatePoints(group.issues, estimateSettingsFor), [suppliedEstimate, group.issues, estimateSettingsFor])
  const translate = useOptionalTranslate()
  const desktop = useDesktopLayout()
  const [hovered, setHovered] = useState(false)
  const [countChoice, setCountChoice] = useListGroupCountMode()
  const toggle = useOptionalAction(onGroupCollapsedChange && (() => onGroupCollapsedChange(group.id, !collapsed)))
  const create = useOptionalAction(onCreateIssue && (() => onCreateIssue(group)))
  const menuActions = {
    onCollapseAll: useOptionalAction(actions.onCollapseAll),
    onHideGroup: useOptionalAction(actions.onHideGroup),
    onSelectAll: useOptionalAction(actions.onSelectAll),
  }
  // The reference app's T: collapse or expand the group whose header the pointer is over.
  const latestToggle = useRef(toggle)
  useInsertionEffect(() => { latestToggle.current = toggle })
  const canToggle = Boolean(toggle)
  useEffect(() => {
    if (!hovered || !canToggle) return
    const keydown = (event: globalThis.KeyboardEvent) => {
      if (event.key.toLowerCase() !== 't' || event.metaKey || event.ctrlKey || event.altKey || event.shiftKey || event.defaultPrevented) return
      if (event.target instanceof Element && event.target.closest('input, textarea, select, [contenteditable="true"], [role="dialog"], [role="menu"]')) return
      event.preventDefault()
      latestToggle.current?.()
    }
    document.addEventListener('keydown', keydown)
    return () => document.removeEventListener('keydown', keydown)
  }, [hovered, canToggle])
  const labelColors = useLabelColors()
  // A label or label group bucket (sub-groups carry "parent::child" ids): never a status icon, even on phones.
  const labelGrouping = /^label(group)?-/.test(group.id.split('::').at(-1) ?? '')
  const label = issueGroupLabel(group, translate)
  const collapseButton = <button className={styles.collapseButton} aria-label={collapsed ? 'Expand group' : 'Collapse group'} aria-expanded={!collapsed} onClick={event => { if (event.altKey && menuActions.onCollapseAll) menuActions.onCollapseAll(); else toggle?.() }}><ChevronDown className={styles.groupChevron} size={12}/><svg className={styles.groupCaret} width="16" height="16" viewBox="0 0 16 16" aria-hidden="true"><path d="M6.75194 10.6239C6.41861 10.8183 6 10.5779 6 10.192V5.80802C6 5.42212 6.41861 5.18169 6.75194 5.37613L10.5096 7.56811C10.8404 7.76105 10.8404 8.23895 10.5096 8.43189L6.75194 10.6239Z" fill="currentColor"/></svg></button>
  const issueCount = group.totalCount ?? group.issues.length
  // The reference shows the estimate total beside the points icon when the team uses estimates, or just the count; clicking switches.
  const countMode = estimateSum === undefined ? <span className={styles.groupCount}>{issueCount}</span> : countChoice === 'points'
    ? <FlowTooltip key="points" raised label={<span><span className="flow-tooltip-row">{translate('Estimate points')}</span><span className="flow-tooltip-row">{translate('Click to show issue counts')}</span></span>}><button type="button" className={`estimate-chip ${styles.groupEstimate}`} aria-label={translate(estimateSum === 1 ? '{count} estimate point' : '{count} estimate points').replace('{count}', () => formatEstimatePoints(estimateSum))} data-my-issues-group-count="points" onClick={() => setCountChoice('issues')}><EstimateIcon size={14}/><span className="estimate-chip__value">{formatEstimatePoints(estimateSum)}</span></button></FlowTooltip>
    : <FlowTooltip key="issues" raised label={<span><span className="flow-tooltip-row">{translate('Issue count')}</span><span className="flow-tooltip-row">{translate('Click to show estimate points')}</span></span>}><button type="button" className={styles.groupCountButton} aria-label={translate(issueCount === 1 ? '1 issue' : `${issueCount} issues`)} data-my-issues-group-count="issues" onClick={() => setCountChoice('points')}>{issueCount}</button></FlowTooltip>
  const icon = group.state ?? (desktop || labelGrouping ? undefined : group.issues[0]?.state)
  const iconType = (desktop || labelGrouping) && !group.state && !group.id.startsWith('statustype-') ? undefined : group.stateType
  const canCreate = Boolean(group.createContext || group.stateType)
  return useDepsSnapshot([collapsed, toggle, create, canCreate, createIssueLabel, menuActions.onCollapseAll,
    menuActions.onHideGroup, menuActions.onSelectAll, label, translate, group.translatableLabel, labelColors, group.id,
    group.labelPrefix, group.parentGroupId, group.color, icon, iconType, issueCount, estimateSum, countChoice], () =>
    <IssueGroupContextMenu collapsed={collapsed} onCollapse={toggle} {...menuActions}><header className={styles.groupHeader} data-subgroup={group.parentGroupId ? true : undefined} data-label-color={group.color ? true : undefined} data-label-grouping={labelGrouping || undefined} style={group.color ? { '--group-label-color': labelColors.dot(group.color), '--group-label-tint': labelColors.tint(group.color) } as CSSProperties : undefined} data-my-issues-group-header onPointerEnter={() => setHovered(true)} onPointerLeave={() => setHovered(false)}>
    {toggle ? <FlowTooltip raised label={<span className="flow-tooltip-rows">
      <span className="flow-tooltip-row"><TooltipShortcut value="T"/>{translate(collapsed ? 'to expand group' : 'to collapse group')}</span>
      {menuActions.onCollapseAll && <span className="flow-tooltip-row"><TooltipShortcut value="⌥ Click"/>{translate('to collapse all')}</span>}
    </span>}><span className={styles.collapseTip}>{collapseButton}</span></FlowTooltip> : collapseButton}
    <GroupStateIcon state={icon} type={iconType}/>{group.color && <span className={styles.groupDot} aria-hidden="true"/>}<span data-i18n-ignore={group.translatableLabel ? undefined : true} id={`my-issues-group-${group.id}`} className={styles.groupName} data-my-issues-group-title>{group.labelPrefix && <><span data-i18n-ignore className={styles.groupPrefix}>{group.labelPrefix}</span><GroupPathChevron/></>}<span className={styles.groupText}>{label}</span></span>{countMode}
    {create && canCreate && <FlowTooltip raised align="end" label={translate('Add issue…')}><button className={styles.createButton} aria-label={createIssueLabel} data-my-issues-group-add onClick={create}><PlusIcon width={14} height={14}/></button></FlowTooltip>}
  </header></IssueGroupContextMenu>)
}

/** The reference app's X: toggle selection of the row under the pointer (or the focused row); Shift+X extends a range. */
function useSelectHoveredRowWithX(entries: MyIssuesListEntry[], selectedIds: ReadonlySet<string>, onSelect: MyIssuesListProps['onSelectIssue']) {
  const latest = useRef({ entries, selectedIds, onSelect })
  useInsertionEffect(() => { latest.current = { entries, selectedIds, onSelect } })
  useEffect(() => {
    const keydown = (event: globalThis.KeyboardEvent) => {
      if (event.key.toLowerCase() !== 'x' || event.metaKey || event.ctrlKey || event.altKey || event.defaultPrevented) return
      const target = event.target as HTMLElement | null
      if (target?.closest('input, textarea, select, [contenteditable="true"], [role="dialog"], [role="menu"]')) return
      const { entries, selectedIds, onSelect } = latest.current
      if (!onSelect) return
      const row = (document.activeElement as HTMLElement | null)?.closest<HTMLElement>('[data-issue-row-id]') ?? document.querySelector<HTMLElement>('[data-issue-row-id]:hover')
      const id = row?.dataset.issueRowId
      if (!id || !entries.some(entry => entry.kind === 'issue' && entry.issue.id === id)) return
      event.preventDefault()
      onSelect(id, !selectedIds.has(id), event.shiftKey)
    }
    document.addEventListener('keydown', keydown)
    return () => document.removeEventListener('keydown', keydown)
  }, [])
}

/** The reference phone "No priority" glyph: three short bars (the sprite glyph is used at other widths). */
function PhoneNoPriorityIcon() {
  const { t } = useI18n()
  return <svg className="priority priority-0" width={16} height={16} viewBox="0 0 16 16" fill="currentColor" role="img" aria-label={t('No Priority')}>
    <rect x="1.5" y="7.25" width="3" height="1.5" rx="0.5" opacity="0.9"/>
    <rect x="6.5" y="7.25" width="3" height="1.5" rx="0.5" opacity="0.9"/>
    <rect x="11.5" y="7.25" width="3" height="1.5" rx="0.5" opacity="0.9"/>
  </svg>
}
type RowProps = {
  menuId?: string
  menuMoves?: RowMenuMoves
  reloadMoves?: RowMenuMoves
  milestoneOverdue?: boolean
  issue: MyIssuesRowData; active?: boolean; selected?: boolean; displayProperties?: ReadonlySet<MyIssuesProperty>; nestedLines?:readonly boolean[]; propertyOptions?: MyIssuesRowPropertyOptions; mutationError?: string
  onContextAction?: (issue: MyIssuesRowData, action: MyIssuesContextAction) => void; onOpen?: (issue: MyIssuesRowData) => void
  onPropertyChange?: (issue: MyIssuesRowData, property: MyIssuesEditableProperty, value: string | string[]) => void | Promise<void>; onRetryMutation?: (issue: MyIssuesRowData) => void
  onSelect?: (issueId: string, selected: boolean, range: boolean) => void
}

// Menus follow directory changes independently of the memoised row.
const EMPTY_OPTIONS: MyIssuesRowPropertyOptions = { status: [], priority: [], assignee: [], dueDate: [], labels: [], project: [], cycle: [] }
const RowPickerOptions = createContext<MyIssuesRowPropertyOptions>(EMPTY_OPTIONS)

// List callbacks capture the current page and selection. Keep their presence in the
// render inputs and dispatch events to the latest committed handlers.
type RowActions = Pick<RowProps, 'onOpen' | 'onSelect' | 'onPropertyChange' | 'onContextAction' | 'onRetryMutation'>

function useRowActions(props: RowActions) {
  const latest = useLatestRef(props)
  const handlers = useMemo(() => ({
    onOpen: issue => latest.current.onOpen?.(issue),
    onSelect: (id, checked, range) => latest.current.onSelect?.(id, checked, range),
    onPropertyChange: (issue, property, value) => latest.current.onPropertyChange?.(issue, property, value),
    onContextAction: (issue, action) => latest.current.onContextAction?.(issue, action),
    onRetryMutation: issue => latest.current.onRetryMutation?.(issue),
  } satisfies RowActions), [latest])
  return {
    onOpen: props.onOpen && handlers.onOpen,
    onSelect: props.onSelect && handlers.onSelect,
    onPropertyChange: props.onPropertyChange && handlers.onPropertyChange,
    onContextAction: props.onContextAction && handlers.onContextAction,
    onRetryMutation: props.onRetryMutation && handlers.onRetryMutation,
  }
}

export const MyIssuesRow = memo(function MyIssuesRow(props: RowProps) {
  const handlers = useRowActions(props)
  const estimateSettingsFor = useTeamEstimateSettings()
  const index = useRowDirectory()
  const { propertyOptions = EMPTY_OPTIONS, menuMoves, reloadMoves, menuId = props.issue.id, ...row } = props
  const menu = useMemo(() => {
    const local = menuMoves && { id: row.issue.id, moves: menuMoves }
    return reloadMoves ? { id: menuId, moves: reloadMoves, local } : menuMoves && { id: menuId, moves: menuMoves }
  }, [menuMoves, reloadMoves, menuId, row.issue.id])
  const labels = useLabelPreview(row.issue.id, (row.displayProperties ?? DEFAULT_PROPERTIES).has('labels'))(row.issue)
  const project = index?.projectsById.get(row.issue.project?.id ?? '')
  const selection = useDepsSnapshot([index?.viewerRole, index?.preventGuestAgents, index?.users.get(row.issue.assignee?.id ?? ''),
    index?.states.get(row.issue.state.id), project?.name, project?.color, project?.icon, index?.cyclesById.get(row.issue.cycleId ?? ''),
    ...labels, ...labels.map(label => index?.labels.get(label.id))], () => ({ shownLabels: labels }))
  const { users } = usePeopleDirectory()
  const creator = (props.displayProperties ?? DEFAULT_PROPERTIES).has('creator') && props.issue.creatorId ? directoryPerson(users, props.issue.creatorId) : undefined
  return <RowMenuContext.Provider value={menu}><RowPickerOptions.Provider value={propertyOptions}><MyIssuesRowView {...row} shownLabels={selection.shownLabels} creator={creator} selection={selection} hasEstimateContext={Boolean(index)}
    estimateSettings={estimateSettingsFor(props.issue.teamId)}
    {...handlers}/></RowPickerOptions.Provider></RowMenuContext.Provider>
})

const MyIssuesRowView = memo(function MyIssuesRowView({ issue, shownLabels, milestoneOverdue, active = false, selected = false, displayProperties = DEFAULT_PROPERTIES, nestedLines=EMPTY_LINES, creator, mutationError, onContextAction, onOpen, onPropertyChange, onRetryMutation, onSelect, hasEstimateContext, estimateSettings }: RowProps & {
  hasEstimateContext: boolean; estimateSettings?: TeamSettings; creator?: ReturnType<typeof directoryPerson>; selection: object; shownLabels: NonNullable<MyIssuesRowData['labels']>
}) {
  const menu = useContext(RowMenuContext)
  const [labelsOpen, setLabelsOpen] = useState(() => (menu?.moves.get(menu.id) ?? menu?.local?.moves.get(menu.local.id))?.label === 'Labels')
  const labelOptions = useContext(RowLabelsContext)
  const nestedDepth=nestedLines.length
  const phone = usePhoneLayout()
  const t = useOptionalTranslate()
  const sessionLabel = phone && issue.delegate && issue.agentSessionState
    ? t(CODING_STATE_LABELS[issue.agentSessionState as keyof typeof CODING_STATE_LABELS] ?? issue.agentSessionState)
    : undefined
  // The chip shows only for teams that use estimates (any estimate outside an issue page provider).
  const showEstimate = displayProperties.has('estimate') && issue.estimate != null && issue.estimate >= 0 && (hasEstimateContext ? teamUsesEstimates(estimateSettings) : true)
  const open = () => onOpen?.(issue)
  const keydown = (event: KeyboardEvent<HTMLAnchorElement>) => { if (event.target === event.currentTarget && event.key === ' ') { event.preventDefault(); open() } }
  const click = (event: MouseEvent<HTMLAnchorElement>) => {
    if ((event.target as Element).closest('button,input,[role="checkbox"]')) { event.preventDefault(); return }
    if (onOpen && !event.metaKey && !event.ctrlKey && !event.shiftKey && event.button === 0) { event.preventDefault(); open() }
  }
  const columns = ['8px', 'var(--row-lead-column)', displayProperties.has('priority') && '16px', displayProperties.has('id') && 'var(--issue-identifier-width, 52px)', displayProperties.has('status') && 'var(--row-status-column,22px)', 'minmax(80px,1fr)', displayProperties.has('created') && '60px', displayProperties.has('updated') && '60px', displayProperties.has('myActivity') && '60px', displayProperties.has('timeInStatus') && '72px', displayProperties.has('links') && '52px', '18px'].filter(Boolean).join(' ')
  const change = (property: MyIssuesEditableProperty, value: string | string[]) => onPropertyChange?.(issue, property, value)
  const trigger = <div data-issue-row-container data-flow-menu-row>
      <a className={styles.row} style={{'--row-columns':columns,'--nested-depth':nestedDepth} as CSSProperties} data-issue-row-id={issue.id} data-selected={selected} data-active={active || undefined} aria-current={active || undefined} data-nested={nestedDepth>0} data-context={issue.viewMatch === false || undefined} href={issue.href} aria-label={rowAriaLabel(issue)} onClick={click} onKeyDown={keydown}>
        {nestedDepth>0&&<NestedIssueGuide lines={nestedLines}/>}
        <span aria-hidden="true"/><IssueCheckbox checked={selected} onChange={(checked, range) => onSelect?.(issue.id, checked, range)}/>
        {displayProperties.has('priority') && <RowPickerOptions.Consumer>{propertyOptions => <RowCommandPicker
          propertyLabel="Priority"
          label={`${priorityName(issue.priority)} Priority`}
          searchLabel="Change priority to..."
          tooltip="Set priority"
          tooltipShortcut="P"
          selectedIds={[String(issue.priority)]}
          options={propertyOptions.priority}
          onSelect={value => change('priority', value)}
          triggerClassName={`${styles.propertyTrigger} ${styles.priorityTrigger}`}
          trigger={phone && issue.priority === 0 ? <PhoneNoPriorityIcon/> : <PriorityIcon priority={issue.priority} size={16}/>}
        />}</RowPickerOptions.Consumer>}
        {displayProperties.has('id') && <span className={styles.identifier}>{issue.identifier}</span>}
        {displayProperties.has('status') && <RowStatusPicker issue={issue} onSelect={value => change('status', value)}/>}
        <div className={styles.titleProperties}>
          <span className={styles.title} data-row-title data-i18n-ignore>{issue.title}</span>
          {!nestedDepth&&issue.parent&&<IssueParentTrail ancestors={issue.ancestors??[issue.parent]}/>}
          {issue.subIssueProgress&&issue.subIssues?.length?<SubIssueProgress
            progress={issue.subIssueProgress}
            subIssues={issue.subIssues}
            onOpenSubIssue={onOpen}
          />:null}
          <span className={styles.badges}>
            <RowPickerOptions.Consumer>{propertyOptions => <>
            {displayProperties.has('labels') && (shownLabels.length || labelsOpen) ? <RowCommandPicker propertyLabel="Labels" kind="labels" multi onOpenChange={setLabelsOpen}
              label={shownLabels.length ? `Change labels. ${shownLabels.map(label => label.name).join(', ')} selected` : 'Change labels'}
              searchLabel="Change or add labels..." selectedIds={shownLabels.map(label => label.id)} options={() => labelOptions(propertyOptions, issue.teamId)} onSelect={value => change(shownLabels.some(label => label.id === value) ? 'removeLabel' : 'labels', value)} triggerClassName={styles.labelsTrigger} trigger={!shownLabels.length ? <LabelIcon size={14}/> : <span className={styles.badgeGroup}>{labelChips(shownLabels).map(chip => <span key={chip.key} className={styles.badgeSlot}>{chip.labels.length > 1 ? <MergedLabelBadge chip={chip} className={styles.badge} dotsClassName={styles.mergedDots}/> : <PropertyBadge label={chip.labels[0]} directory={() => propertyOptions.labels}/>}</span>)}</span>}/> : null}
        {displayProperties.has('project') && issue.project ? <RowCommandPicker propertyLabel="Project" kind="project" label={`Change project. Current project is ${issue.project.name}`} searchLabel="Set project..." selectedIds={[issue.project.id]} options={() => propertyOptions.project} onSelect={value => change('project', value)} triggerClassName={`${styles.propertyTrigger} ${styles.projectTrigger}`} trigger={<PropertyBadge color={issue.project.color}>{issue.project.name}</PropertyBadge>}/> : null}
            {displayProperties.has('cycle') && issue.cycleId ? <RowCommandPicker propertyLabel="Cycle" label={t('Change cycle. Current cycle is {name}').replace('{name}', () => issue.cycleName ?? issue.cycleId!)} searchLabel="Add to cycle..." selectedIds={[issue.cycleId]} options={() => propertyOptions.cycle ?? []} onSelect={value => change('cycle', value)} trigger={<span className={`${styles.dueDate} ${styles.cycleChip}`}><CycleIcon size={13}/><span data-i18n-ignore>{issue.cycleName ?? issue.cycleId}</span></span>}/> : null}
            </>}</RowPickerOptions.Consumer>
            {displayProperties.has('release') && issue.releases?.length ? <IssueReleaseChip className={styles.dueDate} releases={issue.releases}/> : null}
            {displayProperties.has('milestone') && issue.milestoneName ? <span className={styles.dueDate} aria-label={`Milestone ${issue.milestoneName}`}><MilestoneProgressIcon overdue={milestoneOverdue} progress={issue.milestoneProgress ?? 0} size={13} /><span data-i18n-ignore>{issue.milestoneName}</span></span> : null}
            {displayProperties.has('customers') && (issue.customerCount ?? issue.customerIds?.length ?? 0) > 0 ? <CustomersRowChip customers={issue.customers ?? []} customerCount={issue.customerCount ?? issue.customerIds?.length ?? 0} importantCustomerIds={issue.importantCustomerIds ?? []} settings={issue.customerRevenueSettings}/> : null}
            {displayProperties.has('customerRevenue') && issue.customers?.length ? <CustomerRevenueRowChip customers={issue.customers} settings={issue.customerRevenueSettings}/> : null}
            {displayProperties.has('dueDate') && issue.dueDate ? <DueDatePicker value={issue.dueDate} allowRemove={!issue.recurrence} onChange={value => change('dueDate', value)} ariaLabel={`Change due date. Current due date is ${formatDueDate(issue.dueDate)}`} triggerClassName={styles.propertyTrigger} trigger={<time className={styles.dueDate} dateTime={issue.dueDate}><CalendarIcon size={13}/>{formatDueDate(issue.dueDate)}</time>}/> : null}
            {displayProperties.has('pullRequests') || issue.blockedByCount || issue.blockingCount ? <IssueWidgetAdornments
              showPullRequests={displayProperties.has('pullRequests')}
              pullRequestLifecycle={issue.pullRequestLifecycle}
              mixedPullRequestStates={issue.mixedPullRequestStates}
              pullRequestCount={issue.pullRequestCount ?? 0}
              blockedByCount={issue.blockedByCount ?? 0}
              blockingCount={issue.blockingCount ?? 0}
              blockedByIds={issue.blockedByIds}
              blockingIds={issue.blockingIds}
            /> : null}
            {displayProperties.has('sla') && issue.sla && <IssueSLAIndicator compact sla={issue.sla} ruleName={issue.sla.ruleName}/>}
            {showEstimate && <EstimateChip className={styles.estimateChip} value={issue.estimate!} settings={estimateSettings} label={`Estimate ${issue.estimate}`}/>}
            {displayProperties.has('creator') && issue.creatorId ? <span className={styles.creatorAvatar} data-row-creator aria-label={`Creator ${issue.creatorName ?? creator?.displayName ?? ''}`.trim()}><UserAvatar avatarUrl={'creatorAvatarUrl' in issue ? issue.creatorAvatarUrl : creator?.avatarUrl} className={styles.avatar} color={avatarColor(issue.creatorId)} name={issue.creatorName ?? creator?.displayName ?? ''}/></span> : null}
            {displayProperties.has('assignee') ? <RowPickerOptions.Consumer>{propertyOptions => <IssueAssigneeSlot issue={issue} options={() => propertyOptions.assignee} onChange={value => change('assignee', value)} avatarClassName={styles.avatar} emptyClassName={styles.noAssignee} sessionLabel={sessionLabel}/>}</RowPickerOptions.Consumer> : null}
            {mutationError && <button type="button" className={styles.rowError} title={mutationError} onClick={() => onRetryMutation?.(issue)}>Retry</button>}
          </span>
        </div>
        {displayProperties.has('created') && <FlowTooltip align="end" label={`Created ${formatFullDate(issue.createdAt)}`}><time className={styles.rowDate} aria-label={`Created ${formatFullDate(issue.createdAt)}`} dateTime={issue.createdAt}>{formatRowDate(issue.createdAt)}</time></FlowTooltip>}
        {displayProperties.has('updated') && <FlowTooltip align="end" label={`Updated ${formatFullDate(issue.updatedAt)}`}><time className={styles.rowDate} aria-label={`Updated ${formatFullDate(issue.updatedAt)}`} dateTime={issue.updatedAt}>{formatRowDate(issue.updatedAt)}</time></FlowTooltip>}
        {displayProperties.has('myActivity') && <time className={styles.rowDate} aria-label={issue.myActivityAt ? `My activity ${formatFullDate(issue.myActivityAt)}` : 'No activity'} dateTime={issue.myActivityAt}>{issue.myActivityAt ? formatRowDate(issue.myActivityAt) : null}</time>}
        {displayProperties.has('timeInStatus') && (issue.timeInStatusMinutes == null
          ? <time className={styles.rowDate} aria-label="Time in status unavailable"/>
          : <RowStatusTime issue={issue}/>)}
        {displayProperties.has('links') && <span className={styles.rowDate} aria-label={issue.linkCount ? `${issue.linkCount} links` : 'No links'}>{issue.linkCount ? <><Link2 size={12}/>{issue.linkCount}</> : null}</span>}
        <span aria-hidden="true"/>
      </a>
      </div>
  return <DeferredMenu contextMenu trigger={trigger}>{slot => <ContextMenu.Root>
    <ContextMenu.Trigger asChild>{slot}</ContextMenu.Trigger>
    <ContextMenu.Portal><RowPickerOptions.Consumer>{propertyOptions => <IssueContextMenu editable={Boolean(onPropertyChange)} issue={issue} options={propertyOptions} onPropertyChange={change} onAction={onContextAction?action=>onContextAction(issue,action):undefined}/>}</RowPickerOptions.Consumer></ContextMenu.Portal>
  </ContextMenu.Root>}</DeferredMenu>
})

const EMPTY_LINE_MAP=new Map<string,readonly boolean[]>()
function NestedIssueGuide({lines}:{lines:readonly boolean[]}){return <span aria-hidden="true" className={styles.nestingGuide}>{lines.map((last,level)=>{const current=level===lines.length-1;if(!current&&last)return null;return <span className={`${styles.nestingSegment}${current?` ${styles.nestingCurrent}`:''}${current&&last?` ${styles.nestingLast}`:''}`} key={level} style={{'--nest-level':level} as CSSProperties}>{current&&<svg className={styles.nestingBranch} viewBox="0 0 10 9"><path d="M0 0h1v1c0 2.5 2.212 3.546 2.212 3.546L9.737 8.06c.568.306.094 1.186-.474.88l-6.48-3.488S0 4 0 1V0Z"/></svg>}</span>})}</span>}

export function IssueParentTrail({ancestors,board=false}:{ancestors:NonNullable<MyIssuesRowData['ancestors']>;board?:boolean}){if(!ancestors.length)return null;/* `ancestors` runs nearest parent first; the board card reads outermost first: root › … › parent. */const shown=board?[...ancestors].reverse():ancestors.slice(0,1);return <span className={`${styles.parentTrail}${board?` ${styles.boardParentTrail}`:''}`} data-i18n-ignore>{shown.map(parent=><span key={parent.id}><b>›</b>{parent.title}</span>)}</span>}

const statusClock = <Clock3 size={12}/>
const RowStatusTime = memo(function RowStatusTime({ issue }: { issue: MyIssuesRowData }) {
  const [ref, text] = useStatusTime<HTMLTimeElement>(issue)
  return <time ref={ref} className={styles.rowDate} aria-label={`${text} in status`}>{statusClock}{text}</time>
})

export function SubIssueProgress({progress,subIssues,onOpenSubIssue,className}:{progress:NonNullable<MyIssuesRowData['subIssueProgress']>;subIssues:MyIssuesRowData[];onOpenSubIssue?:(issue:MyIssuesRowData)=>void;className?:string}){
  const [open,setOpen]=useState(false),closeTimer=useRef<number|undefined>(undefined)
  const enter=()=>{if(closeTimer.current)window.clearTimeout(closeTimer.current);setOpen(true)},leave=()=>{closeTimer.current=window.setTimeout(()=>setOpen(false),100)}
  return <Popover.Root open={open} onOpenChange={setOpen}><Popover.Trigger asChild><button type="button" data-sub-issue-progress="" className={`${styles.subIssueProgress}${className?` ${className}`:''}`} aria-label={`${progress.completed} of ${progress.total} sub-issues completed`} onPointerEnter={enter} onPointerLeave={leave} onFocus={enter} onBlur={leave} onClick={event=>{event.preventDefault();event.stopPropagation();setOpen(value=>!value)}}><SubIssueProgressRing completed={progress.completed} total={progress.total}/><span>{progress.completed}/{progress.total}</span></button></Popover.Trigger><Popover.Portal><Popover.Content data-flow-motion="floating" className={styles.subIssuePopover} side="top" align="start" sideOffset={4} collisionPadding={8} onOpenAutoFocus={event=>event.preventDefault()} onCloseAutoFocus={event=>event.preventDefault()} onPointerEnter={enter} onPointerLeave={leave}>{subIssues.map(item=><button type="button" className={styles.subIssuePopoverRow} key={item.id} onClick={event=>{event.preventDefault();event.stopPropagation();setOpen(false);onOpenSubIssue?.(item)}}><StatusIcon state={{id:item.state.id,name:item.state.name,type:item.state.type,color:item.state.color}} size={16}/><span data-i18n-ignore>{item.title}</span></button>)}</Popover.Content></Popover.Portal></Popover.Root>
}

function RowStatusPicker({ issue, onSelect }: { issue: MyIssuesRowData; onSelect: (id: string) => void }) {
  const t = useOptionalTranslate()
  const options = useTeamStatusOptions(useContext(RowPickerOptions).status, issue.teamId)
  const workflow = useContext(WorkflowContext)
  const scope = JSON.stringify([workflow?.scope, issue.teamId])
  const choose = (id: string) => {
    if (options.some(option => option.id === id) && (!workflow || !issue.teamId || teamHasWorkflowState(workflow, issue.teamId, id))) onSelect(id)
  }
  const revision = JSON.stringify([scope, issue.id, issue.state.id, issue.version ?? issue.updatedAt])
  // Opening the menu hides the preview. Escape can restore it on the same row.
  const pending = useRef<{ controller: AbortController; signal: AbortSignal; done: Promise<ActivityEvent[]> } | undefined>(undefined)
  const read = useCallback((key: string, access?: AbortSignal) => {
    if (pending.current && !pending.current.signal.aborted) return pending.current.done
    const controller = new AbortController()
    const signal = access ? AbortSignal.any([controller.signal, access]) : controller.signal
    const done = fetchIssueHistory(issue.id, signal).then(page => {
      if (!signal.aborted) statusHistoryCache.set(key, page.activities)
      return page.activities
    }).finally(() => { if (pending.current?.controller === controller) pending.current = undefined })
    pending.current = { controller, signal, done }
    return done
  }, [issue.id])
  const release = useCallback(() => {
    pending.current?.controller.abort()
    pending.current = undefined
  }, [])
  useEffect(() => release, [release, revision])
  return <RowCommandPicker propertyLabel="Status" onPreviewEnd={release} label={`Change status. Current status is ${workflowStateName(issue.state, t)}`} searchLabel="Change status..." searchShortcut="S"
    key={scope} options={options} selectedIds={[issue.state.id]} onSelect={choose} hoverContent={<RowStatusHover key={JSON.stringify([issue.id, issue.state.id])} revision={revision} issue={issue} read={read}/>} hoverClassName="property-rich-hover" hoverPlacement="below"
    triggerClassName={`${styles.propertyTrigger} ${styles.statusTrigger}`} trigger={<StatusIcon state={issue.state} size={14}/>}/>
}

const statusHistoryCache = new LoaderResultCache<ActivityEvent[]>(undefined, 64)
registerSessionCacheClearer(() => statusHistoryCache.expire())

function RowStatusHover({ issue, revision, read }: { issue: MyIssuesRowData; revision: string; read: (key: string, access?: AbortSignal) => Promise<ActivityEvent[]> }) {
  const app = useContext(ApplicationStoreContext)
  const access = useContext(StatusHistoryContext)
  const [opened] = useState(access)
  const key = JSON.stringify([revision, access?.authority])
  const cached = useMemo(() => statusHistoryCache.get(key), [key])
  const [activities, setActivities] = useState(cached)
  if (cached && activities !== cached) setActivities(cached)
  useEffect(() => {
    if (cached || opened !== access) return
    let closed = false
    void read(key, access?.controller.signal).then(rows => { if (!closed) setActivities(rows) }, () => { if (!closed) setActivities([]) })
    return () => { closed = true }
  }, [access, cached, key, opened, read])
  if (opened !== access) return null
  const states = app?.data && issue.teamId ? teamWorkflowStates(app.data, issue.teamId) : app?.data?.states
  return <StatusHoverPreview state={issue.state} activities={activities ?? []} loading={!activities} issueCreatedAt={issue.createdAt} states={states} triagedAt={issue.triagedAt} inTriage={issue.state.id === 'triage'}/>
}

const ASSIGNEE_INVITE_OPTION: MyIssuesContextOption = { id: ASSIGNEE_INVITE_ID, label: 'Invite and assign…', groupLabel: 'New user', kind: 'assignee' }

function rowOptionName(option: MyIssuesContextOption, t: (source: string) => string) {
  const { id, label, kind, stateType } = option
  if (kind === 'status' && stateType) return workflowStateName({ id, name: label, type: stateType }, t)
  return id && kind && ['assignee', 'project', 'cycle', 'labels'].includes(kind) ? label : t(label)
}

export function RowCommandPicker({ propertyLabel, triggerId, label, multi = false, onSelect, options: sourceOptions, searchLabel, searchShortcut, selectedIds, trigger, triggerClassName, kind = 'standard', hoverContent, onPreviewEnd, hoverClassName, hoverPlacement, tooltip, tooltipShortcut, open, onOpenChange }: { propertyLabel: string; triggerId?: string; label: string; multi?: boolean; onSelect: (id: string) => void | Promise<void>; options: MyIssuesContextOption[] | (() => MyIssuesContextOption[]); searchLabel: string; searchShortcut?: string; selectedIds: string[]; trigger: ReactNode; triggerClassName?: string; kind?: PropertyMenuKind; hoverContent?: ReactNode; onPreviewEnd?: () => void; hoverClassName?: string; hoverPlacement?: 'left' | 'below'; /** A plain tooltip over the trigger (with its key), for pickers without a hover card. */ tooltip?: string; tooltipShortcut?: string; open?: boolean; onOpenChange?: (open: boolean) => void }) {
  const t = useOptionalTranslate()
  const assignee = propertyLabel === 'Assignee'
  const commandOptions = (present: boolean) => {
    const source = typeof sourceOptions === 'function' ? (present ? sourceOptions() : []) : sourceOptions
    const selected = !present && assignee ? source.find(option => option.id === selectedIds[0]) : undefined
    const options = present ? source : selected ? [selected] : []
    // Assignee pickers: number keys on "No assignee" (0) and the rows after it, agents without a pill but with a hover card, and an invite action under "New user".
    const rows = assignee && viewerCanInvite() ? [...options, ASSIGNEE_INVITE_OPTION] : options
    return rows.map((option, index) => ({ ...option, labelContent: option.labelContent ?? rowOptionName(option, t), i18nIgnore: true, ...(kind === 'labels' && option.kind === 'labels' && option.color && option.icon == null && !option.avatarUrl && option.id !== ASSIGNEE_INVITE_ID
      ? { dotClassName: styles.optionColor }
      : { icon: option.icon ?? <MyIssuesOptionIcon option={option}/> }), ...(option.id === ASSIGNEE_INVITE_ID ? { action: true } : option.agent ? agentHoverProps({ id: option.id, name: option.handle ?? option.label, displayName: option.label, avatarUrl: option.avatarUrl }) : {}), shortcut: option.kind === 'priority' ? option.id : option.kind === 'status' ? String(index + 1) : assignee && option.id !== ASSIGNEE_INVITE_ID ? assigneeShortcut(index) : option.shortcut }))
  }
  return <PropertyMenu label={propertyLabel} triggerId={triggerId} multiple={multi} selectedId={selectedIds[0]} selectedIds={selectedIds} options={commandOptions} kind={kind} searchPlaceholder={searchLabel} searchShortcut={searchShortcut ?? (assignee ? 'A' : undefined)} ariaLabel={label} triggerClassName={triggerClassName ?? styles.propertyTrigger} trigger={trigger} hoverContent={hoverContent} onPreviewEnd={onPreviewEnd} hoverClassName={hoverClassName} hoverPlacement={hoverPlacement} tooltip={tooltip} tooltipShortcut={tooltipShortcut} open={open} onOpenChange={onOpenChange} onChange={id => id === ASSIGNEE_INVITE_ID ? openMemberInvite() : onSelect(id)}/>
}

function IssueCheckbox({ checked, onChange }: { checked: boolean; onChange: (checked: boolean, range: boolean) => void }) {
  const click = (event: MouseEvent<HTMLButtonElement>) => { onChange(!checked, event.shiftKey) }
  return <span className={styles.checkboxCell}><button type="button" className={styles.checkbox} role="checkbox" aria-label="Select issue" aria-checked={checked} data-checked={checked} onClick={click}>{checked && <CheckboxMark/>}</button></span>
}

export function IssueContextMenu({ editable, issue, options, onPropertyChange, onAction }: { editable:boolean;issue:MyIssuesRowData;options: MyIssuesRowPropertyOptions; onPropertyChange: (property: MyIssuesEditableProperty, value: string | string[]) => void | Promise<void>; onAction?: (action: MyIssuesContextAction) => void }) {
  const phone = usePhoneLayout()
  const shownLabels = useLabelPreview(issue.id)(issue)
  const labelOptions = useContext(RowLabelsContext)
  const rowActions = useIssueRowActions()
  const statusOptions = useTeamStatusOptions(options.status, issue.teamId)
  return <ContextMenu.Content data-flow-motion="floating" data-phone-menu={phone ? '' : undefined} className={styles.contextMenu} collisionPadding={10}>
    {phone && <MenuFilter/>}
    <div className={styles.contextMenuList}>
    {editable&&<><ContextPropertySub label="Status" icon={<FlowGlyph name="rowStatus"/>} shortcut="S" options={() => statusOptions} selectedIds={[issue.state.id]} onSelect={id => onPropertyChange('status', id)}/>
    <ContextPropertySub label="Priority" shortcut="P" options={() => options.priority} selectedIds={[String(issue.priority)]} onSelect={id => onPropertyChange('priority', id)}/>
    <ContextPropertySub label="Assignee" shortcut="A" options={() => options.assignee} selectedIds={[issue.assignee?.id ?? '']} onSelect={id => onPropertyChange('assignee', id)}/>
    <ContextPropertySub label="Due date" shortcut="⇧ D" options={() => options.dueDate} selectedIds={[issue.dueDate ?? '']} onSelect={id => onPropertyChange('dueDate', id)}/>
    <ContextLabelsSub options={() => labelOptions(options, issue.teamId)} selectedIds={shownLabels.map(label => label.id)} onSelect={id => onPropertyChange(shownLabels.some(label => label.id === id) ? 'removeLabel' : 'labels', id)}/>
    <ContextPropertySub label="Project" shortcut="⇧ P" options={() => options.project} selectedIds={[issue.project?.id ?? '']} onSelect={id => onPropertyChange('project', id)}/>
    {editable && <IssueRowEstimateItem row={issue}/>}
    {(options.hasCycles ?? options.cycle?.some(option => option.id)) && <ContextPropertySub label="Cycle" shortcut="⇧ C" options={() => options.cycle??[]} selectedIds={[issue.cycleId ?? '']} onSelect={id => onPropertyChange('cycle', id)}/>}
    <IssueRowMoreProperties row={issue}/></>}
    {editable && rowActions && <IssueRowActionGroups row={issue} onDelete={onAction ? () => onAction('delete') : undefined}/>}
    {onAction&&!(editable&&rowActions)&&<>{editable&&<ContextMenu.Separator className={styles.menuSeparator}/>}<MenuSubmenu label="Copy" triggerProps={{ className: styles.menuItem }} trigger={<><ContextMenuIcon label="Copy"/><span>Copy</span><span className={styles.menuChevron} aria-hidden="true"><SubmenuChevron/></span></>} contentProps={{ 'data-flow-motion': 'floating', className: styles.contextSubmenu, sideOffset: 3, alignOffset: -5 }}><MyIssuesMenuItem action="copyUrl" label="Copy issue URL" shortcut="⌘ ⇧ ," onAction={onAction} submenu={false}/><MyIssuesMenuItem action="copyId" label="Copy issue ID" onAction={onAction} submenu={false}/><MyIssuesMenuItem action="copyTitle" label="Copy issue title" onAction={onAction} submenu={false}/></MenuSubmenu><ContextMenu.Separator className={styles.menuSeparator}/><MyIssuesMenuItem action="delete" label="Delete" shortcut="⌘ ⌫" danger onAction={onAction} submenu={false}/></>}
    </div>
  </ContextMenu.Content>
}

/** The row menu's Labels: the labels picker itself (search, team and workspace sections, a row per label group that opens its labels), as in the reference. */
function ContextLabelsSub({ options: source, selectedIds, onSelect }: { options: () => MyIssuesContextOption[]; selectedIds: string[]; onSelect: (id: string) => void | Promise<void> }) {
  const [open, setOpen] = useState(false)
  const options = open ? source() : EMPTY_OPTIONS.labels
  const labelOptions = useMemo<PropertyOption[]>(() => options.map(option => ({ id: option.id, label: option.label, color: option.color, description: option.description, issueCount: option.issueCount, scope: option.scope, groupId: option.groupId, groupLabel: option.groupLabel, groupColor: option.groupColor, i18nIgnore: true })), [options])
  return <MenuSubmenu label="Labels" open={open} onOpenChange={setOpen} triggerProps={{ className: styles.menuItem }} trigger={<><ContextMenuIcon label="Labels"/><span>Labels</span><kbd>L</kbd><span className={styles.menuChevron} aria-hidden="true"><SubmenuChevron/></span></>} contentProps={{ 'data-flow-motion': 'floating', className: `${styles.contextSubmenu} ${styles.contextLabelsSubmenu} property-command-surface property-command-labels`, sideOffset: 3, alignOffset: -5 }}>
    <PropertyMenu embedded multiple kind="labels" label="Labels" options={labelOptions} selectedIds={selectedIds} onChange={onSelect} onOpenChange={next => { if (!next) setOpen(false) }}/>
  </MenuSubmenu>
}

function ContextPropertySub({ label, icon, multi = false, onSelect, options: source, selectedIds, shortcut }: { label: string; icon?: ReactNode; multi?: boolean; onSelect: (id: string) => void | Promise<void>; options: () => MyIssuesContextOption[]; selectedIds: string[]; shortcut?: string }) {
  const [open, setOpen] = useState(false)
  const options = open ? source() : []
  const people = isPeopleProperty(label)
  const assignee = label === 'Assignee'
  // Assignee: number keys on "No assignee" (0) and the rows after it, no "Agent" pill, then "New user / Invite and assign…".
  const items = assignee ? options.map((option, index) => ({ ...option, shortcut: assigneeShortcut(index) })) : options
  const choose = (id: string) => id === ASSIGNEE_INVITE_ID ? openMemberInvite() : onSelect(id)
  return <MenuSubmenu label={label} open={open} onOpenChange={setOpen} triggerProps={{ className: styles.menuItem }} trigger={<>{icon ? <span className={styles.menuIcon} aria-hidden="true">{icon}</span> : <ContextMenuIcon label={label}/>}<span>{label}</span>{shortcut && <kbd>{shortcut}</kbd>}<span className={styles.menuChevron} aria-hidden="true"><SubmenuChevron/></span></>} contentProps={{ 'data-flow-motion': 'floating', className: styles.contextSubmenu, sideOffset: 3, alignOffset: -5,
    onKeyDown: assignee ? event => { if (!event.metaKey && !event.ctrlKey && !event.altKey && /^\d$/.test(event.key)) { const match = items.find(option => option.shortcut === event.key); if (match) { event.preventDefault(); setOpen(false); void choose(match.id) } } } : undefined }}>
    <ContextPropertyChoices {...{ open, setOpen, items, people, assignee, multi, selectedIds, choose }}/>
  </MenuSubmenu>
}

function ContextPropertyChoices({ open, setOpen, items, people, assignee, multi, selectedIds, choose }: {
  open: boolean; setOpen: (open: boolean) => void; items: MyIssuesContextOption[]
  people: boolean; assignee: boolean; multi: boolean; selectedIds: string[]; choose: (id: string) => void | Promise<void>
}) {
  const t = useOptionalTranslate()
  const { inputRef: commandInputRef, ...command } = usePropertyCommand({ open: open && people, options: items, personOptions: people, selectedIds, onSelect: option => choose(option.id), onOpenChange: setOpen })
  const selected = new Set(selectedIds)
  const sections = [{ id: 'all', label: undefined as string | undefined, options: people ? command.filteredOptions : items }, ...(assignee && !command.query && viewerCanInvite() ? [{ id: 'invite', label: 'New user', options: [ASSIGNEE_INVITE_OPTION] }] : [])]
  const row = (option: MyIssuesContextOption) => {
    const content = multi
      ? <ContextMenu.CheckboxItem className={styles.submenuItem} checked={selected.has(option.id)} onSelect={event => event.preventDefault()} onCheckedChange={() => void choose(option.id)}><span className={styles.optionCheckbox}>{selected.has(option.id) && <CheckboxMark/>}</span><MyIssuesOptionIcon option={option}/><span data-i18n-ignore>{rowOptionName(option, t)}</span></ContextMenu.CheckboxItem>
      : <ContextMenu.Item className={styles.submenuItem} onSelect={() => void choose(option.id)}><MyIssuesOptionIcon option={option}/><span data-i18n-ignore>{rowOptionName(option, t)}</span>{selected.has(option.id) && <Check className={styles.optionCheck} size={13}/>}{option.shortcut && <kbd>{option.shortcut}</kbd>}</ContextMenu.Item>
    if (option.agent) return <AgentHover key={option.id} agent={{ id: option.id, name: option.handle ?? option.label, displayName: option.label, avatarUrl: option.avatarUrl }}>{content}</AgentHover>
    return <PersonHover key={option.id || 'none'} userId={people && option.id !== ASSIGNEE_INVITE_ID ? option.id : undefined}>{content}</PersonHover>
  }
  return <>
    {people && <div className="property-command-search"><input ref={commandInputRef} aria-label={assignee ? 'Assign to…' : 'Search people'} placeholder={assignee ? 'Assign to…' : 'Search people…'} value={command.query} onChange={event => command.onQueryChange(event.target.value)} onKeyDown={event => { event.stopPropagation(); command.onKeyDown(event) }}/></div>}
    {sections.map(section => <ContextMenu.Group key={section.id}>{section.label && <ContextMenu.Label className={styles.groupLabel}>{section.label}</ContextMenu.Label>}{section.options.map(row)}</ContextMenu.Group>)}
  </>
}

function MyIssuesMenuItem({ action, danger, label, onAction, shortcut, submenu = true }: { action: MyIssuesContextAction; danger?: boolean; label: string; onAction: (action: MyIssuesContextAction) => void; shortcut?: string; submenu?: boolean }) {
  return <ContextMenu.Item className={styles.menuItem} data-danger={danger} onSelect={() => onAction(action)}><ContextMenuIcon label={label}/><span>{label}</span>{shortcut && <kbd>{shortcut}</kbd>}{submenu && <span className={styles.menuChevron} aria-hidden="true"><SubmenuChevron/></span>}</ContextMenu.Item>
}

function MyIssuesOptionIcon({ option }: { option: MyIssuesContextOption }) {
  if (option.kind === 'priority' && option.priority !== undefined) return <PriorityIcon priority={option.priority}/>
  if (option.kind === 'status' && option.stateType && option.color) return <StatusIcon state={{ id: option.id, name: option.label, type: option.stateType, color: option.color }} size={14}/>
  if (option.id === ASSIGNEE_INVITE_ID) return <FlowGlyph className="property-command-invite-icon" name="invitePlane" size={16}/>
  if (option.kind === 'assignee' && option.id) return <UserAvatar avatarUrl={option.avatarUrl} className={`core-person-picker-avatar ${styles.optionAvatar}`} color={avatarColor(option.id)} name={option.label}/>
  if (option.avatarUrl) return <AvatarImage className={styles.optionAvatar} src={option.avatarUrl} alt=""/>
  if (option.kind === 'project' && option.id) return <ProjectIcon className={styles.optionIcon} size={14} style={{ color: option.color }}/>
  if (option.color) return <i className={styles.optionColor} style={{ backgroundColor: option.color }}/>
  if (option.kind === 'assignee') return <NoAssigneeIcon className={styles.optionIcon} size={14}/>
  if (option.kind === 'project') return <NoProjectIcon className={styles.optionIcon} size={14}/>
  if (option.kind === 'dueDate') return <CalendarIcon className={styles.optionIcon} size={14}/>
  if (option.kind === 'cycle') return <CycleIcon noCycle={!option.id} className={styles.optionIcon} size={14}/>
  if (option.kind === 'labels') return <LabelIcon className={styles.optionIcon} size={14}/>
  return <span className={styles.optionSpacer}/>
}
/** The separator between a label group's name and the label in a "Group › Label" header. */
export function GroupPathChevron({ className = styles.groupPathChevron }: { className?: string }) {
  return <svg className={className} width="5" height="9" viewBox="0 0 5 9" aria-hidden="true"><path transform="rotate(-90 4.5 4.5)" d="M1.915.557a.667.667 0 0 0-.943.943l2.862 2.862a.942.942 0 0 0 1.333 0L8.028 1.5a.667.667 0 0 0-.943-.943L4.5 3.14 1.915.557Z" fill="currentColor"/></svg>
}
function GroupStateIcon({ state, type }: { state?: MyIssuesRowData['state']; type?: MyIssuesStateType }) { if (state?.id === 'triage') return <span className={styles.groupState}><WorkflowStatusGlyph state={state} size={14}/></span>; return state || type ? <span className={styles.groupState}><StatusIcon state={state ?? { id: type!, name: type!, type: type!, color: 'var(--theme-text-secondary)' }} size={14}/></span> : null }
/** Several labels of one multi-select group in one chip: their dots overlap, then the names ("Web, API"). */
export function MergedLabelBadge({ chip, className, dotsClassName }: { chip: LabelChip<{ id: string; color: string }>; className: string; dotsClassName: string }) {
  const labelColors = useLabelColors()
  return <span className={className} aria-label={chip.ariaLabel}><span className={dotsClassName} aria-hidden="true">{chip.colors.map((color, index) => <i key={chip.labels[index].id} style={{ backgroundColor: labelColors.dot(color) }}/>)}</span><span data-i18n-ignore>{chip.name}</span></span>
}
function PropertyBadge(props:{label:NonNullable<MyIssuesRowData['labels']>[number];directory:() => MyIssuesContextOption[]}|{children:ReactNode;color:string}){
  const labelColors=useLabelColors()
  if ('label' in props) {
    const { label } = props
    const badge = <span className={styles.badge}><i style={{ backgroundColor: labelColors.dot(label.color) }}/><span data-i18n-ignore>{label.name}</span></span>
    return <DeferredMenu hintOnly trigger={badge}>{slot =>
      <LabelHoverPreview label={label} directory={props.directory} side="bottom" align="start">{slot}</LabelHoverPreview>
    }</DeferredMenu>
  }
  return <span className={styles.badge}><i style={{backgroundColor:props.color}}/><span data-i18n-ignore>{props.children}</span></span>
}

export function MyIssuesListEmpty() { return <div className={styles.state} role="status"><span className={styles.emptyIcon}><Check size={15}/></span><strong>No issues</strong><p>No issues match this view.</p></div> }
export function MyIssuesListError({ message, onRetry }: { message: string; onRetry?: () => void }) {
  const t = useOptionalTranslate()
  return <div className={styles.state} role="alert"><strong>{t('Could not load issues')}</strong><p>{t(message)}</p>{onRetry && <button type="button" onClick={onRetry}>{t('Try again')}</button>}</div>
}

const EMPTY_SET = new Set<string>()
const EMPTY_ERRORS = new Map<string, string>()
const DEFAULT_PROPERTIES = new Set<MyIssuesProperty>(['id', 'status', 'assignee', 'priority', 'project', 'estimate', 'labels', 'created'])
function priorityName(priority: number) { return ['No', 'Urgent', 'High', 'Medium', 'Low'][priority] }
function rowAriaLabel(issue: MyIssuesRowData) { return `Select issue ${priorityName(issue.priority)} Priority ${issue.identifier} ${issue.title}` }
// Intl.DateTimeFormat construction is expensive (~0.1ms): build each formatter once, not per row render.
const ROW_DATE_FORMAT = new Intl.DateTimeFormat('en-US', { month: 'short', day: 'numeric' })
const FULL_DATE_FORMAT = new Intl.DateTimeFormat('en-US', { month: 'short', day: 'numeric', hour: 'numeric', minute: '2-digit', second: '2-digit' })
function formatRowDate(value: string) { return ROW_DATE_FORMAT.format(new Date(value)) }
function formatFullDate(value: string) { return FULL_DATE_FORMAT.format(new Date(value)) }
function formatDueDate(value: string) { return ROW_DATE_FORMAT.format(new Date(`${value}T00:00:00`)) }
