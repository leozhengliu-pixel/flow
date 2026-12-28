import { useState } from 'react'
import type { BootstrapData, Cycle, Issue, IssueLabel, LabelGroup, Project, ProjectSummary, TeamSettings } from '@/types/flow'
import { estimateLabel } from '@/lib/estimates'
import { EstimateIcon } from '@/components/issue/estimate-icon'
import { estimateMenuProps } from '@/components/issue/estimate-menu'
import { Plus } from 'lucide-react'
import { CycleIcon, LabelIcon, NoProjectIcon, ProjectIcon } from '@/components/issue/issue-icons'
import { PropertyMenu } from '@/components/property/property-menu'
import { LabelHoverPreview } from '@/components/property/label-hover-preview'
import { PropertyShortcutTooltip } from '@/components/property/issue-property-hover'
import { useI18n } from '@/i18n/i18n'
import { usePhoneLayout } from '@/hooks/use-phone-layout'
import { formatCycleDay } from '@/components/cycles/cycle-model'
import { useCycleIssueProgress } from '@/components/cycles/use-cycle-issue-progress'

export function LabelPicker({ value, labels, labelGroups = [], emptyLabel, onToggle, onCreate, inline = false, searchShortcut, showGroupHeadings, surfaceClassName, summary = false, side = 'bottom', align = 'start', alignOffset = 0 }: { value: IssueLabel[]; labels: IssueLabel[]; labelGroups?: LabelGroup[]; emptyLabel?: string; onToggle: (id: string) => void | Promise<void>; onCreate?: (name: string, groupId?: string) => void | Promise<void>; inline?: boolean; searchShortcut?: string; showGroupHeadings?: boolean; surfaceClassName?: string; summary?: boolean; side?: 'top' | 'right' | 'bottom' | 'left'; align?: 'start' | 'center' | 'end'; alignOffset?: number }) {
  const { t } = useI18n()
  const phone = usePhoneLayout()
  const groupNames = new Map(labelGroups.map(group => [group.id, group.name]))
  const groupColors = new Map(labelGroups.map(group => [group.id, group.color]))
  const options = labels.map(label => { const groupLabel = label.groupId ? groupNames.get(label.groupId) : undefined; return { id: label.id, label: label.name, color: label.color, description: label.description, issueCount: label.issueCount, scope: label.scope, resourceType: label.resourceType, groupId: label.groupId, groupLabel, groupColor: label.groupId ? groupColors.get(label.groupId) : undefined, keywords: groupLabel } })
  return <div className={`label-project-picker labels-picker${inline?' labels-picker--inline':''}`} data-empty={value.length===0}>
    <PropertyMenu
      label="Labels"
      value={value.length ? `${value.length} labels` : 'Add label'}
      multiple
      selectedIds={value.map(label => label.id)}
      options={options}
      kind="labels"
      emptyLabel={emptyLabel}
      searchPlaceholder={value.length ? 'Change or add labels…' : 'Add labels…'}
      searchShortcut={searchShortcut ?? 'L'}
      showGroupHeadings={showGroupHeadings}
      groupHeading={phone ? 'Workspace labels' : undefined}
      surfaceClassName={surfaceClassName}
      side={side}
      align={align}
      alignOffset={alignOffset}
      ariaLabel="Add labels"
      customTrigger={({open,activeTrigger,openMenu})=>summary?<button type="button" className="label-project-trigger" aria-label={t('Change labels')} aria-haspopup="dialog" aria-expanded={open} onClick={()=>openMenu('add')}><LabelIcon size={16}/><span>{value.length ? value.length : t('Labels')}</span></button>:<div className="labels-picker-trigger" aria-label="Change or add labels">
        <div className="issue-label-chips" aria-label="Selected labels">{value.map(label => <LabelHoverPreview label={label} directory={labels} key={label.id}><button type="button" className="issue-label-chip" aria-label={`Change or add labels. ${label.name} selected`} aria-haspopup="dialog" aria-expanded={open&&activeTrigger===`label:${label.id}`} onClick={()=>openMenu(`label:${label.id}`)}><i style={{ background: label.color }}/><span data-i18n-ignore>{label.name}</span></button></LabelHoverPreview>)}</div>
        <button type="button" data-property="labels" className="label-project-trigger" aria-label="Add labels" aria-haspopup="dialog" aria-expanded={open&&activeTrigger==='add'} onClick={()=>openMenu('add')}>{inline&&value.length?<Plus size={15}/>:<><LabelIcon size={15}/><span>Add label</span></>}</button>
      </div>}
      hoverContent={<PropertyShortcutTooltip label="Change or add labels" shortcut="L"/>}
      onChange={onToggle}
      onCreate={onCreate}
    />
  </div>
}

export function ProjectPicker({ value, projects, teamName, onChange }: { value?: ProjectSummary; projects: Project[]; teamName?: string; onChange: (id: string) => void | Promise<void> }) {
  const options = [
    { id: '', label: 'No project', icon: <NoProjectIcon size={15}/> },
    ...projects.map(project => ({ id: project.id, label: project.name, color: project.color, icon: <ProjectIcon size={15} style={{ color: project.color }}/> })),
  ]
  return <div className="label-project-picker project-picker">
    <PropertyMenu
      label="Project"
      value={value?.name ?? 'Add to project'}
      selectedId={value?.id ?? ''}
      options={options}
      kind="project"
      teamName={teamName}
      searchPlaceholder="Add to project…"
      ariaLabel={value ? `Change project. Current project is ${value.name}` : 'Add to project'}
      triggerClassName="label-project-trigger"
      trigger={<><ProjectIcon size={15}/><span>{value?.name ?? 'Add to project'}</span></>}
      hoverContent={<PropertyShortcutTooltip label={value?'Change project':'Add to project'} shortcut="⇧ P"/>}
      onChange={onChange}
    />
  </div>
}

export function CyclePicker({ valueId, cycles, issues = [], data, teamId, onChange }: { valueId?: string; cycles: Cycle[]; issues?: Issue[]; data?: BootstrapData; teamId: string; onChange: (id: string) => void | Promise<void> }) {
  const available = cycles.filter(cycle => cycle.teamId === teamId && cycle.status !== 'completed')
  const value = cycles.find(cycle => cycle.id === valueId)
  const [open, setOpen] = useState(false)
  const showProgress = value?.status === 'current' || (open && available.some(cycle => cycle.status === 'current'))
  const cycleProgress = useCycleIssueProgress(data, teamId, issues, showProgress)
  const nextUpcomingId = [...available].filter(cycle => cycle.status === 'upcoming').sort((left, right) => left.startsAt.localeCompare(right.startsAt))[0]?.id
  const { t, formatDate } = useI18n()
  const phone = usePhoneLayout()
  // The phone sheet names each cycle's dates and state after its name ("Oct 28 - Nov 15 ・ Current").
  const subtitle = (cycle: Cycle) => `${formatCycleDay(cycle.startsAt, formatDate).label} - ${formatCycleDay(cycle.endsAt, formatDate).label} ・ ${t(cycle.status === 'current' ? 'Current' : 'Upcoming')}`
  const options = [{ id: '', label: 'No cycle', shortcut: '0', icon: <CycleIcon noCycle/> }, ...available.map(cycle => ({ id: cycle.id, label: cycle.name, icon: <CycleIcon cycle={cycle} nextUpcomingId={nextUpcomingId} progress={cycleProgress(cycle.id)}/>, i18nIgnore: true, ...(phone ? { labelContent: <span className="property-command-label-with-subtitle"><span>{cycle.name}</span><span className="property-command-subtitle">{subtitle(cycle)}</span></span> } : {}) }))]
  return <div className="label-project-picker cycle-picker"><PropertyMenu label="Cycle" onOpenChange={setOpen} value={value?.name ?? 'Add to cycle'} valueIsEntityName={Boolean(value)} selectedId={valueId ?? ''} options={options} searchPlaceholder={value ? 'Move to cycle…' : 'Add to cycle…'} searchShortcut="⇧ C" ariaLabel={value ? t('Change cycle. Current cycle is {name}').replace('{name}', () => value.name || String(value.number)) : 'Add to cycle'} triggerClassName="label-project-trigger" trigger={<><CycleIcon cycle={value} nextUpcomingId={nextUpcomingId} progress={value?cycleProgress(value.id):0}/><span data-i18n-ignore={value ? true : undefined}>{value?.name ?? 'Add to cycle'}</span></>} onChange={onChange}/></div>
}

export function EstimatePicker({ value, settings, onChange }: { value?: number; settings: TeamSettings | undefined; onChange: (estimate: number) => void | Promise<void> }) {
  const { t } = useI18n()
  const type = settings?.estimateType ?? 'notUsed'
  const hasValue = value !== undefined && value !== null && value >= 0
  const label = hasValue ? estimateLabel(value, type) : 'Set estimate'
  // The issue mutation restores the previous value and shows the error toast.
  const changeEstimate = (id: string) => Promise.resolve(onChange(Number(id))).catch(() => undefined)
  return <div className="label-project-picker estimate-picker" data-empty={!hasValue}><PropertyMenu {...estimateMenuProps(value, settings)} value={label} ariaLabel={hasValue ? t('Change estimate. Current estimate is {estimate}').replace('{estimate}', () => t(label)) : 'Set estimate'} triggerClassName="label-project-trigger" trigger={<><EstimateIcon/><span>{label}</span></>} onChange={changeEstimate}/></div>
}
