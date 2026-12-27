import { act, fireEvent, render, screen } from '@testing-library/react'
import { useState } from 'react'
import { PulseComposer } from '@/components/pulse/pulse-composer'
import { MemoryRouter } from 'react-router-dom'
import { afterEach, expect, it, vi } from 'vitest'
import App from './App'
import { EmbeddedCustomerNeedForm } from '@/components/customer/embedded-customer-need-form'
import { CustomerNeedComposer } from '@/components/customer-detail/customer-need-composer'
import { ProjectActivity } from '@/components/project-detail/project-activity'
import { PulsePage } from '@/components/pulse/pulse-page'
import { TooltipProvider } from '@/components/ui/tooltip'
import { I18nProvider } from '@/i18n/i18n'
import { toast } from '@/lib/toast'
import { currentWriteSession } from '@/lib/api-client'
import { fetchAuthSession, markSignedOut } from '@/lib/api-startup'
import { resetDraftAutosaves } from '@/lib/draft-autosave'
import { clearStoredNavigation } from '@/lib/navigation-cache'
import { clearSessionCaches } from '@/lib/session-cache-registry'
import { makeBootstrap, makeIssue, project, viewer } from '@/test/fixtures'
import type { BootstrapData, Customer, CustomerRequest, Initiative } from '@/types/flow'

vi.mock('@/hooks/use-workspace-realtime', () => ({ useWorkspaceRealtime: () => ({ connected: false, presence: [] }) }))
vi.mock('@/components/layout/sidebar', async original => ({
  ...await original<typeof import('@/components/layout/sidebar')>(),
  Sidebar: ({ data }: { data: BootstrapData }) =>
    <output data-testid="updates">{JSON.stringify([data.projectUpdates, data.initiativeUpdates])}</output>,
}))
vi.mock('@/lib/route-pages', () => {
  const page = Object.assign(() => null, { preload: async () => {} })
  return {
    AuthPage: () => <div>Signed out</div>,
    CreateIssueDialog: page, CommandMenu: page, BulkActionBar: page, SettingsPage: page, DetailPane: page,
    ProjectDetailPage: Object.assign((props: React.ComponentProps<typeof ProjectActivity>) => <ProjectActivity {...props}/>, { preload: page.preload }),
    PulsePage: (props: React.ComponentProps<typeof PulsePage>) => <PulsePage {...props}/>,
  }
})
vi.mock('@/components/issue/issue-description-editor', () => ({
  IssueDescriptionEditor: ({ onChange }: { onChange: (value: { markdown: string }) => void }) =>
    <input aria-label="Update" onChange={event => onChange({ markdown: event.target.value })}/>,
}))
vi.mock('@/components/editor/mention-text-field', () => ({
  MentionTextField: ({ onChange }: { onChange: (text: string) => void }) =>
    <input aria-label="Request" onChange={event => onChange(event.target.value)}/>,
}))

const original = location.href
afterEach(() => {
  history.replaceState(null, '', original)
  resetDraftAutosaves()
  clearStoredNavigation()
  localStorage.clear()
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
})

const files = [new File(['one'], 'one.txt'), new File(['two'], 'two.txt')]
function attach(label: string) {
  const field = screen.getByLabelText(label)
  fireEvent.change(field, { target: { value: 'Submitted' } })
  const form = field.closest('form, .pulse-composer, .project-activity__composer')!
  fireEvent.change(form.querySelector('input[type=file]')!, { target: { files } })
  return form
}

const stages = ['workspace', 'create', 'upload', 'last']
function recordUpload(uploads: string[], key: string, stage: string) {
  uploads.push(key)
  if ((stage === 'upload' && uploads.length === 1) || (stage === 'last' && uploads.length === 2)) clearSessionCaches(viewer.id)
}

async function submitUpdate(path: string, stage: string) {
  const pulse = path !== 'activity'
  const initiative = path === 'initiative'
  const route = pulse ? '/workspace/pulse/following' : '/workspace/project/project-one/activity'
  history.replaceState(null, '', route)
  const data = makeBootstrap({
    favorites: [], savedViews: [], userSettings: {}, comments: {}, projects: initiative ? [] : [project],
    initiatives: initiative ? [{ id: 'i1', name: 'Growth' } as Initiative] : [],
  })
  const endpoint = initiative ? '/api/initiatives/i1/updates' : '/api/projects/project-1/updates'
  const update = { id: 'posted', body: 'Posted body', health: 'onTrack', createdAt: '2026-09-01T00:00:00Z', user: viewer, comments: [], attachments: [], reactions: {} }
  const uploads: string[] = []
  const feeds: string[] = []
  const create = vi.fn()
  const error = vi.spyOn(toast, 'error')
  let feedSignal: AbortSignal | null | undefined
  let finishEarlier!: () => void
  const earlier = new Promise<void>(resolve => { finishEarlier = resolve })
  let finishFeed!: () => void
  const pendingFeed = new Promise<void>(resolve => { finishFeed = resolve })
  vi.stubGlobal('IntersectionObserver', class { observe() {} disconnect() {} unobserve() {} })
  vi.stubGlobal('fetch', async (url: string, init: RequestInit) => {
    const key = new Headers(init.headers).get('X-Workspace-Key') ?? ''
    if (url === '/api/auth/session') return Response.json({ user: viewer })
    if (url === '/api/account/bootstrap') return Response.json({ viewer, workspaces: [{ workspace: data.workspace }] })
    if (url === '/api/issue-records/bootstrap') return Response.json(data)
    if (url.startsWith('/api/pulse/feed?')) {
      feeds.push(key)
      if (create.mock.calls.length && (stage === 'feed' || stage === 'renewal')) {
        if (stage === 'feed') {
          feedSignal = init.signal
          clearSessionCaches(viewer.id)
          await pendingFeed
        }
        const body = stage === 'feed' ? 'Late feed item' : 'Fresh feed item'
        const item = { id: 'item', kind: 'project', source: { ...project, url: '/workspace/project/project-one/activity' }, reasons: [], update: { ...update, body } }
        return Response.json({ items: [item] })
      }
      return Response.json({ items: [] })
    }
    if (url === endpoint && init.method === 'POST') {
      create(key)
      if (stage === 'post failure') return Response.json({}, { status: 409 })
      if (stage === 'renewal' && create.mock.calls.length === 1) {
        await earlier
        return Response.json({ ...update, id: 'earlier', body: 'Earlier post' })
      }
      if (stage === 'workspace') history.replaceState(null, '', '/other/my-issues')
      if (stage === 'create') clearSessionCaches(viewer.id)
      return Response.json(update)
    }
    if (url === endpoint + '/posted/attachments') {
      recordUpload(uploads, key, stage)
      if (stage === 'failure' && uploads.length === 1) return Response.json({ error: 'Too large' }, { status: 413 })
      return Response.json({ ...update, body: 'Attached ' + uploads.length })
    }
    return Response.json([])
  })
  await act(async () => { render(<MemoryRouter initialEntries={[route]}><I18nProvider><App/></I18nProvider></MemoryRouter>) })
  if (pulse) await act(async () => { fireEvent.click(screen.getByText('New update')) })
  feeds.length = 0
  attach('Update')
  if (stage === 'renewal') {
    await act(async () => { fireEvent.click(screen.getByText('Post update')) })
    expect(create).toHaveBeenCalledOnce()
    const previous = currentWriteSession()
    markSignedOut()
    clearSessionCaches(viewer.id)
    expect(previous.aborted).toBe(true)
    expect((await fetchAuthSession()).user.id).toBe(viewer.id)
    expect(currentWriteSession().aborted).toBe(false)
    await act(async () => { finishEarlier() })
    expect(screen.getByTestId('updates')).not.toHaveTextContent('Earlier post')
    expect(feeds).toEqual([])
    fireEvent.change(screen.getByLabelText('Update'), { target: { value: 'Fresh post' } })
  }
  await act(async () => { fireEvent.click(screen.getByText('Post update')) })
  expect(create).toHaveBeenCalledWith('workspace')
  if (stage === 'post failure') {
    expect(error).toHaveBeenCalledExactlyOnceWith('Could not post project update', expect.anything())
    expect(screen.getByText('Post update')).toBeEnabled()
    expect(uploads).toEqual([])
    return
  }
  expect.soft(uploads).toEqual(['create', 'feed'].includes(stage) ? [] : stage === 'upload' ? ['workspace'] : ['workspace', 'workspace'])
  expect.soft(feeds).toEqual(pulse && !['create', 'workspace'].includes(stage) ? ['workspace'] : [])
  const list = screen.getByTestId('updates')
  if (stage === 'renewal') {
    expect(create).toHaveBeenCalledTimes(2)
    expect(list).not.toHaveTextContent('Earlier post')
    expect.soft(list).toHaveTextContent('Attached 2')
    expect(screen.queryByText('Fresh feed item')).toBeInTheDocument()
    return
  }
  if (stage === 'failure') {
    expect.soft(error).toHaveBeenCalledExactlyOnceWith('Could not upload update attachment', expect.anything())
    expect.soft(list).toHaveTextContent('Attached 2')
    const retry = screen.queryByText('Post update')
    if (retry) await act(async () => { fireEvent.click(retry) })
    expect(create).toHaveBeenCalledOnce()
    expect(screen.queryByText('two.txt')).not.toBeInTheDocument()
    return
  }
  if (stage === 'create') expect(list).not.toHaveTextContent('posted')
  else expect(list).toHaveTextContent(['upload', 'feed'].includes(stage) ? 'Posted body' : stage === 'last' ? 'Attached 1' : 'Attached 2')
  if (stage !== 'workspace') expect(screen.getByText('two.txt')).toBeInTheDocument()
  if (stage === 'feed') {
    await act(async () => {
      window.dispatchEvent(new StorageEvent('storage', { key: 'flow:local-store:session-ended', newValue: 'end' }))
    })
    expect(screen.getByText('Signed out')).toBeVisible()
    expect(feedSignal?.aborted).toBe(true)
    await act(async () => { finishFeed() })
    expect(screen.queryByText('Late feed item')).not.toBeInTheDocument()
  }
}

it.each(['activity', 'project', 'initiative'].flatMap(path => (path === 'project' ? [...stages, 'feed'] : stages).map(stage => ({ path, stage }))))(
  'scopes $path updates during $stage', ({ path, stage }) => submitUpdate(path, stage),
)

it.each([true, false].flatMap(reopen => [true, false].map(fail => ({ reopen, fail }))))(
  'keeps later Pulse edits after upload (reopen=$reopen, failure=$fail)', async ({ reopen, fail }) => {
    let finish!: () => void
    const upload = vi.fn(() => new Promise<never>((resolve, reject) => {
      finish = () => fail ? reject(new Error('upload failed')) : resolve({} as never)
    }))
    const create = async () => ({ id: 'posted' } as never)
    const created = vi.fn()
    function Composer() {
      const [open, setOpen] = useState(true)
      return <><button onClick={() => setOpen(true)}>Reopen</button>
        <PulseComposer open={open} onOpenChange={setOpen} initiatives={[]} projects={[project]} users={[viewer]}
          onCreateProject={create} onCreateInitiative={create} onCreated={created}
          onUploadProjectAttachment={upload} onUploadInitiativeAttachment={upload}/></>
    }
    render(<I18nProvider><Composer/></I18nProvider>)
    const form = attach('Update')
    fireEvent.change(form.querySelector('input[type=file]')!, { target: { files: [files[0]] } })
    await act(async () => { fireEvent.click(screen.getByText('Post update')) })
    expect(upload).toHaveBeenCalledOnce()
    if (reopen) {
      fireEvent.click(screen.getByLabelText('Close dialog'))
      fireEvent.click(screen.getByText('Reopen'))
    }
    const next = screen.getByLabelText('Update')
    fireEvent.change(next, { target: { value: 'Next update' } })
    await act(async () => { finish() })
    expect(created).toHaveBeenCalledOnce()
    expect(screen.getByLabelText('Update')).toHaveValue('Next update')
    expect(screen.queryByText('one.txt')).toBeNull()
    expect(screen.getByText('Post update')).toBeEnabled()
  },
)

it('keeps a failed Pulse post editable', () => submitUpdate('project', 'post failure'))

it.each(['activity', 'project', 'initiative'])('finishes %s after an attachment fails', path => submitUpdate(path, 'failure'))

it('updates the list and reloads Pulse after the same viewer signs back in', () => submitUpdate('project', 'renewal'))

it.each(['customer', 'embedded'].flatMap(form => [...(form === 'customer' ? ['issue'] : []), ...stages, 'edit'].map(stage => ({ form, stage }))))(
  'scopes $form requests during $stage', async ({ form, stage }) => {
    history.replaceState(null, '', '/workspace/customers')
    const customer = { id: 'c1', name: 'Acme' } as Customer
    const data = makeBootstrap({ customers: [customer] })
    const saved = vi.fn()
    const close = vi.fn()
    const requests: string[] = []
    const uploads: string[] = []
    const detail = form === 'customer'
    const request = stage === 'edit' ? { id: 'request', customerId: customer.id, body: 'Original' } as CustomerRequest : undefined
    vi.stubGlobal('fetch', async (url: string, init: RequestInit) => {
      const key = new Headers(init.headers).get('X-Workspace-Key') ?? ''
      if (url === '/api/issue-records') {
        if (stage === 'issue') clearSessionCaches(viewer.id)
        if (stage === 'workspace') history.replaceState(null, '', '/other/my-issues')
        return Response.json(makeIssue())
      }
      if (url === (request ? '/api/customer-requests/request' : '/api/customer-requests')) {
        requests.push(key)
        if (requests.length === 1 && (stage === 'create' || stage === 'edit')) clearSessionCaches(viewer.id)
        if (stage === 'workspace') history.replaceState(null, '', '/other/my-issues')
        return Response.json({ id: 'request' })
      }
      if (url === '/api/customer-requests/request/attachments') {
        // The customer page starts both uploads together.
        if (detail) await Promise.resolve()
        recordUpload(uploads, key, stage)
        return Response.json({ id: String(uploads.length) })
      }
      return Response.json([])
    })
    render(<I18nProvider><TooltipProvider>{detail
      ? <CustomerNeedComposer data={data} mode={request ? 'edit' : 'customer'} request={request} customer={customer} onClose={close} onSaved={saved}/>
      : <EmbeddedCustomerNeedForm data={data} host="issuePage" issueId="issue-1" customer={customer} request={request} onCreated={saved} onSaved={saved}/>
    }</TooltipProvider></I18nProvider>)
    const composer = attach('Request')
    await act(async () => { fireEvent.submit(composer) })
    expect.soft(requests).toEqual(stage === 'issue' ? [] : ['workspace'])
    expect.soft(uploads).toEqual(['issue', 'create', 'edit'].includes(stage) ? [] : !detail && stage === 'upload' ? ['workspace'] : ['workspace', 'workspace'])
    expect(saved).toHaveBeenCalledTimes(stage === 'workspace' ? 1 : 0)
    if (detail && (stage === 'create' || stage === 'edit')) {
      // A retry can finish just before the deferred list refresh loses its session.
      close.mockImplementationOnce(() => clearSessionCaches(viewer.id))
      await act(async () => { fireEvent.submit(composer) })
      expect(close).toHaveBeenCalledOnce()
      expect(saved).not.toHaveBeenCalled()
    }
  },
)

it.each(['customer', 'embedded'])('retries only missing %s request steps', async form => {
  const customer = { id: 'c1', name: 'Acme' } as Customer
  const data = makeBootstrap({ customers: [customer] })
  const saved = vi.fn()
  const issue = vi.fn(() => Response.json(makeIssue()))
  const create = vi.fn(() => Response.json({ id: 'confirmed', body: 'Submitted', attachments: [] }))
  const uploads: string[] = []
  const detail = form === 'customer'
  if (detail) create.mockImplementationOnce(() => Response.json({}, { status: 409 }))
  vi.stubGlobal('fetch', async (url: string, init: RequestInit) => {
    if (url === '/api/issue-records') return issue()
    if (url === '/api/customer-requests') return create()
    if (url === '/api/customer-requests/confirmed/attachments') {
      const file = (init.body as FormData).get('file') as File
      uploads.push(file.name)
      if (uploads.length === 2) return Response.json({}, { status: 413 })
      return Response.json({ id: file.name })
    }
    return Response.json([])
  })
  render(<I18nProvider><TooltipProvider>{detail
    ? <CustomerNeedComposer data={data} customer={customer} mode="customer" onClose={vi.fn()} onSaved={saved}/>
    : <EmbeddedCustomerNeedForm data={data} host="issuePage" customer={customer} issueId="issue-1" onCreated={saved}/>
  }</TooltipProvider></I18nProvider>)
  const composer = attach('Request')
  const submit = () => act(async () => { fireEvent.submit(composer) })
  if (detail) {
    await submit()
    expect(issue).toHaveBeenCalledOnce()
    expect(uploads).toEqual([])
  }
  await submit()
  expect(saved).not.toHaveBeenCalled()
  expect(uploads).toEqual(['one.txt', 'two.txt'])
  await submit()
  expect.soft(issue).toHaveBeenCalledTimes(detail ? 1 : 0)
  expect.soft(create).toHaveBeenCalledTimes(detail ? 2 : 1)
  expect.soft(uploads).toEqual(['one.txt', 'two.txt', 'two.txt'])
  expect(saved).toHaveBeenCalledOnce()
  if (!detail) expect(saved.mock.calls[0][0].attachments).toEqual([{ id: 'one.txt' }, { id: 'two.txt' }])
})

it('locks the confirmed request target during upload retries', async () => {
  const customer = { id: 'c1', name: 'Acme' } as Customer
  const issue = makeIssue()
  const saved = vi.fn()
  const createIssue = vi.fn(() => Response.json(issue))
  const upload = vi.fn(() => Response.json({})).mockImplementationOnce(() => Response.json({}, { status: 413 }))
  vi.stubGlobal('fetch', async (url: string) => {
    if (url === '/api/issue-records') return createIssue()
    if (url === '/api/customer-requests') return Response.json({ id: 'confirmed', body: 'Submitted', issueId: issue.id })
    if (url === '/api/customer-requests/confirmed/attachments') return upload()
    return Response.json([])
  })
  render(<I18nProvider><TooltipProvider><CustomerNeedComposer data={makeBootstrap({ customers: [customer] })} customer={customer} mode="customer" onClose={vi.fn()} onSaved={saved}/></TooltipProvider></I18nProvider>)
  const composer = attach('Request')
  const picker = screen.getByRole('button', { name: 'Search issues or projects…' })
  expect(picker).toBeEnabled()
  await act(async () => { fireEvent.submit(composer) })
  expect(saved).not.toHaveBeenCalled()
  expect(picker).toHaveTextContent(issue.identifier)
  expect(picker).toBeDisabled()
  await act(async () => { fireEvent.submit(composer) })
  expect(createIssue).toHaveBeenCalledOnce()
  expect(saved).toHaveBeenCalledWith([issue.id])
})

it('uploads request edits before closing', async () => {
  const customer = { id: 'c1', name: 'Acme' } as Customer
  const data = makeBootstrap({ customers: [customer] })
  const request = { id: 'existing', customerId: customer.id, body: 'Original' } as CustomerRequest
  const saved = vi.fn()
  const close = vi.fn()
  const calls: string[] = []
  let finish!: () => void
  const pending = new Promise<void>(resolve => { finish = resolve })
  vi.stubGlobal('fetch', async (url: string, init: RequestInit) => {
    if (url === '/api/customer-requests/existing' && init.method === 'PATCH') {
      calls.push('edit')
      return Response.json({ ...request, body: 'Submitted' })
    }
    if (url === '/api/customer-requests/existing/attachments') {
      const file = (init.body as FormData).get('file') as File
      calls.push(file.name)
      if (file.name === 'two.txt') {
        await pending
        if (calls.filter(name => name === file.name).length === 1) return Response.json({}, { status: 413 })
      }
      return Response.json({ id: file.name })
    }
    return Response.json([])
  })
  render(<I18nProvider><TooltipProvider>
    <CustomerNeedComposer data={data} customer={customer} mode="edit" request={request} onClose={close} onSaved={saved}/>
  </TooltipProvider></I18nProvider>)
  const composer = attach('Request')
  await act(async () => { fireEvent.submit(composer) })
  expect(calls).toEqual(['edit', 'one.txt', 'two.txt'])
  expect(close).not.toHaveBeenCalled()
  await act(async () => { finish() })
  expect(close).not.toHaveBeenCalled()
  expect(saved).not.toHaveBeenCalled()
  await act(async () => { fireEvent.submit(composer) })
  expect(calls).toEqual(['edit', 'one.txt', 'two.txt', 'two.txt'])
  expect(close).toHaveBeenCalledOnce()
  expect(saved).toHaveBeenCalledOnce()
})
