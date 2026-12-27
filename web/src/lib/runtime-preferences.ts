import { useSyncExternalStore } from 'react'
import type { User, UserSettings, WorkspaceSettings } from '@/types/flow'

let current: Partial<UserSettings> = {}
const listeners = new Set<() => void>()
let workspace: Partial<WorkspaceSettings> = {}
// Remember a switch off even while no coding entry point is mounted.
export let codingPreferenceRevision = 0
export function setWorkspaceRuntimePreferences(next:Partial<WorkspaceSettings>) {
  if (next.featureFlags?.['coding-sessions'] === false && workspace.featureFlags?.['coding-sessions'] !== false) codingPreferenceRevision++
  workspace = next
  for (const listener of listeners) listener()
}
export function useWorkspacePreferences(){return useSyncExternalStore(listener=>{listeners.add(listener);return()=>listeners.delete(listener)},()=>workspace,()=>workspace)}
const MONTH_NAMES=['January','February','March','April','May','June','July','August','September','October','November','December']
/** Index (0-11) of a fiscal-year start month name; an unknown or missing name is January. */
export function fiscalMonthIndex(name?:string){return Math.max(0,MONTH_NAMES.indexOf(name ?? 'January'))}
export function fiscalMonth(){return fiscalMonthIndex(workspace.fiscalMonth)}
export function fiscalYear(date:Date){return date.getFullYear()-(date.getMonth()<fiscalMonth()?1:0)}
export function fiscalMonthOffset(date:Date){return (date.getMonth()-fiscalMonth()+12)%12}
export function setRuntimePreferences(next: Partial<UserSettings>) {
  if (current === next) return
  current = next
  for (const listener of listeners) listener()
}
export function useUserPreferences() { return useSyncExternalStore(listener=>{listeners.add(listener);return()=>listeners.delete(listener)},()=>current,()=>current) }
export function commentShortcutMatches(event: {key:string;shiftKey:boolean;ctrlKey:boolean;metaKey:boolean;altKey:boolean;nativeEvent?:{isComposing?:boolean}}) {
  if (event.nativeEvent?.isComposing || event.key !== 'Enter' || event.shiftKey || event.altKey) return false
  return current.sendComments === '⌘ Enter' ? event.metaKey || event.ctrlKey : !event.metaKey && !event.ctrlKey
}
export function transformTextEmoticons(text:string) {
  if (!current.emoticons) return text
  const map: Record<string,string> = {':)':'🙂',':-)':'🙂',':(':'🙁',':-(':'🙁',';)':'😉',';-)':'😉',':D':'😃','<3':'❤️'}
  return text.replace(/(^|\s)(:-?\)|:-?\(|;-?\)|:D|<3)(?=\s|$)/g,(_,space,emoticon)=>space+map[emoticon])
}
export function displayUserName(user: Pick<User,'displayName'|'name'> & Partial<Pick<User,'username'>>) {
  const full = user.displayName || user.name
  if (current.displayNames === 'Username') return user.username || user.name || full
  if (current.displayNames === 'First name') return full.split(/\s+/)[0]
  return full
}
const FIRST_DAY_OPTIONS = ['Sunday', 'Monday', 'Tuesday', 'Wednesday', 'Thursday', 'Friday', 'Saturday'] as const
/** default: English/US weeks start on Sunday, zh-CN weeks on Monday. */
export function localeDefaultFirstDay(locale?: string) { return locale === 'zh-CN' ? 'Monday' : 'Sunday' }
/** An explicit user choice always wins; an unset value falls back to the locale default. */
export function resolveFirstDay(preference: string | undefined, locale?: string) {
  const day = FIRST_DAY_OPTIONS.find((day, index) => day.toLowerCase() === preference?.toLowerCase() || String(index) === preference)
  return day ?? localeDefaultFirstDay(locale)
}
export function firstWeekday(preference = current.firstDay, locale?: string) {
  const day = resolveFirstDay(preference, locale)
  return (FIRST_DAY_OPTIONS as readonly string[]).indexOf(day)
}
