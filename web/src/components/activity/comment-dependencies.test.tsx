import { render } from '@testing-library/react'
import { expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { ActivityComment } from './rich-comment'

const loaded = vi.hoisted(() => [] as string[])
vi.mock('@/components/editor/table/table-chrome', async original => { loaded.push('table controls'); return original() })
vi.mock('@/components/editor/table/table-widths', async original => { loaded.push('collaborative widths'); return original() })
vi.mock('@/components/editor/callout/callout-node-view', async original => { loaded.push('callout controls'); return original() })

it('renders saved blocks synchronously without importing editor controls or collaborative widths', () => {
  expect(loaded).toEqual([])
  const paragraph = { type: 'paragraph', content: [{ type: 'text', text: 'Cell' }] }
  const content = [
    { type: 'callout', attrs: { icon: '💡', color: 'green' }, content: [paragraph] },
    { type: 'diagram', attrs: { source: 'flowchart TD\nA-->B' } },
    { type: 'table', content: [{ type: 'tableRow', content: [
      { type: 'tableCell', attrs: { colwidth: [110] }, content: [paragraph] },
    ] }] },
  ]
  const { container } = render(<ActivityComment body="" data={{ type: 'doc', content }}/>, { wrapper: I18nProvider })
  expect(container.querySelector('.description-callout.is-green')).toHaveTextContent('💡Cell')
  expect(container.querySelector('.description-diagram-preview')).toHaveTextContent('A-->B')
  expect(container.querySelector('.flow-table .tableWrapper td')).toHaveTextContent('Cell')
  expect(container.querySelector('col')).toHaveStyle({ width: '110px' })
  expect(loaded).toEqual([])
})

it('keeps a saved callout icon out of the paragraph when copied back into the editor', () => {
  const { container } = render(<ActivityComment body={':::callout{green icon="💡"}\nCheck this\n:::'}/>, { wrapper: I18nProvider })
  const aside = container.querySelector('aside')!
  expect(aside).toHaveAttribute('data-icon', '💡')
  const editor = (container.querySelector('.ProseMirror') as HTMLElement & { editor: import('@tiptap/core').Editor }).editor
  const html = editor.getHTML()
  editor.commands.setContent(html)
  expect(editor.getText().trim()).toBe('Check this')
})
