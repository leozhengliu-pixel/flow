import { useStableCallback } from '@/hooks/use-latest-ref'
import { useEffect, useLayoutEffect, useMemo, useRef, useState, type ComponentPropsWithRef, type ReactElement, type ReactNode } from 'react'
import * as DropdownMenu from '@radix-ui/react-dropdown-menu'
import { FlowDropdownMenuContent, FlowMenuItem } from '@/components/ui/row-context-menu'
import { DeferredTooltip } from '@/components/ui/deferred-tooltip'
import { FlowTooltip, ScopedFlowTooltip } from '@/components/ui/tooltip'
import { Virtuoso } from 'react-virtuoso'
import { Link2 } from 'lucide-react'
import { FlowBellIcon, FlowFavoriteFilledIcon, FlowFavoriteIcon } from '@/components/issue/flow-header-icons'
import { useI18n } from '@/i18n/i18n'
import { DetailsIcon, FilterIcon } from '@/components/my-issues/my-issues-icons'
import { DisplayMenuActionRow, MyIssuesDisplayMenu, type MyIssuesDisplayMenuProps } from '@/components/my-issues/my-issues-display-menu'
import { MyIssuesFilterMenu } from '@/components/my-issues/my-issues-filter-menu'
import type { MyIssuesAppliedFilter } from '@/components/my-issues/my-issues-filter-types'
import type { MyIssuesDisplayOptions, MyIssuesFilterKey, MyIssuesFilterOption } from '@/components/my-issues/my-issues-surface'
import type { TeamIssuesRouteView } from '@/lib/app-routes'
import type { SavedView, Team } from '@/types/flow'
import { ViewGlyph } from '@/components/views/view-icon-picker'
import styles from './issue-explorer.module.css'
import { useIssueSurfaceControls } from '@/components/my-issues/use-issue-surface-controls'
import { usePhoneLayout } from '@/hooks/use-phone-layout'
import { AddViewIcon, InsightsIcon, PlusIcon } from '@/components/ui/view-action-icons'
import {
  ContentViewContainer,
  ContentViewHeader,
  ContentViewHeaderBreadcrumb,
  ContentViewHeaderFavoriteActionButton,
  ContentViewSubheader,
  NewContentViewHeaderTitle,
  ToolbarButtonsNavigation,
} from '@/components/content-view'

const VIEWS: { id: TeamIssuesRouteView; label: string }[] = [
  { id: 'active', label: 'Active' },
  { id: 'backlog', label: 'Backlog' },
  { id: 'all', label: 'All issues' },
]
const SAVED_VIEW_VIRTUALIZATION_THRESHOLD = 40

export type ViewEditorControls = { filterButton: ReactNode; displayButton: ReactNode; resourceTabs: ReactNode }

export function IssueExplorerSurface({
  children, viewSaving, scopeName, scopeHref, scopeTeam, activeView, viewHref, filters, filterBar, footer, viewEditor, viewEditorMode, draftName, draftPlaceholder, draftVisual, viewActions, displayOptions, detailsOpen, itemCount = 0,
  creatingView = false, favorite = false, filterActive = false, filterOpenSignal = 0, filterOptions, issueCountScope, insightsOpen = false, pendingView, refreshing = false, savedView, savedViews = [], savedViewHref, onAddView, onAdvancedFilter, onSavedViewSelect, onToggleFavorite, onFilterToggle, onDisplayOptionsChange, onDetailsOpenChange, onInsightsOpenChange, onNavigateView, onNewViewResourceChange, onOpenSidebar, onCreateIssue, displayMenuProps, resourceHeader, className, insightsLabel = 'view insights', teamFavorite = false, onToggleTeamFavorite, teamNotificationsHref,
}: {
  children: ReactNode
  viewSaving?: boolean
  scopeName: string
  scopeHref?: string
  scopeTeam?: Team
  activeView: TeamIssuesRouteView
  viewHref: (view: TeamIssuesRouteView) => string
  filters: MyIssuesAppliedFilter[]
  filterBar?: ReactNode
  /** Below the list (the reference app's "N issues hidden by filters"). */
  footer?: ReactNode
  /** The view card; a function receives the card's own filter / display buttons. */
  viewEditor?: ReactNode | ((controls: ViewEditorControls) => ReactNode)
  viewEditorMode?: 'create' | 'edit'
  /** Live name / icon from the editor for the header (the reference app updates it as you type). */
  draftName?: string
  /** Faded breadcrumb text while the name is empty (the suggested name). */
  draftPlaceholder?: string
  draftVisual?: { icon?: string; color?: string }
  /** Unsaved filters on a saved view: the funnel reads "Add another filter" with an active fill. */
  filterActive?: boolean
  onAdvancedFilter?: () => void
  viewActions?: ReactNode
  displayOptions: MyIssuesDisplayOptions
  detailsOpen: boolean
  insightsOpen?: boolean
  itemCount?: number
  creatingView?: boolean
  favorite?: boolean
  savedView?: SavedView
  pendingView?: Pick<SavedView, 'name' | 'color' | 'icon'>
  refreshing?: boolean
  savedViews?: SavedView[]
  savedViewHref?: (view: SavedView) => string
  filterOpenSignal?: number
  filterOptions?: (field: MyIssuesFilterKey) => MyIssuesFilterOption[] | undefined
  issueCountScope?: React.ComponentProps<typeof MyIssuesFilterMenu>['issueCountScope']
  onFilterToggle: (field: MyIssuesFilterKey, option: MyIssuesFilterOption) => void
  onDisplayOptionsChange: (options: MyIssuesDisplayOptions) => void
  onDetailsOpenChange: (open: boolean) => void
  onInsightsOpenChange?: (open: boolean) => void
  onNavigateView: (view: TeamIssuesRouteView) => void
  onNewViewResourceChange?: (resource: 'issues' | 'projects') => void
  onAddView?: () => void
  onSavedViewSelect?: (view: SavedView) => void
  onToggleFavorite?: () => void
  onOpenSidebar?: () => void
  onCreateIssue?: () => void
  displayMenuProps?: Partial<Omit<MyIssuesDisplayMenuProps, 'open' | 'onOpenChange' | 'options' | 'onChange'>>
  /** Titled resource views (label, member, customer…) instead of the team/workspace breadcrumb and tabs. */
  resourceHeader?: { icon?: ReactNode; title: ReactNode; actions?: ReactNode; tabs?: { id: string; label: string; href: string; active: boolean; onSelect: () => void }[] }
  className?: string
  /** Noun for the insights button ("Open {label}"). */
  insightsLabel?: string
  /** Team scope: the header star and the team notification settings link. */
  teamFavorite?: boolean
  onToggleTeamFavorite?: () => void
  teamNotificationsHref?: string
}) {
  const { t } = useI18n()
  const phone = usePhoneLayout()
  const {changeDisplayOpen,changeFilterOpen,displayOpen,filterOpen}=useIssueSurfaceControls(filterOpenSignal,detailsOpen,onDetailsOpenChange)
  const headingView = pendingView ?? savedView
  const mode = pendingView ? 'view' : viewEditor && viewEditorMode === 'edit' && savedView ? 'edit' : creatingView || (viewEditor && viewEditorMode !== 'edit') ? 'create' : 'view'
  // The reference app: F opens the filter menu, ⇧V the display options.
  useEffect(() => {
    if (viewSaving) return
    const onKey = (event: KeyboardEvent) => {
      if (event.metaKey || event.ctrlKey || event.altKey || event.defaultPrevented || event.repeat) return
      const target = event.target as HTMLElement | null
      if (target?.closest('input,textarea,select,[contenteditable="true"],[role="textbox"]') || document.querySelector('[role="dialog"],[role="alertdialog"],[data-radix-popper-content-wrapper]:not(:has(> [role="tooltip"]))')) return
      const key = event.key.toLowerCase()
      if (key === 'f' && !event.shiftKey) { event.preventDefault(); changeFilterOpen(true) }
      else if (key === 'v' && event.shiftKey) { event.preventDefault(); changeDisplayOpen(true) }
    }
    addEventListener('keydown', onKey)
    return () => removeEventListener('keydown', onKey)
  })
  const filterMenu = (trigger: ReactElement, align: 'center' | 'end' = 'center') => <MyIssuesFilterMenu open={filterOpen} onOpenChange={changeFilterOpen} filters={filters} options={filterOptions} optionsPending={refreshing} issueCountScope={issueCountScope} onToggle={onFilterToggle} onAdvanced={onAdvancedFilter} align={align} trigger={trigger} />
  const toggleFilter = useStableCallback(changeFilterOpen)
  const toggleOption = useStableCallback(onFilterToggle)
  const filterTrigger = useMemo(() => <ToolbarButton label={t(filterActive ? 'Add another filter' : 'Add filter')}
    tooltip={t('Add Filter')} shortcut="F" pressed={filterActive || undefined} data-filter-active={filterActive || undefined}>
    <FilterIcon />
  </ToolbarButton>, [filterActive, t])
  // A text condition can still be applied after the popover closes.
  const closedFilter = useMemo(() => <MyIssuesFilterMenu open={false} trigger={filterTrigger}
    onOpenChange={toggleFilter} optionsPending={refreshing} onToggle={toggleOption}/>,
  [filterTrigger, toggleFilter, refreshing, toggleOption])
  const toggleDisplay = useStableCallback(changeDisplayOpen)
  const toggleInsights = useStableCallback((value: boolean) => onInsightsOpenChange?.(value))
  const displayMenu = useMemo(() => <MyIssuesDisplayMenu {...displayMenuProps}
    phoneExtraActions={<DisplayMenuActionRow label="Insights" checked={insightsOpen} onChange={toggleInsights}/>}
    open={displayOpen} onOpenChange={toggleDisplay} options={displayOptions} onChange={onDisplayOptionsChange}
  />, [displayMenuProps, insightsOpen, toggleInsights, displayOpen, toggleDisplay, displayOptions, onDisplayOptionsChange])
  const editorControls: ViewEditorControls = {
    filterButton: <ScopedFlowTooltip label={t('Add Filter')} shortcut="F" disabled={filterOpen}><span className={styles.cardDisplay}>{filterMenu(<ToolbarButton label={t('Add filter')} className={styles.cardButton}><FilterIcon /></ToolbarButton>, 'end')}</span></ScopedFlowTooltip>,
    displayButton: <span className={styles.cardDisplay}>{displayMenu}</span>,
    resourceTabs: <nav className={styles.resourceTabs} aria-label="View resource">
      <button className={`${styles.resourceTab} ui-pill`} data-active="true" type="button" aria-current="page">{t('Issues')}</button>
      <button className={`${styles.resourceTab} ui-pill`} type="button" onClick={() => onNewViewResourceChange?.('projects')}>{t('Projects')}</button>
    </nav>,
  }
  const renderedEditor = typeof viewEditor === 'function' ? viewEditor(editorControls) : viewEditor
  const renderSavedView = (item: SavedView) => <a key={item.id} href={savedViewHref?.(item) ?? '#'} className={`${styles.savedTab} ui-pill`} onClick={event => { event.preventDefault(); onSavedViewSelect?.(item) }}><ViewGlyph color={item.color} icon={item.icon}/><span data-i18n-ignore>{item.name}</span></a>

  const header = (
    <ContentViewHeader compact insetRow onOpenSidebar={onOpenSidebar} onCreateIssue={mode === 'view' ? onCreateIssue : undefined}>
      {mode === 'create' ? (
        <>
          <ContentViewHeaderBreadcrumb
            items={[
              { id: 'views', label: t('Views') },
              { id: 'all-issues', label: <span className={draftName ? undefined : styles.draftPlaceholder} data-i18n-ignore>{draftName || draftPlaceholder || t('All issues')}</span>, current: true },
            ]}
            separator={phone ? undefined : <span aria-hidden="true" className={styles.crumbSeparator}>›</span>}
          />
          <span className={styles.headerEnd}>
            <ScopedFlowTooltip label={t('Copy URL')}><button className={styles.headerAction} type="button" aria-label={t('Copy URL')} onClick={() => void navigator.clipboard.writeText(window.location.href)}>
              <Link2 size={14} />
            </button></ScopedFlowTooltip>
            <ScopedFlowTooltip label={t(insightsOpen ? 'Close Insights' : 'Open Insights')}><button className={styles.headerAction} type="button" aria-label={t(insightsOpen ? 'Close Insights' : 'Open Insights')} aria-pressed={insightsOpen} onClick={() => onInsightsOpenChange?.(!insightsOpen)}>
              <InsightsIcon />
            </button></ScopedFlowTooltip>
          </span>
        </>
      ) : headingView ? (
        <NewContentViewHeaderTitle
          icon={<ViewGlyph className={styles.headerViewIcon} color={(mode === 'edit' && draftVisual?.color) || headingView.color} icon={(mode === 'edit' && draftVisual?.icon) || headingView.icon} />}
          title={<span data-i18n-ignore>{mode === 'edit' ? draftName || headingView.name : headingView.name}</span>}
          actions={!pendingView && (
            <>
              {onToggleFavorite && mode !== 'edit' ? (
                <ContentViewHeaderFavoriteActionButton favorited={favorite} onClick={onToggleFavorite} icon={<SavedViewFavoriteIcon />} />
              ) : null}
              {viewActions ? <span className={styles.headerViewActions}>{viewActions}</span> : null}
            </>
          )}
        />
      ) : resourceHeader ? (
        <NewContentViewHeaderTitle icon={resourceHeader.icon} title={resourceHeader.title} actions={resourceHeader.actions} />
      ) : (
        <>
          <ContentViewHeaderBreadcrumb
            items={[
              {
                id: 'scope',
                label: scopeName,
                href: scopeHref,
                tooltip: scopeTeam ? 'Team overview' : undefined,
                icon: scopeTeam ? <ViewGlyph className={styles.scopeIcon} color={scopeTeam.color} icon={scopeTeam.icon || 'Team'} /> : undefined,
              },
              { id: 'issues', label: 'Issues', current: true },
            ]}
          />
          {scopeTeam && onToggleTeamFavorite ? <DeferredTooltip label={teamFavorite ? 'Remove from favorites' : 'Favorite page'} shortcut="⌥ F"><button type="button" role="switch" aria-checked={teamFavorite} aria-label={t(teamFavorite ? 'Remove from favorites' : 'Add to favorites')} className={styles.phoneTeamFavorite} onClick={onToggleTeamFavorite}>{teamFavorite ? <FlowFavoriteFilledIcon /> : <FlowFavoriteIcon />}</button></DeferredTooltip> : null}
        </>
      )}
      {scopeTeam && !savedView && teamNotificationsHref ? <DeferredTooltip label="Notification settings"><a className={styles.phoneTeamNotifications} href={teamNotificationsHref} aria-label={t('Setup team notifications')}><FlowBellIcon /></a></DeferredTooltip> : null}
      {mode === 'view' && onCreateIssue ? <DeferredTooltip label="Create new issue" shortcut="C" align="end"><button className={styles.headerNewIssue} data-header-new-issue type="button" onClick={onCreateIssue}><PlusIcon width={14} height={14} /><span>{t('New issue')}</span></button></DeferredTooltip> : null}
    </ContentViewHeader>
  )

  // Team view tabs collapse like the design reference's when the toolbar is too narrow: the leading tabs that fit,
  // then one pill with the current (or next) view and a chevron opening the rest.
  const viewTabsRef = useRef<HTMLElement>(null)
  const tabWidths = useRef<number[]>([])
  const [collapsedFrom, setCollapsedFrom] = useState<number>()
  const collapsibleTabs = !resourceHeader && !savedView && !savedViews.length
  useLayoutEffect(() => {
    const nav = viewTabsRef.current
    if (!nav || !collapsibleTabs || typeof ResizeObserver === 'undefined') return
    // Touch phones keep every tab in a scrolling row (the phone gate's measurements); only fine pointers collapse.
    const coarse = window.matchMedia?.('(pointer: coarse)').matches
    const measure = () => {
      if (coarse) { setCollapsedFrom(undefined); return }
      const tabs = [...nav.querySelectorAll<HTMLElement>('[data-view-tab]')]
      if (tabs.every(tab => !tab.dataset.collapsed)) tabWidths.current = tabs.map(tab => tab.getBoundingClientRect().width)
      const widths = tabWidths.current
      const GAP = 4, ADD_VIEW = 28 + GAP, CHEVRON = 14
      const sum = (count: number) => widths.slice(0, count).reduce((total, width) => total + width + GAP, 0)
      if (sum(widths.length) + ADD_VIEW <= nav.clientWidth) { setCollapsedFrom(undefined); return }
      const activeIndex = VIEWS.findIndex(view => view.id === activeView)
      for (let from = widths.length - 1; from >= 1; from--) {
        const shown = activeIndex >= from ? activeIndex : from
        if (sum(from) + widths[shown] + CHEVRON + ADD_VIEW <= nav.clientWidth) { setCollapsedFrom(from); return }
      }
      setCollapsedFrom(1)
    }
    measure()
    const observer = new ResizeObserver(measure)
    observer.observe(nav)
    return () => observer.disconnect()
  }, [activeView, collapsibleTabs])

  const toolbar = (
    <ContentViewSubheader
      borderless
      start={
        resourceHeader?.tabs ? (
          <nav className={styles.tabs} aria-label="Views">
            {resourceHeader.tabs.map(tab => <a key={tab.id} href={tab.href} className={`${styles.tab} ui-pill`} data-active={tab.active} aria-current={tab.active ? 'page' : undefined} onClick={event => { if (event.metaKey || event.ctrlKey || event.shiftKey || event.button !== 0) return; event.preventDefault(); tab.onSelect() }}>{tab.label}</a>)}
          </nav>
        ) : headingView || resourceHeader ? (
          <span className={styles.viewCount}>{itemCount} {itemCount === 1 ? 'issue' : 'issues'}</span>
        ) : (
          <nav ref={viewTabsRef} className={styles.tabs} aria-label={t('{name} issue views').replace('{name}', () => scopeName)}>
            {VIEWS.map((view, index) => (
              <a
                key={view.id}
                href={viewHref(view.id)}
                className={`${styles.tab} ui-pill`}
                data-view-tab
                data-collapsed={collapsedFrom !== undefined && index >= collapsedFrom ? true : undefined}
                data-active={activeView === view.id}
                aria-current={activeView === view.id ? 'page' : undefined}
                onClick={event => {
                  if (event.metaKey || event.ctrlKey || event.shiftKey || event.button !== 0) return
                  event.preventDefault()
                  onNavigateView(view.id)
                }}
              >
                <span>{t(view.label)}</span>
              </a>
            ))}
            {collapsedFrom !== undefined && <ViewTabsOverflow views={VIEWS.slice(collapsedFrom)} activeView={activeView} onNavigateView={onNavigateView}/>}
            {savedViews.length > SAVED_VIEW_VIRTUALIZATION_THRESHOLD ? (
              <Virtuoso
                horizontalDirection
                className={styles.savedTabs}
                data={savedViews}
                computeItemKey={(_index, item) => item.id}
                increaseViewportBy={360}
                itemContent={(_index, item) => renderSavedView(item)}
              />
            ) : (
              savedViews.map(renderSavedView)
            )}
            <DeferredTooltip label="Create new view"><button className={styles.addView} type="button" aria-label="Add new view" onClick={onAddView} disabled={refreshing}><AddViewIcon /></button></DeferredTooltip>
          </nav>
        )
      }
      end={
        <ToolbarButtonsNavigation className={styles.actions}>
          {filterOpen ? filterMenu(filterTrigger) : closedFilter}
          {displayMenu}
          {!phone && <ToolbarButton className={styles.insightsButton} label={`${insightsOpen ? 'Close' : 'Open'} ${insightsLabel}`} tooltip={`${insightsOpen ? 'Close' : 'Open'} ${insightsLabel}`} pressed={insightsOpen} onClick={() => onInsightsOpenChange?.(!insightsOpen)}>
            <InsightsIcon />
          </ToolbarButton>}
          {mode === 'view' && (
            <ToolbarButton
              data-details-trigger=""
              label={savedView ? (detailsOpen ? 'Close view details' : 'Open view details') : (detailsOpen ? 'Close details' : 'Open details')}
              tooltip={savedView ? (detailsOpen ? 'Close view details' : 'Open view details') : (detailsOpen ? 'Close details' : 'Open details')}
              shortcut={isMacPlatform() ? '⌘ I' : 'Ctrl I'}
              tooltipAlign="end"
              pressed={detailsOpen}
              onClick={() => onDetailsOpenChange(!detailsOpen)}
            >
              <DetailsIcon open={detailsOpen} />
            </ToolbarButton>
          )}
        </ToolbarButtonsNavigation>
      }
    />
  )

  return (
    <ContentViewContainer framed inset="tall" data-issue-explorer="true" data-creating-view={viewEditorMode === 'create' || undefined} data-team-issue-surface={scopeTeam && !savedView && !resourceHeader ? 'true' : undefined} className={className}>
      {header}
      {mode === 'view' && toolbar}
      {mode === 'edit' && <ContentViewSubheader borderless start={<span className={styles.viewCount}>{itemCount} {itemCount === 1 ? 'issue' : 'issues'}</span>} />}
      {renderedEditor && <div className={styles.createPanel} data-mode={mode} hidden={Boolean(pendingView)}>{renderedEditor}</div>}
      {filterBar}
      <div className={styles.body} aria-busy={refreshing || undefined} data-insights-open={insightsOpen} data-saved-panel-open={Boolean((savedView || mode === 'create') && (detailsOpen || insightsOpen))}>
        {children}
      </div>
      {footer}
    </ContentViewContainer>
  )
}

function SavedViewFavoriteIcon() {
  return <svg aria-hidden="true" width="14" height="14" viewBox="0 0 16 16" fill="currentColor"><path d="M10.5193 4.98997L9.46118 2.01693C9.34483 1.70806 9.1452 1.45362 8.88451 1.27433C8.62466 1.09562 8.31641 1 8.00081 1C7.68521 1 7.37696 1.09562 7.11712 1.27433C6.85642 1.45362 6.65679 1.70806 6.54528 2.00374L5.48248 4.98997L2.55536 4.98997C2.23765 4.98973 1.92683 5.08675 1.66556 5.26809C1.40342 5.45004 1.20379 5.70812 1.09414 6.00737C0.984248 6.30728 0.970192 6.63372 1.05394 6.94194C1.13753 7.2496 1.31442 7.52386 1.56019 7.7275L4.08545 9.80411L3.02371 12.9604C2.91854 13.2733 2.91647 13.6112 3.01776 13.9252C3.11884 14.2385 3.3175 14.5113 3.58464 14.7044C3.85102 14.8969 4.17178 15.0003 4.50071 14.9996C4.82872 14.9993 5.14907 14.8951 5.41483 14.702L8.00053 12.8223L10.5851 14.7014C10.8496 14.8944 11.17 14.9991 11.4991 15C11.8281 15.0009 12.1491 14.8978 12.4157 14.7054C12.6831 14.512 12.882 14.239 12.9833 13.926C13.0848 13.6113 13.0827 13.2731 12.9773 12.9602L11.9156 9.80207L14.444 7.72408C14.695 7.51166 14.8686 7.23684 14.9493 6.92968C15.0168 6.67352 15.0167 6.40505 14.9504 6.15011L14.9022 5.99753C14.791 5.70157 14.5918 5.44667 14.3314 5.26673C14.0718 5.08736 13.7637 4.9909 13.4479 4.98998H10.5193ZM13.4986 6.54821C13.4962 6.55733 13.491 6.56562 13.4832 6.57224L10.7049 8.85551C10.546 8.98629 10.4307 9.16168 10.3739 9.35896C10.3168 9.55714 10.3214 9.76807 10.3875 9.96371L11.5556 13.4385C11.5586 13.4474 11.5587 13.4565 11.5559 13.4652C11.553 13.4741 11.5467 13.4827 11.5378 13.4891C11.5281 13.4961 11.5159 13.5 11.503 13.5C11.4902 13.5 11.4779 13.496 11.4683 13.4889L8.60012 11.4036C8.42554 11.2769 8.21577 11.2088 8.00055 11.2088C7.78531 11.2088 7.5755 11.2769 7.40134 11.4034L4.53289 13.4886C4.52321 13.4957 4.511 13.4996 4.49835 13.4996C4.48523 13.4997 4.47312 13.4958 4.46329 13.4887C4.45442 13.4822 4.44826 13.4738 4.4453 13.4646C4.44255 13.4561 4.4426 13.4471 4.44547 13.4386L5.61393 9.96499C5.67961 9.76981 5.68428 9.5592 5.62728 9.3612C5.57043 9.16375 5.45499 8.98835 5.29643 8.85789L2.51507 6.57069C2.50925 6.56586 2.50387 6.55753 2.50146 6.54865C2.49919 6.54032 2.49957 6.53163 2.50257 6.52343C2.50583 6.51453 2.5121 6.50643 2.52085 6.50035C2.53046 6.49368 2.54238 6.48996 2.55479 6.48997H5.8221C6.03248 6.4897 6.23685 6.42501 6.40824 6.30453C6.58053 6.18341 6.71109 6.01179 6.78158 5.81318L7.9609 2.49821C7.95727 2.50944 7.95646 2.51419 7.9574 2.5155C7.97668 2.50367 7.98851 2.5 8.00081 2.5C8.01311 2.5 8.02494 2.50367 8.03451 2.51025C8.04324 2.51683 8.04952 2.52419 8.05284 2.53307L9.22029 5.81379C9.29053 6.01192 9.42137 6.18383 9.59407 6.30503C9.76589 6.4256 9.97082 6.49011 10.1806 6.48997H13.4457C13.4563 6.49001 13.4686 6.49385 13.4786 6.50077L13.4902 6.5114L13.4977 6.52418C13.5004 6.53198 13.5007 6.54022 13.4986 6.54821Z" /></svg>
}

function isMacPlatform() {
  if (typeof navigator === 'undefined') return true
  return /mac|iphone|ipad|ipod/i.test(navigator.platform || navigator.userAgent)
}

/** An icon button; `tooltip` (with an optional `shortcut`) adds the app tooltip, which stays closed while the button's menu is open. */
function ToolbarButton({ children, label, pressed, className, tooltip, shortcut, tooltipAlign, ...props }: ComponentPropsWithRef<'button'> & { label: string; pressed?: boolean; tooltip?: string; shortcut?: string; tooltipAlign?: 'start' | 'center' | 'end' }) {
  const button = <button type="button" className={`${styles.iconButton} ui-pill ${className ?? ''}`} aria-label={label} aria-pressed={pressed} {...props}>{children}</button>
  // A popover supplies its own trigger ref and open state.
  const Hint = props.ref ? FlowTooltip : DeferredTooltip
  return tooltip ? <Hint label={tooltip} shortcut={shortcut} align={tooltipAlign} disabled={props['aria-expanded'] === true || props['aria-expanded'] === 'true'}>{button}</Hint> : button
}

/** The collapsed view tabs: the current view's label (or the first hidden one) with a chevron; the menu lists them all. */
function ViewTabsOverflow({ views, activeView, onNavigateView }: { views: { id: TeamIssuesRouteView; label: string }[]; activeView: TeamIssuesRouteView; onNavigateView: (view: TeamIssuesRouteView) => void }) {
  const { t } = useI18n()
  const shown = views.find(view => view.id === activeView) ?? views[0]
  const rest = views.filter(view => view.id !== shown.id).length
  return <DropdownMenu.Root>
    <DropdownMenu.Trigger asChild>
      <button type="button" className={`${styles.tab} ${styles.tabOverflow} ui-pill`} data-active={shown.id === activeView} aria-label={t('{count} more').replace('{count}', () => String(rest))}>
        <span>{t(shown.label)}</span>
        <svg aria-hidden="true" width="8" height="9" viewBox="0 0 8 9" fill="none"><path d="M1.25 3.25 4 6l2.75-2.75" stroke="currentColor" strokeWidth="1.25" strokeLinecap="round" strokeLinejoin="round"/></svg>
      </button>
    </DropdownMenu.Trigger>
    <DropdownMenu.Portal><FlowDropdownMenuContent label={t('Views')} align="start" sideOffset={4}>
      {views.map(view => <FlowMenuItem key={view.id} label={view.label} onSelect={() => onNavigateView(view.id)}/>)}
    </FlowDropdownMenuContent></DropdownMenu.Portal>
  </DropdownMenu.Root>
}
