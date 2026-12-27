import { expect, it, vi } from 'vitest'
import { getSchema } from '@tiptap/core'
import { EditorState, Plugin, TextSelection, type Transaction } from '@tiptap/pm/state'
import { EditorView } from '@tiptap/pm/view'
import * as current from '@tiptap/y-tiptap'
import * as Y from 'yjs'
import { FlowStarterKit } from './flow-starter-kit'
import { FlowCodeBlock } from './code-block/code-block-extension'
import { flowTableKit } from './table'
import { MentionChipNode } from './mentions/mention-chip-extension'
import { EmbedPasteNode } from './embeds/embed-extension'
import { structuredBlocks } from '../issue/editor/structured-blocks'
import { DescriptionCallout } from '../issue/editor/callout-extension'
import { DescriptionImage } from '../issue/editor/image-extension'
import { DescriptionVideo, DescriptionFile } from '../issue/editor/file-extension'
import { DescriptionDiagram } from '../issue/editor/diagram-extension'
import { MathBlock } from '../issue/editor/math-extension'
import { InlineCommentMark } from '../issue/editor/inline-comment-mark'
import { findMarkRanges } from '../documents/inline-comments/inline-comments-model'

// Use the published sources as an independent reference with the same shared types.
const original = await vi.importActual<typeof current>('../../../node_modules/@tiptap/y-tiptap/src/index.ts')
const schema = getSchema([
  FlowStarterKit.configure({ heading: { levels: [1, 2, 3, 4] }, codeBlock: false, undoRedo: false, trailingNode: false,
    link: { openOnClick: false, autolink: true, linkOnPaste: true } }),
  FlowCodeBlock, ...flowTableKit, ...structuredBlocks, DescriptionImage, DescriptionVideo, DescriptionFile,
  DescriptionCallout, DescriptionDiagram, MathBlock, EmbedPasteNode, MentionChipNode, InlineCommentMark,
])
const paragraph = (text: string) => schema.node('paragraph', null, schema.text(text))
const comment = schema.mark('inlineComment', { commentId: 'thread' })

type Edit = (tr: Transaction) => Transaction
const shorten: Edit = tr => tr.delete(2, 5)
const split: Edit = tr => tr.split(2)
const mark: Edit = tr => tr.addMark(1, 3, comment)

function replica(lib: typeof current, id: number, seed: Uint8Array) {
  const shared = new Y.Doc()
  shared.clientID = id
  const root = shared.getXmlFragment('prosemirror')
  Y.applyUpdate(shared, seed)
  const { doc, mapping } = lib.initProseMirrorDoc(root, schema)
  const appenders = Array.from({ length: 3 }, () => new Plugin({
    appendTransaction(transactions, _, state) {
      const [edit, ...rest]: Edit[] = transactions.at(-1)?.getMeta('chain') ?? []
      return edit ? edit(state.tr).setMeta('chain', rest) : null
    },
  }))
  const sync = lib.ySyncPlugin(root, { mapping })
  const plugins = [sync, lib.yUndoPlugin(), ...appenders]
  const view = new EditorView(null, { state: EditorState.create({ doc, plugins }) })
  const manager = lib.yUndoPluginKey.getState(view.state)!.undoManager
  const anchors = [1, 3, 5, 7, doc.content.size - 2].map(pos => lib.absolutePositionToRelativePosition(pos, root, mapping))
  const first = (root.get(0) as Y.XmlElement).get(0) as Y.XmlText
  anchors.push(Y.createRelativePositionFromTypeIndex(first, first.length, 0))
  const sent: Uint8Array[] = []
  shared.on('update', (bytes, _origin, _doc, tr) => { if (tr.local) sent.push(bytes) })
  return {
    sent, patched: lib === current,
    receive: (bytes: Uint8Array) => Y.applyUpdate(shared, bytes),
    edit(fn: Edit) {
      manager.stopCapturing()
      view.dispatch(fn(view.state.tr))
    },
    batch() {
      const shortened = view.state.apply(view.state.tr.delete(2, 5))
      view.updateState(shortened.apply(shortened.tr.split(2)))
    },
    pending(fn: Edit) {
      sync.getState(view.state)!.binding.mux(() => view.dispatch(fn(view.state.tr)))
    },
    history: (action: 'undo' | 'redo') => lib[action](view.state),
    snapshot() {
      const { binding } = lib.ySyncPluginKey.getState(view.state)!
      expect(binding.projectionError).toBeNull()
      return {
        doc: view.state.doc.toJSON(), selection: lib.getRelativeSelection(binding, view.state),
        comments: [...findMarkRanges(view.state.doc)], stacks: [manager.undoStack.length, manager.redoStack.length],
        anchors: anchors.map(anchor => lib.relativePositionToAbsolutePosition(shared, root, anchor, mapping)),
        vector: Y.encodeStateVector(shared), update: Y.encodeStateAsUpdate(shared).toString(), sent: sent.map(bytes => bytes.toString()),
      }
    },
    compact: () => lib.ySyncPluginKey.getState(view.state)!.positionMigration?.characters.some(c => 'run' in c),
    close() { view.destroy(); shared.destroy() },
  }
}

function seedDocument(...blocks: ReturnType<typeof paragraph>[]) {
  const seed = new Y.Doc()
  seed.clientID = 1
  original.prosemirrorToYXmlFragment(schema.node('doc', null, blocks), seed.getXmlFragment('prosemirror'))
  const bytes = Y.encodeStateAsUpdate(seed)
  seed.destroy()
  return bytes
}

type Client = ReturnType<typeof replica>

function compare(bytes: Uint8Array, exercise: (a: Client, b: Client, step: (result?: unknown) => void) => void) {
  function replay(left: typeof current, right: typeof current) {
    const a = replica(left, 2, bytes), b = replica(right, 3, bytes)
    const log: unknown[] = []
    try {
      exercise(a, b, result => log.push([result, a.snapshot(), b.snapshot()]))
      return log
    } finally { a.close(); b.close() }
  }
  expect(original.ySyncPluginKey).not.toBe(current.ySyncPluginKey)
  const reference = replay(original, original)
  for (const [a, b] of [[current, original], [original, current], [current, current]]) {
    expect(replay(a, b)).toEqual(reference)
  }
}

it('preserves shared positions and both histories during a mixed rollout', () => {
  const marked = schema.node('paragraph', null, schema.text('abcd', [comment]))
  compare(seedDocument(paragraph('same'), marked, paragraph('👩🏽‍💻'), paragraph('same')), (a, b, step) => {
    step(a.edit(tr => tr.setSelection(TextSelection.create(tr.doc, 9)).split(9)))
    expect(a.compact()).toBe(a.patched)
    step(b.edit(tr => tr.insertText('字', 8)))
    step(b.edit(tr => tr.split(15).setMeta('chain', [mark])))
    step(a.receive(b.sent[1]))
    step(a.receive(b.sent[1]))
    step(b.receive(a.sent[0]))
    step(a.receive(b.sent[0]))
    for (const action of ['undo', 'redo'] as const) {
      step(a.history(action))
      step(b.history(action))
      step(b.receive(a.sent.at(-1)!))
      step(a.receive(b.sent.at(-1)!))
    }
  })
})

it.each(['append', 'batch', 'dispatch'])('preserves the old text end through shortening and splitting before the view writes (%s)', mode => {
  compare(seedDocument(paragraph('abcd'), paragraph('e')), (a, b, step) => {
    if (mode === 'batch') a.batch()
    else if (mode === 'dispatch') { a.pending(shorten); a.edit(split) }
    else a.edit(tr => tr.setMeta('chain', [shorten, split]))
    for (const action of ['edit', 'undo', 'redo'] as const) {
      if (action !== 'edit') expect(a.history(action)).toBe(true)
      step(b.receive(a.sent.at(-1)!))
      expect(b.snapshot().anchors.at(-1)).toBe(action === 'undo' ? 8 : 7)
    }
  })
})

it('keeps migration bytes through appended chains, undo and intervening remote changes', () => {
  let seed = 0x5eed1227
  for (const length of [1, 2, 3]) {
    seed = (Math.imul(1664525, seed) + 1013904223) >>> 0
    compare(seedDocument(paragraph('abcd'), paragraph('e'), paragraph(seed.toString(36))), (a, b, step) => {
      const deliver = () => { step(); step(b.receive(a.sent.at(-1)!)) }
      const chain = length === 1 ? [split] : [shorten, split, mark].slice(0, length)
      a.edit(tr => tr.setMeta('chain', chain))
      expect(a.compact()).toBe(false)
      deliver()
      for (const action of ['undo', 'redo', 'undo'] as const) {
        expect(a.history(action)).toBe(true)
        deliver()
      }
      a.edit(tr => tr.split(3).setMeta('chain', [mark]))
      expect(a.compact()).toBe(false)
      deliver()
      step(a.pending(split))
      expect(a.compact()).toBe(a.patched)
      expect(a.history('undo')).toBe(true)
      deliver()
      expect(a.history('redo')).toBe(true)
      deliver()
      step(a.pending(split))
      step(b.edit(tr => tr.insertText('x', 1)))
      step(a.receive(b.sent.at(-1)!))
      a.edit(tr => tr.split(2).setMeta('addToHistory', false))
      expect(a.compact()).toBe(a.patched)
      deliver()
      a.edit(tr => tr.replaceWith(0, tr.doc.content.size, [paragraph('reset'), paragraph('same')]).setMeta('preventUpdate', true))
      expect(a.compact()).toBe(false)
      deliver()
    })
  }
})
