import { endsSession, registerSessionCacheClearer } from '@/lib/session-cache-registry'
import type { DiaryEntry } from './diary-model'

type Draft = {
  base: DiaryEntry
  content: string
  replacing?: { key: string; content: string }
  deleting?: boolean
  state?: 'saving' | 'queued' | 'conflict'
}

type Store = ReturnType<typeof createStore>
const stores = new Map<string, Store>()

export function forgetDiaryDrafts(viewer?: string, workspace?: string, allowed?: Set<string>) {
  for (const [key, store] of stores) {
    const [id, workspaceId, urlKey] = JSON.parse(key)
    if (allowed?.has(workspaceId)) continue
    if ((!viewer || viewer === id) && (!workspace || workspace === urlKey)) store.clear()
  }
}

registerSessionCacheClearer((viewer, workspace) => {
  if (endsSession(workspace)) forgetDiaryDrafts(viewer)
})

export function diaryStore(scope: string, initial: () => DiaryEntry[]): Store {
  return stores.get(scope) ?? createStore(scope, initial())
}

function createStore(scope: string, entries: DiaryEntry[]) {
  const drafts = new Map<string, Draft>()
  const listeners = new Set<() => void>()
  let closed = false
  function release() {
    if (listeners.size || stores.get(scope) !== store) return
    if (![...drafts.values()].some(draft => draft.state || draft.replacing || draft.content !== draft.base.content)) stores.delete(scope)
  }
  function publish() {
    listeners.forEach(notify => notify())
    release()
  }
  const store = {
    subscribe(notify: () => void) {
      if (!closed) stores.set(scope, store)
      listeners.add(notify)
      return () => { listeners.delete(notify); release() }
    },
    entries: () => entries,
    draft: (id: string) => drafts.get(id),
    setDraft(id: string, draft?: Draft) {
      if (closed) return
      if (draft) drafts.set(id, draft)
      else drafts.delete(id)
      publish()
    },
    setEntries(change: (current: DiaryEntry[]) => DiaryEntry[]) {
      if (closed) return
      entries = change(entries)
      for (const item of entries) {
        const draft = drafts.get(item.id)
        if (draft?.state === 'conflict' && draft.content === item.content) drafts.delete(item.id)
      }
      publish()
    },
    refresh(items: DiaryEntry[]) {
      if (closed) return
      const present = new Set(items.map(item => item.id))
      for (const [id, draft] of drafts) {
        if (present.has(id)) continue
        if (draft.replacing || (draft.deleting && draft.state)) items.push(draft.base)
        else if (draft.content !== draft.base.content || draft.state) {
          items.push(draft.base)
          drafts.set(id, { ...draft, state: 'conflict' })
        } else drafts.delete(id)
      }
      store.setEntries(() => items)
    },
    clear() {
      closed = true
      stores.delete(scope)
      drafts.clear()
      entries = []
      publish()
    },
  }
  stores.set(scope, store)
  return store
}
