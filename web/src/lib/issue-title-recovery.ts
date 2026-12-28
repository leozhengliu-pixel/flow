import { endsSession, registerSessionCacheClearer } from './session-cache-registry'
import { ClientStorage } from './client-storage'
export const titleRecoveryKey = (viewer: string, workspace: string, issue: string) =>
  'flow:title-recovery:' + [viewer, workspace, issue].map(encodeURIComponent).join(':')
const fallback = new Map<string, string>()
export const readTitleRecovery = (key: string) => fallback.get(key) ?? ClientStorage.getString(key)
const orderKey = 'flow:title-recovery-order'
const storedKeys = () => [...new Set([...ClientStorage.getKeys(), ...fallback.keys()])].filter(key => key.startsWith('flow:title-recovery:'))
export function clearTitleRecoveries(viewer: string) {
  for (const key of storedKeys()) if (key.startsWith(`flow:title-recovery:${encodeURIComponent(viewer)}:`)) keepTitleRecovery(key)
}
export function keepTitleRecovery(key: string, title?: string) {
  if (!title && !readTitleRecovery(key)) return
  const text = Array.from(title ?? '').slice(0, 500).join('')
  const order = ClientStorage.get<string[]>(orderKey) ?? []
  const keys = storedKeys().filter(item => item !== key).sort((a, b) => order.indexOf(a) - order.indexOf(b))
  if (text) keys.push(key)
  for (const old of keys.slice(0, -20)) { fallback.delete(old); ClientStorage.remove(old) }
  ClientStorage.set(orderKey, keys.slice(-20))
  fallback.delete(key)
  if (!text) ClientStorage.remove(key)
  else if (!ClientStorage.setString(key, text)) fallback.set(key, text)
  window.dispatchEvent(new StorageEvent('storage', { key }))
}
export function titleRecoveryOnSave(key: string, title: string, previous = readTitleRecovery(key)) {
  return () => {
    const current = readTitleRecovery(key)
    if (current === previous || current === title) keepTitleRecovery(key)
  }
}
export function watchTitleRecovery(refresh: () => void) {
  window.addEventListener('storage', refresh)
  return () => window.removeEventListener('storage', refresh)
}
// Overview fields share the in-memory fallback. Descriptions can exceed the title limit and a cleared field is an edit.
const overviewSaves = new Map<string, object>()
export const readOverviewRecovery = (key: string) => fallback.get(key)
export const discardOverviewRecovery = (key: string) => fallback.delete(key)
export function beginOverviewSave(key: string, request: object, text: string) {
  overviewSaves.set(key, request)
  fallback.delete(key)
  return (accepted: boolean) => {
    if (overviewSaves.get(key) !== request) return
    overviewSaves.delete(key)
    if (!accepted) fallback.set(key, text)
    return text
  }
}
registerSessionCacheClearer((_, workspace) => {
  if (!endsSession(workspace)) return
  overviewSaves.clear()
  for (const key of fallback.keys()) if (key.startsWith('overview:')) fallback.delete(key)
})
