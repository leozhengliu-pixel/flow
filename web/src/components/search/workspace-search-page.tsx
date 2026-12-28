import { useStableCallback } from '@/hooks/use-latest-ref'
import { useResetOnChange } from '@/hooks/use-reset-on-change'
import { EntityStoreContext } from '@/store/application-store-contexts'
import { memo, useCallback, useContext, useEffect, useMemo, useRef, useState } from 'react'
import { useSearchParams } from 'react-router-dom'
import { Building2, Search, UserRound, X } from 'lucide-react'
import { SidebarLeftIcon } from '@/components/ui/view-action-icons'
import { FlowGlyph } from '@/components/ui/menu-glyphs'
import { TabsOverflowIcon } from '@/components/my-issues/my-issues-icons'
import { usePhoneLayout } from '@/hooks/use-phone-layout'
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from '@/components/ui/dropdown-menu'

import { DocumentGlyph } from '@/components/documents/document-icon'
import { ReleasesIcon } from '@/components/releases/release-icons'

import { clearSearchHistory, searchWorkspace, semanticSearch } from '@/lib/api'
import type { SearchHistoryEntry, SearchResourceType, SearchResponse, SearchResult, SavedView, Team, User, WorkflowState } from '@/types/flow'
import { StatusIcon } from '@/components/issue/issue-icons'
import { ViewGlyph } from '@/components/views/view-icon-picker'
import { normalizeProjectIcon } from '@/components/views/project-icon'
import { useI18n } from '@/i18n/i18n'
import { readSearchState, writeSearchState, searchFilterAST, type SearchTab, type SearchPageState } from './search-state'
import { SearchMenus, SearchFilterChips } from './search-menus'

import { markdownPlainText } from '@/lib/markdown-plain-text'
import { fiscalMonth, fiscalMonthIndex, useWorkspacePreferences } from '@/lib/runtime-preferences'
import './workspace-search-page.css'
import phoneSearchArtwork from '@/assets/search-empty-mobile.svg?raw'

const tabs: Array<{ id: SearchTab; label: string }> = [
  { id: 'all', label: 'All' },
  { id: 'issue', label: 'Issues' },
  { id: 'project', label: 'Projects' },
  { id: 'initiative', label: 'Initiatives' },
  { id: 'document', label: 'Documents' },
]
export function WorkspaceSearchPage({ onOpenSidebar, onOpenResult, getResultHref, users, fiscalMonthName, teams }: {
  /** The workspace's fiscal-year start month from the loaded settings; the shared runtime preferences only follow in an effect after the first render, so the first request would use January. */
  fiscalMonthName?: string
  onOpenSidebar?: () => void
  onOpenResult: (result: SearchResult, views?: ReadonlyMap<string, SavedView>) => void
  getResultHref: (result: SearchResult, views?: ReadonlyMap<string, SavedView>) => string
  users?: User[]
  teams?: Team[]
}) {
  const {t,locale}=useI18n()
  useWorkspacePreferences()
  const firstFiscalMonth=fiscalMonthName===undefined?fiscalMonth():fiscalMonthIndex(fiscalMonthName)
  const phone = usePhoneLayout()
  const [params,setParams]=useSearchParams()
  const state=useMemo(()=>readSearchState(params),[params])
  const {query,tab}=state
  const normalizedQuery=query.trim()
  const [draft, setDraft] = useState(query)
  // Pasting several identifiers ("ENG-1 ENG-2") offers the reference app's issue-identifiers list view.
  const identifierList=useMemo(()=>[...new Set(draft.toUpperCase().match(/\b[A-Z][A-Z0-9]{0,9}-\d+\b/g)??[])],[draft])
  const [response, setResponse] = useState<SearchResponse>({ results: [], history: [], recent: [] })
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState<string>()
  const [activeIndex, setActiveIndex] = useState(0)
  const [retry, setRetry] = useState(0)
  const requestRef = useRef(0)
  const loadingRef = useRef(true)
  const [completedRequest,setCompletedRequest]=useState('')
  const [nextCursor,setNextCursor]=useState('')
  const [loadingMore,setLoadingMore]=useState(false)
  const [moreError,setMoreError]=useState<string>()
  const moreController=useRef<AbortController | null>(null)
  const resultListRef=useRef<HTMLDivElement>(null)
  const options=useMemo(()=>({sort:state.order,includeArchived:state.includeArchived,filter:searchFilterAST(state,firstFiscalMonth),limit:40}),[state,firstFiscalMonth])
  const requestKey=JSON.stringify([normalizedQuery,tab,options])
  const currentResults=completedRequest===requestKey&&!loading&&!error
  const inputPending=draft!==query
  const updateState = useCallback((next: SearchPageState) => setParams(writeSearchState(next)), [setParams])

  const types = useMemo<SearchResourceType[]>(() => tab === 'all' ? [] : [tab], [tab])
  const results = response.results
  useResetOnChange([query], () => setDraft(query))
  useEffect(()=>{ document.title=normalizedQuery?`${t('Search')}: ${normalizedQuery}`:t('Search') },[normalizedQuery,t])
  useEffect(()=>{resultListRef.current?.querySelector<HTMLElement>(`[data-result-index="${activeIndex}"]`)?.scrollIntoView({block:'nearest'})},[activeIndex])
  // A new search (query, type, filters, retry) starts from an empty, loading state.
  useResetOnChange([normalizedQuery, retry, types, options, requestKey], () => {
    setLoadingMore(false)
    setMoreError(undefined)
    setNextCursor('')
    setLoading(true)
    setError(undefined)
  })
  useEffect(() => {
    const request = ++requestRef.current
    const controller=new AbortController()
    moreController.current?.abort()
    loadingRef.current = true
    const operation=normalizedQuery ? semanticSearch(normalizedQuery,types,options,controller.signal).then(result=>({results:result.results,history:[],recent:[],nextCursor:result.hasMore?result.nextCursor:''})) : searchWorkspace('', types,options,controller.signal).then(result=>({...result,nextCursor:''}))
    operation
      .then(result => { if (!controller.signal.aborted&&request === requestRef.current) { setResponse(result);setNextCursor(result.nextCursor);setCompletedRequest(requestKey); setActiveIndex(0) } })
      .catch(reason => { if (!controller.signal.aborted&&request === requestRef.current&&!(reason instanceof Error && reason.name==='AbortError')) setError(reason instanceof Error ? reason.message : 'Search failed') })
      .finally(() => { if (!controller.signal.aborted&&request === requestRef.current) { loadingRef.current = false; setLoading(false) } })
    return ()=>{controller.abort();moreController.current?.abort()}
  }, [normalizedQuery, retry, types, options,requestKey])

  const runSearch = (value = draft) => {
    const next = value.trim()
    setDraft(next)
    if (next !== normalizedQuery) loadingRef.current = true
    updateState({...state,query:next})
  }
  const resultsReady = currentResults && !inputPending && !loading
  const views = useContext(EntityStoreContext)?.entities.savedView
  const choose = useStableCallback((result: SearchResult) => result.type === 'view' ? onOpenResult(result, views) : onOpenResult(result))
  const loadMore=async()=>{
    if(!currentResults||!nextCursor||loadingMore||!normalizedQuery)return
    const request=requestRef.current
    const controller=new AbortController()
    moreController.current=controller
    setLoadingMore(true)
    setMoreError(undefined)
    try{
      const page=await semanticSearch(normalizedQuery,types,{...options,cursor:nextCursor},controller.signal)
      if(controller.signal.aborted||request!==requestRef.current)return
      setResponse(previous=>{const keys=new Set(previous.results.map(item=>`${item.type}:${item.id}`));return {...previous,results:[...previous.results,...page.results.filter(item=>!keys.has(`${item.type}:${item.id}`))]}})
      setNextCursor(page.hasMore?page.nextCursor:'')
    }catch(reason){if(!controller.signal.aborted&&!(reason instanceof Error&&reason.name==='AbortError'))setMoreError(reason instanceof Error?reason.message:t('Search failed'))}
    finally{if(!controller.signal.aborted)setLoadingMore(false)}
  }

  return <main className="main-panel workspace-search-page">
    <div className="workspace-search-topbar" data-testid="search-topbar">
    <header className="workspace-search-header">
      <button className="workspace-search-mobile-menu" type="button" aria-label={t('Open sidebar')} data-sidebar-trigger onClick={onOpenSidebar}><SidebarLeftIcon/></button>
      <div className="workspace-search-field" data-testid="search-field">
      {phone ? <FlowGlyph name="search" size={14}/> : <Search size={15}/>}
      <input
        autoFocus
        aria-label={t('Search issues, projects, and documents…')}
        placeholder={t('Search issues, projects, and documents…')}
        aria-busy={loading && !inputPending}
        value={draft}
        onChange={event => setDraft(event.target.value)}
        onKeyDown={event => {
          if (event.nativeEvent.isComposing || event.keyCode === 229) return
          if (event.key === 'Enter') {
            event.preventDefault()
            if (inputPending) runSearch()
            else if (currentResults && !inputPending && !loadingRef.current && results[activeIndex]) choose(results[activeIndex])
          }
          if (event.key === 'ArrowDown' && resultsReady && results.length) { event.preventDefault(); setActiveIndex(index => Math.min(index + 1, results.length - 1)) }
          if (event.key === 'ArrowUp' && resultsReady && results.length) { event.preventDefault(); setActiveIndex(index => Math.max(index - 1, 0)) }
          if (event.key === 'Escape' && draft) { event.preventDefault(); runSearch('') }
        }}
      />
      {draft && <button className="workspace-search-clear" type="button" aria-label={t('Clear search')} onClick={() => runSearch('')}><X size={14}/></button>}
      </div>
    </header>
    <div className="workspace-search-toolbar">
      <nav aria-label={t('Search resource type')}>
        {(phone ? tabs.slice(0, 3) : tabs).map(item => <button key={item.id} type="button" aria-pressed={item.id===tab} className={`ui-pill ${item.id === tab ? 'active' : ''}`} onClick={() => updateState({...state,tab:item.id})}>{t(item.label)}</button>)}
        {phone && <DropdownMenu><DropdownMenuTrigger className={`ui-pill workspace-search-more-tabs ${tabs.slice(3).some(item => item.id === tab) ? 'active' : ''}`}>
          <span>{tabs.slice(3).find(item => item.id === tab) ? t(tabs.find(item => item.id === tab)!.label) : t('{count} more').replace('{count}', () => String(tabs.length - 3))}</span><TabsOverflowIcon/>
        </DropdownMenuTrigger><DropdownMenuContent>{tabs.slice(3).map(item => <DropdownMenuItem key={item.id} onSelect={() => updateState({...state,tab:item.id})}>{t(item.label)}</DropdownMenuItem>)}</DropdownMenuContent></DropdownMenu>}
      </nav>
      <div className="workspace-search-tools"><SearchMenus state={state} users={users} teams={teams} onChange={updateState}/></div>
    </div>
    </div>
    <section className="workspace-search-content" aria-live="polite">
      {state.filters.length>0&&<SearchFilterChips state={state} users={users} teams={teams} onChange={updateState}/>}
      {inputPending&&<div className="workspace-search-pending" role="status">{t('Press Enter to search')}</div>}
      {identifierList.length>1&&<a className="workspace-search-identifiers" href={`${location.pathname.replace(/\/search.*$/,'')}/issues/all?ids=${encodeURIComponent(identifierList.join(','))}`}>{t('View {count} issues').replace('{count}',() => String(identifierList.length))}<span data-i18n-ignore>{identifierList.join(', ')}</span></a>}
      {!normalizedQuery && resultsReady && <RecentSearches history={response.history} onSearch={runSearch} onClear={async () => { try{await clearSearchHistory(); setResponse(current => ({ ...current, history: [] }))}catch(reason){setError(reason instanceof Error?reason.message:t('Could not clear search history'))} }}/>}
      {!normalizedQuery && resultsReady && !response.history.length && !results.length && <SearchEmpty/>}
      {loading && !inputPending && <SearchLoading/>}
      {error && !inputPending && <div className="workspace-search-state"><strong>{t('Search unavailable')}</strong><span>{t(error)}</span><button type="button" onClick={() => setRetry(value => value + 1)}>{t('Try again')}</button></div>}
      {resultsReady && normalizedQuery && response.results.length === 0 && <div className="workspace-search-state workspace-search-no-results"><strong>{t('No results found for "{query}"').replace('{query}', () => normalizedQuery)}</strong></div>}
      {resultsReady && results.length > 0 && <div className="workspace-search-results" ref={resultListRef}>
        <h2>{t(normalizedQuery ? 'Search results' : 'Recently viewed')}</h2>
        {results.map((result, index) => <SearchResultLink
          key={`${result.type}-${result.id}`}
          result={result} index={index} active={index === activeIndex} showId={state.showId}
          href={getResultHref(result, views)} time={relativeTime(result.updatedAt, locale)}
          onActivate={setActiveIndex} onChoose={choose}
        />)}
        {moreError&&<p role="alert">{t(moreError)}</p>}
        {nextCursor&&<button type="button" className="workspace-search-more" disabled={loadingMore} onClick={()=>void loadMore()}>{t(loadingMore?'Loading...':moreError?'Try again':'Load more')}</button>}
      </div>}
    </section>
  </main>
}

const SearchResultLink = memo(function SearchResultLink({ result, index, active, showId, href, time, onActivate, onChoose }: {
  result: SearchResult
  index: number
  active: boolean
  showId: boolean
  href: string
  time: string
  onActivate: (index: number) => void
  onChoose: (result: SearchResult) => void
}) {
  const context = resultContext(result)
  return <a
    href={href}
    data-result-index={index}
    className={active ? 'active' : ''}
    onMouseEnter={() => onActivate(index)}
    onClick={event => {
      if (event.button !== 0 || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return
      event.preventDefault()
      onChoose(result)
    }}
  >
    <SearchResultIcon result={result}/>
    <span className="workspace-search-result-copy" data-i18n-ignore>
      <strong>{showId && result.identifier && <small>{result.identifier}</small>}{result.title}</strong>
      {context && <span>{context}</span>}
    </span>
    <time>{time}</time>
  </a>
})

function SearchEmpty() {
  const {t}=useI18n()
  return <div className="workspace-search-empty"><SearchEmptyIllustration/><div><strong>{t('Search')}</strong><span>{t('Find issues, projects, initiatives, and documents')}</span></div></div>
}

function SearchEmptyIllustration() {
  const {t}=useI18n()
  const phone = usePhoneLayout()
  if (phone) return <svg role="img" aria-label={t('No search results illustration')} className="workspace-search-empty-illustration workspace-search-empty-illustration--phone" viewBox="15 30 150 100" dangerouslySetInnerHTML={{ __html: phoneSearchArtwork.replace(/^<svg[^>]*>|<\/svg>$/g, '') }}/>
  return <svg role="img" aria-label={t('No search results illustration')} className="workspace-search-empty-illustration" fill="none" viewBox="0 0 156 72">
    <g fill="currentColor" opacity=".08">{[4,32,60,88,116,144].flatMap((x,index)=>[8,36,64].map((y,row)=><rect height={index===2&&row===1?16:10} key={`${x}-${y}`} rx="2" width={index===2&&row===1?16:10} x={x-5} y={y-5}/>))}</g>
    <circle cx="78" cy="36" fill="var(--theme-surface-2)" r="20" stroke="var(--theme-border-strong)"/>
    <circle cx="75" cy="33" r="8" stroke="var(--theme-text-secondary)" strokeWidth="2"/><path d="m81 39 7 7" stroke="var(--theme-text-secondary)" strokeLinecap="round" strokeWidth="2"/>
  </svg>
}

function RecentSearches({ history, onSearch, onClear }: { history: SearchHistoryEntry[]; onSearch: (query: string) => void; onClear: () => void }) {
  const {t}=useI18n()
  if (!history.length) return null
  return <div className="workspace-recent-searches">
    <h2>{t('Recent searches')}</h2>
    {history.map(item => <button type="button" key={item.query} onClick={() => onSearch(item.query)}><Search size={13}/><span data-i18n-ignore>{item.query}</span></button>)}
    <button className="workspace-clear-history" type="button" onClick={onClear}><X size={13}/><span>{t('Clear History')}</span></button>
  </div>
}

function resultContext(result: SearchResult) {
  if (result.email) return result.email
  if (result.subtitle && result.subtitle !== 'Document') return markdownPlainText(result.subtitle)
}

function issueStatus(result: SearchResult): Pick<WorkflowState, 'id' | 'name' | 'color' | 'type'> | undefined {
  if (result.state) return result.state
  const type = result.statusType
  if (type === 'backlog' || type === 'unstarted' || type === 'started' || type === 'completed' || type === 'canceled') {
    return { id: type, name: result.statusName || type, color: result.color || 'currentColor', type }
  }
}

function SearchResultIcon({ result }: { result: SearchResult }) {
  const style = result.color ? { color: result.color } : undefined
  if (result.type === 'issue') {
    const state = issueStatus(result)
    return <span className="workspace-search-result-icon issue" style={style}>{state ? <StatusIcon state={state}/> : <Search size={15}/>}</span>
  }
  if (result.type === 'project') return <span className="workspace-search-result-icon" style={style}><ViewGlyph icon={normalizeProjectIcon(result.icon)} color={result.color}/></span>
  if (result.type === 'initiative') return <span className="workspace-search-result-icon" style={style}><ViewGlyph icon={result.icon ? normalizeProjectIcon(result.icon) : 'Initiative'} color={result.color}/></span>
  if (result.type === 'member') return <span className="workspace-search-result-icon"><UserRound/></span>
  if (result.type === 'customer') return <span className="workspace-search-result-icon"><Building2/></span>
  if (result.type === 'release') return <span className="workspace-search-result-icon"><ReleasesIcon/></span>
  if (result.type === 'view') return <span className="workspace-search-result-icon" style={style}><ViewGlyph icon={result.icon || 'CustomView'} color={result.color}/></span>
  return <span className="workspace-search-result-icon"><DocumentGlyph color={result.color} icon={result.icon}/></span>
}

function SearchLoading() {
  return <div className="workspace-search-loading">{Array.from({ length: 5 }, (_, index) => <span key={index}/>)}</div>
}

function relativeTime(value?: string,locale?:string) {
  if (!value) return ''
  const elapsed = Date.now() - new Date(value).getTime()
  const minutes = Math.floor(elapsed / 60_000)
  if(locale==='zh-CN') {
    const formatter=new Intl.RelativeTimeFormat(locale,{numeric:'auto'})
    if(minutes<1)return formatter.format(0,'second')
    if(minutes<60)return formatter.format(-minutes,'minute')
    if(minutes<1440)return formatter.format(-Math.floor(minutes/60),'hour')
    if(minutes<10080)return formatter.format(-Math.floor(minutes/1440),'day')
  }
  if (minutes < 1) return 'now'
  if (minutes < 60) return `${minutes}m`
  const hours = Math.floor(minutes / 60)
  if (hours < 24) return `${hours}h`
  const days = Math.floor(hours / 24)
  if (days < 7) return `${days}d`
  return new Intl.DateTimeFormat(locale, { month: 'short', day: 'numeric' }).format(new Date(value))
}
