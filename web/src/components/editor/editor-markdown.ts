import { Markdown } from '@tiptap/markdown'
import { Marked, type marked } from 'marked'

// Each tokenizer closes over its manager and the editor's extension callbacks.
// The manager uses the instance API but types its option as the callable export.
export function editorMarkdown() {
  return Markdown.configure({ marked: new Marked() as unknown as typeof marked })
}
