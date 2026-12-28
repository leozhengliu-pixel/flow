import { expect, it } from 'vitest'
import { makeBootstrap } from '@/test/fixtures'
import * as r from './app-routes'
import { agentSkillsSettingsBackHref, agentSkillsSettingsBackLink } from './agent-skills-settings-back-link'
import { documentAccessLink } from './document-access-api'
import { documentsRedirectPath } from './documents-redirect'
import { issueListContextPath, issueReturnPath } from './issue-navigation-context'
import { issueTemplateCreateUrl } from './issue-templates'
import { navigationReturnPath, projectsListOriginPath, sidebarOriginPath, workspacePath } from './navigation-context'
import { buildPrefilledIssueURL } from './prefilled-issue-url'
import { getAnchoredCommentRedirectPath } from './review-comment-navigation'
import { appRoutePath } from './route-preload'
import { savedViewLink, searchResultLink } from './search-result-link'
import { sidebarRoutePath } from './sidebar-route'
import { teamHomeTabPath } from './team-home-tab'

const w = 'workspace'
const id = 'a/b %2F?#雪'
const teamKey = 'ENG'
const slug = { slugId: id }
const viewId = id
const team = { teamKey }
const projectSlugId = 'plan'
const data = makeBootstrap({ teamMembers: [] })
const projects = r.projectsPath(w)
const state = { returnTo: projects }
const issue = { identifier: 'ENG-12', title: 'Plans & notes' }
const review = r.reviewPath(w, slug)
const template = { id, name: 'Example', priority: 1, labelIds: [], creator: data.viewer, createdAt: '', updatedAt: '' }
type Address = [string | undefined, r.AppRoute['kind'], Record<string, unknown>?, Record<string, string>?]
type Builder = Exclude<Extract<keyof typeof r, `${string}Path`>, "codingEnvironmentIdFromPath">
const routes = {
  workspaceRootPath: [r.workspaceRootPath(w), 'workspace-root'],
  newIssuePath: [r.newIssuePath(w, teamKey), 'new-issue', team],
  workspaceOnboardingPath: [r.workspaceOnboardingPath(), 'workspace-onboarding'],
  inboxPath: [r.inboxPath(w, 'priority'), 'inbox', { tab: 'priority' }],
  searchPath: [r.searchPath(w), 'search'],
  diaryPath: [r.diaryPath(w), 'diary'],
  welcomePath: [r.welcomePath(w), 'welcome'],
  meetingsPath: [r.meetingsPath(w), 'meetings'],
  meetingPath: [r.meetingPath(w, id), 'meeting', { meetingId: id }],
  automationsPath: [r.automationsPath(w), 'automations'],
  automationNewPath: [r.automationNewPath(w), 'automation-new'],
  automationPath: [r.automationPath(w, id, true), 'automation-detail', { automationId: id, editing: true }],
  automationRunsPath: [r.automationRunsPath(w, id, 'run'), 'automation-runs', { automationId: id, runId: 'run' }],
  teamBoardPath: [r.teamBoardPath(w, teamKey), 'team-board', team],
  teamTriagePath: [r.teamTriagePath(w, teamKey), 'team-triage', team],
  teamUpdatesPath: [r.teamUpdatesPath(w, teamKey), 'team-updates', team],
  teamUpdatePath: [r.teamUpdatePath(w, teamKey, id), 'team-update', { teamKey, updateId: id }],
  teamResourcesPath: [r.teamResourcesPath(w, teamKey), 'team-resources', team],
  teamLinksPath: [r.teamLinksPath(w, teamKey), 'team-links', team],
  pulseRootPath: [r.pulseRootPath(w), 'pulse', { bare: true }],
  pulsePath: [r.pulsePath(w, 'popular'), 'pulse', { view: 'popular' }],
  pulseViewPath: [r.pulseViewPath(w, id, 'edit'), 'pulse', { viewId, viewMode: 'edit' }],
  pulseNewViewPath: [r.pulseNewViewPath(w), 'pulse', { viewMode: 'new' }],
  myIssuesPath: [r.myIssuesPath(w), 'my-issues', { view: 'assigned' }],
  reviewsPath: [r.reviewsPath(w, 'created'), 'reviews', { view: 'created' }],
  reviewPath: [review, 'review', { reviewSlug: id, tab: 'overview' }],
  reviewAgentPath: [r.reviewAgentPath(w, slug, id), 'review', { reviewSlug: id, tab: 'changes' }, { agentSessionId: id }],
  workspaceIssuesPath: [r.workspaceIssuesPath(w), 'workspace-issues', { view: 'all' }],
  membersPath: [r.membersPath(w), 'workspace-members'],
  memberProfilePath: [r.memberProfilePath(w, id, 'created'), 'member-profile', { username: id, view: 'created' }],
  customersPath: [r.customersPath(w), 'workspace-customers'],
  documentsPath: [r.documentsPath(w), 'documents'],
  analyticsPath: [r.analyticsPath(w), 'analytics'],
  dashboardsPath: [r.dashboardsPath(w, id), 'dashboards', { dashboardId: id }],
  dashboardWidgetPath: [r.dashboardWidgetPath(w, 'dash', id), 'dashboards', { dashboardId: 'dash', widgetId: id }],
  dashboardsNewPath: [r.dashboardsNewPath(w), 'dashboards', { creating: true }],
  teamDashboardsPath: [r.teamDashboardsPath(w, teamKey), 'dashboards', team],
  teamDashboardsNewPath: [r.teamDashboardsNewPath(w, teamKey), 'dashboards', { teamKey, creating: true }],
  customerPath: [r.customerPath(w, { name: 'A & B', id: 'client_123456789012' }), 'customer', { customerSlugId: 'a-b-123456789012' }],
  releaseNotePath: [r.releaseNotePath(w, id), 'release-note', { releaseNoteId: id }],
  labelGroupPath: [r.labelGroupPath(w, 'project', id), 'label', { groupId: id, resourceType: 'project' }],
  labelPath: [r.labelPath(w, 'initiative', id), 'label', { resourceName: id, resourceType: 'initiative' }],
  documentPath: [r.documentPath(w, slug), 'document', { documentSlugId: id }],
  draftsPath: [r.draftsPath(w), 'drafts'],
  agentPath: [r.agentPath(w, id), 'agent', { chatSlug: id }],
  codingSessionPath: [r.codingSessionPath(w, id), 'coding-session', { sessionId: id }],
  newAgentSkillPath: [r.newAgentSkillPath(w), 'settings', { agentSkillMode: 'new' }],
  agentSkillPath: [r.agentSkillPath(w, id), 'settings', { agentSkillId: id }],
  releasePipelinesPath: [r.releasePipelinesPath(w), 'releases'],
  newReleasePipelinePath: [r.newReleasePipelinePath(w), 'settings', { releasePipelineMode: 'new' }],
  releasePipelinePath: [r.releasePipelinePath(w, id, 'archive'), 'release-pipeline', { pipelineSlug: id, tab: 'archive' }],
  releasePath: [r.releasePath(w, 'pipe', id), 'release', { pipelineSlug: 'pipe', releaseSlug: id }],
  releasePipelineSettingsPath: [r.releasePipelineSettingsPath(w, id), 'settings', { releasePipelineSlug: id }],
  asksPath: [r.asksPath(w), 'asks'],
  loopsPath: [r.loopsPath(w), 'loops'],
  newLoopPath: [r.newLoopPath(w, teamKey), 'loop-editor', team],
  loopsViewPath: [r.loopsViewPath(w, 'mine'), 'loops', { view: 'mine' }],
  loopPath: [r.loopPath(w, id), 'loop', { loopId: id }],
  editLoopPath: [r.editLoopPath(w, id), 'loop-editor', { loopId: id }],
  loopRunPath: [r.loopRunPath(w, id, 'run'), 'loop-run', { loopId: id, runId: 'run' }],
  teamArchivePath: [r.teamArchivePath(w, teamKey, 'projects'), 'team-archive', { teamKey, tab: 'projects' }],
  teamsPath: [r.teamsPath(w), 'workspace-teams'],
  newTeamPath: [r.newTeamPath(w), 'new-team'],
  codingEnvironmentPath: [r.codingEnvironmentPath(w, id), 'settings', { page: 'coding-environments' }],
  apiKeysSettingsPath: [r.apiKeysSettingsPath(w), 'settings', { apiView: 'keys' }],
  webhookSettingsPath: [r.webhookSettingsPath(w, id), 'settings', { webhookId: id }],
  settingsPath: [r.settingsPath(w, 'team', teamKey, 'templates', 'issue/new'), 'settings', { teamKey, teamSection: 'templates', teamSubPath: 'issue/new' }],
  usageSettingsPath: [r.usageSettingsPath(w, 'loop-limits'), 'settings', { usageView: 'loop-limits' }],
  newAPIKeyPath: [r.newAPIKeyPath(w), 'settings', { apiKeyMode: 'new' }],
  newSigningKeyPath: [r.newSigningKeyPath(w), 'settings', { signingKeyMode: 'new' }],
  apiKeyPath: [r.apiKeyPath(w, id), 'settings', { apiKeyId: id }],
  apiKeyEditPath: [r.apiKeyEditPath(w, id), 'settings', { apiKeyId: id, apiKeyMode: 'edit' }],
  newIssueTemplatePath: [r.newIssueTemplatePath(w, true), 'settings', { issueTemplateMode: 'new-form' }],
  issueTemplateEditPath: [r.issueTemplateEditPath(w, id), 'settings', { issueTemplateId: id }],
  newProjectTemplatePath: [r.newProjectTemplatePath(w), 'settings', { projectTemplateMode: 'new' }],
  projectTemplateEditPath: [r.projectTemplateEditPath(w, id), 'settings', { projectTemplateId: id }],
  identityProviderSettingsPath: [r.identityProviderSettingsPath(w, id), 'settings', { identityProviderId: id }],
  applicationSettingsPath: [r.applicationSettingsPath(w, id), 'settings', { applicationId: id }],
  installedApplicationPath: [r.installedApplicationPath(w, id), 'settings', { applicationId: id, page: 'applications' }],
  applicationNewPath: [r.applicationNewPath(w, 'name=A%26B'), 'settings', { applicationId: 'new' }, { name: 'A&B' }],
  applicationEditPath: [r.applicationEditPath(w, id), 'settings', { applicationId: id, applicationMode: 'edit' }],
  integrationSettingsPath: [r.integrationSettingsPath(w, id), 'settings', { integrationSlug: id }],
  enabledIntegrationsSettingsPath: [r.enabledIntegrationsSettingsPath(w), 'settings', { integrationSlug: 'enabled' }],
  jiraSyncNewPath: [r.jiraSyncNewPath(w), 'settings', { jiraSyncMode: 'new' }],
  jiraSyncEditPath: [r.jiraSyncEditPath(w, id), 'settings', { jiraProjectId: id }],
  asksSlackSettingsPath: [r.asksSlackSettingsPath(w, id), 'settings', { asksIntegrationId: id }],
  newAsksEmailIntakePath: [r.newAsksEmailIntakePath(w), 'settings', { asksEmailIntakeMode: 'new' }],
  workspaceSavedViewPath: [r.workspaceSavedViewPath(w, id), 'workspace-saved-view', { viewId }],
  workspaceSavedViewEditPath: [r.workspaceSavedViewEditPath(w, id), 'workspace-saved-view', { viewId, editing: true }],
  teamIssuesPath: [r.teamIssuesPath(w, teamKey), 'team-issues', team],
  teamHomePath: [r.teamHomePath(w, teamKey), 'team-overview', team],
  teamDocumentsPath: [r.teamDocumentsPath(w, teamKey), 'team-documents', team],
  teamLoopsPath: [r.teamLoopsPath(w, teamKey), 'team-loops', team],
  teamMembersPath: [r.teamMembersPath(w, teamKey), 'team-members', team],
  teamCyclesPath: [r.teamCyclesPath(w, teamKey), 'team-cycles', team],
  currentCyclePath: [r.currentCyclePath(w, teamKey), 'cycle', { teamKey, cycleId: 'active' }],
  upcomingCyclePath: [r.upcomingCyclePath(w, teamKey), 'cycle-upcoming', team],
  cyclePath: [r.cyclePath(w, teamKey, { number: 7 }), 'cycle', { teamKey, cycleId: '7' }],
  teamSavedViewPath: [r.teamSavedViewPath(w, teamKey, id), 'team-saved-view', { teamKey, viewId }],
  teamSavedViewEditPath: [r.teamSavedViewEditPath(w, teamKey, id), 'team-saved-view', { teamKey, viewId, editing: true }],
  workspaceViewsPath: [r.workspaceViewsPath(w), 'workspace-views', { resource: 'issues' }],
  workspaceViewsNewPath: [r.workspaceViewsNewPath(w), 'workspace-views-new', { resource: 'issues' }],
  teamViewsPath: [r.teamViewsPath(w, teamKey), 'team-views', team],
  teamViewsNewPath: [r.teamViewsNewPath(w, teamKey), 'team-views-new', team],
  projectsPath: [projects, 'projects'],
  initiativesPath: [r.initiativesPath(w), 'initiatives', { view: 'active' }],
  teamInitiativesPath: [r.teamInitiativesPath(w, teamKey), 'team-initiatives', team],
  initiativePath: [r.initiativePath(w, slug, 'view', 'v'), 'initiative', { initiativeSlugId: id, tab: 'view', viewId: 'v' }],
  teamProjectsPath: [r.teamProjectsPath(w, teamKey), 'team-projects', team],
  projectsNewViewPath: [r.projectsNewViewPath(w), 'projects-new-view'],
  projectsSavedViewPath: [r.projectsSavedViewPath(w, id), 'projects-saved-view', { viewId }],
  projectsSavedViewEditPath: [r.projectsSavedViewEditPath(w, id), 'projects-saved-view', { viewId, editing: true }],
  teamProjectsNewViewPath: [r.teamProjectsNewViewPath(w, teamKey), 'team-projects-new-view', team],
  teamProjectsSavedViewPath: [r.teamProjectsSavedViewPath(w, teamKey, id), 'team-projects-saved-view', { teamKey, viewId }],
  teamProjectsSavedViewEditPath: [r.teamProjectsSavedViewEditPath(w, teamKey, id), 'team-projects-saved-view', { teamKey, viewId, editing: true }],
  issuePath: [r.issuePath(w, issue), 'issue', { identifier: issue.identifier }],
  projectPath: [r.projectPath(w, slug), 'project', { projectSlugId: id }],
  projectSavedViewPath: [r.projectSavedViewPath(w, projectSlugId, id), 'project-saved-view', { projectSlugId, viewId }],
  projectSavedViewEditPath: [r.projectSavedViewEditPath(w, projectSlugId, id), 'project-saved-view', { projectSlugId, viewId, editing: true }],
} satisfies Record<Builder, Address>

const links: Record<string, Address> = {
  ...routes,
  appRoutePath: [appRoutePath(new URL(review, location.origin)), 'review', { reviewSlug: id }],
  savedViewLink: [savedViewLink(data, { id, name: 'Example', description: '', scope: 'workspace', view: 'all', filters: [], display: {}, createdAt: '', updatedAt: '' }), 'workspace-saved-view', { viewId }],
  agentSkillsSettingsBackHref: [agentSkillsSettingsBackHref(w), 'settings', { page: 'agents' }],
  agentSkillsSettingsBackLink: [agentSkillsSettingsBackLink(w).href, 'settings', { page: 'agents' }],
  documentAccessLink: [documentAccessLink({ path: r.documentPath(w, slug) }), 'document', { documentSlugId: id }],
  documentsRedirectPath: [documentsRedirectPath(data), 'team-documents', { teamKey: data.teams[0].key }],
  issueListContextPath: [issueListContextPath(state, w), 'projects'],
  issueReturnPath: [issueReturnPath(state, w), 'projects'],
  issueTemplateCreateUrl: [issueTemplateCreateUrl(data, template), 'workspace-issues', { view: 'all' }, { create: '1', template: id }],
  navigationReturnPath: [navigationReturnPath(state, w, '/'), 'projects'],
  projectsListOriginPath: [projectsListOriginPath(state, w), 'projects'],
  sidebarOriginPath: [sidebarOriginPath(state, r.issuePath(w, issue), w), 'projects'],
  workspacePath: [workspacePath(projects, w), 'projects'],
  buildPrefilledIssueURL: [buildPrefilledIssueURL({ ...data.issues[0], title: id }, data, location.origin + '/'), 'new-issue', { teamKey: data.issues[0].team.key }, { title: id }],
  getAnchoredCommentRedirectPath: [getAnchoredCommentRedirectPath({ reviewPath: review, events: [], targetCommentHash: 'comment-1' }), 'review', { reviewSlug: id }],
  searchResultLink: [searchResultLink(data, { ...issue, id, type: 'issue', score: 1 }), 'issue', { identifier: issue.identifier }],
  sidebarRoutePath: [sidebarRoutePath(r.parseAppRoute(review)), 'reviews'],
  teamHomeTabPath: [teamHomeTabPath(w, teamKey, 'members'), 'team-members', team],
}

it.each(Object.entries(links))('opens the address produced by %s', (name, [address, kind, fields, query]) => {
  expect(address).toBeTruthy()
  const url = new URL(address!, location.origin)
  const workspace = kind === 'workspace-onboarding' ? {} : { workspaceSlug: w }
  expect(r.parseAppRoute(url.pathname, url.search)).toMatchObject({ kind, ...workspace, ...fields })
  if (query) expect(Object.fromEntries(url.searchParams)).toMatchObject(query)
  if (name === 'codingEnvironmentPath') expect(r.codingEnvironmentIdFromPath(url.pathname)).toBe(id)
})
