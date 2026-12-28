import { StrictMode } from 'react'
import { act, fireEvent, render, screen } from '@testing-library/react'
import { expect, it, onTestFinished, vi } from 'vitest'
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

it('keeps an identifier draft across settings refreshes and accepts the next saved identifier', async ({ onTestFinished }) => {
  stubEditorEnvironment()
  onTestFinished(() => { vi.unstubAllGlobals(); vi.clearAllMocks() })
  const data = makeBootstrap({ viewerRole: 'admin', teamMembers: [], emailIntakeAddresses: [] })
  const team = data.teams[0]
  const page = (key: string, id = team.id) => <MentionShell data={data}><TeamWorkflowSettings
    data={{ ...data, teamSettings: {} }} team={{ ...team, key, id }} section="general" onReload={vi.fn()} onNavigate={vi.fn()}/></MentionShell>
  const save = vi.mocked(updateStructuredTeamSettings).mockClear().mockImplementation(() => new Promise(() => {}))
  const { rerender } = render(page('ABC'))
  const input = screen.getByLabelText('Identifier')
  input.focus()
  fireEvent.change(input, { target: { value: 'd-e-f' } })
  rerender(page('ABC'))
  expect(input).toHaveFocus()
  expect(input).toHaveValue('DEF')
  await act(async () => input.blur())
  expect(save).toHaveBeenCalledExactlyOnceWith(team.id, { identifier: 'DEF' })
  input.focus()
  fireEvent.change(input, { target: { value: 'GHI' } })
  rerender(page('DEF'))
  expect(input).toHaveValue('GHI')
  rerender(page('GHI'))
  rerender(page('JKL'))
  expect(input).toHaveValue('JKL')
  fireEvent.change(input, { target: { value: 'LOCAL' } })
  rerender(page('NEXT', 'another'))
  expect(screen.getByLabelText('Identifier')).toHaveValue('NEXT')
  expect(save).toHaveBeenCalledOnce()
})

it('keeps the project update prompt through a fresh team snapshot and an earlier save', async ({ onTestFinished }) => {
  onTestFinished(() => { vi.clearAllMocks() })
  const data = makeBootstrap()
  const team = data.teams[0]
  const settings = (projectUpdatePrompt: string) => ({ projectUpdatePrompt } as typeof data.teamSettings[string])
  const page = (prompt: string, id = team.id) => <MentionShell data={data}><TeamWorkflowSettings
    data={{ ...data, teamSettings: { [id]: settings(prompt) } }} team={{ ...team, id }} section="ai-updates"
    onReload={vi.fn()} onNavigate={vi.fn()}/></MentionShell>
  const save = vi.mocked(updateStructuredTeamSettings).mockClear()
  let finish!: () => void
  save.mockImplementationOnce(() => new Promise(resolve => { finish = () => resolve(settings('First')) }))
  const { rerender } = render(page('Initial'))
  const prompt = screen.getByLabelText('Project update prompt')
  prompt.focus()
  fireEvent.change(prompt, { target: { value: 'First' } })
  rerender(page('Initial'))
  expect(prompt).toHaveFocus()
  expect(prompt).toHaveValue('First')
  act(() => prompt.blur())
  expect(save).toHaveBeenCalledExactlyOnceWith(team.id, { projectUpdatePrompt: 'First' })
  prompt.focus()
  fireEvent.change(prompt, { target: { value: 'Second' } })
  await act(async () => finish())
  rerender(page('First'))
  expect(prompt).toHaveValue('Second')
  rerender(page('Second'))
  rerender(page('Third'))
  expect(prompt).toHaveValue('Third')
  fireEvent.change(prompt, { target: { value: 'Draft' } })
  rerender(page('', 'other'))
  expect(screen.getByLabelText('Project update prompt')).toHaveValue('')
  expect(save).toHaveBeenCalledOnce()
})

it.each(['general', 'ai-updates'] as const)('orders a %s correction after its pending save', async section => {
  stubEditorEnvironment()
  onTestFinished(() => { vi.unstubAllGlobals(); vi.clearAllMocks() })
  const data = makeBootstrap({ viewerRole: 'admin', teamSettings: {}, teamMembers: [], emailIntakeAddresses: [] })
  const team = data.teams[0]
  const general = section === 'general'
  const key = general ? 'identifier' : 'projectUpdatePrompt'
  const settings = (projectUpdatePrompt: string) => ({ projectUpdatePrompt } as typeof data.teamSettings[string])
  const page = (value: string) => <MentionShell data={data}><TeamWorkflowSettings
    data={{ ...data, teamSettings: general ? {} : { [team.id]: settings(value) } }} team={{ ...team, key: value }}
    section={section} onReload={vi.fn()} onNavigate={vi.fn()}/></MentionShell>
  const save = vi.mocked(updateStructuredTeamSettings).mockReset()
  let finish!: () => void
  save.mockImplementationOnce(() => new Promise(resolve => { finish = () => resolve(settings('DEF')) }))
    .mockResolvedValueOnce(settings('ABC'))
  const { rerender } = render(page('ABC'))
  const field = screen.getByLabelText(general ? 'Identifier' : 'Project update prompt')
  for (const value of ['DEF', 'ABC']) {
    field.focus()
    fireEvent.change(field, { target: { value } })
    act(() => field.blur())
  }
  expect(save).toHaveBeenCalledOnce()
  await act(async () => finish())
  rerender(page('DEF'))
  expect(field).toHaveValue('ABC')
  expect(save.mock.calls).toEqual([[team.id, { [key]: 'DEF' }], [team.id, { [key]: 'ABC' }]])
})

it('adopts a normalized team prompt and keeps a refused edit without resubmitting', async ({ onTestFinished }) => {
  const error = vi.spyOn(toast, 'error').mockReturnValue(0)
  onTestFinished(() => { error.mockRestore(); vi.clearAllMocks() })
  const data = makeBootstrap()
  const team = data.teams[0]
  const settings = (projectUpdatePrompt: string) => ({ projectUpdatePrompt } as typeof data.teamSettings[string])
  const page = (value: string) => <MentionShell data={data}><TeamWorkflowSettings
    data={{ ...data, teamSettings: { [team.id]: settings(value) } }} team={team}
    section="ai-updates" onReload={vi.fn()} onNavigate={vi.fn()}/></MentionShell>
  const save = vi.mocked(updateStructuredTeamSettings).mockReset().mockResolvedValueOnce(settings('Mine')).mockRejectedValueOnce(new Error('Refused'))
  const { rerender } = render(page('Initial'))
  const input = screen.getByLabelText('Project update prompt')
  for (const value of ['Mine ', 'Another']) {
    input.focus()
    fireEvent.change(input, { target: { value } })
    await act(async () => input.blur())
    if (value === 'Mine ') rerender(page('Mine'))
    rerender(page('Peer ' + value))
    await act(async () => { input.focus(); input.blur() })
    expect(input).toHaveValue(value === 'Mine ' ? 'Peer Mine ' : 'Another')
  }
  expect(save.mock.calls.map(([, patch]) => patch.projectUpdatePrompt)).toEqual(['Mine', 'Another'])
})

it.each(['leave', 'team', 'route'])('keeps a queued team prompt bound to its team on %s', async change => {
  const data = makeBootstrap()
  const team = data.teams[0]
  const original = location.href
  history.replaceState(null, '', '/workspace/settings/teams/' + team.key + '/ai/updates')
  onTestFinished(() => history.replaceState(null, '', original))
  const page = (id: string) => <MentionShell data={data}><TeamWorkflowSettings data={data} team={{ ...team, id }}
    section="ai-updates" onReload={vi.fn()} onNavigate={vi.fn()}/></MentionShell>
  let finish!: () => void
  const save = vi.mocked(updateStructuredTeamSettings).mockReset()
  save.mockImplementationOnce(() => new Promise(resolve => { finish = () => resolve({ projectUpdatePrompt: 'First' } as typeof data.teamSettings[string]) }))
  const view = render(page(team.id))
  const input = screen.getByLabelText('Project update prompt')
  for (const value of ['First', 'Last']) {
    input.focus()
    fireEvent.change(input, { target: { value } })
    act(() => input.blur())
  }
  expect(save).toHaveBeenCalledOnce()
  if (change === 'team') view.rerender(page('other'))
  view.unmount()
  const path = location.href
  if (change === 'route') history.replaceState(null, '', '/workspace/settings/teams/OTHER/general')
  try { await act(async () => finish()) } finally { history.replaceState(null, '', path) }
  const values = change === 'leave' ? ['First', 'Last'] : ['First']
  expect(save.mock.calls).toEqual(values.map(projectUpdatePrompt => [team.id, { projectUpdatePrompt }]))
})

it('follows the next prompt after a second normalized blur before refresh', async () => {
  const data = makeBootstrap()
  const team = data.teams[0]
  const settings = (projectUpdatePrompt: string) => ({ projectUpdatePrompt } as typeof data.teamSettings[string])
  const page = (value: string) => <MentionShell data={data}><TeamWorkflowSettings team={team} section="ai-updates"
    data={{ ...data, teamSettings: { [team.id]: settings(value) } }} onReload={vi.fn()} onNavigate={vi.fn()}/></MentionShell>
  const save = vi.mocked(updateStructuredTeamSettings).mockReset().mockResolvedValue(settings('Mine'))
  const { rerender } = render(page('Initial'))
  const input = screen.getByLabelText('Project update prompt')
  for (const value of ['Mine', 'Mine ']) {
    input.focus()
    fireEvent.change(input, { target: { value } })
    await act(async () => input.blur())
  }
  rerender(page('Initial'))
  expect(input).toHaveValue('Mine')
  rerender(page('Peer'))
  expect(input).toHaveValue('Peer')
  expect(save).toHaveBeenCalledExactlyOnceWith(team.id, { projectUpdatePrompt: 'Mine' })
})

it('sends the waiting team prompt before a reopened editor saves its next edit', async () => {
  const data = makeBootstrap()
  const team = data.teams[0]
  const page = () => <StrictMode><MentionShell data={data}><TeamWorkflowSettings data={data} team={team}
    section="ai-updates" onReload={vi.fn()} onNavigate={vi.fn()}/></MentionShell></StrictMode>
  let finish!: () => void, stored = ''
  const save = vi.mocked(updateStructuredTeamSettings).mockReset().mockImplementation((_id, patch) => {
    stored = patch.projectUpdatePrompt!
    const reply = { projectUpdatePrompt: stored } as typeof data.teamSettings[string]
    return stored === 'First' ? new Promise(resolve => { finish = () => resolve(reply) }) : Promise.resolve(reply)
  })
  const blur = async (value: string) => {
    const input = screen.getByLabelText('Project update prompt')
    input.focus()
    fireEvent.change(input, { target: { value } })
    await act(async () => input.blur())
  }
  const view = render(page())
  await blur('First')
  await blur('Last')
  expect(save).toHaveBeenCalledOnce()
  await act(async () => view.unmount())
  expect.soft(stored).toBe('Last')
  render(page())
  await blur('Newest')
  await act(async () => finish())
  expect.soft(save.mock.calls).toEqual(['First', 'Last', 'Newest'].map(projectUpdatePrompt => [team.id, { projectUpdatePrompt }]))
  expect(stored).toBe('Newest')
})
