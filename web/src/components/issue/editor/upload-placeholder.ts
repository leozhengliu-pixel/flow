import { Plugin, type Transaction } from '@tiptap/pm/state'
import type { Node as ProseMirrorNode } from '@tiptap/pm/model'
import type { EditorView } from '@tiptap/pm/view'
import { encodeDirectiveUrl } from '@/lib/directive-url'
import { toast } from '@/lib/toast'
import { clearUploadProgress, reportUploadProgress } from '@/lib/upload-progress'

export type UploadPlaceholderFn = (file: File, onProgress?: (fraction: number) => void) => Promise<string>

type SettledUpload = {
  type: string
  src: string | null
  timer: ReturnType<typeof setTimeout>
}

const SETTLED_UPLOAD_TTL_MS = 60_000
const liveViews = new Map<EditorView, number>()
const settledUploads = new Map<string, SettledUpload>()

function finalizePlaceholder(placeholder: string) {
  const pending = settledUploads.get(placeholder)
  if (pending) {
    clearTimeout(pending.timer)
    settledUploads.delete(placeholder)
  }
  clearUploadProgress(placeholder)
  URL.revokeObjectURL(placeholder)
}

function buildPlaceholderTransaction(
  doc: ProseMirrorNode,
  tr: Transaction,
  replacements: Map<string, { type: string; src: string | null }>,
): string[] {
  const matched: string[] = []
  const deletions: Array<{ from: number; to: number }> = []
  doc.descendants((node, pos) => {
    const src = node.attrs?.src
    if (typeof src !== 'string') return
    const entry = replacements.get(src)
    if (!entry || node.type.name !== entry.type) return
    matched.push(src)
    if (entry.src) tr.setNodeMarkup(pos, undefined, { ...node.attrs, src: entry.src })
    else deletions.push({ from: pos, to: pos + node.nodeSize })
  })
  for (let i = deletions.length - 1; i >= 0; i--) {
    tr.delete(deletions[i].from, deletions[i].to)
  }
  return matched
}

function reconcileView(view: EditorView) {
  if (view.isDestroyed || settledUploads.size === 0) return
  const tr = view.state.tr
  const matched = buildPlaceholderTransaction(view.state.doc, tr, settledUploads)
  if (!matched.length) return
  for (const placeholder of matched) finalizePlaceholder(placeholder)
  if (tr.docChanged) view.dispatch(tr)
}

/** Reapplies finished upload URLs even if the editor remounted while the upload was in flight. */
export function uploadPlaceholderPlugin() {
  return new Plugin({
    view(editorView) {
      liveViews.set(editorView, (liveViews.get(editorView) ?? 0) + 1)
      if (settledUploads.size > 0) {
        queueMicrotask(() => reconcileView(editorView))
      }
      return {
        destroy() {
          const count = liveViews.get(editorView) ?? 0
          if (count <= 1) liveViews.delete(editorView)
          else liveViews.set(editorView, count - 1)
        },
      }
    },
    appendTransaction(transactions, _oldState, newState) {
      if (settledUploads.size === 0 || !transactions.some(tr => tr.docChanged)) return null
      const tr = newState.tr
      const matched = buildPlaceholderTransaction(newState.doc, tr, settledUploads)
      if (!matched.length) return null
      for (const placeholder of matched) finalizePlaceholder(placeholder)
      return tr.docChanged ? tr : null
    },
  })
}

/** Persists a placeholder upload and updates either the source view, a replacement view, or a future synced view. */
export function persistUploadedPlaceholder(
  view: EditorView,
  type: string,
  placeholder: string,
  file: File,
  upload?: UploadPlaceholderFn,
  trackProgress = false,
) {
  const apply = (src: string | null) => {
    const replacements = new Map([[placeholder, { type, src }]])
    const candidates = new Set<EditorView>([view, ...liveViews.keys()])
    for (const candidate of candidates) {
      if (candidate.isDestroyed) continue
      const tr = candidate.state.tr
      const matched = buildPlaceholderTransaction(candidate.state.doc, tr, replacements)
      if (matched.length > 0) {
        if (tr.docChanged) candidate.dispatch(tr)
        finalizePlaceholder(placeholder)
        return
      }
    }
    if (view.isDestroyed) {
      // The editor remounted before finishing recovery; apply when it mounts or syncs the blob node.
      const prev = settledUploads.get(placeholder)
      if (prev) clearTimeout(prev.timer)
      const timer = setTimeout(() => finalizePlaceholder(placeholder), SETTLED_UPLOAD_TTL_MS)
      settledUploads.set(placeholder, { type, src, timer })
      return
    }
    finalizePlaceholder(placeholder)
  }
  if (!upload) return
  const uploadPromise = trackProgress
    ? upload(file, fraction => reportUploadProgress(placeholder, fraction))
    : upload(file)
  // The node keeps the URL in its directive form, the same src a reload parses back from the Markdown.
  return uploadPromise
    .then(url => apply(encodeDirectiveUrl(url)))
    .catch(error => {
      apply(null)
      toast.error(error instanceof Error && error.message ? error.message : `Could not upload ${file.name}`)
    })
}
