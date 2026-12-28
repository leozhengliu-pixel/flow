import { currentWriteSession } from '@/lib/api-client'
import { registerSessionEditor } from '@/lib/session-cache-registry'
import { hasCreatedDocumentBody, refreshAfterConfirmedWrite } from '@/lib/confirmed-write'
import * as DropdownMenu from '@radix-ui/react-dropdown-menu'
import { SidebarLeftIcon } from '@/components/ui/view-action-icons'
import type { Editor } from '@tiptap/react'
import { askAgentAboutSelection } from '@/components/editor/selection-issue'
import type { SelectedDescription } from '@/components/issue/editor/structured-blocks'
import { IssueAgentTasksProvider } from '@/components/agent/issue-agent-tasks'
import { SelectionIssueProvider } from '@/components/editor/selection-issue-provider'
import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState, useSyncExternalStore } from 'react'
import { useResetOnChange } from '@/hooks/use-reset-on-change'
import { usePhoneLayout } from '@/hooks/use-phone-layout'
import { hasLoadedRouteDocumentBody } from '@/hooks/use-route-document'
import { refreshResourcePreferences } from '@/lib/resource-preferences'
import { UserAvatar } from '@/components/ui/user-avatar'
import { toast } from '@/lib/toast'
import { documentBodyLoaded, loadResourceMembers } from '@/lib/resource-window-adapters'
import { useResourcePeople } from '@/hooks/resource-pickers'
import { syncClientFor, SyncResetRequired } from '@/lib/sync-client'
import { ApiError } from '@/lib/api-client'
import { useStableCallback } from '@/hooks/use-latest-ref'

import { DocumentGlyph, DocumentIconPicker } from '@/components/documents/document-icon'
import { CollaborativeEditor } from '@/components/documents/collaborative-editor'
import { DocumentCustomReminderDialog } from '@/components/documents/document-reminder'
import { useDocumentReminder } from '@/components/documents/use-document-reminder'
import { DocumentContentProvider } from '@/components/documents/document-content-context'
import { clearDocumentContent, setDocumentContent } from '@/components/documents/document-content-editor-state'
import { IssueDescriptionEditor } from '@/components/issue/issue-description-editor'
import { FlowFavoriteFilledIcon, FlowFavoriteIcon, FlowOptionsIcon, FlowUrlIcon } from '@/components/issue/flow-header-icons'
import { FlowDropdownMenuContent } from '@/components/ui/row-context-menu'
import { queueFlowMenuShortcut } from '@/components/ui/menu-shortcuts'
import { ScopedFlowTooltip } from '@/components/ui/tooltip'
import { useI18n } from '@/i18n/i18n'
import { documentSelectionActions } from '@/components/documents/document-selection-actions'
import { addSubscription, createDocument, listDocumentPermissions, removeSubscription, replaceDocumentPermissions, restoreDocumentRevision, updateDocument, uploadDocumentAttachment } from '@/lib/api'
import type { BootstrapData, Comment, DocumentPermission, FlowDocument, TrashEntry, User, WorkspaceMember } from '@/types/flow'

import './document-print.css'
import { useRegisterCommandContext } from '@/components/command/command-context'
import { isActiveSubscription } from '@/lib/subscription-records'
import {
  copyDocumentMarkdown, copyDocumentTitle, copyDocumentUrl, DOCUMENT_TEMPLATE_APPLIED_EVENT, documentOwner, documentRichBody, renameDocument, toggleDocumentFavorite,
  type DocumentActionContext, type DocumentUiAction,
} from './document-actions'
import { DocumentAccessDialog, type DocumentAccessChange } from './document-access-dialog'
import { DocumentAuthorLabels } from './document-author-labels'
import { DocumentBreadcrumb, type DocumentOrigin } from './document-breadcrumb'
import { DocumentEditorPlaceholder } from './document-page-placeholder'
import { DeletedDocumentMenuItems } from './document-deleted-menu'
import { DocumentMetaLine } from './document-meta-line'
import { DocumentShare } from './document-share'
import { useDocumentAccess } from './use-document-access'
import { DocumentHistoryDialog } from './document-history-dialog'
import { documentPath } from '@/lib/app-routes'
import { moveDocumentSelection } from './move-document-selection'
import { DocumentMenuItems } from './document-menu'
import { DocumentSubscribersPopover } from './document-subscribers-popover'
import { DocumentTemplateButton } from './document-template-button'
import { DOCUMENT_PAGE_SHORTCUTS, useDocumentPageShortcuts, useDocumentUiActions } from './use-document-page-shortcuts'
import { canCommentOnDocument, canEditDocument, documentViewerRole } from './document-role'
import { DocumentInlineComments, DocumentResolvedCommentsButton, ResolvedCommentsPanel, type CommentDraft } from './inline-comments/document-inline-comments'
import { useInlineThreads } from './inline-comments/use-inline-threads'

type TitleSave = ((blur?: boolean) => Promise<unknown>) & { failed?: boolean }

// A reopened page can queue another title while the previous page still awaits its save.
const latestTitleWrite = new Map<string, symbol>()

export interface DocumentPageProps {
  origin?: DocumentOrigin
  data: BootstrapData
  document: FlowDocument
  /** Refreshes the page's document after a change; `saved` is the document a write answered with, applied without a request. */
  onReload: (saved?: FlowDocument) => Promise<void>
  onBack: () => void
  /** Open the history dialog on arrival (e.g. from a project resource menu). */
  openHistoryRequest?: boolean
  onHistoryRequestHandled?: () => void
  /** Mobile: opens the app sidebar from the header. */
  onOpenSidebar?: () => void
  /** In-app navigation (falls back to a full page load). */
  onNavigate?: (path: string) => void
  /** Set when the document is in the trash: the page is read-only and offers "Restore document". */
  deletedEntry?: TrashEntry
  /** Bootstrap has yet to confirm the cached workspace snapshot. */
  bodyPending?: boolean
}

function latestRevision(document: FlowDocument) {
  const revisions = document.revisions ?? []
  if (!revisions.length) return undefined
  let latest = revisions[0]
  for (const revision of revisions) if (Date.parse(revision.createdAt) > Date.parse(latest.createdAt)) latest = revision
  return latest
}

export function DocumentPage({ data, document: loadedDocument, onReload, onBack, origin, openHistoryRequest, onHistoryRequestHandled, onOpenSidebar, onNavigate, deletedEntry, bodyPending = false }: DocumentPageProps) {
  const { t } = useI18n()
  const deleted = Boolean(deletedEntry)
  const [written, setWritten] = useState<FlowDocument>()
  // The write response carries the body and its collaboration state together.
  const confirmed = !deleted && written?.id === loadedDocument.id && (written.version ?? 0) > (loadedDocument.version ?? 0) ? written : undefined
  const document = confirmed ?? loadedDocument
  if (written && !confirmed) setWritten(undefined)

  const { content, contentState } = document
  const contentData = documentRichBody(document)
  const projection = useMemo(() => ({ value: content, state: contentData ? JSON.stringify(contentData) : contentState }), [content, contentData, contentState])
  const [title, setTitle] = useState(document.title)
  const [body, setBody] = useState(projection)
  const [saveState, setSaveState] = useState<'idle' | 'saving' | 'error' | 'conflict' | 'iconError'>('idle')
  const [historyOpen, setHistoryOpen] = useState(false)
  const [menuOpen, setMenuOpen] = useState(false)
  const phone = usePhoneLayout()
  const [menuQuery, setMenuQuery] = useState('')
  const [metaOpen, setMetaOpen] = useState(false)
  const [shareOpen, setShareOpen] = useState(false)
  const shareState = useDocumentAccess(document.id, !deleted, { data, document })
  const [ownerOpen, setOwnerOpen] = useState(false)
  const [subscribersOpen, setSubscribersOpen] = useState(false)
  const [editorVersion, setEditorVersion] = useState(0)
  const [commentDraft, setCommentDraft] = useState<CommentDraft>()
  const [resolvedOpen, setResolvedOpen] = useState(false)
  const [commentGutter, setCommentGutter] = useState(false)
  const [liveEditor, setLiveEditor] = useState<Editor | null>(null)
  const persistEditorRef = useRef<(() => Promise<void>) | undefined>(undefined)
  const [authorNamesOpen, setAuthorNamesOpen] = useState(() => readDocumentViewOption(document.id, 'authors', false))
  const [presence, setPresenceState] = useState<User[]>([])
  // Awareness changes on every cursor move; re-render only when the set of
  // people changes (a re-render can dispatch editor transactions, which move
  // awareness again).
  const setPresence = useCallback((users: User[]) => setPresenceState(current => current.length === users.length && current.every((user, index) => user.id === users[index]?.id) ? current : users), [])
  const [shell, setShell] = useState<HTMLElement | null>(null)
  const [subscriptionBusy, setSubscriptionBusy] = useState(false)
  const [accessOpen, setAccessOpen] = useState(false)
  const [accessBusy, setAccessBusy] = useState(false)
  const [permissions, setPermissions] = useState<DocumentPermission[]>([])
  const [accessMembers, setAccessMembers] = useState<{ scope: string; members: WorkspaceMember[] }>()
  const peopleScope = JSON.stringify([data.workspace.id, data.viewer.id, data.sync?.authzEpoch])
  const people = useResourcePeople(data.users, ownerOpen || subscribersOpen)
  const pending = useRef<number | undefined>(undefined)
  const bodyLoaded = Boolean(confirmed) || hasCreatedDocumentBody(document) || (bodyPending
    ? hasLoadedRouteDocumentBody(document) || Boolean(syncClientFor(data) && documentBodyLoaded(data, document))
    : documentBodyLoaded(data, document))
  const [shouldMountEditor, setShouldMountEditor] = useState(false)
  const [titleAtFocus, setTitleAtFocus] = useState<string>()

  useEffect(() => {
    // The title must get a paint before Tiptap's mount and plugin setup can block the main thread.
    let frame = window.requestAnimationFrame(() => {
      frame = window.requestAnimationFrame(() => setShouldMountEditor(true))
    })
    return () => window.cancelAnimationFrame(frame)
  }, [])

  const navigate = useCallback((path: string) => { if (onNavigate) onNavigate(path); else window.location.assign(path) }, [onNavigate])
  const ctx: DocumentActionContext = { data: people === data.users ? data : { ...data, users: people }, reload: onReload, navigate, t }
  const favorite = data.favorites.some(item => item.resourceType === 'document' && item.resourceId === document.id) || document.favorite
  const subscribed = data.subscriptions.some(item => item.resourceType === 'document' && item.resourceId === document.id && isActiveSubscription(item)) || document.subscriberIds.includes(data.viewer.id)
  const collaborators = [...new Map(presence.filter(user => Boolean(user.id) && user.id !== data.viewer.id).map(user => [user.id, user])).values()]

  const [savedTitle, setSavedTitle] = useState<Pick<FlowDocument, 'id' | 'version' | 'title'>>()
  const localTitle = savedTitle?.id === document.id && savedTitle.title === document.title
    && (document.version ?? 0) >= (savedTitle.version ?? 0)
  useResetOnChange([document.title], () => {
    if (savedTitle?.id === document.id && (document.version ?? 0) < (savedTitle.version ?? 0)) return
    if (saveState === 'error' || saveState === 'conflict') {
      if (localTitle) return
      if (document.updatedBy?.id !== data.viewer.id) return setSaveState('conflict')
      setSaveState('idle')
    } else if (titleAtFocus !== undefined || saveState === 'saving') return
    setTitle(document.title)
  })
  useResetOnChange([projection.value, projection.state, contentState], () => {
    setBody(projection)
    // An unjoined document can be replaced before the server has a Yjs base.
    if (!contentState) setEditorVersion(version => version + 1)
  })
  useEffect(() => { setDocumentContent(document.id, body.value, body.state); return () => clearDocumentContent(document.id) }, [document.id, body.value, body.state])
  const saveTitle = useRef<TitleSave | undefined>(undefined)
  const latestTitle = useRef<string | undefined>(document.title)
  useLayoutEffect(() => { latestTitle.current = localTitle ? undefined : document.title }, [document.title, localTitle])
  useLayoutEffect(() => { if (saveState === 'idle' && saveTitle.current?.failed) saveTitle.current = undefined }, [saveState])
  useEffect(() => registerSessionEditor(async () => saveTitle.current?.failed ? false : saveTitle.current?.(), () => { saveTitle.current = undefined }, undefined, () => !!saveTitle.current), [])
  useEffect(() => () => {
    window.clearTimeout(pending.current)
    if (!saveTitle.current?.failed) void saveTitle.current?.()
  }, [])

  const comments = data.comments[document.id] ?? NO_COMMENTS
  // Viewers and commenters read the document (the collaboration socket
  // enforces the same); commenters can still start and answer threads.
  const role = documentViewerRole(data, document, shareState.state.access?.viewerRole)
  const canEdit = !deleted && !bodyPending && bodyLoaded && canEditDocument(role)
  const canComment = !deleted && !bodyPending && bodyLoaded && canCommentOnDocument(role)
  const schedule = (input: Parameters<typeof updateDocument>[1]) => {
    if (!canEdit) return
    window.clearTimeout(pending.current)
    setSaveState('saving')
    const session = currentWriteSession()
    const renamed = () => latestTitle.current !== undefined && latestTitle.current !== document.title
    let sent = false, blurred = false
    const save: TitleSave = async (blur = false) => {
      blurred ||= blur
      if (sent) return
      sent = true
      window.clearTimeout(pending.current)
      pending.current = undefined
      const key = JSON.stringify([data.workspace.id, document.id])
      const attempt = Symbol()
      latestTitleWrite.set(key, attempt)
      return updateDocument(document.id, input, data.workspace.urlKey).catch(error => {
        if (latestTitleWrite.get(key) !== attempt) throw error
        if (blur || !blurred || session.aborted || saveTitle.current !== save || renamed()) throw error
        return updateDocument(document.id, input, data.workspace.urlKey)
      }).then(saved => {
        if (session.aborted) return
        setSavedTitle({ id: saved.id, version: saved.version, title: saved.title })
        refreshAfterConfirmedWrite(() => onReload(saved))
        if (saveTitle.current !== save) return
        saveTitle.current = undefined
        setSaveState('idle')
      }).catch(() => {
        blurred = false
        sent = false
        save.failed = true
        if (saveTitle.current === save) setSaveState(renamed() ? 'conflict' : 'error')
        return false
      }).finally(() => {
        if (latestTitleWrite.get(key) === attempt) latestTitleWrite.delete(key)
      })
    }
    saveTitle.current = save
    pending.current = window.setTimeout(() => void saveTitle.current?.(), 600)
  }

  const { resolved: resolvedThreads } = useInlineThreads(comments)
  const closeResolved = useCallback(() => setResolvedOpen(false), [])
  const startComment = (selection: { from: number; to: number; text: string }) => {
    if (!selection.text.trim()) return
    setCommentDraft({ from: selection.from, to: selection.to, text: selection.text })
    // Keystrokes go to the comment, never over the selected text.
    if (liveEditor && !liveEditor.isDestroyed) { liveEditor.commands.setTextSelection(selection.to); liveEditor.view.dom.blur(); window.getSelection()?.removeAllRanges() }
  }
  // Like the reference app: the selection goes to the floating chat as a chip and the editor lets go of it (the toolbar closes).
  // The quoted text keeps a faint highlight while its chip is in the chat.
  const askAgent = (selection: SelectedDescription, editor?: Editor) => askAgentAboutSelection(selection, editor ?? liveEditor ?? undefined)
  const moveSelectionToNewDocument = async (selection: SelectedDescription, editor?: Editor) => {
    if (!editor || !selection.text.trim()) return
    try {
      const firstLine = selection.text.split(/\r?\n/, 1)[0].trim().slice(0, 120)
      const { created, removed } = await moveDocumentSelection(editor, selection, content => createDocument({
        title: firstLine,
        ...content,
        projectIds: document.projectIds,
        teamIds: document.teamIds,
      }, data.workspace.urlKey))
      if (!removed) throw new Error(t('The selected content changed. The new document was created without removing the source.'))
      await persistEditorRef.current?.()
      refreshAfterConfirmedWrite(onReload)
      toast.success(t('Selection moved to new document'))
      navigate(documentPath(data.workspace.urlKey, created))
    } catch (error) {
      toast.error(error instanceof Error ? error.message : t('Could not move selection to new document'))
    }
  }
  // ⌘K offers "Move selection to new document" while the editor holds a text selection. The editor keeps its selection while
  // the palette has focus, so the command acts on what was selected before it opened.
  const hasTextSelection = useSyncExternalStore(
    useCallback((notify: () => void) => {
      if (!liveEditor || liveEditor.isDestroyed) return () => undefined
      liveEditor.on('selectionUpdate', notify)
      return () => { liveEditor.off('selectionUpdate', notify) }
    }, [liveEditor]),
    () => Boolean(liveEditor && !liveEditor.isDestroyed && !liveEditor.state.selection.empty
      && liveEditor.state.doc.textBetween(liveEditor.state.selection.from, liveEditor.state.selection.to).trim()),
  )
  const moveCurrentSelection = () => {
    if (!liveEditor || liveEditor.isDestroyed) return
    const { from, to } = liveEditor.state.selection
    void moveSelectionToNewDocument({ from, to, text: liveEditor.state.doc.textBetween(from, to, '\n') }, liveEditor)
  }
  useRegisterCommandContext(deleted ? undefined : { kind: 'document', document, onMoveSelection: canEdit && hasTextSelection ? moveCurrentSelection : undefined })
  const defaultDocumentIcon = !document.icon
  const lastRevision = latestRevision(document)
  // The server names who changed the document last, on every edit path; older documents fall back to the latest version.
  const updatedBy: User | undefined = document.updatedBy && { email: '', active: true, emailVerified: true, ...people.find(user => user.id === document.updatedBy?.id), ...document.updatedBy }
  const lastEditor = updatedBy ?? lastRevision?.author ?? document.creator
  // The latest version's own attribution ("via Flow" when the agent wrote it); without versions, the creation's.
  const lastEditorBot = document.updatedBy ? (document.updatedBy.id === document.creator.id ? document.botActor : undefined) : lastRevision ? lastRevision.botActor ?? undefined : document.botActor
  const lastEditedAt = document.updatedBy ? document.updatedAt : lastRevision?.createdAt ?? document.updatedAt
  const reminder = useDocumentReminder(document.id)

  const openHistory = () => { setMetaOpen(false); setMenuOpen(false); setHistoryOpen(true) }
  const historyRequestHandled = useRef(false)
  useEffect(() => {
    if (!openHistoryRequest) { historyRequestHandled.current = false; return }
    if (historyRequestHandled.current) return
    historyRequestHandled.current = true
    setHistoryOpen(true)
    onHistoryRequestHandled?.()
  }, [openHistoryRequest, onHistoryRequestHandled])
  const restoreRevision = async (revisionId: string) => {
    const restored = await restoreDocumentRevision(document.id, revisionId)
    setWritten(restored)
    setHistoryOpen(false)
    refreshAfterConfirmedWrite(() => onReload(restored))
    toast.success(t('Content has been restored.'), { id: 'document-version-restored' })
  }

  useEffect(() => {
    const onApplied = (event: Event) => {
      const saved = (event as CustomEvent<FlowDocument>).detail
      if (saved.id === document.id) setWritten(saved)
    }
    window.addEventListener(DOCUMENT_TEMPLATE_APPLIED_EVENT, onApplied)
    return () => window.removeEventListener(DOCUMENT_TEMPLATE_APPLIED_EVENT, onApplied)
  }, [document.id])

  const setAuthorNames = (value: boolean) => { setAuthorNamesOpen(value); writeDocumentViewOption(document.id, 'authors', value) }
  const toggleAuthorNames = () => setAuthorNames(!authorNamesOpen)
  const toggleSubscription = async () => {
    if (subscriptionBusy || deleted) return
    setSubscriptionBusy(true)
    try {
      if (subscribed) await removeSubscription('document', document.id)
      else await addSubscription('document', document.id)
      refreshAfterConfirmedWrite(async () => refreshResourcePreferences(data.workspace.urlKey))
      toast.success(t(subscribed ? 'Unsubscribed from document' : 'Subscribed to document'))
    } catch (error) {
      toast.error(error instanceof Error ? error.message : t('Could not update document subscription'))
    } finally { setSubscriptionBusy(false) }
  }
  const viewerOwnsDocument = documentOwner(document, people)?.id === data.viewer.id
  const canManageAccess = shareState.state.access?.canManage ?? (role === 'owner')
  // "Share…" opens the popover under the Share button; without share state from the server the staged-changes dialog stays the way in.
  const openShare = () => {
    if (shareState.state.status === 'unsupported') void openAccess()
    else window.setTimeout(() => setShareOpen(true), 0)
  }
  const openAccess = async () => {
    if (accessBusy) return
    setAccessBusy(true)
    try {
      const client = syncClientFor(data)
      const signal = client?.requestSignal() ?? new AbortController().signal
      const [permissions, members] = await Promise.all([
        listDocumentPermissions(document.id),
        loadResourceMembers(data, signal),
      ])
      if (signal.aborted) return
      setPermissions(permissions)
      setAccessMembers(members === data.members ? undefined : { scope: peopleScope, members })
      setAccessOpen(true)
    }
    catch (error) {
      const message = error instanceof Error ? error.message : t('Could not load document access')
      if (error instanceof SyncResetRequired || error instanceof ApiError && [401, 403].includes(error.status)) toast.error(message)
      else toast.error(message, { action: { label: t('Retry'), onClick: () => retryAccess(document.id, peopleScope) } })
    } finally { setAccessBusy(false) }
  }
  const retryAccess = useStableCallback((id: string, scope: string) => {
    if (!deleted && document.id === id && peopleScope === scope) return openAccess()
  })
  /** Applies every staged change in one replace request (atomic: all changes land or none). Rejects so the dialog stays open. */
  const saveAccess = async (changes: DocumentAccessChange[]) => {
    const touched = new Set(changes.map(change => `${change.subjectType}:${change.subjectId}`))
    const next = permissions.filter(item => !touched.has(`${item.subjectType}:${item.subjectId}`))
    for (const change of changes) if (change.role !== 'none') next.push({ subjectType: change.subjectType, subjectId: change.subjectId, role: change.role } as DocumentPermission)
    setPermissions(await replaceDocumentPermissions(document.id, next.map(item => ({ subjectType: item.subjectType, subjectId: item.subjectId, role: item.role }))))
    refreshAfterConfirmedWrite(onReload)
  }

  const openOwnerPicker = () => { setMetaOpen(true); setOwnerOpen(true) }
  const runUiAction = (action: DocumentUiAction) => {
    if (action === 'history') openHistory()
    else if (action === 'authors') toggleAuthorNames()
    else if (action === 'subscribers') setSubscribersOpen(true)
    else openOwnerPicker()
  }
  useDocumentUiActions(document.id, deleted ? {} : { history: openHistory, authors: toggleAuthorNames, subscribers: () => setSubscribersOpen(true), owner: openOwnerPicker })
  const openMenuAt = (shortcut: string) => { queueFlowMenuShortcut(shortcut); setMenuOpen(true) }
  useDocumentPageShortcuts({
    move: () => openMenuAt('⇧ P'),
    rename: () => void renameDocument(ctx, document),
    favorite: () => void toggleDocumentFavorite(ctx, document),
    remind: () => openMenuAt('⇧ H'),
    copyUrl: () => void copyDocumentUrl(ctx, document),
    copyTitle: () => void copyDocumentTitle(ctx, document),
    copyMarkdown: () => void copyDocumentMarkdown(ctx, document),
    toggleAuthors: toggleAuthorNames,
    subscribers: () => setSubscribersOpen(true),
    toggleSubscription: () => void toggleSubscription(),
    changeOwner: openOwnerPicker,
  }, !deleted)

  const documentUrlLabel = t('Copy document URL')
  const editorPlaceholder = <DocumentEditorPlaceholder/>

  // One agent task directory for the page: comment cards show their own sessions (the reference app answers inside the thread).
  // An issue made from a comment's selection goes to the document's team and project.
  return <SelectionIssueProvider value={{ teamId: document.teamIds[0], projectId: document.projectIds[0] }}><IssueAgentTasksProvider resourceType="document" issue={{ id: document.id }} data={data}><main className={`main-panel document-page${deleted ? ' is-deleted' : ''}${commentGutter && !deleted ? ' has-comment-gutter' : ''}`}>
    <header className="document-header">
      <div className="document-header-row"><div className="document-header-context">
      <button aria-label={t('Open sidebar')} className="document-mobile-menu" data-sidebar-trigger onClick={onOpenSidebar} type="button"><SidebarLeftIcon/></button>
      <div className="document-header-title-group">
      <DocumentBreadcrumb data={data} document={{ ...document, title }} origin={origin} onBack={onBack}/>
      {deleted && <span className="document-deleted-badge">{t('Deleted')}</span>}
      <div className="document-title-actions">
        {!deleted && <ScopedFlowTooltip label={t(favorite ? 'Unfavorite document' : 'Favorite document')} shortcut={DOCUMENT_PAGE_SHORTCUTS.favorite}>
          <button aria-checked={favorite} aria-label={t(favorite ? 'Remove from favorites' : 'Add to favorites')} className="document-icon-button" onClick={() => void toggleDocumentFavorite(ctx, document)} role="switch" type="button">{favorite ? <FlowFavoriteFilledIcon className="document-favorite-filled"/> : <FlowFavoriteIcon/>}</button>
        </ScopedFlowTooltip>}
        <DropdownMenu.Root open={menuOpen} onOpenChange={open => { setMenuOpen(open); if (!open) setMenuQuery('') }}>
          <DropdownMenu.Trigger asChild><button aria-label={t('Document options')} className="document-icon-button" type="button"><FlowOptionsIcon/></button></DropdownMenu.Trigger>
          <DropdownMenu.Portal>
            <FlowDropdownMenuContent label={t('Document actions')} className={`${phone && !deleted ? 'document-page-options' : ''} document-actions-menu`}>
              {phone && !deleted && <div className="document-page-options-search">
                <input aria-label={t('Command menu')} placeholder={t('Filter...')} value={menuQuery} onChange={event => setMenuQuery(event.target.value)} onKeyDown={event => {
                  if (event.key === 'Escape') return
                  event.stopPropagation()
                  if (!['ArrowDown', 'ArrowUp', 'Enter'].includes(event.key)) return
                  event.preventDefault()
                  const rows = event.currentTarget.closest('[role=menu]')?.querySelectorAll<HTMLElement>('.document-page-options-list > [role=menuitem]:not([data-disabled])')
                  const row = event.key === 'ArrowUp' ? rows?.[rows.length - 1] : rows?.[0]
                  if (event.key === 'Enter') row?.click()
                  else row?.focus()
                }}/>
              </div>}
              <div className={phone && !deleted ? 'document-page-options-list' : undefined} style={phone && !deleted ? undefined : { display: 'contents' }}>
                {deleted && deletedEntry
                  ? <DeletedDocumentMenuItems ctx={ctx} document={document} entry={deletedEntry}/>
                  : <DocumentMenuItems ctx={ctx} document={document} variant="page" phone={phone} query={phone ? menuQuery : ''} showAuthorNames={authorNamesOpen} onToggleAuthorNames={toggleAuthorNames} onOpenAccess={canManageAccess ? openShare : undefined} onUiAction={runUiAction} canDelete={shareState.state.access ? role === 'owner' : canManageAccess || viewerOwnsDocument}/>}
              </div>
            </FlowDropdownMenuContent>
          </DropdownMenu.Portal>
        </DropdownMenu.Root>
      </div>
      </div></div>
      <div className="document-header-actions">
        {(saveState === 'error' || saveState === 'conflict' || saveState === 'iconError') && <span className="document-save-state error">{t('Could not save')}</span>}
        {collaborators.slice(0, 4).map(user => { const name = user.displayName || user.name || '?'; return <UserAvatar className="document-presence__avatar" key={user.id} name={name} avatarUrl={user.avatarUrl} userId={user.id} title={t('{name} is editing').replace('{name}', () => name)}/> })}
        {!deleted && <DocumentShare ctx={ctx} document={document} open={shareOpen} onOpenChange={setShareOpen} shareState={shareState}/>}
        {!deleted && <DocumentResolvedCommentsButton count={resolvedThreads.length} open={resolvedOpen} onToggle={() => setResolvedOpen(open => !open)}/>}
        <ScopedFlowTooltip label={documentUrlLabel} shortcut={DOCUMENT_PAGE_SHORTCUTS.copyUrl}>
          <button aria-label={documentUrlLabel} className="document-icon-button" onClick={() => void copyDocumentUrl(ctx, document)} type="button"><FlowUrlIcon/></button>
        </ScopedFlowTooltip>
        {!deleted && <DocumentSubscribersPopover ctx={ctx} document={document} subscribed={subscribed} busy={subscriptionBusy} onToggleViewer={toggleSubscription} open={subscribersOpen} onOpenChange={setSubscribersOpen}/>}
      </div>
      </div>
    </header>
    <article className="document-canvas">
      <div className="document-icon-row">
        {!canEdit
          ? <span className={`document-icon${defaultDocumentIcon ? ' is-empty' : ''}`}><DocumentGlyph document={document}/></span>
          : <DocumentIconPicker document={document} onChange={visual => void updateDocument(document.id, visual, data.workspace.urlKey)
            .then(saved => refreshAfterConfirmedWrite(() => onReload(saved))).catch(() => setSaveState(state => state === 'idle' ? 'iconError' : state))} triggerClassName={`document-icon${defaultDocumentIcon ? ' is-empty' : ''}`}/>}
      </div>
      <div className="document-title-editor"><input
        aria-label={t('Document title')}
        className="document-title"
        onBlur={() => { setTitleAtFocus(undefined); if (!saveTitle.current && titleAtFocus !== document.title) setTitle(document.title); else if (canEdit && saveState !== 'conflict' && title !== document.title) void saveTitle.current?.(true) }}
        onChange={event => { setTitle(event.target.value); schedule({ title: event.target.value }) }}
        onFocus={() => { setTitleAtFocus(document.title) }}
        onKeyDown={event => {
          if (event.key !== 'Escape' || event.nativeEvent.isComposing || (saveTitle.current && pending.current === undefined)) return
          window.clearTimeout(pending.current)
          pending.current = undefined
          saveTitle.current = undefined
          setSaveState('idle')
          setTitle(document.title)
          event.currentTarget.blur()
        }}
        placeholder={t('New document')}
        readOnly={!canEdit}
        value={title}
      />
        {canEdit && <DocumentTemplateButton ctx={ctx} document={document} hasTypedContent={Boolean(body.value.trim())}/>}
      </div>
      <DocumentMetaLine ctx={ctx} document={document} lastEditor={lastEditor} lastEditorBot={lastEditorBot ?? undefined} lastEditedAt={lastEditedAt} empty={!body.value.trim()} open={metaOpen} onOpenChange={next => { setMetaOpen(next); if (!next) setOwnerOpen(false) }} ownerOpen={ownerOpen} onOwnerOpenChange={setOwnerOpen} onShowHistory={openHistory} readOnly={deleted}/>
      <div className="document-editor-shell" ref={setShell}>
        <DocumentAuthorLabels document={document} editor={liveEditor} enabled={authorNamesOpen} lastEditor={lastEditor} shell={shell} state={body.state}/>
        {!bodyLoaded || !shouldMountEditor ? editorPlaceholder : <DocumentContentProvider documentId={document.id} content={body.value} contentState={body.state} presence={presence}>
          {deleted || bodyPending
            ? <IssueDescriptionEditor ariaLabel={t('Document content')} className="document-editor" editorRef={setLiveEditor} key={`read-only:${document.id}`} loadingFallback={editorPlaceholder} placeholder="" readOnly state={body.state} users={data.users} value={body.value}/>
            : <CollaborativeEditor data={data} document={document} value={projection.value} state={projection.state} editorKey={`${document.collaborationId || document.id}:${editorVersion}`} className="document-editor" presence={presence} onPresence={setPresence} showPresence={false}
              readOnly={!canEdit} editorRef={setLiveEditor} loadingFallback={editorPlaceholder}
              onPersistReady={persist => { persistEditorRef.current = persist }}
              onUploadFile={async file => (await uploadDocumentAttachment(document.id, file)).url}
              selectionActions={documentSelectionActions({ data, document, t, onAskAgent: askAgent, onComment: canComment ? startComment : undefined })}
              onChange={snapshot => setBody({ value: snapshot.markdown, state: snapshot.documentJSON })}/>}
        </DocumentContentProvider>}
        {!deleted && <DocumentInlineComments data={data} document={document} comments={comments} editor={liveEditor} shell={shell} draft={commentDraft} onDraftChange={setCommentDraft} canComment={canComment} canEdit={canEdit} visible onReload={onReload} onGutterChange={setCommentGutter} onPersist={() => persistEditorRef.current?.() ?? Promise.resolve()}/>}
      </div>
    </article>
    {resolvedOpen && !deleted && <ResolvedCommentsPanel data={data} document={document} comments={comments} editor={liveEditor} canComment={canComment} canEdit={canEdit} onReload={onReload} onClose={closeResolved}/>}
    {!deleted && <DocumentHistoryDialog document={document} onOpenChange={setHistoryOpen} onRestore={restoreRevision} open={historyOpen}/>}
    {!deleted && <DocumentAccessDialog data={accessMembers?.scope === peopleScope ? { ...data, members: accessMembers.members } : data} document={document} onOpenChange={setAccessOpen} onSave={saveAccess} open={accessOpen} permissions={permissions}/>}
    <DocumentCustomReminderDialog onOpenChange={reminder.setCustomOpen} onRemind={reminder.remind} open={reminder.customOpen}/>
  </main></IssueAgentTasksProvider></SelectionIssueProvider>
}

const NO_COMMENTS: Comment[] = []

function readDocumentViewOption(id: string, key: string, fallback: boolean) { try { const value = localStorage.getItem(`flow:document:${id}:${key}`); return value === null ? fallback : value === 'true' } catch { return fallback } }
function writeDocumentViewOption(id: string, key: string, value: boolean) { try { localStorage.setItem(`flow:document:${id}:${key}`, String(value)) } catch { /* View preferences are best-effort. */ } }
