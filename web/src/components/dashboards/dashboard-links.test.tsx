import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { dashboardsPath, parseAppRoute } from '@/lib/app-routes'
import { makeBootstrap } from '@/test/fixtures'
import { DashboardsPage } from './dashboards-page'

vi.mock('@/lib/api', async original => ({
  ...await original<typeof import('@/lib/api')>(),
  fetchDashboards: async () => ({ items: [{
    id: 'd1', name: 'Reports', ownerId: 'user-1', visibility: 'workspace', shareToken: 'shared',
    teamIds: [], widgets: [], subscriberIds: [], createdAt: '', updatedAt: new Date().toISOString(),
  }] }),
  fetchDashboardResults: async () => ({ results: [] }),
}))

it('copies a dashboard address for the workspace that owns it', async () => {
  const user = userEvent.setup()
  const data = makeBootstrap({ favorites: [] })
  const workspace = data.workspace.urlKey
  const route = parseAppRoute(dashboardsPath(workspace, 'd1'))
  if (route.kind !== 'dashboards') throw new Error('Expected dashboard')
  render(<I18nProvider><DashboardsPage data={data} dashboardId={route.dashboardId} dashboardsHref={dashboardsPath(workspace)}
    onNavigate={vi.fn()} onExploreIssues={vi.fn()} onOpenResource={vi.fn()} onOpenSidebar={vi.fn()}
    onOpenCreate={vi.fn()} onOpenWidget={vi.fn()} resourceHref={vi.fn()}/></I18nProvider>)
  await user.click(await screen.findByRole('button', { name: 'Share' }))
  const link = new URL(await navigator.clipboard.readText())
  expect(link.pathname).toBe('/api/shared/dashboards/shared')
  expect(link.searchParams.get('workspace')).toBe(workspace)
})
