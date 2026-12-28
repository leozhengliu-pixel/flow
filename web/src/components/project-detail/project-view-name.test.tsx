import { act, fireEvent, render, screen } from '@testing-library/react'
import { expect, it, vi } from 'vitest'
import { mentionFixture } from '@/components/editor/mentions/mention-fixtures'
import { MentionShell, stubEditorEnvironment } from '@/test/mention-host-harness'
import { DEFAULT_PROJECT_ISSUE_DISPLAY } from './project-issue-display'
import { ProjectNewView } from './project-issues'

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
