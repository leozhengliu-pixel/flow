import { act, fireEvent, render, screen } from '@testing-library/react'
import type { Editor } from '@tiptap/react'
import type { ComponentProps } from 'react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { MentionShell, stubEditorEnvironment } from '@/test/mention-host-harness'
import { ProjectOverview } from '@/components/project-detail/project-overview'
import { InitiativeDetailPage } from '@/components/initiatives/initiative-detail-page'
import { clearSessionCaches } from '@/lib/session-cache-registry'
import { mentionFixture } from './mentions/mention-fixtures'

beforeEach(stubEditorEnvironment)
afterEach(() => { vi.unstubAllGlobals() })

function overview(label: string, initial = 'Original', id?: string) {
  const data = mentionFixture({ projectTemplates: [] })
  const save = vi.fn().mockResolvedValue(undefined)
  const field = label.split(' ')[1]
  const milestone = label.startsWith('Milestone')
  const initiative = label.startsWith('Initiative')
  const view = (value: string) => {
    const change = { [field]: value, ...(id && { id }) }
    const project = { ...data.projects[0], ...(!milestone && change), milestones: milestone ? [{ ...data.projects[0].milestones![0], ...change }] : [] }
    const props = { ...data, data, issueData: data, project, projectUpdates: [], projectIssues: [], save, onUpdateMilestone: save,
      initiative: { ...data.initiatives[0], ...change, notificationRules: {}, updateSchedule: { cadence: 'none' } },
      initiativeUpdates: [], tab: 'overview', onUpdate: save }
    return <MentionShell data={data}>{initiative
      ? <InitiativeDetailPage {...props as unknown as ComponentProps<typeof InitiativeDetailPage>}/>
      : <ProjectOverview {...props as unknown as ComponentProps<typeof ProjectOverview>}/>}</MentionShell>
  }
  const page = render(view(initial))
  if (milestone) fireEvent.click(screen.getByLabelText(field === 'name' ? 'Rename Original' : 'Expand'))
  return { ...page, save, refresh: (text: string) => page.rerender(view(text)), patch: () => save.mock.calls[0]?.at(-1) }
}

describe('reopening a milestone', () => {
  it.each(['name', 'description'])('keeps a refused milestone %s in the row for retry', async field => {
    const { save, refresh, type, blur, writes } = await editField('Milestone ' + field)
    const request = pendingSave()
    save.mockReturnValueOnce(request.promise)
    type('Mine')
    await blur()
    if (field === 'description') fireEvent.click(screen.getByLabelText('Collapse'))
    expect(screen.queryByLabelText('Milestone ' + field)).toBeNull()
    await act(async () => request.refuse())
    refresh('Foreign')
    const box = await reopenMilestone(field)
    expect(writes()).toEqual(['Mine'])
    await act(async () => { box.focus(); box.blur() })
    expect(writes()).toEqual(['Mine', 'Mine'])
  })

  it.each(['name', 'description'])('reopens a pending milestone %s without sending twice', async field => {
    const { save, refresh, type, blur, writes } = await editField('Milestone ' + field)
    const request = pendingSave()
    save.mockReturnValueOnce(request.promise)
    type('Mine')
    await blur()
    if (field === 'description') fireEvent.click(screen.getByLabelText('Collapse'))
    const box = await reopenMilestone(field)
    act(() => { box.focus(); box.blur() })
    await act(async () => request.accept())
    refresh('Mine')
    refresh('Latest')
    if (field === 'name') expect(screen.getByLabelText('Rename Latest')).toHaveTextContent('Latest')
    else expect(box).toHaveTextContent('Latest')
    expect(writes()).toEqual(['Mine'])
  })
})

async function reopenMilestone(field: string) {
  if (field === 'name') expect(screen.getByLabelText('Rename Mine')).toHaveTextContent('Mine')
  fireEvent.click(screen.getByLabelText(field === 'name' ? 'Rename Mine' : 'Expand'))
  const box = await screen.findByLabelText('Milestone ' + field)
  if (field === 'name') expect(box).toHaveValue('Mine')
  else expect(box).toHaveTextContent('Mine')
  return box
}

it.each(['name', 'description'])('saves another milestone %s after a refused save', async field => {
  const { save } = overview('Milestone ' + field)
  save.mockRejectedValueOnce(new Error('Milestone refused'))
  for (const text of ['First', 'Second']) {
    if (field === 'name') {
      if (text === 'Second') fireEvent.click(screen.getByLabelText('Rename First'))
      const name = screen.getByLabelText('Milestone name')
      fireEvent.change(name, { target: { value: text } })
      fireEvent.keyDown(name, { key: 'Enter' })
    } else {
      const box = await screen.findByLabelText('Milestone description') as HTMLElement & { editor: Editor }
      act(() => { box.focus(); box.editor.commands.setContent(text) })
      act(() => box.blur())
    }
    await act(async () => {})
  }
  expect(save.mock.calls.map(args => args.at(-1))).toEqual([{ [field]: 'First' }, { [field]: 'Second' }])
})

it.each(['Project name', 'Project summary', 'Milestone name', 'Initiative name', 'Initiative summary'])('keeps the selection and saves continued typing in %s', async label => {
  const { refresh, patch, save } = overview(label)
  const input = screen.getByLabelText(label) as HTMLInputElement
  input.focus()
  refresh('New')
  expect(input).toHaveValue('New')
  fireEvent.change(input, { target: { value: 'Typing' } })
  input.setSelectionRange(1, 4)
  refresh('Remote')
  expect(input).toHaveFocus()
  expect(input).toHaveValue('Typing')
  expect([input.selectionStart, input.selectionEnd]).toEqual([1, 4])
  fireEvent.change(input, { target: { value: input.value + ' more' } })
  fireEvent.keyDown(input, { key: 'Enter' })
  if (label === 'Project summary') {
    expect(input).toHaveFocus()
    expect(save).not.toHaveBeenCalled()
    act(() => input.blur())
  }
  expect(input).not.toHaveFocus()
  expect(patch()).toEqual({ [label.split(' ')[1]]: 'Typing more' })
  expect(save).toHaveBeenCalledOnce()
  refresh('Typing more')
  await act(async () => { await save.mock.results[0].value })
  refresh('Latest')
  if (label === 'Milestone name') fireEvent.click(screen.getByLabelText('Rename Latest'))
  expect(screen.getByLabelText(label)).toHaveValue('Latest')
})

it.each(['Project name', 'Project summary'])('keeps %s focused on Escape and saves on the next blur', label => {
  const { refresh, patch, save } = overview(label)
  const input = screen.getByLabelText(label)
  input.focus()
  fireEvent.change(input, { target: { value: 'Typing' } })
  refresh('Remote')
  fireEvent.keyDown(input, { key: 'Escape' })
  expect(input).toHaveFocus()
  expect(input).toHaveValue('Typing')
  expect(save).not.toHaveBeenCalled()
  act(() => input.blur())
  expect(patch()).toEqual({ [label.split(' ')[1]]: 'Typing' })
  expect(save).toHaveBeenCalledOnce()
})

it.each(['Initiative name', 'Initiative summary'])('saves %s when Escape blurs the field', label => {
  const { refresh, patch, save } = overview(label)
  const input = screen.getByLabelText(label)
  input.focus()
  fireEvent.change(input, { target: { value: 'Typing' } })
  refresh('Remote')
  fireEvent.keyDown(input, { key: 'Escape' })
  expect(input).not.toHaveFocus()
  expect(patch()).toEqual({ [label.split(' ')[1]]: 'Typing' })
  expect(save).toHaveBeenCalledOnce()
  expect(input).toHaveValue('Remote')
  refresh('Typing')
  expect(input).toHaveValue('Typing')
})

it('cancels a milestone rename to the latest saved value on Escape', () => {
  const { refresh, save } = overview('Milestone name')
  const input = screen.getByLabelText('Milestone name')
  input.focus()
  fireEvent.change(input, { target: { value: 'Typing' } })
  refresh('Remote')
  fireEvent.change(input, { target: { value: 'More' } })
  fireEvent.keyDown(input, { key: 'Escape' })
  expect(input).not.toHaveFocus()
  fireEvent.click(screen.getByLabelText('Rename Remote'))
  expect(screen.getByLabelText('Milestone name')).toHaveValue('Remote')
  expect(save).not.toHaveBeenCalled()
})

it.each(['Project description', 'Milestone description', 'Initiative description'])('saves %s on blur even when the last change came from a teammate', async label => {
  const { refresh, patch, save } = overview(label)
  const box = await screen.findByLabelText(label) as HTMLElement & { editor: Editor }
  act(() => { box.focus(); box.editor.commands.insertContent('Local ') })
  refresh('Remote')
  expect(box).toHaveFocus()
  expect(box).toHaveTextContent('Local Original')
  act(() => box.blur())
  expect(patch()).toEqual({ description: 'Local Original' })
  refresh('Local Original')
  await act(async () => { await save.mock.results[0].value })
  act(() => box.focus())
  refresh('New')
  expect(box).toHaveTextContent('Local Original')
  act(() => box.blur())
  expect(box).toHaveTextContent('New')
  expect(save).toHaveBeenCalledOnce()
  act(() => box.focus())
  act(() => { box.editor.commands.insertContent('Again ') })
  refresh('')
  expect(box).toHaveTextContent('Again')
  act(() => { box.editor.commands.insertContent('more ') })
  refresh('Latest')
  const edited = box.editor.getMarkdown()
  expect(edited).toContain('Again more')
  fireEvent.keyDown(box, { key: 'Escape' })
  expect(box).toHaveFocus()
  expect(box.editor.getMarkdown()).toBe(edited)
  expect(save).toHaveBeenCalledOnce()
  act(() => box.blur())
  expect(save).toHaveBeenCalledTimes(2)
  const saved = label === 'Initiative description' ? edited : edited.trim()
  expect(save.mock.calls.at(-1)?.at(-1)).toEqual({ description: saved })
  refresh(saved)
  act(() => { box.focus(); box.editor.commands.setTextSelection(1); box.editor.commands.insertContent('Next '); box.blur() })
  expect(save.mock.calls.at(-1)?.at(-1)).toEqual({ description: 'Next ' + saved })
})

it('leaves no project name to save after navigating away from the editor', () => {
  const { refresh, save, unmount } = overview('Project name')
  const input = screen.getByLabelText('Project name')
  input.focus()
  fireEvent.change(input, { target: { value: 'Typing' } })
  refresh('Remote')
  expect(input).toHaveValue('Typing')
  unmount()
  expect(save).not.toHaveBeenCalled()
  overview('Project name')
  expect(screen.getByLabelText('Project name')).toHaveValue('Original')
})

const descriptions = ['Project description', 'Milestone description', 'Initiative description']
const fields = ['Project name', 'Project summary', 'Initiative name', 'Initiative summary', ...descriptions]

describe.each(descriptions)('%s history', label => {
  it.each([true, false])('keeps Undo for a confirmed save until a replacement, replaced %s', async replaced => {
    const { refresh, save } = overview(label)
    const box = await screen.findByLabelText(label) as HTMLElement & { editor: Editor }
    const { editor } = box
    act(() => { box.focus(); editor.chain().selectAll().insertContent('Mine').run() })
    await act(async () => box.blur())
    expect(save.mock.calls.map(args => args.at(-1))).toEqual([{ description: 'Mine' }])
    refresh('Mine')
    act(() => box.focus())
    if (replaced) {
      refresh('Foreign')
      expect(editor.getText()).toBe('Mine')
      act(() => box.blur())
      expect(editor.getText()).toBe('Foreign')
      act(() => box.focus())
    }
    act(() => { editor.commands.undo() })
    expect(editor.getText()).toBe(replaced ? 'Foreign' : 'Original')
    await act(async () => box.blur())
    expect(save.mock.calls.map(args => args.at(-1).description)).toEqual(replaced ? ['Mine'] : ['Mine', 'Original'])
  })
})

it.each(descriptions)('keeps a selection and Undo local in %s across a refresh', async label => {
  const { refresh, save } = overview(label)
  const box = await screen.findByLabelText(label) as HTMLElement & { editor: Editor }
  act(() => { box.focus(); box.editor.commands.setTextSelection({ from: 1, to: 4 }) })
  refresh('Original appended')
  expect(box.editor.state.selection).toMatchObject({ from: 1, to: 4 })
  act(() => { box.editor.commands.undo(); box.blur() })
  expect(save).not.toHaveBeenCalled()
  expect(box).toHaveTextContent('Original appended')
  act(() => { box.focus(); box.editor.commands.undo(); box.editor.commands.setTextSelection({ from: 1, to: 4 }) })
  refresh('Another')
  act(() => { box.editor.commands.insertContent('ABC') })
  expect(box).toHaveTextContent('ABCginal appended')
  act(() => { box.editor.commands.undo() })
  expect(box).toHaveTextContent('Original appended')
})

async function editField(label: string, initial?: string, id?: string) {
  const page = overview(label, initial, id)
  const box = await screen.findByLabelText(label) as HTMLInputElement & { editor?: Editor }
  const type = (value: string) => act(() => {
    box.focus()
    if (box.editor) box.editor.commands.setContent(value)
    else fireEvent.change(box, { target: { value } })
  })
  const blur = () => act(async () => { box.focus(); box.blur() })
  const read = () => box.editor?.getText() ?? box.value
  const writes = () => page.save.mock.calls.map(args => args.at(-1)[label.split(' ')[1]])
  return { ...page, type, blur, read, writes }
}

it.each(fields)('retains %s after refusal and retries once on the next blur', async label => {
  const { save, type, blur, refresh, read, writes } = await editField(label)
  let refuse!: () => void
  save.mockImplementationOnce(() => new Promise((_, reject) => { refuse = () => reject(new Error('Refused')) }))
  type('Mine')
  await blur()
  await blur()
  expect(writes()).toEqual(['Mine'])
  await act(async () => refuse())
  refresh('Foreign')
  expect(read()).toBe('Mine')
  await blur()
  expect(writes()).toEqual(['Mine', 'Mine'])
  refresh('Mine')
  refresh('Latest')
  expect(read()).toBe('Latest')
})

it.each(fields)('saves a return to the previous %s across a late confirmation', async label => {
  const { type, blur, refresh, read, writes } = await editField(label)
  type('Pending')
  await blur()
  type('Original')
  refresh('Pending')
  expect(read()).toBe('Original')
  await blur()
  expect(writes()).toEqual(['Pending', 'Original'])
  refresh('Original')
  refresh('Latest')
  expect(read()).toBe('Latest')
})

it.each([...descriptions, 'Project summary', 'Initiative summary'])('keeps %s cleared while a save is pending', async label => {
  const { type, blur, refresh, read, writes, save } = await editField(label, '')
  const first = pendingSave(), second = pendingSave()
  save.mockReturnValueOnce(first.promise).mockReturnValueOnce(second.promise)
  type('Temporary')
  await blur()
  type('')
  await blur()
  expect(writes()).toEqual(['Temporary', ''])
  refresh('Temporary')
  await act(async () => first.accept())
  expect(read()).toBe('')
  refresh('')
  await act(async () => second.accept())
  type('Final')
  await blur()
  expect(writes()).toEqual(['Temporary', '', 'Final'])
})

it.each(['Project name', 'Initiative name', 'Project summary', 'Initiative summary'])('checks whether %s can be cleared', async label => {
  const { type, refresh, read, writes, blur } = await editField(label)
  const summary = label.endsWith('summary')
  type('   ')
  refresh('Renamed')
  await blur()
  expect(writes()).toEqual(summary ? [''] : [])
  expect(read()).toBe(summary ? '' : 'Renamed')
  if (summary) refresh('')
  type('')
  await blur()
  expect(writes()).toEqual(summary ? [''] : [])
  refresh('Latest')
  expect(read()).toBe('Latest')
})

function pendingSave() {
  let accept!: () => void, refuse!: () => void
  const promise = new Promise<void>((resolve, reject) => { accept = resolve; refuse = () => reject(new Error('Refused')) })
  return { promise, accept, refuse }
}

it.each(['Initiative name', 'Initiative summary'])('shows a refused %s before retrying after Escape', async label => {
  const { type, save, refresh, blur, read, writes } = await editField(label)
  const request = pendingSave()
  save.mockReturnValueOnce(request.promise)
  type('Mine')
  fireEvent.keyDown(screen.getByLabelText(label), { key: 'Escape' })
  expect(writes()).toEqual(['Mine'])
  await act(async () => request.refuse())
  refresh('Foreign')
  expect(read()).toBe('Mine')
  await blur()
  expect(writes()).toEqual(['Mine', 'Mine'])
  refresh('Mine')
  refresh('Latest')
  expect(read()).toBe('Latest')
})

it.each(fields)('releases %s when the return save finishes first without a changed snapshot', async label => {
  const { save, type, refresh, blur, read, writes } = await editField(label)
  const first = pendingSave(), last = pendingSave()
  save.mockReturnValueOnce(first.promise).mockReturnValueOnce(last.promise)
  type('Pending')
  await blur()
  type('Original')
  await blur()
  await blur()
  expect(writes()).toEqual(['Pending', 'Original'])
  refresh('Original')
  await act(async () => last.accept())
  await act(async () => first.accept())
  refresh('Foreign')
  expect(read()).toBe('Foreign')
  await blur()
  type(read() + '!')
  await blur()
  expect(writes()).toEqual(['Pending', 'Original', 'Foreign!'])
})

it.each(fields)('uses the accepted spelling of %s, then the next refresh', async label => {
  const { save, type, refresh, blur, read, writes } = await editField(label)
  const request = pendingSave()
  save.mockReturnValueOnce(request.promise)
  type('Mine')
  await blur()
  refresh('MINE')
  expect(read()).toBe('Mine')
  await act(async () => request.accept())
  expect(read()).toBe('MINE')
  refresh('Later')
  expect(read()).toBe('Later')
  await blur()
  expect(writes()).toEqual(['Mine'])
})

it.each(fields.slice(0, 4))('keeps a space typed in %s during a save', async label => {
  const { save, type, refresh, blur, read, writes } = await editField(label)
  const request = pendingSave()
  save.mockReturnValueOnce(request.promise)
  type('Hello')
  await blur()
  type('Hello ')
  refresh('Hello')
  await act(async () => request.accept())
  expect(read()).toBe('Hello ')
  type(read() + 'world')
  await blur()
  expect(writes()).toEqual(['Hello', 'Hello world'])
})

it('isolates a refused save after leaving the project', async () => {
  const old = await editField('Project name')
  const request = pendingSave()
  old.save.mockReturnValueOnce(request.promise)
  old.type('Mine')
  await old.blur()
  old.type('Newer')
  old.unmount()
  const next = await editField('Project name', 'Another')
  await act(async () => request.refuse())
  expect(next.read()).toBe('Another')
  next.type('Next')
  await next.blur()
  expect(old.writes()).toEqual(['Mine'])
  expect(next.writes()).toEqual(['Next'])
})

it('retries a visible refused summary even if a teammate sent the same text', async () => {
  const { type, save, refresh, read, blur, writes } = await editField('Initiative summary')
  const request = pendingSave()
  save.mockReturnValueOnce(request.promise)
  type('Same')
  fireEvent.keyDown(screen.getByLabelText('Initiative summary'), { key: 'Escape' })
  refresh('Same')
  await act(async () => request.refuse())
  expect(read()).toBe('Same')
  await blur()
  expect(writes()).toEqual(['Same', 'Same'])
})

it('keeps the sent text until the next snapshot if the answer precedes the refresh', async () => {
  const { type, refresh, read, blur, writes } = await editField('Project summary')
  type('  Sent  ')
  await blur()
  expect(read()).toBe('Sent')
  await blur()
  expect(writes()).toEqual(['Sent'])
  refresh('Foreign')
  expect(read()).toBe('Foreign')
})

it('shows the saved name once a save covers the spacing left on Escape', async () => {
  const { type, save, refresh, read, blur, writes } = await editField('Initiative name')
  const request = pendingSave()
  save.mockReturnValueOnce(request.promise)
  type('Hello')
  await blur()
  type('Hello ')
  fireEvent.keyDown(screen.getByLabelText('Initiative name'), { key: 'Escape' })
  refresh('Hello')
  await act(async () => request.accept())
  expect(writes()).toEqual(['Hello'])
  expect(read()).toBe('Hello')
  type(read() + ' world')
  await blur()
  expect(writes()).toEqual(['Hello', 'Hello world'])
})

const overviewFields = fields.filter(label => !label.startsWith('Milestone'))

describe.each(overviewFields)('late refusal of %s', label => {
  it.each([false, true])('offers the edit on return unless typing resumed, typed %s', async typed => {
    const old = await editField(label)
    const request = pendingSave()
    old.save.mockReturnValueOnce(request.promise)
    old.type('Lost')
    await old.blur()
    old.unmount()
    const back = await editField(label)
    if (typed) back.type('Newer')
    else act(() => screen.getByLabelText(label).focus())
    await act(async () => request.refuse())
    const expected = typed ? 'Newer' : 'Lost'
    expect(back.read()).toBe(expected)
    expect(back.writes()).toEqual([])
    await back.blur()
    expect(back.writes()).toEqual([expected])
  })
})

it.each(overviewFields)('recovers a refused %s only on returning to the same overview', async label => {
  const old = await editField(label)
  const request = pendingSave()
  old.save.mockReturnValueOnce(request.promise)
  const text = label.endsWith('description') ? 'Long '.repeat(110) + 'end' : label.endsWith('summary') ? '' : 'Mine'
  old.type(text)
  await old.blur()
  expect(old.writes()).toEqual([text])
  old.unmount()
  await act(async () => request.refuse())
  const other = await editField(label, 'Other', 'other-id')
  expect(other.read()).toBe('Other')
  other.unmount()
  const back = await editField(label)
  expect(back.read()).toBe(text)
  expect(back.writes()).toEqual([])
  await back.blur()
  expect(back.writes()).toEqual([text])
  back.unmount()
  expect((await editField(label, 'Latest')).read()).toBe('Latest')
})

it('keeps a refused edit across departure and forgets it when the session ends', async () => {
  const page = await editField('Project name')
  page.save.mockRejectedValueOnce(new Error('Refused'))
  page.type('Mine')
  await page.blur()
  page.unmount()
  const back = await editField('Project name')
  expect(back.read()).toBe('Mine')
  back.unmount()
  clearSessionCaches()
  expect((await editField('Project name')).read()).toBe('Original')
})

it('ignores a late refusal after a successful edit on a new visit', async () => {
  const old = await editField('Initiative name')
  const request = pendingSave()
  old.save.mockReturnValueOnce(request.promise)
  old.type('Mine')
  await old.blur()
  old.unmount()
  const back = await editField('Initiative name')
  back.type('Newer')
  await back.blur()
  back.unmount()
  await act(async () => request.refuse())
  expect((await editField('Initiative name', 'Newer')).read()).toBe('Newer')
})

it('drops a refused summary when the author types the saved text again', async () => {
  const page = await editField('Project summary')
  page.save.mockRejectedValueOnce(new Error('Refused'))
  page.type('Mine')
  await page.blur()
  page.type('Original')
  await page.blur()
  expect(page.writes()).toEqual(['Mine'])
  page.unmount()
  expect((await editField('Project summary', 'Latest')).read()).toBe('Latest')
})
