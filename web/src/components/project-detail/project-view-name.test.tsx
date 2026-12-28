import { act, fireEvent, render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { expect, it, vi } from 'vitest'
import { mentionFixture } from '@/components/editor/mentions/mention-fixtures'
import { toast } from '@/lib/toast'
import { MentionShell, stubEditorEnvironment } from '@/test/mention-host-harness'
import { DEFAULT_PROJECT_ISSUE_DISPLAY } from './project-issue-display'
import { ProjectNewView } from './project-issues'

it('reports a refused project view save and a successful retry in Chinese', async ({ onTestFinished }) => {
  stubEditorEnvironment()
  localStorage.setItem('flow:locale', 'zh-CN')
  const error = vi.spyOn(toast, 'error').mockReturnValue(0)
  const success = vi.spyOn(toast, 'success').mockReturnValue(0)
  onTestFinished(() => {
    error.mockRestore()
    success.mockRestore()
    localStorage.removeItem('flow:locale')
    vi.unstubAllGlobals()
  })
  const data = mentionFixture()
  const save = vi.fn().mockRejectedValueOnce(new Error('Refused')).mockResolvedValue(data.savedViews[0])
  const props = { ...data, issueData: data, project: data.projects[0], projectIssues: [], filters: [], display: DEFAULT_PROJECT_ISSUE_DISPLAY,
    editingView: true, savedView: data.savedViews[0], onUpdateSavedView: save, onOpenSavedView: vi.fn() } as unknown as Parameters<typeof ProjectNewView>[0]
  render(<MentionShell data={data}><ProjectNewView {...props}/></MentionShell>)
  fireEvent.change(screen.getByLabelText('视图名称'), { target: { value: 'Today' } })
  const submit = screen.getByRole('button', { name: '保存更改' })
  await userEvent.click(submit)
  expect.soft(error).toHaveBeenCalledExactlyOnceWith('无法保存项目视图', { description: 'Refused' })
  await userEvent.click(submit)
  expect(success).toHaveBeenCalledExactlyOnceWith('项目视图已保存')
})

it('keeps the project view name on Escape until the user chooses Cancel', ({ onTestFinished }) => {
  stubEditorEnvironment()
  onTestFinished(() => { vi.unstubAllGlobals() })
  const data = mentionFixture(), save = vi.fn(), open = vi.fn()
  const props = { ...data, issueData: data, project: data.projects[0], projectIssues: [], filters: [], display: DEFAULT_PROJECT_ISSUE_DISPLAY,
    editingView: true, onUpdateSavedView: save, onOpenSavedView: open } as unknown as Parameters<typeof ProjectNewView>[0]
  const page = (name: string) => <MentionShell data={data}><ProjectNewView {...props} savedView={{ ...data.savedViews[0], name }}/></MentionShell>
  const { rerender } = render(page('Original'))
  const input = screen.getByLabelText('View name')
  input.focus()
  rerender(page('Renamed'))
  expect(input).toHaveValue('Renamed')
  fireEvent.change(input, { target: { value: 'Local' } })
  rerender(page('Latest'))
  expect(input).toHaveValue('Local')
  fireEvent.keyDown(input, { key: 'Escape' })
  expect(input).toHaveFocus()
  expect(input).toHaveValue('Local')
  expect(open).not.toHaveBeenCalled()
  fireEvent.click(screen.getByRole('button', { name: 'Cancel' }))
  expect(open).toHaveBeenCalledWith(expect.objectContaining({ name: 'Latest' }))
  expect(save).not.toHaveBeenCalled()
})

it('keeps a touched project view name through matching and later peer edits', async ({ onTestFinished }) => {
  stubEditorEnvironment()
  onTestFinished(() => { vi.unstubAllGlobals() })
  const data = mentionFixture(), save = vi.fn().mockResolvedValue(data.savedViews[0]), open = vi.fn()
  const props = { ...data, issueData: data, project: data.projects[0], projectIssues: [], filters: [], display: DEFAULT_PROJECT_ISSUE_DISPLAY,
    editingView: true, onUpdateSavedView: save, onOpenSavedView: open } as unknown as Parameters<typeof ProjectNewView>[0]
  const page = (name: string) => <MentionShell data={data}><ProjectNewView {...props} savedView={{ ...data.savedViews[0], name }}/></MentionShell>
  const { rerender } = render(page('Original'))
  fireEvent.change(screen.getByLabelText('View name'), { target: { value: 'Same' } })
  rerender(page('Same'))
  rerender(page('Third'))
  await act(async () => { fireEvent.click(screen.getByRole('button', { name: 'Save changes' })) })
  expect(save).toHaveBeenCalledWith(data.savedViews[0].id, expect.objectContaining({ name: 'Same' }))
  expect(open).toHaveBeenCalledWith(data.savedViews[0])
})

it.for([false, true])('saves current project view visuals on rename, picked icon %s', async (picked, { onTestFinished }) => {
  stubEditorEnvironment()
  onTestFinished(() => { vi.unstubAllGlobals() })
  const data = mentionFixture(), save = vi.fn().mockResolvedValue(data.savedViews[0])
  const props = { ...data, issueData: data, project: data.projects[0], projectIssues: [], filters: [], display: DEFAULT_PROJECT_ISSUE_DISPLAY,
    editingView: true, onUpdateSavedView: save, onOpenSavedView: vi.fn() } as unknown as Parameters<typeof ProjectNewView>[0]
  const page = (icon: string, color: string) => <MentionShell data={data}>
    <ProjectNewView {...props} savedView={{ ...data.savedViews[0], icon, color }}/>
  </MentionShell>
  const { rerender } = render(page('CustomView', '#123456'))
  fireEvent.change(screen.getByLabelText('View name'), { target: { value: 'Local' } })
  if (picked) {
    fireEvent.click(screen.getByRole('button', { name: 'Choose icon' }))
    fireEvent.click(await screen.findByTitle('Rocket'))
  }
  rerender(page('Star', '#654321'))
  await act(async () => { fireEvent.click(screen.getByRole('button', { name: 'Save changes' })) })
  expect(save).toHaveBeenCalledExactlyOnceWith(data.savedViews[0].id, expect.objectContaining({ name: 'Local', icon: picked ? 'Rocket' : 'Star', color: '#654321' }))
})

it.for([true, false])('keeps the project name read only during save, rename %s', async (rename, { onTestFinished }) => {
  stubEditorEnvironment()
  onTestFinished(() => { vi.unstubAllGlobals() })
  const data = mentionFixture(), save = vi.fn(), open = vi.fn(), user = userEvent.setup()
  const props = { ...data, issueData: data, project: data.projects[0], projectIssues: [], filters: [], display: DEFAULT_PROJECT_ISSUE_DISPLAY,
    editingView: rename, savedView: rename ? data.savedViews[0] : undefined, onUpdateSavedView: save, onCreateSavedView: save,
    onOpenSavedView: open } as unknown as Parameters<typeof ProjectNewView>[0]
  const { unmount } = render(<MentionShell data={data}><ProjectNewView {...props}/></MentionShell>)
  let refuse!: () => void, finish!: () => void
  save.mockReturnValueOnce(new Promise((_, reject) => { refuse = () => reject(new Error('Refused')) }))
    .mockReturnValueOnce(new Promise(resolve => { finish = () => resolve(data.savedViews[0]) }))
  const name = screen.getByLabelText('View name')
  await user.clear(name)
  await user.keyboard('First{Control>}{Enter}{/Control} next')
  expect(name).toHaveFocus()
  expect(name).toHaveValue('First')
  expect(name).toHaveAttribute('readonly')
  const icon = name.parentElement!.querySelector('[aria-label="Choose icon"]')
  expect(icon).toBeDisabled()
  const options = document.querySelector('.project-new-view__tools')
  expect(options).toHaveAttribute('inert')
  await act(async () => refuse())
  expect(icon).toBeEnabled()
  expect(options).not.toHaveAttribute('inert')
  expect(save).toHaveBeenCalledOnce()
  await user.keyboard(' again{Control>}{Enter}{/Control}')
  expect(save).toHaveBeenCalledTimes(2)
  expect(save.mock.calls.map(args => args.at(-1).name)).toEqual(['First', 'First again'])
  unmount()
  await act(async () => finish())
  expect(open).not.toHaveBeenCalled()
})

it('locks an open project icon picker and keeps the HEX draft on refusal', async ({ onTestFinished }) => {
  stubEditorEnvironment()
  onTestFinished(() => { vi.unstubAllGlobals() })
  const data = mentionFixture(), user = userEvent.setup()
  let refuse!: () => void
  const save = vi.fn().mockReturnValueOnce(new Promise((_, reject) => { refuse = () => reject(new Error('Refused')) }))
  const savedView = { ...data.savedViews[0], icon: 'Star', color: '#123456' }
  const props = { ...data, issueData: data, project: data.projects[0], projectIssues: [], filters: [], display: DEFAULT_PROJECT_ISSUE_DISPLAY,
    editingView: true, savedView, onUpdateSavedView: save, onOpenSavedView: vi.fn() } as unknown as Parameters<typeof ProjectNewView>[0]
  render(<MentionShell data={data}><ProjectNewView {...props}/></MentionShell>)
  const name = screen.getByLabelText('View name')
  fireEvent.change(name, { target: { value: 'Local' } })
  await user.click(screen.getByLabelText('Choose icon'))
  const hex = screen.getByLabelText('HEX color')
  fireEvent.change(hex, { target: { value: '#ab' } })
  fireEvent.keyDown(name, { key: 'Enter', ctrlKey: true })
  expect(save).toHaveBeenCalledExactlyOnceWith(savedView.id, expect.objectContaining({ icon: 'Star', color: '#123456' }))
  expect(hex.closest('[inert]')).not.toBeNull()
  expect(screen.getByTitle('Rocket').closest('[inert]')).not.toBeNull()
  await act(async () => refuse())
  expect(hex.closest('[inert]')).toBeNull()
  expect(hex).toHaveValue('#ab')
  fireEvent.change(hex, { target: { value: '#abcdef' } })
  fireEvent.keyDown(hex, { key: 'Enter' })
  await user.click(screen.getByTitle('Rocket'))
  await user.click(screen.getByText('Save changes'))
  expect(save.mock.calls[1][1]).toMatchObject({ icon: 'Rocket', color: '#abcdef' })
})

it.for(['unchanged', 'peer', 'display'])('checks project view changes before saving (%s)', async (mode, { onTestFinished }) => {
  stubEditorEnvironment()
  onTestFinished(() => { vi.unstubAllGlobals() })
  const data = mentionFixture(), save = vi.fn().mockResolvedValue(data.savedViews[0]), open = vi.fn()
  const props = { ...data, issueData: data, project: data.projects[0], projectIssues: [], filters: [],
    editingView: true, onUpdateSavedView: save, onOpenSavedView: open } as unknown as Parameters<typeof ProjectNewView>[0]
  const saved = { ...data.savedViews[0], name: 'Original', display: {} }
  const page = (view: typeof saved, display = DEFAULT_PROJECT_ISSUE_DISPLAY) =>
    <MentionShell data={data}><ProjectNewView {...props} savedView={view} display={display}/></MentionShell>
  const { rerender } = render(page(saved))
  const board = { ...DEFAULT_PROJECT_ISSUE_DISPLAY, layout: 'board' as const }
  const peer = { ...saved, name: 'New', icon: 'Rocket', color: '#654321', display: { layout: 'board' } }
  if (mode === 'peer') rerender(page(peer, board))
  if (mode === 'display') rerender(page(saved, board))
  if (mode === 'unchanged') fireEvent.change(screen.getByLabelText('View name'), { target: { value: ' Original ' } })
  await userEvent.click(screen.getByRole('button', { name: 'Save changes' }))
  if (mode === 'display') expect(save).toHaveBeenCalledWith(saved.id, expect.objectContaining({ display: expect.objectContaining({ layout: 'board' }) }))
  else {
    expect(save).not.toHaveBeenCalled()
    expect(open).toHaveBeenCalledWith(mode === 'peer' ? peer : saved)
  }
})
