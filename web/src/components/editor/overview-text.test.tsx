import { act, fireEvent, render, screen } from '@testing-library/react'
import type { Editor } from '@tiptap/react'
import type { ComponentProps } from 'react'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { MentionShell, stubEditorEnvironment } from '@/test/mention-host-harness'
import { ProjectOverview } from '@/components/project-detail/project-overview'
import { InitiativeDetailPage } from '@/components/initiatives/initiative-detail-page'
import { mentionFixture } from './mentions/mention-fixtures'

beforeEach(stubEditorEnvironment)
afterEach(() => { vi.unstubAllGlobals() })

function overview(label: string, initial = 'Original') {
  const data = mentionFixture({ projectTemplates: [] })
  const save = vi.fn().mockResolvedValue(undefined)
  const field = label.split(' ')[1]
  const milestone = label.startsWith('Milestone')
  const initiative = label.startsWith('Initiative')
  const view = (value: string) => {
    const change = { [field]: value }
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

it.each(['name', 'description'])('saves another milestone %s after a refused save', async field => {
  const { save } = overview('Milestone ' + field)
  save.mockRejectedValueOnce(new Error('Milestone refused'))
  for (const text of ['First', 'Second']) {
    if (field === 'name') {
      if (text === 'Second') fireEvent.click(screen.getByLabelText('Rename Original'))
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

it.each(['Project name', 'Project summary', 'Milestone name', 'Initiative name', 'Initiative summary'])('keeps the selection and saves continued typing in %s', label => {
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

async function editField(label: string, initial?: string) {
  const page = overview(label, initial)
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
  const { type, blur, refresh, read, writes } = await editField(label, '')
  type('Temporary')
  await blur()
  type('')
  await blur()
  expect(writes()).toEqual(['Temporary', ''])
  refresh('Temporary')
  expect(read()).toBe('')
  refresh('')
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
