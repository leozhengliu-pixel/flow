import { act, render } from '@testing-library/react'
import { afterEach, expect, it, vi } from 'vitest'
import { editorViewport } from '@/test/editor-viewport'
import { NearEditor } from './near-editor'

afterEach(() => {
  document.getSelection()?.removeAllRanges()
  vi.unstubAllGlobals()
})

it('evicts the farthest idle editor, retaining selections, menus and focused controls through printing', () => {
  const show = editorViewport()
  const { container } = render(<>{Array.from({ length: 62 }, (_, i) =>
    <article key={i}>
      <NearEditor preview={<strong>Entry {i}</strong>}>
        <button aria-expanded={i === 3}>Entry {i}</button>
      </NearEditor>
    </article>,
  )}</>)
  const rows = Array.from(container.querySelectorAll('article'))
  const count = () => container.querySelectorAll('button').length
  expect(count()).toBe(0)
  show(rows.slice(0, 60))
  const focused = rows[0].querySelector('button')!
  focused.focus()
  const selection = document.getSelection()!
  selection.selectAllChildren(rows[1].querySelector('button')!)
  vi.spyOn(rows[31].firstElementChild!, 'getBoundingClientRect').mockReturnValue(new DOMRect(0, -5000, 250, 80))
  show([rows[60]])
  expect(count()).toBe(60)
  expect(rows[31].querySelector('strong')).toHaveTextContent('Entry 31')
  expect(rows[31].firstElementChild).toHaveStyle({ minHeight: '80px' })
  act(() => { window.dispatchEvent(new Event('beforeprint')) })
  expect(count()).toBe(62)
  act(() => { window.dispatchEvent(new Event('afterprint')) })
  expect(count()).toBe(60)
  expect(focused).toHaveFocus()
  expect(selection.toString()).toBe('Entry 1')
  for (const i of [1, 3, 60]) expect(rows[i].querySelector('button')).toBeInTheDocument()
})

it('retains a browser selection across the preview until it is cleared', () => {
  const show = editorViewport()
  const { container } = render(<NearEditor preview={<p>First <strong>note</strong></p>}><button>First note</button></NearEditor>)
  const selection = document.getSelection()!
  selection.selectAllChildren(container.querySelector('p')!)
  show([container])
  expect(selection.toString()).toBe('First note')
  expect(container.querySelector('button')).toBeNull()
  act(() => {
    selection.removeAllRanges()
    document.dispatchEvent(new Event('selectionchange'))
  })
  expect(container.querySelector('button')).toHaveTextContent('First note')
})

it('does not replace the next pointer target as the previous field loses focus', () => {
  const show = editorViewport()
  const field = { className: 'entry', plain: true, eager: false, keep: false, onFocus: vi.fn() }
  const { container } = render(<>
    <NearEditor preview={null} field={{ ...field, eager: true }}><input/></NearEditor>
    <NearEditor preview={<p>Next entry</p>} field={field}><input/></NearEditor>
  </>)
  const first = container.querySelector('input')!
  const target = container.querySelector('p')!
  act(() => first.focus())
  show([container])
  act(() => first.blur())
  expect(target).toBeInTheDocument()
})

it('releases editors opened only for printing, even below the idle limit', () => {
  const show = editorViewport()
  const { container } = render(<>{[0, 1].map(i => <article key={i}>
    <NearEditor preview={<p>Preview {i}</p>}><button>Entry {i}</button></NearEditor>
  </article>)}</>)
  show([container.querySelector('article')!])
  const first = container.querySelector('button')
  act(() => { window.dispatchEvent(new Event('beforeprint')) })
  expect(container.querySelectorAll('button')).toHaveLength(2)
  act(() => { window.dispatchEvent(new Event('afterprint')) })
  expect(container.querySelectorAll('button')).toHaveLength(1)
  expect(container.querySelector('button')).toBe(first)
})
