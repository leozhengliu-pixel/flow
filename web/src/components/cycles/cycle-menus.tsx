import { useDepsSnapshot } from '@/hooks/use-deps-snapshot'
import { useStableCallback } from '@/hooks/use-latest-ref'
import { refreshAfterConfirmedWrite } from '@/lib/confirmed-write'
import * as Dialog from '@radix-ui/react-dialog'
import * as DropdownMenu from '@radix-ui/react-dropdown-menu'
import { CalendarDays, ChevronRight, Copy, Download, Edit3, ExternalLink, Link2, MoreHorizontal, Play, Star } from 'lucide-react'
import { useRef, useState, useSyncExternalStore, type ReactNode } from 'react'
import { toast } from '@/lib/toast'

import type { Cycle, CycleMutationInput, User } from '@/types/flow'
import { getCycleCalendarFeed } from '@/lib/api'
import { useI18n } from '@/i18n/i18n'
import { DateTimeControl } from '@/components/ui/date-time-control'
import { MentionTextField } from '@/components/editor/mention-text-field'
import { formatEstimatePoints } from '@/lib/estimates'
import { canStartCycleToday, cycleDateBounds, cycleDateMoveAffects, cycleToday } from './cycle-model'
import { asIs } from '@/lib/as-is'

/** `capacityUnit`: what the team's capacity counts — estimate points, or issues when the team does not use estimates. */
/**
 * The cycle's options menu. `cycles` is the team's cycles: they decide whether "Start cycle
 * today…" is offered (the next upcoming cycle while no cycle is current) and how far a date can
 * move. A current cycle's start does not move, and there is no action that completes a cycle: it
 * ends after its last day ("Move end date…" changes that day).
 */
export function CycleActions({cycle,cycles,onUpdate:update,onStart:start,onReload:reload,canonicalPath,detail=false,members=[],capacityUnit='points'}:{cycle:Cycle;cycles?:Cycle[];onUpdate:(input:CycleMutationInput)=>Promise<unknown>;onStart?:()=>Promise<unknown>;onReload:()=>Promise<void>;canonicalPath?:string;detail?:boolean;members?:User[];capacityUnit?:'points'|'issues'}){
  const {t}=useI18n(),[editor,setEditor]=useState<'details'|'start'|'end'>(),[confirm,setConfirm]=useState(false)
  const onUpdate = useStableCallback(update)
  const onReload = useStableCallback(reload)
  const onStart = useStableCallback(async () => start?.())
  const teamCycles=cycles??[cycle],startToday=Boolean(start)&&canStartCycleToday(teamCycles,cycle)
  if (confirm && !startToday) setConfirm(false)
  const feed=async(action:'copy'|'download'|'google')=>{try{const result=await getCycleCalendarFeed(cycle.id),absolute=new URL(result.url,location.origin).toString();if(action==='copy'){await navigator.clipboard.writeText(absolute);toast.success(t('Calendar feed URL copied'))}else if(action==='download'){const anchor=document.createElement('a');anchor.href=absolute;anchor.download=`cycle-${cycle.number}.ics`;anchor.click()}else window.open(`https://calendar.google.com/calendar/render?action=TEMPLATE&text=${encodeURIComponent(cycle.name)}&dates=${dateForGoogle(cycle.startsAt)}/${dateForGoogle(cycle.endsAt)}`,'_blank')}catch(error){toast.error(error instanceof Error?error.message:t('Could not create calendar feed'))}}
  return useDepsSnapshot([cycle, cycles, t, detail, canonicalPath, startToday, onStart, onUpdate, onReload, capacityUnit,
    editor, editor && cycleToday(), confirm, ...members], () =>
    <><DropdownMenu.Root><DropdownMenu.Trigger asChild><button className="cycle-row-menu" aria-label={t(detail?'Cycle options':'Open menu')}><MoreHorizontal/></button></DropdownMenu.Trigger><DropdownMenu.Portal><DropdownMenu.Content data-flow-motion="floating" className="flow-cycle-menu" align="end" sideOffset={5} collisionPadding={10}><DropdownMenu.Item onSelect={()=>setEditor('details')}><Edit3/><span>{t('Edit cycle name and description…')}</span></DropdownMenu.Item><DropdownMenu.Sub><DropdownMenu.SubTrigger><CalendarDays/><span>{t('Change cycle dates')}</span><ChevronRight/></DropdownMenu.SubTrigger><DropdownMenu.Portal><DropdownMenu.SubContent data-flow-motion="floating" className="flow-cycle-menu" sideOffset={4}>{cycle.status!=='current'&&<DropdownMenu.Item onSelect={()=>setEditor('start')}>{t('Move start date…')}</DropdownMenu.Item>}<DropdownMenu.Item onSelect={()=>setEditor('end')}>{t('Move end date…')}</DropdownMenu.Item></DropdownMenu.SubContent></DropdownMenu.Portal></DropdownMenu.Sub>{startToday&&<DropdownMenu.Item onSelect={()=>setConfirm(true)}><Play/><span>{t('Start cycle today…')}</span></DropdownMenu.Item>}<DropdownMenu.Separator/><DropdownMenu.Item onSelect={()=>void onUpdate({favorite:!cycle.favorite})}><Star/><span>{t(cycle.favorite?'Unfavorite':'Favorite')}</span></DropdownMenu.Item><DropdownMenu.Item onSelect={()=>void navigator.clipboard.writeText(new URL(canonicalPath??location.pathname,location.origin).toString())}><Copy/><span>{t('Copy link')}</span></DropdownMenu.Item><DropdownMenu.Sub><DropdownMenu.SubTrigger><CalendarDays/><span>{t('Subscribe to cycle calendar')}</span><ChevronRight/></DropdownMenu.SubTrigger><DropdownMenu.Portal><DropdownMenu.SubContent data-flow-motion="floating" className="flow-cycle-menu cycle-calendar-menu" sideOffset={4}><DropdownMenu.Item onSelect={()=>void feed('google')}><ExternalLink/>{t('Add to Google Calendar')}</DropdownMenu.Item><DropdownMenu.Item onSelect={()=>void feed('copy')}><Link2/>{t('Copy feed URL for your calendar')}</DropdownMenu.Item><DropdownMenu.Item onSelect={()=>void feed('download')}><Download/>{t('Download .ics calendar file')}</DropdownMenu.Item></DropdownMenu.SubContent></DropdownMenu.Portal></DropdownMenu.Sub></DropdownMenu.Content></DropdownMenu.Portal></DropdownMenu.Root><CycleEditor cycle={cycle} cycles={teamCycles} members={members} capacityUnit={capacityUnit} mode={editor} open={Boolean(editor)} onOpenChange={open=>!open&&setEditor(undefined)} onSubmit={async input=>{await onUpdate(input);refreshAfterConfirmedWrite(onReload)}}/><CycleConfirm title={t('Start {name} today?').replace('{name}',() => cycle.name)} open={confirm && startToday} onOpenChange={setConfirm} onConfirm={async()=>{await onStart();setConfirm(false)}}><p>{t('The upcoming cycle’s start date will be moved to today.')}</p></CycleConfirm></>)
}

/** A date move that changes a neighbouring cycle, or any upcoming start move, is confirmed first. */
type PendingMove={mode:'start'|'end';input:CycleMutationInput;neighbor?:Cycle}

function CycleEditor({cycle,cycles,members,capacityUnit,mode,open,onOpenChange,onSubmit}:{cycle:Cycle;cycles:Cycle[];members:User[];capacityUnit:'points'|'issues';mode?:'details'|'start'|'end';open:boolean;onOpenChange:(open:boolean)=>void;onSubmit:(input:CycleMutationInput)=>Promise<void>}){
  const [pending,setPending]=useState<PendingMove>()
  const visit = useDepsSnapshot([cycle.id, open], () => Symbol()), isCurrent = useStableCallback((id: symbol) => id === visit)
  const scheduled = cycle.status !== 'completed', editingDate = scheduled && (mode === 'start' || mode === 'end')
  const today = useSyncExternalStore(editingDate ? subscribeCycleDay : inactive, editingDate ? cycleToday : () => '')
  const bounds: { min?: string; max?: string } = editingDate ? cycleDateBounds(cycles, cycle, mode, today) : {}
  const{t,locale}=useI18n(),[capacity,setCapacity]=useState(overrideText(cycle)),[startsAt,setStartsAt]=useState(cycle.startsAt.slice(0,10)),[endsAt,setEndsAt]=useState(cycle.endsAt.slice(0,10)),[saving,setSaving]=useState(false)
  const showCapacity = mode === 'details' && members.length > 0
  const weekdays = useDepsSnapshot([showCapacity, locale, t], () => {
    if (!showCapacity) return []
    const formatter = new Intl.DateTimeFormat(locale, { weekday: 'short' })
    const template = t('{member} {day} capacity')
    return ['mon', 'tue', 'wed', 'thu', 'fri', 'sat', 'sun'].map((day, index) => {
      const label = formatter.format(new Date(2024, 0, 1 + index))
      return { day, label, capacityLabel: template.replace('{day}', () => locale === 'en-US' ? day : label) }
    })
  })
  const [nameDraft, setName] = useState<string>()
  const name = nameDraft ?? cycle.name
  // Pin the editor and its selection on focus. Only typed text belongs to the save.
  const [draft, setDraft] = useState<{ source: string; text?: string }>()
  const source = draft?.source ?? cycle.description
  const initial = useRef<{ editor: object; markdown: string }>(undefined)
  const changeDescription = (text: string) => {
    setDraft({ source, text: text.trim() === initial.current?.markdown ? undefined : text })
  }
  const description = draft?.text?.trim() ?? cycle.description
  const [matrix,setMatrix]=useState<Record<string,Record<string,number>>>(cycle.capacityByMember ?? {})
  const [synced,setSynced]=useState({cycle,open})
  if(synced.cycle!==cycle||synced.open!==open){
    const reset=synced.open!==open||synced.cycle.id!==cycle.id
    if (reset) setName(undefined)
    if (reset) { setDraft(undefined); setSaving(false) }
    if (reset || capacity === overrideText(synced.cycle)) setCapacity(overrideText(cycle))
    if (reset || startsAt === synced.cycle.startsAt.slice(0, 10)) setStartsAt(cycle.startsAt.slice(0, 10))
    if (reset || endsAt === synced.cycle.endsAt.slice(0, 10)) setEndsAt(cycle.endsAt.slice(0, 10))
    const next = { ...cycle.capacityByMember }
    for (const [id, days] of reset ? [] : Object.entries(matrix)) {
      for (const [day, value] of Object.entries(days)) {
        if (value !== (synced.cycle.capacityByMember?.[id]?.[day] ?? 0)) next[id] = { ...next[id], [day]: value }
      }
    }
    setMatrix(next)
    setSynced({cycle,open})
  }
  const automatic=t(capacityUnit==='issues'?'Automatic ({count} issues)':'Automatic ({count} points)').replace('{count}',() => formatEstimatePoints(cycle.capacityAutomatic??cycle.capacity))
  const save=async()=>{
    if(scheduled&&(mode==='start'||mode==='end')){
      const value=mode==='start'?startsAt:endsAt,neighbor=cycleDateMoveAffects(cycles,cycle,mode,value)
      if(value===(mode==='start'?cycle.startsAt:cycle.endsAt).slice(0,10)){onOpenChange(false);return}
      if(mode==='start'||neighbor){setPending({mode,input:mode==='start'?{startsAt}:{endsAt},neighbor});onOpenChange(false);return}
    }
    if (mode === 'details' && name.trim() === cycle.name.trim() && description.trim() === cycle.description.trim() && capacityChange(cycle, capacity).capacity === undefined &&
      Object.entries(matrix).every(([id, days]) => Object.entries(days).every(([day, value]) => value === (cycle.capacityByMember?.[id]?.[day] ?? 0)))) return onOpenChange(false)
    setSaving(true);try{await onSubmit(mode==='details'?{name:name.trim(),description,...capacityChange(cycle,capacity),capacityByMember:matrix}:mode==='start'?{startsAt}:{endsAt});if(isCurrent(visit))onOpenChange(false)}finally{if(isCurrent(visit))setSaving(false)}
  }
  const outOfBounds=(value:string)=>Boolean(bounds.min&&value<bounds.min||bounds.max&&value>bounds.max)
  const invalidDates=mode==='start'?scheduled?outOfBounds(startsAt):startsAt>=endsAt:mode==='end'?outOfBounds(endsAt)||endsAt<=startsAt:false
  return <><Dialog.Root open={open} onOpenChange={onOpenChange}><Dialog.Portal><Dialog.Overlay data-flow-motion="backdrop" className="cycle-dialog-overlay"/><Dialog.Content data-flow-motion="dialog" aria-describedby={undefined} onEscapeKeyDown={event => { if (event.isComposing) event.preventDefault() }} className={`flow-cycle-dialog ${mode==='details'?'edit':'date'}`}><Dialog.Title>{t(mode==='details'?'Edit cycle':mode==='start'?'Change cycle start date':'Change cycle end date')}</Dialog.Title><Dialog.Close aria-label={t('Discard')}>×</Dialog.Close>{mode==='details'?<><label>{t('Cycle name')}<input autoFocus readOnly={saving} value={name} onChange={event=>setName(event.target.value)}/></label><label
    onFocusCapture={() => setDraft(current => current ?? { source })}
    onBlur={() => setDraft(current => current?.text === undefined ? undefined : current)}
  >{t('Cycle description')}<MentionTextField key={source} editorRef={editor => {
    if (editor && initial.current?.editor !== editor) initial.current = { editor, markdown: editor.getMarkdown().trim() }
  }} readOnly={saving} ariaLabel={t('Cycle description')} className="cycle-description-field" placeholder={t('Add description…')} value={draft?.text ?? source} onChange={changeDescription}/></label><label className="cycle-capacity-field">{t('Cycle capacity')}<span><input readOnly={saving} inputMode="numeric" min="1" type="number" placeholder={automatic} value={capacity} onChange={event=>setCapacity(event.target.value)}/>{capacity.trim()!==''&&<button type="button" disabled={saving} onClick={()=>setCapacity('')}>{t('Use automatic')}</button>}</span><small>{capacity.trim()===''?t(cycle.capacitySource==='default'?'Until the team completes a cycle, {count} per member.':cycle.capacitySource==='velocity'?'Average completed in the team\'s last completed cycles (up to three).':'Saving returns the cycle to the automatic capacity.').replace('{count}',() => String(CAPACITY_PER_MEMBER)):automatic}</small></label>{showCapacity&&<fieldset className="cycle-capacity-matrix"><legend>{t('Capacity by member and day')}</legend><div className="cycle-capacity-matrix__scroll"><table>
    <thead><tr><th>{t('Member')}</th>{weekdays.map(({ day, label }) => <th key={day}>{label}</th>)}</tr></thead>
    <tbody data-i18n-ignore>{members.map(member => <tr key={member.id}><th>{member.displayName}</th>
      {weekdays.map(({ day, capacityLabel }) => <td key={day}><input readOnly={saving} aria-label={capacityLabel.replace('{member}', () => member.displayName)} min="0" max="24" type="number" value={matrix[member.id]?.[day] ?? 0} onChange={event=>setMatrix(current=>({...current,[member.id]:{...(current[member.id]??{}),[day]:Math.max(0,Math.min(24,Number(event.target.value)||0))}}))}/>
      </td>)}
    </tr>)}</tbody>
  </table></div></fieldset>}</> :<label inert={saving}>{t(mode==='start'?'Start date':'End date')}<DateTimeControl label={t(mode==='start'?'Start date':'End date')} min={bounds.min} max={bounds.max} value={mode==='start'?startsAt:endsAt} onChange={value=>mode==='start'?setStartsAt(value):setEndsAt(value)}/></label>}<footer><Dialog.Close>{t('Cancel')}</Dialog.Close><button className="primary" disabled={saving||mode==='details'&&!name.trim()||invalidDates} onClick={()=>void save().catch(()=>undefined)}>{saving?t('Saving…'):t(mode==='details'?'Save':'Apply')}</button></footer></Dialog.Content></Dialog.Portal></Dialog.Root>{pending&&<CycleMoveConfirm cycle={cycle} move={pending} onOpenChange={open=>!open&&setPending(undefined)} onConfirm={async input=>{await onSubmit(input);setPending(undefined)}}/>}</>
}

/**
 * Confirms a date move. A later end that reaches the next cycle moves its start; an upcoming
 * cycle's start moves with this cycle only (the end stays) or with the future cycles (the length
 * stays and every later cycle moves too), and an earlier start that reaches the previous cycle
 * moves its end.
 */
function CycleMoveConfirm({cycle,move,onOpenChange,onConfirm}:{cycle:Cycle;move:PendingMove;onOpenChange:(open:boolean)=>void;onConfirm:(input:CycleMutationInput)=>Promise<void>}){
  const{t}=useI18n(),[shiftFollowing,setShiftFollowing]=useState(false)
  const start=move.mode==='start'
  return <CycleConfirm title={t(start?'Change start date for {name}':'Change end date for {name}').replace('{name}',() => cycle.name)} open onOpenChange={onOpenChange} onConfirm={()=>onConfirm(start?{...move.input,shiftFollowing}:move.input)}>
    {start?<>{move.neighbor&&<p>{t('The end date of {name} will be moved to accommodate this cycle’s new start date.').replace('{name}',asIs(move.neighbor.name))}</p>}<p>{t('How should this change affect future cycles?')}</p><div className="cycle-date-choices" role="radiogroup" aria-label={t('How should this change affect future cycles?')}><label><input type="radio" name="cycle-date-choice" checked={!shiftFollowing} onChange={()=>setShiftFollowing(false)}/>{t('Change this cycle’s start date only')}</label><label><input type="radio" name="cycle-date-choice" checked={shiftFollowing} onChange={()=>setShiftFollowing(true)}/>{t('Change this and future cycle start dates')}</label></div></>:<p>{t('The next cycle’s start date will be moved to accommodate this change.')}</p>}
  </CycleConfirm>
}

function CycleConfirm({title,open,onOpenChange,onConfirm,children}:{title:string;open:boolean;onOpenChange:(open:boolean)=>void;onConfirm:()=>Promise<void>;children:ReactNode}){const{t}=useI18n(),[saving,setSaving]=useState(false);return <Dialog.Root open={open} onOpenChange={onOpenChange}><Dialog.Portal><Dialog.Overlay data-flow-motion="backdrop" className="cycle-dialog-overlay"/><Dialog.Content data-flow-motion="dialog" aria-describedby={undefined} className="flow-cycle-dialog confirm"><Dialog.Title data-i18n-ignore>{title}</Dialog.Title>{children}<footer><Dialog.Close>{t('Cancel')}</Dialog.Close><button className="primary" disabled={saving} onClick={()=>{setSaving(true);void onConfirm().finally(()=>setSaving(false))}}>{t('Confirm')}</button></footer></Dialog.Content></Dialog.Portal></Dialog.Root>}
/** Mirrors the server's default capacity per active team member (api/cmd/server/cycle_capacity.go). */
const CAPACITY_PER_MEMBER=30
function overrideText(cycle:Cycle){return cycle.capacityOverride!=null?String(cycle.capacityOverride):''}
/** The capacity part of an Edit cycle save: an override, null to return to automatic, or nothing when unchanged. */
function capacityChange(cycle:Pick<Cycle,'capacityOverride'>,text:string):Pick<CycleMutationInput,'capacity'>{
  const value=Math.round(Number(text.trim()))
  const next=text.trim()===''||!Number.isFinite(value)||value<1?null:value
  return next===(cycle.capacityOverride??null)?{}:{capacity:next}
}
function dateForGoogle(value:string){return new Date(value).toISOString().slice(0,10).replaceAll('-','')}
const inactive = () => () => {}
function subscribeCycleDay(refresh: () => void) {
  const schedule = () => window.setTimeout(wake, new Date().setUTCHours(24, 0, 0, 0) - Date.now())
  let timer = schedule()
  function wake() { window.clearTimeout(timer); timer = schedule(); refresh() }
  document.addEventListener('visibilitychange', wake)
  return () => { window.clearTimeout(timer); document.removeEventListener('visibilitychange', wake) }
}
