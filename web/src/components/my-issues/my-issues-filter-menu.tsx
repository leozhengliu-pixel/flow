import { isBuiltInStatusOption } from '@/components/filter/status-option'
import { useStableCallback } from '@/hooks/use-latest-ref'
import { useWindowedRows } from '@/hooks/use-windowed-rows'
import { WindowedRows } from '@/components/ui/windowed-rows'
import { useRowInput } from '@/components/initiatives/use-row-input'
import { cloneElement, Fragment, isValidElement, useId, useInsertionEffect, useLayoutEffect, useMemo, useRef, useState, type CSSProperties, type KeyboardEvent as ReactKeyboardEvent, type ReactElement } from 'react'
import * as Dialog from '@radix-ui/react-dialog'
import * as Popover from '@radix-ui/react-popover'
import { Command, defaultFilter } from 'cmdk'
import { Diamond, Link2, Rocket } from 'lucide-react'
import { TreeElbow } from '@/components/property/property-menu'
import { treeGuideLevels } from '@/lib/team-hierarchy'
import { EstimateIcon } from '@/components/issue/estimate-icon'
import { CalendarIcon, LabelIcon, NoAssigneeIcon, NoProjectIcon, PriorityIcon, ProjectIcon, ProjectStatusIcon, StatusIcon, TeamIcon } from '@/components/issue/issue-icons'
import type { MyIssuesAppliedFilter } from './my-issues-filter-types'
import type { MyIssuesFilterKey, MyIssuesFilterOption } from './my-issues-surface'
import { usePropertyCommand } from '@/components/property/use-property-command'
import { matchesSearch, translatedKeywords } from '@/lib/search-match'
import { partialMenuHeight } from '@/lib/menu-height'
import { useI18n } from '@/i18n/i18n'
import { usePhoneLayout } from '@/hooks/use-phone-layout'
import { useDesktopLayout } from '@/hooks/use-desktop-layout'
import { useResetOnChange } from '@/hooks/use-reset-on-change'
import { useWorkspacePreferences } from '@/lib/runtime-preferences'
import { workspaceAIAllowed } from '@/lib/workspace-ai'
import { AgentBadge } from '@/components/agent/agent-badge'
import { DateFilterDialog } from '@/components/issue-explorer/date-filter-dialog'
import { DateAfterGlyph, DateCompletedGlyph } from '@/components/issue-explorer/date-operator-glyphs'
import { dateFilterValueLabel, durationFilterOptions, type DateFilterKind } from '@/components/issue-explorer/issue-date-filter'
import styles from './my-issues-filter-menu.module.css'
import { IssueActionGlyph } from '@/components/issue/issue-action-glyphs'
import { FlowGlyph, type FlowGlyphName } from '@/components/ui/menu-glyphs'
import { SubscriptionIcon } from '@/components/ui/view-action-icons'
import { ViewGlyph } from '@/components/views/view-icon-picker'
import { CheckboxMark } from '@/components/ui/checkbox-mark'
import { CustomerGlyph, CustomerOwnerGlyph, CustomerRevenueGlyph, CustomerSizeGlyph, ImportantCustomerGlyph } from '@/components/customer/customer-filter-glyphs'
import { CustomerStatusIcon, CustomerTierIcon } from '@/components/customer/customer-status-icon'
import { CustomerLogoPile } from '@/components/customer/customer-logo-pile'
import { CUSTOMER_NUMBER_COMPARISONS, parseCustomerNumberInput } from '@/components/issue-explorer/customer-filter'
import { UserAvatar } from '@/components/ui/user-avatar'
import { ReleasePipelineIcon } from '@/components/releases/release-icons'
import { MyIssuesPhoneFilterIcon } from './my-issues-phone-filter-icons'
import { useIssueFilterGroups } from '@/hooks/use-issue-record-groups'
import { useScopedIssueRecords } from '@/hooks/use-scoped-issue-records'
import { explorerFilterOptions, explorerPropertyOptions } from '@/components/issue-explorer/issue-explorer-model'
import type { IssueQueryInput } from '@/lib/api'
import type { BootstrapData } from '@/types/flow'

export type IssueFilterScope = 'issues' | 'project'
export type IssueFilterCountScope = { data: BootstrapData; query: IssueQueryInput }

export interface MyIssuesFilterMenuProps {
  open: boolean
  trigger: ReactElement
  filters?: MyIssuesAppliedFilter[]
  options?: ((filter: MyIssuesFilterKey) => MyIssuesFilterOption[] | undefined) & { available?: (field: MyIssuesFilterKey, requireId?: boolean) => boolean }
  optionsPending?: boolean
  issueCountScope?: IssueFilterCountScope
  onOpenChange: (open: boolean) => void
  onToggle: (filter: MyIssuesFilterKey, option: MyIssuesFilterOption) => void
  availableFields?: MyIssuesFilterKey[]
  /** Team/workspace issues hide project milestone; project issues hide project/initiative fields. */
  scope?: IssueFilterScope
  /** "Advanced filter" adds a separate advanced-filter chip; hidden when the page does not support it. */
  onAdvanced?: () => void
  /** The advanced editor's "+ Filter" menu: offers "( ) Add filter group" (omit at the depth limit). */
  onAddGroup?: () => void
  /** `advanced`: the advanced editor's property menu (no AI filter / Advanced filter, "Filter" search). */
  variant?: 'root' | 'advanced'
  align?: 'start' | 'center' | 'end'
  /** `documents`: the reference app's Documents list menu (Advanced filter, Creator / Owner, Project / Dates; short pickers hide the search). */
  layout?: 'issues' | 'documents'
  surface?: 'my-issues'
}

const ISSUE_FILTER_SCOPE_HIDDEN: Record<IssueFilterScope, MyIssuesFilterKey[]> = {
  issues: ['projectMilestone'],
  project: ['project', 'projectProperties', 'initiative'],
}

const MY_ISSUES_FILTER_GROUPS = [
  [{ id: 'ai', label: 'AI filter' }],
  [{ id: 'advanced', label: 'Advanced filter' }],
  [
    { id: 'team', label: 'Team', submenu: true }, { id: 'status', label: 'Status', submenu: true }, { id: 'assignee', label: 'Assignee', submenu: true },
    { id: 'agent', label: 'Agent', submenu: true }, { id: 'agentSession', label: 'Agent Session', submenu: true },
    { id: 'creator', label: 'Creator', submenu: true }, { id: 'priority', label: 'Priority', submenu: true }, { id: 'estimate', label: 'Estimate', submenu: true },
    { id: 'labels', label: 'Labels', submenu: true }, { id: 'relations', label: 'Relations', submenu: true }, { id: 'suggestedLabel', label: 'Suggested label', submenu: true },
    { id: 'triageIntelligence', label: 'Triage Intelligence', submenu: true }, { id: 'dates', label: 'Dates', submenu: true },
  ],
  [
    { id: 'projectMilestone', label: 'Project milestone', submenu: true },
    { id: 'project', label: 'Project', submenu: true }, { id: 'projectProperties', label: 'Project properties', submenu: true },
    { id: 'initiative', label: 'Initiative', submenu: true }, { id: 'cycle', label: 'Cycle', submenu: true },
    { id: 'addedToCycle', label: 'Added to cycle', submenu: true }, { id: 'releases', label: 'Releases', submenu: true },
    { id: 'customers', label: 'Customers', submenu: true },
  ],
  [
    { id: 'subscribers', label: 'Subscribers', submenu: true }, { id: 'externalSource', label: 'External source', submenu: true }, { id: 'autoClosed', label: 'Auto-closed' },
    { id: 'content', label: 'Content', submenu: true }, { id: 'links', label: 'Links', submenu: true },
    { id: 'template', label: 'Template', submenu: true },
  ],
] as const

/** The reference app's Documents filter menu: no AI filter, people fields, then Project and Dates. */
const DOCUMENT_FILTER_GROUPS = [
  [{ id: 'advanced', label: 'Advanced filter' }],
  [{ id: 'creator', label: 'Creator', submenu: true }, { id: 'owner', label: 'Owner', submenu: true }],
  [{ id: 'project', label: 'Project', submenu: true }, { id: 'dates', label: 'Dates', submenu: true }],
] as const
/** The reference app shows a value picker's search once it lists this many rows (Documents: Creator 3 rows has none, Owner 4 has one). */
const DOCUMENT_SEARCH_MINIMUM = 4

const countGroups: Partial<Record<MyIssuesFilterKey, string>> = {
  status: 'status', priority: 'priority', assignee: 'assignee', creator: 'creator', team: 'team',
  project: 'project', projectMilestone: 'milestone', cycle: 'cycle', estimate: 'estimate', labels: 'labels',
}
const countFromRecords = new Set<MyIssuesFilterKey>([
  'agent', 'agentSession', 'relations', 'triageIntelligence', 'suggestedLabel', 'dates',
  'projectProperties', 'initiative', 'addedToCycle', 'releases', 'subscribers', 'externalSource', 'autoClosed', 'links', 'template',
])

export function MyIssuesFilterMenu({ align = 'center', availableFields, layout = 'issues', filters = [], onAddGroup, onAdvanced, onOpenChange, onToggle, open, options: sourceOptions, optionsPending = false, issueCountScope, scope = 'issues', surface, trigger, variant = 'root' }: MyIssuesFilterMenuProps) {
  const { t } = useI18n()
  const phone = usePhoneLayout()
  const desktop = useDesktopLayout()
  // HIPAA mode or the workspace's AI switch hide the AI filter: it would send the workspace's names to the model.
  const aiAllowed = workspaceAIAllowed(useWorkspacePreferences())
  const phoneRoot = phone && surface === 'my-issues' && variant === 'root'
  const [activeField, setActiveField] = useState<MyIssuesFilterKey>()
  const [query, setQuery] = useState('')
  const issueCountData = issueCountScope?.data
  const pagedIssueCounts = issueCountData?.issueCollectionPaged
  const groupBy = open && activeField ? countGroups[activeField] : undefined
  const groups = useIssueFilterGroups(issueCountData, issueCountScope && groupBy ? { ...issueCountScope.query, groupBy } : undefined)
  // Composite options share the legacy counting rules. Load their scoped summaries only when opened.
  // Relations shows counts only in search results.
  const needsRecords = Boolean(pagedIssueCounts && open && activeField && countFromRecords.has(activeField) && (activeField !== 'relations' || query.trim()))
  const scoped = useScopedIssueRecords(issueCountData, issueCountScope?.query ?? {}, undefined, needsRecords, false, true)
  const scopedOptions = useMemo(() => needsRecords && issueCountData && !scoped.loading && !scoped.error
    ? explorerPropertyOptions(issueCountData, scoped.issues) : undefined,
  [needsRecords, issueCountData, scoped.issues, scoped.loading, scoped.error])
  const options = useMemo(() => {
    if (!sourceOptions || !pagedIssueCounts) return sourceOptions
    const counts = new Map(groups?.map(group => [group.value, group.count]))
    return (field: MyIssuesFilterKey) => {
      if (field === activeField && scopedOptions) return explorerFilterOptions(field, scopedOptions)
      const values = sourceOptions(field)
      const resolved = field === activeField && groups
      const options = values?.map(option => ({ ...option, count: resolved ? (option.aliases ?? [option.id]).reduce((sum, id) => sum + (counts.get(id) ?? 0), 0) : undefined }))
      if (field !== 'estimate' || !resolved) return options
      const existing = new Set(values?.map(option => option.id))
      const added = groups.filter(group => group.value && !existing.has(group.value)).map(group => ({ id: group.value, label: group.value, count: group.count }))
      return [...(options ?? []), ...added]
    }
  }, [activeField, groups, pagedIssueCounts, scopedOptions, sourceOptions])
  const [rootElement, setRootElement] = useState<HTMLDivElement | null>(null)
  const [menuOffset, setMenuOffset] = useState(3.5)
  const menuMaxHeight = useFilterMenuHeight(rootElement, desktop && open, query, menuOffset, variant === 'root' && layout === 'issues' ? setMenuOffset : undefined)
  const [aiPending, setAiPending] = useState(false)
  const aiRequest = useRef<AbortController>(undefined)
  const [textCondition, setTextCondition] = useState<{ field: MyIssuesFilterKey; option: MyIssuesFilterOption }>()
  useResetOnChange([optionsPending], () => {
    if (!optionsPending) return
    setActiveField(undefined)
    setTextCondition(undefined)
    setAiPending(false)
  })
  useLayoutEffect(() => () => aiRequest.current?.abort(), [optionsPending])
  // The advanced editor opens as the menu closes; handing focus back to the trigger would dismiss it.
  const keepFocus = useRef(false)
  const hiddenFields = ISSUE_FILTER_SCOPE_HIDDEN[scope]
  // The advanced editor's menu sits above the editor popover; every submenu stacks one level higher.
  const rootLayer = variant === 'advanced' ? 700 : 600
  const close = (next: boolean) => {
    if (!next) { setActiveField(undefined); setQuery('') }
    onOpenChange(next)
  }
  // Inactive root rows only need availability. Keep their source arrays
  // intact until a submenu or a search result actually displays counts.
  const available = (field: MyIssuesFilterKey, requireId = false) => sourceOptions?.available?.(field, requireId)
    ?? sourceOptions?.(field)?.some(option => !requireId || option.id)
  const visibleGroups = (!open ? [] : layout === 'documents' ? DOCUMENT_FILTER_GROUPS : MY_ISSUES_FILTER_GROUPS).map(group => group.filter(item => {
    const field = item.id as MyIssuesFilterKey
    if (field === 'advanced' && (variant === 'advanced' || !onAdvanced)) return false
    if (field === 'ai' && (variant === 'advanced' || !aiAllowed || optionsPending)) return false
    if (desktop && layout === 'issues' && variant === 'root' && ['triageIntelligence', 'releases'].includes(field)) return false
    // Fields with nothing to pick from (no cycles, no customers, no external sources) are not offered in the compact desktop root.
    if (desktop && layout === 'issues' && variant === 'root' && options && field !== activeField) {
      // "No cycle" / "No external source" are not values to pick: without a real cycle or source the field is not offered.
      const probe = field === 'addedToCycle' ? 'cycle' : field
      if (['cycle', 'externalSource'].includes(probe) && !available(probe, true)) return false
      if (field === 'customers' && !available(field)) return false
    }
    return (!availableFields || availableFields.includes(field)) && !hiddenFields.includes(field)
  })).filter(group => group.length)
  // The reference app's deep search: "Priority › Urgent", "Labels › Bug  1 issue", "Project properties › Project priority › Urgent".
  const deepMatches = useMemo(() => {
    const needle = query.trim()
    if (!needle || !open) return []
    const matches: { field: MyIssuesFilterKey; option: MyIssuesFilterOption; path: string[] }[] = []
    const walk = (field: MyIssuesFilterKey, items: MyIssuesFilterOption[], path: string[], depth: number) => {
      for (const option of items) {
        if (option.children?.length) { if (depth < 2) walk(field, option.children, [...path, option.label], depth + 1); continue }
        if (option.textConditionPrefix || option.numberInput || option.id === 'content-prompt') continue
        if (matchesSearch(needle, [option.label], t)) matches.push({ field, option, path: [...path, option.label] })
      }
    }
    for (const item of visibleGroups.flat()) {
      const field = item.id as MyIssuesFilterKey
      if (field === 'ai' || field === 'advanced') continue
      walk(field, options?.(field) ?? [], [item.label], 0)
      if (matches.length > 40) break
    }
    return matches.slice(0, 40)
  }, [open, options, query, t, visibleGroups])
  const aiAvailable = variant === 'root' && visibleGroups.some(group => group.some(item => item.id === 'ai'))
  const runAIQuery = (text: string) => {
    const normalized = text.trim()
    if (!normalized || aiPending || optionsPending) return
    const controller = new AbortController()
    aiRequest.current = controller
    setAiPending(true)
    void resolveAIFilter(normalized, field => options?.(field), controller.signal).then(async parsed => {
      if (controller.signal.aborted) return
      if (!parsed.length) { onToggle('ai', interpretAIQuery(normalized)); return }
      for (const [index, item] of parsed.entries()) {
        if (index) await new Promise(resolve => setTimeout(resolve, 16))
        if (controller.signal.aborted) return
        onToggle(item.field, item.option)
      }
    }).catch(error => {
      if (!controller.signal.aborted) throw error
    }).finally(() => {
      if (aiRequest.current === controller) aiRequest.current = undefined
      if (!controller.signal.aborted) { setAiPending(false); close(false) }
    })
  }
  const choose = (field: MyIssuesFilterKey, option: MyIssuesFilterOption) => {
    if (option.textConditionPrefix) {
      setTextCondition({ field, option })
      close(false)
      return
    }
    onToggle(field, option)
    close(false)
  }

  // The root menu hangs off the window's right edge (11px in) wherever the toolbar button is; shifting a far-right
  // 'end' placement back inside the collision padding gives exactly that.
  const flushEnd = variant === 'root' && align === 'center'
  const collisionPadding = phone ? 11 : desktop && layout === 'issues' && variant === 'root' ? (menuOffset < 3.5 ? { top: 11, right: 11, bottom: 9.5, left: 11 } : 11) : 14
  return <><Popover.Root open={open} onOpenChange={close}>
    <Popover.Trigger asChild>{isValidElement(trigger) ? cloneElement(trigger, { 'aria-expanded': open, 'data-filter-menu-trigger': variant === 'root' ? '' : undefined } as object) : trigger}</Popover.Trigger>
    <Popover.Portal>
      <Popover.Content ref={setRootElement} aria-label={t(variant === 'advanced' ? 'Filter' : desktop ? 'Menu' : 'Add Filter…')} data-flow-motion="floating" className={`${styles.rootMenu} ${variant === 'advanced' ? styles.advancedMenu : ''}`} data-layout={layout} data-surface={surface} data-variant={variant} data-submenu-open={activeField ? true : undefined} style={{ zIndex: rootLayer, maxHeight: menuMaxHeight, marginTop: menuOffset < 3.5 ? .5 : undefined }} side="bottom" align={flushEnd ? 'end' : align} alignOffset={flushEnd ? -4000 : align === 'center' ? -15 : 0} sideOffset={desktop ? menuOffset : 3} collisionPadding={collisionPadding} onOpenAutoFocus={event => event.preventDefault()} onCloseAutoFocus={event => { if (keepFocus.current) { keepFocus.current = false; event.preventDefault() } }} onEscapeKeyDown={() => close(false)} onKeyDownCapture={event=>{if(event.key==='Escape'&&!activeField){event.preventDefault();close(false)}}}>
        <Command label={t(variant === 'advanced' ? 'Filter' : 'Add Filter…')} className={styles.rootCommand} defaultValue={variant === 'root' ? '__none__' : undefined} loop filter={(value, search, keywords) => value.startsWith('__ai__') ? 0.0001 : defaultFilter(value, search, keywords)}>
          <div className={styles.rootSearch}>
            <Command.Input aria-label={t(variant === 'advanced' ? 'Filter' : 'Add Filter…')} placeholder={t(variant === 'advanced' ? 'Filter' : 'Add Filter…')} autoFocus value={query} onValueChange={setQuery}/>
            {variant === 'root' && <kbd aria-hidden="true">F</kbd>}
          </div>
          <Command.List className={styles.rootList}>
            <Command.Empty className={styles.empty}>{t('No filters found')}</Command.Empty>
            {onAddGroup && <><Command.Group className={styles.rootGroup}><Command.Item className={styles.rootItem} data-add-group="" value="Add filter group" keywords={translatedKeywords(['Add filter group'], t)} onMouseMove={() => setActiveField(undefined)} onSelect={() => { onAddGroup(); close(false) }}><span className={styles.rootIcon} aria-hidden="true"><FlowGlyph name="filterGroup"/></span><span>{t('Add filter group')}</span></Command.Item></Command.Group><Command.Separator className={styles.rootSeparator}/></>}
            {visibleGroups.map((visibleItems, groupIndex) => {
              return <Fragment key={groupIndex}>{groupIndex > 0 && (phoneRoot ? <div className={styles.phoneSeparatorSlot}><Command.Separator className={styles.rootSeparator}/></div> : <Command.Separator className={styles.rootSeparator}/>)}<Command.Group className={styles.rootGroup}>
              {visibleItems.map(item => {
                const field = item.id as MyIssuesFilterKey
                const fieldOptions = field === activeField ? options?.(field) ?? [] : undefined
                const hasValues = field === 'advanced' ? Boolean(onAdvanced) : field === activeField || available(field)
                const hasSubmenu = 'submenu' in item && item.submenu
                const directApply = field === 'autoClosed' || field === 'advanced'
                return <Popover.Root key={field} open={activeField === field} onOpenChange={next => setActiveField(next ? field : undefined)}>
                  <div className={phoneRoot ? styles.phoneRowSlot : undefined} style={phoneRoot ? undefined : { display: 'contents' }}>
                  <Popover.Anchor asChild>
                    <Command.Item
                      className={styles.rootItem}
                      value={item.label}
                      keywords={translatedKeywords([item.label], t)}
                      aria-disabled={!hasValues}
                      data-unavailable={!hasValues ? '' : undefined}
                      disabled={!hasValues}
                      onFocus={() => { if (hasValues && !directApply) setActiveField(field) }}
                      onMouseMove={() => setActiveField(hasValues && !directApply ? field : undefined)}
                      onSelect={() => {
                        if (field === 'advanced') {
                          keepFocus.current = true
                          close(false)
                          onAdvanced?.()
                        } else if (directApply) {
                          const first = options?.(field)?.[0]
                          if (first) { onToggle(field, first); close(false) }
                        } else if (hasValues) setActiveField(field)
                      }}
                    >
                      <span className={styles.rootIcon} aria-hidden="true">{phoneRoot ? <MyIssuesPhoneFilterIcon field={field} fallback={<FilterFieldIcon field={field}/>}/> : <FilterFieldIcon field={field}/>}</span><span>{t(item.label)}</span>{hasSubmenu && <span className={styles.rootChevron} aria-hidden="true">▶</span>}
                    </Command.Item>
                  </Popover.Anchor>
                  </div>
                  {hasValues && !directApply && <Popover.Portal><ValueMenu field={field} filters={filters} label={item.label} minSearchOptions={layout === 'documents' ? DOCUMENT_SEARCH_MINIMUM : undefined} options={fieldOptions} optionsFor={field => options?.(field)} layer={rootLayer + 1} onClose={() => setActiveField(undefined)} onToggle={choose} onToggleAny={onToggle}/></Popover.Portal>}
                </Popover.Root>
              })}
            </Command.Group></Fragment>})}
            {deepMatches.length > 0 && <><Command.Separator className={styles.rootSeparator}/><Command.Group className={styles.rootGroup}>
              {deepMatches.map(match => <Command.Item key={`${match.field}:${match.path.join('/')}:${match.option.id}`} className={`${styles.rootItem} ${styles.deepItem}`} value={`${match.path.join(' › ')} ${match.field}:${match.option.id}`} keywords={translatedKeywords(match.path, t)} onSelect={() => choose(match.field, match.option)}>
                <span className={styles.rootIcon}><OptionMark field={match.field} option={match.option}/></span>
                <span className={styles.deepPath} data-i18n-ignore>{match.path.slice(0, -1).map(part => `${t(part)} › `).join('')}<b>{isSystemOption(match.field, match.option) ? t(match.option.label) : match.option.label}</b></span>
                {(optionCount(match.option) ?? 0) > 0 && <span className={styles.count}>{optionCount(match.option)} {t(optionCount(match.option) === 1 ? 'issue' : 'issues')}</span>}
              </Command.Item>)}
            </Command.Group></>}
            {aiAvailable && query.trim() && <Command.Group className={styles.rootGroup} forceMount>
              <Command.Item forceMount className={styles.rootItem} value={`__ai__ ${query}`} disabled={aiPending} onSelect={() => runAIQuery(query)}>
                <span className={styles.rootIcon} aria-hidden="true"><FlowGlyph name="aiFilter"/></span><span data-i18n-ignore>{t('AI filter')} “{query.trim()}”</span>
              </Command.Item>
            </Command.Group>}
          </Command.List>
        </Command>
      </Popover.Content>
    </Popover.Portal>
  </Popover.Root><TextConditionDialog condition={textCondition} onClose={() => setTextCondition(undefined)} onApply={(field, option) => { onToggle(field, option); setTextCondition(undefined) }}/></>
}

import { PersonHover } from '@/components/property/person-info'
import { resolveAIFilter } from './natural-language-filter'
import { isPeopleProperty } from '@/lib/people'
import { agentSessionStateOption } from '@/lib/agent-members'

function useFilterMenuHeight(element: HTMLDivElement | null, enabled: boolean, query: string, offset: number, onOffset?: (offset: number) => void) {
  const [height, setHeight] = useState<number>()
  useLayoutEffect(() => {
    if (!element || !enabled) return
    const list = element.querySelector<HTMLElement>('[cmdk-list]')
    const search = element.querySelector<HTMLElement>('[cmdk-input]')?.parentElement
    if (!list || !search) return
    const measure = () => {
      const surface = getComputedStyle(element), listStyle = getComputedStyle(list)
      const available = Math.min(innerHeight - 20, parseFloat(surface.getPropertyValue('--radix-popover-content-available-height')))
      if (!Number.isFinite(available)) return
      const border = parseFloat(surface.borderTopWidth)
      const leading = parseFloat(getComputedStyle(search).height) + parseFloat(listStyle.paddingTop) + border * 2
      const rows = [...list.querySelectorAll<HTMLElement>('[cmdk-item],[cmdk-separator]')]
        .filter(row => row.getClientRects().length)
        .map(row => parseFloat(getComputedStyle(row).height))
      const trailing = parseFloat(listStyle.paddingBottom)
      // A menu that fits the window once it sits flush under its trigger is shown whole instead of ending at a partial row.
      const natural = rows.reduce((sum, row) => sum + row, leading) + trailing
      const triggerElement = document.querySelector<HTMLElement>('[data-filter-menu-trigger][aria-expanded="true"]')
      const anchorBottom = triggerElement ? triggerElement.getBoundingClientRect().bottom : element.getBoundingClientRect().top - offset
      // Only a pure function of the trigger and the content, so the decision cannot flip-flop with the offset it sets.
      const snug = Boolean(onOffset) && natural + anchorBottom <= innerHeight - 9.5 + .01 && natural + anchorBottom + 3.5 > innerHeight - 11
      // Radix rounds the placement to whole pixels, so the half pixel under the trigger is the content's own margin.
      onOffset?.(snug ? 0 : 3.5)
      setHeight(snug ? undefined : partialMenuHeight(rows, leading, trailing, available))
    }
    const observer = new ResizeObserver(measure)
    observer.observe(element)
    observer.observe(list)
    const placement = new MutationObserver(measure)
    if (element.parentElement) placement.observe(element.parentElement, { attributes: true, attributeFilter: ['style'] })
    placement.observe(list, { childList: true, subtree: true, attributes: true, attributeFilter: ['hidden', 'style'] })
    measure()
    return () => { observer.disconnect(); placement.disconnect() }
  }, [element, enabled, query, offset, onOffset])
  return enabled ? height : undefined
}

// The search and keyboard cursor always refer to the full filtered list, including offscreen rows.
function useValueList(field: MyIssuesFilterKey, total: number, command: { navigation: number; activeId?: string; filteredOptions: MyIssuesFilterOption[]; query: string }) {
  const id = useId()
  const ref = useRef<HTMLDivElement>(null)
  const desktop = useDesktopLayout()
  const { t } = useI18n()
  const { windowed, focus } = useWindowedRows(command.filteredOptions.length >= 80)
  const options = useRowInput(total >= 80 || windowed ? command.filteredOptions : undefined)
  const height = usePhoneLayout() ? 46 : 32
  const index = command.filteredOptions.findIndex(option => option.id === command.activeId)
  useLayoutEffect(() => {
    if (ref.current) ref.current.scrollTop = 0
  }, [command.query])
  const reveal = useStableCallback(() => {
    const list = ref.current
    if (!list || index < 0) return
    // The target can still be outside the mounted range when a key moves the cursor.
    const top = 6 + index * height
    if (top < list.scrollTop) list.scrollTop = index === 0 ? 0 : top
    else if (list.clientHeight && top + height > list.scrollTop + list.clientHeight) list.scrollTop = top + height - list.clientHeight
  })
  useLayoutEffect(reveal, [reveal, command.navigation, command.query])
  // Size once from all matches. A newly mounted row must never move the submenu under the pointer.
  useLayoutEffect(() => {
    const menu = ref.current?.parentElement
    if (!desktop || !menu || !options || options.length < 80) return
    return fitValueMenu(menu, options, field, t)
  }, [desktop, field, options, t])
  return {
    windowed,
    list: { ...focus, ref, id },
    search: { 'aria-controls': id, 'aria-activedescendant': index >= 0 ? id + '-' + index : undefined },
  }
}

function fitValueMenu(menu: HTMLElement, options: MyIssuesFilterOption[], field: MyIssuesFilterKey, t: ReturnType<typeof useI18n>['t']) {
  const text = document.createElement('canvas').getContext('2d')
  const count = document.createElement('canvas').getContext('2d')
  if (!text || !count) return
  const fit = () => {
    const font = getComputedStyle(menu).fontFamily
    text.font = '450 13px ' + font
    count.font = '450 12px ' + font
    const border = menu.offsetWidth - menu.clientWidth
    let widest = 0
    for (const item of options) {
      const kind = valueRowKind(field, item)
      const name = isSystemOption(field, item) ? t(item.label) : item.label
      // Both paddings, then the checkbox and icon slots with their gaps.
      const nameWidth = text.measureText(name).width
      const labelWidth = item.kind === 'status' && name !== item.label ? Math.max(nameWidth, text.measureText(item.label).width) : nameWidth
      let width = 32 + (kind === 'check' ? 22 : 0) + (kind === 'plain' || item.kind === 'customerTier' ? 0 : 24) + labelWidth
      if (item.groupLabel && (field === 'labels' || item.kind === 'labels')) width += 21 + text.measureText(item.groupLabel).width
      if (item.kind === 'team') width += 2 + (item.indent ?? 0) * 24
      if (item.agent) {
        text.font = '500 11px ' + font
        width += 20 + border + text.measureText('Agent').width
        text.font = '450 13px ' + font
      }
      if (item.children || item.numberInput) width += 24
      if ((item.count ?? 0) > 0 && (kind === 'check' || item.kind === 'dueDate')) width += 8 + count.measureText(item.count + ' ' + t(item.count === 1 ? 'issue' : 'issues')).width
      widest = Math.max(widest, width)
    }
    menu.style.width = Math.ceil(widest + border) + 'px'
  }
  fit()
  let current = true
  if (document.fonts?.status === 'loading') void document.fonts.ready.then(() => { if (current) fit() })
  return () => { current = false; menu.style.width = '' }
}

function ValueMenu({ field, filters, label, layer, minSearchOptions, onClose, onToggle, onToggleAny, optionsFor, options = optionsFor(field) ?? [] }: { field: MyIssuesFilterKey; filters: MyIssuesAppliedFilter[]; label: string; layer: number; minSearchOptions?: number; onClose: () => void; onToggle: MyIssuesFilterMenuProps['onToggle']; onToggleAny: MyIssuesFilterMenuProps['onToggle']; options?: MyIssuesFilterOption[]; optionsFor: (field: MyIssuesFilterKey) => MyIssuesFilterOption[] | undefined }) {
  const { t } = useI18n()
  const selectedIds = useMemo(() => {
    const stored = filters.filter(filter => filter.field === field).flatMap(filter => filter.values?.map(value => value.value) ?? [filter.value])
    // A stored alias (another status of a merged status group) shows its option as selected.
    const aliased = options.filter(option => option.aliases?.some(alias => stored.includes(alias))).map(option => option.id)
    return aliased.length ? [...new Set([...stored, ...aliased])] : stored
  }, [field, filters, options])
  const { inputRef: commandInputRef, ...command } = usePropertyCommand({ personOptions: isPeopleProperty(field), autoFocus: false, closeOnSelect: false, highlightOnOpen: false, onOpenChange: open => { if (!open) onClose() }, onSelect: option => onToggle(field, option), open: true, options, selectedIds })
  const values = useValueList(field, options.length, command)
  const [aiPending, setAiPending] = useState(false)
  // Hosts build the next filter list from their current props, so apply AI results one render at a time.
  const toggleAnyRef = useRef(onToggleAny)
  useInsertionEffect(() => { toggleAnyRef.current = onToggleAny })
  const runAIFilter = (query: string) => {
    setAiPending(true)
    void resolveAIFilter(query, optionsFor).then(async parsed => {
      if (parsed.length) {
        for (const [index, item] of parsed.entries()) {
          if (index) await new Promise(resolve => setTimeout(resolve, 16))
          toggleAnyRef.current(item.field, item.option)
        }
        onClose()
      }
      else onToggle(field, interpretAIQuery(query))
    }).finally(() => setAiPending(false))
  }

  const hideSearch = isCategoryList(field, options) || (minSearchOptions !== undefined && options.length < minSearchOptions)
  return <Popover.Content data-flow-motion="floating" className={styles.valueMenu} data-field={field} data-level={1} style={{ zIndex: layer }} side="left" align="start" alignOffset={submenuAlignOffset(hideSearch)} sideOffset={SUBMENU_SIDE_OFFSET} collisionPadding={11} onOpenAutoFocus={event => event.preventDefault()} onEscapeKeyDown={event => { event.preventDefault(); onClose() }}
    onKeyDown={event => {
      // A nested popover can handle Escape while its trigger still has focus.
      if (event.key !== 'Escape' || !event.defaultPrevented) command.onKeyDown(event)
    }}>
      <div className={styles.valueSearch} data-hidden={hideSearch || undefined}>
        <input ref={commandInputRef} {...values.search} role="searchbox" aria-label={`${t('Filter')} ${t(label)}`} placeholder={field==='content'?t('Filter by content…'):field==='ai'?t('AI filter'):t('Filter…')} value={command.query} onChange={event => command.onQueryChange(event.target.value)} onKeyDown={event=>{if(event.key!=='Enter'||!command.query.trim())return;if(field==='content'){event.preventDefault();event.stopPropagation();onToggle(field,{id:`query:${command.query.trim()}`,label:command.query.trim()})}else if(field==='ai'){event.preventDefault();event.stopPropagation();if(!aiPending)runAIFilter(command.query)}}}/>
      </div>
      <div {...values.list} className={styles.valueList} role="listbox" aria-label={label} aria-multiselectable="true">
        {aiPending ? <div className={styles.empty} role="status">{t('Building filters…')}</div> : !command.filteredOptions.length && <div className={styles.empty}>{t('No results')}</div>}
        <FilterValueItems windowed={values.windowed} listId={values.list.id} field={field} layer={layer + 1} options={command.filteredOptions} activeId={command.activeId} isSelected={command.isSelected} onActive={command.setActiveId} onChoose={next=>next.id==='content-prompt'?commandInputRef.current?.focus():command.choose(next)}/>
      </div>
    </Popover.Content>
}

/** Submenus overlap their parent's edge by 2px and line their first row up with the hovered row. */
const SUBMENU_SIDE_OFFSET = -1
/** Border + 6px list padding, plus the 36.5px search band when it is shown. */
function submenuAlignOffset(hideSearch: boolean) { return hideSearch ? -6.5 : -43 }

type ValueRowKind = 'check' | 'icon' | 'plain'
/** The reference app's three value-row layouts: selectable values (checkbox column + icon), categories and one-click entries (icon first), presets (text only). */
function valueRowKind(field: MyIssuesFilterKey, option: MyIssuesFilterOption): ValueRowKind {
  if (option.textConditionPrefix || option.kind === 'dueDate' || option.kind === 'dateCustom' || option.kind === 'textCondition') return 'plain'
  // A category stays a category while empty (Customer tier with no tiers yet): it opens "No results".
  if (option.children || option.numberInput) return categoryGlyph(field, option) === undefined && !option.kind ? 'plain' : 'icon'
  if (field === 'relations' || (field === 'triageIntelligence' && (option.id === 'related' || option.id === 'duplicate')) || (field === 'releases' && option.id === 'no-releases')) return 'icon'
  return 'check'
}
/** Category menus (Dates, Relations, Project properties, Triage Intelligence) show no search band. */
function isCategoryList(field: MyIssuesFilterKey, options: MyIssuesFilterOption[]) {
  return options.length > 0 && options.every(option => valueRowKind(field, option) === 'icon')
}
/** Labels Flow defines (presets, "No …", categories) are translated; names users typed are not. */
function isSystemOption(field: MyIssuesFilterKey, option: MyIssuesFilterOption) {
  return isBuiltInStatusOption(option) || !option.id || option.id === '*' || option.id.endsWith(':*') || option.id.endsWith(':') || Boolean(option.children?.length) || Boolean(option.numberInput) || option.kind === 'priority' || option.kind === 'projectPriority' || option.currentUser || option.kind === 'currentUser' || field === 'relations' || field === 'dates' || field === 'agentSession' || valueRowKind(field, option) !== 'check'
}

function FilterValueItems({ windowed, listId, activeId, field, isSelected = () => false, layer, onActive = () => {}, onChoose, options }: { windowed: boolean; listId?: string; activeId?: string; field: MyIssuesFilterKey; isSelected?: (id: string) => boolean; layer: number; onActive?: (id: string) => void; onChoose: (option: MyIssuesFilterOption) => void; options: MyIssuesFilterOption[] }) {
  // A submenu opened by hover can own a draft before the parent has focus.
  const [submenu, setSubmenu] = useState<{ id: string; windowed: boolean }>()
  const openId = submenu?.id
  if (submenu && !options.some(option => option.id === openId)) setSubmenu(undefined)
  // Hovering any other row closes an open nested submenu (the reference app opens exactly one per level).
  const guides = treeGuideLevels(options.map(option => option.indent ?? 0))
  const phone = usePhoneLayout()
  const row = (option: MyIssuesFilterOption, index: number) => <div className={styles.valueRowSlot} key={'v' + option.id}>
    <FilterValueItem field={field} layer={layer} option={option} treeThrough={guides[index]} active={activeId === option.id}
      position={listId ? { id: listId + '-' + index, 'aria-setsize': options.length, 'aria-posinset': index + 1 } : undefined}
      isSelected={isSelected} nestedOpen={openId === option.id} onChoose={onChoose}
      onActive={() => { onActive(option.id); if (!option.children?.length) setSubmenu(undefined) }}
      onNestedOpen={next => setSubmenu(current => next
        ? current?.id === option.id ? current : { id: option.id, windowed: current?.windowed ?? windowed }
        : current?.id === option.id ? undefined : current)}/>
  </div>
  if (!(submenu?.windowed ?? windowed)) return <>{options.map(row)}</>
  const target = openId ?? activeId
  return <WindowedRows items={options} minimum={0} itemKey={option => 'v' + option.id} height={phone ? 46 : 32}
    scrollParent="[role=listbox]" target={target === undefined ? undefined : 'v' + target} fillViewport>{row}</WindowedRows>
}

function FilterValueItem({ position, field, layer, option, treeThrough, active, isSelected, nestedOpen, onActive, onNestedOpen, onChoose }: { position?: { id: string; 'aria-setsize': number; 'aria-posinset': number }; field: MyIssuesFilterKey; layer: number; option: MyIssuesFilterOption; treeThrough?: number[]; active:boolean; isSelected:(id:string)=>boolean; nestedOpen:boolean; onActive:()=>void; onNestedOpen:(open:boolean)=>void; onChoose:(option:MyIssuesFilterOption)=>void }) {
  const {t}=useI18n()
  const desktop = useDesktopLayout()
  const selected = isSelected(option.id)
  const kind = valueRowKind(field, option)
  const label = isSystemOption(field, option) ? t(option.label) : option.label
  // The reference app's customer tier values carry no image.
  const mark = kind === 'plain' || option.kind === 'customerTier' ? null : <span className={styles.optionSlot} aria-hidden="true"><OptionMark field={field} option={option}/></span>
  // The reference app shows counts on selectable values and on the Dates presets (not on categories or one-click relation rows).
  const count = (optionCount(option)??0)>0 && (kind === 'check' || option.kind === 'dueDate') ? <span className={styles.valueMetaLine}>{desktop ? <span className={styles.countLine}><span className={styles.count}>{optionCount(option)} {t(optionCount(option)===1?'issue':'issues')}</span></span> : <span className={styles.count}>{optionCount(option)} {t(optionCount(option)===1?'issue':'issues')}</span>}</span> : null
  if (option.numberInput || (option.children && (nestedOpen || option.children.length || field === 'customers'))) {
    return <Popover.Root open={nestedOpen} onOpenChange={onNestedOpen}>
      <Popover.Trigger asChild>
        <button type="button" role="option" {...position} aria-selected={active} aria-expanded={nestedOpen} aria-haspopup="listbox" className={styles.valueItem} data-row-kind={kind}
          onPointerMove={event => {
            // A tap also sends a compatibility mousemove. Let the trigger handle the tap once.
            if (event.pointerType !== 'mouse') return
            onActive()
            onNestedOpen(true)
          }}>
          {mark}<span className={styles.valueLabel} data-i18n-ignore>{label}</span><span className={styles.submenuMarker} aria-hidden="true">▶</span>
        </button>
      </Popover.Trigger>
      <Popover.Portal>
        {option.numberInput
          ? <NumberValueMenu field={field} layer={layer} option={option} onChoose={onChoose} onClose={() => onNestedOpen(false)}/>
          : <NestedValueMenu isSelected={isSelected} category={option} field={field} label={option.label} layer={layer} options={option.children ?? []} onChoose={onChoose} onClose={() => onNestedOpen(false)}/>}
      </Popover.Portal>
    </Popover.Root>
  }
  if(kind!=='check')return <button type="button" role="option" {...position} aria-selected={active} className={styles.valueItem} data-row-kind={kind} onMouseMove={onActive} onClick={()=>onChoose(option)}>{mark}<span className={styles.valueLabel} data-i18n-ignore>{label}</span>{count}</button>
  return <PersonHover userId={isPeopleProperty(option.kind ?? field) ? option.id : undefined}><button type="button" role="option" {...position} aria-selected={active} aria-checked={selected} className={styles.valueItem} data-row-kind={kind} data-label-value={field==='labels'||undefined} data-team={option.kind==='team'||undefined} data-indent={option.indent||undefined} style={option.indent?{'--option-indent':option.indent} as CSSProperties:undefined} onMouseMove={onActive} onClick={()=>onChoose(option)}>{option.indent?<TreeElbow through={treeThrough}/>:null}<span className={styles.checkbox} role="checkbox" aria-checked={selected}>{selected&&<CheckboxMark/>}</span>{mark}{option.groupLabel&&(field==='labels'||option.kind==='labels')?<><span className={styles.valueGroup} data-i18n-ignore>{option.groupLabel}</span><svg className={styles.valueGroupChevron} aria-hidden="true" width="5" height="9" viewBox="0 0 5 9"><path d="M1 1.25 3.75 4.5 1 7.75" fill="none" stroke="currentColor" strokeLinecap="round" strokeLinejoin="round" strokeWidth="1.25"/></svg><span className={`${styles.valueLabel} ${styles.valueGroupLabel}`} data-i18n-ignore>{label}</span></>:<span className={styles.valueLabel} data-status-name={desktop && option.kind === 'status' && label !== option.label ? option.label : undefined} data-i18n-ignore>{label}</span>}{option.agent&&<AgentBadge/>}{count}</button></PersonHover>
}

function NestedValueMenu({ isSelected, category, field, label, layer, onChoose, onClose, options }: { isSelected: (id: string) => boolean; category?: MyIssuesFilterOption; field: MyIssuesFilterKey; label: string; layer: number; onChoose: (option: MyIssuesFilterOption) => void; onClose: () => void; options: MyIssuesFilterOption[] }) {
  const { t } = useI18n()
  // The reference app's Time in current status also offers what the search reads as a duration ("2 days", "3w").
  const [typed, setTyped] = useState('')
  const typedOptions = useMemo(() => category?.durationSearch ? durationFilterOptions(category.durationSearch, typed, category.label).filter(option => !options.some(existing => existing.id === option.id)) : [], [category, options, typed])
  const { inputRef: commandInputRef, ...command } = usePropertyCommand({ personOptions: isPeopleProperty(field), autoFocus: false, closeOnSelect: false, highlightOnOpen: field !== 'dates', onOpenChange: open => { if (!open) onClose() }, onSelect: onChoose, open: true, options: typedOptions.length ? [...options, ...typedOptions] : options })
  const values = useValueList(field, options.length, command)
  // The reference app's Dates presets open with no row highlighted (arrow keys still move from the top).
  // Like the reference, a short team list (under four teams) has no search.
  const desktopLayout = useDesktopLayout()
  const hideSearch = isCategoryList(field, options) || (desktopLayout && field === 'team' && options.length < 4)
  return <Popover.Content data-flow-motion="floating" className={`${styles.valueMenu} ${styles.nestedValueMenu}`} data-level={2} style={{ zIndex: layer }} side="left" align="start" alignOffset={submenuAlignOffset(hideSearch)} sideOffset={SUBMENU_SIDE_OFFSET} collisionPadding={11} onOpenAutoFocus={event=>event.preventDefault()} onCloseAutoFocus={event=>event.preventDefault()} onEscapeKeyDown={event=>{event.preventDefault();onClose()}} onKeyDown={event=>{event.stopPropagation();command.onKeyDown(event)}}>
    <div className={styles.valueSearch} data-hidden={hideSearch || undefined}><input ref={commandInputRef} {...values.search} role="searchbox" aria-label={`${t('Filter')} ${t(label)}`} placeholder={t(category?.searchPlaceholder ?? 'Filter…')} value={command.query} onChange={event=>{command.onQueryChange(event.target.value);setTyped(event.target.value)}}/></div>
    <div {...values.list} className={styles.valueList} role="listbox" aria-label={t(label)}><FilterValueItems windowed={values.windowed} listId={values.list.id} field={field} layer={layer + 1} options={command.filteredOptions} activeId={command.activeId} isSelected={isSelected} onActive={command.setActiveId} onChoose={command.choose}/>{!command.filteredOptions.length&&<div className={styles.empty}>{t('No results')}</div>}</div>
  </Popover.Content>
}

/**
 * The reference app's number block sub-menu: an always-shown "Enter customer count…" input; a typed number offers
 * "greater than or equals N", "less than or equals N", "equals N" and "not equals N".
 */
function NumberValueMenu({ field, layer, onChoose, onClose, option }: { field: MyIssuesFilterKey; layer: number; onChoose: (option: MyIssuesFilterOption) => void; onClose: () => void; option: MyIssuesFilterOption }) {
  const { t } = useI18n()
  const [query, setQuery] = useState('')
  const [activeIndex, setActiveIndex] = useState(0)
  const input = option.numberInput!
  const typed = parseCustomerNumberInput(query)
  const display = (amount: number) => input.revenue ? formatCurrency(amount, input.revenue.currency) : new Intl.NumberFormat().format(amount)
  const rows = typed === undefined ? [] : CUSTOMER_NUMBER_COMPARISONS.map(comparison => ({ comparison, value: input.revenue?.monthly ? typed * 12 : typed }))
  const choose = (index: number) => {
    const row = rows[index]
    if (!row || typed === undefined) return
    onChoose({ id: `${input.prefix}${row.value}`, label: display(typed), kind: option.kind, filterLabel: option.label, comparison: row.comparison.value })
  }
  const onKeyDown = (event: ReactKeyboardEvent) => {
    if (event.key === 'ArrowDown' || event.key === 'ArrowUp') { event.preventDefault(); if (rows.length) setActiveIndex(index => (index + (event.key === 'ArrowDown' ? 1 : rows.length - 1)) % rows.length) }
    else if (event.key === 'Enter') { event.preventDefault(); event.stopPropagation(); choose(activeIndex) }
  }
  return <Popover.Content data-flow-motion="floating" className={`${styles.valueMenu} ${styles.nestedValueMenu}`} data-level={2} data-number-input="" style={{ zIndex: layer }} side="left" align="start" alignOffset={NUMBER_INPUT_ALIGN_OFFSET} sideOffset={SUBMENU_SIDE_OFFSET} collisionPadding={11} onOpenAutoFocus={event => event.preventDefault()} onCloseAutoFocus={event => event.preventDefault()} onEscapeKeyDown={event => { event.preventDefault(); onClose() }} onKeyDown={onKeyDown}>
    <div className={styles.valueSearch}><input role="searchbox" inputMode="decimal" aria-label={t(input.placeholder)} placeholder={t(input.placeholder)} value={query} onChange={event => { setQuery(event.target.value); setActiveIndex(0) }}/></div>
    {rows.length > 0 && <div className={styles.valueList} role="listbox" aria-label={t(option.label)}>
      {rows.map((row, index) => <button key={row.comparison.value} type="button" role="option" aria-selected={index === activeIndex} className={styles.valueItem} data-row-kind="icon" onMouseMove={() => setActiveIndex(index)} onClick={() => choose(index)}>
        <span className={styles.optionSlot} aria-hidden="true"><OptionMark field={field} option={option}/></span>
        <span className={styles.valueLabel}><span className={styles.numberComparison}>{t(row.comparison.label)} </span><span data-i18n-ignore>{display(typed!)}</span></span>
      </button>)}
    </div>}
  </Popover.Content>
}
/** The reference app lines the number input itself up with the hovered row. */
const NUMBER_INPUT_ALIGN_OFFSET = -1.5
function formatCurrency(amount: number, currency: string) {
  try { return new Intl.NumberFormat(undefined, { style: 'currency', currency, maximumFractionDigits: 0 }).format(amount) } catch { return String(amount) }
}

function TextConditionDialog({ condition, onApply, onClose }: { condition?: { field: MyIssuesFilterKey; option: MyIssuesFilterOption }; onApply: (field: MyIssuesFilterKey, option: MyIssuesFilterOption) => void; onClose: () => void }) {
  // Dates ▸ "Custom date or timeframe…": the reference app's day / month / quarter / half-year / year dialog.
  if (condition?.option.textConditionInput === 'date' && condition.option.textConditionPrefix) return <CustomDateConditionDialog condition={condition} onApply={onApply} onClose={onClose}/>
  return <TextConditionInputDialog condition={condition} onApply={onApply} onClose={onClose}/>
}

function CustomDateConditionDialog({ condition, onApply, onClose }: { condition: { field: MyIssuesFilterKey; option: MyIssuesFilterOption }; onApply: (field: MyIssuesFilterKey, option: MyIssuesFilterOption) => void; onClose: () => void }) {
  const prefix = condition.option.textConditionPrefix!
  return <DateFilterDialog open fieldLabel={condition.option.filterLabel ?? condition.option.label} kind={prefix.slice(0, -1) as DateFilterKind} onClose={onClose} onApply={(value, operator) => {
    const id = `${prefix}${value}`
    onApply(condition.field, { ...condition.option, id, label: dateFilterValueLabel(id) ?? value, textConditionPrefix: undefined, textConditionInput: undefined, dateOperator: operator })
  }}/>
}

function TextConditionInputDialog({ condition, onApply, onClose }: { condition?: { field: MyIssuesFilterKey; option: MyIssuesFilterOption }; onApply: (field: MyIssuesFilterKey, option: MyIssuesFilterOption) => void; onClose: () => void }) {
  const { t } = useI18n()
  const [value, setValue] = useState('')
  const open = Boolean(condition)
  const close = () => { setValue(''); onClose() }
  const apply = () => {
    const normalized = value.trim()
    if (!condition || !normalized || !condition.option.textConditionPrefix) return
    onApply(condition.field, { ...condition.option, id: `${condition.option.textConditionPrefix}${normalized}`, label: normalized, textConditionPrefix: undefined })
    setValue('')
  }
  return <Dialog.Root open={open} onOpenChange={next => { if (!next) close() }}><Dialog.Portal>
    <Dialog.Overlay data-flow-motion="backdrop" className={styles.conditionOverlay}/>
    <Dialog.Content data-flow-motion="dialog" className={styles.conditionDialog} aria-describedby={undefined} onOpenAutoFocus={event => { event.preventDefault(); requestAnimationFrame(() => document.querySelector<HTMLInputElement>(`.${styles.conditionInput}`)?.focus()) }}>
      <form onSubmit={event => { event.preventDefault(); apply() }}>
        <div className={styles.conditionBody}><Dialog.Title>{t(condition?.option.label ?? '')}</Dialog.Title><input className={styles.conditionInput} aria-label={t(condition?.option.label ?? '')} type={condition?.option.textConditionInput ?? 'text'} value={value} onChange={event => setValue(event.target.value)}/></div>
        <footer><button type="button" onClick={close}>{t('Cancel')}</button><button type="submit" className={styles.conditionApply}>{t('Apply')}</button></footer>
      </form>
    </Dialog.Content>
  </Dialog.Portal></Dialog.Root>
}

export function OptionMark({ field, option }: { field: MyIssuesFilterKey; option: MyIssuesFilterOption }) {
  const kind=option.kind??field
  const glyph=categoryGlyph(field,option)
  if(glyph)return glyph
  if(field==='agent'&&!option.id)return <FlowGlyph name="noAgent"/>
  if(field==='agent'&&option.id==='*')return <FlowGlyph name="agent"/>
  // The reference app's session state glyphs: Active in yellow, the rest in the menu's secondary text colour.
  if(field==='agentSession'){const state=agentSessionStateOption(option.id);if(state)return <FlowGlyph name={state.glyph} style={state.id==='state:active'?{color:'var(--agent-session-active)'}:undefined}/>}
  if(field==='agent'&&!option.kind)return <OptionAvatar option={option}/>
  if(kind==='status'&&option.stateType)return <StatusIcon state={{id:option.id,name:option.label,type:option.stateType,color:option.color??'var(--theme-text-secondary)'}} size={14}/>
  if(kind==='priority'){const priority=(option.priority??Number(option.id))||0;return <PriorityIcon priority={priority} size={14} style={{color:priorityColor(priority)}}/>}
  if(kind==='currentUser')return <ProjectPropertyCategoryIcon kind="lead"/>
  if(kind==='assignee'||kind==='creator'||kind==='owner'||kind==='subscribers')return option.id?<OptionAvatar option={option}/>:kind==='subscribers'?<SubscriptionIcon/>:<FlowGlyph name="owner"/>
  if(kind==='team')return <TeamIcon team={{icon:option.teamIcon,color:option.color??'currentColor'}} size={14}/>
  if(kind==='project')return option.id?<ProjectIcon size={14} style={{color:option.color}}/>:<NoProjectIcon size={14}/>
  if(kind==='labels')return option.color?<i className={styles.optionMark} style={{backgroundColor:option.color}}/>:<LabelIcon size={14}/>
  if(kind==='dueDate')return <CalendarIcon size={14}/>
  if(kind==='projectStatusCategory')return <ProjectPropertyCategoryIcon kind="status"/>
  if(kind==='projectStatusTypeCategory')return <ProjectPropertyCategoryIcon kind="statusType"/>
  if(kind==='projectStatus'||kind==='projectStatusType')return <ProjectStatusIcon aria-label="" color={option.color} name={option.label} type={option.projectType} size={14}/>
  if(kind==='projectPriorityCategory')return <ProjectPropertyCategoryIcon kind="priority"/>
  if(kind==='projectPriority')return <PriorityIcon aria-label={undefined} priority={option.priority??0} size={14}/>
  if(kind==='projectLabels')return option.color?<i className={styles.optionMark} style={{backgroundColor:option.color}}/>:<ProjectPropertyCategoryIcon kind="labels"/>
  if(kind==='projectLeadCategory')return <ProjectPropertyCategoryIcon kind="lead"/>
  if(kind==='projectLead'){const leadId=option.id.startsWith('project-lead:')?option.id.slice(13):option.id;return leadId&&!option.currentUser?<OptionAvatar option={option}/>:<NoAssigneeIcon size={14}/>}
  if(kind==='projectMilestone'||kind==='projectMilestoneCategory')return <ProjectPropertyCategoryIcon kind="milestone"/>
  if(kind==='customerNameCategory'||kind==='customerCountCategory')return <CustomerGlyph/>
  if(kind==='customerImportantCountCategory')return <ImportantCustomerGlyph/>
  if(kind==='customerOwnerCategory')return <CustomerOwnerGlyph/>
  if(kind==='customerStatusCategory')return <CustomerStatusIcon monochrome/>
  if(kind==='customerTierCategory')return <CustomerTierIcon/>
  if(kind==='customerRevenueCategory')return <CustomerRevenueGlyph/>
  if(kind==='customerSizeCategory')return <CustomerSizeGlyph/>
  if(kind==='customerOwner'){const ownerId=option.id.startsWith('customer-owner:')?option.id.slice(15):option.id;if(!ownerId)return <NoAssigneeIcon size={14}/>;if(option.currentUser)return <CustomerOwnerGlyph size={14}/>;return <OptionAvatar option={option}/>}
  if(kind==='customerStatus')return <CustomerStatusIcon color={option.color}/>
  if(kind==='customerTier')return <CustomerTierIcon size={14}/>
  if(kind==='customerName')return <CustomerLogoPile size={14} customers={option.id==='customer:'?[]:[{id:option.id,name:option.label,logoUrl:option.avatarUrl}]} appendNoCustomer={option.id==='customer:'}/>
  if(option.color)return <i className={styles.optionMark} style={{backgroundColor:option.color}}/>
  return <span className={styles.optionIcon}><FilterFieldIcon field={field}/></span>
}

function ProjectPropertyCategoryIcon({ kind }: { kind: 'status'|'statusType'|'priority'|'labels'|'lead'|'milestone' }) {
  if (kind === 'status') return <svg className={styles.categoryIcon} width="16" height="16" viewBox="1 1 14 14" fill="currentColor" aria-hidden="true"><path d="M2 4.74695C2 4.68722 2.01039 4.62899 2.02989 4.57451L2.11601 4.42269C2.15266 4.37819 2.19711 4.33975 2.24806 4.30966L3.16473 3.76824L3.92054 5.08013L3.5 5.32852V5.8313H2V4.74695Z"/><path d="M4.8372 4.53871L4.0814 3.22682L5.91473 2.14398L6.67054 3.45588L4.8372 4.53871Z"/><path d="M7.5872 2.91446L6.8314 1.60257L7.74806 1.06115C7.7997 1.03065 7.85539 1.01027 7.91244 1H8.08756C8.14461 1.01027 8.2003 1.03065 8.25194 1.06115L9.1686 1.60257L8.4128 2.91446L8 2.67065L7.5872 2.91446Z"/><path d="M9.32946 3.45588L10.0853 2.14398L11.9186 3.22682L11.1628 4.53871L9.32946 3.45588Z"/><path d="M12.0795 5.08013L12.8353 3.76824L13.7519 4.30966C13.8029 4.33975 13.8473 4.37819 13.884 4.42269L13.9701 4.57451C13.9896 4.62899 14 4.68722 14 4.74695V5.8313H12.5V5.32852L12.0795 5.08013Z"/><path d="M12.5 6.91565H14V9.08435H12.5V6.91565Z"/><path d="M12.5 10.1687H14V11.253C14 11.3128 13.9896 11.371 13.9701 11.4255L13.884 11.5773C13.8473 11.6218 13.8029 11.6602 13.7519 11.6903L12.8353 12.2318L12.0795 10.9199L12.5 10.6715V10.1687Z"/><path d="M11.1628 11.4613L11.9186 12.7732L10.0853 13.856L9.32946 12.5441L11.1628 11.4613Z"/><path d="M8.4128 13.0855L9.1686 14.3974L8.25194 14.9389C8.2003 14.9694 8.14461 14.9897 8.08756 15H7.91244C7.85539 14.9897 7.7997 14.9694 7.74806 14.9389L6.8314 14.3974L7.5872 13.0855L8 13.3294L8.4128 13.0855Z"/><path d="M6.67054 12.5441L5.91473 13.856L4.0814 12.7732L4.8372 11.4613L6.67054 12.5441Z"/><path d="M3.92054 10.9199L3.16473 12.2318L2.24806 11.6903C2.19711 11.6602 2.15266 11.6218 2.11601 11.5773L2.02989 11.4255C2.01039 11.371 2 11.3128 2 11.253V10.1687H3.5V10.6715L3.92054 10.9199Z"/><path d="M3.5 9.08435H2V6.91565H3.5V9.08435Z"/></svg>
  if (kind === 'statusType') return <svg className={styles.categoryIcon} width="16" height="16" viewBox="1 1 14 14" fill="currentColor" aria-hidden="true"><path fillRule="evenodd" clipRule="evenodd" d="M12.5 5.36133L8 2.73633L3.5 5.36133L3.5 10.6382L8 13.2632L12.5 10.6382L12.5 5.36133ZM8.75581 1.44066C8.28876 1.16822 7.71124 1.16822 7.24419 1.44066L2.74419 4.06566C2.28337 4.33448 2 4.82783 2 5.36133V10.6382C2 11.1717 2.28337 11.6651 2.74419 11.9339L7.24419 14.5589C7.71124 14.8313 8.28876 14.8313 8.75581 14.5589L13.2558 11.9339C13.7166 11.6651 14 11.1717 14 10.6382V5.36133C14 4.82783 13.7166 4.33448 13.2558 4.06566L8.75581 1.44066Z"/></svg>
  if (kind === 'priority') return <svg className={styles.categoryIcon} width="16" height="16" viewBox="0 0 16 16" fill="currentColor" aria-hidden="true"><rect x="1" y="8" width="3" height="6" rx="1"/><rect x="6" y="5" width="3" height="9" rx="1"/><rect x="11" y="2" width="3" height="12" rx="1"/></svg>
  if (kind === 'labels') return <LabelIcon className={styles.categoryIcon} size={16}/>
  if (kind === 'lead') return <svg className={styles.categoryIcon} width="16" height="16" viewBox="0 0 16 16" fill="currentColor" aria-hidden="true"><path fillRule="evenodd" clipRule="evenodd" d="M8.57502 8C10.6434 8.00003 12.4741 9.33858 13.1014 11.3096L13.9647 14.0225C14.0902 14.4171 13.872 14.8392 13.4774 14.9648C13.0827 15.0903 12.6606 14.8721 12.535 14.4775L11.6717 11.7646C11.2426 10.416 9.99026 9.50003 8.57502 9.5H7.42462C6.00944 9.50011 4.75705 10.4161 4.32795 11.7646L3.46466 14.4775C3.33902 14.8722 2.91695 15.0904 2.52228 14.9648C2.12775 14.8392 1.90945 14.4171 2.03498 14.0225L2.89826 11.3096C3.52547 9.33861 5.35628 8.00011 7.42462 8H8.57502Z"/><path fillRule="evenodd" clipRule="evenodd" d="M7.99982 1C9.5186 1 10.7498 2.23122 10.7498 3.75C10.7498 5.26878 9.5186 6.5 7.99982 6.5C6.48119 6.49982 5.24982 5.26867 5.24982 3.75C5.24982 2.23133 6.48119 1.00018 7.99982 1Z"/></svg>
  return <svg className={styles.categoryIcon} width="16" height="16" viewBox="0 0 16 16" fill="none" aria-hidden="true"><path d="M7.3406 2.32C7.68741 1.89333 8.31259 1.89333 8.6594 2.32L12.7903 7.402C13.0699 7.74597 13.0699 8.25403 12.7903 8.598L8.6594 13.68C8.31259 14.1067 7.68741 14.1067 7.3406 13.68L3.2097 8.598C2.9301 8.25403 2.9301 7.74597 3.2097 7.402L7.3406 2.32Z" stroke="currentColor" strokeWidth="2" strokeLinejoin="round"/></svg>
}

/** A person option's avatar: the image, or initials; the built-in agent gets the agent avatar tile. */
function OptionAvatar({ option }: { option: MyIssuesFilterOption }) {
  const userId = option.id.replace(/^(?:project-lead|customer-owner|assignee):/, '')
  return <UserAvatar avatarUrl={option.avatarUrl} className={styles.optionAvatar} name={option.label} userId={userId}/>
}

const FIELD_GLYPHS: Partial<Record<MyIssuesFilterKey, FlowGlyphName>> = {
  ai: 'aiFilter', advanced: 'advancedFilter', status: 'status', assignee: 'assignee', agent: 'agent', agentSession: 'agent', creator: 'creator',
  labels: 'labels', suggestedLabel: 'labels', relations: 'relations', triageIntelligence: 'aiBurst', dates: 'dates', cycle: 'cycle', addedToCycle: 'cycle',
  projectProperties: 'projectProperties', autoClosed: 'autoClosed', content: 'content', links: 'links',
}
/** The reference app's filter-menu glyph for a field (16px; Status and Auto-closed are 14px glyphs centred in the slot). */
export function FilterFieldIcon({field}:{field:MyIssuesFilterKey}){
  const glyph=FIELD_GLYPHS[field]
  if(glyph)return <FlowGlyph name={glyph}/>
  if(field==='priority')return <ProjectPropertyCategoryIcon kind="priority"/>
  if(field==='owner')return <ProjectPropertyCategoryIcon kind="lead"/>
  if(field==='projectMilestone')return <ProjectPropertyCategoryIcon kind="milestone"/>
  if(field==='project')return <ViewGlyph icon="Project" color="currentColor" style={{width:16,height:16}}/>
  if(field==='initiative')return <ViewGlyph icon="Initiative" color="currentColor" style={{width:16,height:16}}/>
  if(field==='team')return <ViewGlyph icon="Team" color="currentColor" style={{width:16,height:16}}/>
  if(field==='estimate')return <EstimateIcon size={16}/>
  if(field==='releases')return <IssueActionGlyph label="Release" fallback={<Rocket size={16}/>}/>
  if(field==='customers')return <CustomerGlyph/>
  if(field==='subscribers')return <SubscriptionIcon/>
  if(field==='template')return <IssueActionGlyph label="Template…" fallback={<Diamond size={16}/>}/>
  if(field==='externalSource')return <FlowGlyph name="externalSource"/>
  return <Link2 size={16}/>
}

const DATE_CATEGORY_GLYPHS: Record<string, FlowGlyphName> = { 'due-date': 'dates', 'created-date': 'createdDate', 'updated-date': 'updatedDate', 'canceled-date': 'autoClosed', 'auto-closed-date': 'autoClosed', 'released-date': 'dates', 'triaged-date': 'triagedDate' }
/** The reference app's Releases submenu rows: release glyph, the pipeline glyph, and the Dates glyph for Released date. */
const RELEASE_CATEGORY_IDS = new Set(['release', 'release-pipeline', 'release-stage', 'release-stage-type', 'released-date', 'no-releases'])
const RELATION_GLYPHS: Record<string, FlowGlyphName> = { sub_issue_of: 'subIssues', recurring: 'dates', 'recurring-any': 'dates', 'recurring-none': 'dates', 'has-relations': 'relations', duplicate: 'duplicates' }
const RELATION_ACTION_GLYPHS: Record<string, string> = { parent_of: 'Parent issue…', blocked_by: 'Blocked issue…', blocks: 'Blocking issue…' }
const TRIAGE_GLYPHS: Record<string, FlowGlyphName> = { 'triage-label': 'labels', 'triage-team': 'moveTo', related: 'relations', duplicate: 'duplicates' }
/** Icons for the reference app's category rows (Dates ▸ Due date…, Relations, Triage Intelligence ▸ Suggested …). */
/** Dates values (presets, custom days, periods) carry their property's mark in a chip, like the reference app ("Created date after ✎ Nov 5"). */
const DATE_KIND_CATEGORIES: Record<string, string> = { due: 'due-date', created: 'created-date', updated: 'updated-date', started: 'started-date', completed: 'completed-date', canceled: 'canceled-date', autoClosed: 'auto-closed-date', released: 'released-date', triaged: 'triaged-date', status: 'time-current-status' }
export function DateValueMark({ value, fallback }: { value: string; fallback: ReactElement }) {
  const category = DATE_KIND_CATEGORIES[value.slice(0, value.indexOf(':'))]
  const glyph = category ? categoryGlyph('dates', { id: category, label: '' }) : undefined
  return glyph && isValidElement<{ style?: CSSProperties }>(glyph) ? cloneElement(glyph, { style: { color: 'var(--chip-text)' } }) : fallback
}
function categoryGlyph(field: MyIssuesFilterKey, option: MyIssuesFilterOption) {
  if (field === 'releases' && RELEASE_CATEGORY_IDS.has(option.id)) {
    if (option.id === 'released-date') return <FlowGlyph name="dates"/>
    if (option.id === 'release-pipeline') return <ReleasePipelineIcon size={16}/>
    return <FilterFieldIcon field="releases"/>
  }
  if (field === 'dates') {
    if (option.id === 'time-current-status') return <ViewGlyph icon="Stopwatch" color="currentColor" style={{ width: 16, height: 16 }}/>
    // Started and Completed date: a calendar with an arrow / a check, as in the reference app (Flow's own drawings).
    if (option.id === 'started-date') return <DateAfterGlyph/>
    if (option.id === 'completed-date') return <DateCompletedGlyph/>
    const name = DATE_CATEGORY_GLYPHS[option.id]
    return name ? <FlowGlyph name={name}/> : undefined
  }
  if (field === 'relations') {
    const action = RELATION_ACTION_GLYPHS[option.id]
    if (action) return <IssueActionGlyph label={action} fallback={<FlowGlyph name="relations"/>}/>
    const name = RELATION_GLYPHS[option.id]
    return name ? <FlowGlyph name={name}/> : undefined
  }
  if (field === 'triageIntelligence') {
    if (option.id === 'triage-project') return <ViewGlyph icon="Project" color="currentColor" style={{ width: 16, height: 16 }}/>
    if (option.id.endsWith(':*')) return <FlowGlyph name="triage"/>
    const name = TRIAGE_GLYPHS[option.id]
    return name ? <FlowGlyph name={name}/> : undefined
  }
  return undefined
}
function priorityColor(priority:number|undefined){return ['var(--theme-text-tertiary)','var(--priority-urgent)','var(--priority-high)','var(--priority-medium)','var(--priority-low)'][priority??0]}

function optionCount(option: MyIssuesFilterOption) {
  return 'count' in option && typeof option.count === 'number' ? option.count : undefined
}
function interpretAIQuery(query:string):MyIssuesFilterOption{const normalized=query.toLocaleLowerCase();if(normalized.includes('assign')&&(normalized.includes('me')||normalized.includes('current user')))return{id:'assigned-to-me',label:query};if(normalized.includes('complete')&&normalized.includes('month'))return{id:'completed-last-month',label:query};if(normalized.includes('due')&&(normalized.includes('week')||normalized.includes('14')))return{id:'due-next-two-weeks',label:query};return{id:`query:${query.trim()}`,label:query.trim()}}
