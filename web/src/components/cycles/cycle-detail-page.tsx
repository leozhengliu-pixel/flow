import { RowMenuContext, useReloadMenus } from '@/components/property/use-property-command'
import { useStableCallback } from '@/hooks/use-latest-ref'
import { useBulkChoices } from '@/lib/issue-label-choices'
import * as Dialog from '@radix-ui/react-dialog'
import * as Popover from '@radix-ui/react-popover'
import { FilePlus2, Link2, Plus, Search, Star, Trash2 } from 'lucide-react'
import { useCallback, useEffect, useMemo, useRef, useState, type ReactNode } from 'react'
import { toast } from '@/lib/toast'
import { refreshAfterConfirmedWrite } from '@/lib/confirmed-write'
import { useResetOnChange } from '@/hooks/use-reset-on-change'
import { teamWorkflowStates } from '@/lib/team-workflow'

import { IssueBoard } from '@/components/issue-explorer/issue-board'
import { useRowPickerOptions } from '@/components/issue-explorer/use-row-picker-options'
import { applyExplorerFilters, createExplorerRowCache, executeExplorerBulkAction, explorerBoardGroupUpdate, explorerBulkOptions, explorerFilterOptions, explorerPropertyOptions, explorerUpdateForProperty, issueToExplorerRow, ISSUE_FILTER_LABELS } from '@/components/issue-explorer/issue-explorer-model'
import { buildIssueGroups, groupSummaries, labelGroupOptions, type LabelGroupOption } from '@/components/issue-explorer/issue-grouping'
import { useScopedIssueRecords } from '@/hooks/use-scoped-issue-records'
import { MyIssuesBulkActionBar } from '@/components/my-issues/my-issues-bulk-action-bar'
import { IssueRowActionsProvider } from '@/components/my-issues/issue-row-actions'
import { useMyIssuesSelection } from '@/components/my-issues/use-my-issues-state'
import { defaultMyIssuesDisplayOptions, issueDisplayEqual } from '@/components/my-issues/my-issues-display-defaults'
import { MyIssuesDisplayMenu } from '@/components/my-issues/my-issues-display-menu'
import { MyIssuesFilterMenu } from '@/components/my-issues/my-issues-filter-menu'
import { FilterIcon as Filter, InsightsIcon as BarChart3, SidebarIcon as PanelRight } from '@/components/ui/view-action-icons'
import { SelectControl } from '@/components/ui/select-control'
import { usePropertyCommand } from '@/components/property/use-property-command'
import { toggleFilterOption, type MyIssuesAppliedFilter } from '@/components/my-issues/my-issues-filter-types'
import { MyIssuesList, type MyIssuesContextAction, type MyIssuesCreateContext, type MyIssuesEditableProperty, type MyIssuesRowData } from '@/components/my-issues/my-issues-list'
import { CycleIcon } from '@/components/issue/issue-icons'
import { ViewGlyph } from '@/components/views/view-icon-picker'
import { ContentViewContainer, ContentViewHeader, ContentViewHeaderBreadcrumb, ContentViewHeaderFavoriteActionButton, ContentViewSubheader, ToolbarButtonsNavigation } from '@/components/content-view'
import type { MyIssuesDisplayOptions, MyIssuesFilterKey } from '@/components/my-issues/my-issues-surface'
import { createCycleResource, createDocument, deleteCycleResource } from '@/lib/api'
import { cyclePath, documentPath, teamCyclesPath } from '@/lib/app-routes'
import { useI18n } from '@/i18n/i18n'
import type { BootstrapData, Cycle, CycleMutationInput, Issue, IssueUpdateInput, Team } from '@/types/flow'
import { CycleActions } from './cycle-menus'
import { CycleGraph } from './cycle-graph'
import { CycleProgress } from './cycle-progress'
import { useCycleGraph } from './use-cycle-graph'
import type { CycleGraphData } from '@/lib/api'
import { cycleMembers, cycleStats, cycleStatusText, formatCycleDay } from './cycle-model'
import { CyclePlanning } from './cycle-planning'
import { recurrenceDate } from '@/lib/recurrence'
import { resolvedTeamSettings } from '@/lib/team-hierarchy'
import { usePhoneLayout } from '@/hooks/use-phone-layout'
import { LoadingContainer } from '@/components/ui/loading-caret'
import { MyIssuesListError } from '@/components/my-issues/my-issues-list'

import './cycles.css'
import './cycle-panel.css'

export function CycleDetailPage({cycle,team,data,onBack,onUpdateCycle,onStartCycle,onUpdateIssue,renderIssuePreview,onOpenSidebar,onCreateIssue,onReload,onNavigate}:{cycle:Cycle;team:Team;data:BootstrapData;onBack:()=>void;onUpdateCycle:(input:CycleMutationInput)=>Promise<unknown>;onStartCycle:()=>Promise<unknown>;onUpdateIssue:(issue:Issue,input:IssueUpdateInput)=>Promise<unknown>;renderIssuePreview?:(issue:Issue,onClose:()=>void)=>ReactNode;onOpenSidebar:()=>void;onCreateIssue:(context?:MyIssuesCreateContext)=>void;onReload:()=>Promise<void>;onNavigate:(path:string)=>void}){
  const phone=usePhoneLayout(), {t,formatDate}=useI18n(),[panel,setPanel]=useState<'details'|'insights'|null>(()=>phone?null:'details'),[display,setDisplayState]=useState<MyIssuesDisplayOptions>(()=>readCycleDisplay(`${data.workspace.urlKey}:cycle-view:${team.id}:display`)),[filters,setFilters]=useState<MyIssuesAppliedFilter[]>([]),[previewId,setPreviewId]=useState<string>()
  useEffect(()=>{const key=(event:KeyboardEvent)=>{if((event.metaKey||event.ctrlKey)&&event.key.toLowerCase()==='i'){event.preventDefault();setPanel(value=>value==='details'?null:'details')}};addEventListener('keydown',key);return()=>removeEventListener('keydown',key)},[])
  const members = useMemo(() => cycleMembers({ users: data.users, teamMembers: data.teamMembers }, team.id), [data.users, data.teamMembers, team.id])
  const teamCycles=useMemo(()=>data.cycles.filter(item=>item.teamId===team.id),[data.cycles,team.id])
  const displayKey=`${data.workspace.urlKey}:cycle-view:${team.id}:display`
  const setDisplay=(next:MyIssuesDisplayOptions|((current:MyIssuesDisplayOptions)=>MyIssuesDisplayOptions))=>setDisplayState(current=>{const value=typeof next==='function'?next(current):next;try{localStorage.setItem(displayKey,JSON.stringify({...value,properties:[...value.properties]}))}catch{/* best-effort */}return value})
  // The reference app forces completed cycles to a list with every completed issue shown.
  const effectiveDisplay=useMemo<MyIssuesDisplayOptions>(()=>cycle.status==='completed'?{...display,layout:'list',completedWindow:'all'}:display,[cycle.status,display])
  const cyclePredicate=useCallback((issue:Issue)=>issue.cycleId===cycle.id&&!issue.archivedAt&&issue.team.id===team.id,[cycle.id,team.id])
  const cycleQuery=useMemo(()=>({teamId:team.id,archived:'false' as const,filter:{field:'cycle',operator:'in',values:[cycle.id]}}),[cycle.id,team.id])
  const {issues:allCycleIssues,loading,error,retry}=useScopedIssueRecords(data,cycleQuery,cyclePredicate)
  const menus = useReloadMenus(JSON.stringify([data.viewer.id, data.workspace.id, displayKey, cycleQuery, filters, effectiveDisplay.layout]), loading)
  const cycleIssues=useMemo(()=>applyExplorerFilters(allCycleIssues,filters,data),[allCycleIssues,filters,data])
  const graphKey=useMemo(()=>allCycleIssues.map(issue=>JSON.stringify([
    issue.id, issue.state.id, issue.state.type, issue.estimate, issue.pendingEstimate, issue.statusChangedAt, issue.startedAt, issue.completedAt, issue.canceledAt,
    issue.assignee?.id, issue.project?.id, issue.labels.map(label=>label.id)])).sort().join('|'),[allCycleIssues])
  const {timezone,estimateType,estimateAllowZero,estimateCountUnestimated}=resolvedTeamSettings(data.teamSettings,team.id)??{}
  const day=recurrenceDate(undefined,timezone||'UTC').getTime()
  const {graph}=useCycleGraph(panel && !loading && !error ? cycle.id : undefined,JSON.stringify([cycle.startsAt,cycle.endsAt,day,timezone,estimateType,estimateAllowZero,estimateCountUnestimated])+graphKey)
  const teamStates=useMemo(()=>teamWorkflowStates(data,team.id),[data,team.id])
  const estimateSettingsFor=useCallback((teamId:string)=>resolvedTeamSettings(data.teamSettings,teamId),[data.teamSettings])
  const [cycleRows] = useState(() => createExplorerRowCache())
  const rows = useMemo(() => data.issueCollectionPaged
    ? cycleRows(cycleIssues, { ...data, issues: allCycleIssues })
    : cycleIssues.map(issue => issueToExplorerRow(issue, data.workspace.urlKey, allCycleIssues, data)),
  [allCycleIssues, cycleIssues, cycleRows, data])
  const groups=useMemo(()=>buildIssueGroups(rows,effectiveDisplay,{data,states:teamStates.length?teamStates:data.states}),[rows,effectiveDisplay,data,teamStates])
  const { pickerOptions: propertyOptions, rowOptions } = useRowPickerOptions(data, allCycleIssues)
  const stats=useMemo(()=>cycleStats(cycle,allCycleIssues,estimateSettingsFor(team.id)),[cycle,allCycleIssues,estimateSettingsFor,team.id])
  const start=formatCycleDay(cycle.startsAt,formatDate),end=formatCycleDay(cycle.endsAt,formatDate),earliestUpcoming=[...data.cycles].filter(item=>item.teamId===team.id&&item.status==='upcoming').sort((a,b)=>a.startsAt.localeCompare(b.startsAt))[0]?.id,derivedStatus=cycle.status==='upcoming'&&cycle.id!==earliestUpcoming?'planned':cycle.status
  const bulkChoices=useBulkChoices(), latestBulk=useRef(0)
  const selection=useMyIssuesSelection(groups)
  const issuesById=new Map([...allCycleIssues,...data.issues].map(issue=>[issue.id,issue]))
  const preview=previewId ? issuesById.get(previewId) : undefined
  const updateById=async(id:string,input:IssueUpdateInput)=>{const issue=issuesById.get(id);if(!issue)throw new Error('Issue not found');await onUpdateIssue(issue,input);return issuesById.get(id)??issue}
  const updateProperty=async(row:MyIssuesRowData,property:MyIssuesEditableProperty,value:string|string[])=>{const input=explorerUpdateForProperty(property,value);if(input)await updateById(row.id,input).catch(()=>undefined)}
  const moveIssue=(row:MyIssuesRowData,source:string,targetGroupId:string,targetIndex:number)=>{const target=groups.find(group=>group.id===targetGroupId);const others=target?.issues.filter(issue=>issue.id!==row.id)??[];const sortOrder=targetIndex===0?(others[0]?.sortOrder??1)-1:targetIndex>=others.length?(others.at(-1)?.sortOrder??0)+1:((others[targetIndex-1]?.sortOrder??0)+(others[targetIndex]?.sortOrder??0))/2;void updateById(row.id,{sortOrder,...(source===targetGroupId?{}:explorerBoardGroupUpdate(row,effectiveDisplay.grouping,targetGroupId,data,effectiveDisplay.labelGroupId))}).catch(error=>toast.error(error instanceof Error?error.message:t('Could not update issue')))}
  const openRow=(row:MyIssuesRowData)=>setPreviewId(row.id)
  const contextAction=(row:MyIssuesRowData,action:MyIssuesContextAction)=>{const url=`${location.origin}${row.href??''}`;if(action==='copy'||action==='copyUrl')void navigator.clipboard.writeText(url);else if(action==='copyId')void navigator.clipboard.writeText(row.identifier);else if(action==='copyTitle')void navigator.clipboard.writeText(row.title)}
  const workspace = data.workspace.urlKey
  const navigate = useStableCallback(onNavigate)
  const back = useStableCallback(onBack)
  const updateCycle = useStableCallback(onUpdateCycle)
  const navigation = useMemo(() => <>
    <ContentViewHeaderBreadcrumb separator={<span aria-hidden="true" className="cycle-crumb-separator">›</span>} items={[{id:'team',label:<span data-i18n-ignore>{team.name}</span>,href:`/${workspace}/team/${team.key}/overview`,icon:<ViewGlyph color={team.color} icon={team.icon || 'Team'} />,onClick:()=>navigate(`/${workspace}/team/${team.key}/overview`)},{id:'cycles',label:t('Cycles'),href:teamCyclesPath(workspace,team.key),onClick:back},{id:'cycle',current:true,label:<CycleSwitcher cycle={cycle} cycles={teamCycles} workspace={workspace} team={team} onNavigate={navigate}/>}]}/>
    <ContentViewHeaderFavoriteActionButton favorited={cycle.favorite} favoriteLabel={t('Add to favorites')} unfavoriteLabel={t('Remove from favorites')} onClick={()=>void updateCycle({favorite:!cycle.favorite})}/>
  </>, [workspace, team, teamCycles, cycle, navigate, back, updateCycle, t])
  return <IssueRowActionsProvider value={{data,issuesById,onUpdateIssue:updateById,onCreateIssue:onCreateIssue?(context=>onCreateIssue(context)):undefined}}><ContentViewContainer framed inset="tall" className="flow-cycle-detail" data-i18n-ignore-attributes aria-label={cycle.name}><div className="flow-cycle-header" data-cycle-detail-header><ContentViewHeader compact={phone} onOpenSidebar={onOpenSidebar}>{navigation}<CycleActions cycle={cycle} cycles={teamCycles} members={members} onUpdate={onUpdateCycle} onStart={onStartCycle} onReload={onReload} canonicalPath={cyclePath(data.workspace.urlKey,team.key,cycle)} capacityUnit={stats.estimates?'points':'issues'} detail/></ContentViewHeader><ContentViewSubheader borderless start={<span className="flow-cycle-count">{!loading&&!error&&`${allCycleIssues.length} ${t(allCycleIssues.length===1?'issue':'issues')}`}</span>} end={<ToolbarButtonsNavigation className="flow-cycle-toolbar"><CycleFilter filters={filters} issues={allCycleIssues} data={data} onChange={setFilters}/><CycleDisplay display={effectiveDisplay} groups={groupSummaries(groups)} labelGroupOptions={labelGroupOptions(data)} onChange={setDisplay} onReset={()=>setDisplay(defaultCycleDisplay())} extraActions={phone?<button className="cycle-display-insights" type="button" onClick={()=>setPanel(value=>value==='insights'?null:'insights')}><BarChart3/><span>{t('Insights')}</span></button>:undefined}/><button type="button" className={`ui-pill ${panel==='insights'?'active':''}`} data-cycle-insights="" aria-label={t(panel==='insights'?'Close cycle insights':'Open cycle insights')} aria-expanded={panel==='insights'} onClick={()=>setPanel(value=>value==='insights'?null:'insights')}><BarChart3/></button><button type="button" className={`ui-pill ${panel==='details'?'active':''}`} aria-label={t(panel==='details'?'Close cycle details':'Open cycle details')} aria-expanded={panel==='details'} onClick={()=>setPanel(value=>value==='details'?null:'details')}><PanelRight/></button></ToolbarButtonsNavigation>}/></div><div className={`flow-cycle-body ${panel?'has-panel':''}`}><section className="flow-cycle-main">{loading?<LoadingContainer loading label="Loading issues"/>:error?<MyIssuesListError message={error} onRetry={retry}/>:allCycleIssues.length?<div className="flow-cycle-issues"><RowMenuContext value={menus}>{effectiveDisplay.layout!=='board'?<MyIssuesList displayProperties={effectiveDisplay.properties} groups={groups.filter(group=>!effectiveDisplay.hiddenGroupIds.includes(group.id))} nestedSubIssues={effectiveDisplay.nestedSubIssues} propertyOptions={propertyOptions} selectedIds={selection.selectedIds} onCreateIssue={group=>onCreateIssue({...group.createContext,cycleId:cycle.id,teamId:team.id})} onOpenIssue={openRow} onContextAction={contextAction} onPropertyChange={updateProperty} onSelectIssue={selection.selectIssue}/>:<IssueBoard groups={groups} showEmptyGroups={effectiveDisplay.showEmptyGroups} hiddenGroupIds={effectiveDisplay.hiddenGroupIds} properties={effectiveDisplay.properties} propertyOptions={propertyOptions} selectedIds={selection.selectedIds} onCreateIssue={group=>onCreateIssue({...group.createContext,cycleId:cycle.id,teamId:team.id})} onHideGroup={groupId=>setDisplay(current=>({...current,hiddenGroupIds:[...new Set([...current.hiddenGroupIds,groupId])]}))} onShowGroup={groupId=>setDisplay(current=>({...current,hiddenGroupIds:current.hiddenGroupIds.filter(id=>id!==groupId)}))} onMove={moveIssue} onOpenIssue={openRow} onPropertyChange={updateProperty} onSelectIssue={selection.selectIssue}/>}</RowMenuContext></div>:<CycleEducation cycle={cycle} onCreateIssue={()=>onCreateIssue({cycleId:cycle.id,teamId:team.id})}/>}</section>{phone&&panel&&<div aria-hidden="true" className="flow-cycle-scrim" onClick={()=>setPanel(null)}/>}{panel==='details'&&<aside className="flow-cycle-panel details"><div className="cycle-details-card"><div className="cycle-panel-head"><div className="cycle-panel-chips"><span className={`cycle-panel-status is-${derivedStatus}`}>{t(cycleStatusText(derivedStatus))}</span><span className="cycle-panel-dates"><span>{start.label}</span><svg aria-hidden="true" viewBox="0 0 14 14"><path d="M3.25 7h7.5M7.75 3.9 10.85 7l-3.1 3.1" fill="none" stroke="currentColor" strokeLinecap="round" strokeLinejoin="round" strokeWidth="1.25"/></svg><span className="cycle-panel-date-end">{end.label}</span></span></div><div className="cycle-panel-heading"><CycleIcon cycle={cycle} progress={graph?(graph.summary.scope?Math.round(graph.summary.completed/graph.summary.scope*100):0):stats.scope?Math.round(stats.completed/stats.scope*100):0}/><h2 data-i18n-ignore>{cycle.name}</h2><button className="cycle-panel-favorite" role="switch" aria-label={t(cycle.favorite?'Remove from favorites':'Add to favorites')} aria-checked={cycle.favorite} onClick={()=>void onUpdateCycle({favorite:!cycle.favorite})}><Star fill={cycle.favorite?'currentColor':'none'}/></button><CycleActions cycle={cycle} cycles={teamCycles} members={members} onUpdate={onUpdateCycle} onStart={onStartCycle} onReload={onReload} canonicalPath={cyclePath(data.workspace.urlKey,team.key,cycle)} capacityUnit={stats.estimates?'points':'issues'}/></div>{graph?.truncated && <small role="status">{t('Progress is limited to 10,000 issues')}</small>}<CycleResources cycle={cycle} data={data} onReload={onReload} onNavigate={onNavigate}/></div>{graph&&cycle.status!=='upcoming'&&<CycleProgress cycle={cycle} graph={graph} issues={allCycleIssues} stats={stats} settingsFor={estimateSettingsFor}/>}<CyclePlanning cycle={cycle} issues={allCycleIssues} stats={stats} settingsFor={estimateSettingsFor} breakdown={!(graph&&cycle.status!=='upcoming')}/></div></aside>}{panel==='insights'&&<CycleInsights cycle={cycle} graph={graph} onUpdate={onUpdateCycle}/>}</div>{preview&&renderIssuePreview?.(preview,()=>setPreviewId(undefined))}<MyIssuesBulkActionBar selectedIssues={selection.selectedIssues} destructiveActions={['archive']} actionOptions={action=>explorerBulkOptions(action,rowOptions(),{data,teamIds:selection.selectedIssues.map(issue=>issue.teamId)})} onAction={(action,rows,value)=>{const submission=++latestBulk.current;const finish=(failed?:Iterable<string>)=>{if(submission===latestBulk.current)selection.finishBulk(failed)};if(bulkChoices(action,rows,value,finish))return;void executeExplorerBulkAction({action,ids:selection.selectedIssues.map(issue=>issue.id),value,data,issuesById,onUpdateIssue:updateById,onUpdateIssues:(ids,input)=>Promise.all(ids.map(id=>updateById(id,input)))}).then(result=>{if(result!==null)finish()})}} onClear={selection.clearSelection}/></ContentViewContainer></IssueRowActionsProvider>
}

function CycleSwitcher({cycle,cycles,workspace,team,onNavigate}:{cycle:Cycle;cycles:Cycle[];workspace:string;team:Team;onNavigate:(path:string)=>void}){const{t,formatDate}=useI18n(),[open,setOpen]=useState(false),cycleOptions=cycles.filter(item=>item.id!==cycle.id).sort((a,b)=>b.startsAt.localeCompare(a.startsAt)).map(item=>({id:item.id,label:item.name})),nextUpcomingId=[...cycles].filter(item=>item.status==='upcoming').sort((a,b)=>a.startsAt.localeCompare(b.startsAt))[0]?.id,command=usePropertyCommand({open,options:cycleOptions,onOpenChange:setOpen,onSelect:option=>{const next=cycles.find(item=>item.id===option.id);if(next)onNavigate(cyclePath(workspace,team.key,next))}});const{inputRef:searchInputRef}=command;return <Popover.Root open={open} onOpenChange={setOpen}><Popover.Trigger asChild><button className="cycle-switcher" aria-label={t('Open cycle')}><span className="cycle-switcher-play" aria-hidden="true"><svg viewBox="0 0 16 16"><circle transform="rotate(-54.26075591453578 6.25 6.25)" cx="8" cy="8" r="6.25" fill="none" stroke="currentColor" strokeWidth="1.5" strokeDasharray="39.269908169872416px" strokeDashoffset="5.357544031041707px"/><circle transform="rotate(-76 6.25 6.25)" cx="8" cy="8" r="6.25" fill="none" stroke="lch(48% 59.31 288.43)" strokeWidth="1.5" strokeDasharray="39.269908169872416px" strokeDashoffset="39.91236413883px"/><path d="M6.95588 5.28329L10.6901 7.43926C11.0235 7.63171 11.0235 8.11283 10.6901 8.30528L6.95588 10.4612C6.62255 10.6537 6.20588 10.4131 6.20588 10.0282L6.20588 5.71631C6.20588 5.33141 6.62255 5.09084 6.95588 5.28329Z"/></svg></span><strong data-i18n-ignore>{cycle.name}</strong><span className="cycle-switcher-chevron" aria-hidden="true"><svg viewBox="0 0 13 9"><path d="M10.1611 0.314094L5.99463 4.48054L1.82819 0.314094C1.4094 -0.104698 0.732886 -0.104698 0.314094 0.314094C-0.104698 0.732886 -0.104698 1.4094 0.314094 1.82819L5.24295 6.75705C5.66175 7.17584 6.33825 7.17584 6.75705 6.75705L11.6859 1.82819C12.1047 1.4094 12.1047 0.732886 11.6859 0.314094C11.2671 -0.0939598 10.5799 -0.104698 10.1611 0.314094Z"/></svg></span></button></Popover.Trigger><Popover.Portal><Popover.Content data-flow-motion="floating" className="cycle-switcher-menu" align="start" sideOffset={4} onKeyDown={command.onKeyDown}><label><Search/><input ref={searchInputRef} autoFocus type="search" aria-label={t('Open cycle…')} placeholder={t('Open cycle…')} value={command.query} onChange={event=>command.onQueryChange(event.target.value)}/></label><div role="listbox">{command.filteredOptions.map(option=>{const item=cycles.find(value=>value.id===option.id)!;const start=formatCycleDay(item.startsAt,formatDate),end=formatCycleDay(item.endsAt,formatDate);return <button role="option" aria-selected={command.activeId===option.id} key={option.id} onPointerMove={()=>command.setActiveId(option.id)} onFocus={()=>command.setActiveId(option.id)} onClick={()=>command.choose(option)}><CycleIcon cycle={item} nextUpcomingId={nextUpcomingId}/><strong data-i18n-ignore>{item.name}</strong><small>{start.label} - {end.label}</small></button>})}</div></Popover.Content></Popover.Portal></Popover.Root>}

function CycleEducation({cycle,onCreateIssue}:{cycle:Cycle;onCreateIssue:()=>void}){const{t}=useI18n();return <div className="cycle-education"><CycleEmptyMark/><strong data-i18n-ignore>{cycle.name}</strong><p>{t('Cycles are time-based intervals to help your team focus on a predefined set of work.')}</p><p>{t('Track capacity, scope, and progress as issues are added, and as the cycle progresses.')}</p><div><button onClick={onCreateIssue}>{t('Create new issue')}<kbd>C</kbd></button><a href="https://flow.app/docs/cycles" target="_blank" rel="noreferrer">{t('Documentation')}</a></div></div>}

function CycleEmptyMark(){return <svg className="cycle-empty-mark" viewBox="0 0 123 108" aria-hidden="true"><path className="cycle-empty-shadow" d="M52 36.19 83.47 50.5c.87.4 2.33-2.65 2.82-2v5.75a3.5 3.5 0 0 1-.79 2.13c-.5.65-1.24 1.2-2.11 1.58l-31.46 13.8a7.77 7.77 0 0 1-6.03.06 5.51 5.51 0 0 1-2.22-1.6 3.52 3.52 0 0 1-.8-2.2V39.9c0-.78.28-1.55.82-2.22a5.54 5.54 0 0 1 2.25-1.6 7.8 7.8 0 0 1 6.07.1Z"/><path className="cycle-empty-play" d="M52 30.19 83.47 44.5c.87.4 1.59.95 2.08 1.6.5.66.75 1.4.74 2.15a3.5 3.5 0 0 1-.79 2.13c-.5.65-1.24 1.2-2.11 1.58l-31.46 13.8a7.77 7.77 0 0 1-6.03.06 5.51 5.51 0 0 1-2.22-1.6 3.52 3.52 0 0 1-.8-2.2V33.9c0-.78.28-1.55.82-2.22a5.54 5.54 0 0 1 2.25-1.6 7.8 7.8 0 0 1 6.07.1Z"/><circle className="cycle-empty-orbit" cx="61.5" cy="54" r="53"/></svg>}

function CycleResources({ cycle, data, onReload, onNavigate }: { cycle: Cycle; data: BootstrapData; onReload: () => Promise<void>; onNavigate: (path: string) => void }) {
  const { t } = useI18n()
  const [linkOpen, setLinkOpen] = useState(false)
  const [url, setURL] = useState('')
  const [title, setTitle] = useState('')
  const [busy, setBusy] = useState(false)
  const [resources, setResources] = useState(cycle.resources)
  useResetOnChange([cycle.resources], () => setResources(cycle.resources))
  useEffect(() => {
    const openLink = (event: KeyboardEvent) => {
      if (!(event.metaKey || event.ctrlKey) || event.key.toLowerCase() !== 'l' || event.target instanceof HTMLInputElement || event.target instanceof HTMLTextAreaElement || event.target instanceof HTMLElement && event.target.isContentEditable) return
      event.preventDefault()
      setLinkOpen(true)
    }
    addEventListener('keydown', openLink)
    return () => removeEventListener('keydown', openLink)
  }, [])
  const addDocument = async () => {
    if (busy) return
    setBusy(true)
    try {
      const document = await createDocument({ title: `${cycle.name} notes`, teamIds: [cycle.teamId], content: '' })
      // Linking is a separate write. The created document can open even if the link is rejected.
      try {
        await createCycleResource(cycle.id, { type: 'document', documentId: document.id })
      } catch (error) { toast.error(error instanceof Error ? error.message : t('Could not update resource')) }
      onNavigate(documentPath(data.workspace.urlKey, document))
      refreshAfterConfirmedWrite(onReload)
    } catch (error) { toast.error(error instanceof Error ? error.message : t('Could not create document')) }
    finally { setBusy(false) }
  }
  const addLink = async () => {
    if (busy) return
    setBusy(true)
    try {
      const saved = await createCycleResource(cycle.id, { type: 'link', url, title })
      setResources(current => [...current.filter(item => item.id !== saved.id), saved])
      setLinkOpen(false)
      setURL('')
      setTitle('')
      refreshAfterConfirmedWrite(onReload)
    } catch (error) { toast.error(error instanceof Error ? error.message : t('Could not add link')) }
    finally { setBusy(false) }
  }
  const removeResource = async (id: string) => {
    try {
      await deleteCycleResource(cycle.id, id)
      setResources(current => current.filter(item => item.id !== id))
      refreshAfterConfirmedWrite(onReload)
    } catch (error) { toast.error(error instanceof Error ? error.message : t('Could not update resource')) }
  }
  return <div className="cycle-resources">{resources.map(resource=>{const document=resource.documentId?data.documents.find(item=>item.id===resource.documentId):undefined,href=resource.url||(document?documentPath(data.workspace.urlKey,document):undefined);return <div key={resource.id}>{href?<a href={href} data-i18n-ignore>{resource.title||document?.title}</a>:<span data-i18n-ignore>{resource.title}</span>}<button aria-label={t('Remove resource')} onClick={()=>void removeResource(resource.id)}><Trash2/></button></div>})}<Popover.Root><Popover.Trigger asChild><button><Plus/>{t('Add document or link…')}</button></Popover.Trigger><Popover.Portal><Popover.Content data-flow-motion="floating" className="cycle-resource-menu" sideOffset={5} align="start"><button disabled={busy} onClick={()=>void addDocument()}><FilePlus2/>{t('Create new document…')}</button><button onClick={()=>setLinkOpen(true)}><Link2/>{t('Add a link…')}<kbd>Ctrl L</kbd></button></Popover.Content></Popover.Portal></Popover.Root><Dialog.Root open={linkOpen} onOpenChange={setLinkOpen}><Dialog.Portal><Dialog.Overlay data-flow-motion="backdrop" className="cycle-dialog-overlay"/><Dialog.Content data-flow-motion="dialog" aria-describedby={undefined} className="flow-cycle-dialog link"><Dialog.Title>{t('Add link to cycle')}</Dialog.Title><label>{t('URL')}<input autoFocus placeholder="https://…" value={url} onChange={event=>setURL(event.target.value)}/></label><label>{t('Title (optional)')}<input value={title} onChange={event=>setTitle(event.target.value)}/></label><footer><Dialog.Close>{t('Cancel')}</Dialog.Close><button className="primary" disabled={busy||!url.trim()} onClick={()=>void addLink()}>{t('Add link')}</button></footer></Dialog.Content></Dialog.Portal></Dialog.Root></div>
}

function CycleInsights({cycle,graph,onUpdate}:{cycle:Cycle;graph?:CycleGraphData;onUpdate:(input:CycleMutationInput)=>Promise<unknown>}){const{t}=useI18n(),[measure,setMeasure]=useState(cycle.insight?.measure??'Issue count'),[slice,setSlice]=useState(cycle.insight?.slice??'Status'),[segment,setSegment]=useState(cycle.insight?.segment??'Priority');return <aside className="flow-cycle-panel insights"><header><strong>{graph?.summary.scope??0}</strong><span>{t('issues')}</span>{graph?.truncated && <small role="status">{t('Progress is limited to 10,000 issues')}</small>}</header><div className="cycle-insight-controls"><label>{t('Measure')}<SelectControl label={t('Measure')} value={measure} onChange={setMeasure} options={[{value:'Issue count',label:t('Issue count')},{value:'Estimate',label:t('Estimate')}]}/></label><label>{t('Slice')}<SelectControl label={t('Slice')} value={slice} onChange={setSlice} options={[{value:'Status',label:t('Status')},{value:'Assignee',label:t('Assignee')}]}/></label><label>{t('Segment')}<SelectControl label={t('Segment')} value={segment} onChange={setSegment} options={[{value:'Priority',label:t('Priority')},{value:'Project',label:t('Project')}]}/></label></div>{graph&&graph.days.some(day=>day.scope>0)?<CycleGraph graph={graph} measure={measure==='Estimate'?'points':'issues'}/>:<p>{t('No matching issues')}</p>}<button className="cycle-insight-save" onClick={()=>void onUpdate({insight:{measure,slice,segment}})}>{t('Set default for everyone')}</button></aside>}

function CycleFilter({filters,issues,data,onChange}:{filters:MyIssuesAppliedFilter[];issues:Issue[];data:BootstrapData;onChange:(value:MyIssuesAppliedFilter[])=>void}){const{t}=useI18n(),[open,setOpen]=useState(false)
  const options = open ? explorerPropertyOptions(data, issues) : undefined
  return useMemo(() => {
    const fields:MyIssuesFilterKey[]=['status','assignee','creator','priority','labels','relations','dates','project','subscribers','links']
    return <MyIssuesFilterMenu availableFields={fields} open={open} onOpenChange={setOpen} filters={filters} options={field=>options && explorerFilterOptions(field,options)} onToggle={(field,option)=>onChange(toggleFilterOption(filters,field,ISSUE_FILTER_LABELS[field]??field,option))} trigger={<button className="ui-pill" aria-label={t('Add filter' )}><Filter/></button>}/>
  }, [filters, onChange, open, options, t])
}

function CycleDisplay({display,groups,labelGroupOptions,onChange,onReset,extraActions}:{display:MyIssuesDisplayOptions;groups:{id:string;label:string;count:number}[];labelGroupOptions?:LabelGroupOption[];onChange:(value:MyIssuesDisplayOptions)=>void;onReset:()=>void;extraActions?:ReactNode}){const[open,setOpen]=useState(false);return <MyIssuesDisplayMenu groups={groups} open={open} onOpenChange={setOpen} options={display} modified={!issueDisplayEqual(display,defaultCycleDisplay())} onChange={onChange} hiddenProperties={['cycle']} hideSplit availableGroupings={['none','status','assignee','agent','project','milestone','priority','label','labelGroup','parent','sla','customer','release','releaseDate']} labelGroupOptions={labelGroupOptions} toggles={['triage']} onReset={onReset} resetLabel='Reset to default' extraActions={extraActions}/>}

function defaultCycleDisplay():MyIssuesDisplayOptions{return {...defaultMyIssuesDisplayOptions,grouping:'status',ordering:'priority',completedWindow:'all',properties:new Set(['id','status','priority','labels','project','dueDate','estimate','assignee'])}}
function readCycleDisplay(key:string):MyIssuesDisplayOptions{const fallback=defaultCycleDisplay();try{const value=JSON.parse(localStorage.getItem(key)??'null');return value?{...fallback,...value,properties:new Set(Array.isArray(value.properties)?value.properties:[...fallback.properties])}:fallback}catch{return fallback}}


