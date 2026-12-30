import { captureWriteScope, currentWriteSession } from '@/lib/api-client'
import { SettingsRows } from './settings-rows'
import { refreshAfterConfirmedWrite } from '@/lib/confirmed-write'
import { AppLink } from '@/components/ui/app-link'
import { nowISO } from '@/lib/clock'
import { refreshResourcePreferences } from '@/lib/resource-preferences'
import { Archive, ChevronDown, ChevronRight, Merge, RotateCcw, Star, Trash2, X } from 'lucide-react'
import * as Popover from '@radix-ui/react-popover'
import { memo, useEffect, useMemo, useRef, useState, type ReactNode } from 'react'
import { useRowInput } from '@/components/initiatives/use-row-input'
import { useCurrentTimeMs } from '@/hooks/use-current-time'
import { useStableCallback } from '@/hooks/use-latest-ref'
import { sameJsonValue } from '@/lib/same-json-value'
import { useServerDraft } from '@/hooks/use-server-draft'
import { useIssueRecordGroups } from '@/hooks/use-issue-record-groups'
import { toast } from '@/lib/toast'
import { ISSUE_QUERY_INVALIDATED, type IssueQueryInvalidation } from '@/components/issue-explorer/paged-issue-invalidation'

import {
  createLabelGroup, createTeamLabel, createWorkspaceLabel, deleteLabelGroup, deleteTeamLabel, deleteTeamLabelGroup,
  deleteWorkspaceLabel, mergeLabels, moveWorkspaceLabelGroupToTeams, moveWorkspaceLabelToTeams, updateLabelGroup, updateTeamLabel, updateWorkspaceLabel,
} from '@/lib/api'
import {
  DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuSeparator, DropdownMenuSub, DropdownMenuSubContent,
  DropdownMenuSubTrigger, DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu'
import { Dialog, DialogContent, DialogTitle } from '@/components/ui/dialog'
import { FlowTooltip, TooltipProvider } from '@/components/ui/tooltip'
import { TeamIcon } from '@/components/issue/issue-icons'
import type { BootstrapData, IssueLabel, LabelGroup, LabelResourceType, Team } from '@/types/flow'
import { toggleFavoriteFor } from '@/lib/favorites'
import { groupsForResource, isWorkspaceLabel, labelResourceType } from '@/lib/labels'
import { labelGroupPath, labelPath } from '@/lib/app-routes'
import { useStoredState } from '@/hooks/use-stored-state'
import { useI18n } from '@/i18n/i18n'
import { ColorSwatchPicker } from '@/components/ui/color-swatch-picker'

import {
  DEFAULT_LABEL_DISPLAY, EMPTY_LABEL_FILTERS, canMergeLabels, compareLabels, isFilteringLabels, labelGridTemplate, labelRuleUsage,
  labelRulesVisible, labelTeamUsage, labelUsage, matchesLabelFilters, mergeTarget, visibleLabelColumns,
  type LabelColumn, type LabelDisplayState, type LabelFilters, type LabelRuleUsage,
} from './label-settings-model'
import { LabelDisplayOptions, LabelFilterBar, LabelFilterMenu, LabelsEmptyState } from './label-settings-toolbar'
import { asIs } from '@/lib/as-is'

export { ProjectStatusesSettings } from './project-statuses-settings'

type Entry = { kind: 'label'; label: IssueLabel; treeLast?: boolean } | { kind: 'group'; group: LabelGroup; labels: IssueLabel[]; creating?: boolean }
const entryKey = (entry: Entry) => entry.kind === 'label' ? entry.label.id : entry.creating ? 'create-' + entry.group.id : entry.group.id
interface LabelSection { id: string; label?: string; entries: Entry[] }

function SearchGlyph() {
  return <svg aria-hidden="true" viewBox="0 0 16 16" fill="currentColor"><path fillRule="evenodd" clipRule="evenodd" d="M7 2C9.76142 2 12 4.23858 12 7C12 8.11012 11.6375 9.13519 11.0254 9.96484L13.7803 12.7197L13.832 12.7764C14.0723 13.0709 14.0549 13.5057 13.7803 13.7803C13.5057 14.0549 13.0709 14.0723 12.7764 13.832L12.7197 13.7803L9.96484 11.0254C9.13519 11.6375 8.11012 12 7 12C4.23858 12 2 9.76142 2 7C2 4.23858 4.23858 2 7 2ZM7 3.5C5.067 3.5 3.5 5.067 3.5 7C3.5 8.933 5.067 10.5 7 10.5C8.933 10.5 10.5 8.933 10.5 7C10.5 5.067 8.933 3.5 7 3.5Z"/></svg>
}

function MenuDotsGlyph() {
  return <svg aria-hidden="true" viewBox="0 0 16 16" fill="currentColor"><path d="M3 6.5a1.5 1.5 0 1 1 0 3 1.5 1.5 0 0 1 0-3Zm5 0a1.5 1.5 0 1 1 0 3 1.5 1.5 0 0 1 0-3Zm5 0a1.5 1.5 0 1 1 0 3 1.5 1.5 0 0 1 0-3Z"/></svg>
}

/** What a row needs to render the reference app's value columns. */
interface CellContext {
  data: Pick<BootstrapData, 'teams' | 'users' | 'issues'>
  resourceType: LabelResourceType
  columns: LabelColumn[]
  /** The team whose labels are listed: its own labels have no sub-team. */
  contextTeamId?: string
}

interface RowContext extends CellContext {
  data: BootstrapData
  usage: (label: IssueLabel) => number
}

const NOUNS: Record<LabelResourceType, { one: string; many: string; zh: string }> = {
  issue: { one: 'issue', many: 'issues', zh: '事项' },
  project: { one: 'project', many: 'projects', zh: '项目' },
  initiative: { one: 'initiative', many: 'initiatives', zh: '目标' },
}

function useViewportWidth() {
  const [width, setWidth] = useState(() => typeof window === 'undefined' ? 1440 : window.innerWidth)
  useEffect(() => {
    const update = () => setWidth(window.innerWidth)
    window.addEventListener('resize', update)
    return () => window.removeEventListener('resize', update)
  }, [])
  return width
}

/** Labels table for the workspace, or for one team when `team` is set. */
export function DomainLabelsSettings({ data, resourceType, team, onReload }: { data: BootstrapData; resourceType: LabelResourceType; team?: Team; onReload: () => Promise<void> }) {
  const { t } = useI18n()
  const width = useViewportWidth()
  const [query, setQuery] = useState('')
  const [filters, setFilters] = useState<LabelFilters>(EMPTY_LABEL_FILTERS)
  const [storedDisplay, setStoredDisplay] = useStoredState<LabelDisplayState>(`flow:label-settings:${resourceType}:${team?.id ?? 'workspace'}`, DEFAULT_LABEL_DISPLAY, 'local')
  const display: LabelDisplayState = { ...DEFAULT_LABEL_DISPLAY, ...storedDisplay }
  // "Create new label…" in the command menu lands here with ?create=1 and opens the inline row.
  const [creating, setCreating] = useState<{ kind: 'label'|'group'; groupId?: string }|null>(() => typeof window !== 'undefined' && new URLSearchParams(window.location.search).get('create') === '1' ? { kind: 'label' } : null)
  const [selected, setSelected] = useState<string[]>([])
  const [toggledScopes, setToggledScopes] = useState<string[]>([])
  const [deletedIds, setDeletedIds] = useState<Set<string>>(() => new Set())
  const [pendingDeleteIds, setPendingDeleteIds] = useState<Set<string>>(() => new Set())
  const [merging, setMerging] = useState<IssueLabel[]|null>(null)

  const activeTeams = useMemo(() => data.teams.filter(item => !item.archivedAt && !item.retiredAt), [data.teams])
  const teamIds = useMemo(() => new Set(data.teams.map(item => item.id)), [data.teams])
  const canScopeTeams = !team && resourceType !== 'initiative' && activeTeams.length > 0
  const includeTeamLabels = canScopeTeams && (display.showTeamLabels || filters.teams.length > 0)
  const grouping = canScopeTeams ? display.grouping : 'none'
  const filtering = isFilteringLabels(filters, query)
  // A team that has sub-teams lists the sub-team of each label in its own column (the reference calls it "Sub-team").
  const hasSubTeams = Boolean(team) && data.teams.some(item => !item.retiredAt && data.teamSettings?.[item.id]?.parentTeamId === team?.id)
  const rulesVisible = labelRulesVisible(data, resourceType)
  const columns = visibleLabelColumns({ resourceType, rulesVisible, showTeamColumn: (includeTeamLabels && grouping === 'none') || hasSubTeams, showArchived: display.showArchived, width })
  const ordering = columns.includes(display.ordering) ? display.ordering : 'title'
  const setDisplay = (next: LabelDisplayState) => setStoredDisplay(next)

  const issueUsage = useIssueRecordGroups(data, resourceType === 'issue' ? { groupBy: 'labels' } : undefined)
  const teamIssueUsage = useIssueRecordGroups(data, resourceType === 'issue' && filters.teams.length ? { groupBy: 'labels', teamId: filters.teams } : undefined)
  const teamUsedLabels = useMemo(() => new Set(teamIssueUsage?.filter(group => group.count > 0).map(group => group.value)), [teamIssueUsage])
  const { issues, projects, initiatives, labels, slaRules, triageRoutingRules } = data
  const usageById = useMemo(() => issueUsage ? new Map(issueUsage.map(group => [group.value, group.count]))
    : labelUsage({ issues, projects, initiatives }, resourceType), [issues, projects, initiatives, resourceType, issueUsage])
  const usage = (label: IssueLabel) => (issueUsage ? undefined : label.issueCount) ?? usageById.get(label.id) ?? 0
  const rulesById = useMemo(() => labelRuleUsage({ labels, slaRules, triageRoutingRules }), [labels, slaRules, triageRoutingRules])
  const rules = (label: IssueLabel) => rulesById.get(label.id)!
  const teamName = (label: IssueLabel) => isWorkspaceLabel(label) ? '' : data.teams.find(item => item.id === label.scope)?.name ?? ''

  const scopeIncluded = (scope?: string) => {
    const workspace = !scope || scope.toLowerCase() === 'workspace' || !teamIds.has(scope)
    if (team) return scope === team.id
    return workspace || (includeTeamLabels && (!filters.teams.length || filters.teams.includes(scope ?? '') || filters.teamOperator === 'isNot'))
  }
  const hiddenIds = useMemo(() => new Set([...deletedIds, ...pendingDeleteIds]), [deletedIds, pendingDeleteIds])
  const allGroups = useMemo(() => groupsForResource(data.labelGroups, resourceType).filter(group => !hiddenIds.has(group.id) && (team ? group.scope === team.id : !teamIds.has(group.scope ?? '') || canScopeTeams)), [data.labelGroups, resourceType, hiddenIds, team, teamIds, canScopeTeams])
  const groups = useRowInput(allGroups.filter(group => scopeIncluded(group.scope) && (display.showArchived || !group.archivedAt)))
  const groupIds = new Set(groups.map(group => group.id))
  const candidates = data.labels.filter(item => {
    if (hiddenIds.has(item.id) || hiddenIds.has(item.groupId ?? '')) return false
    if (labelResourceType(item) !== resourceType || !scopeIncluded(item.scope)) return false
    return display.showArchived || !item.archivedAt
  })
  const queryValue = query.trim().toLowerCase()
  const matches = (label: IssueLabel) => (!queryValue || label.name.toLowerCase().includes(queryValue) || (label.description ?? '').toLowerCase().includes(queryValue))
    && matchesLabelFilters(label, filters, {
      usage: usage(label),
      usedBySelectedTeam: teamIssueUsage ? teamUsedLabels.has(label.id) : undefined,
      teamUsage: () => labelTeamUsage(label, data),
    })
  const sortContext = { usage, rules: (label: IssueLabel) => rules(label).total, teamName }
  const compare = (left: IssueLabel, right: IssueLabel) => compareLabels(left, right, ordering, display.descending, sortContext)
  const groupAsLabel = (group: LabelGroup, children: IssueLabel[]): IssueLabel => ({
    id: group.id, name: group.name, color: group.color, description: group.description, scope: group.scope, createdAt: group.createdAt, archivedAt: group.archivedAt,
    issueCount: children.reduce((sum, label) => sum + usage(label), 0), lastAppliedAt: children.map(label => label.lastAppliedAt ?? '').sort().at(-1) || undefined,
  })
  const entries: Entry[] = []
  for (const group of groups) {
    const children = candidates.filter(label => label.groupId === group.id)
    const visible = children.filter(matches).sort(compare)
    const groupMatches = !filtering || (Boolean(queryValue) && !filters.teams.length && !filters.lastApplied && group.name.toLowerCase().includes(queryValue))
    if (visible.length || groupMatches) entries.push({ kind: 'group', group, labels: visible })
  }
  for (const label of candidates) if ((!label.groupId || !groupIds.has(label.groupId)) && matches(label)) entries.push({ kind: 'label', label })
  const entryLabel = (entry: Entry) => entry.kind === 'label' ? entry.label : groupAsLabel(entry.group, entry.labels)
  entries.sort((left, right) => compareLabels(entryLabel(left), entryLabel(right), ordering, display.descending, { ...sortContext, rules: label => groupIds.has(label.id) ? 0 : rules(label).total, usage: label => groupIds.has(label.id) ? label.issueCount ?? 0 : usage(label) }))
  const scopeOf = (entry: Entry) => { const scope = entry.kind === 'label' ? entry.label.scope : entry.group.scope; return !scope || !teamIds.has(scope) ? 'workspace' : scope }
  const sections: LabelSection[] = grouping === 'team'
    ? [{ id: 'workspace', label: t('Workspace') }, ...activeTeams.slice().sort((a, b) => a.name.localeCompare(b.name)).map(item => ({ id: item.id, label: item.name }))]
      .map(section => ({ ...section, entries: entries.filter(entry => scopeOf(entry) === section.id) }))
      .filter(section => section.entries.length > 0)
    : [{ id: 'all', entries }]
  const scopeCollapsed = (id: string) => filtering ? toggledScopes.includes(id) : id === 'workspace' ? toggledScopes.includes(id) : !toggledScopes.includes(id)
  const hasRows = entries.length > 0

  const run = async <T,>(action: () => Promise<T>, preferencesOnly = false): Promise<T | undefined> => {
    try { const result = await action(); if (preferencesOnly) refreshAfterConfirmedWrite(async () => refreshResourcePreferences(data.workspace.urlKey)); else refreshAfterConfirmedWrite(onReload); return result } catch (error) { toast.error(message(error)); return undefined }
  }
  const saveLabel = async (label: IssueLabel, input: Partial<IssueLabel>) => { await run(() => isWorkspaceLabel(label) ? updateWorkspaceLabel(label.id, input) : updateTeamLabel(label.scope!, label.id, input)) }
  const finishDeletion = (ids: string[], refresh: boolean) => {
    setDeletedIds(current => new Set([...current, ...ids]))
    setSelected(current => current.filter(id => !ids.includes(id)))
    const detail: IssueQueryInvalidation = { workspaceKey: data.workspace.urlKey, labelIds: ids }
    window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail }))
    // The acknowledged deletion is complete even if background reconciliation
    // is slow or unavailable. Keep the deleted rows hidden until it catches up.
    if (refresh) void onReload().catch(error => toast.error(message(error)))
  }
  const removeLabel = (label: IssueLabel) => isWorkspaceLabel(label) ? deleteWorkspaceLabel(label.id) : deleteTeamLabel(label.scope!, label.id)
  const deleteLabel = async (label: IssueLabel, refresh = true) => {
    await removeLabel(label)
    finishDeletion([label.id], refresh)
  }
  const removeGroup = (group: LabelGroup) => group.scope && teamIds.has(group.scope) ? deleteTeamLabelGroup(group.scope, group.id) : deleteLabelGroup(group.id)
  const deleteGroup = async (group: LabelGroup, refresh = true) => {
    await removeGroup(group)
    finishDeletion([group.id, ...data.labels.filter(label => label.groupId === group.id).map(label => label.id)], refresh)
  }
  const archiveLabel = (label: IssueLabel) => saveLabel(label, { archivedAt: label.archivedAt ? '' : nowISO() })
  const moveLabelToTeams = async (label: IssueLabel) => { await run(() => moveWorkspaceLabelToTeams(label.id)) }
  const moveGroupToTeams = async (group: LabelGroup) => { await run(() => moveWorkspaceLabelGroupToTeams(group.id)) }
  const createLabel = (input: NewLabelInput, groupId?: string, scope = team?.id) => scope
    ? createTeamLabel(scope, { ...input, color: input.color ?? '#5E6AD2', resourceType: resourceType === 'project' ? 'project' : 'issue', groupId })
    : createWorkspaceLabel({ ...input, resourceType, groupId })
  const convertLabelToGroup = async (label: IssueLabel) => {
    const done = await run(async () => {
      const session = currentWriteSession()
      const isCurrent = captureWriteScope()
      await createLabelGroup({ name: label.name, color: label.color, description: label.description, resourceType, scope: isWorkspaceLabel(label) ? undefined : label.scope })
      if (session.aborted) return false
      if (!isCurrent()) throw new Error(t('Group created. The original label was kept.'))
      await deleteLabel(label, false)
      return true
    })
    if (done) toast.success(t('Converted "{name}" to group').replace('{name}', () => label.name))
  }
  const convertGroupToLabel = async (group: LabelGroup) => {
    const scope = group.scope && teamIds.has(group.scope) ? group.scope : undefined
    const done = await run(async () => {
      const session = currentWriteSession()
      const isCurrent = captureWriteScope()
      await createLabel({ name: group.name, color: group.color, description: group.description ?? '' }, undefined, scope)
      if (session.aborted) return false
      if (!isCurrent()) throw new Error(t('Label created. The original group was kept.'))
      await deleteGroup(group, false)
      return true
    })
    if (done) toast.success(t('Converted "{name}" to label').replace('{name}', () => group.name))
  }
  const inheritedCount = team ? data.labels.filter(item => isWorkspaceLabel(item) && !item.archivedAt && labelResourceType(item) === resourceType).length : 0
  const noun = NOUNS[resourceType]
  const [collapsed, setCollapsed] = useState<string[]>([])
  const anchor = useRef<string>(undefined)
  const target = typeof window === 'undefined' ? '' : (window.location.search && new URLSearchParams(window.location.search).get('labelId')) || window.location.hash.slice(1)
  const revealed = useRef<string>(undefined)
  const closed = (id: string) => !filtering && collapsed.includes(id)
  const rows = sections.map(section => section.label && scopeCollapsed(section.id) ? [] : !groups.length ? section.entries : section.entries.flatMap<Entry>(entry => {
    if (entry.kind === 'label') return [entry]
    const list: Entry[] = creating?.groupId === entry.group.id ? [entry, { ...entry, creating: true }] : [entry]
    if (!closed(entry.group.id)) entry.labels.forEach((label, i) => list.push({ kind: 'label', label, treeLast: i === entry.labels.length - 1 }))
    return list
  }))
  const toggleSelected = (id: string, shift: boolean) => {
    let ids = [id]
    if (shift && anchor.current) {
      const order = rows.flat().filter(row => row.kind === 'label').map(entryKey)
      const a = order.indexOf(anchor.current), b = order.indexOf(id)
      if (a >= 0) ids = order.slice(Math.min(a, b), Math.max(a, b) + 1)
    }
    anchor.current = id
    setSelected(current => current.includes(id) ? current.filter(key => !ids.includes(key)) : [...new Set([...current, ...ids])])
  }
  const toggleGroupSelected = (group: LabelGroup, childIds: string[]) => setSelected(current => {
    const ids = [group.id, ...childIds]
    return current.includes(group.id) ? current.filter(id => !ids.includes(id)) : [...new Set([...current, ...ids])]
  })
  const nameCounts = useMemo(() => {
    const counts: Record<LabelResourceType, Map<string, number>> = { issue: new Map(), project: new Map(), initiative: new Map() }
    for (const label of data.labels) {
      const names = counts[labelResourceType(label)]
      const { name } = label
      names.set(name, (names.get(name) ?? 0) + 1)
    }
    return counts
  }, [data.labels])
  const href = (label: IssueLabel) => labelPath(data.workspace.urlKey, resourceType, label.name, label, nameCounts[resourceType])
  const context: RowContext = { data, resourceType, columns, usage, contextTeamId: team?.id }
  const cells = useRowInput({ data: { teams: data.teams, users: data.users, issues }, resourceType, columns, contextTeamId: team?.id })
  const now = useCurrentTimeMs()
  const reveal = useStableCallback((node: HTMLDivElement | null) => {
    if (node && revealed.current !== target) { revealed.current = target; node.querySelector<HTMLInputElement>('.domain-label-name input')?.focus() }
  })
  const actions = {
    toggle: useStableCallback(toggleSelected), save: useStableCallback(saveLabel),
    archive: useStableCallback(archiveLabel), move: useStableCallback(moveLabelToTeams),
    convert: useStableCallback(convertLabelToGroup), remove: useStableCallback(deleteLabel),
  }
  const renderEntry = (entry: Entry) => entry.kind === 'group'
    ? <GroupSectionRows
      key={entryKey(entry)}
      entry={entry}
      context={context}
      selected={selected}
      collapsed={closed(entry.group.id)}
      setCollapsed={value => setCollapsed(current => value ? [...current, entry.group.id] : current.filter(id => id !== entry.group.id))}
      onCancelCreate={() => setCreating(null)}
      onCreateInGroup={groupId => setCreating({ kind: 'label', groupId })}
      onCreateLabel={async (input, groupId) => Boolean(await run(() => createLabel(input, groupId, entry.group.scope && teamIds.has(entry.group.scope) ? entry.group.scope : team?.id)))}
      onToggleGroupSelected={toggleGroupSelected}
      onMoveGroupToTeams={moveGroupToTeams}
      onSaveGroup={async (group, input) => { await run(() => updateLabelGroup(group.id, input)) }}
      onArchiveGroup={async group => { await run(() => updateLabelGroup(group.id, { archivedAt: group.archivedAt ? '' : new Date().toISOString() })) }}
      onConvertGroup={convertGroupToLabel}
      onDeleteGroup={deleteGroup}
    />
    : <LabelRow
      key={entry.label.id}
      context={cells}
      label={entry.label}
      treeLast={entry.treeLast}
      reveal={entry.label.id === target ? reveal : undefined}
      selected={selected.includes(entry.label.id)}
      groups={groups}
      count={usage(entry.label)} href={href(entry.label)} rules={rules(entry.label)}
      now={entry.label.lastAppliedAt || entry.label.archivedAt ? now : undefined}
      actions={actions}
    />
  const selectedGroups = allGroups.filter(group => selected.includes(group.id))
  const selectedLabels = data.labels.filter(label => selected.includes(label.id))
  const mergeable = !selectedGroups.length && canMergeLabels(selectedLabels)
  const allArchived = selected.length > 0 && [...selectedGroups, ...selectedLabels].every(item => item.archivedAt)
  const bulk = async (action: 'favorite'|'archive'|'delete') => {
    const selectedGroupIds = new Set(selectedGroups.map(group => group.id))
    if (action === 'favorite') {
      const existing = new Set(data.favorites.filter(item => item.resourceType === 'label').map(item => item.resourceId))
      for (const id of selected.filter(id => !existing.has(id))) void toggleFavoriteFor(data, 'label', id, true)
    } else if (action === 'archive') {
      const archivedAt = allArchived ? '' : new Date().toISOString()
      await run(() => Promise.all([
        ...selectedGroups.map(group => updateLabelGroup(group.id, { archivedAt })),
        ...selectedLabels.filter(label => !selectedGroupIds.has(label.groupId ?? '')).map(label => isWorkspaceLabel(label) ? updateWorkspaceLabel(label.id, { archivedAt }) : updateTeamLabel(label.scope!, label.id, { archivedAt })),
      ]))
    } else {
      const targets = [
        ...selectedLabels.filter(label => !selectedGroupIds.has(label.groupId ?? '')).map(label => ({ id: label.id, remove: () => deleteLabel(label, false) })),
        ...selectedGroups.map(group => ({ id: group.id, remove: () => deleteGroup(group, false) })),
      ]
      setPendingDeleteIds(current => new Set([...current, ...targets.map(target => target.id)]))
      setSelected([])
      // Only confirmed deletions invalidate issue views. A refusal reveals the row again.
      let reportedFailure = false
      const results = await Promise.allSettled(targets.map(async ({ id, remove }) => {
        try {
          await remove()
        } catch (error) {
          if (!reportedFailure) toast.error(message(error))
          reportedFailure = true
          throw error
        } finally {
          setPendingDeleteIds(current => {
            const next = new Set(current)
            next.delete(id)
            return next
          })
        }
      }))
      if (results.some(result => result.status === 'fulfilled')) void onReload().catch(error => toast.error(message(error)))
      return
    }
    setSelected([])
  }
  const merge = async (labels: IssueLabel[]) => {
    const target = mergeTarget(labels, usage)
    const merged = await run(() => mergeLabels(target.id, labels.filter(label => label.id !== target.id).map(label => label.id)))
    if (!merged) return false
    finishDeletion(labels.filter(label => label.id !== target.id).map(label => label.id), false)
    toast.success(t('Labels merged'))
    return true
  }
  const startCreating = (kind: 'label'|'group') => { setCreating({ kind }); setSelected([]) }
  const columnLabel = (column: LabelColumn) => t(({ title: 'Name', description: 'Description', team: team ? 'Sub-team' : 'Team', rules: width >= 1024 ? 'Used in' : 'Rules', usage: resourceType === 'issue' ? 'Issues' : resourceType === 'project' ? 'Projects' : 'Initiatives', lastAppliedAt: 'Last applied', createdAt: 'Created', archivedAt: 'Archived' } as Record<LabelColumn, string>)[column])
  const sort = (column: LabelColumn) => setDisplay({ ...display, ordering: column, descending: column === ordering ? !display.descending : column === 'rules' || column === 'usage' || column === 'archivedAt' })

  return <TooltipProvider delayDuration={450} skipDelayDuration={400}><div className="domain-labels-page" data-i18n-ignore>
    <header className="settings-page-header domain-labels-header">
      <div><h1>{t(`${team ? 'Team ' + noun.one : noun.one.charAt(0).toUpperCase() + noun.one.slice(1)} labels`)}</h1></div>
      <div className="settings-header-actions">
        <button className="settings-action" onClick={() => startCreating('group')}>{t('New group')}</button>
        <button className="settings-action primary" onClick={() => startCreating('label')}>{t('New label')}</button>
      </div>
    </header>
    <div className="domain-labels-toolbar label-settings-toolbar">
      <div className="settings-list-toolbar domain-labels-search"><SearchGlyph/><input aria-label={t('Filter by name…')} placeholder={t('Filter by name…')} value={query} onChange={event => setQuery(event.target.value)}/></div>
      <span/>
      <LabelFilterMenu teams={canScopeTeams ? activeTeams : []} filters={filters} onChange={setFilters}/>
      <LabelDisplayOptions
        display={{ ...display, ordering }}
        columns={columns.map(id => ({ id, label: columnLabel(id) }))}
        canGroup={canScopeTeams}
        canShowTeamLabels={canScopeTeams}
        teamLabelsLabel={t('Show team labels')}
        onChange={setDisplay}
      />
    </div>
    <LabelFilterBar teams={activeTeams} filters={filters} onChange={setFilters}/>
    <section className="settings-section domain-labels-section"><div className="domain-labels-grid" style={{ '--label-columns': labelGridTemplate(columns, resourceType, width >= 1024), gridTemplateColumns: 'var(--label-columns)' } as React.CSSProperties}>
      {(hasRows || creating || team || (width >= 1024 && resourceType !== 'initiative')) && <div className="domain-labels-table-header">
        {columns.map(column => <LabelSortHeader key={column} column={column} label={columnLabel(column)} active={ordering === column} descending={display.descending} onSort={() => sort(column)}/>)}
      </div>}
      {creating?.kind === 'group' && (
        <InlineLabelRow kind="group" showDescription={columns.includes('description')} onCancel={() => setCreating(null)} onSave={async input => { const group = await run(() => createLabelGroup({ ...input, resourceType, scope: team?.id })); if (group) setCreating({ kind: 'label', groupId: group.id }); return Boolean(group) }}/>
      )}
      {creating?.kind === 'label' && !creating.groupId && (
        <InlineLabelRow kind="label" showDescription={columns.includes('description')} onCancel={() => setCreating(null)} onSave={async input => { const label = await run(() => createLabel(input)); if (label) setCreating(null); return Boolean(label) }}/>
      )}
      {sections.map((section, i) => <div className="domain-label-scope-block" key={section.id}>
        {section.label && <ScopeSectionHeader label={section.label} count={section.entries.length} collapsed={scopeCollapsed(section.id)} onToggle={() => setToggledScopes(current => current.includes(section.id) ? current.filter(id => id !== section.id) : [...current, section.id])}/>}
        <SettingsRows fillViewport items={rows[i]} itemKey={entryKey} height={44} target={target}>{renderEntry}</SettingsRows>
      </div>)}
      {!hasRows && !creating && (team && !filtering
        ? <div className="domain-labels-empty is-team"><span>{t(`This team doesn’t have any ${noun.one} labels yet`)}</span></div>
        : <LabelsEmptyState filtering={filtering}/>)}
      {team && !filtering && inheritedCount > 0 && <p className="domain-labels-inherited"><strong>{inheritedCount} {t(inheritedCount === 1 ? 'label' : 'labels')}</strong> {t('inherited from workspace')}</p>}
    </div></section>
    {selected.length > 0 && (
      <BulkLabelBar count={selected.length} archived={allArchived} canMerge={mergeable} onFavorite={() => void bulk('favorite')} onArchive={() => void bulk('archive')} onMerge={() => setMerging(selectedLabels)} onDelete={() => void bulk('delete')} onClear={() => setSelected([])}/>
    )}
    <MergeLabelsDialog labels={merging} resourceType={resourceType} usage={usage} onClose={() => setMerging(null)} onMerge={async labels => { if (await merge(labels)) { setMerging(null); setSelected([]) } }}/>
  </div></TooltipProvider>
}


function LabelSortHeader({ column, label, active, descending, onSort }: { column: LabelColumn; label: string; active: boolean; descending: boolean; onSort: () => void }) {
  const { locale } = useI18n()
  const state = active ? (locale === 'zh-CN' ? (descending ? '，降序' : '，升序') : `, sorted ${descending ? 'descending' : 'ascending'}`) : ''
  return <button data-sort={column} style={{ gridColumn: column }} aria-label={locale === 'zh-CN' ? `按${label}排序${state}` : `Order by ${label}${state}`} className={active ? 'active' : ''} onClick={onSort}><span>{label}</span><SortArrow className={!active ? 'is-unsorted' : descending ? 'descending' : 'ascending'}/></button>
}

function SortArrow({ className }: { className: string }) {
  return <svg aria-hidden="true" className={className} width="12" height="12" viewBox="0 0 16 16" fill="currentColor"><path d="M11.5361 10.2745C11.8024 10.0029 11.8249 9.56807 11.5762 9.26961C11.3275 8.97139 10.8961 8.91526 10.5811 9.12801L10.5195 9.17391L8.00001 11.2735L5.48048 9.17391L5.41895 9.12801C5.10388 8.91526 4.67252 8.97139 4.42384 9.26961C4.17512 9.56807 4.19758 10.0029 4.46387 10.2745L4.51954 10.3263L7.51954 12.8263C7.79767 13.058 8.20234 13.058 8.48048 12.8263L11.4805 10.3263L11.5361 10.2745Z"/><path d="M8.75 12.25C8.75 12.6642 8.41421 13 8 13C7.58579 13 7.25 12.6642 7.25 12.25L7.25 3.75C7.25 3.33579 7.58579 3 8 3C8.41421 3 8.75 3.33579 8.75 3.75V12.25Z"/></svg>
}

function GroupSectionRows({ entry, context, selected, collapsed, setCollapsed, onCancelCreate, onCreateInGroup, onCreateLabel, onToggleGroupSelected, onMoveGroupToTeams, onSaveGroup, onArchiveGroup, onConvertGroup, onDeleteGroup }: {
  entry: Extract<Entry, { kind: 'group' }>; context: RowContext; selected: string[]; collapsed: boolean; setCollapsed: (collapsed: boolean) => void;
  onCancelCreate: () => void; onCreateInGroup: (groupId: string) => void; onCreateLabel: (input: NewLabelInput, groupId: string) => Promise<boolean>; onToggleGroupSelected: (group: LabelGroup, childIds: string[]) => void;
  onMoveGroupToTeams?: (group: LabelGroup) => Promise<void>; onSaveGroup: (group: LabelGroup, input: Partial<LabelGroup>) => Promise<void>; onArchiveGroup: (group: LabelGroup) => Promise<void>; onConvertGroup: (group: LabelGroup) => Promise<void>; onDeleteGroup: (group: LabelGroup) => Promise<void>;
}) {
  const { group, labels } = entry
  if (entry.creating) return <InlineLabelRow kind="label" grouped treeLast={!labels.length} continuous showDescription={context.columns.includes('description')} onCancel={onCancelCreate} onSave={input => onCreateLabel(input, group.id)}/>
  return <GroupRow group={group} context={context} labels={labels} collapsed={collapsed} selected={selected.includes(group.id)} onToggleCollapsed={labels.length ? () => setCollapsed(!collapsed) : undefined} onToggleSelected={() => onToggleGroupSelected(group, labels.map(label => label.id))} onCreateLabel={() => { setCollapsed(false); onCreateInGroup(group.id) }} onSave={input => onSaveGroup(group, input)} onMoveToTeams={onMoveGroupToTeams && context.resourceType === 'issue' && (!group.scope || group.scope.toLowerCase() === 'workspace') ? () => onMoveGroupToTeams(group) : undefined} onArchive={() => onArchiveGroup(group)} onConvert={() => onConvertGroup(group)} onDelete={() => onDeleteGroup(group)}/>
}

interface NewLabelInput { name: string; description: string; color: string }
function InlineLabelRow({ kind, grouped = false, treeLast = false, continuous = false, showDescription = true, onCancel, onSave }: { kind: 'label'|'group'; grouped?: boolean; treeLast?:boolean; continuous?: boolean; showDescription?: boolean; onCancel: () => void; onSave: (input: NewLabelInput) => Promise<boolean> }) {
  const { t } = useI18n()
  const formRef = useRef<HTMLFormElement>(null)
  const savingRef = useRef(false)
  const [name, setName] = useState(''); const [description, setDescription] = useState(''); const [color, setColor] = useState(kind === 'group' ? '#8b8d98' : '#5E6AD2')
  const submit = async () => {
    if (savingRef.current || !name.trim()) return
    savingRef.current = true
    try {
      const saved = await onSave({ name: name.trim(), description, color })
      if (saved && continuous) { setName(''); setDescription('') }
    } finally { savingRef.current = false }
  }
  const saveWhenFocusLeaves = () => requestAnimationFrame(() => {
    const active = document.activeElement
    if (active instanceof Element && (formRef.current?.contains(active) || active.closest('.domain-label-color-popover'))) return
    void submit()
  })
  useEffect(() => {
    const saveOnOutsidePointer = (event: PointerEvent) => {
      const target = event.target
      if (!(target instanceof Element) || formRef.current?.contains(target) || target.closest('.domain-label-color-popover')) return
      void submit()
    }
    document.addEventListener('pointerdown', saveOnOutsidePointer, true)
    return () => document.removeEventListener('pointerdown', saveOnOutsidePointer, true)
  })
  return <form ref={formRef} className={`domain-labels-row is-editing${kind === 'group' ? ' is-group' : ''}${grouped ? ' is-nested' : ''}`} onBlur={saveWhenFocusLeaves} onSubmit={event => { event.preventDefault(); void submit() }} onKeyDown={event => { if (event.key === 'Escape') { event.preventDefault(); onCancel() } else if (event.key === 'Enter') { event.preventDefault(); void submit() } }}>
    <span className="domain-label-indent"/>
    <div className={`domain-label-name${kind === 'group' ? ' is-group-name' : ''}`}>{grouped&&<GroupTreeBranch last={treeLast}/>}{kind === 'group' && <span className="domain-label-group-chevron is-placeholder"/>}<LabelColorPicker color={color} kind={kind} label={t(kind === 'group' ? 'Choose group color' : 'Choose label color')} onChange={setColor}/><input autoFocus placeholder={t(kind === 'group' ? 'Group name' : 'Label name')} value={name} onChange={event => setName(event.target.value)}/></div>
    {showDescription && <input className="domain-label-description" aria-label={t(kind === 'group' ? 'Group description' : 'Label description')} disabled={!name.trim()} placeholder={t('Add label description…')} value={description} onChange={event => setDescription(event.target.value)}/>}
  </form>
}

/** Value cells after Name and Description, placed on the named grid columns. */
function ValueCells({ context, label, href, usage, rules, teamUsage, lastAppliedAt }: { context: CellContext; href?: string; label: IssueLabel | LabelGroup; usage: number; rules?: LabelRuleUsage; teamUsage?: () => Map<string, number>; lastAppliedAt?: string }) {
  const { locale, t } = useI18n()
  const { data, resourceType, columns } = context
  const created = label.createdAt
  const creatorId = 'creatorId' in label ? label.creatorId : undefined
  const creator = creatorId ? data.users.find(user => user.id === creatorId) : undefined
  const team = label.scope && data.teams.find(item => item.id === label.scope)
  const cells: ReactNode[] = []
  for (const column of columns) {
    if (column === 'title' || column === 'description') continue
    let content: ReactNode = null
    if (column === 'team') content = team && team.id !== context.contextTeamId ? <span data-i18n-ignore>{team.name}</span> : null
    else if (column === 'rules') content = rules && rules.total > 0 ? <RulesCount rules={rules} data={data}/> : null
    else if (column === 'usage') content = usage > 0 ? !href ? <span className="label-settings-usage is-static">{usage}</span> : <UsageCount count={usage} href={href} resourceType={resourceType} data={data} teamUsage={teamUsage}/> : null
    else if (column === 'lastAppliedAt') content = lastAppliedAt ? <DateCell value={lastAppliedAt} relative title={t('Last applied on {date}').replace('{date}', () => longDate(lastAppliedAt, locale))}/> : null
    else if (column === 'createdAt') content = created ? <DateCell value={created} title={creator ? t('Created by {name}').replace('{name}', () => creator.name) : t('Created {date}').replace('{date}', () => longDate(created, locale))}/> : null
    else if (column === 'archivedAt') content = label.archivedAt ? <DateCell value={label.archivedAt} relative title={t('Archived on {date}').replace('{date}', asIs(longDate(label.archivedAt, locale)))}/> : null
    cells.push(<span key={column} className="label-settings-cell" style={{ gridColumn: column }}>{content}</span>)
  }
  return <>{cells}</>
}

function DateCell({ value, relative = false, title }: { value: string; relative?: boolean; title: string }) {
  const { locale } = useI18n()
  return <FlowTooltip label={title}><span>{relative ? relativeDate(value, locale) : shortDate(value, locale)}</span></FlowTooltip>
}

function UsageCount({ count, href, resourceType, data, teamUsage }: { count: number; href: string; resourceType: LabelResourceType; data: CellContext['data']; teamUsage?: () => Map<string, number> }) {
  const { locale, t } = useI18n()
  const teams = resourceType === 'issue' && teamUsage ? [...teamUsage().entries()].map(([id, value]) => ({ team: data.teams.find(item => item.id === id), value })).filter(item => item.team) : []
  const noun = NOUNS[resourceType]
  const card = teams.length
    ? <div className="label-settings-usage-card" data-i18n-ignore>
      <strong>{(teams.length === 1 ? t('Used by {count} team') : t('Used by {count} teams')).replace('{count}', () => String(teams.length))}</strong>
      {teams.slice(0, 3).map(({ team, value }) => <AppLink key={team!.id} href={href}><TeamIcon team={team} size={14}/><span>{team!.name}</span><em>{value}</em></AppLink>)}
      {teams.length > 3 && <strong>{t('+ {count} more').replace('{count}', () => String(teams.length - 3))}</strong>}
    </div>
    : <span>{locale === 'zh-CN' ? `${count} 个${noun.zh}` : `${count} ${count === 1 ? noun.one : noun.many}`}</span>
  return <FlowTooltip side="top" contentClassName="flow-tooltip-content--title label-settings-usage-tooltip" label={card}><AppLink className="label-settings-usage" href={href} aria-label={locale === 'zh-CN' ? `查看 ${count} 个带此标签的${noun.zh}` : `View ${count} labeled ${count === 1 ? noun.one : noun.many}`}>{count}</AppLink></FlowTooltip>
}

function RulesCount({ rules, data }: { rules: LabelRuleUsage; data: CellContext['data'] }) {
  const { t } = useI18n()
  const card = <div className="label-settings-usage-card" data-i18n-ignore>
    {rules.sla > 0 && <><strong>{t('Workspace')}</strong><span>{t('SLA rules')} · {rules.sla}</span></>}
    {rules.triage.length > 0 && <><strong>{t('Team triage rules')}</strong>{rules.triage.map(([teamId, value]) => { const team = data.teams.find(item => item.id === teamId); return <span key={teamId}>{team?.name ?? teamId} · {value}</span> })}</>}
  </div>
  return <FlowTooltip side="top" contentClassName="flow-tooltip-content--title label-settings-usage-tooltip" label={card}><span className="label-settings-usage">{rules.total}</span></FlowTooltip>
}

function GroupRow({ group, context, labels, collapsed = false, selected, onToggleCollapsed, onToggleSelected, onCreateLabel, onSave, onMoveToTeams, onArchive, onConvert, onDelete }: { group: LabelGroup; context: RowContext; labels: IssueLabel[]; collapsed?: boolean; selected: boolean; onToggleCollapsed?: () => void; onToggleSelected: () => void; onCreateLabel?: () => void; onSave?: (input: Partial<LabelGroup>) => Promise<void>; onMoveToTeams?: () => Promise<void>; onArchive: () => Promise<void>; onConvert?: () => Promise<void>; onDelete: () => Promise<void> }) {
  const { locale, t } = useI18n()
  const [editing, setEditing] = useState<'name'|'description'|null>(null)
  const [confirm, setConfirm] = useState<'archive'|'delete'|null>(null)
  const children = context.data.labels.filter(label => label.groupId === group.id)
  const usage = labels.reduce((sum, label) => sum + context.usage(label), 0)
  const lastApplied = labels.map(label => label.lastAppliedAt ?? '').sort().at(-1) || undefined
  const actionLabel = (action: 'expand'|'collapse'|'color') => locale === 'zh-CN' ? `${action === 'expand' ? '展开' : action === 'collapse' ? '收起' : '选择颜色'} ${group.name}` : `${action === 'expand' ? 'Expand' : action === 'collapse' ? 'Collapse' : 'Choose'} ${group.name}${action === 'color' ? ' color' : ''}`
  return <><div className={`domain-labels-row is-group${group.archivedAt ? ' is-archived' : ''}${selected ? ' is-selected' : ''}`}>
    <SelectionCell kind="group" selected={selected} onToggle={onToggleSelected}/>
    <div className="domain-label-name is-group-name">{onToggleCollapsed ? <button aria-label={actionLabel(collapsed ? 'expand' : 'collapse')} className="domain-label-group-chevron" onClick={onToggleCollapsed} type="button">{collapsed ? <ChevronRight/> : <ChevronDown/>}</button> : <span className="domain-label-group-chevron is-placeholder"/>}<LabelColorPicker color={group.color} disabled={Boolean(group.archivedAt)} kind="group" label={actionLabel('color')} onChange={color => onSave?.({ color })}/><LabelEditableText value={group.name} field={t('Name')} editing={editing === 'name'} archived={Boolean(group.archivedAt)} onEdit={() => setEditing('name')} onCancel={() => setEditing(null)} onSave={async value => { await onSave?.({ name: value }); setEditing(null) }}/></div>
    {context.columns.includes('description') && <EditableDescription value={group.description ?? ''} editing={editing === 'description'} archived={Boolean(group.archivedAt)} onEdit={() => setEditing('description')} onCancel={() => setEditing(null)} onSave={async value => { await onSave?.({ description: value }); setEditing(null) }}/>}
    <ValueCells context={context} label={group} usage={usage} lastAppliedAt={lastApplied}/>
    <GroupRowMenu group={group} workspaceSlug={context.data.workspace.urlKey} resourceType={context.resourceType} usage={usage} canConvert={!children.length && Boolean(onConvert)} onEdit={() => setEditing('name')} onCreateLabel={onCreateLabel} onMoveToTeams={usage > 0 ? onMoveToTeams : undefined} onArchive={async () => { if (group.archivedAt || usage === 0) await onArchive(); else setConfirm('archive') }} onGroupType={multiSelect => void onSave?.({ multiSelect })} onConvert={() => void onConvert?.()} onDelete={async () => setConfirm('delete')}/>
  </div><LabelConfirmDialog kind="group" action={confirm} name={group.name} archived={Boolean(group.archivedAt)} resourceType={context.resourceType} usage={usage} onArchive={onArchive} onClose={() => setConfirm(null)} onConfirm={async () => { if (confirm === 'archive') await onArchive(); else await onDelete(); setConfirm(null) }}/></>
}

const LabelRow = memo(function LabelRow({ reveal, context, label, treeLast, selected, groups, count, href, rules, actions }: {
  reveal?: React.RefCallback<HTMLDivElement>; context: CellContext; label: IssueLabel; treeLast?: boolean
  selected: boolean; groups: LabelGroup[]; count: number; href: string; now?: number; rules: LabelRuleUsage
  actions: {
    toggle: (id: string, shift: boolean) => void
    save: (label: IssueLabel, input: Partial<IssueLabel>) => Promise<void>
  } & Record<'archive' | 'move' | 'convert' | 'remove', (label: IssueLabel) => Promise<void>>
}) {
  const grouped = treeLast !== undefined
  const onSave = (input: Partial<IssueLabel>) => actions.save(label, input)
  const onArchive = () => actions.archive(label)
  const { locale, t } = useI18n()
  const { data, resourceType } = context
  const [editing, setEditing] = useState<'name'|'description'|null>(null)
  const [confirm, setConfirm] = useState<'archive'|'delete'|null>(null)
  const colorLabel = locale === 'zh-CN' ? `选择 ${label.name} 的颜色` : `Choose ${label.name} color`
  const archive = async () => {
    if (label.archivedAt) { await onArchive(); return }
    if (count > 0 || rules.total > 0) { setConfirm('archive'); return }
    await onArchive()
    toast.success(t('Label archived'), { description: t('"{name}" has been archived').replace('{name}', () => label.name) })
  }
  return <><div ref={reveal} data-testid="domain-label-row" className={`domain-labels-row${grouped ? ' is-nested' : ''}${label.archivedAt ? ' is-archived' : ''}${selected ? ' is-selected' : ''}`}>
    <SelectionCell kind="label" selected={selected} onToggle={shift => actions.toggle(label.id, shift)}/>
    <div className="domain-label-name">{grouped && <GroupTreeBranch last={treeLast}/>}<LabelColorPicker color={label.color} disabled={Boolean(label.archivedAt)} kind="label" label={colorLabel} onChange={color => onSave({ color })}/><LabelEditableText value={label.name} field={t('Name')} editing={editing === 'name'} archived={Boolean(label.archivedAt)} onEdit={() => setEditing('name')} onCancel={() => setEditing(null)} onSave={async value => { await onSave({ name: value }); setEditing(null) }}/></div>
    {context.columns.includes('description') && <EditableDescription value={label.description ?? ''} editing={editing === 'description'} archived={Boolean(label.archivedAt)} onEdit={() => setEditing('description')} onCancel={() => setEditing(null)} onSave={async value => { await onSave({ description: value }); setEditing(null) }}/>}
    <ValueCells context={context} label={label} href={href} usage={count} rules={rules} teamUsage={() => labelTeamUsage(label, data)} lastAppliedAt={label.lastAppliedAt}/>
    <LabelRowMenu
      label={label}
      groups={groups}
      href={count > 0 ? href : undefined}
      resourceType={resourceType}
      onEdit={() => setEditing('name')}
      onGroup={groupId => onSave({ groupId })}
      onArchive={() => void archive()}
      onMoveToTeams={resourceType === 'issue' && isWorkspaceLabel(label) && count > 0 ? () => actions.move(label) : undefined}
      onConvert={!label.groupId && !label.archivedAt && count === 0 && rules.total === 0 ? () => actions.convert(label) : undefined}
      onDelete={async () => setConfirm('delete')}
    />
  </div><LabelConfirmDialog kind="label" action={confirm} name={label.name} archived={Boolean(label.archivedAt)} resourceType={resourceType} usage={count} onArchive={onArchive} onClose={() => setConfirm(null)} onConfirm={async () => { if (confirm === 'archive') await onArchive(); else await actions.remove(label); setConfirm(null) }}/></>
}, sameJsonValue)

function GroupTreeBranch({last}:{last:boolean}){return <span aria-hidden="true" className={`domain-label-tree-branch${last?' is-last':''}`}/>}

function LabelColorPicker({ color, disabled = false, kind, label, onChange }: { color: string; disabled?: boolean; kind: 'group'|'label'; label: string; onChange: (color: string) => void | Promise<void> }) {
  return <Popover.Root><Popover.Trigger asChild><button aria-label={label} className="domain-label-color" data-kind={kind} disabled={disabled} type="button">{kind === 'group' ? <PaletteMark color={color}/> : <i style={{ background: color }}/>}</button></Popover.Trigger><Popover.Portal><Popover.Content data-flow-motion="floating" data-i18n-ignore align="center" className="csp-popover" collisionPadding={8} onCloseAutoFocus={event => event.preventDefault()} side="bottom" sideOffset={2}><ColorSwatchPicker color={color} framed onChange={next => { if (next !== color.toLowerCase()) void onChange(next) }}/></Popover.Content></Popover.Portal></Popover.Root>
}

function PaletteMark({ color }: { color: string }) { return <svg aria-hidden="true" fill={color} viewBox="0 0 16 16"><path clipRule="evenodd" d="M7.95 6A1.75 1.75 0 1 0 7.95 2.5 1.75 1.75 0 0 0 7.95 6ZM4.45 9.5A1.75 1.75 0 1 0 4.45 6a1.75 1.75 0 0 0 0 3.5ZM7.95 13a1.75 1.75 0 1 0 0-3.5 1.75 1.75 0 0 0 0 3.5Zm5.25-5.25a1.75 1.75 0 1 1-3.5 0 1.75 1.75 0 0 1 3.5 0Z" fillRule="evenodd"/></svg> }

function SelectionCell({ kind, selected, onToggle }: { kind: 'label'|'group'; selected: boolean; onToggle: (shift: boolean) => void }) { const { t } = useI18n(); return <label className="domain-label-indent domain-label-select"><input type="checkbox" aria-label={t(kind === 'group' ? 'Select group' : 'Select label')} checked={selected} onChange={event => onToggle((event.nativeEvent as MouseEvent).shiftKey)}/></label> }

function restoreLabelFocus(row: Element, cancel = false) {
  const trigger = row.querySelector<HTMLButtonElement>('.domain-label-menu-button')
  const filter = row.closest('.domain-labels-page')?.querySelector<HTMLInputElement>('.domain-labels-search input')
  requestAnimationFrame(() => {
    if (document.activeElement !== document.body) return
    if (!row.isConnected) filter?.focus({ preventScroll: true })
    else if (cancel) trigger?.focus({ preventScroll: true })
  })
}

function watchLabelTrigger(button: HTMLButtonElement | null, pendingEdit?: { current: boolean }) {
  if (!button) return
  return () => {
    const row = button.closest('.domain-labels-row')
    if (row && (pendingEdit?.current || button.ariaExpanded === 'true' || row.querySelector('.is-editing'))) restoreLabelFocus(row)
  }
}

function LabelEditableText({ value, field, editing, archived, onEdit, onCancel, onSave }: { value: string; field: string; editing: boolean; archived: boolean; onEdit: () => void; onCancel: () => void; onSave: (value: string) => Promise<void> }) {
  const [draft, setDraft] = useServerDraft(value)
  const inputRef=useRef<HTMLInputElement>(null)
  if (!editing && draft !== value) setDraft(value)
  useEffect(()=>{if(editing){inputRef.current?.focus();inputRef.current?.select()}},[editing])
  if (!editing) return <div className="domain-label-inline-input domain-label-name-input"><input aria-label={value} readOnly value={value} disabled={archived} onFocus={()=>{if(!archived)onEdit()}} onClick={()=>{if(!archived)onEdit()}}/><span data-testid="domain-label-name">{value}</span></div>
  return <input ref={inputRef} className="domain-label-inline-input domain-label-name-input is-editing" aria-label={`Edit ${field}`} value={draft} onChange={event=>setDraft(event.target.value)} onBlur={()=>{const next=draft.trim();if(next&&next!==value)void onSave(next);else onCancel()}} onKeyDown={event => {
    if (event.key === 'Enter') event.currentTarget.blur()
    if (event.key !== 'Escape') return
    event.preventDefault()
    const row = event.currentTarget.closest('.domain-labels-row')
    if (row) restoreLabelFocus(row, true)
    setDraft(value)
    onCancel()
  }}/>
}

function EditableDescription({ value, editing, archived, onEdit, onCancel, onSave }: { value: string; editing: boolean; archived: boolean; onEdit: () => void; onCancel: () => void; onSave: (value: string) => Promise<void> }) {
  const { t } = useI18n()
  const [draft, setDraft] = useServerDraft(value)
  const editorRef = useRef<HTMLTextAreaElement>(null)
  if (!editing && draft !== value) setDraft(value)
  useEffect(() => { if (editing) { editorRef.current?.focus(); editorRef.current?.select() } }, [editing])
  if (editing) return <textarea ref={editorRef} rows={1} className="domain-label-description domain-label-description-editor" aria-label={t('Edit description')} placeholder={t('Add label description…')} value={draft} onChange={event => setDraft(event.target.value.replace(/[\r\n]+/g, ' '))} onBlur={() => { if (draft !== value) void onSave(draft); else onCancel() }} onKeyDown={event => { if (event.key === 'Enter') { event.preventDefault(); event.currentTarget.blur() } if (event.key === 'Escape') { event.preventDefault(); setDraft(value); onCancel(); requestAnimationFrame(() => editorRef.current?.blur()) } }}/>
  return <button type="button" tabIndex={-1} className={`domain-label-description domain-label-description-button${value ? '' : ' is-empty'}`} disabled={archived} onClick={onEdit}>{value || t('Add label description…')}</button>
}

function MenuShell({ label, kind, children, pendingEdit, onCloseAutoFocus }: { pendingEdit?: { current: boolean }; onCloseAutoFocus?: (event: Event) => void; label: string; kind: 'group'|'label'|'bulk'; children: ReactNode }) {
  const { locale } = useI18n()
  const watchTrigger = useStableCallback((button: HTMLButtonElement | null) => watchLabelTrigger(button, pendingEdit))
  return <DropdownMenu><DropdownMenuTrigger asChild><button ref={watchTrigger} className="domain-label-menu-button" aria-label={locale === 'zh-CN' ? `打开 ${label} 菜单` : `Open ${label} menu`}><MenuDotsGlyph/></button></DropdownMenuTrigger><DropdownMenuContent onCloseAutoFocus={onCloseAutoFocus} data-i18n-ignore className={`domain-label-row-menu is-${kind}-menu`} align="end" sideOffset={4}>{children}</DropdownMenuContent></DropdownMenu>
}

function GroupRowMenu({ group, workspaceSlug, resourceType, usage, canConvert, onEdit, onCreateLabel, onMoveToTeams, onArchive, onGroupType, onConvert, onDelete }: { group: LabelGroup; workspaceSlug: string; resourceType: LabelResourceType; usage: number; canConvert: boolean; onEdit: () => void; onCreateLabel?: () => void; onMoveToTeams?: () => Promise<void>; onArchive: () => Promise<void>; onGroupType: (multiSelect: boolean) => void; onConvert: () => void; onDelete: () => Promise<void> }) {
  const { locale, t } = useI18n()
  const [moveOpen, setMoveOpen] = useState(false)
  const [moving, setMoving] = useState(false)
  const move = async () => { if (!onMoveToTeams) return; setMoving(true); try { await onMoveToTeams(); setMoveOpen(false) } finally { setMoving(false) } }
  const viewLabel = resourceType === 'project' ? 'View labeled projects' : resourceType === 'initiative' ? 'View labeled initiatives' : 'View labeled issues'
  return <><MenuShell kind="group" label={group.name}>{group.archivedAt ? <><DropdownMenuItem onSelect={() => void onArchive()}><MenuIcon name="restore"/><span>{t('Restore')}</span></DropdownMenuItem><DropdownMenuItem className="danger-item" onSelect={() => void onDelete()}><MenuIcon name="delete"/><span>{t('Delete')}</span></DropdownMenuItem></> : <>
    <DropdownMenuItem onSelect={onEdit}><MenuIcon name="edit"/><span>{t('Edit label name…')}</span><MenuShortcut>E</MenuShortcut></DropdownMenuItem>
    <DropdownMenuItem onSelect={onCreateLabel}><MenuIcon name="add"/><span>{t('Add label to group')}</span></DropdownMenuItem>
    {onMoveToTeams && <DropdownMenuItem onSelect={() => setMoveOpen(true)}><MenuIcon name="teams"/><span>{t('Move to teams')}</span></DropdownMenuItem>}
    {/* Group type: single-select groups allow one of their labels per item, multi-select groups several. */}
    <DropdownMenuSub><DropdownMenuSubTrigger><MenuIcon name="grouptype"/><span>{t('Group type')}</span></DropdownMenuSubTrigger><DropdownMenuSubContent data-i18n-ignore className="domain-label-group-submenu domain-label-group-type-submenu" sideOffset={4} alignOffset={-7}>
      {([false, true] as const).map(multiSelect => <DropdownMenuItem key={String(multiSelect)} className="domain-label-group-type-option" aria-checked={Boolean(group.multiSelect) === multiSelect} onSelect={() => { if (Boolean(group.multiSelect) !== multiSelect) onGroupType(multiSelect) }}><span>{t(multiSelect ? 'Multi-select' : 'Single-select')}</span>{Boolean(group.multiSelect) === multiSelect && <MenuCheckGlyph/>}</DropdownMenuItem>)}
    </DropdownMenuSubContent></DropdownMenuSub>
    {canConvert && <DropdownMenuItem onSelect={onConvert}><MenuIcon name="label"/><span>{t('Convert to label')}</span></DropdownMenuItem>}
    {usage > 0 && <><DropdownMenuSeparator/><DropdownMenuItem asChild><AppLink href={labelGroupPath(workspaceSlug, resourceType, group.id)}><MenuIcon name="view"/><span>{t(viewLabel)}</span></AppLink></DropdownMenuItem></>}
    <DropdownMenuSeparator/>
    <DropdownMenuItem onSelect={() => void onArchive()}><MenuIcon name="archive"/><span>{t('Archive')}</span></DropdownMenuItem>
    <DropdownMenuItem className="danger-item" onSelect={() => void onDelete()}><MenuIcon name="delete"/><span>{t('Delete')}</span></DropdownMenuItem>
  </>}</MenuShell><Dialog open={moveOpen} onOpenChange={setMoveOpen}><DialogContent data-i18n-ignore className="domain-label-move-dialog"><DialogTitle>{locale === 'zh-CN' ? <>将“<strong>{group.name}</strong>”移动到团队？</> : <>Move <strong>"{group.name}"</strong> to teams?</>}</DialogTitle><p>{t('This label will be moved to each team that uses it and will no longer be available for the whole workspace.')}</p><p>{t('This action cannot be undone.')}</p><footer><button disabled={moving} onClick={() => setMoveOpen(false)}>{t('Cancel')}</button><button className="primary" disabled={moving} onClick={() => void move()}>{t(moving ? 'Moving…' : 'Move label')}</button></footer></DialogContent></Dialog></>
}

function LabelRowMenu({ label, groups, href, resourceType, onEdit, onGroup, onArchive, onMoveToTeams, onConvert, onDelete }: { label: IssueLabel; groups: LabelGroup[]; href?: string; resourceType: LabelResourceType; onEdit: () => void; onGroup: (groupId: string) => Promise<void>; onArchive: () => void; onMoveToTeams?: () => Promise<void>; onConvert?: () => Promise<void>; onDelete: () => Promise<void> }) {
  const { locale, t } = useI18n()
  const [moveOpen, setMoveOpen] = useState(false)
  const [moving, setMoving] = useState(false)
  const editOnClose = useRef(false)
  const finishClose = (event: Event) => {
    if (!editOnClose.current) return
    editOnClose.current = false
    event.preventDefault()
    onEdit()
  }
  const groupOptions = labelGroupOptions(label, groups)
  const canMoveToGroup = Boolean(label.groupId) || groupOptions.length > 0
  const move = async () => { if (!onMoveToTeams) return; setMoving(true); try { await onMoveToTeams(); setMoveOpen(false) } finally { setMoving(false) } }
  const viewLabel = resourceType === 'project' ? 'View labeled projects' : resourceType === 'initiative' ? 'View labeled initiatives' : 'View labeled issues'
  return <><MenuShell kind="label" label={label.name} pendingEdit={editOnClose} onCloseAutoFocus={finishClose}>{label.archivedAt ? <><DropdownMenuItem onSelect={onArchive}><MenuIcon name="restore"/><span>{t('Restore')}</span></DropdownMenuItem><DropdownMenuItem className="danger-item" onSelect={() => void onDelete()}><MenuIcon name="delete"/><span>{t('Delete')}</span></DropdownMenuItem></> : <>
    <DropdownMenuItem onSelect={() => { editOnClose.current = true }}><MenuIcon name="edit"/><span>{t('Edit label name')}</span><MenuShortcut>E</MenuShortcut></DropdownMenuItem>
    {canMoveToGroup && <DropdownMenuSub><DropdownMenuSubTrigger><MenuIcon name="move"/><span>{t(label.groupId ? 'Change group' : 'Move to group…')}</span></DropdownMenuSubTrigger><DropdownMenuSubContent data-i18n-ignore className="domain-label-group-submenu" sideOffset={4}>{label.groupId && <DropdownMenuItem onSelect={() => void onGroup('')}><span>{t('Remove from group')}</span></DropdownMenuItem>}{label.groupId && groupOptions.length > 0 && <DropdownMenuSeparator/>}{groupOptions.map(group => <DropdownMenuItem key={group.id} onSelect={() => void onGroup(group.id)}><PaletteMark color={group.color}/><span>{group.name}</span></DropdownMenuItem>)}</DropdownMenuSubContent></DropdownMenuSub>}
    {onConvert && <DropdownMenuItem onSelect={() => void onConvert()}><MenuIcon name="group"/><span>{t('Convert to label group')}</span></DropdownMenuItem>}
    {onMoveToTeams && <DropdownMenuItem onSelect={() => setMoveOpen(true)}><MenuIcon name="teams"/><span>{t('Move to teams…')}</span></DropdownMenuItem>}
    {href && <><DropdownMenuSeparator/><DropdownMenuItem asChild><AppLink href={href}><MenuIcon name="view"/><span>{t(viewLabel)}</span></AppLink></DropdownMenuItem></>}
    <DropdownMenuSeparator/>
    <DropdownMenuItem onSelect={onArchive}><MenuIcon name="archive"/><span>{t('Archive…')}</span></DropdownMenuItem>
    <DropdownMenuItem className="danger-item" onSelect={() => void onDelete()}><MenuIcon name="delete"/><span>{t('Delete')}</span></DropdownMenuItem>
  </>}</MenuShell><Dialog open={moveOpen} onOpenChange={setMoveOpen}><DialogContent data-i18n-ignore className="domain-label-move-dialog"><DialogTitle>{locale === 'zh-CN' ? <>将“<strong>{label.name}</strong>”移动到团队？</> : <>Move <strong>"{label.name}"</strong> to teams?</>}</DialogTitle><p>{t('This label will be moved to each team that uses it and will no longer be available for the whole workspace.')}</p><p>{t('This action cannot be undone.')}</p><footer><button disabled={moving} onClick={() => setMoveOpen(false)}>{t('Cancel')}</button><button className="primary" disabled={moving} onClick={() => void move()}>{t(moving ? 'Moving…' : 'Move label')}</button></footer></DialogContent></Dialog></>
}

function labelGroupOptions(label: IssueLabel, groups: LabelGroup[]) {
  const resource = labelResourceType(label)
  const scope = isWorkspaceLabel(label) ? 'workspace' : label.scope
  return groups.filter(group => {
    if (group.id === label.groupId || group.archivedAt || group.resourceType !== resource) return false
    const groupScope = !group.scope || group.scope.toLowerCase() === 'workspace' ? 'workspace' : group.scope
    return groupScope === scope
  })
}

function LabelConfirmDialog({kind,action,name,archived,resourceType,usage,onArchive,onClose,onConfirm}:{kind:'label'|'group';action:'archive'|'delete'|null;name:string;archived:boolean;resourceType:LabelResourceType;usage:number;onArchive:()=>void|Promise<void>;onClose:()=>void;onConfirm:()=>Promise<void>}){
  const{locale,t}=useI18n(),[busy,setBusy]=useState(false)
  const verb=action==='archive'?'Archive':'Delete'
  const noun=NOUNS[resourceType]
  const plural=usage===1?noun.one:noun.many
  const title=locale==='zh-CN'
    ? action==='delete'&&kind==='group'?<>删除分组“<strong>{name}</strong>”？</>:<>{t(verb)}“<strong>{name}</strong>”？</>
    : action==='delete'&&kind==='group'?<>Delete the group <strong>"{name}"</strong>?</>:<>{verb} <strong>"{name}"</strong>?</>
  const archiveCopy=locale==='zh-CN'
    ? kind==='group'?`此分组内的标签将无法再应用到${noun.zh}。已经应用这些标签的${noun.zh}不会改变。`:`此标签将无法再应用到${noun.zh}。已经应用此标签的${noun.zh}不会改变。`
    : kind==='group'?`The labels in this group will no longer be available to apply to ${noun.many}. ${noun.many[0].toUpperCase()+noun.many.slice(1)} with these labels already applied will remain unchanged.`:`This label will no longer be available to apply to ${noun.many}. ${noun.many[0].toUpperCase()+noun.many.slice(1)} with this label already applied will remain unchanged.`
  const deleteCopy=locale==='zh-CN'
    ? `${kind==='group'?'此分组内的所有标签':'此标签'}将从 ${usage} 个${noun.zh}中移除，并且可能影响私有团队。删除后无法撤销。`
    : `${kind==='group'?'All labels in this group':'This label'} will be removed from ${usage} ${plural} and private teams may be affected. Deletion cannot be undone.`
  const execute=(actionFn:()=>void|Promise<void>)=>{if(busy)return;setBusy(true);void Promise.resolve().then(actionFn).then(onClose).catch(error=>toast.error(message(error))).finally(()=>setBusy(false))}
  return <Dialog open={Boolean(action)} onOpenChange={open=>!open&&onClose()}><DialogContent data-i18n-ignore className="domain-label-confirm"><DialogTitle>{title}</DialogTitle><p>{action==='archive'?archiveCopy:deleteCopy}</p>{action==='delete'&&!archived&&<p>{locale==='zh-CN'?'如需阻止以后继续使用，请改为归档。':'To prevent future application of this label, archive the label instead.'}</p>}<footer>{action==='delete'&&!archived&&<button disabled={busy} onClick={()=>execute(onArchive)}>{t('Archive')}</button>}<span/><button disabled={busy} onClick={onClose}>{t('Cancel')}</button><button className="primary" disabled={busy} onClick={()=>execute(onConfirm)}>{t(verb)}</button></footer></DialogContent></Dialog>
}

/** The reference app's "Merge N labels?" confirmation; the broadest, most used label survives. */
function MergeLabelsDialog({ labels, resourceType, usage, onClose, onMerge }: { labels: IssueLabel[] | null; resourceType: LabelResourceType; usage: (label: IssueLabel) => number; onClose: () => void; onMerge: (labels: IssueLabel[]) => Promise<void> }) {
  const { locale, t } = useI18n()
  const [busy, setBusy] = useState(false)
  const items = labels ?? []
  const target = items.length >= 2 ? mergeTarget(items, usage) : undefined
  const total = items.reduce((sum, label) => sum + usage(label), 0)
  const noun = NOUNS[resourceType]
  const applied = total > 0 ? (locale === 'zh-CN' ? `${total} 个${noun.zh}` : `${total} ${total === 1 ? noun.one : noun.many}`) : ''
  const confirm = async () => { if (busy) return; setBusy(true); try { await onMerge(items) } finally { setBusy(false) } }
  return <Dialog open={Boolean(target)} onOpenChange={open => !open && onClose()}><DialogContent data-i18n-ignore className="domain-label-confirm label-settings-merge-dialog">
    <DialogTitle>{t('Merge {count} labels?').replace('{count}', () => String(items.length))}</DialogTitle>
    {target && <p>{t('These labels will be merged into')} <i className="label-settings-merge-dot" style={{ background: target.color }}/><strong data-i18n-ignore>{target.name}</strong>{applied && <>{locale === 'zh-CN' ? '。' : '. '}{t('The merged label will be applied to')} <span>{applied}</span></>}{locale === 'zh-CN' ? '。' : '.'}</p>}
    <p>{t('This action cannot be undone.')}</p>
    <footer><span/><button disabled={busy} onClick={onClose}>{t('Cancel')}</button><button className="primary" disabled={busy} onClick={() => void confirm()}>{t('Merge')}</button></footer>
  </DialogContent></Dialog>
}

type LabelMenuIcon = 'edit'|'add'|'move'|'teams'|'view'|'archive'|'delete'|'restore'|'group'|'label'|'grouptype'
function MenuCheckGlyph() {
  return <svg aria-hidden="true" className="domain-label-menu-check" viewBox="0 0 16 16"><path d="M4.2996 7.23968C4.01775 6.93614 3.5432 6.91857 3.23966 7.20042C2.93613 7.48227 2.91856 7.95682 3.20041 8.26035L6.45041 11.7603C6.7612 12.095 7.29647 12.0766 7.58346 11.7212L12.8335 5.22127C13.0937 4.89904 13.0435 4.42683 12.7213 4.16657C12.399 3.9063 11.9268 3.95654 11.6665 4.27877L6.96051 10.1053L4.2996 7.23968Z"/></svg>
}

function MenuIcon({ name }: { name: LabelMenuIcon }) {
  if (name === 'edit') return <svg aria-hidden="true" className="domain-label-menu-icon" viewBox="0 0 16 16"><path d="M10.1805 3.34195 4.14166 9.416c1.18782.35421 2.15072 1.2469 2.59842 2.4024L12.6877 5.8425c-1.0235-.62127-1.8834-1.47898-2.5072-2.50055Z"/><path d="M13.7391 4.71631c.4184-.68683.3336-1.59893-.2545-2.19441-.5938-.60118-1.5062-.68298-2.1866-.24541.5567 1.03483 1.4057 1.8835 2.4411 2.43982Z"/><path d="M3.03104 10.7502c1.27192.0156 2.33541.9921 2.46679 2.2612-.66515.4146-2.09586.7808-2.96669.9772-.33104.0746-.61088-.2284-.51039-.5513.23251-.7471.62517-1.9237 1.01029-2.6871Z"/></svg>
  if (name === 'add') return <svg aria-hidden="true" className="domain-label-menu-icon" viewBox="0 0 16 16"><path d="M8.75 4a.75.75 0 0 0-1.5 0v3.25H4a.75.75 0 0 0 0 1.5h3.25V12a.75.75 0 0 0 1.5 0V8.75H12a.75.75 0 0 0 0-1.5H8.75V4Z"/></svg>
  if (name === 'move') return <svg aria-hidden="true" className="domain-label-menu-icon" viewBox="0 0 16 16"><path d="M10.3262 4.51988a.75.75 0 0 0-1.15235.96028L10.6487 7.25H3.75a.75.75 0 0 0 0 1.5h6.8988l-1.47495 1.7699a.75.75 0 0 0 1.15235.9603l2.5-3.00004a.75.75 0 0 0 0-.96028l-2.5-3Z"/></svg>
  if (name === 'teams') return <svg aria-hidden="true" className="domain-label-menu-icon" viewBox="0 0 16 16"><path d="m11.6 9 .072.005.016.001a.6.6 0 0 1 .313.148l2.887 2.592a.4.4 0 0 1 0 .595l-2.887 2.593A.6.6 0 0 1 11 14.487v-1.114C6.333 12.77 4 12.313 4 12.002c0-.311 2.333-.768 7-1.371V9.6a.6.6 0 0 1 .6-.6ZM6.782 7.645l.914.562a2.702 2.702 0 0 1 1.2 1.668c-2.96.437-4.76.785-5.084 1.044-.476.207-.765.419-.807.944L3 12h-.5A1.5 1.5 0 0 1 1 10.5c0-.87.42-1.684 1.119-2.19l.874-.551a3.768 3.768 0 0 1 3.789-.114Zm6 0 .914.562A2.702 2.702 0 0 1 14.969 9.5c0 .285-.08.552-.218.78l-2.082-1.87a1.6 1.6 0 0 0-2.662 1.044L10 9.719l-.031.004A3 3 0 0 0 8.76 7.724l-.605-.439.838-.526a3.768 3.768 0 0 1 3.789-.114ZM4.969 2a2 2 0 1 1 0 4 2 2 0 0 1 0-4Zm6-1a2 2 0 1 1 0 4 2 2 0 0 1 0-4Z"/></svg>
  if (name === 'view') return <svg aria-hidden="true" className="domain-label-menu-icon" viewBox="0 0 16 16"><path fillRule="evenodd" d="M13.25 5.25A1.75 1.75 0 0 1 15 7v4.75A3.25 3.25 0 0 1 11.75 15h-5a1.75 1.75 0 0 1-1.75-1.75.75.75 0 0 1 1.5 0c0 .138.112.25.25.25h5a1.75 1.75 0 0 0 1.75-1.75V7a.25.25 0 0 0-.25-.25.75.75 0 0 1 0-1.5Z" clipRule="evenodd"/><path fillRule="evenodd" d="M8.154 1.004A3 3 0 0 1 11 4v4a3 3 0 0 1-2.846 2.996L8 11H4a3 3 0 0 1-2.996-2.846L1 8V4a3 3 0 0 1 2.846-2.996L4 1h4l.154.004ZM4 2.5A1.5 1.5 0 0 0 2.5 4v4A1.5 1.5 0 0 0 4 9.5h4A1.5 1.5 0 0 0 9.5 8V4A1.5 1.5 0 0 0 8 2.5H4Z" clipRule="evenodd"/></svg>
  if (name === 'archive') return <svg aria-hidden="true" className="domain-label-menu-icon" viewBox="0 0 16 16"><path fillRule="evenodd" d="M9.25 8a.75.75 0 0 1 0 1.5h-2.5a.75.75 0 0 1 0-1.5h2.5Z" clipRule="evenodd"/><path fillRule="evenodd" d="M12.75 2A2.25 2.25 0 0 1 15 4.25v1.5c0 .605-.43 1.109-1 1.225v4.775A2.25 2.25 0 0 1 11.75 14H4.2a2.25 2.25 0 0 1-2.25-2.25V6.962A1.25 1.25 0 0 1 1 5.75v-1.5A2.25 2.25 0 0 1 3.25 2h9.5ZM3.45 11.75c0 .414.336.75.75.75h7.55a.75.75 0 0 0 .75-.75V7H3.45v4.75ZM3.25 3.5a.75.75 0 0 0-.75.75V5.5h11V4.25a.75.75 0 0 0-.75-.75h-9.5Z" clipRule="evenodd"/></svg>
  if (name === 'delete') return <svg aria-hidden="true" className="domain-label-menu-icon" viewBox="0 0 16 16"><path fillRule="evenodd" d="m2 3 1.652 9.911A2.5 2.5 0 0 0 6.118 15h3.764a2.5 2.5 0 0 0 2.466-2.089L14 3H2Zm1.77 1.5 1.361 8.164a1 1 0 0 0 .987.836h3.764a1 1 0 0 0 .987-.836l1.36-8.164H3.771Z" clipRule="evenodd"/><path d="M5.5 2.5A1.5 1.5 0 0 1 7 1h2a1.5 1.5 0 0 1 1.5 1.5v1h-5v-1Z"/><path d="M1 3.75A.75.75 0 0 1 1.75 3h12.5a.75.75 0 0 1 0 1.5H1.75A.75.75 0 0 1 1 3.75Z"/></svg>
  if (name === 'group') return <svg aria-hidden="true" className="domain-label-menu-icon" viewBox="0 0 16 16"><path fillRule="evenodd" clipRule="evenodd" d="M7.95 6A1.75 1.75 0 1 0 7.95 2.5 1.75 1.75 0 0 0 7.95 6ZM4.45 9.5A1.75 1.75 0 1 0 4.45 6a1.75 1.75 0 0 0 0 3.5ZM7.95 13a1.75 1.75 0 1 0 0-3.5 1.75 1.75 0 0 0 0 3.5Zm5.25-5.25a1.75 1.75 0 1 1-3.5 0 1.75 1.75 0 0 1 3.5 0Z"/></svg>
  if (name === 'grouptype') return <svg aria-hidden="true" className="domain-label-menu-icon" viewBox="0 0 16 16"><path d="M1 4.625C.9999 3.296 2.0773 2.2186 3.4063 2.2186h7.1874c1.3289 0 2.4062 1.0772 2.4063 2.4061l.0001 1.0914a3.17 3.17 0 0 0-1.3126-.9305V4.6238c0-.604-.4897-1.0937-1.0938-1.0937H3.4063c-.6041 0-1.0938.4897-1.0938 1.0938v.1617A3.17 3.17 0 0 0 1 5.7161V4.625Z"/><path d="M1.0001 8.0693c0-1.329 1.0773-2.4063 2.4063-2.4063h7.1875c1.3289 0 2.4062 1.0773 2.4062 2.4063v.0613a.6563.6563 0 0 1-1.3125 0v-.0613c0-.6041-.4897-1.0938-1.0937-1.0938H3.4064c-.6041 0-1.0938.4897-1.0938 1.0938v1.3738c0 .604.4897 1.0937 1.0938 1.0937h1.75a.6563.6563 0 0 1 0 1.3125h-1.75c-1.329 0-2.4063-1.0773-2.4063-2.4062V8.0693Z"/><path d="M12.1785 10.7806a.6562.6562 0 0 0-.9195-.9365L9.3101 12.1951l-1.0716-1.041a.6563.6563 0 0 0-.9145.9415l1.2248 1.1898c.426.4138 1.1045.412 1.5283-.0041l2.1014-2.5007Z"/></svg>
  if (name === 'label') return <svg aria-hidden="true" className="domain-label-menu-icon" viewBox="0 0 16 16"><path fillRule="evenodd" clipRule="evenodd" d="M2.5 4.75A2.25 2.25 0 0 1 4.75 2.5h4.172a2.25 2.25 0 0 1 1.59.659l3.33 3.33a2.25 2.25 0 0 1 0 3.182l-3.33 3.33a2.25 2.25 0 0 1-1.59.659H4.75A2.25 2.25 0 0 1 2.5 11.25v-6.5ZM4.75 4a.75.75 0 0 0-.75.75v6.5c0 .414.336.75.75.75h4.172a.75.75 0 0 0 .53-.22l3.33-3.33a.75.75 0 0 0 0-1.06l-3.33-3.33a.75.75 0 0 0-.53-.22H4.75Z"/></svg>
  return <svg aria-hidden="true" className="domain-label-menu-icon" viewBox="0 0 16 16"><path d="M8 2.25a5.75 5.75 0 1 1-5.51 7.4.75.75 0 1 1 1.436-.43A4.25 4.25 0 1 0 5.2 4.75H7a.75.75 0 0 1 0 1.5H3.5a.75.75 0 0 1-.75-.75V2a.75.75 0 0 1 1.5 0v1.54A5.72 5.72 0 0 1 8 2.25Z"/></svg>
}

function MenuShortcut({ children }: { children: ReactNode }) { return <kbd className="domain-label-menu-shortcut">{children}</kbd> }

function ScopeSectionHeader({ label, count, collapsed, onToggle }: { label: string; count: number; collapsed: boolean; onToggle: () => void }) {
  const { t } = useI18n()
  return <div className="domain-label-scope-header"><button aria-label={t(collapsed ? 'Expand group' : 'Collapse group')} onClick={onToggle}>{collapsed ? <ChevronRight size={13}/> : <ChevronDown size={13}/>}</button><strong data-i18n-ignore>{label}</strong><span>{count}</span></div>
}

function BulkLabelBar({ count, archived, canMerge, onFavorite, onArchive, onMerge, onDelete, onClear }: { count: number; archived: boolean; canMerge: boolean; onFavorite: () => void; onArchive: () => void; onMerge: () => void; onDelete: () => void; onClear: () => void }) {
  const { t } = useI18n()
  return <div className="domain-label-bulk" data-i18n-ignore><strong>{count}</strong><span>{t('selected')}</span><DropdownMenu><DropdownMenuTrigger asChild><button>{t('Actions')}<ChevronDown size={13}/></button></DropdownMenuTrigger><DropdownMenuContent data-i18n-ignore className="domain-label-row-menu is-bulk-menu" align="center"><DropdownMenuItem onSelect={onFavorite}><Star size={14}/>{t('Favorite labels')}</DropdownMenuItem>{canMerge && <DropdownMenuItem onSelect={onMerge}><Merge size={14}/>{t('Merge labels…')}</DropdownMenuItem>}<DropdownMenuSeparator/><DropdownMenuItem onSelect={onArchive}>{archived ? <RotateCcw size={14}/> : <Archive size={14}/>} {t(archived ? 'Restore labels…' : 'Archive labels…')}</DropdownMenuItem><DropdownMenuItem className="danger-item" onSelect={onDelete}><Trash2 size={14}/>{t('Delete labels…')}</DropdownMenuItem></DropdownMenuContent></DropdownMenu><button aria-label={t('Clear selected')} onClick={onClear}><X size={14}/></button></div>
}

function shortDate(value: string, locale: 'en-US'|'zh-CN') { return new Intl.DateTimeFormat(locale, { month: 'short', day: 'numeric' }).format(new Date(value)) }
function longDate(value: string, locale: 'en-US'|'zh-CN') { return new Intl.DateTimeFormat(locale, { month: 'short', day: 'numeric', year: 'numeric', hour: 'numeric', minute: '2-digit', second: '2-digit' }).format(new Date(value)) }
function relativeDate(value: string, locale: 'en-US'|'zh-CN') { const days = Math.max(0, Math.round((Date.now() - new Date(value).getTime()) / 86400000)); if (locale === 'zh-CN') { if (days === 0) return '今天'; if (days < 30) return `${days} 天前` } else { if (days === 0) return 'Today'; if (days === 1) return '1 day ago'; if (days < 30) return `${days} days ago` } return shortDate(value, locale) }

function message(error:unknown){return error instanceof Error?error.message:'Could not save setting'}
