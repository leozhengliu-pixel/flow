import { act, fireEvent, render, screen } from '@testing-library/react'
import { expect, it, vi } from 'vitest'
import { toast } from '@/lib/toast'
import { updateStructuredTeamSettings, updateTeam } from '@/lib/api'
import { makeBootstrap } from '@/test/fixtures'
import { MentionShell, stubEditorEnvironment } from '@/test/mention-host-harness'
import { TeamWorkflowSettings } from './team-workflow-settings'

vi.mock('@/lib/api', async original => ({ ...await original<typeof import('@/lib/api')>(), updateStructuredTeamSettings: vi.fn(), updateTeam: vi.fn().mockResolvedValue(undefined) }))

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

it('keeps a team description through the name reload, refusal and next blur', async ({ onTestFinished }) => {
  stubEditorEnvironment()
  const error = vi.spyOn(toast, 'error').mockReturnValue(0)
  onTestFinished(() => { error.mockRestore(); vi.unstubAllGlobals(); vi.clearAllMocks() })
  const data = makeBootstrap({ viewerRole: 'admin', teamSettings: {}, teamMembers: [], emailIntakeAddresses: [] })
  const team = data.teams[0]
  const page = (name: string, description?: string) => <MentionShell data={data}><TeamWorkflowSettings
    data={{ ...data, teamSettings: description === undefined ? {} : { [team.id]: { description } } as typeof data.teamSettings }}
    team={{ ...team, name }} section="general" onReload={vi.fn()} onNavigate={vi.fn()}/></MentionShell>
  const { rerender } = render(page('Before'))
  const input = screen.getByLabelText('Name'), box = screen.getByLabelText('Team description')
  vi.mocked(updateStructuredTeamSettings).mockRejectedValueOnce(new Error('Refused'))
    .mockResolvedValue({ description: 'Mine' } as Awaited<ReturnType<typeof updateStructuredTeamSettings>>)
  input.focus()
  fireEvent.change(input, { target: { value: 'Next' } })
  await act(async () => box.focus())
  fireEvent.change(box, { target: { value: 'Mine' } })
  rerender(page('Next'))
  expect(box).toHaveValue('Mine')
  await act(async () => box.blur())
  expect(error).toHaveBeenCalledWith('Refused')
  rerender(page('Next', 'Foreign'))
  expect(box).toHaveValue('Mine')
  await act(async () => { box.focus(); box.blur() })
  expect(vi.mocked(updateStructuredTeamSettings).mock.calls).toEqual([[team.id, { description: 'Mine' }], [team.id, { description: 'Mine' }]])
  rerender(page('Next', 'Mine'))
  rerender(page('Next', 'Latest'))
  expect(box).toHaveValue('Latest')
})

it('keeps a cleared team description while its previous save is pending', async ({ onTestFinished }) => {
  stubEditorEnvironment()
  onTestFinished(() => { vi.unstubAllGlobals(); vi.clearAllMocks() })
  const data = makeBootstrap({ viewerRole: 'admin', teamSettings: {}, teamMembers: [], emailIntakeAddresses: [] })
  const team = data.teams[0]
  const page = (description: string) => <MentionShell data={data}><TeamWorkflowSettings
    data={{ ...data, teamSettings: { [team.id]: { description } } as typeof data.teamSettings }}
    team={team} section="general" onReload={vi.fn()} onNavigate={vi.fn()}/></MentionShell>
  const { rerender } = render(page(''))
  const input = screen.getByLabelText('Team description')
  const save = vi.mocked(updateStructuredTeamSettings)
  const answers: (() => void)[] = []
  save.mockImplementation((teamId, patch) => new Promise(resolve => {
    answers.push(() => resolve({ teamId, ...patch } as Awaited<ReturnType<typeof updateStructuredTeamSettings>>))
  }))
  const change = (value: string) => {
    input.focus()
    fireEvent.change(input, { target: { value } })
  }
  const blur = () => act(() => { input.focus(); input.blur() })
  blur()
  expect(save).not.toHaveBeenCalled()
  change('Two\nlines')
  blur()
  blur()
  change('')
  rerender(page('Two\nlines'))
  await act(async () => answers[0]())
  expect(input).toHaveValue('')
  blur()
  expect(save.mock.calls.map(([, patch]) => patch.description)).toEqual(['Two\nlines', ''])
  rerender(page(''))
  await act(async () => answers[1]())
  rerender(page('Latest'))
  expect(input).toHaveValue('Latest')
})

it('accepts the trimmed team description and follows the next refresh', async ({ onTestFinished }) => {
  stubEditorEnvironment()
  onTestFinished(() => { vi.unstubAllGlobals(); vi.clearAllMocks() })
  const data = makeBootstrap({ viewerRole: 'admin', teamSettings: {}, teamMembers: [], emailIntakeAddresses: [] })
  const team = data.teams[0]
  const page = (description: string) => <MentionShell data={data}><TeamWorkflowSettings
    data={{ ...data, teamSettings: { [team.id]: { description } } as typeof data.teamSettings }}
    team={team} section="general" onReload={vi.fn()} onNavigate={vi.fn()}/></MentionShell>
  const { rerender } = render(page('Original'))
  const input = screen.getByLabelText('Team description') as HTMLTextAreaElement
  const save = vi.mocked(updateStructuredTeamSettings)
  save.mockResolvedValue({ description: 'Mine' } as Awaited<ReturnType<typeof updateStructuredTeamSettings>>)
  input.focus()
  fireEvent.change(input, { target: { value: 'Mine ' } })
  expect(input).toHaveValue('Mine ')
  await act(async () => input.blur())
  rerender(page('Mine'))
  rerender(page('Foreign'))
  expect(input).toHaveValue('Foreign')
  input.focus()
  fireEvent.change(input, { target: { value: input.value + '!' } })
  await act(async () => input.blur())
  expect(save.mock.calls.map(([, patch]) => patch.description)).toEqual(['Mine', 'Foreign!'])
})

it.each(['Name', 'Team description'])('releases team %s after a return save completes first', async (label) => {
  stubEditorEnvironment()
  const data = makeBootstrap({ viewerRole: 'admin', teamSettings: {}, teamMembers: [], emailIntakeAddresses: [] })
  const team = data.teams[0]
  const page = (text: string) => <MentionShell data={data}><TeamWorkflowSettings
    data={{ ...data, teamSettings: { [team.id]: { description: text } } as typeof data.teamSettings }}
    team={{ ...team, name: text }} section="general" onReload={vi.fn()} onNavigate={vi.fn()}/></MentionShell>
  const { rerender } = render(page('Original'))
  const input = screen.getByLabelText(label) as HTMLInputElement
  const save = vi.mocked(label === 'Name' ? updateTeam : updateStructuredTeamSettings)
  const answers: (() => void)[] = []
  const hold = <T,>(value: T) => new Promise<T>(resolve => answers.push(() => resolve(value)))
  vi.mocked(updateTeam).mockImplementation((_workspace, _id, patch) => hold({ ...team, ...patch }))
  vi.mocked(updateStructuredTeamSettings).mockImplementation((_id, patch) => hold({ ...data.teamSettings[team.id], description: patch.description }))
  try {
    const change = (value: string) => {
      input.focus()
      fireEvent.change(input, { target: { value } })
    }
    const blur = () => act(() => input.blur())
    change('First')
    blur()
    change('Original')
    blur()
    rerender(page('Original'))
    await act(async () => answers[1]())
    await act(async () => answers[0]())
    rerender(page('Foreign'))
    expect(input).toHaveValue('Foreign')
    change('Hello')
    blur()
    change('Hello ')
    rerender(page('Hello'))
    await act(async () => answers[2]())
    change(input.value + 'world')
    blur()
    expect(save.mock.calls.map(args => args.at(-1))).toEqual(['First', 'Original', 'Hello', 'Hello world'].map(text => ({ [label === 'Name' ? 'name' : 'description']: text })))
    await act(async () => answers[3]())
  } finally {
    vi.unstubAllGlobals()
    vi.clearAllMocks()
  }
})

it('shows the accepted team fields while a reload is outstanding', async ({ onTestFinished }) => {
  stubEditorEnvironment()
  onTestFinished(() => { vi.unstubAllGlobals(); vi.clearAllMocks() })
  const data = makeBootstrap({ viewerRole: 'admin', teamSettings: {}, teamMembers: [], emailIntakeAddresses: [] })
  const team = data.teams[0]
  vi.mocked(updateTeam).mockResolvedValueOnce({ ...team, name: 'Accepted' })
  vi.mocked(updateStructuredTeamSettings).mockResolvedValueOnce({ ...data.teamSettings[team.id], description: 'Accepted' })
  render(<MentionShell data={data}><TeamWorkflowSettings data={data} team={team} section="general" onReload={() => new Promise(() => {})} onNavigate={vi.fn()}/></MentionShell>)
  for (const label of ['Name', 'Team description']) {
    const input = screen.getByLabelText(label)
    input.focus()
    fireEvent.change(input, { target: { value: 'Typed' } })
    await act(async () => input.blur())
    expect.soft(input).toHaveValue('Accepted')
  }
})
