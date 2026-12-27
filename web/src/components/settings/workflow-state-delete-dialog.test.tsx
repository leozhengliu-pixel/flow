import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { TeamWorkflowSettings } from './team-workflow-settings'
import { WorkflowStateDeleteDialog } from './workflow-state-delete-dialog'
import { toast } from '@/lib/toast'
import { LOCALE_STORAGE_KEY } from '@/i18n/locale'
import { loadChineseDictionary } from '@/i18n/translate'
import { reorderWorkflowStates, deleteWorkflowState, fetchWorkflowStates, listIssueRecordGroups, updateWorkflowState } from '@/lib/api'
import { makeBootstrap, backlog, started, completed } from '@/test/fixtures'
import type { WorkflowState } from '@/types/flow'

vi.mock('@/lib/api',async importOriginal=>({...await importOriginal<typeof import('@/lib/api')>(),reorderWorkflowStates:vi.fn(),deleteWorkflowState:vi.fn(),fetchWorkflowStates:vi.fn(),listIssueRecordGroups:vi.fn(),updateWorkflowState:vi.fn()}))
const staged:WorkflowState={...started,id:'state-staged',name:'Staged',teamId:'team-1',position:2}
const stateList=[{...backlog,default:true,teamId:'team-1'},{...started,teamId:'team-1'},staged,{...completed,teamId:'team-1'},{...completed,id:'state-canceled',name:'Canceled',type:'canceled' as const,teamId:'team-1'},{...completed,id:'duplicate',name:'Duplicate',type:'canceled' as const,reserved:true,teamId:'team-1'}]
beforeEach(()=>{
  vi.clearAllMocks();localStorage.clear()
  vi.mocked(fetchWorkflowStates).mockResolvedValue(stateList)
  vi.mocked(listIssueRecordGroups).mockResolvedValue({groups:[{value:staged.id,count:75675}]})
  vi.mocked(deleteWorkflowState).mockResolvedValue(undefined)
  vi.mocked(updateWorkflowState).mockResolvedValue(stateList[0])
})
function setup(states:WorkflowState[]=stateList){const data=makeBootstrap({issues:[],issueCollectionPaged:true,states});render(<I18nProvider><TeamWorkflowSettings data={data} team={data.teams[0]} section="statuses" onNavigate={vi.fn()} onReload={vi.fn().mockResolvedValue(undefined)}/></I18nProvider>)}
async function openDelete(){const title=await screen.findByText('Staged');const row=title.closest('.issue-state-row')!;fireEvent.click(within(row as HTMLElement).getByRole('button',{name:'Open menu'}));fireEvent.click(await screen.findByRole('option',{name:'Delete'}));return screen.findByRole('dialog',{name:'Delete issue status'})}
async function chooseReplacement(){fireEvent.click(screen.getByRole('combobox',{name:'Replacement status'}));fireEvent.click(await screen.findByRole('option',{name:'In progress'}))}

describe('workflow status deletion',()=>{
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
    expect(reorderWorkflowStates).toHaveBeenCalledWith('team-1', order.map(state => state.id))
  }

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

  it('shows a move at once and keeps the newer of two moves', async () => {
    const answers: Array<(states: typeof shared) => void> = []
    vi.mocked(reorderWorkflowStates).mockImplementation(() => new Promise(resolve => { answers.push(resolve as (states: typeof shared) => void) }))
    const stagedFirst = () => Boolean(screen.getByText('Staged').compareDocumentPosition(screen.getByText('In progress')) & Node.DOCUMENT_POSITION_FOLLOWING)
    await moveUp()
    expect(stagedFirst()).toBe(true)
    fireEvent.keyDown(screen.getByText('Staged').closest('.issue-state-row')!, { key: 'ArrowDown', altKey: true })
    expect(stagedFirst()).toBe(false)
    const save = (states: typeof shared) => states.map((state, position) => ({ ...state, position, teamId: 'team-1', id: 'team-1_' + state.id }))
    await act(async () => answers[0](save(order) as unknown as typeof shared))
    expect(stagedFirst()).toBe(false)
    await act(async () => answers[1](save(shared) as unknown as typeof shared))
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
