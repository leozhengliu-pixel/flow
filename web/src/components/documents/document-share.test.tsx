import { render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { beforeEach, describe, expect, it, vi } from 'vitest'

import { I18nProvider } from '@/i18n/i18n'
import { ApiError } from '@/lib/api-client'
import { DOCUMENT_ACCESS_CHANGED_EVENT, type DocumentAccess } from '@/lib/document-access-api'
import { makeBootstrap, teammate, viewer } from '@/test/fixtures'
import type { BootstrapData, DocumentPermission, FlowDocument, User } from '@/types/flow'
import type { DocumentActionContext } from './document-actions'
import { DocumentShare } from './document-share'
import { useDocumentAccess } from './use-document-access'
import { matchesPerson, searchPeople } from './document-share-people'

const api = vi.hoisted(() => ({ getDocumentAccess: vi.fn(), changeDocumentAccess: vi.fn(), removeDocumentAccessGrant: vi.fn() }))
vi.mock('@/lib/document-access-api', async importOriginal => ({ ...await importOriginal<typeof import('@/lib/document-access-api')>(), ...api }))
const toasts = vi.hoisted(() => ({ success: vi.fn(), error: vi.fn() }))
vi.mock('@/lib/toast', () => ({ toast: toasts }))
const copy = vi.hoisted(() => vi.fn())
vi.mock('./document-actions', async importOriginal => ({ ...await importOriginal<typeof import('./document-actions')>(), copyDocumentUrl: copy }))
vi.mock('@/hooks/use-phone-layout', () => ({ usePhoneLayout: () => false }))

const team = { id: 'team-1', key: 'FLO', name: 'Flow-app', color: '#ac8d00', icon: 'Team' }
const guest = { id: 'user-3', name: 'guest', displayName: 'Guest Gail', email: 'gail@example.test', active: true } as User
const maya = { id: 'user-4', name: 'maya', displayName: 'Maya Chen', email: 'maya@example.test', active: true } as User
const document = { id: 'doc-1', slugId: 'plan-1', title: 'Plan', content: '', creator: viewer, projectIds: [], teamIds: [team.id], subscriberIds: [], favorite: false, createdAt: '', updatedAt: '', revisions: [] } as unknown as FlowDocument
const grant = (id: string, subjectId: string, role: DocumentPermission['role'], subjectType: DocumentPermission['subjectType'] = 'user') => ({ id, documentId: 'doc-1', subjectType, subjectId, role, createdAt: '', updatedAt: '' }) as DocumentPermission
const access = (over: Partial<DocumentAccess> = {}): DocumentAccess => ({
  documentId: 'doc-1', level: 'team', role: 'editor', viewerRole: 'owner', canManage: true, teamIds: [team.id], path: '/workspace/document/plan-1',
  permissions: [grant('p-owner', viewer.id, 'owner')], ...over,
})

function context(): DocumentActionContext {
  const data = makeBootstrap({
    teams: [team], users: [viewer, teammate, guest, maya],
    members: [viewer, teammate, guest, maya].map(user => ({ user, role: user.id === guest.id ? 'guest' : 'member', status: 'active', joinedAt: '' })),
    teamMembers: [{ teamId: team.id, userId: viewer.id }],
  } as unknown as Partial<BootstrapData>)
  return { data, reload: vi.fn().mockResolvedValue(undefined), navigate: vi.fn(), t: value => value }
}
function Harness({ ctx }: { ctx: DocumentActionContext }) {
  const shareState = useDocumentAccess(document.id, true)
  return <DocumentShare ctx={ctx} document={document} shareState={shareState}/>
}
const mount = (ctx = context()) => render(<I18nProvider><Harness ctx={ctx}/></I18nProvider>)
const open = async () => {
  const user = userEvent.setup()
  await user.click(await screen.findByRole('button', { name: 'Share' }))
  await screen.findByRole('dialog', { name: 'Share' })
  return user
}

describe('searchPeople and matchesPerson', () => {
  it('matches every word against name and email, the address only after an @', () => {
    expect(matchesPerson(maya, 'maya chen')).toBe(true)
    expect(matchesPerson(maya, 'chen mayb')).toBe(false)
    expect(matchesPerson(maya, 'example')).toBe(false)
    expect(matchesPerson(maya, 'maya@example')).toBe(true)
  })

  it('sorts people into addable, already with access and guests', () => {
    const results = searchPeople([viewer, teammate, guest, maya], new Set([guest.id]), new Map([[viewer.id, 'Owner'], [teammate.id, 'Already has access']]), new Set(), '')
    expect(results.members.map(user => user.id)).toEqual([maya.id])
    expect(results.invited.map(row => [row.user.id, row.note])).toEqual([[viewer.id, 'Owner'], [teammate.id, 'Already has access']])
    expect(results.guests.map(user => user.id)).toEqual([guest.id])
  })
})

describe('DocumentShare', () => {
  beforeEach(() => {
    localStorage.setItem('flow:locale', 'en-US')
    vi.clearAllMocks()
    api.getDocumentAccess.mockResolvedValue(access())
  })

  it('shows the Share button with the building glyph for a team document and a lock for a restricted one', async () => {
    const { unmount } = mount()
    await waitFor(() => expect(screen.getByRole('button', { name: 'Share' }).querySelector('.lucide-building-2')).not.toBeNull())
    expect(screen.getByRole('button', { name: 'Share' })).toHaveTextContent('Share')
    unmount()
    api.getDocumentAccess.mockResolvedValue(access({ level: 'restricted', role: undefined, teamIds: [] }))
    mount()
    await waitFor(() => expect(screen.getByRole('button', { name: 'Share' }).querySelector('.lucide-lock')).not.toBeNull())
  })

  it('is absent while the server has no share state for the document', async () => {
    api.getDocumentAccess.mockRejectedValue(new ApiError('not found', 404))
    mount()
    await waitFor(() => expect(api.getDocumentAccess).toHaveBeenCalled())
    await waitFor(() => expect(screen.queryByRole('button', { name: 'Share' })).not.toBeInTheDocument())
  })

  it('lists the owner, the general access row with its role, the location and Copy link', async () => {
    mount()
    await open()
    const dialog = screen.getByRole('dialog', { name: 'Share' })
    expect(within(dialog).getByRole('combobox', { name: 'Add people' })).toHaveAttribute('placeholder', 'Add people…')
    expect(within(dialog).getByText('People with access')).toBeVisible()
    const people = within(dialog).getByRole('list', { name: 'People with access' })
    expect(within(people).getByText('Viewer')).toBeVisible()
    expect(within(people).getByText('Owner')).toBeVisible()
    expect(within(dialog).getByText('General access')).toBeVisible()
    expect(within(dialog).getByText('Everyone in Flow-app')).toBeVisible()
    expect(within(dialog).getByRole('combobox', { name: 'Access for Everyone in Flow-app' })).toHaveTextContent('Edit')
    expect(within(dialog).getByRole('button', { name: 'Move document, currently in Flow-app' })).toBeVisible()
    await userEvent.click(within(dialog).getByRole('button', { name: 'Copy link' }))
    expect(copy).toHaveBeenCalled()
  })

  it('changes the general access role through the Edit, Comment and View choices', async () => {
    api.changeDocumentAccess.mockResolvedValue(access({ role: 'viewer' }))
    mount()
    const user = await open()
    await user.click(screen.getByRole('combobox', { name: 'Access for Everyone in Flow-app' }))
    expect(screen.getAllByRole('option').map(option => option.textContent)).toEqual(['Edit', 'Comment', 'View'])
    await user.click(screen.getByRole('option', { name: 'View' }))
    await waitFor(() => expect(api.changeDocumentAccess).toHaveBeenCalledWith('doc-1', { level: 'team', role: 'viewer' }))
  })

  it('disables Private in the location menu while the server does not allow restricting', async () => {
    mount()
    const user = await open()
    await user.click(screen.getByRole('button', { name: 'Move document, currently in Flow-app' }))
    expect(await screen.findByRole('menuitem', { name: /Private/ })).toHaveAttribute('aria-disabled', 'true')
  })

  it('makes the document private from the location menu when the server allows it', async () => {
    api.getDocumentAccess.mockResolvedValue(access({ canRestrict: true }))
    api.changeDocumentAccess.mockResolvedValue(access({ level: 'restricted', role: undefined, canRestrict: true }))
    mount()
    const user = await open()
    await user.click(screen.getByRole('button', { name: 'Move document, currently in Flow-app' }))
    await user.click(await screen.findByRole('menuitem', { name: /Private/ }))
    await waitFor(() => expect(api.changeDocumentAccess).toHaveBeenCalledWith('doc-1', { level: 'restricted' }))
  })

  it('shows workspace access as its own row', async () => {
    api.getDocumentAccess.mockResolvedValue(access({ level: 'workspace', role: 'viewer', teamIds: [] }))
    mount()
    await open()
    expect(screen.getByText('Everyone in Workspace')).toBeVisible()
    expect(screen.getByRole('combobox', { name: 'Access for Everyone in Workspace' })).toHaveTextContent('View')
  })

  it('shows no general access row for a restricted document', async () => {
    api.getDocumentAccess.mockResolvedValue(access({ level: 'restricted', role: undefined, teamIds: [] }))
    mount()
    await open()
    expect(screen.queryByText('General access')).not.toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Move document, currently in Private' })).toBeVisible()
  })

  it('finds people by name and email, marks who already has access and keeps guests out', async () => {
    api.getDocumentAccess.mockResolvedValue(access({ permissions: [grant('p-owner', viewer.id, 'owner'), grant('p-2', teammate.id, 'viewer')] }))
    mount()
    const user = await open()
    await user.type(screen.getByRole('combobox', { name: 'Add people' }), 'e')
    const list = await screen.findByRole('listbox', { name: 'People' })
    expect(within(list).getByRole('option', { name: /Maya Chen/ })).not.toHaveAttribute('aria-disabled')
    expect(within(list).getByRole('option', { name: /Viewer.*Owner/ })).toHaveAttribute('aria-disabled', 'true')
    expect(within(list).getByRole('option', { name: /Teammate.*Already has access/ })).toHaveAttribute('aria-disabled', 'true')
    expect(within(list).getByText('Guests can’t be added')).toBeVisible()
    expect(within(list).getByRole('option', { name: /Guest Gail/ })).toHaveAttribute('aria-disabled', 'true')
  })

  it('says so when nothing matches', async () => {
    mount()
    const user = await open()
    await user.type(screen.getByRole('combobox', { name: 'Add people' }), 'zzqq')
    expect(await screen.findByText('No matching people')).toBeVisible()
    expect(screen.queryByRole('listbox', { name: 'People' })).not.toBeInTheDocument()
  })

  it('says everyone already has access once every active person is listed', async () => {
    const ctx = context()
    ctx.data = { ...ctx.data, users: [viewer, teammate] }
    api.getDocumentAccess.mockResolvedValue(access({ permissions: [grant('p-owner', viewer.id, 'owner'), grant('p-2', teammate.id, 'editor')] }))
    mount(ctx)
    const user = await open()
    await user.type(screen.getByRole('combobox', { name: 'Add people' }), 'zz')
    expect(await screen.findByText('Everyone already has access')).toBeVisible()
  })

  it('shows a recipient’s current name both before and after sharing', async () => {
    const ctx = context()
    const { rerender } = mount(ctx)
    const user = await open()
    await user.type(screen.getByRole('combobox', { name: 'Add people' }), 'maya{Enter}')
    const data = { ...ctx.data, users: ctx.data.users.map(user => user.id === maya.id ? { ...maya, displayName: 'New name' } : user) }
    rerender(<I18nProvider><Harness ctx={{ ...ctx, data }}/></I18nProvider>)
    expect(screen.getByRole('button', { name: /Remove / })).toHaveAccessibleName('Remove New name')
    api.changeDocumentAccess.mockResolvedValue(access())
    await user.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Share' }))
    expect(toasts.success).toHaveBeenCalledWith('Shared with New name')
  })

  it.each(['suspended', 'removed', 'guest', 'granted', 'inactive'])('keeps the search and other picks when a recipient becomes %s', async change => {
    const ctx = context()
    const { rerender } = mount(ctx)
    const user = await open()
    const input = screen.getByRole('combobox', { name: 'Add people' })
    await user.type(input, 'maya{Enter}team{Enter}still searching')
    const submit = within(screen.getByRole('dialog')).getByRole('button', { name: 'Share' })
    expect(submit).toBeEnabled()
    if (change === 'granted') {
      api.getDocumentAccess.mockResolvedValue(access({ permissions: [grant('p-4', maya.id, 'commenter')] }))
      window.dispatchEvent(new CustomEvent(DOCUMENT_ACCESS_CHANGED_EVENT))
    } else {
      const data = { ...ctx.data }
      if (change === 'removed') data.users = data.users.filter(user => user.id !== maya.id)
      if (change === 'inactive') data.users = data.users.map(user => user.id === maya.id ? { ...user, active: false } : user)
      if (change === 'suspended' || change === 'guest') data.members = data.members.map(member => member.user.id !== maya.id ? member :
        change === 'guest' ? { ...member, role: 'guest' } : { ...member, status: 'suspended' })
      rerender(<I18nProvider><Harness ctx={{ ...ctx, data }}/></I18nProvider>)
    }
    api.changeDocumentAccess.mockResolvedValue(access())
    await user.keyboard('{Control>}{Enter}{/Control}')
    expect(api.changeDocumentAccess).not.toHaveBeenCalled()
    expect(submit).toBeDisabled()
    expect(screen.getByText('Can’t add')).toBeVisible()
    await user.click(submit)
    expect(api.changeDocumentAccess).not.toHaveBeenCalled()
    await user.click(screen.getByRole('button', { name: 'Remove Maya Chen' }))
    expect(input).toHaveValue('still searching')
    expect(screen.getByRole('button', { name: 'Remove Teammate' })).toBeVisible()
    await user.click(submit)
    expect(api.changeDocumentAccess).toHaveBeenCalledWith('doc-1', { grants: [{ subjectType: 'user', subjectId: teammate.id, role: 'editor' }] })
  })

  it('invites a picked person with the chosen role and tells the viewer', async () => {
    api.changeDocumentAccess.mockResolvedValue(access({ permissions: [grant('p-owner', viewer.id, 'owner'), grant('p-4', maya.id, 'commenter')] }))
    mount()
    const user = await open()
    await user.type(screen.getByRole('combobox', { name: 'Add people' }), 'maya')
    await user.click(await screen.findByRole('option', { name: /Maya Chen/ }))
    expect(screen.getByRole('button', { name: 'Remove Maya Chen' })).toBeVisible()
    await user.click(screen.getByRole('combobox', { name: 'Role for added people' }))
    await user.click(screen.getByRole('option', { name: 'Comment' }))
    await user.click(within(screen.getByRole('dialog', { name: 'Share' })).getByRole('button', { name: 'Share' }))
    await waitFor(() => expect(api.changeDocumentAccess).toHaveBeenCalledWith('doc-1', { grants: [{ subjectType: 'user', subjectId: maya.id, role: 'commenter' }] }))
    await waitFor(() => expect(toasts.success).toHaveBeenCalledWith('Shared with Maya Chen'))
    expect(within(screen.getByRole('list', { name: 'People with access' })).getByText('Maya Chen')).toBeVisible()
  })

  it('removes a person and reports a failed write without losing the list', async () => {
    api.getDocumentAccess.mockResolvedValue(access({ permissions: [grant('p-owner', viewer.id, 'owner'), grant('p-4', maya.id, 'editor')] }))
    api.removeDocumentAccessGrant.mockRejectedValue(new Error('boom'))
    mount()
    const user = await open()
    await user.click(screen.getByRole('combobox', { name: 'Role of Maya Chen' }))
    await user.click(screen.getByRole('option', { name: 'Remove' }))
    await waitFor(() => expect(toasts.error).toHaveBeenCalledWith('Couldn’t stop sharing document', { description: 'Maya Chen' }))
    expect(within(screen.getByRole('list', { name: 'People with access' })).getByText('Maya Chen')).toBeVisible()
  })

  it('names the failure of a role change', async () => {
    api.getDocumentAccess.mockResolvedValue(access({ permissions: [grant('p-owner', viewer.id, 'owner'), grant('p-4', maya.id, 'editor')] }))
    api.changeDocumentAccess.mockRejectedValue(new ApiError('forbidden', 403))
    mount()
    const user = await open()
    await user.click(screen.getByRole('combobox', { name: 'Role of Maya Chen' }))
    await user.click(screen.getByRole('option', { name: 'View' }))
    await waitFor(() => expect(toasts.error).toHaveBeenCalledWith('Couldn’t change role', { description: 'forbidden' }))
  })

  it('shows a loading state, then an error with Retry when the share state cannot be read', async () => {
    let fail!: (error: unknown) => void
    api.getDocumentAccess.mockImplementation(() => new Promise((_resolve, reject) => { fail = reject }))
    mount()
    const user = await open()
    expect(screen.getByText('Loading people…')).toBeVisible()
    expect(screen.getByRole('combobox', { name: 'Add people' })).toBeDisabled()
    fail(new ApiError('unavailable', 503))
    expect(await screen.findByText('Couldn’t load')).toBeVisible()
    api.getDocumentAccess.mockResolvedValue(access())
    await user.click(screen.getByRole('button', { name: 'Retry' }))
    expect(await screen.findByText('General access')).toBeVisible()
  })

  it('is read-only for a viewer who cannot manage sharing', async () => {
    api.getDocumentAccess.mockResolvedValue(access({ canManage: false, viewerRole: 'viewer', permissions: [grant('p-owner', teammate.id, 'owner'), grant('p-1', viewer.id, 'viewer')] }))
    mount()
    await userEvent.click(await screen.findByRole('button', { name: 'Share' }))
    const dialog = await screen.findByRole('dialog', { name: 'People with access' })
    expect(within(dialog).queryByRole('combobox')).not.toBeInTheDocument()
    expect(within(dialog).getByText('Teammate')).toBeVisible()
    expect(within(dialog).getByText('(you)')).toBeVisible()
    expect(within(dialog).getAllByText('Edit').length).toBeGreaterThan(0)
    expect(within(dialog).getByText('Flow-app', { selector: '.document-share-location span' })).toBeVisible()
  })
})
