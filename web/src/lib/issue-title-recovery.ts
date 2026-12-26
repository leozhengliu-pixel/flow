import { ClientStorage } from './client-storage'
export const titleRecoveryKey = (viewer: string, workspace: string, issue: string) =>
  'flow:title-recovery:' + [viewer, workspace, issue].map(encodeURIComponent).join(':')
const fallback = new Map<string, string>()
export const readTitleRecovery = (key: string) => fallback.get(key) ?? ClientStorage.getString(key)
export function keepTitleRecovery(key: string, title?: string) {
  const previous = readTitleRecovery(key)
  if (title === '' || (title && previous?.split('\n').includes(title))) return
  const text = previous && title ? previous + '\n' + title : title
  fallback.delete(key)
  if (!text) ClientStorage.remove(key)
  else if (!ClientStorage.setString(key, text)) fallback.set(key, text)
  window.dispatchEvent(new StorageEvent('storage', { key }))
}
export function watchTitleRecovery(refresh: () => void) {
  window.addEventListener('storage', refresh)
  return () => window.removeEventListener('storage', refresh)
}
