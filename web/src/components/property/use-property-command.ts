import { focusNextFrame, watchReloadFocus } from '@/components/ui/focus-next-frame'
import { createContext, useCallback, useEffect, useMemo, useReducer, useRef, useState, type KeyboardEvent } from 'react'
import { directoryPerson, isPeopleProperty, personMatchesQuery, type PersonIdentity } from '@/lib/people'
import { matchesSearch } from '@/lib/search-match'
import { useOptionalTranslate } from '@/i18n/i18n'
import { usePeopleDirectory } from './people-context'

type RowMenuState = { label: string; triggerId?: string; query: string; activeId?: string }
export type RowMenuMoves = Map<string, RowMenuState>
type MenuTarget = { id: string; moves: RowMenuMoves }
export const RowMenuContext = createContext<(MenuTarget & { local?: MenuTarget }) | undefined>(undefined)

export function useReloadMenus(scope: string, loading: boolean, pending?: (id: string) => boolean) {
  const live = useMemo(() => ({ id: '', scope, moves: new Map<string, RowMenuState>() }), [scope])
  const [held, setHeld] = useState<typeof live>()
  if (loading && !held && live.moves.size) setHeld({ ...live, moves: new Map(live.moves) })
  useEffect(() => held ? watchReloadFocus(() => setHeld(undefined), 'body,[data-row-focus-fallback]') : undefined, [held])
  useEffect(() => {
    if (!loading && held) queueMicrotask(() => {
      if (held.scope !== scope || !pending || ![...held.moves.keys()].some(pending)) setHeld(undefined)
    })
  }, [loading, held, scope, pending])
  return !loading && held?.scope === scope && document.activeElement?.matches('body,[data-row-focus-fallback]') ? held : live
}
export interface PropertyCommandOption {
  id: string
  label: string
  keywords?: string
  shortcut?: string
  disabled?: boolean
  kind?: string
  person?: PersonIdentity
  searchOnly?: boolean
}

export function usePropertyCommand<T extends PropertyCommandOption>({ transfer, autoFocus = true, highlightOnOpen = true, closeOnSelect = true, keepSelectedVisible = false, pinnedIds, intercept, onOpenChange, onSelect, open, options, resetKey, selectedIds = [], personOptions = false }: {
  transfer?: RowMenuState
  autoFocus?: boolean
  highlightOnOpen?: boolean
  closeOnSelect?: boolean
  keepSelectedVisible?: boolean
  /** Options that stay listed whatever the search says (a "Custom…" row); they are highlighted when nothing else matches. */
  pinnedIds?: string[]
  /** Return true to handle a chosen option yourself (no selection, the menu stays as is). */
  intercept?: (option: T) => boolean
  onOpenChange: (open: boolean) => void
  onSelect: (option: T) => void | Promise<void>
  open: boolean
  options: T[]
  resetKey?: string
  selectedIds?: string[]
  personOptions?: boolean
}) {
  const directory = usePeopleDirectory()
  const t = useOptionalTranslate()
  // Rows show `t(label)` for system options, so a query matches the English and the displayed text.
  const matchesOption = useCallback((option: T, query: string) => {
    const person = option.person ?? (personOptions || isPeopleProperty(option.kind ?? '') ? directoryPerson(directory.users, option.id) : undefined)
    if (person) return personMatchesQuery({ ...person, ...directoryPerson(directory.users, person.id), label: option.label }, query) || matchesSearch(query, [t(option.label)])
    return matchesSearch(query, [option.label, option.keywords], t, { fuzzy: true })
  }, [directory.users, personOptions, t])
  const [query, setQuery] = useState(transfer?.query ?? '')
  // A transferred menu with no valid highlight must wait for an explicit choice.
  const [activeId, setActiveId] = useState<string | null | undefined>(transfer?.activeId)
  const inputRef = useRef<HTMLInputElement>(null)
  // A change to the active ID or its position alone is not a request to scroll.
  const [navigation, navigate] = useReducer((step: number) => step + 1, 0)
  const navigatingFrom = useRef<HTMLButtonElement | null>(null)
  const normalizedQuery = query.trim().toLocaleLowerCase()
  const selectionKey = JSON.stringify(selectedIds)
  const selectedSet = useMemo(() => new Set<string>(JSON.parse(selectionKey)), [selectionKey])
  const pinnedKey = (pinnedIds ?? []).join('\n')
  const pinnedSet = useMemo(() => new Set<string>(pinnedKey ? pinnedKey.split('\n') : []), [pinnedKey])
  const filteredOptions = useMemo(() => options.filter(option => pinnedSet.has(option.id) || ((!option.searchOnly || normalizedQuery.length > 1 || selectedSet.has(option.id)) && (!normalizedQuery || (keepSelectedVisible && selectedSet.has(option.id)) || matchesOption(option, normalizedQuery)))), [keepSelectedVisible, normalizedQuery, options, pinnedSet, selectedSet, matchesOption])

  // Opening (or re-keying) the picker clears the search and highlights the selected option. Compared during render
  // rather than in an effect; the first render counts as a change.
  const [seenOpening, setSeenOpening] = useState<{ autoFocus: boolean; highlightOnOpen: boolean; open: boolean; resetKey?: string }>()
  const openingChanged = !seenOpening || seenOpening.autoFocus !== autoFocus || seenOpening.highlightOnOpen !== highlightOnOpen || seenOpening.open !== open || seenOpening.resetKey !== resetKey
  if (openingChanged) {
    setSeenOpening({ autoFocus, highlightOnOpen, open, resetKey })
    if (open && (seenOpening || !transfer)) {
      setQuery('')
      setActiveId(highlightOnOpen ? options.find(option => selectedIds.includes(option.id) && !option.disabled)?.id ?? options.find(option => !option.disabled && !option.searchOnly)?.id : undefined)
    }
  }
  useEffect(() => {
    if (!open || !autoFocus) return
    return focusNextFrame(() => inputRef.current)
  }, [autoFocus, inputRef, open, resetKey])

  // Fetched options can arrive after opening; preserve the opening selection first.
  if (!openingChanged && open && highlightOnOpen && activeId === undefined) {
    const first = filteredOptions.find(option => selectedSet.has(option.id) && !option.disabled) ?? filteredOptions.find(option => !option.disabled && !option.searchOnly)
    if (first) setActiveId(first.id)
  }

  const choose = (option: T) => {
    if (option.disabled) return
    if (intercept?.(option)) return
    if (closeOnSelect) onOpenChange(false)
    void onSelect(option)
  }
  const move = (offset: number, rows: T[]) => {
    const enabled = rows.filter(option => !option.disabled)
    if (!enabled.length) return
    const current = enabled.findIndex(option => option.id === activeId)
    const next = current < 0 ? (offset > 0 ? 0 : enabled.length - 1) : ((current + offset) % enabled.length + enabled.length) % enabled.length
    navigate()
    setActiveId(enabled[next].id)
  }
  const onKeyDown = (event: KeyboardEvent<HTMLElement>, visibleRows?: T[]) => {
    if (event.nativeEvent.isComposing) return
    const rows = visibleRows ?? filteredOptions
    // Tab gives a button its native Enter action. Arrow navigation can then
    // move the highlight without moving focus, including in lists without a search.
    const target = event.target
    if (target instanceof HTMLButtonElement && target !== navigatingFrom.current) {
      if (event.key === 'Enter') { event.stopPropagation(); return }
      if (['ArrowDown', 'ArrowUp', 'PageDown', 'PageUp', 'Home', 'End'].includes(event.key)) {
        navigatingFrom.current = target
        target.addEventListener('blur', () => { navigatingFrom.current = null }, { once: true })
      }
    }
    if (event.key === 'ArrowDown' || event.key === 'ArrowUp') {
      event.preventDefault()
      move(event.key === 'ArrowDown' ? 1 : -1, rows)
      return
    }
    if (event.key === 'PageDown' || event.key === 'PageUp') {
      event.preventDefault()
      move(event.key === 'PageDown' ? 8 : -8, rows)
      return
    }
    if (event.key === 'Home' || event.key === 'End') {
      const enabled = rows.filter(option => !option.disabled)
      if (enabled.length) { event.preventDefault(); navigate(); setActiveId(enabled[event.key === 'Home' ? 0 : enabled.length - 1].id) }
      return
    }
    if (event.key === 'Enter') {
      const option = rows.find(item => activeId === undefined ? !item.disabled : item.id === activeId)
      if (option) { event.preventDefault(); choose(option) }
      return
    }
    if (event.key === 'Escape') {
      event.preventDefault()
      onOpenChange(false)
      return
    }
    // A digit picks the numbered row only while the search is empty; otherwise it is part of the query ("EMP-1001").
    if (!query && !event.metaKey && !event.ctrlKey && !event.altKey && /^\d$/.test(event.key)) {
      const option = (visibleRows ?? options).find(item => item.shortcut === event.key)
      if (option) { event.preventDefault(); choose(option) }
    }
  }
  function onQueryChange(value: string) {
    setQuery(value)
    const normalized = value.trim().toLocaleLowerCase()
    const matched = options.find(option => !option.disabled && (!option.searchOnly || normalized.length > 1 || selectedSet.has(option.id)) && matchesOption(option, normalized))
    setActiveId((matched ?? options.find(option => !option.disabled && pinnedSet.has(option.id)))?.id)
  }

  return {
    activeId: activeId ?? undefined,
    restoring: !seenOpening && transfer,
    waiting: activeId === null,
    navigation,
    choose,
    filteredOptions,
    inputRef,
    isSelected: (id: string) => selectedSet.has(id),
    onKeyDown,
    onQueryChange,
    query,
    setActiveId,
  }
}
