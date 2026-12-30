import { clearSessionCaches } from '@/lib/session-cache-registry'
import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { TeamWorkflowSettings } from './team-workflow-settings'
import { WorkflowStateDeleteDialog } from './workflow-state-delete-dialog'
import { toast } from '@/lib/toast'
import { LOCALE_STORAGE_KEY } from '@/i18n/locale'
import { loadChineseDictionary } from '@/i18n/translate'
import { ApiError, reorderWorkflowStates, deleteWorkflowState, fetchWorkflowStates, listIssueRecordGroups, updateWorkflowState } from '@/lib/api'
import { makeBootstrap, backlog, started, completed } from '@/test/fixtures'
import type { WorkflowState } from '@/types/flow'

vi.mock('@/lib/api',async importOriginal=>({...await importOriginal<typeof import('@/lib/api')>(),reorderWorkflowStates:vi.fn(),deleteWorkflowState:vi.fn(),fetchWorkflowStates:vi.fn(),listIssueRecordGroups:vi.fn(),updateWorkflowState:vi.fn()}))
const staged:WorkflowState={...started,id:'state-staged',name:'Staged',teamId:'team-1',position:2}
const stateList=[{...backlog,default:true,teamId:'team-1'},{...started,teamId:'team-1'},staged,{...completed,teamId:'team-1'},{...completed,id:'state-canceled',name:'Canceled',type:'canceled' as const,teamId:'team-1'},{...completed,id:'duplicate',name:'Duplicate',type:'canceled' as const,reserved:true,teamId:'team-1'}]
beforeEach(()=>{
  vi.clearAllMocks();localStorage.clear()
  vi.mocked(fetchWorkflowStates).mockReset().mockResolvedValue(stateList)
  vi.mocked(reorderWorkflowStates).mockReset()
  vi.mocked(listIssueRecordGroups).mockResolvedValue({groups:[{value:staged.id,count:75675}]})
  vi.mocked(deleteWorkflowState).mockResolvedValue(undefined)
  vi.mocked(updateWorkflowState).mockResolvedValue(stateList[0])
})
function setup(states:WorkflowState[]=stateList){const data=makeBootstrap({issues:[],issueCollectionPaged:true,states});render(<I18nProvider><TeamWorkflowSettings data={data} team={data.teams[0]} section="statuses" onNavigate={vi.fn()} onReload={vi.fn().mockResolvedValue(undefined)}/></I18nProvider>)}
async function openDelete(){const title=await screen.findByText('Staged');const row=title.closest('.issue-state-row')!;fireEvent.click(within(row as HTMLElement).getByRole('button',{name:'Open menu'}));fireEvent.click(await screen.findByRole('option',{name:'Delete'}));return screen.findByRole('dialog',{name:'Delete issue status'})}
async function chooseReplacement(){fireEvent.click(screen.getByRole('combobox',{name:'Replacement status'}));fireEvent.click(await screen.findByRole('option',{name:'In progress'}))}

describe('workflow status deletion',()=>{
  const deletionLimit = 'This change exceeds the configured transaction limit. Nothing was changed. If there are linked issues, move some first, including archived issues. An administrator can temporarily raise server.database.maxTransactionBytes.'
  it.each([['en-US', deletionLimit], ['zh-CN', '此次更改超出了配置的事务大小限制，未做任何更改。如有关联事项，请先移出一部分，包括已归档的事项。管理员可以临时调高 server.database.maxTransactionBytes。']])('shows status deletion advice in the %s dialog', async (locale, message) => {
    localStorage.setItem(LOCALE_STORAGE_KEY, locale)
    await loadChineseDictionary()
    vi.mocked(deleteWorkflowState).mockRejectedValueOnce(new ApiError(deletionLimit, 413, 'INVALID_INPUT'))
    render(<I18nProvider><WorkflowStateDeleteDialog teamId="team-1" state={staged} states={stateList} usage={625} loading={false} onRetry={vi.fn()} onClose={vi.fn()} onDeleted={vi.fn()} onDefaultChanged={vi.fn()} /></I18nProvider>)
    fireEvent.click(screen.getByRole('combobox'))
    fireEvent.click(await screen.findByRole('option', { name: 'In progress' }))
    fireEvent.click(screen.getByRole('button', { name: locale === 'zh-CN' ? '删除状态' : 'Delete status' }))
    expect(await within(screen.getByRole('dialog')).findByRole('alert')).toHaveTextContent(message)
  })

  it('offers retry after a stalled usage read and enables sorting after retry', async () => {
    vi.useFakeTimers()
    try {
      vi.mocked(listIssueRecordGroups).mockImplementationOnce((_, signal) => new Promise((_, reject) => {
        signal?.addEventListener('abort', () => reject(signal.reason))
      }))
      setup()
      await act(async () => { await vi.advanceTimersByTimeAsync(30_000) })
      expect(screen.getByRole('alert')).toHaveTextContent('Could not load issue statuses')
      expect(vi.mocked(listIssueRecordGroups).mock.calls[0][1]?.aborted).toBe(true)
      await act(async () => { fireEvent.click(screen.getByRole('button', { name: 'Try again' })) })
      expect(screen.getByText(/75675/)).toBeVisible()
      expect(screen.getByText('Staged').closest('.issue-state-row')).toHaveAttribute('draggable', 'true')
    } finally { vi.useRealTimers() }
  })

  it('waits for usage before allowing moves and shows the count on deletion', async () => {
    let finish!: () => void
    vi.mocked(listIssueRecordGroups).mockImplementationOnce(() => new Promise(resolve => {
      finish = () => resolve({ groups: [{ value: staged.id, count: 75675 }] })
    }))
    vi.mocked(reorderWorkflowStates).mockImplementationOnce(() => new Promise(() => {}))
    setup()
    const row = screen.getByText('Staged').closest('.issue-state-row')!
    fireEvent.keyDown(row, { key: 'ArrowUp', altKey: true })
    await act(async () => finish())
    const dialog = await openDelete()
    expect.soft(dialog).toHaveTextContent('75,675 issues will be moved.')
    expect(reorderWorkflowStates).not.toHaveBeenCalled()
  })

  it('uses grouped server counts in paged workspaces and requires an explicit replacement',async()=>{
    setup()
    await waitFor(()=>expect(listIssueRecordGroups).toHaveBeenCalledWith({teamId:'team-1',includeSubTeams:false,groupBy:'status',archived:'all'},expect.any(AbortSignal)))
    await screen.findByText(/75675/)
    await openDelete()
    expect(screen.getByText('75,675 issues will be moved.')).toBeInTheDocument()
    expect(screen.getByRole('button',{name:'Delete status'})).toBeDisabled()
    expect(deleteWorkflowState).not.toHaveBeenCalled()
    await chooseReplacement()
    fireEvent.click(screen.getByRole('button',{name:'Delete status'}))
    await waitFor(()=>expect(deleteWorkflowState).toHaveBeenCalledWith('team-1',staged.id,started.id))
  })

  it('keeps failures in the dialog with retry and displays deleting while the request runs',async()=>{
    setup();await openDelete();await chooseReplacement()
    vi.mocked(deleteWorkflowState).mockRejectedValueOnce(new Error('Status changed; retry'))
    fireEvent.click(screen.getByRole('button',{name:'Delete status'}))
    expect(await screen.findByRole('alert')).toHaveTextContent('Status changed; retry')
    let resolve!:()=>void
    vi.mocked(deleteWorkflowState).mockImplementationOnce(()=>new Promise(done=>{resolve=done}))
    fireEvent.click(screen.getByRole('button',{name:'Delete status'}))
    expect(screen.getByRole('button',{name:'Deleting…'})).toBeDisabled()
    expect(screen.getByRole('button',{name:'Cancel'})).toBeDisabled()
    resolve()
    await waitFor(()=>expect(screen.queryByRole('dialog',{name:'Delete issue status'})).not.toBeInTheDocument())
  })

  it('does not turn a failed group query into a zero count and can retry',async()=>{
    vi.mocked(listIssueRecordGroups).mockRejectedValueOnce(new Error('Count unavailable'))
    setup()
    await waitFor(()=>expect(screen.getByRole('alert')).toHaveTextContent('Count unavailable'))
    await openDelete()
    expect(screen.getByRole('button',{name:'Delete status'})).toBeDisabled()
    const dialog=screen.getByRole('dialog',{name:'Delete issue status'})
    fireEvent.click(within(dialog).getByRole('button',{name:'Try again'}))
    await screen.findByText('75,675 issues will be moved.')
    expect(deleteWorkflowState).not.toHaveBeenCalled()
  })

  it('requires a separate explicit default change before allowing deletion',async()=>{
    const state={...staged,default:true}
    const onDefaultChanged=vi.fn().mockResolvedValue(undefined)
    const props={teamId:'team-1',states:stateList,usage:0,loading:false,onRetry:vi.fn(),onClose:vi.fn(),onDeleted:vi.fn().mockResolvedValue(undefined),onDefaultChanged}
    const view=render(<I18nProvider><WorkflowStateDeleteDialog {...props} state={state}/></I18nProvider>)
    await chooseReplacement()
    expect(screen.getByRole('button',{name:'Delete status'})).toBeDisabled()
    fireEvent.click(screen.getByRole('button',{name:'Set replacement as default'}))
    await waitFor(()=>expect(updateWorkflowState).toHaveBeenCalledWith('team-1',started.id,{default:true}))
    expect(deleteWorkflowState).not.toHaveBeenCalled()
    view.rerender(<I18nProvider><WorkflowStateDeleteDialog {...props} state={{...state,default:false}}/></I18nProvider>)
    await waitFor(()=>expect(screen.getByRole('button',{name:'Delete status'})).toBeEnabled())
  })

  it('still confirms zero-usage deletion and requires choosing a different status',async()=>{
    vi.mocked(listIssueRecordGroups).mockResolvedValue({groups:[]})
    setup()
    await waitFor(()=>expect(screen.queryByText('Loading issue statuses…')).not.toBeInTheDocument())
    await openDelete()
    expect(screen.getByText('0 issues will be moved.')).toBeInTheDocument()
    expect(screen.getByRole('button',{name:'Delete status'})).toBeDisabled()
    await chooseReplacement()
    fireEvent.click(screen.getByRole('button',{name:'Delete status'}))
    await waitFor(()=>expect(deleteWorkflowState).toHaveBeenCalledWith('team-1',staged.id,started.id))
  })

  it('keeps the final status and reserved duplicate undeletable, with explicit layout classes',async()=>{
    setup();await screen.findByText(/75675/)
    const row=screen.getByText('Done').closest('.issue-state-row') as HTMLElement
    fireEvent.click(within(row).getByRole('button',{name:'Open menu'}))
    expect(await screen.findByRole('option',{name:'Delete'})).toBeDisabled()
    expect(row.querySelector('.issue-status-mark > svg')).toHaveAttribute('width','14')
    expect(row.querySelector('.ip-status-copy')).not.toBeNull()
    expect(row.querySelector('.ip-status-drag-handle')).toBeNull()
    const duplicates=screen.getAllByText('Duplicate')
    const duplicateRow=duplicates.map(item=>item.closest('.issue-state-row')).find(Boolean) as HTMLElement
    expect(within(duplicateRow).queryByRole('button',{name:'Open menu'})).not.toBeInTheDocument()
    expect(deleteWorkflowState).not.toHaveBeenCalled()
  })
})

describe('first workflow reorder', () => {
  const shared = stateList.map(state => ({ ...state, teamId: undefined }))
  const order = [shared[0], shared[2], shared[1], ...shared.slice(3)]
  async function moveUp() {
    vi.mocked(fetchWorkflowStates).mockResolvedValueOnce(shared).mockImplementation(() => new Promise(() => {}))
    setup(shared)
    await screen.findByText(/75675/)
    fireEvent.keyDown(screen.getByText('Staged').closest('.issue-state-row')!, { key: 'ArrowUp', altKey: true })
    expect(reorderWorkflowStates).toHaveBeenCalledWith('team-1', order.map(state => state.id), 'workspace')
  }

  const copied = (states: WorkflowState[]) => states.map((state, position) => ({ ...state, position, teamId: 'team-1', id: 'team-1_' + state.id }))
  const stagedFirst = () => Boolean(screen.getByText('Staged').compareDocumentPosition(screen.getByText('In progress')) & Node.DOCUMENT_POSITION_FOLLOWING)
  const moveDown = () => fireEvent.keyDown(screen.getByText('Staged').closest('.issue-state-row')!, { key: 'ArrowDown', altKey: true })
  function pendingStates() {
    let resolve!: (states: WorkflowState[]) => void, reject!: (error: Error) => void
    const promise = new Promise<WorkflowState[]>((done, fail) => { resolve = done; reject = fail })
    return { promise, resolve, reject }
  }

  it.each(['during', 'after'])('keeps the second of two quick moves when a late reload arrives %s the save', async timing => {
    const first = pendingStates(), second = pendingStates(), late = pendingStates()
    vi.mocked(reorderWorkflowStates).mockReturnValueOnce(first.promise).mockReturnValueOnce(second.promise)
    await moveUp()
    vi.mocked(fetchWorkflowStates).mockReturnValueOnce(late.promise)
    await act(async () => first.resolve(copied(order)))
    expect(fetchWorkflowStates).toHaveBeenCalledTimes(2)
    moveDown()
    expect(stagedFirst()).toBe(false)
    if (timing === 'after') await act(async () => second.resolve(copied(shared)))
    await act(async () => late.resolve(copied(order)))
    expect(stagedFirst()).toBe(false)
    if (timing === 'during') await act(async () => second.resolve(copied(shared)))
    expect(stagedFirst()).toBe(false)
  })

  it('restores the last confirmed order after two refusals', async () => {
    const first = pendingStates(), second = pendingStates()
    vi.mocked(reorderWorkflowStates).mockReturnValueOnce(first.promise).mockReturnValueOnce(second.promise)
    await moveUp()
    moveDown()
    await act(async () => first.reject(new Error('First refusal')))
    expect(reorderWorkflowStates).toHaveBeenCalledTimes(2)
    await act(async () => second.reject(new Error('Second refusal')))
    expect(stagedFirst()).toBe(false)
  })

  it('keeps the confirmed first move and copied IDs when the second save fails', async () => {
    const first = pendingStates(), second = pendingStates()
    vi.mocked(reorderWorkflowStates).mockReturnValueOnce(first.promise).mockReturnValueOnce(second.promise)
    await moveUp()
    moveDown()
    await act(async () => first.resolve(copied(order)))
    expect(stagedFirst()).toBe(false)
    await act(async () => second.reject(new Error('Second refusal')))
    expect(stagedFirst()).toBe(true)
    expect(screen.getByText(/75675/).closest('a')?.href).toContain('team-1_' + staged.id)
  })

  it('keeps text entered during the first reorder and saves it with the copied ID', async () => {
    const first = pendingStates()
    vi.mocked(reorderWorkflowStates).mockReturnValueOnce(first.promise)
    await moveUp()
    fireEvent.click(within(screen.getByText('Staged').closest('.issue-state-row') as HTMLElement).getByRole('button', { name: 'Open menu' }))
    fireEvent.click(await screen.findByRole('option', { name: 'Edit' }))
    const input = screen.getByRole('textbox', { name: 'Name' })
    fireEvent.change(input, { target: { value: 'Reviewed' } })
    await act(async () => first.resolve(copied(order)))
    expect(screen.queryByDisplayValue('Reviewed')).toBe(input)
    fireEvent.click(screen.getByRole('button', { name: 'Submit' }))
    expect(updateWorkflowState).toHaveBeenCalledWith('team-1', 'team-1_' + staged.id, expect.objectContaining({ name: 'Reviewed' }))
  })

  it('reloads the saved order after a conflict with another editor', async () => {
    const first = pendingStates()
    vi.mocked(reorderWorkflowStates).mockReturnValueOnce(first.promise).mockResolvedValueOnce(copied(shared))
    await moveUp()
    moveDown()
    vi.mocked(fetchWorkflowStates).mockResolvedValueOnce(copied(order))
    await act(async () => first.reject(new ApiError('This item changed in another session', 409, 'VERSION_CONFLICT')))
    expect(reorderWorkflowStates).toHaveBeenCalledTimes(1)
    expect(fetchWorkflowStates).toHaveBeenCalledTimes(2)
    expect(stagedFirst()).toBe(true)
  })

  it('uses the returned team IDs for a rename before refresh finishes', async () => {
    const saved = order.map((state, position) => ({ ...state, position, teamId: 'team-1', id: 'team-1_' + state.id }))
    vi.mocked(reorderWorkflowStates).mockResolvedValueOnce(saved)
    await moveUp()
    await waitFor(() => expect(screen.getByText(/75675/).closest('a')?.href).toContain(saved[1].id))
    const row = screen.getByText('Staged').closest('.issue-state-row') as HTMLElement
    fireEvent.click(within(row).getByRole('button', { name: 'Open menu' }))
    fireEvent.click(await screen.findByRole('option', { name: 'Edit' }))
    fireEvent.change(screen.getByRole('textbox', { name: 'Name' }), { target: { value: 'Reviewed' } })
    fireEvent.click(screen.getByRole('button', { name: 'Submit' }))
    expect(updateWorkflowState).toHaveBeenCalledWith('team-1', saved[1].id, expect.objectContaining({ name: 'Reviewed' }))
  })

  it('uses both team IDs after changing a shared default in the delete dialog', async () => {
    const initial = shared.map(state => ({ ...state, default: state.id === staged.id }))
    const saved = initial.map(state => ({ ...state, id: 'team-1_' + state.id, teamId: 'team-1', default: state.id === started.id }))
    vi.mocked(fetchWorkflowStates).mockResolvedValueOnce(initial).mockResolvedValue(saved)
    vi.mocked(updateWorkflowState).mockResolvedValueOnce(saved[1])
    setup(initial)
    await screen.findByText(/75675/)
    await openDelete()
    await chooseReplacement()
    fireEvent.click(screen.getByRole('button', { name: 'Set replacement as default' }))
    await waitFor(() => expect(screen.getByRole('button', { name: 'Delete status' })).toBeEnabled())
    fireEvent.click(screen.getByRole('button', { name: 'Delete status' }))
    expect(deleteWorkflowState).toHaveBeenCalledWith('team-1', saved[2].id, saved[1].id)
  })

  it('ends a queued reorder without starting new status reads after sign-out', async () => {
    const first = pendingStates()
    vi.mocked(reorderWorkflowStates).mockReturnValueOnce(first.promise)
    await moveUp()
    moveDown()
    cleanup()
    clearSessionCaches()
    await act(async () => first.resolve(copied(order)))
    expect(reorderWorkflowStates).toHaveBeenCalledOnce()
    expect.soft(fetchWorkflowStates).toHaveBeenCalledOnce()
    expect(listIssueRecordGroups).toHaveBeenCalledOnce()
  })

  it('stops queued status moves after sign-out', async () => {
    const first = pendingStates()
    vi.mocked(reorderWorkflowStates).mockReturnValueOnce(first.promise).mockResolvedValueOnce(copied(shared))
    await moveUp()
    moveDown()
    expect(reorderWorkflowStates).toHaveBeenCalledOnce()
    clearSessionCaches()
    await act(async () => first.resolve(copied(order)))
    expect(reorderWorkflowStates).toHaveBeenCalledOnce()
  })

  it('posts both moves to the original workspace across navigation', async () => {
    const api = await vi.importActual<typeof import('@/lib/api')>('@/lib/api')
    vi.mocked(reorderWorkflowStates).mockImplementation(api.reorderWorkflowStates)
    const first = pendingStates()
    const workspaces: (string | null)[] = []
    const post = vi.spyOn(globalThis, 'fetch').mockImplementation(async (url, init) => {
      if (url !== '/api/teams/team-1/states/reorder') return Response.json([])
      workspaces.push(new Headers(init?.headers).get('X-Workspace-Key'))
      return Response.json(workspaces.length === 1 ? await first.promise : copied(shared))
    })
    const path = window.location.href
    try {
      window.history.replaceState(null, '', '/workspace')
      vi.mocked(fetchWorkflowStates).mockResolvedValueOnce(shared)
      setup(shared)
      await screen.findByText(/75675/)
      fireEvent.keyDown(screen.getByText('Staged').closest('.issue-state-row')!, { key: 'ArrowUp', altKey: true })
      moveDown()
      expect(workspaces).toEqual(['workspace'])
      window.history.replaceState(null, '', '/other')
      await act(async () => first.resolve(copied(order)))
      expect(workspaces).toEqual(['workspace', 'workspace'])
    } finally {
      window.history.replaceState(null, '', path)
      post.mockRestore()
    }
  })

  it('shows a move at once and keeps the newer of two moves', async () => {
    const answers: Array<(states: WorkflowState[]) => void> = []
    vi.mocked(reorderWorkflowStates).mockImplementation(() => new Promise(resolve => { answers.push(resolve) }))
    await moveUp()
    expect(stagedFirst()).toBe(true)
    fireEvent.keyDown(screen.getByText('Staged').closest('.issue-state-row')!, { key: 'ArrowDown', altKey: true })
    expect(stagedFirst()).toBe(false)
    expect(reorderWorkflowStates).toHaveBeenCalledTimes(1)
    await act(async () => answers[0](copied(order)))
    expect(stagedFirst()).toBe(false)
    expect(reorderWorkflowStates).toHaveBeenLastCalledWith('team-1', copied(shared).map(state => state.id), 'workspace')
    expect(fetchWorkflowStates).toHaveBeenCalledTimes(1)
    await act(async () => answers[1](copied(shared)))
    expect(stagedFirst()).toBe(false)
    expect(screen.getByText(/75675/).closest('a')?.href).toContain('team-1_' + staged.id)
    vi.mocked(reorderWorkflowStates).mockReset()
  })

  const refusal = 'This change exceeds the configured transaction limit. Nothing was changed. An administrator can temporarily raise server.database.maxTransactionBytes for this change.'
  it.each([['en-US', refusal], ['zh-CN', '此次更改超出了配置的事务大小限制，未做任何更改。管理员可以为此次更改临时调高 server.database.maxTransactionBytes。']])('keeps the old order and explains the limit in %s', async (locale, message) => {
    localStorage.setItem(LOCALE_STORAGE_KEY, locale)
    await loadChineseDictionary()
    const error = vi.spyOn(toast, 'error').mockReturnValue('error')
    vi.mocked(reorderWorkflowStates).mockRejectedValueOnce(new Error(refusal))
    await moveUp()
    await waitFor(() => expect(error).toHaveBeenCalledWith(message))
    expect(screen.getByText('In progress').compareDocumentPosition(screen.getByText('Staged')) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy()
    error.mockRestore()
  })
})

describe('workflow refresh', () => {
  const data = makeBootstrap({ states: [], issueCollectionPaged: true })
  const page = (current = data) => <I18nProvider><TeamWorkflowSettings data={current} team={current.teams[0]}
    section="statuses" onNavigate={vi.fn()} onReload={vi.fn()}/></I18nProvider>

  it('keeps the focused count until the updated statuses and counts arrive', async () => {
    const view = render(page())
    const count = await screen.findByText(/75675/)
    count.focus()
    let finish!: () => void
    vi.mocked(listIssueRecordGroups).mockImplementationOnce(() => new Promise(resolve => {
      finish = () => resolve({ groups: [{ value: started.id, count: 2 }] })
    }))
    vi.mocked(fetchWorkflowStates).mockResolvedValueOnce(stateList.filter(state => state.id !== staged.id))
    view.rerender(page({ ...data, states: [...data.states] }))
    expect(screen.queryByText(/Loading issue statuses/)).toBeNull()
    expect(count).toHaveFocus()
    expect(screen.getByText('Staged')).toBeVisible()
    await act(async () => finish())
    expect(screen.queryByText('Staged')).toBeNull()
    expect(screen.getByText('2 issues')).toBeVisible()
  })

  it('discards the accepted statuses on refusal and loads a changed viewer separately', async () => {
    const view = render(page())
    await screen.findByText(/75675/)
    vi.mocked(fetchWorkflowStates).mockRejectedValueOnce(new ApiError('Refused', 403))
    view.rerender(page({ ...data, states: [...data.states] }))
    expect(await screen.findByRole('alert')).toHaveTextContent('Refused')
    expect(screen.queryByText('Staged')).toBeNull()
    expect(screen.queryByText(/75675/)).toBeNull()
    fireEvent.click(screen.getByRole('button', { name: 'Try again' }))
    await screen.findByText(/75675/)
    vi.mocked(fetchWorkflowStates).mockImplementationOnce(() => new Promise(() => {}))
    view.rerender(page({ ...data, viewer: { ...data.viewer, id: 'next' } }))
    expect(screen.getByText(/Loading issue statuses/)).toBeVisible()
    expect(screen.queryByText('Staged')).toBeNull()
    expect(screen.queryByText(/75675/)).toBeNull()
  })

  it('shares reads across 50 foreign issue edits and applies the trailing count', async () => {
    const outside = { ...data.issues[0], team: { ...data.teams[0], id: 'other' } }
    const view = render(page({ ...data, issues: [outside] }))
    await screen.findByText(/75675/)
    vi.clearAllMocks()
    vi.useFakeTimers()
    try {
      for (let i = 1; i <= 50; ++i) {
        if (i === 50) vi.mocked(listIssueRecordGroups).mockResolvedValueOnce({ groups: [{ value: staged.id, count: 7 }] })
        view.rerender(page({ ...data, issues: [{ ...outside, description: String(i), version: i }] }))
        await act(async () => { await vi.advanceTimersByTimeAsync(5) })
        if (i === 1) expect(fetchWorkflowStates).toHaveBeenCalledTimes(1)
      }
      await act(async () => { await vi.advanceTimersByTimeAsync(5000) })
      expect([vi.mocked(fetchWorkflowStates).mock.calls.length, vi.mocked(listIssueRecordGroups).mock.calls.length]).toEqual([2, 2])
      expect(screen.getByText('7 issues')).toBeVisible()
      for (const version of [51, 52]) view.rerender(page({ ...data, issues: [{ ...outside, version }] }))
      await act(async () => { await vi.advanceTimersByTimeAsync(1000) })
      expect(listIssueRecordGroups).toHaveBeenCalledTimes(4)
      vi.mocked(listIssueRecordGroups).mockResolvedValueOnce({ groups: [{ value: staged.id, count: 8 }] })
      view.rerender(page({ ...data, issues: [{ ...outside, version: 53 }] }))
      await act(async () => { await vi.advanceTimersByTimeAsync(1000) })
      expect(screen.getByText('8 issues')).toBeVisible()
      expect(listIssueRecordGroups).toHaveBeenCalledTimes(5)
    } finally { vi.useRealTimers() }
  })
})

describe('status read order', () => {
  const data = makeBootstrap({ states: [], issueCollectionPaged: true })
  const page = (current = data, onReload = vi.fn()) => <I18nProvider><TeamWorkflowSettings data={current} team={current.teams[0]}
    section="statuses" onNavigate={vi.fn()} onReload={onReload}/></I18nProvider>
  const reviewed = stateList.map(state => state === staged ? { ...state, name: 'Reviewed' } : state)
  function hold() {
    let finish!: () => void, refuse!: () => void
    vi.mocked(listIssueRecordGroups).mockImplementationOnce(() => new Promise((resolve, reject) => {
      finish = () => resolve({ groups: [{ value: staged.id, count: 1 }] })
      refuse = () => reject(new ApiError('Refused', 403))
    }))
    return { finish: () => finish(), refuse: () => refuse() }
  }
  async function edit() {
    const row = screen.getByText('Staged').closest('.issue-state-row') as HTMLElement
    fireEvent.click(within(row).getByRole('button', { name: 'Open menu' }))
    fireEvent.click(await screen.findByRole('option', { name: 'Edit' }))
    fireEvent.change(screen.getByLabelText('Name'), { target: { value: 'Reviewed' } })
  }
  const submit = () => act(async () => { fireEvent.click(screen.getByRole('button', { name: 'Submit' })) })

  it('clears an earlier failure when the trailing read succeeds', async () => {
    const view = render(page())
    await screen.findByText(/75675/)
    vi.useFakeTimers()
    try {
      const first = hold()
      view.rerender(page({ ...data }))
      view.rerender(page({ ...data }))
      await act(async () => first.refuse())
      expect(screen.getByRole('alert')).toHaveTextContent('Refused')
      vi.mocked(fetchWorkflowStates).mockResolvedValueOnce(reviewed)
      await act(async () => { await vi.advanceTimersByTimeAsync(1000) })
      const row = screen.getByText('Reviewed').closest('.issue-state-row')
      expect(screen.queryByRole('alert')).toBeNull()
      expect(row).toHaveTextContent('75675 issues')
      expect(row).toHaveAttribute('draggable', 'true')
    } finally { vi.useRealTimers() }
  })

  it('refreshes the parent once when a later automatic read wins after a rename', async () => {
    const reload = vi.fn()
    const view = render(page(data, reload))
    await screen.findByText(/75675/)
    await edit()
    const immediate = hold()
    await submit()
    vi.mocked(fetchWorkflowStates).mockResolvedValueOnce(reviewed)
    view.rerender(page({ ...data }, reload))
    await screen.findByText('Reviewed')
    await act(async () => immediate.finish())
    expect(screen.getByText('Reviewed')).toBeVisible()
    expect(screen.getByText(/75675/)).toBeVisible()
    expect(reload).toHaveBeenCalledOnce()
  })

  it('keeps the explicit reload when an earlier automatic read finishes', async () => {
    const view = render(page())
    await screen.findByText(/75675/)
    const first = hold()
    view.rerender(page({ ...data }))
    await edit()
    vi.mocked(fetchWorkflowStates).mockResolvedValueOnce(reviewed)
    await submit()
    expect(screen.getByText('Reviewed')).toBeVisible()
    await act(async () => first.finish())
    expect(screen.queryByText('Staged')).toBeNull()
    expect(screen.getByText(/75675/)).toBeVisible()
  })

  it.each([true, false])('checks an explicit refusal against later reads, superseded %s', async superseded => {
    const reload = vi.fn()
    const view = render(page(data, reload))
    await screen.findByText(/75675/)
    await edit()
    const immediate = hold()
    await submit()
    if (superseded) {
      vi.mocked(fetchWorkflowStates).mockResolvedValueOnce(reviewed)
      view.rerender(page({ ...data }, reload))
      await screen.findByText('Reviewed')
    }
    await act(async () => immediate.refuse())
    expect(reload).toHaveBeenCalledOnce()
    if (superseded) {
      expect(screen.queryByRole('alert')).toBeNull()
      expect(screen.getByText('Reviewed')).toBeVisible()
    } else {
      expect(screen.queryByText('Staged')).toBeNull()
      expect(screen.getByRole('alert')).toHaveTextContent('Refused')
    }
  })

  it.each(['epoch', 'role'])('drops the open editor and prior counts on a new %s', async kind => {
    const view = render(page())
    await screen.findByText(/75675/)
    await edit()
    const next = hold()
    view.rerender(page(kind === 'role' ? { ...data, viewerRole: 'admin' } : {
      ...data, sync: { schema: 2, authzEpoch: 'next', head: '1', capabilities: [], collections: {}, revision: 0 },
    }))
    expect(screen.queryByLabelText('Name')).toBeNull()
    expect(screen.queryByText(/75675/)).toBeNull()
    await act(async () => next.finish())
    expect(screen.getByText('1 issue')).toBeVisible()
  })
})
