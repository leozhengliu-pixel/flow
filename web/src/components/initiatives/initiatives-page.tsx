import { refreshAfterConfirmedWrite } from '@/lib/confirmed-write'
import * as DropdownMenu from '@radix-ui/react-dropdown-menu'
import { matchesSearch } from '@/lib/search-match'
import { PeopleMenuItems } from '@/components/property/people-menu-items'
import { useProjectHasUpdates } from './project-update-indicators'
import { useRequestEntityUpdates } from '@/lib/entity-updates'
import * as Popover from '@radix-ui/react-popover'
import { BarChart3, CalendarDays, Check, ChevronDown, ChevronRight, CircleDot, Clock3, HeartPulse, ListFilter, MoreHorizontal, Plus, Send, Tags, Trash2, UserRound, Users, X } from 'lucide-react'
import { useRowInput } from './use-row-input'
import { useStableCallback } from '@/hooks/use-latest-ref'
import { Fragment, memo, useContext, useEffect, useMemo, useState } from 'react'
import { usePhoneLayout } from '@/hooks/use-phone-layout'
import { VirtualColumnList } from '@/components/ui/virtual-column-list'
import { SearchableMenuItems } from '@/components/ui/searchable-menu-items'
import { countInitiativeFilterValues } from './initiative-filter-counts'
import { Avatar } from '@/components/issue/issue-row'
import { PriorityIcon } from '@/components/issue/issue-icons'
import { ViewGlyph, ViewIconPicker } from '@/components/views/view-icon-picker'
import { useI18n } from '@/i18n/i18n'
import type { Initiative, InitiativeMutationInput, InitiativeStatus, InitiativeUpdate, IssueLabel, LabelGroup, Project, ProjectUpdate, Team, User } from '@/types/flow'
import { initiativePath, initiativesPath, type InitiativeRouteTab, type InitiativesRouteView } from '@/lib/app-routes'
import { InitiativeLabelsPicker, InitiativeLabelsPill, InitiativeProperties, InitiativeStatusIcon } from './initiative-shared'
import { InitiativeRowMenu } from './initiative-row-menu'
import { INITIATIVE_ROW_SHORTCUTS } from './initiative-row-shortcuts'
import { useFlowRowShortcuts } from '@/components/ui/menu-shortcuts'
import { DisplayIcon, FilterIcon as Filter, PlusIcon, SidebarIcon, SidebarLeftIcon, SidebarRightIcon } from '@/components/ui/view-action-icons'
import { HealthGlyph } from '@/components/project-detail/health-glyph'
import { SelectControl } from '@/components/ui/select-control'
import { titleCase } from './initiative-model'
import './initiatives.css'
import { FilterGlyph } from '@/components/issue/filter-glyph'
import './initiatives-list-parity.css'
import { MentionTextField } from '@/components/editor/mention-text-field'
import './initiative-controls.css'
import './initiative-mention-fields.css'
import './initiative-hierarchy.css'
import './initiatives-mobile.css'
import './initiative-desktop-parity.css'
import { ProjectStatusGlyph } from '@/components/projects-page/project-property-picker'
import { initiativeGraph, initiativeTreeRows, initiativesForTeam } from './initiative-hierarchy'
import { InitiativesEmptyStateIcon } from './initiatives-empty-state-icon'
import { InitiativeListTitle } from './initiative-list-title'
import { teamInitiativesPath } from '@/lib/app-routes'
import { ActivityComment } from '@/components/activity/rich-comment'
import { labelsForResource } from '@/lib/labels'
import type { TeamSettings } from '@/types/flow'
import { AgentCursorGlyph } from '@/components/ui/agent-glyph'
import { FlowGlyph } from '@/components/ui/menu-glyphs'
import { ProjectWindowPager } from '@/components/projects-page/project-window-pager'
import { useInitiativeWindow } from './initiative-window'
import { InitiativeWindowContext, useInitiativeWindowSupport, useRemoteInitiativeWindow } from './remote-initiative-window'
import { useInitiativeUpdateWindow } from '@/components/projects-page/use-project-update-window'

type Props = {
  teamContext?: Team
  teamSettings?: Record<string, TeamSettings>
  initiatives: Initiative[]
  initiativeUpdates: Record<string, InitiativeUpdate[]>
  projects: Project[]
  projectUpdates: Record<string, ProjectUpdate[]>
  users: User[]
  teams: Team[]
  labels: IssueLabel[]
  /** Initiative label groups: the labels picker shows a row per group. */
  labelGroups?: LabelGroup[]
  viewer: User
  view: InitiativesRouteView
  onViewChange: (view: InitiativesRouteView) => void
  onOpen: (initiative: Initiative, tab?: InitiativeRouteTab) => void
  onCreate: (input: InitiativeMutationInput & { name: string }) => Promise<Initiative>
  onCreateLabel: (name: string, groupId?: string) => Promise<IssueLabel>
  onCreateUpdate: (id: string, input: { body: string; health?: Project['health'] }) => Promise<InitiativeUpdate>
  onUpdate: (id: string, input: InitiativeMutationInput) => Promise<Initiative>
  onDelete: (id: string) => Promise<void>
  onCreateReminder: (id: string, remindAt: string) => Promise<unknown>
  onOpenSidebar?: () => void
  createOnMount?: boolean
  onCloseCreate?: () => void
  displayDefault?: { grouping?: string; ordering?: string; properties?: string[]; showTeamInitiatives?: boolean; showNestedInitiatives?: boolean; showParentInitiatives?: boolean }
  onSetDefault: (value: { grouping: string; ordering: string; properties: string[]; showTeamInitiatives: boolean; showNestedInitiatives?: boolean; showParentInitiatives?: boolean }) => Promise<void>
}

const PROPERTY_ORDER = ['description', 'owner', 'status', 'leadTeam', 'teams', 'priority', 'health', 'projects', 'activeProjects', 'target', 'created', 'updated', 'completed', 'labels'] as const
type Property = typeof PROPERTY_ORDER[number]
export type InitiativeListProperty = Property
const TABLE_PROPERTY_ORDER: Property[] = ['status', 'priority', 'owner', 'leadTeam', 'target', 'projects', 'health', 'activeProjects', 'labels', 'teams', 'created', 'updated', 'completed']
// Lead team remains available in Display properties, but the directory's default
// columns match the compact reference view and leave it off until selected.
const DEFAULT_PROPERTIES: Property[] = ['status', 'priority', 'owner', 'target', 'projects', 'health', 'activeProjects']
type Sort = 'manual' | 'name' | 'status' | 'priority' | 'target' | 'health' | 'created' | 'updated'
type Grouping = 'none'|'contributingTeam'|'leadTeam'|'owner'|'health'|'status'|'priority'|'label'
type FilterState = { status?: InitiativeStatus; priority?: number; ownerId?: string; creatorId?: string; leadTeamId?: string; teamId?: string; health?: Project['health']; labelId?: string; date?: 'created7'|'updated7'|'targetMonth'|'completed' }
type InitiativeListEntry =
  | { key: string; kind: 'group'; label: string; count: number; entityName: boolean }
  | { key: string; kind: 'initiative'; initiative: Initiative; depth: number; childCount: number; contextOnly?: boolean }

const INITIATIVE_VIRTUALIZATION_THRESHOLD = 80

export function InitiativesPage(props: Props) {
  const { t } = useI18n()
  const { viewer, view, displayDefault, onViewChange, onOpen, onCreate, onCreateLabel, onCreateUpdate, onUpdate, onDelete, onCreateReminder, onSetDefault, onOpenSidebar, createOnMount = false } = props
  const initiatives = useRowInput(props.initiatives), initiativeUpdates = useRowInput(props.initiativeUpdates)
  const projects = useRowInput(props.projects), projectUpdates = useRowInput(props.projectUpdates)
  const users = useRowInput(props.users), teams = useRowInput(props.teams)
  const labels = useRowInput(props.labels), labelGroups = useRowInput(props.labelGroups)
  const defaultProperties = displayDefault?.properties?.filter((item): item is Property => PROPERTY_ORDER.includes(item as Property)) ?? DEFAULT_PROPERTIES
  const defaultSort = displayDefault?.ordering && ['manual', 'name', 'status', 'priority', 'target', 'health', 'created', 'updated'].includes(displayDefault.ordering) ? displayDefault.ordering as Sort : 'manual'
  const defaultGrouping = displayDefault?.grouping && ['none','contributingTeam','leadTeam','owner','health','status','priority','label'].includes(displayDefault.grouping) ? displayDefault.grouping as Grouping : 'none'
  const defaultShowTeam = displayDefault?.showTeamInitiatives ?? true
  const queryWindows = useInitiativeWindowSupport().enabled
  const [creating, setCreating] = useState(false)
  const [collapsed, setCollapsed] = useState<Set<string>>(new Set())
  const [showContributing, setShowContributing] = useState(() => localStorage.getItem(`flow:initiatives:${props.teamContext?.id}:contributing`) !== 'false')
  const [showNested, setShowNested] = useState(() => displayDefault?.showNestedInitiatives ?? localStorage.getItem('flow:initiatives:show-nested') !== 'false')
  const [showParents, setShowParents] = useState(() => displayDefault?.showParentInitiatives ?? localStorage.getItem('flow:initiatives:show-parents') !== 'false')
  const graph = useMemo(() => initiativeGraph(initiatives), [initiatives])
  const scopedInitiatives = useMemo(() => queryWindows ? [] : props.teamContext ? initiativesForTeam(initiatives, projects, teams, props.teamSettings ?? {}, props.teamContext.id, showContributing) : initiatives, [initiatives, projects, props.teamContext, props.teamSettings, showContributing, teams, queryWindows])
  const [filters, setFilters] = useState<FilterState>({})
  const [filterMode, setFilterMode] = useState<'all'|'any'>('all')
  const [advancedFilterEnabled, setAdvancedFilterEnabled] = useState(false)
  const [advancedFilterOpen, setAdvancedFilterOpen] = useState(false)
  const [properties, setProperties] = useState<Set<Property>>(() => displayDefault ? new Set(defaultProperties) : readInitiativeProperties())
  const [selected, setSelected] = useState<Set<string>>(new Set())
  const [sort, setSort] = useState<Sort>(() => displayDefault ? defaultSort : readInitiativeSetting('sort', ['manual', 'name', 'status', 'priority', 'target', 'health', 'created', 'updated'], 'manual'))
  const [grouping, setGrouping] = useState<Grouping>(() => displayDefault ? defaultGrouping : readInitiativeSetting('grouping', ['none','contributingTeam','leadTeam','owner','health','status','priority','label'], 'none'))
  const [showTeamInitiatives, setShowTeamInitiatives] = useState(() => displayDefault ? defaultShowTeam : localStorage.getItem('flow:initiatives:show-team') !== 'false')
  // The shared display default follows the server: a page painted from a cached workspace snapshot (or open while
  // another member saves a default) shows the confirmed one. A setting the viewer already moved off the previous
  // default keeps the viewer's choice.
  const [seenDisplayDefault, setSeenDisplayDefault] = useState(displayDefault)
  if (displayDefault && JSON.stringify(seenDisplayDefault ?? null) !== JSON.stringify(displayDefault)) {
    const was = initiativeDisplayDefaults(seenDisplayDefault), now = initiativeDisplayDefaults(displayDefault)!
    setSeenDisplayDefault(displayDefault)
    if (!was || showNested === was.nested) setShowNested(now.nested)
    if (!was || showParents === was.parents) setShowParents(now.parents)
    if (!was || sameStringSet(properties, was.properties)) setProperties(now.properties)
    if (!was || sort === was.sort) setSort(now.sort)
    if (!was || grouping === was.grouping) setGrouping(now.grouping)
    if (!was || showTeamInitiatives === was.showTeam) setShowTeamInitiatives(now.showTeam)
  }
  const [updatesInitiative, setUpdatesInitiative] = useState<Initiative>()
  const [composeUpdate, setComposeUpdate] = useState(false)
  const [creatingParentId, setCreatingParentId] = useState<string>()
  useFlowRowShortcuts(INITIATIVE_ROW_SHORTCUTS)
  useRequestEntityUpdates('initiative', [queryWindows ? undefined : updatesInitiative?.id])
  const [detailsOpen, setDetailsOpen] = useState(() => window.innerWidth > 800 && localStorage.getItem('flow:initiatives:details-open') === 'true')
  const remote = useRemoteInitiativeWindow({ schema: 1, view, initiativeFilters: filters, filterMode, sort, grouping, showNested, showParents, showTeamInitiatives, showContributing, leadTeamId: props.teamContext?.id, collapsed: [...collapsed], locale: navigator.language }, selected)

  const visible = useMemo(() => scopedInitiatives.filter(item => {
    const inView = view === 'active' ? item.status === 'active' : view === 'planned' ? item.status === 'planned' || item.status === 'proposed' : true
    const matches = Object.entries(filters).map(([key, value]) => matchesInitiativeFilter(item, key as keyof FilterState, value as NonNullable<FilterState[keyof FilterState]>))
    const matchesFilters = matches.length === 0 || (filterMode === 'all' ? matches.every(Boolean) : matches.some(Boolean))
    return inView
      && (props.teamContext || showTeamInitiatives || !item.leadTeamId)
      && matchesFilters
  }).sort((a, b) => {
    if (sort === 'manual') return (a.position ?? 0) - (b.position ?? 0)
    if (sort === 'name') return a.name.localeCompare(b.name)
    if (sort === 'status') return ['proposed', 'planned', 'active', 'completed', 'canceled'].indexOf(a.status) - ['proposed', 'planned', 'active', 'completed', 'canceled'].indexOf(b.status)
    if (sort === 'priority') return a.priority - b.priority
    if (sort === 'target') return (a.targetDate ?? '').localeCompare(b.targetDate ?? '')
    if (sort === 'health') return a.health.localeCompare(b.health)
    if (sort === 'created') return a.createdAt.localeCompare(b.createdAt)
    if (sort === 'updated') return a.updatedAt.localeCompare(b.updatedAt)
    return 0
  }), [filterMode, filters, scopedInitiatives, props.teamContext, showTeamInitiatives, sort, view])

  const visibleIds = useMemo(() => new Set(visible.map(item => item.id)), [visible])
  const columns = useMemo(() => TABLE_PROPERTY_ORDER.filter(property => properties.has(property)), [properties])
  const showDetails = detailsOpen && view !== 'planned'
  const columnGrid = `8px var(--li-select-width, 20px) minmax(280px,1fr) ${columns.map(property => `var(--li-column-${property}, ${columnWidth(property, showDetails)})`).join(' ')} 12px`
  const workspaceSlug = location.pathname.split('/').filter(Boolean)[0] ?? ''
  const grouped = useMemo(() => {
    const items = new Map(visible.map(item => [item.id, item]))
    if (showParents && showNested && grouping === 'none') for (const item of visible) for (const id of graph.ancestors(item.id)) {
      const parent = graph.byId.get(id); if (parent && !items.has(id)) items.set(id, parent)
    }
    return groupInitiatives([...items.values()], grouping, teams, labels)
  }, [graph, grouping, labels, showNested, showParents, teams, visible])
  const listEntries = useMemo<InitiativeListEntry[]>(() => grouped.flatMap(group => [
    ...(grouping !== 'none' ? [{ key: `group:${group.key}`, kind: 'group' as const, label: group.label, count: group.items.length, entityName: ['owner','leadTeam','contributingTeam','label'].includes(grouping) }] : []),
    ...(showNested ? initiativeTreeRows(group.items, graph, collapsed) : group.items.map(initiative => ({ initiative, depth: 0, childCount: 0 }))).map(row => ({ key: `initiative:${group.key}:${row.initiative.id}`, kind: 'initiative' as const, ...row })),
  ]), [grouped, grouping, graph, collapsed, showNested])
  const listWindow = useInitiativeWindow(listEntries, JSON.stringify([view, filters, filterMode, sort, grouping, showNested, showParents, showTeamInitiatives, showContributing, [...collapsed]]), remote.enabled)
  const pageEntries: InitiativeListEntry[] = remote.enabled ? remote.entries : listWindow.entries
  const displayDirty = showNested !== (displayDefault?.showNestedInitiatives ?? true) || showParents !== (displayDefault?.showParentInitiatives ?? true) || grouping !== defaultGrouping || sort !== defaultSort || showTeamInitiatives !== defaultShowTeam || !sameStringSet(properties, new Set(defaultProperties))
  const resetDisplay = () => { setShowNested(displayDefault?.showNestedInitiatives ?? true); setShowParents(displayDefault?.showParentInitiatives ?? true); setGrouping(defaultGrouping); setSort(defaultSort); setShowTeamInitiatives(defaultShowTeam); setProperties(new Set(defaultProperties)) }
  const toggleProperty = (property: Property) => setProperties(current => {
    const next = new Set(current)
    if (next.has(property)) next.delete(property); else next.add(property)
    return next
  })
  const toggleSelected = (id: string) => setSelected(current => {
    const next = new Set(current)
    if (next.has(id)) next.delete(id); else next.add(id)
    return next
  })

  useEffect(() => {
    let newShortcutAt = 0
    const onKeyDown = (event: KeyboardEvent) => {
      if ((event.target as HTMLElement | null)?.closest('input,textarea,[contenteditable="true"],[role="textbox"]')) return
      const key = event.key.toLowerCase()
      if (key === 'n') { newShortcutAt = Date.now(); return }
      if (key === 'i' && Date.now() - newShortcutAt < 1200) {
        event.preventDefault(); setCreating(true); newShortcutAt = 0
      }
    }
    window.addEventListener('keydown', onKeyDown)
    return () => window.removeEventListener('keydown', onKeyDown)
  }, [])
  const closeCreate = () => {
    setCreating(false)
    setCreatingParentId(undefined)
    if (createOnMount) props.onCloseCreate?.()
  }
  // Opening the page with `createOnMount` starts the create row.
  const [createRequested, setCreateRequested] = useState(false)
  if (Boolean(createOnMount) !== createRequested) {
    setCreateRequested(Boolean(createOnMount))
    if (createOnMount) setCreating(true)
  }
  useEffect(() => { localStorage.setItem('flow:initiatives:properties-version', '2'); localStorage.setItem('flow:initiatives:properties', JSON.stringify([...properties])) }, [properties])
  useEffect(() => localStorage.setItem('flow:initiatives:sort', sort), [sort])
  useEffect(() => localStorage.setItem('flow:initiatives:grouping', grouping), [grouping])
  useEffect(() => localStorage.setItem('flow:initiatives:show-team', String(showTeamInitiatives)), [showTeamInitiatives])
  useEffect(() => localStorage.setItem('flow:initiatives:show-nested', String(showNested)), [showNested])
  useEffect(() => localStorage.setItem('flow:initiatives:show-parents', String(showParents)), [showParents])
  useEffect(() => { if (props.teamContext) localStorage.setItem(`flow:initiatives:${props.teamContext.id}:contributing`, String(showContributing)) }, [props.teamContext, showContributing])

  const toggleDetails = () => setDetailsOpen(open => {
    localStorage.setItem('flow:initiatives:details-open', String(!open))
    return !open
  })
  const rowActions = {
    onOpen: useStableCallback(onOpen), onDelete: useStableCallback(onDelete), onUpdate: useStableCallback(onUpdate),
    onCreateLabel: useStableCallback(onCreateLabel), onCreateReminder: useStableCallback(onCreateReminder),
    select: useStableCallback(toggleSelected),
    toggleChildren: useStableCallback((id: string) => setCollapsed(current => {
      const next = new Set(current)
      if (next.has(id)) next.delete(id); else next.add(id)
      return next
    })),
    createChild: useStableCallback((id: string) => { setCreatingParentId(id); setCreating(true) }),
    showUpdates: useStableCallback((item: Initiative, compose: boolean) => { setComposeUpdate(compose); setUpdatesInitiative(item) }),
  }
  const renderInitiative = (initiative: Initiative, depth = 0, childCount = 0) => <InitiativeListRow {...rowActions}
    contextOnly={!visibleIds.has(initiative.id)} depth={depth} childCount={childCount} collapsed={collapsed.has(initiative.id)}
    projectIds={graph.projectIds(initiative.id)} columns={columns} grid={columnGrid} href={initiativePath(workspaceSlug, initiative)}
    initiative={initiative} initiatives={initiatives} canParent={graph.canParent} initiativeUpdates={initiativeUpdates[initiative.id] ?? EMPTY_UPDATES}
    labelGroups={labelGroups} labels={labels} projects={projects} projectUpdates={projectUpdates} properties={properties}
    selected={selected.has(initiative.id)} teams={teams} users={users}/>

  const rowCount = remote.enabled ? remote.page?.total ?? 0 : visible.length
  const tableHeader = rowCount > 0 && <div className="li-columns" style={{ gridTemplateColumns: columnGrid }}><span aria-hidden="true"/><span aria-hidden="true"/><button data-column="name" aria-label="Order by Name" onClick={() => setSort('name')} style={{ gridColumn: 3 }} type="button">Name<InitiativeSortIcon/></button>{columns.map((property, index) => <ColumnHeader gridColumn={index + 4} key={property} property={property} onSort={setSort}/>)}</div>
  return <InitiativeWindowContext.Provider value={remote.enabled ? remote.page : undefined}><main className="main-panel li-page">
    <div className="li-list-header" data-testid="initiatives-header">
    <header className="li-page-header">
      <button aria-label={t('Open sidebar')} className="li-mobile-menu" data-sidebar-trigger onClick={onOpenSidebar} type="button"><SidebarLeftIcon/></button>
      <InitiativeListTitle team={props.teamContext} title={t('Initiatives')} />
      <button aria-label={t('New initiative')} className="li-new-initiative" onClick={() => setCreating(true)} type="button"><PlusIcon/><span>{t('New initiative')}</span></button>
    </header>
    <div className="li-toolbar">
      <nav aria-label={t('Initiatives views')}>{(['active', 'planned', 'all'] as InitiativesRouteView[]).map(item => <a className="ui-pill" aria-current={view === item ? 'page' : undefined} href={props.teamContext ? teamInitiativesPath(workspaceSlug, props.teamContext.key, item) : initiativesPath(workspaceSlug, item)} key={item} onClick={event => { if (event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return; event.preventDefault(); onViewChange(item) }}><span>{item === 'all' ? t('All initiatives') : t(titleCase(item))}</span></a>)}</nav>
      <div className="li-toolbar-actions">
        {props.teamContext && <label className="li-contributing-toggle"><input type="checkbox" checked={showContributing} onChange={event => setShowContributing(event.target.checked)}/>{t('Show contributing initiatives')}</label>}
        <InitiativeFilterMenu filters={filters} initiatives={initiatives} labels={labels} onAdvanced={() => { setAdvancedFilterEnabled(true); setAdvancedFilterOpen(true) }} onChange={setFilters} onCreateLabel={onCreateLabel} teams={teams} users={users}/>
        <InitiativeDisplayMenu hideTeamToggle={Boolean(props.teamContext)} showNested={showNested} showParents={showParents} onShowNested={setShowNested} onShowParents={setShowParents} dirty={displayDirty} grouping={grouping} properties={properties} showTeamInitiatives={showTeamInitiatives} sort={sort} onGrouping={setGrouping} onProperty={toggleProperty} onReset={resetDisplay} onSetDefault={() => onSetDefault({ grouping, ordering: sort, properties: [...properties], showTeamInitiatives, showNestedInitiatives: showNested, showParentInitiatives: showParents })} onShowTeamInitiatives={setShowTeamInitiatives} onSort={setSort}/>
        {view !== 'planned' && (remote.enabled ? rowCount > 0 : listEntries.length > 0) && <button aria-expanded={detailsOpen} aria-label={t(detailsOpen ? 'Close sidebar' : 'Open sidebar')} className="li-icon-button ui-pill" onClick={toggleDetails} type="button"><SidebarIcon className="li-sidebar-desktop"/><SidebarRightIcon className="li-sidebar-phone"/></button>}
      </div>
    </div>
    </div>
    {advancedFilterEnabled ? <AdvancedFilterBar filters={filters} initiatives={initiatives} labels={labels} mode={filterMode} open={advancedFilterOpen} teams={teams} users={users} onChange={setFilters} onCreateLabel={onCreateLabel} onMode={setFilterMode} onOpenChange={setAdvancedFilterOpen} onRemove={() => { setFilters({}); setAdvancedFilterEnabled(false); setAdvancedFilterOpen(false) }}/> : Object.keys(filters).length > 0 && <div className="li-filter-chips">{Object.entries(filters).map(([key, value]) => <button key={key} onClick={() => setFilters(current => { const next = { ...current }; delete next[key as keyof FilterState]; return next })} type="button"><span>{filterLabel(key, value, users, teams, labels)}</span><X size={11}/></button>)}<button onClick={() => setFilters({})} type="button">Clear all</button></div>}
    <div className={`li-list-body${showDetails ? ' has-details' : ''}`}>
      <div className={`li-table${showDetails ? ' has-details' : ''}${(remote.enabled ? pageEntries : listEntries).length > INITIATIVE_VIRTUALIZATION_THRESHOLD ? ' is-virtualized' : ''}`} style={{ '--li-extra-columns': columns.length } as React.CSSProperties}>
        {pageEntries.length <= INITIATIVE_VIRTUALIZATION_THRESHOLD && tableHeader}
        {creating && <InitiativeCreateRow initialLeadTeamId={props.teamContext?.id} labels={labels} teams={teams} users={users} viewer={viewer} view={view} onCancel={closeCreate} onCreate={async input => { await onCreate(creatingParentId ? { ...input, parentInitiativeIds: [creatingParentId] } : input); closeCreate() }} onCreateLabel={onCreateLabel}/>}
        {pageEntries.length > INITIATIVE_VIRTUALIZATION_THRESHOLD ? <VirtualColumnList
          header={tableHeader}
          scrollerClassName="li-virtual-list"
          data={pageEntries}
          computeItemKey={(_index, entry) => entry.key}
          increaseViewportBy={{ top: 208, bottom: 520 }}
          itemContent={(_index, entry) => entry.kind === 'group'
            ? <div className="li-group-heading"><span data-i18n-ignore={entry.entityName || undefined}>{entry.label}</span><small>{entry.count}</small></div>
            : renderInitiative(entry.initiative, entry.depth, entry.childCount)}
        /> : pageEntries.map(entry => entry.kind === 'group' ? <div key={entry.key} className="li-group-heading"><span data-i18n-ignore={entry.entityName || undefined}>{entry.label}</span><small>{entry.count}</small></div> : <Fragment key={entry.key}>{renderInitiative(entry.initiative, entry.depth, entry.childCount)}</Fragment>)}
        {remote.enabled && remote.loading && <div role="status">{t('Loading…')}</div>}
        {remote.enabled && remote.error && <button type="button" onClick={() => { void remote.load(remote.index) }}>{t('Retry')}</button>}
        {!creating && !rowCount && !remote.loading && !remote.error && <InitiativesEmpty filtered={Object.keys(filters).length > 0} onCreate={() => setCreating(true)} view={view}/>}
      </div>
      {showDetails && <InitiativesListSidebar initiatives={visible} teams={teams} users={users} view={view}/>}
    </div>
    {listWindow.enabled && <ProjectWindowPager label="Initiatives" page={listWindow.page} loading={false} onPage={listWindow.onPage}/ >}
    {remote.enabled && <ProjectWindowPager label="Initiatives" page={remote.page ? { ...remote.page, items: remote.entries.filter(entry => entry.kind === 'initiative'), index: remote.index } : undefined} loading={remote.loading} onPage={index => { void remote.load(index) }}/ >}
    {selected.size > 0 && <InitiativesBulkBar initiatives={remote.enabled ? remote.selectedItems : initiatives.filter(item => selected.has(item.id))} labels={labels} users={users} onClear={() => setSelected(new Set())} onDelete={async () => { await Promise.all([...selected].map(onDelete)); setSelected(new Set()) }} onUpdate={input => Promise.all([...selected].map(id => onUpdate(id, input)))}/>}
    {updatesInitiative && <InitiativeUpdatesPanel composeOnOpen={composeUpdate} initiative={updatesInitiative} updates={initiativeUpdates[updatesInitiative.id] ?? []} viewer={viewer} onClose={() => setUpdatesInitiative(undefined)} onCreateUpdate={onCreateUpdate} onOpen={() => onOpen(updatesInitiative, 'activity')} onUpdate={input => onUpdate(updatesInitiative.id, input)}/>}
  </main></InitiativeWindowContext.Provider>
}

function InitiativesListSidebar({ initiatives, users, teams, view }: { initiatives: Initiative[]; users: User[]; teams: Team[]; view: InitiativesRouteView }) {
  const [tab, setTab] = useState<'owner' | 'leadTeam' | 'health'>('owner')
  const remote = useContext(InitiativeWindowContext)
  if (view === 'planned' || (remote ? remote.total === 0 : initiatives.length === 0)) return <aside className="li-list-sidebar"><div className="li-list-sidebar-empty">No initiative details</div></aside>
  const ownerCounts = users.map(user => ({ user, count: remote ? remote.counts?.['visible:ownerId']?.[user.id] ?? 0 : initiatives.filter(item => item.owner?.id === user.id).length })).filter(item => item.count > 0)
  const teamCounts = teams.map(team => ({ team, count: remote ? remote.counts?.['visible:leadTeamId']?.[team.id] ?? 0 : initiatives.filter(item => item.leadTeamId === team.id).length })).filter(item => item.count > 0)
  const healthCounts = (['onTrack', 'atRisk', 'offTrack', 'noUpdate'] as Project['health'][]).map(health => ({ health, count: remote ? remote.counts?.['visible:health']?.[health] ?? 0 : initiatives.filter(item => item.health === health).length })).filter(item => item.count > 0)
  return <aside className="li-list-sidebar"><div className="li-list-sidebar-tabs" role="tablist"><button aria-selected={tab === 'owner'} onClick={() => setTab('owner')} role="tab" type="button">Owner</button><button aria-selected={tab === 'leadTeam'} onClick={() => setTab('leadTeam')} role="tab" type="button">Lead team</button><button aria-selected={tab === 'health'} onClick={() => setTab('health')} role="tab" type="button">Health</button></div><div className="li-list-sidebar-items">{tab === 'owner' ? ownerCounts.map(({ user, count }) => <button key={user.id} type="button"><Avatar id={user.id} name={user.displayName || user.name}/><span className="li-list-sidebar-label" data-i18n-ignore>{user.displayName || user.name}</span><small>{count}</small></button>) : tab === 'leadTeam' ? teamCounts.map(({ team, count }) => <button key={team.id} type="button"><span className="li-team-mark"><ViewGlyph color={team.color} icon={team.icon || 'Team'}/></span><span className="li-list-sidebar-label" data-i18n-ignore>{team.name}</span><small>{count}</small></button>) : healthCounts.map(({ health, count }) => <button key={health} type="button"><i className={`li-update-health is-${health}`}/><span className="li-list-sidebar-label">{healthLabel(health)}</span><small>{count}</small></button>)}</div></aside>
}

function InitiativesBulkBar({ initiatives, users, labels, onClear, onDelete, onUpdate }: { initiatives: Initiative[]; users: User[]; labels: IssueLabel[]; onClear: () => void; onDelete: () => Promise<void>; onUpdate: (input: InitiativeMutationInput) => Promise<unknown> }) {
  const allHaveLabel = (id: string) => initiatives.every(item => item.labelIds.includes(id))
  return <div aria-label={`${initiatives.length} selected initiatives`} className="li-bulk" role="toolbar"><span><strong>{initiatives.length}</strong> selected</span><DropdownMenu.Root><DropdownMenu.Trigger asChild><button type="button">⌘&nbsp; Actions</button></DropdownMenu.Trigger><DropdownMenu.Portal><DropdownMenu.Content data-flow-motion="floating" align="center" className="li-menu li-bulk-menu" sideOffset={7}>
    <DropdownMenu.Sub><DropdownMenu.SubTrigger>Status<ChevronRight className="li-menu-end" size={12}/></DropdownMenu.SubTrigger><DropdownMenu.Portal><DropdownMenu.SubContent data-flow-motion="floating" className="li-menu">{(['proposed', 'planned', 'active', 'completed', 'canceled'] as InitiativeStatus[]).map(status => <DropdownMenu.Item key={status} onSelect={() => void onUpdate({ status })}><InitiativeStatusIcon status={status}/>{titleCase(status)}</DropdownMenu.Item>)}</DropdownMenu.SubContent></DropdownMenu.Portal></DropdownMenu.Sub>
    <DropdownMenu.Sub><DropdownMenu.SubTrigger>Priority<ChevronRight className="li-menu-end" size={12}/></DropdownMenu.SubTrigger><DropdownMenu.Portal><DropdownMenu.SubContent data-flow-motion="floating" className="li-menu">{[0, 1, 2, 3, 4].map(priority => <DropdownMenu.Item key={priority} onSelect={() => void onUpdate({ priority })}><PriorityIcon priority={priority} size={14}/>{['No priority', 'Urgent', 'High', 'Medium', 'Low'][priority]}</DropdownMenu.Item>)}</DropdownMenu.SubContent></DropdownMenu.Portal></DropdownMenu.Sub>
    <DropdownMenu.Sub><DropdownMenu.SubTrigger>Owner<ChevronRight className="li-menu-end" size={12}/></DropdownMenu.SubTrigger><DropdownMenu.Portal><DropdownMenu.SubContent data-flow-motion="floating" className="li-menu"><PeopleMenuItems users={users} emptyLabel="No owner" onSelect={ownerId => void onUpdate({ ownerId })}/></DropdownMenu.SubContent></DropdownMenu.Portal></DropdownMenu.Sub>
    <DropdownMenu.Sub><DropdownMenu.SubTrigger>Labels<ChevronRight className="li-menu-end" size={12}/></DropdownMenu.SubTrigger><DropdownMenu.Portal><DropdownMenu.SubContent data-flow-motion="floating" className="li-menu">{labels.map(label => <DropdownMenu.Item key={label.id} onSelect={() => void onUpdate({ labelIds: allHaveLabel(label.id) ? initiatives.flatMap(item => item.labelIds).filter((id, index, ids) => id !== label.id && ids.indexOf(id) === index) : [...new Set(initiatives.flatMap(item => item.labelIds).concat(label.id))] })}><i className="li-filter-color" style={{ background: label.color }}/><span data-i18n-ignore>{label.name}</span>{allHaveLabel(label.id) && <Check className="li-menu-end" size={12}/>}</DropdownMenu.Item>)}</DropdownMenu.SubContent></DropdownMenu.Portal></DropdownMenu.Sub>
    <DropdownMenu.Separator/><DropdownMenu.Item className="danger" onSelect={() => void onDelete()}><Trash2 size={14}/>Delete</DropdownMenu.Item>
  </DropdownMenu.Content></DropdownMenu.Portal></DropdownMenu.Root><button aria-label="Ask Flow" aria-disabled="true" disabled title="Flow AI is not configured for this workspace" type="button"><AgentCursorGlyph size={14}/></button><button aria-label="Clear selected" onClick={onClear} type="button"><X size={14}/></button></div>
}

const EMPTY_UPDATES: InitiativeUpdate[] = []

const InitiativeListRow = memo(function InitiativeListRow({ initiative, select, toggleChildren, createChild, showUpdates, onCreateReminder, onUpdate, ...row }:
  Omit<Parameters<typeof InitiativeRow>[0], `on${string}`> & Pick<Props, 'onOpen' | 'onDelete' | 'onUpdate' | 'onCreateLabel' | 'onCreateReminder'> & {
    select: (id: string) => void
    toggleChildren: (id: string) => void
    createChild: (id: string) => void
    showUpdates: (item: Initiative, compose: boolean) => void
  }) {
  const { id } = initiative
  return <InitiativeRow {...row} phoneCompact initiative={initiative} onToggleChildren={() => toggleChildren(id)} onSelect={() => select(id)}
    onCreateReminder={remindAt => onCreateReminder(id, remindAt)} onCreateSubInitiative={() => createChild(id)}
    onNewUpdate={() => showUpdates(initiative, true)} onOpenUpdates={() => showUpdates(initiative, false)}
    onUpdate={input => onUpdate(id, input)} onUpdateInitiative={onUpdate}/>
})

function InitiativeRowContent({ phone, children }: { phone: boolean; children: React.ReactNode }) {
  return phone ? <div className="li-row-content">{children}</div> : <>{children}</>
}

/** One the reference app initiative list row; also used for the Sub-initiatives list on an initiative's overview. */
export function InitiativeRow({ phoneCompact = false, contextOnly, depth, childCount, collapsed, onToggleChildren, projectIds, initiative, initiatives, canParent, initiativeUpdates, projects, projectUpdates, properties, columns, grid, href, selected, users, teams, labels, labelGroups, onCreateLabel, onCreateReminder, onCreateSubInitiative, onDelete, onNewUpdate, onOpen, onOpenUpdates, onSelect, onUpdate, onUpdateInitiative }: {
  contextOnly: boolean; depth: number; childCount: number; collapsed: boolean; onToggleChildren: () => void; projectIds: Set<string>
  phoneCompact?: boolean
  initiatives: Initiative[]; canParent: (child: string, parent: string) => boolean; onCreateSubInitiative: () => void; onNewUpdate: () => void; onUpdateInitiative: (id: string, input: InitiativeMutationInput) => Promise<unknown>
  initiative: Initiative; initiativeUpdates: InitiativeUpdate[]; projects: Project[]; projectUpdates: Record<string, ProjectUpdate[]>; properties: Set<Property>; columns: Property[]; grid: string; href: string; selected: boolean; users: User[]; teams: Team[]; labels: IssueLabel[]; labelGroups?: LabelGroup[]
  onCreateLabel: (name: string, groupId?: string) => Promise<IssueLabel>; onCreateReminder: (remindAt: string) => Promise<unknown>; onDelete: (id: string) => Promise<void>; onOpen: (initiative: Initiative, tab?: InitiativeRouteTab) => void; onOpenUpdates: () => void; onSelect?: () => void; onUpdate: (input: InitiativeMutationInput) => void | Promise<unknown>
}) {
  const remote = useContext(InitiativeWindowContext)
  const aggregate = remote?.aggregates?.[initiative.id]
  contextOnly = remote ? remote.entries?.find(entry => entry.id === initiative.id)?.contextOnly === true : contextOnly
  const linked = projects.filter(project => projectIds.has(project.id))
  const totalProjects = aggregate?.projects ?? linked.length
  const phoneLayout = usePhoneLayout()
  const phone = phoneCompact && phoneLayout
  const { t } = useI18n()
  const completed = aggregate?.completed ?? linked.filter(project => project.status.type === 'completed').length
  const projectHasUpdates = useProjectHasUpdates()
  const needingUpdate = aggregate?.needingUpdate ?? linked.filter(project => !['completed', 'canceled'].includes(project.status.type) && !projectHasUpdates(project, projectUpdates)).length
  const selectedLabels = labels.filter(label => initiative.labelIds.includes(label.id))
  return <InitiativeRowMenu onSelect={phone ? onSelect : undefined} selected={selected} canParent={canParent} href={href} initiative={initiative} initiatives={initiatives} labels={labels} teams={teams} users={users} onCreateLabel={onCreateLabel} onCreateReminder={onCreateReminder} onCreateSubInitiative={onCreateSubInitiative} onDelete={() => void onDelete(initiative.id)} onEdit={() => onOpen(initiative)} onNewComment={() => onOpen(initiative, 'activity')} onNewUpdate={onNewUpdate} onUpdate={onUpdate} onUpdateInitiative={onUpdateInitiative}><a aria-selected={selected} className={`li-row${contextOnly ? " is-context-only" : ""}`} data-flow-menu-row="" data-selected={selected} href={href} onClick={event => { if (event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return; event.preventDefault(); onOpen(initiative) }} onKeyDown={event => { if (event.target !== event.currentTarget) return; if (event.key === ' ') { event.preventDefault(); onSelect?.() } }} style={{ gridTemplateColumns: grid }}><InitiativeRowContent phone={phone}>
    {!phone && <button aria-label="Select initiative" className="li-select" onClick={event => { event.preventDefault(); event.stopPropagation(); onSelect?.() }} style={{ gridColumn: 2 }} type="button"><span>{selected && <Check size={11}/>}</span></button>}
    <div className="li-name" style={{ gridColumn: 3, paddingInlineStart: Math.min(depth, 8) * 18 }}><button className="li-hierarchy-toggle" aria-label={collapsed ? "Expand sub-initiatives" : "Collapse sub-initiatives"} aria-expanded={childCount ? !collapsed : undefined} style={{ visibility: childCount ? "visible" : "hidden" }} onClick={event => { event.preventDefault(); event.stopPropagation(); onToggleChildren(); }} type="button">{collapsed ? <ChevronRight size={12}/> : <ChevronDown size={12}/>}</button><span className="li-row-icon" onClick={event => { event.preventDefault(); event.stopPropagation() }}><ViewIconPicker color={initiative.color} icon={initiative.icon || 'Initiative'} onChange={onUpdate} triggerClassName="li-initiative-icon"/></span><span className="li-name-copy"><strong data-i18n-ignore>{initiative.name}</strong>{properties.has('description') && <small data-i18n-ignore>{initiative.summary}</small>}</span></div>
    {columns.map((property, index) => <div className={`li-cell li-cell--${property}`} key={property} onClick={event => { event.preventDefault(); event.stopPropagation() }} style={{ gridColumn: index + 4 }}>{renderCell(property)}</div>)}
    {!phone && <button aria-label="Initiative actions" className="li-row-more" onClick={event => { event.preventDefault(); event.stopPropagation(); event.currentTarget.closest('.li-row')?.dispatchEvent(new MouseEvent('contextmenu', { bubbles: true, cancelable: true, clientX: event.clientX, clientY: event.clientY })) }} type="button"><MoreHorizontal size={14}/></button>}
    </InitiativeRowContent>
  </a></InitiativeRowMenu>

  function renderCell(property: Property) {
    if (property === 'priority') return <InitiativeProperties compact only="priority" initiative={initiative} teams={teams} users={users} onUpdate={onUpdate}/>
    if (property === 'owner') return <InitiativeProperties compact only="owner" initiative={initiative} teams={teams} users={users} onUpdate={onUpdate}/>
    if (property === 'leadTeam') return <InitiativeProperties compact only="leadTeam" initiative={initiative} teams={teams} users={users} onUpdate={onUpdate}/>
    if (property === 'target') return <InitiativeProperties compact only="target" initiative={initiative} teams={teams} users={users} onUpdate={onUpdate}/>
    if (property === 'status') return <InitiativeProperties compact only="status" initiative={initiative} teams={teams} users={users} onUpdate={onUpdate}/>
    if (property === 'projects') return <button aria-label={t('{completed} of {total} projects completed. Click to view projects.').replace('{completed}', () => String(completed)).replace('{total}', () => String(totalProjects))} className="li-project-count" onClick={() => onOpen(initiative, 'projects')} type="button"><span className="li-project-count__ring" aria-hidden="true"><ProjectStatusGlyph name="" progress={totalProjects ? completed / totalProjects : 0} type="started"/></span><span className="li-project-count__value"><span>{completed} /</span> {totalProjects}</span></button>
    if (property === 'health') { const hasUpdates = aggregate?.hasUpdates ?? (initiativeUpdates.length > 0 || initiative.health !== 'noUpdate'); return <button aria-label={hasUpdates ? healthLabel(initiative.health) : 'There are no updates for this initiative'} className={`li-health is-${initiative.health}`} onClick={onOpenUpdates} type="button"><i/><HealthGlyph health={initiative.health} className="li-phone-health"/><span>{hasUpdates ? healthLabel(initiative.health) : 'No updates'}</span></button> }
    if (property === 'activeProjects') return <button aria-label={`${needingUpdate} project${needingUpdate === 1 ? '' : 's'} need an update. Click to open updates.`} className="li-active-projects" onClick={onOpenUpdates} type="button"><i/>{needingUpdate}</button>
    if (property === 'labels') return <InitiativeLabelsPicker compact initiative={initiative} labels={labels} labelGroups={labelGroups} onCreateLabel={onCreateLabel} onUpdate={onUpdate}/>
    if (property === 'created' || property === 'updated') return <time>{new Date(property === 'created' ? initiative.createdAt : initiative.updatedAt).toLocaleDateString('en', { month: 'short', day: 'numeric' })}</time>
    if (property === 'completed') return <span>{initiative.status === 'completed' ? new Date(initiative.updatedAt).toLocaleDateString('en', { month: 'short', day: 'numeric' }) : '–'}</span>
    if (property === 'teams') { const names = teams.filter(team => initiative.contributingTeamIds.includes(team.id)).map(team => team.name); return <span className="li-muted" data-i18n-ignore>{names.join(', ') || '—'}</span> }
    if (property === 'description') return null
    return selectedLabels.length ? <span className="li-label-summary"><i style={{ background: selectedLabels[0].color }}/>{selectedLabels.length === 1 ? selectedLabels[0].name : `${selectedLabels.length} labels`}</span> : <span/>
  }
}

export function InitiativeCreateRow({ initialLeadTeamId, labels, users, teams, viewer, view, onCancel, onCreate, onCreateLabel }: { initialLeadTeamId?: string; labels: IssueLabel[]; users: User[]; teams: Team[]; viewer: User; view: InitiativesRouteView; onCancel: () => void; onCreate: (input: InitiativeMutationInput & { name: string }) => Promise<void>; onCreateLabel: (name: string) => Promise<IssueLabel> }) {
  const initialStatus: InitiativeStatus = view === 'planned' ? 'planned' : 'active'
  const [draft, setDraft] = useState<Initiative>({ id: 'draft', leadTeamId: initialLeadTeamId, name: '', slugId: '', summary: '', description: '', icon: 'Initiative', color: '#d6a526', status: initialStatus, priority: 0, priorityLabel: 'No priority', health: 'noUpdate', creator: viewer, contributingTeamIds: [], labelIds: [], projectIds: [], resources: [], comments: [], favorite: false, subscribed: false, notificationRules: { descriptionChanges: true, newUpdate: true, allProjectUpdates: false }, updateSchedule: { cadence: 'none', weekday: 1, timeRange: '09:00-12:00' }, descriptionHistory: [], createdAt: '', updatedAt: '' })
  const [saving, setSaving] = useState(false)
  const update = (input: InitiativeMutationInput) => setDraft(current => ({ ...current, ...input, targetDateResolution: input.targetDateResolution === '' ? undefined : input.targetDateResolution ?? current.targetDateResolution, owner: input.ownerId !== undefined ? users.find(user => user.id === input.ownerId) : current.owner, priorityLabel: input.priority !== undefined ? ['No priority', 'Urgent', 'High', 'Medium', 'Low'][input.priority] : current.priorityLabel }))
  const submit = async () => {
    if (!draft.name.trim() || saving) return
    setSaving(true)
    try { await onCreate({ name: draft.name.trim(), summary: draft.summary, icon: draft.icon, color: draft.color, status: draft.status, priority: draft.priority, ownerId: draft.owner?.id, leadTeamId: draft.leadTeamId, targetDate: draft.targetDate, targetDateResolution: draft.targetDateResolution, labelIds: draft.labelIds }) } finally { setSaving(false) }
  }
  return <section className="li-create-row" onKeyDown={event => { if (event.key === 'Escape' && !event.defaultPrevented && (event.target as HTMLElement).closest('.li-create-row') === event.currentTarget) onCancel(); if ((event.metaKey || event.ctrlKey) && event.key === 'Enter') void submit() }}>
    <ViewIconPicker color={draft.color} icon={draft.icon} onChange={update} triggerClassName="li-initiative-icon is-create"/>
    <div className="li-create-fields"><input autoFocus aria-label="Initiative name" placeholder="New initiative" value={draft.name} onChange={event => update({ name: event.target.value })}/><input aria-label="Initiative summary" placeholder="Add a short summary…" value={draft.summary} onChange={event => update({ summary: event.target.value })}/><div className="li-create-properties create-pill-row"><InitiativeProperties pill initiative={draft} only="status" teams={teams} users={users} onUpdate={update}/><InitiativeProperties pill initiative={draft} only="priority" teams={teams} users={users} onUpdate={update}/><InitiativeProperties pill initiative={draft} only="owner" teams={teams} users={users} onUpdate={update}/><InitiativeProperties pill initiative={draft} only="leadTeam" teams={teams} users={users} onUpdate={update}/><InitiativeProperties pill initiative={draft} only="target" teams={teams} users={users} onUpdate={update}/><InitiativeLabelsPill initiative={draft} labels={labels} onCreateLabel={onCreateLabel} onUpdate={update}/></div></div>
    <footer><button onClick={onCancel} type="button">Cancel</button><button disabled={!draft.name.trim() || saving} onClick={() => void submit()} type="button">{saving ? 'Creating…' : 'Create'}</button></footer>
  </section>
}

function InitiativesEmpty({ filtered, onCreate, view }: { filtered: boolean; onCreate: () => void; view: InitiativesRouteView }) {
  if (filtered) return <div className="li-empty li-empty--filtered"><strong>No initiatives match these filters</strong><p>Try removing or changing a filter.</p></div>
  if (view === 'planned') return <div className="li-empty li-empty--planned"><InitiativesEmptyStateIcon /><strong>Upcoming initiatives</strong><p>Initiatives are larger, strategic product efforts that set the direction of your company. They are comprised of all projects that align with the goals of the initiative and allow you to monitor their progress at scale.</p><p>Once you create an upcoming initiative that hasn’t started yet, it will show up here.</p><div><button onClick={onCreate} type="button" aria-keyshortcuts="N I">Create new initiative<span className="li-empty-shortcut" aria-hidden="true"><kbd>N</kbd><span>then</span><kbd>I</kbd></span></button><a href="https://flow.app/docs/initiatives" rel="noreferrer" target="_blank">Documentation</a></div></div>
  // The reference app shows the same "Initiatives" introduction on the Active and All tabs.
  return <div className="li-empty li-empty--planned"><InitiativesEmptyStateIcon /><strong>Initiatives</strong><p>Initiatives are larger, strategic product efforts that set the direction of your company. They are comprised of all projects that align with the goals of the initiative and allow you to monitor their progress at scale.</p><div><button onClick={onCreate} type="button" aria-keyshortcuts="N I">Create new initiative<span className="li-empty-shortcut" aria-hidden="true"><kbd>N</kbd><span>then</span><kbd>I</kbd></span></button><a href="https://flow.app/docs/initiatives" rel="noreferrer" target="_blank">Documentation</a></div></div>
}

function ColumnHeader({ gridColumn, property, onSort }: { gridColumn: number; property: Property; onSort: (sort: Sort) => void }) {
  const label = ({ owner: 'Owner', status: 'Status', priority: 'Priority', leadTeam: 'Lead team', teams: 'Contributing teams', health: 'Health', projects: 'Projects', activeProjects: 'Active Projects', target: 'Target', created: 'Created', updated: 'Updated', completed: 'Completed', labels: 'Labels', description: 'Description' } as const)[property]
  const sortable: Partial<Record<Property, Sort>> = { status: 'status', priority: 'priority', target: 'target', health: 'health', created: 'created', updated: 'updated' }
  return sortable[property] ? <button aria-label={`Order by ${label}`} onClick={() => onSort(sortable[property]!)} style={{ gridColumn }} type="button">{label}<InitiativeSortIcon/></button> : <span style={{ gridColumn }}>{label}</span>
}

function InitiativeSortIcon() { return <svg aria-hidden="true" className="li-column-sort-icon" viewBox="0 0 16 16"><path d="M11.536 10.275c.266-.272.289-.707.04-1.005-.249-.299-.68-.355-.995-.142l-.062.046L8 11.274 5.48 9.174l-.061-.046c-.315-.213-.747-.157-.995.142-.249.298-.226.733.04 1.005l.056.051 3 2.5a.75.75 0 0 0 .96 0l3-2.5.056-.051Z"/><path d="M8.75 12.25a.75.75 0 0 1-1.5 0v-8.5a.75.75 0 0 1 1.5 0v8.5Z"/></svg> }

function InitiativeDisplayMenu({ hideTeamToggle, showNested, showParents, onShowNested, onShowParents, dirty, grouping, properties, showTeamInitiatives, sort, onGrouping, onProperty, onReset, onSetDefault, onShowTeamInitiatives, onSort }: { hideTeamToggle: boolean; showNested: boolean; showParents: boolean; onShowNested: (value: boolean) => void; onShowParents: (value: boolean) => void; dirty: boolean; grouping: Grouping; properties: Set<Property>; showTeamInitiatives: boolean; sort: Sort; onGrouping: (grouping: Grouping) => void; onProperty: (property: Property) => void; onReset: () => void; onSetDefault: () => Promise<void>; onShowTeamInitiatives: (show: boolean) => void; onSort: (sort: Sort) => void }) {
  const [saving, setSaving] = useState(false)
  return <DropdownMenu.Root><DropdownMenu.Trigger asChild><button aria-label="Display options" className="li-icon-button ui-pill" type="button"><DisplayIcon/></button></DropdownMenu.Trigger><DropdownMenu.Portal><DropdownMenu.Content data-flow-motion="floating" align="end" className={`li-menu li-display-menu${dirty ? ' has-footer' : ''}`} sideOffset={4}>
    <div className="li-display-row"><span>Grouping</span><DropdownMenu.Sub><DropdownMenu.SubTrigger>{groupingLabel(grouping)} <ChevronRight size={12}/></DropdownMenu.SubTrigger><DropdownMenu.Portal><DropdownMenu.SubContent data-flow-motion="floating" className="li-menu">{(['none','contributingTeam','leadTeam','owner','health','status','priority','label'] as Grouping[]).map(item => <DropdownMenu.Item key={item} onSelect={() => onGrouping(item)}>{groupingLabel(item)}{grouping === item && <Check className="li-menu-end" size={13}/>}</DropdownMenu.Item>)}</DropdownMenu.SubContent></DropdownMenu.Portal></DropdownMenu.Sub></div>
    <div className="li-display-row"><span>Ordering</span><DropdownMenu.Sub><DropdownMenu.SubTrigger>{titleCase(sort)} <ChevronRight size={12}/></DropdownMenu.SubTrigger><DropdownMenu.Portal><DropdownMenu.SubContent data-flow-motion="floating" className="li-menu">{(['manual', 'name', 'priority', 'target', 'health', 'created', 'updated'] as Sort[]).map(item => <DropdownMenu.Item key={item} onSelect={() => onSort(item)}>{titleCase(item)}{sort === item && <Check className="li-menu-end" size={13}/>}</DropdownMenu.Item>)}</DropdownMenu.SubContent></DropdownMenu.Portal></DropdownMenu.Sub></div>
    <DropdownMenu.Separator/>{[{label:"Show nested initiatives",value:showNested,change:onShowNested},{label:"Show parent initiatives",value:showParents,change:onShowParents}].map(option=><DropdownMenu.CheckboxItem key={option.label} checked={option.value} className="li-display-team-toggle" onCheckedChange={value=>option.change(value===true)}><span>{option.label}</span><span aria-hidden="true" className="li-display-switch" data-checked={option.value}><i/></span></DropdownMenu.CheckboxItem>)}{!hideTeamToggle && <DropdownMenu.CheckboxItem checked={showTeamInitiatives} className="li-display-team-toggle" onCheckedChange={value => onShowTeamInitiatives(value === true)}><span>Show team initiatives</span><span aria-hidden="true" className="li-display-switch" data-checked={showTeamInitiatives}><i/></span></DropdownMenu.CheckboxItem>}<DropdownMenu.Separator/><DropdownMenu.Label className="li-display-properties-label">Display properties</DropdownMenu.Label><div className="li-display-properties">{PROPERTY_ORDER.map(property => <button aria-pressed={properties.has(property)} className={properties.has(property) ? 'is-active' : ''} key={property} onClick={event => { event.preventDefault(); onProperty(property) }} type="button">{columnLabel(property)}</button>)}</div>{dirty && <footer className="li-display-footer"><button onClick={event => { event.preventDefault(); onReset() }} type="button">Reset</button><button disabled={saving} onClick={event => { event.preventDefault(); setSaving(true); void onSetDefault().finally(() => setSaving(false)) }} type="button">Set default for everyone</button></footer>}
  </DropdownMenu.Content></DropdownMenu.Portal></DropdownMenu.Root>
}

export function InitiativeFilterMenu({ filters, initiatives, users, teams, labels, onChange, onCreateLabel, onAdvanced }: { filters: FilterState; initiatives: Initiative[]; users: User[]; teams: Team[]; labels: IssueLabel[]; onChange: (filters: FilterState) => void; onCreateLabel?: (name: string) => Promise<IssueLabel>; onAdvanced: () => void }) {
  const { t } = useI18n()
  const [query, setQuery] = useState('')
  const entries = [
    { id: 'status', label: 'Status' }, { id: 'priority', label: 'Priority' }, { id: 'ownerId', label: 'Owner' }, { id: 'creatorId', label: 'Creator' },
    { id: 'leadTeamId', label: 'Lead team' }, { id: 'teamId', label: 'Contributing teams' }, { id: 'labelId', label: 'Labels' }, { id: 'health', label: 'Health' }, { id: 'date', label: 'Dates' },
  ].filter(item => matchesSearch(query, [item.label], t))
  return <DropdownMenu.Root onOpenChange={open => { if (!open) setQuery('') }}><DropdownMenu.Trigger asChild><button aria-label="Add filter" className="li-icon-button ui-pill" type="button"><Filter size={14}/>{Object.keys(filters).length > 0 && <i/>}</button></DropdownMenu.Trigger><DropdownMenu.Portal><DropdownMenu.Content data-flow-motion="floating" align="end" className="li-menu li-filter-menu" sideOffset={4} collisionPadding={8}>
    <div className="li-menu-search"><input aria-label="Add Filter…" autoFocus placeholder="Add Filter…" value={query} onChange={event => setQuery(event.target.value)}/><kbd>F</kbd></div>
    {!query && <><DropdownMenu.Item disabled title="Requires the Flow AI integration"><FlowGlyph name="aiFilter" size={16} aria-hidden/><span>AI filter</span></DropdownMenu.Item><DropdownMenu.Separator/><DropdownMenu.Item onSelect={onAdvanced}><ListFilter size={14} aria-hidden/><span>Advanced filter</span></DropdownMenu.Item><DropdownMenu.Separator/></>}
    {entries.map(entry => <DropdownMenu.Sub key={entry.id}><DropdownMenu.SubTrigger><FilterGlyph label={entry.label} fallback={<InitiativeFilterIcon field={entry.id}/>}/><span>{entry.label}</span><span className="li-menu-end li-filter-chevron" aria-hidden="true">▶</span></DropdownMenu.SubTrigger><DropdownMenu.Portal><DropdownMenu.SubContent data-flow-motion="floating" className={`li-menu li-filter-values is-${entry.id}`} sideOffset={5} collisionPadding={8}><InitiativeFilterValues entry={entry} filters={filters} initiatives={initiatives} labels={labels} onChange={onChange} onCreateLabel={onCreateLabel} teams={teams} users={users}/></DropdownMenu.SubContent></DropdownMenu.Portal></DropdownMenu.Sub>)}
  </DropdownMenu.Content></DropdownMenu.Portal></DropdownMenu.Root>
}

function InitiativeFilterIcon({ field }: { field: string }) {
  const props = { size: 14, 'aria-hidden': true as const }
  switch (field) {
    case 'status': return <CircleDot {...props}/>
    case 'priority': return <BarChart3 {...props}/>
    case 'ownerId':
    case 'creatorId': return <UserRound {...props}/>
    case 'leadTeamId':
    case 'teamId': return <Users {...props}/>
    case 'labelId': return <Tags {...props}/>
    case 'health': return <HeartPulse {...props}/>
    case 'date': return <CalendarDays {...props}/>
    default: return null
  }
}

function InitiativeFilterValues({ entry, filters, initiatives, labels, onChange, onCreateLabel, teams, users }: { entry: { id: string; label: string }; filters: FilterState; initiatives: Initiative[]; labels: IssueLabel[]; onChange: (filters: FilterState) => void; onCreateLabel?: (name: string) => Promise<IssueLabel>; teams: Team[]; users: User[] }) {
  const remote = useContext(InitiativeWindowContext)
  const options = useMemo(() => filterOptions(entry.id, initiatives, users, teams, labels).map(option => ({ ...option, id: String(option.value), entity: ['ownerId','creatorId','leadTeamId','teamId','labelId'].includes(entry.id) })), [entry.id, initiatives, users, teams, labels])
  const counts = useMemo(() => remote ? new Map(Object.entries(remote.counts?.[entry.id] ?? {})) : entry.id === 'date' ? new Map(options.map(option => [option.id, initiatives.filter(item => matchesDateFilter(item, option.value as NonNullable<FilterState['date']>)).length])) : countInitiativeFilterValues(initiatives, entry.id), [entry.id, initiatives, options, remote])
  return <SearchableMenuItems options={options} onSelect={option => onChange({ ...filters, [entry.id]: option.value })} onCreate={entry.id === 'labelId' && onCreateLabel ? async name => { const label = await onCreateLabel(name); onChange({ ...filters, labelId: label.id }) } : undefined} renderOption={option => <><span className="li-filter-checkbox">{filters[entry.id as keyof FilterState] === option.value && <Check size={10}/>}</span>{option.icon}<span data-menu-label data-i18n-ignore={option.entity || undefined}>{option.label}</span>{Boolean(counts.get(option.id)) && <small className="li-menu-end">{counts.get(option.id)} initiative{counts.get(option.id) === 1 ? '' : 's'}</small>}</>}/>
}

const ADVANCED_FILTER_FIELDS = [
  { id: 'status', label: 'Status' }, { id: 'priority', label: 'Priority' }, { id: 'ownerId', label: 'Owner' }, { id: 'creatorId', label: 'Creator' },
  { id: 'leadTeamId', label: 'Lead team' }, { id: 'teamId', label: 'Contributing teams' }, { id: 'labelId', label: 'Labels' }, { id: 'health', label: 'Health' }, { id: 'date', label: 'Dates' },
] as const

type AdvancedFilterProps = {
  filters: FilterState
  initiatives: Initiative[]
  users: User[]
  teams: Team[]
  labels: IssueLabel[]
  mode: 'all'|'any'
  onChange: (value: FilterState) => void
  onCreateLabel?: (name: string) => Promise<IssueLabel>
  onMode: (value: 'all'|'any') => void
}

function AdvancedFilterBar(props: AdvancedFilterProps & { open: boolean; onOpenChange: (open: boolean) => void; onRemove: () => void }) {
  const { filters, open, onChange, onOpenChange, onRemove } = props
  const { t } = useI18n()
  return <div className="li-filter-chips li-advanced-filter-bar">
    <Popover.Root onOpenChange={onOpenChange} open={open}>
      <div className="li-advanced-filter-chip"><Popover.Trigger asChild><button aria-label={t('Open advanced filter')} type="button">Advanced filter</button></Popover.Trigger><button aria-label={t('Remove advanced filter')} onClick={onRemove} type="button"><X size={12}/></button></div>
      <Popover.Portal><Popover.Content data-flow-motion="floating" align="start" className="li-advanced-filter-popover" collisionPadding={8} side="bottom" sideOffset={4} onOpenAutoFocus={event => event.preventDefault()}>
        <AdvancedFilterBuilder {...props}/>
      </Popover.Content></Popover.Portal>
    </Popover.Root>
    <button aria-label={t('Add another filter')} className="li-advanced-filter-add" onClick={() => onOpenChange(true)} type="button"><Plus size={13}/></button>
    <button className="li-advanced-filter-clear" disabled={!Object.keys(filters).length} onClick={() => onChange({})} type="button">Clear</button>
  </div>
}

function AdvancedFilterBuilder(props: AdvancedFilterProps) {
  const { filters, mode, onChange, onMode } = props
  const { t } = useI18n()
  const entries = Object.entries(filters) as [keyof FilterState, NonNullable<FilterState[keyof FilterState]>][]
  const remove = (field: keyof FilterState) => { const updated = { ...filters }; delete updated[field]; onChange(updated) }
  const replaceField = (previous: keyof FilterState, next: keyof FilterState) => {
    const option = filterOptions(next, props.initiatives, props.users, props.teams, props.labels)[0]
    if (!option) return
    const updated = { ...filters }; delete updated[previous]; Object.assign(updated, { [next]: option.value }); onChange(updated)
  }
  return <>
    <div className="li-advanced-filter-group">
      <div className="li-advanced-filter-group-content">{entries.length ? entries.map(([field, value]) => <AdvancedFilterRule field={field} key={field} value={value} {...props} onRemove={() => remove(field)} onReplaceField={next => replaceField(field, next)}/>) : <AdvancedFilterPicker {...props}/>}</div>
      <button aria-label={t('Delete group')} onClick={() => onChange({})} type="button"><X size={13}/></button>
    </div>
    <div className="li-advanced-filter-footer"><button aria-label={t(`Toggle filter operator, currently ${mode === 'all' ? 'and' : 'or'}`)} onClick={() => onMode(mode === 'all' ? 'any' : 'all')} type="button">{mode === 'all' ? 'and' : 'or'}</button><AdvancedFilterPicker {...props}/></div>
  </>
}

function AdvancedFilterRule({ field, value, onRemove, onReplaceField, ...props }: AdvancedFilterProps & { field: keyof FilterState; value: NonNullable<FilterState[keyof FilterState]>; onRemove: () => void; onReplaceField: (field: keyof FilterState) => void }) {
  const fieldLabel = ADVANCED_FILTER_FIELDS.find(item => item.id === field)?.label ?? titleCase(field)
  const { t } = useI18n()
  const options = filterOptions(field, props.initiatives, props.users, props.teams, props.labels)
  const valueOption = options.find(option => String(option.value) === String(value))
  return <div className="li-advanced-filter-rule">
    <DropdownMenu.Root><DropdownMenu.Trigger asChild><button type="button">{fieldLabel}</button></DropdownMenu.Trigger><DropdownMenu.Portal><DropdownMenu.Content data-flow-motion="floating" className="li-menu li-advanced-filter-menu" sideOffset={4}>{ADVANCED_FILTER_FIELDS.map(item => <DropdownMenu.Item disabled={item.id !== field && props.filters[item.id] !== undefined} key={item.id} onSelect={() => onReplaceField(item.id)}>{item.label}{item.id === field && <Check className="li-menu-end" size={12}/>}</DropdownMenu.Item>)}</DropdownMenu.Content></DropdownMenu.Portal></DropdownMenu.Root>
    <span>is</span>
    <DropdownMenu.Root><DropdownMenu.Trigger asChild><button data-i18n-ignore={['ownerId','creatorId','leadTeamId','teamId','labelId'].includes(field) ? '' : undefined} type="button">{valueOption?.label ?? String(value)}</button></DropdownMenu.Trigger><DropdownMenu.Portal><DropdownMenu.Content data-flow-motion="floating" className={`li-menu li-filter-values is-${field}`} sideOffset={4} collisionPadding={8}><InitiativeFilterValues entry={{id:field,label:fieldLabel}} filters={props.filters} initiatives={props.initiatives} labels={props.labels} onChange={props.onChange} onCreateLabel={props.onCreateLabel} teams={props.teams} users={props.users}/></DropdownMenu.Content></DropdownMenu.Portal></DropdownMenu.Root>
    <button aria-label={`${t('Remove filter')}: ${t(fieldLabel)}`} onClick={onRemove} type="button"><X size={12}/></button>
  </div>
}

function AdvancedFilterPicker(props: AdvancedFilterProps) {
  const { t } = useI18n()
  return <DropdownMenu.Root><DropdownMenu.Trigger asChild><button aria-label={t('Filter')} className="li-advanced-filter-picker" disabled={Object.keys(props.filters).length >= ADVANCED_FILTER_FIELDS.length} type="button"><Plus size={12}/>Filter</button></DropdownMenu.Trigger><DropdownMenu.Portal><DropdownMenu.Content data-flow-motion="floating" className="li-menu li-advanced-filter-menu" sideOffset={4}>{ADVANCED_FILTER_FIELDS.map(field => <DropdownMenu.Sub key={field.id}><DropdownMenu.SubTrigger disabled={props.filters[field.id] !== undefined}>{field.label}<ChevronRight className="li-menu-end" size={12}/></DropdownMenu.SubTrigger><DropdownMenu.Portal><DropdownMenu.SubContent data-flow-motion="floating" className={`li-menu li-filter-values is-${field.id}`} sideOffset={4} collisionPadding={8}><InitiativeFilterValues entry={field} filters={props.filters} initiatives={props.initiatives} labels={props.labels} onChange={props.onChange} onCreateLabel={props.onCreateLabel} teams={props.teams} users={props.users}/></DropdownMenu.SubContent></DropdownMenu.Portal></DropdownMenu.Sub>)}</DropdownMenu.Content></DropdownMenu.Portal></DropdownMenu.Root>
}

function InitiativeUpdatesPanel({ composeOnOpen = false, initiative, updates: legacyUpdates, viewer, onClose, onCreateUpdate, onOpen, onUpdate }: { composeOnOpen?: boolean; initiative: Initiative; updates: InitiativeUpdate[]; viewer: User; onClose: () => void; onCreateUpdate: Props['onCreateUpdate']; onOpen: () => void; onUpdate: (input: InitiativeMutationInput) => Promise<Initiative> }) {
  const { t } = useI18n()
  const window = useInitiativeUpdateWindow(initiative.id, legacyUpdates)
  const updates = window.items
  const [composing, setComposing] = useState(composeOnOpen)
  const [body, setBody] = useState('')
  const [health, setHealth] = useState<Project['health']>(initiative.health === 'noUpdate' ? 'onTrack' : initiative.health)
  const [saving, setSaving] = useState(false)
  const submit = async () => { if (!body.trim() || saving) return; setSaving(true); try { await onCreateUpdate(initiative.id, { body: body.trim(), health }); refreshAfterConfirmedWrite(async () => window.reload()); setBody(''); setComposing(false) } finally { setSaving(false) } }
  return <div className="li-update-panel-backdrop" onMouseDown={event => { if (event.currentTarget === event.target) onClose() }}><aside className="li-update-panel" aria-label="Initiative updates">
    <header><button data-i18n-ignore onClick={onOpen} type="button"><ViewGlyph color={initiative.color} icon={initiative.icon || 'Initiative'}/>{initiative.name}</button><button aria-pressed={initiative.subscribed} onClick={() => void onUpdate({ subscribed: !initiative.subscribed })} type="button">{initiative.subscribed ? 'Subscribed' : 'Subscribe'}</button><button onClick={() => setComposing(true)} type="button">New update</button><button aria-label="Close initiative updates" onClick={onClose} type="button"><X size={15}/></button></header>
    {composing && <div className="li-update-panel-composer"><div><Avatar id={viewer.id} name={viewer.displayName || viewer.name}/><strong>{viewer.displayName || viewer.name}</strong><SelectControl label="Update health" value={health} onChange={value => setHealth(value as Project['health'])} options={[{value:'onTrack',label:'On track'},{value:'atRisk',label:'At risk'},{value:'offTrack',label:'Off track'}]}/></div><MentionTextField autoFocus ariaLabel="Initiative update" placeholder="Write an initiative update…" value={body} onChange={setBody} onSubmit={() => void submit()}/><footer><button onClick={() => setComposing(false)} type="button">Cancel</button><button disabled={!body.trim() || saving} onClick={() => void submit()} type="button">Post update</button></footer></div>}
    {window.loading ? <div role="status">{t('Loading…')}</div> : window.error ? <button type="button" onClick={() => { void window.reload() }}>{t('Retry')}</button> : !updates.length && !composing ? <div className="li-update-panel-empty"><span><Send size={22}/></span><strong>Initiative updates</strong><p>Write a short status report to keep everyone up-to-date on the progress and health of this initiative</p><button onClick={() => setComposing(true)} type="button">New initiative update <kbd>N</kbd><span>then</span><kbd>U</kbd></button><a href="https://flow.app/docs/initiative-and-project-updates" rel="noreferrer" target="_blank">Documentation</a></div> : <div className="li-update-panel-list">{updates.map(update => <article key={update.id}><header><Avatar id={update.user.id} name={update.user.displayName}/><strong data-i18n-ignore>{update.user.displayName}</strong><time>{new Date(update.createdAt).toLocaleDateString('en', { month: 'short', day: 'numeric' })}</time><span className={`li-update-health is-${update.health}`}/>{healthLabel(update.health)}</header><div className="li-rich-text" data-i18n-ignore><ActivityComment body={update.body} data={update.bodyData}/></div></article>)}</div>}
    {window.enabled && <ProjectWindowPager label="Initiative updates" page={window.page} loading={window.loading} onPage={index => { void window.onPage(index) }}/ >}
  </aside></div>
}

function filterOptions(id: string, initiatives: Initiative[], users: User[], teams: Team[], labels: IssueLabel[]) {
  if (id === 'status') return (['proposed', 'planned', 'active', 'completed', 'canceled'] as InitiativeStatus[]).map(value => ({ value, label: titleCase(value), icon: <InitiativeStatusIcon status={value}/> }))
  if (id === 'priority') return [0, 1, 2, 3, 4].map(value => ({ value, label: ['No priority', 'Urgent', 'High', 'Medium', 'Low'][value], icon: <PriorityIcon priority={value} size={14}/> }))
  if (id === 'ownerId') return [{ value: '', label: 'No owner', icon: <span className="li-owner-empty">+</span> }, ...users.map(user => ({ value: user.id, label: user.displayName, icon: <Avatar id={user.id} name={user.displayName}/> }))]
  if (id === 'creatorId') return users.map(user => ({ value: user.id, label: user.displayName, icon: <Avatar id={user.id} name={user.displayName}/> }))
  if (id === 'labelId') return labelsForResource(labels, 'initiative').map(label => ({ value: label.id, label: label.name, icon: <i className="li-filter-color" style={{ background: label.color }}/> }))
  if (id === 'health') return (['onTrack', 'atRisk', 'offTrack', 'noUpdate'] as Project['health'][]).map(value => ({ value, label: healthLabel(value), icon: <span className={`li-update-health is-${value}`}/> }))
  if (id === 'leadTeamId' || id === 'teamId') return teams.map(team => ({ value: team.id, label: team.name, icon: <span className="li-team-mark"><ViewGlyph color={team.color} icon={team.icon || 'Team'}/></span> }))
  if (id === 'date') return [{ value: 'created7', label: 'Created in last 7 days', icon: <Clock3 size={13}/> }, { value: 'updated7', label: 'Updated in last 7 days', icon: <Clock3 size={13}/> }, { value: 'targetMonth', label: 'Targeted this month', icon: <Clock3 size={13}/> }, { value: 'completed', label: 'Completed', icon: <Check size={13}/> }]
  return initiatives.map(item => ({ value: item.id, label: item.name, icon: <span/> }))
}

function columnLabel(property: Property) { return ({ description: 'Description', owner: 'Owner', status: 'Status', priority: 'Priority', leadTeam: 'Lead team', teams: 'Contributing teams', health: 'Health', projects: 'Projects', activeProjects: 'Active projects', target: 'Target date', created: 'Created', updated: 'Updated', completed: 'Completed', labels: 'Labels' } as const)[property] }
function filterLabel(key: string, value: unknown, users: User[], teams: Team[], labels: IssueLabel[]) { if (key === 'ownerId' || key === 'creatorId') return `${key === 'ownerId' ? 'Owner' : 'Creator'}: ${users.find(user => user.id === value)?.displayName ?? 'No owner'}`; if (key === 'leadTeamId' || key === 'teamId') return `${key === 'leadTeamId' ? 'Lead team' : 'Contributing teams'}: ${teams.find(team => team.id === value)?.name ?? value}`; if (key === 'labelId') return `Labels: ${labels.find(label => label.id === value)?.name ?? value}`; if (key === 'priority') return `Priority: ${['No priority', 'Urgent', 'High', 'Medium', 'Low'][Number(value)]}`; return `${titleCase(key)}: ${titleCase(String(value))}` }
function groupingLabel(grouping: Grouping) { return ({ none: 'No grouping', contributingTeam: 'Contributing team', leadTeam: 'Lead team', owner: 'Owner', health: 'Health', status: 'Status', priority: 'Priority', label: 'Label' })[grouping] }
function columnWidth(property: Property, detailsOpen = false) { return ({ description: '0px', owner: detailsOpen ? '40px' : '50px', status: '100px', priority: '56px', leadTeam: '100px', teams: '110px', health: '52px', projects: '59px', activeProjects: '98px', target: '100px', created: '78px', updated: '78px', completed: '82px', labels: '100px' })[property] }
function groupInitiatives(initiatives: Initiative[], grouping: Grouping, teams: Team[], labels: IssueLabel[]) {
  if (grouping === 'none') return [{ key: 'all', label: '', items: initiatives }]
  const buckets = new Map<string, { key: string; label: string; items: Initiative[] }>()
  const add = (key: string, label: string, initiative: Initiative) => { const bucket = buckets.get(key) ?? { key, label, items: [] }; bucket.items.push(initiative); buckets.set(key, bucket) }
  for (const initiative of initiatives) {
    if (grouping === 'owner') add(initiative.owner?.id ?? 'none', initiative.owner?.displayName || 'No owner', initiative)
    else if (grouping === 'leadTeam') { const team = teams.find(item => item.id === initiative.leadTeamId); add(team?.id ?? 'none', team?.name ?? 'No lead team', initiative) }
    else if (grouping === 'contributingTeam') { const selected = teams.filter(team => initiative.contributingTeamIds.includes(team.id)); if (selected.length) selected.forEach(team => add(team.id, team.name, initiative)); else add('none', 'No contributing team', initiative) }
    else if (grouping === 'health') add(initiative.health, healthLabel(initiative.health), initiative)
    else if (grouping === 'status') add(initiative.status, titleCase(initiative.status), initiative)
    else if (grouping === 'priority') add(String(initiative.priority), initiative.priorityLabel, initiative)
    else { const selected = labels.filter(label => initiative.labelIds.includes(label.id)); if (selected.length) selected.forEach(label => add(label.id, label.name, initiative)); else add('none', 'No labels', initiative) }
  }
  return [...buckets.values()]
}
function matchesDateFilter(initiative: Initiative, filter: NonNullable<FilterState['date']>) { const weekAgo = Date.now() - 7 * 86400000; if (filter === 'created7') return new Date(initiative.createdAt).getTime() >= weekAgo; if (filter === 'updated7') return new Date(initiative.updatedAt).getTime() >= weekAgo; if (filter === 'completed') return initiative.status === 'completed'; if (!initiative.targetDate) return false; const target = new Date(`${initiative.targetDate}T00:00:00`); const now = new Date(); return target.getFullYear() === now.getFullYear() && target.getMonth() === now.getMonth() }
function matchesInitiativeFilter(initiative: Initiative, key: keyof FilterState, value: NonNullable<FilterState[keyof FilterState]>) { if (key === 'status') return initiative.status === value; if (key === 'priority') return initiative.priority === value; if (key === 'ownerId') return (initiative.owner?.id ?? '') === value; if (key === 'creatorId') return initiative.creator.id === value; if (key === 'leadTeamId') return (initiative.leadTeamId ?? '') === value; if (key === 'teamId') return initiative.contributingTeamIds.includes(String(value)); if (key === 'health') return initiative.health === value; if (key === 'labelId') return initiative.labelIds.includes(String(value)); return matchesDateFilter(initiative, value as NonNullable<FilterState['date']>) }
function healthLabel(value: Project['health']) { return ({ onTrack: 'On track', atRisk: 'At risk', offTrack: 'Off track', noUpdate: 'No updates' } as const)[value] }
function readInitiativeProperties() { if (localStorage.getItem('flow:initiatives:properties-version') !== '2') return new Set(DEFAULT_PROPERTIES); try { const stored = JSON.parse(localStorage.getItem('flow:initiatives:properties') ?? 'null'); if (Array.isArray(stored)) return new Set<Property>(stored.filter((item): item is Property => PROPERTY_ORDER.includes(item))) } catch { /* use defaults */ } return new Set(DEFAULT_PROPERTIES) }
function readInitiativeSetting<T extends string>(key: string, values: readonly T[], fallback: T) { const stored = localStorage.getItem(`flow:initiatives:${key}`) as T | null; return stored && values.includes(stored) ? stored : fallback }
function initiativeDisplayDefaults(display: Props['displayDefault']) {
  if (!display) return undefined
  const sorts = ['manual', 'name', 'status', 'priority', 'target', 'health', 'created', 'updated'], groupings = ['none', 'contributingTeam', 'leadTeam', 'owner', 'health', 'status', 'priority', 'label']
  return {
    nested: display.showNestedInitiatives ?? true,
    parents: display.showParentInitiatives ?? true,
    properties: new Set<Property>(display.properties?.filter((item): item is Property => PROPERTY_ORDER.includes(item as Property)) ?? DEFAULT_PROPERTIES),
    sort: (display.ordering && sorts.includes(display.ordering) ? display.ordering : 'manual') as Sort,
    grouping: (display.grouping && groupings.includes(display.grouping) ? display.grouping : 'none') as Grouping,
    showTeam: display.showTeamInitiatives ?? true,
  }
}
function sameStringSet<T extends string>(left: Set<T>, right: Set<T>) { return left.size === right.size && [...left].every(value => right.has(value)) }
