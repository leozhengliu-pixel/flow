import { useStableCallback } from '@/hooks/use-latest-ref'
import { useEditorPrinting } from '@/components/editor/editor-viewport'
import { useWindowedRows } from '@/hooks/use-windowed-rows'
import { DeferredMenu } from '@/components/ui/deferred-menu'
import { useExitPresence } from '@/components/ui/motion'
import { focusNextFrame } from '@/components/ui/focus-next-frame'
import * as Popover from '@radix-ui/react-popover'
import { useLabelColors } from '@/hooks/use-label-colors'
import * as Tooltip from '@radix-ui/react-tooltip'
import { ChevronRight, Layers3, Plus } from 'lucide-react'
import { memo, useContext, useEffect, useId, useLayoutEffect, useMemo, useRef, useState, type CSSProperties, type KeyboardEvent, type ReactElement, type ReactNode } from 'react'
import { Virtuoso, type VirtuosoHandle } from 'react-virtuoso'
import './virtual-property-options.css'
import { createPortal } from 'react-dom'
import { LabelGroupIcon, LabelIcon, NoAssigneeIcon, ProjectIcon, PriorityIcon } from '@/components/issue/issue-icons'
import { LabelHoverPreview } from './label-hover-preview'
import { RowMenuContext, usePropertyCommand } from './use-property-command'
import { groupOptionSections } from '@/lib/group-options'
import { matchesSearch } from '@/lib/search-match'
import { treeGuideLevels } from '@/lib/team-hierarchy'
import { fitRoundedMenu, fitTreeMenu } from '@/lib/tree-menu-width'
import { readLabelUsage, recordLabelUsage } from '@/lib/label-usage'
import { CheckboxMark } from '@/components/ui/checkbox-mark'
import type { LabelResourceType } from '@/types/flow'
import { useI18n } from '@/i18n/i18n'
import { ProjectLabelMenuContent } from './project-label-menu-content'
import { labelMenuModel, type LabelMenuEntry, type LabelMenuGroup } from './label-menu-model'
import { directoryPerson, isPeopleProperty, type PersonIdentity } from '@/lib/people'
import { usePeopleDirectory } from './people-context'
import { PersonInfo } from './person-info'
import { UserAvatar } from '@/components/ui/user-avatar'
import { displayUserName } from '@/lib/runtime-preferences'
import { TooltipBody, TooltipProviderFallback } from '@/components/ui/tooltip'
import { FlowGlyph } from '@/components/ui/menu-glyphs'
import { usePhoneLayout } from '@/hooks/use-phone-layout'
import { PhoneMenu } from '@/components/ui/phone-menu'
import { usePhoneSheetRecord } from './phone-sheet-context'
import { usePhoneSubmenuLevel } from '@/components/ui/use-phone-submenu-level'
import { SubmenuChevron } from '@/components/ui/submenu-chevron'

export interface PropertyOption {
  renderRow?: () => PropertyOption
  searchOnly?: boolean
  person?: PersonIdentity
  id: string
  label: string
  dotClassName?: string
  labelContent?: ReactNode
  ariaLabel?: string
  color?: string
  description?: string
  issueCount?: number
  scope?: string
  resourceType?: LabelResourceType
  groupId?: string
  groupLabel?: string
  groupColor?: string
  keywords?: string
  shortcut?: string
  end?: string
  disabled?: boolean
  archived?: boolean
  icon?: ReactNode
  i18nIgnore?: boolean
  /** An action row (e.g. "Invite and add…") that never shows a selection checkbox. */
  action?: boolean
  hoverContent?: ReactNode
  hoverClassName?: string
  /** Opens the hover card beside the whole menu (to its left) instead of beside the row. */
  hoverBesideMenu?: boolean
  /** Nesting level of a sub-item (a sub-team under its parent): the icon and label shift right by 24px per level and a tree elbow is drawn. */
  indent?: number
  /** A row that opens a single-select submenu to its right (e.g. a project's lead team). Choosing the row itself opens the submenu. */
  submenu?: PropertyOptionSubmenu
}

export interface PropertyOptionSubmenu {
  placeholder: string
  heading: string
  options: PropertyOption[]
  selectedId: string
  onChoose: (id: string) => void
  /** A plain list (no search row or heading) whose first row sits level with the parent row, and a small ▶ caret on the parent (the assignee menu's agent submenu). */
  bare?: boolean
  /** Extra class on the submenu surface. */
  className?: string
}

type MenuRow = PropertyOption & { openGroup?: () => void }

export type PropertyMenuKind = 'standard' | 'labels' | 'project-labels' | 'project' | 'milestone'

function optionPerson(option: PropertyOption, label: string, users: ReturnType<typeof usePeopleDirectory>['users']): PersonIdentity | undefined {
  return option.person ?? (isPeopleProperty(label) && option.id && !option.id.startsWith('__') && !['*','me','none','all'].includes(option.id) ? directoryPerson(users, option.id) ?? { id: option.id, label: option.label } : undefined)
}

export function PropertyMenu({ label, triggerId, value, icon, options: sourceOptions, onChange, onCreate, multiple = false, closeOnSelect, keepSelectedVisible = false, selectedId, selectedIds = [], compact = false, emptyLabel, hideSearch = false, createOptionLabel, searchPlaceholder, searchShortcut, showGroupHeadings = true, groupHeading, kind: explicitKind, teamName, trigger, customTrigger, triggerClassName, triggerRole = 'combobox', surfaceClassName, tree = false, roundWidth = false, highlightOnOpen = true, triggerBadge, phonePopover = false, phoneSurfaceClassName, side = 'bottom', align = 'start', alignOffset = 0, ariaLabel, hoverContent, onPreviewEnd, hoverClassName, hoverPlacement = 'left', valueIsEntityName = false, open: controlledOpen, onOpenChange, onSearchChange, labelGroupId, embedded = false, tooltip, tooltipShortcut, menuContext, disabled = false }: {
  label: string
  triggerId?: string
  disabled?: boolean
  value?: string
  icon?: ReactNode
  /** Row pickers defer choices until opening and retain them through the exit animation. */
  options: PropertyOption[] | ((present: boolean) => PropertyOption[])
  onChange?: (id: string) => void | Promise<unknown>
  onCreate?: (name: string, groupId?: string) => void | Promise<unknown>
  multiple?: boolean
  closeOnSelect?: boolean
  keepSelectedVisible?: boolean
  selectedId?: string
  selectedIds?: string[]
  compact?: boolean
  emptyLabel?: string
  hideSearch?: boolean
  /** Standard pickers: label for a "create" row offered when the query matches no option. */
  createOptionLabel?: (name: string) => string
  searchPlaceholder?: string
  searchShortcut?: string
  showGroupHeadings?: boolean
  groupHeading?: string
  kind?: PropertyMenuKind
  teamName?: string
  trigger?: ReactNode
  customTrigger?: (controls: { open: boolean; activeTrigger?: string; openMenu: (triggerId?: string) => void }) => ReactNode
  triggerClassName?: string
  triggerRole?: 'button' | 'combobox'
  surfaceClassName?: string
  /** Team menus: rows are teams, sub-teams (options with `indent`) hang under their parent with the shared tree elbow.
   *  The menu hugs its widest row (integer width, 175px to 401px). `'check'`: every row reserves the trailing tick column
   *  of the selected team (Team property, create-issue team). */
  tree?: boolean | 'check'
  /** Pins the menu to the whole-pixel width of its widest row (the hugging pickers of the project template editor). */
  roundWidth?: boolean
  /** On a phone the menu stays a popover under its trigger instead of the bottom sheet (the settings pages' pickers). */
  phonePopover?: boolean
  /** Compact triggers: extra content after the value (a count the phone layout shows instead of the value). */
  triggerBadge?: ReactNode
  /** `false`: opening highlights no row, not even a selected one (the multi-select pickers of the project template editor). */
  highlightOnOpen?: boolean
  phoneSurfaceClassName?: string
  side?: 'top' | 'right' | 'bottom' | 'left'
  align?: 'start' | 'center' | 'end'
  alignOffset?: number
  ariaLabel?: string
  hoverContent?: ReactNode
  onPreviewEnd?: () => void
  hoverClassName?: string
  /** Where the rich hover card opens: beside the trigger (property sidebars) or below it (list rows). */
  hoverPlacement?: 'left' | 'below' | 'above'
  valueIsEntityName?: boolean
  open?: boolean
  onOpenChange?: (open: boolean) => void
  onSearchChange?: (query: string) => void
  labelGroupId?: string
  embedded?: boolean
  /** Plain hover tooltip for the trigger (label plus optional shortcut); `hoverContent` takes precedence. */
  tooltip?: string
  tooltipShortcut?: string
  menuContext?: string
}) {
  const { t } = useI18n()
  const phone = usePhoneLayout()
  const sheetRecord = usePhoneSheetRecord()
  const directory = usePeopleDirectory()
  const labelColors = useLabelColors()
  const labelPicker = explicitKind === 'labels' || explicitKind === 'project-labels' || (multiple && label === 'Labels')
  const row = useContext(RowMenuContext)
  const saved = row?.moves.get(row.id) ?? row?.local?.moves.get(row.local.id)
  const transfer = !embedded && !disabled && controlledOpen === undefined && saved?.label === label && saved.triggerId === triggerId ? saved : undefined
  const restoringChip = useRef(Boolean(transfer && triggerId))
  const [localOpen, setLocalOpen] = useState(transfer !== undefined)
  const open = embedded || (controlledOpen ?? localOpen)
  const present = useExitPresence(open)
  const options = useMemo(() => typeof sourceOptions === 'function' ? sourceOptions(present) : sourceOptions, [sourceOptions, present])
  const menuOptions = useMemo(() => present ? options.map(rawOption => {
    // Label dots show the colour the theme draws them in.
    const option = labelPicker && rawOption.color ? { ...rawOption, color: labelColors.dot(rawOption.color) } : rawOption
    const person = optionPerson(option, label, directory.users)
    return person ? { ...option, label: displayUserName({displayName:person.displayName || option.label,name:person.name && person.name!==person.id ? person.name : option.label}), person } : option
  }) : [], [present, options, directory.users, label, labelPicker, labelColors])
  const setOpen = (next: boolean) => {
    const current = row?.moves.get(row.id)
    if (!next && row && current?.label === label && current.triggerId === triggerId) row.moves.delete(row.id)
    setLocalOpen(next)
    onOpenChange?.(next)
  }
  const [activeTrigger, setActiveTrigger] = useState<string>()
  const [hoverOpen, setHoverOpen] = useState(false)
  // A press hides the tooltip before click opens the menu. Escape returns focus
  // after the menu unmounts. Check for a remaining preview after each handoff.
  const pressing = useRef<AbortController | undefined>(undefined)
  useEffect(() => () => pressing.current?.abort(), [])
  const releasePreview = useStableCallback(() => {
    if (!open && !hoverOpen && !pressing.current) onPreviewEnd?.()
  })
  useEffect(() => {
    if (hoverOpen && onPreviewEnd) return releasePreview
  }, [hoverOpen, onPreviewEnd, releasePreview])
  const press = () => {
    pressing.current?.abort()
    const { signal } = pressing.current = new AbortController()
    const finish = () => {
      pressing.current?.abort()
      pressing.current = undefined
      setTimeout(releasePreview, 0)
    }
    document.addEventListener('pointerup', finish, { signal, capture: true })
    document.addEventListener('pointercancel', finish, { signal, capture: true })
    window.addEventListener('blur', finish, { signal })
  }
  const hoverSurface = useRef<HTMLDivElement>(null)
  const [openLabelGroupId, setOpenLabelGroupId] = useState<string>()
  const [openSubmenuId, setOpenSubmenuId] = useState<string>()
  const listboxId = useId()
  // A team tree hugs its widest row at a whole-pixel width; refit when the rows change.
  const [treeSurface, setTreeSurface] = useState<HTMLDivElement | null>(null)
  const treeRowsKey = tree ? menuOptions.map(option => `${option.id}:${option.label}`).join('|') : ''
  useLayoutEffect(() => {
    if (!tree || !treeSurface) return
    fitTreeMenu(treeSurface, undefined, roundWidth)
    // Refit once the web font has loaded: rows measured in the fallback face are narrower.
    let current = true
    void document.fonts?.ready.then(() => { if (current && treeSurface.isConnected) fitTreeMenu(treeSurface, undefined, roundWidth) })
    return () => { current = false }
  }, [tree, treeSurface, treeRowsKey, roundWidth])
  const roundRowsKey = roundWidth ? menuOptions.map(option => `${option.id}:${option.label}`).join('|') : ''
  useLayoutEffect(() => { if (roundWidth && !tree && treeSurface) fitRoundedMenu(treeSurface) }, [roundWidth, tree, treeSurface, roundRowsKey])
  const selected = multiple || selectedIds.length ? selectedIds : [selectedId ?? options.find(option => option.label === value)?.id ?? '']
  const selectionKey = JSON.stringify(selected)
  const selectedSet = useMemo(() => new Set<string>(JSON.parse(selectionKey)), [selectionKey])
  const triggerOption = !hoverContent && !tooltip && selected.length === 1 ? options.find(option => option.id === selected[0]) : undefined
  const selectedPerson = triggerOption && optionPerson(triggerOption, label, directory.users)
  if (selectedPerson) {
    hoverContent = <PersonInfo person={selectedPerson}/>
    hoverClassName = 'person-info-surface'
  }
  const personCard = hoverClassName === 'assignee-person-surface'
  const kind = explicitKind ?? (multiple && label === 'Labels' ? 'labels' : label === 'Project' ? 'project' : 'standard')
  const orderedOptions = useMemo(() => kind === 'labels' ? menuOptions.map(option => option.groupLabel ? { ...option, keywords: `${option.keywords ?? ''} ${option.groupLabel}` } : option) : multiple ? [...menuOptions.filter(option => selectedSet.has(option.id)), ...menuOptions.filter(option => !selectedSet.has(option.id))] : menuOptions, [menuOptions, multiple, kind, selectedSet])
  const { inputRef: commandInputRef, ...command } = usePropertyCommand<MenuRow>({
    transfer,
    highlightOnOpen: kind !== 'labels' && highlightOnOpen,
    autoFocus: kind !== 'project-labels',
    closeOnSelect: closeOnSelect ?? !multiple,
    keepSelectedVisible,
    open,
    options: orderedOptions,
    selectedIds: selected,
    onOpenChange: setOpen,
    intercept: option => {
      if (option.openGroup) option.openGroup()
      else if (option.submenu) setOpenSubmenuId(option.id)
      else return false
      return true
    },
    onSelect: option => { if (kind === 'labels') recordLabelUsage(option.id); void onChange?.(option.id) },
  })
  // A moving row reads the search before the previous group unmounts it.
  useLayoutEffect(() => {
    if (!row || !open || embedded || controlledOpen !== undefined) return
    if (restoringChip.current) {
      restoringChip.current = false
      onOpenChange?.(true)
    }
    const state = { label, triggerId, query: command.query, activeId: command.activeId }
    row.moves.set(row.id, state)
    row.local?.moves.set(row.local.id, state)
    return () => {
      if (row.moves.get(row.id) === state) row.moves.delete(row.id)
      if (row.local?.moves.get(row.local.id) === state) row.local.moves.delete(row.local.id)
    }
  }, [row, open, embedded, controlledOpen, label, triggerId, command.query, command.activeId, onOpenChange])
  useLayoutEffect(() => {
    if (!open || !openLabelGroupId || orderedOptions.some(option => option.groupId === openLabelGroupId)) return
    if (document.activeElement === document.body) commandInputRef.current?.focus({ preventScroll: true })
  }, [commandInputRef, open, openLabelGroupId, orderedOptions])
  const labelMatches = useMemo(() => new Set(command.filteredOptions.map(option => option.id)), [command.filteredOptions])
  const labelMenu = labelMenuModel(kind === 'labels' ? orderedOptions : [], selectedSet, command.query.trim() ? { query: command.query, matches: option => labelMatches.has(option.id), groupMatches: name => matchesSearch(command.query.trim(), [name], undefined, { fuzzy: true }) } : undefined)
  // The reference's label picker: with nothing selected and no query, labels already in use (on issues, or picked by the viewer before) list first under "Frequently used";
  // a label of a group names its group after it there.
  const labelUsage = kind === 'labels' && present ? readLabelUsage() : {}
  const frequentLabels: LabelMenuEntry[] = kind === 'labels' && !groupHeading && !command.query && labelMenu.selected.length === 0 ? orderedOptions.filter(option => !selectedSet.has(option.id) && ((option.issueCount ?? 0) > 0 || (labelUsage[option.id] ?? 0) > 0)).map(option => ({ type: 'label', option, groupName: option.groupId && option.groupLabel ? 'detail' : undefined })) : []
  const frequentIds = new Set(frequentLabels.map(entry => entry.type === 'label' ? entry.option.id : ''))
  const notFrequent = (entry: LabelMenuEntry) => entry.type === 'group' || !frequentIds.has(entry.option.id)
  // Team labels (and groups) list under their own heading above the workspace's, as in the reference.
  const labelSections = [
    { id: 'frequent', heading: 'Frequently used', entries: frequentLabels },
    { id: 'team', heading: 'Team labels', entries: labelMenu.team.filter(notFrequent) },
    { id: 'workspace', heading: groupHeading ?? 'Workspace labels', entries: labelMenu.workspace.filter(notFrequent) },
  ].filter(section => section.entries.length > 0).map((section, index, list) => section.id === 'workspace' && list[index - 1]?.id === 'frequent' ? { ...section, id: 'workspace-after-frequent' } : section)
  const labelRows = kind === 'labels' ? [...labelMenu.selected, ...labelSections.flatMap(section => section.entries)].map<MenuRow>(entry => {
    if (entry.type === 'label') return entry.option
    const id = `group:${entry.group.id}`
    return { id, label: entry.group.label, openGroup: () => document.getElementById(`${listboxId}-${id}`)?.click() }
  }) : undefined
  const labelRowCount = labelRows?.length ?? 0
  // A short search can match a child before its path is displayed.
  if (command.restoring && !(labelRows ?? command.filteredOptions).some(row => row.id === command.activeId && !row.disabled)) {
    command.setActiveId(null)
  } else if (labelRows && command.activeId !== undefined && !labelRows.some(row => row.id === command.activeId) &&
      command.filteredOptions.some(option => option.id === command.activeId)) {
    command.setActiveId(labelRows.find(row => !row.disabled)?.id)
  }
  // Keep a surviving neighbour highlighted when another editor removes a label.
  const labelCursor = useRef<{ id: string; index: number; query: string } | null>(null)
  useLayoutEffect(() => {
    const previous = labelCursor.current
    if (!open || !labelRows || previous?.query !== command.query) labelCursor.current = null
    if (!open || !labelRows || command.activeId === undefined) return
    const index = labelRows.findIndex(row => row.id === command.activeId)
    if (index >= 0) labelCursor.current = { id: command.activeId, index, query: command.query }
    else if (previous?.id === command.activeId && previous.query === command.query) {
      const next = labelRows.slice(previous.index).find(row => !row.disabled)
        ?? labelRows.slice(0, previous.index).findLast(row => !row.disabled)
      command.setActiveId(next?.id)
    }
  })
  const showLabelHeadings = showGroupHeadings && (Boolean(groupHeading) || !command.query)
  const chooseLabel = useStableCallback((option: PropertyOption) => command.choose(option))
  const activateLabel = useStableCallback((id: string) => { setOpenLabelGroupId(undefined); command.setActiveId(id) })
  const labelEntry = (entry: LabelMenuEntry, section: string) => entry.type === 'group'
    ? <LabelGroupOption returnToSearch={() => commandInputRef.current?.focus({ preventScroll: true })} key={`group:${entry.group.id}`} group={entry.group} active={command.activeId === `group:${entry.group.id}`} open={openLabelGroupId === entry.group.id} selectedIds={selectedSet} listboxId={listboxId} onOpenChange={next => setOpenLabelGroupId(next ? entry.group.id : undefined)} onChoose={option => { command.choose(option); setOpen(false) }} onToggle={option => command.choose(option)} onClear={() => { const option = entry.group.options.find(item => selectedSet.has(item.id)); if (option) command.choose(option) }} onCreate={onCreate ? name => { setOpenLabelGroupId(undefined); setOpen(false); void onCreate(name, entry.group.id) } : undefined}/>
    : <LabelChoice key={`${section}:${entry.option.id}`} {...entry.option} groupName={entry.groupName} active={entry.option.id === command.activeId} checked={section === 'selected'} listboxId={listboxId} menuLabel={label} choose={chooseLabel} activate={activateLabel}/>
  const projectOptions = present && kind === 'project' ? command.filteredOptions : []
  const longList = !tree && !roundWidth && (projectOptions.length >= 200 || labelRowCount >= 200)
  // The popover attaches its ref on mount. Search and live updates must not
  // restart measurement on an already mounted surface.
  const trackList = !phone && !embedded && (kind === 'project' || kind === 'labels') && options.length >= 200
  const [opening, setOpening] = useState({ open, trackList })
  const [scrollRow, setScrollRow] = useState(0)
  const [focusId, setFocusId] = useState<string>()
  if (opening.open !== open) {
    setOpening({ open, trackList: open ? trackList : opening.trackList })
    if (open) { setScrollRow(0); setFocusId(undefined) }
  }
  // Reserve a full viewport for the popover's initial style and size reads. Its ref
  // supplies the surface before paint, so the rows mount only on the following render.
  const measureList = longList && opening.trackList && !treeSurface && !embedded && !phone
  // A live edit can move the focused button to a different section.
  const focusedRow = useRef<HTMLElement | null>(null)
  const lostMilestoneQuery = useRef<string | undefined>(undefined)
  useLayoutEffect(() => {
    if (!open || command.query !== lostMilestoneQuery.current) lostMilestoneQuery.current = undefined
    const previous = focusedRow.current
    if (!previous || (open && previous.isConnected)) return
    focusedRow.current = null
    if (open && document.activeElement === document.body) {
      const replacement = previous.id ? document.getElementById(previous.id) : null
      if (kind === 'milestone' && previous.id && !replacement) lostMilestoneQuery.current = command.query
      const target = replacement ?? commandInputRef.current
      target?.focus({ preventScroll: true })
    }
  })
  const noProject = projectOptions.filter(option => !option.id)
  const projects = projectOptions.filter(option => option.id)
  const selectedProjects = projects.filter(option => command.isSelected(option.id))
  const otherProjects = projects.filter(option => !command.isSelected(option.id))
  const createName = present ? command.query.trim() : ''
  const canCreateLabel = kind === 'labels' && Boolean(onCreate && createName && !options.some(option => option.label.toLocaleLowerCase() === createName.toLocaleLowerCase()))
  const canCreateStandard = kind === 'standard' && Boolean(createOptionLabel && onCreate && createName && !options.some(option => option.label.toLocaleLowerCase() === createName.toLocaleLowerCase()))
  const createStandard = () => { if (!canCreateStandard || !onCreate) return; setOpen(false); void onCreate(createName) }
  const canCreateMilestone = kind === 'milestone' && Boolean(onCreate && createName && !options.some(option => option.label.toLocaleLowerCase() === createName.toLocaleLowerCase()))
  const showLabelCreateHint = kind === 'labels' && Boolean(emptyLabel && !createName && !labelRowCount)
  const createLabelText = kind === 'labels' ? 'Create new workspace label' : t('Create new label')
  const createLabel = () => { if (!canCreateLabel || !onCreate) return; setOpen(false); void onCreate(createName) }
  const createMilestone = () => { if (!canCreateMilestone || !onCreate) return; setOpen(false); void onCreate(createName) }
  const choices = labelRows ?? (kind === 'project' ? [...noProject, ...selectedProjects, ...otherProjects] : kind === 'milestone' ? command.filteredOptions : [])
  const standard = useWindowedRows(command.filteredOptions.length > 60)
  const longChoices = choices.length > 80 && !tree && !roundWidth
  const printing = useEditorPrinting(longChoices || (kind === 'standard' && standard.windowed))
  const windowed = longChoices && !printing
  const rowHeight = phone && !phonePopover && !embedded ? 46 : 32
  const listRef = useRef<HTMLDivElement>(null)
  const activeIndex = windowed ? choices.findIndex(row => row.id === command.activeId) : -1
  const focusIndex = windowed && focusId ? choices.findIndex(row => (row.id || 'none') === focusId) : -1
  // One scroll range across sections. Keep headings and group anchors as direct
  // siblings, including when the list crosses the threshold with a submenu open.
  // Allow for three headings and separators above the viewport, and a 454px list.
  const viewportRows = Math.ceil(454 / rowHeight)
  const first = Math.min(scrollRow, Math.max(0, choices.length - viewportRows))
  let offset = 0
  function rows<T>(items: T[], render: (item: T) => ReactElement) {
    if (!windowed) return items.map(render)
    const visible: ReactElement[] = []
    let skipped = 0
    const gap = () => {
      if (skipped) visible.push(<div key={`gap:${offset}`} aria-hidden="true" data-skipped={skipped} style={{ height: skipped * rowHeight }}/>)
      skipped = 0
    }
    for (const item of items) {
      const index = offset++
      // Keep both tab stops and the neighbours of a focused button reachable.
      if ((index >= first - 8 && index < first + viewportRows + 4) || index === 0 || index === choices.length - 1 ||
          index === activeIndex || Math.abs(index - focusIndex) <= 1 ||
          (openLabelGroupId && choices[index].id === `group:${openLabelGroupId}`)) {
        gap()
        visible.push(render(item))
      } else skipped++
    }
    gap()
    return visible
  }
  // Keep group portals under one keyed parent as they move into and out of the selection.
  function labelOptions() {
    const items = rows(labelMenu.selected, entry => labelEntry(entry, 'selected'))
    if (items.length && !command.query && labelSections.length) items.push(<div key="selected-divider" className="property-command-separator" role="separator"/>)
    labelSections.forEach((section, index) => {
      if (index > 0 && section.id !== 'workspace-after-frequent' && showLabelHeadings) items.push(<div key={`divider:${section.id}`} className="property-command-separator" role="separator"/>)
      if (showLabelHeadings) items.push(<div key={`heading:${section.id}`} className="property-command-group">{t(section.heading)}</div>)
      items.push(...rows(section.entries, entry => labelEntry(entry, section.id)))
    })
    return items
  }
  // A row's position can change without its memoized contents changing.
  const numberRows = useStableCallback(() => {
    const list = listRef.current
    if (!list || !open || (!windowed && !list.querySelector('[aria-setsize]'))) return
    const size = choices.length + Number(canCreateLabel || canCreateMilestone || (kind === 'project' && !!onCreate))
    let position = 0
    for (const node of list.querySelectorAll<HTMLElement>('[data-skipped], [role=option]')) {
      if (node.dataset.skipped) { position += Number(node.dataset.skipped); continue }
      if (windowed) {
        position++
        if (node.ariaSetSize !== String(size)) node.ariaSetSize = String(size)
        if (node.ariaPosInSet !== String(position)) node.ariaPosInSet = String(position)
      } else if (node.hasAttribute('aria-setsize')) {
        node.removeAttribute('aria-setsize')
        node.removeAttribute('aria-posinset')
      }
    }
  })
  const optionRow = (option: PropertyOption) => <CommandOption key={option.id || 'none'} option={option} active={option.id === command.activeId} checked={command.isSelected(option.id)} listboxId={listboxId} icon={iconFor(label)} onChoose={() => command.choose(option)} onActive={() => command.setActiveId(option.id)}/>
  const reveal = useStableCallback(() => {
    if (!open || measureList || (kind === 'standard' && standard.windowed)) return
    if (command.activeId !== undefined) document.getElementById(`${listboxId}-${command.activeId || 'none'}`)?.scrollIntoView({ block: 'nearest' })
  })
  // The portal can attach after the opening layout effects.
  const attachList = useStableCallback((node: HTMLDivElement | null) => {
    listRef.current = node
    if (node) { numberRows(); reveal() }
  })
  useLayoutEffect(numberRows)
  useLayoutEffect(reveal, [reveal, open, measureList, command.navigation, command.query])
  const onCommandKeyDown = (event: KeyboardEvent<HTMLDivElement>) => {
    if (event.nativeEvent.isComposing || (event.defaultPrevented && event.key !== 'Escape') || !event.currentTarget.contains(event.target as Node)) return
    if (embedded) {
      event.stopPropagation()
      if (event.key === 'ArrowLeft') { event.preventDefault(); setOpen(false); return }
    }
    if (event.key === 'Enter' && event.target === commandInputRef.current) {
      // Losing the last match must not turn Enter into a create or first-row action.
      if (command.waiting || labelCursor.current && command.activeId === undefined) { event.preventDefault(); return }
      if (!command.filteredOptions.length && (canCreateLabel || canCreateMilestone || canCreateStandard)) {
        event.preventDefault()
        if (canCreateLabel) createLabel()
        else if (canCreateStandard) createStandard()
        else if (lostMilestoneQuery.current === undefined) createMilestone()
        return
      }
    }
    if (event.key === 'ArrowRight' && !command.query) {
      const submenuOption = command.filteredOptions.find(option => option.id === command.activeId && option.submenu)
      if (submenuOption) { event.preventDefault(); setOpenSubmenuId(submenuOption.id); return }
    }
    command.onKeyDown(event, labelRows)
  }
  const placeholder = searchPlaceholder ?? (kind === 'labels' ? 'Change or add labels…' : kind === 'project' ? 'Add to project…' : `Change ${label.toLowerCase()}…`)
  // The sheet's title is the search prompt without its ellipsis, translated whole when the prompt has an entry ("Set priority to…").
  const translatedPlaceholder = t(placeholder)
  const sheetLabel = (translatedPlaceholder === placeholder ? t(placeholder.replace(/…$/, '')) : translatedPlaceholder).replace(/…$/, '')
  const labelTrigger = useRef<HTMLButtonElement>(null)
  const restoreRow = () => {
    const trigger = labelTrigger.current
    if (!trigger) return
    const row = trigger.closest<HTMLElement>('[data-issue-row-id], [data-board-card]')
    if (row) requestAnimationFrame(() => {
      if (!trigger.isConnected && document.activeElement === document.body) row.focus({ preventScroll: true })
    })
  }
  const currentLabel = ariaLabel ?? (valueIsEntityName && value
    ? t(`Change ${label}. Current value is {name}`).replace('{name}', () => value)
    : `Change ${label}. Current value is ${value || 'none'}`)
  const triggerButton = <button ref={kind === 'labels' ? labelTrigger : undefined} type="button" disabled={disabled} data-property={label.toLowerCase()} data-empty={selected.every(id => !id)} role={triggerRole === 'combobox' ? 'combobox' : undefined} className={triggerClassName ?? (compact ? 'mini-property-trigger' : 'property-row')} data-i18n-ignore-attributes={valueIsEntityName && (ariaLabel === value || !ariaLabel) ? true : undefined} aria-label={currentLabel} aria-haspopup="dialog" aria-expanded={open} data-state={open ? 'open' : 'closed'} onKeyDown={event => {
    // Escape can arrive before focus moves from the trigger into the menu.
    if (onPreviewEnd && open && event.key === 'Escape') setHoverOpen(true)
    if (triggerRole === 'combobox' && event.key === 'ArrowDown' && !event.nativeEvent.isComposing) {
      if (open) { event.stopPropagation(); return command.onKeyDown(event, labelRows) }
      event.preventDefault()
      event.stopPropagation()
      setOpen(true)
    }
  }} onPointerLeave={event => {
    if (!personCard || !hoverSurface.current) return
    const trigger = event.currentTarget.getBoundingClientRect(), card = hoverSurface.current.getBoundingClientRect()
    // Keep the gap traversable, but close even when a pointer jumps beyond Radix's grace polygon in one event.
    if (event.clientX < Math.min(trigger.left, card.left) || event.clientX > Math.max(trigger.right, card.right) || event.clientY < Math.min(trigger.top, card.top) || event.clientY > Math.max(trigger.bottom, card.bottom)) setHoverOpen(false)
  }}>
        {trigger ?? (compact ? <>{icon ?? iconFor(label)}<span data-i18n-ignore={valueIsEntityName || undefined}>{value || label}</span>{triggerBadge}</> : <><span>{icon ?? iconFor(label)}</span><span className="property-label">{label}</span><span className="property-value" data-i18n-ignore={valueIsEntityName || undefined}>{value || `Add ${label.toLowerCase()}`}</span></>)}
      </button>
  const plainTooltip = !hoverContent && Boolean(tooltip)
  const tooltipContent = hoverContent ?? (tooltip ? <TooltipBody label={tooltip} shortcut={tooltipShortcut}/> : undefined)
  const standardSize = command.filteredOptions.length + Number(canCreateStandard)
  const createRow = canCreateStandard && createOptionLabel ? <button type="button" className="property-command-create" role="option"
    {...(standard.windowed && !printing ? { 'aria-posinset': standardSize, 'aria-setsize': standardSize } : {})}
    aria-label={createOptionLabel(createName)} onClick={createStandard}><Plus size={16}/><span data-i18n-ignore>{createOptionLabel(createName)}</span></button> : null
  const content = !present ? null : kind === 'project-labels' ? <ProjectLabelMenuContent options={options} selectedIds={selected} groupId={labelGroupId} onChoose={id => { void onChange?.(id) }} onCreate={onCreate} onClose={() => setOpen(false)}/> : <div {...(kind === 'standard' ? { ...standard.focus, onFocusCapture: event => { if (event.target !== commandInputRef.current) standard.focus.onFocusCapture() } } : {})} data-property-multiple={multiple ? kind : undefined} onKeyDownCapture={open ? undefined : blockClosingKeys} onKeyDown={onCommandKeyDown}>
          {kind === 'standard' && groupHeading && <h3 className="sr-only">{t(groupHeading)}</h3>}
          <div className={`property-command-search${hideSearch && !command.query ? ' is-visually-hidden' : ''}`}>
            <input ref={commandInputRef} value={command.query} onFocus={() => setOpenLabelGroupId(undefined)} onChange={event => { command.onQueryChange(event.target.value); onSearchChange?.(event.target.value) }} aria-label={placeholder} aria-controls={listboxId} aria-activedescendant={command.activeId !== undefined ? `${listboxId}-${command.activeId || 'none'}` : undefined} placeholder={placeholder} autoComplete="off" spellCheck={false}/>
            {(searchShortcut ?? (kind === 'labels' ? 'L' : kind === 'project' ? 'Shift P' : undefined)) && <SearchShortcut value={searchShortcut ?? (kind === 'labels' ? 'L' : 'Shift P')}/>}
          </div>
          {measureList ? <div className="property-command-options" style={{ height: 454 }}/> :
            kind === 'standard' && standard.windowed && !printing ? <VirtualStandardOptions createRow={createRow} navigation={command.navigation} query={command.query} openSubmenuId={openSubmenuId} setOpenSubmenuId={setOpenSubmenuId} close={() => setOpen(false)} options={command.filteredOptions} activeId={command.activeId} selected={selectedSet} label={label} multiple={multiple} listboxId={listboxId} onChoose={command.choose} onActive={command.setActiveId}/> : <div style={windowed ? { overflowAnchor: 'none' } : undefined} ref={kind === 'standard' ? undefined : attachList} id={listboxId} className="property-command-options" role="listbox" aria-label={label} aria-multiselectable={multiple || undefined}
            onScroll={kind !== 'standard' ? event => setScrollRow(Math.floor(event.currentTarget.scrollTop / rowHeight)) : undefined}
            onFocusCapture={event => {
              if (kind === 'standard' || !event.currentTarget.contains(event.target)) return
              focusedRow.current = event.target
              // Keep the last anchor through blur into a portal, just as WindowedRows does.
              setFocusId(event.target.id.slice(listboxId.length + 1))
            }}
            onBlurCapture={() => { focusedRow.current = null }} onWheel={event => event.stopPropagation()}>
            {kind === 'labels' && <>{labelOptions()}{canCreateLabel && <button data-i18n-ignore type="button" className="property-command-create" role="option" aria-label={`${createLabelText}: ${createName}`} onClick={createLabel}><Plus size={15}/><span data-i18n-ignore>{createLabelText}: <strong data-i18n-ignore>"{createName}"</strong></span></button>}{showLabelCreateHint && <div aria-disabled="true" className="property-command-create-hint" data-i18n-ignore role="option"><Plus size={16}/><span>{emptyLabel}</span></div>}</>}
            {kind === 'project' && <>{rows(noProject, optionRow)}{rows(selectedProjects, optionRow)}{otherProjects.length > 0 && <div className="property-command-group">{teamName ? t('Projects in {team} team').replace('{team}', () => teamName) : t('Projects')}</div>}{rows(otherProjects, optionRow)}{onCreate&&<><div className="property-command-group">{t('New project')}</div><button type="button" className="property-command-create" role="option" aria-label={t('Create new project…')} onClick={()=>{setOpen(false);void onCreate('')}}><Plus size={15}/><span>{t('Create new project…')}</span></button></>}</>}
            {kind === 'milestone' && <>{rows(command.filteredOptions, optionRow)}{canCreateMilestone&&<><div className="property-command-group">{t('New project milestone')}</div><button type="button" className="property-command-create" role="option" aria-label={t('Create new milestone…')} onClick={createMilestone}><Plus size={15}/><span>{t('Create new milestone…')}</span></button></>}</>}
            {kind === 'standard' && groupOptionSections(command.filteredOptions).map(section => { const guides = treeGuideLevels(section.options.map(option => option.indent ?? 0)); return <div className="property-command-section" data-unlabelled={!section.label || undefined} key={section.id} style={{ '--property-option-count': section.options.length } as CSSProperties}>{section.label && <div className="property-command-group">{t(section.label)}</div>}{section.options.map((option, index) => <CommandOption rowIndex={index} treeThrough={guides[index]} key={option.id || 'none'} option={option} active={option.id === command.activeId} checked={command.isSelected(option.id)} listboxId={listboxId} icon={iconFor(label)} multi={multiple} submenuOpen={openSubmenuId === option.id} onSubmenuOpenChange={next => setOpenSubmenuId(next ? option.id : undefined)} onSubmenuChosen={() => setOpen(false)} onChoose={() => command.choose(option)} onActive={() => { if (openSubmenuId && openSubmenuId !== option.id) setOpenSubmenuId(undefined); command.setActiveId(option.id) }}/>)}</div> }) }
            {createRow}
            {!(kind === 'labels' ? labelRowCount : command.filteredOptions.length) && !canCreateLabel && !canCreateMilestone && !canCreateStandard && !showLabelCreateHint && <div className="core-property-empty">{t(emptyLabel ?? 'No results')}</div>}
          </div>}
        </div>
  if (embedded) return <Tooltip.Provider delayDuration={450} skipDelayDuration={400}>{content}</Tooltip.Provider>
  if (phone && !phonePopover) return <>{customTrigger
    ? customTrigger({ open, activeTrigger, openMenu: triggerId => { setActiveTrigger(triggerId); setOpen(true) } })
    : <span className="phone-property-trigger" onClick={() => { if (!disabled) setOpen(true) }}>{triggerButton}</span>}
    <PhoneMenu heading={menuContext ? t(menuContext) : sheetRecord ? <><span className="phone-menu-context-key">{sheetRecord.key} ⋅</span> {sheetRecord.title}</> : true} open={open} onOpenChange={setOpen} label={sheetLabel} className={`property-command-surface property-command-${kind}${phoneSurfaceClassName ? ` ${phoneSurfaceClassName}` : ''}`}>
      {content}
    </PhoneMenu>
  </>
  const renderMenu = (button: ReactElement) => {
    const popoverTrigger = <Popover.Trigger asChild>{button}</Popover.Trigger>
    const menuTrigger = customTrigger
      ? <Popover.Anchor asChild>{customTrigger({ open, activeTrigger, openMenu: triggerId => { setActiveTrigger(triggerId); setHoverOpen(false); setOpen(true) } })}</Popover.Anchor>
      : tooltipContent ? <Tooltip.Trigger asChild onPointerDown={onPreviewEnd ? press : undefined} onFocus={() => {
          // A cancelled press can leave the tooltip waiting for a pointerup.
          if (onPreviewEnd && !pressing.current && !open) setHoverOpen(true)
        }}>{popoverTrigger}</Tooltip.Trigger> : popoverTrigger
    return <TooltipProviderFallback><Tooltip.Root open={Boolean(tooltipContent) && !open && hoverOpen} onOpenChange={setHoverOpen}><Popover.Root open={open} onOpenChange={next => { setOpen(next); if (next) setHoverOpen(false); else { setActiveTrigger(undefined); setOpenLabelGroupId(undefined); setOpenSubmenuId(undefined) } }}>
      {menuTrigger}
      <Popover.Portal>
        <Popover.Content onEscapeKeyDown={kind === 'labels' ? restoreRow : undefined} onCloseAutoFocus={onPreviewEnd ? () => setTimeout(releasePreview, 0) : undefined} ref={tree || roundWidth || opening.trackList ? setTreeSurface : undefined} data-flow-motion="floating" className={`property-command-surface property-command-${kind}${labelGroupId ? ' is-label-group' : ''}${tree ? ' is-tree' : ''}${tree === 'check' ? ' is-tree-check' : ''}${surfaceClassName ? ` ${surfaceClassName}` : ''}`} role="dialog" aria-label={t('Change {label}').replace('{label}', () => t(label))} align={align} alignOffset={alignOffset} side={side} sideOffset={4} collisionPadding={10} onClick={event => event.stopPropagation()} onOpenAutoFocus={event => event.preventDefault()}>
          {content}
        </Popover.Content>
      </Popover.Portal>
    </Popover.Root>{tooltipContent&&<Tooltip.Portal><Tooltip.Content ref={hoverSurface} data-flow-motion="tooltip" className={plainTooltip ? 'flow-tooltip-content' : hoverClassName ?? 'property-hover-tooltip'} side={hoverPlacement === 'above' ? 'top' : plainTooltip || hoverPlacement === 'below' ? 'bottom' : 'left'} align="center" sideOffset={plainTooltip || personCard || hoverPlacement === 'above' || hoverPlacement === 'below' ? 8 : 6} collisionPadding={8} onClick={event => event.stopPropagation()}>{tooltipContent}</Tooltip.Content></Tooltip.Portal>}</Tooltip.Root></TooltipProviderFallback>
  }
  return !customTrigger && typeof sourceOptions === 'function'
    ? <DeferredMenu trigger={triggerButton} open={open} onFirstClick={kind === 'labels' && !tooltipContent ? () => setOpen(true) : undefined}>{renderMenu}</DeferredMenu>
    : renderMenu(triggerButton)
}

function VirtualStandardOptions({ createRow, navigation, query, openSubmenuId, setOpenSubmenuId, close, options, activeId, selected, label, multiple, listboxId, onChoose, onActive }: {
  createRow: ReactElement | null; navigation: number; query: string; openSubmenuId?: string; setOpenSubmenuId: (id?: string) => void; close: () => void
  options: PropertyOption[]; activeId?: string; selected: Set<string>; label: string; multiple: boolean; listboxId: string; onChoose: (option: PropertyOption) => void; onActive: (id: string) => void
}) {
  const { t } = useI18n()
  const phone = usePhoneLayout()
  const ref = useRef<VirtuosoHandle>(null)
  const sections = useMemo(() => groupOptionSections(options), [options])
  const hasCreate = Boolean(createRow)
  const rows = useMemo(() => {
    let number = 0
    const items = sections.flatMap(section => {
      const guides = treeGuideLevels(section.options.map(option => option.indent ?? 0))
      const heading = { key: `header:${section.id}`, heading: section.label ?? '', option: undefined, through: undefined, position: undefined }
      return [...(section.label ? [heading] : []), ...section.options.map((option, index) => ({
        key: `option:${option.id}`, heading: '', option, through: guides[index],
        position: { 'aria-posinset': ++number, 'aria-setsize': options.length + Number(hasCreate) },
      }))]
    })
    if (hasCreate) items.push({ key: 'create', heading: '', option: undefined, through: undefined, position: undefined })
    return items
  }, [sections, options.length, hasCreate])
  const indices = useMemo(() => new Map(rows.flatMap((row, index) => row.option ? [[row.option.id, index] as const] : [])), [rows])
  const activeIndex = activeId === undefined ? 0 : indices.get(activeId) ?? 0
  const reveal = useStableCallback(() => {
    if (activeId !== undefined) ref.current?.scrollIntoView({ index: activeIndex })
  })
  useEffect(reveal, [reveal, navigation, query])
  return <Virtuoso ref={ref} id={listboxId} role="listbox" aria-label={label} aria-multiselectable={multiple || undefined} className="property-command-options virtual-property-options" data={rows} fixedItemHeight={phone ? undefined : 32} defaultItemHeight={phone ? 46 : 32} initialTopMostItemIndex={activeIndex} increaseViewportBy={64} computeItemKey={(_index, row) => row.key} style={{height:Math.min(phone ? 369 : 319, rows.length*(phone ? 46 : 32))}} itemContent={(_index,row) => row.key === 'create' ? createRow : row.option ? <CommandOption position={row.position} option={row.option} submenuOpen={openSubmenuId === row.option.id} onSubmenuOpenChange={next => setOpenSubmenuId(next ? row.option?.id : undefined)} onSubmenuChosen={close} treeThrough={row.through} active={row.option.id===activeId} checked={selected.has(row.option.id)} listboxId={listboxId} icon={iconFor(label)} multi={multiple} onChoose={()=>onChoose(row.option!)} onActive={()=>onActive(row.option!.id)}/> : <div className="property-command-group" style={{height:phone ? 30 : 32}}>{t(row.heading)}</div>}/>
}

function blockClosingKeys(event: KeyboardEvent) {
  event.preventDefault()
  event.stopPropagation()
}

function LabelGroupOption({ returnToSearch, group, active, open, selectedIds, listboxId, onOpenChange, onChoose, onToggle, onClear, onCreate }: { returnToSearch: () => void; group: LabelMenuGroup; active: boolean; open: boolean; selectedIds: Set<string>; listboxId: string; onOpenChange: (open: boolean) => void; onChoose: (option: PropertyOption) => void; onToggle: (option: PropertyOption) => void; onClear: () => void; onCreate?: (name: string) => void }) {
  const escape = (event: KeyboardEvent | globalThis.KeyboardEvent) => {
    event.preventDefault()
    // During exit the group still receives document events before the parent search.
    if (!open) return
    event.stopPropagation()
    changeOpen(false)
    returnToSearch()
  }
  const [query, setQuery] = useState('')
  const [activeId, setActiveId] = useState<string>()
  const inputRef = useRef<HTMLInputElement>(null)
  const openTimer = useRef<ReturnType<typeof setTimeout> | undefined>(undefined)
  const [trigger, setTrigger] = useState<HTMLButtonElement | null>(null)
  const [content, setContent] = useState<HTMLDivElement | null>(null)
  // Phones replace the label list with the group's labels (a search field named after the group, then its labels), as in the reference,
  // instead of opening a side menu off-screen.
  const phone = usePhoneSubmenuLevel(open, trigger, content)
  const { t } = useI18n()
  const createName = query.trim()
  const canCreate = Boolean(onCreate && createName && !group.options.some(option => option.label.toLocaleLowerCase() === createName.toLocaleLowerCase()))
  const filtered = createName ? group.options.filter(option => option.label.toLocaleLowerCase().includes(createName.toLocaleLowerCase())) : group.options
  const enabled = filtered.filter(option => !option.disabled)
  // Retain the last match ID until new input, even when no enabled choices remain.
  if (open && enabled.length && !enabled.some(option => option.id === activeId)) setActiveId(enabled[0].id)
  useEffect(() => () => { if (openTimer.current) clearTimeout(openTimer.current) }, [])
  const changeOpen = (next: boolean) => {
    cancelHoverOpen()
    onOpenChange(next)
    if (!next) return
    setQuery('')
    setActiveId(group.options.find(option => selectedIds.has(option.id))?.id ?? group.options[0]?.id)
    focusNextFrame(() => inputRef.current)
  }
  // Choosing a label of a single-select group closes the whole picker, as in the reference; a multi-select group toggles
  // the label and stays open.
  const choose = (option: PropertyOption) => { if (group.multiSelect) { onToggle(option); return } onOpenChange(false); onChoose(option) }
  const openFromHover = () => {
    if (phone || open || openTimer.current) return
    openTimer.current = setTimeout(() => { openTimer.current = undefined; changeOpen(true) }, 300)
  }
  const cancelHoverOpen = () => {
    if (openTimer.current) { clearTimeout(openTimer.current); openTimer.current = undefined }
  }
  const onKeyDown = (event: KeyboardEvent<HTMLDivElement>) => {
    if (event.nativeEvent.isComposing) return
    if (event.key === 'Escape') return escape(event)
    if (event.key === 'ArrowDown' || event.key === 'ArrowUp') {
      event.preventDefault()
      const current = enabled.findIndex(option => option.id === activeId)
      const offset = event.key === 'ArrowDown' ? 1 : -1
      const next = current < 0 ? (offset > 0 ? 0 : enabled.length - 1) : (current + offset + enabled.length) % enabled.length
      if (enabled[next]) {
        inputRef.current?.focus({ preventScroll: true })
        setActiveId(enabled[next].id)
      }
      return
    }
    if (event.key === 'Enter') {
      if (event.target instanceof HTMLButtonElement) return
      event.preventDefault()
      const option = enabled.find(item => item.id === activeId)
      if (option) choose(option)
      else if (activeId === undefined && !filtered.length && canCreate) onCreate?.(createName)
    }
  }
  return <Popover.Root open={open} onOpenChange={changeOpen}><Popover.Anchor asChild><button ref={setTrigger} id={`${listboxId}-group:${group.id}`} type="button" className="property-command-label-group-option" role="option" aria-label={group.detail ? `${group.label} ${group.detail}` : group.label} aria-selected={active || open} aria-checked={group.checked} aria-haspopup="listbox" aria-expanded={open} onPointerEnter={openFromHover} onPointerLeave={cancelHoverOpen} onFocus={() => { if (!phone) changeOpen(true) }} onClick={() => changeOpen(true)}>
    <span className="property-command-option-background"/>{group.checked && <span className="property-command-checkbox" onPointerDown={event => event.preventDefault()} onClick={event => { event.stopPropagation(); cancelHoverOpen(); onOpenChange(false); onClear() }}><CheckboxMark/></span>}<span className="property-command-icon"><LabelGroupIcon color={group.color ?? group.options[0]?.color ?? 'currentColor'} size={16}/></span><span className="property-command-group-copy"><span className="property-command-label" data-i18n-ignore>{group.label}</span>{group.detail && <span className="property-command-group-detail" data-i18n-ignore>{group.detail}</span>}</span><span className="property-command-group-chevron"><SubmenuChevron/></span>
  </button></Popover.Anchor><Popover.Portal><Popover.Content ref={setContent} data-flow-motion="floating" data-phone-submenu={phone ? '' : undefined} className="property-command-label-submenu" side="right" align="start" alignOffset={-6} sideOffset={-2} collisionPadding={10} onClick={event => event.stopPropagation()} onOpenAutoFocus={event => event.preventDefault()} onEscapeKeyDown={event => { if (!event.isComposing) escape(event) }} onCloseAutoFocus={event => { if (phone) event.preventDefault() }} onInteractOutside={event => { if (phone && event.target instanceof Node && trigger?.contains(event.target)) event.preventDefault() }}><div onKeyDownCapture={open ? undefined : blockClosingKeys} onKeyDown={onKeyDown}><div className="property-command-search"><input ref={inputRef} value={query} onChange={event=>{setQuery(event.target.value);const normalized=event.target.value.trim().toLocaleLowerCase();setActiveId(group.options.find(option=>option.label.toLocaleLowerCase().includes(normalized))?.id)}} aria-label={group.label} placeholder={group.label} autoComplete="off" spellCheck={false}/></div><div className="property-command-options" role="listbox" aria-label={group.label}>{filtered.map(option => <CommandOption key={option.id} option={option} active={option.id === activeId} checked={selectedIds.has(option.id)} multi={group.multiSelect} listboxId={`${listboxId}-${group.id}`} icon={<LabelIcon size={14}/>} onChoose={() => choose(option)} onActive={() => setActiveId(option.id)}/>)}{canCreate&&<button type="button" className="property-command-create" role="option" aria-label={`${t('Create label in group')} "${group.label}": "${createName}"`} onClick={() => onCreate?.(createName)}><Plus size={15}/><span data-i18n-ignore>{t('Create label in group')} "{group.label}": <strong data-i18n-ignore>"{createName}"</strong></span></button>}{!filtered.length&&!canCreate&&<div className="core-property-empty">{t('No results')}</div>}</div></div></Popover.Content></Popover.Portal></Popover.Root>
}

// Keep option fields separate so refreshing counts only redraws changed choices.
const LabelChoice = memo(function LabelChoice({ groupName, active, checked, listboxId, menuLabel, choose, activate, ...option }: PropertyOption & {
  groupName?: 'detail' | 'path'
  active: boolean
  checked: boolean
  listboxId: string
  menuLabel: string
  choose: (option: PropertyOption) => void
  activate: (id: string) => void
}) {
  return <CommandOption option={option} groupName={groupName} active={active} checked={checked} labelHover listboxId={listboxId} icon={iconFor(menuLabel)} multi onChoose={() => choose(option)} onActive={() => activate(option.id)}/>
})

type OptionPosition = { 'aria-posinset': number; 'aria-setsize': number }

function CommandOption({ option, position, active, checked, icon, groupName, labelHover = false, listboxId, multi = false, rowIndex, submenuOpen = false, treeThrough, onSubmenuOpenChange, onSubmenuChosen, onChoose, onActive }: { option: PropertyOption; position?: OptionPosition; active: boolean; checked: boolean; icon: ReactNode; groupName?: 'detail' | 'path'; labelHover?: boolean; listboxId: string; multi?: boolean; rowIndex?: number; treeThrough?: number[]; submenuOpen?: boolean; onSubmenuOpenChange?: (open: boolean) => void; onSubmenuChosen?: () => void; onChoose: () => void; onActive: () => void }) {
  const { t } = useI18n()
  const phone = usePhoneLayout()
  if (option.renderRow) option = { ...option.renderRow(), ...option }
  if (option.dotClassName && option.color) {
    option = { ...option, icon: <i className={option.dotClassName} style={{ backgroundColor: option.color }}/> }
  }
  const person = option.person
  if (person) option = { ...option, icon: <span aria-hidden="true">{option.icon ?? <UserAvatar className="people-menu-avatar" avatarUrl={person.avatarUrl} name={person.displayName || ('label' in person ? person.label : undefined) || person.name || person.id} userId={person.id}/>}</span>, hoverContent: option.hoverContent ?? <PersonInfo person={person}/>, hoverClassName: option.hoverClassName ?? 'person-info-surface' }
  if (option.submenu) {
    const submenuRow = <OptionSubmenuRow position={position} option={option} submenu={option.submenu} active={active} checked={checked} listboxId={listboxId} multi={multi} treeThrough={treeThrough} open={submenuOpen} onOpenChange={next => onSubmenuOpenChange?.(next)} onChosen={onSubmenuChosen} onActive={onActive}/>
    return option.hoverContent && !phone ? <OptionHover besideMenu={option.hoverBesideMenu} className={option.hoverClassName} content={option.hoverContent} suppressed={submenuOpen}>{submenuRow}</OptionHover> : submenuRow
  }
  const indent = option.indent ?? 0
  const row = <button {...position} aria-label={option.ariaLabel} aria-disabled={option.disabled || undefined} data-indent={indent || undefined} style={indent || rowIndex !== undefined ? { '--option-indent': indent || undefined, '--property-option-index': rowIndex } as CSSProperties : undefined} disabled={option.disabled} id={`${listboxId}-${option.id || 'none'}`} role="option" type="button" aria-selected={active} aria-checked={checked} onPointerMove={onActive} onFocus={onActive} onClick={onChoose}>
    <span className="property-command-option-background"/>{multi && !option.action && <span className="property-command-checkbox">{checked && <CheckboxMark/>}</span>}{indent > 0 && <TreeElbow through={treeThrough}/>}<span className="property-command-icon">{option.icon ?? (option.color ? <i className="option-dot" style={{ background: option.color }}/> : icon)}</span>{(() => { const name = <span className="property-command-label" data-i18n-ignore={option.i18nIgnore || undefined}>{option.labelContent ?? (option.i18nIgnore ? option.label : t(option.label))}</span>
      // A label of a group names the group: after it (a frequently used label) or before it as "Group › Label" (a search result).
      if (!groupName || !option.groupLabel) return name
      return groupName === 'detail'
        ? <span className="property-command-group-copy">{name}<span className="property-command-group-detail" data-i18n-ignore>{option.groupLabel}</span></span>
        : <span className="property-command-group-copy is-path"><span className="property-command-group-path" data-i18n-ignore>{option.groupLabel}</span><span className="property-command-path-chevron" aria-hidden="true"><svg width="5" height="9" viewBox="0 0 5 9"><path d="M1 1.25 3.75 4.5 1 7.75" fill="none" stroke="currentColor" strokeLinecap="round" strokeLinejoin="round" strokeWidth="1.25"/></svg></span>{name}</span>
    })()}{!multi && checked && <span className="property-command-check"><FlowGlyph name="check" width={16} height={16}/></span>}{option.end && <span className="property-command-option-end" data-i18n-ignore={option.i18nIgnore || undefined}>{option.i18nIgnore ? option.end : t(option.end)}</span>}{option.shortcut && <kbd>{option.shortcut}</kbd>}
  </button>
  // A touch focus must not open a desktop hover card over the next tap target.
  if (phone) return row
  if (option.hoverContent) return <OptionHover besideMenu={option.hoverBesideMenu} className={option.hoverClassName} content={option.hoverContent}>{row}</OptionHover>
  return labelHover && option.color ? <LabelHoverPreview label={{ name: option.label, color: option.color, description: option.description, issueCount: option.issueCount, scope: option.scope, resourceType: option.resourceType }}>{row}</LabelHoverPreview> : row
}

/** A row that opens a single-select submenu to its right on hover, click or ArrowRight. */
function OptionSubmenuRow({ option, position, submenu, active, checked, listboxId, multi, treeThrough, open, onOpenChange, onChosen, onActive }: { option: PropertyOption; position?: OptionPosition; submenu: PropertyOptionSubmenu; active: boolean; checked: boolean; listboxId: string; multi: boolean; treeThrough?: number[]; open: boolean; onOpenChange: (open: boolean) => void; onChosen?: () => void; onActive: () => void }) {
  const { t } = useI18n()
  const [query, setQuery] = useState('')
  const [activeId, setActiveId] = useState<string>()
  const inputRef = useRef<HTMLInputElement>(null)
  const listRef = useRef<HTMLDivElement>(null)
  const openTimer = useRef<ReturnType<typeof setTimeout> | undefined>(undefined)
  const normalized = query.trim().toLocaleLowerCase()
  const filtered = normalized ? submenu.options.filter(item => `${item.label} ${item.keywords ?? ''}`.toLocaleLowerCase().includes(normalized)) : submenu.options
  useEffect(() => () => { if (openTimer.current) clearTimeout(openTimer.current) }, [])
  useEffect(() => {
    if (!open) return
    setQuery('')
    setActiveId(submenu.selectedId || submenu.options[0]?.id)
    return focusNextFrame(() => submenu.bare ? listRef.current : inputRef.current)
    // Opening resets the search and highlights the current choice.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open])
  const choose = (item: PropertyOption) => { onOpenChange(false); onChosen?.(); submenu.onChoose(item.id) }
  const openFromHover = () => {
    onActive()
    if (open || openTimer.current) return
    openTimer.current = setTimeout(() => { openTimer.current = undefined; onOpenChange(true) }, 300)
  }
  const cancelHoverOpen = () => { if (openTimer.current) { clearTimeout(openTimer.current); openTimer.current = undefined } }
  const onKeyDown = (event: KeyboardEvent<HTMLDivElement>) => {
    if (event.nativeEvent.isComposing) return
    if (event.key === 'Escape' || (event.key === 'ArrowLeft' && !query)) { event.preventDefault(); event.stopPropagation(); onOpenChange(false); return }
    if (event.key === 'ArrowDown' || event.key === 'ArrowUp') {
      event.preventDefault()
      const current = filtered.findIndex(item => item.id === activeId)
      const offset = event.key === 'ArrowDown' ? 1 : -1
      const next = current < 0 ? (offset > 0 ? 0 : filtered.length - 1) : (current + offset + filtered.length) % filtered.length
      if (filtered[next]) setActiveId(filtered[next].id)
      return
    }
    if (event.key === 'Enter') {
      const item = filtered.find(candidate => candidate.id === activeId) ?? filtered[0]
      if (item) { event.preventDefault(); choose(item) }
    }
  }
  return <Popover.Root open={open} onOpenChange={onOpenChange}>
    <Popover.Anchor asChild><button {...position} aria-checked={checked} aria-expanded={open} aria-haspopup="listbox" aria-selected={active} className="has-submenu" data-indent={option.indent || undefined} style={option.indent ? { '--option-indent': option.indent } as CSSProperties : undefined} id={`${listboxId}-${option.id}`} role="option" type="button" onClick={() => onOpenChange(true)} onFocus={onActive} onPointerEnter={openFromHover} onPointerLeave={cancelHoverOpen} onPointerMove={onActive}>
      <span className="property-command-option-background"/>{multi && <span className="property-command-checkbox is-locked">{checked && <CheckboxMark/>}</span>}{Boolean(option.indent) && <TreeElbow through={treeThrough}/>}<span className="property-command-icon">{option.icon}</span><span className="property-command-label" data-i18n-ignore={option.i18nIgnore || undefined}>{option.labelContent ?? (option.i18nIgnore ? option.label : t(option.label))}</span>{submenu.bare ? <span aria-hidden="true" className="property-command-submenu-caret">▶</span> : <ChevronRight className="property-command-group-chevron" size={13}/>}
    </button></Popover.Anchor>
    <Popover.Portal><Popover.Content data-flow-motion="floating" className={`property-command-surface ${submenu.bare ? 'property-command-bare-submenu' : 'property-command-option-submenu'}${submenu.className ? ` ${submenu.className}` : ''}`} side="right" align="start" alignOffset={submenu.bare ? -6 : -67} sideOffset={-2} collisionPadding={10} onClick={event => event.stopPropagation()} onOpenAutoFocus={event => event.preventDefault()} role="dialog" aria-label={submenu.placeholder}>
      <div onKeyDown={onKeyDown}>
        {!submenu.bare && <div className="property-command-search"><input ref={inputRef} value={query} onChange={event => { setQuery(event.target.value); const next = event.target.value.trim().toLocaleLowerCase(); setActiveId(submenu.options.find(item => `${item.label} ${item.keywords ?? ''}`.toLocaleLowerCase().includes(next))?.id) }} aria-label={submenu.placeholder} placeholder={submenu.placeholder} autoComplete="off" spellCheck={false}/></div>}
        <div ref={listRef} tabIndex={submenu.bare ? -1 : undefined} className="property-command-options" role="listbox" aria-label={submenu.heading} aria-activedescendant={submenu.bare && activeId !== undefined ? `${listboxId}-submenu-${activeId || 'none'}` : undefined}>
          {!submenu.bare && filtered.length > 0 && <div className="property-command-group">{t(submenu.heading)}</div>}
          {filtered.map(item => <CommandOption key={item.id} option={item} active={item.id === activeId} checked={item.id === submenu.selectedId} listboxId={`${listboxId}-submenu`} icon={null} onChoose={() => choose(item)} onActive={() => setActiveId(item.id)}/>)}
          {!filtered.length && <div className="core-property-empty">{t('No results')}</div>}
        </div>
      </div>
    </Popover.Content></Popover.Portal>
  </Popover.Root>
}

/** The reference app's gap between a menu and a hover card opened beside it (the project teams picker's team card). */
const BESIDE_MENU_GAP = 5

/** The reference app's tree elbow tying a sub-item to its parent row: a 1x8 line down from the row's top edge,
 *  then the 10x9 curve from y7 toward the icon. `through` lists the levels (from `treeGuideLevels`) whose guide
 *  runs the full row height because a later sibling follows: the row's own level unless it is the last child, and
 *  each ancestor level whose ancestor still has a later sibling. */
export function TreeElbow({ through = [] }: { through?: number[] }) {
  return <>
    <svg aria-hidden="true" className="property-command-tree-elbow" width="10" height="16" viewBox="0 0 10 16"><path d="M0 0h1v8H0z"/><path transform="translate(0 7)" d={TREE_CURVE_PATH}/></svg>
    {through.map(level => <i aria-hidden="true" className="property-command-tree-line" key={level} style={{ '--tree-level': level } as CSSProperties}/>)}
  </>
}

const TREE_CURVE_PATH = 'M0 0h1v1c0 2.5 2.212 3.546 2.212 3.546L9.737 8.06c.568.306.094 1.186-.474.88l-6.48-3.488S0 4 0 1V0Z'

/** The elbow's 10x9 curve on its own, for trees that draw their vertical line separately (Settings › Teams). */
export function TreeCurve({ className, style }: { className?: string; style?: CSSProperties }) {
  return <svg aria-hidden="true" className={className} style={style} width="10" height="9" viewBox="0 0 10 9"><path d={TREE_CURVE_PATH}/></svg>
}

function OptionHover({ children, besideMenu = false, className, content, suppressed = false }: { children: ReactNode; besideMenu?: boolean; className?: string; content: ReactNode; suppressed?: boolean }) {
  const anchorRef = useRef<HTMLSpanElement>(null)
  const cardRef = useRef<HTMLDivElement>(null)
  const hideTimer = useRef<ReturnType<typeof setTimeout> | undefined>(undefined)
  const showTimer = useRef<ReturnType<typeof setTimeout> | undefined>(undefined)
  const [open, setOpen] = useState(false)
  const [position, setPosition] = useState({ left: 0, top: 0 })
  const showNow = () => {
    if (showTimer.current) clearTimeout(showTimer.current)
    if (hideTimer.current) clearTimeout(hideTimer.current)
    const rect = anchorRef.current?.getBoundingClientRect()
    if (rect) {
      const estimatedWidth = className?.includes('person-info-surface') ? 300 : className?.includes('lp-new-project-person-hover') ? 278 : 198
      const left = rect.right + estimatedWidth + 6 > window.innerWidth - 8 ? Math.max(8, rect.left - estimatedWidth - 6) : rect.right + 6
      setPosition({ left, top: rect.top })
    }
    setOpen(true)
  }
  const show = () => {
    if (showTimer.current) clearTimeout(showTimer.current)
    showTimer.current = setTimeout(() => { showTimer.current = undefined; showNow() }, 450)
  }
  const hide = () => {
    if (showTimer.current) clearTimeout(showTimer.current)
    if (hideTimer.current) clearTimeout(hideTimer.current)
    hideTimer.current = setTimeout(() => setOpen(false), 100)
  }
  useLayoutEffect(() => {
    if (!open) return
    const updatePosition = () => {
      const anchor = anchorRef.current?.getBoundingClientRect()
      const card = cardRef.current?.getBoundingClientRect()
      if (!anchor || !card || !card.width || !card.height) return
      const padding = 8
      const gap = 6
      let left = anchor.right + gap
      let top = anchor.top
      if (besideMenu) {
        // To the left of the whole menu, 5px from it with its 0.5px border just above the row; the right side only
        // when there is no room.
        const menu = anchorRef.current?.closest('.property-command-surface')?.getBoundingClientRect() ?? anchor
        left = menu.left - card.width - BESIDE_MENU_GAP
        if (left < padding) left = menu.right + BESIDE_MENU_GAP
        top = anchor.top - 0.5
      } else if (left + card.width > window.innerWidth - padding) left = anchor.left - card.width - gap
      left = Math.max(padding, Math.min(left, window.innerWidth - card.width - padding))
      top = Math.max(padding, Math.min(top, window.innerHeight - card.height - padding))
      setPosition({ left, top })
    }
    const frame = requestAnimationFrame(updatePosition)
    window.addEventListener('resize', updatePosition)
    return () => {
      cancelAnimationFrame(frame)
      window.removeEventListener('resize', updatePosition)
    }
  }, [open, besideMenu])
  useEffect(() => () => {
    if (hideTimer.current) clearTimeout(hideTimer.current)
    if (showTimer.current) clearTimeout(showTimer.current)
  }, [])
  return <>
    <span className="property-option-hover-trigger" onBlur={hide} onFocus={showNow} onPointerEnter={show} onPointerLeave={hide} ref={anchorRef} role="presentation">{children}</span>
    {open && !suppressed && createPortal(<div className={`property-option-hover-card ${className ?? 'property-rich-hover'}`} onPointerEnter={showNow} onPointerLeave={hide} ref={cardRef} role="tooltip" style={{ left: position.left, top: position.top }}>{content}</div>, document.body)}
  </>
}

function iconFor(label: string) {
  if (label === 'Priority') return <PriorityIcon priority={0} size={14}/>
  if (label === 'Assignee') return <NoAssigneeIcon size={14}/>
  if (label === 'Labels') return <LabelIcon size={14}/>
  if (label === 'Project') return <ProjectIcon size={14}/>
  return <Layers3 size={14}/>
}

function SearchShortcut({ value }: { value: string }) {
  const { t } = useI18n()
  const sequence = value.match(/^(.+?)(?:,)?\s+then\s+(.+)$/i)
  if (!sequence) {
    // Modifier combos ("⇧ E", "Shift P") render one keycap per key.
    const keys = value.split(/\s+/).map(key => key === 'Shift' ? '⇧' : key)
    return keys.length > 1 ? <span className="property-command-search-shortcut">{keys.map((key, index) => <kbd key={index}>{key}</kbd>)}</span> : <kbd>{value}</kbd>
  }
  return <span className="property-command-search-shortcut"><kbd>{sequence[1]}</kbd><span>{t('then')}</span><kbd>{sequence[2]}</kbd></span>
}
