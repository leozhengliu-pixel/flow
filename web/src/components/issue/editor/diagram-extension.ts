import { Node, mergeAttributes } from '@tiptap/core'

const defaultSource = 'flowchart TD\n    A[Start] --> B[End]'

export const DescriptionDiagram = Node.create({
  name: 'diagram',
  group: 'block',
  atom: true,
  selectable: true,
  addOptions() { return { previewOnly: false } },
  addAttributes() {
    return { source: { default: defaultSource } }
  },
  parseHTML() {
    return [{ tag: 'div[data-diagram]', getAttrs: element => ({ source: (element as HTMLElement).dataset.source || defaultSource }) }]
  },
  renderHTML({ HTMLAttributes }) {
    return ['div', mergeAttributes(HTMLAttributes, { 'data-diagram': '', class: 'description-diagram', 'data-source': HTMLAttributes.source })]
  },
  addNodeView() {
    return ({ node, editor, getPos }) => {
      const dom = document.createElement('div')
      dom.className = 'description-diagram'
      dom.contentEditable = 'false'
      const toolbar = document.createElement('div')
      toolbar.className = 'description-diagram-toolbar'
      const edit = document.createElement('button')
      edit.type = 'button'
      edit.textContent = 'Edit'
      const preview = document.createElement('div')
      preview.className = 'description-diagram-preview'
      const source = document.createElement('textarea')
      source.className = 'description-diagram-source'
      source.spellcheck = false
      let editing = false
      let rendered = ''
      const render = (value: string) => {
        if (value === rendered && preview.childElementCount) return
        rendered = value
        source.value = value
        void renderMermaid(preview, value)
      }
      render(String(node.attrs.source || defaultSource))
      edit.addEventListener('mousedown', event => event.preventDefault())
      edit.addEventListener('click', () => {
        editing = !editing
        dom.classList.toggle('is-editing', editing)
        edit.textContent = editing ? 'Preview' : 'Edit'
        if (!editing) {
          const pos = getPos()
          if (typeof pos === 'number') editor.chain().focus().command(({ tr }) => {
            tr.setNodeMarkup(pos, undefined, { source: source.value })
            return true
          }).run()
          void renderMermaid(preview, source.value)
        }
      })
      toolbar.append(edit)
      if (this.options.previewOnly) dom.append(preview)
      else dom.append(toolbar, preview, source)
      return {
        dom,
        update(updated) {
          if (updated.type.name !== 'diagram') return false
          if (!editing) render(String(updated.attrs.source || defaultSource))
          return true
        },
      }
    }
  },
  // Older content only: new diagrams are Mermaid code blocks (```mermaid parses as one), so this node exports to the
  // same fence and comes back as a code block.
  renderMarkdown: node => `\`\`\`mermaid\n${String(node.attrs?.source || defaultSource).trim()}\n\`\`\`\n`,
})

async function renderMermaid(target: HTMLElement, source: string) {
  const render = window.__flowMermaidPreview
  if (render) {
    try {
      await render(target, source || defaultSource)
      return
    } catch { /* fall through to source preview */ }
  }
  const pre = document.createElement('pre')
  pre.textContent = source || defaultSource
  target.replaceChildren(pre)
}

declare global {
  interface Window {
    __flowMermaidPreview?: (target: HTMLElement, source: string) => Promise<void>
  }
}
