import { useEffect, useMemo, useRef, type ComponentProps, type ReactNode } from 'react'
import { documentSourceToDoc } from '@/components/documents/document-json-doc'
import { DocumentBlocks } from '@/components/documents/document-json-view'
import { NearEditor } from '@/components/editor/near-editor'
import { editorMarkdown } from '@/components/editor/editor-markdown'
import { EditorContent, useEditor } from '@tiptap/react'
import { ClipboardOrigin } from '@/components/editor/clipboard-origin'
import { FlowStarterKit } from '@/components/editor/flow-starter-kit'
import { LinkBehavior } from '@/components/editor/link-behavior'
import { EmbedNode } from '@/components/editor/embeds/embed-extension'
import { MentionChipNode } from '@/components/editor/mentions/mention-chip-extension'
import { useMentionConversion } from '@/components/editor/mentions/use-mention-conversion'
import { DescriptionImage } from '@/components/issue/editor/image-extension'
import { DescriptionFile, DescriptionVideo } from '@/components/issue/editor/file-extension'
import { structuredBlocks } from '@/components/issue/editor/structured-blocks'
import { MathBlock } from '@/components/issue/editor/math-extension'
import '@/components/issue/issue-description-editor.css'
import '@/components/editor/rich-text-body.css'
import { useOptionalTranslate } from '@/i18n/i18n'

type CommentProps = { body: string; data?: Record<string, unknown>; version?: number }

// Only defer whole words and a single bold span separated by spaces.
const words = /^[\p{L}\p{N}]+(?: [\p{L}\p{N}]+)*$/u
const simpleBold = /^(?:[\p{L}\p{N}]+ )*\*\*[\p{L}\p{N}]+(?: [\p{L}\p{N}]+)*\*\*(?: [\p{L}\p{N}]+)*$/u

function needsRichView(body: string, data?: Record<string, unknown>) {
  return validDocument(data) || /[[\]`|@$<>\\]|::|~~~|https?:|www\.|\b[A-Z][A-Z0-9]*-\d+|^(?: {4}|\t)/im.test(body)
}

export function ActivityComment(props: CommentProps) {
  const t = useOptionalTranslate()
  const { body, data } = props
  // A literal paragraph has no interactive nodes, marks or references.
  if (!data && words.test(body)) {
    return <div><div contentEditable={false} role="document" aria-label={t('Comment')} translate="no" className="tiptap ProseMirror"><p>{body}</p></div></div>
  }
  return <NearEditor full={validDocument(data) || (!words.test(body) && !simpleBold.test(body))} preview={<CommentPreview {...props}/>}>
    <RichComment {...props} immediate/>
  </NearEditor>
}

function CommentPreview({ body, data }: CommentProps) {
  const t = useOptionalTranslate()
  return <>
    <SelectionQuote data={data}/>
    <div role="document" aria-label={t('Comment')} translate="no" className="tiptap ProseMirror">
      <DocumentBlocks doc={documentSourceToDoc({ content: body, contentData: data })}/>
    </div>
  </>
}

export function NearTextField({ label, value, field, children }: {
  label: string
  value: string
  field: NonNullable<ComponentProps<typeof NearEditor>['field']>
  children: (focus: boolean, preview: ReactNode) => ReactNode
}) {
  const preview = <FieldPreview label={label} value={value}/>
  return <NearEditor field={field} full={needsRichView(value)} preview={<div className="mention-text-field">{preview}</div>}>
    {focus => children(focus, preview)}
  </NearEditor>
}

function FieldPreview({ label, value }: { label: string; value: string }) {
  return <div className="issue-description-root">
    <div aria-label={label} role="document" translate="no" className="tiptap ProseMirror flow-prosemirror description-editor">
      <DocumentBlocks doc={documentSourceToDoc({ content: value })}/>
    </div>
  </div>
}

function SelectionQuote({ data }: Pick<CommentProps, 'data'>) {
  const selection = data?.selection as { issueId?: string; text?: string; from?: number; to?: number } | undefined
  return selection?.text && <button className="comment-selection-quote" type="button" onClick={() => window.dispatchEvent(new CustomEvent('flow-reveal-description-selection', { detail: selection }))}>{selection.text}</button>
}

export function RichComment({ body, data, version, immediate = false }: CommentProps & { immediate?: boolean }) {
  const t = useOptionalTranslate()
  const initial = commentContent(body, data)
  const editor = useEditor({
    immediatelyRender: immediate,
    editable: false,
    extensions: [FlowStarterKit.configure({ link: { openOnClick: false, autolink: true, linkOnPaste: true } }), LinkBehavior, ClipboardOrigin, editorMarkdown(), MathBlock, MentionChipNode, EmbedNode, DescriptionImage, DescriptionFile.configure({ preview: false }), DescriptionVideo, ...structuredBlocks],
    content: initial.content,
    contentType: initial.contentType,
    editorProps: { attributes: { role: 'document', 'aria-label': t('Comment') } },
  })

  const contentKey = useMemo(() => `${version ?? ''}:${body}:${data ? JSON.stringify(data) : ''}`, [body, data, version])
  const appliedKey = useRef(contentKey)
  useEffect(() => {
    if (!editor || editor.isDestroyed || appliedKey.current === contentKey) return
    appliedKey.current = contentKey
    const next = commentContent(body, data)
    // Mention node views render with flushSync, which React rejects inside an effect, so set the content right after it.
    queueMicrotask(() => {
      if (!editor.isDestroyed) editor.commands.setContent(next.content, { contentType: next.contentType })
    })
  }, [body, contentKey, data, editor])
  // After the content effect: the references in the new content become mentions (display only).
  useMentionConversion(editor, contentKey, true, !validDocument(data))

  if (!editor) return <div aria-label={t('Comment')} role="document"><p>{body}</p></div>
  return <><SelectionQuote data={data}/><EditorContent editor={editor}/></>
}

function commentContent(body: string, data?: Record<string, unknown>) {
  if (validDocument(data)) return { content: data, contentType: 'json' as const }
  return { content: body || ' ', contentType: 'markdown' as const }
}

function validDocument(value?: Record<string, unknown>): value is Record<string, unknown> {
  return value?.type === 'doc' && Array.isArray(value.content)
}
