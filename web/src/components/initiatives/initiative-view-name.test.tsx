import { act, fireEvent, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { expect, it, vi } from 'vitest'
import { mentionFixture } from '@/components/editor/mentions/mention-fixtures'
import { MentionShell, stubEditorEnvironment } from '@/test/mention-host-harness'
import { InitiativeDetailPage } from './initiative-detail-page'

it('refreshes the untouched initiative view name and saves continued typing', async ({ onTestFinished }) => {
  stubEditorEnvironment()
  onTestFinished(() => { vi.unstubAllGlobals() })
  const { page, open, rerender, save, data, user } = viewEditor()
  const input = await open('Original')
  await user.click(input)
  rerender(page('Fresh'))
  expect(input).toHaveValue('Fresh')
  await user.clear(input)
  await user.keyboard('Local')
  rerender(page('Remote'))
  expect(input).toHaveFocus()
  await user.keyboard(' more{Escape}')
  expect(save).not.toHaveBeenCalled()
  const next = await open('Remote')
  expect(next).toHaveValue('Remote')
  await user.clear(next)
  await user.keyboard('Again')
  rerender(page('Later'))
  await user.keyboard(' here{Control>}{Enter}{/Control}')
  await waitFor(() => expect(save).toHaveBeenCalledWith(data.savedViews[0].id, expect.objectContaining({ name: 'Again here' })))
})

function viewEditor(route: Partial<Parameters<typeof InitiativeDetailPage>[0]> = {}) {
  const data = mentionFixture({ projectTemplates: [] }), user = userEvent.setup()
  const initiative = { ...data.initiatives[0], notificationRules: {}, updateSchedule: { cadence: 'none' } }
  const save = vi.fn().mockResolvedValue(undefined)
  const page = (name: string, description = 'Old', color = '#123456', id = data.savedViews[0].id, copies: typeof data.savedViews = []) => {
    const savedViews = !name ? [] : [{ ...data.savedViews[0], id, name, description, color, resource: 'initiativeProjects', filters: [{ field: 'initiative', operator: 'is', values: [initiative.id] }] }]
    const props = { ...data, data, initiative, initiativeUpdates: [], tab: 'overview', savedViews: [...savedViews, ...copies], onUpdateSavedView: save, ...route } as unknown as Parameters<typeof InitiativeDetailPage>[0]
    return <MentionShell data={data}><InitiativeDetailPage {...props}/></MentionShell>
  }
  const { rerender } = render(page('Original'))
  const open = async (name: string) => {
    fireEvent.contextMenu(screen.getByRole('link', { name }), { clientX: 40, clientY: 40 })
    await user.click(await screen.findByRole('menuitem', { name: /Edit…/ }))
    return screen.findByLabelText('View name')
  }
  return { page, open, rerender, save, data, user }
}

it.for(['same', 'different'])('keeps the later edit open when a save returns for the %s view', async (mode, { onTestFinished }) => {
  stubEditorEnvironment()
  onTestFinished(() => { vi.unstubAllGlobals() })
  const { page, open, rerender, save, data, user } = viewEditor()
  let finish!: () => void
  save.mockReturnValueOnce(new Promise<void>(resolve => { finish = resolve }))
  const first = await open('Original')
  await user.clear(first)
  await user.type(first, 'First{Control>}{Enter}{/Control}')
  expect(save).toHaveBeenCalledExactlyOnceWith(data.savedViews[0].id, expect.objectContaining({ name: 'First' }))
  rerender(page(''))
  expect(screen.queryByLabelText('View name')).toBeNull()
  const id = mode === 'same' ? data.savedViews[0].id : 'second-view'
  rerender(page('Restored', undefined, undefined, id))
  const next = await open('Restored')
  await user.clear(next)
  await user.type(next, 'Latest')
  await act(async () => finish())
  expect(screen.queryByLabelText('View name')).toHaveValue('Latest')
  expect(save).toHaveBeenCalledOnce()
  await user.keyboard('{Control>}{Enter}{/Control}')
  expect(save).toHaveBeenLastCalledWith(id, expect.objectContaining({ name: 'Latest' }))
  expect(screen.queryByLabelText('View name')).toBeNull()
})

it('requires another Edit after a removed initiative view returns', async ({ onTestFinished }) => {
  stubEditorEnvironment()
  onTestFinished(() => { vi.unstubAllGlobals() })
  const { page, open, rerender, save, user } = viewEditor()
  await user.type(await open('Original'), 'Local')
  rerender(page(''))
  expect(screen.queryByLabelText('View name')).toBeNull()
  rerender(page('Restored'))
  expect(screen.queryByLabelText('View name')).toBeNull()
  expect(await open('Restored')).toHaveValue('Restored')
  expect(save).not.toHaveBeenCalled()
})

it('saves an initiative view rename with the latest untouched description and color', async ({ onTestFinished }) => {
  stubEditorEnvironment()
  onTestFinished(() => { vi.unstubAllGlobals() })
  const { page, open, rerender, save, user } = viewEditor()
  const name = await open('Original')
  await user.clear(name)
  await user.type(name, 'Local')
  rerender(page('Remote', 'New', '#654321'))
  const description = screen.getByLabelText('View description')
  expect(description).toHaveValue('New')
  await user.click(screen.getByRole('button', { name: 'Save' }))
  expect(save).toHaveBeenLastCalledWith(expect.anything(), expect.objectContaining({ name: 'Local', description: 'New', color: '#654321' }))
  await open('Remote')
  await user.clear(screen.getByLabelText('View description'))
  rerender(page('Again', 'Updated'))
  await user.click(screen.getByRole('button', { name: 'Save' }))
  expect(save).toHaveBeenLastCalledWith(expect.anything(), expect.objectContaining({ name: 'Again', description: '' }))
})

it('waits for composition to finish before saving an initiative view', async ({ onTestFinished }) => {
  stubEditorEnvironment()
  onTestFinished(() => { vi.unstubAllGlobals() })
  const { open, save, user } = viewEditor()
  const name = await open('Original')
  fireEvent.compositionStart(name)
  fireEvent.keyDown(name, { key: 'Enter', ctrlKey: true, isComposing: true })
  expect(save).not.toHaveBeenCalled()
  fireEvent.compositionEnd(name)
  await user.clear(name)
  await user.type(name, 'Final{Control>}{Enter}{/Control}')
  expect(save).toHaveBeenCalledExactlyOnceWith(expect.anything(), expect.objectContaining({ name: 'Final' }))
})

it('keeps touched initiative view fields through matching and later peer edits', async ({ onTestFinished }) => {
  stubEditorEnvironment()
  onTestFinished(() => { vi.unstubAllGlobals() })
  const { page, open, rerender, save, user } = viewEditor()
  fireEvent.change(await open('Original'), { target: { value: 'Same' } })
  fireEvent.change(screen.getByLabelText('View description'), { target: { value: 'Same' } })
  rerender(page('Same', 'Same'))
  rerender(page('Third', 'Third'))
  await user.click(screen.getByRole('button', { name: 'Save' }))
  expect(save).toHaveBeenCalledWith(expect.anything(), expect.objectContaining({ name: 'Same', description: 'Same' }))
  expect(await open('Third')).toHaveValue('Third')
  expect(screen.getByLabelText('View description')).toHaveValue('Third')
})

it('keeps the initiative view open on Escape during composition', async ({ onTestFinished }) => {
  stubEditorEnvironment()
  onTestFinished(() => { vi.unstubAllGlobals() })
  const { open, save } = viewEditor()
  const name = await open('Original')
  fireEvent.change(name, { target: { value: 'Draft' } })
  fireEvent.keyDown(name, { key: 'Escape', isComposing: true })
  expect(screen.queryByLabelText('View name')).toHaveValue('Draft')
  fireEvent.keyDown(name, { key: 'Escape' })
  expect(screen.queryByLabelText('View name')).toBeNull()
  expect(save).not.toHaveBeenCalled()
})

function newViewEditor(nameLabel = 'All projects') {
  const data = mentionFixture({ projectTemplates: [] })
  const initiative = { ...data.initiatives[0], notificationRules: {}, updateSchedule: { cadence: 'none' } }
  const cancel = vi.fn(), create = vi.fn(), open = vi.fn()
  const props = { ...data, data, initiative, initiativeUpdates: [], tab: 'new', onTabChange: cancel,
    onOpenView: open, onCreateSavedView: create } as unknown as Parameters<typeof InitiativeDetailPage>[0]
  const { unmount } = render(<MentionShell data={data}><InitiativeDetailPage {...props}/></MentionShell>)
  const roadmap = Object.assign(document.querySelector<HTMLElement>('.li-roadmap')!, { scrollTo: vi.fn() })
  return { unmount, name: screen.getByLabelText(nameLabel), cancel, create, open, data, roadmap }
}

it('centers the Chinese initiative timeline from both Today buttons', async ({ onTestFinished }) => {
  stubEditorEnvironment()
  localStorage.setItem('flow:locale', 'zh-CN')
  onTestFinished(() => { vi.unstubAllGlobals(); localStorage.removeItem('flow:locale') })
  const { roadmap } = newViewEditor('所有项目')
  await act(async () => { await new Promise(requestAnimationFrame) })
  roadmap.scrollTo.mockClear()
  fireEvent.click(screen.getByRole('button', { name: '将时间线居中到今天' }))
  expect(roadmap.scrollTo).toHaveBeenCalledOnce()
  const [target] = roadmap.scrollTo.mock.calls[0]
  roadmap.scrollTo.mockClear()
  fireEvent.scroll(roadmap, { target: { scrollLeft: 100 } })
  fireEvent.click(screen.getByRole('button', { name: '今天' }))
  expect(roadmap.scrollTo).toHaveBeenCalledExactlyOnceWith(target)
})

it('ignores Enter and Escape during composition in a new initiative view', ({ onTestFinished }) => {
  stubEditorEnvironment()
  onTestFinished(() => { vi.unstubAllGlobals() })
  const { name, cancel, create } = newViewEditor()
  fireEvent.change(name, { target: { value: 'Draft' } })
  fireEvent.keyDown(name, { key: 'Escape', isComposing: true })
  expect(cancel).not.toHaveBeenCalled()
  fireEvent.keyDown(name, { key: 'Enter', ctrlKey: true, isComposing: true })
  expect(create).not.toHaveBeenCalled()
  fireEvent.keyDown(name, { key: 'Escape' })
  expect(cancel).toHaveBeenCalledWith('projects')
})

it('keeps a refused initiative view rename ready for retry', async ({ onTestFinished }) => {
  stubEditorEnvironment()
  onTestFinished(() => { vi.unstubAllGlobals() })
  const { open, save, user, data } = viewEditor()
  save.mockRejectedValueOnce(new Error('Refused'))
  const name = await open('Original')
  fireEvent.change(name, { target: { value: 'Retry' } })
  await user.click(screen.getByRole('button', { name: 'Save' }))
  expect(screen.getByLabelText('View name')).toHaveValue('Retry')
  await user.click(screen.getByRole('button', { name: 'Save' }))
  expect(save).toHaveBeenCalledTimes(2)
  expect(save).toHaveBeenLastCalledWith(data.savedViews[0].id, expect.objectContaining({ name: 'Retry' }))
  expect(screen.queryByLabelText('View name')).toBeNull()
})

it('keeps a refused new initiative view ready for retry', async ({ onTestFinished }) => {
  stubEditorEnvironment()
  onTestFinished(() => { vi.unstubAllGlobals() })
  const { name, create, open, data } = newViewEditor()
  create.mockRejectedValueOnce(new Error('Refused')).mockResolvedValue(data.savedViews[0])
  fireEvent.change(name, { target: { value: 'Retry' } })
  const submit = () => act(async () => { fireEvent.keyDown(name, { key: 'Enter', ctrlKey: true }) })
  await submit()
  expect(name).toHaveValue('Retry')
  expect(open).not.toHaveBeenCalled()
  await submit()
  expect(create).toHaveBeenCalledTimes(2)
  expect(create).toHaveBeenLastCalledWith(expect.objectContaining({ name: 'Retry' }))
  expect(open).toHaveBeenCalledOnce()
})

it.for([true, false])('keeps initiative fields read only during save, rename %s', async (rename, { onTestFinished }) => {
  stubEditorEnvironment()
  onTestFinished(() => { vi.unstubAllGlobals() })
  const user = userEvent.setup()
  const editor = rename ? viewEditor() : newViewEditor()
  const [name, save] = 'save' in editor ? [await editor.open('Original'), editor.save] : [editor.name, editor.create]
  const description = screen.getByLabelText(rename ? 'View description' : 'Description (optional)')
  let refuse!: () => void
  save.mockReturnValueOnce(new Promise((_, reject) => { refuse = () => reject(new Error('Refused')) }))
  await user.clear(name)
  await user.keyboard('First{Control>}{Enter}{/Control} next')
  expect(name).toHaveFocus()
  expect(name).toHaveValue('First')
  expect(name).toHaveAttribute('readonly')
  expect(description).toHaveAttribute('readonly')
  const icon = name.parentElement!.querySelector('[aria-label="Choose icon"]')
  expect(icon).toBeDisabled()
  const options = document.querySelector('.li-new-view__controls')
  if (!rename) expect(options).toHaveAttribute('inert')
  await act(async () => refuse())
  expect(icon).toBeEnabled()
  if (!rename) expect(options).not.toHaveAttribute('inert')
  expect(name).toHaveFocus()
  await user.keyboard(' again')
  expect(name).toHaveValue('First again')
  expect(description).not.toHaveAttribute('readonly')
  expect(save).toHaveBeenCalledOnce()
  expect(save.mock.calls[0].at(-1)).toMatchObject({ name: 'First' })
})

it.for(['after two letters', 'after three letters'])('keeps the latest initiative filter when the first save returns %s', async (timing, { onTestFinished }) => {
  stubEditorEnvironment()
  onTestFinished(() => { vi.unstubAllGlobals() })
  const { page, rerender, user, data, save } = viewEditor({ tab: 'view', viewId: 'first' })
  const publish = (query: string) => {
    data.savedViews[0] = { ...data.savedViews[0], display: { query } }
    rerender(page('Original', undefined, undefined, 'first'))
  }
  publish('')
  Object.assign(document.querySelector<HTMLElement>('.li-roadmap')!, { scrollTo: vi.fn() })
  const replies: (() => void)[] = []
  save.mockImplementation(() => new Promise<void>(resolve => replies.push(resolve)))
  await user.click(screen.getByRole('button', { name: 'Add filter' }))
  const input = await screen.findByLabelText('Filter projects')
  const early = timing === 'after two letters'
  const query = early ? 'xyz' : 'abc'
  const typed = early ? query.slice(0, 2) : query
  await user.type(input, typed)
  expect(input).toHaveFocus()
  expect(input).toHaveValue(typed)
  expect.soft(save).toHaveBeenCalledOnce()
  expect(save.mock.calls[0]).toMatchObject(['first', { display: { query: query[0] } }])
  await act(async () => replies[0]())
  publish(query[0])
  expect(input).toHaveValue(typed)
  expect(input).toHaveFocus()
  expect(save).toHaveBeenCalledTimes(2)
  expect(save.mock.calls[1]).toMatchObject(['first', { display: { query: typed } }])
  if (early) await user.keyboard(query[2])
  expect(input).toHaveValue(query)
  await act(async () => replies[1]())
  if (early) {
    publish(typed)
    expect(input).toHaveValue(query)
    await act(async () => replies[2]())
  }
  expect(save).toHaveBeenCalledTimes(early ? 3 : 2)
  expect(save.mock.calls.at(-1)).toMatchObject(['first', { display: { query } }])
  publish(query)
  expect(input).toHaveValue(query)
  expect(input).toHaveFocus()
  publish('remote')
  expect(input).toHaveValue('remote')
})

it('saves initiative filters independently and clears both filters in one queued edit', async ({ onTestFinished }) => {
  stubEditorEnvironment()
  onTestFinished(() => { vi.unstubAllGlobals() })
  const route = { tab: 'view' as const, viewId: 'first' }
  const { page, rerender, user, data, save } = viewEditor(route)
  const visit = async (id: string) => {
    route.viewId = id
    data.savedViews[0] = { ...data.savedViews[0], display: id === 'first' ? { health: 'onTrack' } : {} }
    rerender(page('Original', undefined, undefined, id))
    Object.assign(document.querySelector<HTMLElement>('.li-roadmap')!, { scrollTo: vi.fn() })
    await user.click(screen.getByRole('button', { name: 'Add filter' }))
    return screen.findByLabelText('Filter projects')
  }
  let finish!: () => void
  save.mockReturnValueOnce(new Promise<void>(resolve => { finish = resolve }))
  await user.type(await visit('first'), 'x')
  await user.click(screen.getByRole('menuitem', { name: 'Clear filters' }))
  expect(save).toHaveBeenCalledOnce()
  const second = await visit('second')
  await user.type(second, 'y')
  expect(save.mock.calls[1]).toMatchObject(['second', { display: { query: 'y' } }])
  await act(async () => finish())
  expect(save).toHaveBeenCalledTimes(3)
  expect(save.mock.calls[2]).toMatchObject(['first', { display: { query: '', health: '' } }])
  expect(second).toHaveFocus()
  expect(second).toHaveValue('y')
})

it.for(['new', 'view'] as const)('keeps the next initiative %s open after a late duplicate', async (tab, { onTestFinished }) => {
  stubEditorEnvironment()
  onTestFinished(() => { vi.unstubAllGlobals() })
  let finish!: () => void
  const route = {
    tab: 'view' as 'view' | 'new', viewId: 'first', onOpenView: vi.fn(),
    onCreateSavedView: vi.fn(),
  }
  const { page, rerender, user, data, save } = viewEditor(route)
  route.onCreateSavedView.mockReturnValueOnce(new Promise(resolve => { finish = () => resolve(copy) }))
  rerender(page('Original', undefined, undefined, 'first'))
  Object.assign(document.querySelector<HTMLElement>('.li-roadmap')!, { scrollTo: vi.fn() })
  fireEvent.contextMenu(screen.getByRole('link', { name: 'Original' }), { clientX: 40, clientY: 40 })
  await user.click(await screen.findByRole('menuitem', { name: /Duplicate…/ }))
  expect(route.onCreateSavedView).toHaveBeenCalledOnce()
  const copy = { ...data.savedViews[0], ...route.onCreateSavedView.mock.calls[0][0], id: 'copy' }
  route.tab = tab
  route.viewId = 'second'
  rerender(page('Next', undefined, undefined, 'second'))
  Object.assign(document.querySelector<HTMLElement>('.li-roadmap')!, { scrollTo: vi.fn() })
  if (tab === 'new') await user.type(screen.getByLabelText('All projects'), 'Latest')
  let complete!: () => void
  if (tab === 'view') {
    save.mockReturnValueOnce(new Promise<void>(resolve => { complete = resolve }))
    await user.click(screen.getByRole('button', { name: 'Add filter' }))
    const input = await screen.findByLabelText('Filter projects')
    await user.click(input)
    await user.paste('Latest')
    expect(save).toHaveBeenCalledOnce()
  }
  await act(async () => finish())
  rerender(page('Next', undefined, undefined, 'second', [copy]))
  if (tab === 'new') {
    expect(screen.getByLabelText('All projects')).toHaveValue('Latest')
    expect(screen.getByLabelText('All projects')).toHaveFocus()
  } else {
    expect(screen.getByRole('link', { name: 'Next', hidden: true })).toHaveAttribute('aria-current', 'page')
    expect(save).toHaveBeenCalledOnce()
    const input = screen.getByLabelText('Filter projects')
    expect(input).toHaveFocus()
    expect(input).toHaveValue('Latest')
    await user.keyboard('x')
    expect(input).toHaveValue('Latestx')
    expect(input).toHaveFocus()
    expect(save).toHaveBeenCalledOnce()
    await act(async () => complete())
    expect(save).toHaveBeenCalledTimes(2)
    expect(save.mock.calls[1]).toMatchObject(['second', { display: { query: 'Latestx' } }])
  }
  expect(route.onOpenView).not.toHaveBeenCalled()
})

it('leaves the new initiative view in place when an earlier create succeeds', async ({ onTestFinished }) => {
  stubEditorEnvironment()
  onTestFinished(() => { vi.unstubAllGlobals() })
  const { name, create, open, data, unmount } = newViewEditor()
  let finish!: () => void
  create.mockReturnValueOnce(new Promise(resolve => { finish = () => resolve(data.savedViews[0]) }))
  fireEvent.change(name, { target: { value: 'First' } })
  fireEvent.keyDown(name, { key: 'Enter', ctrlKey: true })
  unmount()
  const next = newViewEditor()
  fireEvent.change(next.name, { target: { value: 'Latest' } })
  await act(async () => finish())
  expect(next.name).toHaveValue('Latest')
  expect(open).not.toHaveBeenCalled()
  expect(next.create).not.toHaveBeenCalled()
})

it.for([true, false])('closes an unchanged initiative view without saving, peer refresh %s', async (peer, { onTestFinished }) => {
  stubEditorEnvironment()
  onTestFinished(() => { vi.unstubAllGlobals() })
  const { page, open, rerender, save, user } = viewEditor()
  const input = await open('Original')
  if (peer) rerender(page('Updated', 'New', '#654321'))
  else fireEvent.change(input, { target: { value: ' Original ' } })
  await user.click(screen.getByRole('button', { name: 'Save' }))
  expect(save).not.toHaveBeenCalled()
  expect(input).not.toBeInTheDocument()
})
