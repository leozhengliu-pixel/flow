import { act, fireEvent, render, screen } from '@testing-library/react'
import { expect, it, vi } from 'vitest'
import { toast } from '@/lib/toast'
import { updateTeam } from '@/lib/api'
import { makeBootstrap } from '@/test/fixtures'
import { MentionShell, stubEditorEnvironment } from '@/test/mention-host-harness'
import { TeamWorkflowSettings } from './team-workflow-settings'

vi.mock('@/lib/api', async original => ({ ...await original<typeof import('@/lib/api')>(), updateTeam: vi.fn().mockResolvedValue(undefined) }))

it('reports a refused team name and saves the next edit', async ({ onTestFinished }) => {
  stubEditorEnvironment()
  const error = vi.spyOn(toast, 'error').mockReturnValue(0)
  onTestFinished(() => { error.mockRestore(); vi.unstubAllGlobals(); vi.clearAllMocks() })
  vi.mocked(updateTeam).mockClear().mockRejectedValueOnce(new Error('Team refused'))
  const data = makeBootstrap({ viewerRole: 'admin', teamSettings: {}, teamMembers: [], emailIntakeAddresses: [] })
  const reload = vi.fn()
  render(<MentionShell data={data}><TeamWorkflowSettings data={data} team={data.teams[0]} section="general" onReload={reload} onNavigate={vi.fn()}/></MentionShell>)
  const input = screen.getByLabelText('Name')
  for (const value of ['First', 'Second']) {
    input.focus()
    fireEvent.change(input, { target: { value } })
    await act(async () => input.blur())
  }
  expect(error).toHaveBeenCalledExactlyOnceWith('Team refused')
  expect(vi.mocked(updateTeam).mock.calls.map(([, , input]) => input.name)).toEqual(['First', 'Second'])
  expect(reload).toHaveBeenCalledOnce()
})

it('keeps team name edits on Enter and Escape until blur or a team switch', ({ onTestFinished }) => {
  stubEditorEnvironment()
  onTestFinished(() => { vi.unstubAllGlobals() })
  const data = makeBootstrap({ viewerRole: 'admin', teamSettings: {}, teamMembers: [], emailIntakeAddresses: [] })
  const team = data.teams[0]
  const page = (name: string) => <MentionShell data={data}><TeamWorkflowSettings data={data} team={{ ...team, name }} section="general" onReload={vi.fn()} onNavigate={vi.fn()}/></MentionShell>
  const { rerender } = render(page('Initial'))
  const input = screen.getByLabelText('Name')
  input.focus()
  rerender(page('New'))
  expect(input).toHaveValue('New')
  fireEvent.change(input, { target: { value: 'Local' } })
  rerender(page('Remote'))
  expect(input).toHaveValue('Local')
  fireEvent.change(input, { target: { value: 'Local more' } })
  act(() => input.blur())
  expect(updateTeam).toHaveBeenCalledWith(data.workspace.urlKey, team.id, { name: 'Local more' })
  rerender(page('Local more'))
  input.focus()
  fireEvent.change(input, { target: { value: 'Next' } })
  rerender(page('Latest'))
  for (const key of ['Escape', 'Enter']) {
    fireEvent.keyDown(input, { key })
    expect(input).toHaveValue('Next')
    expect(input).toHaveFocus()
    expect(updateTeam).toHaveBeenCalledOnce()
  }
  act(() => input.blur())
  expect(updateTeam).toHaveBeenLastCalledWith(data.workspace.urlKey, team.id, { name: 'Next' })
  rerender(page('Next'))
  input.focus()
  fireEvent.change(input, { target: { value: 'Pending' } })
  rerender(<MentionShell data={data}><TeamWorkflowSettings data={data} team={{ ...team, id: 'another', name: 'Other' }} section="general" onReload={vi.fn()} onNavigate={vi.fn()}/></MentionShell>)
  expect(screen.getByLabelText('Name')).toHaveValue('Other')
  expect(updateTeam).toHaveBeenCalledTimes(2)
})
