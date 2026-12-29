import { ApiError } from '@/lib/api-client'
import * as attachments from '@/components/agent/agent-attachments'
import { logoutAccount } from '@/lib/api'
import { announceSessionChange, invalidateLocalStoreResponse, onLocalStoreSessionEnd } from '@/lib/local-store-db'
import { readQueuedMessages, writeQueuedMessages } from './coding-session-stream-model'
import { clearSessionCaches } from '@/lib/session-cache-registry'
import { act, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, beforeEach, describe, expect, it, onTestFinished, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { registerLightboxOpener } from '@/components/editor/lightbox-bridge'
import { makeBootstrap, teammate, viewer } from '@/test/fixtures'
import * as api from '@/lib/coding-sessions-api'
import { AgentRichText } from '@/components/agent/agent-rich-text'
import { AGENT_TASK_ACTIVITY_EVENT, getApplicationTask, type ApplicationActivity, type ApplicationTask } from '@/lib/application-agents'
import type { BootstrapData } from '@/types/flow'
import type { CodingSession } from '@/types/coding-sessions'
import { CodingActionRow } from './coding-session-stream'
import { CodingSessionConversation } from './coding-session-conversation'
import { makeSession } from './coding-session-test-fixtures'

vi.mock('@/lib/coding-sessions-api', () => ({
  promptCodingSession: vi.fn(), stopCodingSession: vi.fn(), restartCodingSession: vi.fn(), approveCodingSession: vi.fn(),
  fetchGitHubApp: vi.fn(async () => ({ configured: true, hostName: 'github.com', installations: [] })), startGitHubAppAuthorization: vi.fn(),
  fetchCodingSessionArtifacts: vi.fn(async () => []),
}))
vi.mock('@/lib/application-agents', async original => ({ ...await original<typeof import('@/lib/application-agents')>(), getApplicationTask: vi.fn() }))
vi.mock('@/components/agent/agent-rich-text', () => ({ AgentRichText: vi.fn(({ content }: { content: string }) => <div>{content}</div>) }))

const task = { id: 'task-1', issueId: 'issue-1', teamId: 'team-1', appUserId: 'app', creatorId: viewer.id, status: 'active', prompt: '', trigger: 'delegation', version: 4, updatedAt: '' } as ApplicationTask
let seq = 0
const at = (second: number) => new Date(Date.UTC(2026, 9, 19, 10, 0, second)).toISOString()
const activity = (type: string, body: string, extra: Partial<ApplicationActivity> = {}): ApplicationActivity => ({ id: `a${String(++seq).padStart(3, '0')}`, sessionId: 'task-1', actorId: type === 'prompt' ? viewer.id : 'app', type, body, createdAt: at(seq * 5), ...extra })
const stream = (...activities: ApplicationActivity[]) => vi.mocked(getApplicationTask).mockResolvedValue({ session: task, activities })

function renderConversation(session: CodingSession, data: BootstrapData = makeBootstrap({ reviews: [] }), props: Partial<Parameters<typeof CodingSessionConversation>[0]> = {}) {
  const onChange = vi.fn()
  const view = render(<I18nProvider><div className="coding-agent-panel"><CodingSessionConversation session={session} data={data} onChange={onChange} {...props}/></div></I18nProvider>)
  return { ...view, onChange }
}

beforeEach(() => {
  seq = 0
  vi.clearAllMocks()
  localStorage.clear()
  stream()
})
afterEach(() => localStorage.clear())

describe('work groups', () => {
  it('keeps disclosures through folding, refetch and reopening until the viewer session ends', async () => {
    const user = userEvent.setup()
    const session = makeSession({ state: 'complete', phase: 'done' })
    const thought = activity('thought', 'Check files', { id: 'check-files' })
    const action = activity('action', 'Inspect', { id: 'inspect', metadata: { result: 'File found' } })
    stream(thought, action, activity('response', 'Done'))
    const view = renderConversation(session)
    const group = () => screen.findByRole('button', { name: /Worked for/ })
    await user.click(await group())
    await user.click(screen.getByRole('button', { name: 'Inspect' }))
    await user.click(await group())
    expect(screen.queryByText('File found')).toBeNull()
    stream({ ...thought }, { ...action }, activity('response', 'Updated'))
    act(() => window.dispatchEvent(new CustomEvent(AGENT_TASK_ACTIVITY_EVENT)))
    await screen.findByText('Updated')
    await user.click(await group())
    expect(screen.getByText('File found')).toBeVisible()
    view.unmount()
    clearSessionCaches(viewer.id, 'workspace')
    const reopened = renderConversation(session)
    expect(await group()).toHaveAttribute('aria-expanded', 'true')
    expect(screen.getByText('File found')).toBeVisible()
    reopened.unmount()
    clearSessionCaches()
    renderConversation(session)
    expect(await group()).toHaveAttribute('aria-expanded', 'false')
    await user.click(await group())
    expect(screen.getByRole('button', { name: 'Inspect' })).toHaveAttribute('aria-expanded', 'false')
  })

  it('bounds remembered tool results without collapsing mounted rows', () => {
    clearSessionCaches()
    onTestFinished(() => clearSessionCaches())
    const actions = Array.from({ length: 513 }, (_, i) =>
      activity('action', 'Read', { id: `read-${i}`, metadata: { result: 'Done' } }))
    const rows = (items: ApplicationActivity[]) => items.map(item =>
      <CodingActionRow key={item.id} action={{ kind: 'action', activity: item, loading: false }}/>)
    const view = render(<>{rows(actions)}</>)
    const buttons = view.container.querySelectorAll<HTMLElement>('[aria-expanded]')
    act(() => buttons.forEach(button => button.click()))
    expect(view.container.querySelectorAll('[aria-expanded="true"]')).toHaveLength(actions.length)
    view.unmount()
    const reopened = render(<>{rows([actions[0], actions.at(-1)!])}</>)
    expect([...reopened.container.querySelectorAll('[aria-expanded]')].map(button => button.ariaExpanded)).toEqual(['false', 'true'])
  })

  it('folds thoughts and actions into "Worked for …" and expands them with the triangle', async () => {
    const user = userEvent.setup()
    stream(activity('prompt', 'Fix the login'), activity('thought', 'Reading the code'), activity('action', 'Read', { metadata: { action: 'Read', parameter: '`src/login.ts`', result: 'export function login() {}' } }), activity('response', 'Fixed it.'))
    renderConversation(makeSession({ state: 'complete', phase: 'done' }))
    const header = await screen.findByRole('button', { name: /Worked for 5 seconds/ })
    expect(header).toHaveAttribute('aria-expanded', 'false')
    expect(screen.queryByText('Reading the code')).toBeNull()
    await user.click(header)
    expect(screen.getByText('Reading the code')).toBeVisible()
    const action = screen.getByRole('button', { name: /Read/ })
    expect(screen.getByTitle('src/login.ts')).toBeVisible()
    expect(screen.queryByText('export function login() {}')).toBeNull()
    await user.click(action)
    expect(screen.getByText('export function login() {}')).toBeVisible()
    expect(screen.getByText('Fixed it.')).toBeVisible()
  })

  it('shows the live step with the shimmer and the latest thought while working', async () => {
    stream(activity('prompt', 'Go'), activity('thought', 'Checking the tests'), activity('action', 'Bash', { metadata: { action: 'Bash', parameter: '`npm test`' } }))
    const { container } = renderConversation(makeSession({ state: 'active', phase: 'running' }))
    const header = await screen.findByRole('button', { name: /Bash/ })
    expect(header.querySelector('.cs-shimmer[data-active]')).not.toBeNull()
    expect(screen.getByText('Checking the tests')).toBeVisible()
    expect(container.querySelector('.cs-shimmer-sweep')).not.toBeNull()
  })

  it('shows Thinking… before the first step and the prompt bubble', async () => {
    stream(activity('prompt', 'Add tests'))
    renderConversation(makeSession({ state: 'active', phase: 'running' }))
    expect(await screen.findByText('Add tests')).toBeVisible()
    expect(screen.getAllByText('Thinking…')[0]).toBeVisible()
  })

  it('renders a stop request as an italic message', async () => {
    stream(activity('prompt', 'Go'), activity('prompt', 'Stop requested', { signal: 'stop' }))
    renderConversation(makeSession({ state: 'stale', phase: 'done', stoppedBy: viewer.id }))
    const stop = await screen.findByText('Stop requested')
    expect(stop.tagName).toBe('EM')
  })
})

describe('screenshots', () => {
  it('shows the turn’s screenshots under its message and opens the image viewer; before/after pairs stay out', async () => {
    const user = userEvent.setup()
    const opened = vi.fn()
    registerLightboxOpener(opened)
    stream(activity('prompt', 'Take a screenshot'), activity('response', 'Done. The screenshot is attached.'))
    const shot = { id: 'shot-1', sessionId: 'cs-1', kind: 'screenshot', label: 'Hello from QA', url: 'https://example.test/shot.png', contentType: 'image/png', sizeBytes: 10, createdAt: at(30), turnId: 'a001' } as const
    const pair = { ...shot, id: 'before-1', label: 'before', group: 'Login' }
    renderConversation(makeSession({ state: 'complete', phase: 'done', artifacts: [shot, pair] }))
    const image = await screen.findByRole('img', { name: 'Hello from QA' })
    expect(screen.queryByRole('img', { name: 'before' })).toBeNull()
    expect(image.closest('.cs-turn')).toHaveTextContent('Done. The screenshot is attached.')
    await user.click(screen.getByRole('button', { name: 'View image' }))
    expect(opened).toHaveBeenCalledWith([{ src: 'https://example.test/shot.png', alt: 'Hello from QA', title: 'Hello from QA' }], 0)
    registerLightboxOpener(null)
  })
})

describe('turn header', () => {
  it('names the prompt’s author with its time and puts the routing note after the first prompt', async () => {
    stream(activity('prompt', 'Work on ENG-1'), activity('response', 'Done.'))
    renderConversation(makeSession({ state: 'complete', phase: 'done', modelSelection: 'auto', model: 'claude-sonnet-4-5' }))
    await screen.findByText('Done.')
    const prompt = screen.getByText('Work on ENG-1').closest('.coding-session-prompt')!
    expect(within(prompt as HTMLElement).getByText('Viewer')).toBeVisible()
    expect(prompt.querySelector('time')).toHaveAttribute('title')
    const routed = screen.getByText(/routed this session to/).closest('p')!
    expect(prompt.compareDocumentPosition(routed) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy()
  })
})

describe('plan, PR card and commits', () => {
  it('shows the plan pill with the current step and expands into the list', async () => {
    const user = userEvent.setup()
    renderConversation(makeSession({ plan: [{ content: 'Read code', status: 'completed' }, { content: 'Write fix', status: 'inProgress' }, { content: 'Drop old API', status: 'canceled' }] }))
    const pill = screen.getByRole('button', { name: 'Expand steps, step 2 of 3: Write fix' })
    expect(pill).toHaveTextContent('2/3')
    await user.click(pill)
    const list = screen.getByRole('list', { name: 'Plan' })
    expect(within(list).getAllByRole('listitem').map(item => item.getAttribute('data-status'))).toEqual(['completed', 'inProgress', 'canceled'])
    expect(screen.getByText('Write fix')).toHaveClass('cs-plan-shimmer')
    expect(screen.getByRole('button', { name: 'Collapse steps' })).toHaveTextContent(/Plan.*Updated/)
  })

  it('hides the plan without steps and folds it when the session completes', async () => {
    const user = userEvent.setup()
    const plan = [{ content: 'Write fix', status: 'inProgress' as const }]
    const view = renderConversation(makeSession({ plan }))
    await user.click(screen.getByRole('button', { name: /Expand steps/ }))
    view.rerender(<I18nProvider><CodingSessionConversation session={makeSession({ plan, state: 'complete', phase: 'done' })} data={makeBootstrap({ reviews: [] })} onChange={vi.fn()}/></I18nProvider>)
    expect(screen.queryByRole('list', { name: 'Plan' })).toBeNull()
    view.rerender(<I18nProvider><CodingSessionConversation session={makeSession({ plan: [] })} data={makeBootstrap({ reviews: [] })} onChange={vi.fn()}/></I18nProvider>)
    expect(screen.queryByRole('button', { name: /Expand steps/ })).toBeNull()
  })

  it('ends the turn that pushed with the diff chip (files, SHA, +/−) instead of a PR card', async () => {
    const prompt = activity('prompt', 'Ship it')
    stream(prompt, activity('response', 'Opened a PR.'))
    const onOpenChanges = vi.fn()
    render(<I18nProvider><CodingSessionConversation onOpenChanges={onOpenChanges} data={makeBootstrap({ reviews: [] })} onChange={vi.fn()} session={makeSession({
      state: 'complete', phase: 'done', repository: 'acme/app', codeHost: 'github',
      diffs: [{ path: 'a.ts', additions: 10, deletions: 2, status: 'modified' }, { path: 'b.ts', additions: 1, deletions: 0, status: 'added' }],
      latestPullRequest: { sessionId: 'cs-1', codeHost: 'github', hostName: 'github.com', repository: 'acme/app', number: 7, url: 'https://github.com/acme/app/pull/7', title: 'Fix login', state: 'open', draft: false, headBranch: 'flow/fix-login', baseBranch: 'main', createdAt: '', updatedAt: '' },
      commitsByTurnActivityId: { [prompt.id]: [{ sha: 'abcdef1234567', branch: 'flow/fix-login', signed: false, createdAt: '', message: 'Fix login' }] },
    })}/></I18nProvider>)
    await screen.findByText('Opened a PR.')
    expect(screen.queryByRole('article', { name: 'Pull request' })).toBeNull()
    const chip = screen.getByRole('button', { name: '2 files abcdef1 +11 -2' })
    expect(chip).toHaveTextContent('2 filesabcdef1+11-2')
    await userEvent.setup().click(chip)
    expect(onOpenChanges).toHaveBeenCalled()
  })

  it('puts the PR card after the last response when no commit is recorded', async () => {
    stream(activity('prompt', 'Ship it'), activity('response', 'Opened a PR.'))
    renderConversation(makeSession({
      state: 'complete', phase: 'done', repository: 'acme/app', codeHost: 'github',
      diffs: [{ path: 'a.ts', additions: 10, deletions: 2, status: 'modified' }, { path: 'b.ts', additions: 1, deletions: 0, status: 'added' }],
      latestPullRequest: { sessionId: 'cs-1', codeHost: 'github', hostName: 'github.com', repository: 'acme/app', number: 7, url: 'https://github.com/acme/app/pull/7', title: 'Fix login', state: 'open', draft: false, headBranch: 'flow/fix-login', baseBranch: 'main', createdAt: '', updatedAt: '' },
    }))
    await screen.findByText('Opened a PR.')
    const card = screen.getByRole('article', { name: 'Pull request' })
    expect(card).toHaveAttribute('data-status', 'open')
    expect(card).toHaveTextContent('Changed 2 files+11-2')
    expect(within(card).getByText('Open')).toBeVisible()
    expect(within(card).getByRole('link', { name: 'Open pull request Fix login' })).toHaveAttribute('href', 'https://github.com/acme/app/pull/7')
    expect(within(card).getByRole('button', { name: 'main' })).toBeVisible()
    expect(within(card).getByRole('button', { name: 'flow/fix-login' })).toBeVisible()
    expect(within(card).queryByText(/Checks/)).toBeNull()
    expect(screen.queryByRole('button', { name: /Create pull request/ })).toBeNull()
  })

  it('shows draft, review and merged states', async () => {
    const pr = { sessionId: 'cs-1', codeHost: 'github' as const, hostName: 'github.com', repository: 'acme/app', number: 7, url: 'https://github.com/acme/app/pull/7', title: 'T', headBranch: 'h', baseBranch: 'main', createdAt: '', updatedAt: '' }
    const review = { id: 'r1', slugId: 'r1', provider: 'github', number: 7, repositoryOwner: 'acme', repositoryName: 'app', status: 'approved', draft: false, checks: [], issueIds: [] }
    stream(activity('response', 'Done'))
    const view = renderConversation(makeSession({ state: 'complete', phase: 'done', latestPullRequest: { ...pr, state: 'open', draft: true } }))
    await screen.findByText('Done')
    expect(screen.getByText('Draft')).toBeVisible()
    view.unmount()
    renderConversation(makeSession({ state: 'complete', phase: 'done', latestPullRequest: { ...pr, state: 'open', draft: false } }), makeBootstrap({ reviews: [review] as never }))
    await screen.findByText('Done')
    expect(screen.getByText('Approved')).toBeVisible()
    expect(screen.getByRole('link', { name: 'Open pull request T' })).toHaveAttribute('href', '/workspace/review/r1')
  })

  it('offers the uncommitted changes pill when the diff is not in a commit yet', async () => {
    const user = userEvent.setup()
    const onOpenChanges = vi.fn()
    stream(activity('response', 'Changed files'))
    renderConversation(makeSession({ state: 'complete', phase: 'done', diffs: [{ path: 'a.ts', additions: 3, deletions: 1, status: 'modified' }] }), undefined, { onOpenChanges })
    await user.click(await screen.findByRole('button', { name: /Uncommitted changes/ }))
    expect(onOpenChanges).toHaveBeenCalled()
  })

  it('copies the last message and shows the session links', async () => {
    const user = userEvent.setup()
    const writeText = vi.fn(async () => undefined)
    Object.defineProperty(navigator, 'clipboard', { configurable: true, value: { writeText } })
    stream(activity('response', 'All done'))
    renderConversation(makeSession({ state: 'complete', phase: 'done', externalUrls: [{ label: 'Preview', url: 'https://preview.example' }] }))
    expect(await screen.findByRole('link', { name: 'Preview' })).toHaveAttribute('href', 'https://preview.example')
    await user.click(screen.getByRole('button', { name: 'Copy message' }))
    expect(writeText).toHaveBeenCalledWith('All done')
  })
})

describe('errors', () => {
  it('offers Retry on the last error of a failed session only', async () => {
    const user = userEvent.setup()
    vi.mocked(api.restartCodingSession).mockResolvedValue(makeSession({ state: 'pending', phase: 'queued', version: 2 }))
    stream(activity('prompt', 'Go'), activity('error', 'Selected model is at capacity. (modelUnavailable)', { metadata: { errorCode: 'modelUnavailable' } }), activity('prompt', 'Again'), activity('error', 'Codex exited with code 1 (harnessFailed)', { metadata: { errorCode: 'harnessFailed' } }))
    const { onChange } = renderConversation(makeSession({ state: 'error', phase: 'done', errorCode: 'harnessFailed' }))
    await screen.findByText('Selected model is at capacity.')
    const cards = screen.getAllByRole('alert')
    expect(cards).toHaveLength(2)
    expect(within(cards[0]).queryByRole('button', { name: 'Retry' })).toBeNull()
    await user.click(within(cards[1]).getByRole('button', { name: 'Retry' }))
    expect(api.restartCodingSession).toHaveBeenCalledWith('cs-1')
    await waitFor(() => expect(onChange).toHaveBeenCalledWith(expect.objectContaining({ state: 'pending' })))
  })

  it('shows the signing key pill', async () => {
    stream(activity('error', 'No key (missingCommitSigningKey)', { metadata: { errorCode: 'missingCommitSigningKey' } }))
    renderConversation(makeSession({ state: 'error', phase: 'done', errorCode: 'missingCommitSigningKey' }))
    expect(await screen.findByText('Signing key needed to proceed')).toBeVisible()
    expect(screen.getByRole('link', { name: 'Add signing key' })).toHaveAttribute('href', '/workspace/settings/account/security/commit-signing-key')
  })

  it('asks admins to enable code access and members to ask an admin', async () => {
    stream(activity('error', 'x (noCodeAccess)', { metadata: { errorCode: 'noCodeAccess' } }))
    const view = renderConversation(makeSession({ state: 'error', phase: 'done', errorCode: 'noCodeAccess' }), makeBootstrap({ reviews: [], viewerRole: 'admin' }))
    expect(await screen.findByText('GitHub code access needed')).toBeVisible()
    expect(screen.getByRole('link', { name: 'Enable' })).toHaveAttribute('href', '/workspace/settings/integrations/github')
    view.unmount()
    renderConversation(makeSession({ state: 'error', phase: 'done', errorCode: 'noCodeAccess' }), makeBootstrap({ reviews: [], members: [{ user: teammate, role: 'admin', status: 'active', joinedAt: '' }] as never }))
    expect(await screen.findByText('Request Flow code access from Teammate')).toBeVisible()
    expect(screen.getByRole('link', { name: 'View admins' })).toHaveAttribute('href', '/workspace/members')
  })

  it('asks the creator to connect GitHub, then resumes once connected; others wait', async () => {
    const user = userEvent.setup()
    vi.mocked(api.startGitHubAppAuthorization).mockResolvedValue({ url: 'https://github.com/login/oauth' })
    const open = vi.spyOn(window, 'open').mockReturnValue(null)
    stream(activity('error', 'x (requiresGithubConnection)', { metadata: { errorCode: 'requiresGithubConnection' } }))
    const view = renderConversation(makeSession({ state: 'error', phase: 'done', errorCode: 'requiresGithubConnection', creatorId: viewer.id }))
    await user.click(await screen.findByRole('button', { name: 'Connect' }))
    expect(open).toHaveBeenCalledWith('https://github.com/login/oauth', '_blank', 'noopener')
    view.unmount()
    vi.mocked(api.fetchGitHubApp).mockResolvedValue({ configured: true, hostName: 'github.com', installations: [], linkedAccount: { login: 'v', linkedAt: '' } })
    vi.mocked(api.restartCodingSession).mockResolvedValue(makeSession({ state: 'pending', phase: 'queued' }))
    const linked = renderConversation(makeSession({ state: 'error', phase: 'done', errorCode: 'requiresGithubConnection', creatorId: viewer.id }))
    expect(await screen.findByText('Code access confirmed')).toBeVisible()
    await user.click(screen.getByRole('button', { name: 'Resume' }))
    expect(api.restartCodingSession).toHaveBeenCalled()
    linked.unmount()
    renderConversation(makeSession({ state: 'error', phase: 'done', errorCode: 'requiresGithubConnection', creatorId: teammate.id }))
    expect(await screen.findByText('Awaiting confirmation of code access from Teammate')).toBeVisible()
    open.mockRestore()
  })

  it('explains the session error even when its messages cannot be loaded, and retries the messages', async () => {
    const user = userEvent.setup()
    vi.mocked(getApplicationTask).mockRejectedValue(new Error('resource not found'))
    // A standalone chat session that failed before it ran: the creator must link their own GitLab account.
    const view = renderConversation(makeSession({ state: 'error', phase: 'done', issueId: undefined, codeHost: 'gitlab', errorCode: 'requiresGitlabConnection', error: 'This workspace requires your linked GitLab account for coding sessions. Link GitLab in your account settings.', creatorId: viewer.id }))
    expect(await screen.findByText(/This workspace requires coding sessions to run with your own GitLab access/)).toBeVisible()
    expect(screen.getByRole('link', { name: 'Link GitLab account' })).toHaveAttribute('href', '/workspace/settings/account/connections')
    expect(screen.getByText('Couldn’t load this session’s messages.')).toBeVisible()
    expect(screen.queryByText('resource not found')).toBeNull()
    const calls = vi.mocked(getApplicationTask).mock.calls.length
    stream()
    await user.click(within(screen.getByText('Couldn’t load this session’s messages.').closest('p')!).getByRole('button', { name: 'Retry' }))
    await waitFor(() => expect(vi.mocked(getApplicationTask).mock.calls.length).toBeGreaterThan(calls))
    await waitFor(() => expect(screen.queryByText('Couldn’t load this session’s messages.')).toBeNull())
    expect(screen.getByRole('link', { name: 'Link GitLab account' })).toBeVisible()
    view.unmount()

    // Another reader (an admin) waits for the creator; any other code shows the session's own reason.
    vi.mocked(getApplicationTask).mockRejectedValue(new Error('resource not found'))
    const other = renderConversation(makeSession({ state: 'error', phase: 'done', codeHost: 'gitlab', errorCode: 'requiresGitlabConnection', creatorId: teammate.id }))
    expect(await screen.findByText('Awaiting confirmation of code access from Teammate')).toBeVisible()
    other.unmount()
    renderConversation(makeSession({ state: 'error', phase: 'done', errorCode: 'harnessFailed', error: 'Codex exited with code 1' }))
    expect(await screen.findByText('Codex exited with code 1')).toBeVisible()
  })

  it('shows the failed-to-start card for a session the agent never answered, and a fallback without an error activity', async () => {
    stream(activity('prompt', 'Go'))
    const view = renderConversation(makeSession({ state: 'stale', phase: 'done' }))
    expect(await screen.findByText('Flow failed to start.')).toBeVisible()
    view.unmount()
    renderConversation(makeSession({ state: 'error', phase: 'done', errorCode: 'internal', error: '' }))
    expect(await screen.findByText('Something went wrong while running this session.')).toBeVisible()
  })
})

describe('composer', () => {
  it('keeps earlier answers out of renders while typing and receiving a response', async () => {
    stream(activity('prompt', 'Start'), activity('response', 'Earlier'))
    renderConversation(makeSession())
    await screen.findByText('Earlier')
    const renders = vi.mocked(AgentRichText)
    expect(renders).toHaveBeenCalled()
    renders.mockClear()
    await userEvent.type(screen.getByRole('textbox', { name: /Send a message/ }), 'Next')
    stream(activity('response', 'Incoming'))
    act(() => { window.dispatchEvent(new CustomEvent(AGENT_TASK_ACTIVITY_EVENT, { detail: task.id })) })
    expect(await screen.findByText('Incoming')).toBeVisible()
    expect(screen.getByRole('button', { name: 'Queue message' })).toBeEnabled()
    expect(renders.mock.calls.map(([props]) => props.content)).toEqual(['Incoming'])
  })

  it('stops an agent from the empty composer and disables Stop while a stop is pending', async () => {
    const user = userEvent.setup()
    vi.mocked(api.stopCodingSession).mockResolvedValue(makeSession({ state: 'stopping', phase: 'stopping' }))
    const view = renderConversation(makeSession({ state: 'active', phase: 'running' }))
    await user.click(screen.getByRole('button', { name: 'Stop agent' }))
    expect(api.stopCodingSession).toHaveBeenCalledWith('cs-1')
    view.unmount()
    renderConversation(makeSession({ state: 'active', phase: 'running', stopRequested: true }))
    expect(screen.getByRole('button', { name: 'Stop agent' })).toBeDisabled()
  })

  it.each(['mounted', 'remounted'])('stops a queued coding message at session end (%s)', async mode => {
    const user = userEvent.setup()
    vi.mocked(api.promptCodingSession).mockResolvedValue(makeSession({ state: 'pending', phase: 'queued', version: 3 }))
    const data = makeBootstrap({ reviews: [] })
    const view = render(<I18nProvider><CodingSessionConversation session={makeSession({ state: 'active', phase: 'running' })} data={data} onChange={vi.fn()}/></I18nProvider>)
    await user.type(screen.getByRole('textbox', { name: 'Send a message to Flow' }), 'Next{Enter}')
    expect(screen.getByRole('list', { name: 'Queued messages' })).toBeVisible()
    if (mode === 'remounted') view.unmount()
    clearSessionCaches()
    const idle = <I18nProvider><CodingSessionConversation session={makeSession({ state: 'complete', phase: 'idle', version: 2 })} data={data} onChange={vi.fn()}/></I18nProvider>
    if (mode === 'remounted') render(idle)
    else view.rerender(idle)
    expect(api.promptCodingSession).not.toHaveBeenCalled()
  })

  it.each(['expiry', 'switch'])('restores only the returning viewer’s queue once after %s', async reason => {
    onTestFinished(() => { announceSessionChange(); localStorage.clear() })
    const user = userEvent.setup()
    vi.mocked(api.promptCodingSession).mockResolvedValue(makeSession())
    announceSessionChange(viewer.id)
    const active = renderConversation(makeSession())
    await user.type(screen.getByRole('textbox', { name: 'Send a message to Flow' }), 'Next{Enter}')
    expect(screen.getByRole('list', { name: 'Queued messages' })).toHaveTextContent('Next')
    active.unmount()
    if (reason === 'expiry') {
      const stop = onLocalStoreSessionEnd(clearSessionCaches, () => viewer.id)
      try { await invalidateLocalStoreResponse('/api/auth/session', new Response(null, { status: 401 }), 'workspace') }
      finally { stop() }
    }
    announceSessionChange(teammate.id)
    if (reason === 'switch') clearSessionCaches(viewer.id)
    const idle = makeSession({ state: 'complete', phase: 'idle', version: 2 })
    for (const account of [teammate, viewer]) {
      const other = renderConversation(idle, makeBootstrap({ viewer: account }))
      expect(screen.queryByRole('list', { name: 'Queued messages' })).toBeNull()
      expect(api.promptCodingSession).not.toHaveBeenCalled()
      other.unmount()
    }
    announceSessionChange(viewer.id)
    clearSessionCaches(teammate.id)
    const back = renderConversation(idle)
    await waitFor(() => expect(api.promptCodingSession).toHaveBeenCalledWith('cs-1', 'Next', undefined, [], { workspace: 'workspace', idempotencyKey: expect.stringMatching(/^q-/) }))
    await waitFor(() => expect(screen.queryByRole('list', { name: 'Queued messages' })).toBeNull())
    back.unmount()
    renderConversation(idle)
    expect(api.promptCodingSession).toHaveBeenCalledOnce()
  })

  it.each(['the owner', 'another viewer'])('keeps the queue while waiting for %s to sign in', async account => {
    announceSessionChange()
    onTestFinished(() => { announceSessionChange(); localStorage.clear() })
    const user = userEvent.setup()
    const data = makeBootstrap({ reviews: [] })
    const key = JSON.stringify([data.workspace.urlKey, viewer.id])
    writeQueuedMessages(key, 'cs-1', [{ id: 'q', text: 'Earlier', createdAt: '' }])
    vi.mocked(api.promptCodingSession).mockResolvedValue(makeSession())
    const conversation = (session: CodingSession) => <I18nProvider><CodingSessionConversation session={session} data={data} onChange={vi.fn()}/></I18nProvider>
    const view = render(conversation(makeSession()))
    const list = screen.getByRole('list', { name: 'Queued messages' })
    expect(within(list).getByText('Earlier')).toBeVisible()
    await user.click(within(list).getByRole('button', { name: 'Send' }))
    await user.type(screen.getByRole('textbox', { name: 'Send a message to Flow' }), 'Next{Enter}')
    const stored = () => readQueuedMessages(key, 'cs-1').map(item => item.text)
    expect(stored()).toEqual(['Earlier', 'Next'])
    view.rerender(conversation(makeSession({ state: 'complete', phase: 'idle', version: 2 })))
    expect(api.promptCodingSession).not.toHaveBeenCalled()
    await act(async () => announceSessionChange(account === 'the owner' ? viewer.id : teammate.id))
    if (account === 'the owner') {
      await waitFor(() => expect(stored()).toEqual([]))
      expect(vi.mocked(api.promptCodingSession).mock.calls.map(call => call[1])).toEqual(['Earlier', 'Next'])
    } else {
      expect(screen.queryByRole('list', { name: 'Queued messages' })).toBeNull()
      expect(api.promptCodingSession).not.toHaveBeenCalled()
      expect(stored()).toEqual(['Earlier', 'Next'])
    }
  })

  it('sign-out removes ownerless queues and keeps other viewers’ queues', async () => {
    const keys = [viewer.id, teammate.id].map(id => JSON.stringify(['workspace', id]))
    const message = { id: 'q', text: 'Next', createdAt: '' }
    for (const key of [...keys, 'workspace']) writeQueuedMessages(key, 'cs-1', [message])
    announceSessionChange(teammate.id)
    vi.stubGlobal('fetch', vi.fn(async () => new Response(null, { status: 204 })))
    try { await logoutAccount() } finally { vi.unstubAllGlobals() }
    expect(readQueuedMessages(keys[1], 'cs-1')).toEqual([])
    expect(readQueuedMessages(keys[0], 'cs-1')).toEqual([message])
    expect(readQueuedMessages('workspace', 'cs-1')).toEqual([])
  })

  it('uploads a resized image to the workspace where it was picked', async () => {
    const user = userEvent.setup()
    const image = new File(['pixels'], 'image.png', { type: 'image/png' })
    let finish!: (file: File) => void
    const resized = new Promise<File>(resolve => { finish = resolve })
    const shrink = vi.spyOn(attachments, 'shrinkAgentImage').mockReturnValueOnce(resized)
    const upload = vi.fn(async (_url: string, _init: RequestInit) => Response.json({ url: '/image.png', size: 6 }))
    vi.stubGlobal('fetch', upload)
    const path = location.pathname
    try {
      history.replaceState(null, '', '/workspace')
      renderConversation(makeSession())
      await user.upload(screen.getByTestId('coding-session-file-input'), image)
      expect(shrink).toHaveBeenCalledWith(image)
      history.replaceState(null, '', '/other')
      await act(async () => finish(image))
      expect(upload).toHaveBeenCalledOnce()
      const [url, init] = upload.mock.calls[0]
      expect(url).toBe('/api/agent/uploads')
      expect(new Headers(init.headers).get('X-Workspace-Key')).toBe('workspace')
    } finally {
      history.replaceState(null, '', path)
      shrink.mockRestore()
      vi.unstubAllGlobals()
    }
  })

  it('uses the queued id for every prompt attempt', async () => {
    const actual = await vi.importActual<typeof api>('@/lib/coding-sessions-api')
    vi.mocked(api.promptCodingSession).mockImplementation(actual.promptCodingSession)
    vi.useFakeTimers()
    announceSessionChange(viewer.id)
    onTestFinished(() => { vi.useRealTimers(); vi.unstubAllGlobals(); announceSessionChange() })
    const data = makeBootstrap({ reviews: [] })
    const key = JSON.stringify([data.workspace.urlKey, viewer.id])
    writeQueuedMessages(key, 'cs-1', [{ id: 'q-stable', text: 'Earlier', createdAt: '' }])
    const keys: (string | null)[] = []
    const workspaces: (string | null)[] = []
    const oldPath = window.location.href
    onTestFinished(() => window.history.replaceState(null, '', oldPath))
    window.history.replaceState(null, '', '/' + data.workspace.urlKey)
    const replies = [408, 409, 425, 429, 503, 200]
    vi.stubGlobal('fetch', vi.fn(async (_url: string, init: RequestInit) => {
      workspaces.push(new Headers(init.headers).get('X-Workspace-Key'))
      keys.push(new Headers(init.headers).get('Idempotency-Key'))
      const status = replies.shift()
      return Response.json(status === 200 ? makeSession() : {}, { status, headers: { 'Retry-After': '31' } })
    }))
    renderConversation(makeSession({ state: 'complete', phase: 'idle' }), data)
    await act(async () => { await vi.advanceTimersByTimeAsync(0) })
    window.history.replaceState(null, '', '/other')
    for (let i = 1; i <= 5; i++) {
      await act(async () => { await vi.advanceTimersByTimeAsync(30_000) })
      expect(keys).toHaveLength(i)
      await act(async () => { await vi.advanceTimersByTimeAsync(1000) })
    }
    expect(keys).toEqual(Array(6).fill('q-stable'))
    expect(workspaces).toEqual(Array(6).fill(data.workspace.urlKey))
    expect(readQueuedMessages(key, 'cs-1')).toEqual([])
  })

  it('persists a queued addition once removing a message frees storage', async () => {
    announceSessionChange(viewer.id)
    onTestFinished(() => { announceSessionChange(); localStorage.clear() })
    const data = makeBootstrap({ reviews: [] })
    const key = JSON.stringify([data.workspace.urlKey, viewer.id])
    const first = { id: 'a', text: 'Earlier', createdAt: '' }
    writeQueuedMessages(key, 'cs-1', [first])
    const view = renderConversation(makeSession({ state: 'active', phase: 'running' }), data)
    const user = userEvent.setup()
    const save = Storage.prototype.setItem
    const quota = vi.spyOn(Storage.prototype, 'setItem').mockImplementation(function (this: Storage, name, value) {
      if (name.startsWith('flow:coding-sessions:queue:') && JSON.parse(value).length > 1) throw new DOMException('Full', 'QuotaExceededError')
      save.call(this, name, value)
    })
    try {
      await user.type(screen.getByRole('textbox'), 'Later{Enter}')
      expect(readQueuedMessages(key, 'cs-1')).toEqual([first])
      await user.click(screen.getAllByRole('button', { name: 'Remove from queue' })[0])
    } finally { quota.mockRestore() }
    view.unmount()
    renderConversation(makeSession({ state: 'active', phase: 'running' }), data)
    expect(readQueuedMessages(key, 'cs-1')).toMatchObject([{ text: 'Later' }])
    expect(screen.getByRole('list', { name: 'Queued messages' })).toHaveTextContent('Later')
  })

  it('marks only the refused message in the queue saved by another tab', async () => {
    announceSessionChange(viewer.id)
    onTestFinished(() => { announceSessionChange(); localStorage.clear() })
    const data = makeBootstrap({ reviews: [] })
    const key = JSON.stringify([data.workspace.urlKey, viewer.id])
    const first = { id: 'a', text: 'Earlier', createdAt: '' }
    const second = { id: 'b', text: 'Later', createdAt: '' }
    writeQueuedMessages(key, 'cs-1', [first])
    vi.mocked(api.promptCodingSession).mockImplementationOnce(async () => {
      writeQueuedMessages(key, 'cs-1', [first, second])
      throw new ApiError('Refused', 400)
    })
    await act(async () => { renderConversation(makeSession({ state: 'complete', phase: 'idle' }), data) })
    expect(readQueuedMessages(key, 'cs-1')).toEqual([{ ...first, refused: true }, second])
  })

  it.each([403, 409])('keeps a refused prompt and files for Send after %i', async status => {
    vi.useFakeTimers()
    announceSessionChange(viewer.id)
    onTestFinished(() => { vi.useRealTimers(); announceSessionChange() })
    const data = makeBootstrap({ reviews: [] })
    const key = JSON.stringify([data.workspace.urlKey, viewer.id])
    const files = [{ name: 'notes.md', contentType: 'text/markdown', size: 5, url: '/uploads/notes.md' }]
    const message = { id: 'q-retry', text: 'Use these notes', files, createdAt: '' }
    writeQueuedMessages(key, 'cs-1', [message])
    vi.mocked(api.promptCodingSession).mockRejectedValueOnce(new ApiError('Refused', status)).mockResolvedValue(makeSession())
    const idle = makeSession({ state: 'complete', phase: 'idle' })
    const view = renderConversation(idle, data)
    await act(async () => { await vi.advanceTimersByTimeAsync(10_000) })
    await act(async () => { await vi.advanceTimersByTimeAsync(10_000) })
    expect(api.promptCodingSession).toHaveBeenCalledOnce()
    view.unmount()
    renderConversation(idle, data)
    expect(api.promptCodingSession).toHaveBeenCalledOnce()
    expect(readQueuedMessages(key, 'cs-1')).toMatchObject([message])
    const queue = screen.getByRole('list', { name: 'Queued messages' })
    expect(queue).toHaveTextContent(message.text)
    await act(async () => within(queue).getByRole('button', { name: 'Send' }).click())
    expect(api.promptCodingSession).toHaveBeenCalledTimes(2)
    expect(api.promptCodingSession).toHaveBeenLastCalledWith('cs-1', message.text, undefined, files, { workspace: data.workspace.urlKey, idempotencyKey: message.id })
    expect(readQueuedMessages(key, 'cs-1')).toEqual([])
  })

  it.each(['refused', 'sent'])('keeps the open draft and updates only the original queue after a switch (%s)', async outcome => {
    announceSessionChange(viewer.id)
    onTestFinished(() => { announceSessionChange() })
    const data = makeBootstrap({ reviews: [] })
    const key = JSON.stringify([data.workspace.urlKey, viewer.id])
    const first = { id: 'q', text: 'First', createdAt: '' }
    const other = { ...first, text: 'Other' }
    writeQueuedMessages(key, 'cs-1', [first])
    writeQueuedMessages(key, 'cs-2', [other])
    let finish!: () => void
    const prompt = vi.mocked(api.promptCodingSession).mockImplementationOnce(() => new Promise((resolve, reject) => {
      finish = () => outcome === 'sent' ? resolve(makeSession()) : reject(new ApiError('Refused', 403))
    }))
    const conversation = (id: string) => <I18nProvider><CodingSessionConversation session={makeSession({ id })} data={data} onChange={vi.fn()}/></I18nProvider>
    const view = render(conversation('cs-1'))
    const user = userEvent.setup()
    await user.type(screen.getByRole('textbox'), 'Still editing')
    await user.click(within(screen.getByRole('list', { name: 'Queued messages' })).getByRole('button', { name: 'Send' }))
    expect(prompt).toHaveBeenCalledOnce()
    view.rerender(conversation('cs-2'))
    await act(async () => finish())
    expect(readQueuedMessages(key, 'cs-2')).toEqual([other])
    expect(readQueuedMessages(key, 'cs-1')).toEqual(outcome === 'sent' ? [] : [{ ...first, refused: true }])
    expect(screen.getByRole('list', { name: 'Queued messages' })).toHaveTextContent('Other')
    view.rerender(conversation('cs-1'))
    expect(screen.getByRole('textbox')).toHaveValue('Still editing')
  })

  it('paces retries of a refused queued prompt and allows Send', async () => {
    vi.useFakeTimers()
    announceSessionChange(viewer.id)
    onTestFinished(() => { vi.useRealTimers(); announceSessionChange() })
    const data = makeBootstrap({ reviews: [] })
    const key = JSON.stringify([data.workspace.urlKey, viewer.id])
    writeQueuedMessages(key, 'cs-1', [{ id: 'q', text: 'Earlier', createdAt: '' }])
    vi.mocked(api.promptCodingSession).mockImplementation(async () => {
      await new Promise(resolve => setTimeout(resolve, 100))
      throw Object.assign(new ApiError('Unavailable', 503), { retryAfterMs: 12_000 })
    })
    renderConversation(makeSession({ state: 'complete', phase: 'idle' }), data)
    for (let i = 0; i < 300; i++) await act(async () => { await vi.advanceTimersByTimeAsync(100) })
    expect(api.promptCodingSession).toHaveBeenCalledTimes(3)
    const queue = screen.getByRole('list', { name: 'Queued messages' })
    expect(queue).toHaveTextContent('Earlier')
    await act(async () => within(queue).getByRole('button', { name: 'Send' }).click())
    expect(api.promptCodingSession).toHaveBeenCalledTimes(4)
  })

  it('queues a message while the agent works and sends it once it is idle', async () => {
    announceSessionChange(viewer.id)
    onTestFinished(() => { announceSessionChange(); localStorage.clear() })
    const user = userEvent.setup()
    vi.mocked(api.promptCodingSession).mockResolvedValue(makeSession({ state: 'pending', phase: 'queued', version: 3 }))
    const data = makeBootstrap({ reviews: [] })
    const view = render(<I18nProvider><CodingSessionConversation session={makeSession({ state: 'active', phase: 'running' })} data={data} onChange={vi.fn()}/></I18nProvider>)
    await user.type(screen.getByRole('textbox', { name: 'Send a message to Flow' }), 'Also update the docs')
    const queue = screen.getByRole('button', { name: 'Queue message' })
    expect(queue).toHaveTextContent('Queue')
    await user.click(queue)
    expect(within(screen.getByRole('list', { name: 'Queued messages' })).getByText('Also update the docs')).toBeVisible()
    expect(api.promptCodingSession).not.toHaveBeenCalled()
    view.rerender(<I18nProvider><CodingSessionConversation session={makeSession({ state: 'complete', phase: 'idle', version: 2 })} data={data} onChange={vi.fn()}/></I18nProvider>)
    await waitFor(() => expect(api.promptCodingSession).toHaveBeenCalledWith('cs-1', 'Also update the docs', undefined, [], { workspace: 'workspace', idempotencyKey: expect.stringMatching(/^q-/) }))
    await waitFor(() => expect(screen.queryByRole('list', { name: 'Queued messages' })).toBeNull())
  })

  it('has no scope control: a follow-up goes out without a scope and Flow infers it from the text', async () => {
    const user = userEvent.setup()
    vi.mocked(api.promptCodingSession).mockResolvedValue(makeSession({ state: 'complete', phase: 'idle' }))
    const { container } = renderConversation(makeSession({ state: 'complete', phase: 'idle' }))
    expect(screen.queryByRole('button', { name: /^Scope/ })).toBeNull()
    expect(container.querySelector('.cs-scope-select')).toBeNull()
    await user.type(screen.getByRole('textbox', { name: 'Send a message to Flow' }), 'Check that the build passes{Enter}')
    await waitFor(() => expect(api.promptCodingSession).toHaveBeenCalledWith('cs-1', 'Check that the build passes', undefined, []))
  })

  it('removes a queued message, or sends it right away', async () => {
    announceSessionChange(viewer.id)
    onTestFinished(() => { announceSessionChange(); localStorage.clear() })
    const user = userEvent.setup()
    vi.mocked(api.promptCodingSession).mockResolvedValue(makeSession({ state: 'active', phase: 'running' }))
    renderConversation(makeSession({ state: 'active', phase: 'running' }))
    const box = screen.getByRole('textbox', { name: 'Send a message to Flow' })
    await user.type(box, 'one{Enter}')
    await user.type(box, 'two{Enter}')
    const list = screen.getByRole('list', { name: 'Queued messages' })
    await user.click(within(list).getAllByRole('button', { name: 'Remove from queue' })[0])
    expect(within(list).queryByText('one')).toBeNull()
    await user.click(within(list).getByRole('button', { name: 'Send' }))
    expect(api.promptCodingSession).toHaveBeenCalledWith('cs-1', 'two', undefined, [], { workspace: 'workspace', idempotencyKey: expect.stringMatching(/^q-/) })
  })

  it('sends immediately with ⌘⇧Enter while the agent works', async () => {
    const user = userEvent.setup()
    vi.mocked(api.promptCodingSession).mockResolvedValue(makeSession())
    renderConversation(makeSession({ state: 'active', phase: 'running' }))
    await user.type(screen.getByRole('textbox', { name: 'Send a message to Flow' }), 'Steer now')
    await user.keyboard('{Meta>}{Shift>}{Enter}{/Shift}{/Meta}')
    expect(api.promptCodingSession).toHaveBeenCalledWith('cs-1', 'Steer now', undefined, [])
    expect(screen.queryByRole('list', { name: 'Queued messages' })).toBeNull()
  })

  it('puts a choice question inside the work log as a narration line, open while it awaits the answer', async () => {
    stream(
      activity('thought', 'I will confirm the punctuation first.'),
      activity('elicitation', 'Should shout() append an exclamation mark?', { signal: 'select', signalMetadata: { options: [{ value: 'Yes' }, { value: 'No' }] } }),
      activity('action', 'Ran pwd', { metadata: { action: 'Bash pwd' } }),
    )
    const { container } = renderConversation(makeSession({ state: 'awaitingInput', phase: 'awaitingUser' }))
    const question = await screen.findByText(/^Should shout\(\) append an exclamation mark\?/)
    expect(question.closest('.cs-group-children')).not.toBeNull()
    expect(question.closest('.cs-question')).not.toBeNull()
    expect(container.querySelector('.cs-turn-items > .cs-text')).toBeNull()
  })

  it('renders a choice question as text with bulleted options, without answer buttons or a frame', async () => {
    stream(activity('elicitation', 'Should shout() append an exclamation mark?', { signal: 'select', signalMetadata: { options: [{ value: 'Yes' }, { value: 'No', label: 'No thanks' }] } }))
    renderConversation(makeSession({ state: 'awaitingInput', phase: 'awaitingUser' }))
    // The rich-text body is the markdown source in jsdom: the question, then one bullet per option.
    expect(await screen.findByText(/^Should shout\(\) append an exclamation mark\?\s+- Yes\s+- No thanks$/)).toBeVisible()
    expect(screen.queryByText('Input needed to continue')).toBeNull()
    expect(screen.queryByRole('button', { name: 'Yes' })).toBeNull()
    expect(screen.queryByRole('button', { name: 'Select an option' })).toBeNull()
    expect(screen.getByRole('button', { name: 'Submit message' })).toBeDisabled()
  })

  it('asks the viewer to connect an account for an auth question', async () => {
    stream(activity('elicitation', 'Link GitHub', { signal: 'auth', signalMetadata: { url: 'https://flow.example/link', providerName: 'GitHub' } }))
    renderConversation(makeSession({ state: 'awaitingInput', phase: 'awaitingUser' }))
    expect(await screen.findByText('Connect your GitHub account to continue')).toBeVisible()
    expect(screen.getByRole('link', { name: 'Connect' })).toHaveAttribute('href', 'https://flow.example/link')
    expect(screen.getByText('Flow requested Viewer to connect their GitHub account.', { exact: false })).toBeVisible()
  })

  it('approves a session from an external source in the composer', async () => {
    const user = userEvent.setup()
    vi.mocked(api.approveCodingSession).mockResolvedValue(makeSession({ state: 'pending', phase: 'queued' }))
    renderConversation(makeSession({ state: 'awaitingInput', phase: 'awaitingApproval' }))
    expect(screen.getByText('This session comes from an external source. A member must approve it before the agent starts.')).toBeVisible()
    await user.click(screen.getByRole('button', { name: 'Reject' }))
    await user.click(screen.getByRole('button', { name: 'Continue with selected option' }))
    expect(api.approveCodingSession).toHaveBeenCalledWith('cs-1', true)
    await act(async () => undefined)
  })
})

describe('earlier uncommitted changes', () => {
  const report = 'Flow did not commit 2 path(s) that already had uncommitted changes before this turn: README.md, notes.txt. They are left in the workspace unchanged.'

  it('offers "Commit earlier changes" when the latest turn left them out, and queues a development turn that includes them', async () => {
    const user = userEvent.setup()
    vi.mocked(api.promptCodingSession).mockResolvedValue(makeSession({ state: 'pending', phase: 'queued' }))
    stream(activity('prompt', 'Add a CONTRIBUTING.md'), activity('thought', 'Writing the file'), activity('action', 'Write', { metadata: { action: 'Write', parameter: '`CONTRIBUTING.md`' } }), activity('response', 'Added it.'), activity('thought', report))
    renderConversation(makeSession({ state: 'complete', phase: 'idle' }))
    const group = await screen.findByRole('group', { name: 'Commit earlier changes' })
    expect(within(group).getByText('Earlier uncommitted changes in 2 path(s) were not committed.')).toBeVisible()
    await user.click(within(group).getByRole('button', { name: 'Commit earlier changes' }))
    await waitFor(() => expect(api.promptCodingSession).toHaveBeenCalledWith('cs-1', 'Commit the earlier uncommitted changes too.', undefined, undefined, { scope: 'write', includeLeftovers: true }))
  })

  it('offers nothing while the agent works, for an earlier turn, or without a report', async () => {
    stream(activity('prompt', 'Go'), activity('response', 'Done.'), activity('thought', report))
    const { unmount } = renderConversation(makeSession({ state: 'active', phase: 'running' }))
    await screen.findByText('Done.')
    expect(screen.queryByRole('button', { name: 'Commit earlier changes' })).toBeNull()
    unmount()

    stream(activity('prompt', 'Go'), activity('response', 'Done.'), activity('thought', report), activity('prompt', 'Now the docs'), activity('response', 'Docs updated.'))
    const second = renderConversation(makeSession({ state: 'complete', phase: 'idle' }))
    await screen.findByText('Docs updated.')
    expect(screen.queryByRole('button', { name: 'Commit earlier changes' })).toBeNull()
    second.unmount()

    stream(activity('prompt', 'Go'), activity('response', 'Done.'))
    renderConversation(makeSession({ state: 'complete', phase: 'idle' }))
    await screen.findByText('Done.')
    expect(screen.queryByRole('button', { name: 'Commit earlier changes' })).toBeNull()
  })
})
