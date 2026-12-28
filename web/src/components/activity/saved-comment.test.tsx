/// <reference types="node" />
import { readFileSync } from 'node:fs'
import { Editor } from '@tiptap/core'
import { StrictMode } from 'react'
import { act, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { expect, it, vi } from 'vitest'
import { Composer } from '@/components/editor/composer'
import { mentionFixture } from '@/components/editor/mentions/mention-fixtures'
import { MentionShell, stubEditorEnvironment } from '@/test/mention-host-harness'
import { I18nProvider } from '@/i18n/i18n'
import { viewer } from '@/test/fixtures'
import { editorViewport } from '@/test/editor-viewport'
import type { Comment } from '@/types/flow'
import { ActivityTimeline } from './activity-timeline'
import { ActivityComment, RichComment } from './rich-comment'

const data = { type: 'doc', content: [{ type: 'paragraph', content: [
  { type: 'text', text: 'Review', marks: [{ type: 'bold' }] },
  { type: 'text', text: ' notes', marks: [{ type: 'link', attrs: { href: 'https://example.org/' } }] },
] }] }

it('sets up and clears saved comment views off the page while keeping the whole page available synchronously', () => {
  const setup: boolean[] = [], removal: boolean[] = []
  const { createNodeViews, unregisterPlugin } = Editor.prototype
  const create = vi.spyOn(Editor.prototype, 'createNodeViews').mockImplementation(function (this: Editor) {
    setup.push(this.view.dom.isConnected)
    return createNodeViews.call(this)
  })
  const remove = vi.spyOn(Editor.prototype, 'unregisterPlugin').mockImplementation(function (this: Editor, ...args) {
    removal.push(this.view.dom.isConnected)
    return unregisterPlugin.apply(this, args)
  })
  try {
    const page = (first: number) => [first, first + 1].map(id =>
      <article key={id} id={`comment-${id}`}><ActivityComment body="Review notes" data={data}/></article>)
    const view = render(<>{page(2)}</>)
    const current = view.container.querySelector('#comment-2 .ProseMirror')
    view.rerender(<>{page(1)}</>)
    expect(view.container.querySelector('#comment-2 .ProseMirror')).toBe(current)
    expect(view.container.querySelectorAll('article > div > div > .ProseMirror > p > strong + a')).toHaveLength(2)
    expect(document.getElementById('comment-1')).toHaveTextContent('Review notes')
    view.unmount()
    expect.soft(setup).toEqual([false, false, false])
    expect.soft(removal).toEqual([false, false, false])
  } finally {
    create.mockRestore()
    remove.mockRestore()
  }
})

it('keeps the same DOM and clipboard contents as a read-only editor', async () => {
  const { container } = render(<><ActivityComment body="" data={data}/><div><RichComment body="" data={data}/></div></>)
  const [saved, reference] = container.children
  await waitFor(() => expect(reference.querySelector('strong')).toHaveTextContent('Review'))
  expect(saved.isEqualNode(reference)).toBe(true)
  const copy = (wrapper: Element) => {
    const root = wrapper.querySelector('.ProseMirror') as HTMLElement & { editor: Editor }
    const range = document.createRange()
    range.selectNodeContents(root.querySelector('p')!)
    const selection = document.getSelection()!
    selection.removeAllRanges()
    selection.addRange(range)
    expect(selection.toString()).toBe('Review notes')
    root.editor.commands.setTextSelection({ from: 1, to: 13 })
    const board = new Map<string, string>()
    const event = new Event('copy', { bubbles: true, cancelable: true })
    Object.defineProperty(event, 'clipboardData', { value: { clearData: () => board.clear(), setData: board.set.bind(board), getData: board.get.bind(board) } })
    root.dispatchEvent(event)
    selection.removeAllRanges()
    return board
  }
  const expected = copy(reference)
  expect(expected.get('text/plain')).toBe('Review notes')
  expect(expected.get('text/html')).toContain('data-flow-doc')
  expect(copy(saved)).toEqual(expected)
})

it('keeps node views and updates the same editor when the saved body changes', async () => {
  stubEditorEnvironment()
  try {
    const rich = { type: 'doc', content: [
      { type: 'paragraph', content: [{ type: 'mention', attrs: { id: 'user-1', label: 'Viewer' } }] },
      { type: 'image', attrs: { src: '/chart.png', alt: 'Chart' } },
      { type: 'file', attrs: { src: '/notes.txt', title: 'Notes' } },
      { type: 'video', attrs: { src: '/clip.mp4', title: 'Clip' } },
      { type: 'embed', attrs: { src: '/player', embedUrl: '/player', provider: 'player' } },
      { type: 'mathBlock', content: [{ type: 'text', text: 'x^2' }] },
      { type: 'taskList', content: [{ type: 'taskItem', attrs: { checked: true }, content: data.content }] },
    ] }
    const show = (doc: Record<string, unknown>) => <StrictMode><I18nProvider><ActivityComment body="" data={doc}/></I18nProvider></StrictMode>
    const { container, rerender } = render(show(rich))
    const root = container.querySelector('.ProseMirror')!
    expect(root.querySelector('input[type=checkbox]')).toBeChecked()
    expect(root.querySelector('img[alt=Chart]')).toHaveAttribute('src', '/chart.png')
    expect(root.querySelector('.description-file-name')).toHaveTextContent('Notes')
    await waitFor(() => expect(root.querySelector('video')).toHaveAttribute('src', '/clip.mp4'))
    expect(root.querySelector('[data-flow-mention]')).toHaveTextContent('@Viewer')
    expect(root.querySelector('[data-embed-provider] iframe')).toHaveAttribute('src', '/player')
    expect(root.querySelector('.math-block-source')).toHaveTextContent('x^2')
    rerender(show(data))
    await waitFor(() => expect(root.querySelector('video')).toBeNull())
    expect(container.querySelector('.ProseMirror')).toBe(root)
    expect(root.querySelector('a')).toHaveAttribute('href', 'https://example.org/')
  } finally { vi.unstubAllGlobals() }
})

it('preserves focus, selection and undo in a live composer when paging saved comments', async () => {
  stubEditorEnvironment()
  try {
    const workspace = mentionFixture()
    const page = (id: number) => <MentionShell data={workspace}>
      <ActivityComment key={id} body="" data={data}/>
      <Composer/>
    </MentionShell>
    const { rerender } = render(page(1))
    const box = await screen.findByRole('textbox') as HTMLElement & { editor: Editor }
    act(() => {
      box.focus()
      box.editor.chain().insertContent('Draft').setTextSelection({ from: 2, to: 4 }).run()
    })
    rerender(page(2))
    expect(box).toHaveFocus()
    expect(box.editor.state.selection).toMatchObject({ from: 2, to: 4 })
    expect(box).toHaveTextContent('Draft')
    act(() => { box.editor.commands.undo() })
    expect(box).toHaveTextContent(/^$/)
  } finally { vi.unstubAllGlobals() }
})

it('shows a linked comment immediately and mounts its hidden rich views during beforeprint', () => {
  editorViewport()
  const previous = window.location.href
  const comment: Comment = { id: 'linked', version: 1, user: viewer, createdAt: '2026-09-02T00:00:00Z', body: 'Review notes', bodyData: data, reactions: {} }
  try {
    window.history.replaceState(null, '', '#comment-linked')
    render(<MentionShell data={mentionFixture()}><ActivityTimeline events={[]} comments={[comment]} viewerId={viewer.id}
      onReply={vi.fn()} onEdit={vi.fn()} onDelete={vi.fn()} onReaction={vi.fn()}/></MentionShell>)
    const target = document.getElementById('comment-linked')!
    expect(target.querySelector('[data-activity-anchor="comment-linked"]')).toHaveAttribute('data-activity-highlight', 'enter')
    expect(target.querySelector('.comment-body strong')).toHaveTextContent('Review')
    act(() => { window.dispatchEvent(new Event('beforeprint')) })
    expect(target.querySelector('.comment-body [contenteditable=false] strong + a')).toHaveAttribute('href', 'https://example.org/')
  } finally {
    act(() => { window.dispatchEvent(new Event('afterprint')) })
    window.history.replaceState(null, '', previous)
    vi.unstubAllGlobals()
  }
})

it.each(['file', 'image'])('closes only the replaced %s menu on a saved comment refresh', async type => {
  stubEditorEnvironment()
  try {
    const show = (first: string, second: string) => <>{[first, second].map((src, index) =>
      <ActivityComment key={index} body="Removed" data={src ? { type: 'doc', content: [
        { type, attrs: { src, title: src, alt: src } },
        { type: 'paragraph', content: [{ type: 'text', text: first || 'Refreshed' }] },
      ] } : undefined}/>)}</>
    const { container, rerender } = render(show('/first', '/second'))
    const cards = container.querySelectorAll('.description-file, .description-image')
    fireEvent.contextMenu(cards[0])
    fireEvent.contextMenu(cards[1])
    const menu = screen.getByRole('menu')
    rerender(show('', '/second'))
    await screen.findByText('Refreshed')
    expect(screen.getByRole('menu')).toBe(menu)
    rerender(show('', '/updated'))
    await waitFor(() => expect(menu).not.toBeInTheDocument())
    fireEvent.contextMenu(container.querySelector('.description-file, .description-image')!)
    const updatedMenu = screen.getByRole('menu')
    rerender(show('', ''))
    await waitFor(() => expect(updatedMenu).not.toBeInTheDocument())
  } finally {
    fireEvent.keyDown(window, { key: 'Escape' })
    vi.unstubAllGlobals()
  }
})

it('gives saved details a clickable toggle that opens and closes the content', () => {
  const descriptionStyles = readFileSync('src/components/issue/issue-description-editor.css', 'utf8')
  const details = { type: 'details', content: [
    { type: 'detailsSummary', content: [{ type: 'text', text: 'Summary' }] },
    { type: 'detailsContent', content: data.content },
  ] }
  render(<><style>{descriptionStyles}</style><ActivityComment body="" data={{ type: 'doc', content: [details] }}/></>)
  const toggle = screen.getByRole('button', { name: 'Expand details content' })
  expect(toggle).toHaveStyle({ width: '21px', height: '20px', cursor: 'pointer' })
  const content = screen.getByText('Review')
  expect(content).not.toBeVisible()
  fireEvent.click(toggle)
  expect(content).toBeVisible()
  fireEvent.click(toggle)
  expect(content).not.toBeVisible()
})
