import { expect, it } from 'vitest'
import { makeBootstrap, project } from '@/test/fixtures'
import { sortPagedGroups } from './paged-issue-groups'

it('ranks milestone groups in one catalog pass using first matches and original positions', () => {
  let reads = 0
  const projects = Array.from({ length: 40 }, (_, index) => {
    const id = String(index)
    const milestones = ['first', 'second'].map((name, position) => ({
      id: name + id, projectId: id, name, description: '', createdAt: '', updatedAt: '',
      targetDate: index === 1 && position === 1 ? '2026-01-01' : undefined,
    }))
    return { ...project, id, get milestones() { reads++; return milestones } }
  })
  projects[1].milestones[1].id = 'second0'
  const data = makeBootstrap({ projects })
  const groups = ['second0', 'gone', 'first0', 'first39', 'second39'].map(value => ({ value, count: 1 }))
  reads = 0
  const sorted = sortPagedGroups(groups, 'milestone', data)
  expect(sorted).toEqual([groups[2], groups[3], groups[0], groups[4], groups[1]])
  expect(sorted[0]).toBe(groups[2])
  expect(reads).toBeLessThanOrEqual(projects.length)
})

it('keeps a missing rank when only a later copy of a project has the milestone', () => {
  const item = { id: 'm', name: 'Milestone', projectId: project.id, description: '', createdAt: '', updatedAt: '' }
  const projects = [project, { ...project, milestones: [item] }, { ...project, id: 'another', milestones: [item] }]
  const groups = [{ value: 'gone', count: 1 }, { value: item.id, count: 1 }]
  const data = makeBootstrap({ projects })
  expect(sortPagedGroups(groups, 'milestone', data)).toEqual(groups)
  expect(sortPagedGroups(groups, 'milestone', data, 'desc')).toEqual([...groups].reverse())
})
