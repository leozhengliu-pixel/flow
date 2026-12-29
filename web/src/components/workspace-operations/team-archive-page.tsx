import { refreshAfterConfirmedWrite } from '@/lib/confirmed-write'
import { Archive, ArchiveRestore, CircleDashed, FilePenLine, Menu, MoreHorizontal, Rocket } from 'lucide-react'
import { useEditorPrinting } from '@/components/editor/editor-viewport'
import { useLayoutEffect, useMemo, useRef, useState, type ReactNode } from 'react'
import * as DropdownMenu from '@radix-ui/react-dropdown-menu'
import type { BootstrapData, FlowDocument, Team, TrashEntry } from '@/types/flow'
import { restoreTrashEntry, updateCycle, updateIssue, updateProject } from '@/lib/api'
import { useI18n } from '@/i18n/i18n'
import { MyIssuesFilterMenu } from '@/components/my-issues/my-issues-filter-menu'
import { MyIssuesFilterBar } from '@/components/my-issues/my-issues-filter-bar'
import { toggleFilterOption, updateFilterOperator, updateFilterValues, type MyIssuesAppliedFilter } from '@/components/my-issues/my-issues-filter-types'
import { applyExplorerFilters, explorerFilterOptions, explorerPropertyOptions, ISSUE_FILTER_LABELS } from '@/components/issue-explorer/issue-explorer-model'
import { teamArchivePath, type TeamArchiveTab } from '@/lib/app-routes'
import { useArchivedModelsLoader } from '@/hooks/use-archived-models-loader'
import { FilterIcon } from '@/components/ui/view-action-icons'
import './workspace-operations.css'
import { WindowedRows } from '@/components/ui/windowed-rows'
import { GridLoader } from '@/components/ui/grid-loader'
import { DocumentGlyph } from '@/components/documents/document-icon'
import { documentDisplayTitle, documentParent, type DocumentActionContext } from '@/components/documents/document-actions'
import { DeletedDocumentMenuItems } from '@/components/documents/document-deleted-menu'
import { FlowContextMenuPortal, FlowContextMenuRoot, FlowContextMenuTrigger, FlowDropdownMenuContent, FlowMenuContent } from '@/components/ui/row-context-menu'
import { TrashRowMenuItems } from './trash-row-menu'
import { withTrashRetention } from '@/lib/trash-retention'
import { localSliceScope } from '@/lib/local-store-slices'

type ArchiveTabDefinition = { id: TeamArchiveTab; label: string; title: string; empty: string; resource?: string }

const tabs: ArchiveTabDefinition[] = [
  { id: 'issues', label: 'Issues', title: 'Archived issues', empty: 'No matching issues' },
  { id: 'projects', label: 'Projects', title: 'Archived projects', empty: 'No matching projects' },
  { id: 'cycles', label: 'Cycles', title: 'Archived cycles', empty: 'No matching cycles' },
  { id: 'recently-deleted', label: 'Recently deleted issues', title: 'Recently deleted issues', empty: 'No matching issues', resource: 'issue' },
  { id: 'recently-deleted-projects', label: 'Recently deleted projects', title: 'Recently deleted projects', empty: 'No matching projects', resource: 'project' },
  { id: 'recently-deleted-initiatives', label: 'Recently deleted initiatives', title: 'Recently deleted initiatives', empty: 'No matching initiatives', resource: 'initiative' },
  { id: 'recently-deleted-documents', label: 'Recently deleted documents', title: 'Recently deleted documents', empty: 'No matching documents', resource: 'document' },
  { id: 'recently-deleted-releases', label: 'Recently deleted releases', title: 'Recently deleted releases', empty: 'No recently deleted releases', resource: 'release' },
]

export function TeamArchivePage({data,team,tab:tabId,onNavigate,onOpenSidebar,onReload}:{data:BootstrapData;team:Team;tab:TeamArchiveTab;onNavigate:(path:string)=>void;onOpenSidebar:()=>void;/** Refreshes metadata; `issueIds` names restored issues to refetch. */onReload:(issueIds?:string[])=>Promise<void>}){
  const{t,formatDate}=useI18n()
  const[filterOpen,setFilterOpen]=useState(false)
  const[filters,setFilters]=useState<MyIssuesAppliedFilter[]>([])
  const tab=tabs.find(item=>item.id===tabId)??tabs[0]
  const archivedLoader = useArchivedModelsLoader({
    teamId: team.id,
    workspaceKey: data.workspace.urlKey,
    localScope: localSliceScope(data),
    autoLoadOnMount: tab.id === 'issues',
    loadThreshold: 30,
    modelsPerLoad: 50,
  })
  const scopedArchivedIssues = useMemo(
    () => (tab.id === 'issues' ? archivedLoader.models : data.issues.filter(item => item.team.id === team.id && item.archivedAt)),
    [archivedLoader.models, data.issues, tab.id, team.id],
  )
  const issueOptions=useMemo(()=>explorerPropertyOptions(data,scopedArchivedIssues),[data,scopedArchivedIssues])
  const archivedIssues=tab.id==='issues'?applyExplorerFilters(scopedArchivedIssues,filters,data):[]
  const archivedProjects=tab.id==='projects'?data.projects.filter(item=>item.teamIds.includes(team.id)&&item.archivedAt):[]
  const archivedCycles=tab.id==='cycles'?data.cycles.filter(item=>item.teamId===team.id&&item.status==='completed'):[]
  const trash=tab.resource?data.trash.filter(item=>item.resourceType===tab.resource&&item.teamIds?.includes(team.id)):[]
  const count = trash.length + archivedIssues.length + archivedProjects.length + archivedCycles.length
  const { loadMore } = archivedLoader
  const list = useRef<HTMLDivElement>(null)
  const page = useRef<HTMLElement>(null)
  const [focused, setFocused] = useState<{ id: string; index: number }>()
  const index = focused ? trash.findIndex(item => item.id === focused.id) : -1
  if (focused && index >= 0 && index !== focused.index) setFocused({ ...focused, index })
  const removed = focused && index < 0
  const target = removed ? trash[Math.min(focused.index, trash.length - 1)]?.id : undefined
  useLayoutEffect(() => {
    // The window commits its new range after the parent layout effect.
    if (removed) queueMicrotask(() => {
      if (document.activeElement !== document.body) return
      const row = Array.from(list.current?.querySelectorAll<HTMLElement>('[data-trash-id]') ?? [])
        .find(item => item.dataset.trashId === target)
      const control = row?.querySelector('button') ?? page.current?.querySelector<HTMLElement>('[aria-current="page"]')
      control?.focus()
    })
  }, [removed, target])
  const printing = useEditorPrinting()
  useLayoutEffect(() => {
    const node = list.current
    if (!printing || !node) return
    const top = node.scrollTop
    return () => { node.scrollTop = top }
  }, [printing])

  // Each archive tab starts without filters.
  const[filtersTab,setFiltersTab]=useState(tab.id)
  if(filtersTab!==tab.id){setFiltersTab(tab.id);setFilterOpen(false);setFilters([])}

  const toggleFilter=(field:Parameters<typeof toggleFilterOption>[1],option:Parameters<typeof toggleFilterOption>[3])=>{
    const label=ISSUE_FILTER_LABELS[field]
    if(label)setFilters(current=>toggleFilterOption(current,field,label,option))
  }
  const restoreTrash=async(item:TrashEntry)=>{await restoreTrashEntry(item.id);refreshAfterConfirmedWrite(async () => onReload(item.resourceType==='issue'?[item.resourceId]:undefined))}
  const date=(value:string)=>formatDate(value,{month:'short',day:'numeric',year:'numeric'})

  return <main ref={page} onFocusCapture={event => {
    const id = event.target.closest<HTMLElement>('[data-trash-id]')?.dataset.trashId
    setFocused(id ? { id, index: trash.findIndex(item => item.id === id) } : undefined)
  }} onBlurCapture={event => { if (event.relatedTarget) setFocused(undefined) }}
    className="main-panel operations-page archive-page" aria-label={t('{team} archive').replace('{team}', () => team.name)}>
    <header className="operations-header operations-special-header archive-header">
      <button className="operations-mobile-menu" aria-label={t('Open sidebar')} data-sidebar-trigger onClick={onOpenSidebar}><Menu/></button>
      <div className="operations-heading"><h2>{t(tab.title)}</h2><span className="archive-count">{tab.id==='issues' && archivedLoader.totalCount != null ? archivedLoader.totalCount : count}</span></div>
    </header>
    <div className="archive-toolbar">
      <nav className="archive-tabs" aria-label={t('Archive sections')}>{tabs.map(item=>{
        const href=teamArchivePath(data.workspace.urlKey,team.key,item.id)
        return <a aria-current={tab.id===item.id?'page':undefined} className={`ui-pill ui-pill--strong-light ${tab.id===item.id?'active':''}`} href={href} key={item.id} onClick={event=>{event.preventDefault();onNavigate(href)}}>{t(item.label)}</a>
      })}</nav>
      {tab.id==='issues'&&<MyIssuesFilterMenu
        open={filterOpen}
        onOpenChange={setFilterOpen}
        filters={filters}
        options={field=>explorerFilterOptions(field,issueOptions)}
        onToggle={toggleFilter}
        trigger={<button className="archive-filter-trigger ui-pill" aria-label={t('Add filter')}><FilterIcon/></button>}
      />}
    </div>
    {tab.id==='issues'&&filters.length>0&&<div className="archive-applied-filters"><MyIssuesFilterBar filters={filters} filterOptions={filter=>explorerFilterOptions(filter.field,issueOptions)} onAdd={()=>setFilterOpen(true)} onClear={()=>setFilters([])} onOperatorChange={(id,operator)=>setFilters(current=>updateFilterOperator(current,id,operator))} onRemove={id=>setFilters(current=>current.filter(filter=>filter.id!==id))} onValuesChange={(id,options)=>setFilters(current=>updateFilterValues(current,id,options))}/></div>}
    {count>0&&<div ref={list} className="archive-list" onScroll={event => {
      const { scrollHeight, scrollTop, clientHeight } = event.currentTarget
      if (tab.id === 'issues') loadMore(scrollHeight - scrollTop - clientHeight)
    }}>
      {archivedIssues.map(item=><ArchiveRow icon={<CircleDashed/>} key={item.id} title={<span data-i18n-ignore>{item.identifier} {item.title}</span>} meta={<>{t('Issue')} · {t('archived')} {date(item.archivedAt!)}</>} onRestore={async()=>{await updateIssue(item.id,{archived:false});refreshAfterConfirmedWrite(async () => onReload([item.id]))}}/>)}
      {archivedProjects.map(item=><ArchiveRow icon={<Rocket/>} key={item.id} title={<span data-i18n-ignore>{item.name}</span>} meta={<>{t('Project')} · {t('archived')} {date(item.archivedAt!)}</>} onRestore={async()=>{await updateProject(item.id,{archived:false});refreshAfterConfirmedWrite(onReload)}}/>)}
      {archivedCycles.map(item=><ArchiveRow icon={<Archive/>} key={item.id} title={<span data-i18n-ignore>{item.name}</span>} meta={<>{t('Cycle')} · {t('ended')} {date(item.endsAt)}</>} onRestore={async()=>{await updateCycle(item.id,{status:'upcoming'});refreshAfterConfirmedWrite(onReload)}}/>)}
      {tab.resource && <WindowedRows target={target} printing={printing} items={trash} itemKey={item => item.id} height={tab.resource === 'document' ? 48 : 45} scrollParent=".archive-list" fillViewport>
        {item => item.resourceType === 'document'
          ? <DeletedDocumentRow data={data} entry={item} key={item.id} onNavigate={onNavigate} onReload={onReload}/>
          : <TrashRow data={data} entry={item} key={item.id} icon={archiveIcon(item.resourceType)} meta={<>{t(typeLabel(item.resourceType))} · {t('deleted by')} <span data-i18n-ignore>{item.deletedBy.displayName}</span> · {date(item.deletedAt)} · {withTrashRetention(t('deleted permanently after {days} days'),data)}</>} onRestore={()=>restoreTrash(item)}/>}
      </WindowedRows>}
      {tab.id==='issues' && archivedLoader.loading && <div className="archive-row archive-loading-row"><GridLoader size={14}/><span/><div><strong>{t('Loading…')}</strong></div></div>}
      {tab.id==='issues' && archivedLoader.hasMore && !archivedLoader.loading && <div className="archive-row"><span/><span/><div><button type="button" className="ui-pill" onClick={()=>archivedLoader.loadMore(0)}>{t('Load more')}</button></div></div>}
    </div>}
    {!count&&!(tab.id==='issues'&&archivedLoader.loading)&&<div className="archive-empty"><ArchiveEmptyIllustration/><strong>{t(tab.empty)}</strong></div>}
    {tab.id==='issues'&&!count&&archivedLoader.loading&&<div className="archive-empty"><strong>{t('Loading…')}</strong></div>}
  </main>
}

/** The document saved in a trash entry (the server stores the full document JSON as the payload). */
function trashedDocument(entry:TrashEntry):FlowDocument{
  const payload=entry.payload&&typeof entry.payload==='object'?entry.payload as Partial<FlowDocument>:{}
  return {...payload,id:entry.resourceId,title:typeof payload.title==='string'?payload.title:entry.title,teamIds:payload.teamIds??entry.teamIds??[],projectIds:payload.projectIds??[]} as FlowDocument
}

/** A recently deleted document, laid out like a row of the team Documents list. */
function DeletedDocumentRow({data,entry,onNavigate,onReload}:{data:BootstrapData;entry:TrashEntry;onNavigate:(path:string)=>void;onReload:(issueIds?:string[])=>Promise<void>}){
  const{t,formatDate,formatRelative}=useI18n()
  const document=trashedDocument(entry)
  const title=documentDisplayTitle(document,t)
  const parent=documentParent(data,document)
  const parentName=parent?.type==='team'?parent.team.name:parent?.type==='project'?parent.project.name:parent?.type==='initiative'?parent.initiative.name:undefined
  const ctx:DocumentActionContext={data,reload:()=>onReload(),navigate:onNavigate,t}
  // The reference app's menu for a recently deleted document: Copy ▸ and Restore document (deleted items purge after the trash retention).
  const menu=<DeletedDocumentMenuItems ctx={ctx} document={document} entry={entry}/>
  return <FlowContextMenuRoot><FlowContextMenuTrigger asChild><div className="archive-doc-row" data-trash-id={entry.id}>
    <DocumentGlyph className="archive-doc-glyph" document={document}/>
    <span className="archive-doc-title"><strong data-i18n-ignore>{title}</strong>{parentName&&<>{' '}<span className="archive-doc-parent" data-i18n-ignore>{parentName}</span></>}</span>
    <time className="archive-doc-date" dateTime={entry.deletedAt} title={`${formatDate(entry.deletedAt,{month:'short',day:'numeric',year:'numeric',hour:'numeric',minute:'2-digit'})} · ${withTrashRetention(t('deleted permanently after {days} days'),data)}`}>{formatRelative(entry.deletedAt)}</time>
    <DropdownMenu.Root><DropdownMenu.Trigger asChild><button className="operations-row-menu" aria-label={t('Open actions')}><MoreHorizontal/></button></DropdownMenu.Trigger><DropdownMenu.Portal><FlowDropdownMenuContent align="end" label={t('Document options')}>{menu}</FlowDropdownMenuContent></DropdownMenu.Portal></DropdownMenu.Root>
  </div></FlowContextMenuTrigger><FlowContextMenuPortal><FlowMenuContent label={t('Document options')}>{menu}</FlowMenuContent></FlowContextMenuPortal></FlowContextMenuRoot>
}

/** A recently deleted issue, project, initiative or release; its menu (right-click or "…") is the reference app's Copy ▸ / Restore. */
function TrashRow({data,entry,icon,meta,onRestore}:{data:BootstrapData;entry:TrashEntry;icon:ReactNode;meta:ReactNode;onRestore:()=>void|Promise<void>}){
  const{t}=useI18n()
  const menu=<TrashRowMenuItems entry={entry} data={data} onRestore={onRestore}/>
  return <FlowContextMenuRoot><FlowContextMenuTrigger asChild><div className="archive-row" data-trash-id={entry.id}>
    <span className="archive-drag"><MoreHorizontal/></span><span className="archive-type-icon">{icon}</span><div><strong><span data-i18n-ignore>{entry.title}</span></strong><small>{meta}</small></div><span/><time/>
    <DropdownMenu.Root><DropdownMenu.Trigger asChild><button className="operations-row-menu" aria-label={t('Open actions')}><MoreHorizontal/></button></DropdownMenu.Trigger><DropdownMenu.Portal><FlowDropdownMenuContent align="end" label={t('Options')}>{menu}</FlowDropdownMenuContent></DropdownMenu.Portal></DropdownMenu.Root>
  </div></FlowContextMenuTrigger><FlowContextMenuPortal><FlowMenuContent label={t('Options')}>{menu}</FlowMenuContent></FlowContextMenuPortal></FlowContextMenuRoot>
}

function ArchiveRow({icon,title,meta,onRestore}:{icon:ReactNode;title:ReactNode;meta:ReactNode;onRestore?:()=>void|Promise<void>}){
  return <div className="archive-row">
    <span className="archive-drag"><MoreHorizontal/></span><span className="archive-type-icon">{icon}</span><div><strong>{title}</strong><small>{meta}</small></div><span/><time/>
    <DropdownMenu.Root><DropdownMenu.Trigger asChild><button className="operations-row-menu" aria-label="Open actions"><MoreHorizontal/></button></DropdownMenu.Trigger><DropdownMenu.Portal><DropdownMenu.Content data-flow-motion="floating" className="operations-menu" align="end" sideOffset={5}>{onRestore&&<DropdownMenu.Item onSelect={()=>void onRestore()}><ArchiveRestore/><span>Restore</span></DropdownMenu.Item>}</DropdownMenu.Content></DropdownMenu.Portal></DropdownMenu.Root>
  </div>
}

function ArchiveEmptyIllustration(){return <svg className="archive-empty-illustration" viewBox="0 0 153 90" fill="none" aria-hidden="true">
  <path className="archive-empty-outline" d="M10.1694 41.7051C5.34713 35.4922 8.41363 26.3728 16.01 24.3358L87.0009 5.29934C97.3918 2.51298 108.445 6.16109 115.136 14.5852L141.967 48.3651C146.89 54.5632 143.852 63.7759 136.208 65.8298L64.7449 85.032C54.2445 87.8535 43.0761 84.1012 36.4094 75.512L10.1694 41.7051Z"/>
  <path className="archive-empty-bright" d="M97.1197 20.0601C95.9888 19.112 94.2532 18.7066 93.0052 19.0426L38.6665 33.6705C38.0594 33.834 37.7231 34.1275 37.5734 34.408C37.4311 34.6746 37.3989 35.0364 37.6167 35.4915C37.9349 36.1562 38.6733 36.783 39.6366 37.1784C40.5928 37.5709 41.6495 37.6839 42.5028 37.4542L96.8415 22.8263C97.6792 22.6007 97.9848 22.1535 98.038 21.7707C98.0961 21.3525 97.8979 20.7124 97.1197 20.0601ZM92.6153 17.5942C94.3822 17.1185 96.6151 17.6797 98.0833 18.9106C99.11 19.7712 99.6759 20.8819 99.5237 21.9772C99.3665 23.1078 98.4871 23.9367 97.2314 24.2747L42.8927 38.9027C41.6525 39.2365 40.2542 39.0533 39.067 38.566C37.8868 38.0816 36.7931 37.245 36.2638 36.1391C35.8713 35.3191 35.851 34.4494 36.2501 33.7017C36.6417 32.968 37.3762 32.4645 38.2766 32.2221L92.6153 17.5942Z"/>
  <path className="archive-empty-dim" d="M35.97 35.0958L35.96 35.0968V40.1756C35.96 41.8816 37.2911 42.9666 38.6333 43.5192C39.994 44.0794 41.6608 44.234 42.8927 43.9023L97.2481 29.2699L97.2646 29.2646C98.8339 28.7637 99.46 27.4029 99.46 26.0429V22.29C99.2569 23.0385 98.7177 23.6311 97.96 24.0034V26.0429C97.96 26.9424 97.5908 27.5791 96.8235 27.8308L42.5028 42.4539C41.6413 42.6858 40.3141 42.5891 39.2044 42.1322C38.076 41.6676 37.46 40.9695 37.46 40.1756V37.6179C36.9557 37.2034 36.5354 36.7068 36.2638 36.1392C36.0994 35.796 36.0004 35.4439 35.97 35.0958Z"/>
  <path className="archive-empty-bright" d="M94.9658 33.3354C94.1022 33.0548 93.2048 33.0024 92.4774 33.1982L57.7902 42.536C57.0687 42.7303 56.7382 43.099 56.6313 43.4279C56.5244 43.7568 56.575 44.2495 57.0445 44.8307C57.5178 45.4167 58.2746 45.9019 59.1382 46.1825C60.0018 46.4632 60.8992 46.5155 61.6265 46.3197L96.3137 36.9819C97.0352 36.7877 97.3658 36.4189 97.4726 36.09C97.5795 35.7611 97.5289 35.2685 97.0594 34.6872C96.5861 34.1012 95.8294 33.616 94.9658 33.3354ZM95.4294 31.9088C96.5058 32.2587 97.5326 32.8858 98.2263 33.7446C98.9238 34.6082 99.2028 35.6193 98.8992 36.5536C98.5956 37.4879 97.7755 38.1418 96.7036 38.4304L62.0164 47.7681C60.9503 48.0551 59.7511 47.9589 58.6746 47.6091C57.5981 47.2593 56.5714 46.6321 55.8777 45.7733C55.1802 44.9098 54.9011 43.8987 55.2047 42.9644C55.5084 42.0301 56.3284 41.3761 57.4003 41.0876L92.0875 31.7498C93.1536 31.4628 94.3529 31.559 95.4294 31.9088Z"/>
  <path className="archive-empty-dim" d="M55.1104 44.1138V49.1197C55.1104 50.8607 56.5595 51.8936 57.9032 52.4017C59.2771 52.9212 60.9317 53.0597 62.0165 52.7677L96.7038 43.4299C98.5216 42.9405 98.9604 41.3358 98.9604 40.3027V36.3311C98.9436 36.4057 98.9232 36.48 98.8992 36.5539C98.672 37.2532 98.1553 37.7954 97.4604 38.145V40.3027C97.4604 41.0151 97.1859 41.7467 96.3138 41.9815L61.6266 51.3192C60.918 51.51 59.592 51.4366 58.4337 50.9986C57.2451 50.5491 56.6104 49.8788 56.6104 49.1197V46.5041C56.3398 46.2838 56.0927 46.0398 55.8777 45.7736C55.4605 45.2571 55.193 44.6878 55.1104 44.1138Z"/>
  <path className="archive-empty-bright" d="M93.5859 47.7202C92.7223 47.4395 91.8249 47.3872 91.0976 47.583L77.7639 51.1724C77.0423 51.3667 76.7118 51.7354 76.6049 52.0644C76.4981 52.3933 76.5487 52.8859 77.0182 53.4672C77.4915 54.0531 78.2482 54.5383 79.1118 54.8189C79.9754 55.0996 80.8728 55.1519 81.6001 54.9561L94.9339 51.3667C95.6554 51.1725 95.9859 50.8037 96.0928 50.4748C96.1997 50.1459 96.1491 49.6532 95.6795 49.072C95.2063 48.486 94.4495 48.0008 93.5859 47.7202ZM94.0495 46.2936C95.126 46.6434 96.1527 47.2706 96.8464 48.1294C97.5439 48.9929 97.823 50.004 97.5193 50.9383C97.2157 51.8726 96.3957 52.5266 95.3238 52.8151L81.9901 56.4045C80.924 56.6915 79.7247 56.5953 78.6482 56.2455C77.5718 55.8957 76.545 55.2686 75.8513 54.4097C75.1538 53.5462 74.8748 52.5351 75.1784 51.6008C75.482 50.6665 76.3021 50.0125 77.374 49.724L90.7077 46.1346C91.7738 45.8476 92.973 45.9438 94.0495 46.2936Z"/>
  <path className="archive-empty-dim" d="M75.0606 52.5154L75 52.5L74.96 58.1754C74.96 58.9706 75.3921 59.5981 75.9226 60.0495C76.4508 60.499 77.1397 60.8336 77.841 61.0696C79.2198 61.5335 80.901 61.6975 81.9905 61.4042L95.3198 57.816L95.3218 57.8155C96.5091 57.5025 97.0154 56.4306 97.2323 55.6874C97.3476 55.2926 97.4036 54.9196 97.4314 54.649C97.4338 54.6248 97.4363 54.6015 97.4387 54.579C97.4499 54.4742 97.4592 54.3872 97.4561 54.317C97.458 54.2762 97.4589 54.2432 97.4594 54.2193L97.4599 54.1902C97.4599 54.6902 97.46 54.1754 97.46 54.1754V51.1016C97.1936 51.7608 96.659 52.2672 95.96 52.5873V54.1745L95.9597 54.1878C95.9595 54.2007 95.9589 54.2218 95.9576 54.2502C95.9551 54.3069 95.9499 54.3917 95.9392 54.496C95.9175 54.707 95.8747 54.9851 95.7924 55.2671C95.6143 55.8774 95.3307 56.2622 94.9387 56.3652L94.9343 56.3664L81.6006 59.9558C80.8967 60.1453 79.5351 60.057 78.3194 59.6479C77.7236 59.4474 77.2273 59.1903 76.8947 58.9072C76.5643 58.626 76.46 58.3802 76.46 58.1754V55.0362C76.2376 54.8438 76.033 54.6347 75.8513 54.4097C75.3773 53.823 75.0966 53.1681 75.0606 52.5154Z"/>
</svg>}

function archiveIcon(type:string){return type==='issue'?<CircleDashed/>:type==='document'?<FilePenLine/>:type==='project'?<Rocket/>:type==='release'?<Rocket/>:<Archive/>}
function typeLabel(type:string){return type[0].toUpperCase()+type.slice(1)}
