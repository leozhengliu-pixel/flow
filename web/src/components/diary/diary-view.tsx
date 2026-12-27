/**
 * LS-0200 DiaryView — week-grouped personal diary entries backed by documents.
 */
import { refreshAfterConfirmedWrite } from '@/lib/confirmed-write'
import { CalendarDays, Plus } from 'lucide-react'
import { useEffect, useEffectEvent, useLayoutEffect, useMemo, useRef, useState, useSyncExternalStore } from 'react'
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
import { diaryStore } from './diary-drafts'

type Props = {
  data: BootstrapData
  onReload?: () => Promise<void>
}

export function DiaryView(props: Props) {
  const { viewer, workspace } = props.data
  const scope = JSON.stringify([viewer.id, workspace.id, workspace.urlKey])
  return <DiarySession key={scope} scope={scope} {...props}/>
}

function DiarySession({ data, onReload, scope }: Props & { scope: string }) {
  const { t } = useI18n()
  const [store] = useState(() => diaryStore(scope, () => data.documents
    .filter(doc => isDiaryDocument(doc, data.viewer) && !documentContentPending(doc)).map(toDiaryEntry)))
  const { setDraft, setEntries } = store
  const entries = useSyncExternalStore(store.subscribe, store.entries)
  const page = useRef<HTMLElement>(null)
  useLayoutEffect(() => prepareDiaryFields(page.current!), [entries])
  const [busy, setBusy] = useState(false)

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
      store.refresh(items)
    }
    const resume = () => retry.current?.()
    window.addEventListener('online', resume, { signal })
    window.addEventListener('focus', resume, { signal })
    void read()
    return () => controller.abort()
  }, [data.workspace?.id, data.viewer.id, diaryVersions, store])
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
    const draft = store.draft(id)
    if (!draft || draft.state === 'conflict') return
    if (draft.state) return setDraft(id, { ...draft, state: 'queued' })
    const entry = draft.base, content = draft.replacing?.content ?? draft.content
    if (!draft.replacing && content === entry.content) return setDraft(id)
    setDraft(id, { ...draft, deleting: isEmptyDiaryContent(content), state: 'saving' })
    if (isEmptyDiaryContent(content)) {
      try {
        if (document.version !== entry.document.version) return setDraft(id, { ...draft, state: 'conflict' })
        if (!draft.replacing) await deleteDocument(entry.id, data.workspace.urlKey)
        const next = store.draft(id)
        if (!next) return
        if (!isEmptyDiaryContent(next.content)) {
          setDraft(id, { base: entry, content: next.content, replacing: { key: crypto.randomUUID(), content: next.content } })
          return void persistEntry(entry)
        }
        setEntries(current => current.filter(item => item.id !== entry.id))
        setDraft(id)
        refreshAfterConfirmedWrite(async () => onReload?.())
      } catch (error) {
        const next = store.draft(id)
        if (!next) return
        setDraft(id, { ...next, state: undefined })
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
      const next = store.draft(id)
      if (!next) return
      if (updated.id !== id) setDraft(id)
      if (updated.id === id || !store.draft(updated.id)) {
        setDraft(updated.id, next.content === content ? undefined : { base: toDiaryEntry(updated), content: next.content })
        if (next.state === 'queued' || draft.replacing) void persistEntry(toDiaryEntry(updated))
      }
      refreshAfterConfirmedWrite(async () => onReload?.())
    } catch (error) {
      const next = store.draft(id)
      if (!next) return
      setDraft(id, { ...next, state: next.state === 'conflict' || (error as { status?: number })?.status === 409 ? 'conflict' : undefined })
      if (store.draft(id)?.state === 'conflict') {
        const remote = (error as { current?: DiaryEntry['document'] }).current ?? await getDocument(id, undefined, data.workspace.urlKey).catch(() => undefined)
        if (remote?.id === id) setEntries(items => items.map(item => item.id === id && (remote.version ?? 0) > (item.document.version ?? 0) ? toDiaryEntry(remote) : item))
        if (!store.draft(id)) return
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
          {week.entries.map(entry => <DiaryRow key={entry.id} entry={entry} store={store}
            eager={entries.length <= 5} persist={persistEntry}/>)}
        </div>
      ))}
    </section>
  )
}

function DiaryRow({ entry, store, eager, persist }: {
  entry: DiaryEntry
  store: ReturnType<typeof diaryStore>
  eager: boolean
  persist: (entry: DiaryEntry) => void
}) {
  const { t } = useI18n()
  const draft = useSyncExternalStore(store.subscribe, () => store.draft(entry.id))
  const { setDraft } = store
  const value = draft?.content ?? entry.content
  const refreshed = draft?.state === 'conflict' && draft.base.document.version !== entry.document.version
  return (
    <article className="diary-entry">
      <div className="diary-entry__date">
        <CalendarDays size={14} aria-hidden="true" />
        <strong>{formatDiaryHeading(entry.date)}</strong>
      </div>
      <NearTextField value={value} label={t('Diary entry')} field={{
        className: 'diary-entry__editor', eager, keep: !!draft,
        plain: /^[\p{L}\p{N} ]+$/u.test(value), onFocus: () => setDraft(entry.id, store.draft(entry.id) ?? { base: entry, content: value }) }}>
        {(focus, preview) => <>
          {draft?.state === 'conflict' && <span className="document-save-state error">{t('Could not save')}</span>}
          {refreshed && <div><strong>{t('Current version')}</strong><div>{entry.content}</div></div>}
          <MentionTextField
            immediatelyRender
            autoFocus={focus}
            loadingFallback={preview}
            ariaLabel={t('Diary entry')}
            onBlur={() => void persist(entry)}
            onChange={content => setDraft(entry.id, { ...(refreshed ? { base: entry } : store.draft(entry.id) ?? { base: entry }), content })}
            placeholder={t('Write today’s notes…')}
            value={value}
          />
        </>}
      </NearTextField>
    </article>
  )
}

export default DiaryView
