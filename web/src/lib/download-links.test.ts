import { expect, it } from 'vitest'
import { dashboardExportURL, exportDownloadUrl, migrationBundleDownloadUrl, migrationManifestDownloadUrl } from './api'
import { dashboardsPath } from './app-routes'

it('names the selected workspace in native download links', () => {
  const previous = location.href
  history.replaceState(null, '', dashboardsPath('second', 'd1'))
  try {
    for (const [address, path] of [
      [dashboardExportURL('d1'), '/api/dashboards/d1/export'],
      [exportDownloadUrl('job'), '/api/exports/job/download'],
      [migrationBundleDownloadUrl('second'), '/api/migrations/bundle'],
      [migrationManifestDownloadUrl('job', 'second'), '/api/migrations/job/manifest'],
    ]) {
      const link = new URL(address, location.origin)
      expect(link.pathname).toBe(path)
      expect.soft(link.searchParams.get('workspace'), path).toBe('second')
    }
  } finally { history.replaceState(null, '', previous) }
})
