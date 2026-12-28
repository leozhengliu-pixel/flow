import { useEditorPrinting } from './editor-viewport'
import { ArrowUp, Paperclip } from 'lucide-react'
import { AttachmentIcon, CommentSendIcon } from '@/components/issue/issue-icons'
import Placeholder from '@tiptap/extension-placeholder'
import { ClipboardOrigin } from '@/components/editor/clipboard-origin'
import { FlowStarterKit } from '@/components/editor/flow-starter-kit'
import { EditorContent, useEditor } from '@tiptap/react'
import { BubbleMenu } from '@tiptap/react/menus'
import { SelectionToolbar } from '@/components/issue/editor/selection-toolbar'
import { showsSelectionToolbar } from '@/components/issue/editor/selection-toolbar-visibility'
import { handleSelectionShortcut } from '@/components/issue/editor/selection-shortcuts'
import { structuredBlocks } from '@/components/issue/editor/structured-blocks'
import { isMathInput, MathBlock } from '@/components/issue/editor/math-extension'
import { editorMarkdown } from '@/components/editor/editor-markdown'
import { MarkdownPaste } from './markdown-paste'
import { useComposerSelectionActions } from './selection-issue'
import { Button } from '@/components/ui/button'
import { readComposerDraft, type ComposerDraftType } from '@/lib/composer-drafts'
import { composerDraftAutosave, draftFingerprint, linkedDraft, serverDraftId, wasDiscardedDraft, type DetachedDraft, type DraftSaveInput, type FailedPost } from '@/lib/draft-autosave'
import type { Draft, User } from '@/types/flow'
import type { Editor } from '@tiptap/react'
import { usePeopleDirectory } from '@/components/property/people-context'
import { MentionChipNode } from '@/components/editor/mentions/mention-chip-extension'
import { MentionLinksExtension } from '@/components/editor/mentions/mention-links-extension'
import { mentionMarkdown } from '@/components/editor/mentions/mention-model'
import { insertMentionOption, type MentionOption } from '@/components/editor/mentions/mention-options'
import { LinkBehavior } from '@/components/editor/link-behavior'
import { EmbedPasteNode } from '@/components/editor/embeds/embed-extension'
import { useMentionOptions } from '@/components/editor/mentions/use-mention-options'
import { useAgentEntityData } from '@/components/agent/agent-entity-data'
import { MentionMenu } from '@/components/issue/editor/mention-menu'
import { DescriptionImage, insertImageFiles } from '@/components/issue/editor/image-extension'
import { DescriptionFile, DescriptionVideo, insertEmbedFiles } from '@/components/issue/editor/file-extension'
import '@/components/issue/issue-description-editor.css'
import { useEffect, useInsertionEffect, useMemo, useRef, useState } from 'react'
import { useLatestRef } from '@/hooks/use-latest-ref'
import { bindImageUpload } from './image-upload-binding'
import { commentShortcutMatches } from '@/lib/runtime-preferences'
import { handleEmoticonInput } from './emoticon-input'
import { useI18n } from '@/i18n/i18n'
import { mentionTriggerBeforeCaret } from '@/lib/mention-trigger'
import { encodeDirectiveUrl } from '@/lib/directive-url'

type DetachedPost = FailedPost & { draft?: DetachedDraft; error: string; id: string }

type ComposerProps = { users?:User[]; placeholder?: string; initialValue?: string; initialData?: Record<string,unknown>; compact?: boolean; mobileIssue?: boolean; onCancel?: () => void; onSent?: () => void; onCreateComment?: (body: string, data: Record<string, unknown> | undefined, creationKey: string) => Promise<void>; onSubmit?: (body: string, bodyData?: Record<string, unknown>) => Promise<void>; onAttach?:()=>void; onUpload?: (file: File) => Promise<string>; draftType?: ComposerDraftType; draftResourceId?: string; drafts?: Draft[]; draftTitle?: string; draftMetadata?: Record<string, unknown> }

export function Composer(props: ComposerProps) {
  // A composer edits one draft context: another issue gets its own editor and draft, so no text or draft crosses over.
  const entityData = useAgentEntityData()
  return <ComposerEditor entityData={entityData} key={props.draftType && props.draftResourceId ? `${entityData?.workspace.id}:${props.draftType}:${props.draftResourceId}` : 'composer'} {...props}/>
}

function ComposerEditor({ entityData, placeholder = 'Leave a comment…', initialValue = '', initialData, compact = false, mobileIssue = false, onCancel, onSent, onSubmit, onCreateComment, onAttach, onUpload, draftType, draftResourceId, drafts = [], draftTitle = '', draftMetadata, users }: ComposerProps & { entityData: ReturnType<typeof useAgentEntityData> }) {
  const { t } = useI18n()
  const directory=usePeopleDirectory()
  const mentionUsers=(users??[...directory.users.values()]).filter(user=>user.active&&(!user.app||user.appScopes?.includes('app:mentionable')))
  const [mention,setMention]=useState<{query:string;from:number;to:number;index:number}>()
  const mentionRef=useLatestRef(mention)
  const entityDataRef=useLatestRef(entityData)
  const [getEntityData]=useState(()=>()=>entityDataRef.current)
  const mentionOptionList=useMentionOptions({active:Boolean(mention),query:mention?.query??'',users:mentionUsers})
  const optionsRef=useLatestRef(mentionOptionList)
  const updateMention=(editor:Editor)=>{const {$from,empty}=editor.state.selection;const match=empty&&!$from.parent.type.spec.code?$from.parent.textBetween(0,$from.parentOffset,' ',' ').match(mentionTriggerBeforeCaret()):null;const next=match?{query:match[1],from:$from.pos-match[1].length-1,to:$from.pos,index:0}:undefined;mentionRef.current=next;setMention(next)}
  const insertMention=(editor:Editor,option:MentionOption)=>{const range=mentionRef.current;if(!range)return;insertMentionOption(editor.view,range,option);editor.commands.focus();mentionRef.current=undefined;setMention(undefined)}
  const [restored] = useState(() => restoreComposerDraft(draftType, draftResourceId, draftMetadata, drafts, entityData?.workspace.id))
  const revision = useRef(0)
  const touched = useRef(!!restored?.body)
  const autosave = restored?.autosave
  const initialBody = restored?.body ?? initialValue
  const initialDocument = restored?.document ?? initialData
  const onUploadRef = useLatestRef(onUpload)
  const [saving, setSaving] = useState(false), [error, setError] = useState(''), [empty, setEmpty] = useState(!commentSendable(initialBody, initialDocument)), [draftBody, setDraftBody] = useState(initialBody), [draftDocument, setDraftDocument] = useState(initialDocument)
  // Like the reference app, selecting text in a comment offers "Create issue from selection" and "Ask agent" on the formatting toolbar.
  const selectionActions = useComposerSelectionActions()
  const selectionActionsRef = useLatestRef(selectionActions)
  const editorRef = useRef<Editor | null>(null)
  // Comment boxes sit in cards, popovers and scrolling panels that would clip the toolbar, so it floats in the page body
  // (fixed); inside a dialog (whose outside does not take clicks) it stays next to the editor.
  const rootRef = useRef<HTMLDivElement>(null)
  const [toolbarHost, setToolbarHost] = useState<'body' | 'editor'>()
  useEffect(() => { setToolbarHost(rootRef.current?.closest('[role="dialog"]') ? 'editor' : 'body') }, [])
  const editor = useEditor({
    immediatelyRender: false,
    // Headings, collapsible sections and checklists back the selection toolbar's text-style, collapse and list menus.
    extensions: [FlowStarterKit.configure({ heading: { levels: [1, 2, 3, 4] }, link: { openOnClick: false, autolink: true, linkOnPaste: true } }), LinkBehavior, ClipboardOrigin, MathBlock, editorMarkdown(), MarkdownPaste, ...structuredBlocks, EmbedPasteNode, MentionChipNode, MentionLinksExtension.configure({ getData: getEntityData }), DescriptionImage, DescriptionFile, DescriptionVideo, Placeholder.configure({ placeholder: t(placeholder) })],
    content: initialDocument?.type === 'doc' ? initialDocument : initialBody,
    contentType: initialDocument?.type === 'doc' ? 'json' : 'markdown',
    editorProps: { handleTextInput: handleEmoticonInput, attributes: { class: 'comment-prosemirror', role: 'textbox', 'aria-label': t(placeholder), 'aria-multiline': 'true' }, handleKeyDown: (_view, event) => { const current=mentionRef.current;if(current&&!event.isComposing){const options=optionsRef.current;if(event.key==='Escape'){setMention(undefined);mentionRef.current=undefined;return true}if(options.length&&(event.key==='ArrowDown'||event.key==='ArrowUp')){const next={...current,index:(current.index+(event.key==='ArrowDown'?1:-1)+options.length)%options.length};mentionRef.current=next;setMention(next);event.preventDefault();return true}if(options.length&&(event.key==='Enter'||event.key==='Tab')&&editor){event.preventDefault();insertMention(editor,options[current.index]??options[0]);return true}} if (!event.isComposing && !isMathInput(_view.state) && commentShortcutMatches(event)) { event.preventDefault(); void submit(); return true } if (handleSelectionShortcut(event, _view.state.selection, _view.state.doc, selectionActionsRef.current, editorRef.current)) return true; if (event.key === 'Escape' && onCancel) { event.preventDefault(); onCancel(); return true } return false } },
    onUpdate: ({editor}) => { revision.current++; touched.current = true; const json = editor.getJSON() as Record<string, unknown>; setDraftDocument(json); const text = commentText(editor); setEmpty(!commentSendable(text, json)); setDraftBody(text);updateMention(editor) },
    onSelectionUpdate:({editor})=>updateMention(editor),
  })
  useEffect(() => {
    if (draftType !== 'comment' || !draftResourceId || !autosave?.pristine || touched.current || !editor?.isEmpty) return
    const late = restoreComposerDraft(draftType, draftResourceId, draftMetadata, drafts, entityData?.workspace.id, false)
    if (!late?.body) return
    const doc = late.document?.type === 'doc' ? late.document : undefined
    editor.commands.setContent(doc ?? late.body, { contentType: doc ? 'json' : 'markdown', emitUpdate: true })
    touched.current = false // Rendering saved content isn't an edit.
  }, [editor, autosave, drafts, draftType, draftResourceId, draftMetadata, entityData?.workspace.id])
  // The draft is saved by what it contains, not by render: a parent re-render (a new metadata object) with the same content
  // saves nothing, and an emptied composer has no draft. The context's autosave debounces, serializes and retries.
  const draftInput: DraftSaveInput | null | undefined = !autosave || !draftType || !draftResourceId || saving ? undefined
    : commentSendable(draftBody, draftDocument) ? { type: draftType, resourceId: draftResourceId, title: draftTitle, body: commentBody(draftBody, draftDocument), metadata: { ...draftMetadata, bodyData: draftDocument } } : null
  const draftInputRef = useLatestRef(draftInput)
  const draftKey = draftInput === undefined ? '' : draftInput === null ? 'empty' : draftFingerprint(draftInput)
  useEffect(() => {
    const input = draftInputRef.current
    if (autosave && touched.current && input !== undefined) autosave.schedule(input)
  }, [autosave, draftInputRef, draftKey])
  // Leaving the composer saves what is still waiting for the autosave delay, to this composer's own draft.
  useEffect(() => () => autosave?.flush(), [autosave])
  useInsertionEffect(() => { editorRef.current = editor })
  useEffect(() => {
    if (!editor) return
    bindImageUpload(editor, file => {
      const upload = onUploadRef.current
      if (!upload) return Promise.reject(new Error('Upload unavailable'))
      return upload(file)
    })
  }, [editor, onUploadRef])
  const attachFiles = () => {
    if (onUploadRef.current && editor) {
      pickComposerFiles(files => {
        const images = files.filter(file => file.type.startsWith('image/'))
        const rest = files.filter(file => !file.type.startsWith('image/'))
        if (images.length) insertImageFiles(editor.view, images, editor.storage.image.upload)
        // Each file goes after the one before it: a plain insert would replace the image that is still selected.
        for (const file of rest) insertEmbedFiles(editor.view, [file], editor.storage.image.upload, editor.state.doc.content.size)
      })
      return
    }
    onAttach?.()
  }
  // A new comment leaves the composer the moment it is sent (the timeline shows it at once, pending); a failed send puts the
  // draft back, mentions and attachments included. An edit keeps its text until the save finishes.
  // An edit starts from the comment's own text; a restored draft is still a new comment.
  const editing = Boolean(initialValue || initialData)
  // The draft being sent leaves the context with it: it is deleted once the comment is in (after any save it still has in
  // flight, so it cannot come back), or handed back when the send fails.
  const failedSend = useRef<FailedPost>(undefined)
  const [detached, setDetached] = useState<DetachedPost[]>([])
  const sending = useRef(0)
  const submit = async (pending?: DetachedPost) => {
    if (!editor) return
    // Restored text sent with the button or the keyboard is the same retry.
    const failed = pending ?? (autosave ? autosave.failedPost : failedSend.current)
    const json = pending ? pending.json : editor.getJSON() as Record<string, unknown>
    const body = pending ? pending.body : commentBody(commentText(editor), json)
    const immediate = !editing
    if (!body || (!immediate && (saving || sending.current))) return
    const unchanged = failed && failed.body === body && JSON.stringify(failed.json) === JSON.stringify(json)
    const creationKey = unchanged ? failed.creationKey : onCreateComment && crypto.randomUUID()
    if (pending) setDetached(posts => posts.filter(post => post !== pending))
    else {
      failedSend.current = undefined
      setError('')
    }
    sending.current++
    const sentDraft = pending ? pending.draft : autosave?.detach()
    if (immediate) { if (!pending) editor.commands.clearContent() } else setSaving(true)
    const submitted = revision.current
    try {
      const posted = Promise.resolve(onCreateComment && creationKey ? onCreateComment(body, json, creationKey) : onSubmit?.(body, json))
      await (sentDraft?.trackPost(body, posted) ?? posted)
      if (!pending && !detached.length && sending.current === 1 && rootRef.current && submitted === revision.current) {
        if (!immediate) editor.commands.clearContent()
        onSent?.()
      }
    } catch (reason) {
      const message = reason instanceof Error ? reason.message : 'Comment could not be submitted'
      if (immediate) {
        const failed = { body, json, creationKey }
        if (!rootRef.current) {
          // An editor opened since this send may already own a different draft.
          if (autosave && sentDraft?.restore()) autosave.rememberFailedPost(failed)
          return
        }
        if (editor.isEmpty && json?.type === 'doc') {
          if (sentDraft && !sentDraft.restore()) void sentDraft.discard()
          if (autosave) autosave.rememberFailedPost(failed)
          else failedSend.current = failed
          editor.commands.setContent(json, { emitUpdate: true })
        } else {
          // Each earlier send keeps its own draft and Retry alongside the current text.
          const post = { ...failed, draft: sentDraft, error: message, id: creationKey ?? crypto.randomUUID() }
          setDetached(posts => [...posts, post])
          editor.commands.focus('end')
          return
        }
        editor.commands.focus('end')
      } else sentDraft?.restore()
      setError(message)
    } finally {
      sending.current--
      if (!immediate) setSaving(false)
    }
  }
  const retries = detached.map(post => <div key={post.id} className="composer-error" role="alert">
    <span>{post.error} · <span data-i18n-ignore>{post.body.slice(0, 60)}</span></span>
    <button type="button" onClick={() => void submit(post)}>Retry</button>
  </div>)
  const toolbar = useMemo(() => editor && <SelectionToolbar editor={editor} actions={selectionActions}/>, [editor, selectionActions])
  return <div className={`composer${compact ? ' compact' : ''}`} ref={rootRef} style={{position:'relative', display: useEditorPrinting() ? 'none' : undefined}}>
    <EditorContent editor={editor}/>
    {editor && toolbarHost && <BubbleMenu editor={editor} appendTo={toolbarHost === 'body' ? () => document.body : undefined} style={{ zIndex: 690 }} options={{ strategy: toolbarHost === 'body' ? 'fixed' : 'absolute', placement: 'top', offset: 6, shift: { padding: 12 }, flip: true }} shouldShow={showsSelectionToolbar}>{toolbar}</BubbleMenu>}
    {retries}
    {error &&<div className="composer-error" role="alert">{error}<button type="button" onClick={() => void submit()}>Retry</button></div>}
    <div className="composer-toolbar"><div className="composer-tools">
      <button type="button" aria-label="Attach images, files, or videos" onClick={attachFiles}>{mobileIssue ? <AttachmentIcon size={14}/> : <Paperclip size={14}/>}</button>
    </div><div className="composer-submit">{onCancel && <Button className="composer-cancel" type="button" variant="ghost" size="sm" onClick={onCancel}>Cancel</Button>}<Button className="composer-send" type="button" size="icon" aria-label="Submit comment" disabled={saving || empty} onClick={() => void submit()}>{mobileIssue ? <CommentSendIcon size={14}/> : <ArrowUp size={14}/>}</Button></div></div>
    {mention&&editor&&<MentionMenu options={mentionOptionList} selectedIndex={mention.index} anchor={caretAnchor(editor,mention.to)} query={mention.query} onSelect={option=>insertMention(editor,option)}/>}
  </div>
}

/**
 * The draft a composer opens with: what its context's autosave holds or is still saving (a composer mounting again while
 * its first save is on the way), else the saved draft from the drafts list or the local copy. A draft this page already
 * sent or discarded is never restored.
 */
function restoreComposerDraft(type: ComposerDraftType | undefined, resourceId: string | undefined, metadata: Record<string, unknown> | undefined, drafts: Draft[], workspaceId: string | undefined, includeLocal = true) {
  if (!type || !resourceId) return undefined
  const linked = includeLocal ? linkedDraft(drafts, resourceId, workspaceId, type) : undefined
  const listed = linked ?? drafts.find(item => item.type === type && item.resourceId === resourceId && !wasDiscardedDraft(serverDraftId(item)))
  if (!listed && !includeLocal) return
  const local = listed ? undefined : readComposerDraft(type, resourceId, workspaceId)
  const persisted = listed ?? (local && !wasDiscardedDraft(local.id) ? local : undefined)
  const autosave = composerDraftAutosave(type, typeof metadata?.resourceType === 'string' ? metadata.resourceType : '', resourceId, workspaceId, persisted)
  const restored = autosave.latest ?? persisted
  return { autosave, body: restored?.body, document: restored?.metadata?.bodyData as Record<string, unknown> | undefined }
}

function commentSendable(text?: string, document?: Record<string, unknown>) {
  return Boolean(text?.trim() || commentMediaMarkdown(document))
}

function commentBody(text?: string, document?: Record<string, unknown>) {
  return text?.trim() || commentMediaMarkdown(document)
}

function commentMediaMarkdown(node?: unknown) {
  const parts: string[] = []
  const walk = (value: unknown) => {
    if (!value || typeof value !== 'object') return
    const current = value as { type?: string; attrs?: { src?: string; alt?: string; title?: string; size?: unknown; contentType?: string }; content?: unknown[] }
    const src = current.attrs?.src && encodeDirectiveUrl(current.attrs.src)
    if (src && !src.startsWith('blob:') && !src.startsWith('data:')) {
      if (current.type === 'image') parts.push(`![${current.attrs?.alt || ''}](${src})`)
      if (current.type === 'video') parts.push(`::video[${current.attrs?.title || ''}](${src})`)
      if (current.type === 'file') parts.push(`::file[${current.attrs?.title || 'File'}](${src}){size="${current.attrs?.size ?? ''}" type="${current.attrs?.contentType ?? ''}"}`)
    }
    current.content?.forEach(walk)
  }
  walk(node)
  return parts.join('\n')
}

function pickComposerFiles(onFiles: (files: File[]) => void) {
  const input = document.createElement('input')
  input.type = 'file'
  input.multiple = true
  input.accept = 'image/*,video/*,*/*'
  input.addEventListener('change', () => {
    onFiles([...input.files ?? []])
    input.remove()
  })
  input.click()
}

function caretAnchor(editor: Editor, position: number) {
  try {
    const caret = editor.view.coordsAtPos(Math.min(position, editor.state.doc.content.size))
    return { left: caret.left, top: caret.top, bottom: caret.bottom }
  } catch {
    return { left: 8, top: 0, bottom: 38 }
  }
}

/** The comment's text body: plain text, with each mention as `@name` (people) or `[label](path)` (other resources) so agents and exports keep the references. */
function commentText(editor: Editor) {
  return editor.getText({ blockSeparator: '\n', textSerializers: { mention: ({ node }) => mentionMarkdown(node.attrs), mathBlock: ({ node }) => `$$\n${node.textContent}\n$$` } })
}
