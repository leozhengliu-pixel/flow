import { loadStyleRules, testLocalizedStyle } from '@/test/localized-styles'
import { useState, type ReactNode } from 'react'
import { RowMenuContext, useReloadMenus } from '@/components/property/use-property-command'
import * as menus from '@/components/property/property-menu'
import { clearNavigationCache } from '@/lib/navigation-cache'
import { ISSUE_QUERY_INVALIDATED } from '@/components/issue-explorer/paged-issue-invalidation'
import * as people from '@/components/property/people-context'
import * as issueIcons from '@/components/issue/issue-icons'
import { labelDisplayColor } from '@/lib/label-colors'
import { labelChoice } from '@/lib/labels'
import { IssueBoard } from '@/components/issue-explorer/issue-board'
import { readFileSync } from 'node:fs'
import path from 'node:path'
import userEvent from '@testing-library/user-event'
import { act, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { VirtuosoMockContext } from 'react-virtuoso'
import { beforeAll, beforeEach, describe, expect, it, vi } from 'vitest'

import { I18nProvider, useAccountLanguage } from '@/i18n/i18n'
import { loadChineseDictionary } from '@/i18n/translate'
import { PeopleProvider } from '@/components/property/people-provider'
import { useRowPickerOptions } from '@/components/issue-explorer/use-row-picker-options'
import { createIssueChoices, IssueChoices } from '@/lib/issue-label-choices'
import { backlog, label, makeBootstrap, makeIssue, project, started, teammate, viewer } from '@/test/fixtures'
import { WorkspaceStoreProvider } from '@/store/application-store-context'
import { explorerPropertyOptions, issueToExplorerRow } from '@/components/issue-explorer/issue-explorer-model'
import { buildIssueGroups } from '@/components/issue-explorer/issue-grouping'
import { createIssueDisplayOptions } from './my-issues-display-defaults'
import { IssueRowActionsProvider } from './issue-row-actions'
import { MyIssuesList, MyIssuesRow, RowCommandPicker, SubIssueProgress, type MyIssuesGroupData } from './my-issues-list'

it('uses the dark theme label color for a generated row menu dot', async ({ onTestFinished }) => {
  const root = document.documentElement
  const theme = root.dataset.theme
  onTestFinished(() => { if (theme === undefined) delete root.dataset.theme; else root.dataset.theme = theme })
  root.dataset.theme = 'dark'
  const color = '#080808'
  render(<I18nProvider><RowCommandPicker propertyLabel="Labels" label="Choose labels" multi kind="labels"
    options={[{ id: 'ink', label: 'Ink', color, kind: 'labels' }]} searchLabel="Search" selectedIds={[]}
    trigger="Labels" onSelect={vi.fn()} open/></I18nProvider>)
  const option = await screen.findByRole('option', { name: 'Ink' })
  const expected = labelDisplayColor(color, 'dark')
  expect(expected).not.toBe(color)
  expect(option.querySelector('.property-command-icon i')).toHaveStyle({ backgroundColor: expected })
})

it('keeps a closed status trigger idle across unrelated issue edits', () => {
  const status = vi.spyOn(issueIcons, 'StatusIcon')
  try {
    const data = makeBootstrap()
    const row = <MyIssuesRow issue={issueToExplorerRow(data.issues[0], 'flow')} displayProperties={new Set(['status'])}/>
    const tree = (title: string) => <I18nProvider><WorkspaceStoreProvider session={null} account={null}
      data={{ ...data, issues: [data.issues[0], makeIssue({ id: 'other', title })] }}>{row}</WorkspaceStoreProvider></I18nProvider>
    const view = render(tree('Before'))
    expect(status).toHaveBeenCalled()
    status.mockClear()
    view.rerender(tree('After'))
    expect(status).not.toHaveBeenCalled()
  } finally { status.mockRestore() }
})

it.each(['membership', 'epoch'])('keeps all status triggers and an open search through a %s update', async event => {
  const menu = vi.spyOn(menus, 'PropertyMenu')
  try {
    const data = makeBootstrap({ sync: { schema: 2, head: '1', authzEpoch: '1', capabilities: [], collections: {}, revision: 1 } })
    const issues = Array.from({ length: 300 }, (_, index) => issueToExplorerRow(makeIssue({ id: 'row-' + index, state: backlog }), 'flow'))
    const change = vi.fn()
    const rows = <VirtuosoMockContext.Provider value={{ viewportHeight: 16000, itemHeight: 44 }}>
      <MyIssuesList groups={[{ id: 'all', label: 'All', issues }]} displayProperties={new Set(['status'])}
        propertyOptions={explorerPropertyOptions(data)} onPropertyChange={change}/>
    </VirtuosoMockContext.Provider>
    const page = (snapshot: typeof data) => <I18nProvider><WorkspaceStoreProvider session={null} account={null} data={snapshot}>{rows}</WorkspaceStoreProvider></I18nProvider>
    const view = render(page(data))
    const buttons = [...document.querySelectorAll<HTMLButtonElement>('button[data-property="status"]')]
    expect(buttons).toHaveLength(300)
    fireEvent.click(buttons[0])
    const input = await screen.findByPlaceholderText<HTMLInputElement>('Change status...')
    await waitFor(() => expect(input).toHaveFocus())
    fireEvent.change(input, { target: { value: 'in' } })
    menu.mockClear()
    if (event === 'membership') act(() => {
      clearNavigationCache(data.viewer.id, data.workspace.urlKey)
      window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: data.workspace.urlKey, force: true } }))
    })
    else view.rerender(page({ ...data, sync: { ...data.sync!, authzEpoch: '2' } }))
    expect({ detached: buttons.filter(button => !button.isConnected).length, calls: menu.mock.calls.filter(([props]) => props.label === 'Status').length,
      focused: document.activeElement === input, query: input.isConnected && input.value }).toEqual({ detached: 0, calls: 0, focused: true, query: 'in' })
    expect(change).not.toHaveBeenCalled()
    fireEvent.keyDown(input, { key: 'Enter' })
    expect(change).toHaveBeenCalledExactlyOnceWith(issues[0], 'status', started.id)
  } finally { menu.mockRestore() }
})

it('checks the current workflow before applying a previously listed status', async () => {
  const data = makeBootstrap()
  const issue = issueToExplorerRow(makeIssue({ state: backlog }), 'flow')
  const change = vi.fn()
  const row = <MyIssuesRow issue={issue} displayProperties={new Set(['status'])} propertyOptions={explorerPropertyOptions(data)} onPropertyChange={change}/>
  const page = (states: typeof data.states) => <I18nProvider><WorkspaceStoreProvider session={null} account={null} data={{ ...data, states }}>{row}</WorkspaceStoreProvider></I18nProvider>
  const view = render(page(data.states))
  await userEvent.click(screen.getByRole('combobox', { name: /Change status/ }))
  const input = await screen.findByPlaceholderText('Change status...')
  fireEvent.change(input, { target: { value: 'in' } })
  view.rerender(page([backlog]))
  fireEvent.keyDown(input, { key: 'Enter' })
  expect(change).not.toHaveBeenCalled()
})

it('uses a changed team workflow and the newest action on the first status selection', async () => {
  const teamId = 'team-1'
  const data = makeBootstrap()
  const issue = issueToExplorerRow(makeIssue({ state: started }), 'flow')
  const options = explorerPropertyOptions(data, data.issues)
  const tree = (own: string, change: () => void) => <I18nProvider><WorkspaceStoreProvider session={null} account={null}
    data={{ ...data, states: data.states.map(s => ({ ...s, teamId: s.id === own ? teamId : 'another' })) }}>
    <MyIssuesRow issue={issue} displayProperties={new Set(['status'])} propertyOptions={options} onPropertyChange={change}/>
  </WorkspaceStoreProvider></I18nProvider>
  const old = vi.fn(), current = vi.fn()
  const view = render(tree(started.id, old))
  view.rerender(tree(backlog.id, current))
  await userEvent.click(screen.getByRole('combobox', { name: /Change status/ }))
  await userEvent.click(await screen.findByRole('option', { name: /Backlog/ }))
  expect(current).toHaveBeenCalledWith(issue, 'status', backlog.id)
  expect(old).not.toHaveBeenCalled()
})

it('builds only the opened picker once across rows and leaves filter counts cold', async () => {
  const reads = { people: 0, projects: 0, labels: 0, cycles: 0, counts: 0 }
  const data = makeBootstrap({
    users: [{ ...viewer, get displayName() { reads.people++; return viewer.displayName } }],
    projects: [{ ...project, get name() { reads.projects++; return project.name } }],
    labels: [{ ...label, get name() { reads.labels++; return label.name } }],
    cycles: [{ id: 'c', get name() { reads.cycles++; return 'Sprint' } }] as never,
    issues: [{ ...makeIssue(), get priority() { reads.counts++; return 2 } }],
  })
  function Rows() {
    const { pickerOptions } = useRowPickerOptions(data, data.issues)
    return <I18nProvider>{['a', 'b'].map(id => <MyIssuesRow key={id} issue={issueToExplorerRow(makeIssue({ id, project, cycleId: 'c' }), 'flow')}
      displayProperties={new Set(['assignee', 'labels', 'project', 'cycle'])} propertyOptions={pickerOptions}/>)}</I18nProvider>
  }
  render(<Rows/>)
  expect(reads).toEqual({ people: 0, projects: 0, labels: 0, cycles: 0, counts: 0 })
  for (const button of screen.getAllByRole('combobox', { name: /Change project/ })) {
    await userEvent.click(button)
    expect(await screen.findByRole('option', { name: new RegExp(project.name) })).toBeVisible()
    await userEvent.keyboard('{Escape}')
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull())
    expect(reads).toEqual({ people: 0, projects: 1, labels: 0, cycles: 0, counts: 0 })
  }
})

it('keeps row inputs idle but follows a renamed label and newest menu choices', async () => {
  const read = vi.spyOn(people, 'usePeopleDirectory')
  try {
    const data = makeBootstrap()
    const issue = issueToExplorerRow(makeIssue({ labels: [label] }), 'flow')
    const display = new Set(['labels'] as const)
    const list = (snapshot: typeof data, options = initial) => <I18nProvider>
      <IssueRowActionsProvider value={{ data: snapshot, onUpdateIssue: vi.fn() }}>
        <MyIssuesRow issue={issue} displayProperties={display} propertyOptions={options}/>
      </IssueRowActionsProvider>
    </I18nProvider>
    const initial = explorerPropertyOptions(data)
    const view = render(list(data))
    expect(read).toHaveBeenCalled()
    read.mockClear()
    view.rerender(list({ ...data, issues: [makeIssue({ id: 'other', title: 'Remote change' })] }))
    expect.soft(read).not.toHaveBeenCalled()
    const changed = { ...data, labels: [{ ...label, name: 'Renamed' }] }
    view.rerender(list(changed))
    expect(read).toHaveBeenCalled()
    view.rerender(list(changed, explorerPropertyOptions(changed)))
    await userEvent.click(screen.getByRole('combobox', { name: /Change labels/ }))
    expect(await screen.findByRole('option', { name: /Renamed/ })).toBeVisible()
  } finally { read.mockRestore() }
})

it('renders only the changed row while using the latest list actions', async () => {
  const user = userEvent.setup()
  const data = makeBootstrap()
  const onUpdateIssue = vi.fn()
  let reads = 0
  const first = { ...issueToExplorerRow(makeIssue(), 'flow'), get title() { reads++; return 'Unchanged' } }
  const second = issueToExplorerRow(makeIssue({ id: 'other', title: 'Other' }), 'flow')
  const list = (selected: boolean, open: () => void, select: () => void) =>
    <I18nProvider><IssueRowActionsProvider value={{ data, onUpdateIssue }}>
      <MyIssuesRow issue={first} onOpen={open} onSelect={select}/>
      <MyIssuesRow issue={second} selected={selected} onOpen={open} onSelect={select}/>
    </IssueRowActionsProvider></I18nProvider>
  const initial = vi.fn()
  const view = render(list(false, initial, initial))
  expect(reads).toBeGreaterThan(0)
  reads = 0
  const open = vi.fn(), select = vi.fn()
  view.rerender(list(true, open, select))
  expect(reads).toBe(0)
  expect(screen.getByText('Other').closest('a')).toHaveAttribute('data-selected', 'true')
  await user.click(screen.getByText('Unchanged'))
  expect(open).toHaveBeenCalledWith(first)
  await user.click(screen.getAllByRole('checkbox')[0])
  expect(select).toHaveBeenCalledWith(first.id, true, false)
  expect(initial).not.toHaveBeenCalled()
})

it('redraws only the affected list row on directory renames and refreshes the other picker', async () => {
  const data = makeBootstrap()
  const store = createIssueChoices()
  const properties = new Set(['labels', 'project', 'assignee', 'creator'] as const)
  const changed = makeIssue({ project, assignee: viewer })
  const other = { ...label, id: 'other', name: 'Other', groupId: undefined }
  const stable = issueToExplorerRow(makeIssue({ id: 'second', labels: [other], assignee: undefined }), 'flow', [], data)
  const title = vi.fn(() => stable.title)
  const row = { ...stable, get title() { return title() } }
  function List({ snapshot }: { snapshot: typeof data }) {
    const { pickerOptions } = useRowPickerOptions(snapshot, snapshot.issues)
    return <I18nProvider><PeopleProvider users={snapshot.users} projects={snapshot.projects}>
      <IssueChoices.Provider value={{ store, directory: snapshot, write: vi.fn() }}>
        <IssueRowActionsProvider value={{ data: snapshot, onUpdateIssue: vi.fn() }}>
          <MyIssuesRow issue={issueToExplorerRow(changed, 'flow', [], snapshot)} displayProperties={properties} propertyOptions={pickerOptions}/>
          <MyIssuesRow issue={row} displayProperties={properties} propertyOptions={pickerOptions}/>
        </IssueRowActionsProvider>
      </IssueChoices.Provider>
    </PeopleProvider></I18nProvider>
  }
  const page = render(<List snapshot={{ ...data, labels: [label, other] }}/>)
  expect(title).toHaveBeenCalled()
  title.mockClear()
  page.rerender(<List snapshot={{ ...data, labels: [label, other], states: [{ ...data.states[0], color: '#112233' }, ...data.states.slice(1)] }}/>)
  expect(title).not.toHaveBeenCalled()
  page.rerender(<List snapshot={{ ...data, labels: [{ ...label, name: 'Blueberry', groupId: undefined }, other],
    projects: [{ ...project, name: 'Winter' }], users: [teammate, { ...viewer, displayName: 'Ari' }] }}/>)
  expect.soft(title).not.toHaveBeenCalled()
  expect(screen.getByText('Winter')).toBeVisible()
  expect(screen.getByText('Blueberry')).toBeVisible()
  expect(screen.getByLabelText(/Current assignee is Ari/)).toBeVisible()
  await userEvent.click(screen.getByText('Other'))
  expect(await screen.findByRole('option', { name: /Blueberry/ })).toBeVisible()
})

it('refreshes an open project picker without rereading the title when its selected entry is replaced', async () => {
  const data = makeBootstrap({ projects: [project] })
  const stable = issueToExplorerRow(makeIssue({ project }), 'flow', [], data)
  const title = vi.fn(() => stable.title)
  const issue = { ...stable, get title() { return title() } }
  const properties = new Set(['project'] as const)
  function List({ snapshot }: { snapshot: typeof data }) {
    const { pickerOptions } = useRowPickerOptions(snapshot, snapshot.issues)
    return <I18nProvider><IssueRowActionsProvider value={{ data: snapshot, onUpdateIssue: vi.fn() }}>
      <MyIssuesRow issue={issue} displayProperties={properties} propertyOptions={pickerOptions}/>
    </IssueRowActionsProvider></I18nProvider>
  }
  const page = render(<List snapshot={data}/>)
  await userEvent.click(screen.getByRole('combobox', { name: /Change project/ }))
  expect(await screen.findByRole('option', { name: new RegExp(project.name) })).toBeVisible()
  title.mockClear()
  page.rerender(<List snapshot={{ ...data, projects: [{ ...project }, { ...project, id: 'new', name: 'Winter' }] }}/>)
  expect(screen.getByRole('option', { name: /Winter/ })).toBeVisible()
  expect(title).not.toHaveBeenCalled()
})

it('updates agent choices in a bound assignee picker when guest settings change', async () => {
  const agent = { ...teammate, id: 'app_review', name: 'Helper', displayName: 'Helper', app: true, active: true, appScopes: ['app:assignable'] }
  const data = makeBootstrap({ users: [viewer, agent], viewerRole: 'guest' })
  const issue = issueToExplorerRow(makeIssue({ assignee: viewer }), 'flow', [], data)
  const properties = new Set(['assignee'] as const)
  const snapshotFor = (blocked: boolean) => ({ ...data, workspaceSettings: { ...data.workspaceSettings, preventGuestAgents: blocked } })
  function List({ snapshot }: { snapshot: typeof data }) {
    const { pickerOptions } = useRowPickerOptions(snapshot, snapshot.issues)
    return <I18nProvider><IssueRowActionsProvider value={{ data: snapshot, onUpdateIssue: vi.fn() }}>
      <MyIssuesRow issue={issue} displayProperties={properties} propertyOptions={pickerOptions}/>
    </IssueRowActionsProvider></I18nProvider>
  }
  const page = render(<List snapshot={snapshotFor(false)}/>)
  await userEvent.click(screen.getByRole('combobox'))
  expect(await screen.findByRole('option', { name: /Helper/ })).toBeVisible()
  page.rerender(<List snapshot={snapshotFor(true)}/>)
  expect(screen.getByRole('dialog')).toBeVisible()
  expect(screen.queryByRole('option', { name: /Helper/ })).toBeNull()
  page.rerender(<List snapshot={snapshotFor(false)}/>)
  expect(screen.getByRole('option', { name: /Helper/ })).toBeVisible()
})

it('redraws a stable row for language and estimate settings', async () => {
  await loadChineseDictionary()
  const data = makeBootstrap()
  let reads = 0
  const issue = { ...issueToExplorerRow(makeIssue({ estimate: 3 }), 'flow'), get title() { reads++; return 'Estimate test' } }
  function Language({ locale }: { locale: string }) {
    useAccountLanguage(locale)
    return null
  }
  const list = (locale: string, enabled: boolean) =>
    <I18nProvider><Language locale={locale}/><IssueRowActionsProvider value={{ onUpdateIssue: vi.fn(),
      data: enabled ? { ...data, teamSettings: { 'team-1': { estimateType: 'fibonacci' } } as never } : data }}>
      <MyIssuesRow issue={issue}/>
    </IssueRowActionsProvider></I18nProvider>
  const view = render(list('en-US', false))
  expect(screen.queryByLabelText('Estimate 3')).toBeNull()
  reads = 0
  view.rerender(list('en-US', true))
  expect(reads).toBeGreaterThan(0)
  expect(screen.getByLabelText('Estimate 3')).toBeVisible()
  view.rerender(list('en-US', false))
  reads = 0
  view.rerender(list('zh-CN', false))
  await waitFor(() => expect(document.documentElement.lang).toBe('zh-CN'))
  expect(reads).toBeGreaterThan(0)
  view.rerender(list('en-US', false))
})

it('builds no project options for 30 closed issue badges', async () => {
  const user = userEvent.setup()
  let built = 0
  const projects = Array.from({ length: 2500 }, (_, index) => ({
    id: String(index), label: `Project ${index}`, get description() { built++; return 'Description' },
  }))
  const project = { id: '1', name: 'Project 1', color: '#444444' }
  const issues = Array.from({ length: 30 }, (_, index) => issueToExplorerRow(makeIssue({ id: String(index), project }), 'flow'))
  const options = explorerPropertyOptions(makeBootstrap())
  const change = vi.fn()
  const list = (count: number) => <I18nProvider><MyIssuesList groups={[{ id: 'all', label: 'All', issues }]} displayProperties={new Set(['project'])} propertyOptions={{ ...options, project: projects.slice(0, count) }} onPropertyChange={change}/></I18nProvider>
  const view = render(list(projects.length))
  const badges = screen.getAllByRole('combobox', { name: 'Change project. Current project is Project 1' })
  expect(badges).toHaveLength(30)
  expect.soft(built).toBe(0)
  view.rerender(list(3))
  await user.click(badges[0])
  const search = await screen.findByRole('textbox', { name: 'Set project...' })
  await waitFor(() => expect(search).toHaveFocus())
  expect(screen.getAllByRole('option').map(row => row.textContent)).toEqual(['Project 1', 'Project 0', 'Project 2'])
  await user.keyboard('{ArrowDown}{Enter}')
  expect(change).toHaveBeenCalledWith(issues[0], 'project', '2')
  await waitFor(() => expect(badges[0]).toHaveFocus())
})

describe('MyIssuesList label preview', () => {
  it('filters once on first use per team and previews only the edited row', async () => {
    const user = userEvent.setup()
    const extra = { ...label, id: 'extra', name: 'Extra', groupId: undefined }
    const data = makeBootstrap({ labels: [label, extra] })
    const store = createIssueChoices()
    const options = explorerPropertyOptions(data)
    const filter = vi.spyOn(options.labels, 'filter')
    const first = issueToExplorerRow(makeIssue({ labels: [label] }), 'flow')
    const title = vi.fn(() => 'Unchanged')
    const second = { ...first, id: 'second', get title() { return title() } }
    render(<I18nProvider><IssueChoices.Provider value={{ store, directory: data, write: vi.fn() }}>
      <IssueRowActionsProvider value={{ data, onUpdateIssue: vi.fn() }}>
        <MyIssuesRow issue={first} propertyOptions={options}/>
        <MyIssuesRow issue={second} propertyOptions={options}/>
      </IssueRowActionsProvider>
    </IssueChoices.Provider></I18nProvider>)
    expect.soft(filter).not.toHaveBeenCalled()
    title.mockClear()
    act(() => { store.begin([first.id], { addedLabelIds: [extra.id] }) })
    expect(screen.getAllByText('Extra')).toHaveLength(1)
    expect(title).not.toHaveBeenCalled()
    const chips = screen.getAllByRole('combobox', { name: /Change labels/ })
    expect(chips).toHaveLength(2)
    for (const chip of chips) {
      await user.click(chip)
      expect(await screen.findByRole('option', { name: /Extra/ })).toBeVisible()
      expect.soft(filter).toHaveBeenCalledTimes(1)
      await user.keyboard('{Escape}')
      await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull())
    }
  })

  it('reuses the row with a pending label when another issue changes', () => {
    const data = makeBootstrap({ labels: [label] })
    const store = createIssueChoices()
    const choices = { store, directory: data, write: vi.fn() }
    const title = vi.fn(() => 'Saving')
    const row = { ...issueToExplorerRow(makeIssue({ labels: [] }), 'flow'), get title() { return title() } }
    const list = (other: string) => <I18nProvider><IssueChoices.Provider value={choices}>
      <IssueRowActionsProvider value={{ data: { ...data, issues: [makeIssue({ id: 'other', title: other })] }, onUpdateIssue: vi.fn() }}>
        <MyIssuesRow issue={row}/>
      </IssueRowActionsProvider>
    </IssueChoices.Provider></I18nProvider>
    const page = render(list('Before'))
    act(() => { store.begin([row.id], { addedLabelIds: [label.id] }) })
    expect(screen.getByText(label.name)).toBeVisible()
    expect(title).toHaveBeenCalled()
    title.mockClear()
    page.rerender(list('After'))
    expect(title).not.toHaveBeenCalled()
  })

  it('follows description edits and removal while the same row preview is open', async () => {
    const user = userEvent.setup()
    const label = { id: 'bug', name: 'Bug', color: '#eb5757', description: 'Original' }
    const issue = makeIssue({ labels: [label] })
    const data = makeBootstrap({ issues: [issue], labels: [label] })
    const list = <MyIssuesList groups={[{ id: 'all', label: 'All', issues: [issueToExplorerRow(issue, 'flow')] }]} propertyOptions={explorerPropertyOptions(data)}/>
    const page = (description?: string) => <WorkspaceStoreProvider data={{ ...data, labels: [{ ...label, description }] }} account={null} session={null}>
      <I18nProvider>{list}</I18nProvider>
    </WorkspaceStoreProvider>
    const view = render(page(label.description))
    await user.hover(screen.getByText('Bug'))
    const preview = await screen.findByRole('tooltip')
    expect(preview).toHaveTextContent('Original')
    view.rerender(page('Edited elsewhere'))
    expect(preview).toHaveTextContent('Edited elsewhere')
    view.rerender(page())
    expect(preview).toHaveTextContent('No description')
    expect(preview).not.toHaveTextContent('Original')
  })

  it.each(['list', 'board'])('keeps the %s picker open when the last label is removed', async layout => {
    const bug = { id: 'bug', name: 'Bug', color: '#eb5757' }
    const issue = makeIssue({ labels: [bug] })
    const data = makeBootstrap({ issues: [issue], labels: [bug] })
    const row = issueToExplorerRow(issue, 'flow')
    const store = createIssueChoices()
    const change = vi.fn((_: typeof row, property: string, id: string | string[]) => {
      store.begin([row.id], labelChoice(String(id), property === 'labels'))
    })
    const open = vi.fn()
    const props = { propertyOptions: explorerPropertyOptions(data), onPropertyChange: change }
    render(<I18nProvider><IssueChoices.Provider value={{ store, directory: data, write: vi.fn() }}>
      {layout === 'list' ? <MyIssuesRow issue={row} {...props} onOpen={open}/> :
        <IssueBoard {...props} groups={[{ id: 'one', label: 'One', issues: [row] }]} properties={new Set(['labels'])}
          selectedIds={new Set()} onMove={vi.fn()} onOpenIssue={open} onSelectIssue={vi.fn()}/>}
    </IssueChoices.Provider></I18nProvider>)
    const user = userEvent.setup()
    await user.click(screen.getByText('Bug'))
    const option = () => screen.getByRole('option', { name: /Bug/ })
    const picker = await screen.findByRole('listbox')
    expect(option()).toHaveAttribute('aria-checked', 'true')
    await user.click(option())
    expect(change).toHaveBeenCalledExactlyOnceWith(row, 'removeLabel', bug.id)
    expect(picker).toBeVisible()
    expect(option()).toHaveAttribute('aria-checked', 'false')
    await user.click(option())
    expect(change).toHaveBeenLastCalledWith(row, 'labels', bug.id)
    expect(option()).toHaveAttribute('aria-checked', 'true')
    await user.keyboard('{Escape}')
    await waitFor(() => expect(screen.queryByRole('listbox')).toBeNull())
    expect(screen.getByText('Bug')).toBeVisible()
    await user.click(screen.getByText('Bug'))
    await screen.findByRole('listbox')
    await waitFor(() => expect(screen.getByRole('textbox')).toHaveFocus())
    await user.keyboard('Bug{Enter}')
    expect(option()).toHaveAttribute('aria-checked', 'false')
    await user.keyboard('{Escape}')
    await waitFor(() => expect(screen.getByRole('link', { name: new RegExp(issue.identifier) })).toHaveFocus())
    await user.keyboard(' ')
    expect(open).toHaveBeenCalledOnce()
  })

  it.each(['chip', 'context menu'])('sends the clicked ID from the %s and limits choices to the row team', async source => {
    const user = userEvent.setup()
    const label = { id: 'bug', name: 'Bug', color: '#eb5757' }
    const issue = makeIssue({ labels: [label] })
    const data = makeBootstrap({ issues: [issue], labels: [label, { ...label, id: 'other', name: 'Other', scope: 'another-team' }] })
    const row = issueToExplorerRow(issue, 'flow')
    const change = vi.fn()
    render(<I18nProvider><IssueRowActionsProvider value={{ data, onUpdateIssue: vi.fn() }}>
      <MyIssuesRow issue={row} propertyOptions={explorerPropertyOptions(data)} onPropertyChange={change}/>
    </IssueRowActionsProvider></I18nProvider>)
    if (source === 'chip') await user.click(screen.getByText('Bug'))
    else {
      fireEvent.contextMenu(screen.getByRole('link', { name: new RegExp(issue.identifier) }))
      const trigger = await screen.findByRole('menuitem', { name: /^Labels/ })
      fireEvent.keyDown(trigger, { key: 'ArrowRight' })
    }
    const option = await screen.findByRole('option', { name: /Bug/ })
    expect(screen.queryByRole('option', { name: /Other/ })).toBeNull()
    await user.click(option)
    expect(change).toHaveBeenCalledExactlyOnceWith(row, 'removeLabel', label.id)
  })

  it('follows the directory count by ID while the issue stays the same', async () => {
    const user = userEvent.setup()
    const label = { id: 'bug', name: 'Bug', color: '#eb5757' }
    const issue = makeIssue({ labels: [{ ...label, issueCount: 0 }] })
    const groups = [{ id: 'all', label: 'All', issues: [issueToExplorerRow(issue, 'flow')] }]
    const list = (count?: number) => {
      const data = makeBootstrap({ issues: [issue], labels: [
        { ...label, id: 'other', issueCount: 9 },
        ...(count === undefined ? [] : [{ ...label, name: 'Defect', issueCount: count, description: 'Current description' }]),
      ] })
      return <I18nProvider><MyIssuesList groups={groups} propertyOptions={explorerPropertyOptions(data)}/></I18nProvider>
    }
    const view = render(list(4))
    await user.hover(screen.getByText('Bug'))
    const preview = await screen.findByRole('tooltip')
    expect(preview).toHaveTextContent('4 labeled issues')
    expect(preview).toHaveTextContent('Current description')
    view.rerender(list(1))
    expect(preview).toHaveTextContent('1 labeled issue')
    view.rerender(list())
    expect(preview).not.toHaveTextContent('labeled issue')
  })
})

function CycleMenus({ children }: { children: ReactNode }) {
  return <RowMenuContext value={useReloadMenus('cycle', false)}>{children}</RowMenuContext>
}

describe.each(['cycle', 'local'])('live %s list moves', mode => {
  const wrapper = mode === 'cycle' ? CycleMenus : undefined
  it.each([false, true])('keeps a selected row’s Priority search when its group changes (virtual=%s)', async virtual => {
    const data = makeBootstrap()
    const row = issueToExplorerRow(makeIssue({ state: started }), 'flow')
    const change = vi.fn()
    const others = virtual ? Array.from({ length: 80 }, (_, i) => ({ ...row, id: 'other-' + i })) : []
    const list = (moved: boolean) => <I18nProvider><VirtuosoMockContext.Provider value={{ viewportHeight: 440, itemHeight: 44 }}>
      <MyIssuesList selectedIds={new Set([row.id])} onPropertyChange={change}
        displayProperties={new Set(['priority', 'status'])} propertyOptions={explorerPropertyOptions(data)}
        groups={[{ id: started.id, label: started.name, issues: moved ? [] : [row] },
          { id: backlog.id, label: backlog.name, issues: moved ? [{ ...row, state: backlog }] : [] },
          { id: 'other', label: 'Other', issues: others }]}/>
    </VirtuosoMockContext.Provider></I18nProvider>
    const view = render(list(false), { wrapper })
    await userEvent.click(view.container.querySelector('[data-property="priority"]')!)
    const search = await screen.findByRole('textbox')
    await userEvent.type(search, 'Hi')
    expect(search).toHaveValue('Hi')
    expect(search).toHaveFocus()
    view.rerender(list(true))
    expect(view.container.querySelector('[data-issue-row-id]')).toHaveAttribute('data-selected', 'true')
    expect(view.container.querySelector('[data-property="status"]')).toHaveAttribute('aria-label', expect.stringContaining('Backlog'))
    const movedSearch = await screen.findByRole('textbox')
    await waitFor(() => expect(movedSearch).toHaveFocus())
    expect(movedSearch).toHaveValue('Hi')
    expect(document.getElementById(movedSearch.getAttribute('aria-activedescendant')!)).toHaveTextContent('High')
    expect(screen.getByRole('option', { name: /High/ })).toBeVisible()
    if (virtual) {
      await userEvent.keyboard('{Enter}')
      expect(change).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ id: row.id, state: backlog }), 'priority', '2')
    } else {
      await userEvent.keyboard('{Escape}')
      await waitFor(() => expect(view.container.querySelector('[data-property="priority"]')).toHaveFocus())
      view.rerender(list(false))
      expect(screen.queryByRole('textbox')).toBeNull()
    }
  })

  it('keeps the labels menu when the row moves to No label without its last chip', async () => {
    const row = issueToExplorerRow(makeIssue({ labels: [label] }), 'flow')
    const options = explorerPropertyOptions(makeBootstrap({ labels: [label] }))
    const list = (removed: boolean) => <I18nProvider><MyIssuesList propertyOptions={options}
      displayProperties={new Set(['labels'])} groups={removed
        ? [{ id: 'none', label: 'No label', issues: [{ ...row, labels: [] }] }]
        : [{ id: label.id, label: label.name, issues: [row] }]}/></I18nProvider>
    const view = render(list(false), { wrapper })
    await userEvent.click(screen.getByRole('combobox', { name: /Change labels/ }))
    await userEvent.type(await screen.findByRole('textbox'), label.name)
    view.rerender(list(true))
    expect(screen.getByRole('textbox')).toHaveValue(label.name)
    expect(screen.getByRole('combobox', { name: 'Change labels' })).toHaveAttribute('aria-expanded', 'true')
    await userEvent.keyboard('{Escape}')
    await waitFor(() => expect(screen.queryByRole('combobox')).toBeNull())
  })

  it('does not transfer a search to multiple appearances or a later return', async () => {
    const row = issueToExplorerRow(makeIssue(), 'flow')
    const list = (...ids: string[]) => <I18nProvider><MyIssuesList propertyOptions={explorerPropertyOptions(makeBootstrap())}
      displayProperties={new Set(['priority'])} groups={ids.map(id => ({ id, label: id, issues: [row] }))}/></I18nProvider>
    const view = render(list('first'), { wrapper })
    await userEvent.click(screen.getByRole('combobox'))
    await userEvent.type(await screen.findByRole('textbox'), 'Hi')
    view.rerender(list('second', 'third'))
    expect(screen.getAllByRole('combobox')).toHaveLength(2)
    expect(screen.queryByRole('textbox')).toBeNull()
    view.rerender(list('first'))
    expect(screen.queryByRole('textbox')).toBeNull()
  })
})

describe('MyIssuesList virtualization', () => {
  it('keeps repeated issues in separate groups independently keyed', async () => {
    const row: MyIssuesGroupData['issues'][number] = { id: 'shared', identifier: 'FLOW-1', title: 'Shared issue', href: '#shared', priority: 0, state: { id: 'started', name: 'In progress', type: 'started', color: '#f2c94c' }, createdAt: '', updatedAt: '' }
    const errors = vi.spyOn(console, 'error').mockImplementation(() => {})
    try {
      const { container } = render(<I18nProvider><VirtuosoMockContext.Provider value={{ viewportHeight: 440, itemHeight: 44 }}><MyIssuesList groups={Array.from({ length: 50 }, (_, index) => ({ id: `group-${index}`, label: `Group ${index}`, issues: [row] }))} displayProperties={new Set(['id'])}/></VirtuosoMockContext.Provider></I18nProvider>)
      await waitFor(() => expect(container.querySelectorAll('a').length).toBeGreaterThan(1))
      expect(errors.mock.calls.flat().join(' ')).not.toContain('same key')
      expect(errors.mock.calls.flat().join(' ')).not.toContain('paddingBottom')
    } finally { errors.mockRestore() }
  })
  it('nests sub-issues under their parent when nested sub-issues are on', async () => {
    const state = { id: 'started', name: 'In progress', type: 'started' as const, color: '#f2c94c' }
    const row = (id: string, parentId?: string): MyIssuesGroupData['issues'][number] => ({ id, identifier: `FLOW-${id}`, title: id, href: `#${id}`, priority: 0, state, parentId, createdAt: '2026-09-07T00:00:00.000Z', updatedAt: '2026-09-07T00:00:00.000Z' })
    const groups: MyIssuesGroupData[] = [{ id: 'started', label: 'In progress', issues: [row('parent'), row('child-1', 'parent'), row('child-2', 'parent'), row('other')] }]
    groups[0].issues[0].subIssueProgress = { completed: 0, total: 2 }
    groups[0].issues[0].subIssues = groups[0].issues.slice(1, 3)
    const view = (nestedSubIssues: boolean) => <I18nProvider><VirtuosoMockContext.Provider value={{ viewportHeight: 440, itemHeight: 44 }}><MyIssuesList groups={groups} nestedSubIssues={nestedSubIssues}/></VirtuosoMockContext.Provider></I18nProvider>
    const { container, rerender } = render(view(true))
    await waitFor(() => expect(container.querySelectorAll('a[data-issue-row-id]').length).toBe(4))
    const nested = () => [...container.querySelectorAll('a[data-issue-row-id]')].map(link => `${link.getAttribute('data-issue-row-id')}:${link.getAttribute('data-nested')}`)
    expect(nested()).toEqual(['parent:false', 'child-1:true', 'child-2:true', 'other:false'])
    expect(container.querySelector('button[aria-label="0 of 2 sub-issues completed"]')).not.toBeNull()
    rerender(view(false))
    await waitFor(() => expect(nested()).toEqual(['parent:false', 'child-1:false', 'child-2:false', 'other:false']))
  })

  it('marks context-only parent rows instead of every row with a sub-issue counter', async () => {
    const state = { id: 'started', name: 'In progress', type: 'started' as const, color: '#f2c94c' }
    const row = (id: string, viewMatch: boolean): MyIssuesGroupData['issues'][number] => ({
      id, identifier: `FLOW-${id}`, title: id, href: `#${id}`, priority: 0, state, viewMatch,
      subIssueProgress: { completed: 0, total: 1 }, subIssues: [{ id: 'child', identifier: 'FLOW-child', title: 'child', priority: 0, state, createdAt: '', updatedAt: '' }],
      createdAt: '2026-09-07T00:00:00.000Z', updatedAt: '2026-09-07T00:00:00.000Z',
    })
    const groups: MyIssuesGroupData[] = [{ id: 'started', label: 'In progress', issues: [row('context', false), row('matching', true)] }]
    const { container } = render(<I18nProvider><VirtuosoMockContext.Provider value={{ viewportHeight: 440, itemHeight: 44 }}><MyIssuesList groups={groups}/></VirtuosoMockContext.Provider></I18nProvider>)
    await waitFor(() => expect(container.querySelectorAll('a[data-issue-row-id]').length).toBe(2))
    const rows = [...container.querySelectorAll<HTMLElement>('a[data-issue-row-id]')]
    expect(rows.map(link => link.getAttribute('data-context'))).toEqual(['true', null])
    const css = readFileSync(path.join(import.meta.dirname, 'my-issues-list.module.css'), 'utf8')
    expect(css).toMatch(/\.row\[data-context="true"\] \.title\{opacity:\.6\}/)
    expect(css).not.toMatch(/\.row:has\(\.subIssueProgress\)/)
  })

  it('keeps the selection checkbox in one column at every depth and indents only the row content', async () => {
    const state = { id: 'started', name: 'In progress', type: 'started' as const, color: '#f2c94c' }
    const row = (id: string, parentId?: string): MyIssuesGroupData['issues'][number] => ({ id, identifier: `FLOW-${id}`, title: id, href: `#${id}`, priority: 0, state, parentId, createdAt: '2026-09-07T00:00:00.000Z', updatedAt: '2026-09-07T00:00:00.000Z' })
    const groups: MyIssuesGroupData[] = [{ id: 'started', label: 'In progress', issues: [row('parent'), row('child', 'parent'), row('grandchild', 'child')] }]
    const { container } = render(<I18nProvider><VirtuosoMockContext.Provider value={{ viewportHeight: 440, itemHeight: 44 }}><MyIssuesList groups={groups} nestedSubIssues/></VirtuosoMockContext.Provider></I18nProvider>)
    await waitFor(() => expect(container.querySelectorAll('a[data-issue-row-id]').length).toBe(3))
    const rows = [...container.querySelectorAll<HTMLElement>('a[data-issue-row-id]')]
    expect(rows.map(link => link.style.getPropertyValue('--nested-depth'))).toEqual(['0', '1', '2'])
    // The checkbox cell is the same element with the same placement at every depth: no per-row offset, no row padding.
    const cells = rows.map(link => link.querySelector('[role="checkbox"]')!.parentElement!)
    expect(new Set(cells.map(cell => cell.className)).size).toBe(1)
    for (const [index, link] of rows.entries()) {
      expect(cells[index].getAttribute('style')).toBeNull()
      expect(link.style.paddingLeft).toBe('')
      // The depth only widens the lead track that holds the checkbox, which pushes the priority and identifier right.
      const columns = link.style.getPropertyValue('--row-columns').split(' ')
      expect(columns.slice(0, 2)).toEqual(['8px', 'var(--row-lead-column)'])
    }
    // The guide is anchored per level inside the row, away from the checkbox column.
    expect(rows[0].querySelector('[aria-hidden="true"][class*="nestingGuide"]')).toBeNull()
    // An ancestor that is its parent's last child has no line left to continue, so only the current level draws.
    expect(rows[1].querySelectorAll('[class*="nestingSegment"]').length).toBe(1)
    expect(rows[2].querySelectorAll('[class*="nestingSegment"]').length).toBe(1)
    expect((rows[2].querySelector('[class*="nestingSegment"]') as HTMLElement).style.getPropertyValue('--nest-level')).toBe('1')
    const css = readFileSync(path.join(import.meta.dirname, 'my-issues-list.module.css'), 'utf8')
    expect(css).toMatch(/--row-lead-column:calc\(18px \+ var\(--nested-depth,0\) \* 24px\)/)
    expect(css).not.toMatch(/\.row\[data-nested=true\]\s*\{[^}]*padding/)
    expect(css).toMatch(/\.checkboxCell\{width:15px;height:22px;margin-left:3px;/)
    expect(css).toMatch(/\.nestingSegment\{[^}]*left:calc\(var\(--nest-level\) \* 24px \+ 49\.5px\)/)
    // The priority icon is 16x16 at the start of its 16px column (row x+42, +24 per level): its 22px trigger starts 3px left of it.
    for (const link of rows) expect(link.querySelector('svg.priority')?.getAttribute('width')).toBe('16')
    expect(rows[0].querySelector('svg.priority')!.closest('button')!.className).toMatch(/priorityTrigger/)
    expect(css).toMatch(/\.priorityTrigger\{justify-self:start;margin-left:-3px\}/)
  })

  it('keeps large lists bounded to the visible viewport', async () => {
    const groups: MyIssuesGroupData[] = [{
      id: 'started',
      label: 'In progress',
      stateType: 'started',
      issues: Array.from({ length: 120 }, (_, index) => ({
        id: `issue-${index}`,
        identifier: `FLOW-${index + 1}`,
        title: `Issue ${index + 1}`,
        href: `#issue-${index}`,
        priority: 0,
        state: { id: 'started', name: 'In progress', type: 'started', color: '#f2c94c' },
        createdAt: '2026-09-07T00:00:00.000Z',
        updatedAt: '2026-09-07T00:00:00.000Z',
      })),
    }]

    const { container } = render(
      <I18nProvider>
        <VirtuosoMockContext.Provider value={{ viewportHeight: 440, itemHeight: 44 }}>
          <MyIssuesList groups={groups}/>
        </VirtuosoMockContext.Provider>
      </I18nProvider>,
    )

    await waitFor(() => expect(container.querySelectorAll('a').length).toBeGreaterThan(0))
    expect(container.querySelectorAll('a').length).toBeLessThan(120)
    expect(container.querySelector('[data-virtuoso-scroller="true"]')).not.toBeNull()
  })

  it('renders milestone, customers, and customer revenue when those display properties are on', () => {
    const groups: MyIssuesGroupData[] = [{
      id: 'started',
      label: 'In progress',
      issues: [{
        id: 'issue-1',
        identifier: 'FLOW-1',
        title: 'Seed issue',
        href: '#issue-1',
        priority: 0,
        state: { id: 'started', name: 'In progress', type: 'started', color: '#f2c94c' },
        createdAt: '2026-09-07T00:00:00.000Z',
        updatedAt: '2026-09-07T00:00:00.000Z',
        projectMilestoneNames: ['车商城316迭代'],
        milestoneName: '车商城316迭代',
        customerNames: ['Acme'],
        customerRevenues: [12000],
        customers: [{ id: 'c1', name: 'Acme', annualRevenue: 12000 }],
        customerCount: 1,
        importantCustomerIds: ['c1'],
        customerRevenueSettings: { customerRevenueFormat: 'monthly', customerRevenueCurrency: 'EUR' },
      }],
    }]
    const { getByText, getByLabelText } = render(
      <I18nProvider>
        <MyIssuesList groups={groups} displayProperties={new Set(['id', 'milestone', 'customers', 'customerRevenue'])} />
      </I18nProvider>,
    )
    expect(getByLabelText('Milestone 车商城316迭代')).toBeVisible()
    // The reference app's Customers chip: ▲ important count, the logo pile and the single customer's name.
    expect(getByText('Acme')).toBeVisible()
    expect(getByLabelText('1 customer').textContent).toContain('1')
    // Customer revenue follows the workspace format (monthly → /12) and currency.
    expect(getByLabelText(/Customer revenue/).getAttribute('aria-label')).toMatch(/€1(\.0)?K\/mo/)
  })
})

describe('MyIssuesList activity labels in Chinese', () => {
  beforeAll(async () => { await loadChineseDictionary() })
  beforeEach(() => localStorage.setItem('flow:locale', 'zh-CN'))

  it('translates generated Activity date group labels while leaving user data alone', async () => {
    const state = { id: 'todo', name: 'Todo', type: 'unstarted' as const, color: '#999' }
    const row = (id: string, myActivityAt: string): MyIssuesGroupData['issues'][number] => ({ id, identifier: `FLOW-${id}`, title: `Issue ${id}`, priority: 0, state, createdAt: '2026-09-01T00:00:00Z', updatedAt: '2026-09-01T00:00:00Z', myActivityAt })
    const groups = buildIssueGroups([
      row('1', '2026-09-24T09:00:00'),
      row('2', '2026-09-23T09:00:00'),
      row('3', '2026-09-22T09:00:00'),
      row('4', '2026-08-01T09:00:00'),
    ], createIssueDisplayOptions({ grouping: 'activityDate', completedWindow: 'all' }), { now: Date.parse('2026-09-24T12:00:00') })
    const { container } = render(<I18nProvider><MyIssuesList groups={groups} displayProperties={new Set(['id'])}/></I18nProvider>)
    await waitFor(() => expect(container.querySelectorAll('[class*="groupName"]').length).toBe(4))
    const labels = [...container.querySelectorAll<HTMLElement>('[class*="groupName"]')]
    expect(labels.map(label => label.textContent)).toEqual(['今天', '昨天', '2 天前', '更早'])
    expect(labels.every(label => !label.hasAttribute('data-i18n-ignore'))).toBe(true)
  })
})

it('keeps project search while the issue count crosses the window boundary', async () => {
  const user = userEvent.setup()
  const project = { id: 'p', name: 'Project one', color: '#444444' }
  const issues = Array.from({ length: 81 }, (_, i) => issueToExplorerRow(makeIssue({ id: String(i), project }), 'flow'))
  const list = (count: number) => <I18nProvider><VirtuosoMockContext.Provider value={{ viewportHeight: 440, itemHeight: 44 }}>
    <MyIssuesList hideGroupHeaders groups={[{ id: 'all', label: 'All', issues: issues.slice(0, count) }]} displayProperties={new Set(['project'])}
      propertyOptions={explorerPropertyOptions(makeBootstrap())} onPropertyChange={vi.fn()}/>
  </VirtuosoMockContext.Provider></I18nProvider>
  const { rerender } = render(list(80))
  await user.click(document.querySelector<HTMLElement>('[data-property=project]')!)
  const input = await screen.findByRole('textbox', { name: 'Set project...' })
  await user.type(input, 'Quartz')
  rerender(list(81))
  expect(input).toHaveFocus()
  expect(input).toHaveValue('Quartz')
})

it.each([30, 200, 201, 3000])('shows the same nested guide with hidden headers at %i issues', async count => {
  const base = issueToExplorerRow(makeIssue(), 'flow')
  const issues = Array.from({ length: count }, (_, i) => ({ ...base, id: String(i), parentId: i === 1 ? '0' : undefined }))
  const { container } = render(<I18nProvider><VirtuosoMockContext.Provider value={{ viewportHeight: 440, itemHeight: 44 }}>
    <MyIssuesList hideGroupHeaders nestedSubIssues groups={[{ id: 'all', label: 'All', issues }]} displayProperties={new Set(['id'])}/>
  </VirtuosoMockContext.Provider></I18nProvider>)
  await waitFor(() => expect(container.querySelector('[data-issue-row-id="1"]')).toBeInTheDocument())
  expect(container.querySelector('[data-issue-row-id="1"]')).toHaveAttribute('data-nested', 'true')
  expect(container.querySelector('[data-issue-row-id="2"]')).toHaveAttribute('data-nested', 'false')
})

it.each(['kept', 'removed', 'disabled', 'renamed'])('transfers the highlighted label across two moves when %s', async state => {
  localStorage.setItem('flow:locale', 'en-US')
  const alpha = { ...label, id: 'a', name: 'Alpha', groupId: undefined }
  const alpine = { ...alpha, id: 'b', name: 'Alpine' }
  const row = issueToExplorerRow(makeIssue({ labels: [alpha] }), 'flow')
  const change = vi.fn()
  const list = (id: string) => {
    const options = explorerPropertyOptions(makeBootstrap({ labels: [alpha, alpine] }))
    const labels = options.labels.filter(item => id !== 'third' || state !== 'removed' || item.id !== 'b').map(item =>
      id === 'third' && item.id === 'b' ? { ...item, disabled: state === 'disabled', label: state === 'renamed' ? 'Blue' : item.label } : item)
    return <I18nProvider><MyIssuesList groups={[{ id, label: id, issues: [row] }]} onPropertyChange={change}
      displayProperties={new Set(['labels'])} propertyOptions={{ ...options, labels }}/></I18nProvider>
  }
  const view = render(list('first'))
  await userEvent.click(screen.getByRole('combobox', { name: /Change labels/ }))
  await userEvent.type(await screen.findByRole('textbox'), 'Al{End}')
  const current = () => document.getElementById(screen.getByRole('textbox').getAttribute('aria-activedescendant') ?? '')
  expect(current()).toHaveTextContent('Alpine')
  view.rerender(list('second'))
  await waitFor(() => expect(screen.getByRole('textbox')).toHaveFocus())
  expect.soft(current()).toHaveTextContent('Alpine')
  view.rerender(list('third'))
  await waitFor(() => expect(screen.getByRole('textbox')).toHaveFocus())
  if (state === 'kept') {
    await userEvent.keyboard('{Enter}')
    expect(change).toHaveBeenCalledExactlyOnceWith(row, 'labels', 'b')
  } else {
    expect(screen.getByRole('textbox')).not.toHaveAttribute('aria-activedescendant')
    await userEvent.keyboard('{Enter}')
    expect(change).not.toHaveBeenCalled()
    await userEvent.keyboard('{Home}{Enter}')
    expect(change).toHaveBeenCalledExactlyOnceWith(row, 'removeLabel', 'a')
  }
})

it('closes the status picker before its own choice moves the row', async () => {
  localStorage.setItem('flow:locale', 'en-US')
  const change = vi.fn()
  const options = explorerPropertyOptions(makeBootstrap())
  function List() {
    const [moved, setMoved] = useState(false)
    const state = moved ? backlog : started
    const row = issueToExplorerRow(makeIssue({ state }), 'flow')
    return <MyIssuesList propertyOptions={options} groups={[{ id: state.id, label: state.name, issues: [row] }]}
      displayProperties={new Set(['status'])} onPropertyChange={(_, property, id) => { change(property, id); setMoved(true) }}/>
  }
  render(<I18nProvider><List/></I18nProvider>)
  await userEvent.click(screen.getByRole('combobox', { name: /Change status/ }))
  await userEvent.type(await screen.findByRole('textbox'), 'Backlog{Enter}')
  const trigger = await screen.findByRole('combobox', { name: /Current status is Backlog/ })
  expect.soft(trigger).toHaveAttribute('aria-expanded', 'false')
  await userEvent.keyboard('{Enter}')
  expect(change).toHaveBeenCalledExactlyOnceWith('status', backlog.id)
})

testLocalizedStyle('cycle sub-issue progress', t => {
  render(<I18nProvider><div className="flow-cycle-issues"><span data-row-title>Issue</span>
    <SubIssueProgress progress={{ completed: 1, total: 3 }} subIssues={[]}/>
  </div></I18nProvider>)
  loadStyleRules('components/cycles/cycles', '.flow-cycle-issues [')
  const progress = screen.getByLabelText(t('1 of 3 sub-issues completed'))
  expect(getComputedStyle(progress).height).toBe('24px')
  expect(getComputedStyle(progress).marginLeft).toBe('4px')
  expect(getComputedStyle(progress.querySelector('span')!).fontSize).toBe('12px')
})
