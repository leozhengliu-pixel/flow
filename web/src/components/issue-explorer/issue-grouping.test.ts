import { describe, expect, it } from 'vitest'
import { createIssueDisplayOptions } from '@/components/my-issues/my-issues-display-defaults'
import type { MyIssuesRowData } from '@/components/my-issues/my-issues-list'
import { buildIssueGroups, chooseLabelGroup, defaultSubLabelGroupId, focusDescriptor, groupMoveUpdate, issueComparator, labelGroupOptions, pagedDisplayQuery, withinCompletedWindow } from './issue-grouping'

const NOW = Date.parse('2026-09-24T12:00:00Z')
const open = { id: 'todo', name: 'Todo', type: 'unstarted' as const, color: '#999' }
const done = { id: 'done', name: 'Done', type: 'completed' as const, color: '#5e6ad2' }

function row(id: string, patch: Partial<MyIssuesRowData> = {}): MyIssuesRowData {
  return { id, identifier: `TST-${id}`, title: `Issue ${id}`, priority: 0, state: open, createdAt: '2026-09-01T00:00:00Z', updatedAt: '2026-09-01T00:00:00Z', sortOrder: Number(id), ...patch }
}

describe('issue grouping engine', () => {
  it('orders priority groups Urgent → Low, then No priority', () => {
    const rows = [row('1', { priority: 0 }), row('2', { priority: 4 }), row('3', { priority: 2 }), row('4', { priority: 1 }), row('5', { priority: 3 })]
    const groups = buildIssueGroups(rows, createIssueDisplayOptions({ grouping: 'priority', completedWindow: 'all' }))
    expect(groups.map(group => group.label)).toEqual(['Urgent', 'High', 'Medium', 'Low', 'No priority'])
  })

  it('orders status groups started, unstarted, backlog, triage, completed, canceled when no group order is stored, and keeps a stored order exactly', () => {
    const states = [
      { id: 'triage', name: 'Triage', type: 'triage' as const, color: '#999' }, { id: 'backlog', name: 'Backlog', type: 'backlog' as const, color: '#999' }, open,
      { id: 'progress', name: 'In Progress', type: 'started' as const, color: '#f2c94c' }, done, { id: 'canceled', name: 'Canceled', type: 'canceled' as const, color: '#999' },
    ]
    const rows = states.map((state, index) => row(String(index + 1), { state: state as MyIssuesRowData['state'] }))
    const names = (groupOrder: 'asc' | 'desc' | undefined) => buildIssueGroups(rows, { ...createIssueDisplayOptions({ grouping: 'status', completedWindow: 'all' }), groupOrder }).map(group => group.label)
    expect(names(undefined)).toEqual(['In Progress', 'Todo', 'Backlog', 'Triage', 'Done', 'Canceled'])
    expect(names('asc')).toEqual(['Triage', 'Backlog', 'Todo', 'In Progress', 'Done', 'Canceled'])
    expect(names('desc')).toEqual(['Canceled', 'Done', 'In Progress', 'Todo', 'Backlog', 'Triage'])
  })

  it('places an issue in every label group it carries', () => {
    const a = { id: 'a', name: 'Bug', color: '#f00' }, b = { id: 'b', name: 'Frontend', color: '#0f0' }
    const groups = buildIssueGroups([row('1', { labels: [a, b] }), row('2')], createIssueDisplayOptions({ grouping: 'label', completedWindow: 'all' }))
    expect(groups.map(group => [group.label, group.issues.map(issue => issue.id)])).toEqual([['Bug', ['1']], ['Frontend', ['1']], ['No label', ['2']]])
  })

  const labelData = () => {
    const groups = [
      { id: 'type', name: 'Type', color: '#000', resourceType: 'issue' as const, createdAt: '' },
      { id: 'area', name: 'Area', color: '#000', resourceType: 'issue' as const, createdAt: '', multiSelect: true },
      { id: 'squad', name: 'Squad', color: '#000', resourceType: 'issue' as const, createdAt: '', scope: 'team-1' },
    ]
    const bug = { id: 'bug', name: 'Bug', color: '#f00', groupId: 'type' }, feature = { id: 'feature', name: 'Feature', color: '#0f0', groupId: 'type' }, chore = { id: 'chore', name: 'Chore', color: '#00f', groupId: 'type' }
    const web = { id: 'web', name: 'Web', color: '#0ff', groupId: 'area' }, api = { id: 'api', name: 'API', color: '#ff0', groupId: 'area' }
    const blue = { id: 'blue', name: 'Blue', color: '#00f', groupId: 'squad', scope: 'team-1' }
    const ui = { id: 'ui', name: 'UI', color: '#999' }, docs = { id: 'docs', name: 'Docs', color: '#999' }
    const labels = { bug, feature, chore, web, api, blue, ui, docs }
    const data = { states: [], cycles: [], projects: [], users: [], teams: [{ id: 'team-1', name: 'Core' }], releases: [], labels: Object.values(labels), labelGroups: groups } as never
    return { data, labels, groups }
  }

  it('offers the real label groups: workspace groups first, then each team under its name', () => {
    const { data } = labelData()
    expect(labelGroupOptions(data).map(option => [option.heading, option.name])).toEqual([['Workspace', 'Area'], ['Workspace', 'Type'], ['Core', 'Squad']])
  })

  it('heads grouped labels "Group › Label" and orders team labels, plain labels, then grouped labels', () => {
    const { data, labels } = labelData()
    const rows = [row('1', { labels: [labels.bug, labels.ui, labels.web, labels.blue] }), row('2', { labels: [labels.docs, labels.api] }), row('3')]
    const groups = buildIssueGroups(rows, createIssueDisplayOptions({ grouping: 'label', completedWindow: 'all' }), { data })
    expect(groups.map(group => [group.labelPrefix ?? '', group.label])).toEqual([['Squad', 'Blue'], ['', 'Docs'], ['', 'UI'], ['Area', 'API'], ['Area', 'Web'], ['Type', 'Bug'], ['', 'No label']])
    const board = buildIssueGroups(rows, createIssueDisplayOptions({ grouping: 'label', layout: 'board', completedWindow: 'all' }), { data })
    expect(board[0].label).toBe('No label')
  })

  it('groups by one label group, keeps empty member groups, and swaps a single-select label on move', () => {
    const { data, labels } = labelData()
    const rows = [row('1', { labels: [labels.bug, labels.ui] }), row('2', { labels: [labels.feature] }), row('3', { labels: [labels.ui] })]
    const groups = buildIssueGroups(rows, createIssueDisplayOptions({ grouping: 'labelGroup', labelGroupId: 'type', showEmptyGroups: true, completedWindow: 'all' }), { data })
    expect(groups.map(group => [group.label, group.color, group.issues.map(issue => issue.id)])).toEqual([['Bug', '#f00', ['1']], ['Chore', '#00f', []], ['Feature', '#0f0', ['2']], ['No label', undefined, ['3']]])
    expect(groupMoveUpdate(rows[0], 'labelGroup', 'labelgroup-feature', { labelGroupId: 'type', data })).toEqual({ addedLabelIds: ['feature'] })
    expect(groupMoveUpdate(rows[0], 'labelGroup', 'labelgroup-none', { labelGroupId: 'type', data })).toEqual({ removedLabelIds: ['bug'] })
  })

  it('puts an issue in each bucket of a multi-select group and adds the label on move', () => {
    const { data, labels } = labelData()
    const rows = [row('1', { labels: [labels.web, labels.api] }), row('2', { labels: [labels.web] })]
    const groups = buildIssueGroups(rows, createIssueDisplayOptions({ grouping: 'labelGroup', completedWindow: 'all' }), { data })
    // No stored group: the first option (Area) is the default.
    expect(groupMoveUpdate(rows[0], 'labelGroup', 'labelgroup-none', { data })).toEqual({ removedLabelIds: ['web', 'api'] })
    expect(groups.map(group => [group.label, group.issues.map(issue => issue.id)])).toEqual([['API', ['1']], ['Web', ['1', '2']]])
    expect(groupMoveUpdate(rows[0], 'labelGroup', 'labelgroup-api', { labelGroupId: 'area', data })).toBeUndefined()
    expect(groupMoveUpdate(rows[1], 'labelGroup', 'labelgroup-api', { labelGroupId: 'area', data })).toEqual({ addedLabelIds: ['api'] })
  })

  it('sub-groups by a second label group and swaps the two levels when both pick the same group', () => {
    const { data, labels } = labelData()
    const rows = [row('1', { labels: [labels.bug, labels.web] }), row('2', { labels: [labels.feature] })]
    const display = createIssueDisplayOptions({ grouping: 'labelGroup', subGrouping: 'labelGroup', labelGroupId: 'type', completedWindow: 'all' })
    const groups = buildIssueGroups(rows, display, { data })
    expect(groups.map(group => [group.parentLabel, group.label])).toEqual([['Bug', 'Web'], ['Feature', 'No label']])
    const options = labelGroupOptions(data)
    expect(defaultSubLabelGroupId(display, options)).toBe('area')
    expect(chooseLabelGroup({ ...display, subLabelGroupId: 'area' }, 'subGrouping', 'type', options)).toMatchObject({ labelGroupId: 'area', subLabelGroupId: 'type' })
    expect(chooseLabelGroup({ ...display, subLabelGroupId: 'area' }, 'grouping', 'area', options)).toMatchObject({ labelGroupId: 'area', subLabelGroupId: 'type' })
  })

  it('groups by status type in the status order', () => {
    const started = { id: 'progress', name: 'In Progress', type: 'started' as const, color: '#f2c94c' }
    const groups = buildIssueGroups([row('1'), row('2', { state: started }), row('3', { state: done })], createIssueDisplayOptions({ grouping: 'statusType', completedWindow: 'all' }))
    expect(groups.map(group => group.label)).toEqual(['Started', 'Unstarted', 'Completed'])
  })

  it('groups by release date, newest day first, with unreleased last', () => {
    const releases = [{ id: 'r1', name: 'v1', releasedAt: '2026-09-24T08:00:00' }, { id: 'r2', name: 'v2', releasedAt: '2026-09-23T08:00:00' }, { id: 'r3', name: 'v3' }]
    const data = { states: [], cycles: [], projects: [], users: [], teams: [], releases } as never
    const rows = [row('1', { releaseIds: ['r2'] }), row('2', { releaseIds: ['r1'] }), row('3', { releaseIds: ['r3'] }), row('4')]
    const groups = buildIssueGroups(rows, createIssueDisplayOptions({ grouping: 'releaseDate', completedWindow: 'all' }), { data, now: Date.parse('2026-09-24T12:00:00') })
    expect(groups.map(group => [group.label, group.issues.map(issue => issue.id)])).toEqual([['Today', ['2']], ['Yesterday', ['1']], ['Not released', ['3', '4']]])
  })

  it('groups activity by relative day, newest first', () => {
    const rows = [
      row('1', { myActivityAt: '2026-09-22T09:00:00' }),
      row('2', { myActivityAt: '2026-09-21T09:00:00' }),
      row('3', { myActivityAt: '2026-09-17T09:00:00' }),
      row('4', { myActivityAt: '2026-09-16T09:00:00' }),
      row('5', { myActivityAt: '2026-09-15T09:00:00' }),
      row('6', { myActivityAt: '2026-09-24T09:00:00' }),
      row('7', { myActivityAt: '2026-09-23T09:00:00' }),
      row('8', { myActivityAt: '2026-08-01T09:00:00' }),
    ]
    const groups = buildIssueGroups(rows, createIssueDisplayOptions({ grouping: 'activityDate', completedWindow: 'all' }), { now: Date.parse('2026-09-24T12:00:00') })
    expect(groups.map(group => [group.label, group.issues.map(issue => issue.id)])).toEqual([
      ['Today', ['6']], ['Yesterday', ['7']], ['2 days ago', ['1']], ['3 days ago', ['2']],
      ['7 days ago', ['3']], ['8 days ago', ['4']], ['9 days ago', ['5']], ['Older', ['8']],
    ])
    expect(groups.every(group => group.createContext === undefined)).toBe(true)
  })

  it('groups by customer and agent by their real identity', () => {
    const rows = [row('1', { customerIds: ['c1'], customerNames: ['Acme'] }), row('2', { delegate: { id: 'agent', name: 'Codex' }, agentSessionId: 's1' }), row('3', { delegate: { id: 'agent', name: 'Codex' }, agentSessionId: 's2' })]
    expect(buildIssueGroups(rows, createIssueDisplayOptions({ grouping: 'customer', completedWindow: 'all' })).map(group => group.label)).toEqual(['Acme', 'No customer'])
    expect(buildIssueGroups(rows, createIssueDisplayOptions({ grouping: 'agent', completedWindow: 'all' })).map(group => [group.label, group.issues.length])).toEqual([['Codex', 2], ['No agent', 1]])
  })

  it('sorts missing values last in both directions and honors direction', () => {
    const rows = [row('1', { priority: 0 }), row('2', { priority: 3 }), row('3', { priority: 1 })]
    expect([...rows].sort(issueComparator('priority')).map(item => item.id)).toEqual(['3', '2', '1'])
    expect([...rows].sort(issueComparator('priority', 'desc')).map(item => item.id)).toEqual(['2', '3', '1'])
    const titled = [row('1', { title: 'beta' }), row('2', { title: 'Alpha' })]
    expect([...titled].sort(issueComparator('title')).map(item => item.id)).toEqual(['2', '1'])
  })

  it('applies completed-issue windows by completion time', () => {
    const recent = row('1', { state: done, completedAt: '2026-09-24T06:00:00Z' })
    const old = row('2', { state: done, completedAt: '2026-09-10T00:00:00Z' })
    expect(withinCompletedWindow(recent, 'pastDay', { now: NOW })).toBe(true)
    expect(withinCompletedWindow(old, 'pastDay', { now: NOW })).toBe(false)
    expect(withinCompletedWindow(old, 'pastMonth', { now: NOW })).toBe(true)
    expect(withinCompletedWindow(old, 'none', { now: NOW })).toBe(false)
    expect(withinCompletedWindow(row('3'), 'none', { now: NOW })).toBe(true)
  })

  it('emits sub-groups under their primary group', () => {
    const rows = [row('1', { priority: 1, assignee: { id: 'u1', name: 'Ada' } }), row('2', { priority: 1 }), row('3', { priority: 2, assignee: { id: 'u1', name: 'Ada' } })]
    const groups = buildIssueGroups(rows, createIssueDisplayOptions({ grouping: 'priority', subGrouping: 'assignee', completedWindow: 'all' }))
    expect(groups.map(group => [group.parentLabel, group.label, group.issues.length])).toEqual([['Urgent', 'Ada', 1], ['Urgent', 'No assignee', 1], ['High', 'Ada', 1]])
    expect(groups[0].createContext).toEqual({ priority: 1, assigneeId: 'u1' })
  })

  it('buckets focus', () => {
    expect(focusDescriptor(row('1', { priority: 1 }), { now: NOW }).label).toBe('Urgent issues')
    expect(focusDescriptor(row('2', { blockingCount: 1 }), { now: NOW }).label).toBe('Blocking issues')
    expect(focusDescriptor(row('3', { state: done }), { now: NOW }).label).toBe('Completed')
    expect(focusDescriptor(row('4', { triage: true, state: { ...open, type: 'backlog' } }), { now: NOW }).label).toBe('Triage')
    expect(focusDescriptor(row('5'), { now: NOW }).label).toBe('Other active')
  })

  it('maps drops to the grouped property only', () => {
    const issue = row('1', { labels: [{ id: 'a', name: 'Bug', color: '#f00' }] })
    expect(groupMoveUpdate(issue, 'priority', 'priority-2')).toEqual({ priority: 2 })
    expect(groupMoveUpdate(issue, 'assignee', 'assignee-none')).toEqual({ assigneeId: '' })
    expect(groupMoveUpdate(issue, 'milestone', 'milestone-m1')).toEqual({ projectMilestoneId: 'm1' })
    expect(groupMoveUpdate(issue, 'label', 'label-b')).toEqual({ addedLabelIds: ['b'] })
    expect(groupMoveUpdate(issue, 'priority', 'priority-3::assignee-u1')).toEqual({ priority: 3 })
    expect(groupMoveUpdate(issue, 'label', 'label-none')).toEqual({ clearLabels: true })
    expect(groupMoveUpdate(issue, 'team', 'team-x')).toBeUndefined()
  })

  it('builds server queries for completed windows and ordering', () => {
    const query = pagedDisplayQuery(createIssueDisplayOptions({ ordering: 'priority', completedWindow: 'pastWeek', showSubIssues: false }), NOW)
    expect(query.sort).toBe('priority')
    expect(query.direction).toBe('asc')
    expect(query.conditions).toContainEqual({ field: 'parent', operator: 'isEmpty' })
    expect(JSON.stringify(query.conditions)).toContain('completedAt')
  })

  it('groups server queries by every label, a label group and status type', () => {
    expect(pagedDisplayQuery(createIssueDisplayOptions({ grouping: 'label' }), NOW)).toMatchObject({ groupBy: 'labels' })
    expect(pagedDisplayQuery(createIssueDisplayOptions({ grouping: 'label' }), NOW)).not.toHaveProperty('labelGroupId')
    expect(pagedDisplayQuery(createIssueDisplayOptions({ grouping: 'labelGroup' }), NOW, [], undefined, 'g1')).toMatchObject({ groupBy: 'labelGroup', labelGroupId: 'g1' })
    expect(pagedDisplayQuery(createIssueDisplayOptions({ grouping: 'labelGroup', labelGroupId: 'g2' }), NOW, [], undefined, 'g1')).toMatchObject({ labelGroupId: 'g2' })
    expect(pagedDisplayQuery(createIssueDisplayOptions({ grouping: 'statusType' }), NOW)).toMatchObject({ groupBy: 'statusType' })
  })
})
