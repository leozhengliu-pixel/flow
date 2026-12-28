import { useResetOnChange } from '@/hooks/use-reset-on-change'
import { StatusName } from '@/components/property/status-name'
import { useDepsSnapshot } from '@/hooks/use-deps-snapshot'
import { useServerDraft } from '@/hooks/use-server-draft'
import { OverviewRecovery, useBlurDraft, useBlurText } from '@/hooks/use-blur-text'
import { sameProjectRow, useRowInput } from './use-row-input'
import { firstById } from '@/lib/first-by-id'
import * as Dialog from '@radix-ui/react-dialog'
import * as DropdownMenu from '@radix-ui/react-dropdown-menu'
import { ProjectUpdateIndicators, useProjectHasUpdates, useProjectUpdateIndicators } from './project-update-indicators'
import * as ContextMenu from '@radix-ui/react-context-menu'
import { Check, ChevronDown, ChevronRight, Copy, Edit3, Link2, MoreHorizontal, Paperclip, PanelRightClose, PanelRightOpen, Plus, Send, Star, Trash2 } from 'lucide-react'
import { memo, useCallback, useContext, useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react'
import { useTimelineViewport } from '@/hooks/use-timeline-viewport'
import type { Editor } from '@tiptap/react'
import { EntityInlineComments, EntityResolvedCommentsPanel, type InlineCommentEntity } from '@/components/detail/entity-inline-comments'
import { useEntityInlineComments, useResolvedInlineThreadCount } from '@/components/detail/entity-inline-comments-state'
import { ResolvedCommentsButton } from '@/components/documents/inline-comments/inline-comment-gutter'
import { partitionAnchoredComments } from '@/components/documents/inline-comments/inline-comments-model'
import { useComposerSelectionActions } from '@/components/editor/selection-issue'
import { initiativePulseSubscribed } from '@/lib/pulse-subscriptions'
import { ActivityPage } from '@/components/activity/activity-page'
import { markdownPlainText } from '@/lib/markdown-plain-text'
import { RichComment } from '@/components/activity/rich-comment'
import { ActivitySidebarSection, type ActivitySidebarItem } from '@/components/panel/activity-sidebar-section'
import { formatDistanceToNowStrict } from 'date-fns'
import { toast } from '@/lib/toast'
import { composerDraftAutosave, isDraftOlder, linkedDraft, serverDraftId, wasDiscardedDraft } from '@/lib/draft-autosave'
import { readComposerDraft } from '@/lib/composer-drafts'
import { Avatar } from '@/components/issue/issue-row'
import { NoAssigneeIcon, PriorityIcon } from '@/components/issue/issue-icons'
import { EmojiPicker, ReactionPills } from '@/components/reactions/emoji-picker'
import { ViewGlyph, ViewIconPicker } from '@/components/views/view-icon-picker'
import { normalizeProjectIcon } from '@/components/views/project-icon'
import { ProjectPropertyPicker, ProjectStatusGlyph, type ProjectPropertyOption } from '@/components/projects-page/project-property-picker'
import { ProjectUpdatesPreview } from '@/components/projects-page/project-updates-preview'
import { NewProjectDialog, type NewProjectDraft } from '@/components/projects-page/new-project-dialog'
import { projectPeopleChoices } from '@/components/projects-page/project-people'
import { projectLabelOptions } from '@/components/property/project-label-menu-model'
import type { ProjectCreateInput, ProjectMutationInput } from '@/components/projects-page/projects-page'
import type { BootstrapData, Draft, FlowDocument, Initiative, InitiativeMutationInput, InitiativeResource, InitiativeUpdate, Invitation, IssueLabel, LabelGroup, PersonalAgentSkill, Presence, Project, ProjectStatus, ProjectTemplate, ProjectUpdate, SavedView, SavedViewMutationInput, Team, User } from '@/types/flow'
import { initiativePath, type InitiativeRouteTab } from '@/lib/app-routes'
import { useEntityDescriptionSelectionActions } from '@/components/detail/description-selection-actions'
import type { DescriptionSelectionActions } from '@/components/issue/editor/structured-blocks'
import { InitiativeLabelsPicker, InitiativeProperties } from './initiative-shared'
import { DisplayIcon as SlidersHorizontal, FilterIcon as Filter } from '@/components/ui/view-action-icons'
import { AddProjectMenu, InitiativeActionsMenu, InitiativeNotificationMenu } from './initiative-header-menus'
import { InitiativeResources } from './initiative-resources'
import { formatTarget, titleCase } from './initiative-model'
import { InitiativeContributesTo, InitiativeSubInitiatives } from './initiative-hierarchy-section'
import { InitiativePageChrome, InitiativePageChromeActions } from './initiative-page-chrome'
import { initiativeProjectIds } from './initiative-hierarchy'
import { labelsForResource } from '@/lib/labels'
import { useI18n } from '@/i18n/i18n'
import { useCurrentTime } from '@/hooks/use-current-time'
import { useStableCallback } from '@/hooks/use-latest-ref'
import { ProjectsPageEmptyIcon } from '@/components/projects-page/projects-page-empty-icon'
import { MentionTextField } from '@/components/editor/mention-text-field'
import './initiatives.css'
import './initiative-detail-overrides.css'
import './initiative-mention-fields.css'
import { AgentWriteGlyph } from '@/components/ui/agent-glyph'
import { projectTemplateChoices } from '@/lib/project-template-choice'
import { ViaApp } from '@/components/ui/via-app'
import { FlowFavoriteFilledIcon, FlowFavoriteIcon, FlowOptionsIcon, FlowUrlIcon } from '@/components/issue/flow-header-icons'
import { AddViewIcon, SidebarLeftIcon, SidebarRightIcon } from '@/components/ui/view-action-icons'
import { InitiativeLatestUpdate } from './initiative-latest-update'
import './initiative-detail-mobile.css'
import './initiative-desktop-parity.css'
import { useDesktopSettings } from '@/hooks/use-desktop-settings'
import { InitiativeHistoryRows } from './initiative-history-rows'
import { activityActor, attributedActionText, attributedActorAvatar, attributedActorName } from '@/lib/actor-attribution'
import { DisclosureTriangle } from '@/components/ui/disclosure-triangle'
import { HealthGlyph } from '@/components/project-detail/health-glyph'

type Props = {
  onCreateInitiative: (input: InitiativeMutationInput & { name: string }) => Promise<Initiative>
  onOpenInitiative: (initiative: Initiative) => void
  initiative: Initiative
  initiatives: Initiative[]
  initiativeUpdates: InitiativeUpdate[]
  drafts?: Draft[]
  /** Workspace data the document menus on Resources chips read (favorites, teams, projects, initiatives). */
  data: BootstrapData
  documents: FlowDocument[]
  onReloadWorkspace: () => Promise<void>
  projects: Project[]
  projectUpdates: Record<string, ProjectUpdate[]>
  users: User[]
  invitations?: Invitation[]
  presence?: Presence[]
  agentSkills?: PersonalAgentSkill[]
  teams: Team[]
  projectStatuses: ProjectStatus[]
  projectTemplates: ProjectTemplate[]
  labels: IssueLabel[]
  labelGroups: LabelGroup[]
  viewer: User
  tab: InitiativeRouteTab
  targetedUpdateId?: string
  viewId?: string
  onBack: () => void
  onTabChange: (tab: InitiativeRouteTab) => void
  onOpenView: (viewId: string) => void
  onOpenProject: (project: Project) => void
  onCreateProject: (input: ProjectCreateInput) => Promise<Project>
  onCreateLabel: (name: string, groupId?: string) => Promise<IssueLabel>
  onUpdateProject: (id: string, input: ProjectMutationInput) => Promise<Project>
  onCreateProjectUpdate: (id: string, input: { body: string; health?: Project['health'] }) => Promise<ProjectUpdate>
  onUpdateProjectUpdate: (projectId: string, updateId: string, input: { body?: string; health?: Project['health'] }) => Promise<ProjectUpdate>
  onDeleteProjectUpdate: (projectId: string, updateId: string) => Promise<void>
  onCommentProjectUpdate: (projectId: string, updateId: string, body: string) => Promise<ProjectUpdate>
  onReactProjectUpdate: (projectId: string, updateId: string, emoji: string) => Promise<ProjectUpdate>
  onUpdate: (id: string, input: InitiativeMutationInput) => Promise<Initiative>
  onDelete: (id: string) => Promise<void>
  onCreateReminder: (id: string, remindAt: string) => Promise<unknown>
  onCreateUpdate: (id: string, input: { body: string; health?: Project['health'] }) => Promise<InitiativeUpdate>
  onUpdateInitiativeUpdate: (id: string, updateId: string, input: { body?: string; health?: Project['health'] }) => Promise<InitiativeUpdate>
  onDeleteUpdate: (id: string, updateId: string) => Promise<void>
  onComment: (id: string, body: string) => Promise<void>
  onUpdateComment: (id: string, commentId: string, body: string) => Promise<unknown>
  onDeleteComment: (id: string, commentId: string) => Promise<void>
  onReactComment: (id: string, commentId: string, emoji: string) => Promise<unknown>
  onCreateResource: (id: string, input: { type?: 'link' | 'document'; title?: string; url?: string; documentId?: string }) => Promise<InitiativeResource>
  onUpdateResource: (id: string, resourceId: string, input: { type?: 'link' | 'document'; title?: string; url?: string; documentId?: string }) => Promise<InitiativeResource>
  onDeleteResource: (id: string, resourceId: string) => Promise<void>
  savedViews: SavedView[]
  onCreateSavedView: (input: SavedViewMutationInput) => Promise<SavedView>
  onUpdateSavedView: (id: string, input: SavedViewMutationInput) => Promise<SavedView>
  onDeleteSavedView: (view: SavedView) => Promise<void>
  onOpenSidebar?: () => void
}

type TimelineZoom = 'Year' | 'Quarter' | 'Month' | 'Week'
type InitiativeStoredView = SavedView & { slugId: string; icon: string; color: string; zoom: TimelineZoom; query: string; health?: Project['health']; properties: { health: boolean; priority: boolean; lead: boolean } }
type InitiativeViewDraft = Pick<InitiativeStoredView, 'name'|'description'|'icon'|'color'|'zoom'|'query'|'health'|'properties'> & { slugId?: string; favorite?: boolean }


const PROJECT_STATUS_ORDER: Record<string, number> = { backlog: 0, planned: 1, started: 2, paused: 3, completed: 4, canceled: 5 }

/** The initiative's projects grouped by status, in status order (the reference app groups this list by project status). */
function projectStatusGroups<T extends { status: { id?: string; name: string; type: string } }>(projects: T[]) {
  const groups = new Map<string, { key: string; name: string; type: string; projects: T[] }>()
  for (const project of projects) {
    const key = project.status.id || project.status.name
    const group = groups.get(key) ?? { key, name: project.status.name, type: project.status.type, projects: [] }
    group.projects.push(project)
    groups.set(key, group)
  }
  return [...groups.values()].sort((a, b) => (PROJECT_STATUS_ORDER[a.type] ?? 9) - (PROJECT_STATUS_ORDER[b.type] ?? 9))
}

export function InitiativeDetailPage(props: Props) {
  const { initiative, tab, onTabChange, onUpdate } = props
  const { t } = useI18n()
  const onlineUserIds = useMemo(() => {
    const ids = new Set(props.presence?.map(item => item.user.id))
    if (props.viewer.active) ids.add(props.viewer.id)
    return ids
  }, [props.presence, props.viewer.active, props.viewer.id])
  const dependencyUsers = useMemo(() => firstById(props.users), [props.users])
  const currentProjects = useMemo(() => {
    const statuses = firstById(props.projectStatuses)
    return props.projects.map(project => {
      const { lead, status } = project
      const person = lead && (dependencyUsers.get(lead.id) ?? lead)
      const current = statuses.get(status.id) ?? status
      return person === lead && current === status ? project : { ...project, lead: person, status: current }
    })
  }, [dependencyUsers, props.projects, props.projectStatuses])
  const peopleChoices = useMemo(() => projectPeopleChoices(props.users, props.invitations, onlineUserIds, props.data.members), [onlineUserIds, props.data.members, props.invitations, props.users])
  const desktop = useDesktopSettings()
  const [detailsOpen, setDetailsOpen] = useStoredBoolean(`flow:initiative:${initiative.id}:details`, desktop)
  const [updatesOpen, setUpdatesOpen] = useState(false)
  // "Show resolved comments" (while the description has resolved inline threads) takes the details panel's place.
  const resolvedThreadCount = useResolvedInlineThreadCount(initiative.comments)
  const [resolvedCommentsOpen, setResolvedCommentsOpen] = useState(false)
  const closeResolvedComments = useCallback(() => setResolvedCommentsOpen(false), [])
  const [deleteOpen, setDeleteOpen] = useState(false)
  const [projectCreateOpen, setProjectCreateOpen] = useState(false)
  // The reference app's create-sub-initiative signal: the overview's Sub-initiatives section shows an inline create row.
  const [subInitiativeDraft, setSubInitiativeDraft] = useState<{ initiativeId: string; parentId: string }>()
  const creatingSubParentId = subInitiativeDraft?.initiativeId === initiative.id ? subInitiativeDraft.parentId : undefined
  const setCreatingSubParentId = (parentId?: string) => setSubInitiativeDraft(parentId ? { initiativeId: initiative.id, parentId } : undefined)
  const [roadmapQuery, setRoadmapQuery] = useState('')
  const [roadmapZoom, setRoadmapZoom] = useState<TimelineZoom>('Year')
  const [roadmapHealth, setRoadmapHealth] = useState<Project['health']>()
  const [roadmapProperties, setRoadmapProperties] = useState({ health: true, priority: true, lead: true })
  const [activityDisplay, setActivityDisplay] = useState({ updates: true, comments: true, activity: true })
  const storedViews = useMemo(() => props.savedViews.filter(view => savedViewMatchesInitiative(view, initiative.id)).map(initiativeViewFromSavedView), [initiative.id, props.savedViews])
  const [editingViewId, setEditingViewId] = useState<string>()
  const editVisit = useRef(0)
  useLayoutEffect(() => () => { editVisit.current++ }, [editingViewId, initiative.id, tab, props.viewId])
  const editingView = storedViews.find(view => view.id === editingViewId)
  if (editingViewId && !editingView) setEditingViewId(undefined)
  const [deletingView, setDeletingView] = useState<InitiativeStoredView>()
  const activeView = tab === 'view' ? storedViews.find(view => view.slugId === props.viewId || view.id === props.viewId) : undefined
  const update = useStableCallback((input: InitiativeMutationInput) => onUpdate(initiative.id, input))
  // Explicit choices are not in this page's props; the menus ask the server when opened.
  const pulseSubscribed = useMemo(() => initiativePulseSubscribed(initiative, { viewerId: props.viewer.id, projects: props.projects, initiatives: props.initiatives }), [initiative, props.viewer.id, props.projects, props.initiatives])
  const initiativeLabels = useMemo(() => labelsForResource(props.labels, 'initiative', props.labelGroups), [props.labelGroups, props.labels])
  const changeTab = useStableCallback(onTabChange)
  const createLabel = useStableCallback(props.onCreateLabel)
  const createInitiative = useStableCallback(props.onCreateInitiative)
  const updateInitiative = useStableCallback(onUpdate)
  const remind = useStableCallback((remindAt: string) => props.onCreateReminder(initiative.id, remindAt))
  const createChild = useStableCallback(() => {
    if (tab !== 'overview') onTabChange('overview')
    setCreatingSubParentId(initiative.id)
  })
  // The copy submenu also reads the current page URL.
  const actionsMenu = useDepsSnapshot([initiative, props.initiatives, props.users, props.teams, props.labels, props.viewer,
    pulseSubscribed, location.href, createInitiative, createLabel, updateInitiative, remind, createChild, changeTab, update],
  () => <InitiativeActionsMenu initiative={initiative} initiatives={props.initiatives} users={props.users} teams={props.teams}
    labels={props.labels} viewer={props.viewer} pulseSubscribed={pulseSubscribed} onCreateInitiative={createInitiative}
    onCreateLabel={createLabel} onUpdateInitiative={updateInitiative} onCreateReminder={remind} onCreateSubInitiative={createChild}
    onDelete={() => setDeleteOpen(true)} onNewUpdate={() => setUpdatesOpen(true)} onShowActivity={() => changeTab('activity')} onUpdate={update}/>)
  const notificationMenu = useMemo(() => <InitiativeNotificationMenu initiative={initiative} pulseSubscribed={pulseSubscribed}
    onUpdate={update}/>, [initiative, pulseSubscribed, update])
  const sidebar = useDepsSnapshot([initiative, props.initiatives, props.initiativeUpdates, props.users, props.teams,
    initiativeLabels, props.labelGroups, currentProjects, props.projectUpdates, props.viewer, update, createLabel, changeTab],
  () => <InitiativeSidebar {...props} projects={currentProjects} labels={initiativeLabels} update={update}
    onTabChange={changeTab} onCreateLabel={createLabel}/>)
  const projectLabels = useMemo(() => labelsForResource(props.labels, 'project', props.labelGroups), [props.labelGroups, props.labels])

  // Follow each saved field independently while another setting is being edited.
  const viewId = activeView?.id
  useResetOnChange([viewId, activeView?.query], () => { if (activeView) setRoadmapQuery(activeView.query) }, { runOnMount: true })
  useResetOnChange([viewId, activeView?.zoom], () => { if (activeView) setRoadmapZoom(activeView.zoom) }, { runOnMount: true })
  useResetOnChange([viewId, activeView?.health], () => { if (activeView) setRoadmapHealth(activeView.health) }, { runOnMount: true })
  useResetOnChange([viewId, activeView?.properties.health, activeView?.properties.priority, activeView?.properties.lead], () => {
    if (activeView) setRoadmapProperties(activeView.properties)
  }, { runOnMount: true })

  const createStoredView = async (draft: InitiativeViewDraft) => {
    const visit = editVisit.current
    const created = await props.onCreateSavedView(initiativeViewMutation(initiative.id, draft))
    if (visit === editVisit.current) props.onOpenView(initiativeViewFromSavedView(created).slugId)
  }
  const updateStoredView = async (view: InitiativeStoredView) => {
    await props.onUpdateSavedView(view.id, initiativeViewMutation(initiative.id, view))
  }
  const duplicateStoredView = async (view: InitiativeStoredView) => {
    const name = `${view.name} copy`
    await createStoredView({ ...view, favorite: false, name, slugId: undefined })
  }
  const deleteStoredView = async (view: InitiativeStoredView) => {
    await props.onDeleteSavedView(view)
    setDeletingView(undefined)
    if (activeView?.id === view.id) onTabChange('projects')
  }
  const persistViewDisplay = (changes: Partial<Pick<InitiativeStoredView, 'zoom'|'query'|'health'|'properties'>>) => {
    if (!activeView) return
    void props.onUpdateSavedView(activeView.id, initiativeViewMutation(initiative.id, { ...activeView, ...changes }))
  }
  const changeRoadmapQuery = (query: string) => { setRoadmapQuery(query); persistViewDisplay({ query }) }
  const changeRoadmapHealth = (health?: Project['health']) => { setRoadmapHealth(health); persistViewDisplay({ health }) }
  const changeRoadmapProperties = (properties: typeof roadmapProperties) => { setRoadmapProperties(properties); persistViewDisplay({ properties }) }
  const changeRoadmapZoom = (zoom: TimelineZoom) => { setRoadmapZoom(zoom); persistViewDisplay({ zoom }) }

  useEffect(() => {
    const onKeyDown = (event: KeyboardEvent) => {
      if (!(event.metaKey || event.ctrlKey) || event.key.toLowerCase() !== 'i') return
      if ((event.target as HTMLElement | null)?.closest('input,textarea,[contenteditable="true"],[role="textbox"]')) return
      event.preventDefault(); setDetailsOpen(value => !value)
    }
    window.addEventListener('keydown', onKeyDown)
    return () => window.removeEventListener('keydown', onKeyDown)
  }, [setDetailsOpen])
  useEffect(() => {
    const toggle = (event: Event) => {
      if (event.defaultPrevented) return
      setResolvedCommentsOpen(false)
      setUpdatesOpen(false)
      setDetailsOpen(value => !value)
    }
    window.addEventListener('flow:toggle-right-sidebar', toggle)
    return () => window.removeEventListener('flow:toggle-right-sidebar', toggle)
  }, [setDetailsOpen])

  const indicatorIds = useMemo(() => {
    if (!props.data.issueCollectionPaged) return []
    const linked = initiativeProjectIds(initiative, props.initiatives)
    return props.projects.filter(project => linked.has(project.id)).map(project => project.id)
  }, [initiative, props.data.issueCollectionPaged, props.initiatives, props.projects])
  const indicators = useProjectUpdateIndicators(props.data, indicatorIds)
  return <ProjectUpdateIndicators.Provider value={indicators}><main className="main-panel li-detail">
    <div className="li-detail-top" data-testid="initiative-detail-header">
    <header className="li-detail-header">
      <button aria-label="Open sidebar" className="li-mobile-menu" data-sidebar-trigger onClick={props.onOpenSidebar} type="button"><SidebarLeftIcon/></button>
      <button className="li-detail-all" onClick={props.onBack} type="button">Initiatives</button><ChevronRight className="li-detail-separator" size={12}/>
      <button className="li-detail-crumb" data-i18n-ignore onClick={() => onTabChange('overview')} type="button"><ViewGlyph color={initiative.color} icon={initiative.icon || 'Initiative'}/><strong>{initiative.name}</strong></button>
      <button aria-checked={initiative.favorite} aria-label={t(initiative.favorite ? 'Remove from favorites' : 'Add to favorites')} title={initiative.favorite ? t('Remove from favorites') : undefined} className={initiative.favorite ? 'is-active' : ''} onClick={() => update({ favorite: !initiative.favorite })} role="switch" type="button"><Star className="li-detail-desktop-icon" fill={initiative.favorite ? 'currentColor' : 'none'} size={14}/>{initiative.favorite ? <FlowFavoriteFilledIcon className="li-detail-phone-icon"/> : <FlowFavoriteIcon className="li-detail-phone-icon"/>}</button>
      {actionsMenu}
      <span/>
      <button aria-label="Copy page URL" className="li-detail-copy" onClick={() => void navigator.clipboard.writeText(window.location.href).then(() => toast.success('Initiative URL copied'))} type="button"><Link2 className="li-detail-desktop-icon" size={14}/><FlowUrlIcon className="li-detail-phone-icon"/></button>
      {notificationMenu}
      {tab !== 'activity' && <AddProjectMenu initiative={initiative} projects={props.projects} onCreateNew={() => setProjectCreateOpen(true)} onUpdate={update} hierarchy={tab === 'overview' ? { initiatives: props.initiatives, onCreateSubInitiative: () => setCreatingSubParentId(initiative.id), onUpdateInitiative: props.onUpdate } : undefined}/>} 
    </header>
    <div className="li-detail-toolbar"><nav>{(['overview', 'activity', 'projects'] as InitiativeRouteTab[]).map(item => <a aria-current={tab === item ? 'page' : undefined} href={location.pathname.replace(/\/(overview|activity|projects|view\/[^/]+)$/, `/${item}`)} key={item} onClick={event => { if (event.metaKey || event.ctrlKey || event.shiftKey) return; event.preventDefault(); onTabChange(item) }}><span>{titleCase(item)}</span></a>)}{storedViews.map(view => <ContextMenu.Root key={view.id}><ContextMenu.Trigger asChild><a aria-current={activeView?.id === view.id ? 'page' : undefined} aria-label={view.name} className="li-saved-view-tab" data-i18n-ignore href={location.pathname.replace(/\/(overview|activity|projects|view\/[^/]+)$/, `/view/${view.slugId}`)} onClick={event => { if (event.metaKey || event.ctrlKey || event.shiftKey) return; event.preventDefault(); props.onOpenView(view.slugId) }}><ViewGlyph color={view.color} icon={view.icon}/><span>{view.name}</span></a></ContextMenu.Trigger><ContextMenu.Portal><ContextMenu.Content data-flow-motion="floating" className="li-menu li-saved-view-menu"><ContextMenu.Item onSelect={() => void navigator.clipboard.writeText(`${location.origin}${location.pathname.replace(/\/(overview|activity|projects|view\/[^/]+)$/, `/view/${view.slugId}`)}`)}><Copy size={14}/>Copy link</ContextMenu.Item><ContextMenu.Item onSelect={() => void updateStoredView({ ...view, favorite: !view.favorite })}><Star fill={view.favorite ? 'currentColor' : 'none'} size={14}/>{view.favorite ? 'Unfavorite' : 'Favorite'}</ContextMenu.Item><ContextMenu.Separator/><ContextMenu.Item onSelect={() => setEditingViewId(view.id)}><Edit3 size={14}/>Edit…</ContextMenu.Item><ContextMenu.Item onSelect={() => void duplicateStoredView(view)}><Copy size={14}/>Duplicate…</ContextMenu.Item><ContextMenu.Item className="danger" onSelect={() => setDeletingView(view)}><Trash2 size={14}/>Delete</ContextMenu.Item></ContextMenu.Content></ContextMenu.Portal></ContextMenu.Root>)}{tab === 'new' ? <a aria-current="page" className="li-new-view-tab" href={location.pathname}><ViewGlyph color="#8a8f98" icon="CustomView"/><span>New view</span><Edit3 size={11}/></a> : <button data-add-view="" aria-label="Add new view" onClick={() => onTabChange('new')} type="button"><AddViewIcon className="li-detail-desktop-icon"/><AddViewIcon className="li-detail-phone-icon"/></button>}</nav><div>
      {tab === 'activity' && <ActivityDisplayMenu value={activityDisplay} onChange={setActivityDisplay}/>} 
      {(tab === 'projects' || tab === 'view') && <><RoadmapFilterMenu health={roadmapHealth} query={roadmapQuery} onHealth={changeRoadmapHealth} onQuery={changeRoadmapQuery}/><RoadmapDisplayMenu properties={roadmapProperties} onChange={changeRoadmapProperties}/></>}
      {tab === 'overview' && <ResolvedCommentsButton className="li-resolved-comments" count={resolvedThreadCount} label="Show resolved comments" open={resolvedCommentsOpen} onToggle={() => { setResolvedCommentsOpen(open => !open); setDetailsOpen(false) }}/>}
      {/* Like the reference app, no docked agent here: the agent is the floating chat (bottom-right Agent, with this initiative as context). */}
      <InitiativePageChromeActions
        updatesOpen={updatesOpen}
        onToggleUpdates={() => setUpdatesOpen(open => !open)}
      />
      <button aria-expanded={detailsOpen} aria-label={detailsOpen ? 'Close Initiative details' : 'Open Initiative details'} onClick={() => { setResolvedCommentsOpen(false); setDetailsOpen(open => !open) }} title={`${detailsOpen ? 'Close' : 'Open'} Initiative details (⌘I)`} type="button">{detailsOpen ? <PanelRightClose className="li-detail-desktop-icon" size={15}/> : <PanelRightOpen className="li-detail-desktop-icon" size={15}/>}<SidebarRightIcon className="li-detail-phone-icon"/></button>
    </div></div>
    </div>
    <InitiativePageChrome
      // "Resolved comments" takes the details panel's place (the column makes room for it).
      className={tab === 'overview' && resolvedCommentsOpen && resolvedThreadCount > 0 ? 'has-details' : undefined}
      initiative={initiative}
      initiativeUpdates={props.initiativeUpdates}
      viewer={props.viewer}
      tab={tab}
      detailsOpen={detailsOpen}
      updatesOpen={updatesOpen}
      onUpdatesOpenChange={setUpdatesOpen}
      onOpenActivity={() => onTabChange('activity')}
      onCreateUpdate={props.onCreateUpdate}
      onUpdate={update}
      detailsSidebar={sidebar}
    >
      {tab === 'overview' && <InitiativeOverview {...props} projects={currentProjects} update={update} creatingSubParentId={creatingSubParentId} onCreatingSubParentIdChange={setCreatingSubParentId} onCreateNewProject={() => setProjectCreateOpen(true)} sidePanelOpen={detailsOpen || updatesOpen} resolvedCommentsOpen={resolvedCommentsOpen && resolvedThreadCount > 0} onResolvedCommentsClose={closeResolvedComments}/>}
      {tab === 'activity' && <InitiativeActivity {...props} display={activityDisplay}/>}
      {(tab === 'projects' || tab === 'view') && <InitiativeRoadmap {...props} projects={currentProjects} healthFilter={roadmapHealth} properties={roadmapProperties} query={roadmapQuery} zoom={roadmapZoom} onZoom={changeRoadmapZoom}/>}
      {tab === 'new' && <InitiativeNewView {...props} projects={currentProjects} onCancel={() => onTabChange('projects')} onSave={createStoredView}/>}
    </InitiativePageChrome>
    <DeleteInitiativeDialog initiative={initiative} open={deleteOpen} onOpenChange={setDeleteOpen} onDelete={async () => { await props.onDelete(initiative.id); props.onBack() }}/>
    <StoredViewEditDialog key={editingView?.id} open={Boolean(editingView)} view={editingView} onOpenChange={open => { if (!open) setEditingViewId(undefined) }} onSave={async view => {
      const visit = editVisit.current
      await updateStoredView(view)
      if (visit !== editVisit.current) return
      setEditingViewId(undefined)
      if (activeView?.id === view.id) props.onOpenView(view.slugId)
    }}/>
    <StoredViewDeleteDialog open={Boolean(deletingView)} view={deletingView} onOpenChange={open => { if (!open) setDeletingView(undefined) }} onDelete={() => deletingView ? deleteStoredView(deletingView) : Promise.resolve()}/>
    <NewProjectDialog
      dependencies={props.projects.filter(project => !project.archivedAt).map(project => ({
        id: project.id,
        label: project.name,
        icon: normalizeProjectIcon(project.icon),
        color: project.color,
        group: props.viewer.id === project.lead?.id || (project.memberIds ?? []).includes(props.viewer.id) ? 'your' : 'other',
        previewData: {
          summary: project.summary || markdownPlainText(project.description || project.descriptionPreview || ''),
          status: project.status.name,
          milestone: (project.milestones ?? [])[0]?.name,
          team: (project.teamIds ?? []).map(id => props.teams.find(team => team.id === id)?.name).filter(Boolean).join(', '),
          lead: project.lead?.displayName, member: (project.memberIds ?? []).map(id => dependencyUsers.get(id)?.displayName).find(Boolean), memberId: (project.memberIds ?? []).find(id => dependencyUsers.has(id)), memberAvatarUrl: (project.memberIds ?? []).map(id => dependencyUsers.get(id)?.avatarUrl).find(Boolean),
          priority: project.priorityLabel,
          targetDate: project.targetDate,
          progress: Math.round(project.progress * 100),
          issueCount: project.issueCount,
        },
      }))}
      labels={projectLabelOptions(projectLabels, props.labelGroups)}
      agentSkills={props.agentSkills}
      leads={peopleChoices}
      members={peopleChoices}
      statuses={props.projectStatuses.map(status => ({ id: status.name, label: status.name, statusType: status.type, color: status.color, icon: <ProjectStatusGlyph color={status.color} name={status.name} type={status.type}/> }))}
      templates={projectTemplateChoices(props.projectTemplates, { projectStatuses: props.projectStatuses, projectLabels, projects: props.projects })}
      onClose={() => setProjectCreateOpen(false)}
      onCreate={async draft => { await props.onCreateProject({ ...projectDraftMutation(draft, props.projects, props.projectStatuses), initiatives: newProjectInitiatives(draft, initiative, props.initiatives) }); setProjectCreateOpen(false) }}
      open={projectCreateOpen}
      teamLabel={props.teams[0]?.name ?? 'Team'}
      teams={props.teams.map(team => ({ id: team.id, label: team.name, color: team.color, icon: <ViewGlyph color={team.color} icon={team.icon || 'Team'} /> }))}
      workspaceName={props.teams[0]?.name ?? 'Team'}
    />
  </main></ProjectUpdateIndicators.Provider>
}

const OverviewProjectRow = memo(function OverviewProjectRow({ project, inherited, hasUpdates, projectColumns, projectGrid, onOpenProject }: Pick<Props, 'onOpenProject'> & {
  project: Project; inherited: boolean; hasUpdates?: boolean
  projectColumns: string[]; projectGrid: React.CSSProperties
}) {
  return <button className="li-detail-project-row" onClick={() => onOpenProject(project)} style={projectGrid} type="button">
    <span className="li-project-primary"><i><ViewGlyph color={project.color} icon={normalizeProjectIcon(project.icon)}/></i><strong data-i18n-ignore>{project.name}</strong>{inherited && <small title="Included through a sub-initiative">Inherited</small>}</span>
    {projectColumns.map(property => property === 'health' ? <ProjectRowHealth key={property} project={project} known={hasUpdates}/>
      : property === 'priority' ? <span key={property}><PriorityIcon priority={project.priority} size={13}/>{project.priorityLabel}</span>
      : property === 'lead' ? <span key={property}>{project.lead ? <Avatar avatarUrl={project.lead.avatarUrl} id={project.lead.id} name={project.lead.displayName || project.lead.name}/> : ''}</span>
      : property === 'target' ? <span key={property}>{project.targetDate ? formatTarget(project.targetDate) : ''}</span> : <span key={property}><ProjectStatusGlyph color={project.status.color} name={project.status.name} type={project.status.type}/><StatusName projectStatus={project.status}/></span>)}
  </button>
}, sameProjectRow)

function InitiativeOverview(props: Props & { update: (input: InitiativeMutationInput) => Promise<Initiative>; creatingSubParentId?: string; onCreatingSubParentIdChange: (parentId?: string) => void; onCreateNewProject: () => void; /** A side panel takes the room right of the column (inline threads open as popovers). */ sidePanelOpen: boolean; resolvedCommentsOpen: boolean; onResolvedCommentsClose: () => void }) {
  const { initiative, projects, projectUpdates, users, update, onOpenProject, onTabChange } = props
  const { t } = useI18n()
  // Inline comments on the description ("Comment" on its selection toolbar), shown beside it.
  const inlineComments = useEntityInlineComments(initiative.comments)
  const { attachShell: overviewShellRef } = inlineComments
  const workspaceKey = props.data.workspace.urlKey
  const commentEntity = useMemo<InlineCommentEntity>(() => ({ kind: 'initiative', id: initiative.id, name: initiative.name, href: initiativePath(workspaceKey, initiative), teamId: props.teams[0]?.id }), [initiative, props.teams, workspaceKey])
  const { onReloadWorkspace } = props
  const reloadComments = useCallback(async () => { await onReloadWorkspace() }, [onReloadWorkspace])
  const initiativeLabels = useMemo(() => labelsForResource(props.labels, 'initiative', props.labelGroups), [props.labelGroups, props.labels])
  const [projectProperties, setProjectProperties] = useState(() => new Set(['health', 'priority', 'lead', 'target', 'status']))
  const [projectSort, setProjectSort] = useState<'name' | 'health' | 'priority' | 'target' | 'status'>('name')
  const [collapsedProjectGroups, setCollapsedProjectGroups] = useState<Set<string>>(() => new Set())
  const effectiveProjects = initiativeProjectIds(initiative, props.initiatives)
  const linked = projects.filter(project => effectiveProjects.has(project.id)).sort((a, b) => {
    if (projectSort === 'name') return a.name.localeCompare(b.name)
    if (projectSort === 'health') return a.health.localeCompare(b.health)
    if (projectSort === 'priority') return a.priority - b.priority
    if (projectSort === 'target') return (a.targetDate ?? '').localeCompare(b.targetDate ?? '')
    return a.status.name.localeCompare(b.status.name)
  })
  const projectColumns = useMemo(() => ['health', 'priority', 'lead', 'target', 'status'].filter(property => projectProperties.has(property)), [projectProperties])
  const projectGrid = useMemo(() => ({ gridTemplateColumns: `minmax(200px,1fr) ${projectColumns.map(property => `var(--li-project-${property}, ${property === 'health' ? '115px' : property === 'priority' ? '90px' : property === 'lead' ? '80px' : '105px'})`).join(' ')}` }), [projectColumns])
  const openProject = useStableCallback(onOpenProject)
  const scope = JSON.stringify([props.data.viewer.id, props.data.workspace.id, 'initiative', initiative.id])
  const recovery = useMemo(() => ({ scope, updatedAt: initiative.updatedAt }), [scope, initiative.updatedAt])
  return <OverviewRecovery key={scope} value={recovery}><div className={`li-overview inline-comment-host${inlineComments.gutter ? ' has-comment-gutter' : ''}`} ref={overviewShellRef}>
    <div className="li-overview-title"><ViewIconPicker surface="page" color={initiative.color} icon={initiative.icon || 'Initiative'} onChange={update} triggerClassName="li-overview-icon"/><InitiativeEditableText className="li-title-input" label="Initiative name" value={initiative.name} onCommit={name => update({ name })}/><InitiativeEditableText allowEmpty className="li-summary-input" label="Initiative summary" placeholder="Add a short summary…" value={initiative.summary} onCommit={summary => update({ summary })}/></div>
    <InitiativeContributesTo initiative={initiative} initiatives={props.initiatives} onOpen={props.onOpenInitiative} onUpdate={props.onUpdate}/>
    <section><h3>Properties</h3><div className="li-overview-properties"><InitiativeProperties initiative={initiative} teams={props.teams} users={users} onUpdate={update}/><DropdownMenu.Root><DropdownMenu.Trigger asChild><button aria-label="More properties" className="li-more-properties" type="button"><MoreHorizontal className="li-detail-desktop-icon" size={14}/><FlowOptionsIcon className="li-detail-phone-icon"/></button></DropdownMenu.Trigger><DropdownMenu.Portal><DropdownMenu.Content data-flow-motion="floating" className="li-menu"><DropdownMenu.Item onSelect={() => document.querySelector<HTMLElement>('.li-detail-sidebar [aria-label="Add labels"]')?.click()}>Labels</DropdownMenu.Item></DropdownMenu.Content></DropdownMenu.Portal></DropdownMenu.Root></div></section>
    <InitiativeResources data={props.data} documents={props.documents} onReload={props.onReloadWorkspace} initiativeId={initiative.id} resources={initiative.resources} onCreate={props.onCreateResource} onUpdate={props.onUpdateResource} onDelete={props.onDeleteResource}/>
    <button className={`li-first-update${props.initiativeUpdates.length ? ' has-update' : ''}`} onClick={() => onTabChange('activity')} type="button"><Send size={15}/>{props.initiativeUpdates.length ? 'View initiative updates' : 'Write first initiative update'}</button>
    {props.initiativeUpdates[0] && <InitiativeLatestUpdate initiative={initiative} update={props.initiativeUpdates[0]} viewer={props.viewer} onOpen={() => onTabChange('activity')} onReload={props.onReloadWorkspace}/>}
    <section className="li-description"><h3>Description</h3><InitiativeDescriptionField initiative={initiative} workspace={props.data.workspace.urlKey} data={props.data} label="Initiative description" placeholder="Add description…" value={initiative.description} onCommit={description => update({ description })} editorRef={inlineComments.attachEditor} onComment={inlineComments.startComment}/></section>
    <div className="li-overview-lists">
      <InitiativeSubInitiatives initiative={initiative} initiatives={props.initiatives} projects={projects} projectUpdates={projectUpdates} users={users} teams={props.teams} labels={initiativeLabels} viewer={props.viewer}
        creatingParentId={props.creatingSubParentId} onCreatingParentIdChange={props.onCreatingSubParentIdChange} onOpen={props.onOpenInitiative} onCreate={props.onCreateInitiative} onCreateLabel={props.onCreateLabel}
        onCreateReminder={props.onCreateReminder} onDelete={props.onDelete} onUpdate={props.onUpdate}/>
      <section aria-labelledby="initiative-projects" className="li-overview-list li-initiative-projects">
        <header><h2 id="initiative-projects">{t('Projects')}</h2>{linked.length > 0 && <><OverviewProjectDisplayMenu properties={projectProperties} onChange={setProjectProperties}/><AddProjectMenu initiative={initiative} projects={projects} onCreateNew={props.onCreateNewProject} onUpdate={update} trigger={<button aria-label={t('Add a project')} className="li-overview-add" type="button"><Plus size={14}/></button>}/></>}</header>
        {linked.length ? <div className="li-initiative-projects__list"><div className="li-project-columns" style={projectGrid}><button onClick={() => setProjectSort('name')} type="button">{t('Name')}</button>{projectColumns.map(property => property === 'lead' ? <span key={property}>{t('Lead')}</span> : <button key={property} onClick={() => setProjectSort(property as typeof projectSort)} type="button">{t(property === 'target' ? 'Target date' : titleCase(property))}</button>)}</div>{projectStatusGroups(linked).map(group => <div className="li-project-group" key={group.key}><button aria-expanded={!collapsedProjectGroups.has(group.key)} aria-label={t(collapsedProjectGroups.has(group.key) ? 'Expand group' : 'Collapse group')} type="button" onClick={() => setCollapsedProjectGroups(current => { const next = new Set(current); if (next.has(group.key)) next.delete(group.key); else next.add(group.key); return next })}><ChevronDown size={12} style={collapsedProjectGroups.has(group.key) ? { transform: 'rotate(-90deg)' } : undefined}/><ProjectStatusGlyph name={group.name} type={group.type}/><StatusName projectStatus={group}/><span className="li-project-group__count">{group.projects.length}</span></button>{!collapsedProjectGroups.has(group.key) && group.projects.map(project => <OverviewProjectRow key={project.id} project={project} inherited={!initiative.projectIds.includes(project.id)} hasUpdates={props.data.issueCollectionPaged && !projectUpdates[project.id] ? undefined : Boolean(projectUpdates[project.id]?.length)} projectColumns={projectColumns} projectGrid={projectGrid} onOpenProject={openProject}/>)}</div>)}</div> : <div className="li-projects-empty"><div className="li-projects-empty__art"><ProjectsPageEmptyIcon/></div><span className="li-projects-empty__text">{t('No projects in this initiative')}</span><AddProjectMenu align="start" initiative={initiative} projects={projects} onCreateNew={props.onCreateNewProject} onUpdate={update} trigger={<button className="li-projects-empty__add" type="button"><Plus size={14}/>{t('Add project to initiative')}</button>}/></div>}
      </section>
    </div>
    <EntityInlineComments state={inlineComments} entity={commentEntity} data={props.data} railOpen={props.sidePanelOpen || props.resolvedCommentsOpen} onReload={reloadComments}/>
    {props.resolvedCommentsOpen && <EntityResolvedCommentsPanel state={inlineComments} entity={commentEntity} data={props.data} onReload={reloadComments} onClose={props.onResolvedCommentsClose}/>}
  </div></OverviewRecovery>
}

export function InitiativeActivity(props: Props & { display: { updates: boolean; comments: boolean; activity: boolean } }) {
  const { initiative, initiativeUpdates, viewer, onCreateUpdate, onUpdateInitiativeUpdate, onDeleteUpdate, onComment, drafts = [] } = props
  // Selecting text in the composer offers "Create issue from selection" and "Ask agent".
  const composerSelectionActions = useComposerSelectionActions()
  const workspaceId = props.data?.workspace.id
  type Mode = 'comment' | 'update'
  const draftFor = (type: 'comment' | 'initiative_update') => {
    const local = readComposerDraft(type, initiative.id, workspaceId)
    let latest: Draft | typeof local = wasDiscardedDraft(serverDraftId(local)) ? undefined : local
    for (const item of drafts) {
      if (item.type !== type || item.resourceId !== initiative.id || (type === 'comment' && item.metadata?.resourceType !== 'initiative')) continue
      if (!wasDiscardedDraft(serverDraftId(item)) && (!latest || !isDraftOlder(item.updatedAt, latest.updatedAt))) latest = item
    }
    return latest
  }
  const openDraft = (requested?: Mode) => {
    const linked = requested
      ? linkedDraft(drafts, initiative.id, workspaceId, requested === 'comment' ? 'comment' : 'initiative_update')
      : linkedDraft(drafts, initiative.id, workspaceId, 'comment', 'initiative_update')
    const draft = linked ?? (requested !== 'comment' ? draftFor('initiative_update') : undefined) ?? (requested !== 'update' ? draftFor('comment') : undefined)
    const mode: Mode = requested ?? (draft?.type === 'comment' ? 'comment' : 'update')
    const type = mode === 'comment' ? 'comment' : 'initiative_update'
    const autosave = composerDraftAutosave(type, 'initiative', initiative.id, workspaceId, draft, 'select')
    const source = autosave.latest ?? draft
    const health = typeof source?.metadata?.health === 'string' ? source.metadata.health as Project['health'] : initiative.health === 'noUpdate' ? 'onTrack' : initiative.health
    return { mode, body: source?.body ?? '', health, autosave }
  }
  const [current, setCurrent] = useState(() => openDraft())
  const { mode, body, health, autosave } = current
  const edits = useRef<Partial<Record<Mode, typeof current>>>({})
  const [saving, setSaving] = useState(false)
  const [editing, setEditing] = useState<InitiativeUpdate>()
  const [editingComment, setEditingComment] = useState<Initiative['comments'][number]>()
  // Inline threads on the description stay beside it (the reference app leaves them out of Activity).
  const feed = useMemo(() => [...initiativeUpdates.map(update => ({ type: 'update' as const, date: update.createdAt, update })), ...partitionAnchoredComments(initiative.comments ?? []).pageLevel.map(comment => ({ type: 'comment' as const, date: comment.createdAt, comment }))].sort((a, b) => +new Date(b.date) - +new Date(a.date)), [initiative.comments, initiativeUpdates])
  useEffect(() => () => { for (const edit of Object.values(edits.current)) edit.autosave.flush() }, [])
  const switchMode = (next: Mode) => {
    if (next !== mode) setCurrent(edits.current[next] ?? openDraft(next))
  }
  const edit = (body: string, health: Project['health']) => {
    const next = { ...current, body, health }
    edits.current[mode] = next
    setCurrent(next)
    if (!body.trim()) return autosave.schedule(null)
    autosave.schedule({ type: mode === 'comment' ? 'comment' : 'initiative_update', resourceId: initiative.id, title: initiative.name, body: body.trim(), metadata: { resourceType: 'initiative', health } })
  }
  const submit = async () => {
    if (!body.trim() || saving) return
    setSaving(true)
    edits.current[mode] = current
    const sentDraft = autosave.detach()
    try {
      await sentDraft.trackPost<void | InitiativeUpdate>(body.trim(), mode === 'comment' ? onComment(initiative.id, body.trim()) : onCreateUpdate(initiative.id, { body: body.trim(), health }))
      if (edits.current[mode] === current) delete edits.current[mode]
      setCurrent(shown => shown === current ? { ...shown, body: '' } : shown)
    } catch (error) { sentDraft.restore(); throw error } finally { setSaving(false) }
  }
  return <ActivityPage initialUpdateId={initiativeUpdates.find(item => item.id === props.targetedUpdateId)?.id} entityId={initiative.id} entityType="initiative" title="Activity"><div className="li-activity"><div className="li-activity-composer"><header><div role="tablist"><button aria-selected={mode === 'comment'} onClick={() => switchMode('comment')} role="tab" type="button">Comment</button><button aria-selected={mode === 'update'} onClick={() => switchMode('update')} role="tab" type="button">Update</button>{mode === 'update' && <InitiativeHealthMenu health={health} onHealth={value => edit(body, value)}/>}</div></header><MentionTextField ariaLabel={mode === 'update' ? 'Initiative update' : 'Initiative comment'} selectionActions={composerSelectionActions} placeholder={mode === 'update' ? 'Write an initiative update…' : 'Leave a comment…'} value={body} onChange={value => edit(value, health)} onSubmit={() => void submit()}/><footer><button aria-disabled="true" className="li-agent-write" disabled title="Flow AI is not configured for this workspace" type="button"><AgentWriteGlyph size={14}/>Write with Agent</button><span/><button aria-disabled="true" aria-label="Attach images, files, or videos" disabled title="Initiative update attachments are not available" type="button"><Paperclip size={14}/></button><button disabled={!body.trim() || saving} onClick={() => void submit()} type="button">{mode === 'update' ? 'Post update' : 'Comment'}</button></footer></div>
    <div className="li-feed">{feed.map(item => item.type === 'update' ? props.display.updates && <article className="li-update-card" data-update-id={item.update.id} key={item.update.id}><header><Avatar id={item.update.user.id} name={item.update.user.displayName || item.update.user.name}/><strong data-i18n-ignore>{item.update.user.displayName || item.update.user.name}</strong><span>{formatDistanceToNowStrict(new Date(item.update.createdAt), { addSuffix: true })}{item.update.editedAt ? ' · edited' : ''}</span><span className={`li-update-health is-${item.update.health}`}/><small>{healthLabel(item.update.health)}</small><DropdownMenu.Root><DropdownMenu.Trigger asChild><button aria-label="Update actions" type="button"><MoreHorizontal size={14}/></button></DropdownMenu.Trigger><DropdownMenu.Portal><DropdownMenu.Content data-flow-motion="floating" className="li-menu"><DropdownMenu.Item onSelect={() => setEditing(item.update)}>Edit update</DropdownMenu.Item><DropdownMenu.Separator/><DropdownMenu.Item className="danger" onSelect={() => onDeleteUpdate(initiative.id, item.update.id)}><Trash2 size={14}/>Delete update</DropdownMenu.Item></DropdownMenu.Content></DropdownMenu.Portal></DropdownMenu.Root></header>{editing?.id === item.update.id ? <InlineUpdateEditor update={editing} onCancel={() => setEditing(undefined)} onSave={async input => { await onUpdateInitiativeUpdate(initiative.id, editing.id, input); setEditing(undefined) }}/> : <div className="li-rich-text" data-i18n-ignore><RichComment body={item.update.body} data={item.update.bodyData}/></div>}</article> : props.display.comments && <article className="li-comment-card" key={item.comment.id}><Avatar id={item.comment.user.id} name={attributedActorName(item.comment.user, item.comment.botActor)} avatarUrl={attributedActorAvatar(item.comment.user, item.comment.botActor)}/><div><header><strong data-i18n-ignore>{attributedActorName(item.comment.user, item.comment.botActor)}</strong><ViaApp user={item.comment.user} botActor={item.comment.botActor}/><span>{formatDistanceToNowStrict(new Date(item.comment.createdAt), { addSuffix: true })}{item.comment.editedAt ? ' · edited' : ''}</span><EmojiPicker align="end" onSelect={async emoji => { await props.onReactComment(initiative.id, item.comment.id, emoji) }}><button aria-label="Add reaction" type="button">☺</button></EmojiPicker><DropdownMenu.Root><DropdownMenu.Trigger asChild><button aria-label="Comment actions" type="button"><MoreHorizontal size={14}/></button></DropdownMenu.Trigger><DropdownMenu.Portal><DropdownMenu.Content data-flow-motion="floating" className="li-menu"><DropdownMenu.Item onSelect={() => setEditingComment(item.comment)}>Edit comment</DropdownMenu.Item><DropdownMenu.Separator/><DropdownMenu.Item className="danger" onSelect={() => props.onDeleteComment(initiative.id, item.comment.id)}><Trash2 size={14}/>Delete comment</DropdownMenu.Item></DropdownMenu.Content></DropdownMenu.Portal></DropdownMenu.Root></header>{editingComment?.id === item.comment.id ? <InlineCommentEditor comment={editingComment} onCancel={() => setEditingComment(undefined)} onSave={async value => { await props.onUpdateComment(initiative.id, item.comment.id, value); setEditingComment(undefined) }}/> : <div className="li-rich-text" data-i18n-ignore><RichComment body={item.comment.body} data={item.comment.bodyData}/></div>}<ReactionPills reactions={item.comment.reactions} viewerId={viewer.id} onToggle={async emoji => { await props.onReactComment(initiative.id, item.comment.id, emoji) }}/></div></article>)}{props.display.activity && <InitiativeHistoryRows initiative={initiative} users={props.users}/>}</div>
  </div>
  </ActivityPage>
}

const ROADMAP_ROW_HEIGHT = 48
const ROADMAP_PRIORITY_VALUES = ['none', 'urgent', 'high', 'medium', 'low']
const ROADMAP_PRIORITIES: ProjectPropertyOption[] = ['No priority', 'Urgent', 'High', 'Medium', 'Low'].map((label, index) => ({ label, shortcut: String(index), value: ROADMAP_PRIORITY_VALUES[index] }))

function ProjectRowHealth({ project, known, visible, onOpenUpdates }: {
  project: Project; known?: boolean; visible?: boolean; onOpenUpdates?: (id: string) => void
}) {
  const check = useProjectHasUpdates()
  const hasUpdates = known ?? check(project, undefined)
  if (onOpenUpdates) return <button aria-label={hasUpdates ? `Open updates for ${project.name}` : 'There are no updates for this project'} className={`li-roadmap-property ${visible ? '' : 'is-hidden'}`} onClick={() => onOpenUpdates(project.id)} type="button"><i className={`li-update-health is-${hasUpdates ? project.health : 'noUpdate'}`}/></button>
  return <span className={`li-health is-${project.health}`}><i/>{hasUpdates ? healthLabel(project.health) : 'No updates'}</span>
}

const RoadmapProjectCell = memo(function RoadmapProjectCell({ project, hasUpdates, properties, leadOptions, statusOptions, onOpenProject, onUpdateProject, onOpenUpdates, updateProperty }: Pick<Props, 'onOpenProject' | 'onUpdateProject'> & {
  project: Project; hasUpdates?: boolean; properties: InitiativeStoredView['properties']
  leadOptions: ProjectPropertyOption[]; statusOptions: ProjectPropertyOption[]
  onOpenUpdates: (id: string) => void
  updateProperty: (project: Project, property: 'status' | 'priority' | 'lead', value: string) => void
}) {
  return <div className="li-roadmap-project-cell">
    <ViewIconPicker color={project.color} icon={normalizeProjectIcon(project.icon)} onChange={visual => void onUpdateProject(project.id, visual)} triggerClassName="li-roadmap-project-icon"/>
    <button aria-label={`Open ${project.name}`} className="li-roadmap-project-name" onClick={() => onOpenProject(project)} type="button"><strong data-i18n-ignore>{project.name}</strong></button>
    <div className="li-roadmap-metadata">
      <ProjectRowHealth project={project} known={hasUpdates} visible={properties.health} onOpenUpdates={onOpenUpdates}/>
      <ProjectPropertyPicker buttonClassName="li-roadmap-property" label={`Change ${project.name} status`} onChange={value => void updateProperty(project, 'status', value)} options={statusOptions} property="status" value={project.status.id}><ProjectStatusGlyph color={project.status.color} name={project.status.name} progress={project.progress} type={project.status.type}/></ProjectPropertyPicker>
      <ProjectPropertyPicker buttonClassName={`li-roadmap-property ${properties.priority ? '' : 'is-hidden'}`} label={`${project.priorityLabel} Priority`} onChange={value => void updateProperty(project, 'priority', value)} options={ROADMAP_PRIORITIES} property="priority" value={ROADMAP_PRIORITY_VALUES[project.priority] ?? 'none'}><PriorityIcon priority={project.priority} size={15}/></ProjectPropertyPicker>
      <ProjectPropertyPicker buttonClassName={`li-roadmap-property ${properties.lead ? '' : 'is-hidden'}`} label={project.lead?.displayName || project.lead?.name || 'No lead'} onChange={value => void updateProperty(project, 'lead', value)} options={leadOptions} property="lead" value={project.lead?.id ?? ''}>{project.lead ? <Avatar avatarUrl={project.lead.avatarUrl} id={project.lead.id} name={project.lead.displayName || project.lead.name}/> : <NoAssigneeIcon size={15}/>}</ProjectPropertyPicker>
    </div>
  </div>
}, sameProjectRow)

function InitiativeRoadmap({ data, initiatives, initiative, projects, projectUpdates, projectStatuses, users, viewer, onOpenProject, onUpdateProject, onCreateProjectUpdate, onUpdateProjectUpdate, onDeleteProjectUpdate, onCommentProjectUpdate, onReactProjectUpdate, healthFilter, properties, query, zoom, onZoom, todayButtonRef }: Props & { todayButtonRef?: React.Ref<HTMLButtonElement>; healthFilter?: Project['health']; properties: { health: boolean; priority: boolean; lead: boolean }; query: string; zoom: TimelineZoom; onZoom: (zoom: TimelineZoom) => void }) {
  const { locale, t } = useI18n()
  const root = useRef<HTMLDivElement>(null)
  const { viewport } = useTimelineViewport(root)
  const [updatesProjectId, setUpdatesProjectId] = useState<string>()
  const [focusedId, setFocusedId] = useState<string>()
  const [draggedId, setDraggedId] = useState<string>()
  const roadmapDrag = useRef<{ id: string; startX: number; start: Date; target: Date }>(undefined)
  const roadmapDragged = useRef(false)
  const dragFrame = useRef(0)
  const dragDelta = useRef(0)
  useEffect(() => () => cancelAnimationFrame(dragFrame.current), [])
  const today = useCurrentTime(15 * 60_000)
  const year = today.getFullYear()
  const month = today.getMonth()
  const start = useMemo(() => new Date(year, month - 11, 1), [year, month])
  const todayKey = new Date(year, month, today.getDate()).getTime()
  const todayLabel = useMemo(() => new Date(todayKey).toLocaleDateString(locale, { month: 'short', day: 'numeric' }).toUpperCase(), [todayKey, locale])
  const months = useMemo(() => {
    const format = new Intl.DateTimeFormat(locale, { month: 'short' })
    return Array.from({ length: 24 }, (_, index) => {
      const date = new Date(start.getFullYear(), start.getMonth() + index, 1)
      return { label: format.format(date), year: date.getMonth() === 0 ? date.getFullYear() : undefined }
    })
  }, [start, locale])
  const effectiveProjects = useMemo(() => initiativeProjectIds(initiative, initiatives), [initiative, initiatives])
  const { linked, indexById } = useMemo(() => {
    const search = query.trim().toLowerCase()
    const linked = projects.filter(project => effectiveProjects.has(project.id) && (!healthFilter || project.health === healthFilter) && (!search || `${project.name} ${project.summary}`.toLowerCase().includes(search)))
    return { linked, indexById: new Map(linked.map((project, index) => [project.id, index])) }
  }, [effectiveProjects, healthFilter, projects, query])
  const monthWidth = ({ Year: 82, Quarter: 132, Month: 240, Week: 520 } as const)[zoom]
  const { positions, rightmostBar } = useMemo(() => {
    const positions: ReturnType<typeof roadmapPosition>[] = []
    let rightmostBar = 0
    for (const project of linked) {
      const position = roadmapPosition(project, start, monthWidth)
      positions.push(position)
      rightmostBar = Math.max(rightmostBar, position.left + position.width)
    }
    return { positions, rightmostBar }
  }, [linked, start, monthWidth])
  const ticks = useMemo(() => {
    const output = []
    const end = new Date(start.getFullYear(), start.getMonth() + months.length, 1)
    for (let date = start; date < end; date = new Date(date.getFullYear(), date.getMonth(), date.getDate() + 14)) {
      output.push({ key: +date, label: date.getDate(), left: 315 + ((+date - +start) / 86400000 / 30.44) * monthWidth })
    }
    return output
  }, [start, months.length, monthWidth])
  const left = viewport.left - 256
  const right = viewport.left + viewport.width + 512
  const visibleTicks = ticks.filter(tick => tick.left >= left && tick.left <= right)
  const first = Math.max(0, Math.floor((viewport.top - 256) / ROADMAP_ROW_HEIGHT))
  const end = Math.min(linked.length, Math.ceil((viewport.top + viewport.height + 512) / ROADMAP_ROW_HEIGHT))
  const visibleRows = Array.from({ length: Math.max(0, end - first) }, (_, index) => first + index)
  const focusedRow = focusedId === undefined ? undefined : indexById.get(focusedId)
  const pinnedRows = new Set([draggedId === undefined ? undefined : indexById.get(draggedId)])
  if (focusedRow !== undefined) {
    for (const offset of [-1, 0, 1]) pinnedRows.add(focusedRow + offset)
  }
  for (const index of pinnedRows) {
    if (index !== undefined && index >= 0 && index < linked.length && (index < first || index >= end)) visibleRows.push(index)
  }
  visibleRows.sort((a, b) => a - b)
  const shared = useContext(ProjectUpdateIndicators)
  const rowIndicators = useProjectUpdateIndicators(data, !shared && data.issueCollectionPaged && properties.health
    ? linked.slice(Math.floor(first / 100) * 100, Math.ceil(end / 100) * 100).map(project => project.id) : [])
  const projectHasUpdates = useProjectHasUpdates(rowIndicators, !data.issueCollectionPaged)
  const statusOptions = useRowInput(useMemo(() => projectStatuses.map<ProjectPropertyOption>((status, index) => ({ color: status.color, label: status.name, shortcut: String(index + 1), statusType: status.type, value: status.id })), [projectStatuses]))
  const leadOptions = useRowInput(useMemo<ProjectPropertyOption[]>(() => [{ label: 'No lead', shortcut: '0', value: '' }, ...users.filter(user => user.active).map(user => ({ avatarUrl: user.avatarUrl, group: 'Users from the project team', keywords: `${user.name} ${user.email}`, label: user.displayName || user.name, value: user.id }))], [users]))
  const todayOffset = (today.getFullYear() - start.getFullYear()) * 12 + today.getMonth() - start.getMonth() + (today.getDate() - 1) / 31
  const centerToday = useCallback(() => { const element = root.current; if (element) element.scrollTo({ left: Math.max(0, 315 + todayOffset * monthWidth - element.clientWidth / 2), behavior: 'smooth' }) }, [monthWidth, todayOffset])
  useEffect(() => { const frame = requestAnimationFrame(centerToday); return () => cancelAnimationFrame(frame) }, [centerToday])
  const openProject = useStableCallback(onOpenProject)
  const updateProject = useStableCallback(onUpdateProject)
  const updateProperty = useStableCallback((project: Project, property: 'status' | 'priority' | 'lead', value: string) => {
    if (property === 'status') return onUpdateProject(project.id, { statusId: value })
    if (property === 'priority') return onUpdateProject(project.id, { priority: ({ none: 0, urgent: 1, high: 2, medium: 3, low: 4 } as Record<string, number>)[value] ?? 0 })
    return onUpdateProject(project.id, { leadId: value })
  })
  const shiftDates = (id: string, dates: { start: Date; target: Date }, days: number) => {
    const nextStart = new Date(dates.start)
    const nextTarget = new Date(dates.target)
    nextStart.setDate(nextStart.getDate() + days)
    nextTarget.setDate(nextTarget.getDate() + days)
    void onUpdateProject(id, { startDate: isoRoadmapDate(nextStart), targetDate: isoRoadmapDate(nextTarget) })
  }
  const clearDrag = (element: HTMLElement) => {
    cancelAnimationFrame(dragFrame.current)
    dragFrame.current = 0
    element.style.removeProperty('transform')
    roadmapDrag.current = undefined
    setDraggedId(undefined)
  }
  const updatesProject = updatesProjectId ? projects.find(project => project.id === updatesProjectId) : undefined
  return <>
    <div className="li-roadmap" ref={root} style={{ '--li-month-width': `${monthWidth}px`, '--li-month-count': months.length, '--li-today-left': `${315 + todayOffset * monthWidth}px` } as React.CSSProperties}>
      <div className="li-roadmap-canvas">
        {rightmostBar > 315 + months.length * monthWidth && <div aria-hidden="true" style={{ position: 'absolute', left: rightmostBar - 1, width: 1, height: 1 }}/>}
        <div className="li-roadmap-top">
          <div className="li-roadmap-rail"/>
          <div className="li-roadmap-months">{months.map(({ label, year }, index) => {
            const x = 315 + index * monthWidth
            return x + monthWidth >= left && x <= right && <span key={index} style={{ gridColumn: index + 1 }}>{label}{year !== undefined && <small>{year}</small>}</span>
          })}</div>
          <div className="li-roadmap-ticks">{visibleTicks.map(tick => <span key={tick.key} style={{ left: tick.left }}>{tick.label}</span>)}</div>
          <button ref={todayButtonRef} aria-label="Center the timeline on today’s date" onClick={centerToday} type="button">Today</button><ZoomMenu onZoom={onZoom} zoom={zoom}/>
        </div>
        <div className="li-roadmap-grid">{visibleTicks.map(tick => <i key={tick.key} style={{ left: tick.left }}/>)}</div>
        {linked.length ? <div className="li-roadmap-projects" style={{ height: 12 + linked.length * ROADMAP_ROW_HEIGHT }}>
          {visibleRows.map(index => {
            const project = linked[index]
            const hasUpdates = projectHasUpdates(project, projectUpdates)
            const pin = (event: React.SyntheticEvent) => { if (event.currentTarget.contains(event.target as Node)) setFocusedId(project.id) }
            return <div className="li-roadmap-row" key={project.id} onFocus={pin} onPointerDownCapture={pin} style={{ position: 'absolute', inset: `${12 + index * ROADMAP_ROW_HEIGHT}px 0 auto` }}>
              <RoadmapProjectCell project={project} hasUpdates={shared && !projectUpdates[project.id] ? undefined : hasUpdates} properties={properties} leadOptions={leadOptions} statusOptions={statusOptions}
                onOpenProject={openProject} onUpdateProject={updateProject} onOpenUpdates={setUpdatesProjectId} updateProperty={updateProperty}/>
              <div aria-label={t('{name} timeline bar').replace('{name}', () => project.name)} className="li-roadmap-bar" data-dragging={draggedId === project.id || undefined}
                onClick={() => { if (!roadmapDragged.current) onOpenProject(project); roadmapDragged.current = false }}
                onKeyDown={event => {
                  if (event.key !== 'ArrowLeft' && event.key !== 'ArrowRight') return
                  event.preventDefault()
                  shiftDates(project.id, roadmapDates(project), event.key === 'ArrowLeft' ? -1 : 1)
                }}
                onPointerDown={event => {
                  event.preventDefault()
                  event.currentTarget.setPointerCapture(event.pointerId)
                  roadmapDragged.current = false
                  roadmapDrag.current = { id: project.id, startX: event.clientX, ...roadmapDates(project) }
                  setDraggedId(project.id)
                }}
                onPointerMove={event => {
                  const drag = roadmapDrag.current
                  if (drag?.id !== project.id) return
                  dragDelta.current = event.clientX - drag.startX
                  if (Math.abs(dragDelta.current) > 3) roadmapDragged.current = true
                  if (dragFrame.current) return
                  const element = event.currentTarget
                  dragFrame.current = requestAnimationFrame(() => {
                    dragFrame.current = 0
                    element.style.transform = `translateX(${dragDelta.current}px)`
                  })
                }}
                onPointerCancel={event => {
                  if (roadmapDrag.current?.id !== project.id) return
                  clearDrag(event.currentTarget)
                  roadmapDragged.current = false
                }}
                onPointerUp={event => {
                  const drag = roadmapDrag.current
                  if (drag?.id !== project.id) return
                  const days = Math.round((event.clientX - drag.startX) / monthWidth * 30.44)
                  clearDrag(event.currentTarget)
                  if (days) shiftDates(project.id, drag, days)
                }}
                role="button" style={positions[index]} tabIndex={0}>
                <span data-i18n-ignore>{project.name}</span>{!hasUpdates && <i/>}
              </div>
            </div>
          })}
        </div> : <div className="li-roadmap-empty">No projects match this view</div>}
        <div className="li-today-line"><span>{todayLabel}</span></div>
      </div>
    </div>
    {updatesProject && <ProjectUpdatesPreview onClose={() => setUpdatesProjectId(undefined)} onComment={onCommentProjectUpdate} onCreate={onCreateProjectUpdate} onDelete={onDeleteProjectUpdate} onOpenProject={project => { setUpdatesProjectId(undefined); onOpenProject(project) }} onReact={onReactProjectUpdate} onUpdate={onUpdateProjectUpdate} project={updatesProject} updates={projectUpdates[updatesProject.id] ?? []} viewer={viewer}/>}
  </>
}

function InitiativeNewView(props: Props & { onCancel: () => void; onSave: (view: InitiativeViewDraft) => Promise<void> }) {
  const [name, setName] = useState('')
  const [description, setDescription] = useState('')
  const [visual, setVisual] = useState({ icon: 'CustomView', color: '#8a8f98' })
  const todayButtonRef = useRef<HTMLButtonElement>(null)
  const [zoom, setZoom] = useState<TimelineZoom>('Year')
  const [query, setQuery] = useState('')
  const [health, setHealth] = useState<Project['health']>()
  const [properties, setProperties] = useState({ health: true, priority: true, lead: true })
  const [saving, setSaving] = useState(false)
  const save = async () => {
    if (saving) return
    const viewName = name.trim() || 'All projects'
    setSaving(true)
    try {
      await props.onSave({ name: viewName, description: description.trim(), ...visual, zoom, query, health, properties })
      toast.success(`View “${viewName}” created`)
    } catch {
      // The request reports the error. Keep the form available for retry.
    } finally { setSaving(false) }
  }
  const locked = saving ? () => {} : undefined
  return <div className="li-new-view"><div className="li-new-view__editor"><ViewIconPicker disabled={saving} color={visual.color} icon={visual.icon} onChange={setVisual}/><input autoFocus readOnly={saving} aria-label="All projects" className="li-new-view__name" placeholder="All projects" value={name} onChange={event => setName(event.target.value)} onKeyDown={event => { if (event.nativeEvent.isComposing) return; if ((event.metaKey || event.ctrlKey) && event.key === 'Enter') void save(); if (event.key === 'Escape') props.onCancel() }}/><button disabled={saving} onClick={props.onCancel} type="button">Cancel</button><button disabled={saving} onClick={() => void save()} type="button">Save</button><input readOnly={saving} aria-label="Description (optional)" className="li-new-view__description" placeholder="Description (optional)" value={description} onChange={event => setDescription(event.target.value)}/><div className="li-new-view__controls" inert={saving}><RoadmapFilterMenu health={health} query={query} onHealth={locked ?? setHealth} onQuery={locked ?? setQuery}/><span/><button onClick={() => todayButtonRef.current?.click()} type="button">Today</button><ZoomMenu onZoom={locked ?? setZoom} zoom={zoom}/><RoadmapDisplayMenu properties={properties} onChange={locked ?? setProperties}/></div></div><InitiativeRoadmap {...props} todayButtonRef={todayButtonRef} healthFilter={health} properties={properties} query={query} zoom={zoom} onZoom={locked ?? setZoom}/></div>
}

/** The sidebar's creation row: its creator, or "Flow … on behalf of <creator>" when the agent created it. */
function initiativeActivityDate(value: string) { return new Date(value).toLocaleDateString('en', { month: 'short', day: 'numeric' }) }

function initiativeCreatedItem(initiative: Initiative, viewer: User, users: User[], t: (text: string) => string): ActivitySidebarItem {
  const creator = initiative.creator?.id ? initiative.creator : viewer
  const actor = activityActor(creator, initiative.botActor, users)
  return { id: `created-${initiative.id}`, createdAt: initiative.createdAt, category: 'system', userIds: [creator.id], userNames: [actor.name], text: attributedActionText(actor, t('created the initiative'), t), actorLabel: actor.name, date: initiativeActivityDate(initiative.createdAt), icon: <ViewGlyph color={initiative.color} icon={initiative.icon || 'Initiative'}/> }
}

function InitiativeSidebar({ initiatives, initiative, initiativeUpdates, users, teams, labels, labelGroups, projects, projectUpdates, viewer, update, onCreateLabel, onTabChange }: Props & { update: (input: InitiativeMutationInput) => Promise<Initiative> }) {
  const { t } = useI18n()
  const [propertiesOpen, setPropertiesOpen] = useState(true)
  const [progressOpen, setProgressOpen] = useState(true)
  const [progressTab, setProgressTab] = useState<'health'|'status'|'leads'>('health')
  const [activityOpen, setActivityOpen] = useState(true)
  const effectiveProjects = initiativeProjectIds(initiative, initiatives)
  const linked = projects.filter(project => effectiveProjects.has(project.id))
  const projectHasUpdates = useProjectHasUpdates()
  const updateMissing = linked.filter(project => !['completed', 'canceled'].includes(project.status.type) && !projectHasUpdates(project, projectUpdates)).length
  return <aside className="li-detail-sidebar"><section><button aria-expanded={propertiesOpen} className="li-sidebar-heading" onClick={() => setPropertiesOpen(open => !open)} type="button">Properties <DisclosureTriangle open={propertiesOpen}/></button>{propertiesOpen && <dl><dt>Status</dt><dd><InitiativeProperties compact only="status" initiative={initiative} teams={teams} users={users} onUpdate={update}/></dd><dt>Priority</dt><dd><InitiativeProperties compact only="priority" initiative={initiative} teams={teams} users={users} onUpdate={update}/></dd><dt>Owner</dt><dd><InitiativeProperties compact only="owner" initiative={initiative} teams={teams} users={users} onUpdate={update}/></dd><dt>Lead team</dt><dd><InitiativeProperties compact only="leadTeam" initiative={initiative} teams={teams} users={users} onUpdate={update}/></dd><dt>Contributing teams</dt><dd><InitiativeProperties compact only="contributingTeams" initiative={initiative} teams={teams} users={users} onUpdate={update}/></dd><dt>Target date</dt><dd><InitiativeProperties compact only="target" initiative={initiative} teams={teams} users={users} onUpdate={update}/></dd><dt>Labels</dt><dd><InitiativeLabelsPicker initiative={initiative} labels={labels} labelGroups={labelGroups.filter(group => group.resourceType === 'initiative')} onCreateLabel={onCreateLabel} onUpdate={update}/></dd></dl>}</section><section><button aria-expanded={progressOpen} className="li-sidebar-heading" onClick={() => setProgressOpen(open => !open)} type="button">Progress <DisclosureTriangle open={progressOpen}/></button>{progressOpen && <div className="li-sidebar-progress"><div role="tablist">{(['health','status','leads'] as const).map(item => <button aria-selected={progressTab === item} key={item} onClick={() => setProgressTab(item)} role="tab" type="button">{titleCase(item)}</button>)}</div><ProgressBreakdown linked={linked} projectUpdates={projectUpdates} tab={progressTab} updateMissing={updateMissing}/></div>}</section><ActivitySidebarSection
    entityId={initiative.id}
    items={[...initiativeUpdates.map(item => ({ id: item.id, createdAt: item.createdAt, category: 'update' as const, userIds: [item.user.id], userNames: [item.user.displayName || item.user.name], text: t('posted an update'), date: initiativeActivityDate(item.createdAt), icon: <HealthGlyph health={item.health}/> })), initiativeCreatedItem(initiative, viewer, users, t)]}
    onSeeAll={() => onTabChange('activity')}
    open={activityOpen}
    onOpenChange={setActivityOpen}
  /><section className="li-sidebar-teams"><h3>{t('Teams')}</h3><dl><dt>{t('Lead team')}</dt><dd><InitiativeProperties compact only="leadTeam" initiative={initiative} teams={teams} users={users} onUpdate={update}/></dd><dt>{t('Contributing teams')}</dt><dd><InitiativeProperties compact only="contributingTeams" initiative={initiative} teams={teams} users={users} onUpdate={update}/></dd></dl></section></aside>
  return <aside className="li-detail-sidebar"><section><button aria-expanded={propertiesOpen} className="li-sidebar-heading" onClick={() => setPropertiesOpen(open => !open)} type="button">Properties <ChevronDown size={11}/></button>{propertiesOpen && <dl><dt>Status</dt><dd><InitiativeProperties compact only="status" initiative={initiative} teams={teams} users={users} onUpdate={update}/></dd><dt>Priority</dt><dd><InitiativeProperties compact only="priority" initiative={initiative} teams={teams} users={users} onUpdate={update}/></dd><dt>Owner</dt><dd><InitiativeProperties compact only="owner" initiative={initiative} teams={teams} users={users} onUpdate={update}/></dd><dt>Lead team</dt><dd><InitiativeProperties compact only="leadTeam" initiative={initiative} teams={teams} users={users} onUpdate={update}/></dd><dt>Contributing teams</dt><dd><InitiativeProperties compact only="contributingTeams" initiative={initiative} teams={teams} users={users} onUpdate={update}/></dd><dt>Target date</dt><dd><InitiativeProperties compact only="target" initiative={initiative} teams={teams} users={users} onUpdate={update}/></dd><dt>Labels</dt><dd><InitiativeLabelsPicker initiative={initiative} labels={labels} labelGroups={labelGroups.filter(group => group.resourceType === 'initiative')} projects={projects} onCreateLabel={onCreateLabel} onUpdate={update}/></dd></dl>}</section><section><button aria-expanded={progressOpen} className="li-sidebar-heading" onClick={() => setProgressOpen(open => !open)} type="button">Progress <ChevronDown size={11}/></button>{progressOpen && <div className="li-sidebar-progress"><div role="tablist">{(['health','status','leads'] as const).map(item => <button aria-selected={progressTab === item} key={item} onClick={() => setProgressTab(item)} role="tab" type="button">{titleCase(item)}</button>)}</div><ProgressBreakdown linked={linked} projectUpdates={projectUpdates} tab={progressTab} updateMissing={updateMissing}/></div>}</section><section><button aria-expanded={activityOpen} className="li-sidebar-heading" onClick={() => setActivityOpen(open => !open)} type="button">Activity <ChevronDown size={11}/><span onClick={event => { event.stopPropagation(); onTabChange('activity') }}>See all</span></button>{activityOpen && <div className="li-sidebar-activity"><ViewGlyph color={initiative.color} icon={initiative.icon || 'Initiative'}/><span><strong data-i18n-ignore>{viewer.displayName || viewer.name}</strong> created the initiative · {new Date(initiative.createdAt).toLocaleDateString('en', { month: 'short', day: 'numeric' })}</span></div>}</section></aside>
}

function ProgressBreakdown({ linked, projectUpdates, tab, updateMissing }: { linked: Project[]; projectUpdates: Record<string, ProjectUpdate[]>; tab: 'health'|'status'|'leads'; updateMissing: number }) {
  const projectHasUpdates = useProjectHasUpdates()
  if (!linked.length) return <span className="li-progress-empty">No projects</span>
  if (tab === 'health') {
    const counts = (['onTrack', 'atRisk', 'offTrack'] as Project['health'][]).map(value => ({ key: value, label: healthLabel(value), count: linked.filter(project => projectHasUpdates(project, projectUpdates) && project.health === value).length })).filter(item => item.count)
    return <><div className="li-progress-summary"><strong>{updateMissing}</strong><span>{updateMissing === 1 ? 'project needs an update' : 'projects need updates'}</span></div><ProgressRows rows={counts}/></>
  }
  if (tab === 'status') {
    const counts = new Map<string, { key: string; label: string; status: Project['status']; count: number }>()
    for (const { status } of linked) {
      const row = counts.get(status.name)
      if (row) row.count++
      else counts.set(status.name, { key: status.name, label: status.name, status, count: 1 })
    }
    return <ProgressRows rows={[...counts.values()]}/>
  }
  const counts = new Map<string, { key: string; label: string; count: number }>()
  for (const { lead } of linked) {
    const id = lead?.id ?? ''
    const row = counts.get(id)
    if (row) row.count++
    else counts.set(id, { key: id || 'unassigned', label: lead?.displayName || lead?.name || 'No lead', count: 1 })
  }
  return <ProgressRows entity rows={[...counts.values()]}/>
}

function ProgressRows({ rows, entity = false }: { rows: { key: string; label: string; status?: Project['status']; count: number }[]; entity?: boolean }) {
  const maximum = Math.max(...rows.map(item => item.count))
  return <div className="li-progress-rows">{rows.map(row => <div key={row.key}>{row.status ? <StatusName projectStatus={row.status}/> : <span data-i18n-ignore={entity ? '' : undefined}>{row.label}</span>}<i style={{ width: `${Math.max(8, row.count / maximum * 100)}%` }}/><small>{row.count}</small></div>)}</div>
}

function InitiativeHealthMenu({ health, onHealth }: { health: Project['health']; onHealth: (health: Project['health']) => void }) { return <DropdownMenu.Root><DropdownMenu.Trigger asChild><button className={`li-health is-${health}`} type="button"><i/>{healthLabel(health)}</button></DropdownMenu.Trigger><DropdownMenu.Portal><DropdownMenu.Content data-flow-motion="floating" className="li-menu">{(['onTrack', 'atRisk', 'offTrack'] as Project['health'][]).map(item => <DropdownMenu.Item key={item} onSelect={() => onHealth(item)}><span className={`li-update-health is-${item}`}/>{healthLabel(item)}{item === health && <Check className="li-menu-end" size={13}/>}</DropdownMenu.Item>)}</DropdownMenu.Content></DropdownMenu.Portal></DropdownMenu.Root> }

export function InlineUpdateEditor({ update, onCancel, onSave }: { update: InitiativeUpdate; onCancel: () => void; onSave: (input: { body?: string; health?: Project['health'] }) => Promise<void> }) { const [body, setBody] = useState(update.body); const [health, setHealth] = useState(update.health); const [saving, setSaving] = useState(false); return <div className="li-inline-update-editor"><InitiativeHealthMenu health={health} onHealth={setHealth}/><MentionTextField autoFocus ariaLabel="Edit initiative update" value={body} onChange={setBody} onSubmit={() => { if (body.trim() && !saving) { setSaving(true); void onSave({ body: body.trim(), health }).finally(() => setSaving(false)) } }}/><footer><button onClick={onCancel} type="button">Cancel</button><button disabled={!body.trim() || saving} onClick={() => { setSaving(true); void onSave({ body: body.trim(), health }).finally(() => setSaving(false)) }} type="button">Save</button></footer></div> }
export function InlineCommentEditor({ comment, onCancel, onSave }: { comment: Initiative['comments'][number]; onCancel: () => void; onSave: (body: string) => Promise<void> }) { const [body, setBody] = useState(comment.body); const [saving, setSaving] = useState(false); const selectionActions = useComposerSelectionActions(); return <div className="li-inline-update-editor"><MentionTextField autoFocus ariaLabel="Edit comment" selectionActions={selectionActions} value={body} onChange={setBody} onSubmit={() => { if (body.trim() && !saving) { setSaving(true); void onSave(body.trim()).finally(() => setSaving(false)) } }}/><footer><button onClick={onCancel} type="button">Cancel</button><button disabled={!body.trim() || saving} onClick={() => { setSaving(true); void onSave(body.trim()).finally(() => setSaving(false)) }} type="button">Save</button></footer></div> }

function ActivityDisplayMenu({ value, onChange }: { value: { updates: boolean; comments: boolean; activity: boolean }; onChange: (value: { updates: boolean; comments: boolean; activity: boolean }) => void }) { return <DropdownMenu.Root><DropdownMenu.Trigger asChild><button aria-label="Display options" type="button"><SlidersHorizontal size={14}/></button></DropdownMenu.Trigger><DropdownMenu.Portal><DropdownMenu.Content data-flow-motion="floating" align="end" className="li-menu"><DropdownMenu.Label>Show in activity</DropdownMenu.Label>{(['updates', 'comments', 'activity'] as const).map(property => <DropdownMenu.CheckboxItem checked={value[property]} key={property} onCheckedChange={() => onChange({ ...value, [property]: !value[property] })}>{value[property] && <Check size={12}/>} {titleCase(property)}</DropdownMenu.CheckboxItem>)}</DropdownMenu.Content></DropdownMenu.Portal></DropdownMenu.Root> }
function OverviewProjectDisplayMenu({ properties, onChange }: { properties: Set<string>; onChange: (properties: Set<string>) => void }) { return <DropdownMenu.Root><DropdownMenu.Trigger asChild><button aria-label="Display options" type="button"><SlidersHorizontal size={14}/></button></DropdownMenu.Trigger><DropdownMenu.Portal><DropdownMenu.Content data-flow-motion="floating" align="end" className="li-menu"><DropdownMenu.Label>Display properties</DropdownMenu.Label>{(['health', 'priority', 'lead', 'target', 'status'] as const).map(property => <DropdownMenu.CheckboxItem checked={properties.has(property)} key={property} onCheckedChange={() => { const next = new Set(properties); if (next.has(property)) next.delete(property); else next.add(property); onChange(next) }}>{properties.has(property) && <Check size={12}/>} {property === 'target' ? 'Target date' : titleCase(property)}</DropdownMenu.CheckboxItem>)}</DropdownMenu.Content></DropdownMenu.Portal></DropdownMenu.Root> }
function RoadmapFilterMenu({ query, health, onQuery, onHealth }: { query: string; health?: Project['health']; onQuery: (value: string) => void; onHealth: (value?: Project['health']) => void }) { return <DropdownMenu.Root><DropdownMenu.Trigger asChild><button aria-label="Add filter" type="button"><Filter size={14}/>{(query || health) && <i/>}</button></DropdownMenu.Trigger><DropdownMenu.Portal><DropdownMenu.Content data-flow-motion="floating" align="end" className="li-menu li-roadmap-filter"><div className="li-menu-search"><input autoFocus aria-label="Filter projects" placeholder="Filter projects…" value={query} onChange={event => onQuery(event.target.value)}/></div><DropdownMenu.Label>Health</DropdownMenu.Label>{(['onTrack', 'atRisk', 'offTrack', 'noUpdate'] as Project['health'][]).map(value => <DropdownMenu.Item key={value} onSelect={() => onHealth(value)}><span className={`li-update-health is-${value}`}/>{healthLabel(value)}{health === value && <Check className="li-menu-end" size={13}/>}</DropdownMenu.Item>)}{(query || health) && <><DropdownMenu.Separator/><DropdownMenu.Item onSelect={() => { onQuery(''); onHealth(undefined) }}>Clear filters</DropdownMenu.Item></>}</DropdownMenu.Content></DropdownMenu.Portal></DropdownMenu.Root> }
function RoadmapDisplayMenu({ properties, onChange }: { properties: { health: boolean; priority: boolean; lead: boolean }; onChange: (value: { health: boolean; priority: boolean; lead: boolean }) => void }) { return <DropdownMenu.Root><DropdownMenu.Trigger asChild><button aria-label="Display options" type="button"><SlidersHorizontal size={14}/></button></DropdownMenu.Trigger><DropdownMenu.Portal><DropdownMenu.Content data-flow-motion="floating" align="end" className="li-menu"><DropdownMenu.Label>Display properties</DropdownMenu.Label>{(['health', 'priority', 'lead'] as const).map(property => <DropdownMenu.CheckboxItem checked={properties[property]} key={property} onCheckedChange={() => onChange({ ...properties, [property]: !properties[property] })}>{properties[property] && <Check size={12}/>} {titleCase(property)}</DropdownMenu.CheckboxItem>)}</DropdownMenu.Content></DropdownMenu.Portal></DropdownMenu.Root> }
function ZoomMenu({ zoom, onZoom }: { zoom: TimelineZoom; onZoom: (zoom: TimelineZoom) => void }) { return <DropdownMenu.Root><DropdownMenu.Trigger asChild><button aria-label="Zoom" type="button">{zoom}<ChevronDown size={11}/></button></DropdownMenu.Trigger><DropdownMenu.Portal><DropdownMenu.Content data-flow-motion="floating" align="end" className="li-menu li-zoom-menu"><div className="li-menu-search"><input aria-label="Zoom" placeholder="Zoom"/></div>{(['Year', 'Quarter', 'Month', 'Week'] as TimelineZoom[]).map((item, index) => <DropdownMenu.Item key={item} onSelect={() => onZoom(item)}>{item}<kbd>{['Y', 'Q', 'M', 'W'][index]}</kbd>{zoom === item && <Check className="li-menu-end" size={13}/>}</DropdownMenu.Item>)}</DropdownMenu.Content></DropdownMenu.Portal></DropdownMenu.Root> }

function DeleteInitiativeDialog({ initiative, open, onOpenChange, onDelete }: { initiative: Initiative; open: boolean; onOpenChange: (open: boolean) => void; onDelete: () => Promise<void> }) { const [deleting, setDeleting] = useState(false); return <Dialog.Root onOpenChange={onOpenChange} open={open}><Dialog.Portal><Dialog.Overlay data-flow-motion="backdrop" className="li-dialog-overlay"/><Dialog.Content data-flow-motion="dialog" aria-describedby="initiative-delete-description" className="li-delete-dialog"><Dialog.Title>Delete <span data-i18n-ignore>{initiative.name}</span>?</Dialog.Title><Dialog.Description id="initiative-delete-description">Projects will not be deleted or archived. Deleted initiatives can be restored from Recently deleted for 30 days.</Dialog.Description><footer><Dialog.Close asChild><button type="button">Cancel</button></Dialog.Close><button autoFocus disabled={deleting} onClick={() => { setDeleting(true); void onDelete().finally(() => setDeleting(false)) }} type="button">Delete</button></footer></Dialog.Content></Dialog.Portal></Dialog.Root> }

function StoredViewEditDialog({ view, open, onOpenChange, onSave }: { view?: InitiativeStoredView; open: boolean; onOpenChange: (open: boolean) => void; onSave: (view: InitiativeStoredView) => Promise<void> }) {
  const [name, setName] = useServerDraft(view?.name ?? '', 'until-close')
  const [description, setDescription] = useServerDraft(view?.description ?? '', 'until-close')
  const [icon, setIcon] = useServerDraft(view?.icon ?? 'CustomView')
  const [color, setColor] = useServerDraft(view?.color ?? '#8a8f98')
  const [saving, setSaving] = useState(false)
  if (!view) return null
  const save = async () => {
    if (saving) return
    const nextName = name.trim() || view.name
    if (nextName === view.name.trim() && description.trim() === view.description.trim() && icon === view.icon && color.toLowerCase() === view.color.toLowerCase()) return onOpenChange(false)
    setSaving(true)
    try {
      await onSave({ ...view, icon, color, name: nextName, description: description.trim(), slugId: `${slugifyView(nextName)}-${view.id.replaceAll('-', '').slice(-12)}` })
    } catch {
      // The request reports the error. Keep the form available for retry.
    } finally { setSaving(false) }
  }
  return <Dialog.Root onOpenChange={onOpenChange} open={open}><Dialog.Portal><Dialog.Overlay data-flow-motion="backdrop" className="li-dialog-overlay"/><Dialog.Content data-flow-motion="dialog" onEscapeKeyDown={event => { if (event.isComposing) event.preventDefault() }} aria-describedby="initiative-view-edit-description" className="li-link-dialog li-stored-view-dialog"><Dialog.Title>Edit view</Dialog.Title><Dialog.Description className="sr-only" id="initiative-view-edit-description">Change the view name, description, icon, or color.</Dialog.Description><div><ViewIconPicker disabled={saving} color={color} icon={icon} onChange={next => { setIcon(next.icon); setColor(next.color) }}/><input readOnly={saving} aria-label="View name" autoFocus value={name} onChange={event => setName(event.target.value)} onKeyDown={event => { if (!event.nativeEvent.isComposing && (event.metaKey || event.ctrlKey) && event.key === 'Enter') void save() }}/></div><label><span>Description</span><input readOnly={saving} aria-label="View description" value={description} onChange={event => setDescription(event.target.value)}/></label><footer><Dialog.Close asChild><button disabled={saving} type="button">Cancel</button></Dialog.Close><button disabled={!name.trim() || saving} onClick={() => void save()} type="button">Save</button></footer></Dialog.Content></Dialog.Portal></Dialog.Root>
}

function StoredViewDeleteDialog({ view, open, onOpenChange, onDelete }: { view?: InitiativeStoredView; open: boolean; onOpenChange: (open: boolean) => void; onDelete: () => Promise<void> }) {
  const [deleting, setDeleting] = useState(false)
  if (!view) return null
  return <Dialog.Root onOpenChange={next => { onOpenChange(next); if (!next) setDeleting(false) }} open={open}><Dialog.Portal><Dialog.Overlay data-flow-motion="backdrop" className="li-dialog-overlay"/><Dialog.Content data-flow-motion="dialog" aria-describedby="initiative-view-delete-description" className="li-delete-dialog"><Dialog.Title>Delete the view “<span data-i18n-ignore>{view.name}</span>”?</Dialog.Title><Dialog.Description className="sr-only" id="initiative-view-delete-description">This saved initiative view will be permanently deleted.</Dialog.Description><footer><Dialog.Close asChild><button disabled={deleting} type="button">Cancel</button></Dialog.Close><button autoFocus disabled={deleting} onClick={() => { setDeleting(true); void onDelete().finally(() => setDeleting(false)) }} type="button">Delete view</button></footer></Dialog.Content></Dialog.Portal></Dialog.Root>
}

function InitiativeEditableText({ value, placeholder, label, className, onCommit, allowEmpty }: { allowEmpty?: boolean; value: string; placeholder?: string; label: string; className: string; onCommit: (value: string) => Promise<unknown> }) {
  const input = useBlurText(value, onCommit, { allowEmpty, blurOnEnter: true, escape: 'save' })
  return <input aria-label={label} className={className} placeholder={placeholder} {...input}/>
}
export function EditableArea({ value, placeholder, label, onCommit, selectionActions, editorRef }: { value: string; placeholder?: string; label: string; onCommit: (value: string) => Promise<unknown>; selectionActions?: DescriptionSelectionActions; editorRef?: (editor: Editor | null) => void }) {
  const draft = useBlurDraft(value, onCommit, text => text, undefined, 'description')
  return <MentionTextField ariaLabel={label} className="li-description-field" editorRef={editorRef} placeholder={placeholder} selectionActions={selectionActions} {...draft}/>
}
/** The initiative description: selecting text offers "Ask agent" and "Create issue from selection", as in an issue description. */
export function InitiativeDescriptionField({ initiative, workspace, data, onComment, ...field }: { initiative: Pick<Initiative, 'id' | 'name' | 'slugId'>; workspace: string; data?: BootstrapData; value: string; placeholder?: string; label: string; onCommit: (value: string) => Promise<unknown>; editorRef?: (editor: Editor | null) => void; /** "Comment" on the selection toolbar: starts an inline comment thread. */ onComment?: DescriptionSelectionActions['onComment'] }) { const { actions, panels } = useEntityDescriptionSelectionActions({ entity: { kind: 'initiative', id: initiative.id, name: initiative.name, href: initiativePath(workspace, initiative) }, data, onComment }); return <><EditableArea {...field} selectionActions={actions}/>{panels}</>}
function healthLabel(value: Project['health']) { return ({ onTrack: 'On track', atRisk: 'At risk', offTrack: 'Off track', noUpdate: 'No updates' } as const)[value] }
function roadmapDates(project: Project) {
  const start = project.startDate ? new Date(`${project.startDate}T00:00:00`) : new Date()
  const target = project.targetDate ? new Date(`${project.targetDate}T00:00:00`) : new Date(start.getFullYear(), start.getMonth() + 2, start.getDate())
  return { start, target }
}
function roadmapPosition(project: Project, origin: Date, monthWidth: number) {
  const { start, target } = roadmapDates(project)
  const pixels = (date: Date) => (+date - +origin) / 86400000 / 30.44 * monthWidth
  return { left: 315 + Math.max(0, pixels(start)), width: Math.max(90, pixels(target) - pixels(start)) }
}
function isoRoadmapDate(date: Date) { return `${date.getFullYear()}-${String(date.getMonth() + 1).padStart(2, '0')}-${String(date.getDate()).padStart(2, '0')}` }
/** The new project is stored with its link to this initiative, and with those of its template. */
function newProjectInitiatives(draft: NewProjectDraft, initiative: Initiative, initiatives: Initiative[]) { return [...new Set([initiative.id, ...draft.initiativeIds.filter(id => initiatives.some(item => item.id === id))])] }
function projectDraftMutation(draft: NewProjectDraft, projects: Project[], statuses: ProjectStatus[]): ProjectCreateInput { return { templateId: draft.templateId, color: draft.color, description: draft.description, icon: draft.icon, leadId: draft.leadId, memberIds: draft.memberIds, labelIds: draft.labelIds, dependencyIds: draft.dependencyIds, dependencyRelations: draft.dependencyRelations, milestones: draft.milestones, milestoneDetails: draft.milestoneDetails, name: draft.name, priority: Math.max(0, ['No priority', 'Urgent', 'High', 'Medium', 'Low'].indexOf(draft.priority)), startDate: draft.startDate, startDateResolution: draft.startDateResolution, statusId: statuses.find(status => status.name === draft.status)?.id ?? projects.find(project => project.status.name === draft.status)?.status.id, summary: draft.summary, targetDate: draft.targetDate, targetDateResolution: draft.targetDateResolution, teamIds: draft.teamIds } }
function useStoredBoolean(key: string, fallback: boolean) { const [value, setValue] = useState(() => localStorage.getItem(key) === null ? fallback : localStorage.getItem(key) === 'true'); const update = (next: boolean | ((current: boolean) => boolean)) => setValue(current => { const resolved = typeof next === 'function' ? next(current) : next; localStorage.setItem(key, String(resolved)); return resolved }); return [value, update] as const }
function slugifyView(value: string) { return value.normalize('NFKC').toLowerCase().replace(/[^\p{L}\p{N}]+/gu, '-').replace(/^-+|-+$/g, '').slice(0, 64) || 'view' }
function savedViewMatchesInitiative(view: SavedView, initiativeId: string) { return view.resource === 'initiativeProjects' && Array.isArray(view.filters) && view.filters.some(item => { if (!item || typeof item !== 'object') return false; const filter = item as { field?: unknown; values?: unknown }; return filter.field === 'initiative' && Array.isArray(filter.values) && filter.values.includes(initiativeId) }) }
function initiativeViewFromSavedView(view: SavedView): InitiativeStoredView {
  const display = view.display ?? {}
  const rawProperties = display.properties && typeof display.properties === 'object' ? display.properties as Record<string, unknown> : {}
  const zoom = ['Year', 'Quarter', 'Month', 'Week'].includes(String(display.zoom)) ? display.zoom as TimelineZoom : 'Year'
  const health = ['onTrack', 'atRisk', 'offTrack', 'noUpdate'].includes(String(display.health)) ? display.health as Project['health'] : undefined
  return { ...view, icon: view.icon || 'CustomView', color: view.color || '#8a8f98', slugId: typeof display.slugId === 'string' && display.slugId ? display.slugId : `${slugifyView(view.name)}-${view.id.replaceAll('-', '').slice(-12)}`, zoom, query: typeof display.query === 'string' ? display.query : '', health, properties: { health: rawProperties.health !== false, priority: rawProperties.priority !== false, lead: rawProperties.lead !== false } }
}
function initiativeViewMutation(initiativeId: string, view: InitiativeViewDraft): SavedViewMutationInput {
  const slugId = view.slugId || `${slugifyView(view.name)}-${crypto.randomUUID().replaceAll('-', '').slice(0, 12)}`
  return { name: view.name, description: view.description, icon: view.icon, color: view.color, favorite: view.favorite, resource: 'initiativeProjects', scope: 'workspace', view: 'all', filters: [{ field: 'initiative', operator: 'is', values: [initiativeId] }], display: { slugId, zoom: view.zoom, query: view.query, health: view.health ?? '', properties: view.properties } }
}
