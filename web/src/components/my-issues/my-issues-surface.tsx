import { useOptionalAction } from '@/hooks/use-latest-ref'
import { forwardRef, useMemo, useEffect, useLayoutEffect, useRef, useState, type ButtonHTMLAttributes, type ReactNode } from 'react'
import * as Popover from '@radix-ui/react-popover'
import { FlowTooltip } from '@/components/ui/tooltip'
import { DetailsIcon, FilterIcon, TabsOverflowIcon } from './my-issues-icons'
import { InsightsIcon, PlusIcon } from '@/components/ui/view-action-icons'
import { defaultMyIssuesDisplayOptions } from './my-issues-display-defaults'
import { useIssueSurfaceControls } from './use-issue-surface-controls'
import { DisplayMenuActionRow, MyIssuesDisplayMenu, type MyIssuesDisplayMenuProps } from './my-issues-display-menu'
import { MyIssuesFilterMenu } from './my-issues-filter-menu'
import type { MyIssuesAppliedFilter } from './my-issues-filter-types'
import { usePhoneLayout } from '@/hooks/use-phone-layout'
import { useDesktopLayout } from '@/hooks/use-desktop-layout'
import { useOptionalTranslate } from '@/i18n/i18n'
import styles from './my-issues.module.css'
import {
  ContentViewContainer,
  ContentViewHeader,
  ContentViewHeaderTitle,
  ContentViewSubheader,
  ToolbarButtonsNavigation,
} from '@/components/content-view'

export type MyIssuesView = 'assigned' | 'created' | 'subscribed' | 'activity' | 'shared'
export type MyIssuesGrouping = 'focus' | 'status' | 'statusType' | 'priority' | 'project' | 'milestone' | 'assignee' | 'agent' | 'cycle' | 'label' | 'team' | 'customer' | 'parent' | 'sla' | 'release' | 'releaseDate' | 'labelGroup' | 'activityDate' | 'none'
export type MyIssuesOrdering = 'importance' | 'title' | 'status' | 'assignee' | 'priority' | 'estimate' | 'created' | 'updated' | 'myActivity' | 'dueDate' | 'linkCount' | 'customerCount' | 'customerRevenue' | 'customerImportantCount' | 'timeInStatus'
export type MyIssuesProperty = 'id' | 'status' | 'assignee' | 'creator' | 'priority' | 'project' | 'cycle' | 'dueDate' | 'milestone' | 'sla' | 'estimate' | 'release' | 'labels' | 'links' | 'customers' | 'customerRevenue' | 'timeInStatus' | 'myActivity' | 'created' | 'updated' | 'pullRequests'

export interface MyIssuesDisplayOptions {
  /** The reference app layouts: split = narrow list beside the selected issue. */
  layout: 'list' | 'board' | 'split'
  grouping: MyIssuesGrouping
  /** The parent label group used by the `labelGroup` grouping (the reference app "group by label group"). */
  labelGroupId?: string
  /** The label group used when the sub-grouping (board rows) is `labelGroup`; it never equals `labelGroupId` when both groupings are label groups. */
  subLabelGroupId?: string
  /** Unset means the reference default: status groups run started, unstarted, backlog, triage, completed, canceled; other groupings run ascending. A stored value keeps exactly its own order. */
  groupOrder?: 'asc' | 'desc'
  subGrouping: MyIssuesGrouping
  ordering: MyIssuesOrdering
  /** Unset means the ordering field's natural direction (the reference app `viewOrderingDirection`). */
  orderDirection?: 'asc' | 'desc'
  completedWindow: 'all' | 'pastDay' | 'pastWeek' | 'pastMonth' | 'currentCycle' | 'none'
  orderCompletedByRecency: boolean
  showSubIssues: boolean
  showEmptyGroups: boolean
  /** Board rows (sub-groups) without issues; lists use `showEmptyGroups` for both levels. */
  showEmptyRows?: boolean
  nestedSubIssues: boolean
  hiddenGroupIds: string[]
  /** The reference app `showTriageIssues`; undefined means the surface default. */
  showTriageIssues?: boolean
  /** The reference app `showArchivedItems`. */
  showArchived?: boolean
  /** The reference app `showSubTeamIssues`; only meaningful on team-scoped views. */
  showSubTeamIssues?: boolean
  properties: Set<MyIssuesProperty>
}

export interface MyIssuesSurfaceProps {
  activeView?: MyIssuesView
  children?: ReactNode
  filterBar?: ReactNode
  viewCounts?: Partial<Record<MyIssuesView, number>>
  viewHref?: (view: MyIssuesView) => string
  detailsOpen?: boolean
  insightsOpen?: boolean
  displayOptions?: MyIssuesDisplayOptions
  filterOpenSignal?: number
  filters?: MyIssuesAppliedFilter[]
  onDetailsOpenChange?: (open: boolean) => void
  onInsightsOpenChange?: (open: boolean) => void
  onDisplayOptionsChange?: (options: MyIssuesDisplayOptions) => void
  filterOptions?: (filter: MyIssuesFilterKey) => MyIssuesFilterOption[] | undefined
  issueCountScope?: React.ComponentProps<typeof MyIssuesFilterMenu>['issueCountScope']
  onFilterSelect?: (filter: MyIssuesFilterKey, option?: MyIssuesFilterOption) => void
  onFilterToggle?: (filter: MyIssuesFilterKey, option: MyIssuesFilterOption) => void
  /** "Advanced filter" adds an advanced-filter chip. */
  onAdvancedFilter?: () => void
  onViewChange?: (view: MyIssuesView) => void
  onOpenSidebar?: () => void
  onCreateIssue?: () => void
  /** Surface-specific display menu capabilities (available groupings/orderings, toggles, footer). */
  displayMenuProps?: Partial<Omit<MyIssuesDisplayMenuProps, 'open' | 'onOpenChange' | 'options' | 'onChange'>>
}

/** `suggestedLabel` is the pre-Triage-Intelligence field, kept so saved filters still apply. */
/** `owner` is the Documents list's owner filter (documents have owners, issues have assignees). */
export type MyIssuesFilterKey = typeof filterGroups[number]['items'][number]['id'] | 'suggestedLabel' | 'owner'
export interface MyIssuesFilterOption { id: string; currentUser?: boolean; label: string; /** A label's group: the row reads "Group › Label". */ groupLabel?: string; /** A sub-team's nesting level under its parent team in the list: icon and name shift 24px per level and a tree elbow joins it to the row above. */ indent?: number; /** Values that mean this option (every status of a merged status group): a stored alias shows and toggles as the option. */ aliases?: string[]; /** Agent member: rendered with the reference app's "Agent" pill. */ agent?: boolean; color?: string; teamIcon?: string; count?: number; children?: MyIssuesFilterOption[]; kind?: string; stateType?: 'backlog'|'unstarted'|'started'|'completed'|'canceled'; projectType?: string; priority?: 0|1|2|3|4; avatarUrl?: string; filterLabel?: string; operatorLabel?: string; negativeOperatorLabel?: string; textConditionPrefix?: string; textConditionInput?: 'text' | 'date'; /** The reference app's number sub-menu ("Enter customer count…"): picking a comparison applies `<prefix><number>`. */ numberInput?: { prefix: string; placeholder: string; revenue?: { currency: string; monthly: boolean } }; /** A number filter's comparison (the chip operator). */ comparison?: 'gte' | 'lte' | 'eq' | 'neq'; /** A custom day's or period's comparison chosen in the date dialog (the chip operator). */ dateOperator?: 'before' | 'after' | 'on' | 'within'; /** Hides the "N issues" match count (the reference app's hideMatchCount). */ hideCount?: boolean; /** Extra search terms for the value picker. */ keywords?: string; /** A category whose search also offers typed durations (`status:` → "2 days" as `status:-2d`). */ durationSearch?: string; /** The category's search placeholder (the reference app: "Try: 2 days, 3 weeks…"). */ searchPlaceholder?: string }

const views: { id: MyIssuesView; label: string }[] = [
  { id: 'assigned', label: 'Assigned' },
  { id: 'created', label: 'Created' },
  { id: 'subscribed', label: 'Subscribed' },
  { id: 'activity', label: 'Activity' },
  { id: 'shared', label: 'Shared with me' },
]

const filterGroups = [
  { items: [{ id: 'ai', label: 'AI filter' }] },
  { items: [{ id: 'advanced', label: 'Advanced filter' }] },
  { items: [
    { id: 'team', label: 'Team', submenu: true }, { id: 'status', label: 'Status', submenu: true }, { id: 'assignee', label: 'Assignee', submenu: true },
    { id: 'agent', label: 'Agent', submenu: true }, { id: 'agentSession', label: 'Agent Session', submenu: true },
    { id: 'creator', label: 'Creator', submenu: true }, { id: 'priority', label: 'Priority', submenu: true }, { id: 'estimate', label: 'Estimate', submenu: true },
    { id: 'labels', label: 'Labels', submenu: true }, { id: 'relations', label: 'Relations', submenu: true }, { id: 'suggestedLabel', label: 'Suggested label', submenu: true },
    { id: 'triageIntelligence', label: 'Triage Intelligence', submenu: true }, { id: 'dates', label: 'Dates', submenu: true },
  ] },
  { items: [
    { id: 'projectMilestone', label: 'Project milestone', submenu: true },
    { id: 'project', label: 'Project', submenu: true }, { id: 'projectProperties', label: 'Project properties', submenu: true },
    { id: 'initiative', label: 'Initiative', submenu: true }, { id: 'cycle', label: 'Cycle', submenu: true },
    { id: 'addedToCycle', label: 'Added to cycle', submenu: true }, { id: 'releases', label: 'Releases', submenu: true },
    { id: 'customers', label: 'Customers', submenu: true },
  ] },
  { items: [
    { id: 'subscribers', label: 'Subscribers', submenu: true }, { id: 'externalSource', label: 'External source', submenu: true }, { id: 'autoClosed', label: 'Auto-closed' },
    { id: 'content', label: 'Content', submenu: true }, { id: 'links', label: 'Links', submenu: true },
    { id: 'template', label: 'Template', submenu: true },
  ] },
] as const

export function MyIssuesSurface({
  activeView = 'assigned', children, filterBar, detailsOpen = false, insightsOpen = false, displayOptions = defaultMyIssuesDisplayOptions, filterOpenSignal = 0, filters = [], viewCounts, viewHref,
  filterOptions, issueCountScope, onAdvancedFilter, onDetailsOpenChange, onInsightsOpenChange, onDisplayOptionsChange, onFilterSelect, onFilterToggle, onViewChange, onOpenSidebar: openSidebar, onCreateIssue: createIssue, displayMenuProps,
}: MyIssuesSurfaceProps) {
  const {changeDisplayOpen,changeFilterOpen,displayOpen,filterOpen}=useIssueSurfaceControls(filterOpenSignal,detailsOpen,onDetailsOpenChange)
  const phone = usePhoneLayout()
  const desktop = useDesktopLayout()
  const t = useOptionalTranslate()
  const navRef = useRef<HTMLElement>(null)
  const measureRef = useRef<HTMLDivElement>(null)
  const triggerRef = useRef<HTMLButtonElement>(null)
  const itemRefs = useRef<(HTMLButtonElement | null)[]>([])
  const [overflowOpen, setOverflowOpen] = useState(false)
  const [visibleCount, setVisibleCount] = useState(views.length)
  const activeIndex = Math.max(0, views.findIndex(view => view.id === activeView))
  // Fit the reference app's tab strip: keep as many leading views as fit beside the
  // overflow pill. When the selected view itself would overflow, the pill shows the
  // selected view and is active, while the rest stay in its menu.
  useLayoutEffect(() => {
    if (!phone) return
    const nav = navRef.current, measure = measureRef.current
    if (!nav || !measure) return
    const compute = () => {
      const available = nav.clientWidth
      const widths = [...measure.querySelectorAll<HTMLElement>('[data-tab-measure]')].map(element => element.getBoundingClientRect().width)
      if (!widths.length) return
      const activePill = measure.querySelector<HTMLElement>('[data-tab-measure-active]')
      const activePillWidth = activePill?.getBoundingClientRect().width ?? (widths[activeIndex] ?? 0) + 15
      const gap = 8
      let count = 0, used = 0
      for (let index = 0; index < views.length; index++) {
        const next = used + (count ? gap : 0) + widths[index]
        const remaining = views.length - (index + 1)
        if (remaining === 0) {
          if (next <= available + 0.5) { count = index + 1; used = next }
          break
        }
        const countPillWidth = measure.querySelector<HTMLElement>(`[data-tab-measure-count="${remaining}"]`)?.getBoundingClientRect().width ?? 0
        const pill = activeIndex <= index ? countPillWidth : activePillWidth
        if (next + gap + pill <= available + 0.5) { count = index + 1; used = next } else break
      }
      setVisibleCount(count)
    }
    compute()
    if (typeof ResizeObserver === 'undefined') return
    const observer = new ResizeObserver(compute)
    observer.observe(nav)
    observer.observe(measure)
    return () => observer.disconnect()
  }, [phone, activeIndex, t])
  const showOverflow = phone && visibleCount < views.length
  const shownViews = phone ? views.slice(0, visibleCount) : views.filter(view => !desktop || view.id !== 'shared' || activeView === 'shared')
  const overflowViews = phone ? views.slice(visibleCount) : []
  const activeHidden = showOverflow && activeIndex >= visibleCount
  const menuViews = activeHidden ? overflowViews.filter(view => view.id !== activeView) : overflowViews
  const overflowLabel = activeHidden
    ? (menuViews.length ? t('{name} & {count} more').replace('{name}', () => views[activeIndex].label).replace('{count}', () => String(menuViews.length)) : views[activeIndex].label)
    : t('{count} more').replace('{count}', () => String(overflowViews.length))
  const overflowVisibleLabel = activeHidden ? views[activeIndex].label : overflowLabel
  useEffect(() => { if (!overflowOpen) itemRefs.current = [] }, [overflowOpen])
  const onOpenSidebar = useOptionalAction(openSidebar)
  const onCreateIssue = useOptionalAction(createIssue)
  const toggleDetails = useOptionalAction(onDetailsOpenChange)
  const header = useMemo(() => (
    <ContentViewHeader compact insetRow onOpenSidebar={onOpenSidebar} onCreateIssue={onCreateIssue}>
      <ContentViewHeaderTitle title="My issues" />
      {onCreateIssue ? <FlowTooltip label="Create new issue" shortcut="C" align="end"><button className={styles.headerNewIssue} type="button" onClick={onCreateIssue}><PlusIcon width={14} height={14} /><span>{t('New issue')}</span></button></FlowTooltip> : null}
    </ContentViewHeader>
  ), [onOpenSidebar, onCreateIssue, t])
  const detailsButton = useMemo(() => (
    <FlowTooltip label={detailsOpen ? 'Close details' : 'Open details'} shortcut="⌘ I"><ToolbarButton label={detailsOpen ? 'Close details' : 'Open details'} pressed={detailsOpen} aria-expanded={detailsOpen} onClick={() => toggleDetails?.(!detailsOpen)}><DetailsIcon open={detailsOpen}/></ToolbarButton></FlowTooltip>
  ), [detailsOpen, toggleDetails])
  return <ContentViewContainer framed inset="tall" data-my-issues-surface="true">
    {header}
    <ContentViewSubheader
      borderless
      className={styles.viewsSubheader}
      start={
        <nav ref={navRef} className={styles.tabs} aria-label="My issues views">
          {shownViews.map(view => <a key={view.id} href={viewHref?.(view.id) ?? `#${view.id}`} className={`${styles.tab} ui-pill`} data-active={activeView === view.id} data-disabled={activeView === view.id} aria-current={activeView === view.id ? 'page' : undefined} aria-label={viewCounts?.[view.id] == null ? view.label : `${view.label}, ${viewCounts[view.id]} issues`} onClick={event => { if (event.metaKey || event.ctrlKey || event.shiftKey || event.button !== 0) return; event.preventDefault(); onViewChange?.(view.id) }}>{view.label}</a>)}
          {showOverflow && <Popover.Root open={overflowOpen} onOpenChange={setOverflowOpen}>
            <Popover.Trigger asChild>
              <button ref={triggerRef} type="button" className={`${styles.tab} ${styles.tabsOverflow} ${activeHidden ? styles.tabsOverflowActive : styles.tabsOverflowCount} ui-pill`} data-active={activeHidden || undefined} aria-label={overflowLabel} aria-haspopup="menu" aria-expanded={overflowOpen}>
                <span>{overflowVisibleLabel}</span><TabsOverflowIcon aria-hidden="true"/>
              </button>
            </Popover.Trigger>
            <Popover.Portal>
              <Popover.Content className={styles.tabsMenu} data-flow-motion="floating" side="bottom" align="start" sideOffset={4} collisionPadding={8} role="menu" aria-label={t('More views')} onOpenAutoFocus={event => { event.preventDefault(); requestAnimationFrame(() => itemRefs.current[0]?.focus()) }}>
                <div className={styles.tabsMenuInner}>
                  {menuViews.map((view, index) => <button key={view.id} ref={element => { itemRefs.current[index] = element }} type="button" role="menuitem" className={styles.tabsMenuItem} onClick={() => { setOverflowOpen(false); onViewChange?.(view.id) }} onKeyDown={event => {
                    if (event.key === 'ArrowDown' || event.key === 'ArrowUp') {
                      event.preventDefault()
                      const step = event.key === 'ArrowDown' ? 1 : -1
                      itemRefs.current[(index + step + menuViews.length) % menuViews.length]?.focus()
                    } else if (event.key === 'Home' || event.key === 'End') {
                      event.preventDefault()
                      itemRefs.current[event.key === 'Home' ? 0 : menuViews.length - 1]?.focus()
                    } else if (event.key === 'Escape') {
                      event.preventDefault(); setOverflowOpen(false); triggerRef.current?.focus()
                    }
                  }}><span>{view.label}</span></button>)}
                </div>
              </Popover.Content>
            </Popover.Portal>
          </Popover.Root>}
          {phone && <div ref={measureRef} className={styles.tabMeasure} aria-hidden="true">
            {views.map(view => <span key={view.id} data-tab-measure className={`${styles.tab} ui-pill`}>{view.label}</span>)}
            {views.map((_, index) => <span key={index} data-tab-measure-count={index + 1} className={`${styles.tab} ${styles.tabsOverflow} ${styles.tabsOverflowCount} ui-pill`}><span>{t('{count} more').replace('{count}', () => String(index + 1))}</span><TabsOverflowIcon/></span>)}
            <span data-tab-measure-active className={`${styles.tab} ${styles.tabsOverflow} ${styles.tabsOverflowActive} ui-pill`} data-active="true"><span>{views[activeIndex].label}</span><TabsOverflowIcon/></span>
          </div>}
        </nav>
      }
      end={
        <ToolbarButtonsNavigation className={styles.actions}>
          <MyIssuesFilterMenu surface="my-issues" open={filterOpen} onOpenChange={changeFilterOpen} filters={filters} options={filterOptions} issueCountScope={issueCountScope} onAdvanced={onAdvancedFilter} onToggle={(field, option) => { if (onFilterToggle) onFilterToggle(field, option); else onFilterSelect?.(field, option) }} trigger={<ToolbarButton label="Add filter"><FilterIcon/></ToolbarButton>}/>
          <MyIssuesDisplayMenu {...displayMenuProps} phoneExtraActions={<DisplayMenuActionRow label="Insights" checked={insightsOpen} onChange={value => onInsightsOpenChange?.(value)}/>} open={displayOpen} onOpenChange={changeDisplayOpen} options={displayOptions} onChange={options => onDisplayOptionsChange?.(options)}/>
          {!phone && <ToolbarButton className={styles.insightsButton} label={insightsOpen ? 'Close insights' : 'Open insights'} pressed={insightsOpen} aria-expanded={insightsOpen} onClick={() => onInsightsOpenChange?.(!insightsOpen)}><InsightsIcon/></ToolbarButton>}
          {detailsButton}
        </ToolbarButtonsNavigation>
      }
    />
    {filterBar}<div className={styles.content} data-insights-open={insightsOpen}>{children}</div>
  </ContentViewContainer>
}

const ToolbarButton = forwardRef<HTMLButtonElement, ButtonHTMLAttributes<HTMLButtonElement> & { label: string; pressed?: boolean }>(function ToolbarButton({ children, className, label, pressed, ...props }, ref) {
  return <button ref={ref} type="button" className={`${styles.iconButton} ui-pill${className ? ` ${className}` : ''}`} aria-label={label} aria-pressed={pressed} {...props}>{children}</button>
})
