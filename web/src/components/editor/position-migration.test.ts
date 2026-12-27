import { expect, it, vi } from 'vitest'
import { Schema } from '@tiptap/pm/model'
import { EditorState } from '@tiptap/pm/state'
import { EditorView } from '@tiptap/pm/view'
import { initProseMirrorDoc, prosemirrorToYXmlFragment, undo, ySyncPlugin, ySyncPluginKey, yUndoPlugin } from '@tiptap/y-tiptap'
import { Doc, XmlElement, XmlText } from 'yjs'

it('bounds split and undo work outside the edited paragraph', ({ onTestFinished }) => {
  const schema = new Schema({ nodes: {
    doc: { content: 'paragraph+' }, paragraph: { content: 'text*', toDOM: () => ['p', 0] }, text: {},
  } })
  const shared = new Doc()
  const root = shared.getXmlFragment('doc')
  const paragraph = (value: string) => schema.node('paragraph', null, schema.text(value))
  prosemirrorToYXmlFragment(schema.node('doc', null, [paragraph('a'.repeat(500)), paragraph('split'), paragraph('b'.repeat(500))]), root)
  const { doc, mapping } = initProseMirrorDoc(root, schema)
  const view = new EditorView(null, { state: EditorState.create({ doc, plugins: [ySyncPlugin(root, { mapping }), yUndoPlugin()] }) })
  onTestFinished(() => { view.destroy(); shared.destroy() })
  view.dispatch(view.state.tr.split(505))
  expect(view.state.doc.childCount).toBe(4)
  expect.soft(ySyncPluginKey.getState(view.state)?.positionMigration?.characters.length).toBeLessThanOrEqual(7)
  const id = ((root.get(0) as XmlElement).get(0) as XmlText)._start!.id
  const writes = vi.spyOn(Map.prototype, 'set')
  onTestFinished(() => writes.mockRestore())
  expect(undo(view.state)).toBe(true)
  expect(writes.mock.calls.filter(([key]) => key === `${id.client}:${id.clock + 250}`)).toHaveLength(0)
  expect(view.state.doc.eq(doc)).toBe(true)
})
