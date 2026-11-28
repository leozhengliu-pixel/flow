/**
 * LS-0120 CollaborativeEditor — document wrapper + presence popovers + content context slot.
 */
import * as Popover from '@radix-ui/react-popover'
import { useEffect, useRef, type ReactNode } from 'react'
import type { Editor } from '@tiptap/react'
import { IssueDescriptionEditor, type DescriptionCheckpoint } from '@/components/issue/issue-description-editor'
import type { DescriptionSnapshot } from '@/components/issue/editor/editor-content'
import { base64ToBytes } from '@/lib/issue-collaboration'
import type { DescriptionSelectionActions } from '@/components/issue/editor/structured-blocks'
import { UserAvatar } from '@/components/ui/user-avatar'
import { usePhoneLayout } from '@/hooks/use-phone-layout'
import type { BootstrapData, FlowDocument, User } from '@/types/flow'
import './collaborative-editor.css'
import { ApiError } from '@/lib/api-client'
import { checkpointRichJSON, documentCheckpointBase, makeDocumentCheckpoint, minimumCheckpointDocumentSize, persistDocumentCheckpoint, type CheckpointBody } from '@/lib/document-checkpoint'
import { encodeStateVectorFromUpdate } from 'yjs'

export interface CollaborativeEditorProps {
  data: BootstrapData
  document: FlowDocument
  value: string
  state?: string
  editorKey?: string
  className?: string
  loadingFallback?: ReactNode
  placeholder?: string
  ariaLabel?: string
  presence: User[]
  onPresence: (users: User[]) => void
  onChange: (snapshot: Pick<DescriptionSnapshot, 'markdown' | 'documentJSON'>) => void
  /**
   * Persists the collaborative snapshot. `sync` lets the server store the Yjs
   * base state and prune the update ids it includes (log compaction) when
   * `expectedContentVersion` is still current; resolve with the saved document.
   */
  onPersist: (snapshot: DescriptionSnapshot, sync: { documentUpdateIds: string[]; expectedContentVersion: number; expectedVersion?: number }) => Promise<FlowDocument | void>
  /** Optional slot for DocumentContentContext consumers / agent / minimap hosts (LS-0211). */
  contentContext?: ReactNode
  /** When false, hide the inline presence strip (e.g. header already shows avatars). */
  showPresence?: boolean
  /** Uploads a pasted/dropped/picked file for this document and returns its served URL (no blob: URL is ever persisted). */
  onUploadFile?: (file: File) => Promise<string>
  onPersistReady?: (persist?: () => Promise<void>) => void
  /** Toolbar actions for the selection (create issue, ask agent, comment); buttons without a handler are hidden. */
  selectionActions?: DescriptionSelectionActions
  /** Viewers and commenters read the document; the server rejects their edits on the socket too. */
  readOnly?: boolean
  /** Receives the live editor (inline comments decorate and anchor in it). */
  editorRef?: (editor: Editor | null) => void
}

export function CollaborativeEditor({
  data,
  document,
  value,
  state,
  editorKey,
  className = 'document-editor',
  loadingFallback,
  placeholder = 'Start writing…',
  ariaLabel = 'Document content',
  presence,
  onPresence,
  onChange,
  onPersist,
  contentContext,
  showPresence = true,
  onUploadFile,
  onPersistReady,
  selectionActions,
  readOnly = false,
  editorRef,
}: CollaborativeEditorProps) {
  const phone = usePhoneLayout()
  // The collaborative base state's version: compaction is accepted only
  // against the current one, so it follows every saved document.
  const contentVersion = useRef(document.contentVersion ?? 0)
  useEffect(() => { contentVersion.current = Math.max(contentVersion.current, document.contentVersion ?? 0) }, [document.contentVersion])
  const checkpointBase = useRef<{
    document: FlowDocument
    body?: CheckpointBody
    vector?: Uint8Array
    receipt?: string
  }>({ document, receipt: document.checkpointReceipt })
  const large = (document.content?.length ?? 0) >= minimumCheckpointDocumentSize
  const workspace = data.workspace.urlKey
  const getBase = () => {
    if (checkpointBase.current.document.id !== document.id ||
        (checkpointBase.current.document.version ?? 0) < (document.version ?? 0) && !checkpointBase.current.receipt) {
      checkpointBase.current = { document, receipt: document.checkpointReceipt }
    }
    return checkpointBase.current
  }
  const rebase = (current: FlowDocument) => {
    checkpointBase.current = { document: current }
    contentVersion.current = current.contentVersion ?? 0
    return new ApiError('Could not save', 409, 'VERSION_CONFLICT', {
      documentContent: { id: current.collaborationId || current.id, version: current.contentVersion ?? 0, contentState: current.contentState },
    })
  }
  const persistCheckpoint = async (checkpoint: DescriptionCheckpoint, updateIds: string[]) => {
    const base = getBase()
    if (!base.document.contentData || !base.document.contentState) return false
    base.body ??= { markdown: base.document.content, rich: checkpointRichJSON(base.document.contentData) }
    const next = { markdown: checkpoint.markdown, rich: checkpointRichJSON(checkpoint.document) }
    const vector = base.vector ?? encodeStateVectorFromUpdate(base64ToBytes(base.document.contentState))
    const delta = await makeDocumentCheckpoint(base.body, next, checkpoint.updateSince(vector), base.receipt)
    if (!delta) return false
    try {
      const receipt = await persistDocumentCheckpoint(workspace, base.document, delta, updateIds)
      if (!receipt) return false
      checkpointBase.current = { document: base.document, body: next, vector: checkpoint.stateVector, receipt }
      onChange({ markdown: next.markdown, documentJSON: next.rich })
      return true
    } catch (error) {
      if (!(error instanceof ApiError)) throw error
      if (error.status === 409) throw rebase(await documentCheckpointBase(workspace, document.id))
      if (![404, 405, 422].includes(error.status)) throw error
      return false
    }
  }
  const collaborators = [...new Map(
    presence.filter(user => Boolean(user.id) && user.id !== data.viewer.id).map(user => [user.id, user]),
  ).values()]

  return (
    <div className="collaborative-editor" data-document-id={document.id} data-large-document={large || undefined}>
      {showPresence && collaborators.length > 0 && (
        <div aria-label="Active collaborators" className="collaborative-editor__presence">
          {collaborators.slice(0, 6).map(user => {
            const name = user.displayName || user.name || '?'
            return (
              <Popover.Root key={user.id}>
                <Popover.Trigger asChild>
                  <button
                    aria-label={`${name} is editing`}
                    className="collaborative-editor__presence-trigger"
                    title={`${name} is editing`}
                    type="button"
                  >
                    <UserAvatar className="collaborative-editor__avatar" name={name} userId={user.id} />
                  </button>
                </Popover.Trigger>
                <Popover.Portal>
                  <Popover.Content
                    align="center"
                    className="collaborative-editor__presence-popover"
                    data-flow-motion="floating"
                    side="bottom"
                    sideOffset={6}
                  >
                    <UserAvatar className="collaborative-editor__avatar" name={name} userId={user.id} />
                    <div>
                      <strong data-i18n-ignore>{name}</strong>
                      <span>Editing now</span>
                    </div>
                  </Popover.Content>
                </Popover.Portal>
              </Popover.Root>
            )
          })}
          {collaborators.length > 6 && (
            <span className="collaborative-editor__presence-more">+{collaborators.length - 6}</span>
          )}
        </div>
      )}
      {contentContext}
      <IssueDescriptionEditor
        compactInsertMenu={!phone}
        ariaLabel={ariaLabel}
        className={className}
        collaboration={{
          workspaceKey: data.workspace.urlKey,
          // A restored version starts a new realtime generation.
          documentId: document.collaborationId || document.id,
          contentState: document.contentState || undefined,
          documentVersion: document.contentVersion ?? 0,
          viewer: data.viewer,
          saveDelay: 600,
          allowDisconnectedSave: true,
          snapshotOnSave: large,
          onPresence,
          onCheckpoint: large ? persistCheckpoint : undefined,
          onPersist: async (snapshot, updateIds) => {
            const base = getBase()
            // Drain a prior receipt before a structural edit or a loss of
            // checkpoint support. Retry with the installed CRDT generation.
            if (base.receipt) throw rebase(await documentCheckpointBase(workspace, document.id))
            try {
              const saved = await onPersist(snapshot, {
                documentUpdateIds: updateIds, expectedContentVersion: contentVersion.current,
                ...(large ? { expectedVersion: base.document.version } : {}),
              })
              if (saved) {
                checkpointBase.current = { document: saved }
                if (typeof saved.contentVersion === 'number') contentVersion.current = saved.contentVersion
              }
            } catch (error) {
              if (error instanceof ApiError && error.status === 409 && error.current && typeof error.current === 'object' && 'id' in error.current) {
                throw rebase(error.current as FlowDocument)
              }
              throw error
            }
          },
        }}
        editorRef={editorRef}
        key={editorKey ?? `${document.id}`}
        loadingFallback={loadingFallback}
        readOnly={readOnly}
        onChange={onChange}
        onInsertImage={onUploadFile}
        onPersistReady={onPersistReady}
        outline
        placeholder={placeholder}
        selectionActions={selectionActions}
        state={state}
        users={data.users}
        value={value}
      />
    </div>
  )
}

export default CollaborativeEditor
