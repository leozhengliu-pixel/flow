import { useEffect, useLayoutEffect, useMemo, useRef, useState, type ClipboardEvent, type MouseEvent } from 'react'
import { createPortal } from 'react-dom'
import { documentSourceToDoc } from '@/components/documents/document-json-doc'
import { DocumentBlocks } from '@/components/documents/document-json-view'
import { NearEditor } from '@/components/editor/near-editor'
import { editorMarkdown } from '@/components/editor/editor-markdown'
import { ORDERED_LIST_MARKER_PATTERN } from '@tiptap/extension-list'
import { EditorContent, useEditor, type Editor, type JSONContent } from '@tiptap/react'
import { ClipboardOrigin, withClipboardMarker } from '@/components/editor/clipboard-origin'
import { FlowStarterKit } from '@/components/editor/flow-starter-kit'
import { TableKit, TableView } from '@tiptap/extension-table'
import '@/components/editor/table/table-body.css'
import { LinkBehavior } from '@/components/editor/link-behavior'
import { EmbedNode } from '@/components/editor/embeds/embed-extension'
import { MentionChipNode } from '@/components/editor/mentions/mention-chip-extension'
import { useMentionConversion } from '@/components/editor/mentions/use-mention-conversion'
import { DescriptionCalloutSchema } from '@/components/issue/editor/callout-extension'
import { DescriptionDiagram } from '@/components/issue/editor/diagram-extension'
import { DescriptionImage } from '@/components/issue/editor/image-extension'
import { DescriptionFile, DescriptionVideo } from '@/components/issue/editor/file-extension'
import { structuredBlocks } from '@/components/issue/editor/structured-blocks'
import { MathBlock } from '@/components/issue/editor/math-extension'
import '@/components/issue/issue-description-editor.css'
import '@/components/editor/rich-text-body.css'
import { useOptionalTranslate } from '@/i18n/i18n'

class SavedTableView extends TableView {
  constructor(...args: ConstructorParameters<typeof TableView>) {
    super(...args)
    const outer = Object.assign(document.createElement('div'), { className: 'flow-table' })
    outer.append(this.dom)
    this.dom = outer
  }
}

type CommentProps = { body: string; data?: Record<string, unknown>; version?: number }

// Only defer whole words and a single bold span separated by spaces.
const words = /^[\p{L}\p{N}]+(?: [\p{L}\p{N}]+)*$/u
const simpleBold = /^(?:[\p{L}\p{N}]+ )*\*\*[\p{L}\p{N}]+(?: [\p{L}\p{N}]+)*\*\*(?: [\p{L}\p{N}]+)*$/u

// Leave markup, escapes, @names, issue keys and URL syntax to the editor.
// Allow dots at sentence boundaries only, never inside a domain.
const prose = /^[\p{L}\p{M}\p{N}\p{Extended_Pictographic}\p{Emoji_Modifier}\p{Regional_Indicator}\u200d ,.!?'’“”"()[\]，。！？、…—–（）؟،]*$/u
const orderedList = new RegExp(`^(?:${ORDERED_LIST_MARKER_PATTERN})[.)](?: |$)`)

function literalText(text: string) {
  return prose.test(text) && text === text.trim() && !orderedList.test(text)
    && !/\.(?![ .,'")\]’”!?]|$)|\]\(|^\[[ xX(]?\](?: |$)/.test(text)
}

function unformatted(node: JSONContent) {
  return (!node.attrs || !Object.keys(node.attrs).length) && (!node.marks || Array.isArray(node.marks) && !node.marks.length)
}

function paragraphs({ body, data }: CommentProps) {
  if (!data) return body && body === body.trim() ? body.split('\n\n') : undefined
  if (!validDocument(data) || data.selection || !unformatted(data) || !data.content.length) return
  const result: string[] = []
  for (const block of data.content) {
    if (block?.type !== 'paragraph' || !unformatted(block)) return
    if (block.content !== undefined && !Array.isArray(block.content)) return
    let text = ''
    for (const node of block.content ?? []) {
      if (node?.type !== 'text' || !unformatted(node) || typeof node.text !== 'string' || !node.text) return
      text += node.text
    }
    result.push(text)
  }
  return result
}

// Let the browser extend a triple click. Only a stationary click can leave a boundary to trim.
function trimParagraphOnRelease(event: MouseEvent<HTMLDivElement>) {
  if (event.button !== 0 || event.detail !== 3 || !(event.target instanceof Element)) return
  const paragraph = event.target.closest('p')
  if (!paragraph || !event.currentTarget.contains(paragraph)) return
  const doc = paragraph.ownerDocument
  const press = new AbortController()
  const options = { signal: press.signal, capture: true }
  doc.defaultView?.addEventListener('blur', () => press.abort(), { signal: press.signal })
  doc.addEventListener('mousemove', () => press.abort(), options)
  doc.addEventListener('mouseup', () => {
    press.abort()
    const selection = doc.getSelection()
    if (selection?.rangeCount !== 1) return
    const range = selection.getRangeAt(0)
    if (!paragraph.contains(range.startContainer) || range.endOffset !== 0 || paragraph.contains(range.endContainer)) return
    // The next boundary can be outside the comment, at the start of a reply.
    if (range.toString() !== paragraph.textContent) return
    const text = paragraph.firstChild
    if (text instanceof Text) range.setEnd(text, text.length)
    else range.setEnd(paragraph, 0)
  }, options)
}

// Preserve the editor's open paragraph slice for selections within one comment.
function copyParagraphs(event: ClipboardEvent<HTMLDivElement>) {
  const selection = event.currentTarget.ownerDocument.getSelection()
  if (selection?.rangeCount !== 1 || selection.isCollapsed || !event.clipboardData) return
  const range = selection.getRangeAt(0)
  if (!event.currentTarget.contains(range.commonAncestorContainer)) return
  const parts = Array.from(range.cloneContents().querySelectorAll('p'), p => p.textContent)
  if (!parts.length) parts.push(range.toString())
  const html = parts.map((text, i) => {
    const p = document.createElement('p')
    if (!i) p.setAttribute('data-pm-slice', '1 1 []')
    p.textContent = text
    return p.outerHTML
  })
  event.preventDefault()
  event.clipboardData.setData('text/plain', parts.join('\n\n'))
  event.clipboardData.setData('text/html', withClipboardMarker(html.join('')))
}

export function ActivityComment(props: CommentProps) {
  const t = useOptionalTranslate()
  const { body, data } = props
  const lines = paragraphs(props)
  if (lines?.every(literalText)) {
    const native = !data && words.test(body)
    return <div><div contentEditable={false} role="document" aria-label={t('Comment')} translate="no" className="tiptap ProseMirror"
      onMouseDown={native ? undefined : trimParagraphOnRelease} onCopy={native ? undefined : copyParagraphs}>
      {lines.map((line, i) => <p key={i}>{line || <br className="ProseMirror-trailingBreak"/>}</p>)}
    </div></div>
  }
  const structured = validDocument(data)
  const comment = <RichComment {...props} immediate/>
  if (!structured && !words.test(body) && !simpleBold.test(body)) return <div>{comment}</div>
  return <NearEditor eager={structured} preview={<CommentPreview {...props}/>}>{comment}</NearEditor>
}

function CommentPreview({ body, data }: CommentProps) {
  const t = useOptionalTranslate()
  return <>
    {data?.selection ? <SelectionQuote data={data}/> : null}
    <div role="document" aria-label={t('Comment')} translate="no" className="tiptap ProseMirror">
      <DocumentBlocks doc={documentSourceToDoc({ content: body, contentData: data })}/>
    </div>
  </>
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
    extensions: [
      FlowStarterKit.configure({ link: { openOnClick: false, autolink: true, linkOnPaste: true } }),
      LinkBehavior, ClipboardOrigin, editorMarkdown(), MathBlock, MentionChipNode, EmbedNode,
      DescriptionImage, DescriptionFile.configure({ preview: false }), DescriptionVideo,
      DescriptionCalloutSchema.configure({ preview: true }), DescriptionDiagram.configure({ previewOnly: true }), TableKit.configure({ table: { View: SavedTableView } }), ...structuredBlocks,
    ],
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
  return <>{data?.selection ? <SelectionQuote data={data}/> : null}{immediate ? <SavedView editor={editor}/> : <EditorContent editor={editor}/>}</>
}

// Let EditorContent initialize and clear its node views outside the document.
// Move only the editor DOM into the usual wrapper, synchronously before paint.
function SavedView({ editor }: { editor: Editor }) {
  const [host] = useState(() => document.createElement('div'))
  const slot = useRef<HTMLDivElement>(null)
  useLayoutEffect(() => {
    const dom = editor.view.dom
    const home = dom.parentElement!
    const element = slot.current!
    editor.setOptions({ element })
    element.append(dom)
    return () => { home.append(dom) }
  }, [editor])
  return <><div ref={slot}/>{createPortal(<EditorContent editor={editor}/>, host)}</>
}

function commentContent(body: string, data?: Record<string, unknown>) {
  if (validDocument(data)) return { content: data, contentType: 'json' as const }
  return { content: body || ' ', contentType: 'markdown' as const }
}

function validDocument(value?: Record<string, unknown>): value is Record<string, unknown> & { content: JSONContent[] } {
  return value?.type === 'doc' && Array.isArray(value.content)
}
