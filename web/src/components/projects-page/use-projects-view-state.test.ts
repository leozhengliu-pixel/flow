import { act, renderHook } from '@testing-library/react'
import { describe, expect, it } from 'vitest'

import type { ProjectStatus } from '@/types/flow'
import type { ProjectPageItem } from './projects-data-view'
import { DEFAULT_PROJECTS_DISPLAY, type ProjectsDisplaySettings } from './projects-display-model'
import { groupProjectsForView, projectStatusesForLayout, useProjectsViewState, type ProjectsViewState } from './use-projects-view-state'

const statuses: ProjectStatus[] = [
  { id: 'status-backlog', name: '待规划', color: '#8a8d93', type: 'backlog', position: 0 },
  { id: 'status-planned', name: '规划中', color: '#d6b326', type: 'planned', position: 1 },
  { id: 'status-building', name: '建设中', color: '#f2c94c', type: 'started', position: 2 },
  { id: 'status-running', name: '运行中', color: '#4aa3f7', type: 'started', position: 3 },
  { id: 'status-completed', name: '已完成', color: '#5e6ad2', type: 'completed', position: 4 },
  { id: 'status-canceled', name: '已取消', color: '#95a2b3', type: 'canceled', position: 5 },
]

function project(status: ProjectStatus, overrides: Partial<ProjectPageItem> = {}): ProjectPageItem {
  return {
    id: `project-${status.id}`,
    name: `${status.name}项目`,
    health: 'on-track',
    priority: 'none',
    issueCount: 0,
    progress: 0,
    status: status.name,
    statusId: status.id,
    statusType: status.type,
    statusColor: status.color,
    updatedAt: new Date().toISOString(),
    ...overrides,
  }
}

function state(overrides: Partial<ProjectsViewState['display']> = {}): ProjectsViewState {
  return {
    display: { ...DEFAULT_PROJECTS_DISPLAY, grouping: 'Status', layout: 'board', ordering: 'Status', showEmptyGroups: true, ...overrides },
    selectedIds: [],
    sort: { column: 'status', direction: 'asc' },
  }
}

describe('workspace project status dictionaries', () => {
  it('orders custom statuses by lifecycle type and position for each layout', () => {
    expect(projectStatusesForLayout(statuses, 'board').map(status => status.name)).toEqual([
      '待规划', '规划中', '建设中', '运行中', '已完成', '已取消',
    ])
    expect(projectStatusesForLayout(statuses, 'list').map(status => status.name)).toEqual([
      '运行中', '建设中', '规划中', '待规划', '已完成', '已取消',
    ])
  })

  it('builds empty groups from the workspace dictionary without English defaults', () => {
    const groups = groupProjectsForView([project(statuses[2])], state(), projectStatusesForLayout(statuses, 'board'))
    expect(groups.map(group => group.name)).toEqual(['待规划', '规划中', '建设中', '运行中', '已完成', '已取消'])
    expect(groups.find(group => group.name === '建设中')?.color).toBe('#f2c94c')
    expect(groups.flatMap(group => group.projects)).toHaveLength(1)
    expect(groups.some(group => ['Backlog', 'Planned', 'In Progress', 'Completed', 'Canceled'].includes(group.name))).toBe(false)
  })

  it('uses status type rather than its translated name for closed windows', () => {
    const recent = new Date().toISOString()
    const old = new Date(Date.now() - 40 * 24 * 60 * 60 * 1000).toISOString()
    const projects = [
      project(statuses[2], { id: 'active-old', updatedAt: old }),
      project(statuses[4], { id: 'completed-recent', updatedAt: recent }),
      project(statuses[4], { id: 'completed-old', updatedAt: old }),
      project(statuses[5], { id: 'canceled-old', updatedAt: old }),
    ]

    const none = groupProjectsForView(projects, state({ showClosed: 'None', showEmptyGroups: false }), statuses)
    expect(none.flatMap(group => group.projects).map(item => item.id)).toEqual(['active-old'])

    const pastWeek = groupProjectsForView(projects, state({ showClosed: 'Past week', showEmptyGroups: false }), statuses)
    expect(pastWeek.flatMap(group => group.projects).map(item => item.id).sort()).toEqual(['active-old', 'completed-recent'])
  })

  it('keeps renamed statuses matched by stable ID', () => {
    const renamed = statuses.map(status => status.id === 'status-completed' ? { ...status, name: '交付完毕' } : status)
    const staleProject = project(statuses[4], { status: '旧完成名称', statusId: 'status-completed', statusType: undefined })
    const groups = groupProjectsForView([staleProject], state({ showClosed: 'None', showEmptyGroups: false }), renamed)
    expect(groups).toEqual([])
  })

  it('reflects additions and removals in empty groups immediately', () => {
    const added = { id: 'status-review', name: '待评审', color: '#24b4c7', type: 'started', position: 3.5 }
    const withAdded = projectStatusesForLayout([...statuses, added], 'board')
    expect(groupProjectsForView([], state(), withAdded).map(group => group.name)).toContain('待评审')

    const withoutPlanned = withAdded.filter(status => status.id !== 'status-planned')
    expect(groupProjectsForView([], state(), withoutPlanned).map(group => group.name)).not.toContain('规划中')
  })
})

describe('only show lead team projects', () => {
  const projects = [
    project(statuses[2], { id: 'led', leadTeamId: 'team-a' }),
    project(statuses[2], { id: 'contributing', leadTeamId: 'team-b', teamIds: ['team-b', 'team-a'] }),
  ]
  const ids = (groups: ReturnType<typeof useProjectsViewState>['groups']) => groups.flatMap(group => group.projects).map(item => item.id).sort()

  it('filters the team page to its lead-team projects and persists the setting', () => {
    const storageKey = `lead-team-${Math.random()}`
    const { result } = renderHook(() => useProjectsViewState(projects, { projectStatuses: statuses, storageKey, leadTeamId: 'team-a' }))
    expect(ids(result.current.groups)).toEqual(['contributing', 'led'])

    act(() => result.current.setDisplay({ ...result.current.state.display, onlyLeadTeamProjects: true }))
    expect(ids(result.current.groups)).toEqual(['led'])
    expect(result.current.groups.reduce((total, group) => total + group.projects.length, 0)).toBe(1)

    const reopened = renderHook(() => useProjectsViewState(projects, { projectStatuses: statuses, storageKey, leadTeamId: 'team-a' }))
    expect(reopened.result.current.state.display.onlyLeadTeamProjects).toBe(true)
    expect(ids(reopened.result.current.groups)).toEqual(['led'])
  })

  it('ignores the setting outside a team page and resets to the view default', () => {
    const { result } = renderHook(() => useProjectsViewState(projects, { projectStatuses: statuses, storageKey: `workspace-${Math.random()}` }))
    act(() => result.current.setDisplay({ ...result.current.state.display, onlyLeadTeamProjects: true }))
    expect(ids(result.current.groups)).toEqual(['contributing', 'led'])

    act(() => result.current.setDisplayDefault())
    expect(result.current.displayDefault.onlyLeadTeamProjects).toBe(true)
    act(() => result.current.setDisplay({ ...result.current.state.display, onlyLeadTeamProjects: false }))
    act(() => result.current.resetDisplay())
    expect(result.current.state.display.onlyLeadTeamProjects).toBe(true)
  })

  it('reflects descending project defaults on confirmation and reset', () => {
    const storageKey = 'descending-project-default'
    const { result, rerender } = renderHook((workspaceDefault: ProjectsDisplaySettings) =>
      useProjectsViewState(projects, { storageKey, workspaceDefault }), { initialProps: DEFAULT_PROJECTS_DISPLAY })
    rerender({ ...DEFAULT_PROJECTS_DISPLAY, ordering: 'Priority', orderingDirection: 'desc' })
    const expected = { column: 'priority', direction: 'desc' }
    expect.soft(result.current.dataViewProps.sort).toEqual(expected)
    act(() => result.current.setDisplay({ ...DEFAULT_PROJECTS_DISPLAY, ordering: 'Name' }))
    act(() => result.current.resetDisplay())
    expect(result.current.dataViewProps.sort).toEqual(expected)
  })

  it('follows the shared display default the server confirms until the viewer changes the display', () => {
    const storageKey = `follow-default-${Math.random()}`
    const cached: ProjectsDisplaySettings = { ...DEFAULT_PROJECTS_DISPLAY, layout: 'list' }
    const confirmed: ProjectsDisplaySettings = { ...DEFAULT_PROJECTS_DISPLAY, layout: 'board' }
    const { result, rerender } = renderHook(({ workspaceDefault }) => useProjectsViewState(projects, { projectStatuses: statuses, storageKey, workspaceDefault }), { initialProps: { workspaceDefault: cached } })
    expect(result.current.state.display.layout).toBe('list')
    rerender({ workspaceDefault: confirmed })
    expect(result.current.state.display.layout).toBe('board')
    // The followed default is not stored as the viewer's own choice.
    const reopened = renderHook(() => useProjectsViewState(projects, { projectStatuses: statuses, storageKey, workspaceDefault: cached }))
    expect(reopened.result.current.state.display.layout).toBe('list')

    act(() => result.current.setDisplay({ ...result.current.state.display, layout: 'timeline' }))
    rerender({ workspaceDefault: cached })
    expect(result.current.state.display.layout).toBe('timeline')
  })
})

describe('project label groupings', () => {
  const stage = { id: 'stage', name: 'Stage', color: '#999', resourceType: 'project' as const, createdAt: '' }
  const size = { id: 'size', name: 'Size', color: '#999', resourceType: 'project' as const, createdAt: '' }
  const labels = new Map([
    ['alpha', { id: 'alpha', name: 'Alpha', color: '#f00', groupId: 'stage' }],
    ['beta', { id: 'beta', name: 'Beta', color: '#0f0', groupId: 'stage' }],
    ['small', { id: 'small', name: 'Small', color: '#00f', groupId: 'size' }],
    ['plain', { id: 'plain', name: 'Plain', color: '#999' }],
  ])
  const context = { labels, labelGroups: [stage, size], teams: new Map(), initiatives: new Map() }
  const projects = [
    project(statuses[0], { id: 'one', labelIds: ['alpha', 'plain'] }),
    project(statuses[0], { id: 'two', labelIds: ['beta', 'small'] }),
    project(statuses[0], { id: 'three' }),
  ]
  const groups = (display: Partial<ProjectsViewState['display']>) => groupProjectsForView(projects, state({ ordering: 'Manual', showEmptyGroups: false, ...display }), statuses, undefined, context)

  it('heads grouped labels "Group › Label", lists plain labels first and "No label" last in a list, first on a board', () => {
    const list = groups({ grouping: 'Label', layout: 'list' })
    expect(list.map(group => [group.labelPrefix ?? '', group.name, group.projects.map(item => item.id)])).toEqual([
      ['', 'Plain', ['one']], ['Size', 'Small', ['two']], ['Stage', 'Alpha', ['one']], ['Stage', 'Beta', ['two']], ['', 'No label', ['three']],
    ])
    expect(groups({ grouping: 'Label', layout: 'board' })[0].name).toBe('No label')
  })

  it('keeps a real No label subgroup under another label', () => {
    const renamed = new Map(labels)
    renamed.set('small', { ...labels.get('small')!, name: 'No label' })
    const display = state({ grouping: 'Label group', subGrouping: 'Label group', layout: 'list', labelGroupId: 'stage', subLabelGroupId: 'size', showEmptyGroups: false })
    const result = groupProjectsForView(projects, display, statuses, undefined, { ...context, labels: renamed })
    expect(result.find(group => group.name === 'Beta')?.subgroups?.[0].name).toBe('No label')
  })

  it('groups by the chosen label group, keeping the group name before each label', () => {
    const byGroup = groups({ grouping: 'Label group', layout: 'list', labelGroupId: 'stage' })
    expect(byGroup.map(group => [group.labelPrefix, group.name, group.projects.map(item => item.id)])).toEqual([
      ['Stage', 'Alpha', ['one']], ['Stage', 'Beta', ['two']], [undefined, 'No label', ['three']],
    ])
    // No stored group: the first one alphabetically (Size); the sub-grouping defaults to the other group.
    const nested = groups({ grouping: 'Label group', subGrouping: 'Label group', layout: 'list' })
    expect(nested.map(group => [group.name, group.subgroups?.map(sub => sub.name)])).toEqual([['Small', ['Beta']], ['No label', ['Alpha', 'No label']]])
    // Under a real label the sub-level's empty bucket is "No other label"; under "No label" it stays "No label".
    const stageFirst = groups({ grouping: 'Label group', subGrouping: 'Label group', layout: 'list', labelGroupId: 'stage', subLabelGroupId: 'size' })
    expect(stageFirst.map(group => [group.name, group.subgroups?.map(sub => sub.name)])).toEqual([['Alpha', ['No other label']], ['Beta', ['Small']], ['No label', ['No label']]])
  })
})
