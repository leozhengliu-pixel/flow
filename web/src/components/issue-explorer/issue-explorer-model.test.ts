import { afterEach, describe, expect, it, onTestFinished, vi } from 'vitest'
import { cancelPendingReads, currentReadSession } from '@/lib/api-client'
import * as dialogs from '@/components/ui/action-dialog-service'
import * as api from '@/lib/api'
import { issueDeleteDescription } from '@/lib/issue-delete-confirmation'
import { toast } from '@/lib/toast'
import type { Issue } from '@/types/flow'
import type { MyIssuesAppliedFilter } from '@/components/my-issues/my-issues-filter-types'
import { createIssueDisplayOptions } from '@/components/my-issues/my-issues-display-defaults'
import { backlog, completed, label, makeBootstrap, makeIssue, project, started, teammate, viewer } from '@/test/fixtures'
import {
  applyExplorerFilters,
  buildExplorerIssueGroups,
  createExplorerRowCache,
  currentIssueDisplay,
  deleteIssueSelection,
  explorerBoardGroupUpdate,
  explorerBulkOptions,
  executeExplorerBulkAction,
  explorerFilterOptions,
  explorerPropertyOptions,
  explorerUpdateForAction,
  explorerUpdateForProperty,
  issueHierarchyFields,
  issueToExplorerRow,
  matchesExplorerFilter,
  nestedIssueProjection,
  noteIssueReply,
  optimisticExplorerRow,
  replaceExplorerRow,
  stateIdForExplorerGroup,
  withMapKey,
  withoutMapKey,
} from './issue-explorer-model'

// A new elapsed status minute legitimately invalidates an otherwise unchanged row.
function fixedTimeRowCache() {
  vi.useFakeTimers({ toFake: ['Date'], now: new Date(2026, 7, 3, 12) })
  onTestFinished(() => { vi.useRealTimers() })
  return createExplorerRowCache()
}

function filter(field: MyIssuesAppliedFilter['field'], values: string[], operator: MyIssuesAppliedFilter['operator'] = 'is'): MyIssuesAppliedFilter {
  return {
    id: `${field}-filter`, field, fieldLabel: field, operator,
    value: values[0] ?? '', valueLabel: values[0] ?? '',
    values: values.map(value => ({ value, valueLabel: value })),
  }
}

describe('issue explorer workflow model', () => {
  it('retains the issue and label array until its own display values change', () => {
    const issue = makeIssue({ labels: [{ ...label }], state: { ...started }, assignee: { ...viewer } })
    const data = makeBootstrap()
    expect.soft(currentIssueDisplay(issue, data)).toBe(issue)
    const person = { ...viewer, displayName: 'Ari' }
    const assigned = currentIssueDisplay(issue, { ...data, users: [person] })
    expect.soft(assigned.labels).toBe(issue.labels)
    expect.soft(assigned.assignee).toBe(person)
    const berry = { ...label, name: 'Berry' }
    const renamed = currentIssueDisplay(issue, { ...data, labels: [berry] })
    expect(renamed.labels[0]).toBe(berry)
    expect.soft(currentIssueDisplay(issue, { ...data, labels: [berry, { ...label, id: 'other' }] })).toBe(renamed)
    expect.soft(currentIssueDisplay(issue, data)).toBe(issue)
    expect(issue.labels[0].name).toBe(label.name)
  })

  it('keeps unrelated rows when a label or a person changes in the full list', () => {
    const data = makeBootstrap({ issues: [makeIssue(), makeIssue({ id: 'other', labels: [], assignee: undefined })] })
    const rows = fixedTimeRowCache()
    const before = rows(data.issues, data)
    const next = rows(data.issues, { ...data, labels: [{ ...label, name: 'Berry' }], users: [{ ...viewer, displayName: 'Ari' }, teammate] })
    expect(next[0]).toMatchObject({ labels: [{ name: 'Berry' }], assignee: { name: 'Ari' } })
    expect(next[1]).toBe(before[1])
  })

  it.each([false, true])('keeps unrelated rows through successive project renames (paged %s)', issueCollectionPaged => {
    const second = { ...project, id: 'other', name: 'Summer' }
    const issues = [makeIssue({ project, cycleId: 'c' }), makeIssue({ id: 'other', project: second })]
    const data = makeBootstrap({ issues: issueCollectionPaged ? [] : issues, issueCollectionPaged, projects: [project, second], cycles: [{ id: 'c', name: 'Original' }] as never })
    const rows = fixedTimeRowCache()
    const before = rows(issues, data)
    for (const name of ['Winter', 'Spring']) {
      const next = rows(issues, { ...data, projects: [second, { ...project, name }], cycles: [{ id: 'c', name }] as never })
      expect(next[0].project?.name).toBe(name)
      expect(next[0].cycleName).toBe(name)
      expect(next[1]).toBe(before[1])
    }
  })

  it.each([false, true])('matches a fresh projection after a directory replacement and a simultaneous move (paged %s)', issueCollectionPaged => {
    const target = { ...project, id: 'other', name: 'Summer' }
    const issue = makeIssue({ project, cycleId: 'c' })
    const data = makeBootstrap({ issues: issueCollectionPaged ? [] : [issue], issueCollectionPaged, projects: [project, target], cycles: [{ id: 'c', name: 'First' }] as never })
    const rows = createExplorerRowCache()
    const [first] = rows([issue], data)
    const replacement = { ...data, projects: [{ ...project, id: 'new' }, target], cycles: [{ ...data.cycles[0], id: 'new' }] }
    const [removed] = rows([issue], replacement)
    expect(removed).not.toBe(first)
    expect(removed.cycleName).toBeUndefined()
    expect(removed.projectLeadId).toBeUndefined()
    const moved = { ...issue, project: target, cycleId: 'new' }
    const next = { ...replacement, issues: issueCollectionPaged ? [] : [moved], projects: [replacement.projects[0], { ...target, name: 'Winter', lead: viewer }] }
    const [row] = rows([moved], next)
    expect(row).toEqual(issueToExplorerRow(moved, next.workspace.urlKey, next.issues, next))
    expect(row).toMatchObject({ project: { name: 'Winter' }, projectLeadId: viewer.id, cycleName: 'First' })
  })

  it('uses an edit response only over unchanged directory entries and keeps its version and label ids', () => {
    const data = makeBootstrap({ issueCollectionPaged: true })
    const reply = makeIssue({ version: 4, team: { ...data.teams[0], name: 'Cloud' }, labels: [{ ...label, name: 'Berry' }], state: { ...started, type: 'completed' },
      project: { ...project, name: 'Winter' }, assignee: { ...viewer, displayName: 'Ari' } })
    noteIssueReply(reply, data)
    const row = (snapshot: typeof data) => issueToExplorerRow(reply, 'workspace', [], snapshot)
    expect(currentIssueDisplay(reply, data)).toBe(reply)
    expect(row(data)).toMatchObject({ version: 4, teamName: 'Cloud', project: { name: 'Winter' }, labels: [{ name: 'Berry' }], state: { type: 'completed' }, assignee: { name: 'Ari' } })
    const next = row({ ...data, teams: [{ ...reply.team, name: 'Apps' }], labels: [{ ...label, name: 'Blueberry' }], projects: [{ ...project, name: 'Spring' }] })
    expect(next).toMatchObject({ version: 4, teamName: 'Apps', labels: [{ name: 'Blueberry' }], state: { type: 'completed' }, project: { name: 'Spring' } })
    expect(next.labels!.map(item => item.id)).toEqual([label.id])
    expect(explorerUpdateForProperty('removeLabel', next.labels![0].id)).toEqual({ removedLabelIds: [label.id] })
    expect(explorerUpdateForProperty('labels', next.labels![0].id)).toEqual({ addedLabelIds: [label.id] })
    expect(reply.labels[0].name).toBe('Berry')
    expect(row({ ...data, users: [{ ...viewer, deleted: true }], projects: [{ ...project, name: '' }] })).toMatchObject({ assignee: { name: 'Ari' }, project: { name: 'Winter' } })
  })

  it('projects hierarchy, release, project, and status-history data into rows', () => {
    const parent = makeIssue({ id: 'parent', identifier: 'TST-1', parentId: 'grandparent', subIssueIds: ['child', 'archived-child'] })
    const grandparent = makeIssue({ id: 'grandparent', identifier: 'TST-0', parentId: 'parent' })
    const child = makeIssue({ id: 'child', identifier: 'TST-2', parentId: 'parent', state: completed, priority: 9 })
    const archivedChild = makeIssue({ id: 'archived-child', identifier: 'TST-3', parentId: 'parent', archivedAt: '2026-08-03T00:00:00.000Z' })
    const data = makeBootstrap({
      issues: [parent, grandparent, child, archivedChild],
      activities: { parent: [{ id: 'activity-1', type: 'issue.updated', createdAt: '2026-08-02T00:00:00.000Z', actor: teammate, metadata: { stateBeforeId: backlog.id, stateId: started.id } }] },
      releases: [{ id: 'release-1', name: 'Release', pipelineId: 'pipeline-1', stage: 'Beta', status: 'released', releasedAt: '2026-08-10T00:00:00.000Z', issueIds: ['parent'] }] as never,
      projects: [{ ...project, initiatives: ['initiative-1'], labelIds: ['project-label'], milestones: [{ id: 'milestone-1', name: 'Beta' }] }] as never,
    })
    parent.project = { id: project.id, name: project.name, color: project.color, icon: project.icon }

    const row = issueToExplorerRow(parent, 'workspace', data.issues, data)
    expect(row.href).toContain('/workspace/issue/TST-1/')
    expect(row.ancestors?.map(item => item.id)).toEqual(['grandparent'])
    expect(row.subIssueProgress).toEqual({ completed: 1, total: 1 })
    expect(row.initiativeIds).toEqual(['initiative-1'])
    expect(row.projectMilestoneNames).toEqual(['Beta'])
    expect(row.releaseIds).toEqual(['release-1'])
    expect(row.hasReleasedRelease).toBe(true)
    expect(row.statusIntervals).toEqual([
      expect.objectContaining({ stateId: backlog.id, exitedAt: '2026-08-02T00:00:00.000Z' }),
      expect.objectContaining({ stateId: started.id }),
    ])
    expect(issueHierarchyFields(child, data.issues).ancestors?.[0].id).toBe('parent')
    expect(issueToExplorerRow(child, 'workspace', data.issues, data).priority).toBe(4)
  })

  it('builds property counts and applies issue filters', () => {
    vi.useFakeTimers({ toFake: ['Date'], now: new Date(2026, 7, 15, 12) })
    onTestFinished(() => { vi.useRealTimers() })
    const first = makeIssue({ dueDate: '2026-08-15', externalSource: 'email', autoClosed: true, templateId: 'template-1', suggestedLabelIds: [label.id], estimate: 2 })
    first.project = { id: project.id, name: project.name, color: project.color, icon: project.icon }
    const second = makeIssue({ id: 'issue-2', identifier: 'TST-2', priority: 4, state: backlog, assignee: undefined, labels: [], subscriberIds: [], dueDate: undefined })
    const data = makeBootstrap({
      issues: [first, second],
      issueTemplates: [{ id: 'template-1', name: 'Bug report' }] as never,
      projects: [{ ...project, milestones: [{ id: 'milestone-1', name: 'Beta' }] }] as never,
    })
    const options = explorerPropertyOptions(data)
    expect(options.status.find(item => item.id === started.id)?.count).toBe(1)
    expect(explorerFilterOptions('assignee', options)?.[0].count).toBe(1)
    expect(options.labels[0].count).toBe(1)
    expect(options.team.some(option => option.id === first.team.id)).toBe(true)
    expect(options.team.every(option => option.indent === undefined)).toBe(true)
    const nested = explorerPropertyOptions(makeBootstrap({ issues: [first], teams: [first.team, { ...first.team, id: 'sub-team', name: 'Sub', key: 'SUB' }], teamSettings: { 'sub-team': { parentTeamId: first.team.id } } as never }))
    expect(nested.team.map(option => [option.id, option.indent])).toEqual([[first.team.id, undefined], ['sub-team', 1]])
    expect(options.estimate.find(option => option.id === '2')?.count).toBe(1)

    expect(applyExplorerFilters(data.issues, [filter('priority', ['2'])], data).map(issue => issue.id)).toEqual([first.id])
    expect(applyExplorerFilters(data.issues, [filter('status', ['backlog'])], data).map(issue => issue.id)).toEqual([second.id])
    expect(applyExplorerFilters(data.issues, [filter('team', [first.team.id])], data).map(issue => issue.id)).toEqual([first.id, second.id])
    expect(applyExplorerFilters(data.issues, [filter('estimate', ['2'])], data).map(issue => issue.id)).toEqual([first.id])
    expect(matchesExplorerFilter(issueToExplorerRow(first, 'workspace', data.issues, data), filter('content', ['query:Issue body']))).toBe(true)
    expect(matchesExplorerFilter(issueToExplorerRow(first, 'workspace', data.issues, data), filter('dates', ['today']))).toBe(true)
    expect(matchesExplorerFilter(issueToExplorerRow(first, 'workspace', data.issues, data), filter('externalSource', ['email'], 'isNot'))).toBe(false)
    expect(matchesExplorerFilter(issueToExplorerRow(first, 'workspace', data.issues, data), filter('projectProperties', [`project-status:${project.status.id}`]))).toBe(true)
    first.projectMilestoneId = 'milestone-1'
    expect(applyExplorerFilters([first, second], [filter('projectMilestone', ['milestone-1'])], data).map(issue => issue.id)).toEqual([first.id])
    expect(explorerPropertyOptions(data, [first]).projectMilestone.some(option => option.id === 'milestone-1')).toBe(true)
  })

  it('filters issues by linked customers', () => {
    const first = makeIssue()
    const second = makeIssue({ id: 'issue-2', identifier: 'TST-2' })
    const data = makeBootstrap({
      issues: [first, second],
      customers: [{ id: 'customer-1', name: 'TTEST', status: 'active', ownerId: viewer.id, annualRevenue: 1000, size: 12, domains: [] }] as never,
      customerRequests: [
        { id: 'request-1', customerId: 'customer-1', issueId: first.id, body: 'Need', source: 'manual', creator: viewer, attachments: [] },
        { id: 'request-2', customerId: 'missing', issueId: second.id, body: 'Unknown', source: 'manual', creator: viewer, attachments: [] },
      ] as never,
    })
    expect(applyExplorerFilters(data.issues, [filter('customers', ['customer:customer-1'])], data).map(issue => issue.id)).toEqual([first.id])
    expect(applyExplorerFilters(data.issues, [filter('customers', ['customer:'])], data).map(issue => issue.id)).toEqual([second.id])
    expect(applyExplorerFilters(data.issues, [filter('customers', ['customer-status:active'])], data).map(issue => issue.id)).toEqual([first.id])
    expect(explorerPropertyOptions(data).customers.find(option => option.id === 'customer-name')?.children?.some(option => option.id === 'customer:customer-1')).toBe(true)
  })

  it('maps actions to updates and applies optimistic changes without mutating source groups', () => {
    const data = makeBootstrap()
    const row = issueToExplorerRow(data.issues[0], 'workspace', data.issues, data)
    expect(explorerUpdateForAction('status', backlog.id)).toEqual({ stateId: backlog.id })
    expect(explorerUpdateForAction('priority', '4')).toEqual({ priority: 4 })
    expect(explorerUpdateForProperty('labels', label.id)).toEqual({ addedLabelIds: [label.id] })
    expect(explorerUpdateForProperty('status', backlog.id)).toEqual({ stateId: backlog.id })
    expect(explorerUpdateForProperty('cycle', 'cycle-2')).toEqual({ cycleId: 'cycle-2' })
    expect(explorerUpdateForProperty('cycle', '')).toEqual({ cycleId: '' })

    const updated = optimisticExplorerRow(row, { stateId: backlog.id, priority: 8, assigneeId: '', projectId: '', dueDate: '', labelIds: [], sortOrder: 20 }, data)
    expect(updated).toMatchObject({ state: backlog, priority: 4, assignee: undefined, project: undefined, dueDate: undefined, labels: [], sortOrder: 20 })
    const groups = [{ id: 'group', label: 'Group', issues: [row] }]
    expect(replaceExplorerRow(groups, updated)[0].issues[0]).toBe(updated)
    expect(groups[0].issues[0]).toBe(row)
  })

  it('nests sub-issues, preserves root grouping, and resolves status groups', () => {
    const parent = issueToExplorerRow(makeIssue({ id: 'parent', identifier: 'TST-1', subIssueIds: ['child'] }), 'workspace')
    const child = issueToExplorerRow(makeIssue({ id: 'child', identifier: 'TST-2', parentId: 'parent', state: backlog }), 'workspace')
    const projection = nestedIssueProjection([child, parent])
    expect(projection.rows.map(row => row.id)).toEqual(['parent', 'child'])
    expect(projection.roots.get('child')?.id).toBe('parent')
    const data = makeBootstrap()
    const groups = buildExplorerIssueGroups([child, parent], createIssueDisplayOptions({ grouping: 'status', nestedSubIssues: true, showEmptyGroups: true, completedWindow: 'all' }), data)
    expect(groups.find(group => group.id === started.id)?.issues.map(row => row.id)).toEqual(['parent', 'child'])
    expect(groups.find(group => group.id === started.id)?.createContext).toEqual({ stateId: started.id })
    const priorityGroups = buildExplorerIssueGroups([parent], createIssueDisplayOptions({ grouping: 'priority' }), data)
    expect(priorityGroups[0].createContext).toEqual({ priority: parent.priority })
    expect(stateIdForExplorerGroup({ id: 'other-active', label: 'Other active', issues: [] }, data)).toBe(started.id)
    expect(stateIdForExplorerGroup({ id: 'missing', label: 'Backlog', stateType: 'backlog', issues: [] }, data)).toBe(backlog.id)
  })

  it('maps board moves to persisted property updates', () => {
    const data = makeBootstrap({ issues: [makeIssue({ labels: [label] })] })
    const row = issueToExplorerRow(data.issues[0], 'workspace', data.issues, data)
    expect(explorerBoardGroupUpdate(row, 'status', backlog.id, data)).toEqual({ stateId: backlog.id })
    expect(explorerBoardGroupUpdate(row, 'priority', 'priority-4', data)).toEqual({ priority: 4 })
    expect(explorerBoardGroupUpdate(row, 'project', 'project-none', data)).toEqual({ projectId: '' })
    expect(explorerBoardGroupUpdate(row, 'cycle', 'cycle-none', data)).toEqual({ cycleId: '' })
    expect(explorerBoardGroupUpdate(row, 'team', 'team-other', data)).toEqual({})
  })

  describe('bulk clipboard timing', () => {
    class Item {
      data: Record<string, Promise<Blob>>
      constructor(data: Record<string, Promise<Blob>>) { this.data = data }
    }

    function setup() {
      const data = makeBootstrap({ issueCollectionPaged: true })
      const full = makeIssue()
      const summary = makeIssue({ isSummary: true, description: '' })
      const read = vi.spyOn(api, 'fetchIssueRecord').mockResolvedValue(full)
      const error = vi.spyOn(toast, 'error').mockReturnValue('error')
      const copied: string[] = []
      const writeText = vi.fn(async (text: string) => { copied.push(text) })
      const write = vi.fn(async ([item]: Item[]) => {
        const blob = await item.data['text/plain']
        copied.push(await blob.text())
      })
      vi.stubGlobal('ClipboardItem', Item)
      vi.stubGlobal('navigator', { clipboard: { write, writeText } })
      const copy = (issue = summary) => executeExplorerBulkAction({
        action: 'copyDescriptionMarkdown', ids: [issue.id], issuesById: new Map([[issue.id, issue]]),
        data, onUpdateIssue: vi.fn(), onUpdateIssues: vi.fn(),
      })
      return { full, read, error, copied, writeText, write, copy }
    }

    afterEach(() => { vi.restoreAllMocks(); vi.unstubAllGlobals() })

    it.each([true, false])('cancels pending copy on session change with item support %s', async supported => {
      const { read, copied, copy, full } = setup()
      if (!supported) vi.stubGlobal('ClipboardItem', undefined)
      let respond!: (issue: Issue) => void
      read.mockReturnValueOnce(new Promise(resolve => { respond = resolve }))
      const pending = copy()
      const signal = read.mock.calls[0][1]!
      expect(signal.aborted).toBe(false)
      cancelPendingReads()
      expect(signal.aborted).toBe(true)
      respond(full)
      await pending
      expect(copied).toEqual([])
    })

    it('starts the write during the click before the first record arrives', async () => {
      const { full, read, copied, write, writeText, copy } = setup()
      let respond!: (issue: Issue) => void
      read.mockReturnValueOnce(new Promise(resolve => { respond = resolve }))
      const pending = copy()
      expect(write).toHaveBeenCalledOnce()
      const plain = write.mock.calls[0][0][0].data['text/plain']
      expect(plain).toBeInstanceOf(Promise)
      expect(copied).toEqual([])
      respond(full)
      await pending
      expect((await plain).type).toBe('text/plain')
      expect(copied).toEqual([full.description])
      expect(writeText).not.toHaveBeenCalled()
    })

    it('rejects the pending item on a failed read and reports it once', async () => {
      const { read, error, copied, write, writeText, copy } = setup()
      read.mockRejectedValueOnce(new Error('offline'))
      await copy()
      expect(write).toHaveBeenCalledOnce()
      expect(error).toHaveBeenCalledExactlyOnceWith('Could not load issue')
      expect(copied).toEqual([])
      expect(writeText).not.toHaveBeenCalled()
    })

    it('waits for the description before using writeText without ClipboardItem', async () => {
      const { full, write, writeText, copy } = setup()
      vi.stubGlobal('ClipboardItem', undefined)
      const pending = copy()
      expect(writeText).not.toHaveBeenCalled()
      await pending
      expect(writeText).toHaveBeenCalledExactlyOnceWith(full.description)
      expect(write).not.toHaveBeenCalled()
    })

    it('writes complete records directly during the click', async () => {
      const { full, read, write, writeText, copy } = setup()
      const pending = copy(full)
      expect(writeText).toHaveBeenCalledExactlyOnceWith(full.description)
      await pending
      expect(read).not.toHaveBeenCalled()
      expect(write).not.toHaveBeenCalled()
    })

    it('propagates a refused clipboard without retrying or reporting a read error', async () => {
      const { write, writeText, error, copy } = setup()
      const refusal = new Error('denied')
      write.mockRejectedValueOnce(refusal)
      await expect(copy()).rejects.toBe(refusal)
      expect(writeText).not.toHaveBeenCalled()
      expect(error).not.toHaveBeenCalled()
    })
  })

  it('formats a copy batch before fetching the next one', async () => {
    const ids = Array.from({ length: 7 }, (_, i) => String(i))
    const writeText = vi.fn()
    let formatted = 0, atSeventh = 0
    const read = vi.spyOn(api, 'fetchIssueRecord').mockImplementation(async id => {
      if (id === '6') atSeventh = formatted
      return { ...makeIssue({ id }), get description() { formatted++; return id } }
    })
    Object.defineProperty(navigator, 'clipboard', { configurable: true, value: { writeText } })
    try {
      await executeExplorerBulkAction({ action: 'copyPrompt', ids, data: makeBootstrap(), issuesById: new Map(), onUpdateIssue: vi.fn(), onUpdateIssues: vi.fn() })
      expect(atSeventh).toBe(6)
      expect(writeText).toHaveBeenCalledOnce()
    } finally { read.mockRestore() }
  })

  it.each(['copyDescriptionMarkdown', 'copyContentMarkdown', 'copyPrompt'] as const)('loads summary bodies in order for %s with at most six reads at once', async action => {
    const data = makeBootstrap({ issueCollectionPaged: true })
    const ids = Array.from({ length: 8 }, (_, i) => String(i))
    const issuesById = new Map(ids.map(id => [id, makeIssue({ id, description: '', isSummary: true })]))
    issuesById.set('3', makeIssue({ id: '3', description: 'Body 3' }))
    const combine = vi.spyOn(AbortSignal, 'any')
    let active = 0, peak = 0
    const read = vi.spyOn(api, 'fetchIssueRecord').mockImplementation(async id => {
      peak = Math.max(peak, ++active)
      await Promise.resolve()
      active--
      return makeIssue({ id, description: 'Body ' + id })
    })
    const writeText = vi.fn()
    Object.defineProperty(navigator, 'clipboard', { configurable: true, value: { writeText } })
    try {
      await executeExplorerBulkAction({ action, ids, data, issuesById, onUpdateIssue: vi.fn(), onUpdateIssues: vi.fn() })
      expect(writeText.mock.calls[0][0].match(/Body \d/g)).toEqual(ids.map(id => 'Body ' + id))
      expect(read).toHaveBeenCalledTimes(7)
      const index = combine.mock.calls.findIndex(([inputs]) => inputs.includes(currentReadSession()))
      expect(index).toBeGreaterThanOrEqual(0)
      const signal = combine.mock.results[index].value
      expect(read).toHaveBeenCalledWith('0', signal, data.workspace.urlKey)
      expect(read.mock.calls.every(([, input]) => input === signal)).toBe(true)
      expect(peak).toBeLessThanOrEqual(6)
    } finally { combine.mockRestore(); read.mockRestore() }
  })

  it('reports a failed summary read without copying a partial selection', async () => {
    const data = makeBootstrap({ issueCollectionPaged: true })
    const issuesById = new Map([['one', makeIssue()], ['two', makeIssue({ id: 'two', isSummary: true })]])
    const read = vi.spyOn(api, 'fetchIssueRecord').mockRejectedValue(new Error('offline'))
    const error = vi.spyOn(toast, 'error').mockReturnValue('error')
    const writeText = vi.fn()
    Object.defineProperty(navigator, 'clipboard', { configurable: true, value: { writeText } })
    try {
      await executeExplorerBulkAction({ action: 'copyPrompt', ids: ['one', 'two'], data, issuesById, onUpdateIssue: vi.fn(), onUpdateIssues: vi.fn() })
      expect(writeText).not.toHaveBeenCalled()
      expect(error).toHaveBeenCalledWith('Could not load issue')
    } finally { read.mockRestore(); error.mockRestore() }
  })

  it('executes bulk label, subscriber, batch, and clipboard actions', async () => {
    const data = makeBootstrap()
    const issue = data.issues[0]
    const issuesById = new Map<string, Issue>([[issue.id, issue]])
    const onUpdateIssue = vi.fn(async () => issue)
    const onUpdateIssues = vi.fn(async () => [issue])
    await executeExplorerBulkAction({ action: 'labels', ids: [issue.id], value: label.id, data, issuesById, onUpdateIssue, onUpdateIssues })
    expect(onUpdateIssues).toHaveBeenCalledWith([issue.id], { removedLabelIds: [label.id] })
    await executeExplorerBulkAction({ action: 'subscribers', ids: [issue.id], value: teammate.id, data, issuesById, onUpdateIssue, onUpdateIssues })
    expect(onUpdateIssues).toHaveBeenLastCalledWith([issue.id], { addedSubscriberIds: [teammate.id] })
    await executeExplorerBulkAction({ action: 'removeSubscribers', ids: [issue.id], data, issuesById, onUpdateIssue, onUpdateIssues })
    expect(onUpdateIssues).toHaveBeenLastCalledWith([issue.id], { clearSubscribers: true })
    expect(onUpdateIssue).not.toHaveBeenCalled()
    await executeExplorerBulkAction({ action: 'unassignMe', ids: [issue.id], data, issuesById, onUpdateIssue, onUpdateIssues })
    expect(onUpdateIssues).toHaveBeenCalledWith([issue.id], { assigneeId: '' })

    const writeText = vi.fn().mockResolvedValue(undefined)
    Object.defineProperty(navigator, 'clipboard', { configurable: true, value: { writeText } })
    await executeExplorerBulkAction({ action: 'copyId', ids: [issue.id], data, issuesById, onUpdateIssue, onUpdateIssues })
    expect(writeText).toHaveBeenCalledWith(issue.identifier)
  })

  describe('status changes across team workflows', () => {
    const team = (id: string) => ({ id, key: id.toUpperCase(), name: id, color: '#5e6ad2' })
    const ready = { id: 'custom-ready', name: 'Ready', color: '#888', type: 'unstarted', position: 0, teamId: 'custom' }
    const shipping = { id: 'custom-progress', name: 'In progress', color: '#888', type: 'started', position: 1, teamId: 'custom' }
    const data = makeBootstrap({
      teams: [team('team-1'), team('custom'), team('child')] as never,
      states: [backlog, started, completed, ready, shipping] as never,
      teamSettings: { child: { inheritWorkflowStatuses: true, parentTeamId: 'custom' } } as never,
    })
    const plainIssue = makeIssue()
    const customIssue = makeIssue({ id: 'issue-c', identifier: 'C-1', team: team('custom') as never, state: ready as never })
    const childIssue = makeIssue({ id: 'issue-k', identifier: 'K-1', team: team('child') as never, state: ready as never })

    it("moves a card dropped on another team's status column to its own team's equivalent", () => {
      const row = issueToExplorerRow(customIssue, 'workspace', [customIssue], data)
      expect(explorerBoardGroupUpdate(row, 'status', started.id, data)).toEqual({ stateId: 'custom-progress' })
      const child = issueToExplorerRow(childIssue, 'workspace', [childIssue], data)
      expect(explorerBoardGroupUpdate(child, 'status', 'custom-progress', data)).toEqual({ stateId: 'custom-progress' })
      expect(explorerBoardGroupUpdate(child, 'status', backlog.id, data)).toEqual({})
    })

    it('sends each team of a bulk status change its own status and offers the shared ones', async () => {
      const issuesById = new Map<string, Issue>([plainIssue, customIssue, childIssue].map(issue => [issue.id, issue]))
      const onUpdateIssues = vi.fn(async (ids: string[]) => ids.map(id => issuesById.get(id)!))
      await executeExplorerBulkAction({ action: 'status', ids: [plainIssue.id, customIssue.id, childIssue.id], value: started.id, data, issuesById, onUpdateIssue: vi.fn(), onUpdateIssues })
      expect(onUpdateIssues.mock.calls).toEqual([[[plainIssue.id], { stateId: started.id }], [[customIssue.id, childIssue.id], { stateId: 'custom-progress' }]])
      const options = explorerPropertyOptions(data, [plainIssue, customIssue])
      expect(explorerBulkOptions('status', options, { data, teamIds: ['custom', 'child'] })?.map(option => option.id)).toEqual(['custom-ready', 'custom-progress'])
      expect(explorerBulkOptions('status', options)?.map(option => option.id)).toHaveLength(5)
    })
  })

  it('updates immutable map state helpers', () => {
    const source = new Map([['a', '1']])
    expect(withMapKey(source, 'b', '2')).toEqual(new Map([['a', '1'], ['b', '2']]))
    expect(withoutMapKey(source, 'a').size).toBe(0)
    expect(source).toEqual(new Map([['a', '1']]))
  })

  it('rebuilds only the rows of changed issues across realtime updates, but everything when hierarchy or metadata moved', () => {
    const first = makeIssue({ id: 'one', identifier: 'T-1', title: 'One' }), second = makeIssue({ id: 'two', identifier: 'T-2', title: 'Two' })
    const data = makeBootstrap({ issues: [first, second] })
    const rows = fixedTimeRowCache()
    const initial = rows(data.issues, data)
    // A title edit replaces one issue object: the other row keeps its identity.
    const edited = { ...second, title: 'Two, edited' }
    const patched = { ...data, issues: [first, edited] }
    const next = rows(patched.issues, patched)
    expect(next[0]).toBe(initial[0])
    expect(next[1]).not.toBe(initial[1])
    expect(next[1].title).toBe('Two, edited')
    // Metadata the rows read (here: projects) changed, so nothing may be reused.
    const moved = { ...patched, projects: [...patched.projects] }
    expect(rows(moved.issues, moved)[0]).not.toBe(next[0])
    // A change to an issue in a hierarchy can alter other rows (parent trail, sub-issue progress).
    const parent = makeIssue({ id: 'parent', identifier: 'T-3', title: 'Parent', subIssueIds: ['child'] }), child = makeIssue({ id: 'child', identifier: 'T-4', title: 'Child', parentId: 'parent' })
    const family = { ...moved, issues: [first, parent, child] }
    const familyRows = rows(family.issues, family)
    const renamed = { ...family, issues: [first, { ...parent, title: 'Renamed parent' }, child] }
    const renamedRows = rows(renamed.issues, renamed)
    expect(renamedRows[0]).not.toBe(familyRows[0])
    expect(renamedRows[2].parent?.title).toBe('Renamed parent')
  })
})

it('uses the chosen branch and prompt formats for bulk copies', async () => {
  const data = makeBootstrap()
  data.userSettings = { [viewer.id]: { branchFormat: 'identifier', codingPromptTemplate: 'Fix {{issue.branchName}}' } as typeof data.userSettings[string] }
  const issues = [makeIssue(), makeIssue({ id: 'second', identifier: 'TST-42' })]
  const writeText = vi.fn()
  Object.defineProperty(navigator, 'clipboard', { configurable: true, value: { writeText } })
  for (const action of ['copyBranch', 'copyPrompt'] as const) {
    await executeExplorerBulkAction({ action, ids: issues.map(issue => issue.id), data, issuesById: new Map(issues.map(issue => [issue.id, issue])), onUpdateIssue: vi.fn(), onUpdateIssues: vi.fn() })
    expect(writeText).toHaveBeenLastCalledWith(issues.map(issue => (action === 'copyPrompt' ? 'Fix ' : '') + issue.identifier.toLowerCase()).join('\n\n'))
  }
})

describe('paged explorer row sources', () => {
  it('projects only the edited page record when the detail collection starts empty', () => {
    const rows = fixedTimeRowCache()
    const data = makeBootstrap({ issues: [], issueCollectionPaged: true })
    const page = Array.from({ length: 200 }, (_, i) => makeIssue({ id: String(i) }))
    const before = rows(page, data)
    const title = { ...page[0], title: 'Incoming' }
    const patched = { ...data, issues: [title] }
    const pending = rows(page, patched)
    expect(pending.filter((row, i) => row !== before[i])).toHaveLength(0)
    const loaded = [{ ...title }, ...page.slice(1)]
    const next = rows(loaded, patched)
    expect(next.filter((row, i) => row !== before[i]).map(row => row.title)).toEqual(['Incoming'])
    const closed = rows([{ ...title, state: completed }, ...page.slice(1)], patched)
    expect(closed[0].state).toBe(completed)
    expect(closed[1]).toBe(next[1])
  })

  it('tracks a sub-issue arriving on a page and closing in details', () => {
    const rows = createExplorerRowCache()
    const data = makeBootstrap({ issues: [], issueCollectionPaged: true })
    const parent = makeIssue({ id: 'parent', subIssueIds: ['child'] })
    const child = makeIssue({ id: 'child', parentId: parent.id, version: 1 })
    expect(rows([parent], data)[0].subIssueProgress).toBeUndefined()
    const page = [parent, child]
    expect(rows(page, data)[0].subIssueProgress).toEqual({ completed: 0, total: 1 })
    const closed = { ...child, state: completed, version: 2 }
    expect(rows(page, { ...data, issues: [closed] })[0].subIssueProgress).toEqual({ completed: 1, total: 1 })
    expect(rows([parent], data)[0].subIssueProgress).toBeUndefined()
  })

  it('updates the milestone when paging changes or a sibling closes', () => {
    const rows = createExplorerRowCache()
    const item = makeIssue({ project, projectMilestoneId: 'm' })
    const sibling = { ...item, id: 'sibling' }
    const data = makeBootstrap({ issues: [item, sibling] })
    expect(rows([item], data)[0].milestoneProgress).toBe(0)
    expect(rows([item], { ...data, issueCollectionPaged: true })[0].milestoneProgress).toBeUndefined()
    expect(rows([item], data)[0].milestoneProgress).toBe(0)
    expect(rows([item], { ...data, issues: [item, { ...sibling, state: completed }] })[0].milestoneProgress).toBe(50)
  })

  it('refreshes elapsed minutes at the status entry boundary and reads new activity', () => {
    const rows = createExplorerRowCache()
    const item = makeIssue({ statusChangedAt: '2026-08-03T12:00:30Z' })
    const data = makeBootstrap({ issues: [item] })
    const now = vi.spyOn(Date, 'now').mockReturnValue(Date.parse('2026-08-03T12:01:29Z'))
    try {
      expect(rows([item], data)[0].timeInStatusMinutes).toBe(0)
      now.mockReturnValue(Date.parse('2026-08-03T12:01:30Z'))
      expect(rows([item], data)[0].timeInStatusMinutes).toBe(1)
      const event = { id: 'a', actor: viewer, type: 'issue.updated', createdAt: item.updatedAt, metadata: {} }
      expect(rows([item], { ...data, activities: { [item.id]: [event] } })[0].myActivityAt).toBe(item.updatedAt)
    } finally { now.mockRestore() }
  })

  it('refreshes cycle, project milestone, estimate settings and review status with stable issues', () => {
    const rows = createExplorerRowCache()
    const item = makeIssue({ cycleId: 'c', project, projectMilestoneId: 'm' })
    const page = [item]
    const data = makeBootstrap({ issues: [], issueCollectionPaged: true })
    expect(rows(page, data)[0].cycleName).toBeUndefined()
    const withCycle = { ...data, cycles: [{ id: 'c', name: 'Sprint' }] as never }
    expect(rows(page, withCycle)[0].cycleName).toBe('Sprint')
    const moved = { ...withCycle, projects: [{ ...project, milestones: [{ id: 'm', name: 'Beta' }] }] as never }
    const milestone = rows(page, moved)[0]
    expect(milestone.milestoneName).toBe('Beta')
    const settings = { ...moved, teamSettings: { 'team-1': { estimateType: 'fibonacci' } } as never }
    expect(rows(page, settings)[0]).not.toBe(milestone)
    const review = { issueIds: [item.id], status: 'open' }
    expect(rows(page, { ...settings, reviews: [review] as never })[0].pullRequestLifecycle).toBe('open')
    expect(rows(page, { ...settings, reviews: [{ ...review, status: 'merged' }] as never })[0].pullRequestLifecycle).toBe('merged')
  })
})

it('refuses any overlap with a pending deletion and allows disjoint issues and later retries', async () => {
  let finish!: () => void
  const pending = new Promise<void>(resolve => { finish = resolve })
  const remove = vi.fn().mockReturnValueOnce(pending).mockResolvedValue(undefined)
  const confirm = vi.fn().mockResolvedValue(true)
  const start = (...ids: string[]) => deleteIssueSelection(ids.map(id => ({ id, version: 1 })), remove, confirm)
  const first = start('one', 'two')
  await Promise.resolve()
  try {
    expect(remove).toHaveBeenCalledOnce()
    expect.soft(await start('two', 'three')).toBeNull()
    expect.soft(await start('two')).toBeNull()
    expect(await start()).toBeNull()
    await start('three')
    expect(confirm).toHaveBeenCalledTimes(2)
    expect(remove.mock.calls.map(([ids]) => ids)).toEqual([['one', 'two'], ['three']])
  } finally { finish(); await first }
  await start('two')
  expect(remove).toHaveBeenLastCalledWith(['two'], { two: 1 })
})

it.each([1, 2])('explains trash retention before deleting a selection of %i', async count => {
  const confirm = vi.spyOn(dialogs, 'confirmAction').mockResolvedValue(false)
  const remove = vi.fn()
  const rows = [makeIssue({ id: 'one', identifier: 'ISS-1' }), makeIssue({ id: 'two' })].slice(0, count)
  try {
    await executeExplorerBulkAction({ action: 'delete', ids: rows.map(row => row.id), data: makeBootstrap(),
      issuesById: new Map(rows.map(row => [row.id, row])), onUpdateIssue: vi.fn(), onUpdateIssues: vi.fn(), onDeleteIssues: remove })
    expect(confirm).toHaveBeenCalledExactlyOnceWith(count === 1 ? 'Delete ISS-1?' : 'Delete 2 issues?', {
      description: issueDeleteDescription(), confirmLabel: 'Delete',
    })
    expect(remove).not.toHaveBeenCalled()
  } finally { confirm.mockRestore() }
})

it('refuses an oversized deletion before reading or writing any issue', async () => {
  const confirm = vi.spyOn(dialogs, 'confirmAction').mockResolvedValue(true)
  const error = vi.spyOn(toast, 'error').mockReturnValue(0)
  const read = vi.spyOn(api, 'fetchIssueRecord')
  const onDeleteIssues = vi.fn()
  try {
    await executeExplorerBulkAction({ action: 'delete', ids: Array.from({ length: 1001 }, (_, i) => String(i)),
      data: makeBootstrap(), issuesById: new Map(), onUpdateIssue: vi.fn(), onUpdateIssues: vi.fn(), onDeleteIssues })
    expect(onDeleteIssues).not.toHaveBeenCalled()
    expect(read).not.toHaveBeenCalled()
    expect(error).toHaveBeenCalledExactlyOnceWith(expect.stringContaining('1,000'))
  } finally { confirm.mockRestore(); error.mockRestore(); read.mockRestore() }
})

it('reuses unchanged rows when an unpaged filter hides or shows relatives and milestone siblings', () => {
  const rows = fixedTimeRowCache()
  const item = makeIssue({ project, projectMilestoneId: 'm', subIssueIds: ['child'] })
  const sibling = { ...item, id: 'sibling', state: completed, subIssueIds: [] }
  const child = makeIssue({ id: 'child', parentId: item.id, state: backlog })
  const data = makeBootstrap({ issues: [item, sibling, child], issueCollectionPaged: false })
  const first = rows(data.issues, data)[0]
  expect(first.milestoneProgress).toBe(50)
  expect(rows([item], data)[0]).toBe(first)
  const before = rows(data.issues, data)
  expect(before[0]).toBe(first)
  const state = { ...backlog, color: '#334455', type: 'completed' as const }
  const after = rows(data.issues, { ...data, states: [started, state, completed] })
  expect(after[0]).toMatchObject({ subIssues: [{ state }], subIssueProgress: { completed: 1 } })
  expect(after[1]).toBe(before[1])
  expect(after[2].state).toEqual(state)
})
