/**
 * LS-0200 DiaryView — week-grouped personal diary entries backed by documents.
 */
import { refreshAfterConfirmedWrite } from '@/lib/confirmed-write'
import { CalendarDays, Plus } from 'lucide-react'
import { useCallback, useEffect, useEffectEvent, useLayoutEffect, useMemo, useRef, useState } from 'react'
import { toast } from '@/lib/toast'
import { prepareDiaryFields } from '@/components/editor/editor-viewport'
import { NearTextField } from '@/components/activity/rich-comment'
import { MentionTextField } from '@/components/editor/mention-text-field'
import { createDocument, deleteDocument, getDocument, listDocuments, updateDocument } from '@/lib/api'
import { useI18n } from '@/i18n/i18n'
import type { BootstrapData } from '@/types/flow'
import {
  DIARY_ICON,
  diaryCreatePayload,
  formatDiaryHeading,
  groupDiaryByWeek,
  isDiaryDocument,
  isEmptyDiaryContent,
  toDiaryEntry,
  type DiaryEntry,
} from './diary-model'
import './diary.css'
import { documentContentPending } from '@/lib/resource-bodies'
import { registerSessionCacheClearer } from '@/lib/session-cache-registry'

type Draft = { base: DiaryEntry; content: string; replacing?: { key: string; content: string }; deleting?: boolean; state?: 'saving' | 'queued' | 'conflict' }
const conflicts = new Map<string, Record<string, Draft>>()
registerSessionCacheClearer((viewer, workspace) => {
  for (const key of conflicts.keys()) {
    const [id, , urlKey] = JSON.parse(key)
    if ((!viewer || viewer === id) && (!workspace || workspace === urlKey)) conflicts.delete(key)
  }
})

export function DiaryView({
  data,
  onReload,
}: {
  data: BootstrapData
  onReload?: () => Promise<void>
}) {
  const { t } = useI18n()
  const [entries, setEntries] = useState<DiaryEntry[]>(() =>
    data.documents.filter(doc => isDiaryDocument(doc, data.viewer) && !documentContentPending(doc)).map(toDiaryEntry),
  )
  const page = useRef<HTMLElement>(null)
  useLayoutEffect(() => prepareDiaryFields(page.current!), [entries])
  const [busy, setBusy] = useState(false)
  const scope = JSON.stringify([data.viewer.id, data.workspace.id, data.workspace.urlKey])
  const saved = useRef<Record<string, Draft>>(conflicts.get(scope) ?? {})
  useLayoutEffect(() => {
    const cache = saved.current
    conflicts.set(scope, cache)
    return () => {
      if (!Object.keys(cache).length) conflicts.delete(scope)
    }
  }, [scope])
  const [drafts, setDrafts] = useState<Record<string, Draft>>(() => ({ ...conflicts.get(scope) }))
  const latest = useRef({ ...drafts })
  const setDraft = useCallback((id: string, draft?: Draft) => {
    if (draft) latest.current[id] = draft
    else delete latest.current[id]
    if (draft?.state === 'conflict') saved.current[id] = draft
    else delete saved.current[id]
    setDrafts({ ...latest.current })
  }, [])

  const diaryVersions = useMemo(() => JSON.stringify(data.documents
    .filter(doc => !doc.archivedAt && isDiaryDocument(doc, data.viewer))
    .map(doc => [doc.id, doc.version, doc.updatedAt]).sort()), [data.documents, data.viewer])
  const [loaded, setLoaded] = useState<boolean>()
  const retry = useRef<() => void>(undefined)
  const loadEntries = useEffectEvent(async () => {
    try {
      const docs = await listDocuments({ archived: 'false', creatorId: data.viewer.id, icon: DIARY_ICON, includeMissingCreator: true })
      return docs.filter(doc => isDiaryDocument(doc, data.viewer)).map(toDiaryEntry)
    } catch {
      return null
    }
  })

  useEffect(() => {
    const controller = new AbortController()
    const { signal } = controller
    const read = async () => {
      retry.current = undefined
      const items = await loadEntries()
      if (signal.aborted) return
      setLoaded(!!items)
      if (!items) {
        retry.current = read
        return
      }
      const present = new Set(items.map(item => item.id))
      const missing: DiaryEntry[] = []
      for (const draft of Object.values(latest.current)) {
        const { base } = draft
        if (present.has(base.id)) continue
        if (draft.replacing || (draft.deleting && draft.state)) missing.push(base)
        else if (draft.content !== base.content || draft.state === 'conflict') {
          missing.push(base)
          setDraft(base.id, { ...draft, state: 'conflict' })
        }
      }
      setEntries([...items, ...missing])
    }
    const resume = () => retry.current?.()
    window.addEventListener('online', resume, { signal })
    window.addEventListener('focus', resume, { signal })
    void read()
    return () => controller.abort()
  }, [data.workspace?.id, data.viewer.id, diaryVersions, setDraft])
  useEffect(() => { retry.current?.() }, [data.documents])

  const weeks = useMemo(() => groupDiaryByWeek(entries), [entries])

  const createEntry = async () => {
    if (busy) return
    setBusy(true)
    try {
      const created = await createDocument(diaryCreatePayload())
      setEntries(current => [toDiaryEntry(created), ...current.filter(item => item.id !== created.id)])
      refreshAfterConfirmedWrite(async () => onReload?.())
    } catch (error) {
      toast.error(error instanceof Error ? error.message : t('Could not create diary entry'))
    } finally {
      setBusy(false)
    }
  }

  const persistEntry = async ({ id, document }: DiaryEntry) => {
    const draft = latest.current[id]
    if (!draft || draft.state === 'conflict') return
    if (draft.state) return setDraft(id, { ...draft, state: 'queued' })
    const entry = draft.base, content = draft.replacing?.content ?? draft.content
    if (!draft.replacing && content === entry.content) return setDraft(id)
    setDraft(id, { ...draft, deleting: isEmptyDiaryContent(content), state: 'saving' })
    if (isEmptyDiaryContent(content)) {
      try {
        if (document.version !== entry.document.version) return setDraft(id, { ...draft, state: 'conflict' })
        if (!draft.replacing) await deleteDocument(entry.id, data.workspace.urlKey)
        if (!isEmptyDiaryContent(latest.current[id].content)) {
          setDraft(id, { base: entry, content: latest.current[id].content, replacing: { key: crypto.randomUUID(), content: latest.current[id].content } })
          return void persistEntry(entry)
        }
        setEntries(current => current.filter(item => item.id !== entry.id))
        setDraft(id)
        refreshAfterConfirmedWrite(async () => onReload?.())
      } catch (error) {
        setDraft(id, { ...latest.current[id], state: undefined })
        toast.error(error instanceof Error ? error.message : t('Could not delete empty diary entry'))
      }
      return
    }
    try {
      const updated = draft.replacing ? await createDocument({ ...diaryCreatePayload(entry.date), content }, data.workspace.urlKey, draft.replacing.key) : await updateDocument(entry.id, {
        expectedVersion: entry.document.version ?? 0,
        content,
        contentData: { ...(entry.contentData ?? {}), diaryDate: entry.date, kind: 'diary' },
      }, data.workspace.urlKey)
      setEntries(current => current.filter(item => item.id === id || item.id !== updated.id).map(item => item.id === id ? toDiaryEntry(updated) : item))
      const next = latest.current[id]
      if (updated.id !== id) setDraft(id)
      if (updated.id === id || !latest.current[updated.id]) {
        setDraft(updated.id, next.content === content ? undefined : { base: toDiaryEntry(updated), content: next.content })
        if (next.state === 'queued' || draft.replacing) void persistEntry(toDiaryEntry(updated))
      }
      refreshAfterConfirmedWrite(async () => onReload?.())
    } catch (error) {
      setDraft(id, { ...latest.current[id], state: latest.current[id].state === 'conflict' || (error as { status?: number })?.status === 409 ? 'conflict' : undefined })
      if (latest.current[id]?.state === 'conflict') {
        const remote = (error as { current?: DiaryEntry['document'] }).current ?? await getDocument(id, undefined, data.workspace.urlKey).catch(() => undefined)
        if (remote?.id === id) setEntries(items => items.map(item => item.id === id && (remote.version ?? 0) > (item.document.version ?? 0) ? toDiaryEntry(remote) : item))
      }
      toast.error(error instanceof Error ? error.message : t('Could not save diary entry'))
    }
  }

  return (
    <section ref={page} aria-label={t('My diary')} className="diary-page">
      <header className="diary-page__header">
        <div>
          <h2>{t('My diary')}</h2>
          <p>{t('Capture meeting notes and decisions in one place.')}</p>
        </div>
        <button
          aria-label={t('New entry')}
          className="diary-page__new"
          disabled={busy}
          onClick={() => void createEntry()}
          type="button"
        >
          <Plus size={14} />
          {t('New entry')}
        </button>
      </header>

      {!weeks.length && !loaded && <div className="diary-empty">{loaded === false ? t('Could not load documents') : t('Loading…')}</div>}
      {!weeks.length && loaded && (
        <div className="diary-empty">
          <CalendarDays size={22} aria-hidden="true" />
          <strong>{t('No entries yet')}</strong>
          <p>{t('Start a diary entry for today to keep decisions and meeting notes together.')}</p>
        </div>
      )}

      {weeks.map(week => (
        <div className="diary-week" key={week.key}>
          <div className="diary-week__label">{week.label}</div>
          {week.entries.map(entry => {
            const value = drafts[entry.id]?.content ?? entry.content
            const refreshed = drafts[entry.id]?.state === 'conflict' && drafts[entry.id].base.document.version !== entry.document.version
            return (
              <article className="diary-entry" key={entry.id}>
                <div className="diary-entry__date">
                  <CalendarDays size={14} aria-hidden="true" />
                  <strong>{formatDiaryHeading(entry.date)}</strong>
                </div>
                <NearTextField value={value} label={t('Diary entry')} field={{
                  className: 'diary-entry__editor', eager: entries.length <= 5, keep: !!drafts[entry.id],
                  plain: /^[\p{L}\p{N} ]+$/u.test(value), onFocus: () => setDraft(entry.id, latest.current[entry.id] ?? { base: entry, content: value }) }}>
                  {(focus, preview) => <>
                    {drafts[entry.id]?.state === 'conflict' && <span className="document-save-state error">{t('Could not save')}</span>}
                    {refreshed && <div><strong>{t('Current version')}</strong><div>{entry.content}</div></div>}
                    <MentionTextField
                      immediatelyRender
                      autoFocus={focus}
                      loadingFallback={preview}
                      ariaLabel={t('Diary entry')}
                      onBlur={() => void persistEntry(entry)}
                      onChange={content => setDraft(entry.id, { ...(refreshed ? { base: entry } : latest.current[entry.id] ?? { base: entry }), content })}
                      placeholder={t('Write today’s notes…')}
                      value={value}
                    />
                  </>}
                </NearTextField>
              </article>
            )
          })}
        </div>
      ))}
    </section>
  )
}

export default DiaryView
