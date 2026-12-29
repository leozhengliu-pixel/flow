import { DeferredMenu } from '@/components/ui/deferred-menu'
import { focusNextFrame } from '@/components/ui/focus-next-frame'
import * as Popover from '@radix-ui/react-popover'
import { ChevronLeft, ChevronRight, X } from 'lucide-react'
import { useEffect, useMemo, useRef, useState, type KeyboardEvent, type ReactNode, type Ref, type RefObject } from 'react'
import { useI18n, type AppLocale } from '@/i18n/i18n'
import styles from './project-row-menus.module.css'
import { FlowTooltip } from '@/components/ui/tooltip'
import { useCurrentTime, useCurrentTimeMs } from '@/hooks/use-current-time'
import { firstWeekday, useUserPreferences, useWorkspacePreferences, fiscalMonth, fiscalYear, fiscalMonthOffset } from '@/lib/runtime-preferences'
import { parseNaturalDateInput } from '@/lib/natural-date'
import { usePhoneLayout } from '@/hooks/use-phone-layout'

export type DateMode = 'day' | 'month' | 'quarter' | 'half-year' | 'year'
export type DateResolution = 'halfYear' | 'month' | 'quarter' | 'year'
const MODES: { id: DateMode; label: string }[] = [{ id: 'day', label: 'Day' }, { id: 'month', label: 'Month' }, { id: 'quarter', label: 'Quarter' }, { id: 'half-year', label: 'Half-year' }, { id: 'year', label: 'Year' }]
const MONTHS = ['Jan', 'Feb', 'Mar', 'Apr', 'May', 'Jun', 'Jul', 'Aug', 'Sep', 'Oct', 'Nov', 'Dec']

export function ProjectTargetDatePicker({ ariaLabel, buttonClassName = '', children, compactPeriods = false, defaultMode = 'day', displayValue, onChange, resolution, triggerRole = 'button', value }: {
  ariaLabel?: string
  buttonClassName?: string
  children: ReactNode
  compactPeriods?: boolean
  defaultMode?: DateMode
  displayValue?: string
  onChange: (value: string, resolution?: DateResolution) => void
  resolution?: DateResolution
  triggerRole?: 'button' | 'combobox'
  value?: string
}) {
  return <ProjectDatePicker ariaLabel={ariaLabel} buttonClassName={buttonClassName} compactPeriods={compactPeriods} defaultMode={defaultMode} displayValue={displayValue} label="Target date" onChange={onChange} resolution={resolution} triggerRole={triggerRole} value={value}>{children}</ProjectDatePicker>
}

export function ProjectDatePicker({ ariaLabel, buttonClassName = '', children, compactCalendar = false, compactPeriods = false, contentClassName = '', defaultMode = 'day', displayValue: _displayValue, label, max, min, onChange, onOpenChange, portalled = true, resolution, side, align = 'center', triggerRef, triggerRole = 'button', value, open: controlledOpen, externalAnchor, tooltip, tooltipShortcut }: {
  ariaLabel?: string
  buttonClassName?: string
  children: ReactNode
  compactPeriods?: boolean
  compactCalendar?: boolean
  contentClassName?: string
  defaultMode?: DateMode
  displayValue?: string
  label: 'Start date' | 'Target date'
  max?: string
  min?: string
  onChange: (value: string, resolution?: DateResolution) => void
  onOpenChange?: (open: boolean) => void
  portalled?: boolean
  resolution?: DateResolution
  side?: 'top' | 'right' | 'bottom' | 'left'
  align?: 'start' | 'center' | 'end'
  triggerRef?: Ref<HTMLButtonElement>
  triggerRole?: 'button' | 'combobox'
  value?: string
  open?: boolean
  externalAnchor?: RefObject<HTMLElement | null>
  /** Hover tooltip for the trigger; needs a TooltipProvider ancestor. */
  tooltip?: string
  tooltipShortcut?: string
}) {
  const { locale, t } = useI18n()
  const phone = usePhoneLayout()
  const [internalOpen, setOpen] = useState(false)
  const open = controlledOpen ?? internalOpen
  const [mode, setMode] = useState<DateMode>('day')
  const [query, setQuery] = useState('')
  const [cursor, setCursor] = useState(() => parseDate(value) ?? startOfDay(new Date()))
  const selected = useMemo(() => parseDate(value), [value])
  const minDate = parseDate(min)
  const maxDate = parseDate(max)
  const clock = useCurrentTimeMs()
  // Each time the picker opens, or its inputs change while open, it re-seeds its cursor, mode and query (adjusted while rendering).
  const seedKey = open ? [defaultMode, locale, min, resolution, value].join('|') : undefined
  const [seededKey, setSeededKey] = useState<string>()
  if (seedKey !== seededKey) {
    setSeededKey(seedKey)
    if (seedKey !== undefined) {
      const today = startOfDay(new Date(clock))
      const floor = parseDate(min)
      const date = parseDate(value) ?? (floor && floor > today ? floor : today)
      const nextMode = resolution ? resolutionToMode(resolution) : defaultMode
      setCursor(date)
      setMode(nextMode)
      // Like the reference app, an empty picker opens with its suggested date typed in and selected.
      setQuery(formatForMode(date, nextMode, locale))
    }
  }

  const choose = (date: Date, nextResolution?: DateResolution) => {
    onChange(isoDate(date), nextResolution)
    setOpen(false)
    onOpenChange?.(false)
  }
  const clear = () => {
    setQuery('')
    onChange('')
    setOpen(false)
    onOpenChange?.(false)
  }
  const submit = async () => {
    if (!query.trim()) { clear(); return }
    const parsed = await parseNaturalTarget(query, mode, label)
    if (parsed && !isDateDisabled(parsed, minDate, maxDate)) choose(parsed, modeToResolution(mode))
  }
  const selectMode = (nextMode: DateMode) => {
    setMode(nextMode)
    setQuery(formatForMode(cursor, nextMode, locale))
  }
  const onModeKeyDown = (event: KeyboardEvent<HTMLDivElement>) => {
    if (!['ArrowLeft', 'ArrowRight', 'Home', 'End'].includes(event.key)) return
    event.preventDefault()
    const current = MODES.findIndex(item => item.id === mode)
    const next = event.key === 'Home' ? 0 : event.key === 'End' ? MODES.length - 1 : (current + (event.key === 'ArrowRight' ? 1 : -1) + MODES.length) % MODES.length
    selectMode(MODES[next].id)
    const tabs = event.currentTarget
    focusNextFrame(() => tabs.querySelector<HTMLButtonElement>('[role=tab][aria-selected=true]'))
  }

  const content = <Popover.Content data-flow-motion="floating" align={align} className={`${styles.datePicker}${compactPeriods && mode !== 'day' ? ` ${styles.compactPeriods}` : ''}${compactCalendar ? ` ${styles.compactCalendar}` : ''}${contentClassName ? ` ${contentClassName}` : ''}`} collisionPadding={8} onClick={event => event.stopPropagation()} onCloseAutoFocus={compactPeriods && !externalAnchor ? undefined : event => event.preventDefault()} side={phone ? 'bottom' : side ?? (portalled ? 'bottom' : 'right')} sideOffset={4}>
    {!compactCalendar && <label className={styles.dateLabel}>{t(label)}<input autoFocus aria-label={t('Try: May 2027, Q4, 05/20/2027')} onFocus={event => event.currentTarget.select()} onChange={event => setQuery(event.target.value)} onKeyDown={event => { if (event.key === 'Enter' && !event.nativeEvent.isComposing) { event.preventDefault(); void submit() } }} placeholder={t('Try: May 2027, Q4, 05/20/2027')} value={query}/>{value && <button aria-label={t('Clear date')} className={styles.dateClear} onClick={clear} type="button"><X size={14}/></button>}</label>}
    {!compactCalendar && <div aria-label={t('Date precision')} className={styles.dateModes} onKeyDown={onModeKeyDown} role="tablist">{MODES.map(item => <button aria-selected={mode === item.id} key={item.id} onClick={() => selectMode(item.id)} role="tab" tabIndex={mode === item.id ? 0 : -1} type="button">{t(item.label)}</button>)}</div>}
    {compactCalendar || mode === 'day' ? <DayPanel cursor={cursor} locale={locale} max={maxDate} min={minDate} onChangeCursor={setCursor} onChoose={date => choose(date)} selected={selected}/> : <PeriodPanel cursor={cursor} label={label} locale={locale} max={maxDate} min={minDate} mode={mode} onChoose={(date, nextResolution) => choose(date, nextResolution)} selected={selected}/>}
  </Popover.Content>

  const changeOpen = (next: boolean) => { setOpen(next); onOpenChange?.(next) }
  const trigger = <button aria-haspopup="dialog" aria-expanded={open} aria-label={t(ariaLabel ?? `Change project ${label.toLowerCase()}`)} className={`lp-project-property-trigger ${buttonClassName}`} ref={triggerRef} role={triggerRole === 'combobox' ? 'combobox' : undefined} type="button" onKeyDown={event => {
    if (!compactPeriods || open || triggerRole !== 'combobox' || event.key !== 'ArrowDown' || event.nativeEvent.isComposing) return
    event.preventDefault()
    event.stopPropagation()
    changeOpen(true)
  }}>{children}</button>
  const menu = (slot: React.ReactElement) => <Popover.Root open={open} onOpenChange={changeOpen}>
    {externalAnchor ? <Popover.Anchor virtualRef={externalAnchor}/> : <FlowTooltip disabled={open} label={tooltip ? t(tooltip) : undefined} shortcut={tooltipShortcut}><Popover.Trigger asChild>{slot}</Popover.Trigger></FlowTooltip>}
    {portalled ? <Popover.Portal>{content}</Popover.Portal> : content}
  </Popover.Root>
  return compactPeriods && !externalAnchor && !triggerRef && !tooltip
    ? <DeferredMenu trigger={trigger} open={open} onFirstClick={tooltipShortcut ? undefined : () => changeOpen(true)}>{menu}</DeferredMenu>
    : menu(trigger)
}

export function DayPanel({ cursor, locale, max, min, onChangeCursor, onChoose, selected, navigation = true, outsideDays = true }: { cursor: Date; locale: AppLocale; max?: Date; min?: Date; onChangeCursor: (date: Date) => void; onChoose: (date: Date) => void; selected?: Date; navigation?: boolean; outsideDays?: boolean }) {
  const preferences = useUserPreferences()
  const weekStart = firstWeekday(preferences.firstDay, locale)
  const days = useMemo(() => calendarDays(cursor,weekStart), [cursor,weekStart])
  const monthLabel = new Intl.DateTimeFormat(locale, { month: 'long', year: 'numeric' }).format(cursor)
  const labels = locale === 'zh-CN' ? ['日','一','二','三','四','五','六'] : ['Su','Mo','Tu','We','Th','Fr','Sa']
  const weekdays = Array.from({length:7},(_,index)=>labels[(index+weekStart)%7])
  const weekendColumns = Array.from({length:7},(_,index)=>index).filter(index => isWeekend((index+weekStart)%7))
  const today = startOfDay(useCurrentTime())
  return <div className={styles.dayPanel}>
    <header><strong>{monthLabel}</strong>{navigation && <span><button aria-label={locale === 'zh-CN' ? '上个月' : 'Previous month'} onClick={() => onChangeCursor(new Date(cursor.getFullYear(), cursor.getMonth() - 1, 1))} type="button"><ChevronLeft size={14}/></button><button aria-label={locale === 'zh-CN' ? '下个月' : 'Next month'} onClick={() => onChangeCursor(new Date(cursor.getFullYear(), cursor.getMonth() + 1, 1))} type="button"><ChevronRight size={14}/></button></span>}</header>
    <div className={styles.weekdays} data-calendar-weekdays="true">{weekdays.map((day,index) => <span data-weekend={isWeekend((index+weekStart)%7) || undefined} key={day}>{day}</span>)}</div>
    <div aria-label={monthLabel} className={styles.days} role="grid">{weekendColumns.map(column => <span aria-hidden="true" className={styles.weekendColumn} key={`weekend-${column}`} style={{gridColumn:`${column+1} / ${column+2}`}}/>)}{days.map(day => !outsideDays && day.getMonth() !== cursor.getMonth() ? <span aria-hidden="true" key={isoDate(day)}/> : <button aria-label={new Intl.DateTimeFormat(locale, { dateStyle: 'full' }).format(day)} aria-selected={sameDay(day, selected)} className={sameDay(day, selected) ? styles.selectedDate : ''} data-outside={day.getMonth() !== cursor.getMonth()} data-today={sameDay(day, today) || undefined} data-weekend={isWeekend(day.getDay()) || undefined} disabled={isDateDisabled(day, min, max)} key={isoDate(day)} onClick={() => onChoose(day)} role="gridcell" type="button">{day.getDate()}</button>)}</div>
  </div>
}

export function PeriodPanel({ cursor, label, locale, max, min, mode, onChoose, selected, yearLabels = false }: { cursor: Date; label: 'Start date' | 'Target date'; locale: AppLocale; max?: Date; min?: Date; mode: Exclude<DateMode, 'day'>; onChoose: (date: Date, resolution: DateResolution) => void; selected?: Date; yearLabels?: boolean }) {
  useWorkspacePreferences()
  const scrollerRef = useRef<HTMLDivElement>(null)
  const now = useCurrentTime()
  const currentYear = mode === 'month' ? now.getFullYear() : fiscalYear(now)
  const years = Array.from({ length: 10 }, (_, index) => currentYear - 4 + index)
  useEffect(() => {
    const scroller = scrollerRef.current
    const anchor = selected ?? cursor
    const year = mode === 'month' ? anchor.getFullYear() : fiscalYear(anchor)
    const active = scroller?.querySelector<HTMLElement>('[data-selected="true"]') ?? scroller?.querySelector<HTMLElement>(`[data-period-year="${year}"]`)
    if (scroller && active) {
      const section = active.closest<HTMLElement>('section')!
      const target = yearLabels ? section : active
      const top = target.getBoundingClientRect().top - scroller.getBoundingClientRect().top + scroller.scrollTop
      const offset = yearLabels ? mode === 'year' ? section.getBoundingClientRect().height * 2 : 0 : scroller.clientHeight / 2
      scroller.scrollTop = Math.max(0, top - offset)
    }
  }, [cursor, mode, selected, yearLabels])
  return <div className={styles.periodScroller} ref={scrollerRef}>{years.map(year => <section data-period-year={year} key={year}>{!(yearLabels && mode === 'year') && <h3>{year}</h3>}<div className={styles.periodGrid} data-mode={mode}>{(yearLabels && mode === 'year' ? [String(year)] : periodsFor(mode, locale)).map((periodLabel, index) => {
    const date = dateForPeriod(year, mode, index, label)
    const isSelected = periodSelected(selected, year, mode, index)
    return <button className={isSelected ? styles.selectedDate : ''} data-selected={isSelected} disabled={isDateDisabled(date, min, max)} key={periodLabel} onClick={() => onChoose(date, modeToResolution(mode)!)} type="button">{periodLabel}</button>
  })}</div></section>)}</div>
}

function periodsFor(mode: Exclude<DateMode, 'day'>, locale: AppLocale) {
  if (mode === 'month') return locale === 'zh-CN' ? MONTHS.map((_, index) => `${index + 1}月`) : MONTHS
  if (mode === 'quarter') return ['Q1', 'Q2', 'Q3', 'Q4']
  if (mode === 'half-year') return ['H1', 'H2']
  return [locale === 'zh-CN' ? '年末' : 'Year end']
}
function dateForPeriod(year: number, mode: Exclude<DateMode, 'day'>, index: number, label: 'Start date' | 'Target date') {
  const start = label === 'Start date'
  if (mode === 'month') return start ? new Date(year, index, 1) : new Date(year, index + 1, 0)
  if (mode === 'quarter') return start ? new Date(year, fiscalMonth()+index * 3, 1) : new Date(year, fiscalMonth()+(index + 1) * 3, 0)
  if (mode === 'half-year') return start ? new Date(year, fiscalMonth()+index * 6, 1) : new Date(year, fiscalMonth()+(index + 1) * 6, 0)
  return start ? new Date(year, fiscalMonth(), 1) : new Date(year+1, fiscalMonth(), 0)
}
function periodSelected(date: Date | undefined, year: number, mode: Exclude<DateMode, 'day'>, index: number) {
  if (!date || (mode === 'month' ? date.getFullYear() : fiscalYear(date)) !== year) return false
  if (mode === 'month') return date.getMonth() === index
  if (mode === 'quarter') return Math.floor(fiscalMonthOffset(date) / 3) === index
  if (mode === 'half-year') return Math.floor(fiscalMonthOffset(date) / 6) === index
  return true
}
function calendarDays(cursor: Date, weekStart = 1) {
  const first = new Date(cursor.getFullYear(), cursor.getMonth(), 1)
  const start = new Date(first)
  start.setDate(first.getDate() - ((first.getDay() - weekStart + 7) % 7))
  return Array.from({ length: 42 }, (_, index) => new Date(start.getFullYear(), start.getMonth(), start.getDate() + index))
}
async function parseNaturalTarget(input: string, mode: DateMode, label: 'Start date' | 'Target date') {
  const value = input.trim()
  if (!value) return undefined
  const quarter = value.match(/^Q([1-4])(?:\s+(\d{4}))?$/i)
  if (quarter) return dateForPeriod(Number(quarter[2] ?? new Date().getFullYear()), 'quarter', Number(quarter[1]) - 1, label)
  const half = value.match(/^H([12])(?:\s+(\d{4}))?$/i)
  if (half) return dateForPeriod(Number(half[2] ?? new Date().getFullYear()), 'half-year', Number(half[1]) - 1, label)
  if (/^\d{4}$/.test(value)) return dateForPeriod(Number(value), 'year', 0, label)
  const natural = parseNaturalDateInput(value)
  if (!natural) return undefined
  if (mode !== 'day') return dateForPeriod(mode === 'month' ? natural.getFullYear() : fiscalYear(natural), mode, mode === 'month' ? natural.getMonth() : mode === 'quarter' ? Math.floor(fiscalMonthOffset(natural) / 3) : mode === 'half-year' ? Math.floor(fiscalMonthOffset(natural) / 6) : 0, label)
  return startOfDay(natural)
}
function formatForMode(date: Date, mode: DateMode, locale?: AppLocale) {
  const month = String(date.getMonth() + 1).padStart(2, '0')
  const day = String(date.getDate()).padStart(2, '0')
  if (mode === 'day') return locale === 'zh-CN' ? `${date.getFullYear()}/${month}/${day}` : `${month}/${day}/${date.getFullYear()}`
  if (mode === 'month') return `${MONTHS[date.getMonth()]} ${date.getFullYear()}`
  if (mode === 'quarter') return `Q${Math.floor(fiscalMonthOffset(date) / 3) + 1} ${fiscalYear(date)}`
  if (mode === 'half-year') return `H${Math.floor(fiscalMonthOffset(date) / 6) + 1} ${fiscalYear(date)}`
  return String(fiscalYear(date))
}
function parseDate(value?: string) { if (!value) return undefined; const date = new Date(`${value}T00:00:00`); return Number.isNaN(date.getTime()) ? undefined : date }
function isDateDisabled(date: Date, min?: Date, max?: Date) { return Boolean((min && date < min) || (max && date > max)) }
function modeToResolution(mode: DateMode): DateResolution | undefined { return mode === 'day' ? undefined : mode === 'half-year' ? 'halfYear' : mode }
function resolutionToMode(resolution?: DateResolution): DateMode { return resolution === 'halfYear' ? 'half-year' : resolution ?? 'day' }
function isoDate(date: Date) { return `${date.getFullYear()}-${String(date.getMonth() + 1).padStart(2, '0')}-${String(date.getDate()).padStart(2, '0')}` }
function startOfDay(date: Date) { return new Date(date.getFullYear(), date.getMonth(), date.getDate()) }
function isWeekend(weekday: number) { return weekday === 0 || weekday === 6 }
function sameDay(left?: Date, right?: Date) { return Boolean(left && right && isoDate(left) === isoDate(right)) }
