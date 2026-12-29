import { toast } from '@/lib/toast'
import type { ComponentProps } from 'react'
import { keepTitleRecovery, readTitleRecovery, titleRecoveryKey } from '@/lib/issue-title-recovery'
import * as api from '@/lib/api'
import { ApiError } from '@/lib/api-client'
import { flushBeforeSessionEnd } from '@/lib/session-cache-registry'
import type { Editor } from '@tiptap/react'
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { TooltipProvider } from '@/components/ui/tooltip'
import type { User } from '@/types/flow'
import { makeBootstrap } from '@/test/fixtures'
import { stubEditorEnvironment } from '@/test/mention-host-harness'
import { controlAnimationFrames } from '@/test/animation-frames'
import { DraftAutosave } from '@/lib/draft-autosave'
import { Composer } from '@/components/editor/composer'
import * as header from '@/components/issue/issue-header'
import { DetailPane } from './detail-pane'
vi.mock('@/components/issue/issue-description-editor',()=>({IssueDescriptionEditor:({readOnly}:{readOnly?:boolean})=> <div data-testid="description" data-readonly={Boolean(readOnly)}/>}))
vi.mock('@/components/editor/composer',()=>({Composer:vi.fn(()=> <div/>)}))
const layout=vi.hoisted(()=>({desktop:false}))
vi.mock('@/hooks/use-desktop-layout',()=>({useDesktopLayout:()=>layout.desktop}))
vi.mock('./similar-issues',()=>({SimilarIssues:()=> <section aria-label="Similar issues"/>}))

describe('issue detail feature gates',()=>{
  beforeEach(()=>{layout.desktop=false})
  it('keeps archived title, description and properties read-only until restoration',async()=>{
    const data=makeBootstrap({cycleSettings:{},teamSettings:{},documents:[],members:[],drafts:[],reviews:[],favorites:[],customers:[],teamMembers:[],userSettings:{},projectTemplates:[],agentSkills:[],customerRequests:[],issueSlas:[],slaRules:[]})
    data.workspaceSettings={...data.workspaceSettings,featureFlags:{releases:false,'customer-requests':false,'triage-intelligence':false}}
    const props={issue:{...data.issues[0],archivedAt:'2026-11-03T00:00:00Z'},data,comments:[],activities:[],onClose:vi.fn(),onUpdate:vi.fn(),onDelete:vi.fn(),onCreateSubIssue:vi.fn(),onReactIssue:vi.fn(),onComment:vi.fn(),onEditComment:vi.fn(),onDeleteComment:vi.fn(),onReactComment:vi.fn(),onRelation:vi.fn(),onDeleteRelation:vi.fn(),onUpload:vi.fn(),onDeleteAttachment:vi.fn()} as ComponentProps<typeof DetailPane>
    const view=(issue=props.issue)=><MemoryRouter><I18nProvider><TooltipProvider><DetailPane {...props} issue={issue}/></TooltipProvider></I18nProvider></MemoryRouter>
    const {rerender}=render(view())
    await waitFor(()=>expect(screen.getByLabelText('Issue title')).toHaveAttribute('contenteditable','false'))
    expect(screen.getByTestId('description')).toHaveAttribute('data-readonly','true')
    for(const trigger of screen.getAllByRole('combobox',{name:/^Change priority\./}))expect(trigger).toBeDisabled()
    rerender(view({...props.issue,archivedAt:undefined}))
    await waitFor(()=>expect(screen.getByLabelText('Issue title')).toHaveAttribute('contenteditable','true'))
    expect(screen.getByTestId('description')).toHaveAttribute('data-readonly','false')
    for(const trigger of screen.getAllByRole('combobox',{name:/^Change priority\./}))expect(trigger).not.toBeDisabled()
    expect(props.onUpdate).not.toHaveBeenCalled()
  })
  it.each([false,true])('keeps automatic similarity suggestions off desktop without changing phones: %s',desktop=>{
    layout.desktop=desktop
    const data=makeBootstrap({cycleSettings:{},teamSettings:{},documents:[],members:[],drafts:[],reviews:[],favorites:[],customers:[],teamMembers:[],userSettings:{},projectTemplates:[],agentSkills:[],customerRequests:[],issueSlas:[],slaRules:[]})
    data.workspaceSettings={...data.workspaceSettings,featureFlags:{releases:false,'customer-requests':false,'triage-intelligence':false}}
    const props={issue:data.issues[0],data,comments:[],activities:[],onClose:vi.fn(),onUpdate:vi.fn(),onDelete:vi.fn(),onCreateSubIssue:vi.fn(),onReactIssue:vi.fn(),onComment:vi.fn(),onEditComment:vi.fn(),onDeleteComment:vi.fn(),onReactComment:vi.fn(),onRelation:vi.fn(),onDeleteRelation:vi.fn(),onUpload:vi.fn(),onDeleteAttachment:vi.fn()} as ComponentProps<typeof DetailPane>
    render(<MemoryRouter><I18nProvider><TooltipProvider><DetailPane {...props}/></TooltipProvider></I18nProvider></MemoryRouter>)
    expect(screen.queryByRole('region',{name:'Similar issues'})!==null).toBe(!desktop)
  })
  it.each([undefined,false,true])('renders cycle controls only for explicitly enabled teams: %s',enabled=>{
    const data=makeBootstrap({cycleSettings:{},teamSettings:{},documents:[],members:[],drafts:[],reviews:[],favorites:[],customers:[],teamMembers:[],userSettings:{},projectTemplates:[],agentSkills:[],customerRequests:[],issueSlas:[],slaRules:[]})
    data.workspaceSettings={...data.workspaceSettings,featureFlags:{releases:false,'customer-requests':false,'triage-intelligence':false}}
    const issue=data.issues[0]
    if(enabled!==undefined)data.cycleSettings[issue.team.id]={enabled} as typeof data.cycleSettings[string]
    const props={issue,data,comments:[],activities:[],onClose:vi.fn(),onUpdate:vi.fn(),onDelete:vi.fn(),onCreateSubIssue:vi.fn(),onReactIssue:vi.fn(),onComment:vi.fn(),onEditComment:vi.fn(),onDeleteComment:vi.fn(),onReactComment:vi.fn(),onRelation:vi.fn(),onDeleteRelation:vi.fn(),onUpload:vi.fn(),onDeleteAttachment:vi.fn()} as ComponentProps<typeof DetailPane>
    render(<MemoryRouter><I18nProvider><TooltipProvider><DetailPane {...props}/></TooltipProvider></I18nProvider></MemoryRouter>)
    expect(screen.queryAllByRole('combobox',{name:'Add to cycle'}).length>0).toBe(enabled===true)
    expect(screen.queryByRole('button',{name:'Set releases'})).toBeNull()
  })
  it('has no separate "Delegate to agent" control: agents live in the Assignee picker, which shows the delegate',()=>{
    const agent={id:'app_flow',name:'Flow',displayName:'Flow',email:'',active:true,app:true,builtinAgent:true,appScopes:['read','app:assignable'],avatarUrl:'/favicon.svg'} as User
    const data=makeBootstrap({cycleSettings:{},teamSettings:{},documents:[],members:[],drafts:[],reviews:[],favorites:[],customers:[],teamMembers:[],userSettings:{},projectTemplates:[],agentSkills:[],customerRequests:[],issueSlas:[],slaRules:[]})
    data.workspaceSettings={...data.workspaceSettings,featureFlags:{releases:false,'customer-requests':false,'triage-intelligence':false}}
    const issue=data.issues[0]
    agent.appTeamIds=[issue.team.id]
    data.users=[...data.users,agent]
    issue.delegate=agent
    const props={issue,data,comments:[],activities:[],onClose:vi.fn(),onUpdate:vi.fn(),onDelete:vi.fn(),onCreateSubIssue:vi.fn(),onReactIssue:vi.fn(),onComment:vi.fn(),onEditComment:vi.fn(),onDeleteComment:vi.fn(),onReactComment:vi.fn(),onRelation:vi.fn(),onDeleteRelation:vi.fn(),onUpload:vi.fn(),onDeleteAttachment:vi.fn()} as ComponentProps<typeof DetailPane>
    render(<MemoryRouter><I18nProvider><TooltipProvider><DetailPane {...props}/></TooltipProvider></I18nProvider></MemoryRouter>)
    expect(screen.queryByRole('combobox',{name:'Delegate to agent'})).toBeNull()
    expect(screen.queryByText('Delegate to agent')).toBeNull()
    const assignee=screen.getAllByRole('combobox',{name:/^Change assignee/})[0]
    expect(assignee).toHaveTextContent('Flow')
  })
})

function titlePane() {
  const data=makeBootstrap({cycleSettings:{},teamSettings:{},documents:[],members:[],drafts:[],reviews:[],favorites:[],customers:[],teamMembers:[],userSettings:{},projectTemplates:[],agentSkills:[],customerRequests:[],issueSlas:[],slaRules:[]})
  data.workspaceSettings={...data.workspaceSettings,featureFlags:{releases:false,'customer-requests':false,'triage-intelligence':false}}
  const props={issue:data.issues[0],data,comments:[],activities:[],onClose:vi.fn(),onUpdate:vi.fn(),onDelete:vi.fn(),onCreateSubIssue:vi.fn(),onReactIssue:vi.fn(),onComment:vi.fn(),onEditComment:vi.fn(),onDeleteComment:vi.fn(),onReactComment:vi.fn(),onRelation:vi.fn(),onDeleteRelation:vi.fn(),onUpload:vi.fn(),onDeleteAttachment:vi.fn()} as ComponentProps<typeof DetailPane>
  const view=(issue=props.issue)=><MemoryRouter><I18nProvider><TooltipProvider><DetailPane {...props} issue={issue}/></TooltipProvider></I18nProvider></MemoryRouter>
  const key = titleRecoveryKey(data.viewer.id, data.workspace.id, props.issue.id)
  localStorage.clear()
  return { props, view, key }
}

it.each([true, false])('keeps the header and composer idle during continued title input (desktop %s)', async desktop => {
  layout.desktop = desktop
  const { props, view } = titlePane()
  const media = window.matchMedia
  const match = vi.spyOn(window, 'matchMedia').mockImplementation(q => ({ ...media(q), matches: !desktop && q === '(max-width: 767px)' }))
  const renders = vi.spyOn(header, 'IssueHeader')
  try {
    const page = render(view())
    const field = await screen.findByLabelText('Issue title') as HTMLElement & { editor: Editor }
    const breadcrumb = screen.getByLabelText('Issue breadcrumb')
    vi.useFakeTimers()
    act(() => { field.focus(); field.editor.commands.setContent('New') })
    expect(screen.getByText('Saving...')).toBeVisible()
    expect(Composer).toHaveBeenCalled()
    renders.mockClear()
    vi.mocked(Composer).mockClear()
    act(() => { field.editor.commands.setContent('New title') })
    expect(field).toHaveTextContent('New title')
    expect(breadcrumb).toHaveTextContent(props.issue.title)
    expect.soft(renders).not.toHaveBeenCalled()
    expect.soft(Composer).not.toHaveBeenCalled()
    await act(async () => { await vi.advanceTimersByTimeAsync(599) })
    expect(props.onUpdate).not.toHaveBeenCalled()
    await act(async () => { await vi.advanceTimersByTimeAsync(1) })
    expect(props.onUpdate).toHaveBeenCalledExactlyOnceWith({ title: 'New title' })
    if (!desktop) {
      fireEvent.click(screen.getByRole('combobox', { name: /^Change status/ }))
      expect(document.querySelector('.phone-menu-context')).toHaveTextContent('New title')
    }
    page.rerender(view({ ...props.issue, title: 'New title' }))
    expect(breadcrumb).toHaveTextContent('New title')
  } finally {
    vi.useRealTimers()
    renders.mockRestore()
    match.mockRestore()
    layout.desktop = false
  }
})

it('reads current cycle progress only for the visible triage controls', async () => {
  const { props, view } = titlePane()
  const { data, issue } = props
  const { createdAt, updatedAt } = issue
  props.triageView = true
  props.issue = { ...issue, cycleId: 'current' }
  data.issueCollectionPaged = true
  data.cycleSettings[issue.team.id] = { enabled: true } as typeof data.cycleSettings[string]
  data.cycles = [{ id: 'current', number: 1, name: 'Sprint', description: '', teamId: issue.team.id, status: 'current',
    startsAt: createdAt, endsAt: updatedAt, capacity: 4, favorite: false, resources: [], createdAt, updatedAt }]
  const groups = vi.spyOn(api, 'listIssueRecordGroups').mockImplementation(async query => ({
    groups: [{ value: 'current', count: query.filter ? 1 : 4 }],
  }))
  try {
    const { container } = render(view())
    await act(async () => {})
    expect(groups).toHaveBeenCalledTimes(2)
    const ring = container.querySelector('.issue-mobile-properties .cycle-progress-icon__value')
    expect(parseFloat(ring!.getAttribute('stroke-dashoffset')!)).toBeCloseTo(30.095, 2)
  } finally { groups.mockRestore() }
})

it('keeps sub-issue rows mounted while typing and uses the latest navigation callback', async () => {
  const { props, view } = titlePane()
  const title = vi.fn(() => 'Child')
  const child = { ...props.issue, id: 'child', parentId: props.issue.id, get title() { return title() } }
  const parent = { ...props.issue, subIssueIds: [child.id] }
  props.data = { ...props.data, issues: [parent, child] }
  props.onNavigateIssue = vi.fn()
  vi.mocked(props.onUpdate).mockResolvedValue(undefined)
  const { rerender } = render(view(parent))
  const field = await screen.findByLabelText('Issue title') as HTMLElement & { editor: Editor }
  title.mockClear()
  act(() => { field.editor.commands.insertContent('x') })
  expect.soft(title).not.toHaveBeenCalled()
  const navigate = vi.fn()
  props.onNavigateIssue = navigate
  rerender(view(parent))
  fireEvent.click(screen.getByText('Child'))
  await waitFor(() => expect(navigate).toHaveBeenCalledWith(child, undefined))
})

it.each([{ full: true }, { full: false }, { embedded: true }])('keeps current chips after a late edit in %j and its sub-issue rows', mode => {
  const { props, view } = titlePane()
  Object.assign(props, mode)
  const berry = { ...props.data.labels[0], name: 'Berry' }
  const child = { ...props.issue, id: 'child', title: 'Child', parentId: props.issue.id, labels: [berry] }
  const parent = { ...props.issue, labels: [], subIssueIds: [child.id] }
  props.data = { ...props.data, issues: [parent, child], labels: [berry], issueCollectionPaged: true }
  const { rerender, container } = render(view(parent))
  expect(container.querySelector('.detail-sub-issue-row')).toHaveTextContent('Berry')
  props.data = { ...props.data, labels: [{ ...berry, name: 'Blueberry' }] }
  rerender(view(parent))
  const reply = { ...parent, labels: [berry], version: 2 }
  props.data = { ...props.data, issues: [reply, child] }
  rerender(view(reply))
  expect.soft(container.querySelector('.detail-sub-issue-row')).toHaveTextContent('Blueberry')
  expect(container.querySelector('aside.issue-properties')).toHaveTextContent('Blueberry')
})

it('follows the assignee and project directory while keeping the issue labels', () => {
  const { props, view } = titlePane()
  const person = props.data.users[1]
  const issue = { ...props.issue, assignee: person, project: props.data.projects[0], subscriberIds: [person.id] }
  const { rerender, container } = render(view(issue))
  const check = (name: string, project: string) => {
    const rail = within(container.querySelector<HTMLElement>('aside.issue-properties')!)
    expect(rail.getByRole('combobox', { name: `Change assignee. ${name} is assigned` })).toHaveTextContent(name)
    expect(within(screen.getByRole('button', { name: 'Change subscribers' })).getByLabelText(name)).toBeVisible()
    expect(rail.getByRole('combobox', { name: /^(Change project|Add to project)/ })).toHaveTextContent(project)
    expect(rail.getByRole('button', { name: 'Change or add labels. Feature selected' })).toHaveTextContent('Feature')
  }
  check('Teammate', 'Project one')
  const renamed = { ...person, name: 'Renamed', displayName: 'Renamed' }
  props.data = { ...props.data, users: [props.data.viewer, renamed], projects: [] }
  rerender(view({ ...issue, assignee: renamed }))
  check('Renamed', 'Add to project')
})

it('does not repeat the comment draft effect on unchanged detail renders', async () => {
  const real = await vi.importActual<typeof import('@/components/editor/composer')>('@/components/editor/composer')
  const { props, view } = titlePane()
  await vi.mocked(Composer).withImplementation(real.Composer, async () => {
    const page = render(view())
    await screen.findByRole('textbox', { name: 'Leave a comment…' })
    const effects = vi.spyOn(DraftAutosave.prototype, 'pristine', 'get')
    try {
      for (let i = 0; i < 3; i++) page.rerender(view())
      // Three unchanged renders previously ran the draft effect three times. They now run it zero times.
      expect(effects).toHaveBeenCalledTimes(0)
      props.data = { ...props.data, drafts: [] }
      page.rerender(view())
      expect(effects).toHaveBeenCalledTimes(1)
    } finally { effects.mockRestore() }
  })
})

it('offers the refused title for download and leaves the newer title alone on logout', async () => {
  const { props, view } = titlePane()
  const newer = { ...props.issue, title: 'Latest title', version: props.issue.version + 1 }
  vi.mocked(props.onUpdate).mockRejectedValue(new ApiError('Conflict', 409, 'VERSION_CONFLICT', newer))
  const { rerender } = render(view())
  const field = await screen.findByLabelText('Issue title') as HTMLElement & { editor: Editor }
  act(() => { field.editor.commands.setContent('My refused title') })
  await act(async () => { await flushBeforeSessionEnd() })
  rerender(view(newer))
  await act(async () => { await flushBeforeSessionEnd() })
  expect(props.onUpdate).toHaveBeenCalledExactlyOnceWith({ title: 'My refused title' })
  expect(field).toHaveTextContent('Latest title')
  expect(screen.getByRole('link', { name: 'Download local changes' })).toHaveAttribute('href', 'data:text/plain;charset=utf-8,My%20refused%20title')
})

it('removes a recovery when the issue matches it and after saving a new title', async () => {
  const { props, view, key } = titlePane()
  keepTitleRecovery(key, 'same title')
  const { rerender } = render(view())
  const field = await screen.findByLabelText('Issue title') as HTMLElement & { editor: Editor }
  expect(screen.getByText('Unsaved local changes are available to download.')).toBeVisible()
  rerender(view({ ...props.issue, title: 'same title' }))
  expect(readTitleRecovery(key)).toBeUndefined()
  act(() => keepTitleRecovery(key, 'a different draft'))
  vi.mocked(props.onUpdate).mockResolvedValue(undefined)
  act(() => { field.editor.commands.setContent('final title') })
  await act(async () => { await flushBeforeSessionEnd() })
  expect(readTitleRecovery(key)).toBeUndefined()
  expect(screen.queryByText('Unsaved local changes are available to download.')).toBeNull()
  expect(screen.getByText('Saved')).toBeVisible()
})

it('shows the server title and offers the refused text after leaving a focused title conflict', async () => {
  const { props, view, key } = titlePane()
  const other = { ...props.issue, title: 'Other tab' }
  vi.mocked(props.onUpdate).mockRejectedValue(new ApiError('Conflict', 409, 'VERSION_CONFLICT', other))
  const { rerender } = render(view())
  const field = await screen.findByLabelText('Issue title') as HTMLElement & { editor: Editor }
  vi.useFakeTimers()
  try {
    act(() => { field.focus(); field.editor.commands.setContent('My edit') })
    await act(async () => { await vi.advanceTimersByTimeAsync(600) })
  } finally { vi.useRealTimers() }
  rerender(view(other))
  expect(field).toHaveTextContent('My edit')
  expect(readTitleRecovery(key)).toBe('My edit')
  await act(async () => { field.blur() })
  expect(field).toHaveTextContent('Other tab')
  expect(screen.getByRole('link', { name: 'Download local changes' })).toHaveAttribute('href', 'data:text/plain;charset=utf-8,My%20edit')
  expect(props.onUpdate).toHaveBeenCalledOnce()
})

it('offers the edit when the save on blur conflicts without a server title change', async () => {
  const { props, view } = titlePane()
  vi.mocked(props.onUpdate).mockRejectedValue(new ApiError('Conflict', 409, 'VERSION_CONFLICT', props.issue))
  render(view())
  const field = await screen.findByLabelText('Issue title') as HTMLElement & { editor: Editor }
  act(() => { field.focus(); field.editor.commands.setContent('My edit') })
  await act(async () => { field.blur() })
  expect(props.onUpdate).toHaveBeenCalledExactlyOnceWith({ title: 'My edit' })
  expect(field).toHaveTextContent(props.issue.title)
  expect(screen.getByRole('link', { name: 'Download local changes' })).toHaveAttribute('href', 'data:text/plain;charset=utf-8,My%20edit')
})

it('keeps saving continued typing in the focused editor through a title conflict without a notice', async () => {
  const { props, view, key } = titlePane()
  const other = { ...props.issue, title: 'Other tab' }
  let refuse!: () => void
  vi.mocked(props.onUpdate).mockImplementationOnce(() => new Promise((_, reject) => {
    refuse = () => reject(new ApiError('Conflict', 409, 'VERSION_CONFLICT', other))
  })).mockResolvedValue(undefined)
  const { rerender } = render(view())
  const field = await screen.findByLabelText('Issue title') as HTMLElement & { editor: Editor }
  vi.useFakeTimers()
  try {
    act(() => { field.focus(); field.editor.commands.setContent('first edit') })
    await act(async () => { await vi.advanceTimersByTimeAsync(600) })
    act(() => { field.editor.commands.setContent('first edit continued') })
    await act(async () => { refuse() })
    expect(props.onUpdate).toHaveBeenCalledOnce()
    rerender(view(other))
    expect(field).toHaveTextContent('first edit continued')
    expect(screen.queryByText('Unsaved local changes are available to download.')).toBeNull()
    await act(async () => { await vi.advanceTimersByTimeAsync(600) })
    expect(props.onUpdate).toHaveBeenLastCalledWith({ title: 'first edit continued' })
    expect(readTitleRecovery(key)).toBeUndefined()
  } finally { vi.useRealTimers() }
})

it('removes the recovery notice when another tab saves the title', async () => {
  const { view, key } = titlePane()
  keepTitleRecovery(key, 'old draft')
  render(view())
  expect(await screen.findByText('Unsaved local changes are available to download.')).toBeVisible()
  localStorage.removeItem(key)
  act(() => { window.dispatchEvent(new StorageEvent('storage', { key, oldValue: 'old draft' })) })
  expect(screen.queryByText('Unsaved local changes are available to download.')).toBeNull()
  expect(screen.queryByText('Unsaved')).toBeNull()
})

it('keeps a refused sub-issue editable', async () => {
  const { props, view } = titlePane()
  vi.mocked(props.onCreateSubIssue).mockRejectedValueOnce(new Error('Creation failed')).mockResolvedValueOnce(undefined)
  render(view())
  fireEvent.click(screen.getByRole('button', { name: 'Create new sub-issue' }))
  const editor = within(screen.getByLabelText('Discard sub-issue').closest('form')!)
  const title = await editor.findByLabelText('Issue title') as HTMLElement & { editor: Editor }
  act(() => { title.editor.commands.setContent('New child') })
  const submit = () => act(async () => { fireEvent.click(editor.getByRole('button', { name: 'Create' })) })
  await submit()
  expect(props.onCreateSubIssue).toHaveBeenCalledOnce()
  expect(title).toHaveTextContent('New child')
  await submit()
  expect(props.onCreateSubIssue).toHaveBeenCalledTimes(2)
  expect(title).not.toBeInTheDocument()
})

it('keeps the assignee filter focused when sub-issue creation fails', async ({ onTestFinished }) => {
  stubEditorEnvironment()
  onTestFinished(() => { vi.unstubAllGlobals() })
  const { props, view } = titlePane()
  let fail!: (error: Error) => void
  vi.mocked(props.onCreateSubIssue).mockReturnValueOnce(new Promise<void>((_, reject) => { fail = reject }))
  render(view())
  fireEvent.click(screen.getByRole('button', { name: 'Create new sub-issue' }))
  const editor = within(screen.getByLabelText('Discard sub-issue').closest('form')!)
  const title = await editor.findByLabelText('Issue title') as HTMLElement & { editor: Editor }
  await waitFor(() => expect(title).toHaveFocus())
  act(() => { title.editor.commands.setContent('Child') })
  fireEvent.click(editor.getByRole('button', { name: 'Create' }))
  fireEvent.click(editor.getByLabelText(/^Change Assignee/))
  const search = await screen.findByPlaceholderText('Assign to…')
  await waitFor(() => expect(search).toHaveFocus())
  fireEvent.change(search, { target: { value: 'vi' } })
  const frame = controlAnimationFrames()
  await act(async () => { fail(new Error('Creation failed')) })
  frame()
  frame()
  expect(search).toHaveFocus()
  expect(search).toHaveValue('vi')
})

it('protects the pending sub-issue', async () => {
  const { props, view } = titlePane()
  let fail!: (error: Error) => void
  vi.mocked(props.onCreateSubIssue).mockReturnValueOnce(new Promise<void>((_, reject) => { fail = reject }))
  render(view())
  fireEvent.click(screen.getByRole('button', { name: 'Create new sub-issue' }))
  const form = screen.getByLabelText('Discard sub-issue').closest('form')!
  const editor = within(form)
  const title = await editor.findByLabelText('Issue title') as HTMLElement & { editor: Editor }
  act(() => { title.editor.commands.setContent('Child') })
  fireEvent.click(editor.getByRole('button', { name: 'Create' }))
  expect(title).toHaveAttribute('contenteditable', 'false')
  expect(editor.getByTestId('description')).toHaveAttribute('data-readonly', 'true')
  expect(form.querySelector('input[type=file]')).toBeDisabled()
  await act(async () => { fail(new Error('Creation failed')) })
  expect(title).toHaveTextContent('Child')
  expect(title).toHaveAttribute('contenteditable', 'true')
  expect(editor.getByTestId('description')).toHaveAttribute('data-readonly', 'false')
  expect(form.querySelector('input[type=file]')).toBeEnabled()
})

function renderBranchShortcut() {
    layout.desktop=true
    const writeText = vi.fn().mockResolvedValue(undefined)
    Object.defineProperty(navigator, 'clipboard', { configurable: true, value: { writeText } })
    const data=makeBootstrap({cycleSettings:{},teamSettings:{},documents:[],members:[],drafts:[],reviews:[],favorites:[],customers:[],teamMembers:[],userSettings:{},projectTemplates:[],agentSkills:[],customerRequests:[],issueSlas:[],slaRules:[]})
    data.workspaceSettings={...data.workspaceSettings,featureFlags:{releases:false,'customer-requests':false,'triage-intelligence':false}}
    data.userSettings[data.viewer.id] = { gitBranchMoveStarted: true } as typeof data.userSettings[string]
    data.issues[0].state = data.states.find(state => state.type === 'backlog')!
    const props={issue:data.issues[0],data,comments:[],activities:[],onClose:vi.fn(),onUpdate:vi.fn(),onDelete:vi.fn(),onCreateSubIssue:vi.fn(),onReactIssue:vi.fn(),onComment:vi.fn(),onEditComment:vi.fn(),onDeleteComment:vi.fn(),onReactComment:vi.fn(),onRelation:vi.fn(),onDeleteRelation:vi.fn(),onUpload:vi.fn(),onDeleteAttachment:vi.fn()} as ComponentProps<typeof DetailPane>
    render(<MemoryRouter><I18nProvider><TooltipProvider><DetailPane {...props}/></TooltipProvider></I18nProvider></MemoryRouter>)
    return { props, writeText, data, press: () => fireEvent.keyDown(window, { key: '>', code: 'Period', ctrlKey: true, shiftKey: true }) }
}

it('starts work after the detail branch shortcut when enabled', async () => {
    const { props, writeText, data, press } = renderBranchShortcut()
    press()
    expect(writeText).toHaveBeenCalledOnce()
    await waitFor(() => expect(props.onUpdate).toHaveBeenCalledExactlyOnceWith({ stateId: data.states.find(state => state.type === 'started')!.id }))
})

it('keeps copy success and reports one edit error for the detail branch shortcut', async () => {
  const { props, press } = renderBranchShortcut()
  const success = vi.spyOn(toast, 'success').mockReturnValue(0)
  const error = vi.spyOn(toast, 'error').mockReturnValue(0)
  try {
    vi.mocked(props.onUpdate).mockRejectedValueOnce(new Error('Edit failed'))
    await act(async () => { press() })
    expect(success).toHaveBeenCalledExactlyOnceWith('Copied to clipboard')
    expect(error).toHaveBeenCalledExactlyOnceWith('Could not update issue')
  } finally { success.mockRestore(); error.mockRestore() }
})

it('keeps a focused title selection out of teammate updates and Undo', async () => {
  const { props, view } = titlePane()
  const page = render(view())
  const field = await screen.findByLabelText('Issue title') as HTMLElement & { editor: Editor }
  act(() => { field.focus(); field.editor.commands.setTextSelection({ from: 1, to: 5 }) })
  page.rerender(view({ ...props.issue, title: props.issue.title + ' appended' }))
  expect(field.editor.state.selection).toMatchObject({ from: 1, to: 5 })
  act(() => { field.editor.commands.undo() })
  expect(field).toHaveTextContent(props.issue.title)
  await act(async () => field.blur())
  expect(props.onUpdate).not.toHaveBeenCalled()
  expect(field).toHaveTextContent('appended')
  act(() => { field.focus(); field.editor.commands.undo() })
  await act(async () => field.blur())
  expect(props.onUpdate).not.toHaveBeenCalled()
})

it('flushes unsent issue title typing once on Escape after a rename', async () => {
  const { props, view } = titlePane()
  const page = render(view())
  const field = await screen.findByLabelText('Issue title') as HTMLElement & { editor: Editor }
  act(() => { field.focus(); field.editor.commands.insertContent('Local ') })
  page.rerender(view({ ...props.issue, title: 'Latest' }))
  expect(field).toHaveTextContent('Local')
  const title = 'Local ' + props.issue.title
  await act(async () => { fireEvent.keyDown(field, { key: 'Escape' }) })
  expect(field).not.toHaveFocus()
  expect(props.onUpdate).toHaveBeenCalledExactlyOnceWith({ title })
  page.rerender(view({ ...props.issue, title }))
  expect(field).toHaveTextContent(title)
  await act(async () => { await flushBeforeSessionEnd() })
  expect(props.onUpdate).toHaveBeenCalledOnce()
  act(() => { field.focus(); field.editor.commands.setContent('Next') })
  await act(async () => field.blur())
  expect(props.onUpdate).toHaveBeenCalledTimes(2)
  expect(props.onUpdate).toHaveBeenLastCalledWith({ title: 'Next' })
})

it('names the pull request section in Chinese', ({ onTestFinished }) => {
  const { props, view } = titlePane()
  localStorage.setItem('flow:locale', 'zh-CN')
  onTestFinished(() => localStorage.removeItem('flow:locale'))
  props.data.reviews = [{ id: 'review', issueIds: [props.issue.id], title: '修改', status: 'open' } as typeof props.data.reviews[number]]
  render(view())
  expect.soft(screen.queryByLabelText('取消关联拉取请求 修改')).toBeInTheDocument()
  fireEvent.click(screen.getByRole('button', { name: '收起拉取请求部分' }))
  expect(screen.getByRole('button', { name: '展开拉取请求部分' })).toBeVisible()
})
