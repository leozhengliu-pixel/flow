import type { Content, Editor } from '@tiptap/core'
import { history, redoDepth, undoDepth } from '@tiptap/pm/history'

const historyKey = history().spec.key

export function replaceLocalContent(editor: Editor, content: Content, contentType: 'json' | 'markdown' = 'json') {
  const before = editor.state.doc
  editor.chain().setMeta('addToHistory', false).setContent(content, { emitUpdate: false, contentType }).run()
  const state = editor.state
  if (before.eq(state.doc) || (!undoDepth(state) && !redoDepth(state))) return

  // Reinitialize only the history plugin so both Undo and Redo start at the replacement.
  const historyPlugin = historyKey?.get(state)
  if (!historyPlugin) return
  const withoutHistory = state.reconfigure({ plugins: state.plugins.filter(plugin => plugin !== historyPlugin) })
  editor.view.updateState(withoutHistory.reconfigure({ plugins: state.plugins }))
}
