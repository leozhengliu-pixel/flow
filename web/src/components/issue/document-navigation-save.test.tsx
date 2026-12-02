import { act, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import type { Editor } from '@tiptap/react'
import { Link, RouterProvider, createMemoryRouter } from 'react-router-dom'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { viewer } from '@/test/fixtures'
import type { DescriptionSnapshot } from './editor/editor-content'
import { IssueDescriptionEditor } from './issue-description-editor'

vi.mock('@/i18n/i18n', () => ({ useI18n: () => ({ t: (value: string) => value }), useOptionalTranslate: () => (value: string) => value }))
vi.mock('@/lib/api', () => ({ realtimeClientId: () => 'navigation-save-test' }))
const notices = vi.hoisted(() => ({ loading: vi.fn(), error: vi.fn(), dismiss: vi.fn(), success: vi.fn() }))
vi.mock('@/lib/toast', () => ({ toast: notices }))

class Socket {
  static OPEN = 1
  static instances: Socket[] = []
  readyState = 0
  onopen?: () => void
  onmessage?: (event: { data: unknown }) => void
  onclose?: () => void
  constructor() { Socket.instances.push(this) }
  send() {}
  close() { if (this.readyState === 3) return; this.readyState = 3; this.onclose?.() }
  sync(documentId: string) {
    this.readyState = 1
    this.onopen?.()
    this.onmessage?.({ data: JSON.stringify({ type: 'document.sync', documentId, updates: [] }) })
  }
}

type Save = { resolve: () => void; reject: (error: Error) => void }

describe('document navigation while a save is in flight', () => {
  let saves: Save[]
  let editor: Editor | null
  const onPersist = vi.fn((_snapshot: DescriptionSnapshot) => new Promise<void>((resolve, reject) => { saves.push({ resolve, reject }) }))

  async function mount() {
    const router = createMemoryRouter([
      { path: '/doc', element: <><Link to="/list">Documents</Link><IssueDescriptionEditor value="Body" editorRef={current => { editor = current }} collaboration={{
        workspaceKey: 'test', documentId: 'document-1', documentVersion: 1, viewer, onPersist, allowDisconnectedSave: true, snapshotOnSave: true, saveDelay: 60_000,
      }}/></> },
      { path: '/list', element: <p>Document list</p> },
    ], { initialEntries: ['/doc'] })
    render(<RouterProvider router={router}/>)
    await waitFor(() => expect(Socket.instances).toHaveLength(1))
    act(() => Socket.instances[0].sync('document-1'))
    await waitFor(() => expect(editor).not.toBeNull())
    act(() => { editor!.view.dispatch(editor!.state.tr.insertText('typed ')) })
    return router
  }

  beforeEach(() => {
    sessionStorage.clear()
    saves = []
    editor = null
    Socket.instances = []
    onPersist.mockClear()
    Object.values(notices).forEach(mock => mock.mockClear())
    vi.stubGlobal('WebSocket', Socket)
    vi.stubGlobal('ResizeObserver', class { observe() {} disconnect() {} unobserve() {} })
    Range.prototype.getClientRects = () => [] as unknown as DOMRectList
    Range.prototype.getBoundingClientRect = () => new DOMRect()
  })
  afterEach(() => { vi.unstubAllGlobals() })

  it('shows a saving notice at once, then navigates once the latest edit is saved, including edits typed during the save', async () => {
    const router = await mount()
    await userEvent.click(screen.getByRole('link', { name: 'Documents' }))
    await waitFor(() => expect(notices.loading).toHaveBeenCalledWith('Saving…', expect.objectContaining({ id: 'document-navigation-save' })))
    await waitFor(() => expect(saves).toHaveLength(1))
    expect(router.state.location.pathname).toBe('/doc')
    act(() => { editor!.view.dispatch(editor!.state.tr.insertText('more ')) })
    await act(async () => { saves[0].resolve() })
    await waitFor(() => expect(saves).toHaveLength(2))
    expect(router.state.location.pathname).toBe('/doc')
    await act(async () => { saves[1].resolve() })
    await waitFor(() => expect(router.state.location.pathname).toBe('/list'))
    expect(await screen.findByText('Document list')).toBeInTheDocument()
    expect(notices.dismiss).toHaveBeenCalledWith('document-navigation-save')
  })

  it('stays on the page with Retry and Stay actions when the save fails, and navigates after a successful retry', async () => {
    const router = await mount()
    await userEvent.click(screen.getByRole('link', { name: 'Documents' }))
    await waitFor(() => expect(saves).toHaveLength(1))
    await act(async () => { saves[0].reject(new Error('boom')) })
    await waitFor(() => expect(notices.error).toHaveBeenCalledWith('Could not save your changes', expect.objectContaining({ id: 'document-navigation-save' })))
    expect(router.state.location.pathname).toBe('/doc')
    const options = notices.error.mock.calls[0][1]
    expect(options.button.label).toBe('Retry')
    expect(options.action.label).toBe('Stay on page')
    act(() => { options.button.onClick() })
    await waitFor(() => expect(saves).toHaveLength(2))
    expect(router.state.location.pathname).toBe('/doc')
    await act(async () => { saves[1].resolve() })
    await waitFor(() => expect(router.state.location.pathname).toBe('/list'))
  })

  it('Stay on page keeps the route and the edit', async () => {
    const router = await mount()
    await userEvent.click(screen.getByRole('link', { name: 'Documents' }))
    await waitFor(() => expect(saves).toHaveLength(1))
    await act(async () => { saves[0].reject(new Error('boom')) })
    await waitFor(() => expect(notices.error).toHaveBeenCalled())
    act(() => { notices.error.mock.calls[0][1].action.onClick() })
    await new Promise(resolve => setTimeout(resolve, 20))
    expect(router.state.location.pathname).toBe('/doc')
    expect(editor!.getText()).toContain('typed')
  })
})
