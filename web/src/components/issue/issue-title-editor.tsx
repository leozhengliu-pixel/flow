import { EditorContent, useEditor, type Editor } from '@tiptap/react'
import Placeholder from '@tiptap/extension-placeholder'
import { replaceLocalContent } from './editor/replace-local-content'
import { FlowStarterKit } from '@/components/editor/flow-starter-kit'
import { useEffect } from 'react'
import { useI18n } from '@/i18n/i18n'
import { useLatestRef } from '@/hooks/use-latest-ref'
import { handleEditorSubmit } from './editor/editor-keyboard'

interface IssueTitleEditorProps {
  value: string
  onChange: (value: string) => void
  onBlur?: () => void
  onEnter?: () => void
  onSubmit?: () => void
  autoFocus?: boolean
  immediatelyRender?: boolean
  className?: string
  editorRef?: (editor: Editor | null) => void
  readOnly?: boolean
}

export function IssueTitleEditor({ value, onChange, onBlur, onEnter, onSubmit, autoFocus = false, immediatelyRender = autoFocus, className, editorRef, readOnly = false }: IssueTitleEditorProps) {
  const { t } = useI18n()
  const titleLabel = t('Issue title')
  const enterRef = useLatestRef(onEnter)
  const submitRef = useLatestRef(onSubmit)
  const editor = useEditor({
    immediatelyRender,
    editable: !readOnly,
    extensions: [
      FlowStarterKit.configure({
        blockquote: false,
        bulletList: false,
        code: false,
        codeBlock: false,
        heading: false,
        horizontalRule: false,
        orderedList: false,
      }),
      Placeholder.configure({ placeholder: titleLabel }),
    ],
    content: titleDocument(value),
    editorProps: {
      attributes: {
        class: 'flow-prosemirror title-editor',
        'aria-label': titleLabel,
      },
      handleKeyDown: (view, event) => {
        if (event.isComposing || view.composing) return false
        if (handleEditorSubmit(event, submitRef.current)) return true
        if (event.key === 'Enter') {
          event.preventDefault()
          enterRef.current?.()
          return true
        }
        if (event.key === 'Escape') {
          view.dom.blur()
          return true
        }
        return false
      },
    },
    onUpdate: ({ editor: current }) => onChange(current.getText()),
    onBlur,
  })

  // A hidden React tree can resume effects before useEditor publishes its replacement.
  useEffect(() => {
    if (!editor || editor.isDestroyed || editor.getText() === value) return
    const doc = editor.state.doc
    const sync = () => {
      if (!editor.isDestroyed && editor.state.doc === doc) replaceLocalContent(editor, titleDocument(value))
    }
    if (!editor.isFocused) return sync()
    editor.on('blur', sync)
    return () => { editor.off('blur', sync) }
  }, [editor, value])

  useEffect(() => {
    if (!editor || editor.isDestroyed || !autoFocus || readOnly) return
    const frame = requestAnimationFrame(() => { if (!editor.isDestroyed) editor.commands.focus('end') })
    return () => cancelAnimationFrame(frame)
  }, [autoFocus, editor, readOnly])
  useEffect(() => {
    if (!editor || editor.isDestroyed) return
    editor.setEditable(!readOnly, false)
    editor.view.dom.setAttribute('aria-readonly', String(readOnly))
  }, [editor, readOnly])
  useEffect(() => {
    if (!editor || editor.isDestroyed) return
    editor.view.dom.setAttribute('aria-label', titleLabel)
    if (editor.isEmpty) editor.view.dom.setAttribute('data-placeholder', titleLabel)
  }, [editor, titleLabel])
  useEffect(() => {
    editorRef?.(editor?.isDestroyed ? null : editor)
    return () => editorRef?.(null)
  }, [editor, editorRef])

  return <div className={['issue-title-field', className].filter(Boolean).join(' ')}><EditorContent editor={editor}/></div>
}

function titleDocument(value: string) {
  return {
    type: 'doc',
    content: [{
      type: 'paragraph',
      content: value ? [{ type: 'text', text: value }] : undefined,
    }],
  }
}
