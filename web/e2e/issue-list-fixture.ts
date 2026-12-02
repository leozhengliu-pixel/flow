import { test as base } from './workspace-fixture'
import { expect, type APIRequestContext } from '@playwright/test'
import type { BootstrapData, Issue } from '../src/types/flow'

export async function seedFixtureIssues(request: APIRequestContext, workspaceKey: string, teamId: string, titles: string[], fields?: { stateId?: string; assigneeId?: string }) {
  const issues: Issue[] = []
  for (const [index, title] of titles.entries()) {
    const response = await request.post('/api/issues', {
      headers: { 'X-Workspace-Key': workspaceKey },
      data: { title, teamId, stateId: fields?.stateId, priority: 2, ...(index === 0 ? { assigneeId: fields?.assigneeId } : {}) },
    })
    expect(response.status()).toBe(201)
    issues.push(await response.json() as Issue)
  }
  return issues
}

export const test = base.extend<{ issueList: { data: BootstrapData; route: string; issues: Issue[] } }>({
  issueList: async ({ request, workspaceKey }, provide) => {
    const bootstrap = await request.get('/api/bootstrap', { headers: { 'X-Workspace-Key': workspaceKey } })
    expect(bootstrap.ok()).toBeTruthy()
    const data = await bootstrap.json() as BootstrapData
    expect(data.workspace.urlKey).toBe(workspaceKey)
    const team = data.teams[0]
    const state = data.states.find(state => state.type === 'unstarted')!
    const issues = await seedFixtureIssues(request, workspaceKey, team.id, ['[audit] Queue check 1', '[audit] Queue check 2', '[audit] Queue check 3'], { stateId: state.id, assigneeId: data.viewer.id })
    await provide({ data, route: `/${workspaceKey}/team/${team.key}/all`, issues })
  },
})

export { expect }
