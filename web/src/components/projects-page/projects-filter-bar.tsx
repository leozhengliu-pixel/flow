import type { ReactNode } from 'react'
import { AppliedFilterBar } from '@/components/filter/applied-filter-bar'
import bandStyles from '@/components/issue-explorer/saved-view-filter-band.module.css'
import { filterOperatorChoices } from '@/components/my-issues/my-issues-filter-types'
import { useI18n } from '@/i18n/i18n'
import { isGeneratedProjectFilterValue, type ProjectFilter, type ProjectFilterField, type ProjectFilterOption } from './projects-filter-model'
import type { MyIssuesFilterOption } from '@/components/my-issues/my-issues-surface'
import { chipValueOptions } from '@/components/my-issues/my-issues-filter-chips'
import { OptionMark } from '@/components/my-issues/my-issues-filter-menu'

export function ProjectsFilterBar({ band = false, inert, commands, customerOptions = [], filters, options, onAdd, onChange, onClear, onRemove, onSave }: {
  /** The reference app's Customers blocks: chips read their values (or number comparisons) from these. */
  customerOptions?: MyIssuesFilterOption[]
  /** The reference app's grey band for unsaved filters on a saved view. */
  band?: boolean
  inert?: boolean
  commands?: ReactNode
  filters: ProjectFilter[]
  options: Partial<Record<ProjectFilterField, ProjectFilterOption[]>>
  onAdd: () => void
  onChange: (filter: ProjectFilter) => void
  onClear: () => void
  onRemove: (id: string) => void
  onSave?: () => void
}) {
  const { t } = useI18n()
  // The reference app's operator labels: several values read "is any of".
  const visual = (field: ProjectFilterField, fieldLabel: string, option: ProjectFilterOption): ProjectFilterOption & { icon?: ReactNode; visualType?: 'person' | 'team'; translateLabel?: boolean } => ['lead', 'members', 'teams'].includes(field)
    ? { ...option, icon: <OptionMark field={field === 'teams' ? 'team' : 'assignee'} option={option}/>, visualType: field === 'teams' ? 'team' : option.id ? 'person' : undefined }
    : { ...option, translateLabel: isGeneratedProjectFilterValue(fieldLabel, option) }
  const items = filters.map(filter => ({ ...filter, values: filter.values.map(value => visual(filter.field, filter.fieldLabel, { ...value, ...options[filter.field]?.find(option => option.id === value.id) })), operatorChoices: filterOperatorChoices(filter.field === 'customers' ? 'customers' : 'status', filter.values.map(value => value.id)).filter((choice): choice is { operator: ProjectFilter['operator']; label: string } => ['is', 'isNot', 'gte', 'lte', 'eq', 'neq'].includes(choice.operator)) }))
  return <AppliedFilterBar<(typeof items)[number], ProjectFilterOption & { icon?: ReactNode }> ariaLabel="Applied project filters" inert={inert} className={band ? bandStyles.band : undefined} commands={commands} compact={band} wrap={band} countLabel={count => count === 1 ? 'project' : 'projects'} filters={items} onAdd={onAdd} onClear={onClear} onOperatorChange={(filter, operator) => onChange({ ...filters.find(item => item.id === filter.id)!, operator })} onRemove={filter => onRemove(filter.id)} onSave={onSave} onValuesChange={(filter, values) => values.length ? onChange({ ...filters.find(item => item.id === filter.id)!, values: values.map(({ id, label, color, avatarUrl, teamIcon, count, statusType }) => ({ id, label, color, avatarUrl, teamIcon, count, statusType })) }) : onRemove(filter.id)} optionsFor={filter => filter.field === 'customers' ? chipValueOptions(filter.fieldLabel, customerOptions) : (options[filter.field] ?? []).map(option => visual(filter.field, filter.fieldLabel, option))} translate={t}/>
}
