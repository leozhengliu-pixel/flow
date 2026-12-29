import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { useState } from 'react'
import { beforeEach, describe, expect, it, vi } from 'vitest'

import { completeActionDialog, currentActionDialog } from '@/components/ui/action-dialog-service'
import { logoutAccount } from '@/lib/api'
import { useRouteDocument } from '@/hooks/use-route-document'
import { I18nProvider } from '@/i18n/i18n'
import { clearSessionCaches, flushBeforeSessionEnd } from '@/lib/session-cache-registry'
import { ApiError } from '@/lib/api-client'
import { DOCUMENT_ACCESS_CHANGED_EVENT } from '@/lib/document-access-api'
import { SyncClient } from '@/lib/sync-client'
import { makeBootstrap, project, teammate, viewer } from '@/test/fixtures'
import type { BootstrapData, DocumentRevision, FlowDocument, TrashEntry } from '@/types/flow'
import type { CollaborativeEditorProps } from './collaborative-editor'

const api = vi.hoisted(() => ({
  refreshResourcePreferences: vi.fn().mockResolvedValue(undefined),
  addFavorite: vi.fn(),
  addSubscription: vi.fn(),
  removeFavorite: vi.fn(),
  removeSubscription: vi.fn(),
  getDocument: vi.fn(),
  listDocumentPermissions: vi.fn(),
  replaceDocumentPermissions: vi.fn(),
  updateDocument: vi.fn(),
  listProjectRecords: vi.fn(),
  restoreTrashEntry: vi.fn(),
  restoreDocumentRevision: vi.fn(),
}))
const toasts = vi.hoisted(() => ({ loading: vi.fn(() => 'document-write'), success: vi.fn(), error: vi.fn() }))
const layout = vi.hoisted(() => ({ phone: false }))
const directory = vi.hoisted(() => ({ loadResourceMembers: vi.fn() }))
vi.mock('@/hooks/use-phone-layout', () => ({ usePhoneLayout: () => layout.phone }))
vi.mock('@/lib/toast', () => ({ toast: toasts }))
vi.mock('@/lib/resource-preferences', () => ({ refreshResourcePreferences: api.refreshResourcePreferences }))
vi.mock('@/lib/resource-window-adapters', async importOriginal => ({
  ...await importOriginal<typeof import('@/lib/resource-window-adapters')>(), ...directory,
}))

vi.mock('@/components/documents/collaborative-editor', () => ({
  CollaborativeEditor: ({ value, document, editorKey }: CollaborativeEditorProps) => <div key={editorKey} aria-label="Document content" className="flow-prosemirror" data-content-state={document.contentState} data-content-version={document.contentVersion}>{value.split('\n\n').filter(Boolean).map(text => <p key={text}>{text}</p>)}</div>,
}))
vi.mock('@/components/issue/issue-description-editor', () => ({
  IssueDescriptionEditor: (props: { readOnly?: boolean; value: string }) => <div aria-label="Read-only content" data-readonly={String(Boolean(props.readOnly))}>{props.value}</div>,
}))
vi.mock('@/components/views/view-icon-picker', () => ({ ViewGlyph: ({ icon, color }: { icon?: string; color?: string }) => <svg aria-hidden="true" data-color={color} data-icon={icon}/>, ViewIconPicker: () => <button aria-label="Document icon"/> }))
vi.mock('./document-history-dialog', () => ({ DocumentHistoryDialog: ({ open, onRestore }: { open: boolean; onRestore: (id: string) => Promise<void> }) =>
  open ? <div aria-label="History dialog" role="dialog"><button onClick={() => onRestore('revision-1')}>Restore version</button></div> : null }))
vi.mock('./document-template-button', () => ({ DocumentTemplateButton: () => <span data-testid="template-button"/> }))
const shareApi = vi.hoisted(() => ({ getDocumentAccess: vi.fn((): Promise<unknown> => new Promise(() => undefined)) }))
vi.mock('@/lib/document-access-api', async importOriginal => ({ ...await importOriginal<typeof import('@/lib/document-access-api')>(), ...shareApi }))
vi.mock('./document-share', () => ({ DocumentShare: ({ open, shareState }: { open?: boolean; shareState: { state: { status: string } } }) => shareState.state.status === 'unsupported' ? null : open ? <div aria-label="Share" role="dialog"/> : <button aria-label="Share" className="document-share-button" type="button"/> }))
vi.mock('./document-owner-picker', async importOriginal => ({
  ...(await importOriginal<typeof import('./document-owner-picker')>()),
  DocumentOwnerPicker: ({ trigger, open }: { trigger: React.ReactNode; open?: boolean }) => <button aria-label="Change owner" data-open={String(Boolean(open))}>{trigger}</button>,
}))
vi.mock('@/lib/api', async importOriginal => ({
  ...(await importOriginal<typeof import('@/lib/api')>()),
  ...api,
}))

import { DOCUMENT_TEMPLATE_APPLIED_EVENT, requestDocumentUiAction } from './document-actions'
import { DocumentPage, type DocumentPageProps } from './document-page'

const flowDocument = {
  id: 'document-1', slugId: 'document-one', title: 'Document one', content: '', color: '#8b8b90', creator: viewer,
  projectIds: [], teamIds: ['team-1'], subscriberIds: [viewer.id], favorite: false,
  createdAt: '2026-09-01T02:30:00.000Z', updatedAt: '2026-09-01T04:49:00.000Z',
  revisions: [{ id: 'revision-1', documentId: 'document-1', title: 'Document one', content: '', author: viewer, createdAt: '2026-09-01T04:49:00.000Z' }],
} as FlowDocument

function renderPage(overrides: Partial<DocumentPageProps> & { document?: FlowDocument; dataOverrides?: Parameters<typeof makeBootstrap>[0] } = {}) {
  const document = overrides.document ?? flowDocument
  const data = overrides.data ?? makeBootstrap({ comments: { [document.id]: [] }, documents: [document], favorites: [], subscriptions: [], ...overrides.dataOverrides })
  const props = { onBack: vi.fn(), onReload: vi.fn().mockResolvedValue(undefined), ...overrides, data, document }
  const view = render(<I18nProvider><DocumentPage {...props}/></I18nProvider>)
  return { ...view, props, data }
}

const fs = await import('node:' + 'fs') as { readFileSync: (path: string, encoding: 'utf8') => string }
const here = import.meta.url
const readStyles = (name: string) => fs.readFileSync(decodeURIComponent(new URL(name, here).pathname), 'utf8')
const documentPageCss = readStyles('document-page.css')
const documentPrintCss = readStyles('document-print.css')
const documentMetaLineCss = readStyles('document-meta-line.css')
class ResizeObserverStub { observe() {} unobserve() {} disconnect() {} }
vi.stubGlobal('ResizeObserver', (globalThis as { ResizeObserver?: unknown }).ResizeObserver ?? ResizeObserverStub)
const writeText = vi.fn().mockResolvedValue(undefined)
const menuRows = () => within(screen.getByRole('menu')).getAllByRole('menuitem').map(row => row.getAttribute('data-menu-item'))

describe('DocumentPage header', () => {
  beforeEach(() => {
    layout.phone = false
    localStorage.clear()
    Object.values(api).forEach(mock => mock.mockReset())
    directory.loadResourceMembers.mockReset()
    api.refreshResourcePreferences.mockResolvedValue(undefined)
    api.addFavorite.mockResolvedValue(undefined)
    api.addSubscription.mockResolvedValue(undefined)
    api.removeFavorite.mockResolvedValue(undefined)
    api.removeSubscription.mockResolvedValue(undefined)
    api.listDocumentPermissions.mockResolvedValue([])
    api.replaceDocumentPermissions.mockResolvedValue([])
    api.updateDocument.mockResolvedValue({})
    api.restoreTrashEntry.mockResolvedValue({})
    toasts.success.mockReset()
    toasts.error.mockReset()
    writeText.mockClear()
    Object.defineProperty(navigator, 'clipboard', { configurable: true, value: { writeText } })
  })

  it('keeps a document title autosave pending on Escape after a rename', async () => {
    const { props, rerender } = renderPage()
    const input = screen.getByLabelText('Document title')
    act(() => input.focus())
    fireEvent.change(input, { target: { value: 'Typing' } })
    rerender(<I18nProvider><DocumentPage {...props} document={{ ...flowDocument, title: 'Remote', updatedBy: teammate, version: 2 }}/></I18nProvider>)
    expect(input).toHaveValue('Typing')
    const saved = { ...flowDocument, title: 'Typing', version: 3 }
    api.updateDocument.mockResolvedValueOnce(saved)
    fireEvent.keyDown(input, { key: 'Escape' })
    expect(input).toHaveValue('Typing')
    expect(input).toHaveFocus()
    expect(api.updateDocument).not.toHaveBeenCalled()
    await waitFor(() => expect(props.onReload).toHaveBeenCalledWith(saved))
    expect(api.updateDocument).toHaveBeenCalledExactlyOnceWith(flowDocument.id, { title: 'Typing' }, props.data.workspace.urlKey)
    rerender(<I18nProvider><DocumentPage {...props} document={saved}/></I18nProvider>)
    await act(async () => { await flushBeforeSessionEnd() })
    expect(api.updateDocument).toHaveBeenCalledOnce()
    api.updateDocument.mockResolvedValueOnce({ ...saved, title: 'Next', version: 4 })
    fireEvent.change(input, { target: { value: 'Next' } })
    await act(async () => input.blur())
    expect(api.updateDocument).toHaveBeenCalledTimes(2)
    expect(api.updateDocument).toHaveBeenLastCalledWith(flowDocument.id, { title: 'Next' }, props.data.workspace.urlKey)
  })

  it.each([['before', 2], ['after', 2], ['before', 3], ['after', 3]] as const)('keeps the draft and retry when the earlier title refresh arrives %s failure at v%i', async (timing, version) => {
    const saved = { ...flowDocument, title: 'First', updatedBy: viewer, version: 2 }
    let finish!: () => void
    api.updateDocument.mockImplementationOnce(() => new Promise(resolve => { finish = () => resolve(saved) }))
      .mockRejectedValueOnce(new TypeError('offline'))
    const { props, rerender } = renderPage()
    const title = screen.getByLabelText('Document title')
    fireEvent.change(title, { target: { value: 'First' } })
    fireEvent.blur(title)
    fireEvent.change(title, { target: { value: 'Second' } })
    await act(async () => finish())
    expect(props.onReload).toHaveBeenCalledExactlyOnceWith(saved)
    const refresh = () => rerender(<I18nProvider><DocumentPage {...props} document={{ ...saved, version }}/></I18nProvider>)
    if (timing === 'before') refresh()
    expect(title).toHaveValue('Second')
    await act(async () => { fireEvent.blur(title) })
    expect(screen.getByText('Could not save')).toBeVisible()
    if (timing === 'after') refresh()
    expect(title).toHaveValue('Second')
    expect(screen.getByText('Could not save')).toBeVisible()
    expect(props.onReload).toHaveBeenCalledOnce()
    await act(async () => { fireEvent.focus(title); fireEvent.blur(title) })
    expect(api.updateDocument).toHaveBeenCalledTimes(3)
    expect(api.updateDocument).toHaveBeenLastCalledWith(flowDocument.id, { title: 'Second' }, 'workspace')
    expect(screen.queryByText('Could not save')).toBeNull()
  })

  it('saves an unblurred document title once on leave', async () => {
    vi.useFakeTimers()
    try {
      const view = renderPage()
      fireEvent.change(screen.getByLabelText('Document title'), { target: { value: 'Last title' } })
      view.unmount()
      expect(api.updateDocument).toHaveBeenCalledExactlyOnceWith('document-1', { title: 'Last title' }, 'workspace')
      await vi.advanceTimersByTimeAsync(600)
      expect(api.updateDocument).toHaveBeenCalledOnce()
    } finally { vi.useRealTimers() }
  })

  it.each([new TypeError('offline'), new ApiError('busy', 503)])('retries a title on the next blur after %s', async error => {
    api.updateDocument.mockRejectedValueOnce(error)
    const { props, unmount } = renderPage()
    const title = screen.getByLabelText('Document title')
    fireEvent.focus(title)
    fireEvent.change(title, { target: { value: 'Pending' } })
    await act(async () => { fireEvent.blur(title) })
    expect(api.updateDocument).toHaveBeenCalledOnce()
    await act(async () => { fireEvent.focus(title); fireEvent.blur(title) })
    expect(api.updateDocument).toHaveBeenCalledTimes(2)
    expect(api.updateDocument).toHaveBeenLastCalledWith(flowDocument.id, { title: 'Pending' }, 'workspace')
    expect(props.onReload).toHaveBeenCalledOnce()
    unmount()
    expect(api.updateDocument).toHaveBeenCalledTimes(2)
  })

  it.each(['rename', 'restore'])('replaces a failed title after my own %s without asking to discard it', async action => {
    api.updateDocument.mockRejectedValueOnce(new TypeError('offline'))
    const { props, rerender } = renderPage({ openHistoryRequest: action === 'restore' })
    const title = screen.getByLabelText('Document title')
    fireEvent.focus(title)
    fireEvent.change(title, { target: { value: 'Draft' } })
    await act(async () => { fireEvent.blur(title) })
    expect(screen.getByText('Could not save')).toBeVisible()
    const saved = { ...flowDocument, title: 'Final', updatedBy: viewer, version: 2 }
    if (action === 'restore') {
      api.restoreDocumentRevision.mockResolvedValueOnce(saved)
      await act(async () => { fireEvent.click(screen.getByText('Restore version')) })
    } else {
      rerender(<I18nProvider><DocumentPage {...props} document={saved}/></I18nProvider>)
    }
    expect(title).toHaveValue('Final')
    expect(await flushBeforeSessionEnd()).toBe(true)
    expect(screen.queryByText('Could not save')).toBeNull()
    expect(api.updateDocument).toHaveBeenCalledOnce()
  })

  it.each([new TypeError('offline'), new ApiError('busy', 503)])('keeps a failed title visible after another editor renames and waits for new typing after %s', async error => {
    api.updateDocument.mockRejectedValueOnce(error)
    const { props, rerender } = renderPage()
    const title = screen.getByLabelText('Document title')
    fireEvent.focus(title)
    fireEvent.change(title, { target: { value: 'Draft' } })
    await act(async () => { fireEvent.blur(title) })
    expect(screen.getByText('Could not save')).toBeVisible()
    rerender(<I18nProvider><DocumentPage {...props} document={{ ...flowDocument, title: 'Final', updatedBy: teammate, version: 2 }}/></I18nProvider>)
    expect(title).toHaveValue('Draft')
    await act(async () => { fireEvent.focus(title); fireEvent.blur(title) })
    expect(api.updateDocument).toHaveBeenCalledOnce()
    expect(screen.getByText('Could not save')).toBeVisible()
    expect(await flushBeforeSessionEnd()).toBe(false)
    fireEvent.change(title, { target: { value: 'Revised' } })
    await act(async () => { fireEvent.blur(title) })
    expect(api.updateDocument).toHaveBeenLastCalledWith(flowDocument.id, { title: 'Revised' }, 'workspace')
    expect(await flushBeforeSessionEnd()).toBe(true)
  })

  it.each(['blur', 'autosave'])('keeps a teammate rename received before the title save fails on %s', async trigger => {
    vi.useFakeTimers()
    try {
      let refuse!: (error: Error) => void
      api.updateDocument.mockImplementationOnce(() => new Promise((_, reject) => { refuse = reject }))
      const { props, rerender } = renderPage()
      const title = screen.getByLabelText('Document title')
      fireEvent.focus(title)
      fireEvent.change(title, { target: { value: 'Draft' } })
      if (trigger === 'autosave') await act(() => vi.advanceTimersByTimeAsync(600))
      fireEvent.blur(title)
      rerender(<I18nProvider><DocumentPage {...props} document={{ ...flowDocument, title: 'Final', updatedBy: teammate, version: 2 }}/></I18nProvider>)
      await act(async () => { refuse(new ApiError('busy', 503)) })
      await act(async () => { fireEvent.focus(title); fireEvent.blur(title) })
      expect(api.updateDocument).toHaveBeenCalledOnce()
      expect(title).toHaveValue('Draft')
      expect(screen.getByText('Could not save')).toBeVisible()
      expect(await flushBeforeSessionEnd()).toBe(false)
    } finally { vi.useRealTimers() }
  })

  it.each([viewer, teammate])('handles a rename by $name while a failed title still has focus', async editor => {
    vi.useFakeTimers()
    try {
      api.updateDocument.mockRejectedValueOnce(new ApiError('busy', 503))
      const { props, rerender } = renderPage()
      const title = screen.getByLabelText('Document title')
      fireEvent.focus(title)
      fireEvent.change(title, { target: { value: 'Draft' } })
      await act(() => vi.advanceTimersByTimeAsync(600))
      expect(screen.getByText('Could not save')).toBeVisible()
      rerender(<I18nProvider><DocumentPage {...props} document={{ ...flowDocument, title: 'Final', updatedBy: editor, version: 2 }}/></I18nProvider>)
      await act(async () => { fireEvent.blur(title) })
      expect(api.updateDocument).toHaveBeenCalledOnce()
      expect(title).toHaveValue(editor === viewer ? 'Final' : 'Draft')
      expect(await flushBeforeSessionEnd()).toBe(editor === viewer)
    } finally { vi.useRealTimers() }
  })

  it('shows the latest rename on blur of an untouched title', () => {
    const { props, rerender } = renderPage()
    const title = screen.getByLabelText('Document title')
    fireEvent.focus(title)
    rerender(<I18nProvider><DocumentPage {...props} document={{ ...flowDocument, title: 'Final', updatedBy: teammate, version: 2 }}/></I18nProvider>)
    expect(title).toHaveValue(flowDocument.title)
    fireEvent.blur(title)
    expect(title).toHaveValue('Final')
    expect(within(screen.getByRole('navigation', { name: /breadcrumb/i })).getByText('Final')).toBeVisible()
    expect(api.updateDocument).not.toHaveBeenCalled()
  })

  it('retries a refused title once per blur until it saves', async () => {
    vi.useFakeTimers()
    try {
      api.updateDocument.mockRejectedValue(new ApiError('busy', 503))
      const view = renderPage()
      const title = screen.getByLabelText('Document title')
      fireEvent.change(title, { target: { value: 'Pending' } })
      await act(() => vi.advanceTimersByTimeAsync(600))
      expect(api.updateDocument).toHaveBeenCalledOnce()
      await act(async () => { fireEvent.blur(title) })
      expect(api.updateDocument).toHaveBeenCalledTimes(2)
      await act(async () => { fireEvent.focus(title); fireEvent.blur(title) })
      expect(api.updateDocument).toHaveBeenCalledTimes(3)
      expect(await flushBeforeSessionEnd()).toBe(false)
      await act(() => vi.advanceTimersByTimeAsync(5000))
      expect(api.updateDocument).toHaveBeenCalledTimes(3)
      api.updateDocument.mockResolvedValueOnce({ ...flowDocument, title: 'Pending' })
      await act(async () => { fireEvent.focus(title); fireEvent.blur(title) })
      expect(api.updateDocument).toHaveBeenLastCalledWith(flowDocument.id, { title: 'Pending' }, 'workspace')
      expect(await flushBeforeSessionEnd()).toBe(true)
      await act(async () => { fireEvent.focus(title); fireEvent.blur(title) })
      view.unmount()
      await vi.advanceTimersByTimeAsync(0)
      expect(api.updateDocument).toHaveBeenCalledTimes(4)
    } finally { vi.useRealTimers() }
  })

  it('keeps the newer title queued after reopening when the earlier save fails', async () => {
    vi.useFakeTimers()
    try {
      let refuse!: (error: Error) => void
      api.updateDocument.mockImplementationOnce(() => new Promise((_, reject) => { refuse = reject }))
      const view = renderPage()
      const title = screen.getByLabelText('Document title')
      fireEvent.change(title, { target: { value: 'Earlier' } })
      await act(() => vi.advanceTimersByTimeAsync(600))
      fireEvent.blur(title)
      view.unmount()
      renderPage()
      const reopened = screen.getByLabelText('Document title')
      fireEvent.change(reopened, { target: { value: 'Later' } })
      fireEvent.blur(reopened)
      await act(async () => { refuse(new ApiError('busy', 503)) })
      expect(api.updateDocument.mock.calls.map(([, input]) => input.title)).toEqual(['Earlier', 'Later'])
    } finally { vi.useRealTimers() }
  })

  it('retries a blurred title after unmount', async () => {
    vi.useFakeTimers()
    try {
      let refuse!: (error: Error) => void
      api.updateDocument.mockImplementationOnce(() => new Promise((_, reject) => { refuse = reject }))
      const view = renderPage()
      const title = screen.getByLabelText('Document title')
      fireEvent.change(title, { target: { value: 'New title' } })
      await act(() => vi.advanceTimersByTimeAsync(600))
      fireEvent.blur(title)
      view.unmount()
      expect(api.updateDocument).toHaveBeenCalledOnce()
      refuse(new ApiError('busy', 503))
      await vi.advanceTimersByTimeAsync(0)
      expect(api.updateDocument).toHaveBeenCalledTimes(2)
      expect(api.updateDocument.mock.calls[1]).toEqual(api.updateDocument.mock.calls[0])
    } finally { vi.useRealTimers() }
  })

  it.each([new TypeError('offline'), new ApiError('busy', 503)])('retries and saves the title on blur after %s', async error => {
    vi.useFakeTimers()
    try {
      api.updateDocument.mockRejectedValueOnce(error)
      const { props } = renderPage()
      const title = screen.getByLabelText('Document title')
      fireEvent.change(title, { target: { value: 'new title' } })
      await act(() => vi.advanceTimersByTimeAsync(600))
      expect(api.updateDocument).toHaveBeenCalledOnce()
      await act(async () => { fireEvent.blur(title) })
      expect(api.updateDocument).toHaveBeenCalledTimes(2)
      expect(api.updateDocument).toHaveBeenLastCalledWith(flowDocument.id, { title: 'new title' }, 'workspace')
      expect(props.onReload).toHaveBeenCalledOnce()
      expect(await flushBeforeSessionEnd()).toBe(true)
      expect(api.updateDocument).toHaveBeenCalledTimes(2)
    } finally { vi.useRealTimers() }
  })

  it.each([new ApiError('busy', 503), new TypeError('offline')])('asks before discarding a refused title at sign-out after %s and keeps it on cancellation', async error => {
    vi.useFakeTimers()
    const send = vi.spyOn(globalThis, 'fetch').mockResolvedValue(new Response(null, { status: 204 }))
    try {
      api.updateDocument.mockRejectedValueOnce(error)
      const { props, rerender } = renderPage()
      const title = screen.getByLabelText('Document title')
      fireEvent.focus(title)
      fireEvent.change(title, { target: { value: 'My title' } })
      await act(() => vi.advanceTimersByTimeAsync(600))
      expect(screen.getByText('Could not save')).toBeVisible()
      rerender(<I18nProvider><DocumentPage {...props} document={{ ...flowDocument, title: 'Other tab', version: 2 }}/></I18nProvider>)
      const logout = logoutAccount()
      await act(() => vi.advanceTimersByTimeAsync(0))
      const question = currentActionDialog()
      if (question) completeActionDialog(false)
      expect(api.updateDocument).toHaveBeenCalledOnce()
      expect(question).toMatchObject({ title: 'Discard changes?' })
      expect(await logout).toBe(false)
      expect(send).not.toHaveBeenCalledWith('/api/auth/logout', expect.anything())
      expect(title).toHaveValue('My title')
    } finally { send.mockRestore(); vi.useRealTimers() }
  })

  it('saves a new title at sign-out without asking about an earlier failure', async () => {
    vi.useFakeTimers()
    const send = vi.spyOn(globalThis, 'fetch').mockResolvedValue(new Response(null, { status: 204 }))
    try {
      api.updateDocument.mockRejectedValueOnce(new ApiError('busy', 503))
      renderPage()
      const title = screen.getByLabelText('Document title')
      fireEvent.change(title, { target: { value: 'First' } })
      await act(() => vi.advanceTimersByTimeAsync(600))
      expect(screen.getByText('Could not save')).toBeVisible()
      fireEvent.change(title, { target: { value: 'Second' } })
      const logout = logoutAccount()
      await act(() => vi.advanceTimersByTimeAsync(0))
      const question = currentActionDialog()
      if (question) completeActionDialog(false)
      await logout
      expect(question).toBeUndefined()
      expect(api.updateDocument).toHaveBeenCalledTimes(2)
      expect(api.updateDocument).toHaveBeenLastCalledWith(flowDocument.id, { title: 'Second' }, 'workspace')
      expect(send).toHaveBeenCalledWith('/api/auth/logout', expect.anything())
    } finally { send.mockRestore(); vi.useRealTimers() }
  })

  it.each(['flush', 'discard'])('%s handles a debounced document title once at session end', async action => {
    vi.useFakeTimers()
    try {
      renderPage()
      const title = screen.getByLabelText('Document title')
      fireEvent.change(title, { target: { value: 'new title' } })
      expect(api.updateDocument).not.toHaveBeenCalled()
      if (action === 'flush') await act(() => flushBeforeSessionEnd())
      else clearSessionCaches()
      expect(api.updateDocument).toHaveBeenCalledTimes(action === 'flush' ? 1 : 0)
      fireEvent.blur(title)
      await act(() => vi.advanceTimersByTimeAsync(700))
      expect(api.updateDocument).toHaveBeenCalledTimes(action === 'flush' ? 1 : 0)
    } finally { vi.useRealTimers() }
  })

  it('persists the document favorite switch before refreshing the sidebar', async () => {
    const user = userEvent.setup()
    const { props } = renderPage()
    const favoriteSwitch = screen.getByRole('switch', { name: 'Add to favorites' })
    expect(favoriteSwitch).toHaveAttribute('aria-checked', 'false')
    await user.click(favoriteSwitch)
    await waitFor(() => expect(api.addFavorite).toHaveBeenCalledWith('document', flowDocument.id, undefined, 'workspace'))
    expect(api.refreshResourcePreferences).not.toHaveBeenCalled()
    expect(props.onReload).not.toHaveBeenCalled()
  })

  it('leaves a frame for the editable title and shell before mounting the editor', () => {
    vi.useFakeTimers({ toFake: ['requestAnimationFrame', 'cancelAnimationFrame'] })
    try {
      renderPage()
      const title = screen.getByRole('textbox', { name: 'Document title' })
      expect(title).toBeVisible()
      expect(title).not.toHaveAttribute('readonly')
      expect(screen.getByRole('status')).toHaveTextContent('Loading document')
      fireEvent.change(title, { target: { value: 'First draft' } })
      act(() => vi.advanceTimersToNextFrame())
      expect(screen.queryByLabelText('Document content')).not.toBeInTheDocument()
      act(() => vi.advanceTimersToNextFrame())
      expect(screen.getByLabelText('Document content')).toBeInTheDocument()
      expect(screen.queryByText('Loading document')).not.toBeInTheDocument()
      expect(title).toHaveValue('First draft')
    } finally {
      vi.useRealTimers()
    }
  })

  it('mounts the editor only once a document from a cached snapshot has its server body', async () => {
    const cached = { ...flowDocument, content: '' }
    const { rerender, props } = renderPage({ document: cached, bodyPending: true })
    expect(screen.getByRole('status')).toHaveTextContent('Loading document')
    expect(screen.queryByLabelText('Document content')).not.toBeInTheDocument()
    const fresh = { ...flowDocument, content: 'Server body' }
    rerender(<I18nProvider><DocumentPage {...props} document={fresh} bodyPending={false}/></I18nProvider>)
    expect(await screen.findByLabelText('Document content')).toHaveTextContent('Server body')
  })

  it('gives the mounted editor the saved template body and collaboration state together', async () => {
    const blank = { ...flowDocument, version: 1, contentVersion: 0 }
    const { rerender, props } = renderPage({ document: blank })
    const editor = await screen.findByLabelText('Document content')
    const saved = { ...blank, title: 'Kickoff', content: '# Goals', version: 2, contentVersion: 1, contentState: 'saved-state', collaborationId: blank.id }
    act(() => { window.dispatchEvent(new CustomEvent<FlowDocument>(DOCUMENT_TEMPLATE_APPLIED_EVENT, { detail: saved })) })
    expect(screen.getByLabelText('Document content')).toBe(editor)
    expect(editor).toHaveTextContent('# Goals')
    expect(editor).toHaveAttribute('data-content-version', '1')
    expect(editor).toHaveAttribute('data-content-state', 'saved-state')
    rerender(<I18nProvider><DocumentPage {...props} document={{ ...saved }}/></I18nProvider>)
    expect(screen.getByLabelText('Document content')).toBe(editor)
  })

  it.each(['Server body', ''])('shows an independently fetched body %j before bootstrap confirms the snapshot', async content => {
    const snapshot = makeBootstrap({ documents: [], comments: {}, favorites: [], subscriptions: [] })
    const onBack = vi.fn(), onReload = vi.fn()
    api.getDocument.mockResolvedValue({ ...flowDocument, content })
    function DocumentRoute({ bodyPending }: { bodyPending: boolean }) {
      const [data, setData] = useState<BootstrapData | null>(snapshot)
      const document = data?.documents[0]
      useRouteDocument({ data, setData, slugId: flowDocument.slugId, found: Boolean(document) })
      return data && document ? <DocumentPage data={data} document={document} bodyPending={bodyPending} onBack={onBack} onReload={onReload}/> : null
    }
    const { rerender } = render(<I18nProvider><DocumentRoute bodyPending/></I18nProvider>)
    const body = await screen.findByLabelText('Read-only content')
    expect(body.textContent).toBe(content)
    expect(body).toHaveAttribute('data-readonly', 'true')
    expect(screen.getByRole('textbox', { name: 'Document title' })).toHaveAttribute('readonly')
    expect(screen.queryByText('Loading document')).not.toBeInTheDocument()
    rerender(<I18nProvider><DocumentRoute bodyPending={false}/></I18nProvider>)
    expect(await screen.findByLabelText('Document content')).toBeInTheDocument()
    expect(screen.getByRole('textbox', { name: 'Document title' })).not.toHaveAttribute('readonly')
  })

  it('has no Activity panel and, no docked agent rail or header chat button', () => {
    const { container } = renderPage()
    expect(screen.queryByRole('complementary', { name: 'Activity' })).not.toBeInTheDocument()
    expect(container.querySelector('.document-agent-rail')).toBeNull()
    expect(screen.queryByRole('button', { name: 'Agent chat' })).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: /Open chat|打开聊天/ })).not.toBeInTheDocument()
  })

  it('shows Team › Documents › title for a team document and Project › title for a project document', () => {
    const { unmount } = renderPage()
    expect(screen.getByRole('link', { name: 'Test team' })).toHaveAttribute('href', '/workspace/team/TST/overview')
    expect(screen.getByRole('link', { name: /Documents|文档/ })).toHaveAttribute('href', '/workspace/team/TST/documents')
    expect(within(screen.getByRole('navigation', { name: /breadcrumb|面包屑/i })).getByText('Document one')).toBeVisible()
    unmount()

    const inProject = { ...flowDocument, teamIds: [], projectIds: [project.id] } as FlowDocument
    renderPage({ document: inProject })
    expect(screen.getByRole('link', { name: project.name })).toHaveAttribute('href', expect.stringContaining('/workspace/project/'))
    expect(screen.queryByRole('link', { name: /Documents|文档/ })).not.toBeInTheDocument()
  })

  it('falls back to the navigation origin when the document has no parent', async () => {
    const user = userEvent.setup()
    const orphan = { ...flowDocument, teamIds: [] } as FlowDocument
    const { props } = renderPage({ document: orphan, origin: { label: 'Inbox' } })
    await user.click(screen.getByRole('button', { name: 'Inbox' }))
    expect(props.onBack).toHaveBeenCalled()
  })

  it('shows the owner and last editor under the title: Updated <time ago>, and opens the history from the last edit', async () => {
    const user = userEvent.setup()
    renderPage({ document: { ...flowDocument, content: 'Some body text' } as FlowDocument })
    expect(document.querySelector('.document-header .document-meta-trigger')).not.toBeInTheDocument()
    const trigger = screen.getByRole('button', { name: /^Document metadata; Updated / })
    expect(document.querySelector('.document-title-editor + .document-meta-line')).toContainElement(trigger)
    expect(trigger.querySelector('.document-meta-trigger__text')).toHaveTextContent(/^Updated (just now|\d+(min|h|d|w|mo|y) ago)$/)
    expect(trigger.querySelectorAll('[data-user-avatar]')).toHaveLength(1)
    await user.click(trigger)
    expect(screen.queryByRole('checkbox', { name: /Show author names|显示作者姓名/ })).not.toBeInTheDocument()
    expect(screen.getByText(/Owned by|所有者/)).toBeVisible()
    expect(within(screen.getByRole('button', { name: 'Change owner' })).getByText('Viewer')).toBeVisible()
    expect(screen.getByText(/Last edit by|最后编辑者/)).toBeVisible()
    await user.click(screen.getByRole('button', { name: /Open document history|打开文档历史/ }))
    expect(await screen.findByRole('dialog', { name: 'History dialog' })).toBeVisible()
  })

  it('names the last editor the server reports and counts up from its update time', () => {
    const edited = { ...flowDocument, content: 'Some body text', updatedAt: new Date(Date.now() - 2 * 60_000).toISOString(), updatedBy: teammate } as FlowDocument
    renderPage({ document: edited })
    const trigger = screen.getByRole('button', { name: /^Document metadata/ })
    expect(trigger.querySelector('.document-meta-trigger__text')).toHaveTextContent('Updated 2min ago')
    expect(trigger.getAttribute('aria-label')).toBe('Document metadata; Updated 2 minutes ago; Owned by Viewer; Last edited by Teammate')
    expect(trigger.querySelectorAll('[data-user-avatar]')).toHaveLength(2)
  })

  it('reads Created while the body is empty', () => {
    renderPage()
    expect(screen.getByRole('button', { name: /^Document metadata; Created / }).querySelector('.document-meta-trigger__text')).toHaveTextContent(/^Created /)
  })

  it('shows "No owner" when the document has no owner permission', async () => {
    const user = userEvent.setup()
    const noOwner = { ...flowDocument, permissions: [{ id: 'p', documentId: 'document-1', subjectType: 'user', subjectId: teammate.id, role: 'editor' }] } as FlowDocument
    renderPage({ document: noOwner })
    await user.click(screen.getByRole('button', { name: /^Document metadata/ }))
    expect(within(screen.getByRole('button', { name: 'Change owner' })).getByText(/No owner|无所有者/)).toBeVisible()
  })

  it('opens the history dialog on arrival when a resource menu requests it', async () => {
    const handled = vi.fn()
    renderPage({ openHistoryRequest: true, onHistoryRequestHandled: handled })
    expect(await screen.findByRole('dialog', { name: 'History dialog' })).toBeVisible()
    expect(handled).toHaveBeenCalledTimes(1)
  })

  it('copies the canonical URL from the link button with its tooltip and toast', async () => {
    const user = userEvent.setup()
    Object.defineProperty(navigator, 'clipboard', { configurable: true, value: { writeText } })
    renderPage()
    const link = screen.getByRole('button', { name: 'Copy document URL' })
    await user.hover(link)
    const tooltip = await screen.findByRole('tooltip', undefined, { timeout: 2000 })
    expect(tooltip).toHaveTextContent('Copy document URL')
    expect(tooltip.textContent).toMatch(/⌘\s*⇧\s*,/)
    await user.click(link)
    await waitFor(() => expect(writeText).toHaveBeenCalledWith(`${location.origin}/workspace/document/document-one`))
    expect(toasts.success).toHaveBeenCalledWith('Copied document link to clipboard')
  })

  it('opens a subscribers popover from the bell: viewer check plus the other members', async () => {
    const user = userEvent.setup()
    const { props } = renderPage()
    await user.click(screen.getByRole('button', { name: 'Change document subscribers' }))
    expect(screen.getByTestId('document-subscriber-chip')).toHaveTextContent(`Document ⋅ ${flowDocument.title}`)
    const list = await screen.findByRole('group', { name: 'Document subscribers' })
    expect(within(list).getByRole('checkbox', { name: 'Viewer' })).toBeChecked()
    expect(within(list).getByRole('checkbox', { name: 'Teammate' })).not.toBeChecked()

    await user.click(within(list).getByRole('checkbox', { name: 'Teammate' }))
    await waitFor(() => expect(api.updateDocument).toHaveBeenCalledWith(flowDocument.id, { subscriberIds: [viewer.id, teammate.id] }))
    expect(props.onReload).toHaveBeenCalled()

    await user.click(within(list).getByRole('checkbox', { name: 'Viewer' }))
    await waitFor(() => expect(api.removeSubscription).toHaveBeenCalledWith('document', flowDocument.id))
    expect(api.refreshResourcePreferences).toHaveBeenCalledWith('workspace')
  })

  it('removes a subscriber through the subscribers popover', async () => {
    const user = userEvent.setup()
    const subscribed = { ...flowDocument, subscriberIds: [viewer.id, teammate.id] } as FlowDocument
    renderPage({ document: subscribed })
    await user.click(screen.getByRole('button', { name: 'Change document subscribers' }))
    await user.click(await screen.findByRole('checkbox', { name: 'Teammate' }))
    await waitFor(() => expect(api.updateDocument).toHaveBeenCalledWith(flowDocument.id, { subscriberIds: [viewer.id] }))
  })

  it('subscribes the viewer from the popover when not subscribed yet', async () => {
    const user = userEvent.setup()
    const unsubscribed = { ...flowDocument, subscriberIds: [] } as FlowDocument
    renderPage({ document: unsubscribed })
    await user.click(screen.getByRole('button', { name: 'Change document subscribers' }))
    await user.click(await screen.findByRole('checkbox', { name: 'Viewer' }))
    await waitFor(() => expect(api.addSubscription).toHaveBeenCalledWith('document', flowDocument.id))
  })

  it('keeps the unsubscribed desktop viewer after subscribers and before other users', async () => {
    const user = userEvent.setup()
    renderPage({ document: { ...flowDocument, subscriberIds: [teammate.id] } as FlowDocument })
    await user.click(screen.getByRole('button', { name: 'Change document subscribers' }))
    const list = await screen.findByRole('group', { name: 'Document subscribers' })
    const rows = within(list).getAllByRole('checkbox')
    expect(rows.slice(0, 2).map(row => row.getAttribute('aria-label'))).toEqual(['Teammate', 'Viewer'])
    expect(rows[0]).toBeChecked()
    expect(rows[1]).not.toBeChecked()
  })

  it('resets the subscriber search when its popover closes', async () => {
    const user = userEvent.setup()
    renderPage()
    const bell = screen.getByRole('button', { name: 'Change document subscribers' })
    await user.click(bell)
    await user.type(screen.getByRole('textbox', { name: 'Change subscribers…' }), 'Teammate')
    expect(screen.queryByRole('checkbox', { name: 'Viewer' })).not.toBeInTheDocument()
    await user.keyboard('{Escape}')
    await user.click(bell)
    expect(screen.getByRole('textbox', { name: 'Change subscribers…' })).toHaveValue('')
    expect(screen.getByRole('checkbox', { name: 'Viewer' })).toBeChecked()
  })

  it('lists the "…" menu in the reference app order and keeps Share… for owners', async () => {
    const user = userEvent.setup()
    renderPage()
    await user.click(screen.getByRole('button', { name: 'Document options' }))
    expect(menuRows()).toEqual(['Move to', 'Pin to team', 'Duplicate', 'Rename…', 'New template from document', 'Favorite', 'Copy', 'Download', 'Remind me', 'Show author names', 'Show document history', 'Share…', 'Delete'])
  })

  it('loads project choices on demand and searches beyond the open document\'s project', async () => {
    const user = userEvent.setup()
    const document = { ...flowDocument, projectIds: [project.id] }
    const core = makeBootstrap({ projects: [project], documents: [document] })
    const client = new SyncClient({
      schema: 2, workspaceId: core.workspace.id, viewerId: core.viewer.id, core,
      authzEpoch: 'epoch', head: '1', capabilities: ['resource-windows'], collections: {},
    }, core.workspace.urlKey)
    client.surface = 'document-detail'
    const other = { ...project, id: 'other-project', name: 'Future planning' }
    api.listProjectRecords.mockRejectedValueOnce(new ApiError('Unavailable', 503))
      .mockResolvedValueOnce({ items: [project], nextCursor: 'next' })
      .mockResolvedValueOnce({ items: [other] })
      .mockResolvedValueOnce({ items: [other] })
    renderPage({ document, data: client.adapt() })
    const menu = screen.getByRole('button', { name: 'Document options' })
    await user.click(menu)
    expect(api.listProjectRecords).not.toHaveBeenCalled()
    await user.click(screen.getByRole('menuitem', { name: 'Move to' }))
    await user.click(await screen.findByRole('menuitem', { name: 'Retry' }))
    await user.click(await screen.findByRole('menuitem', { name: 'Load more' }))
    expect(await screen.findByRole('menuitem', { name: other.name })).toBeVisible()
    fireEvent.change(screen.getByPlaceholderText('Move to…'), { target: { value: 'Future' } })
    await waitFor(() => expect(api.listProjectRecords).toHaveBeenLastCalledWith({ q: 'Future', archived: 'false', limit: 50, cursor: undefined }, expect.any(AbortSignal), core.workspace.urlKey))
    await user.click(await screen.findByRole('menuitem', { name: other.name }))
    expect(api.updateDocument).toHaveBeenCalledWith(document.id, { projectIds: [other.id], teamIds: [], issueId: '' }, 'workspace')
    client.dispose()
  })

  it.each([503, 404])('keeps a viewer read-only during resync and after a %i', async status => {
    let fail!: (error: Error) => void
    shareApi.getDocumentAccess.mockResolvedValueOnce({ documentId: flowDocument.id, level: 'restricted', viewerRole: 'viewer', canManage: false })
      .mockReturnValueOnce(new Promise((_, reject) => { fail = reject }))
    renderPage({ document: { ...flowDocument, creator: teammate }, dataOverrides: { viewerRole: 'admin' } })
    const title = screen.getByRole('textbox', { name: 'Document title' })
    await waitFor(() => expect(title).toHaveAttribute('readonly'))
    act(() => { window.dispatchEvent(new CustomEvent(DOCUMENT_ACCESS_CHANGED_EVENT, { detail: { resync: true } })) })
    expect(title).toHaveAttribute('readonly')
    await act(async () => { fail(new ApiError('Unavailable', status)) })
    expect(title).toHaveAttribute('readonly')
    await userEvent.setup().click(screen.getByRole('button', { name: 'Document options' }))
    expect(menuRows()).not.toContain('Share…')
    expect(menuRows()).not.toContain('Delete')
  })

  it.each([503, 404])('respects narrower replacement grants when access returns %i', async status => {
    const grant = { id: 'p', documentId: flowDocument.id, subjectType: 'user', subjectId: viewer.id, role: 'viewer', createdAt: '', updatedAt: '' } as const
    const document = { ...flowDocument, creator: teammate, permissions: [{ ...grant, role: 'owner' as const }] }
    shareApi.getDocumentAccess.mockResolvedValueOnce({ documentId: document.id, level: 'restricted', viewerRole: 'owner', canManage: true })
      .mockRejectedValueOnce(new ApiError('Unavailable', status))
    const { props, rerender } = renderPage({ document, dataOverrides: { viewerRole: 'member' } })
    await act(async () => {})
    const title = screen.getByRole('textbox', { name: 'Document title' })
    expect(title).not.toHaveAttribute('readonly')
    await act(async () => { window.dispatchEvent(new CustomEvent(DOCUMENT_ACCESS_CHANGED_EVENT, { detail: { resync: true } })) })
    rerender(<I18nProvider><DocumentPage {...props} document={{ ...document, permissions: [grant] }}/></I18nProvider>)
    expect(title).toHaveAttribute('readonly')
    await userEvent.setup().click(screen.getByRole('button', { name: 'Document options' }))
    expect(menuRows()).not.toContain('Share…')
    expect(menuRows()).not.toContain('Delete')
  })

  it('hides Share… and Delete from viewers who cannot manage the document', async () => {
    const user = userEvent.setup()
    const foreign = { ...flowDocument, creator: teammate, permissions: [{ id: 'p', documentId: 'document-1', subjectType: 'user', subjectId: teammate.id, role: 'owner' }] } as FlowDocument
    renderPage({ document: foreign })
    await user.click(screen.getByRole('button', { name: 'Document options' }))
    expect(menuRows()).not.toContain('Share…')
    expect(menuRows()).not.toContain('Delete')
  })

  it('keeps phone document history closed while confirming Chinese composition', async () => {
    layout.phone = true
    localStorage.setItem('flow:locale', 'zh-CN')
    const user = userEvent.setup()
    renderPage()
    const trigger = screen.getByRole('button', { name: '文档选项' })
    act(() => trigger.focus())
    await user.keyboard('{Enter}')
    const input = screen.getByRole('textbox', { name: '命令菜单' })
    fireEvent.change(input, { target: { value: '历史' } })
    expect(menuRows()).toEqual(['Show document history'])
    fireEvent.keyDown(input, { key: 'Enter', keyCode: 229, isComposing: true })
    expect(screen.queryByRole('dialog', { name: 'History dialog' })).toBeNull()
    fireEvent.keyDown(input, { key: 'ArrowUp', isComposing: true })
    expect(input).toHaveFocus()
    await user.keyboard('{Enter}')
    expect(await screen.findByRole('dialog', { name: 'History dialog' })).toBeVisible()
  })

  it('opens Move to with ordinary phone Enter in the document filter', async () => {
    layout.phone = true
    const user = userEvent.setup()
    renderPage()
    await user.click(screen.getByRole('button', { name: 'Document options' }))
    const input = screen.getByRole('textbox', { name: 'Command menu' })
    await user.type(input, 'Mov')
    fireEvent.keyDown(input, { key: 'Enter', keyCode: 229 })
    expect(await screen.findByPlaceholderText('Move to…')).toBeVisible()
  })

  it('moves focus with ordinary phone ArrowDown in the Move to filter', async () => {
    layout.phone = true
    const user = userEvent.setup()
    renderPage({ dataOverrides: { teamMembers: [{ teamId: 'team-1', userId: viewer.id, role: 'member', joinedAt: flowDocument.createdAt }] } })
    await user.click(screen.getByRole('button', { name: 'Document options' }))
    await user.click(screen.getByRole('menuitem', { name: 'Move to' }))
    const input = await screen.findByPlaceholderText('Move to…')
    await user.type(input, 'Test team')
    const team = screen.getByRole('menuitem', { name: 'Test team' })
    fireEvent.keyDown(input, { key: 'ArrowDown', keyCode: 229 })
    expect(team).toHaveFocus()
  })

  it('focuses the phone document command filter on keyboard open', async () => {
    layout.phone = true
    const user = userEvent.setup()
    renderPage()
    const trigger = screen.getByRole('button', { name: 'Document options' })
    act(() => trigger.focus())
    await user.keyboard('{Enter}')
    expect(screen.getByRole('textbox', { name: 'Command menu' })).toHaveFocus()
    await user.keyboard('history')
    expect(menuRows()).toEqual(['Show document history'])
  })

  it('filters phone commands and resets the filter when the menu closes', async () => {
    layout.phone = true
    const user = userEvent.setup()
    renderPage()
    const trigger = screen.getByRole('button', { name: 'Document options' })
    await user.click(trigger)
    expect(menuRows()).toEqual(['Move to', 'Pin to team', 'Duplicate', 'Rename…', 'New template from document', 'Favorite', 'Copy', 'Download', 'Remind me', 'Show document history', 'Delete', 'Share…'])
    const search = screen.getByRole('textbox', { name: 'Command menu' })
    await user.type(search, 'history')
    expect(menuRows()).toEqual(['Show document history'])
    await user.clear(search)
    await user.type(search, 'not a command')
    expect(screen.getByText('No results')).toBeVisible()
    expect(screen.queryByRole('menuitem')).not.toBeInTheDocument()
    await user.keyboard('{Escape}')
    await user.click(trigger)
    expect(screen.getByRole('textbox', { name: 'Command menu' })).toHaveValue('')
    expect(menuRows()).toHaveLength(12)
  })

  it.each([false, true])('opens the staged-changes dialog from Share… when the server has no share state and saves staged roles (phone: %s)', async phone => {
    layout.phone = phone
    const user = userEvent.setup()
    api.listDocumentPermissions.mockResolvedValue([{ id: 'owner-grant', documentId: flowDocument.id, subjectType: 'user', subjectId: viewer.id, role: 'owner' }])
    api.replaceDocumentPermissions.mockResolvedValue([{ id: 'owner-grant', documentId: flowDocument.id, subjectType: 'user', subjectId: viewer.id, role: 'owner' }, { id: 'editor-grant', documentId: flowDocument.id, subjectType: 'user', subjectId: teammate.id, role: 'editor' }])
    shareApi.getDocumentAccess.mockRejectedValue(new ApiError('not found', 404))
    directory.loadResourceMembers.mockResolvedValue([{ user: viewer, role: 'owner', status: 'active' }, { user: teammate, role: 'member', status: 'active' }])
    const { data } = renderPage({ dataOverrides: { members: [] } })
    await waitFor(() => expect(screen.queryByRole('button', { name: 'Share' })).not.toBeInTheDocument())
    await user.click(screen.getByRole('button', { name: 'Document options' }))
    await user.click(screen.getByRole('menuitem', { name: 'Share…' }))
    expect(await screen.findByRole('heading', { name: 'People with access' })).toBeVisible()
    expect(directory.loadResourceMembers).toHaveBeenCalledWith(data, expect.any(AbortSignal))
    await user.click(screen.getByRole('combobox', { name: 'Access for Teammate' }))
    await user.click(screen.getByRole('option', { name: 'Can edit' }))
    expect(api.replaceDocumentPermissions).not.toHaveBeenCalled()
    await user.click(screen.getByRole('button', { name: 'Save' }))
    await waitFor(() => expect(api.replaceDocumentPermissions).toHaveBeenCalledWith(flowDocument.id, [{ subjectType: 'user', subjectId: viewer.id, role: 'owner' }, { subjectType: 'user', subjectId: teammate.id, role: 'editor' }]))
  })

  it('keeps the workspace directory live in the open Share dialog', async () => {
    const user = userEvent.setup()
    shareApi.getDocumentAccess.mockRejectedValue(new ApiError('not found', 404))
    const members = [viewer, teammate].map(user => ({ user, role: 'member' as const, status: 'active' as const, joinedAt: '' }))
    directory.loadResourceMembers.mockResolvedValue(members)
    const { data, props, rerender } = renderPage({ dataOverrides: { members } })
    await waitFor(() => expect(screen.queryByRole('button', { name: 'Share' })).not.toBeInTheDocument())
    await user.click(screen.getByRole('button', { name: 'Document options' }))
    await user.click(screen.getByRole('menuitem', { name: 'Share…' }))
    expect(await screen.findByRole('combobox', { name: 'Access for Teammate' })).toBeVisible()
    rerender(<I18nProvider><DocumentPage {...props} data={{ ...data, members: [members[0]], users: [viewer] }}/></I18nProvider>)
    expect(screen.queryByRole('combobox', { name: 'Access for Teammate' })).toBeNull()
  })

  it('retries a temporary directory failure from Share', async () => {
    const user = userEvent.setup()
    shareApi.getDocumentAccess.mockRejectedValue(new ApiError('not found', 404))
    directory.loadResourceMembers.mockRejectedValueOnce(new Error('Unavailable')).mockResolvedValueOnce([])
    renderPage()
    await waitFor(() => expect(screen.queryByRole('button', { name: 'Share' })).not.toBeInTheDocument())
    await user.click(screen.getByRole('button', { name: 'Document options' }))
    await user.click(screen.getByRole('menuitem', { name: 'Share…' }))
    await waitFor(() => expect(toasts.error).toHaveBeenCalled())
    expect(toasts.error).toHaveBeenCalledWith('Unavailable', { action: { label: 'Retry', onClick: expect.any(Function) } })
    await act(async () => { await toasts.error.mock.calls[0][1].action.onClick() })
    expect(await screen.findByRole('heading', { name: 'People with access' })).toBeVisible()
  })

  it('keeps the compatibility Share dialog closed if the directory read is refused', async () => {
    const user = userEvent.setup()
    shareApi.getDocumentAccess.mockRejectedValue(new ApiError('not found', 404))
    directory.loadResourceMembers.mockRejectedValue(new ApiError('access revoked', 403))
    renderPage()
    await waitFor(() => expect(screen.queryByRole('button', { name: 'Share' })).not.toBeInTheDocument())
    await user.click(screen.getByRole('button', { name: 'Document options' }))
    await user.click(screen.getByRole('menuitem', { name: 'Share…' }))
    await waitFor(() => expect(toasts.error).toHaveBeenCalledWith('access revoked'))
    expect(screen.queryByRole('heading', { name: 'People with access' })).not.toBeInTheDocument()
    expect(api.replaceDocumentPermissions).not.toHaveBeenCalled()
  })

  it.each([false, true])('opens the Share popover from Share… when the server has share state (phone: %s)', async phone => {
    layout.phone = phone
    const user = userEvent.setup()
    shareApi.getDocumentAccess.mockResolvedValue({ documentId: flowDocument.id, level: 'team', role: 'editor', viewerRole: 'owner', canManage: true, teamIds: [], path: '/x', permissions: [] })
    renderPage()
    await user.click(screen.getByRole('button', { name: 'Document options' }))
    await user.click(screen.getByRole('menuitem', { name: 'Share…' }))
    expect(await screen.findByRole('dialog', { name: 'Share' })).toBeVisible()
    expect(screen.queryByRole('heading', { name: 'People with access' })).not.toBeInTheDocument()
  })

  it('downloads Markdown and prints the PDF from the Download submenu', async () => {
    const user = userEvent.setup()
    const create = vi.fn(() => 'blob:markdown')
    Object.assign(URL, { createObjectURL: create, revokeObjectURL: vi.fn() })
    const anchors: HTMLAnchorElement[] = []
    const click = vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(function (this: HTMLAnchorElement) { anchors.push(this) })
    const print = vi.fn()
    window.print = print
    renderPage({ document: { ...flowDocument, content: 'Hello' } as FlowDocument })

    await user.click(screen.getByRole('button', { name: 'Document options' }))
    await user.click(screen.getByRole('menuitem', { name: 'Download' }))
    await user.click(await screen.findByRole('menuitem', { name: 'Markdown' }))
    expect(create).toHaveBeenCalledWith(expect.any(Blob))
    expect(anchors[0]?.download).toBe('Document one.md')
    expect(click).toHaveBeenCalled()

    await user.click(screen.getByRole('button', { name: 'Document options' }))
    await user.click(screen.getByRole('menuitem', { name: 'Download' }))
    await user.click(await screen.findByRole('menuitem', { name: 'PDF' }))
    expect(print).toHaveBeenCalledTimes(1)
    click.mockRestore()
  })

  it('puts the Template button in the title row, not beside the icon, and the Share button in the header', () => {
    renderPage()
    expect(document.querySelector('.document-title-editor')).toContainElement(screen.getByTestId('template-button'))
    expect(document.querySelector('.document-icon-row')).not.toContainElement(screen.getByTestId('template-button'))
    expect(document.querySelector('.document-header-actions')).toContainElement(screen.getByRole('button', { name: 'Share' }))
  })
})

describe('DocumentPage shortcuts and UI requests', () => {
  beforeEach(() => {
    vi.spyOn(navigator, 'platform', 'get').mockReturnValue('MacIntel')
    localStorage.clear()
    Object.values(api).forEach(mock => mock.mockReset())
    api.addFavorite.mockResolvedValue(undefined)
    api.refreshResourcePreferences.mockResolvedValue(undefined)
    api.listDocumentPermissions.mockResolvedValue([])
    api.updateDocument.mockResolvedValue({})
    Object.defineProperty(navigator, 'clipboard', { configurable: true, value: { writeText } })
    writeText.mockClear()
  })

  it('runs page shortcuts: ⌥F favorites, ⇧A toggles author names, ⌘⇧, copies the URL', async () => {
    // A fresh document id: the favorites module remembers confirmed intents per resource across tests.
    renderPage({ document: { ...flowDocument, id: 'document-shortcuts', slugId: 'document-shortcuts' } as FlowDocument })
    fireEvent.keyDown(document.body, { code: 'KeyF', key: 'ƒ', altKey: true })
    await waitFor(() => expect(api.addFavorite).toHaveBeenCalledWith('document', 'document-shortcuts', undefined, 'workspace'))
    fireEvent.keyDown(document.body, { code: 'KeyA', key: 'A', shiftKey: true })
    expect(localStorage.getItem('flow:document:document-shortcuts:authors')).toBe('true')
    fireEvent.keyDown(document.body, { code: 'Comma', key: ',', metaKey: true, shiftKey: true })
    await waitFor(() => expect(writeText).toHaveBeenCalledWith(`${location.origin}/workspace/document/document-shortcuts`))
  })

  it('⇧P opens the menu at Move to', async () => {
    renderPage()
    fireEvent.keyDown(document.body, { code: 'KeyP', key: 'P', shiftKey: true })
    expect(await screen.findByPlaceholderText(/Move to|移动到/)).toBeInTheDocument()
  })

  it('⇧H opens the menu at Remind me', async () => {
    renderPage()
    fireEvent.keyDown(document.body, { code: 'KeyH', key: 'H', shiftKey: true })
    expect(await screen.findByRole('menuitem', { name: /An hour from now|1 hour|一小时/ }, { timeout: 2000 })).toBeInTheDocument()
  })

  it('⌘⇧S opens the subscribers popover and Ctrl⌘O the owner picker', async () => {
    renderPage()
    fireEvent.keyDown(document.body, { code: 'KeyS', key: 'S', metaKey: true, shiftKey: true })
    expect(await screen.findByRole('group', { name: 'Document subscribers' })).toBeVisible()
    fireEvent.keyDown(document.body, { code: 'Escape', key: 'Escape' })
    await waitFor(() => expect(screen.queryByRole('group', { name: 'Document subscribers' })).not.toBeInTheDocument())
    fireEvent.keyDown(document.body, { code: 'KeyO', key: 'o', metaKey: true, ctrlKey: true })
    await waitFor(() => expect(screen.getByRole('button', { name: 'Change owner' })).toHaveAttribute('data-open', 'true'))
  })

  it('answers document UI requests from other surfaces', async () => {
    renderPage()
    expect(requestDocumentUiAction('subscribers', flowDocument.id)).toBe(true)
    expect(await screen.findByRole('group', { name: 'Document subscribers' })).toBeVisible()
    expect(requestDocumentUiAction('history', flowDocument.id)).toBe(true)
    expect(await screen.findByRole('dialog', { name: 'History dialog' })).toBeVisible()
    expect(requestDocumentUiAction('history', 'another-document')).toBe(false)
  })

  it('answers the owner request by opening the metadata popover with the owner picker', async () => {
    renderPage()
    expect(requestDocumentUiAction('owner', flowDocument.id)).toBe(true)
    await waitFor(() => expect(screen.getByRole('button', { name: 'Change owner' })).toHaveAttribute('data-open', 'true'))
  })
})

describe('DocumentPage author names', () => {
  beforeEach(() => { localStorage.clear(); Object.values(api).forEach(mock => mock.mockReset()) })
  const doc = (...texts: string[]) => ({ type: 'doc', content: texts.map(text => ({ type: 'paragraph', content: [{ type: 'text', text }] })) })
  const revision = (id: string, author: typeof viewer, minute: number, texts: string[]): DocumentRevision => ({ id, documentId: 'document-2', title: 'T', content: texts.join('\n\n'), author, createdAt: `2026-09-01T00:0${minute}:00.000Z`, contentData: doc(...texts) })

  it('labels the start of each author run beside the matching blocks', async () => {
    const user = userEvent.setup()
    const authored = { ...flowDocument, id: 'document-2', slugId: 'document-two', content: 'First\n\nSecond', contentData: doc('First', 'Second'), revisions: [revision('r2', teammate, 2, ['First', 'Second']), revision('r1', viewer, 1, ['First'])] } as FlowDocument
    renderPage({ document: authored })
    expect(document.querySelector('.document-author-name')).not.toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: 'Document options' }))
    await user.click(screen.getByRole('menuitem', { name: /Show author names|显示作者姓名/ }))
    await waitFor(() => expect([...document.querySelectorAll('.document-author-name')].map(label => label.textContent)).toEqual(['Viewer', 'Teammate']), { timeout: 3000 })
  })

  it('labels a Markdown-only document with its creator and never an empty one', async () => {
    const user = userEvent.setup()
    const written = { ...flowDocument, id: 'document-3', slugId: 'document-three', content: 'Written content' } as FlowDocument
    const { unmount } = renderPage({ document: written })
    await user.click(screen.getByRole('button', { name: 'Document options' }))
    await user.click(screen.getByRole('menuitem', { name: /Show author names|显示作者姓名/ }))
    expect(await screen.findByText('Viewer', { selector: '.document-author-name' }, { timeout: 3000 })).toBeVisible()
    unmount()

    renderPage({ document: { ...written, id: 'document-4', content: '' } as FlowDocument })
    await user.click(screen.getByRole('button', { name: 'Document options' }))
    await user.click(screen.getByRole('menuitem', { name: /Show author names|显示作者姓名/ }))
    await new Promise(resolve => setTimeout(resolve, 800))
    expect(document.querySelector('.document-author-name')).not.toBeInTheDocument()
  })
})

describe('DocumentPage title', () => {
  beforeEach(() => { localStorage.clear(); Object.values(api).forEach(mock => mock.mockReset()); api.updateDocument.mockResolvedValue({}) })

  it('shows the grey "New document" placeholder and the Untitled fallback for an empty title', () => {
    renderPage({ document: { ...flowDocument, title: '' } as FlowDocument })
    const input = screen.getByRole('textbox', { name: 'Document title' })
    expect(input).toHaveValue('')
    expect(input).toHaveAttribute('placeholder', 'New document')
    expect(within(screen.getByRole('navigation', { name: /breadcrumb|面包屑/i })).getByText('Untitled')).toBeVisible()
  })

  it('saves typed titles and does not force an emptied title back', async () => {
    const user = userEvent.setup()
    const { props } = renderPage({ document: { ...flowDocument, title: '' } as FlowDocument })
    const input = screen.getByRole('textbox', { name: 'Document title' })
    await user.type(input, 'Plan')
    await waitFor(() => expect(api.updateDocument).toHaveBeenCalledWith(flowDocument.id, { title: 'Plan' }, 'workspace'), { timeout: 2000 })
    api.updateDocument.mockClear()
    await user.clear(input)
    await user.tab()
    await waitFor(() => expect(api.updateDocument).toHaveBeenCalledWith(flowDocument.id, { title: '' }, 'workspace'))
    expect(input).toHaveValue('')
    expect(props.onReload).toHaveBeenCalled()
  })
})

describe('DocumentPage deleted state', () => {
  const entry: TrashEntry = { id: 'trash-1', resourceType: 'document', resourceId: 'document-1', title: 'Document one', deletedBy: viewer, deletedAt: '2026-10-01T00:00:00.000Z', expiresAt: '2026-10-31T00:00:00.000Z' }
  beforeEach(() => {
    localStorage.clear()
    Object.values(api).forEach(mock => mock.mockReset())
    api.restoreTrashEntry.mockResolvedValue({})
    toasts.success.mockReset()
    Object.defineProperty(navigator, 'clipboard', { configurable: true, value: { writeText } })
  })

  it('renders read-only with a Deleted badge, no star, bell, share, agent or template button', async () => {
    renderPage({ deletedEntry: entry })
    expect(screen.getByText(/Deleted|已删除/)).toBeVisible()
    expect(screen.queryByRole('switch')).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Change document subscribers' })).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: /chat/i })).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Share' })).not.toBeInTheDocument()
    expect(screen.queryByTestId('template-button')).not.toBeInTheDocument()
    expect(screen.getByRole('textbox', { name: 'Document title' })).toHaveAttribute('readonly')
    expect(await screen.findByLabelText('Read-only content')).toHaveAttribute('data-readonly', 'true')
    expect(screen.queryByLabelText('Document content')).not.toBeInTheDocument()
  })

  it('offers only Copy and Restore document, and restores through the trash entry', async () => {
    const user = userEvent.setup()
    const { props } = renderPage({ deletedEntry: entry })
    await user.click(screen.getByRole('button', { name: 'Document options' }))
    expect(menuRows()).toEqual(['Copy', 'Restore document'])
    await user.click(screen.getByRole('menuitem', { name: 'Restore document' }))
    await waitFor(() => expect(api.restoreTrashEntry).toHaveBeenCalledWith('trash-1'))
    expect(props.onReload).toHaveBeenCalled()
    expect(toasts.success).toHaveBeenCalledWith('Document restored', { id: 'document-write' })
  })

  it('ignores page shortcuts while deleted', () => {
    renderPage({ deletedEntry: entry })
    fireEvent.keyDown(document.body, { code: 'KeyA', key: 'A', shiftKey: true })
    expect(localStorage.getItem('flow:document:document-1:authors')).toBeNull()
    expect(requestDocumentUiAction('history', flowDocument.id)).toBe(false)
  })
})

describe('DocumentPage mobile header and print', () => {
  it('keeps one editable title with the metadata line under it', () => {
    const { container } = renderPage()
    expect(screen.getAllByRole('textbox', { name: 'Document title' })).toHaveLength(1)
    expect(container.querySelector('.document-title-editor > input')).toHaveValue('Document one')
    expect(container.querySelector('.document-meta-line')).toBeInTheDocument()
  })

  it('has a sidebar trigger for the mobile header', async () => {
    const user = userEvent.setup()
    const onOpenSidebar = vi.fn()
    renderPage({ onOpenSidebar })
    const trigger = screen.getByRole('button', { name: 'Open sidebar' })
    expect(trigger).toHaveAttribute('data-sidebar-trigger')
    await user.click(trigger)
    expect(onOpenSidebar).toHaveBeenCalled()
  })

  it('collapses the breadcrumb to the title at 800px and below', () => {
    const mobile = documentPageCss.slice(documentPageCss.indexOf('@media (max-width: 800px)'))
    expect(mobile).toMatch(/\.document-mobile-menu\s*\{\s*display:\s*grid/)
    expect(mobile).toMatch(/\.document-breadcrumb-parent[\s\S]*display:\s*none/)
    expect(documentPageCss).toMatch(/\.document-mobile-menu\s*\{\s*display:\s*none/)
  })

  it('ships a print stylesheet that prints only the document', () => {
    expect(documentPrintCss).toContain('@media print')
    expect(documentPrintCss).toMatch(/\.document-page \.document-header[\s\S]*display:\s*none\s*!important/)
    expect(documentPrintCss).toMatch(/\.document-comments[\s\S]*display:\s*none\s*!important/)
    expect(documentPrintCss).toMatch(/\.document-agent-rail[\s\S]*display:\s*none\s*!important/)
    expect(documentPrintCss).toMatch(/\.app:has\(\.document-page\)\s*>\s*:not\(\.document-page\)\s*\{\s*display:\s*none/)
    expect(documentPrintCss).not.toMatch(/#[0-9a-f]{3,8}\b/i)
  })

  it('uses the 805px column, 24px title and the transparent 24px empty-document icon', () => {
    expect(documentPageCss).toContain('--document-column: 805px')
    expect(documentPageCss).toMatch(/\.document-title\s*\{[^}]*font:\s*600 24px\/38\.4px/)
    expect(documentPageCss).toMatch(/\.document-icon\.is-empty\s*\{[^}]*width:\s*24px;[^}]*height:\s*24px/)
    expect(documentPageCss).toMatch(/padding:\s*10px\s+14px\s+384px/)
    expect(documentPageCss).not.toMatch(/rgba?\(/)
    expect(documentPageCss).not.toMatch(/:root\[data-theme/)
  })
})

describe('DocumentPage header, measured against the reference', () => {
  beforeEach(() => {
    localStorage.clear()
    Object.values(api).forEach(mock => mock.mockReset())
    api.refreshResourcePreferences.mockResolvedValue(undefined)
    api.listDocumentPermissions.mockResolvedValue([])
    api.updateDocument.mockResolvedValue({})
  })

  it('draws a project parent as the page glyph in the project colour, then a plain (non-link) title crumb', () => {
    const inProject = { ...flowDocument, teamIds: [], projectIds: [project.id] } as FlowDocument
    renderPage({ document: inProject })
    const nav = screen.getByRole('navigation', { name: /breadcrumb|面包屑/i })
    const crumb = within(nav).getByRole('link', { name: project.name })
    const glyph = crumb.querySelector('svg')
    expect(glyph).toHaveAttribute('data-icon', 'Page')
    expect(glyph).toHaveAttribute('data-color', project.color)
    expect(within(nav).getAllByRole('link')).toHaveLength(1)
    const title = nav.querySelector('.document-breadcrumb-current')!
    expect(title).toHaveTextContent('Document one')
    expect(title.querySelector('svg')).toHaveAttribute('data-icon', 'Page')
    // An untouched document icon colour takes the header's dim glyph token; a chosen colour is kept.
    expect(title.querySelector('svg')).toHaveAttribute('data-color', 'var(--issue-header-icon)')
    expect(nav.querySelectorAll('.document-breadcrumb-separator')).toHaveLength(1)
    const ancestors = nav.querySelector('.document-breadcrumb-ancestors')!
    expect(ancestors).toContainElement(crumb)
    expect(ancestors).toContainElement(nav.querySelector('.document-breadcrumb-separator') as HTMLElement)
    expect(ancestors).not.toContainElement(title as HTMLElement)
  })

  it('draws a team parent as Team (page glyph in the team colour) › Documents › title', () => {
    renderPage()
    const nav = screen.getByRole('navigation', { name: /breadcrumb|面包屑/i })
    expect(within(nav).getByRole('link', { name: 'Test team' }).querySelector('svg')).toHaveAttribute('data-icon', 'Page')
    expect(within(nav).getByRole('link', { name: 'Documents' }).querySelector('svg')).toBeNull()
    expect(nav.querySelectorAll('.document-breadcrumb-separator')).toHaveLength(2)
    // Each crumb carries its own chevron, so a phone shows both crumbs shrunk with their chevrons instead of a bare one.
    const ancestors = [...nav.querySelectorAll('.document-breadcrumb-ancestor')]
    expect(ancestors).toHaveLength(2)
    for (const ancestor of ancestors) expect(ancestor.querySelectorAll('.document-breadcrumb-separator')).toHaveLength(1)
    expect(ancestors[1]).toContainElement(within(nav).getByRole('link', { name: 'Documents' }))
  })

  it('shows the favorite tooltip with ⌥ F and the filled star once favorited', async () => {
    const user = userEvent.setup()
    const { unmount } = renderPage()
    const star = screen.getByRole('switch', { name: 'Add to favorites' })
    expect(star.querySelector('.document-favorite-filled')).toBeNull()
    await user.hover(star)
    const tooltip = await screen.findByRole('tooltip', undefined, { timeout: 2000 })
    expect(tooltip).toHaveTextContent('Favorite document')
    expect(tooltip.textContent).toMatch(/⌥\s*F/)
    unmount()

    renderPage({ document: { ...flowDocument, favorite: true } as FlowDocument })
    const filled = screen.getByRole('switch', { name: 'Remove from favorites' })
    expect(filled).toHaveAttribute('aria-checked', 'true')
    expect(filled.querySelector('.document-favorite-filled')).not.toBeNull()
    await user.hover(filled)
    expect(await screen.findByRole('tooltip', undefined, { timeout: 2000 })).toHaveTextContent('Unfavorite document')
  })

  it('labels the bell "Change document subscribers" (⌘ ⇧ S) and cross-fades plain bell and bell-with-check', async () => {
    const user = userEvent.setup()
    const { unmount } = renderPage()
    const bell = screen.getByRole('button', { name: 'Change document subscribers' })
    const layers = () => [...bell.querySelectorAll('.document-bell__layer')].map(layer => layer.getAttribute('data-visible'))
    expect(layers()).toEqual(['false', 'true'])
    expect(bell).not.toHaveClass('is-active')
    await user.hover(bell)
    const tooltip = await screen.findByRole('tooltip', undefined, { timeout: 2000 })
    expect(tooltip).toHaveTextContent('Change document subscribers')
    expect(tooltip.textContent).toMatch(/⌘\s*⇧\s*S/)
    unmount()

    renderPage({ document: { ...flowDocument, subscriberIds: [] } as FlowDocument })
    expect([...screen.getByRole('button', { name: 'Change document subscribers' }).querySelectorAll('.document-bell__layer')].map(layer => layer.getAttribute('data-visible'))).toEqual(['true', 'false'])
  })

  it('hides the default empty-document icon until the title area is hovered, keeping its slot', () => {
    expect(documentPageCss).toMatch(/\.document-icon\.is-empty\s*\{\s*opacity:\s*0;/)
    expect(documentPageCss).toMatch(/\.document-canvas:has\([^)]*\.document-title-editor:hover[^)]*\)\s*\.document-icon\.is-empty[^{]*\{\s*opacity:\s*1;/)
  })

  it('keeps the metadata line geometry in CSS: 24px pill, 6px/8px padding, 14px avatars, 12px text', () => {
    expect(documentMetaLineCss).toMatch(/\.document-meta-trigger\s*\{[^}]*height:\s*24px;[^}]*margin:\s*0 -8px 0 -6px;[^}]*padding:\s*0 8px 0 6px;[^}]*border-radius:\s*9999px;[^}]*font:\s*500 12px/)
    expect(documentMetaLineCss).toMatch(/\.document-meta-line__avatar\[data-user-avatar\]\s*\{[^}]*width:\s*14px;[^}]*height:\s*14px/)
    expect(documentMetaLineCss).toMatch(/\.document-meta-line\s*\{[^}]*margin:\s*4px 0 24px/)
  })

  it('keeps the measured header geometry in CSS: 8px inset, 6px gaps, 28px circles with 14px glyphs, 10px crumb inset', () => {
    expect(documentPageCss).toMatch(/\.document-header\s*\{[^}]*padding:\s*0 8px;[^}]*gap:\s*6px/)
    expect(documentPageCss).toMatch(/\.document-breadcrumbs\s*\{[^}]*height:\s*34px;[^}]*padding-left:\s*10px/)
    expect(documentPageCss).toMatch(/\.document-breadcrumb-link\s*\{[^}]*height:\s*24px;[^}]*margin:\s*0 -5px 0 -4px;[^}]*padding:\s*0 5px 0 4px;[^}]*border-radius:\s*8px/)
    expect(documentPageCss).toMatch(/\.document-breadcrumb-separator\s*\{[^}]*margin:\s*-2px 8px 0/)
    expect(documentPageCss).toMatch(/\.document-icon-button\s*\{[^}]*width:\s*28px;[^}]*height:\s*28px;[^}]*padding:\s*0 2px/)
    expect(documentPageCss).toMatch(/\.document-icon-button svg\s*\{\s*width:\s*14px;\s*height:\s*14px/)
    expect(documentPageCss).toMatch(/\.document-title-actions\s*\{[^}]*gap:\s*6px/)
    expect(documentPageCss).toMatch(/\.document-header-actions\s*\{[^}]*gap:\s*4px/)
  })
})
