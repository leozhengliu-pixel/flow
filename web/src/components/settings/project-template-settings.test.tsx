import { Link } from 'react-router-dom'
import { render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import type { BootstrapData, ProjectTemplate, TeamSettings } from '@/types/flow'

const api = vi.hoisted(() => ({
  createProjectTemplate: vi.fn(),
  updateProjectTemplate: vi.fn(),
  deleteProjectTemplate: vi.fn(),
  listIssueRecords: vi.fn(),
}))
vi.mock('@/lib/api', async importOriginal => ({ ...(await importOriginal<typeof import('@/lib/api')>()), ...api, realtimeClientId: () => 'project-template-test' }))
const dialogs = vi.hoisted(() => ({ confirmAction: vi.fn() }))
vi.mock('@/components/ui/action-dialog-service', async importOriginal => ({ ...(await importOriginal<typeof import('@/components/ui/action-dialog-service')>()), ...dialogs }))

import { mentionFixture } from '@/components/editor/mentions/mention-fixtures'
import { EditorShell as Shell } from './mention-field-shell'
import { stubEditorDom } from './mention-field-test-kit'
import { ProjectTemplateSettings } from './project-template-settings'

const noop = vi.fn()

function projectTemplate(overrides: Partial<ProjectTemplate> = {}) {
  return { id: 'ptemplate-1', name: 'Launch', projectName: 'Launch project', description: '', summary: '', priority: 0, labelIds: [], memberIds: [], teamIds: [], initiativeIds: [], dependencyIds: [], milestones: [], issues: [], visibility: 'workspace', createdAt: new Date().toISOString(), updatedAt: '', creator: { id: 'user-1' }, ...overrides } as unknown as ProjectTemplate
}

function fixture(templates: ProjectTemplate[] = []) {
  return { ...mentionFixture(), projectTemplates: templates } as BootstrapData
}

function settings(data: BootstrapData, mode?: 'new' | 'edit', templateId?: string, onReload = async () => {}) {
  return <Shell data={data}><Link to="/other">Leave editor</Link><ProjectTemplateSettings data={data} mode={mode} templateId={templateId} onCreate={noop} onOpen={noop} onDuplicate={noop} onNavigateList={noop} onReload={onReload}/></Shell>
}

beforeEach(() => {
  for (const mock of Object.values(api)) mock.mockReset()
  api.createProjectTemplate.mockResolvedValue({})
  api.updateProjectTemplate.mockResolvedValue({})
  api.deleteProjectTemplate.mockResolvedValue(undefined)
  api.listIssueRecords.mockResolvedValue({ items: [], hasMore: false, total: 0 })
  dialogs.confirmAction.mockReset()
  dialogs.confirmAction.mockResolvedValue(true)
  noop.mockReset()
  stubEditorDom()
})

describe('project template editor', () => {
  it('keeps an edited template when route navigation is canceled', async () => {
    const user = userEvent.setup()
    dialogs.confirmAction.mockResolvedValue(false)
    render(settings(fixture(), 'new'))
    const name = screen.getByPlaceholderText('Add a descriptive name…')
    await user.type(name, 'Example')
    await user.click(screen.getByText('Leave editor'))
    expect(dialogs.confirmAction).toHaveBeenCalledOnce()
    expect(name).toHaveValue('Example')
  })

  it('lays out the template like the reference editor: name, project card, property pills, milestones and footer', async () => {
    render(settings(fixture(), 'new'))
    expect(screen.getByRole('heading', { name: 'New project template' })).toBeInTheDocument()
    expect(screen.getByPlaceholderText('Add a descriptive name…')).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Choose icon' })).toBeInTheDocument()
    expect(screen.getByPlaceholderText('Project name')).toBeInTheDocument()
    expect(screen.getByPlaceholderText('Add a short summary…')).toBeInTheDocument()
    const pills = document.querySelector('.pt-pills') as HTMLElement
    expect([...pills.querySelectorAll('button')].map(button => button.getAttribute('aria-label'))).toEqual([
      'Change project status', 'Change project priority', 'Set project lead', 'Change project members', 'Change project teams',
      'Change project initiatives', 'Change labels', 'Add dependencies', 'Add issue',
    ])
    expect(within(pills).getByText('No priority')).toBeInTheDocument()
    expect(await screen.findByRole('textbox', { name: 'Project description' })).toBeInTheDocument()
    expect(screen.getByText('Milestones')).toBeInTheDocument()
    const footer = document.querySelector('.pt-footer') as HTMLElement
    expect(within(footer).getByText('Visibility')).toBeInTheDocument()
    expect(within(footer).getByRole('button', { name: 'Template visibility' })).toHaveTextContent('Workspace')
    expect(within(footer).getByRole('button', { name: 'Cancel' })).toBeInTheDocument()
    expect(within(footer).getByRole('button', { name: 'Create' })).toBeInTheDocument()
  })

  it('shows an empty Issues section next to Milestones, each with a labelled Add button', async () => {
    const user = userEvent.setup()
    render(settings(fixture(), 'new'))
    const sections = [...document.querySelectorAll('.pt-section-slot > .pt-section')] as HTMLElement[]
    expect(sections.map(section => section.querySelector('.pt-section-title')?.textContent)).toEqual(['Milestones', 'Issues'])
    for (const section of sections) expect(within(section).getByText('Add')).toBeInTheDocument()
    await user.click(within(sections[1]).getByRole('button', { name: 'Add issue' }))
    expect(screen.getByRole('textbox', { name: 'Issue title' })).toBeInTheDocument()
  })

  it('adds, edits and removes milestones in the milestone composer', async () => {
    const user = userEvent.setup()
    render(settings(fixture(), 'new'))
    await user.click(screen.getByRole('button', { name: 'Add milestone' }))
    expect(screen.getByText('Create milestone')).toBeInTheDocument()
    await user.type(screen.getByRole('textbox', { name: 'Milestone name' }), 'Alpha milestone')
    await user.click(screen.getByRole('button', { name: 'Add milestone' }))
    const section = document.querySelector('.pt-section') as HTMLElement
    expect(within(section).getByText('Alpha milestone')).toBeInTheDocument()
    expect(within(section).getByText('1')).toBeInTheDocument()
    await user.click(within(section).getByText('Alpha milestone'))
    expect(screen.getByText('Edit milestone')).toBeInTheDocument()
    const name = screen.getByRole('textbox', { name: 'Milestone name' })
    await user.clear(name)
    await user.type(name, 'Beta milestone')
    await user.click(screen.getByRole('button', { name: 'Save milestone' }))
    expect(screen.getByText('Beta milestone')).toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: 'Remove milestone' }))
    expect(screen.queryByText('Beta milestone')).not.toBeInTheDocument()
  })

  it('creates template issues from the Issues pill, with create-more', async () => {
    const user = userEvent.setup()
    render(settings(fixture(), 'new'))
    await user.click(within(document.querySelector('.pt-pills') as HTMLElement).getByRole('button', { name: 'Add issue' }))
    expect(screen.getByText('Create issue')).toBeInTheDocument()
    await user.click(screen.getByRole('switch'))
    await user.type(screen.getByRole('textbox', { name: 'Issue title' }), 'Kickoff{Enter}')
    // Create more keeps the composer open with an empty title.
    expect(screen.getByRole('textbox', { name: 'Issue title' })).toHaveValue('')
    await user.type(screen.getByRole('textbox', { name: 'Issue title' }), 'Retro{Enter}')
    await user.click(screen.getByRole('button', { name: 'Discard changes' }))
    const issues = document.querySelector('.pt-issues') as HTMLElement
    expect(within(issues).getByText('Kickoff')).toBeInTheDocument()
    expect(within(issues).getByText('Retro')).toBeInTheDocument()
    expect(within(document.querySelector('.pt-pills') as HTMLElement).getByRole('button', { name: 'Add issue' })).toHaveTextContent('2 issues')
  })

  it('sets an estimate on a template issue from the team scale and saves it', async () => {
    const user = userEvent.setup()
    const base = fixture()
    const data = { ...base, teamSettings: { ...base.teamSettings, [base.teams[0].id]: { ...base.teamSettings?.[base.teams[0].id], estimateType: 'fibonacci' } } } as BootstrapData
    render(settings(data, 'new'))
    await user.type(screen.getByPlaceholderText('Add a descriptive name…'), 'Estimated')
    await user.type(screen.getByPlaceholderText('Project name'), 'Estimated project')
    await user.click(within(document.querySelector('.pt-pills') as HTMLElement).getByRole('button', { name: 'Add issue' }))
    expect(screen.getByRole('combobox', { name: 'Set estimate' })).toBeInTheDocument()
    await user.type(screen.getByRole('textbox', { name: 'Issue title' }), 'Sized issue')
    await user.click(screen.getByRole('combobox', { name: 'Set estimate' }))
    await user.click((await screen.findAllByRole('option')).find(option => /^5/.test(option.textContent ?? '')) as HTMLElement)
    await user.click(within(document.querySelector('.pt-issue-composer') as HTMLElement).getByRole('button', { name: 'Add issue' }))
    await user.click(screen.getByRole('button', { name: 'Create' }))
    await waitFor(() => expect(api.createProjectTemplate).toHaveBeenCalled())
    expect(api.createProjectTemplate.mock.calls[0][0].issues[0]).toMatchObject({ title: 'Sized issue', estimate: 5 })
  })

  it('saves an inherited zero separately from no estimate', async () => {
    const user = userEvent.setup()
    const base = fixture()
    const data = { ...base, teamSettings: {
      [base.teams[0].id]: { estimateType: 'notUsed', parentTeamId: 'parent', inheritIssueEstimation: true } as TeamSettings,
      parent: { estimateType: 'fibonacci', estimateAllowZero: true, estimateExtended: true } as TeamSettings,
    } }
    render(settings(data, 'new'))
    await user.type(screen.getByPlaceholderText('Add a descriptive name…'), 'Estimated')
    await user.type(screen.getByPlaceholderText('Project name'), 'Estimated project')
    await user.click(within(document.querySelector('.pt-pills') as HTMLElement).getByRole('button', { name: 'Add issue' }))
    expect(screen.getByRole('combobox', { name: 'Set estimate' })).toBeInTheDocument()
    await user.type(screen.getByRole('textbox', { name: 'Issue title' }), 'Sized issue')
    await user.click(screen.getByRole('combobox', { name: 'Set estimate' }))
    expect(await screen.findByRole('option', { name: /21 Points/ })).toBeInTheDocument()
    expect(screen.getByRole('option', { name: 'No estimate' })).toBeInTheDocument()
    await user.click(screen.getByRole('option', { name: /0 Points/ }))
    expect(screen.getByRole('combobox', { name: 'Set estimate' })).toHaveTextContent('0 Points')
    await user.click(within(document.querySelector('.pt-issue-composer') as HTMLElement).getByRole('button', { name: 'Add issue' }))
    expect(screen.getByLabelText('Estimate 0')).toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: 'Create' }))
    await waitFor(() => expect(api.createProjectTemplate).toHaveBeenCalled())
    expect(api.createProjectTemplate.mock.calls[0][0].issues[0]).toMatchObject({ title: 'Sized issue', estimate: 0 })
  })

  it('counts off-scale estimates like project creation after an inherited scale change', () => {
    const template = projectTemplate({ issues: [0, 21, 3].map(estimate => ({
      id: String(estimate), title: 'Item ' + estimate, priority: 0, labelIds: [], teamId: 'team-1', estimate,
    })) })
    const data = fixture([template])
    data.teamSettings = {
      'team-1': { parentTeamId: 'parent', inheritIssueEstimation: true } as TeamSettings,
      parent: { estimateType: 'fibonacci', estimateCountUnestimated: true } as TeamSettings,
    }
    render(settings(data, 'edit', template.id))
    expect(screen.getByLabelText('Estimate 5')).toBeInTheDocument()
  })

  it.each(['composer', 'row'])('clears zero on a template team change in the %s', async surface => {
    const user = userEvent.setup()
    const template = projectTemplate({ issues: [{ id: 'one', title: 'Sized', priority: 0, labelIds: [], teamId: 'team-1', estimate: 0 }] })
    const data = fixture([template])
    data.teams = [...data.teams, { ...data.teams[0], id: 'other', key: 'OTH', name: 'Other team' }]
    data.teamSettings = {
      'team-1': { estimateType: 'flow', estimateAllowZero: true } as TeamSettings,
      other: { estimateType: 'flow', estimateAllowZero: false } as TeamSettings,
    }
    render(settings(data, 'edit', template.id))
    expect(screen.getByLabelText('Estimate 0')).toBeInTheDocument()
    const edit = () => user.click(screen.getByRole('button', { name: 'Sized' }))
    if (surface === 'composer') await edit()
    await user.click(screen.getByRole('combobox', { name: 'Set team' }))
    await user.click(await screen.findByRole('option', { name: /Other team/ }))
    if (surface === 'row') {
      expect(screen.getByLabelText('Estimate 1')).toBeInTheDocument()
      await edit()
    }
    expect(screen.getByRole('combobox', { name: 'Set estimate' })).toHaveTextContent(/^Estimate$/)
  })

  it('saves every preset, milestones, issues, dependencies and the team visibility', async () => {
    const user = userEvent.setup()
    const onReload = vi.fn(async () => {})
    render(settings(fixture(), 'new', undefined, onReload))
    await user.type(screen.getByPlaceholderText('Add a descriptive name…'), 'QA template')
    await user.type(screen.getByPlaceholderText('Project name'), 'QA project')
    await user.click(screen.getByRole('button', { name: 'Add milestone' }))
    await user.type(screen.getByRole('textbox', { name: 'Milestone name' }), 'Alpha')
    await user.click(screen.getByRole('button', { name: 'Add milestone' }))
    await user.click(within(document.querySelector('.pt-pills') as HTMLElement).getByRole('button', { name: 'Add issue' }))
    await user.type(screen.getByRole('textbox', { name: 'Issue title' }), 'Kickoff{Enter}')
    await user.click(screen.getByRole('button', { name: 'Template visibility' }))
    await user.click(await screen.findByRole('menuitem', { name: /Test team/ }))
    await user.click(screen.getByRole('button', { name: 'Create' }))
    await waitFor(() => expect(api.createProjectTemplate).toHaveBeenCalled())
    const input = api.createProjectTemplate.mock.calls[0][0]
    expect(input).toEqual(expect.objectContaining({
      name: 'QA template',
      projectName: 'QA project',
      priority: 0,
      milestones: [expect.objectContaining({ name: 'Alpha' })],
      issues: [expect.objectContaining({ title: 'Kickoff', priority: 0, labelIds: [] })],
      dependencyRelations: [],
      visibility: 'teams',
      visibilityTeamId: 'team-1',
    }))
    expect(onReload).toHaveBeenCalled()
  })

  it('picks project teams with the shared picker: none to start, then lead and sub-team rules', async () => {
    const user = userEvent.setup()
    const base = fixture()
    const lead = base.teams[0]
    const data = {
      ...base,
      teams: [...base.teams, { ...lead, id: 'team-2', name: 'Design', key: 'DES' }, { ...lead, id: 'team-3', name: 'Design Web', key: 'WEB' }],
      teamSettings: { ...base.teamSettings, 'team-3': { ...base.teamSettings?.['team-3'], parentTeamId: 'team-2' } },
    } as unknown as BootstrapData
    render(settings(data, 'new'))
    const trigger = screen.getByRole('combobox', { name: 'Change project teams' })
    // A template may have no team: the pill shows its placeholder.
    expect(trigger).toHaveTextContent('Team')
    await user.click(trigger)
    const listbox = screen.getByRole('listbox', { name: 'Teams' })
    expect(within(listbox).getAllByRole('option').map(row => row.getAttribute('aria-checked'))).toEqual(['false', 'false', 'false'])
    // Teams sort by name and a sub-team follows its parent, indented: Design, Design Web, Test team.
    expect(within(listbox).getAllByRole('option').map(row => row.getAttribute('data-indent'))).toEqual([null, '1', null])
    expect(within(listbox).getAllByRole('option')[1]).toHaveTextContent('Design Web')
    await user.click(within(listbox).getByRole('option', { name: /Design Web/ }))
    expect(screen.getByRole('combobox', { name: 'Change project teams' })).toHaveTextContent('Design Web')
    await user.click(screen.getByRole('combobox', { name: 'Change project teams' }))
    // Once there is a team the lead rules apply: it shows its key, cannot be unchecked, and a second team makes it the lead.
    await user.click(screen.getByRole('option', { name: /Design Web/ }))
    expect(screen.getByRole('combobox', { name: 'Change project teams' })).toHaveTextContent('Design Web')
    await user.click(screen.getByRole('combobox', { name: 'Change project teams' }))
    await user.click(screen.getByRole('option', { name: /Test team/ }))
    expect(screen.getByRole('combobox', { name: 'Change project teams' })).toHaveTextContent('Design Web, TST')
    await user.type(screen.getByPlaceholderText('Add a descriptive name…'), 'Teamed')
    await user.click(screen.getByRole('button', { name: 'Create' }))
    await waitFor(() => expect(api.createProjectTemplate).toHaveBeenCalled())
    expect(api.createProjectTemplate.mock.calls[0][0]).toEqual(expect.objectContaining({ teamIds: ['team-3', 'team-1'] }))
  })

  it('asks for a name instead of saving an unnamed template', async () => {
    const user = userEvent.setup()
    render(settings(fixture(), 'new'))
    await user.click(screen.getByRole('button', { name: 'Create' }))
    expect(api.createProjectTemplate).not.toHaveBeenCalled()
    expect(screen.getByPlaceholderText('Add a descriptive name…')).toHaveFocus()
  })

  it('opens a saved template with its legacy dependencies, milestones and issues', () => {
    const template = projectTemplate({
      dependencyIds: ['project-1'],
      milestones: [{ id: 'm-1', name: 'Alpha' }],
      issues: [{ id: 'i-1', title: 'Kickoff', priority: 0, labelIds: [], milestoneId: 'm-1' }, { id: 'i-2', title: 'Child', priority: 0, labelIds: [], parentId: 'i-1' }],
    })
    render(settings(fixture([template]), 'edit', template.id))
    expect(screen.getByRole('heading', { name: 'Edit project template' })).toBeInTheDocument()
    expect(screen.getByPlaceholderText('Add a descriptive name…')).toHaveValue('Launch')
    expect(screen.getByRole('button', { name: 'Add dependencies' })).toHaveTextContent('1 dependency')
    expect(within(document.querySelector('.pt-pills') as HTMLElement).getByRole('button', { name: 'Add issue' })).toHaveTextContent('2 issues')
    const rows = [...document.querySelectorAll('.pt-issue-row')] as HTMLElement[]
    expect(rows.map(row => row.querySelector('.pt-issue-title')?.textContent)).toEqual(['Kickoff', 'Child'])
    expect(rows[1].style.paddingLeft).toBe('39px')
    expect(screen.getByRole('button', { name: 'Save' })).toBeInTheDocument()
  })

  it('confirms before discarding unsaved changes', async () => {
    const user = userEvent.setup()
    dialogs.confirmAction.mockResolvedValue(false)
    render(settings(fixture(), 'new'))
    await user.type(screen.getByPlaceholderText('Add a descriptive name…'), 'Draft')
    await user.click(within(document.querySelector('.pt-footer') as HTMLElement).getByRole('button', { name: 'Cancel' }))
    expect(dialogs.confirmAction).toHaveBeenCalledWith('Discard changes?', expect.objectContaining({ description: 'Confirm that you want to discard your changes.', confirmLabel: 'Discard', danger: true }))
    expect(noop).not.toHaveBeenCalled()
  })
})

describe('project template list', () => {
  it('shows the empty state and the New template action', async () => {
    const user = userEvent.setup()
    render(settings(fixture()))
    expect(screen.getByRole('heading', { name: 'Project templates' })).toBeInTheDocument()
    expect(screen.getByText('No project templates')).toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: 'Create new project template' }))
    expect(noop).toHaveBeenCalled()
  })

  it('lists workspace templates and deletes one after confirming', async () => {
    const user = userEvent.setup()
    const onReload = vi.fn(async () => {})
    render(settings(fixture([projectTemplate(), projectTemplate({ id: 'team-only', name: 'Team only', visibility: 'teams', visibilityTeamId: 'team-1' })]), undefined, undefined, onReload))
    expect(screen.getByText('1 project template')).toBeInTheDocument()
    expect(screen.getByText('Launch')).toBeInTheDocument()
    expect(screen.queryByText('Team only')).not.toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: 'Open menu' }))
    await user.click(await screen.findByRole('menuitem', { name: /Delete/ }))
    await waitFor(() => expect(api.deleteProjectTemplate).toHaveBeenCalledWith('ptemplate-1'))
    expect(dialogs.confirmAction).toHaveBeenCalledWith('Delete the template "Launch"?', expect.objectContaining({ danger: true, confirmLabel: 'Delete' }))
    expect(onReload).toHaveBeenCalled()
  })
})

describe('project template issue composer status', () => {
  it('lists the team statuses without reserved ones, keeps the composer open on Escape and saves the chosen status', async () => {
    const user = userEvent.setup()
    const base = fixture()
    const teamId = base.teams[0].id
    const states = [
      { id: 's-backlog', name: 'Backlog', type: 'backlog', color: '#bec2c8', position: 0, teamId },
      { id: 's-progress', name: 'In Progress', type: 'started', color: '#f2c94c', position: 1, teamId },
      { id: 's-duplicate', name: 'Duplicate', type: 'canceled', color: '#95a2b3', position: 2, teamId, reserved: true },
    ]
    render(settings({ ...base, states } as unknown as BootstrapData, 'new'))
    await user.type(screen.getByPlaceholderText('Add a descriptive name…'), 'With status')
    await user.type(screen.getByPlaceholderText('Project name'), 'With status project')
    await user.click(within(document.querySelector('.pt-pills') as HTMLElement).getByRole('button', { name: 'Add issue' }))
    await user.type(screen.getByRole('textbox', { name: 'Issue title' }), 'Starts in progress')
    await user.click(screen.getByRole('combobox', { name: 'Change status. Backlog is selected' }))
    const names = (await screen.findAllByRole('option')).map(option => option.textContent ?? '')
    expect(names.some(name => name.startsWith('Backlog'))).toBe(true)
    expect(names.some(name => name.startsWith('Duplicate'))).toBe(false)
    await user.keyboard('{Escape}')
    expect(screen.getByRole('textbox', { name: 'Issue title' })).toBeInTheDocument()
    await user.click(screen.getByRole('combobox', { name: 'Change status. Backlog is selected' }))
    await user.click((await screen.findAllByRole('option')).find(option => /^In Progress/.test(option.textContent ?? '')) as HTMLElement)
    await user.click(within(document.querySelector('.pt-issue-composer') as HTMLElement).getByRole('button', { name: 'Add issue' }))
    await user.click(screen.getByRole('button', { name: 'Create' }))
    await waitFor(() => expect(api.createProjectTemplate).toHaveBeenCalled())
    expect(api.createProjectTemplate.mock.calls[0][0].issues[0]).toMatchObject({ title: 'Starts in progress', stateId: 's-progress' })
  })
})

it('keeps an existing estimate when only the template issue title changes', async () => {
  const user = userEvent.setup()
  const template = projectTemplate({ issues: [{ id: 'one', title: 'Sized', priority: 0, labelIds: [], teamId: 'team-1', estimate: 21 }] })
  const data = fixture([template])
  data.teamSettings = { 'team-1': { estimateType: 'fibonacci' } as TeamSettings }
  render(settings(data, 'edit', template.id))
  await user.click(screen.getByRole('button', { name: 'Sized' }))
  await user.type(screen.getByRole('textbox', { name: 'Issue title' }), ' again')
  await user.click(screen.getByRole('button', { name: 'Save issue' }))
  await user.click(screen.getByRole('button', { name: 'Save' }))
  await waitFor(() => expect(api.updateProjectTemplate).toHaveBeenCalled())
  expect(api.updateProjectTemplate.mock.calls[0][1].issues[0]).toMatchObject({ title: 'Sized again', estimate: 21 })
})
