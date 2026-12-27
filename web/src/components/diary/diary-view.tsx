/**
 * LS-0200 DiaryView — week-grouped personal diary entries backed by documents.
 */
import { refreshAfterConfirmedWrite } from '@/lib/confirmed-write'
import { CalendarDays, Plus } from 'lucide-react'
import { useEffect, useEffectEvent, useMemo, useRef, useState } from 'react'
import { toast } from '@/lib/toast'
import { MentionTextField } from '@/components/editor/mention-text-field'
import { createDocument, deleteDocument, listDocuments, updateDocument } from '@/lib/api'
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

type DiaryProps = { data: BootstrapData; onReload?: () => Promise<void> }

export function DiaryView(props: DiaryProps) {
  return <PersonalDiary key={JSON.stringify([props.data.workspace?.id, props.data.viewer.id])} {...props} />
}

function PersonalDiary({ data, onReload }: DiaryProps) {
  const { t } = useI18n()
  const [entries, setEntries] = useState<DiaryEntry[]>(() =>
    data.documents.filter(doc => isDiaryDocument(doc, data.viewer) && !documentContentPending(doc)).map(toDiaryEntry),
  )
  const [busy, setBusy] = useState(false)
  const [drafts, setDrafts] = useState<Record<string, string>>({})
  const latest = useRef<Record<string, string>>({})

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
      if (items) setEntries(items)
      else retry.current = read
    }
    const resume = () => retry.current?.()
    window.addEventListener('online', resume, { signal })
    window.addEventListener('focus', resume, { signal })
    void read()
    return () => controller.abort()
  }, [diaryVersions])
  useEffect(() => { retry.current?.() }, [data.documents])

  const weeks = useMemo(() => groupDiaryByWeek(entries), [entries])

  const createEntry = async () => {
    if (busy) return
    setBusy(true)
    try {
      const created = await createDocument(diaryCreatePayload())
      setEntries(current => [toDiaryEntry(created), ...current.filter(item => item.id !== created.id)])
      setDrafts(current => ({ ...current, [created.id]: created.content ?? '' }))
      refreshAfterConfirmedWrite(async () => onReload?.())
    } catch (error) {
      toast.error(error instanceof Error ? error.message : t('Could not create diary entry'))
    } finally {
      setBusy(false)
    }
  }

  const persistEntry = async (entry: DiaryEntry, content: string) => {
    if (content === entry.content) return
    if (isEmptyDiaryContent(content)) {
      try {
        await deleteDocument(entry.id)
        setEntries(current => current.filter(item => item.id !== entry.id))
        setDrafts(current => {
          const next = { ...current }
          delete next[entry.id]
          return next
        })
        refreshAfterConfirmedWrite(async () => onReload?.())
      } catch (error) {
        toast.error(error instanceof Error ? error.message : t('Could not delete empty diary entry'))
      }
      return
    }
    try {
      const updated = await updateDocument(entry.id, {
        content,
        contentData: { ...(entry.contentData ?? {}), diaryDate: entry.date, kind: 'diary' },
      })
      setEntries(current => current.map(item => (item.id === entry.id ? toDiaryEntry(updated) : item)))
      refreshAfterConfirmedWrite(async () => onReload?.())
    } catch (error) {
      toast.error(error instanceof Error ? error.message : t('Could not save diary entry'))
    }
  }

  return (
    <section aria-label={t('My diary')} className="diary-page">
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
            const value = drafts[entry.id] ?? entry.content
            return (
              <article className="diary-entry" key={entry.id}>
                <div className="diary-entry__date">
                  <CalendarDays size={14} aria-hidden="true" />
                  <strong>{formatDiaryHeading(entry.date)}</strong>
                </div>
                <div className="diary-entry__editor">
                  <MentionTextField
                    ariaLabel={t('Diary entry')}
                    onBlur={() => void persistEntry(entry, latest.current[entry.id] ?? entry.content)}
                    onChange={next => {
                      latest.current[entry.id] = next
                      setDrafts(current => ({ ...current, [entry.id]: next }))
                    }}
                    placeholder={t('Write today’s notes…')}
                    value={value}
                  />
                </div>
              </article>
            )
          })}
        </div>
      ))}
    </section>
  )
}

export default DiaryView
