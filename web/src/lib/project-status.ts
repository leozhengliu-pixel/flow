export const defaultProjectStatuses = [
  { label: 'Backlog', shortcut: '1', statusType: 'backlog', value: 'Backlog' },
  { label: 'Planned', shortcut: '2', statusType: 'planned', value: 'Planned' },
  { label: 'In Progress', shortcut: '3', statusType: 'started', value: 'In Progress' },
  { label: 'Completed', shortcut: '4', statusType: 'completed', value: 'Completed' },
  { label: 'Canceled', shortcut: '5', statusType: 'canceled', value: 'Canceled' },
]

export function isBuiltInProjectStatus(name: string, type?: string) {
  const label = name === 'In progress' ? 'In Progress' : name
  return defaultProjectStatuses.some(option => option.label === label && (!type || option.statusType === type))
}
