import { describe, expect, it } from 'vitest'
import { makeBootstrap } from '@/test/fixtures'
import type { BootstrapData } from '@/types/flow'
import { countLabelsByResource, deriveResourceCounts } from './resource-counts'

describe('resource counts', () => {
  it('counts active issue, project, and initiative relationships without duplicates', () => {
    const label = { id: 'label-1', name: 'Product', color: '#123456', resourceType: 'issue', issueCount: 99 }
    const projectLabel = { id: 'label-2', name: 'Portfolio', color: '#654321', resourceType: 'project', issueCount: 99 }
    const data = {
      labels: [label, projectLabel],
      issues: [
        { id: 'issue-1', labels: [label, label], project: { id: 'project-1' } },
        { id: 'issue-2', labels: [label], project: { id: 'project-1' }, archivedAt: '2026-08-01T00:00:00.000Z' },
      ],
      projects: [
        { id: 'project-1', labelIds: ['label-2', 'label-2'] },
        { id: 'project-2', labelIds: ['label-2'], archivedAt: '2026-08-01T00:00:00.000Z' },
      ],
      initiatives: [{ id: 'initiative-1', labelIds: ['label-2'] }],
    } as unknown as BootstrapData

    const result = deriveResourceCounts(data)
    expect(result.labels.find(item => item.id === 'label-1')?.issueCount).toBe(1)
    expect(result.labels.find(item => item.id === 'label-2')?.issueCount).toBe(2)
    expect(result.projects.find(item => item.id === 'project-1')?.issueCount).toBe(1)
    expect(result.projects.find(item => item.id === 'project-2')?.issueCount).toBe(0)
    expect(result.issues[0].labels[0].issueCount).toBe(1)
  })
})
it('keeps a paged issue array through the limit and trims only the overflow', () => {
  const data = makeBootstrap({ issueCollectionPaged: true })
  const issues = Array.from({ length: 2000 }, (_, i) => ({ ...data.issues[0], id: String(i) }))
  expect(deriveResourceCounts({ ...data, issues }).issues).toBe(issues)
  const overflow = deriveResourceCounts({ ...data, issues: [...issues, data.issues[0]] })
  expect(overflow.issues).toEqual(issues)
})

it('retains unaffected issue references when counts do not change', () => {
  const initial = deriveResourceCounts(makeBootstrap())
  const next = deriveResourceCounts({ ...initial, issues: initial.issues.map((issue, index) => index === 0 ? { ...issue, title: 'Updated title' } : issue) })
  expect(next.labels[0]).toBe(initial.labels[0])
  for (let index = 1; index < initial.issues.length; index++) expect(next.issues[index]).toBe(initial.issues[index])
})

it('counts one million initiative labels without materializing derived arrays', () => {
  const label = { id: 'initiative-label', name: 'Strategy', color: '#123456', resourceType: 'initiative' as const }
  const labels = Array.from({ length: 1_000_000 }, () => label)
  const start = performance.now()
  const count = countLabelsByResource(labels, 'initiative')
  const elapsed = performance.now() - start

  expect(count).toBe(1_000_000)
  expect(elapsed).toBeLessThan(250)
})

it('keeps array identity for collections a count update did not change', () => {
  const label = { id: 'label-1', name: 'Product', color: '#123456', resourceType: 'issue', issueCount: 1 }
  const issue = { id: 'issue-1', labels: [label], project: { id: 'project-1' } }
  const project = { id: 'project-1', labelIds: [], issueCount: 1 }
  const data = { labels: [label], issues: [issue], projects: [project], initiatives: [] } as unknown as BootstrapData
  const result = deriveResourceCounts(data)
  expect(result.labels).toBe(data.labels)
  expect(result.issues).toBe(data.issues)
  expect(result.projects).toBe(data.projects)
  const changed = deriveResourceCounts({ ...data, issues: [...data.issues, { id: 'issue-2', labels: [label], project: { id: 'project-1' } }] } as unknown as BootstrapData)
  expect(changed.labels).not.toBe(data.labels)
  expect(changed.labels[0].issueCount).toBe(2)
  expect(changed.projects[0].issueCount).toBe(2)
})
