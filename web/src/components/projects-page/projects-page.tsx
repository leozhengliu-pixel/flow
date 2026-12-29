import { focusNextFrame, watchReloadFocus } from '@/components/ui/focus-next-frame'
import { firstById } from '@/lib/first-by-id'
import { pausePaging, retryAfter, stopWithReadSession, transientReadFailure } from '@/lib/read-retry'
import { useLatestRef, useStableCallback } from '@/hooks/use-latest-ref'
import { waitForVisibility } from '@/lib/wait-for-visibility'
import { ProjectUpdateDates } from '@/lib/entity-updates'
import { useCallback, useContext, useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react'
import { flushSync } from 'react-dom'
import { labelGroupOptions } from '@/components/issue-explorer/issue-grouping'
import { ApiError, singleReadAttempt } from '@/lib/api-client'
import { toast } from '@/lib/toast'
import { beginProjectRead, mergeProjectSummaries } from '@/lib/project-journal'
import { teamHierarchy, type TeamHierarchySettings } from '@/lib/team-hierarchy'
import type { BootstrapData, Customer, Initiative, Invitation, Issue, IssueLabel, LabelGroup, PersonalAgentSkill, Presence, Project, ProjectDependencyRelationInput, ProjectMilestone, ProjectRelation, ProjectStatus, ProjectTemplate, ProjectUpdate, SavedView, SavedViewMutationInput, Subscription, Team, User } from '@/types/flow'
import { customerRowDataFor, isCustomerNumberComparison, matchesCustomerNumberValues, matchesCustomerValues, projectCustomerRowData } from '@/components/issue-explorer/customer-filter'
import { customerFilterOptions } from '@/components/issue-explorer/issue-explorer-model'
import type { ProjectCustomerFilterChoice } from './project-customer-filter'
import { currentProjectMilestone, type indexMilestoneIssueProgress } from '@/components/issue/milestone-progress'
import { useMilestoneIssueProgress } from '@/components/issue/use-milestone-issue-progress'
import { displayEdits, savedViewEdits } from '@/components/issue-explorer/saved-view-edits'
import { SavedViewEditor, SavedViewMenu, type SavedViewTarget } from '@/components/issue-explorer/saved-view-editor'
import { NewProjectDialog, type NewProjectDraft, type NewProjectMilestoneDraft } from './new-project-dialog'
import { projectPeopleChoices } from './project-people'
import { ProjectsDataView, type ProjectAction, type ProjectPageItem, type ProjectProperty, type ProjectPropertyOptions } from './projects-data-view'
import { ProjectsPageSurface } from './projects-page-surface'
import { useDepsSnapshot } from '@/hooks/use-deps-snapshot'
import { DEFAULT_PROJECTS_DISPLAY, filterProjectsByLeadTeam, projectDisplayProperties, projectsDisplayEqual, type ProjectsDisplaySettings } from './projects-display-model'
import { ProjectsInsightsSidebar, type ProjectInsightFilter, type ProjectInsightMode } from './projects-insights-sidebar'
import { latestProjectUpdateDate, projectStatusesForLayout, useProjectsViewState } from './use-projects-view-state'
import { ProjectsFilterBar } from './projects-filter-bar'
import { SavedViewBandCommands } from '@/components/issue-explorer/saved-view-filter-band'
import { createProjectFilter, isProjectFilter, type ProjectFilter, type ProjectFilterField, type ProjectFilterOption } from './projects-filter-model'
import { ProjectsBulkActionBar, type ProjectBulkAction } from './projects-bulk-action-bar'
import { ViewGlyph, type ViewVisual } from '@/components/views/view-icon-picker'
import { normalizeProjectIcon } from '@/components/views/project-icon'
import { ProjectUpdatesPreview } from './project-updates-preview'
import { ProjectUpdateScheduleDialog } from '@/components/project-detail/project-update-schedule-dialog'
import { labelsForResource } from '@/lib/labels'
import { projectLabelOptions } from '@/components/property/project-label-menu-model'
import { ProjectStatusGlyph } from './project-property-picker'
import { confirmAction, promptAction } from '@/components/ui/action-dialog-service'
import { listProjectRecords, type ProjectCustomerSummary, type ProjectQueryPage } from '@/lib/api'
import { avatarColor } from '@/lib/avatar-color'
import { updatedProject } from '@/lib/confirmed-write'
import { markdownPlainText } from '@/lib/markdown-plain-text'
import { dependencyRelationsWithBlocker, isTimelineZoom, projectDependencyEdges } from './project-timeline-model'
import { projectTemplateChoices } from '@/lib/project-template-choice'
import { useProjectWindowFilterCounts, useProjectQueryWindow } from './project-query-window'
import { ProjectWindowPager } from './project-window-pager'
import { clearProjectWindowHandoff, readProjectWindowHandoff, writeProjectWindowHandoff } from '@/lib/project-window-handoff'
import type { ServerWindowQuery } from '@/lib/query-window-api'
import { ProjectWindowTimelineContext, projectWindowGroups } from './project-window-view'
import { projectSummaryText } from '@/lib/resource-bodies'

const EMPTY_PROJECTS: Project[] = []
const DIRECTORY_PAGE_SIZE = 100

type DirectoryCustomers = { summaries: Record<string, ProjectCustomerSummary>; customers: Customer[] }

function visibleDirectoryCustomers({ summaries, customers }: DirectoryCustomers, visible: Set<string>): DirectoryCustomers {
  const kept = Object.fromEntries(Object.entries(summaries).filter(([id]) => visible.has(id)))
  const ids = new Set(Object.values(kept).flatMap(summary => summary.customers.map(customer => customer.id)))
  return { summaries: kept, customers: customers.filter(customer => ids.has(customer.id)) }
}

/** The row's one-line summary falls back to the description as plain text (descriptions are stored as HTML). */
function descriptionPreview(description: string | undefined) {
  if (!description) return ''
  if (!/[<&]/.test(description)) return markdownPlainText(description)
  const text = typeof DOMParser === 'undefined' ? description.replace(/<[^>]*>/g, ' ') : new DOMParser().parseFromString(description, 'text/html').body.textContent ?? ''
  return markdownPlainText(text)
}

export type ProjectMutationInput = {
  templateId?: string
  name?: string
  summary?: string
  description?: string
  icon?: string
  color?: string
  statusId?: string
  priority?: number
  position?: number
  health?: Project['health']
  leadId?: string
  memberIds?: string[]
  labelIds?: string[]
  teamIds?: string[]
  dependencyIds?: string[]
  dependencyRelations?: ProjectDependencyRelationInput[]
  initiatives?: string[]
  customers?: string[]
  startDate?: string
  startDateResolution?: Project['startDateResolution'] | ''
  targetDate?: string
  targetDateResolution?: Project['targetDateResolution'] | ''
  slackChannelId?: string
  slackChannelName?: string
  updateCadence?: Project['updateCadence']
  updateSchedule?: Project['updateSchedule']
  archived?: boolean
}

export type ProjectCreateInput = Required<Pick<ProjectMutationInput, 'name'>> & ProjectMutationInput
  & { milestones?: string[]; milestoneDetails?: NewProjectMilestoneDraft[] }

export type ProjectsPageProps = {
  projects: Project[]
  projectUpdates?: Record<string, ProjectUpdate[]>
  projectStatuses?: ProjectStatus[]
  projectTemplates?: ProjectTemplate[]
  initiatives?: Initiative[]
  users: User[]
  teams: Team[]
  invitations?: Invitation[]
  presence?: Presence[]
  agentSkills?: PersonalAgentSkill[]
  labels?: IssueLabel[]
  labelGroups?: LabelGroup[]
  issues?: Issue[]
  /** Project relations (blocks / blocked by) for timeline dependency connectors. */
  projectRelations?: ProjectRelation[]
  loading?: boolean
  error?: string | null
  onCreateProject?: (input: ProjectCreateInput) => Promise<Project>
  onDeleteProject?: (projectId: string) => Promise<void>
  onOpenProject?: (project: Project) => void
  onOpenProjectIssues?: (project: Project) => void
  onRetry?: () => void
  onUpdateProject?: (projectId: string, input: ProjectMutationInput) => Promise<Project>
  onUpdateProjectMilestone?: (projectId: string, milestoneId: string, input: { targetDate?: string }) => Promise<ProjectMilestone>
  onOpenSidebar?: () => void
  onSetDisplayDefault?: (display: ProjectsDisplaySettings) => Promise<void>
  projectDisplayDefault?: Record<string, unknown>
  projectHref?: (project: Project) => string
  workspaceKey: string
  creatingView?: boolean
  savedView?: SavedView
  duplicateFrom?: SavedView
  editingView?: boolean
  savedViews?: SavedView[]
  scopeTeamId?: string
  /** Workspace feature flags; feature-dependent display properties (Initiatives, Customers) follow them. */
  featureFlags?: Record<string, boolean>
  /** Customers and their requests: the Customers / Customer revenue properties, orderings and filters. */
  customerData?: Pick<BootstrapData, 'customers' | 'customerRequests' | 'viewer' | 'users'> & Partial<Pick<BootstrapData, 'members' | 'customerStatuses' | 'customerTiers' | 'workspaceSettings' | 'workspace' | 'issueCollectionPaged' | 'issueCollectionRevision'>>
  teamSettings?: TeamHierarchySettings
  teamParents?: Record<string, string>
  viewerId?: string
  viewer?: User
  defaultSaveScope?: SavedView['scope']
  onCreateSavedView?: (input: SavedViewMutationInput) => Promise<SavedView>
  onUpdateSavedView?: (id: string, input: SavedViewMutationInput) => Promise<SavedView>
  onDeleteSavedView?: (view: SavedView) => Promise<void>
  savedViewSubscription?: Subscription
  onSetSavedViewSubscriptionEvents?: (view: SavedView, events: string[]) => Promise<void>
  /** Public sharing lives in the Views list row menu; the view header menu matches the reference app (no share item). */
  onShareSavedView?: (view: SavedView) => Promise<string | undefined>
  onDuplicateSavedView?: (view: SavedView) => void
  onBeginEditSavedView?: () => void
  onFinishEditSavedView?: () => void
  onNavigateAllViews?: () => void
  onNavigateNewView?: () => void
  onNavigateSavedView?: (view: SavedView) => void
  onNewViewResourceChange?: (resource: 'issues' | 'projects') => void
  onCreateProjectUpdate?: (projectId: string, input: { body: string; health?: Project['health'] }) => Promise<ProjectUpdate>
  onUpdateProjectUpdate?: (projectId: string, updateId: string, input: { body?: string; health?: Project['health'] }) => Promise<ProjectUpdate>
  onDeleteProjectUpdate?: (projectId: string, updateId: string) => Promise<void>
  onCommentProjectUpdate?: (projectId: string, updateId: string, body: string) => Promise<ProjectUpdate>
  onReactProjectUpdate?: (projectId: string, updateId: string, emoji: string) => Promise<ProjectUpdate>
  favoriteProjectIds?: string[]
  projectSubscriptions?: Subscription[]
  onToggleProjectFavorite?: (projectId: string, favorite: boolean) => Promise<void>
  onSetProjectSubscriptionEvents?: (projectId: string, events: string[]) => Promise<void>
  onCreateProjectReminder?: (projectId: string, remindAt: string) => Promise<unknown>
  createOnMount?: boolean
  initialTemplateId?: string
  onCloseCreate?: () => void
}

export function ProjectsPage({
  projects,
  projectUpdates = {},
  projectStatuses = [],
  projectTemplates = [],
  initiatives = [],
  users,
  teams,
  invitations = [],
  presence = [],
  agentSkills = [],
  labels = [],
  labelGroups = [],
  issues = [],
  favoriteProjectIds = [],
  projectSubscriptions = [],
  loading = false,
  error = null,
  onCreateProject,
  onDeleteProject,
  onOpenProject,
  onOpenProjectIssues,
  onRetry,
  onUpdateProject,
  onUpdateProjectMilestone,
  projectRelations,
  onToggleProjectFavorite,
  onSetProjectSubscriptionEvents,
  onCreateProjectReminder,
  onOpenSidebar,
  onSetDisplayDefault,
  projectDisplayDefault,
  projectHref,
  workspaceKey,
  creatingView = false,
  savedView,
  duplicateFrom,
  editingView = false,
  savedViews = [],
  scopeTeamId,
  featureFlags,
  customerData,
  teamSettings,
  teamParents,
  viewerId,
  viewer,
  defaultSaveScope,
  onCreateSavedView,
  onUpdateSavedView,
  onDeleteSavedView,
  savedViewSubscription,
  onSetSavedViewSubscriptionEvents,
  onDuplicateSavedView,
  onBeginEditSavedView,
  onFinishEditSavedView,
  onNavigateAllViews,
  onNavigateNewView,
  onNavigateSavedView,
  onNewViewResourceChange,
  onCreateProjectUpdate,
  onUpdateProjectUpdate,
  onDeleteProjectUpdate,
  onCommentProjectUpdate,
  onReactProjectUpdate,
  createOnMount = false,
  initialTemplateId,
  onCloseCreate,
}: ProjectsPageProps) {
  const sourceView = savedView ?? duplicateFrom
  const handoffScope = `${workspaceKey}:${viewerId ?? viewer?.id ?? ''}:${scopeTeamId ?? 'workspace'}:${sourceView?.id ?? 'all'}`
  const handoff = useMemo(() => readProjectWindowHandoff(handoffScope), [handoffScope])
  const draftFiltersKey = `flow:projects:draft-filters:${workspaceKey}:${scopeTeamId ?? 'workspace'}`
  const [projectFilters, writeProjectFilters] = useState<ProjectFilter[]>(() => { const params=new URLSearchParams(location.search),fallback:ProjectFilter[]=[];const label=labelsForResource(labels,'project',labelGroups).find(item=>item.id===params.get('label'));if(label)fallback.push({id:`labels-url-${label.id}`,field:'labels',fieldLabel:'Labels',operator:'is',values:[{id:label.id,label:label.name,color:label.color}]});const status=projectStatuses.find(item=>item.id===params.get('status'));if(status)fallback.push({id:`status-url-${status.id}`,field:'status',fieldLabel:'Status',operator:'is',values:[{id:status.name,label:status.name,color:status.color}]});return handoff?.filters ?? projectFiltersFromSavedView(sourceView,fallback.length?fallback:creatingView?readDraftFilters(draftFiltersKey):[]) })
  // The reference app: filters added on a saved view (outside edit mode) are temporary — the band with Clear / Save ⌄.
  const [extraFilters, setExtraFilters] = useState<ProjectFilter[]>(handoff?.extraFilters ?? [])
  const bandActive = Boolean(savedView && !editingView)
  const activeFilters = useMemo(() => bandActive && extraFilters.length ? [...projectFilters, ...extraFilters] : projectFilters, [bandActive, extraFilters, projectFilters])
  const projectFilterQuery = useMemo(() => activeFilters.map(filter => ({ field: filter.field, operator: filter.operator, values: filter.values.map(value => value.id) })), [activeFilters])
  const scopeIds = useMemo(() => scopeTeamId ? teamHierarchy(teams, teamSettings, teamParents).subtree(scopeTeamId) : undefined, [scopeTeamId, teamParents, teamSettings, teams])
  const windowTeamIds = scopeIds && [...scopeIds]
  const [windowQuery, setWindowQuery] = useState<ServerWindowQuery>({ schema: 1, display: DEFAULT_PROJECTS_DISPLAY, locale: navigator.language })
  const projectWindow = useProjectQueryWindow(workspaceKey, { teamId: windowTeamIds, archived: 'false', filter: projectFilterQuery, ...(windowQuery ? { window: { ...windowQuery, teamIds: windowTeamIds, filters: projectFilterQuery } } : {}) })
  // A workspace refresh can fill the project lookup while the directory
  // loads. Only directory rows carry authoritative counts in a paged workspace.
  const seedProjects = workspaceKey && customerData?.issueCollectionPaged ? EMPTY_PROJECTS : projects
  const [pagedProjects, setPagedProjects] = useState<Project[]>(projectWindow.enabled ? EMPTY_PROJECTS : seedProjects)
  const directoryRoot = useRef<HTMLDivElement>(null)
  const directoryRows = useLatestRef(pagedProjects)
  const [directoryLoading, setDirectoryLoading] = useState(seedProjects.length === 0)
  const [directoryLoadingMore, setDirectoryLoadingMore] = useState(false)
  const [directoryError, setDirectoryError] = useState<string | null>(null)
  const [directoryRetry, setDirectoryRetry] = useState(0)
  const [directoryHasMore, setDirectoryHasMore] = useState(false)
  const directoryWorkspaceId = customerData?.workspace?.id
  const directoryWorkspaceKey = customerData?.workspace?.urlKey
  const directoryViewerId = customerData?.viewer?.id
  const reconcileDirectory = useRef<((teams: Team[], projects: Project[], scope: Set<string> | undefined, matches: (project: Project) => boolean) => void) | undefined>(undefined)
  const loadMoreDirectory = useRef<(() => Promise<void>) | undefined>(undefined)
  // Per-project customers from the project directory (the project-list bootstrap carries no requests).
  const [directoryCustomers, setDirectoryCustomers] = useState<DirectoryCustomers>({ summaries: {}, customers: [] })
  const mergeDirectoryCustomers = useCallback((page: ProjectQueryPage, reset: boolean) => setDirectoryCustomers(current => {
    const base = reset ? { summaries: {}, customers: [] as Customer[] } : current
    const customers = [...base.customers]
    for (const customer of page.customers ?? []) if (!customers.some(item => item.id === customer.id)) customers.push(customer)
    return { summaries: { ...base.summaries, ...page.customerSummaries }, customers }
  }), [])
  // A cursor belongs to one team set, regardless of sidebar order.
  const directoryTeamIds = useMemo(() => scopeIds && [...scopeIds].sort().join(','), [scopeIds])
  const directoryKey = JSON.stringify([workspaceKey, directoryWorkspaceId, directoryWorkspaceKey, directoryViewerId, viewerId ?? viewer?.id, scopeTeamId, directoryTeamIds, projectFilterQuery])
  const [directoryScope, setDirectoryScope] = useState(directoryKey)
  const activeDirectory = useLatestRef(directoryKey)
  const [directoryDenied, setDirectoryDenied] = useState(false)
  const [seededProjects, setSeededProjects] = useState(projectWindow.enabled ? undefined : seedProjects)
  if (directoryScope !== directoryKey) {
    setDirectoryScope(directoryKey)
    setDirectoryDenied(false)
    setDirectoryCustomers({ summaries: {}, customers: [] })
    setDirectoryHasMore(false)
    setDirectoryLoadingMore(false)
    setDirectoryError(null)
    setSeededProjects(seedProjects)
    setPagedProjects(seedProjects)
  } else if (!projectWindow.enabled && !directoryDenied && seededProjects !== seedProjects) {
    setSeededProjects(seedProjects)
    if (seededProjects && seedProjects === EMPTY_PROJECTS) {
      // When a workspace list switches to paging, keep the authorized part
      // of the loaded list until the directory supplies counts and cursors.
      const visible = new Set(projects.map(project => project.id))
      setPagedProjects(pagedProjects.filter(project => visible.has(project.id)))
      setDirectoryCustomers(visibleDirectoryCustomers(directoryCustomers, visible))
    } else setPagedProjects(seedProjects)
  }
  useEffect(() => {
    if (projectWindow.enabled || directoryDenied || !workspaceKey || seedProjects.length > DIRECTORY_PAGE_SIZE) return
    const removedTeams = new Set<string>()
    let current: AbortController | undefined
    let cursor: string | undefined
    let depth = Math.max(1, Math.ceil(directoryRows.current.length / DIRECTORY_PAGE_SIZE))
    let loaded = directoryRows.current.length > 0
    const hidden = () => document.visibilityState === 'hidden'
    let started = false
    let pending = false
    let issueDue = 0
    let nextIssue = 0
    let focusedControl: string | undefined
    let cancelFocus: (() => void) | undefined
    const stopFocus = watchReloadFocus(() => { focusedControl = undefined; cancelFocus?.() })
    let moreRequested = false
    let appending = false
    let retired = false
    let finished = 0
    let retry = 0
    let retryDeadline = 0
    let timer: ReturnType<typeof setTimeout> | undefined
    const clear = () => {
      if (current) finished = Date.now()
      current?.abort()
      current = undefined
      cursor = undefined
      moreRequested = false
      setPagedProjects(EMPTY_PROJECTS)
      setDirectoryCustomers({ summaries: {}, customers: [] })
      setDirectoryHasMore(false)
      setDirectoryLoadingMore(false)
    }
    function schedule() {
      clearTimeout(timer)
      if (current || started && hidden()) return
      if (moreRequested && cursor && !retry) return void load(true)
      if (!pending && started && !issueDue) return
      const delay = Math.max(retryDeadline, finished + Math.max(retry, 2000), started && !pending ? issueDue : 0) - Date.now()
      if (delay > 0) timer = setTimeout(schedule, delay)
      else void load(false)
    }
    function reconnect() {
      if (retry) {
        retry = 0
        schedule()
      }
    }
    async function load(more: boolean) {
      if (activeDirectory.current !== directoryKey || client?.disposed || more && !cursor) return
      if (current || retry && more || started && hidden()) {
        if (more) moreRequested = true
        return
      }
      const scroller = '.lp-project-table__virtual [data-virtuoso-scroller]'
      const automatic = more && directoryRoot.current?.querySelector(scroller)
      const background = started && !more
      const issueRefresh = background && !pending && Boolean(issueDue)
      started = true
      const controller = current = new AbortController()
      const isCurrent = () => !controller.signal.aborted && activeDirectory.current === directoryKey
      appending = more
      if (more) {
        moreRequested = false
        setDirectoryLoadingMore(true)
      } else {
        if (issueRefresh) nextIssue = Date.now() + 30_000
        issueDue = 0
        pending = false
        setDirectoryLoading(true)
        setDirectoryError(null)
      }
      try {
        const requestedDepth = more ? depth + 1 : depth
        let append = more
        for (;;) {
          const read = beginProjectRead(workspaceKey)
          const pages: ProjectQueryPage[] = []
          let after = append ? cursor : undefined
          try {
            do {
              if ((more || background) && hidden()) await waitForVisibility(controller.signal)
              if (!isCurrent()) return
              if (!read.active()) break
              const page: ProjectQueryPage = await singleReadAttempt(controller.signal, () => listProjectRecords({ teamId: directoryTeamIds, archived: 'false', filter: projectFilterQuery, limit: DIRECTORY_PAGE_SIZE, cursor: after }, controller.signal, workspaceKey))
              if (!isCurrent()) return
              // All active teams can be readable while this page still includes
              // projects of an archived team. Keep the viewer's team changes in force.
              const items = removedTeams.size ? page.items.filter(item => !item.teamIds?.length || !item.teamIds.every(id => removedTeams.has(id))) : page.items
              if (items.length === page.items.length) pages.push(page)
              else {
                const visible = new Set(items.map(item => item.id))
                const { summaries, customers } = visibleDirectoryCustomers({ summaries: page.customerSummaries ?? {}, customers: page.customers ?? [] }, visible)
                pages.push({ ...page, items, customerSummaries: summaries, customers })
              }
              after = page.hasMore ? page.nextCursor : undefined
            } while (!append && after && pages.length < requestedDepth)
          } catch (error) {
            if (controller.signal.aborted || read.active()) throw error
          }
          if (!isCurrent()) return
          if (!read.active()) {
            // Restart once immediately. Further retirements use the normal
            // refresh timer and rebuild the requested depth with fresh cursors.
            if (retired) {
              depth = requestedDepth
              cursor = undefined
              pending = true
              return
            }
            retired = true
            append = false
            pending = false
            continue
          }
          retired = false
          // Commit the whole page in the same turn as the scope and generation checks.
          flushSync(() => {
            setPagedProjects(previous => {
              const rows = new Map((append ? previous : []).map(item => [item.id, item]))
              for (const page of pages) for (const item of page.items) if (!rows.has(item.id)) rows.set(item.id, item)
              const incoming = read.directory([...rows.values()].filter(visibleProject))
              if (!directoryWorkspaceId || !directoryViewerId || directoryWorkspaceKey !== workspaceKey) return incoming
              return mergeProjectSummaries({
                workspace: { id: directoryWorkspaceId, urlKey: directoryWorkspaceKey },
                viewer: { id: directoryViewerId },
              }, previous, incoming)
            })
            pages.forEach((page, index) => mergeDirectoryCustomers(page, !append && index === 0))
            setDirectoryHasMore(Boolean(after))
          })
          const control = focusedControl
          focusedControl = undefined
          if (control && document.activeElement === document.body) cancelFocus = focusNextFrame(() => {
            if (document.activeElement !== document.body || activeDirectory.current !== directoryKey) return
            return Array.from(directoryRoot.current?.querySelectorAll<HTMLElement>('[data-project-focus]') ?? []).find(node => node.dataset.projectFocus === control)
          })
          // The directory may already have contained a later edit.
          if (read.replacedSummary(directoryRows.current)) pending = true
          if (!more) retry = 0
          loaded = true
          cursor = after
          if (!cursor) moreRequested = false
          depth = append ? requestedDepth : pages.length
          break
        }
      } catch (error) {
        if (activeDirectory.current !== directoryKey) return
        retired = false
        const failure = controller.signal.aborted ? controller.signal.reason : error
        if (failure instanceof ApiError && [401, 403].includes(failure.status)) {
          clear()
          setDirectoryDenied(true)
          setDirectoryLoading(false)
        } else if (controller.signal.aborted) return
        else if (more) {
          toast.error(error instanceof Error ? error.message : 'Could not load projects')
          if (automatic) await pausePaging(controller.signal, scroller, error).catch(() => {})
        } else {
          if (!loaded) {
            setDirectoryError(error instanceof Error ? error.message : 'Could not load projects')
            if (!transientReadFailure(error)) return
          }
          if (error instanceof ApiError && error.status === 400) return
          retryDeadline = Date.now() + retryAfter(error)
          if (issueRefresh && !pending) issueDue ||= nextIssue
          else {
            pending = true
            retry = Math.min(30000, retry * 2 || 2000)
          }
        }
      } finally {
        if (controller === current && isCurrent()) {
          current = undefined
          if (background || pending) finished = Date.now()
          if (!retired) {
            setDirectoryLoading(false)
            setDirectoryLoadingMore(false)
          }
          schedule()
        }
      }
    }
    const refresh = (force: boolean) => {
      const active = document.activeElement
      if (force && active instanceof HTMLElement && directoryRoot.current?.contains(active)) focusedControl = active.dataset.projectFocus
      if (force) clear()
      pending = true
      schedule()
    }
    const onEdit = (event: Event) => {
      const detail = (event as CustomEvent<{ workspaceKey: string; force: boolean }>).detail
      if (detail.workspaceKey === workspaceKey) refresh(detail.force)
    }
    const client = projectWindow.client
    // Team events already refresh the viewer's directory, including changes
    // inherited from a parent and projects that have lost their last team.
    if (customerData?.issueCollectionPaged && !client) {
      let previous: { teams: Team[]; projects: Project[]; scope?: Set<string> } | undefined
      reconcileDirectory.current = (teams, projects, scope, matches) => {
        const before = previous
        previous = { teams, projects, scope }
        if (!before || before.teams === teams) return
        const added = new Set(teams.map(team => team.id))
        const lost = new Set<string>()
        for (const team of before.teams) if (!added.delete(team.id)) lost.add(team.id)
        for (const id of lost) removedTeams.add(id)
        for (const id of added) removedTeams.delete(id)
        // Removed teams belong to the previous hierarchy. Added teams use the new one.
        const affected = (project: Project, changed: Set<string>, ids?: Set<string>) => !project.archivedAt &&
          (!ids || project.teamIds?.some(id => ids.has(id))) && project.teamIds?.some(id => changed.has(id))
        const rows = directoryRows.current
        const losing = lost.size > 0 && (current !== undefined || rows.some(row => affected(row, lost, before.scope)))
        const gaining = added.size > 0 && projects.some(project => affected(project, added, scope) && matches(project))
        if (!losing && !gaining) {
          const limit = cursor && !projectFilterQuery.length ? depth * DIRECTORY_PAGE_SIZE : Infinity
          if (scopeTeamId || !newWorkspaceProject(before.projects, projects, rows, limit, matches)) return
        }
        if (losing) {
          // Keep shared projects and the existing scroll container. An older
          // directory response must not put the removed rows back.
          // Rebuild any requested extra page from the new team's first cursor.
          if ((current && appending) || moreRequested) depth++
          moreRequested = false
          cursor = undefined
          current?.abort()
          current = undefined
          setDirectoryLoadingMore(false)
          const visible = new Set(projects.map(project => project.id))
          setPagedProjects(items => items.filter(item => !affected(item, lost, before.scope) || visible.has(item.id)))
          setDirectoryCustomers(current => visibleDirectoryCustomers(current, visible))
        }
        if (!pending && started) finished = Date.now()
        refresh(false)
      }
    }
    const visibleProject = (project: Project) => client?.get({ kind: 'project', id: project.id })?.completeness !== 'deleted'
    let revision = client?.projectWindowRevision
    let issueRevision = client?.projectIssueRevision
    const unsubscribe = client?.subscribe(() => {
      if (client.disposed) return clear()
      const issuesChanged = issueRevision !== client.projectIssueRevision
      issueRevision = client.projectIssueRevision
      if (issuesChanged && revision === client.projectWindowRevision) {
        issueDue ||= Math.max(nextIssue, Date.now() + 2000)
        return schedule()
      }
      // A deletion can also arrive directly in the record cache.
      setPagedProjects(rows => {
        const visible = rows.filter(visibleProject)
        return visible.length === rows.length ? rows : visible
      })
      if (revision !== client.projectWindowRevision) {
        revision = client.projectWindowRevision
        refresh(false)
      }
    })
    if (customerData?.issueCollectionPaged) window.addEventListener('flow:project-directory', onEdit)
    loadMoreDirectory.current = () => load(true)
    // A hidden tab may not receive an animation frame until it becomes visible.
    const frame = hidden() ? undefined : requestAnimationFrame(schedule)
    if (frame === undefined) schedule()
    document.addEventListener('visibilitychange', schedule)
    window.addEventListener('online', reconnect)
    return stopWithReadSession((_, reason) => {
      stopFocus()
      cancelFocus?.()
      document.removeEventListener('visibilitychange', schedule)
      window.removeEventListener('online', reconnect)
      window.removeEventListener('flow:project-directory', onEdit)
      unsubscribe?.()
      reconcileDirectory.current = undefined
      loadMoreDirectory.current = undefined
      if (frame !== undefined) cancelAnimationFrame(frame)
      clearTimeout(timer)
      current?.abort(reason)
    })
  }, [activeDirectory, directoryWorkspaceId, directoryWorkspaceKey, directoryViewerId, customerData?.issueCollectionPaged, directoryDenied, directoryKey, directoryRetry, directoryRows, directoryTeamIds, mergeDirectoryCustomers, projectFilterQuery, projectWindow.client, projectWindow.enabled, seedProjects.length, scopeTeamId, workspaceKey])
  const loadMoreProjects = useCallback(async () => {
    if (!projectWindow.enabled) return loadMoreDirectory.current?.()
    if (projectWindow.page?.hasMore && !projectWindow.loading) await projectWindow.load(projectWindow.page.index + 1)
  }, [projectWindow])
  const projectCollection = projectWindow.enabled ? projectWindow.page?.items ?? EMPTY_PROJECTS : pagedProjects
  const projectDirectoryCustomers = projectWindow.enabled ? { summaries: projectWindow.page?.customerSummaries ?? {}, customers: projectWindow.page?.customers ?? [] } : directoryCustomers
  const currentProjectRelations = useMemo(() => projectWindow.enabled ? projectWindow.metadata?.projectRelations ?? [] : projectRelations, [projectWindow.enabled, projectWindow.metadata, projectRelations])
  const currentViewerId = viewerId ?? viewer?.id
  const onlineUserIds = useMemo(() => {
    const ids = new Set(presence.map(item => item.user.id))
    if (currentViewerId) ids.add(currentViewerId)
    return ids
  }, [currentViewerId, presence])
  const dependencyUsers = useMemo(() => firstById(users), [users])
  const peopleChoices = useMemo(() => projectPeopleChoices(users, invitations, onlineUserIds, customerData?.members), [invitations, onlineUserIds, customerData?.members, users])
  // The directory lists active projects only: archived ones live in the archive, where they can be restored.
  // The server pages already exclude them; this also covers local data and a project archived while open.
  const scopedProjects = useMemo(() => {
    const active = projectCollection.filter(project => !project.archivedAt)
    if (!scopeIds) return active
    return active.filter(project => project.teamIds.some(id => scopeIds.has(id)))
  }, [projectCollection, scopeIds])
  const projectLabels = useMemo(() => labelsForResource(labels, 'project', labelGroups), [labelGroups, labels])
  const projectLabelGroups = useMemo(() => labelGroups.filter(group => group.resourceType === 'project'), [labelGroups])
  const itemIndexes = useMemo<ProjectPageIndexes>(() => ({
    initiatives: new Map(initiatives.map(item => [item.id, item.name])),
    labels: new Map(projectLabels.map(item => [item.id, item])),
    labelGroups: projectLabelGroups,
    teams: new Map(teams.map(item => [item.id, item])),
  }), [initiatives, projectLabelGroups, projectLabels, teams])
  const blockedByIds = useMemo(() => {
    const map = new Map<string, string[]>()
    for (const edge of projectDependencyEdges(projectCollection, currentProjectRelations)) {
      const blockers = map.get(edge.blockedId)
      if (blockers) blockers.push(edge.blockerId)
      else map.set(edge.blockedId, [edge.blockerId])
    }
    return map
  }, [projectCollection, currentProjectRelations])
  const milestoneProgress = useMilestoneIssueProgress(customerData?.workspace ? { ...customerData, workspace: customerData.workspace } : undefined, issues, scopedProjects.filter(project => project.milestones?.length).map(project => project.id), projectWindow.groupRefresh)
  // Customers known to the page: the bootstrap's plus those the project directory returned.
  const customerSource = useMemo(() => {
    if (!customerData) return undefined
    const known = customerData.customers ?? []
    const extra = projectDirectoryCustomers.customers.filter(customer => !known.some(item => item.id === customer.id))
    return extra.length ? { ...customerData, customers: [...known, ...extra] } : customerData
  }, [customerData, projectDirectoryCustomers.customers])
  const issueIdsByProject = useMemo(() => {
    const map = new Map<string, Set<string>>()
    for (const issue of issues) if (issue.project?.id) map.set(issue.project.id, (map.get(issue.project.id) ?? new Set()).add(issue.id))
    return map
  }, [issues])
  const dateLocale = rowDateLocale()
  const dateFormats = useMemo(() => ({
    month: new Intl.DateTimeFormat(dateLocale, { month: 'short', year: 'numeric' }),
    day: new Intl.DateTimeFormat(dateLocale, { month: 'short', day: 'numeric' }),
  }), [dateLocale])
  useEffect(() => {
    reconcileDirectory.current?.(teams, projects, scopeIds, project => {
      if (!activeFilters.length) return true
      const item = toPageItem(project, undefined, itemIndexes, undefined, milestoneProgress, dateFormats)
      return activeFilters.every(filter => {
        // Only the directory has customer summaries. Its milestone filter
        // checks all milestones, including ones the row does not display.
        if (filter.field === 'customers') return true
        if (filter.field !== 'milestones') return matchesProjectFilter(item, filter)
        const matched = filter.values.some(({ id }) => project.milestones?.some(m => m.id === id || m.name === id))
        return filter.operator === 'is' ? matched : !matched
      })
    })
  }, [teams, projects, scopeIds, directoryKey, directoryRetry, customerData?.issueCollectionPaged, projectWindow.enabled, activeFilters, itemIndexes, milestoneProgress, dateFormats])
  const dates = useContext(ProjectUpdateDates)
  const items = useMemo(() => scopedProjects.map(project => ({
    ...toPageItem(project, projectHref?.(project), itemIndexes, projectWindow.enabled
      ? projectWindow.metadata?.latestUpdates?.[project.id]
      : projectUpdates[project.id] ? latestProjectUpdateDate(projectUpdates[project.id]) : dates?.get(project.id)?.date, milestoneProgress, dateFormats),
    ...(customerSource ? projectCustomerFields(projectDirectoryCustomers.summaries[project.id] ? summaryRowData(projectDirectoryCustomers.summaries[project.id], customerSource) : projectCustomerRowData(project.id, issueIdsByProject.get(project.id) ?? new Set(), customerSource)) : {}),
    milestones: (project.milestones ?? []).map(milestone => ({ id: milestone.id, name: milestone.name, targetDate: milestone.targetDate, progress: milestoneProgress(project.id, milestone.id) })),
    blockedByIds: blockedByIds.get(project.id),
  })), [blockedByIds, customerSource, dateFormats, dates, projectDirectoryCustomers.summaries, issueIdsByProject, itemIndexes, milestoneProgress, projectHref, projectUpdates, scopedProjects, projectWindow.enabled, projectWindow.metadata])
  // With the project-list projection the app store holds no projects, so the directory page
  // (pagedProjects) must absorb timeline edits itself or bars snap back until the next fetch.
  const updateTimelineProject = useCallback(async (projectId: string, input: ProjectMutationInput) => {
    if (!onUpdateProject) return
    const read = beginProjectRead(workspaceKey)
    const project = await onUpdateProject(projectId, input)
    if (!project || project.id !== projectId || !read.active() || activeDirectory.current !== directoryScope) return
    setPagedProjects(current => !read.active() ? current : current.map(item => item.id !== projectId ? item : {
      ...item,
      ...(input.startDate !== undefined && { startDate: project.startDate, startDateResolution: project.startDateResolution }),
      ...(input.targetDate !== undefined && { targetDate: project.targetDate, targetDateResolution: project.targetDateResolution }),
      ...(input.dependencyRelations !== undefined && { dependencyIds: updatedProject(item, project, input).dependencyIds }),
    }))
  }, [activeDirectory, directoryScope, onUpdateProject, workspaceKey])
  const updateTimelineMilestone = useCallback(async (projectId: string, milestoneId: string, input: { targetDate: string }) => {
    if (!onUpdateProjectMilestone) return
    const milestone = await onUpdateProjectMilestone(projectId, milestoneId, input)
    if (milestone) setPagedProjects(current => current.map(item => item.id === projectId ? { ...item, milestones: (item.milestones ?? []).map(entry => entry.id === milestoneId ? milestone : entry) } : item))
  }, [onUpdateProjectMilestone])
  const createProjectDependency = useCallback(async (blockerId: string, blockedId: string) => {
    const blocked = projectCollection.find(project => project.id === blockedId)
    if (!blocked) return
    await updateTimelineProject(blockedId, { dependencyRelations: dependencyRelationsWithBlocker(blockedId, blockerId, currentProjectRelations, blocked.dependencyIds) })
  }, [projectCollection, currentProjectRelations, updateTimelineProject])
  const [sidebarOpen, setSidebarOpen] = useState(handoff?.sidebarOpen ?? false)
  const [windowFilterOpen, setWindowFilterOpen] = useState(false)
  const [insightMode, setInsightMode] = useState<ProjectInsightMode>(handoff?.insightMode ?? 'health')
  const [insightFilter, setInsightFilter] = useState<ProjectInsightFilter>(() => handoff ? handoff.insightFilter : projectFilterFromSavedView(sourceView))
  const visibleItems = useMemo(() => {
    let result = projectWindow.enabled ? items : items.filter(item => activeFilters.every(filter => matchesProjectFilter(item, filter)))
    if (!insightFilter) return result
    if (insightFilter.kind === 'health') result = result.filter(item => item.health === insightFilter.value)
    else result = result.filter(item => (item.lead?.id ?? '') === insightFilter.value)
    return result
  }, [activeFilters, insightFilter, items, projectWindow.enabled])
  const availableProjectStatuses = useMemo(() => projectStatusesForLayout(projectStatuses.length ? projectStatuses : uniqueStatuses(projectCollection.map(project => project.status)), 'board'), [projectCollection, projectStatuses])
  const defaultCreateStatus = availableProjectStatuses.find(status => status.type === 'backlog')?.name ?? availableProjectStatuses[0]?.name ?? ''
  const workspaceDefault = useMemo(() => parseProjectDisplayDefault(projectDisplayDefault), [projectDisplayDefault])
  const savedDisplay = useMemo(() => parseProjectDisplayDefault(sourceView?.display), [sourceView?.display])
  const relevanceViewer = useMemo(() => {
    if (!currentViewerId) return undefined
    const activeTeamIds = teams.map(team => team.id)
    return { id: currentViewerId, activeTeamIds }
  }, [currentViewerId, teams])
  const view = useProjectsViewState(visibleItems, { initial: savedDisplay || handoff ? { ...(savedDisplay ? { display: savedDisplay } : {}), ...(handoff ? { selectedIds: handoff.selectedIds } : {}) } : undefined, projectStatuses: availableProjectStatuses, storageKey: `${workspaceKey}:${scopeTeamId ?? 'workspace'}:${savedView?.id ?? 'all'}`, workspaceDefault, relevanceViewer, groupingContext: itemIndexes, leadTeamId: scopeTeamId })
  useEffect(() => {
    const client = projectWindow.client
    if (!projectWindow.enabled || !client) { clearProjectWindowHandoff(handoffScope); return }
    return client.subscribe(() => {
      if (client.disposed && client.legacyRequired) writeProjectWindowHandoff(handoffScope, { filters: projectFilters, extraFilters, selectedIds: view.state.selectedIds, sidebarOpen, insightMode, insightFilter })
      else if (client.disposed) clearProjectWindowHandoff(handoffScope)
    })
  }, [extraFilters, handoffScope, insightFilter, insightMode, projectFilters, projectWindow.client, projectWindow.enabled, sidebarOpen, view.state.selectedIds])
  const { properties: _properties, timelineZoom: _timelineZoom, ...queryDisplay } = view.state.display
  if (queryDisplay.grouping === 'No grouping') queryDisplay.subGrouping = 'No grouping'
  const localizedDates = [queryDisplay.ordering, queryDisplay.grouping, queryDisplay.subGrouping].some(value => value === 'Start date' || value === 'Target date')
  const nextWindowQuery: ServerWindowQuery = { schema: 1, display: queryDisplay, leadTeamId: scopeTeamId, insight: insightFilter, locale: navigator.language, ...(localizedDates ? { dateLocale: document.documentElement.dataset.locale === 'zh-CN' ? 'zh-CN' : 'en' } : {}) }
  if (projectWindow.enabled && JSON.stringify(windowQuery) !== JSON.stringify(nextWindowQuery)) setWindowQuery(nextWindowQuery)
  useEffect(() => {
    if (projectWindow.enabled) {
      try { projectWindow.select(view.state.selectedIds, projectCollection) }
      catch { projectWindow.legacy() }
    }
  }, [projectCollection, projectWindow, view.state.selectedIds])
  // "Only show lead team projects" is applied client-side to the loaded pages; derive every other count from it too.
  const leadScopedItems = useMemo(() => filterProjectsByLeadTeam(items, view.state.display, scopeTeamId), [items, scopeTeamId, view.state.display])
  const leadScopedVisibleItems = useMemo(() => filterProjectsByLeadTeam(visibleItems, view.state.display, scopeTeamId), [scopeTeamId, view.state.display, visibleItems])
  const displayProperties = useMemo(() => projectDisplayProperties(featureFlags), [featureFlags])
  const [createOpen, setCreateOpen] = useState(createOnMount)
  const [createStatus, setCreateStatus] = useState(defaultCreateStatus)
  const [updatesProjectId, setUpdatesProjectId] = useState<string>()
  const [scheduleProjectId, setScheduleProjectId] = useState<string>()
  const [viewEditor, setViewEditor] = useState<'create' | 'edit' | undefined>(creatingView ? 'create' : editingView ? 'edit' : undefined)
  const editVisit = useRef(0)
  useLayoutEffect(() => () => { editVisit.current++ }, [viewEditor, savedView?.id])
  const [viewSaving, setViewSaving] = useState(false)
  const setProjectFilters = useStableCallback((next: Parameters<typeof writeProjectFilters>[0]) => {
    if (!viewSaving) writeProjectFilters(next)
  })
  useEffect(() => { const onKey = (event: KeyboardEvent) => { if (!event.altKey || event.metaKey || event.ctrlKey || event.key.toLowerCase() !== 'v' || savedView || creatingView || viewEditor || (event.target as HTMLElement | null)?.closest('input,textarea,[contenteditable=true],[role=textbox]')) return; event.preventDefault(); setViewEditor('create') }; addEventListener('keydown', onKey); return () => removeEventListener('keydown', onKey) }, [creatingView, savedView, viewEditor])
  const projectById = useMemo(() => new Map(projectCollection.map(project => [project.id, project])), [projectCollection])
  const projectLabelGroupNames = useMemo(() => new Map(projectLabelGroups.map(group => [group.id, group.name])), [projectLabelGroups])
  const statusOptions = useMemo(() => availableProjectStatuses.map((status, index) => ({ color: status.color, label: status.name, shortcut: String(index + 1), statusType: status.type, value: status.name })), [availableProjectStatuses])
  const propertyOptions: ProjectPropertyOptions = useMemo(() => ({
    lead: [{ label: 'No lead', shortcut: '0', value: '' }, ...users.filter(user => user.active).map(user => ({ avatarUrl: user.avatarUrl, group: 'Users from the project team', keywords: `${user.name} ${user.email}`, label: user.displayName, value: user.id }))],
    members: users.filter(user => user.active).map(user => ({ avatarUrl: user.avatarUrl, keywords: `${user.name} ${user.email}`, label: user.displayName, value: user.id })),
    labels: projectLabels.map(label => ({ color: label.color, group: label.groupId ? projectLabelGroupNames.get(label.groupId) : undefined, groupId: label.groupId, groupColor: labelGroups.find(group => group.id === label.groupId)?.color, label: label.name, value: label.id })),
    status: statusOptions,
    targetDate: targetDateOptions(),
  }), [labelGroups, projectLabelGroupNames, projectLabels, statusOptions, users])
  const localFilterOptions = useMemo(() => projectFilterOptions(leadScopedItems, users, availableProjectStatuses, projectLabels, teams, teamSettings, teamParents), [availableProjectStatuses, leadScopedItems, projectLabels, teamParents, teamSettings, teams, users])
  const filterOptions = useProjectWindowFilterCounts(projectWindow.enabled, workspaceKey, { teamId: windowTeamIds, archived: 'false', filter: projectFilterQuery }, localFilterOptions, windowFilterOpen, projectWindow.metadata?.counts, projectWindow.groupRefresh?.revision)
  // The reference app's Customers filter blocks (Customer name … Customer size), offered while Customer requests is on.
  const customerOptions = useMemo(() => customerSource && featureFlags?.['customer-requests'] !== false ? customerFilterOptions(customerSource) : [], [customerSource, featureFlags])
  const saveTargets = useMemo<SavedViewTarget[]>(() => [
    { scope: 'personal', label: 'Personal' },
    { scope: 'workspace', label: 'Workspace' },
    ...teams.map(team => ({ scope: 'team' as const, label: team.name, teamId: team.id, team })),
  ], [teams])
  const initialSaveTarget = saveTargets.find(target => target.scope === (sourceView?.scope ?? defaultSaveScope ?? (scopeTeamId ? 'team' : 'workspace')) && (target.scope !== 'team' || target.teamId === (sourceView?.teamId ?? scopeTeamId))) ?? saveTargets[0]

  // Local state that follows props is adjusted while rendering, when the prop it follows changes.
  const [seededViewMode, setSeededViewMode] = useState({ creatingView, editingView })
  if (seededViewMode.creatingView !== creatingView || seededViewMode.editingView !== editingView) {
    setSeededViewMode({ creatingView, editingView })
    setViewEditor(creatingView ? 'create' : editingView ? 'edit' : undefined)
  }
  if (createStatus !== defaultCreateStatus && !availableProjectStatuses.some(status => status.name === createStatus)) setCreateStatus(defaultCreateStatus)
  const [seededCreateOnMount, setSeededCreateOnMount] = useState(createOnMount)
  if (seededCreateOnMount !== createOnMount) {
    setSeededCreateOnMount(createOnMount)
    if (createOnMount) setCreateOpen(true)
  }

  const openCreate = (status = defaultCreateStatus) => {
    setCreateStatus(status)
    setCreateOpen(true)
  }

  const updateProperty = async (item: ProjectPageItem, property: ProjectProperty, value: string) => {
    if (!onUpdateProject) return
    const project = projectById.get(item.id)
    if (!project) return
    await onUpdateProject(project.id, propertyMutation(projects, property, value, availableProjectStatuses))
  }

  const projectAction = async (item: ProjectPageItem, action: ProjectAction) => {
    const project = projectById.get(item.id)
    if (!project) return
    if (action === 'delete' && onDeleteProject && await confirmAction(`Delete ${project.name}?`,{confirmLabel:'Delete project'})) await onDeleteProject(project.id)
    if (action === 'copy') await navigator.clipboard?.writeText(project.name)
    if (action === 'comment') setUpdatesProjectId(project.id)
    if (action === 'rename' && onUpdateProject) {
      const name = (await promptAction('Rename project', project.name))?.trim()
      if (name && name !== project.name) await onUpdateProject(project.id, { name })
    }
    if ((action === 'moveTop' || action === 'moveUp' || action === 'moveDown' || action === 'moveBottom') && onUpdateProject) {
      const group = view.groups.flatMap(value => value.subgroups?.length ? value.subgroups : [value]).find(value => value.projects.some(candidate => candidate.id === item.id))
      const ordered = [...(group?.projects ?? [])].sort((left, right) => (left.position ?? 0) - (right.position ?? 0))
      const index = ordered.findIndex(candidate => candidate.id === item.id)
      if (index >= 0) {
        const [moved] = ordered.splice(index, 1)
        const target = action === 'moveTop' ? 0 : action === 'moveUp' ? Math.max(0, index - 1) : action === 'moveBottom' ? ordered.length : Math.min(index + 1, ordered.length)
        ordered.splice(target, 0, moved)
        await Promise.all(ordered.map((candidate, position) => candidate.position === position ? Promise.resolve() : onUpdateProject(candidate.id, { position })))
      }
    }
    if (action === 'schedule' && onUpdateProject) setScheduleProjectId(project.id)
    if (action === 'initiatives' || action === 'dependencies' || action === 'customerRequest') onOpenProject?.(project)
  }

  const closeCreate = () => {
    setCreateOpen(false)
    onCloseCreate?.()
  }

  const create = async (draft: NewProjectDraft) => {
    if (!onCreateProject) throw new Error('Project creation is not connected.')
    await onCreateProject(draftMutation(projects, draft, availableProjectStatuses))
    closeCreate()
  }

  const savedViewSnapshot = (): SavedViewMutationInput => ({
    resource: 'projects',
    scope: scopeTeamId ? 'team' : 'workspace',
    teamId: scopeTeamId ?? '',
    ownerId: viewerId,
    view: 'all',
    filters: [...projectFilters, ...(insightFilter ? [insightFilter] : [])],
    display: view.state.display,
  })

  const openedSettings = useDepsSnapshot([viewEditor, savedView?.id], () => ({ filters: savedViewSnapshot().filters, display: view.state.display }))
  const saveView = async (name: string, description: string, target: SavedViewTarget | undefined, visual: ViewVisual) => {
    if (viewSaving) return
    setViewSaving(true)
    try {
      if (viewEditor === 'edit' && savedView && onUpdateSavedView) {
        // Only what the card edits: owner and resource stay; scope moves only through "Save to".
        const snapshot = savedViewSnapshot()
        const visit = editVisit.current
        await onUpdateSavedView(savedView.id, savedViewEdits({ ...savedView, display: { properties: DEFAULT_PROJECTS_DISPLAY.properties, ...savedView.display } }, openedSettings, { ...snapshot, name, description, ...visual }, target === initialSaveTarget ? undefined : target))
        if (visit !== editVisit.current) return
      } else if (onCreateSavedView) {
        const visit = editVisit.current
        const destination = target ?? initialSaveTarget
        const created = await onCreateSavedView({ ...savedViewSnapshot(), name, description, ...visual, scope: destination.scope, teamId: destination.scope === 'team' ? destination.teamId : '' })
        if (visit !== editVisit.current) return
        removeDraftFilters(draftFiltersKey)
        onNavigateSavedView?.(created)
      }
      setViewEditor(undefined)
      if (viewEditor === 'edit') onFinishEditSavedView?.()
    } catch {
      // App owns the request toast; keep the editor open so the user can retry.
    } finally {
      setViewSaving(false)
    }
  }

  const projectViews = [
    { id: 'all', kind: 'all' as const, label: 'All projects' },
    ...savedViews.map(item => ({ id: item.id, kind: 'saved' as const, label: item.name, icon: item.icon, color: item.color })),
    ...(creatingView ? [{ id: 'new', kind: 'saved' as const, label: 'New view' }] : []),
  ]

  const saveBandToView = () => {
    if (!savedView || !onUpdateSavedView || !extraFilters.length) return
    const merged = [...projectFilters, ...extraFilters]
    void onUpdateSavedView(savedView.id, { filters: [...merged, ...(insightFilter ? [insightFilter] : [])] }).then(() => { setProjectFilters(merged); setExtraFilters([]) }).catch(() => undefined)
  }
  const createViewFromBand = () => {
    writeDraftFilters(draftFiltersKey, [...projectFilters, ...extraFilters])
    onNavigateNewView?.()
  }
  const addFilter = (label: string, option?: ProjectFilterOption) => {
    if (label === 'Customers' && option) { addCustomerFilter(option as ProjectCustomerFilterChoice); return }
    const field = PROJECT_FILTER_FIELDS[label]
    if (!field) {
      toast.info(label === 'AI filter' ? 'AI filters require the Flow integration.' : `${label} is not available for the current project data.`)
      return
    }
    if (!option) return
    const setTarget = bandActive && !viewEditor ? setExtraFilters : setProjectFilters
    setTarget(current => {
      const existing = current.find(filter => filter.field === field && filter.operator === 'is')
      if (!existing) return [...current, createProjectFilter(field, label, option)]
      if (existing.values.some(value => value.id === option.id)) return current
      return current.map(filter => filter.id === existing.id ? { ...filter, values: [...filter.values, option] } : filter)
    })
  }

  // Customers blocks: a chip per block ("Customer name is Acme"); number blocks hold one comparison.
  const addCustomerFilter = (option: ProjectCustomerFilterChoice) => {
    const setTarget = bandActive && !viewEditor ? setExtraFilters : setProjectFilters
    const value = { id: option.id, label: option.label, color: option.color }
    setTarget(current => {
      if (option.comparison) {
        const next: ProjectFilter = { ...createProjectFilter('customers', option.filterLabel, value), operator: option.comparison }
        const existing = current.find(filter => filter.field === 'customers' && filter.fieldLabel === option.filterLabel)
        return existing ? current.map(filter => filter.id === existing.id ? { ...next, id: existing.id } : filter) : [...current, next]
      }
      const existing = current.find(filter => filter.field === 'customers' && filter.fieldLabel === option.filterLabel && filter.operator === 'is')
      if (!existing) return [...current, createProjectFilter('customers', option.filterLabel, value)]
      const values = existing.values.some(item => item.id === option.id) ? existing.values.filter(item => item.id !== option.id) : [...existing.values, value]
      return values.length ? current.map(filter => filter.id === existing.id ? { ...filter, values } : filter) : current.filter(filter => filter.id !== existing.id)
    })
  }

  const beginSaveFilteredView = () => {
    writeDraftFilters(draftFiltersKey, projectFilters)
    onNavigateNewView?.()
  }

  const creationProjects = projectWindow.enabled ? [...projectCollection, ...projects.filter(project => !projectCollection.some(item => item.id === project.id))] : projects
  const selectedProjects: ProjectPageItem[] = projectWindow.enabled ? view.state.selectedIds.flatMap<ProjectPageItem>(id => {
    const loaded = items.find(item => item.id === id)
    const selected = projectWindow.selectedProjects.find(item => item.id === id)
    return loaded ? [loaded] : selected ? [{ ...selected, health: 'no-update' as const, priority: 'none' as const, issueCount: 0, progress: 0, status: '' }] : []
  }) : items.filter(item => view.state.selectedIds.includes(item.id))
  const bulkActionOptions = (action: ProjectBulkAction) => {
    if (action === 'status') return statusOptions.map(option => ({ id: option.value, label: option.label, color: option.color }))
    if (action === 'priority') return [{ id: 'none', label: 'No priority' }, { id: 'urgent', label: 'Urgent', color: '#e56a68' }, { id: 'high', label: 'High' }, { id: 'medium', label: 'Medium' }, { id: 'low', label: 'Low' }]
    if (action === 'lead') return propertyOptions.lead?.map(option => ({ id: option.value, label: option.label, avatarUrl: option.avatarUrl }))
    if (action === 'targetDate') return propertyOptions.targetDate?.map(option => ({ id: option.value, label: option.label }))
    return undefined
  }
  const runBulkAction = async (action: ProjectBulkAction, value?: string) => {
    if (action === 'copyNames') {
      await navigator.clipboard?.writeText(selectedProjects.map(project => project.name).join('\n'))
      toast.success('Project names copied')
      return
    }
    if (action === 'delete') {
      if (!onDeleteProject || !await confirmAction(`Delete ${selectedProjects.length} selected ${selectedProjects.length === 1 ? 'project' : 'projects'}?`,{confirmLabel:'Delete'})) return
      await Promise.all(selectedProjects.map(project => onDeleteProject(project.id)))
      view.setSelectedIds([])
      return
    }
    if (value !== undefined && onUpdateProject && ['status', 'priority', 'lead', 'targetDate'].includes(action)) {
      await Promise.all(selectedProjects.map(project => onUpdateProject(project.id, propertyMutation(projects, action as ProjectProperty, value, availableProjectStatuses))))
      view.setSelectedIds([])
      return
    }
    toast.info(`${bulkActionLabel(action)} is not available for the current project data.`)
  }

  return <ProjectsPageSurface
    activeViewId={creatingView ? 'new' : savedView?.id ?? 'all'}
    paged={projectWindow.enabled}
    creatingView={creatingView}
    displaySettings={view.state.display}
    displayDefault={view.displayDefault}
    displayProperties={displayProperties}
    displayTeamScoped={Boolean(scopeTeamId)}
    filterBar={bandActive && !viewEditor ? <ProjectsFilterBar
      band
      filters={extraFilters}
      onAdd={() => document.querySelector<HTMLButtonElement>('.lp-projects__actions [aria-label="Add filter"]')?.click()}
      onChange={next => setExtraFilters(current => current.map(filter => filter.id === next.id ? next : filter))}
      onClear={() => setExtraFilters([])}
      onRemove={id => setExtraFilters(current => current.filter(filter => filter.id !== id))}
      commands={<SavedViewBandCommands canUpdate={Boolean(onUpdateSavedView)} onClear={() => setExtraFilters([])} onCreate={createViewFromBand} onUpdate={saveBandToView}/>}
      options={filterOptions}
      customerOptions={customerOptions}
    /> : <ProjectsFilterBar
      inert={viewSaving}
      filters={projectFilters}
      onAdd={() => document.querySelector<HTMLButtonElement>('.lp-projects__actions [aria-label="Add filter"]')?.click()}
      onChange={next => setProjectFilters(current => current.map(filter => filter.id === next.id ? next : filter))}
      onClear={() => setProjectFilters([])}
      onRemove={id => setProjectFilters(current => current.filter(filter => filter.id !== id))}
      onSave={!creatingView && !savedView ? beginSaveFilteredView : undefined}
      options={filterOptions}
      customerOptions={customerOptions}
    />}
    filterCount={activeFilters.length + (insightFilter ? 1 : 0)}
    selectedFilters={bandActive && !viewEditor ? extraFilters : projectFilters}
    displayLabelGroups={projectLabelGroups.map(group => ({ id: group.id, name: group.name }))}
    groupingLabelGroups={labelGroupOptions({ teams, labelGroups: projectLabelGroups.filter(group => !group.archivedAt) }, 'project')}
    filterOptions={Object.fromEntries(Object.entries(PROJECT_FILTER_FIELDS).map(([label, field]) => [label, filterOptions[field] ?? []]))}
    onAddFilter={addFilter}
    onFilterOpenChange={projectWindow.enabled ? setWindowFilterOpen : undefined}
    customerFilterOptions={customerOptions}
    onSearchFilterOptions={async (field, query) => {
      if (field !== 'Specific project') return []
      const page = await listProjectRecords({ q: query, teamId: scopeTeamId, archived: 'false', limit: 100 })
      return page.items.map(project => ({ id: project.id, label: project.name, color: project.color, count: 1 }))
    }}
    onChangeDisplay={view.setDisplay}
    onCreateProject={() => openCreate()}
    onAddView={onNavigateNewView}
    onChangeView={item => {
      if (item.id === 'all') onNavigateAllViews?.()
      else if (item.id === 'new') onNavigateNewView?.()
      else {
        const next = savedViews.find(view => view.id === item.id)
        if (next) onNavigateSavedView?.(next)
      }
    }}
    onOpenAppSidebar={onOpenSidebar}
    onNewViewResourceChange={onNewViewResourceChange}
    onResetDisplay={view.resetDisplay}
    onSetDisplayDefault={() => {
      void (async () => {
        try {
          if (onSetDisplayDefault) await onSetDisplayDefault(view.state.display)
          else view.setDisplayDefault()
          toast.success('Project view default updated')
        } catch {
          // The application boundary already surfaced the failed persistence request.
        }
      })()
    }}
    onToggleSidebar={() => setSidebarOpen(current => !current)}
    sidebarOpen={sidebarOpen}
    viewActions={savedView && <SavedViewMenu
      view={savedView}
      users={users}
      teams={teams}
      subscriptionEvents={savedViewSubscription?.events?.length ? savedViewSubscription.events : savedViewSubscription || savedView.subscribed ? ['issue-added', 'issue-completed'] : []}
      onEdit={() => { setViewEditor('edit'); onBeginEditSavedView?.() }}
      onDuplicate={onDuplicateSavedView ? () => onDuplicateSavedView(savedView) : undefined}
      onUpdate={onUpdateSavedView ? input => { void onUpdateSavedView(savedView.id, input) } : undefined}
      onSetSubscriptionEvents={onSetSavedViewSubscriptionEvents ? events => { void onSetSavedViewSubscriptionEvents(savedView, events) } : undefined}
      onCopy={() => { void navigator.clipboard.writeText(window.location.href) }}
      onExport={() => exportProjectsCsv(leadScopedVisibleItems, savedView.name)}
      onDelete={() => { if (onDeleteSavedView) void confirmAction(`Delete view “${savedView.name}”?`,{confirmLabel:'Delete view'}).then(confirmed=>{if(confirmed)return onDeleteSavedView(savedView)}) }}
    />}
    viewEditor={viewEditor ? actions => <SavedViewEditor
      key={viewEditor === 'edit' ? savedView?.id : duplicateFrom?.id}
      actions={actions}
      ariaLabel={viewEditor === 'edit' ? 'Edit project view' : 'New project view'}
      mode={viewEditor}
      settingsChanged={() => JSON.stringify(savedViewSnapshot().filters) !== JSON.stringify(openedSettings.filters) ||
        view.state.display.timelineZoom !== openedSettings.display.timelineZoom ||
        (!projectsDisplayEqual(view.state.display, openedSettings.display) && Object.keys(displayEdits(openedSettings.display, view.state.display, 'orderingDirection')).length > 0)}
      initialName={viewEditor === 'edit' ? savedView?.name : duplicateFrom?.name ?? ''}
      namePlaceholder="All projects"
      initialDescription={viewEditor === 'edit' ? savedView?.description : duplicateFrom?.description ?? ''}
      initialIcon={viewEditor === 'edit' ? savedView?.icon : duplicateFrom?.icon}
      initialColor={viewEditor === 'edit' ? savedView?.color : duplicateFrom?.color}
      initialTarget={initialSaveTarget}
      saveTargets={saveTargets}
      saving={viewSaving}
      onCancel={() => {
        setViewEditor(undefined)
        if (creatingView) {
          removeDraftFilters(draftFiltersKey)
          onNavigateAllViews?.()
        } else if (viewEditor === 'edit') {
          onFinishEditSavedView?.()
        }
      }}
      onSave={(name, description, target, visual) => { void saveView(name, description, target, visual) }}
    /> : undefined}
    views={projectViews}
  >
    <div className={`lp-projects__workspace ${sidebarOpen ? 'has-insights' : ''}`}>
      <div className="lp-projects__data" ref={directoryRoot}><ProjectWindowTimelineContext.Provider value={projectWindow.enabled ? projectWindow.metadata?.timeline : undefined}><ProjectsDataView
        {...view.dataViewProps}
        groups={projectWindow.enabled ? projectWindowGroups(view.groups, leadScopedVisibleItems, projectWindow.metadata) : view.dataViewProps.groups}
        loading={loading || (projectWindow.enabled ? projectWindow.loading : directoryLoading) && !items.length}
        error={error ?? (projectWindow.enabled ? projectWindow.error : directoryError)}
        hasMore={!projectWindow.enabled && directoryHasMore}
        loadingMore={projectWindow.enabled ? projectWindow.loading : directoryLoadingMore}
        onLoadMore={loadMoreProjects}
        onCreateProject={openCreate}
        onOpenProject={item => {
          const project = projectById.get(item.id)
          if (project) onOpenProject?.(project)
        }}
        onOpenProjectIssues={item => {
          const project = projectById.get(item.id)
          if (project) onOpenProjectIssues?.(project)
        }}
        onOpenProjectUpdates={item => setUpdatesProjectId(item.id)}
        onProjectAction={projectAction}
        onProjectVisualChange={(item, icon, color) => {
          const project = projectById.get(item.id)
          if (project && onUpdateProject) void onUpdateProject(project.id, { icon, color })
        }}
        onPropertyChange={updateProperty}
        onRetry={!error && !projectWindow.enabled && directoryError ? () => setDirectoryRetry(value => value + 1) : !error && projectWindow.enabled && projectWindow.error ? () => { void projectWindow.retry() } : onRetry}
        onUpdateProject={onUpdateProject ? updateTimelineProject : undefined}
        onUpdateMilestone={onUpdateProjectMilestone ? updateTimelineMilestone : undefined}
        onCreateProjectDependency={onUpdateProject ? createProjectDependency : undefined}
        propertyOptions={propertyOptions}
        labelGroupProperties={projectLabelGroups.map(group => ({ id: group.id, name: group.name }))}
        projectMenu={onToggleProjectFavorite && onSetProjectSubscriptionEvents && onCreateProjectReminder ? {
          isFavorite: projectId => favoriteProjectIds.includes(projectId),
          subscriptionEvents: projectId => projectSubscriptions.find(subscription => subscription.resourceType === 'project' && subscription.resourceId === projectId)?.events ?? [],
          onFavoriteChange: onToggleProjectFavorite,
          onSubscriptionEventsChange: onSetProjectSubscriptionEvents,
          onCreateReminder: onCreateProjectReminder,
        } : undefined}
      /></ProjectWindowTimelineContext.Provider></div>
      {sidebarOpen && <ProjectsInsightsSidebar activeFilter={insightFilter} mode={insightMode} onChangeFilter={filter => { if (!viewSaving) setInsightFilter(filter) }} onChangeMode={setInsightMode} projects={leadScopedItems} rows={projectWindow.enabled ? projectWindow.metadata?.insights : undefined} />}
    </div>
    {projectWindow.enabled && <ProjectWindowPager page={projectWindow.page} loading={projectWindow.loading} onPage={index => { void projectWindow.load(index) }}/ >}
    {scheduleProjectId && projectById.get(scheduleProjectId) && onUpdateProject && <ProjectUpdateScheduleDialog
      open
      onOpenChange={open => { if (!open) setScheduleProjectId(undefined) }}
      project={projectById.get(scheduleProjectId)!}
      onSave={async updateSchedule => { await onUpdateProject(scheduleProjectId, { updateSchedule }) }}
    />}
    {updatesProjectId && projectById.get(updatesProjectId) && <ProjectUpdatesPreview
      onClose={() => setUpdatesProjectId(undefined)}
      onCreate={onCreateProjectUpdate}
      onUpdate={onUpdateProjectUpdate}
      onDelete={onDeleteProjectUpdate}
      onComment={onCommentProjectUpdate}
      onReact={onReactProjectUpdate}
      onOpenProject={project => { setUpdatesProjectId(undefined); onOpenProject?.(project) }}
      project={projectById.get(updatesProjectId)!}
      updates={projectUpdates[updatesProjectId] ?? []}
      viewer={viewer ?? users.find(user => user.id === viewerId)}
    />}
    <NewProjectDialog
      agentSkills={agentSkills}
      initialTemplateId={initialTemplateId ?? (scopeTeamId ? teamSettings?.[scopeTeamId]?.defaultProjectTemplateId || undefined : undefined)}
      defaultStatus={createStatus}
      dependencies={creationProjects.filter(project => !project.archivedAt).map(project => ({ id: project.id, label: project.name, icon: normalizeProjectIcon(project.icon), color: project.color, group: viewerId && (project.lead?.id === viewerId || (project.memberIds ?? []).includes(viewerId)) ? 'your' : 'other', previewData: { summary: projectSummaryText(project), status: project.status.name, milestone: (project.milestones ?? [])[0]?.name, team: (project.teamIds ?? []).map(id => teams.find(team => team.id === id)?.name).filter(Boolean).join(', '), lead: project.lead?.displayName, member: (project.memberIds ?? []).map(id => dependencyUsers.get(id)?.displayName).find(Boolean), memberId: (project.memberIds ?? []).find(id => dependencyUsers.has(id)), memberAvatarUrl: (project.memberIds ?? []).map(id => dependencyUsers.get(id)?.avatarUrl).find(Boolean), priority: project.priorityLabel, targetDate: project.targetDate, progress: Math.round(project.progress * 100), issueCount: project.issueCount } }))}
      initiatives={initiatives.map(initiative => ({ id: initiative.id, label: initiative.name, color: initiative.color, groupLabel: initiative.status ? `${initiative.status[0].toUpperCase()}${initiative.status.slice(1)}` : undefined }))}
      labels={projectLabelOptions(projectLabels, labelGroups)}
      leads={peopleChoices}
      members={peopleChoices}
      statuses={availableProjectStatuses.map(status=>({id:status.name,label:status.name,color:status.color,icon:<ProjectStatusGlyph color={status.color} name={status.name} type={status.type}/> }))}
      templates={projectTemplateChoices(projectTemplates, { projectStatuses: availableProjectStatuses, projectLabels, projects: creationProjects })}
      onClose={closeCreate}
      onCreate={create}
      open={createOpen}
      defaultTeamId={scopeTeamId}
      teamLabel={(teams.find(team => team.id === scopeTeamId) ?? teams[0])?.name ?? 'Team'}
      workspaceName={(teams.find(team => team.id === scopeTeamId) ?? teams[0])?.name ?? workspaceKey}
      teams={teams.map(team => ({ id: team.id, label: team.name, color: team.color, teamKey: team.key, teamIcon: team.icon || 'Team', icon: <ViewGlyph color={team.color} icon={team.icon || 'Team'} /> }))}
    />
    <ProjectsBulkActionBar
      onAction={(action, value) => { void runBulkAction(action, value).catch(() => undefined) }}
      onAsk={() => toast.info('Ask Flow requires the Flow AI integration.')}
      onClear={() => view.setSelectedIds([])}
      options={bulkActionOptions}
      projects={selectedProjects}
    />
  </ProjectsPageSurface>
}

// A purge can make a project workspace-wide even for someone who never saw
// the team. The first lookup can contain only favorites, so check loaded rows too.
function newWorkspaceProject(before: Project[], after: Project[], rows: Project[], limit: number, matches: (project: Project) => boolean) {
  if (before === after) return false
  const unassigned = (project: Project) => !project.archivedAt && !project.teamIds?.length
  const known = new Set(before.filter(unassigned).map(project => project.id))
  for (const row of rows) if (unassigned(row)) known.add(row.id)
  let active = 0
  for (const project of after) {
    if (project.archivedAt) continue
    if (++active > limit) break
    if (unassigned(project) && !known.has(project.id) && matches(project)) return true
  }
  return false
}

type ProjectPageIndexes = { teams: Map<string, Team>; initiatives: Map<string, string>; labels: Map<string, IssueLabel>; labelGroups: LabelGroup[] }

function toPageItem(project: Project, href: string | undefined, indexes: ProjectPageIndexes, latestUpdate: string | null | undefined, milestoneProgress: ReturnType<typeof indexMilestoneIssueProgress>, dates: { day: Intl.DateTimeFormat; month: Intl.DateTimeFormat }): ProjectPageItem {
  const projectLabels = (project.labelIds ?? []).map(id => indexes.labels.get(id)).filter((label): label is IssueLabel => Boolean(label))
  const labelsByGroup = Object.fromEntries(indexes.labelGroups.map(group => [group.id, projectLabels.filter(label => label.groupId === group.id).map(label => ({ id: label.id, name: label.name, color: label.color }))]))
  const progressFor = (id: string) => milestoneProgress(project.id, id)
  const milestone = currentProjectMilestone(project.milestones, progressFor)
  return {
    color: project.color,
    health: ({ onTrack: 'on-track', atRisk: 'at-risk', offTrack: 'off-track', noUpdate: 'no-update' } as const)[project.health],
    icon: normalizeProjectIcon(project.icon),
    id: project.id,
    slugId: project.slugId,
    href,
    issueCount: project.issueCount,
    lead: project.lead ? { avatarUrl: project.lead.avatarUrl, color: avatarColor(project.lead.id), id: project.lead.id, name: project.lead.displayName } : undefined,
    milestone: milestone?.name,
    milestoneDate: formatProjectRowDate(milestone?.targetDate, dates.day),
    milestoneProgress: milestone ? progressFor(milestone.id) : undefined,
    rawMilestoneDate: milestone?.targetDate,
    name: project.name,
    priority: ({ 0: 'none', 1: 'urgent', 2: 'high', 3: 'medium', 4: 'low' } as const)[project.priority as 0 | 1 | 2 | 3 | 4] ?? 'none',
    position: project.position,
    progress: Math.round(project.progress * 100),
    status: project.status.name,
    statusId: project.status.id,
    statusType: project.status.type,
    statusColor: project.status.color,
    startDate: formatProjectRowDate(project.startDate, dates.month),
    summary: project.summary || descriptionPreview(project.description || project.descriptionPreview || ''),
    team: project.teamIds[0] ? indexes.teams.get(project.teamIds[0]) : undefined,
    // Flow records a project's lead (primary) team as the first of its teams.
    leadTeamId: project.teamIds[0],
    memberIds: project.memberIds,
    labelIds: project.labelIds,
    initiativeIds: project.initiatives ?? [],
    initiativeNames: (project.initiatives ?? []).map(id => indexes.initiatives.get(id)).filter((name): name is string => Boolean(name)),
    labelsByGroup,
    teamIds: project.teamIds,
    rawStartDate: project.startDate,
    rawTargetDate: project.targetDate,
    targetDate: formatProjectRowDate(project.targetDate, dates.month),
    createdAt: project.createdAt,
    updatedAt: latestUpdate ?? project.updatedAt,
    healthUpdatedAt: latestUpdate ?? undefined,
  }
}

function propertyMutation(projects: Project[], property: ProjectProperty, value: string, projectStatuses: ProjectStatus[] = []): ProjectMutationInput {
  if (property === 'health') return { health: ({ 'on-track': 'onTrack', 'at-risk': 'atRisk', 'off-track': 'offTrack', 'no-update': 'noUpdate' } as const)[value as 'on-track' | 'at-risk' | 'off-track' | 'no-update'] }
  if (property === 'priority') return { priority: ({ none: 0, urgent: 1, high: 2, medium: 3, low: 4 })[value] }
  if (property === 'lead') return { leadId: value }
  if (property === 'members') return { memberIds: value ? value.split(',') : [] }
  if (property === 'labels') return { labelIds: value ? value.split(',') : [] }
  if (property === 'startDate') return { startDate: value }
  if (property === 'targetDate') return { targetDate: value }
  return { statusId: projectStatuses.find(status => status.name === value)?.id ?? projects.find(project => project.status.name === value)?.status.id }
}

function draftMutation(projects: Project[], draft: NewProjectDraft, projectStatuses: ProjectStatus[] = []): ProjectCreateInput {
  return {
    templateId: draft.templateId,
    color: draft.color,
    description: draft.description,
    icon: draft.icon,
    leadId: draft.leadId,
    memberIds: draft.memberIds,
    milestones: draft.milestones,
    milestoneDetails: draft.milestoneDetails,
    labelIds: draft.labelIds,
    dependencyIds: draft.dependencyIds,
    dependencyRelations: draft.dependencyRelations,
    initiatives: draft.initiativeIds,
    name: draft.name,
    priority: Math.max(0, ['No priority', 'Urgent', 'High', 'Medium', 'Low'].indexOf(draft.priority)),
    startDate: draft.startDate,
    startDateResolution: draft.startDateResolution,
    statusId: projectStatuses.find(status => status.name === draft.status)?.id ?? projects.find(project => project.status.name === draft.status)?.status.id,
    summary: draft.summary,
    targetDate: draft.targetDate,
    targetDateResolution: draft.targetDateResolution,
    teamIds: draft.teamIds,
  }
}

function targetDateOptions() {
  const today = new Date()
  const monthEnd = new Date(today.getFullYear(), today.getMonth() + 1, 0)
  return [
    { label: 'No target date', value: '' },
    { label: 'Today', value: isoDate(today) },
    { label: 'End of this month', value: isoDate(monthEnd) },
  ]
}

function isoDate(date: Date) {
  return `${date.getFullYear()}-${String(date.getMonth() + 1).padStart(2, '0')}-${String(date.getDate()).padStart(2, '0')}`
}

/** Row dates follow the app locale (the provider mirrors it onto <html data-locale>). */
function rowDateLocale() {
  return typeof document !== 'undefined' && document.documentElement.dataset.locale === 'zh-CN' ? 'zh-CN' : 'en'
}

function formatProjectRowDate(value: string | undefined, formatter: Intl.DateTimeFormat) {
  if (!value) return undefined
  const date = new Date(`${value}T00:00:00`)
  if (Number.isNaN(date.getTime())) return value
  return formatter.format(date)
}

function uniqueStatuses(items: ProjectStatus[]) {
  const seen = new Set<string>()
  return items.filter(item => {
    if (seen.has(item.id)) return false
    seen.add(item.id)
    return true
  })
}

function parseProjectDisplayDefault(value: Record<string, unknown> | undefined): ProjectsDisplaySettings | undefined {
  if (!value || !Array.isArray(value.properties)) return undefined
  const layout = value.layout === 'board' || value.layout === 'timeline' ? value.layout : 'list'
  return {
    ...DEFAULT_PROJECTS_DISPLAY,
    ...value,
    grouping: typeof value.grouping === 'string' ? value.grouping : DEFAULT_PROJECTS_DISPLAY.grouping,
    layout,
    ordering: typeof value.ordering === 'string' ? value.ordering : DEFAULT_PROJECTS_DISPLAY.ordering,
    properties: value.properties.filter((property): property is string => typeof property === 'string'),
    showClosed: typeof value.showClosed === 'string' ? value.showClosed : DEFAULT_PROJECTS_DISPLAY.showClosed,
    showEmptyGroups: typeof value.showEmptyGroups === 'boolean' ? value.showEmptyGroups : DEFAULT_PROJECTS_DISPLAY.showEmptyGroups,
    onlyLeadTeamProjects: value.onlyLeadTeamProjects === true,
    subGrouping: typeof value.subGrouping === 'string' ? value.subGrouping : DEFAULT_PROJECTS_DISPLAY.subGrouping,
    timelineZoom: isTimelineZoom(value.timelineZoom) ? value.timelineZoom : undefined,
  }
}

function projectFilterFromSavedView(view?: SavedView): ProjectInsightFilter {
  if (!view || !Array.isArray(view.filters)) return null
  const filter = view.filters.find(value => value && typeof value === 'object' && ('kind' in value) && ('value' in value))
  if (!filter || typeof filter !== 'object') return null
  const { kind, value } = filter as { kind?: unknown; value?: unknown }
  return (kind === 'health' || kind === 'lead') && typeof value === 'string' ? { kind, value } : null
}

const PROJECT_FILTER_FIELDS: Record<string, ProjectFilterField> = {
  Status: 'status', Priority: 'priority', Lead: 'lead', Members: 'members', Health: 'health', Dates: 'dates', Milestones: 'milestones', Labels: 'labels', Teams: 'teams', 'Specific project': 'project',
}

function projectFilterOptions(items: ProjectPageItem[], users: User[], projectStatuses: ProjectStatus[], labels: IssueLabel[], teams: Team[], teamSettings?: TeamHierarchySettings, teamParents?: Record<string, string>): Partial<Record<ProjectFilterField, ProjectFilterOption[]>> {
  const counts = new Map<ProjectFilterField, Map<string, number>>()
  const increment = (field: ProjectFilterField, value: string) => {
    let values = counts.get(field)
    if (!values) { values = new Map(); counts.set(field, values) }
    values.set(value, (values.get(value) ?? 0) + 1)
  }
  for (const item of items) {
    increment('status', item.status)
    increment('priority', item.priority)
    increment('lead', item.lead?.id ?? '')
    increment('health', item.health)
    increment('dates', item.rawTargetDate ? 'has-target' : 'no-target')
    if (item.rawTargetDate && Date.parse(item.rawTargetDate) < Date.now()) increment('dates', 'overdue')
    if (item.milestone) increment('milestones', item.milestone)
    if (item.labelIds?.length) for (const id of new Set(item.labelIds)) increment('labels', id)
    else increment('labels', '')
    for (const id of new Set(item.memberIds ?? [])) increment('members', id)
    for (const id of new Set(item.teamIds ?? [])) increment('teams', id)
  }
  const values = (field: ProjectFilterField, definitions: ProjectFilterOption[]) => definitions.map(option => ({ ...option, count: counts.get(field)?.get(option.id) ?? 0 }))
  return {
    status: values('status', projectStatuses.length ? projectStatuses.map(status => ({ id: status.name, label: status.name, color: status.color })) : uniqueFilterOptions(items.map(item => ({ id: item.status, label: item.status, color: item.statusColor ?? '#77777c' })))),
    priority: values('priority', [
      { id: 'urgent', label: 'Urgent', color: '#e56a68' }, { id: 'high', label: 'High', color: '#c8c8cb' }, { id: 'medium', label: 'Medium', color: '#a7a7ac' }, { id: 'low', label: 'Low', color: '#77777c' }, { id: 'none', label: 'No priority', color: '#68686d' },
    ]),
    lead: values('lead', [{ id: '', label: 'No lead', color: '#68686d' }, ...users.map(user => ({ id: user.id, label: user.displayName, avatarUrl: user.avatarUrl }))]),
    members: values('members', users.map(user => ({ id: user.id, label: user.displayName, avatarUrl: user.avatarUrl }))),
    health: values('health', [{ id: 'on-track', label: 'On track', color: '#4d9b5d' }, { id: 'at-risk', label: 'At risk', color: '#d3a036' }, { id: 'off-track', label: 'Off track', color: '#d8605f' }, { id: 'no-update', label: 'No update', color: '#57575c' }]),
    dates: values('dates', [{ id: 'has-target', label: 'Has target date' }, { id: 'no-target', label: 'No target date' }, { id: 'overdue', label: 'Target date is overdue', color: '#d8605f' }]),
    milestones: values('milestones', uniqueFilterOptions(items.filter(item => item.milestone).map(item => ({ id: item.milestone!, label: item.milestone! })))),
    labels: values('labels', [{ id: '', label: 'No labels' }, ...labels.map(label => ({ id: label.id, label: label.name, color: label.color }))]),
    teams: values('teams', teamHierarchy(teams, teamSettings, teamParents).rows(teams).map(({ team, depth }) => ({ id: team.id, label: team.name, color: team.color, teamIcon: team.icon, indent: depth || undefined }))),
    project: items.map(item => ({ id: item.id, label: item.name, color: item.color, count: 1 })),
  }
}

function projectFiltersFromSavedView(view: SavedView | undefined, fallback: ProjectFilter[]) {
  const filters = view?.filters?.filter(isProjectFilter) ?? []
  return filters.length ? filters : fallback
}

function matchesProjectFilter(item: ProjectPageItem, filter: ProjectFilter) {
  if (filter.field === 'customers') {
    const values = filter.values.map(value => value.id)
    if (isCustomerNumberComparison(filter.operator)) return matchesCustomerNumberValues(item, values, filter.operator)
    const matched = matchesCustomerValues(item, values)
    return filter.operator === 'isNot' ? !matched : matched
  }
  const matched = filter.values.some(value => projectValueMatches(item, filter.field, value.id))
  return filter.operator === 'is' ? matched : !matched
}

function projectValueMatches(item: ProjectPageItem, field: ProjectFilterField, value: string) {
  if (field === 'status') return item.status === value
  if (field === 'priority') return item.priority === value
  if (field === 'lead') return (item.lead?.id ?? '') === value
  if (field === 'members') return item.memberIds?.includes(value) ?? false
  if (field === 'health') return item.health === value
  if (field === 'project') return item.id === value
  if (field === 'milestones') return item.milestone === value
  if (field === 'labels') return value ? item.labelIds?.includes(value) ?? false : !(item.labelIds?.length)
  if (field === 'teams') return item.teamIds?.includes(value) ?? false
  if (field === 'dates') {
    if (value === 'has-target') return Boolean(item.rawTargetDate)
    if (value === 'no-target') return !item.rawTargetDate
    return Boolean(item.rawTargetDate && Date.parse(item.rawTargetDate) < Date.now())
  }
  return true
}

function uniqueFilterOptions(items: ProjectFilterOption[]) { return items.filter((item, index) => items.findIndex(candidate => candidate.id === item.id) === index) }
function readDraftFilters(key: string): ProjectFilter[] { try { const value = JSON.parse(sessionStorage.getItem(key) ?? '[]'); return Array.isArray(value) ? value.filter(isProjectFilter) : [] } catch { return [] } }
function writeDraftFilters(key: string, filters: ProjectFilter[]) { try { sessionStorage.setItem(key, JSON.stringify(filters)) } catch { /* best effort */ } }
function removeDraftFilters(key: string) { try { sessionStorage.removeItem(key) } catch { /* best effort */ } }
function bulkActionLabel(action: ProjectBulkAction) { const labels: Partial<Record<ProjectBulkAction, string>> = { edit: 'Project editing', initiatives: 'Initiatives', labels: 'Project labels', dependencies: 'Project dependencies', members: 'Project members', favorite: 'Favorites', subscribe: 'Subscriptions' }; return labels[action] ?? action }
function exportProjectsCsv(projects: ProjectPageItem[], name: string) { const quote = (value: unknown) => `"${String(value ?? '').replaceAll('"', '""')}"`; const csv = [['Name', 'Status', 'Health', 'Priority', 'Lead', 'Start date', 'Target date'], ...projects.map(project => [project.name, project.status, project.health, project.priority, project.lead?.name ?? '', project.rawStartDate ?? '', project.rawTargetDate ?? ''])].map(row => row.map(quote).join(',')).join('\n'); const url = URL.createObjectURL(new Blob([csv], { type: 'text/csv;charset=utf-8' })); const link = document.createElement('a'); link.href = url; link.download = `${name.replace(/[^\p{L}\p{N}]+/gu, '-').replace(/^-|-$/g, '') || 'view'}.csv`; link.click(); URL.revokeObjectURL(url) }
function projectCustomerFields({ settings, ...fields }: ReturnType<typeof projectCustomerRowData>) { return { ...fields, customerSettings: settings } }
/** Row data from the directory's summary: customers resolved against the known catalog, unknown ones counted once. */
function summaryRowData(summary: ProjectCustomerSummary, source: NonNullable<Parameters<typeof projectCustomerRowData>[2]>) {
  const important = new Set(summary.customers.filter(customer => customer.important).map(customer => customer.id))
  const requests = summary.customers.map(customer => ({ customerId: customer.id, projectId: '__summary__', priority: important.has(customer.id) ? 1 : 0 }))
  const row = customerRowDataFor(() => true, { ...source, customerRequests: requests })
  const unknown = row.hasUnknownCustomer || Boolean(summary.unknownCustomer)
  return { ...row, hasUnknownCustomer: unknown, customerCount: row.customers.length + (unknown ? 1 : 0) }
}
