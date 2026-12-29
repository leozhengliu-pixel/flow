import { isBuiltInProjectStatus } from '@/lib/project-status'
import { createBlockSelection, blockSelectionToModelFilter, uiOperatorToCompare } from '@/components/filter/filter-block-helper'
import type { FilterModelNode } from '@/components/filter/filter-block-types'
export type ProjectFilterField = 'status' | 'priority' | 'lead' | 'members' | 'health' | 'dates' | 'milestones' | 'labels' | 'teams' | 'project' | 'customers'
/** `gte` / `lte` / `eq` / `neq` are the Customers number blocks (Customer count ≥ 3). */
export type ProjectFilterOperator = 'is' | 'isNot' | 'gte' | 'lte' | 'eq' | 'neq'
export type ProjectFilterOption = { id: string; label: string; statusType?: string; color?: string; avatarUrl?: string; teamIcon?: string; count?: number; /** A sub-team's nesting level in the Teams list. */ indent?: number }

export function isGeneratedProjectFilterValue(field: string, option: ProjectFilterOption) {
  return !option.id || ['Priority', 'Health', 'Dates', 'Relations'].includes(field)
    || (field === 'Status' && isBuiltInProjectStatus(option.label, option.statusType))
}

export type ProjectFilter = {
  id: string
  field: ProjectFilterField
  fieldLabel: string
  operator: ProjectFilterOperator
  values: ProjectFilterOption[]
}

export function createProjectFilter(field: ProjectFilterField, fieldLabel: string, value: ProjectFilterOption): ProjectFilter {
  return { id: `${field}-${Date.now()}-${Math.random().toString(36).slice(2, 7)}`, field, fieldLabel, operator: 'is', values: [value] }
}

export function isProjectFilter(value: unknown): value is ProjectFilter {
  if (!value || typeof value !== 'object') return false
  const candidate = value as Partial<ProjectFilter>
  return typeof candidate.id === 'string' && typeof candidate.field === 'string' && (candidate.operator === 'is' || candidate.operator === 'isNot' || candidate.operator === 'gte' || candidate.operator === 'lte' || candidate.operator === 'eq' || candidate.operator === 'neq') && Array.isArray(candidate.values)
}

/** REST AST leaf for a project filter chip (FilterBlockHelper bridge). */
export function projectFilterToModelNode(filter: ProjectFilter): FilterModelNode {
  return blockSelectionToModelFilter(
    {
      id: filter.field,
      key: filter.field,
      name: filter.fieldLabel,
      valueType: 'equalValue',
      entityType: 'project',
    },
    createBlockSelection(
      filter.values.map(value => value.id),
      uiOperatorToCompare(filter.operator === 'isNot' ? 'isNot' : 'is'),
    ),
  )
}
