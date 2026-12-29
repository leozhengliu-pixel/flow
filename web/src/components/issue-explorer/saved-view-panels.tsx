import { useResetOnChange } from '@/hooks/use-reset-on-change'
import { useIssueReadGeneration } from '@/hooks/use-issue-read-generation'
import { retryRead } from '@/lib/read-retry'
import { useCallback, useEffect, useMemo, useReducer, useRef, useState, type KeyboardEvent as ReactKeyboardEvent, type ReactNode } from 'react'
import { Building2, LockKeyhole, Star, X } from 'lucide-react'
import { NoAssigneeIcon, TeamIcon } from '@/components/issue/issue-icons'
import type { MyIssuesRowData, MyIssuesRowPropertyOptions } from '@/components/my-issues/my-issues-list'
import type { Issue, SavedView, Team, User, Workspace, WorkspaceRole } from '@/types/flow'
import { ViewGlyph } from '@/components/views/view-icon-picker'
import styles from './saved-view-panels.module.css'
import { UserAvatar } from '@/components/ui/user-avatar'
import { avatarColor } from '@/components/issue/avatar-color'
import { useI18n } from '@/i18n/i18n'
import { personDisplayName } from '@/lib/people'
import { listIssueRecordGroups, type IssueQueryInput } from '@/lib/api'
import { useIssueQueryRefresh } from '@/hooks/use-issue-record-groups'
import { EstimateIcon } from '@/components/issue/estimate-icon'
import { useTeamEstimateSettings } from '@/components/my-issues/use-issue-row-actions'
import { estimatePoints, formatEstimatePoints, sumEstimatePoints, teamUsesEstimates } from '@/lib/estimates'

type SummaryDimension = 'assignee' | 'labels' | 'project' | 'team'
type SummaryItem = { id: string; label: string; color?: string; avatarUrl?: string; count: number }

export type { SavedViewInsightDimension, SavedViewInsightMeasure, SavedViewInsightsConfig } from './insight-config'
export { InsightHiddenNotice, SavedViewInsightsPanel, type InsightFilterControl } from './insights-panel'

function summaryItemRef(button: HTMLButtonElement | null) {
  return () => {
    if (button && button === document.activeElement) button.closest('section')?.querySelector<HTMLButtonElement>('[role="tab"][aria-selected="true"]')?.focus()
  }
}

export function SavedViewDetailsPanel({ viewerId, viewerRole, authzEpoch, belowFilterBar = false, favorite, inline = false, menu, onClose, onSummaryItemSelect, onToggleFavorite, rows, summaryQuery, summaryRevision, summaryIssues, summaryOptions, team, teams, users, view, workspace }: {
  viewerId?: string
  viewerRole?: WorkspaceRole
  authzEpoch?: string
  favorite: boolean
  /** The reference app's desktop layout: a column of cards beside the list instead of an overlay. */
  inline?: boolean
  /** Keeps the reference app's 8px gap when a filter bar sits between the toolbar and the cards. */
  belowFilterBar?: boolean
  menu: ReactNode
  onClose: () => void
  onSummaryItemSelect?: (dimension: 'assignee' | 'labels' | 'project' | 'team', id: string, label: string, color?: string) => void
  onToggleFavorite: () => void
  rows: MyIssuesRowData[]
  summaryQuery?: IssueQueryInput
  summaryRevision?: number
  summaryIssues?: Issue[]
  summaryOptions?: MyIssuesRowPropertyOptions
  team?: Team
  teams?: Team[]
  users: User[]
  view: SavedView
  workspace: Workspace
}) {
  const { t } = useI18n()
  const estimateSettingsFor = useTeamEstimateSettings()
  const [tab, setTab] = useState<'assignee' | 'labels' | 'project' | 'team'>('assignee')
  const owner = users.find(user => user.id === view.ownerId)
  const localItems = useMemo(() => summaryItems(rows, tab, inline), [rows, tab, inline])
  const queryKey = summaryQuery ? JSON.stringify({ ...summaryQuery, groupBy: tab, groupCases: undefined, labelGroupId: undefined }) : undefined
  const workspaceKey = workspace.urlKey
  const [retry, setRetry] = useState(0)
  const invalidate = useRef<() => void>(undefined)
  const pending = useRef<{ schedule?: () => void }>(undefined)
  const [remote, setRemote] = useState<{ key?: string; refresh?: number; groups?: { value: string; count: number }[]; error?: boolean }>({})
  const [generation, readController] = useIssueReadGeneration(workspaceKey)
  const scope = JSON.stringify([viewerId, viewerRole, workspace.id, workspaceKey, authzEpoch, generation, view.id, view.teamId, view.projectId, queryKey])
  const refresh = useIssueQueryRefresh(workspaceKey, Boolean(queryKey), undefined, undefined, { onRemoval: invalidate, pending, scope, issues: summaryIssues, revision: summaryRevision, retry }) + retry
  // A single read owns both the count and every estimate bucket.
  const finish = useCallback(() => {
    const schedule = pending.current?.schedule
    pending.current = undefined
    schedule?.()
  }, [])
  useEffect(() => {
    if (!queryKey) return
    const abort = readController()
    invalidate.current = () => { abort.abort(); setRemote({}); pending.current = undefined; invalidate.current = undefined }
    pending.current = {}
    void retryRead(abort.signal, () => listIssueRecordGroups(JSON.parse(queryKey), abort.signal, workspaceKey), () => {
      setRemote(current => current.key === scope ? current : { key: scope, error: true })
    }).then(result => {
      if (!abort.signal.aborted) setRemote({ key: scope, refresh, groups: result.groups })
    }).catch(() => { if (!abort.signal.aborted) setRemote({ key: scope, refresh, error: true }) })
    return () => { pending.current = invalidate.current = undefined; abort.abort() }
  }, [readController, queryKey, scope, refresh, workspaceKey])
  const loading = Boolean(queryKey && (remote.key !== scope || (!remote.groups && !remote.error)))
  const failed = Boolean(queryKey && remote.key === scope && remote.error)
  const items = (queryKey ? (remote.key === scope ? remote.groups ?? [] : []).map(group => {
    const teamOption = tab === 'team' ? teams?.find(item => item.id === group.value) : undefined
    const option = tab === 'team' ? undefined : summaryOptions?.[tab].find(option => option.id === group.value)
    return { id: group.value, label: teamOption?.name ?? option?.label ?? group.value, color: teamOption?.color ?? option?.color, avatarUrl: option?.avatarUrl, count: group.count }
  }) : localItems).map(item => tab === 'assignee' && item.id ? { ...item, ...assigneeIdentity(item, users, rows, t('Unknown user')) } : item)
  const enabledTeams = (teams ?? []).filter(item => teamUsesEstimates(estimateSettingsFor(item.id)))
  const estimatesKey = queryKey && enabledTeams.length && remote.key === scope && remote.groups
    ? JSON.stringify({ scope, refresh: remote.refresh, query: JSON.parse(queryKey), groups: remote.groups, teams: enabledTeams.map(item => ({ id: item.id, settings: estimateSettingsFor(item.id) })) }) : undefined
  const [remotePoints, setRemotePoints] = useState<{ key?: string; values?: Record<string, number>; error?: boolean }>({})
  const [pointsRetry, retryPoints] = useReducer((value: number) => value + 1, 0)
  useResetOnChange([scope], () => setRemote({}))
  useResetOnChange([remote, estimatesKey, pointsRetry], () => setRemotePoints({}))
  useEffect(() => {
    // A removal can retire the count after it renders but before this effect starts.
    if (!invalidate.current || remote.refresh !== refresh) return
    if (!estimatesKey) return finish()
    const owner = pending.current ??= {}
    const abort = new AbortController()
    // At the retry notice let edits proceed, but keep automatic recovery until replaced.
    const release = () => { if (!abort.signal.aborted && pending.current === owner) finish() }
    const failedPoints = () => { if (!abort.signal.aborted) setRemotePoints({ key: estimatesKey, error: true }) }
    const { query, groups, teams: estimateTeams } = JSON.parse(estimatesKey) as { query: IssueQueryInput; groups: { value: string; count: number }[]; teams: { id: string; settings: ReturnType<typeof estimateSettingsFor> }[] }
    // Aggregate the server's estimate buckets, not the bounded cache of loaded
    // issues. Sequential reads keep large breakdowns from flooding the API.
    void retryRead(abort.signal, async part => {
      const values: Record<string, number> = {}
      for (const group of groups) {
        let total: number | undefined
        for (const team of estimateTeams) {
          if (abort.signal.aborted) return
          if (tab === 'team' && team.id !== group.value) continue
          const field = tab === 'labels' ? 'labels' : tab
          const result = await part(JSON.stringify([group.value, team.id]), () => listIssueRecordGroups({ ...query, groupBy: 'estimate', groupValue: undefined, filter: { and: [query.filter ?? { and: [] }, { field, operator: group.value ? 'in' : 'isEmpty', values: [group.value] }, { field: 'teamId', operator: 'in', values: [team.id] }] } }, abort.signal, workspaceKey))
          if (result.groups.some(bucket => bucket.count > 0)) total = (total ?? 0) + result.groups.reduce((sum, bucket) => sum + bucket.count * estimatePoints(bucket.value === '' ? undefined : Number(bucket.value), team.settings), 0)
        }
        if (total !== undefined) values[group.value] = total
      }
      if (!abort.signal.aborted) setRemotePoints({ key: estimatesKey, values })
    }, () => { failedPoints(); release() }).catch(failedPoints).finally(release)
    return () => abort.abort()
  }, [estimatesKey, pointsRetry, refresh, remote, tab, workspaceKey, finish])
  const scopeLabel = view.scope === 'personal' ? t('Personal') : view.scope === 'team' ? team?.name ?? t('Team') : workspace.name
  const tabLabel = t(tab === 'assignee' ? 'Assignees' : tab === 'labels' ? 'Labels' : tab === 'project' ? 'Projects' : 'Teams')
  return <aside aria-label={t('View sidebar')} className={inline ? `${styles.panel} ${styles.inline}${belowFilterBar ? ` ${styles.belowFilterBar}` : ''}` : styles.panel}>
    <section className={styles.identityCard}>
      <ViewGlyph className={styles.viewIcon} color={view.color} icon={view.icon}/>
      <h2 data-i18n-ignore>{view.name}</h2>
      <button aria-checked={favorite} aria-label={t(favorite ? 'Remove from favorites' : 'Add to favorites')} className={styles.iconButton} onClick={onToggleFavorite} role="switch" type="button"><Star fill={favorite ? 'currentColor' : 'none'} size={14}/></button>
      {menu}
      <button aria-label={t('Close')} className={styles.mobileClose} onClick={onClose} type="button"><X size={14}/></button>
      {view.description && <p data-i18n-ignore>{view.description}</p>}
    </section>
    <section className={styles.metadataCard}>
      <div><span>{t('Visibility')}</span><strong>{view.scope === 'personal' ? <LockKeyhole/> : view.scope === 'team' ? <TeamIcon team={team}/> : <Building2/>}<span data-i18n-ignore>{scopeLabel}</span></strong></div>
      <div><span>{t('Owner')}</span><strong data-i18n-ignore><InsightOwnerAvatar user={owner}/>{owner?.displayName ?? t('Unknown')}</strong></div>
    </section>
    <section className={styles.summaryCard}>
      <div aria-label={t('View summary')} className={styles.tabs} role="tablist">
        {([['assignee', 'Assignees'], ['labels', 'Labels'], ['project', 'Projects'], ['team', 'Teams']] as const).map(([id, label]) => <button aria-selected={tab === id} key={id} onClick={() => setTab(id)} onKeyDown={handleSummaryTabKeyDown} role="tab" tabIndex={tab === id ? 0 : -1} type="button">{t(label)}</button>)}
      </div>
      <div aria-label={tabLabel} aria-busy={loading || undefined} className={styles.summaryList} role="tabpanel">
        {loading ? <div className={styles.empty}>{t('Loading...')}</div> : failed ? <div className={styles.empty}><span>{t('Could not load view summary')}</span><button type="button" onClick={() => { setRemote({}); setRetry(value => value + 1) }}>{t('Retry')}</button></div> : items.length ? items.map(item => {
          const label = item.id ? item.label : t(tab === 'assignee' ? 'No assignee' : tab === 'project' ? 'No project' : tab === 'team' ? 'No team' : 'No labels')
          const points = queryKey ? remotePoints.key === estimatesKey ? remotePoints.values?.[item.id] : undefined : sumEstimatePoints(rowsForDimension(rows, tab, item.id), estimateSettingsFor)
          return <button aria-label={`${label} ${item.count}`} className={styles.summaryItem} ref={summaryItemRef} data-unassigned={tab === 'assignee' && !item.id ? '' : undefined} key={item.id} disabled={!onSummaryItemSelect} onClick={() => onSummaryItemSelect?.(tab, item.id, label, item.color)} type="button">
          <SummaryMark color={item.color} userId={item.id} kind={tab} name={label} avatarUrl={item.avatarUrl} unassigned={!item.id} inline={inline}/><span data-i18n-ignore>{label}</span><small>{t('See issues')}</small><b>{points !== undefined && <EstimateIcon size={14}/>}<span>{points !== undefined ? formatEstimatePoints(points) : item.count}</span></b>
        </button>}) : <div className={styles.empty}>{t('No matching data')}</div>}
        {remotePoints.error && <div role="alert" className={styles.empty}><span>{t('Could not load estimates')}</span>
          <button type="button" onClick={retryPoints}>{t('Retry')}</button></div>}
      </div>
    </section>
  </aside>
}

/**
 * A person row of the Assignees tab. The server's summary only returns the assignee's ID and the assignee options list active
 * members, so a deactivated, suspended or SCIM-provisioned member (or one the picker leaves out) has no option: read the
 * member itself, then the loaded issues, and finish with "Unknown user" like every other person surface, never the ID.
 */
function assigneeIdentity(item: SummaryItem, users: User[], rows: MyIssuesRowData[], unknownLabel: string): Pick<SummaryItem, 'label' | 'avatarUrl'> {
  const user = users.find(candidate => candidate.id === item.id)
  const assignee = rows.find(row => row.assignee?.id === item.id)?.assignee
  const named = (value?: string) => value && value !== item.id ? value : undefined
  return {
    label: (user ? named(personDisplayName(user)) : undefined) ?? named(item.label) ?? named(assignee?.name) ?? unknownLabel,
    avatarUrl: user?.avatarUrl ?? item.avatarUrl ?? assignee?.avatarUrl,
  }
}

function handleSummaryTabKeyDown(event: ReactKeyboardEvent<HTMLButtonElement>) {
  if (!['ArrowLeft', 'ArrowRight', 'Home', 'End'].includes(event.key)) return
  event.preventDefault()
  const tabs = Array.from(event.currentTarget.parentElement?.querySelectorAll<HTMLButtonElement>('[role="tab"]') ?? [])
  const current = tabs.indexOf(event.currentTarget)
  const next = event.key === 'Home' ? 0 : event.key === 'End' ? tabs.length - 1 : (current + (event.key === 'ArrowRight' ? 1 : -1) + tabs.length) % tabs.length
  tabs[next]?.focus()
  tabs[next]?.click()
}

function rowsForDimension(rows: MyIssuesRowData[], dimension: SummaryDimension, id: string) {
  return rows.filter(row => dimension === 'team' ? row.teamId === id : dimension === 'labels' ? row.labels?.some(label => label.id === id) : dimension === 'project' ? row.project?.id === id : (row.assignee?.id ?? '') === id)
}

function summaryItems(rows: MyIssuesRowData[], dimension: SummaryDimension, includeUnassigned: boolean): SummaryItem[] {
  const values = dimension === 'labels'
    ? rows.flatMap(row => row.labels ?? []).map(item => ({ id: item.id, label: item.name, color: item.color }))
    : dimension === 'team'
      ? rows.filter(row => row.teamId).map(row => ({ id: row.teamId!, label: row.teamName ?? row.teamId! }))
    : dimension === 'project'
      ? rows.filter(row => row.project).map(row => ({ id: row.project!.id, label: row.project!.name, color: row.project!.color }))
      : rows.filter(row => includeUnassigned || row.assignee).map(row => ({ id: row.assignee?.id ?? '', label: row.assignee?.name ?? '', color: row.assignee?.color, avatarUrl: row.assignee?.avatarUrl }))
  const counts = new Map<string, { id: string; label: string; color?: string; avatarUrl?: string; count: number }>()
  for (const item of values) counts.set(item.id, { ...item, count: (counts.get(item.id)?.count ?? 0) + 1 })
  return [...counts.values()].sort((left, right) => right.count - left.count || left.label.localeCompare(right.label))
}

function SummaryMark({ color, userId, kind, name, avatarUrl, unassigned, inline }: { color?: string; userId?: string; kind: string; name: string; avatarUrl?: string; unassigned: boolean; inline: boolean }) {
  if (kind === 'team') return <ViewGlyph color={color} icon="Team"/>
  return kind === 'assignee' ? !inline ? <span className={styles.avatarMark} style={{ backgroundColor: color }}>•</span> : unassigned ? <NoAssigneeIcon className={styles.noAssignee} size={20}/> : <UserAvatar className={styles.avatarMark} name={name} avatarUrl={avatarUrl} color={color} userId={userId || undefined}/> : kind === 'project' ? <span className={styles.projectMark}>◇</span> : <i className={styles.dot} style={{ backgroundColor: color }}/>
}
function InsightOwnerAvatar({ user }: { user?: User }) { const { t } = useI18n(); return <UserAvatar avatarUrl={user?.avatarUrl} className={styles.avatar} color={user ? avatarColor(user.id) : undefined} name={user?.displayName ?? t('Unknown user')}/> }
