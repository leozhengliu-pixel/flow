/** OAuth consent (/oauth/authorize) wording shared by the page and its tests. */

import type { Team, TeamSettings } from '@/types/flow'

type Translate = (source: string) => string

/**
 * Not an OAuth scope: the reference app lists "Receive realtime updates about your workspace" whenever the application has a
 * webhook (after the requested scopes on the consent screen, and among the permissions in Settings › Applications).
 */
export const REALTIME_PERMISSION = 'realtime'

const WRITE_COVERS = ['create_issues', 'create_comments', 'timeSchedule:write']

/** The reference app lists `write` alone when it is requested: the narrower write scopes it covers are not repeated. */
export function consentPermissions(scopes: string[], labels: string[] = []) {
  const covered = scopes.includes('write') ? new Set(WRITE_COVERS) : new Set<string>()
  return scopes.map((scope, index) => ({ scope, label: OAUTH_SCOPE_LABELS[scope] || labels[index] || scope })).filter(item => !covered.has(item.scope))
}

/**
 * The reference app's team access choices for an app user: all public teams, all public teams and select other (private) teams,
 * only select teams, no team access.
 */
export type TeamMode = 'public' | 'mixed' | 'selected' | 'none'

/** The team access options in the reference app's order (the consent screen and Settings › Applications). */
export const TEAM_MODE_OPTIONS: [TeamMode, string][] = [['public', 'All public teams'], ['mixed', 'All public teams and select other teams…'], ['selected', 'Only select teams…'], ['none', 'No team access']]

/** The installation fields a team access choice saves: public teams for the first two, the picked teams for the middle two. */
export function teamAccessInput(mode: TeamMode, teamIds: string[]) {
  return { allPublicTeams: mode === 'public' || mode === 'mixed', teamIds: mode === 'mixed' || mode === 'selected' ? teamIds : [] }
}

/** The team access option an installation shows. */
export function installedTeamMode(allPublicTeams: boolean, teamIds: string[]): TeamMode {
  if (allPublicTeams) return teamIds.length ? 'mixed' : 'public'
  return teamIds.length ? 'selected' : 'none'
}

/**
 * The teams that "All public teams" leaves out, as the server decides it: people cannot read them without being members. The
 * restriction on who can join closes the team itself, not its sub-teams.
 */
export function closedTeamIds(teams: Team[], settings: Record<string, Pick<TeamSettings, 'access' | 'membershipRestriction' | 'parentTeamId'>> = {}) {
  const byId = new Map(teams.map(team => [team.id, team]))
  return teams.filter(team => {
    if (['members', 'owners'].includes(settings[team.id]?.membershipRestriction?.toLowerCase() ?? '')) return true
    const seen = new Set<string>()
    for (let id: string | undefined = team.id; id; id = settings[id]?.parentTeamId) {
      const current = byId.get(id)
      if (!current || seen.has(id) || current.private || current.retiredAt || current.archivedAt || ['private', 'restricted'].includes(settings[id]?.access?.toLowerCase() ?? '')) return true
      seen.add(id)
    }
    return false
  }).map(team => team.id)
}

/** Closed teams are offered, and marked, like private ones: an application reads them only when they are picked. */
export function withClosedTeams(teams: Team[], closed: string[]) {
  return teams.map(team => closed.includes(team.id) ? { ...team, private: true } : team)
}

/** The picked teams kept when the team access option changes: none for public teams, the private ones for "and select other teams". */
export function nextTeamSelection(mode: TeamMode, teamIds: string[], teams: { id: string; private?: boolean }[]) {
  if (mode === 'public' || mode === 'none') return []
  if (mode === 'mixed') return teamIds.filter(id => teams.find(team => team.id === id)?.private)
  return teamIds
}

/** The state of an actor=app consent for an application already installed in the workspace. */
export type InstalledConsent = { installedBy: string; installerName: string; createdAt: string; scopes: string[]; realtime: boolean }

/**
 * The reference app's consent screen for an installed application: "Existing permissions" are the installed scopes
 * (alphabetical by wording, without the realtime permission), "Requested permissions" the requested scopes it does not have yet
 * (in request order) and the realtime permission when the application has a webhook the installation was not
 * authorized for. Nothing requested means "<App> already installed" with Continue; otherwise "Update access".
 */
export function reconsentPermissions(installed: InstalledConsent, requested: string[], realtime: boolean) {
  const existing = consentPermissions(installed.scopes).sort((a, b) => a.label.localeCompare(b.label, 'en'))
  const covered = (scope: string) => installed.scopes.includes(scope) || installed.scopes.includes('write') && WRITE_COVERS.includes(scope)
  const added = consentPermissions(requested.filter(scope => !covered(scope)))
  if (realtime && !installed.realtime) added.push({ scope: REALTIME_PERMISSION, label: OAUTH_SCOPE_LABELS[REALTIME_PERMISSION] })
  return { existing, requested: added }
}

/** The reference app's permission wording; the server sends the same text as `scopeLabels`. */
export const OAUTH_SCOPE_LABELS: Record<string, string> = {
  read: 'Read access to your workspace',
  write: 'Write access to your workspace',
  admin: 'Admin access to manage settings and people',
  create_issues: 'Create issues for your workspace',
  create_comments: 'Create issue comments for your workspace',
  'timeSchedule:write': 'Create and modify time schedules for your workspace',
  'app:assignable': 'Assign issues and projects to the app in teams it can access',
  'app:mentionable': 'Mention app in issues, projects, and documents it can access',
  'initiative:read': 'Read data about initiatives in the workspace',
  'initiative:write': 'Read and write data about initiatives in the workspace',
  'customer:read': 'Read data about customers in the workspace',
  'customer:write': 'Read and write data about customers in the workspace',
  'release:read': 'Read releases in the workspace',
  'release:create': 'Create releases in the workspace',
  'releaseStage:update': 'Update release stages in the workspace',
  openid: 'Verify your identity',
  email: 'Read your email address',
  [REALTIME_PERMISSION]: 'Receive realtime updates about your workspace',
}

const OAUTH_ERRORS: Array<[RegExp, string]> = [
  [/^Could not find OAuth client with clientId (.*)\. Please check that you are logged into the correct workspace\.$/, 'Could not find OAuth client with clientId {value}. Please check that you are logged into the correct workspace.'],
  [/^Invalid scope: (.+)$/, 'Invalid scope: {value}'],
]

/** The server's error description, translated. */
export function oauthErrorMessage(value: unknown, t: Translate = source => source) {
  const message = value instanceof Error && value.message ? value.message : t('This authorization request could not be loaded.')
  for (const [pattern, template] of OAUTH_ERRORS) {
    const match = message.match(pattern)
    if (match) return t(template).replace('{value}', () => match[1])
  }
  return t(message)
}

