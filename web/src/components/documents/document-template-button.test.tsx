import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import { I18nProvider } from '@/i18n/i18n'
import { makeBootstrap, viewer } from '@/test/fixtures'
import type { BootstrapData, DocumentTemplate, FlowDocument } from '@/types/flow'
import { DOCUMENT_TEMPLATE_APPLIED_EVENT, isEmptyDocumentBody, type DocumentActionContext } from './document-actions'
import { DocumentTemplateButton } from './document-template-button'
import { documentTemplateOptions } from './document-template-options'

const api = vi.hoisted(() => ({ updateDocument: vi.fn() }))
const picker = vi.hoisted(() => ({ listDocumentTemplateChoices: vi.fn() }))
vi.mock('@/lib/document-templates-api', async importOriginal => ({ ...await importOriginal<typeof import('@/lib/document-templates-api')>(), ...picker }))
vi.mock('@/lib/api', async importOriginal => ({ ...await importOriginal<typeof import('@/lib/api')>(), ...api }))
vi.mock('@/lib/toast', () => ({ toast: { success: vi.fn(), error: vi.fn() } }))

const team = { id: 'team-1', key: 'TST', name: 'Test team', color: '#5e6ad2', icon: 'Team' }
const other = { id: 'team-2', key: 'OTH', name: 'Other team', color: '#5e6ad2', icon: 'Team' }
const template = (over: Partial<DocumentTemplate>): DocumentTemplate => ({ id: 't', teamId: '', name: 'T', title: '', icon: '', content: '', creator: viewer, createdAt: '', updatedAt: '', ...over }) as DocumentTemplate
const templates = [
  template({ id: 'ws', name: 'Workspace kickoff', title: 'Kickoff', icon: 'Page', content: '# Goals', contentState: 'yjs', contentData: { type: 'doc', content: [{ type: 'heading' }] } }),
  template({ id: 'mine', teamId: team.id, name: 'Team retro' }),
  template({ id: 'theirs', teamId: other.id, name: 'Other team plan' }),
]
const empty = (over: Partial<FlowDocument> = {}) => ({
  id: 'doc-1', slugId: 'untitled-abc123', title: '', content: '', contentData: { type: 'doc', content: [{ type: 'paragraph' }] }, creator: viewer, projectIds: [], teamIds: [team.id],
  subscriberIds: [], favorite: false, createdAt: '', updatedAt: '', revisions: [], ...over,
}) as FlowDocument

function ctx(): DocumentActionContext {
  const data = makeBootstrap({ teams: [team, other], teamMembers: [{ teamId: team.id, userId: viewer.id }], documentTemplates: templates, projects: [], documents: [] } as unknown as Partial<BootstrapData>)
  return { data, reload: vi.fn().mockResolvedValue(undefined), navigate: vi.fn(), t: value => value }
}
const mount = (document: FlowDocument, context = ctx()) => {
  render(<I18nProvider><DocumentTemplateButton ctx={context} document={document}/></I18nProvider>)
  return context
}

describe('isEmptyDocumentBody', () => {
  it('is true while nobody has typed into the body, whatever the title says', () => {
    expect(isEmptyDocumentBody(empty())).toBe(true)
    expect(isEmptyDocumentBody(empty({ contentData: undefined }))).toBe(true)
    expect(isEmptyDocumentBody(empty({ title: 'Plan' }))).toBe(true)
    expect(isEmptyDocumentBody(empty({ content: 'Hello' }))).toBe(false)
    expect(isEmptyDocumentBody(empty({ contentData: { type: 'doc', content: [{ type: 'paragraph', content: [{ type: 'text', text: 'x' }] }] } }))).toBe(false)
    expect(isEmptyDocumentBody(empty({ contentData: { type: 'doc', content: [{ type: 'heading' }] } }))).toBe(false)
  })
})

describe('DocumentTemplateButton', () => {
  beforeEach(() => {
    localStorage.setItem('flow:locale', 'en-US')
    vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
    api.updateDocument.mockResolvedValue({})
    picker.listDocumentTemplateChoices.mockRejectedValue(new Error('not served'))
  })
  afterEach(() => { vi.unstubAllGlobals(); vi.clearAllMocks() })

  it('renders nothing once the body has content', () => {
    mount(empty({ content: 'Text' }))
    expect(screen.queryByRole('button', { name: 'Template' })).not.toBeInTheDocument()
  })

  it('renders nothing while the editor holds typed text that is not saved yet', () => {
    const context = ctx()
    render(<I18nProvider><DocumentTemplateButton ctx={context} document={empty()} hasTypedContent/></I18nProvider>)
    expect(screen.queryByRole('button', { name: 'Template' })).not.toBeInTheDocument()
  })

  it('renders nothing when there are no templates to start from', () => {
    const context = ctx()
    context.data = { ...context.data, documentTemplates: [] }
    mount(empty(), context)
    expect(screen.queryByRole('button', { name: 'Template' })).not.toBeInTheDocument()
  })

  it('shows a plain Template button with an icon, even on a titled document with an empty body', () => {
    mount(empty({ title: 'Plan' }))
    const button = screen.getByRole('button', { name: 'Template' })
    expect(button).toHaveTextContent('Template')
    expect(button).toHaveClass('document-template-button')
    expect(button.querySelector('svg')).not.toBeNull()
    expect(button.querySelector('svg[class*="chevron"]')).toBeNull()
  })

  it('lists workspace templates and the document team templates, but not other teams', async () => {
    const user = userEvent.setup()
    mount(empty())
    await user.click(screen.getByRole('button', { name: 'Template' }))
    expect(screen.queryByRole('combobox')).not.toBeInTheDocument()
    expect(await screen.findByText('Workspace')).toBeInTheDocument()
    expect(screen.getByText('Test team')).toBeInTheDocument()
    expect(screen.getByRole('option', { name: /Workspace kickoff/ })).toBeInTheDocument()
    expect(screen.getByRole('option', { name: /Team retro/ })).toBeInTheDocument()
    expect(screen.queryByRole('option', { name: /Other team plan/ })).not.toBeInTheDocument()
  })

  it('applies the picked template (title, icon and body), reloads data and tells the open page to show the new body', async () => {
    const user = userEvent.setup()
    const applied = vi.fn()
    window.addEventListener(DOCUMENT_TEMPLATE_APPLIED_EVENT, applied, { once: true })
    const saved = empty({ title: 'Kickoff', content: '# Goals', version: 3, contentVersion: 1, contentState: 'server-state' })
    api.updateDocument.mockResolvedValue(saved)
    const context = mount(empty())
    await user.click(screen.getByRole('button', { name: 'Template' }))
    await user.click(await screen.findByRole('option', { name: /Workspace kickoff/ }))
    await waitFor(() => expect(api.updateDocument).toHaveBeenCalledWith('doc-1', expect.objectContaining({ title: 'Kickoff', icon: 'Page', content: '# Goals' })))
    await waitFor(() => expect(context.reload).toHaveBeenCalled())
    await waitFor(() => expect(applied).toHaveBeenCalled())
    expect((applied.mock.calls[0][0] as CustomEvent<FlowDocument>).detail).toBe(saved)
  })

  it('falls back to the viewer teams when the document has no team', () => {
    const { options } = documentTemplateOptions(ctx(), empty({ teamIds: [] }))
    expect(options.map(option => option.label)).toEqual(['Workspace kickoff', 'Team retro'])
    expect(options.map(option => option.groupLabel)).toEqual(['Workspace', 'Test team'])
  })

  it('offers only the templates the server lists for the document team', async () => {
    picker.listDocumentTemplateChoices.mockResolvedValue([{ id: 'mine', teamId: team.id, name: 'Team retro' }])
    const user = userEvent.setup()
    mount(empty())
    await waitFor(() => expect(picker.listDocumentTemplateChoices).toHaveBeenCalledWith(team.id, expect.anything()))
    await user.click(screen.getByRole('button', { name: 'Template' }))
    expect(await screen.findByRole('option', { name: /Team retro/ })).toBeInTheDocument()
    expect(screen.queryByRole('option', { name: /Workspace kickoff/ })).not.toBeInTheDocument()
  })

  it('hides the button when the server lists no usable template', async () => {
    picker.listDocumentTemplateChoices.mockResolvedValue([])
    mount(empty())
    await waitFor(() => expect(screen.queryByRole('button', { name: 'Template' })).not.toBeInTheDocument())
  })
})
