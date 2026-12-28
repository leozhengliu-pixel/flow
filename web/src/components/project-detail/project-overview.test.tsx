import * as tips from '@/components/ui/tooltip'
import { WorkspaceStoreProvider } from '@/store/application-store-context'
import { agentEntityPath } from '@/components/agent/agent-entity-refs'
import { parseAppRoute } from '@/lib/app-routes'
import type { ComponentProps, ReactNode } from 'react'
import { fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { describe, expect, it, onTestFinished, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { setViewerCanEditInitiatives } from '@/lib/initiative-permission'
import { makeBootstrap, project } from '@/test/fixtures'

const propertyRender = vi.hoisted(() => vi.fn())
vi.mock('@/components/property/property-menu', () => ({
  PropertyMenu: ({ label, onChange, options, selectedId, value }: { label: string; value: string; selectedId?: string; options: Array<{ id: string }>; onChange: (id: string) => void }) => { propertyRender(label); return <button aria-label={`Change ${label}`} onClick={() => onChange(options.find(option => option.id !== selectedId)?.id ?? '')}>{value}</button> },
}))
vi.mock('@/components/views/view-icon-picker', () => ({ ViewIconPicker: ({ onChange }: { onChange: (value: { icon: string; color: string }) => void }) => <button aria-label="Change project icon" onClick={() => onChange({ icon: 'Cube', color: '#123456' })}>Icon</button>, ViewGlyph: ({ color, icon }: { color?: string; icon?: string }) => <svg data-team-icon={icon} style={{ color }} /> }))
const descriptionRender = vi.hoisted(() => vi.fn())
vi.mock('@/components/issue/issue-description-editor', () => ({ IssueDescriptionEditor: ({ ariaLabel, onBlur, onChange, value }: { ariaLabel: string; value: string; onBlur: () => void; onChange: (value: { markdown: string }) => void }) => { descriptionRender(); return <textarea aria-label={ariaLabel} defaultValue={value} onBlur={onBlur} onChange={event => onChange({ markdown: event.target.value })}/> } }))
vi.mock('@/components/projects-page/project-target-date-picker', () => ({ ProjectDatePicker: ({ buttonClassName, children, label, onChange }: { buttonClassName?: string; children: ReactNode; label: string; onChange: (value: string) => void }) => <button aria-label={label} className={buttonClassName} onClick={() => onChange('2026-09-01')}>{children}</button> }))

import { ProjectOverview } from './project-overview'

describe('project overview workflow', () => {
  function overview() {
    const data = makeBootstrap()
    const props = { ...data, project, projectUpdates: [], projectIssues: [], integrationConnections: [], save: vi.fn(),
      onTabChange: vi.fn() } as unknown as ComponentProps<typeof ProjectOverview>
    return (changes: Partial<typeof props> = {}) => <I18nProvider><ProjectOverview {...props}
      issueData={{ ...data, issues: [] }} projects={[project, { ...project, id: 'other' }]} {...changes}/></I18nProvider>
  }

  it('updates the status trigger from its directory and selects the next option', async () => {
    const view = overview()
    const { rerender } = render(view())
    const status = { ...project.status, name: 'Renamed status' }
    const save = vi.fn()
    rerender(view({ projectStatuses: [status, { ...status, id: 'other' }], save }))
    const button = screen.getByRole('button', { name: 'Change Status' })
    expect(button).toHaveTextContent(status.name)
    await userEvent.click(button)
    expect(save).toHaveBeenCalledWith({ statusId: 'other' })
  })

  it('keeps the overview status picker idle during unrelated edits', () => {
    const view = overview()
    const { rerender } = render(view())
    expect(propertyRender).toHaveBeenCalledWith('Status')
    propertyRender.mockClear()
    for (let i = 0; i < 5; i++) rerender(view())
    expect(propertyRender).not.toHaveBeenCalledWith('Status')
  })

  it('uses a changed status on first selection and retains the unsubmitted description', async () => {
    const view = overview()
    const { rerender } = render(view())
    const editor = screen.getByLabelText('Project description')
    fireEvent.change(editor, { target: { value: 'Still editing' } })
    const status = { ...project.status, name: 'Revised', id: 'revised' }
    const save = vi.fn()
    rerender(view({ project: { ...project, status }, projectStatuses: [status, project.status], save }))
    expect(screen.getByLabelText('Project description')).toBe(editor)
    expect(editor).toHaveValue('Still editing')
    const change = screen.getByRole('button', { name: 'Change Status' })
    expect(change).toHaveTextContent('Revised')
    await userEvent.click(change)
    expect(save).toHaveBeenCalledWith({ statusId: project.status.id })
  })

  it('keeps the description editor stable across overview renders and commits the latest draft', () => {
    const data = makeBootstrap()
    const save = vi.fn().mockResolvedValue(undefined)
    const props = { issueData: data, project: { ...project, description: 'Before', milestones: [], resources: [] },
      projects: [project], initiatives: [], documents: [], projectStatuses: [project.status], projectUpdates: [],
      users: data.users, teams: data.teams, labels: [], labelGroups: [], projectIssues: [], save: vi.fn(),
      onTabChange: vi.fn(), integrationConnections: [], viewer: data.viewer } as unknown as ComponentProps<typeof ProjectOverview>
    const view = render(<I18nProvider><ProjectOverview {...props}/></I18nProvider>)
    const editor = screen.getByLabelText('Project description')
    descriptionRender.mockClear()
    fireEvent.change(editor, { target: { value: 'New text' } })
    view.rerender(<I18nProvider><ProjectOverview {...props} save={save}/></I18nProvider>)
    fireEvent.blur(editor)
    expect(save).toHaveBeenCalledWith({ description: 'New text' })
    expect(descriptionRender).not.toHaveBeenCalled()
  })

  it('hides disabled initiative and customer features including the properties menu', async () => {
    const data=makeBootstrap()
    data.workspaceSettings.featureFlags={...data.workspaceSettings.featureFlags,initiatives:false,'customer-requests':false}
    const props={issueData:data,project:{...project,milestones:[],resources:[],customers:['Existing customer'],initiatives:['initiative']},projects:[project],initiatives:[{id:'initiative',name:'Hidden initiative',status:'planned'}],documents:[],projectStatuses:[project.status],projectUpdates:[],users:data.users,teams:data.teams,labels:[],labelGroups:[],projectIssues:[],save:vi.fn(),onTabChange:vi.fn(),integrationConnections:[],viewer:data.viewer} as unknown as ComponentProps<typeof ProjectOverview>
    render(<I18nProvider><ProjectOverview {...props}/></I18nProvider>)
    expect(screen.queryByText('Customers')).toBeNull()
    expect(screen.queryByText('Initiatives')).toBeNull()
    expect(screen.queryByText('Existing customer')).toBeNull()
    await userEvent.click(screen.getByRole('button',{name:'More project properties'}))
    expect(screen.queryByText('Initiatives')).toBeNull()
  })
  it('edits project fields, navigates updates, and creates scoped resources', async () => {
    const user = userEvent.setup()
    const data = makeBootstrap()
    const save = vi.fn().mockResolvedValue(undefined)
    const onTabChange = vi.fn()
    const onCreateResource = vi.fn().mockResolvedValue({ id: 'resource-1' })
    const onCreateMilestone = vi.fn().mockResolvedValue({ id: 'milestone-1', name: 'Launch' })
    const props = {
      project: { ...project, milestones: [], resources: [], customers: [] }, projects: [project], initiatives: [],
      documents: data.documents, projectStatuses: [project.status], projectUpdates: [], users: data.users, teams: data.teams,
      labels: [], labelGroups: [], projectIssues: [], save, onTabChange,
      onCreateResource, onUpdateResource: vi.fn(), onDeleteResource: vi.fn(),
      onCreateMilestone, onUpdateMilestone: vi.fn(), onDeleteMilestone: vi.fn(),
    } as unknown as ComponentProps<typeof ProjectOverview>
    render(<I18nProvider><ProjectOverview {...props}/></I18nProvider>)

    const name = screen.getByRole('textbox', { name: 'Project name' })
    await user.clear(name)
    await user.type(name, 'Renamed project')
    await user.tab()
    expect(save).toHaveBeenCalledWith({ name: 'Renamed project' })
    await user.click(screen.getByRole('button', { name: 'Change project icon' }))
    expect(save).toHaveBeenCalledWith({ icon: 'Cube', color: '#123456' })
    await user.click(screen.getByRole('button', { name: /Write first project update/ }))
    expect(onTabChange).toHaveBeenCalledWith('activity')
    expect(screen.queryByText('No issues in scope')).toBeNull()
    expect(screen.getByText('Write first project update').closest('section')).toHaveClass('is-empty')

    await user.click(screen.getByRole('button', { name: 'Milestone' }))
    await user.type(screen.getByRole('textbox', { name: 'Milestone name' }), 'Launch')
    await user.keyboard('{Enter}')
    await waitFor(() => expect(onCreateMilestone).toHaveBeenCalledWith(project.id, expect.objectContaining({ name: 'Launch' })))


    await user.click(screen.getByRole('button', { name: 'Add document or link…' }))
    await user.click(await screen.findByText('Create new document…'))
    expect(onCreateResource).toHaveBeenCalledWith(project.id, { type: 'document', title: '' })
  })

  it('keeps the resource menu idle and creates on the latest project after a remote addition', async () => {
    const tip = vi.spyOn(tips, 'FlowTooltip')
    try {
      const page = overview()
      const labels = () => tip.mock.calls.map(([props]) => props.label)
      const view = render(page({ onCreateResource: vi.fn() }))
      expect(labels()).toContain('Add document or link')
      tip.mockClear()
      view.rerender(page({ onCreateResource: vi.fn() }))
      expect.soft(labels()).not.toContain('Add document or link')
      const changed = { ...project, resources: [{ id: 'link', type: 'link', title: 'Updated link', url: '/new' }] } as typeof project
      const create = vi.fn().mockResolvedValue(undefined)
      view.rerender(page({ project: changed, onCreateResource: vi.fn() }))
      view.rerender(page({ project: changed, onCreateResource: create }))
      expect(screen.getByText('Updated link')).toBeVisible()
      await userEvent.click(screen.getByRole('button', { name: 'Add document or link…' }))
      await userEvent.click(await screen.findByText('Create new document…'))
      expect(create).toHaveBeenCalledWith(project.id, { type: 'document', title: '' })
    } finally { tip.mockRestore() }
  })

  it('shows document resources with their live title and Untitled when empty', () => {
    const data = makeBootstrap()
    const doc = (id: string, title: string) => ({ id, slugId: id, title, content: '', projectIds: [project.id], teamIds: [], subscriberIds: [], favorite: false, revisions: [], creator: data.viewer, createdAt: '2026-09-01T00:00:00Z', updatedAt: '2026-09-01T00:00:00Z' })
    const resource = (id: string, title: string) => ({ id, projectId: project.id, type: 'document', title, url: `/workspace/document/${id}`, pinnedTeamIds: [], createdAt: '2026-09-01T00:00:00Z' })
    const props = {
      issueData: data, project: { ...project, milestones: [], customers: [], resources: [resource('doc-a', 'Stale title'), resource('doc-b', 'Untitled document')] },
      projects: [project], initiatives: [], documents: [doc('doc-a', 'Roadmap'), doc('doc-b', '')], projectStatuses: [project.status], projectUpdates: [], users: data.users, teams: data.teams,
      labels: [], labelGroups: [], projectIssues: [], save: vi.fn(), onTabChange: vi.fn(), integrationConnections: [], viewer: data.viewer,
      onCreateResource: vi.fn(), onUpdateResource: vi.fn(), onDeleteResource: vi.fn(), onCreateMilestone: vi.fn(), onUpdateMilestone: vi.fn(), onDeleteMilestone: vi.fn(),
    } as unknown as ComponentProps<typeof ProjectOverview>
    render(<I18nProvider><ProjectOverview {...props}/></I18nProvider>)
    const titles = [...document.querySelectorAll('.project-overview__resource .project-resource-title')].map(node => node.textContent)
    expect(titles).toEqual(['Roadmap', 'Untitled'])
    expect(screen.getByRole('button', { name: 'Untitled actions' })).toBeInTheDocument()
  })

  it('lists the initiatives without the add button when the viewer may not edit them', () => {
    onTestFinished(() => setViewerCanEditInitiatives(true))
    const data = makeBootstrap()
    const initiative = { id: 'initiative-1', name: 'Growth', status: 'active' }
    const overview = () => <I18nProvider><ProjectOverview {...({ issueData: data, projects: [project], documents: [], projectStatuses: [project.status], projectUpdates: [], users: data.users, teams: data.teams, labels: [], labelGroups: [], projectIssues: [], save: vi.fn(), onTabChange: vi.fn(), integrationConnections: [], viewer: data.viewer, onCreateResource: vi.fn(), onUpdateResource: vi.fn(), onDeleteResource: vi.fn(), project: { ...project, milestones: [], resources: [], customers: [], initiatives: ['initiative-1'] }, initiatives: [initiative] } as unknown as ComponentProps<typeof ProjectOverview>)}/></I18nProvider>
    const { rerender } = render(overview())
    expect(screen.getByRole('button', { name: 'Change Initiatives' })).toBeVisible()
    setViewerCanEditInitiatives(false)
    rerender(overview())
    expect(screen.getByText('Growth')).toBeVisible()
    expect(screen.queryByRole('button', { name: 'Change Initiatives' })).toBeNull()
  })

  it('hides empty optional rows and shows them once they have values', () => {
    const data = makeBootstrap()
    const label = { id: 'label-1', name: 'Frontend', color: '#5e6ad2' }
    const base = { issueData: data, projects: [project], documents: [], projectStatuses: [project.status], projectUpdates: [], users: data.users, teams: data.teams, labelGroups: [], projectIssues: [], save: vi.fn(), onTabChange: vi.fn(), integrationConnections: [], viewer: data.viewer, onCreateResource: vi.fn(), onUpdateResource: vi.fn(), onDeleteResource: vi.fn() }
    const initiative = { id: 'initiative-1', name: 'Growth', status: 'active' }
    const { rerender } = render(<I18nProvider><ProjectOverview {...({ ...base, project: { ...project, milestones: [], resources: [], customers: [], initiatives: [], labelIds: [] }, initiatives: [initiative], labels: [label] } as unknown as ComponentProps<typeof ProjectOverview>)}/></I18nProvider>)
    expect(screen.queryByRole('heading', { name: 'Initiatives' })).toBeNull()
    expect(screen.queryByRole('heading', { name: 'Labels' })).toBeNull()
    // The reference app keeps the Customers row on every overview (with "Add customer request" when empty).
    expect(screen.getByRole('heading', { name: 'Customers' })).toBeVisible()
    expect(screen.getByRole('heading', { name: 'Resources' })).toBeVisible()
    rerender(<I18nProvider><ProjectOverview {...({ ...base, project: { ...project, milestones: [], resources: [], customers: ['Acme'], initiatives: ['initiative-1'], labelIds: ['label-1'] }, initiatives: [initiative], labels: [label] } as unknown as ComponentProps<typeof ProjectOverview>)}/></I18nProvider>)
    expect(screen.getByRole('heading', { name: 'Initiatives' })).toBeVisible()
    expect(screen.getByRole('heading', { name: 'Labels' })).toBeVisible()
    expect(screen.getByRole('heading', { name: 'Customers' })).toBeVisible()
  })

  it('lists H1–H3 headings of an HTML description in the outline rail', () => {
    const data = makeBootstrap()
    const props = {
      issueData: data, project: { ...project, description: '<p>Intro</p><h2>Goals &amp; scope</h2><p>x</p><h3><strong>Risks</strong></h3>', milestones: [], resources: [], customers: [] },
      projects: [project], initiatives: [], documents: [], projectStatuses: [project.status], projectUpdates: [], users: data.users, teams: data.teams,
      labels: [], labelGroups: [], projectIssues: [], save: vi.fn(), onTabChange: vi.fn(), integrationConnections: [], viewer: data.viewer,
      onCreateResource: vi.fn(), onUpdateResource: vi.fn(), onDeleteResource: vi.fn(), onCreateMilestone: vi.fn(), onUpdateMilestone: vi.fn(), onDeleteMilestone: vi.fn(),
    } as unknown as ComponentProps<typeof ProjectOverview>
    render(<I18nProvider><ProjectOverview {...props}/></I18nProvider>)
    const outline = screen.getByRole('navigation', { name: 'Document outline' })
    expect([...outline.querySelectorAll('button')].map(button => button.getAttribute('aria-label'))).toEqual(['Description', 'Goals & scope', 'Risks'])
  })

  it('names the rename button in Chinese and preserves the milestone title', () => {
    localStorage.setItem('flow:locale', 'zh-CN')
    onTestFinished(() => localStorage.removeItem('flow:locale'))
    const milestone = { id: 'm1', projectId: project.id, name: 'Inbox $&', description: '', createdAt: '', updatedAt: '' }
    render(overview()({ project: { ...project, milestones: [milestone] } }))
    expect(screen.getByText(milestone.name, { selector: 'button' })).toHaveAccessibleName('重命名 Inbox $&')
  })

  it('renders milestones collapsed with a static title and an outline rail', async () => {
    const user = userEvent.setup()
    const data = makeBootstrap()
    const onUpdateMilestone = vi.fn().mockResolvedValue(undefined)
    const props = {
      issueData: data, project: { ...project, description: 'Intro\n\n## Goals\n\n- one', milestones: [{ id: 'm1', name: 'Alpha', description: '', targetDate: '' }], resources: [], customers: [] },
      projects: [project], initiatives: [], documents: [], projectStatuses: [project.status], projectUpdates: [], users: data.users, teams: data.teams,
      labels: [], labelGroups: [], projectIssues: [], save: vi.fn(), onTabChange: vi.fn(), integrationConnections: [], viewer: data.viewer,
      onCreateResource: vi.fn(), onUpdateResource: vi.fn(), onDeleteResource: vi.fn(), onCreateMilestone: vi.fn(), onUpdateMilestone, onDeleteMilestone: vi.fn(),
    } as unknown as ComponentProps<typeof ProjectOverview>
    render(<I18nProvider><ProjectOverview {...props}/></I18nProvider>)

    const outline = screen.getByRole('navigation', { name: 'Document outline' })
    expect([...outline.querySelectorAll('button')].map(button => button.getAttribute('aria-label'))).toEqual(['Description', 'Goals', 'Milestones', 'Alpha'])
    // The reference app: sections carry a 16px icon, children do not; the section in view is marked current; one rail bar per row.
    expect(outline.querySelectorAll('.project-overview__outline-bar')).toHaveLength(4)
    expect(outline.querySelectorAll('[aria-current="location"]')).toHaveLength(1)
    expect(outline.querySelector('[aria-current="location"]')).toHaveAttribute('data-level', '0')
    expect(screen.getByRole('button', { name: 'Description' }).querySelector('svg')).not.toBeNull()
    expect(screen.getByRole('button', { name: 'Milestones' }).querySelector('svg')).not.toBeNull()
    expect(screen.getByRole('button', { name: 'Goals' }).querySelector('svg')).toBeNull()
    expect(screen.queryByRole('textbox', { name: 'Milestone description' })).toBeNull()
    expect(screen.getByRole('button', { name: 'Expand' })).toHaveAttribute('aria-expanded', 'false')
    expect(screen.getByText('Set target date')).toBeVisible()
    // Undated milestones reveal "Set target date" (and its separator) only on row hover / focus-within.
    expect(screen.getByText('Set target date').closest('button')).toHaveClass('project-overview__milestone-date', 'is-unset')
    // The reference app shows no separator dot before the issue count while the milestone has no target date.
    expect(document.querySelector('.project-overview__milestone-dot')).toBeNull()
    expect(screen.queryByRole('textbox', { name: 'Milestone name' })).toBeNull()

    await user.click(screen.getByRole('button', { name: 'Rename Alpha' }))
    const name = screen.getByRole('textbox', { name: 'Milestone name' })
    expect(name).toHaveFocus()
    await user.clear(name)
    await user.type(name, 'Beta{Enter}')
    expect(onUpdateMilestone).toHaveBeenCalledWith(project.id, 'm1', { name: 'Beta' })
    expect(screen.queryByRole('textbox', { name: 'Milestone name' })).toBeNull()
  })

  it('shows the team name and resource tooltips', async () => {
    const user = userEvent.setup()
    const data = makeBootstrap()
    const team = data.teams.find(item => item.id === 'team-1') ?? data.teams[0]
    const props = { issueData: data, project: { ...project, teamIds: [team.id], milestones: [], resources: [], customers: [] }, projects: [project], initiatives: [], documents: [], projectStatuses: [project.status], projectUpdates: [], users: data.users, teams: data.teams, labels: [], labelGroups: [], projectIssues: [], save: vi.fn(), onTabChange: vi.fn(), integrationConnections: [], viewer: data.viewer } as unknown as ComponentProps<typeof ProjectOverview>
    render(<I18nProvider><ProjectOverview {...props}/></I18nProvider>)
    const teamChip = screen.getByRole('button', { name: team.name })
    expect(teamChip).toHaveAttribute('aria-disabled', 'true')
    await user.hover(teamChip)
    await waitFor(() => expect(screen.queryAllByRole('tooltip').some(tooltip => tooltip.textContent === team.name)).toBe(true), { timeout: 2000 })
    await user.keyboard('{Escape}')
    await user.hover(screen.getByRole('button', { name: /Add document or link/ }))
    await waitFor(() => expect(screen.queryAllByRole('tooltip').some(tooltip => tooltip.textContent === 'Add document or link')).toBe(true), { timeout: 2000 })
  })

  it('uses the reference app\'s overview milestone menu and an icon-only resource add button once resources exist', async () => {
    const user = userEvent.setup()
    const data = makeBootstrap()
    const other = { ...project, id: 'project-other', name: 'Other project' }
    const onMoveMilestone = vi.fn().mockResolvedValue(undefined)
    const onConvertMilestone = vi.fn().mockResolvedValue(other)
    const milestone = { id: 'milestone-alpha', projectId: project.id, name: 'Alpha', description: '', createdAt: '2026-09-27T00:00:00.000Z', updatedAt: '2026-09-27T00:00:00.000Z', descriptionRevisions: [{ id: 'rev-1', projectId: project.id, description: 'Earlier milestone scope', author: data.viewer, createdAt: '2026-09-28T00:00:00.000Z' }] }
    const props = {
      project: { ...project, milestones: [milestone], resources: [{ id: 'resource-1', type: 'link', title: 'Spec', url: 'https://example.com/spec', createdAt: '2026-09-27T00:00:00.000Z' }], customers: [] },
      projects: [project, other], initiatives: [], documents: [], projectStatuses: [project.status], projectUpdates: [], users: data.users, teams: data.teams,
      labels: [], labelGroups: [], projectIssues: [], save: vi.fn(), onTabChange: vi.fn(),
      onCreateResource: vi.fn(), onUpdateResource: vi.fn(), onDeleteResource: vi.fn(),
      onCreateMilestone: vi.fn(), onUpdateMilestone: vi.fn(), onDeleteMilestone: vi.fn(), onMoveMilestone, onConvertMilestone,
    } as unknown as ComponentProps<typeof ProjectOverview>
    render(<I18nProvider><ProjectOverview {...props}/></I18nProvider>)
    const add = screen.getByRole('button', { name: 'Add document or link…' })
    expect(add).toHaveClass('is-icon')
    expect(add).not.toHaveTextContent('Add document or link…')

    await user.click(screen.getByRole('button', { name: 'Open menu' }))
    const menu = await screen.findByRole('menu')
    expect(within(menu).getAllByRole('menuitem').map(item => item.textContent?.replace(/⌘ ⌫$|▶$/, ''))).toEqual(['Edit…', 'Copy', 'Show description history', 'Move milestone to', 'Convert to project', 'Delete'])
    await user.click(within(menu).getByRole('menuitem', { name: 'Convert to project' }))
    await waitFor(() => expect(onConvertMilestone).toHaveBeenCalledWith(project.id, 'milestone-alpha'))

    await user.click(screen.getByRole('button', { name: 'Open menu' }))
    await user.click(within(await screen.findByRole('menu')).getByRole('menuitem', { name: 'Edit…' }))
    expect(await screen.findByRole('textbox', { name: 'Milestone name' })).toHaveValue('Alpha')
    expect(screen.getByRole('textbox', { name: 'Milestone name' })).toHaveFocus()
    expect(screen.getByRole('textbox', { name: 'Milestone description' })).toBeInTheDocument()

    // Show description history lists the milestone's earlier descriptions.
    await user.click(screen.getByRole('button', { name: 'Open menu' }))
    await user.click(within(await screen.findByRole('menu')).getByRole('menuitem', { name: 'Show description history' }))
    const history = await screen.findByRole('dialog', { name: 'Description history' })
    expect(within(history).getByText('Earlier milestone scope')).toBeInTheDocument()
  })
})

it('reveals the milestone addressed by a project link', () => {
  const data = makeBootstrap()
  const milestone = { id: 'project_milestone_1', name: 'Launch', description: '', projectId: project.id, createdAt: '', updatedAt: '' }
  const before = location.href
  const previous = Object.getOwnPropertyDescriptor(HTMLElement.prototype, 'scrollIntoView')
  const reveal = vi.fn()
  Object.defineProperty(HTMLElement.prototype, 'scrollIntoView', { configurable: true, value: reveal })
  onTestFinished(() => {
    history.replaceState(null, '', before)
    if (previous) Object.defineProperty(HTMLElement.prototype, 'scrollIntoView', previous)
    else Reflect.deleteProperty(HTMLElement.prototype, 'scrollIntoView')
  })
  history.replaceState(null, '', agentEntityPath(data, { kind: 'milestone', milestone, project }))
  expect(parseAppRoute(location.pathname)).toMatchObject({ kind: 'project', projectSlugId: project.slugId, tab: 'overview' })
  const props = {
    issueData: data, project: { ...project, milestones: [milestone], resources: [], customers: [] }, projects: [project], initiatives: [],
    documents: [], projectStatuses: [project.status], projectUpdates: [], users: data.users, teams: data.teams, labels: [], labelGroups: [],
    projectIssues: [], save: vi.fn(), onTabChange: vi.fn(), integrationConnections: [], viewer: data.viewer,
  } as unknown as ComponentProps<typeof ProjectOverview>
  render(<I18nProvider><ProjectOverview {...props}/></I18nProvider>)
  const target = document.getElementById('milestone-' + milestone.id)
  expect(target).toBeTruthy()
  expect(reveal.mock.contexts).toContain(target)
})

it('offers the first update only after the overview history confirms an empty result', async () => {
  const data = makeBootstrap({ issueCollectionPaged: true })
  const props = { issueData: data, project, projects: [project], initiatives: [], documents: [],
    projectStatuses: [project.status], projectUpdates: [], users: data.users, teams: data.teams, labels: [],
    labelGroups: [], projectIssues: [], save: vi.fn(), onTabChange: vi.fn(), integrationConnections: [],
    viewer: data.viewer } as unknown as ComponentProps<typeof ProjectOverview>
  const view = (projectUpdates: typeof data.projectUpdates) =>
    <WorkspaceStoreProvider data={{ ...data, projectUpdates }} session={null} account={null}>
      <I18nProvider><ProjectOverview {...props}/></I18nProvider>
    </WorkspaceStoreProvider>
  const { rerender } = render(view({}))
  expect(screen.queryByText('Write first project update')).toBeNull()
  expect(document.querySelector('.project-overview__latest [role=status]')).toBeVisible()
  fireEvent(window, new CustomEvent('flow:project-history-failed', { detail: project.id }))
  const retry = screen.getByRole('button', { name: 'Retry' })
  retry.focus()
  await userEvent.keyboard('{Enter}')
  const latest = document.querySelector('.project-overview__latest')
  expect(latest).toHaveFocus()
  rerender(view({ [project.id]: [] }))
  expect(latest).toHaveFocus()
  expect(screen.getByText('Write first project update')).toBeVisible()
})
