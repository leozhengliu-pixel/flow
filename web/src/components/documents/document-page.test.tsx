import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { useState } from 'react'
import { beforeEach, describe, expect, it, vi } from 'vitest'

import { useRouteDocument } from '@/hooks/use-route-document'
import { I18nProvider } from '@/i18n/i18n'
import { makeBootstrap, project, teammate, viewer } from '@/test/fixtures'
import type { BootstrapData, DocumentRevision, FlowDocument, TrashEntry } from '@/types/flow'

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
  restoreTrashEntry: vi.fn(),
}))
const toasts = vi.hoisted(() => ({ success: vi.fn(), error: vi.fn() }))
const layout = vi.hoisted(() => ({ phone: false }))
vi.mock('@/hooks/use-phone-layout', () => ({ usePhoneLayout: () => layout.phone }))
vi.mock('@/lib/toast', () => ({ toast: toasts }))
vi.mock('@/lib/resource-preferences', () => ({ refreshResourcePreferences: api.refreshResourcePreferences }))

vi.mock('@/components/documents/collaborative-editor', () => ({
  CollaborativeEditor: ({ value }: { value: string }) => <div aria-label="Document content" className="flow-prosemirror">{value.split('\n\n').filter(Boolean).map(text => <p key={text}>{text}</p>)}</div>,
}))
vi.mock('@/components/issue/issue-description-editor', () => ({
  IssueDescriptionEditor: (props: { readOnly?: boolean; value: string }) => <div aria-label="Read-only content" data-readonly={String(Boolean(props.readOnly))}>{props.value}</div>,
}))
vi.mock('@/components/views/view-icon-picker', () => ({ ViewGlyph: ({ icon, color }: { icon?: string; color?: string }) => <svg aria-hidden="true" data-color={color} data-icon={icon}/>, ViewIconPicker: () => <button aria-label="Document icon"/> }))
vi.mock('./document-history-dialog', () => ({ DocumentHistoryDialog: ({ open }: { open: boolean }) => open ? <div aria-label="History dialog" role="dialog"/> : null }))
vi.mock('./document-template-chip', async importOriginal => ({ ...(await importOriginal<typeof import('./document-template-chip')>()), DocumentTemplateChip: () => <span data-testid="template-chip"/> }))
vi.mock('./document-owner-picker', async importOriginal => ({
  ...(await importOriginal<typeof import('./document-owner-picker')>()),
  DocumentOwnerPicker: ({ trigger, open }: { trigger: React.ReactNode; open?: boolean }) => <button aria-label="Change owner" data-open={String(Boolean(open))}>{trigger}</button>,
}))
vi.mock('@/lib/api', async importOriginal => ({
  ...(await importOriginal<typeof import('@/lib/api')>()),
  ...api,
}))

import { requestDocumentUiAction } from './document-actions'
import { DocumentPage, type DocumentPageProps } from './document-page'
import { documentEditedDate } from './document-edited-date'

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
class ResizeObserverStub { observe() {} unobserve() {} disconnect() {} }
vi.stubGlobal('ResizeObserver', (globalThis as { ResizeObserver?: unknown }).ResizeObserver ?? ResizeObserverStub)
const writeText = vi.fn().mockResolvedValue(undefined)
const menuRows = () => within(screen.getByRole('menu')).getAllByRole('menuitem').map(row => row.getAttribute('data-menu-item'))

describe('DocumentPage header', () => {
  beforeEach(() => {
    layout.phone = false
    localStorage.clear()
    Object.values(api).forEach(mock => mock.mockReset())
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

  it('persists the document favorite switch before refreshing the sidebar', async () => {
    const user = userEvent.setup()
    const { props } = renderPage()
    const favoriteSwitch = screen.getByRole('switch', { name: 'Add to favorites' })
    expect(favoriteSwitch).toHaveAttribute('aria-checked', 'false')
    await user.click(favoriteSwitch)
    await waitFor(() => expect(api.addFavorite).toHaveBeenCalledWith('document', flowDocument.id))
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

  it('moves the Edited metadata into the header popover: author names, owner, last edit and history (no comments toggle)', async () => {
    const user = userEvent.setup()
    renderPage()
    expect(document.querySelector('.document-header .document-edited')).toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: /Edited|已编辑|编辑/ }))
    expect(screen.queryByRole('checkbox', { name: /Show comments|显示评论/ })).not.toBeInTheDocument()
    expect(screen.getByRole('checkbox', { name: /Show author names|显示作者姓名/ })).not.toBeChecked()
    expect(screen.getByText(/Owned by|所有者/)).toBeVisible()
    expect(within(screen.getByRole('button', { name: 'Change owner' })).getByText('Viewer')).toBeVisible()
    expect(screen.getByText(/Last edit by|最后编辑者/)).toBeVisible()
    expect(screen.getAllByText('Viewer').length).toBeGreaterThanOrEqual(2)

    await user.click(screen.getByRole('checkbox', { name: /Show author names|显示作者姓名/ }))
    expect(localStorage.getItem('flow:document:document-1:authors')).toBe('true')

    await user.click(screen.getByRole('button', { name: /Show document history|显示文档历史/ }))
    expect(await screen.findByRole('dialog', { name: 'History dialog' })).toBeVisible()
  })

  it('shows "No owner" when the document has no owner permission', async () => {
    const user = userEvent.setup()
    const noOwner = { ...flowDocument, permissions: [{ id: 'p', documentId: 'document-1', subjectType: 'user', subjectId: teammate.id, role: 'editor' }] } as FlowDocument
    renderPage({ document: noOwner })
    await user.click(screen.getByRole('button', { name: /Edited|已编辑|编辑/ }))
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

  it('lists the "…" menu in the reference app order and keeps People with access for owners', async () => {
    const user = userEvent.setup()
    renderPage()
    await user.click(screen.getByRole('button', { name: 'Document options' }))
    expect(menuRows()).toEqual(['Move to', 'Pin to team', 'Duplicate', 'Rename…', 'New template from document', 'Favorite', 'Copy', 'Download', 'Remind me', 'Show author names', 'Show document history', 'People with access', 'Delete'])
  })

  it('hides People with access and Delete from viewers who cannot manage the document', async () => {
    const user = userEvent.setup()
    const foreign = { ...flowDocument, creator: teammate, permissions: [{ id: 'p', documentId: 'document-1', subjectType: 'user', subjectId: teammate.id, role: 'owner' }] } as FlowDocument
    renderPage({ document: foreign })
    await user.click(screen.getByRole('button', { name: 'Document options' }))
    expect(menuRows()).not.toContain('People with access')
    expect(menuRows()).not.toContain('Delete')
  })

  it('filters phone commands and resets the filter when the menu closes', async () => {
    layout.phone = true
    const user = userEvent.setup()
    renderPage()
    const trigger = screen.getByRole('button', { name: 'Document options' })
    await user.click(trigger)
    expect(menuRows()).toEqual(['Move to', 'Pin to team', 'Duplicate', 'Rename…', 'New template from document', 'Favorite', 'Copy', 'Download', 'Remind me', 'Show document history', 'Delete', 'People with access'])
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

  it.each([false, true])('opens the access dialog from the menu and saves staged roles (phone: %s)', async phone => {
    layout.phone = phone
    const user = userEvent.setup()
    api.listDocumentPermissions.mockResolvedValue([{ id: 'owner-grant', documentId: flowDocument.id, subjectType: 'user', subjectId: viewer.id, role: 'owner' }])
    api.replaceDocumentPermissions.mockResolvedValue([{ id: 'owner-grant', documentId: flowDocument.id, subjectType: 'user', subjectId: viewer.id, role: 'owner' }, { id: 'editor-grant', documentId: flowDocument.id, subjectType: 'user', subjectId: teammate.id, role: 'editor' }])
    renderPage({ dataOverrides: { members: [{ user: viewer, role: 'owner', status: 'active' }, { user: teammate, role: 'member', status: 'active' }] as never } })
    await user.click(screen.getByRole('button', { name: 'Document options' }))
    await user.click(screen.getByRole('menuitem', { name: 'People with access' }))
    expect(await screen.findByRole('heading', { name: 'People with access' })).toBeVisible()
    await user.click(screen.getByRole('combobox', { name: 'Access for Teammate' }))
    await user.click(screen.getByRole('option', { name: 'Can edit' }))
    expect(api.replaceDocumentPermissions).not.toHaveBeenCalled()
    await user.click(screen.getByRole('button', { name: 'Save' }))
    await waitFor(() => expect(api.replaceDocumentPermissions).toHaveBeenCalledWith(flowDocument.id, [{ subjectType: 'user', subjectId: viewer.id, role: 'owner' }, { subjectType: 'user', subjectId: teammate.id, role: 'editor' }]))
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

  it('shows the template chip beside the icon', () => {
    renderPage()
    expect(screen.getByTestId('template-chip')).toBeInTheDocument()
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
    await waitFor(() => expect(api.addFavorite).toHaveBeenCalledWith('document', 'document-shortcuts'))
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

  it('answers the owner request by opening the Edited popover with the owner picker', async () => {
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
    await user.click(screen.getByRole('button', { name: /Edited|已编辑|编辑/ }))
    await user.click(screen.getByRole('checkbox', { name: /Show author names|显示作者姓名/ }))
    await waitFor(() => expect([...document.querySelectorAll('.document-author-name')].map(label => label.textContent)).toEqual(['Viewer', 'Teammate']), { timeout: 3000 })
  })

  it('labels a Markdown-only document with its creator and never an empty one', async () => {
    const user = userEvent.setup()
    const written = { ...flowDocument, id: 'document-3', slugId: 'document-three', content: 'Written content' } as FlowDocument
    const { unmount } = renderPage({ document: written })
    await user.click(screen.getByRole('button', { name: /Edited|已编辑|编辑/ }))
    await user.click(screen.getByRole('checkbox', { name: /Show author names|显示作者姓名/ }))
    expect(await screen.findByText('Viewer', { selector: '.document-author-name' }, { timeout: 3000 })).toBeVisible()
    unmount()

    renderPage({ document: { ...written, id: 'document-4', content: '' } as FlowDocument })
    await user.click(screen.getByRole('button', { name: /Edited|已编辑|编辑/ }))
    await user.click(screen.getByRole('checkbox', { name: /Show author names|显示作者姓名/ }))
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
    await waitFor(() => expect(api.updateDocument).toHaveBeenCalledWith(flowDocument.id, { title: 'Plan' }), { timeout: 2000 })
    api.updateDocument.mockClear()
    await user.clear(input)
    await user.tab()
    await waitFor(() => expect(api.updateDocument).toHaveBeenCalledWith(flowDocument.id, { title: '' }))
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

  it('renders read-only with a Deleted badge, no star, bell, agent or template chip', async () => {
    renderPage({ deletedEntry: entry })
    expect(screen.getByText(/Deleted|已删除/)).toBeVisible()
    expect(screen.queryByRole('switch')).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Change document subscribers' })).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: /chat/i })).not.toBeInTheDocument()
    expect(screen.queryByTestId('template-chip')).not.toBeInTheDocument()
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
    expect(toasts.success).toHaveBeenCalledWith('Document restored')
  })

  it('ignores page shortcuts while deleted', () => {
    renderPage({ deletedEntry: entry })
    fireEvent.keyDown(document.body, { code: 'KeyA', key: 'A', shiftKey: true })
    expect(localStorage.getItem('flow:document:document-1:authors')).toBeNull()
    expect(requestDocumentUiAction('history', flowDocument.id)).toBe(false)
  })
})

describe('DocumentPage mobile header and print', () => {
  it('keeps one editable title and separate translated desktop and compact date labels', () => {
    const { container } = renderPage()
    expect(screen.getAllByRole('textbox', { name: 'Document title' })).toHaveLength(1)
    expect(container.querySelector('.document-title-editor > input')).toHaveValue('Document one')
    const compactDate = container.querySelector('.document-edited__label--phone')?.textContent
    expect(compactDate).toBeTruthy()
    expect(container.querySelector('.document-edited__label--desktop')).toHaveTextContent(`Edited ${compactDate}`)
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

  it('collapses the breadcrumb to the title and the Edited button to an icon at 800px and below', () => {
    const mobile = documentPageCss.slice(documentPageCss.indexOf('@media (max-width: 800px)'))
    expect(mobile).toMatch(/\.document-mobile-menu\s*\{\s*display:\s*grid/)
    expect(mobile).toMatch(/\.document-breadcrumb-parent[\s\S]*display:\s*none/)
    expect(mobile).toMatch(/\.document-edited__label[\s\S]*display:\s*none/)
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
    expect(documentPageCss).toMatch(/\.document-title\s*\{[^}]*font:\s*600 24px\/32px/)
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

  it('names the Edited trigger like the reference: display options and metadata; Edited <date>', () => {
    renderPage()
    const trigger = document.querySelector('.document-header .document-edited')!
    expect(trigger.getAttribute('aria-label')).toMatch(/^Document display options and metadata; Edited [A-Z][a-z]{2} \d{1,2}/)
    expect(trigger.querySelector('svg')).not.toBeNull()
    expect(trigger.hasAttribute('title')).toBe(false)
  })

  it('formats the edit date as an absolute "Mon D" (even today), with the year only for another year', () => {
    const format = (value: Date | string | number, options?: Intl.DateTimeFormatOptions) => new Intl.DateTimeFormat('en-US', options).format(new Date(value))
    const now = new Date('2026-10-13T16:22:00.000Z')
    expect(documentEditedDate('2026-10-13T16:21:00.000Z', format, now)).toBe('Oct 13')
    expect(documentEditedDate('2026-10-12T12:00:00.000Z', format, now)).toBe('Oct 12')
    expect(documentEditedDate('2026-09-29T12:00:00.000Z', format, now)).toBe('Sep 29')
    expect(documentEditedDate('2025-09-29T12:00:00.000Z', format, now)).toBe('Sep 29, 2025')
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
    expect(documentPageCss).toMatch(/\.document-edited\s*\{[^}]*padding:\s*0 10px 0 8px;[^}]*font:\s*500 12px/)
  })
})
