import { act, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { Suspense } from 'react'
import { createBrowserRouter, createMemoryRouter, Link, MemoryRouter, RouterProvider, useBlocker, useLocation, useNavigate } from 'react-router-dom'
import { afterEach, expect, it, vi } from 'vitest'
import App from './App'
import { CommandMenu } from '@/components/command/command-menu'
import { openCommandMenu } from '@/components/command/command-context'
import { mentionFixture } from '@/components/editor/mentions/mention-fixtures'
import { DESKTOP_LAYOUT_QUERY } from '@/lib/layout-breakpoints'
import * as streams from '@/lib/agent-stream'
import * as api from '@/lib/api'
import { CustomerDialog } from '@/components/customer-detail/customer-dialog'
import { toast } from '@/lib/toast'
import { stubEditorDom } from '@/components/settings/mention-field-test-kit'
import { CreateIssueDialog, type CreateIssueDialogProps } from '@/components/create-issue/create-issue-dialog'
import { clearSessionCaches } from '@/lib/session-cache-registry'
import { issueDraftPrefix } from '@/lib/composer-drafts'
import { createIssueInline } from '@/components/editor/selection-issue'
import { I18nProvider } from '@/i18n/i18n'
import { projectsPath } from '@/lib/app-routes'
import { toastIssueCreatedInPlace } from '@/lib/created-toasts'
import { clearStoredNavigation } from '@/lib/navigation-cache'
import { makeBootstrap, makeIssue, teammate, viewer } from '@/test/fixtures'
import type { BootstrapData, Issue } from '@/types/flow'

vi.mock('@/lib/created-toasts', () => ({ toastIssueCreatedInPlace: vi.fn(), toastIssueCreated: vi.fn() }))
vi.mock('@/hooks/use-workspace-realtime', () => ({ useWorkspaceRealtime: () => ({ connected: false, presence: [] }) }))
vi.mock('@/components/layout/sidebar', async original => ({
  ...await original<typeof import('@/components/layout/sidebar')>(),
  Sidebar: ({ data }: { data: BootstrapData }) => <aside>
    <Link to="/other/my-issues">Switch workspace</Link>
    <Link to="/auth/token">Switch account</Link>
    <output>{useLocation().pathname} {data.workspace.id} {data.viewer.id}</output>
    <div data-testid="records">{JSON.stringify([data.issues, data.activities, data.labels, data.customers])}</div>
  </aside>,
}))

let realComposer = false
let customerCommands = false
let guardSettings = false
type ChatPanel = typeof import('@/components/agent/agent-chat-panel').AgentChatPanel
let RealChat: ChatPanel | undefined
function GuardedSettings() {
  const blocker = useBlocker(({ nextLocation }) => !nextLocation.search)
  return blocker.state === 'blocked' ? <button onClick={blocker.reset}>Keep editing</button> : <Link to="/workspace/my-issues?leave=1">Leave settings</Link>
}
type MenuProps = React.ComponentProps<typeof import('@/lib/route-pages').CommandMenu>
let DeferredMenu: React.ComponentType<MenuProps> | undefined
const input = { title: 'Created', description: '', stateId: 'started', priority: 1, labelIds: [], attachments: [] as File[] }
const file = new File(['Note'], 'note.txt')
const attached = { ...input, attachments: [file] }
const pair = { ...input, attachments: [file, new File(['Second'], 'second.txt')] }
const created = vi.fn()
type CreateChild = (fields: typeof input) => Promise<void>
type Page = { data: BootstrapData }
// The command menu imports route preloading through the workspace menu. Resolve it outside this mock.
vi.mock('@/lib/route-pages', () => {
  const page = Object.assign(() => null, { preload: async () => {} })
  return {
    CreateIssueDialog: Object.assign((props: CreateIssueDialogProps) => {
      if (realComposer) return <CreateIssueDialog {...props}/>
      const { open, initialContext, onCreate, onUpload } = props
      return open ? <div role="dialog">{initialContext?.title}
        <button onClick={async () => onUpload?.((await onCreate(input)).id, file)}>Attach issue</button>
      </div> : null
    }, { preload: page.preload }),
    AgentChatPanel: (props: React.ComponentProps<ChatPanel>) => RealChat ? <RealChat {...props}/> : props.open ? <aside>New chat</aside> : null,
    AuthPage: () => <Link to="/auth/token">Continue</Link>,
    WorkspaceSearchPage: page, ProjectDetailPage: page, CycleDetailPage: page, BulkActionBar: page, SettingsPage: () => guardSettings ? <GuardedSettings/> : <main>Preferences</main>,
    ProjectsPage: Object.assign(({ createOnMount, onCloseCreate }: { createOnMount: boolean; onCloseCreate: () => void }) =>
      createOnMount ? <button onClick={onCloseCreate}>Close New project</button> : null, { preload: page.preload }),
    CommandMenu: (props: MenuProps) => DeferredMenu ? <DeferredMenu {...props}/> : customerCommands ? <>
      <button onClick={() => { props.onOpenChange(false); props.onNavigateCustomers() }}>Customer command</button>
      <button onClick={() => { props.onOpenChange(false); props.onCreateIssue() }}>Issue command</button>
    </> : <CommandMenu {...props}/>,
    AuthTokenPage: ({ onAuthenticated }: { onAuthenticated: (session: { user: typeof viewer }, path: string) => void }) =>
      <button onClick={() => onAuthenticated({ user: teammate }, '/workspace/my-issues')}>Sign in</button>,
    DetailPane: Object.assign(({ onCreateSubIssue, onCreateLabel }: { onCreateSubIssue: CreateChild; onCreateLabel: (name: string) => Promise<unknown> }) => <>
      <button onClick={() => onCreateSubIssue(input)}>Child</button>
      <button onClick={() => onCreateSubIssue(attached)}>Attach</button>
      <button onClick={() => onCreateSubIssue(pair).then(created)}>Attach pair</button>
      <button onClick={() => onCreateLabel(input.title)}>Label</button>
    </>, { preload: page.preload }),
    MyIssuesPage: ({ data, renderIssuePreview }: Page & { renderIssuePreview: (issue: Issue, close: () => void) => React.ReactNode }) => <>
      <button onClick={() => createIssueInline({ ...input, teamId: data.teams[0].id })}>Inline</button>
      {renderIssuePreview(data.issues[0], vi.fn())}
    </>,
    InboxAppPage: ({ data, onCreateSubIssue }: Page & { onCreateSubIssue: (issue: Issue, fields: typeof input) => Promise<void> }) =>
      <>
        <button onClick={() => onCreateSubIssue(data.issues[0], input)}>Child</button>
        <button onClick={() => onCreateSubIssue(data.issues[0], attached)}>Attach</button>
        <button onClick={() => onCreateSubIssue(data.issues[0], pair).then(created)}>Attach pair</button>
      </>,
    WorkspaceDirectoryPage: ({ customerOnOpen, onCloseCreate, onCreateCustomer }: { customerOnOpen: boolean; onCloseCreate: () => void; onCreateCustomer: (fields: { name: string }) => Promise<void> }) =>
      customerOnOpen ? <CustomerDialog open users={[viewer]} onSubmit={vi.fn()} onOpenChange={onCloseCreate}/> :
      <button onClick={() => onCreateCustomer({ name: input.title })}>Customer</button>,
  }
})

afterEach(() => {
  vi.unstubAllGlobals()
  vi.clearAllMocks()
  clearStoredNavigation()
  localStorage.clear()
})

const cases = [
  ['issue/TST-1/test-issue', 'Child', 'issue-records'],
  ['my-issues', 'Inline', 'issue-records'],
  ['issue/TST-1/test-issue', 'Label', 'labels'],
  ['my-issues', 'Child', 'issue-records'],
  ['inbox', 'Child', 'issue-records'],
  ['customers', 'Customer', 'customers'],
] as const

it.each(cases.flatMap(([path, action, api]) => ['workspace', 'account', 'none'].map(change => ({ path, action, api, change }))))(
  'applies $action from $path in its original workspace and account (switch $change)', async ({ path, action, api, change }) => {
    const first = makeBootstrap({ issueCollectionPaged: true, userSettings: {}, customers: [], comments: {} })
    const other = { ...first.workspace, id: 'workspace-2', urlKey: 'other' }
    let user = viewer
    let finish!: () => void
    const pending = new Promise<void>(resolve => { finish = resolve })
    const create = vi.fn(async () => {
      await pending
      return Response.json(api === 'issue-records' ? makeIssue({ id: 'new-record', title: input.title }) : { id: 'new-record', name: input.title })
    })
    vi.stubGlobal('fetch', async (url: string, init: RequestInit) => {
      if (url === '/api/auth/session') return Response.json({ user })
      if (url === '/api/account/bootstrap') return Response.json({ viewer: user, workspaces: [first.workspace, other].map(workspace => ({ workspace })) })
      if (url === '/api/issue-records/bootstrap') {
        const workspace = new Headers(init.headers).get('X-Workspace-Key') === 'other' ? other : first.workspace
        return Response.json({ ...first, workspace, viewer: user })
      }
      if (url === '/api/issue-records/TST-1' || url === '/api/issue-records/issue-1') return Response.json(first.issues[0])
      if (url === '/api/' + api && init.method === 'POST') return create()
      return Response.json([])
    })
    const click = (name: string) => act(async () => { fireEvent.click(screen.getByText(name)) })
    await act(async () => { render(<MemoryRouter initialEntries={['/workspace/' + path]}><I18nProvider><App/></I18nProvider></MemoryRouter>) })
    await click(action)
    expect(create).toHaveBeenCalledOnce()
    if (change !== 'none') await click('Switch ' + change)
    if (change === 'account') {
      user = teammate
      await click('Sign in')
    }
    const scope = screen.getByRole('status').textContent
    expect(scope).toContain((change === 'workspace' ? other : first.workspace).id + ' ' + user.id)
    const records = () => screen.getByTestId('records').textContent
    const before = records()
    await act(async () => { finish() })
    expect(screen.getByRole('status').textContent).toBe(scope)
    expect.soft(toastIssueCreatedInPlace).toHaveBeenCalledTimes(action === 'Inline' && change === 'none' ? 1 : 0)
    if (change === 'none') expect(records()).toContain('new-record')
    else expect(records()).toBe(before)
  },
)

it('clears issue prefill on workspace Back', async () => {
  const data = makeBootstrap({ userSettings: {}, comments: {} })
  const other = { ...data.workspace, id: 'workspace-2', urlKey: 'other' }
  vi.stubGlobal('fetch', async (url: string, init: RequestInit) => {
    if (url === '/api/auth/session') return Response.json({ user: viewer })
    if (url === '/api/account/bootstrap') return Response.json({ viewer, workspaces: [data.workspace, other].map(workspace => ({ workspace })) })
    if (url === '/api/issue-records/bootstrap') return Response.json({ ...data, workspace: new Headers(init.headers).get('X-Workspace-Key') === 'other' ? other : data.workspace })
    return Response.json([])
  })
  function Back() {
    const navigate = useNavigate()
    return <button onClick={() => navigate(-1)}>Go back</button>
  }
  await act(async () => { render(<MemoryRouter initialEntries={['/other/my-issues', '/workspace/my-issues']}><Back/><I18nProvider><App/></I18nProvider></MemoryRouter>) })
  const select = (text: string) => act(async () => {
    window.dispatchEvent(new CustomEvent('flow-create-issue-from-selection', { detail: { text, teamId: data.teams[0].id } }))
  })
  await select('First selection')
  expect(screen.getByRole('dialog')).toHaveTextContent('First selection')
  await act(async () => { fireEvent.click(screen.getByText('Go back')) })
  expect(screen.getByRole('status')).toHaveTextContent(other.id)
  expect(screen.queryByRole('dialog')).toBeNull()
  await select('Second selection')
  expect(screen.getByRole('dialog')).toHaveTextContent('Second selection')
})

it('clears issue prefill on peer logout', async () => {
  let user = viewer
  const data = makeBootstrap({ userSettings: {}, comments: {} })
  vi.stubGlobal('fetch', async (url: string) => {
    if (url === '/api/auth/session') return Response.json({ user })
    if (url === '/api/account/bootstrap') return Response.json({ viewer: user, workspaces: [{ workspace: data.workspace }] })
    if (url === '/api/issue-records/bootstrap') return Response.json({ ...data, viewer: user })
    return Response.json([])
  })
  const select = (text: string) => act(async () => {
    window.dispatchEvent(new CustomEvent('flow-create-issue-from-selection', { detail: { text, teamId: data.teams[0].id } }))
  })
  await act(async () => { render(<MemoryRouter initialEntries={['/workspace/my-issues']}><I18nProvider><App/></I18nProvider></MemoryRouter>) })
  await select('First selection')
  expect(screen.getByRole('dialog')).toHaveTextContent('First selection')
  await act(async () => { window.dispatchEvent(new StorageEvent('storage', { key: 'flow:local-store:session-ended', newValue: 'end' })) })
  user = teammate
  await act(async () => { fireEvent.click(screen.getByText('Continue')) })
  await act(async () => { fireEvent.click(screen.getByText('Sign in')) })
  expect(screen.getByRole('status')).toHaveTextContent(teammate.id)
  expect(screen.queryByRole('dialog')).toBeNull()
  await select('Second selection')
  expect(screen.getByRole('dialog')).toHaveTextContent('Second selection')
})

const childPaths = ['issue/TST-1/test-issue', 'inbox', 'my-issues']
it.each([
  ...[...childPaths, 'dialog'].map(path => ({ path, change: 'workspace' })),
  ...childPaths.flatMap(path => ['create', 'upload'].map(change => ({ path, change }))),
])('scopes attachments on $path during $change', async ({ path, change }) => {
  const data = makeBootstrap({ userSettings: {}, comments: {} })
  const other = { ...data.workspace, id: 'workspace-2', urlKey: 'other' }
  let finishCreate!: () => void
  let finishUpload!: () => void
  const creation = new Promise<void>(resolve => { finishCreate = resolve })
  const upload = new Promise<void>(resolve => { finishUpload = resolve })
  const sent = vi.fn()
  const create = vi.fn(async () => {
    await creation
    return Response.json(makeIssue({ id: 'child', title: input.title }))
  })
  vi.stubGlobal('fetch', async (url: string, init: RequestInit) => {
    const key = new Headers(init.headers).get('X-Workspace-Key')
    if (url === '/api/auth/session') return Response.json({ user: viewer })
    if (url === '/api/account/bootstrap') return Response.json({ viewer, workspaces: [data.workspace, other].map(workspace => ({ workspace })) })
    if (url === '/api/issue-records/bootstrap') return Response.json({ ...data, workspace: key === 'other' ? other : data.workspace })
    if (url === '/api/issue-records/TST-1' || url === '/api/issue-records/issue-1') return Response.json(data.issues[0])
    if (url === '/api/issue-records' && init.method === 'POST') return create()
    if (url === '/api/issue-records/child/attachments') {
      sent(key, (init.body as FormData).get('file'))
      await upload
      return Response.json({ id: 'attachment' })
    }
    return Response.json([])
  })
  const route = '/workspace/' + (path === 'dialog' ? 'my-issues' : path)
  const original = location.href
  try {
    history.replaceState(null, '', route)
    await act(async () => { render(<MemoryRouter initialEntries={[route]}><I18nProvider><App/></I18nProvider></MemoryRouter>) })
    if (path === 'dialog') await act(async () => {
      window.dispatchEvent(new CustomEvent('flow-create-issue-from-selection', { detail: { text: 'Note', teamId: data.teams[0].id } }))
    })
    await act(async () => { fireEvent.click(screen.getByText(path === 'dialog' ? 'Attach issue' : 'Attach')) })
    expect(create).toHaveBeenCalledOnce()
    if (change === 'workspace') {
      history.replaceState(null, '', '/other/my-issues')
      await act(async () => { fireEvent.click(screen.getByText('Switch workspace')) })
      expect(screen.getByRole('status')).toHaveTextContent(other.id)
    }
    if (change === 'create') clearSessionCaches(viewer.id)
    await act(async () => { finishCreate() })
    if (change === 'upload') clearSessionCaches(viewer.id)
    await act(async () => { finishUpload() })
    if (change === 'create') expect.soft(sent).not.toHaveBeenCalled()
    else expect(sent).toHaveBeenCalledWith('workspace', file)
    expect(screen.getByTestId('records')).not.toHaveTextContent('"child"')
  } finally { history.replaceState(null, '', original) }
})

it.each(childPaths)('keeps the child after a failed upload on %s', async path => {
  const data = makeBootstrap({ userSettings: {}, comments: {} })
  const create = vi.fn(() => Response.json(makeIssue({ id: 'child', title: input.title, parentId: 'issue-1' })))
  const error = vi.spyOn(toast, 'error')
  vi.stubGlobal('fetch', async (url: string, init: RequestInit) => {
    if (url === '/api/auth/session') return Response.json({ user: viewer })
    if (url === '/api/account/bootstrap') return Response.json({ viewer, workspaces: [{ workspace: data.workspace }] })
    if (url === '/api/issue-records/bootstrap') return Response.json(data)
    if (url === '/api/issue-records/TST-1' || url === '/api/issue-records/issue-1') return Response.json(create.mock.calls.length ? { ...data.issues[0], subIssueIds: ['child'] } : data.issues[0])
    if (url === '/api/issue-records' && init.method === 'POST') return create()
    if (url === '/api/issue-records/child/attachments') {
      const sent = (init.body as FormData).get('file') as File
      return sent.name === file.name ? Response.json({}, { status: 413 }) : Response.json({ id: 'uploaded' })
    }
    return Response.json([])
  })
  try {
    await act(async () => { render(<MemoryRouter initialEntries={['/workspace/' + path]}><I18nProvider><App/></I18nProvider></MemoryRouter>) })
    await act(async () => { fireEvent.click(screen.getByText('Attach pair')) })
    expect(create).toHaveBeenCalledOnce()
    expect(created).toHaveBeenCalledOnce()
    const [issues] = JSON.parse(screen.getByTestId('records').textContent!) as [Issue[]]
    expect(issues.find(issue => issue.id === 'child')?.attachments).toEqual([{ id: 'uploaded' }])
    expect(issues.find(issue => issue.id === 'issue-1')?.subIssueIds).toEqual(['child'])
    expect(error).toHaveBeenCalledExactlyOnceWith('Issue created, but 1 attachment failed to upload')
  } finally { error.mockRestore() }
})

function settingsWorkspace(viewerRole: BootstrapData['viewerRole'] = 'member', overrides: Partial<BootstrapData> = {}) {
  const data = makeBootstrap({ viewerRole, favorites: [], userSettings: {}, comments: {}, teamMembers: [], teamSettings: {}, cycleSettings: {}, drafts: [], ...overrides })
  stubEditorDom()
  vi.stubGlobal('fetch', async (url: string) => {
    if (url === '/api/auth/session') return Response.json({ user: viewer })
    if (url === '/api/account/bootstrap') return Response.json({ viewer, workspaces: [{ workspace: data.workspace }] })
    if (url === '/api/issue-records/bootstrap') return Response.json(data)
    if (url.startsWith('/api/search?')) return Response.json({ results: [], history: [], recent: [] })
    return Response.json([])
  })
}

it.each(['metaKey', 'ctrlKey'])('closes the Settings menu on Back and accepts a fresh %s shortcut', async modifier => {
  settingsWorkspace()
  const router = createMemoryRouter([{ path: '*', element: <I18nProvider><App/></I18nProvider> }], {
    initialEntries: ['/workspace/my-issues', '/workspace/settings/account/preferences'],
  })
  await act(async () => { render(<RouterProvider router={router}/>) })
  const shortcut = () => fireEvent.keyDown(document.body, { [modifier]: true, key: 'k' })
  const menu = () => screen.queryByLabelText('Command menu', { selector: 'input' })
  shortcut()
  expect(menu()).toHaveFocus()
  expect(screen.queryByLabelText('Command context')).toBeNull()
  await act(async () => { await router.navigate(-1) })
  expect(router.state.location.pathname).toBe('/workspace/my-issues')
  expect(menu()).toBeNull()
  shortcut()
  await act(async () => { fireEvent.click(screen.getByRole('option', { name: /Go to Inbox/ })) })
  expect(screen.getByRole('status')).toHaveTextContent('/workspace/inbox')
  expect(menu()).toBeNull()
})

it('keeps a new command query typed while returning from Settings', async () => {
  settingsWorkspace()
  const original = location.href
  let finish!: () => void
  const pending = new Promise<void>(resolve => { finish = resolve })
  let returning = true
  function Route() {
    if (useLocation().pathname === '/workspace/my-issues/assigned' && returning) throw pending
    return <I18nProvider><App/></I18nProvider>
  }
  history.replaceState(null, '', '/workspace/settings/issue-labels')
  const router = createBrowserRouter([{ path: '*', element: <Route/> }])
  try {
    await act(async () => { render(<Suspense><RouterProvider router={router}/></Suspense>) })
    await act(async () => { await router.navigate('/workspace/my-issues/assigned') })
    expect(location.pathname).toBe('/workspace/my-issues/assigned')
    expect(screen.getByText('Preferences')).toBeVisible()
    fireEvent.keyDown(document.body, { ctrlKey: true, key: 'k' })
    const menu = screen.getByLabelText('Command menu', { selector: 'input' })
    fireEvent.change(menu, { target: { value: 'Create view' } })
    await act(async () => { returning = false; finish() })
    expect(screen.getByText(/^\/workspace\/my-issues\/assigned /)).toBeInTheDocument()
    expect(menu).toHaveFocus()
    expect(menu).toHaveValue('Create view')
    expect(screen.getByRole('option', { name: /^Create view…/ })).toBeVisible()
  } finally {
    router.dispose()
    history.replaceState(null, '', original)
  }
})

it.each([
  ['oc', 'Open a cycle'], ['op', 'Open project…'], ['ot', 'Open a team'], ['ou', 'Open a user'],
  ['ov', 'Open view'], ['on', 'Open initiative'], ['of', 'Open a favorite'], ['oq', 'Open customer…'],
  ['od', 'Open document…'], ['oi', 'Open issue…'], ['nr', 'Create new release…'], ['event', 'Type a command or search...'],
])('keeps the %s menu opened while the upcoming cycle loads until navigating away', async (keys, placeholder) => {
  const { cycles, releasePipelines, documents, customers, savedViews } = mentionFixture()
  settingsWorkspace('member', { cycles: [...cycles, { ...cycles[0], id: 'next', status: 'upcoming', number: 4, name: 'Cycle 4' }], releasePipelines, documents, customers, savedViews })
  const media = window.matchMedia
  vi.stubGlobal('matchMedia', (query: string) => ({ ...media(query), matches: query === DESKTOP_LAYOUT_QUERY }))
  const original = location.href
  const active = '/workspace/team/TST/cycle/active'
  const upcoming = '/workspace/team/TST/cycle/upcoming'
  let finish!: () => void
  const pending = new Promise<void>(resolve => { finish = resolve })
  let loading = true
  function Route() {
    if (useLocation().pathname === upcoming && loading) throw pending
    return <I18nProvider><App/></I18nProvider>
  }
  history.replaceState(null, '', active)
  const router = createBrowserRouter([{ path: '*', element: <Route/> }])
  const press = (key: string) => fireEvent.keyDown(document.body, { key })
  try {
    await act(async () => { render(<Suspense><RouterProvider router={router}/></Suspense>) })
    await act(async () => { press('g'); press('w') })
    expect(location.pathname).toBe(upcoming)
    const destination = history.state.key
    expect(screen.getByRole('status')).toHaveTextContent(active)
    if (keys === 'event') act(openCommandMenu)
    else for (const key of keys) press(key)
    const menu = screen.getByPlaceholderText(placeholder)
    expect(menu).toHaveFocus()
    await act(async () => { loading = false; finish() })
    expect(screen.getByText(/^\/workspace\/team\/TST\/cycle\/upcoming /)).toBeInTheDocument()
    expect(history.state.key).toBe(destination)
    expect(menu).toHaveFocus()
    if (keys === 'oc') expect(screen.getByRole('option', { name: 'Cycle 4' })).toBeVisible()
    await act(async () => { await router.navigate(active) })
    expect(screen.queryByLabelText('Command menu', { selector: 'input' })).toBeNull()
  } finally {
    router.dispose()
    history.replaceState(null, '', original)
  }
})

it('opens an issue only after the Settings navigation succeeds', async () => {
  settingsWorkspace()
  guardSettings = true
  try {
    const router = createMemoryRouter([{ path: '*', element: <I18nProvider><App/></I18nProvider> }], { initialEntries: ['/workspace/settings/skill/new'] })
    await act(async () => { render(<RouterProvider router={router}/>) })
    fireEvent.keyDown(document.body, { metaKey: true, key: 'k' })
    await act(async () => { fireEvent.click(screen.getByRole('option', { name: /Create new issue…/ })) })
    fireEvent.click(screen.getByText('Keep editing'))
    await act(async () => { fireEvent.click(screen.getByText('Leave settings')) })
    expect(screen.getByRole('status')).toHaveTextContent('/workspace/my-issues')
    expect(screen.queryByText('Attach issue')).toBeNull()
  } finally { guardSettings = false }
})

it.each(['guest', 'member'] as const)('leaves Settings search and restricted commands to their own scope for a %s', async role => {
  settingsWorkspace(role)
  await act(async () => { render(<MemoryRouter initialEntries={['/workspace/settings/account/preferences']}><I18nProvider><App/></I18nProvider></MemoryRouter>) })
  fireEvent.keyDown(document.body, { metaKey: true, key: 'k' })
  expect(screen.getByRole('option', { name: /Create new issue…/ })).toBeVisible()
  expect.soft(screen.queryAllByRole('option', { name: /Create new (project template|issue template|label)|Create a team/ })).toHaveLength(0)
  fireEvent.keyDown(document.activeElement!, { key: 'Escape' })
  expect(fireEvent.keyDown(document.body, { key: '/' })).toBe(true)
})

it('sends a Settings chat question once across navigation and a route reload', async () => {
  settingsWorkspace()
  const status = vi.spyOn(api, 'fetchAgentStatus').mockResolvedValue({ enabled: true } as Awaited<ReturnType<typeof api.fetchAgentStatus>>)
  const send = vi.spyOn(streams, 'streamNewAgentSession').mockImplementation(() => new Promise(() => {}))
  RealChat = (await import('@/components/agent/agent-chat-panel')).AgentChatPanel
  try {
    await act(async () => { render(<MemoryRouter initialEntries={['/workspace/settings/account/preferences']}>
      <Link to="/workspace/my-issues">Leave settings</Link><Link to={projectsPath('workspace')}>All projects</Link>
      <I18nProvider><App/></I18nProvider>
    </MemoryRouter>) })
    fireEvent.keyDown(document.body, { metaKey: true, key: 'k' })
    const menu = screen.getByLabelText('Command menu', { selector: 'input' })
    fireEvent.change(menu, { target: { value: 'Test question' } })
    await act(async () => { fireEvent.keyDown(menu, { key: 'Tab' }) })
    expect(send).toHaveBeenCalledOnce()
    await act(async () => { fireEvent.click(screen.getByText('Leave settings')) })
    expect.soft(send).toHaveBeenCalledOnce()
    expect(screen.getByText('Test question')).toBeVisible()
    await act(async () => { fireEvent.click(screen.getByText('All projects')) })
    expect(send).toHaveBeenCalledOnce()
  } finally { RealChat = undefined; status.mockRestore(); send.mockRestore() }
})

it.each(['Go to My issues', 'Create new issue…', 'Ask Flow'])('runs %s from the Settings command menu', async action => {
  settingsWorkspace()
  realComposer = true
  try {
    await act(async () => { render(<MemoryRouter initialEntries={['/workspace/settings/account/preferences']}><I18nProvider><App/></I18nProvider></MemoryRouter>) })
    const requests = vi.spyOn(globalThis, 'fetch')
    expect(screen.getByText('Preferences')).toBeVisible()
    fireEvent.keyDown(document.body, { metaKey: true, key: 'k' })
    expect(screen.queryByLabelText('Command menu', { selector: 'input' })).toHaveFocus()
    expect(requests).not.toHaveBeenCalled()
    expect(screen.queryByLabelText('Command context')).toBeNull()
    await act(async () => { fireEvent.click(screen.getByRole('option', { name: new RegExp(action) })) })
    expect(screen.queryByLabelText('Command menu', { selector: 'input' })).toBeNull()
    if (action === 'Go to My issues') expect(screen.getByRole('status')).toHaveTextContent('/workspace/my-issues')
    else if (action === 'Ask Flow') expect(screen.getByText('New chat')).toBeVisible()
    else expect(screen.getByLabelText('Issue title')).toBeVisible()
  } finally { realComposer = false }
})

it.each([401, 403, 404])('drops the composer on a %i Projects refusal', async status => {
  const data = makeBootstrap({ favorites: [], userSettings: {}, comments: {}, teamMembers: [], teamSettings: {}, cycleSettings: {}, drafts: [] })
  stubEditorDom()
  let refused = false
  vi.stubGlobal('fetch', async (url: string) => {
    if (url === '/api/auth/session') return Response.json({ user: viewer })
    if (url === '/api/account/bootstrap') return Response.json({ viewer, workspaces: [{ workspace: data.workspace }] })
    if (url === '/api/issue-records/bootstrap') return refused ? Response.json({}, { status }) : Response.json(data)
    return Response.json([])
  })
  realComposer = true
  try {
    await act(async () => { render(<MemoryRouter initialEntries={['/workspace/my-issues']}>
      <Link to={projectsPath(data.workspace.urlKey)}>Projects</Link><I18nProvider><App/></I18nProvider>
    </MemoryRouter>) })
    fireEvent.keyDown(document.body, { key: 'c' })
    expect(screen.getByLabelText('Issue title')).toBeVisible()
    const title = screen.getByLabelText('Issue title') as HTMLElement & { editor: import('@tiptap/core').Editor }
    act(() => { title.editor.commands.setContent('Workspace note') })
    refused = true
    await act(async () => { fireEvent.click(screen.getByText('Projects')) })
    expect(screen.queryByLabelText('Issue title')).toBeNull()
    expect(screen.queryByText('Workspace note')).toBeNull()
    expect(screen.queryByTestId('records')).toBeNull()
    expect(fireEvent.keyDown(document.body, { key: 'k', metaKey: true })).toBe(true)
  } finally { realComposer = false }
})

it.each(['Projects', 'New project'])('keeps the edited issue and attachment through a failed %s load and retry', async route => {
  const data = makeBootstrap({ favorites: [], userSettings: {}, comments: {}, teamMembers: [], teamSettings: {}, cycleSettings: {}, drafts: [] })
  stubEditorDom()
  let offline = false
  vi.stubGlobal('fetch', async (url: string, init: RequestInit) => {
    if (url === '/api/auth/session') return Response.json({ user: viewer })
    if (url === '/api/account/bootstrap') return Response.json({ viewer, workspaces: [{ workspace: data.workspace }] })
    if (url === '/api/issue-records/bootstrap') return offline ? Response.json({}, { status: 500 }) : Response.json(data)
    if (url === '/api/issue-records' && init.method === 'POST') return Response.json(makeIssue({ id: 'created', identifier: 'TST-2' }))
    if (url === '/api/issue-records/created/attachments') return Response.json({ id: 'uploaded' })
    return Response.json([])
  })
  realComposer = true
  vi.useFakeTimers()
  try {
    await act(async () => { render(<MemoryRouter initialEntries={['/workspace/my-issues']}>
      <Link to={projectsPath(data.workspace.urlKey)}>Projects</Link><I18nProvider><App/></I18nProvider>
    </MemoryRouter>) })
    if (route === 'New project') fireEvent.keyDown(document.body, { key: 'c' })
    else await act(async () => {
      window.dispatchEvent(new CustomEvent('flow-create-issue-from-selection', { detail: { text: 'Note', teamId: data.teams[0].id } }))
    })
    const title = screen.getByLabelText('Issue title') as HTMLElement & { editor: import('@tiptap/core').Editor }
    act(() => { title.editor.commands.setContent('Edited note') })
    fireEvent.change(document.querySelector<HTMLInputElement>('input[type=file]')!, { target: { files: [file] } })
    expect(screen.getByText(file.name)).toBeVisible()
    await act(async () => { await vi.dynamicImportSettled() })
    const description = screen.getByLabelText('Issue description') as typeof title
    act(() => { description.editor.commands.setContent('Edited description') })
    const requests = vi.spyOn(globalThis, 'fetch')
    offline = true
    if (route === 'New project') {
      fireEvent.keyDown(screen.getByRole('combobox', { name: /^Change priority/ }), { key: 'k', metaKey: true })
      await act(async () => { fireEvent.click(screen.getByRole('option', { name: /Create new project…/ })) })
    } else await act(async () => { fireEvent.click(screen.getByText('Projects')) })
    for (let attempt = 0; attempt < 2; attempt++) await act(async () => { await vi.advanceTimersByTimeAsync(400) })
    expect(screen.getByText('Unable to load workspace')).toBeVisible()
    const retry = screen.getByRole('button', { name: 'Retry' })
    retry.focus()
    expect(screen.queryByRole('dialog')).toBeNull()
    expect(screen.queryByLabelText('Issue title')).toBeNull()
    if (route === 'Projects') {
      expect.soft(fireEvent.keyDown(retry, { key: 'k', metaKey: true })).toBe(true)
      fireEvent.keyDown(retry, { key: 'Enter', metaKey: true })
    }
    await act(async () => { await vi.advanceTimersByTimeAsync(300) })
    expect(retry).toHaveFocus()
    offline = false
    await act(async () => { fireEvent.click(screen.getByRole('button', { name: 'Retry' })) })
    expect(screen.queryByText('Unable to load workspace')).toBeNull()
    expect(screen.queryByLabelText('Command menu', { selector: 'input' })).toBeNull()
    expect(requests.mock.calls.filter(([url]) => url === '/api/issue-records/bootstrap')).toHaveLength(4)
    if (route === 'New project') {
      expect(screen.queryByLabelText('Issue title')).toBeNull()
      await act(async () => { fireEvent.click(screen.getByRole('button', { name: 'Close New project' })) })
    }
    expect(screen.getByLabelText('Issue description')).toHaveTextContent('Edited description')
    expect.soft(screen.getByLabelText('Issue title')).toHaveTextContent('Edited note')
    expect(screen.queryByText(file.name)).toBeVisible()
    await act(async () => { fireEvent.click(screen.getByRole('button', { name: 'Create issue' })) })
    const creates = requests.mock.calls.filter(([url, init]) => url === '/api/issue-records' && init?.method === 'POST')
    expect(creates).toHaveLength(1)
    expect(JSON.parse(String(creates[0][1]?.body))).toMatchObject({ title: 'Edited note', description: 'Edited description' })
    const uploads = requests.mock.calls.filter(([url]) => url === '/api/issue-records/created/attachments')
    expect(uploads).toHaveLength(1)
    const body = uploads[0][1]?.body
    expect(body).toBeInstanceOf(FormData)
    expect((body as FormData).get('file')).toBe(file)
    expect(Object.keys(localStorage).filter(key => key.startsWith(issueDraftPrefix(viewer.id, data.workspace.id)))).toEqual([])
  } finally { realComposer = false; vi.useRealTimers() }
})

it('shows upload details with Create more', async () => {
  const data = makeBootstrap({ userSettings: {}, comments: {}, teamMembers: [], teamSettings: {}, cycleSettings: {}, drafts: [] })
  const error = vi.spyOn(toast, 'error')
  stubEditorDom()
  vi.stubGlobal('fetch', async (url: string, init: RequestInit) => {
    if (url === '/api/auth/session') return Response.json({ user: viewer })
    if (url === '/api/account/bootstrap') return Response.json({ viewer, workspaces: [{ workspace: data.workspace }] })
    if (url === '/api/issue-records/bootstrap') return Response.json(data)
    if (url === '/api/issue-records' && init.method === 'POST') return Response.json(makeIssue({ id: 'created' }))
    if (url === '/api/issue-records/created/attachments') return Response.json({ error: 'File too large' }, { status: 413 })
    return Response.json([])
  })
  realComposer = true
  try {
    await act(async () => { render(<MemoryRouter initialEntries={['/workspace/my-issues']}><I18nProvider><App/></I18nProvider></MemoryRouter>) })
    await act(async () => {
      window.dispatchEvent(new CustomEvent('flow-create-issue-from-selection', { detail: { text: 'Note', teamId: data.teams[0].id } }))
    })
    fireEvent.change(document.querySelector<HTMLInputElement>('input[type=file]')!, { target: { files: [file] } })
    fireEvent.click(screen.getByRole('checkbox', { name: 'Create more' }))
    await act(async () => { fireEvent.click(screen.getByRole('button', { name: 'Create issue' })) })
    expect.soft(error).toHaveBeenCalledExactlyOnceWith('Could not upload attachment', { description: 'File too large' })
    expect(screen.queryByRole('alert')).toHaveTextContent('Issue created, but 1 attachment failed to upload')
  } finally { realComposer = false; error.mockRestore() }
})

async function openIssueWorkspace(record?: Promise<Issue>) {
  stubEditorDom()
  const data = makeBootstrap({ userSettings: {}, comments: {}, teamMembers: [], teamSettings: {}, cycleSettings: {}, drafts: [] })
  if (record) data.issues = []
  vi.stubGlobal('fetch', async (url: string) => {
    if (url === '/api/auth/session') return Response.json({ user: viewer })
    if (url === '/api/account/bootstrap') return Response.json({ viewer, workspaces: [{ workspace: data.workspace }] })
    if (url === '/api/issue-records/bootstrap') return Response.json(data)
    if (record && url === '/api/issue-records/TST-1') return Response.json(await record)
    return Response.json([])
  })
  const path = record ? '/workspace/issue/TST-1' : '/workspace/my-issues'
  await act(async () => { render(<MemoryRouter initialEntries={[path]}><I18nProvider><App/></I18nProvider></MemoryRouter>) })
}

it('keeps commands above the issue draft when the issue title arrives and updates the URL', async () => {
  let finish!: (issue: Issue) => void
  const record = new Promise<Issue>(resolve => { finish = resolve })
  const original = location.href
  realComposer = true
  try {
    history.replaceState(null, '', '/workspace/issue/TST-1')
    await openIssueWorkspace(record)
    await act(async () => { window.dispatchEvent(new CustomEvent('flow-create-issue-from-selection', { detail: { text: 'Keep my text', teamId: 'team-1' } })) })
    const title = screen.getByRole('textbox', { name: 'Issue title' })
    await waitFor(() => expect(title).toHaveFocus())
    const priority = screen.getByRole('combobox', { name: /^Change priority/ })
    act(() => priority.focus())
    fireEvent.keyDown(priority, { key: 'k', metaKey: true })
    const menu = screen.getByLabelText('Command menu', { selector: 'input' })
    expect(menu).toHaveFocus()
    await act(async () => { finish(makeIssue()) })
    expect(screen.getByText(/^\/workspace\/issue\/TST-1\/test-issue /)).toBeInTheDocument()
    expect(menu).toHaveFocus()
    fireEvent.keyDown(menu, { key: 'Escape' })
    await waitFor(() => expect(priority).toHaveFocus())
    expect(title).toHaveTextContent('Keep my text')
  } finally { realComposer = false; history.replaceState(null, '', original) }
})

it('focuses an issue opened over a customer and returns to each draft in order', async () => {
  realComposer = true
  customerCommands = true
  try {
    await openIssueWorkspace()
    const command = async (target: HTMLElement, name: string) => {
      fireEvent.keyDown(target, { key: 'k', metaKey: true })
      await act(async () => { fireEvent.click(screen.getByText(name)) })
    }
    await act(async () => { window.dispatchEvent(new CustomEvent('flow-create-issue-from-selection', { detail: { text: 'First issue', teamId: 'team-1' } })) })
    const priority = screen.getByRole('combobox', { name: /^Change priority/ })
    await command(priority, 'Customer command')
    const name = screen.getByPlaceholderText('Customer name')
    fireEvent.change(name, { target: { value: 'Keep this customer' } })
    await command(screen.getByText('Cancel'), 'Issue command')
    const title = screen.getByRole('textbox', { name: 'Issue title' })
    await waitFor(() => expect(title).toHaveFocus())
    expect(title).toHaveTextContent(/^$/)
    fireEvent.keyDown(title, { key: 'Escape' })
    await waitFor(() => expect(screen.queryByRole('dialog', { name: 'New issue' })).toBeNull())
    expect(name).toHaveValue('Keep this customer')
    fireEvent.keyDown(name, { key: 'Escape' })
    expect(await screen.findByRole('textbox', { name: 'Issue title' })).toHaveTextContent('First issue')
  } finally { realComposer = false; customerCommands = false }
})

it('cancels the pending command menu on Escape and reuses the loaded menu on the next opening', async () => {
  let finish!: () => void
  const chunk = new Promise<void>(resolve => { finish = resolve })
  const load = vi.fn(async () => { await chunk; return { CommandMenu: () => <div className="command-dialog">Loaded commands</div> } })
  vi.doMock('@/components/command/command-menu', load)
  const { CommandMenu: Menu } = await vi.importActual<typeof import('@/lib/route-pages')>('@/lib/route-pages')
  DeferredMenu = Menu
  try {
    await openIssueWorkspace()
    const open = () => fireEvent.keyDown(document.body, { key: 'k', metaKey: true })
    open()
    await waitFor(() => expect(load).toHaveBeenCalledOnce())
    fireEvent.keyDown(document.body, { key: 'Escape' })
    await act(async () => { finish(); await Menu.preload() })
    expect(screen.queryByText('Loaded commands')).toBeNull()
    open()
    expect(screen.getByText('Loaded commands')).toBeVisible()
    expect(load).toHaveBeenCalledOnce()
  } finally { DeferredMenu = undefined; vi.doUnmock('@/components/command/command-menu') }
})

it('keeps the front issue and its file when a suspended issue finishes saving', async () => {
  realComposer = true
  customerCommands = true
  try {
    await openIssueWorkspace()
    let finish!: (issue: Issue) => void
    const create = vi.spyOn(api, 'createIssue').mockReturnValueOnce(new Promise(resolve => { finish = resolve }))
    await act(async () => { window.dispatchEvent(new CustomEvent('flow-create-issue-from-selection', { detail: { text: 'Earlier issue', teamId: 'team-1' } })) })
    fireEvent.click(screen.getByRole('button', { name: 'Create issue' }))
    expect(create).toHaveBeenCalledOnce()
    fireEvent.keyDown(screen.getByRole('combobox', { name: /^Change priority/ }), { key: 'k', metaKey: true })
    await act(async () => { fireEvent.click(screen.getByText('Issue command')) })
    const title = screen.getByLabelText('Issue title') as HTMLElement & { editor: import('@tiptap/core').Editor }
    act(() => { title.editor.commands.setContent('Next issue') })
    fireEvent.change(document.querySelector<HTMLInputElement>('input[type=file]')!, { target: { files: [file] } })
    expect(screen.getByText(file.name)).toBeVisible()
    await act(async () => finish(makeIssue({ id: 'earlier', identifier: 'TST-5', title: 'Earlier issue' })))
    expect(screen.queryByLabelText('Issue title')).toHaveTextContent('Next issue')
    expect(screen.getByText(file.name)).toBeVisible()
    fireEvent.keyDown(title, { key: 'Escape' })
    await act(async () => { fireEvent.click(screen.getByRole('button', { name: 'Discard' })) })
    await waitFor(() => expect(screen.queryByLabelText('Issue title')).toBeNull())
    expect(screen.queryByText('Earlier issue', { selector: '[contenteditable]' })).toBeNull()
  } finally { realComposer = false; customerCommands = false; vi.restoreAllMocks() }
})
