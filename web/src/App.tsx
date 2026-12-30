import { syncWorkerWorkspaces } from "@/lib/service-worker";
import { overlayUserSettings, USER_SETTINGS_OVERRIDES_EVENT } from "@/lib/user-settings-overrides";
import { COMMENT_ACTION_RESOLVED, COMMENT_ACTIONS_CHANGED, refreshCommentActionsOnReconnect, type CommentActionResolution } from '@/lib/comment-actions';
import { DESKTOP_LAYOUT_QUERY } from '@/lib/layout-breakpoints';
import {
  Suspense,
  lazy,
  startTransition,
  useCallback,
  useEffect,
  useEffectEvent,
  useLayoutEffect,
  useMemo,
  useReducer,
  useRef,
  useState,
  type ReactNode,
  type SetStateAction,
} from "react";
import { AgentCursorGlyph, AgentHistoryGlyph } from "@/components/ui/agent-glyph";
import { AppConnectionError, AppStartup } from '@/components/layout/app-startup';
import { createBootstrapRequest, readStartupIdentity, releaseEarlyStartup, settleBootstrapRequest, startupRetryDelay, takeStartup, type BootstrapRequest } from '@/lib/startup';
import { acceptAuthSession, logoutEpoch, markSignedOut, readAuthSession } from '@/lib/api-startup';
import { setRuntimePreferences, setWorkspaceRuntimePreferences } from '@/lib/runtime-preferences';
import { AuthenticationPolicyPage } from '@/components/auth/authentication-policy-page';
import {
  addSubscription,
  batchDeleteIssues, batchUpdateIssues,
  createComment,
  createCustomer,
  createCustomerRequest,
  createDocument,
  createInitiative,
  createInitiativeComment,
  createInitiativeResource,
  createInitiativeReminder,
  createInitiativeUpdate,
  createInitiativeUpdateComment,
  createIssue,
  createIssueLink,
  createIssueLoopRun,
  createIssueReminder,
  createProject,
  createProjectReminder,
  createProjectComment,
  createProjectMilestone,
  createProjectResource,
  createProjectUpdate,
  createProjectUpdateComment,
  createRelation,
  createSavedView,
  shareSavedView,
  createTeam,
  createWorkspace,
  createWorkspaceLabel,
  createWorkspaceIssueTemplate,
  deleteAttachment,
  deleteComment,
  deleteCustomer,
  deleteInitiative,
  deleteInitiativeComment,
  deleteInitiativeResource,
  deleteInitiativeUpdate,
  deleteIssue,
  deleteProject,
  deleteProjectComment,
  deleteProjectMilestone,
  deleteProjectResource,
  deleteProjectUpdate,
  deleteRelation,
  deleteSavedView,
  unshareSavedView,
  deleteWorkspace,
  fetchAccountBootstrap,
  fetchBootstrap,
  fetchIssueHistory,
  fetchIssueRecord,
  fetchIssueRelated,
  fetchVisibleIssueIds,
  fetchIssueRecordContext,
  fetchInboxNotifications,
  logoutAccount,
  listProjectRelations,
  recordRecentResource,
  removeSubscription,
  reorderProjectMilestones,
  setProjectDisplayDefault,
  setLastWorkspace,
  startCycle as startCycleRequest,
  toggleCommentReaction,
  toggleInitiativeCommentReaction,
  toggleInitiativeUpdateReaction,
  toggleIssueReaction,
  toggleProjectCommentReaction,
  toggleProjectUpdateReaction,
  resolveProjectComment,
  setProjectThreadSubscription,
  updateComment,
  resolveComment,
  updateAgentSession as updateAgentSessionRequest,
  updateCustomer,
  updateCycle as updateCycleRequest,
  updateCycleSettings,
  updateInitiative,
  updateInitiativeComment,
  updateInitiativeResource,
  updateInitiativeUpdate,
  updateIssue,
  updateProject,
  updateProjectComment,
  updateProjectMilestone,
  updateProjectResource,
  updateProjectUpdate,
  updateReview,
  updateRelease,
  updateSavedView,
  updateWorkspace,
  updateWorkspaceSettings,
  updateUserSettings,
  updateWorkspacePreferences,
  uploadProjectUpdateAttachment,
  deleteProjectUpdateAttachment,
  uploadInitiativeUpdateAttachment,
  uploadAttachment,
  type AttachmentUploadOptions,
  ApiError,
  listDocumentComments,
  listDocumentDrafts,
  listDrafts,
  listIssueRecords,
  listReviews,
} from "@/lib/api";
import type {
  AccountBootstrap,
  AuthSession,
  BootstrapData,
  Comment,
  Customer,
  CustomerMutationInput,
  Cycle,
  CycleMutationInput,
  CycleSettingsMutationInput,
  Dashboard,
  Draft,
  Initiative,
  InitiativeMutationInput,
  InitiativeUpdate,
  Issue,
  IssueLabel,
  IssueRelationType,
  IssueUpdateInput,
  Loop,
  Project,
  ProjectRelation,
  ThreadSubscriptionState,
  ProjectUpdate,
  Release,
  SavedView,
  SavedViewMutationInput,
  Team,
  TeamRole,
  Workspace,
  WorkspaceMembership,
  WorkspaceMutationInput,
  SearchResult,
  SearchResourceType,
  UserSettings,
} from "@/types/flow";
import { deriveResourceCounts } from "@/lib/resource-counts";
import { resolvedTeamSettings } from "@/lib/team-hierarchy";
import { Sidebar, type PageId } from "@/components/layout/sidebar";
import { SkipToContent } from "@/components/layout/skip-to-content";
import { workspaceFeatureEnabled } from "@/components/layout/sidebar-customization-state";
import { issueListContextPath, issueReturnPath } from '@/lib/issue-navigation-context';
import { WorkspaceBootShell } from "@/components/layout/workspace-boot-shell";
import { issueDetailPane } from "@/lib/issue-detail-boot";
import {
  carryNavigationHydration,
  clearNavigationCache,
  hydrateWorkspaceNavigation,
  navigationCacheGeneration,
  readNavigationCache,
  writeRecoveredNavigationCache,
  writeNavigationCacheWhenIdle,
  readRememberedWorkspace,
  rememberWorkspace,
  withoutSnapshotIssues,
} from "@/lib/navigation-cache";
import { holdSnapshotWrites, rejectSnapshotWrites, releaseSnapshotWrites, setSnapshotConfirmationRetry, setSnapshotWriteAuthorityCheck } from '@/lib/snapshot-write-gate';
import { createProjectDocument, hasCreatedDocumentBody, refreshAfterConfirmedWrite, withCreatedDocument, withCreatedProject, withCreatedProjectResource, withUpdatedInitiative, updatedMilestone, updatedProject } from '@/lib/confirmed-write';
import { DocumentPagePlaceholder } from '@/components/documents/document-page-placeholder';
import { ReviewsLoading } from '@/components/reviews/reviews-topbar';
import type { DocumentBreadcrumbRecord } from '@/components/documents/document-breadcrumb';
import { createSnapshotWriteAuthorityCheck } from '@/lib/snapshot-write-authority';
import { rememberChatPlatform } from '@/lib/chat-platform';
import { rememberTrashRetention } from '@/lib/trash-retention';
import { rememberUploadLimit } from '@/lib/upload-limit';
import { fetchUserSettings, fetchWorkspacePreferences, listLoops } from '@/lib/api';
import { readAgentHistory } from '@/lib/agent-history';
import { getAgentSession, listAgentSkills } from '@/lib/api';
import type { AgentSession, ReleasePipeline } from "@/types/flow";
import { useIssuesById, useLinkedIssue } from '@/components/issue/use-issues-by-id';
import { creatablePipelines, releasesAvailable, routePipeline } from "@/components/command/release-command-model";
import { navigationAncestorJump, navigationReturnPath, navigationLabel, navigationTrail, projectsListOriginPath, sidebarOriginPath, reviewsOriginView, issueSequenceIDs } from '@/lib/navigation-context';
import { issueNavigationCursor, type IssueNavigationCursor } from '@/lib/paged-issue-navigation';
import type {
  IssueOptionsActions,
  IssueConversionKind,
  RelatedIssueCreationKind,
} from "@/components/issue/issue-options-menu";
import { ErrorState, SkeletonRows } from "@/components/state/state-view";
import { LoadingContainer } from "@/components/ui/loading-caret";
import { OrganizationNotFound } from "@/components/workspace/organization-not-found";
import { confirmAction } from "@/components/ui/action-dialog-service";
import { toast } from "@/lib/toast";
import { reportIssueUpdateError } from "@/lib/issue-update-errors";
import { uploadCreatedIssueFiles } from "@/lib/issue-uploads";
import { toastInitiativeCreated, toastIssueCreated, toastIssueCreatedInPlace, toastProjectCreated } from "@/lib/created-toasts";
import type {
  ProjectCreateInput,
  ProjectMutationInput,
} from "@/components/projects-page/projects-page";
import type { NewProjectDraft } from "@/components/projects-page/new-project-dialog";
import { LabelActions } from "@/components/workspace/label-page-toolbar";
import { lazyPage } from "@/lib/lazy-page";
import { WorkspaceOnboarding, WelcomeOnboarding, WorkspaceDirectoryPage, MemberProfilePage, TeamOverviewPage, SettingsPage, AuthPage, AuthTokenPage, AuthErrorPage, AuthGoogleCallbackPage, MobileAuthPage, InviteLinkAccept, OAuthAuthorizePage, CompleteOAuthView, CompleteFigmaAuthView, CompleteSentryAuthView, AuthDesktopRedirectFigma, WorkspaceSearchPage, WorkspaceOperationsPage, DocumentPage, WorkspaceSecondaryPage, AnalyticsDashboardPage, DashboardsPage, CustomerDetailPage, InboxAppPage, ProjectsPage, ProjectDetailPage, MyIssuesPage, IssueExplorerPage, ViewsPage, InitiativesPage, InitiativeDetailPage, CyclesPage, CycleDetailPage, PulsePage, TeamArchivePage, ReviewsPage, AgentPage, CodingSessionPage, AgentChatPanel, LoopsPage, DetailPane, CommandMenu, BulkActionBar, CreateIssueDialog } from "@/lib/route-pages";
import { AgentChatHistoryPopover } from "@/components/agent/agent-chat-history-popover";
import { FlowTooltip } from "@/components/ui/tooltip";
import { OPEN_FLOATING_AGENT_EVENT, type FloatingAgentRequest } from "@/components/agent/agent-floating-request";
import { CREATE_ISSUE_INLINE_EVENT, type InlineIssueInput, type InlineIssueRequest } from "@/components/editor/selection-issue";
import { AGENT_PAGE_ASK_EVENT } from "@/components/agent/agent-ask-request";
import { pushAgentSession } from "@/components/agent/use-agent-reply-follow";
import { documentsRedirectPath } from "@/lib/documents-redirect";
import { deleteIssueSelection, deleteLimitMessage, issueToExplorerRow, noteIssueReply, readBulkIssues } from "@/components/issue-explorer/issue-explorer-model";
import type { MyIssuesCreateContext } from "@/components/my-issues/my-issues-list";
import { createIssueShortcutContext, projectCreateIssueContext } from "@/lib/create-issue-shortcut";
import { useLocation, useNavigationType } from "react-router-dom";
import { useRouteNavigation } from "@/hooks/use-route-navigation";
import { historyComments, IssueHistoryRequests, useIssueHistory } from "@/hooks/use-issue-history";
import { useLatestRef, useStableCallback } from "@/hooks/use-latest-ref";
import { usePrefilledIssueRoute } from "@/hooks/use-prefilled-issue-route";
import { applyDocumentTitle, routeInfo } from "@/lib/route-info";
import { useAccountLanguage, useI18n } from "@/i18n/i18n";
import { RouteNotFound } from "@/components/layout/route-not-found";
import {
  agentPath,
  canCanonicalizeRoute,
  newAgentSkillPath,
  apiKeyPath,
  apiKeyEditPath,
  dashboardWidgetPath,
  dashboardsPath,
  dashboardsNewPath,
  customersPath,
  draftsPath,
  customerPath,
  cyclePath,
  documentPath,
  editLoopPath,
  loopPath,
  loopRunPath,
  loopsPath,
  loopsViewPath,
  workspaceRootPath,
  inboxPath,
  initiativePath,
  initiativesPath,
  teamInitiativesPath,
  issuePath,
  issueTemplateEditPath,
  integrationSettingsPath,
  jiraSyncNewPath,
  jiraSyncEditPath,
  asksSlackSettingsPath,
  newAsksEmailIntakePath,
  membersPath,
  memberProfileHandle,
  memberByProfile,
  linkedLabel,
  memberProfilePath,
  myIssuesPath,
  newReleasePipelinePath,
  newIssueTemplatePath,
  newAPIKeyPath,
  newSigningKeyPath,
  newProjectTemplatePath,
  newTeamPath,
  parseAppRoute,
  withUpdateFragment,
  isProjectListRoute,
  projectPath,
  projectSavedViewPath,
  projectSavedViewEditPath,
  projectTemplateEditPath,
  projectsNewViewPath,
  projectsPath,
  projectsSavedViewPath,
  projectsSavedViewEditPath,
  pulsePath,
  pulseViewPath,
  pulseNewViewPath,
  releasePath,
  releasePipelinesPath,
  releasePipelineSettingsPath,
  reviewPath,
  reviewAgentPath,
  reviewsPath,
  searchPath,
  routeBelongsToWorkspace,
  savedViewPathId,
  teamCyclesPath,
  teamArchivePath,
  teamDocumentsPath,
  teamDashboardsPath,
  teamDashboardsNewPath,
  teamHomePath,
  teamIssuesPath,
  teamTriagePath,
  teamProjectsNewViewPath,
  teamProjectsPath,
  teamProjectsSavedViewPath,
  teamProjectsSavedViewEditPath,
  teamSavedViewPath,
  teamSavedViewEditPath,
  teamsPath,
  teamViewsNewPath,
  teamViewsPath,
  upcomingCyclePath,
  workspaceIssuesPath,
  workspaceOnboardingPath,
  welcomePath,
  workspaceSavedViewPath,
  workspaceSavedViewEditPath,
  usageSettingsPath,
  workspaceViewsNewPath,
  workspaceViewsPath,
  settingsPath,
  type AppRoute,
} from "@/lib/app-routes";
import { findDocumentBySlugSuffix } from "@/lib/document-slug";
import { findBySlugRef, findLoopByRef } from "@/lib/resource-slug";
import { rememberTeamHomeTab, teamHomeTab, teamHomeTabOf, teamHomeTabPath } from "@/lib/team-home-tab";
import { issueDeleteConfirmation, issueDeleteDescription } from "@/lib/issue-delete-confirmation";
import { OPEN_COMMAND_MENU_EVENT } from "@/components/command/command-context";
import type { CommandPage } from "@/components/command/context-commands";
import { navigationPageLabels } from "@/components/command/navigation-commands";
import { currentCyclePath } from "@/lib/app-routes";
import type { CreateIssueInput } from "@/components/create-issue/create-issue-dialog";
import { useComposerOpen } from "@/components/create-issue/use-composer-open";

function mergeProjectRelations(data: BootstrapData, projectId: string, relations: ProjectRelation[]) {
  const unrelated = (data.projectRelations ?? []).filter(relation => relation.projectId !== projectId && relation.relatedProjectId !== projectId)
  return [...unrelated, ...relations]
}

/**
 * The server is the only authority for inbox rows. A navigation snapshot read
 * from disk may predate a delete, so replace its notifications instead of
 * merging the cached ones back in.
 */
async function fetchAllInboxNotifications(): Promise<BootstrapData['notifications']> {
  const items: BootstrapData['notifications'] = []
  const seen = new Set<string>()
  let cursor: string | undefined
  for (let page = 0; page < 20; page += 1) {
    const result = await fetchInboxNotifications(`?limit=500&includeSnoozed=true${cursor ? `&cursor=${encodeURIComponent(cursor)}` : ''}`)
    for (const notification of result.notifications ?? []) {
      if (seen.has(notification.id)) continue
      seen.add(notification.id)
      items.push(notification)
    }
    if (!result.hasMore || !result.nextCursor) break
    cursor = result.nextCursor
  }
  return items
}

import { useWorkspaceRealtime } from "@/hooks/use-workspace-realtime";
import { useRouteDocument } from "@/hooks/use-route-document";
import { applyProjectBody, documentContentPending, loadProjectBody, projectDescriptionPending, retainLoadedBodies } from '@/lib/resource-bodies';
import { useProjectBody } from '@/hooks/use-project-body';
import { isPulseRealtimeEvent, pulseSidebarPath, pulseUnread } from "@/components/pulse/pulse-unread";
import { beginProjectEdit, confirmProjectReads, retiredProjectRead } from "@/lib/project-journal";
import { ProjectUpdateDates, projectUpdatesSnapshot, rebaseBootstrapProjectUpdates, requestEntityUpdates, useEntityUpdatesLoader, useRequestEntityUpdates } from "@/lib/entity-updates";
import { applyFavoriteDelta, FAVORITES_CHANGED, overlayPendingFavoriteIntents, toggleFavoriteFor } from '@/lib/favorites';
import { applyTeamResourcesChange, onTeamResourcesChange, refreshTeamResourcesForEvent } from '@/lib/team-resource-sync';
import { fetchResourcePreferences, mergeResourcePreferences, RESOURCE_PREFERENCES_UPDATED, type ResourcePreferences } from '@/lib/resource-preferences';
import { useDesktopNotifications } from "@/hooks/use-desktop-notifications";
import { useSaveBrowserTimeZone } from "@/hooks/use-browser-timezone";
import { subscriptionAfterGenericDelete } from "@/lib/subscription-records";
import { inboxUnread, useInboxUnreadCount } from "@/lib/inbox-unread";
import { LOOP_RUN_ACTIVITY_EVENT, isLoopRunSignal, loopRunActivity } from "@/lib/loop-run-activity";
import { AGENT_TASK_ACTIVITY_EVENT } from "@/lib/application-agents";
import { confirmedIssueChoices, createIssueChoices, IssueChoices, sendIssueChoices, uncertainIssueWrite } from "@/lib/issue-label-choices";
import { labelsForResource, registerLabelGroups, isIssueChoice, labelChoice, subscriberChoice } from "@/lib/labels";
import { applyAccountTheme, themeNeedsAccountSync } from "@/lib/theme";
import { persistUserSettings } from "@/lib/settings-persistence";
import { useExitPresence } from '@/components/ui/motion';

import { PeopleProvider } from '@/components/property/people-provider'
import { WorkspaceStoreProvider } from '@/store/application-store-context'
import { migratedSyncSignal, syncBootstrapRequestKey, syncClientFor, syncScopeMatches, SyncResetRequired, type SyncClient, type SyncSurface } from '@/lib/sync-client'
import { clearUnlistedLocalStores, hasLocalStore, keepLocalWorkspaceOpen, LOCAL_STARTUP_ISSUE_LIMIT, onLocalStoreSessionEnd, retainedLocalAuthority } from '@/lib/local-store-db'
import { applyLocalIssueView, localStoreEnabled } from '@/lib/local-store-model'
import { createLocalStoreShadow } from '@/lib/local-store-shadow'
import { authorizedPreload, loadLocalWorkspace, localStoreCursor, localStoreLoadedWorkspace, localStoreRoute, workspaceIssuesRefreshView, type LocalStartup } from '@/lib/local-store-resume'
import type { IssueExplorerPageProps } from '@/components/issue-explorer'
import { discardLocalIssueHistory, loadLocalIssueHistory, localSliceScope, preloadIssueVisit, type IssueVisit } from '@/lib/local-store-slices'
import { titleRecoveryOnSave, titleRecoveryKey } from '@/lib/issue-title-recovery'
import { issueQueueKey } from '@/lib/issue-mutation-queue'
import { hasPendingIssueEdit, queueDurableIssueEdit, type LocalOutboxView } from '@/lib/local-store-outbox'
import { locallyCreatedAgentSession } from '@/lib/scale-activate-a-agent-echo'
import { waitForRead } from '@/lib/wait-for-visibility'
import { readRefused, retryAfter, retryRead, waitToRetry, transientReadFailure } from '@/lib/read-retry'
import { request, abortableDelay, cancelPendingReads, currentReadSession, currentWriteSession, isConnectivityError, realtimeClientId, singleReadAttempt } from '@/lib/api-client'
import { useOnlineStatus } from '@/hooks/use-online-status'
import { isDraftOlder } from '@/lib/draft-autosave'
import { deferViewerDrafts, loadViewerDrafts, pendingViewerDrafts } from '@/lib/viewer-drafts'
import { applyResourceDocument, documentBodyLoaded, fetchResourceSurfaceBootstrap, loadOpenResourceDocument, loadResourceDocument, loadResourceComments, openResourceDocumentMissing, refreshResourceDocument, refreshResourceDocumentBaseline, resourceSyncSurface, resourceTrashedDocument, resourceWindowStale } from '@/lib/resource-window-adapters'
import { fetchResourceDocument } from '@/lib/resource-window-transport'
import { queryWindowSyncSurface } from '@/lib/query-window-surfaces'
import { mixedIssueEdits } from '@/lib/realtime-event-queue'
import { applyLabelStateRename, applyRealtimePatch, canApplyRealtimePatch, isLabelStateRenameEvent, foreignIssueUpdates, linkRemoteIssues } from '@/store/apply-realtime-patch'
import { classifyRealtimeEvent } from '@/lib/realtime-dispatch'
import { inaccessible as inaccessibleResource, removeDocument, removeProject as removeCachedProject, runEntityPlan, upsertDocument } from '@/lib/realtime-entity-sync'
import { createRealtimeCoalescer } from '@/lib/realtime-bootstrap-coalescer'

import { applyMemberStatusChange, memberStatusChange } from '@/lib/member-status-realtime'
import { ActiveTeamProvider } from '@/lib/active-team'
import { TeamPagesLayout } from '@/components/team/team-pages-layout'
import { teamContentAccessible } from '@/lib/team-access'
import { isTeamPagesRoute } from '@/components/team/team-pages-routes'
import { savedViewLink, searchResultLink } from '@/lib/search-result-link'
import { mergeIssueRecords, mergeWorkspaceDirectory, requiresIssueVisibilityCheck, retainLocalIssueDetail, retainOpenIssueDetail, stripDeletedIssueLabels, stripDeletedWorkspaceLabels } from '@/lib/issue-detail-cache'
import { mergeAgentSession, mergeAgentSessions } from '@/lib/agent-session-merge'
import { bootstrapNavigationDecision, bootstrapRefreshProjection, bootstrapRequestKey, canReuseWorkspaceBootstrap, loadedProjectListProjection } from '@/lib/bootstrap-navigation'
import { noSyncResets, noteSyncReset, syncResetKey, syncResetWait, type SyncResetHistory } from '@/lib/sync-reset-backoff'
import { teamWorkflowStateOfType } from '@/lib/team-workflow'
import type { WorkspaceSecondaryKind } from '@/components/workspace/workspace-secondary-page'
import { applyLabelUpdate, archiveProjectUpdateReminders, mergeRefreshedIssues, mergeScopedIssues, mergeWorkspaceMetadata, metadataOnlyRealtimeEvent, newlyReleasedIssueIds, syncIssueProjectSummaries, teamIssueScope, type IssueRefreshScope } from '@/lib/workspace-metadata-refresh'
import { CycleProgressContext, usePreviewCycleProgress } from '@/components/cycles/use-cycle-issue-progress'
import { ISSUE_QUERY_INVALIDATED, ISSUE_SELECTION_VERSIONS, type IssueQueryInvalidation } from '@/components/issue-explorer/paged-issue-invalidation'
import { LabelGroupIcon } from '@/components/issue/issue-icons'
import { canInviteMembers, setViewerCanInvite } from '@/lib/invite-navigation'
import { canEditInitiatives, setViewerCanEditInitiatives } from '@/lib/initiative-permission'
import { DOCUMENT_ACCESS_CHANGED_EVENT } from '@/lib/document-access-api'
import { DOCUMENT_TEMPLATES_CHANGED_EVENT } from '@/lib/document-templates-api'

function authReturnPath(value?: string | null) {
  if (!value?.startsWith('/') || value.startsWith('//') || value.includes('\\')) return '/';
  try {
    const url = new URL(value, window.location.origin);
    return url.origin === window.location.origin && !url.pathname.startsWith('//') ? url.pathname + url.search + url.hash : '/';
  } catch {
    return '/';
  }
}

// Realtime metadata reloads: one at a time per workspace, spread across tabs (realtime-bootstrap-coalescer).
const realtimeMetadataBootstrap = createRealtimeCoalescer(fetchBootstrap)
const ReleaseEditorDialog = lazyPage(() => import('@/components/releases/release-editor-dialog'), 'ReleaseEditorDialog', { emptyWhileLoading: true, loadingEscape: ({ onClose }) => onClose })
const IssueLoadingPreview = lazy(() => import('@/components/detail/detail-pane').then(module => ({default:module.IssueLoadingPreview})))

type SettingsAnswers = { user: number; workspace: number; name: number };

type WorkspaceDataState = { access: number; data: BootstrapData | null; deletedLabels: Map<string, Set<string>> };
type WorkspaceDataUpdate = SetStateAction<BootstrapData | null> | 'accessChanged' |
  { workspaceId: string; viewerId: string; access: number; epoch?: string; replies: Issue[]; counts: boolean } |
  { workspaceId: string; deletedLabelIds: string[] };

function workspaceDataReducer(current: WorkspaceDataState, update: WorkspaceDataUpdate): WorkspaceDataState {
  let { data, deletedLabels } = current;
  if (update === 'accessChanged') return { ...current, access: current.access + 1 };
  if (update && typeof update === 'object' && 'replies' in update) {
    if (!data || data.workspace.id !== update.workspaceId || data.viewer.id !== update.viewerId) return current;
    let rows = update.replies;
    if (data.issueCollectionPaged && (current.access !== update.access || data.sync?.authzEpoch !== update.epoch)) {
      // Only refresh rows still held after the visibility check.
      const held = new Set(data.issues.map(issue => issue.id));
      rows = rows.filter(row => held.has(row.id));
      if (!rows.length) return current;
    }
    data = data.issueCollectionPaged ? { ...data, issues: mergeIssueRecords(data.issues, rows) } : mergeRefreshedIssues(data, rows);
    if (update.counts && data.issueCollectionPaged) data = deriveResourceCounts(data);
  } else if (update && typeof update === 'object' && 'deletedLabelIds' in update) {
    const previous = deletedLabels.get(update.workspaceId);
    if (update.deletedLabelIds.every(id => previous?.has(id))) return current;
    deletedLabels = new Map(deletedLabels);
    deletedLabels.set(update.workspaceId, new Set([...(previous ?? []), ...update.deletedLabelIds]));
  } else {
    data = typeof update === 'function' ? update(data) : update;
    // A reload of the paged workspace data leaves bodies out again: keep the
    // project descriptions and document bodies already read for this viewer.
    const previous = current.data;
    if (data && previous && data !== previous && (data.projects !== previous.projects || data.documents !== previous.documents) &&
      data.workspace.id === previous.workspace.id && data.viewer.id === previous.viewer.id) data = retainLoadedBodies(previous, data);
  }
  const deleted = data && deletedLabels.get(data.workspace.id);
  if (data && deleted) data = stripDeletedWorkspaceLabels(data, deleted);
  return data === current.data && deletedLabels === current.deletedLabels ? current : { data, deletedLabels, access: current.access };
}

function App({ prepared }: { prepared?: { current?: LocalStartup } }) {
  const location = useLocation(),
    navigateTo = useRouteNavigation(),
    pathRoute = useMemo(
      () => parseAppRoute(location.pathname, location.search),
      [location.pathname, location.search],
    );
  const openIssueIdentifier = useRef<string | undefined>(undefined);
  openIssueIdentifier.current = pathRoute.kind === 'issue' ? pathRoute.identifier : undefined;
  const candidate = prepared?.current;
  const localStartup = candidate?.valid() && localStoreRoute(pathRoute) && 'workspaceSlug' in pathRoute && pathRoute.workspaceSlug === candidate.checkpoint.workspaceKey ? candidate : undefined;
  const startedFromStore = useRef(Boolean(localStartup));
  const [renderedStartup, setRenderedStartup] = useState(!localStartup);
  useEffect(() => {
    if (!startedFromStore.current) return;
    const start = () => startTransition(() => setRenderedStartup(true));
    let painted = 0;
    const committed = requestAnimationFrame(() => {
      painted = requestAnimationFrame(start);
    });
    const fallback = window.setTimeout(start, 250);
    return () => { cancelAnimationFrame(committed); cancelAnimationFrame(painted); clearTimeout(fallback); };
  }, []);
  const [account, setAccount] = useState<AccountBootstrap | null>(localStartup?.account ?? null),
    [bootstrapError, setError] = useState<boolean | { projectRequestKey: string } | "unavailable">(false);
  const error = bootstrapError === true || bootstrapError === "unavailable";
  const [{ data: baseData, deletedLabels, access }, dispatchData] = useReducer(workspaceDataReducer, localStartup?.data ?? null, data => ({ data, deletedLabels: new Map(), access: 0 }));
  const [session, setSession] = useState<AuthSession | null>(localStartup?.session ?? null);
  const [pendingEdits, setPendingEdits] = useState<LocalOutboxView>();
  const pendingScope = pendingEdits?.scope;
  const visibleEdits = pendingEdits && pendingScope && pendingScope.viewerId === session?.user.id && pendingScope.viewerId === baseData?.viewer.id &&
    pendingScope.workspaceId === baseData.workspace.id && pendingScope.workspaceKey === baseData.workspace.urlKey &&
    retainedLocalAuthority(pendingScope.viewerId, pendingScope.workspaceId, pendingScope.workspaceKey)?.token === pendingEdits.token ? pendingEdits.edits : undefined;
  const data = useMemo(() => {
    if (!baseData || !visibleEdits?.length) return baseData;
    const byIssue = new Map<string, Issue>();
    for (const edit of visibleEdits) {
      if (isIssueChoice(edit.input)) continue;
      const issue = byIssue.get(edit.issueId) ?? baseData.issues.find(issue => issue.id === edit.issueId);
      if (issue) byIssue.set(edit.issueId, applyOptimisticIssue(issue, edit.input, baseData, new Date(edit.createdAt).toISOString()));
    }
    return byIssue.size ? deriveResourceCounts({ ...baseData, issues: baseData.issues.map(issue => byIssue.get(issue.id) ?? issue) }) : baseData;
  }, [baseData, visibleEdits]);
  const updateHash = pathRoute.kind === "project" || pathRoute.kind === "initiative" ? location.hash : "";
  const route = useMemo(() => withUpdateFragment(pathRoute, updateHash, data), [pathRoute, updateHash, data]);
  // Label pickers read each group's type (single- or multi-select) from the workspace's label groups.
  useLayoutEffect(() => { registerLabelGroups(data?.labelGroups) }, [data?.labelGroups]);
  const [syncFallback, setSyncFallback] = useState<{ workspaceKey: string; viewerId: string; surface?: SyncSurface }>();
  const sessionViewerRef=useRef(session?.user.id);
  sessionViewerRef.current=session?.user.id;
  const settingsAnswer = useRef({ user: 0, workspace: 0, name: 0 });
  // Each request remembers only removals that overlap its lifetime, including detached acknowledgments.
  const outstanding = useRef(new Set<(id: string) => void>());
  const watchIssues = useCallback(async <T,>(work: (removed: Set<string>) => Promise<T>, removed = new Set<string>()) => {
    const invalidate = (id: string) => removed.add(id);
    outstanding.current.add(invalidate);
    try { return await work(removed); } finally { outstanding.current.delete(invalidate); }
  }, []);
  const choices = useMemo(createIssueChoices, [baseData?.workspace.id, baseData?.viewer.id, session?.user.id, data?.sync?.authzEpoch]);
  const accessHead = useRef(0);
  const changeAccess = useCallback(() => { accessHead.current++; choices.confirmed.clear(); dispatchData('accessChanged'); }, [choices]);
  const dataRef=useRef(baseData);
  dataRef.current=baseData;
  const settleWorkspaceSaves = useCallback(async ({ name, workspace }: SettingsAnswers, next: BootstrapData) => {
    // Read only the scopes saved while the snapshot or a follow-up read was in flight.
    while (sessionViewerRef.current === next.viewer.id && dataRef.current?.workspace.id === next.workspace.id && dataRef.current.viewer.id === next.viewer.id) {
      if (workspace !== settingsAnswer.current.workspace) {
        workspace = settingsAnswer.current.workspace;
        next = { ...next, workspaceSettings: await fetchWorkspacePreferences(next.workspace.urlKey) };
      } else if (name !== settingsAnswer.current.name) {
        name = settingsAnswer.current.name;
        const account = await fetchAccountBootstrap({ cache: 'no-store' });
        const fresh = account.workspaces.find(item => item.workspace.id === next.workspace.id);
        if (!fresh || account.viewer.id !== next.viewer.id) throw new Error('Workspace read was superseded');
        next = { ...next, workspace: { ...next.workspace, name: fresh.workspace.name } };
      } else break;
    }
    return next;
  }, []);
  const projectRows = baseData?.projects;
  const projectWorkspaceId = baseData?.workspace.id;
  const projectWorkspaceKey = baseData?.workspace.urlKey;
  const projectViewerId = baseData?.viewer.id;
  const sameWorkspace = useCallback((current: BootstrapData | null): current is BootstrapData =>
    !!current && current.workspace.id === projectWorkspaceId && current.viewer.id === projectViewerId, [projectWorkspaceId, projectViewerId]);
  const setData = useCallback((update: WorkspaceDataUpdate) => {
    if (typeof update !== 'function') return dispatchData(update);
    dispatchData(current => sameWorkspace(current) ? update(current) : current);
  }, [sameWorkspace]);
  const projectPaged = baseData?.issueCollectionPaged;
  const projectSync = baseData?.sync;
  useLayoutEffect(() => {
    if (!projectRows || !projectWorkspaceId || !projectWorkspaceKey || !projectViewerId || projectViewerId !== session?.user.id) return;
    confirmProjectReads({
      projects: projectRows, workspace: { id: projectWorkspaceId, urlKey: projectWorkspaceKey },
      viewer: { id: projectViewerId }, issueCollectionPaged: projectPaged, sync: projectSync,
    });
  }, [projectRows, projectWorkspaceId, projectWorkspaceKey, projectViewerId, session?.user.id, projectPaged, projectSync]);
  const locationKey = useLatestRef(location.key);
  const [projectDocumentDraft, setProjectDocumentDraft] = useState<{
    locationKey: string; workspaceId: string; viewerId: string; document: DocumentBreadcrumbRecord; dismiss: () => void;
  }>();
  const [searchDocument, setSearchDocument] = useState<{
    slug: string; workspaceId: string; viewerId: string; document: DocumentBreadcrumbRecord;
  }>();
  const searchDocumentRoute = route.kind === 'document' && route.documentSlugId === searchDocument?.slug &&
    searchDocument.workspaceId === data?.workspace.id && searchDocument.viewerId === session?.user.id &&
    route.workspaceSlug === data?.workspace.urlKey ? searchDocument : undefined;
  // In-app workspace navigation can show cached metadata while its bootstrap is pending.
  // Hold writes and realtime until that bootstrap confirms the workspace.
  const [unconfirmed, setUnconfirmedState] = useState<{ viewerId: string; workspaceKey: string } | null>(null);
  const unconfirmedRef = useRef(unconfirmed);
  const setUnconfirmed = useCallback((value: { viewerId: string; workspaceKey: string } | null) => {
    unconfirmedRef.current = value;
    setUnconfirmedState(value);
  }, []);
  const confirmSnapshot = useCallback((workspaceKey: string) => {
    // A speculative bootstrap can resolve before React renders the cached view.
    // In that case the unconfirmed state is batched away, so release explicitly.
    releaseSnapshotWrites(workspaceKey);
    setUnconfirmed(null);
  }, [setUnconfirmed]);
  const showsUnconfirmed = (viewerId: string, workspaceKey: string) => unconfirmedRef.current?.viewerId === viewerId && unconfirmedRef.current.workspaceKey === workspaceKey;
  const snapshotUnconfirmed = Boolean(unconfirmed && data && data.workspace.urlKey === unconfirmed.workspaceKey && data.viewer.id === unconfirmed.viewerId);
  useEffect(() => {
    if (snapshotUnconfirmed) { holdSnapshotWrites(unconfirmed!.workspaceKey); return; }
    if (unconfirmed) {
      // The cached view left the screen without a confirming bootstrap (dropped, another workspace or viewer).
      rejectSnapshotWrites(unconfirmed.workspaceKey);
      setUnconfirmed(null);
      return;
    }
    releaseSnapshotWrites();
  }, [snapshotUnconfirmed, unconfirmed, setUnconfirmed]);
  useEffect(() => {
    // A held write may go out as soon as the server confirms that the signed-in viewer is the cached view's viewer
    // and still a member of that workspace: the full bootstrap (which can take long or keep retrying) is not needed
    // for that. The bootstrap still replaces the cached data when it arrives.
    setSnapshotWriteAuthorityCheck(createSnapshotWriteAuthorityCheck({
      heldView: () => {
        const pending = unconfirmedRef.current, shown = dataRef.current;
        if (!pending || shown?.workspace.urlKey !== pending.workspaceKey || shown.viewer.id !== pending.viewerId || sessionViewerRef.current !== pending.viewerId) return undefined;
        return { viewerId: pending.viewerId, workspaceId: shown.workspace.id, workspaceKey: pending.workspaceKey };
      },
      fetchAccount: () => fetchAccountBootstrap({ cache: 'no-store' }),
    }));
    return () => setSnapshotWriteAuthorityCheck(undefined);
  }, []);
  const syncClient = syncClientFor(data);
  const openLocalWorkspace = data?.workspace.id;
  const openLocalViewer = data?.viewer.id;
  useEffect(() => {
    if (openLocalWorkspace && openLocalViewer) return keepLocalWorkspaceOpen(openLocalViewer, openLocalWorkspace);
  }, [openLocalWorkspace, openLocalViewer]);
  const localCheckpointRef = useRef<(ReturnType<typeof localStoreCursor> & { invalidated?: true; refreshDetail?: boolean }) | undefined>(localStoreCursor(localStartup?.checkpoint));
  const openIssueDetailId = useRef<string | undefined>(undefined);
  const issuesRoute = useLatestRef(route.kind === 'workspace-issues' || route.kind === 'team-issues' || route.kind === 'team-board' ? route : undefined);
  const [issueRefresh, setIssueRefresh] = useState<{ locationKey: string; view: BootstrapData; preferenceScope?: string }>();
  const [localStoreShadow] = useState(() => createLocalStoreShadow((viewerId, workspaceKey, { status, keepDatabase, retainViewForBaseline, sameAuthorityBaseline, verifiedWorkspaceId } = {}) => {
    const current = dataRef.current;
    if (current?.viewer.id !== viewerId || current.workspace.urlKey !== workspaceKey) return;
    if (status === 401) return; // The response layer has already ended the session.
    if (!keepDatabase) clearNavigationCache(viewerId, workspaceKey);
    bootstrapRequest.current?.controller.abort();
    loadedBootstrapRequestKey.current = '';
    initialIssueRef.current = null;
    setInitialIssue(null);
    const checkpoint = localCheckpointRef.current;
    const refreshDetail = Boolean(openIssueDetailId.current && checkpoint?.baseline === sameAuthorityBaseline && verifiedWorkspaceId === current.workspace.id);
    if (checkpoint && (refreshDetail || checkpoint.baseline === retainViewForBaseline)) {
      // Keep the mounted view until the authorized replacement is ready.
      localCheckpointRef.current = { ...checkpoint, invalidated: true, refreshDetail };
    } else {
      localCheckpointRef.current = undefined;
      // Keep the route's controls mounted while the verified workspace rebuilds its rows.
      const issueRoute = issuesRoute.current;
      const teamKey = issueRoute && 'teamKey' in issueRoute ? issueRoute.teamKey.toLowerCase() : undefined;
      const team = teamKey ? current.teams.find(team => team.key.toLowerCase() === teamKey) : undefined;
      const wasVisible = issueRoute?.kind === 'workspace-issues' || (team && teamContentAccessible(current, team));
      setIssueRefresh(wasVisible && verifiedWorkspaceId === current.workspace.id ? {
        locationKey: locationKey.current, view: workspaceIssuesRefreshView(current),
        preferenceScope: team ? `team:${team.id}` : undefined,
      } : undefined);
      dispatchData(null);
    }
    setBootstrapRetry(value => value + 1);
  }, (meta, update) => {
    if (localCheckpointRef.current?.invalidated || localCheckpointRef.current?.baseline !== meta.baseline || sessionViewerRef.current !== meta.viewerId) return;
    dispatchData(current => {
      if (current?.viewer.id !== meta.viewerId || current.workspace.id !== meta.workspaceId || localCheckpointRef.current?.invalidated || localCheckpointRef.current?.baseline !== meta.baseline) return current;
      const issues = 'issues' in update ? update.issues : applyLocalIssueView(current.issues, update.changes);
      return deriveResourceCounts({ ...current, issues: retainLocalIssueDetail(current.issues, issues, openIssueIdentifier.current) });
    });
  }));
  useLayoutEffect(() => localStoreShadow.listen(), [localStoreShadow]);
  const startupRequest = useRef<ReturnType<typeof takeStartup> | undefined>(undefined);
  const cancelWorkspaceRead = useRef<(() => void) | undefined>(undefined);
  const resetWorkspaceReads = useCallback(() => {
    cancelPendingReads();
    cancelWorkspaceRead.current?.();
    bootstrapRequest.current?.controller.abort();
    bootstrapRequest.current?.release();
    bootstrapRequest.current = null;
    bootstrapFailures.current = { key: '', count: 0 };
    refusedBootstrap.current = undefined;
    retryWorkspace.current = undefined;
    setSnapshotConfirmationRetry(undefined);
    setError(false);
  }, []);
  const endSession = useCallback((previousViewerId?: string) => {
    resetWorkspaceReads();
    if (!sessionViewerRef.current) {
      if (startupRequest.current) markSignedOut();
      return;
    }
    sessionViewerRef.current = undefined;
    clearNavigationCache(previousViewerId);
    localStoreShadow.stop();
    bootstrapRequest.current?.controller.abort();
    localCheckpointRef.current = undefined;
    initialIssueRef.current = null;
    setInitialIssue(null);
    dispatchData(null);
    setAccount(null);
    setSession(null);
  }, [localStoreShadow, resetWorkspaceReads]);
  useEffect(() => onLocalStoreSessionEnd(endSession, () => sessionViewerRef.current), [endSession]);
  useEffect(() => () => localStoreShadow.stop(), [localStoreShadow]);
  useEffect(() => localStoreShadow.scope(session?.user.id, data?.workspace.urlKey), [localStoreShadow, session?.user.id, data?.workspace.urlKey]);
  // Repeated sync resets of one surface back off, then switch it to compatibility reads (see sync-reset-backoff).
  const syncResets = useRef<SyncResetHistory>(noSyncResets);
  const recordSyncReset = useCallback((viewerId: string, workspaceKey: string, surface?: SyncSurface) => {
    const { history, exhausted } = noteSyncReset(syncResets.current, syncResetKey(viewerId, workspaceKey, surface), Date.now());
    syncResets.current = history;
    if (exhausted) setSyncFallback({ workspaceKey, viewerId, surface });
  }, []);
  useEffect(() => {
    if (!syncClient) return;
    const unsubscribe = syncClient.subscribe(() => {
      if (!syncClient.disposed && resourceWindowStale(syncClient)) { syncClient.requestReset(!syncClient.manifest.capabilities.includes('resource-windows')); return; }
      if (syncClient.disposed) {
        recordSyncReset(syncClient.manifest.viewerId, syncClient.manifest.core.workspace.urlKey, syncClient.surface);
        if (syncClient.legacyRequired) setSyncFallback({ workspaceKey: syncClient.manifest.core.workspace.urlKey, viewerId: syncClient.manifest.viewerId, surface: syncClient.surface });
        clearNavigationCache(syncClient.manifest.viewerId, syncClient.manifest.core.workspace.urlKey);
        initialIssueRef.current = null;
        setInitialIssue(null);
        dispatchData(current => syncClientFor(current) === syncClient ? null : current);
        loadedBootstrapRequestKey.current = '';
        setBootstrapRetry(value => value + 1);
        return;
      }
      dispatchData(current => syncClientFor(current) === syncClient && !syncClient.disposed ? syncClient.adapt(current) : current);
    });
    return () => { unsubscribe(); syncClient.dispose(); };
  }, [syncClient, recordSyncReset]);
  const milestoneMoves = useRef(new Map<string, { pending: number; confirmed: string[] }>());
  // Issue edits still waiting for an answer, by issue (see updateIssueById).
  const issueEditBursts=useRef(new Map<string,{pending:number;latest:Issue;settled:Issue}>());
  // Pickers deep in the tree hide "Invite and assign…" when the viewer cannot invite.
  if (data) setViewerCanInvite(canInviteMembers(data));
  // The project page shows its initiatives read-only when the viewer cannot edit them.
  if (data) setViewerCanEditInitiatives(canEditInitiatives(data));
  // Metadata edits (projects, releases, documents, customers, drafts, ...)
  // never rewrite issue records. Refresh the metadata projection and keep the
  // loaded issues instead of downloading every issue again; only issues a
  // release completion automation may have moved are refetched.
  const reloadWorkspaceMetadata = useCallback(async (workspaceKey: string, load: (workspaceKey: string) => Promise<BootstrapData> = fetchBootstrap): Promise<BootstrapData> => {
    const settingsBefore = { ...settingsAnswer.current };
    const before = projectUpdatesSnapshot(dataRef.current);
    let next = await load(workspaceKey);
    if (next.viewer.id === sessionViewerRef.current && retiredProjectRead(next)) next = await load(workspaceKey);
    if (next.viewer.id !== sessionViewerRef.current) return next;
    if (retiredProjectRead(next)) {
      if (load === realtimeMetadataBootstrap) throw new Error('Workspace read was superseded');
      return next;
    }
    next = await settleWorkspaceSaves(settingsBefore, next);
    const loaded = dataRef.current;
    const releasedIssueIds = loaded?.workspace.urlKey === workspaceKey && !loaded.issueCollectionPaged ? newlyReleasedIssueIds(loaded, next) : [];
    dispatchData(current => {
      if (current?.workspace.urlKey !== workspaceKey || current.viewer.id !== next.viewer.id) return current;
      if (current.issueCollectionPaged) return current.sync || next.sync ? next : mergeWorkspaceDirectory(current, next);
      const merged = carryNavigationHydration(current, mergeWorkspaceMetadata(current, rebaseBootstrapProjectUpdates(before, current, next)));
      // A metadata projection still carries the cached notifications; until a
      // real bootstrap confirms the snapshot it must not replace the cache.
      writeNavigationCacheWhenIdle(next.viewer.id, workspaceKey, merged);
      return merged;
    });
    for (let start = 0; start < releasedIssueIds.length; start += 500) {
      const ids = releasedIssueIds.slice(start, start + 500);
      const page = await listIssueRecords({ filter: { field: 'id', operator: 'in', values: ids }, archived: 'all', limit: ids.length }, undefined, workspaceKey);
      dispatchData(current => current?.workspace.urlKey === workspaceKey && current.viewer.id === next.viewer.id ? mergeRefreshedIssues(current, page.items) : current);
    }
    return next;
  }, [settleWorkspaceSaves]);
  // Refetch only the issues an action can have rewritten. Paged workspaces
  // hold query windows, so their queries are invalidated instead; a full
  // collection pages through the scope and drops owned issues that left it.
  const refreshIssueScope = useCallback(async (workspaceKey: string, scope: IssueRefreshScope) => {
    const loaded = dataRef.current;
    if (loaded?.workspace.urlKey !== workspaceKey) return;
    if (loaded.issueCollectionPaged) {
      window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey, force: true } }));
      return;
    }
    const viewerId = loaded.viewer.id, items: Issue[] = [];
    let cursor: string | undefined;
    do {
      const page = await listIssueRecords({ filter: scope.filter, archived: 'all', limit: 500, cursor }, undefined, workspaceKey);
      items.push(...page.items);
      cursor = page.hasMore ? page.nextCursor : undefined;
    } while (cursor);
    dispatchData(current => current?.workspace.urlKey === workspaceKey && current.viewer.id === viewerId ? mergeScopedIssues(current, items, scope.owns) : current);
  }, []);
  // Targeted refresh after a workspace action: the metadata projection (never
  // the issue collection) plus, when the action can move issues, just those.
  const refreshWorkspace = useCallback(async (workspaceKey: string, issues?: IssueRefreshScope) => {
    await reloadWorkspaceMetadata(workspaceKey);
    if (issues) await refreshIssueScope(workspaceKey, issues);
  }, [reloadWorkspaceMetadata, refreshIssueScope]);
  // Refetch specific issues (e.g. those linked to a merged review).
  const refreshIssuesById = useCallback(async (workspaceKey: string, ids: string[], reconcile?: AbortSignal, checkChoice?: (row: Issue) => void, check?: { valid: () => boolean; expected: Map<string, Issue>; deadline: Promise<never> }) => watchIssues(async removed => {
    const viewerId = dataRef.current?.viewer.id, generation = accessHead.current;
    const stale = () => checkChoice && (generation !== accessHead.current || reconcile?.aborted);
    for (let start = 0; start < ids.length; start += 500) {
      let chunk = ids.slice(start, start + 500).filter(id => !removed.has(id) && (!check || check.expected.has(id)));
      if (!chunk.length) continue;
      const read = () => {
        if (stale()) throw new DOMException("Access changed", "AbortError");
        return listIssueRecords({ filter: { field: 'id', operator: 'in', values: chunk }, archived: 'all', limit: chunk.length }, reconcile, workspaceKey);
      };
      const page = check && reconcile ? await Promise.race([singleReadAttempt(reconcile, read), check.deadline]).catch(error => {
        if (readRefused(error)) return { items: [], hasMore: false };
        throw error;
      }) : checkChoice && reconcile ? await retryRead(reconcile, read) : await read();
      if (stale() || (check && !check.valid())) return;
      if (check) chunk = chunk.filter(id => check.expected.has(id));
      if (!chunk.length) continue;
      page.items = page.items.filter(row => !removed.has(row.id) && chunk.includes(row.id));
      if (checkChoice) page.items.forEach(checkChoice);
      if (reconcile && !page.hasMore && dataRef.current?.viewer.id === viewerId) {
        const selectionVersions = new Map(page.items.map(row => [row.id, row.version])), removedIssueIds = chunk.filter(id => !removed.has(id) && !selectionVersions.has(id));
        if (check) for (const id of removedIssueIds) check.expected.delete(id);
        if (check) for (const [id, version] of selectionVersions) if (!(version >= (check.expected.get(id)?.version ?? Infinity))) selectionVersions.delete(id);
        window.dispatchEvent(new CustomEvent(check && !removedIssueIds.length ? ISSUE_SELECTION_VERSIONS : ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey, issueIds: [], removedIssueIds, selectionVersions } }));
      }
      if (check) {
        page.items = page.items.filter(row => row.version >= (check.expected.get(row.id)?.version ?? Infinity));
        page.items.forEach(row => check.expected.delete(row.id));
        if (!page.items.length) continue;
      }
      dispatchData(current => current?.workspace.urlKey === workspaceKey && current.viewer.id === viewerId
        ? current.issueCollectionPaged ? deriveResourceCounts({ ...current, issues: mergeIssueRecords(current.issues, reconcile ? page.items.map(row => ({ ...row, project: row.project, ...(check && row.isSummary && { needsTitleCheck: true }) })) : page.items) }) : mergeScopedIssues(current, page.items)
        : current);
    }
  }), [watchIssues]);
  // Review actions change `data.reviews` and, when a pull request merges or
  // closes, the issues it links: refetch the reviews list and those issues.
  const reloadReviews = useCallback(async (workspaceKey: string) => {
    const reviews = await listReviews(workspaceKey);
    const previous = new Map((dataRef.current?.reviews ?? []).map(review => [review.id, review]));
    const changedIssueIds = [...new Set(reviews.filter(review => previous.get(review.id)?.status !== review.status).flatMap(review => review.issueIds ?? []))];
    dispatchData(current => current?.workspace.urlKey === workspaceKey ? { ...current, reviews } : current);
    if (changedIssueIds.length) await refreshIssuesById(workspaceKey, changedIssueIds);
  }, [refreshIssuesById]);
  // After a write the server confirmed: refresh the workspace metadata (and `also`, e.g. refetching the issues it
  // touched) behind it. Resolves at once and never rejects, so a slow or busy (503) full bootstrap neither blocks
  // the caller (navigation, closing a dialog) nor reports the confirmed write as failed.
  const refreshBehindWrite = useCallback((workspaceKey: string, also?: () => Promise<unknown> | undefined): Promise<void> => {
    refreshAfterConfirmedWrite(() => Promise.all([reloadWorkspaceMetadata(workspaceKey), also?.()]));
    return Promise.resolve();
  }, [reloadWorkspaceMetadata]);
  // Joining or leaving a team can reveal or hide that team's issues.
  const reloadTeamMembership = useCallback(async (workspaceKey: string, teamRef?: string) => {
    const match = (team: Team) => Boolean(teamRef) && (team.id === teamRef || team.key.toLowerCase() === teamRef!.toLowerCase());
    const before = dataRef.current?.teams.find(match);
    const next = await reloadWorkspaceMetadata(workspaceKey);
    const teamId = before?.id ?? next.teams.find(match)?.id;
    if (teamId) await refreshIssueScope(workspaceKey, teamIssueScope(teamId));
  }, [reloadWorkspaceMetadata, refreshIssueScope]);
  // A joined or left team is confirmed before this runs: its metadata and issues refresh behind the write.
  const refreshMembershipBehindWrite = useCallback((workspaceKey: string, teamRef?: string): Promise<void> => {
    refreshAfterConfirmedWrite(() => reloadTeamMembership(workspaceKey, teamRef));
    return Promise.resolve();
  }, [reloadTeamMembership]);
  // Loop changes only touch `data.loops`: refetch the small loops list instead
  // of the whole workspace bootstrap (which carries every issue).
  // A saved loop is applied synchronously so the page navigated to next (e.g.
  // the published loop's detail) never sees its stale draft copy.
  const reloadLoops = useCallback(async (workspaceKey: string, viewerId: string, changed?: Loop) => {
    if (changed?.id) {
      setData(current => {
        if (current?.workspace.urlKey !== workspaceKey || current.viewer.id !== viewerId) return current;
        const loops = current.loops ?? [];
        return { ...current, loops: loops.some(loop => loop.id === changed.id) ? loops.map(loop => loop.id === changed.id ? changed : loop) : [changed, ...loops] };
      });
    }
    const loops = await listLoops(workspaceKey);
    if (!Array.isArray(loops)) return;
    setData(current => current?.workspace.urlKey === workspaceKey && current.viewer.id === viewerId ? { ...current, loops } : current);
  }, [setData]);
  // Agent chats and skills are the viewer's own small records: refresh just the
  // changed chat (or the skill list) instead of the whole workspace bootstrap.
  const [historyRemoved, setHistoryRemoved] = useState<Set<string>>();
  const rememberChat = (id: string) => setHistoryRemoved(ids => ids?.has(id) ? new Set([...ids].filter(other => other !== id)) : ids);
  const forgetChat = (id: string) => setHistoryRemoved(ids => ids && new Set(ids).add(id));
  const reloadAgentRecords = useCallback(async (workspaceKey: string, viewerId: string, event: { type: string; aggregateId?: string }) => {
    const applies = (current: BootstrapData | null) => current?.workspace.urlKey === workspaceKey && current.viewer.id === viewerId;
    if (event.type.startsWith('agent.skill_')) {
      const agentSkills = await listAgentSkills();
      if (Array.isArray(agentSkills)) setData(current => applies(current) ? { ...current!, agentSkills } : current);
      return;
    }
    // Activities are not shown from bootstrap data; nothing to refresh.
    if (!event.type.startsWith('agent.session_') && !event.type.startsWith('agent.message_')) return;
    const id = event.aggregateId;
    if (!id) {
      const before = dataRef.current?.agentSessions;
      const chats = new Map<string, AgentSession>();
      await readAgentHistory(items => {
        if (!applies(dataRef.current) || dataRef.current?.agentSessions !== before) return false;
        for (const item of items) chats.set(item.id, mergeAgentSession(chats.get(item.id), item));
        return true;
      });
      setData(current => applies(current) && current?.agentSessions === before
        ? { ...current!, agentSessions: mergeAgentSessions(before, [...chats.values()]) } : current);
      return;
    }
    let session: AgentSession | undefined;
    if (event.type !== 'agent.session_deleted') {
      try { session = await getAgentSession(id); }
      catch (error) { if (!(error instanceof ApiError && [403, 404].includes(error.status))) throw error; }
    }
    // Reads of two quick events can land out of order: the older never replaces the newer.
    setData(current => applies(current) ? withAgentSession(current!, id, session && mergeAgentSession(current!.agentSessions?.find(item => item.id === id), session)) : current);
    // Chat surfaces that hold their own copy (the floating chat, entity and loop panels) follow the reply from it.
    if (session && applies(dataRef.current)) { rememberChat(id); pushAgentSession(session); }
    else if (applies(dataRef.current)) forgetChat(id);
  }, [setData]);
  const bootstrapRequest = useRef<(BootstrapRequest & { settingsBefore: SettingsAnswers; projectUpdatesBefore?: ReturnType<typeof projectUpdatesSnapshot> }) | null>(null);
  useEffect(() => () => bootstrapRequest.current?.controller.abort(), []);
  const loadedBootstrapRequestKey = useRef(localStartup ? `${bootstrapRequestKey(localStartup.checkpoint.viewerId, localStartup.checkpoint.workspaceKey)}:local-store` : '');
  // A streamed bootstrap can be cut short (a queued request, a transient
  // disconnect). Retry before replacing the cache-backed page with an error.
  const bootstrapFailures = useRef<{ key: string; count: number }>({ key: '', count: 0 });
  const refusedBootstrap = useRef<{ key: string; location: string } | undefined>(undefined);
  const retryWorkspace = useRef<(() => void) | undefined>(undefined);
  const [bootstrapRetry, setBootstrapRetry] = useState(0);
  const initialIssueRef = useRef<{key:string;viewerId:string;issue:Issue} | null>(null);
  const [authReady, setAuthReady] = useState(Boolean(localStartup));
  useEffect(() => {
    if (authReady) return syncWorkerWorkspaces(account?.workspaces.map(item => item.workspace.urlKey) ?? []);
  }, [account, authReady]);
  // The session can render before the sign-in navigation commits its transition.
  const confirmedAuthNavigation = useRef<string | undefined>(undefined);
  // The session and account requests could not reach the server; startup keeps retrying (startupRetryRef retries now).
  const [startupUnreachable, setStartupUnreachable] = useState(false);
  const startupRetryRef = useRef<(() => void) | undefined>(undefined);
  const [authenticationPolicy,setAuthenticationPolicy] = useState<string>();
  useEffect(()=>{const listener=(event:Event)=>{const detail=(event as CustomEvent<{code:string;workspaceKey:string}>).detail;if(detail.workspaceKey===decodeURIComponent(window.location.pathname.split('/').filter(Boolean)[0]??''))setAuthenticationPolicy(detail.code)};window.addEventListener('flow:authentication-policy',listener);return()=>window.removeEventListener('flow:authentication-policy',listener)},[]);
  const [mobileSidebarOpen, setMobileSidebarOpen] = useState(false);
  // Toolbar chats the user closed stay closed across reloads.
  const [closedAgentSessionIds, setClosedAgentSessionIds] = useState<
    Set<string>
  >(() => {
    try { return new Set<string>(JSON.parse(localStorage.getItem("flow:closed-agent-sessions") ?? "[]")); } catch { return new Set<string>(); }
  });
  useEffect(() => {
    try { localStorage.setItem("flow:closed-agent-sessions", JSON.stringify([...closedAgentSessionIds].slice(-200))); } catch { /* storage is best-effort */ }
  }, [closedAgentSessionIds]);
  const [selected, setSelected] = useState(new Set<string>()),
    [commandOpen, setCommandOpen] = useState(false),
    // "O then Q" opens the command menu on its "Open customer…" picker.
    [commandCustomerPicker, setCommandCustomerPicker] = useState(false),
    // "O then D" opens it on "Open document…".
    [commandDocumentPicker, setCommandDocumentPicker] = useState(false),
    [commandIssuePicker, setCommandIssuePicker] = useState(false),
    [commandPage, setCommandPage] = useState<CommandPage>(),
    // "N then R" opens it on "Create new release…" (pipeline picker).
    [commandReleasePicker, setCommandReleasePicker] = useState(false),
    // The New release composer opened from ⌘K or N then R.
    [releaseComposer, setReleaseComposer] = useState<ReleasePipeline | undefined>(),
    // The receipt closes the composer as a transition; a reopen before it commits still opens a fresh composer.
    [createOpen, setCreateOpen, isCreateOpen] = useComposerOpen(),
    // "Create issue in fullscreen…" (V) opens the composer expanded.
    [createExpanded, setCreateExpanded] = useState(false),
    [createDraftId, setCreateDraftId] = useState<string>(),
    [createTeamId, setCreateTeamId] = useState<string>(),
    [createStateId, setCreateStateId] = useState<string>(),
    [createProjectId, setCreateProjectId] = useState<string>(),
    [createProjectMilestoneId, setCreateProjectMilestoneId] =
      useState<string>(),
    [createContext, setCreateContext] = useState<MyIssuesCreateContext>();
  const createStateRef = useRef<string | undefined>(undefined);
  const requestedWorkspaceKey = "workspaceSlug" in route ? route.workspaceSlug : "";
  useEffect(() => localStoreShadow.navigate(session?.user.id, requestedWorkspaceKey), [localStoreShadow, location.pathname, requestedWorkspaceKey, session?.user.id]);
  const [aboveIssue, setAboveIssue] = useState<"agent" | "release" | "page">();
  const [pageIssueDepth, setPageIssueDepth] = useState(0);
  const [issueLayers, setIssueLayers] = useState<{ context?: MyIssuesCreateContext; expanded: boolean }[]>([]);
  const createPresent = useExitPresence(createOpen);
  const changeCreateOpen = useCallback((open: boolean) => {
    setCreateOpen(open);
    if (open) return;
    setAboveIssue(undefined);
    setIssueLayers([]);
    setCreateExpanded(false);
    setCreateDraftId(undefined);
    setCreateContext(undefined);
    setCreateTeamId(undefined);
    setCreateProjectId(undefined);
    setCreateProjectMilestoneId(undefined);
  }, [setCreateOpen]);
  useLayoutEffect(() => {
    if (session?.user.id) return () => {
      changeCreateOpen(false);
      setCreateStateId(undefined);
      createStateRef.current = undefined;
    };
  }, [changeCreateOpen, requestedWorkspaceKey, session?.user.id]);
  const openCreateIssue = useCallback(
    (contextOrState?: MyIssuesCreateContext | string, options?: { expanded?: boolean }) => {
      if (isCreateOpen()) return;
      void CreateIssueDialog.preload().catch(() => undefined);
      const context: MyIssuesCreateContext = typeof contextOrState === "string"
        ? { stateId: contextOrState }
        : contextOrState ?? {};
      setCreateExpanded(Boolean(options?.expanded));
      // No status preset: the dialog starts in the selected team's default status.
      const next = context.stateId || undefined;
      createStateRef.current = next;
      setCreateContext({ ...context, stateId: next });
      setCreateDraftId(undefined);
      setCreateTeamId(context.teamId);
      setCreateStateId(next);
      setCreateProjectId(context.projectId);
      setCreateProjectMilestoneId(context.projectMilestoneId);
      setCreateOpen(true);
    },
    [isCreateOpen, setCreateOpen],
  );
  usePrefilledIssueRoute({ route, data, location, navigateTo, openCreateIssue });
  useEffect(() => {
    const createFromSelection = (event: Event) => {
      const { text, teamId, projectId, parentId } = (event as CustomEvent<{text:string;teamId:string;projectId?:string;parentId?:string}>).detail;
      if (text?.trim()) openCreateIssue({ title: text.trim().split('\n')[0].slice(0,255), description: text, teamId, projectId, parentId });
    };
    window.addEventListener('flow-create-issue-from-selection', createFromSelection);
    return () => window.removeEventListener('flow-create-issue-from-selection', createFromSelection);
  }, [openCreateIssue]);
  const shortcutSequence = useRef<{ key: string; at: number }>({
    key: "",
    at: 0,
  });
  const recordedResource = useRef("");
  const loadedWorkspaceKey = data?.workspace.urlKey;
  useEffect(() => {
    // Warm the composer during bootstrap, before the keyboard shortcut can open it.
    if (requestedWorkspaceKey && !localStartup) void CreateIssueDialog.preload().catch(() => undefined);
  }, [requestedWorkspaceKey, localStartup]);
  // Pointing at a project or document link starts loading the body the paged
  // workspace data left out, so the page can open with it.
  const prefetchedDocuments = useRef(new Set<string>());
  const prefetchResourceBody = useCallback((path: string) => {
    const current = dataRef.current;
    const [workspaceKey, kind, encoded] = path.split('/').filter(Boolean).map(part => { try { return decodeURIComponent(part) } catch { return part } });
    if (!current || !encoded || workspaceKey !== current.workspace.urlKey) return;
    const viewerId = current.viewer.id;
    const inScope = (next: BootstrapData | null): next is BootstrapData => next?.workspace.urlKey === workspaceKey && next.viewer.id === viewerId;
    if (kind === 'project') {
      const project = findBySlugRef(current.projects, encoded);
      if (!project || !projectDescriptionPending(project)) return;
      void loadProjectBody(workspaceKey, project.id).then(loaded => dispatchData(next => inScope(next) ? applyProjectBody(next, loaded) : next)).catch(() => undefined);
    } else if (kind === 'document' && !syncClientFor(current)) {
      const document = current.documents.find(item => item.slugId === encoded || item.id === encoded) ?? findDocumentBySlugSuffix(current.documents, encoded);
      const key = document && `${workspaceKey}:${document.id}:${document.updatedAt}`;
      if (!document || !key || !documentContentPending(document) || prefetchedDocuments.current.has(key)) return;
      prefetchedDocuments.current.add(key);
      void loadResourceDocument(current, document.id, new AbortController().signal).then(loaded => {
        if (loaded.entry || loaded.document.deletedAt || typeof loaded.document.content !== 'string') return;
        dispatchData(next => inScope(next) && !syncClientFor(next) && documentContentPending(next.documents.find(item => item.id === document.id)) ? applyResourceDocument(next, loaded) : next);
      }).catch(() => undefined).finally(() => prefetchedDocuments.current.delete(key));
    }
  }, []);
  const projectListProjection = isProjectListRoute(route);
  const bootstrapProjection = projectListProjection ? 'project-list' : route.kind === 'issue' ? 'issue-detail' : undefined;
  const detailRefreshIdentifier = localCheckpointRef.current?.refreshDetail && localCheckpointRef.current.workspaceKey === requestedWorkspaceKey
    ? openIssueIdentifier.current : undefined;
  const syncSurface = resourceSyncSurface(route) ?? queryWindowSyncSurface(route.kind);
  const useSyncSurface = syncFallback?.workspaceKey === requestedWorkspaceKey && syncFallback?.viewerId === account?.viewer.id && syncFallback?.surface === syncSurface ? undefined : syncSurface;
  // Projects opens in place on a loaded full workspace bootstrap (see canReuseWorkspaceBootstrap).
  const projectListReused = projectListProjection && canReuseWorkspaceBootstrap({
    current: data, requestedWorkspaceKey, viewerId: account?.viewer.id, projection: 'project-list', loadedRequestKey: loadedBootstrapRequestKey.current,
  });
  const projectRequestKey = projectListProjection && !projectListReused && account && requestedWorkspaceKey
    ? syncBootstrapRequestKey(bootstrapRequestKey(account.viewer.id, requestedWorkspaceKey, bootstrapProjection), useSyncSurface)
    : undefined;
  const projectLoadFailed = !!projectRequestKey && typeof bootstrapError === "object" && bootstrapError.projectRequestKey === projectRequestKey;
  const surfaceLoadFailed = error && !!data?.sync && data.sync.surface !== syncSurface;
  const localIssueRoute = localStoreRoute(route);
  const bootstrapDocumentRef = useLatestRef(route.kind === 'document' ? route : undefined);
  const openDocumentFor = useCallback((workspaceKey: string) => {
    const open = bootstrapDocumentRef.current;
    return open?.workspaceSlug === workspaceKey ? open : undefined;
  }, [bootstrapDocumentRef]);
  const fetchRouteBootstrap = useCallback(async (workspaceKey: string, projection?: import('@/lib/api').BootstrapProjection, signal?: AbortSignal, quiet?: boolean) => {
    if (localIssueRoute && !projection && !syncSurface) {
      const withDrafts = loadViewerDrafts(workspaceKey, signal);
      const restored = await loadLocalWorkspace(account, workspaceKey, signal);
      if (restored) {
        rememberChatPlatform(restored);
        rememberUploadLimit(restored);
        return withDrafts(rememberTrashRetention(restored));
      }
    }
    // Surface data carries no drafts; the workspace bootstrap it may fall back to has them.
    const withDrafts = useSyncSurface ? loadViewerDrafts(workspaceKey, signal) : undefined;
    const openDocument = syncSurface === 'document-detail' ? () => openDocumentFor(workspaceKey) : undefined;
    const data = await fetchResourceSurfaceBootstrap(workspaceKey, useSyncSurface, () => fetchBootstrap(workspaceKey, projection, signal, quiet), signal, quiet, openDocument);
    return withDrafts && syncClientFor(data) ? withDrafts(data) : data;
  }, [account, openDocumentFor, localIssueRoute, syncSurface, useSyncSurface]);
  const { t: translateTitle, locale } = useI18n();
  const pagedInboxUnread = useInboxUnreadCount(route.kind === 'inbox' && data?.issueCollectionPaged ? loadedWorkspaceKey : undefined);
  useEffect(() => {
    // Search sets its own title (it includes the query); the OAuth consent page is titled "Flow" (the reference app: "the reference app").
    if (route.kind === "search") return;
    if (location.pathname === "/oauth/authorize") {
      document.title = "Flow";
      return;
    }
    const info = routeInfo(route, data, translateTitle, pagedInboxUnread);
    applyDocumentTitle(info, data?.workspace.name);
  }, [route, data, translateTitle, location.pathname, pagedInboxUnread]);
  useEffect(() => {
    if (!loadedWorkspaceKey) return;
    const retainedIssues = Boolean(localCheckpointRef.current);
    // For a large retained list, load the editor when a row gets pointer or
    // keyboard focus. Keep its modules out of the list's idle heap.
    const preloadOnIdle = !retainedIssues || (dataRef.current?.issues.length ?? 0) <= LOCAL_STARTUP_ISSUE_LIMIT;
    const warmDetails = () => {
      void DetailPane.preload().catch(() => undefined);
      void CreateIssueDialog.preload().catch(() => undefined);
      if (!retainedIssues) void ProjectDetailPage.preload().catch(() => undefined);
    };
    const onIntent = (event: Event) => {
      const target = event.target;
      if (!(target instanceof Element)) return;
      if (target.closest('a[href*="/issue/"], .flow-inbox-row, [data-issue-row-id]')) void DetailPane.preload().catch(() => undefined);
      if (target.closest('a[href*="/project/"], .lp-project-row, .lp-project-card')) void ProjectDetailPage.preload().catch(() => undefined);
      const link = target.closest('a[href*="/project/"], a[href*="/document/"]');
      if (link instanceof HTMLAnchorElement) prefetchResourceBody(link.pathname);
      if (target.closest('.sidebar-compose, .phone-create-issue, [data-board-add-issue]')) void CreateIssueDialog.preload().catch(() => undefined);
    };
    const idle = typeof window.requestIdleCallback === 'function' && typeof window.cancelIdleCallback === 'function';
    let timer: number | undefined;
    if (renderedStartup && preloadOnIdle) timer = idle ? window.requestIdleCallback(warmDetails, { timeout: 1500 }) : window.setTimeout(warmDetails, 500);
    document.addEventListener('pointerover', onIntent, { passive: true });
    document.addEventListener('focusin', onIntent);
    return () => {
      if (timer !== undefined) {
        if (idle) window.cancelIdleCallback(timer); else window.clearTimeout(timer);
      }
      document.removeEventListener('pointerover', onIntent);
      document.removeEventListener('focusin', onIntent);
    };
  }, [loadedWorkspaceKey, renderedStartup, prefetchResourceBody]);
  const loadAccount = useCallback(async () => {
    const viewerId = sessionViewerRef.current;
    setError(false);
    try {
      const next = await fetchAccountBootstrap();
      if (sessionViewerRef.current !== viewerId) return;
      if (next.viewer.id !== viewerId) { setError(true); return; }
      refreshAfterConfirmedWrite(() => clearUnlistedLocalStores(viewerId, next.workspaces.map(item => item.workspace)));
      setAccount(next);
    } catch {
      if (sessionViewerRef.current === viewerId) setError(true);
    }
  }, []);
  const handleAuthenticated = useCallback((authenticated: AuthSession, returnTo?: string) => {
    resetWorkspaceReads();
    const viewerId = authenticated.user.id;
    const previousViewerId = sessionViewerRef.current;
    if (previousViewerId && previousViewerId !== viewerId) clearNavigationCache(previousViewerId);
    const rememberedViewerId = readRememberedWorkspace()?.viewerId;
    if (rememberedViewerId && rememberedViewerId !== viewerId && rememberedViewerId !== previousViewerId) clearNavigationCache(rememberedViewerId);
    confirmedAuthNavigation.current = viewerId;
    sessionViewerRef.current = viewerId;
    setSession(authenticated);
    setAccount(null);
    dispatchData(null);
    setError(false);
    navigateTo(authReturnPath(returnTo), { replace: true });
    refreshAfterConfirmedWrite(loadAccount);
  }, [loadAccount, navigateTo, resetWorkspaceReads]);
  const refreshAccountAfterWrite = (viewerId: string) => refreshAfterConfirmedWrite(async () => {
    const next = await fetchAccountBootstrap();
    if (sessionViewerRef.current !== viewerId || next.viewer.id !== viewerId) return;
    setAccount(current => !current || current.viewer.id === viewerId ? next : current);
  });
  const applyWorkspaceMembership = (viewerId: string, membership: WorkspaceMembership) => {
    setAccount(current => {
      if (current?.viewer.id !== viewerId) return current;
      const workspaces = current.workspaces.filter(item => item.workspace.id !== membership.workspace.id);
      return { ...current, workspaces: [...workspaces, membership], lastWorkspaceKey: membership.workspace.urlKey };
    });
  };
  const logout = useRef<Promise<void> | undefined>(undefined);
  const signOut = useStableCallback(() => {
    if (logout.current) return logout.current;
    const pending = logout.current = logoutAccount(endSession).then(result => {
      if (result !== false) navigateTo('/login', { replace: true });
    }, () => {
      toast.error(translateTitle("Could not log out"));
    });
    const clear = () => { logout.current = undefined; };
    pending.then(clear, clear);
    return pending;
  });
  const retryBootstrap = () => {
    if (retryWorkspace.current) return retryWorkspace.current();
    setError(false);
    setBootstrapRetry(value => value + 1);
  };
  useEffect(() => {
    if (prepared?.current && startedFromStore.current) {
      releaseEarlyStartup();
      acceptAuthSession(prepared.current.session);
      deferViewerDrafts(prepared.current.data);
    }
    if (prepared) prepared.current = undefined;
    if (startedFromStore.current && dataRef.current) {
      rememberChatPlatform(dataRef.current);
      rememberTrashRetention(dataRef.current);
      rememberUploadLimit(dataRef.current);
      localStoreShadow.confirm(dataRef.current);
      return;
    }
    if (!startupRequest.current) {
      startupRequest.current = takeStartup(
        { fetchSession: readAuthSession, fetchAccount: fetchAccountBootstrap, fetchBootstrap: fetchRouteBootstrap },
        { requestedWorkspaceKey: requestedWorkspaceKey ?? "", isRoot: route.kind === "root", routeKey: location.pathname + location.search, projection: bootstrapProjection, skipSpeculative: localIssueRoute || undefined },
      );
      const speculative = startupRequest.current.speculative;
      if (speculative) {
        speculative.key = syncBootstrapRequestKey(speculative.key, syncSurface);
        bootstrapRequest.current = Object.assign(speculative, { settingsBefore: { ...settingsAnswer.current } });
      }
    }
    const startup = startupRequest.current;
    let stopped = false;
    let retryWait: AbortController | undefined;
    let attempts = 0;
    const retry = () => {
      if (stopped) return;
      retryWait?.abort();
      retryWait = undefined;
      startupRetryRef.current = undefined;
      startup.speculative?.controller.abort();
      startup.speculative?.release();
      settle(readStartupIdentity({ fetchSession: readAuthSession, fetchAccount: fetchAccountBootstrap }).then(([session, account]) => ({ session, account })), logoutEpoch);
    };
    const settle = (ready: Promise<{ session: AuthSession; account: AccountBootstrap }>, epoch: number): void => void ready
      .then(async ({ session: authenticated, account: nextAccount }) => {
        if (stopped) return;
        if (epoch !== logoutEpoch) return retry();
        if (!authenticated?.user?.id) throw new ApiError('Session ended', 401);
        await clearUnlistedLocalStores(authenticated.user.id, nextAccount.workspaces.map(item => item.workspace));
        const resumed = localIssueRoute && !bootstrapProjection && !syncSurface && requestedWorkspaceKey && authenticated.user.id === nextAccount.viewer.id
          ? await authorizedPreload(nextAccount, requestedWorkspaceKey) : undefined;
        if (stopped) return;
        if (epoch !== logoutEpoch) return retry();
        acceptAuthSession(authenticated);
        sessionViewerRef.current = authenticated.user.id;
        setStartupUnreachable(false);
        setSession(authenticated);
        setAccount(nextAccount);
        if (resumed && window.location.pathname === location.pathname && window.location.search === location.search && resumed.consume()) {
          const next = resumed.data;
          deferViewerDrafts(next);
          loadedBootstrapRequestKey.current = `${bootstrapRequestKey(next.viewer.id, next.workspace.urlKey)}:local-store`;
          localCheckpointRef.current = localStoreCursor(resumed.checkpoint);
          rememberChatPlatform(next);
          rememberTrashRetention(next);
          rememberUploadLimit(next);
          localStoreShadow.confirm(next);
          dispatchData(next);
        }
        finish();
      })
      .catch((error: unknown) => {
        if (stopped) return;
        if (epoch !== logoutEpoch && error && typeof error === 'object' && 'name' in error && error.name === 'AbortError') return retry();
        if (transientReadFailure(error)) {
          // A failed connection leaves the session unknown. Show the connection error and retry startup.
          setStartupUnreachable(true);
          const deadline = Date.now() + retryAfter(error);
          retryWait = new AbortController();
          startupRetryRef.current = () => {
            if (document.visibilityState !== 'hidden' && Date.now() >= deadline) retry();
          };
          void waitForRead(retryWait.signal, startupRetryDelay(attempts++), retryAfter(error)).then(retry, () => undefined);
          return;
        }
        setStartupUnreachable(false);
        setSession(null);
        setAccount(null);
        clearNavigationCache();
        finish();
      });
    const finish = () => {
      startupRequest.current = undefined;
      startupRetryRef.current = undefined;
      setAuthReady(true);
    };
    settle(startup.ready, startup.epoch);
    return () => { stopped = true; retryWait?.abort(); };
    // eslint-disable-next-line react-hooks/exhaustive-deps -- startup runs once on mount; later navigation goes through the bootstrap effect
  }, []);
  const online = useOnlineStatus(), directoryDrafts = baseData?.drafts;
  useEffect(() => {
    const pending = directoryDrafts && pendingViewerDrafts.get(directoryDrafts);
    const snapshot = dataRef.current;
    if (!online || !pending || pending.loading || !snapshot || snapshot.workspace.urlKey !== requestedWorkspaceKey || session?.user.id !== snapshot.viewer.id) return;
    pending.loading = true;
    const signal = currentReadSession();
    void (pending.retry ? waitToRetry(signal, pending.attempt ?? 0, pending.retry) : Promise.resolve()).then(() => loadViewerDrafts(requestedWorkspaceKey, signal)({ ...snapshot }), () => snapshot).then(({ drafts }) => {
      if (signal.aborted || drafts === directoryDrafts) { pending.loading = false; return; }
      setData(current => {
        if (!current?.drafts || pendingViewerDrafts.get(current.drafts) !== pending) return current;
        const merged = new Map(current.drafts.map(draft => [draft.id, draft]));
        for (const draft of drafts) {
          const held = merged.get(draft.id);
          if (!pending.deleted.has(draft.id) && (!held || isDraftOlder(held.updatedAt, draft.updatedAt))) merged.set(draft.id, draft);
        }
        const next = [...merged.values()], partial = pendingViewerDrafts.get(drafts);
        if (partial) pendingViewerDrafts.set(next, { ...partial, deleted: pending.deleted, attempt: (pending.attempt ?? 0) + 1 });
        return { ...current, drafts: next };
      });
    });
  }, [online, directoryDrafts, location.key, requestedWorkspaceKey, session?.user.id, setData]);
  const themeSyncRef = useRef<string>("");
  // Bumped when a pending settings write fails, so its old value re-applies.
  const [settingsOverridesRevision, setSettingsOverridesRevision] = useState(0);
  useEffect(() => {
    const bump = () => setSettingsOverridesRevision((value) => value + 1);
    window.addEventListener(USER_SETTINGS_OVERRIDES_EVENT, bump);
    return () => window.removeEventListener(USER_SETTINGS_OVERRIDES_EVENT, bump);
  }, []);
  const accountWorkspaceKey = data?.workspace.urlKey;
  const accountViewerId = data?.viewer.id;
  const accountUserSettings = data?.userSettings;
  const accountWorkspaceSettings = data?.workspaceSettings;
  useEffect(() => {
    if (!accountWorkspaceKey || !accountViewerId || !accountUserSettings || !accountWorkspaceSettings) return;
    const serverSettings = accountUserSettings[accountViewerId];
    if (!serverSettings) return;
    // A refresh fetched before a preference save landed still carries the old
    // values; newer local writes win until the server reflects them.
    const settings = overlayUserSettings(accountWorkspaceKey, serverSettings);
    setRuntimePreferences(settings);
    setWorkspaceRuntimePreferences(accountWorkspaceSettings);
    const root = document.documentElement;
    // Reconcile account settings with the first-paint cache so default
    // "System preference" does not wipe an explicit Light/Dark choice.
    const applied = applyAccountTheme({
      interfaceTheme: settings.interfaceTheme,
      lightTheme: settings.lightTheme,
      darkTheme: settings.darkTheme,
    });
    if (
      // Settings read from a cached snapshot are never written back; the confirmed ones decide.
      !snapshotUnconfirmed &&
      themeNeedsAccountSync(settings, applied) &&
      themeSyncRef.current !== `${accountWorkspaceKey}:${accountViewerId}:${applied.interfaceTheme}`
    ) {
      themeSyncRef.current = `${accountWorkspaceKey}:${accountViewerId}:${applied.interfaceTheme}`;
      void persistUserSettings(accountWorkspaceKey, accountViewerId, {
        expectedInterfaceTheme: settings.interfaceTheme ?? "System preference",
        interfaceTheme: applied.interfaceTheme,
        lightTheme: applied.lightTheme,
        darkTheme: applied.darkTheme,
      }).catch(() => {
        themeSyncRef.current = "";
      });
    }
    root.style.fontSize =
      settings.fontSize === "Small"
        ? "14px"
        : settings.fontSize === "Large"
          ? "18px"
          : "";
    root.classList.toggle(
      "settings-pointer-cursor",
      Boolean(settings.pointerCursor),
    );
    root.classList.toggle(
      "settings-underline-links",
      Boolean(settings.underlineLinks),
    );
    root.classList.toggle(
      "settings-reduce-animated-media",
      Boolean(settings.disableAnimatedImages),
    );
  }, [
    accountWorkspaceKey,
    accountViewerId,
    accountUserSettings,
    accountWorkspaceSettings,
    settingsOverridesRevision,
    snapshotUnconfirmed,
  ]);
  const oauthPath = location.pathname === "/oauth/authorize";
  const connectPath =
    location.pathname === "/connect/oauth/complete" ||
    location.pathname === "/connect/figma/callback" ||
    location.pathname === "/connect/figma/desktop-redirect" ||
    location.pathname === "/connect/sentry" ||
    location.pathname === "/connect/sentry/callback";
  const authTokenPath =
    location.pathname === "/auth/token" ||
    location.pathname === "/auth/email" ||
    location.pathname.startsWith("/auth/saml") ||
    location.pathname.startsWith("/auth/web-saml");
  const authErrorPath = location.pathname === "/auth/error";
  const authGoogleCallbackPath =
    location.pathname === "/auth/google/callback" ||
    location.pathname === "/auth/oidc/callback";
  const mobileAuthPath = location.pathname === "/mobile-auth";
  const authPath =
    [
      "/login",
      "/signup",
      "/verify-email",
      "/forgot-password",
      "/reset-password",
    ].some((path) => location.pathname === path) ||
    location.pathname.startsWith("/invite/") ||
    location.pathname.startsWith("/join/") ||
    authTokenPath ||
    authErrorPath ||
    authGoogleCallbackPath ||
    mobileAuthPath;
  useEffect(() => {
    if (authReady && !session && (oauthPath || connectPath)) {
      const returnTo = `${location.pathname}${location.search}${location.hash}`;
      navigateTo(`/login?returnTo=${encodeURIComponent(returnTo)}`, {
        replace: true,
      });
    }
  }, [
    authReady,
    connectPath,
    location.hash,
    location.pathname,
    location.search,
    navigateTo,
    oauthPath,
    session,
  ]);
  useEffect(() => {
    if (!authPath || !session) confirmedAuthNavigation.current = undefined;
    if (
      authReady &&
      session &&
      authPath &&
      confirmedAuthNavigation.current !== session.user.id &&
      !location.pathname.startsWith("/invite/") &&
      !location.pathname.startsWith("/join/") &&
      !authTokenPath &&
      !authErrorPath &&
      !authGoogleCallbackPath &&
      !mobileAuthPath
    ) {
      const destination = authReturnPath(new URLSearchParams(location.search).get("returnTo"));
      const current = location.pathname + location.search + location.hash;
      navigateTo(destination === current ? "/" : destination, { replace: true });
    }
  }, [authPath, authReady, authTokenPath, authErrorPath, authGoogleCallbackPath, mobileAuthPath, location.pathname, location.search, location.hash, navigateTo, session]);
  const membership = useMemo(() => JSON.stringify(account?.workspaces.map(({ workspace }) => [workspace.id, workspace.urlKey])), [account?.workspaces]);
  const formerKeys = useMemo(() => ({ viewer: account?.viewer.id, membership, requests: new Map<string, Promise<string>>() }), [account?.viewer.id, membership]);
  const formerKey = !authPath && !oauthPath && !connectPath && account?.workspaces.length &&
    !account.workspaces.some(item => item.workspace.urlKey === requestedWorkspaceKey) ? requestedWorkspaceKey : "";
  const [resolvedKey, setResolvedKey] = useState<{ scope: typeof formerKeys; key: string; id: string }>();
  if (resolvedKey && (resolvedKey.key !== formerKey || resolvedKey.scope !== formerKeys)) setResolvedKey(undefined);
  const formerId = resolvedKey?.scope === formerKeys && resolvedKey.key === formerKey ? resolvedKey.id : undefined;
  const renamed = formerId && account?.workspaces.find(item => item.workspace.id === formerId)?.workspace;
  const resolvingKey = Boolean(formerKey && (formerId === undefined || renamed));
  useEffect(() => {
    if (!formerKey || formerId !== undefined) return;
    let lookup = formerKeys.requests.get(formerKey);
    if (!lookup) {
      lookup = request<AccountBootstrap & { renamedWorkspaceId?: string }>(
        `/api/account/bootstrap?previousKey=${encodeURIComponent(formerKey)}`, { headers: { "X-Workspace-Key": "" } },
      ).then(result => result.viewer.id === formerKeys.viewer ? result.renamedWorkspaceId ?? "" : "").catch(() => {
        formerKeys.requests.delete(formerKey);
        return "";
      });
      formerKeys.requests.set(formerKey, lookup);
    }
    let active = true;
    void lookup.then(id => { if (active) setResolvedKey({ scope: formerKeys, key: formerKey, id }); });
    return () => { active = false; };
  }, [formerKeys, formerKey, formerId]);
  useEffect(() => {
    if (formerKey && renamed)
      navigateTo(location.pathname.replace(/^\/[^/]+/, () => workspaceRootPath(renamed.urlKey)) + location.search + location.hash, { replace: true });
  }, [formerKey, renamed, location, navigateTo]);
  useEffect(() => {
    // Route bootstrap can replace the workspace and viewer together.
    const setData = dispatchData;
    if (!account) return;
    if (authPath || oauthPath || connectPath) return;
    if (
      account.workspaces.length === 0 &&
      route.kind !== "workspace-onboarding"
    ) {
      setData(null);
      navigateTo(workspaceOnboardingPath(), { replace: true });
      return;
    }
    if (route.kind === "root") {
      const next =
        account.workspaces.find(
          (item) => item.workspace.urlKey === account.lastWorkspaceKey,
        )?.workspace ?? account.workspaces[0]?.workspace;
      navigateTo(
        next
          ? `/${encodeURIComponent(next.urlKey)}`
          : workspaceOnboardingPath(),
        {
          replace: true,
        },
      );
      return;
    }
    if (route.kind === "workspace-onboarding") {
      setData(null);
      return;
    }
    if (!requestedWorkspaceKey) return;
    const requestedWorkspace = account.workspaces.find(item => item.workspace.urlKey === requestedWorkspaceKey)?.workspace;
    if (!requestedWorkspace) {
      // The viewer no longer belongs to (or never had) this workspace: nothing cached for it may be shown again.
      clearNavigationCache(account.viewer.id, requestedWorkspaceKey);
      setData(null);
      setError(!resolvingKey);
      return;
    }
    // Dropping a refused snapshot changes loadedWorkspaceKey and runs this effect again.
    const refused = refusedBootstrap.current;
    refusedBootstrap.current = undefined;
    const baseRequestKey = bootstrapRequestKey(account.viewer.id, requestedWorkspaceKey, bootstrapProjection);
    const requestKey = localIssueRoute ? `${baseRequestKey}:local-store` : syncBootstrapRequestKey(baseRequestKey, useSyncSurface);
    if (refused?.key === requestKey && refused.location === locationKey.current && !loadedWorkspaceKey) return;
    // An in-workspace detail uses its authorized record and history loaders.
    // Keep the retained directory and issue-list checkpoint for the Back path.
    const checkpoint = localCheckpointRef.current;
    const invalidatedBaseline = checkpoint?.invalidated && checkpoint.workspaceKey === requestedWorkspaceKey && checkpoint.viewerId === account.viewer.id ? checkpoint : undefined;
    const refreshIdentifier = invalidatedBaseline?.refreshDetail ? detailRefreshIdentifier : undefined;
    const refreshIssueId = refreshIdentifier ? openIssueDetailId.current : undefined;
    // Navigating between issues can keep the same projection but needs a new record read.
    const inFlightKey = refreshIdentifier ? `${requestKey}:${refreshIdentifier}` : requestKey;
    const reuse = () => {
      bootstrapFailures.current = { key: '', count: 0 };
      setError(false);
    };
    if (bootstrapProjection === 'issue-detail' && checkpoint?.viewerId === account.viewer.id &&
        checkpoint.workspaceKey === requestedWorkspaceKey && dataRef.current?.workspace.id === requestedWorkspace.id &&
        loadedBootstrapRequestKey.current === `${bootstrapRequestKey(account.viewer.id, requestedWorkspaceKey)}:local-store`) return reuse();
    // Reuse keeps the loaded request key so Back can keep the same directory.
    if (requestKey !== baseRequestKey && dataRef.current?.workspace.urlKey === requestedWorkspaceKey && dataRef.current.viewer.id === account.viewer.id && loadedBootstrapRequestKey.current === requestKey) return reuse();
    // The paged fallback has no retained journal to catch up a disconnected directory.
    const refreshDirectory = bootstrapProjection === 'issue-detail' && loadedBootstrapRequestKey.current.endsWith(':local-store') && !directoryConnected();
    const navigation = bootstrapNavigationDecision({
      current: dataRef.current,
      requestedWorkspaceKey,
      viewerId: account.viewer.id,
      projection: bootstrapProjection,
      loadedRequestKey: refreshDirectory ? undefined : loadedBootstrapRequestKey.current,
      inFlightKey: bootstrapRequest.current?.key,
    });
    if (navigation === 'reuse' || navigation === 'skip' && requestKey === baseRequestKey && !(dataRef.current?.sync && dataRef.current.sync.surface !== syncSurface)) return reuse();
    const resetWait = syncResetWait(syncResets.current, syncResetKey(account.viewer.id, requestedWorkspaceKey, syncSurface), Date.now());
    if (resetWait) {
      const backoff = setTimeout(() => setBootstrapRetry(value => value + 1), resetWait);
      return () => clearTimeout(backoff);
    }
    let cancelled = false;
    let retryWait: AbortController | undefined;
    const count = bootstrapFailures.current.key === inFlightKey ? bootstrapFailures.current.count : 0;
    const retry = () => {
      if (cancelled || !retryWait) return;
      // Hold a due retry until logout answers. Confirmed sign-out cancels this subscription.
      if (logout.current) { void logout.current.then(retry, retry); return; }
      retryWait.abort();
      retryWait = undefined;
      setSnapshotConfirmationRetry(undefined);
      setBootstrapRetry(value => value + 1);
    };
    const manualRetry = () => {
      setError(false);
      retry();
    };
    // A click during a background request joins the active read.
    if (count > 2) retryWorkspace.current = manualRetry;
    const replacesLoadedRows = projectListProjection && loadedWorkspaceKey === requestedWorkspaceKey;
    if (loadedWorkspaceKey !== requestedWorkspaceKey || loadedBootstrapRequestKey.current && loadedBootstrapRequestKey.current !== requestKey) {
      // The local-store journal must confirm access before any retained issues enter the UI.
      const waitForAuthority = localIssueRoute || localStoreEnabled() && hasLocalStore(account.viewer.id, requestedWorkspace.id);
      const canShowCachedNavigation = !syncSurface || syncSurface === 'document-directory';
      const cachedNavigation = waitForAuthority || !localStoreEnabled() || !canShowCachedNavigation ? undefined : readNavigationCache(account.viewer.id, requestedWorkspaceKey);
      if (loadedWorkspaceKey !== requestedWorkspaceKey && cachedNavigation?.viewer.id === account.viewer.id && cachedNavigation.workspace.urlKey === requestedWorkspaceKey) {
        // The workspace is shown from its cached snapshot until this bootstrap confirms it.
        holdSnapshotWrites(requestedWorkspaceKey);
        setUnconfirmed({ viewerId: account.viewer.id, workspaceKey: requestedWorkspaceKey });
      }
      // The loaded workspace stays on screen until the route's bootstrap replaces it.
      if (loadedWorkspaceKey !== requestedWorkspaceKey) {
        setData(current => hydrateWorkspaceNavigation({ current, cached: cachedNavigation, requestedWorkspaceKey, viewerId: account.viewer.id, preview: initialIssueRef.current }));
      }
      if (count <= 2) setError(false);
      if (cachedNavigation && loadedWorkspaceKey !== requestedWorkspaceKey) {
        // The cached snapshot is unverified. The inbox must show the server's
        // rows even when the bootstrap stream never finishes.
        void fetchAllInboxNotifications()
          .then(notifications => {
            if (cancelled) return;
            setData(current => current?.workspace.urlKey === requestedWorkspaceKey && current.viewer.id === account.viewer.id
              ? { ...current, notifications }
              : current);
          })
          .catch(() => undefined);
      }
    }
    const load = async (signal: AbortSignal) => {
      const next = await fetchRouteBootstrap(requestedWorkspaceKey, bootstrapProjection, signal);
      if (signal.aborted) {
        syncClientFor(next)?.dispose();
        signal.throwIfAborted();
      }
      if (!refreshIdentifier || next.workspace.id !== requestedWorkspace.id || next.viewer.id !== account.viewer.id) return next;
      // A detail bootstrap only includes directory data. Recheck the open issue
      // before replacing the view so its picker stays mounted through the refresh.
      try {
        const issue = await fetchIssueRecord(refreshIssueId ?? refreshIdentifier, signal, requestedWorkspaceKey);
        return { ...next, issues: [issue, ...next.issues.filter(row => row.id !== issue.id)] };
      } catch (error) {
        if (error instanceof ApiError && [403, 404].includes(error.status)) {
          return { ...next, issues: next.issues.filter(issue => issue.id !== refreshIssueId && issue.identifier !== refreshIdentifier) };
        }
        throw error;
      }
    };
    // Cache hydration can make this workspace look loaded; share the in-flight request.
    if (bootstrapRequest.current?.key !== inFlightKey || bootstrapRequest.current.controller.signal.aborted) {
      bootstrapRequest.current?.controller.abort();
      bootstrapRequest.current?.release();
      const projectUpdatesBefore = projectUpdatesSnapshot(dataRef.current);
      bootstrapRequest.current = { settingsBefore: { ...settingsAnswer.current }, ...createBootstrapRequest(inFlightKey, load), projectUpdatesBefore };
    }
    const request = bootstrapRequest.current;
    const clear = () => { request.release(); if (bootstrapRequest.current === request) bootstrapRequest.current = null; };
    const settled = settleBootstrapRequest(request, load);
    void settled.then(clear, clear);
    settled
      .then(async next => {
        if (cancelled) return;
        next = await settleWorkspaceSaves(request.settingsBefore, next);
        if (cancelled) return;
        if (request.controller.signal.aborted || next.viewer.id !== sessionViewerRef.current) {
          syncClientFor(next)?.dispose();
          request.controller.signal.throwIfAborted();
          retryWorkspace.current = undefined;
          return;
        }
        if (retiredProjectRead(next) || refreshIdentifier && (openIssueIdentifier.current !== refreshIdentifier || localCheckpointRef.current !== invalidatedBaseline)) {
          syncClientFor(next)?.dispose();
          retryWorkspace.current = undefined;
          setBootstrapRetry(value => value + 1);
          return;
        }
        retryWorkspace.current = undefined;
        bootstrapFailures.current = { key: '', count: 0 };
        setError(false);
        rememberWorkspace(account.viewer.id, requestedWorkspaceKey);
        loadedBootstrapRequestKey.current=requestKey;
        const checkpoint = localStoreLoadedWorkspace(next)?.checkpoint;
        const restored = localStoreCursor(checkpoint);
        localCheckpointRef.current = restored;
        localStoreShadow.confirm(next);
        setIssueRefresh(undefined);
        // Fresh data wins over a cached snapshot, wherever the user went meanwhile: none of the snapshot's issue
        // rows survive the merge (rows fetched from the server since do).
        const replacesSnapshot = showsUnconfirmed(account.viewer.id, requestedWorkspaceKey);
        setData(current=>{
          const kept = replacesSnapshot && current?.workspace.urlKey === requestedWorkspaceKey ? withoutSnapshotIssues(current) : current;
          // The project-list projection replaces the workspace's issue and project rows; nothing of the earlier ones is kept.
          const base = replacesLoadedRows && kept?.workspace.urlKey === requestedWorkspaceKey && kept.viewer.id === account.viewer.id
            ? { ...kept, projects: [], issues: [], comments: {}, activities: {}, projectUpdates: {}, initiativeUpdates: {}, issueCollectionPaged: true }
            : kept;
          let merged=invalidatedBaseline || base?.sync || next.sync ? next : mergeWorkspaceDirectory(base,rebaseBootstrapProjectUpdates(request.projectUpdatesBefore,current,next));
          // Keep a newer edit only if the replacement just authorized that issue.
          if (refreshIssueId && base?.viewer.id === next.viewer.id && base.workspace.id === next.workspace.id) {
            const refreshed = next.issues.find(issue => issue.id === refreshIssueId);
            const latest = refreshed && base.issues.find(issue => issue.id === refreshed.id && !issue.isSummary && issue.version > refreshed.version);
            if (latest) merged = { ...merged, issues: merged.issues.map(issue => issue.id === latest.id ? latest : issue) };
          }
          const preview = invalidatedBaseline ? null : initialIssueRef.current;
          const withPreview=!next.sync && !restored && preview?.viewerId===account.viewer.id && preview?.key.startsWith(`${requestedWorkspaceKey}:`) && !preview.issue.isSummary
            ? {...merged,issues:mergeIssueRecords(merged.issues,[preview.issue])}
            : merged;
          if (localStoreEnabled() && !restored && (!withPreview.sync || withPreview.sync.surface === 'document-directory')) writeNavigationCacheWhenIdle(account.viewer.id, requestedWorkspaceKey, withPreview);
          return withPreview;
        });
        if (replacesSnapshot) confirmSnapshot(requestedWorkspaceKey);
      })
      .catch((error) => {
        if (cancelled) return;
        retryWorkspace.current = undefined;
        if (refreshIdentifier && openIssueIdentifier.current !== refreshIdentifier) {
          setBootstrapRetry(value => value + 1);
          return;
        }
        const dropInvalidatedBaseline = () => {
          if (!invalidatedBaseline || localCheckpointRef.current !== invalidatedBaseline) return;
          localCheckpointRef.current = undefined;
          clearNavigationCache(account.viewer.id, requestedWorkspaceKey);
          setData(current => current?.workspace.urlKey === requestedWorkspaceKey && current.viewer.id === account.viewer.id ? null : current);
        };
        const dropUnconfirmed = () => {
          if (!showsUnconfirmed(account.viewer.id, requestedWorkspaceKey)) return false;
          rejectSnapshotWrites(requestedWorkspaceKey);
          setUnconfirmed(null);
          setData(current => current?.workspace.urlKey === requestedWorkspaceKey && current.viewer.id === account.viewer.id ? null : current);
          return true;
        };
        if (error instanceof ApiError && error.status >= 400 && error.status < 500 && !transientReadFailure(error)) {
          if (loadedWorkspaceKey === requestedWorkspaceKey && (invalidatedBaseline || showsUnconfirmed(account.viewer.id, requestedWorkspaceKey) || [401, 403, 404].includes(error.status))) refusedBootstrap.current = { key: requestKey, location: locationKey.current };
          // A cached view the server refused is dropped with every cache of the workspace, never kept on screen.
          dropInvalidatedBaseline();
          if (showsUnconfirmed(account.viewer.id, requestedWorkspaceKey)) {
            clearNavigationCache(account.viewer.id, requestedWorkspaceKey);
            dropUnconfirmed();
          }
          if ([401, 403, 404].includes(error.status)) {
            clearNavigationCache(account.viewer.id, requestedWorkspaceKey);
            const rejected = syncClientFor(dataRef.current);
            if (rejected?.manifest.core.workspace.urlKey === requestedWorkspaceKey && rejected.manifest.viewerId === account.viewer.id) rejected.requestReset();
            setData(current => current?.workspace.urlKey === requestedWorkspaceKey && current.viewer.id === account.viewer.id ? null : current);
            bootstrapFailures.current = { key: '', count: 0 };
            setError(true); return;
          }
          setError('unavailable'); return;
        }
        const cached = showsUnconfirmed(account.viewer.id, requestedWorkspaceKey);
        const transient = transientReadFailure(error) || request.controller.signal.aborted;
        // A manual retry uses this route's request and keeps the quick attempts already spent.
        bootstrapFailures.current = { key: inFlightKey, count: count + 1 };
        if (cached || transient || count < 2) {
          retryWait = new AbortController();
          void waitToRetry(retryWait.signal, count, error, 400).then(retry, () => undefined);
          if (cached) setSnapshotConfirmationRetry(retry);
          if (count < 2 || cached && !invalidatedBaseline && (!syncSurface || replacesLoadedRows)) return;
          retryWorkspace.current = manualRetry;
          // Retain a matching workspace when the existing view can still render it.
          const current = dataRef.current;
          if (current?.workspace.id === requestedWorkspace.id && current.viewer.id === account.viewer.id &&
              !invalidatedBaseline && !replacesLoadedRows && current.sync?.surface === syncSurface) return;
        }
        setError(syncSurface === 'projects-page' ? { projectRequestKey: requestKey } : 'unavailable');
      });
    const cancel = () => {
      cancelled = true;
      retryWorkspace.current = undefined;
      if (retryWait) { retryWait.abort(); setSnapshotConfirmationRetry(undefined); }
    };
    cancelWorkspaceRead.current = cancel;
    return () => { cancel(); cancelWorkspaceRead.current = undefined; };
  }, [account, authPath, bootstrapRetry, resolvingKey, locationKey, connectPath, loadedWorkspaceKey, navigateTo, oauthPath, projectListProjection, bootstrapProjection, detailRefreshIdentifier, fetchRouteBootstrap, localIssueRoute, syncSurface, useSyncSurface, requestedWorkspaceKey, route.kind, confirmSnapshot, setUnconfirmed, localStoreShadow, settleWorkspaceSaves]);
  const navigationType = useNavigationType();
  const commandLocation = useRef({ location, pathRoute });
  const commandShortcutKey = useRef<string | undefined>(undefined);
  const changeCommandOpen = useCallback((open: boolean | "toggle") => {
    commandShortcutKey.current = open ? window.history.state?.key : undefined;
    setCommandOpen(open === "toggle" ? current => !current : open);
    if (!open) { setCommandCustomerPicker(false); setCommandDocumentPicker(false); setCommandIssuePicker(false); setCommandReleasePicker(false); setCommandPage(undefined); }
  }, []);
  useLayoutEffect(() => {
    const previous = commandLocation.current;
    commandLocation.current = { location, pathRoute };
    if (previous.location.key === location.key) return;
    // History can advance before the new screen commits. Keep a shortcut pressed for that entry.
    const shortcutKey = commandShortcutKey.current;
    commandShortcutKey.current = undefined;
    if (shortcutKey === location.key && "workspaceSlug" in pathRoute && "workspaceSlug" in previous.pathRoute &&
        pathRoute.workspaceSlug === previous.pathRoute.workspaceSlug) return;
    // A late issue response can fill in the title slug while the menu is opening.
    if (navigationType === "REPLACE" && pathRoute.kind === "issue" && previous.pathRoute.kind === "issue" &&
        pathRoute.workspaceSlug === previous.pathRoute.workspaceSlug && pathRoute.identifier === previous.pathRoute.identifier &&
        pathRoute.titleSlug !== previous.pathRoute.titleSlug && location.search === previous.location.search &&
        location.hash === previous.location.hash) return;
    changeCommandOpen(false);
  }, [changeCommandOpen, location, navigationType, pathRoute]);
  // Surfaces ("Actions" buttons) register a command context and ask for the palette.
  useEffect(() => {
    const open = () => changeCommandOpen(true);
    window.addEventListener(OPEN_COMMAND_MENU_EVENT, open);
    return () => window.removeEventListener(OPEN_COMMAND_MENU_EVENT, open);
  }, [changeCommandOpen]);
  useEffect(() => {
    const key = (e: KeyboardEvent) => {
      if (e.defaultPrevented || e.isComposing || !session || projectLoadFailed || surfaceLoadFailed || (error && !data)) return;
      const inComposer = route.kind === "agent" && e.target instanceof Element && e.target.closest("[data-agent-composer]");
      const targetEditable = inComposer ? !(e.metaKey || e.ctrlKey || e.altKey) : isEditableTarget(e.target);
      if ((e.metaKey || e.ctrlKey) && !targetEditable && e.key.toLowerCase() === "k") {
        e.preventDefault();
        changeCommandOpen("toggle");
        return;
      }
      // "Ask Flow" (⌘J, the reference app's "Ask the reference app"): open or close the floating agent chat. The Agent page is the chat already.
      if ((e.metaKey || e.ctrlKey) && !targetEditable && !e.shiftKey && !e.altKey && e.key.toLowerCase() === "j") {
        e.preventDefault();
        if (route.kind !== "agent" && !hasOpenShortcutScope(true)) setFloatingAgentOpen((open) => !open);
        return;
      }
      // The router index excludes visits before the user opened Flow in this tab.
      if (e.key === "Escape" && !targetEditable && !hasOpenShortcutScope() && window.history.state?.idx > 0) {
        e.preventDefault();
        window.history.back();
        return;
      }
      if (e.key === "?" && !targetEditable && !hasOpenShortcutScope() && !e.metaKey && !e.ctrlKey && !e.altKey) {
        e.preventDefault();
        window.dispatchEvent(new Event('flow:open-help-menu'));
        return;
      }
      if ((e.metaKey || e.ctrlKey) && !targetEditable && !hasOpenShortcutScope() && e.shiftKey && !e.altKey && e.key === 'ArrowUp' && route.kind === 'issue') {
        e.preventDefault();
        window.dispatchEvent(new Event('flow:open-parent-issue'));
        return;
      }
      if ((e.ctrlKey || e.metaKey) && !targetEditable && !hasOpenShortcutScope() && e.shiftKey && !e.altKey && /^Digit[1-9]$/.test(e.code) && data) {
        const teams = data.teams.filter(team => !team.archivedAt && !team.retiredAt);
        const team = teams[Number(e.code.slice(-1)) - 1];
        if (team) {
          e.preventDefault();
          navigateTo(teamHomePath(data.workspace.urlKey, team.key));
        }
        return;
      }
      if (
        e.metaKey ||
        e.ctrlKey ||
        e.altKey ||
        targetEditable ||
        hasOpenShortcutScope()
      )
        return;
      const pressed = e.key.toLowerCase();
      const now = Date.now();
      const sequence = shortcutSequence.current;
      const inSequence = now - sequence.at < 1100;
      if (inSequence && data && window.matchMedia(DESKTOP_LAYOUT_QUERY).matches) {
        const teamKey = 'teamKey' in route ? route.teamKey : route.kind === 'issue' ? data.issues.find(issue => issue.identifier === route.identifier)?.team.key : undefined;
        const team = data.teams.find(team => team.key === teamKey) ?? data.teams.find(team => !team.archivedAt && !team.retiredAt);
        const workspace = data.workspace.urlKey;
        if (sequence.key === 'g') {
          const paths: Record<string, string | undefined> = { x: team ? teamArchivePath(workspace, team.key) : undefined, e: team ? teamIssuesPath(workspace, team.key, 'all') : workspaceIssuesPath(workspace, 'all'), l: loopsPath(workspace), u: workspaceViewsPath(workspace, 'issues'), v: team ? currentCyclePath(workspace, team.key) : undefined, w: team ? upcomingCyclePath(workspace, team.key) : undefined, n: workspaceFeatureEnabled(data.workspaceSettings.featureFlags, 'initiatives') ? initiativesPath(workspace) : undefined, '-': workspaceFeatureEnabled(data.workspaceSettings.featureFlags, 'dashboards') ? dashboardsPath(workspace) : undefined };
          if (paths[pressed]) {
            e.preventDefault();
            shortcutSequence.current = { key: '', at: 0 };
            navigateTo(paths[pressed]!);
            return;
          }
        }
        if (sequence.key === 'o') {
          const pages = { p: 'projectOpen', c: 'cycleOpen', t: 'teamOpen', u: 'userOpen', v: 'viewOpen', n: 'initiativeOpen', f: 'favoriteOpen' } as const;
          const id = pages[pressed as keyof typeof pages];
          if (id) {
            e.preventDefault();
            shortcutSequence.current = { key: '', at: 0 };
            setCommandPage({ id, label: navigationPageLabels[id] });
            changeCommandOpen(true);
            return;
          }
        }
      }
      // This shortcut only selects a route. The destination still loads its
      // authorized project data before opening the composer.
      if (inSequence && sequence.key === "n" && pressed === "p" && requestedWorkspaceKey &&
          account?.workspaces.some(item => item.workspace.urlKey === requestedWorkspaceKey)) {
        e.preventDefault();
        shortcutSequence.current = { key: "", at: 0 };
        navigateTo(`${projectsPath(requestedWorkspaceKey)}?create=1`);
        return;
      }
      if (inSequence && sequence.key === "n" && pressed === "r" && data) {
        e.preventDefault();
        shortcutSequence.current = { key: "", at: 0 };
        if (releasesAvailable(data)) {
          // On a scheduled pipeline's page (or one of its releases) the composer opens for it; elsewhere pick a pipeline first.
          const open = routePipeline(data, window.location.pathname)?.pipeline;
          if (open?.type === "scheduled") setReleaseComposer(open);
          else if (creatablePipelines(data).length) { setCommandReleasePicker(true); changeCommandOpen(true); }
        }
        return;
      }
      if (inSequence && sequence.key === "n" && pressed === "i" && data) {
        e.preventDefault();
        shortcutSequence.current = { key: "", at: 0 };
        navigateTo(`${initiativesPath(data.workspace.urlKey)}?create=1`);
        return;
      }
      if (inSequence && sequence.key === "g" && pressed === "t" && data) {
        // Go to triage: the current team's, else the first triage team the viewer belongs to.
        const routeKey = "teamKey" in route && typeof route.teamKey === "string" ? route.teamKey.toLowerCase() : undefined;
        const issueTeamId = route.kind === "issue" ? data.issues.find((issue) => issue.identifier.toUpperCase() === route.identifier.toUpperCase())?.team.id : undefined;
        const triageTeams = data.teams.filter((team) => data.teamSettings?.[team.id]?.triageEnabled && !team.archivedAt);
        const target = triageTeams.find((team) => team.key.toLowerCase() === routeKey || team.id === issueTeamId)
          ?? triageTeams.find((team) => data.teamMembers.some((member) => member.teamId === team.id && member.userId === data.viewer.id))
          ?? triageTeams[0];
        e.preventDefault();
        shortcutSequence.current = { key: "", at: 0 };
        if (target) navigateTo(teamTriagePath(data.workspace.urlKey, target.key));
        return;
      }
      if (inSequence && sequence.key === "g" && pressed === "i" && data) {
        e.preventDefault();
        shortcutSequence.current = { key: "", at: 0 };
        navigateTo(inboxPath(data.workspace.urlKey));
        return;
      }
      if (inSequence && sequence.key === "g" && pressed === "m" && data) {
        e.preventDefault();
        shortcutSequence.current = { key: "", at: 0 };
        navigateTo(myIssuesPath(data.workspace.urlKey));
        return;
      }
      if (inSequence && sequence.key === "g" && pressed === "j" && data) {
        e.preventDefault();
        shortcutSequence.current = { key: "", at: 0 };
        navigateTo(agentPath(data.workspace.urlKey));
        return;
      }
      if (inSequence && sequence.key === "g" && pressed === "d" && data) {
        e.preventDefault();
        shortcutSequence.current = { key: "", at: 0 };
        navigateTo(draftsPath(data.workspace.urlKey));
        return;
      }
      if (inSequence && sequence.key === "g" && pressed === "a" && data) {
        e.preventDefault();
        shortcutSequence.current = { key: "", at: 0 };
        navigateTo(workspaceIssuesPath(data.workspace.urlKey, "active"));
        return;
      }
      if (inSequence && sequence.key === "g" && pressed === "b" && data) {
        e.preventDefault();
        shortcutSequence.current = { key: "", at: 0 };
        navigateTo(workspaceIssuesPath(data.workspace.urlKey, "backlog"));
        return;
      }
      if (inSequence && sequence.key === "g" && pressed === "c" && data) {
        const team = data.teams.find(item => !item.archivedAt && !item.retiredAt) ?? data.teams[0];
        e.preventDefault();
        shortcutSequence.current = { key: "", at: 0 };
        if (team) navigateTo(teamCyclesPath(data.workspace.urlKey, team.key));
        return;
      }
      if (inSequence && sequence.key === "g" && pressed === "p" && data) {
        e.preventDefault();
        shortcutSequence.current = { key: "", at: 0 };
        navigateTo(projectsPath(data.workspace.urlKey));
        return;
      }
      if (inSequence && sequence.key === "g" && pressed === "r" && data) {
        e.preventDefault();
        shortcutSequence.current = { key: "", at: 0 };
        navigateTo(reviewsPath(data.workspace.urlKey));
        return;
      }
      if (inSequence && sequence.key === "g" && pressed === "f" && data) {
        e.preventDefault();
        shortcutSequence.current = { key: "", at: 0 };
        if (data.viewerRole !== "guest" && workspaceFeatureEnabled(data.workspaceSettings.featureFlags, "pulse"))
          navigateTo(pulseSidebarPath(data.workspace.urlKey, pulseUnread.state.count));
        return;
      }
      if (inSequence && sequence.key === "g" && pressed === "q" && data) {
        e.preventDefault();
        shortcutSequence.current = { key: "", at: 0 };
        if (data.viewerRole !== "guest" && workspaceFeatureEnabled(data.workspaceSettings.featureFlags, "customer-requests"))
          navigateTo(customersPath(data.workspace.urlKey));
        return;
      }
      if (inSequence && sequence.key === "o" && pressed === "q" && data) {
        e.preventDefault();
        shortcutSequence.current = { key: "", at: 0 };
        if (data.viewerRole !== "guest" && workspaceFeatureEnabled(data.workspaceSettings.featureFlags, "customer-requests")) {
          setCommandCustomerPicker(true);
          changeCommandOpen(true);
        }
        return;
      }
      if (inSequence && sequence.key === "o" && pressed === "p" && data) {
        e.preventDefault();
        shortcutSequence.current = { key: "", at: 0 };
        navigateTo(projectsPath(data.workspace.urlKey));
        return;
      }
      if (inSequence && sequence.key === "o" && pressed === "d" && data) {
        e.preventDefault();
        shortcutSequence.current = { key: "", at: 0 };
        setCommandDocumentPicker(true);
        changeCommandOpen(true);
        return;
      }
      if (inSequence && sequence.key === "o" && pressed === "i" && data) {
        e.preventDefault();
        shortcutSequence.current = { key: "", at: 0 };
        setCommandIssuePicker(true);
        changeCommandOpen(true);
        return;
      }
      if (inSequence && sequence.key === "g" && pressed === "s" && data) {
        e.preventDefault();
        shortcutSequence.current = { key: "", at: 0 };
        navigateTo(settingsPath(data.workspace.urlKey, data.viewerRole === "admin" ? "workspace" : "preferences"));
        return;
      }
      if (pressed === "n" || pressed === "g" || pressed === "o") {
        shortcutSequence.current = { key: pressed, at: now };
        return;
      }
      if (pressed === "]" && (['my-issues', 'project', 'initiative'].includes(route.kind) || window.matchMedia(DESKTOP_LAYOUT_QUERY).matches)) {
        e.preventDefault();
        window.dispatchEvent(new Event('flow:toggle-right-sidebar'));
        return;
      }
      shortcutSequence.current = { key: "", at: 0 };
      if (pressed === "v" && window.matchMedia(DESKTOP_LAYOUT_QUERY).matches) {
        e.preventDefault();
        openCreateIssue(undefined, { expanded: true });
        return;
      }
      if (pressed === "/" && data && route.kind !== "settings" && route.kind !== "new-team") {
        e.preventDefault();
        navigateTo(searchPath(data.workspace.urlKey));
        return;
      }
      if (pressed === "q" || pressed === "c") {
        e.preventDefault();
        openCreateIssue(pressed === "c" ? createIssueShortcutContext(route, data) : undefined);
      }
    };
    addEventListener("keydown", key);
    return () => removeEventListener("keydown", key);
  }, [account, changeCommandOpen, data, error, navigateTo, openCreateIssue, projectLoadFailed, requestedWorkspaceKey, route, session, surfaceLoadFailed]);
  useEffect(() => {
    const params = new URLSearchParams(location.search);
    if (
      location.pathname.includes("/issues/") &&
      params.get("create") === "1" &&
      params.get("template")
    )
      setCreateOpen(true);
  }, [location.pathname, location.search, setCreateOpen]);
  const [floatingAgentOpen, setFloatingAgentOpen] = useState<boolean>();
  // Bottom-right "Chat history" popover; picking a chat opens it in the floating chat (no navigation).
  const chatHistoryOpen = !!historyRemoved;
  const [floatingAgentSession, setFloatingAgentSession] = useState<AgentSession>();
  const chatHistoryButtonRef = useRef<HTMLButtonElement>(null);
  const agentButtons = useMemo(() => (
    <div className="bottom-agent">
      {/* Minimized floating chats park here as pills's bottom bar. */}
      <div className="bottom-agent__chats" data-agent-dock-slot="" />
      <FlowTooltip disabled={floatingAgentOpen} label="New chat" shortcut="⌘ J" side="top">
        <button
          aria-label="Agent"
          aria-expanded={Boolean(floatingAgentOpen)}
          onClick={() => setFloatingAgentOpen((value) => !value)}
          type="button"
        >
          <AgentCursorGlyph size={14} />
          <span>Agent</span>
        </button>
      </FlowTooltip>
      <FlowTooltip align="end" alignOffset={2} disabled={chatHistoryOpen} label="Chat history…" side="top">
        <button
          aria-expanded={chatHistoryOpen}
          aria-haspopup="dialog"
          aria-label="Chat history"
          onClick={() => setHistoryRemoved(ids => ids ? undefined : new Set())}
          ref={chatHistoryButtonRef}
          type="button"
        >
          <AgentHistoryGlyph size={14} />
        </button>
      </FlowTooltip>
    </div>
  ), [chatHistoryOpen, floatingAgentOpen]);
  useEffect(() => { if (!floatingAgentOpen) setFloatingAgentSession(undefined); }, [floatingAgentOpen]);
  // A chat deleted from a floating chat leaves the lists; Undo on the toast lists it again and reopens it there.
  const removeAgentSession = (id: string) => {
    forgetChat(id);
    setData(current => current ? withAgentSession(current, id) : current);
  };
  const restoreAgentSessionInUi = (session: AgentSession) => {
    rememberChat(session.id);
    setData(current => current ? withAgentSession(current, session.id, session) : current);
    setClosedAgentSessionIds(current => new Set(current).add(session.id));
    setFloatingAgentRequest(undefined);
    setFloatingAgentSession(session);
    setFloatingAgentOpen(true);
  };
  // "Ask Flow" with a typed question (⌘K Tab): the floating chat opens on a fresh conversation that sends it at once.
  const [floatingAgentRequest, setFloatingAgentRequest] = useState<{ id: number } & FloatingAgentRequest>();
  const floatingAgentIssue = useLinkedIssue(floatingAgentOpen ? floatingAgentRequest?.issueId : undefined, data ?? undefined);
  // A page (e.g. a document's selection toolbar) asks for the floating chat, the reference app's "Ask agent" on a selection;
  // an "Issue created" toast's "Ask Flow" opens it with the issue mentioned.
  useEffect(() => {
    const listener = (event: Event) => {
      const detail = (event as CustomEvent<FloatingAgentRequest>).detail ?? {};
      setFloatingAgentRequest({ id: Date.now(), prompt: detail.prompt, quote: detail.quote, mentions: detail.mentions, issueId: detail.issueId });
      setFloatingAgentOpen(true);
    };
    window.addEventListener(OPEN_FLOATING_AGENT_EVENT, listener);
    return () => window.removeEventListener(OPEN_FLOATING_AGENT_EVENT, listener);
  }, []);
  const selectedIssue =
    route.kind === "issue"
      ? data?.issues.find(
          (i) => i.identifier.toUpperCase() === route.identifier.toUpperCase(),
        ) ||
        // A link to an identifier the issue had before it moved to another team.
        data?.issues.find((i) =>
          i.previousIdentifiers?.some((identifier) => identifier.toUpperCase() === route.identifier.toUpperCase()),
        ) ||
        null
      : null;
  openIssueDetailId.current = route.kind === 'issue' && route.workspaceSlug === data?.workspace.urlKey && selectedIssue && !selectedIssue.isSummary ? selectedIssue.id : undefined;
  const [issueContextLoading, setIssueContextLoading] = useState(false);
  const [initialIssue, setInitialIssue] = useState<{key:string;viewerId:string;issue:Issue} | null>(null);
  const [detailAccessPending,setDetailAccessPending]=useState('');
  useEffect(()=>{initialIssueRef.current=null;setInitialIssue(null);setDetailAccessPending('');},[session?.user.id]);
  const issueContextKey = useRef('');
  const issueVisit = useRef<IssueVisit | undefined>(undefined);
  useEffect(() => () => issueVisit.current?.abort(), [openLocalWorkspace, session?.user.id]);
  const recordIdentifier = route.kind === 'issue' ? route.identifier : '';
  const detailWorkspaceKey = route.kind === 'issue' ? route.workspaceSlug : '';
  const detailKey = `${detailWorkspaceKey}:${recordIdentifier}`;
  const detailViewerId=session?.user.id;
  const detailLookupId=selectedIssue?.id ?? recordIdentifier;
  const initialRecord = !data?.sync && initialIssue?.key === detailKey && initialIssue.viewerId===session?.user.id ? initialIssue.issue : undefined;
  const deletedPreviewLabels = data && deletedLabels.get(data.workspace.id);
  const previewIssue = initialRecord && deletedPreviewLabels ? stripDeletedIssueLabels(initialRecord, deletedPreviewLabels) : initialRecord;
  const detailVersion = selectedIssue?.version;
  const detailSyncVersion = syncClient?.get({ kind: 'issue', id: detailLookupId })?.version;
  const missingIssueRecord = Boolean(recordIdentifier && (!selectedIssue || selectedIssue.isSummary || selectedIssue.needsDetailRefresh));
  useEffect(() => {
    if (!authReady || !detailViewerId || !detailWorkspaceKey || !recordIdentifier || !missingIssueRecord || detailAccessPending===detailWorkspaceKey) return;
    const viewerId=detailViewerId;
    const key = `${detailWorkspaceKey}:${recordIdentifier}`;
    const controller = new AbortController();
    const signal = syncClient?.requestSignal(controller.signal) ?? controller.signal;
    const directory = dataRef.current;
    const workspaceId = directory?.workspace.id;
    const warmRecord = workspaceId && detailVersion !== undefined
      ? issueVisit.current?.takeRecord(detailLookupId, { viewerId, workspaceId, workspaceKey: detailWorkspaceKey }, detailVersion, syncClient)
      : undefined;
    if (!warmRecord) setIssueContextLoading(true);
    void watchIssues(async removed => {
      const issue = await (warmRecord ?? fetchIssueRecord(detailLookupId, signal, detailWorkspaceKey));
      if (removed.has(issue.id)) return;
      if (signal.aborted || !syncScopeMatches(dataRef.current, syncClient) || sessionViewerRef.current!==viewerId) return;
      if (!warmRecord && directory?.workspace.urlKey === detailWorkspaceKey && directory.viewer.id === viewerId) noteIssueReply(issue, directory);
      if (warmRecord && localCheckpointRef.current) performance.mark('flow:local-store:detail-record-ready');
      issueContextKey.current = key;
      initialIssueRef.current={key,viewerId,issue};
      setInitialIssue({key,viewerId,issue});
      dispatchData(current => {
        if (current?.workspace.urlKey !== detailWorkspaceKey || current.viewer.id !== viewerId || !syncScopeMatches(current, syncClient)) return current;
        let issues: Issue[];
        if (!current.issueCollectionPaged && localCheckpointRef.current?.workspaceKey === detailWorkspaceKey) {
          const index = current.issues.findIndex(row => row.id === issue.id);
          issues = index < 0 ? [...current.issues, issue] : current.issues.map((row, i) =>
            i === index && (row.version ?? 0) <= (issue.version ?? 0) ? issue : row);
        } else issues = mergeIssueRecords(current.issues, [issue]);
        return { ...current, issues };
      });
    }).catch(error => { if (!signal.aborted && syncScopeMatches(dataRef.current, syncClient) && sessionViewerRef.current===viewerId) {
      issueContextKey.current = key;
      if(initialIssueRef.current?.key===key)initialIssueRef.current=null;
      setInitialIssue(current=>current?.key===key?null:current);
      if (error instanceof ApiError && [403,404].includes(error.status)) {
        changeAccess();
        dispatchData(current=>current?.workspace.urlKey===detailWorkspaceKey && syncScopeMatches(current, syncClient)?{...current,issues:current.issues.filter(issue=>issue.identifier.toUpperCase()!==recordIdentifier.toUpperCase())}:current);
      }
      toast.error('Could not load issue', { description: error.message });
    } })
      .finally(() => { if (!signal.aborted) setIssueContextLoading(false); });
    return () => controller.abort();
  }, [authReady,detailViewerId,detailLookupId,detailWorkspaceKey,recordIdentifier,missingIssueRecord,detailAccessPending,detailVersion,detailSyncVersion,syncClient,changeAccess,watchIssues]);
  const historyIssueId=selectedIssue?.id;
  const historyIssueSummary=Boolean(selectedIssue?.isSummary);
  const historyRequests = useMemo(() => new IssueHistoryRequests(setData), [setData]);
  const fullAccess = useIssueAccess(data, historyIssueId, id => dropInaccessibleIssue(id));
  const { props: historyProps, historyUnverified } = useIssueHistory({
    access: fullAccess.access, onAccessLost: fullAccess.lost,
    requests: historyRequests, data, issue: selectedIssue, visit: issueVisit, checkpoint: Boolean(localCheckpointRef.current),
    enabled: data?.workspace.urlKey === detailWorkspaceKey && data.viewer.id === detailViewerId,
    accessPending: detailAccessPending === detailWorkspaceKey,
  });
  const relatedIssueKey=JSON.stringify([selectedIssue?.parentId,...(selectedIssue?.subIssueIds ?? [])].filter(Boolean));
  useEffect(()=>{
    if(!data?.issueCollectionPaged || !historyIssueId || historyIssueSummary || relatedIssueKey==='[]')return;
    const controller=new AbortController(), workspace=data.workspace.urlKey, viewerId=data.viewer.id;
    const signal=syncClient?.requestSignal(controller.signal) ?? controller.signal;
    void fetchIssueRelated(historyIssueId,signal).then(related=>{
      if(!signal.aborted)dispatchData(current=>current?.workspace.urlKey===workspace && current.viewer.id===viewerId && syncScopeMatches(current,syncClient)?{...current,issues:mergeIssueRecords(current.issues,related)}:current);
    }).catch(()=>undefined);
    return()=>controller.abort();
  },[data?.issueCollectionPaged,data?.workspace.urlKey,data?.viewer.id,historyIssueId,historyIssueSummary,relatedIssueKey,syncClient]);
  const selectedProject =
    !data?.resourceDetailsOmitted && (route.kind === "project" || route.kind === "project-saved-view")
      ? // A stale-prefix or legacy slug (a link made before a rename) still resolves; the canonical-URL effect redirects.
        findBySlugRef(data?.projects, route.projectSlugId) || null
      : null;
  // The paged workspace data leaves project descriptions out: the open project reads its own.
  const projectBodyPending = useProjectBody(data, selectedProject, setData);
  const projectOverviewPending = route.kind === "project" && route.tab === "overview" && projectBodyPending;
  useEffect(() => {
    const resolved = (event: Event) => {
      const { issue, workspaceKey, viewerId } = (event as CustomEvent<CommentActionResolution>).detail;
      dispatchData(current => current?.workspace.urlKey === workspaceKey && current.viewer.id === viewerId ? { ...current, issues: current.issues.map(item => item.id === issue.id ? issue : item) } : current);
    };
    window.addEventListener(COMMENT_ACTION_RESOLVED, resolved);
    return () => window.removeEventListener(COMMENT_ACTION_RESOLVED, resolved);
  }, []);
  // Show the search result canvas while the destination negotiates its read scope.
  const searchDocumentPending = route.kind === 'document' && searchDocumentRoute && (
    snapshotUnconfirmed || useSyncSurface && loadedBootstrapRequestKey.current !== syncBootstrapRequestKey(
      bootstrapRequestKey(searchDocumentRoute.viewerId, route.workspaceSlug), useSyncSurface,
    )
  );
  const documentSlug = route.kind === 'document' && !searchDocumentPending ? route.documentSlugId : undefined;
  const documentCandidate =
    documentSlug
      ? (data?.documents.find(
          (document) =>
            document.slugId === documentSlug ||
            document.id === documentSlug,
        ) ??
          // Slugs follow the title but keep their trailing hex suffix, so links made before a rename still resolve.
          findDocumentBySlugSuffix(data?.documents ?? [], documentSlug)) ||
        null
      : null;
  const documentCompleteness = documentCandidate && syncClient?.get({ kind: 'document', id: documentCandidate.id })?.completeness;
  const selectedDocument = documentCandidate && documentCompleteness !== 'deleted' && (
    hasCreatedDocumentBody(documentCandidate) ||
    (!data?.resourceDetailsOmitted && !documentContentPending(documentCandidate) || syncClient) &&
      (!syncClient || documentCompleteness === 'detail' || documentCompleteness === 'stale' && syncClient.getDetail({ kind: 'document', id: documentCandidate.id }))
  ) ? documentCandidate : null;
  const selectedDocumentId = selectedDocument?.id;
  useEffect(() => selectedDocumentId && syncClient ? syncClient.retainDetail({ kind: 'document', id: selectedDocumentId }) : undefined, [selectedDocumentId, syncClient]);
  // A deleted document stays on its URL (read-only, restorable) while it is in the trash.
  const trashedDocument = documentSlug && (!data?.resourceDetailsOmitted || syncClient) ? resourceTrashedDocument(data?.trash, documentSlug) : undefined;
  const trashBodyLoaded = data && trashedDocument && documentBodyLoaded(data, trashedDocument.document);
  const pageDocument = trashedDocument ? (trashBodyLoaded ? trashedDocument.document : null) : selectedDocument;
  const refreshOpenResourceDocument = async (client: SyncClient, ref: string, refreshComments = false) => {
    const stillOpen = (current: BootstrapData | null): current is BootstrapData =>
      current !== null && data !== null && syncScopeMatches(current, client) && current.workspace.id === data.workspace.id &&
      current.viewer.id === data.viewer.id && current.viewer.id === sessionViewerRef.current &&
      window.location.pathname === location.pathname;
    const snapshot = dataRef.current;
    if (!stillOpen(snapshot)) return;
    try {
      const loaded = await refreshResourceDocument(snapshot, ref, client.requestSignal());
      setData(current => stillOpen(current) ? applyResourceDocument(current, loaded) : current);
      if (refreshComments && !loaded.entry && stillOpen(dataRef.current)) {
        const id = loaded.document.id;
        const comments = await loadResourceComments(snapshot.workspace.urlKey, id, client.requestSignal()).catch(error => {
          if (error instanceof ApiError && [403, 404].includes(error.status)) return undefined;
          throw error;
        });
        if (!comments) return;
        setData(current => stillOpen(current) && !current.trash.some(entry => entry.resourceType === 'document' && entry.resourceId === id)
          ? { ...current, comments: { ...current.comments, [id]: comments } } : current);
      }
    } catch (error) {
      if (!stillOpen(dataRef.current)) return;
      if (error instanceof ApiError && [401, 403, 404].includes(error.status)) {
        if (pageDocument || error.status === 401) client.requestReset();
        return;
      }
      throw error;
    }
  };
  const refreshOpenDocumentBaseline = useLatestRef(async (client: SyncClient) => {
    const snapshot = dataRef.current;
    const stillOpen = (current: BootstrapData | null) => current && syncScopeMatches(current, client) &&
      current.viewer.id === sessionViewerRef.current && window.location.pathname === location.pathname;
    if (!snapshot || !stillOpen(snapshot)) return;
    if (!documentSlug) { client.requestReset(); return; }
    const ref = pageDocument?.id ?? documentSlug;
    try {
      const next = await refreshResourceDocumentBaseline(snapshot, ref, client.requestSignal());
      // Replace the baseline and open document together so a newer SSE cursor does not remount the page.
      setData(current => {
        // The rebuilt surface carries no drafts; keep the viewer's live ones.
        if (stillOpen(current)) return current ? { ...next, drafts: current.drafts } : next;
        if (syncClientFor(current) !== syncClientFor(next)) syncClientFor(next)?.dispose();
        return current;
      });
    } catch (error) {
      if (!stillOpen(dataRef.current)) return;
      // A transient outage keeps the open document: revalidate it in its current scope and leave the
      // baseline for the next head advance instead of replacing the page with a workspace reload.
      if (isConnectivityError(error) && !client.disposed) return refreshOpenResourceDocument(client, ref);
      client.requestReset();
    }
  });
  // A document the loaded data does not hold yet (one an Agent reply just wrote) is fetched instead of left blank.
  const routeDocument = useRouteDocument({
    data, slugId: documentSlug, found: Boolean(pageDocument) && documentCompleteness !== 'stale',
    missingFromBootstrap: !pageDocument && openResourceDocumentMissing(data, route), setData,
  });
  const openingSearchDocument = !snapshotUnconfirmed && routeDocument !== 'missing' ? searchDocumentRoute?.document : undefined;
  useEffect(() => {
    if (searchDocument && !searchDocumentRoute) setSearchDocument(undefined);
  }, [searchDocument, searchDocumentRoute]);
  const selectedCustomer =
    route.kind === "customer"
      ? data?.customers.find((customer) =>
          route.customerSlugId.endsWith(customer.id.slice(-12)),
        ) || null
      : null;
  const selectedInitiative =
    route.kind === "initiative"
      ? findBySlugRef(data?.initiatives, route.initiativeSlugId) || null
      : null;
  // Paged workspaces load project/initiative updates per entity on demand.
  const updateDates = useEntityUpdatesLoader(data, setData);
  useRequestEntityUpdates("project", selectedProject ? [selectedProject.id] : []);
  useRequestEntityUpdates("initiative", selectedInitiative ? [selectedInitiative.id] : []);
  const cycleTeam =
    "teamKey" in route &&
    (route.kind === "team-cycles" ||
      route.kind === "cycle" ||
      route.kind === "cycle-upcoming")
      ? data?.teams.find(
          (team) => team.key.toLowerCase() === route.teamKey.toLowerCase(),
        )
      : undefined;
  const selectedCycle =
    route.kind === "cycle"
      ? route.cycleId === "active"
        ? ([...(data?.cycles ?? [])]
            .filter(
              (cycle) =>
                cycle.status === "current" &&
                cycleTeam?.id === cycle.teamId,
            )
            .sort((a, b) => a.startsAt.localeCompare(b.startsAt))[0] ?? null)
        : data?.cycles.find(
            (cycle) => cycle.teamId === cycleTeam?.id && String(cycle.number) === route.cycleId,
          ) || null
      : route.kind === "cycle-upcoming"
        ? ([...(data?.cycles ?? [])]
            .filter(
              (cycle) =>
                cycle.status === "upcoming" &&
                cycleTeam?.id === cycle.teamId,
            )
            .sort((a, b) => a.startsAt.localeCompare(b.startsAt))[0] ?? null)
        : null;
  const selectedReview =
    route.kind === "review"
      ? data?.reviews.find((item) => item.slugId === route.reviewSlug) || null
      : null;
  const availableSavedViews = data?.savedViews ?? [];
  const issueSavedViews = availableSavedViews.filter(
    (view) =>
      view.resource !== "projects" &&
      view.resource !== "initiativeProjects" &&
      !view.projectId,
  );
  const projectSavedViews = availableSavedViews.filter(
    (view) => view.resource === "projects",
  );
  const selectedSavedView =
    route.kind === "workspace-saved-view" || route.kind === "team-saved-view"
      ? issueSavedViews.find(
          (view) => view.id === route.viewId || view.slugId === route.viewId,
        ) || null
      : null;
  const selectedProjectSavedView =
    route.kind === "projects-saved-view" ||
    route.kind === "team-projects-saved-view"
      ? projectSavedViews.find(
          (view) => view.id === route.viewId || view.slugId === route.viewId,
        ) || null
      : null;
  const projectFacetViews = availableSavedViews.filter(
    (view) => view.resource === "issues" && view.projectId,
  );
  const selectedProjectFacetView =
    route.kind === "project-saved-view"
      ? projectFacetViews.find(
          (view) => view.id === route.viewId || view.slugId === route.viewId,
        ) || null
      : null;
  const viewedResourceType: SearchResourceType | undefined = selectedIssue
    ? "issue"
    : selectedProjectFacetView
      ? "view"
      : selectedProject
        ? "project"
        : selectedInitiative
          ? "initiative"
          : selectedDocument
            ? "document"
            : selectedCustomer
              ? "customer"
              : selectedSavedView || selectedProjectSavedView
                ? "view"
                : undefined;
  const viewedResourceId =
    selectedIssue?.id ??
    selectedProjectFacetView?.id ??
    selectedProject?.id ??
    selectedInitiative?.id ??
    selectedDocument?.id ??
    selectedCustomer?.id ??
    selectedSavedView?.id ??
    selectedProjectSavedView?.id;
  useEffect(() => {
    if (data && !viewedResourceType && recordedResource.current.startsWith(`${data.workspace.id}:project:`)) {
      recordedResource.current = "";
    }
    if (!data || !viewedResourceType || !viewedResourceId || historyUnverified) return;
    const key = `${data.workspace.id}:${viewedResourceType}:${viewedResourceId}`;
    if (recordedResource.current === key) return;
    recordedResource.current = key;
    void recordRecentResource(viewedResourceType, viewedResourceId).catch(
      () => {
        if (recordedResource.current === key) recordedResource.current = "";
      },
    );
  }, [data, historyUnverified, viewedResourceId, viewedResourceType]);
  useEffect(() => {
    const update = (event: Event) => {
      const { workspaceKey, preferences } = (event as CustomEvent<{ workspaceKey: string; preferences: ResourcePreferences }>).detail;
      dispatchData(current => current?.workspace.urlKey === workspaceKey ? overlayPendingFavoriteIntents(mergeResourcePreferences(current, preferences)) : current);
    };
    window.addEventListener(RESOURCE_PREFERENCES_UPDATED, update);
    return () => window.removeEventListener(RESOURCE_PREFERENCES_UPDATED, update);
  }, []);
  useEffect(() => {
    const update = (event: Event) => {
      const delta = (event as CustomEvent<{ workspaceKey: string; resourceType: string; resourceId: string; favorite: import('@/types/flow').Favorite | null }>).detail;
      dispatchData(current => current?.workspace.urlKey === delta.workspaceKey ? applyFavoriteDelta(current, delta) : current);
    };
    window.addEventListener(FAVORITES_CHANGED, update);
    return () => window.removeEventListener(FAVORITES_CHANGED, update);
  }, []);
  // Team overview pins and sections change locally first (see team-resource-sync).
  // The open overview renders the change itself; the workspace copy follows
  // as a transition so it never delays that.
  useEffect(() => onTeamResourcesChange(change => startTransition(() => dispatchData(current => {
    if (!current?.teams.some(team => team.id === change.teamId)) return current;
    const state = { resources: current.teamPinnedResources ?? [], sections: current.teamResourceSections ?? [] };
    const next = applyTeamResourcesChange(state, change);
    return next === state ? current : { ...current, teamPinnedResources: next.resources, teamResourceSections: next.sections };
  }))), []);
  const localCheckpoint = localCheckpointRef.current;
  const localBaselineCursor = localCheckpoint && !localCheckpoint.invalidated && localCheckpoint.workspaceId === data?.workspace.id && localCheckpoint.workspaceKey === data?.workspace.urlKey && localCheckpoint.viewerId === data?.viewer.id ? localCheckpoint.cursor : undefined;
  const localRealtimeScope = !snapshotUnconfirmed && renderedStartup ? localSliceScope(data) : undefined;
  const settingsRead = useRef<{ client: SyncClient; controller: AbortController } | null>(null);
  const refreshViewerSettings = useCallback((client: SyncClient, live = false) => {
    const { viewerId, core } = client.manifest;
    const workspace = core.workspace.urlKey;
    settingsRead.current?.controller.abort();
    const controller = new AbortController();
    settingsRead.current = { client, controller };
    const clear = () => { if (settingsRead.current?.controller === controller) settingsRead.current = null; };
    const signal = client.requestSignal(AbortSignal.any([controller.signal, currentReadSession()]));
    const read = async (attempt: number) => {
      try {
        const settings = await singleReadAttempt(signal, () => fetchUserSettings(workspace, signal));
        dispatchData(current => !signal.aborted && current?.workspace.urlKey === workspace && current.viewer.id === viewerId && syncScopeMatches(current, client)
          ? { ...current, userSettings: { ...current.userSettings, [viewerId]: settings } }
          : current);
      } catch (error) {
        if (controller.signal.aborted) return;
        if (readRefused(error) || readRefused(signal.reason)) {
          // The stream recovers a refused delivery without acknowledging it.
          if (live && attempt === 0) { clear(); throw error; }
          if (!client.disposed && sessionViewerRef.current === viewerId) client.requestReset();
        } else if (!signal.aborted && (transientReadFailure(error) || error instanceof ApiError && error.status === 500)) {
          void waitToRetry(signal, attempt, error).then(() => read(attempt + 1), clear);
          return;
        }
      }
      clear();
    };
    return read(0);
  }, []);
  const settingsRevision = syncClient?.viewerSettingsRevision;
  useEffect(() => {
    if (syncClient && settingsRevision) void refreshViewerSettings(syncClient);
  }, [syncClient, settingsRevision, refreshViewerSettings]);
  // Resource-window manifests carry the domain-event head for legacy wakeups.
  const resourceWindowCursor = syncClient?.manifest.capabilities.includes('resource-windows') ? syncClient.manifest.head : undefined;
  const journalRealtime = Boolean(syncClient) && resourceWindowCursor === undefined;
  useEffect(() => {
    let lastForce: string | undefined;
    const invalidateIssues = (event: Event) => {
      refreshCommentActionsOnReconnect(event);
      const detail = (event as CustomEvent<IssueQueryInvalidation>).detail;
      const current = dataRef.current;
      if (detail?.force && current?.workspace.urlKey === detail.workspaceKey && (!detail.eventId || lastForce !== detail.eventId)) {
        lastForce = detail.eventId;
        changeAccess();
      }
      if (detail?.removedIssueIds?.length && current?.workspace.urlKey === detail.workspaceKey) {
        const gone = new Set(detail.removedIssueIds);
        if (detail.issueId && detail.eventId && !detail.force) {
          for (const row of current.issues) if (row.parentId === detail.issueId) gone.add(row.id);
        }
        for (const id of gone) {
          for (const invalidate of outstanding.current) invalidate(id);
          historyRequests.invalidate(id);
          choices.confirmed.delete(id);
        }
        if (initialIssueRef.current && gone.has(initialIssueRef.current.issue.id)) { initialIssueRef.current = null; setInitialIssue(null); }
        dispatchData(value => {
          if (value?.workspace.id !== current.workspace.id || value.viewer.id !== current.viewer.id) return value;
          const comments = { ...value.comments }, activities = { ...value.activities }, issueHistoryCursors = { ...value.issueHistoryCursors };
          for (const id of gone) { delete comments[id]; delete activities[id]; delete issueHistoryCursors[id]; }
          return deriveResourceCounts({ ...value, comments, activities, issueHistoryCursors, issues: value.issues.filter(row => !gone.has(row.id)) });
        });
      }
      if (!detail?.labelIds?.length || !current || current.workspace.urlKey !== detail.workspaceKey) return;
      clearNavigationCache(current.viewer.id, detail.workspaceKey);
      dispatchData({ workspaceId: current.workspace.id, deletedLabelIds: detail.labelIds });
    };
    window.addEventListener(ISSUE_QUERY_INVALIDATED, invalidateIssues);
    return () => window.removeEventListener(ISSUE_QUERY_INVALIDATED, invalidateIssues);
  }, [changeAccess, projectWorkspaceId, projectViewerId, historyRequests, choices]);
  const realtime = useWorkspaceRealtime({
    // The stream starts once a bootstrap confirmed the workspace, resuming from the cursor it left off at; a
    // cached snapshot is never patched by replayed events.
    workspaceKey: snapshotUnconfirmed || !renderedStartup ? undefined : data?.workspace.urlKey,
    viewerId: snapshotUnconfirmed || !renderedStartup ? undefined : data?.viewer.id,
    snapshot: data,
    syncV2: journalRealtime,
    syncCursor: journalRealtime ? syncClient?.manifest.head : undefined,
    baselineCursor: resourceWindowCursor ?? localBaselineCursor,
    localBaseline: localCheckpoint?.baseline,
    committedCursor: () => localStoreShadow.eventCursor(localCheckpoint?.baseline),
    resourceWindow: resourceWindowCursor !== undefined,
    localWorkspaceId: localRealtimeScope?.workspaceId,
    onStoreOwner: localStoreShadow.owner,
    onReplayError: (error, id) => {
      if (error.code === "write_unconfirmed" && localRealtimeScope) {
        toast.error(translateTitle("The server could not confirm this change. It may have been saved."));
        refreshAfterConfirmedWrite(() => refreshIssuesById(localRealtimeScope.workspaceKey, [id], currentReadSession()));
      } else toast.error(translateTitle(error.status === 409 ? 'Issue changed in another session' : 'Could not update issue'));
    },
    onPendingEdits: setPendingEdits,
    issueId: selectedIssue?.id,
    route: location.pathname,
    remoteRoute: Boolean(selectedIssue && foreignIssueUpdates.has(selectedIssue)),
    onJournalActivity: localStoreShadow.schedule,
    onRemoteSync: async (event) => {
      const workspace = data?.workspace.urlKey;
      if (!workspace) return;
      const viewerId=data.viewer.id;
      if (inboxUnread.receive(workspace, viewerId, event)) return;
      // An earlier settings refresh can finish after the local PATCH.
      const personalEdit = event.type === 'user_settings.updated' && event.aggregateId === viewerId;
      const answerAtStart = settingsAnswer.current.user;
      // A save can be timestamped before it takes the row lock. If its
      // answer crossed our read, start a new read after that answer.
      const settledSettings = async <T,>(scope: 'user' | 'workspace', read: (key: string) => Promise<T>) => {
        for (;;) {
          const answer = settingsAnswer.current[scope];
          const settings = await read(workspace);
          if (answer === settingsAnswer.current[scope]) return settings;
        }
      };
      if (event.type === 'workspace_preferences.updated' || personalEdit || /^(workspace_member|team_member|membership)\./.test(event.type)) {
        window.dispatchEvent(new CustomEvent(COMMENT_ACTIONS_CHANGED));
      }
      if (event.type === 'issue.permissions_updated') window.dispatchEvent(new CustomEvent(COMMENT_ACTIONS_CHANGED, { detail: event.aggregateId }));
      // An open Share popover re-reads who can open the document when its access, or a membership that feeds it, changes.
      const documentAccessChanged = /^document\.permissions?_(updated|deleted)$/.test(event.type);
      if (documentAccessChanged) window.dispatchEvent(new CustomEvent(DOCUMENT_ACCESS_CHANGED_EVENT, { detail: { documentId: event.aggregateId || undefined } }));
      else if (/^(workspace_member|team_member|membership)\./.test(event.type)) window.dispatchEvent(new CustomEvent(DOCUMENT_ACCESS_CHANGED_EVENT, { detail: {} }));
      // The Template button re-reads which templates the viewer can use.
      if (/^document_template\./.test(event.type)) window.dispatchEvent(new CustomEvent(DOCUMENT_TEMPLATES_CHANGED_EVENT));
      if (event.type.startsWith('comment.actions_') || event.payload?.commentActionsChanged) {
        window.dispatchEvent(new CustomEvent(COMMENT_ACTIONS_CHANGED, { detail: event.aggregateId }));
        if (event.type.startsWith('comment.actions_')) return;
      }
      if (isPulseRealtimeEvent(event.type)) {
        // The Pulse feed and sidebar badge read the feed API, not the bootstrap.
        pulseUnread.schedule(workspace);
        window.dispatchEvent(new CustomEvent('flow:pulse-activity', { detail: event }));
      }
      const memberChange = memberStatusChange(event);
      if (memberChange) {
        // Pickers and the "@" menu stop offering a suspended or removed person at once.
        setData(current => current?.workspace.urlKey === workspace && current.viewer.id === viewerId ? applyMemberStatusChange(current, memberChange) : current);
        // A suspension or resumption changes only who is active; a removal also
        // drops team memberships, which the reload below brings.
        if (memberChange.status !== 'departed') return;
      }
      if (event.type === 'workspace_preferences.updated') {
        const settings = await settledSettings('workspace', fetchWorkspacePreferences);
        setData(current => current?.workspace.urlKey === workspace && current.viewer.id === viewerId ? { ...current, workspaceSettings: settings } : current);
        return;
      }
      if (isLoopRunSignal(event.type)) {
        // Run progress changes no workspace data: tell an open run page, and
        // refresh the loop list (run counts) only when a run finished.
        window.dispatchEvent(new CustomEvent(LOOP_RUN_ACTIVITY_EVENT, { detail: loopRunActivity(event) }));
        if (event.type === 'loop_run.finished') await reloadLoops(workspace, viewerId);
        return;
      }
      if (event.type.startsWith('loop.')) {
        await reloadLoops(workspace, viewerId);
        return;
      }
      if (event.type.startsWith('agent.')) {
        const localSession = locallyCreatedAgentSession(event, realtimeClientId());
        if (localSession) setClosedAgentSessionIds(current => new Set(current).add(localSession));
        await reloadAgentRecords(workspace, viewerId, event);
        return;
      }
      // agent_task.* pushes never reach here: use-workspace-realtime dispatches AGENT_TASK_ACTIVITY_EVENT directly.
      const entity = event.payload?.entity;
      if (/^(favorite\.|favorite_folder\.|subscription\.)/.test(event.type)) {
        const preferences = await fetchResourcePreferences(workspace);
        setData(current => current?.workspace.urlKey === workspace && current.viewer.id === viewerId ? overlayPendingFavoriteIntents(mergeResourcePreferences(current, preferences)) : current);
        return;
      }
      // Team overview pins and sections: refetch only that team's list.
      if (await refreshTeamResourcesForEvent(data, event)) return;
      const resync = event.type === 'resync' || event.type === 'workspace.resync_required';
      const activeSync = syncClientFor(dataRef.current);
      if (activeSync) {
        // The paged inbox and badge already received this delivery above.
        if (event.type === 'notification.created') return;
        if (activeSync.manifest.capabilities.includes('resource-windows')) {
          if (event.type === 'sync.resource_baseline') {
            // The server compares the confirmed snapshot's epoch and head.
            // Resetting on every follower join would rejoin on each refresh.
            try { await activeSync.catchUp(() => refreshOpenDocumentBaseline.current(activeSync)); }
            catch (error) { if (!(error instanceof SyncResetRequired) && !activeSync.disposed) throw error; }
            return;
          }
          if (personalEdit) {
            await refreshViewerSettings(activeSync, true);
            return;
          }
          // The feed and unread counts already handled this event. A summary
          // delivery does not change the open document or its permissions.
          if (activeSync.surface === 'document-detail' && event.type === 'pulse.summary_scheduled') return;
          // These writes can notify the page before their responses arrive.
          // Replace the authorized document without unmounting the page during the read.
          const removed = event.payload && 'removed' in event.payload && event.payload.removed === true;
          if (documentAccessChanged && !removed && activeSync.surface === 'document-detail' &&
              pageDocument && !pageDocument.deletedAt && event.aggregateId === pageDocument.id) {
            await refreshOpenDocumentBaseline.current(activeSync);
            return;
          }
          if (documentSlug && !documentAccessChanged &&
              (event.type === 'document.created' || event.type === 'document.deleted' || event.type === 'trash.restored' ||
                !removed && /^(document\.(updated|revision_restored|attachment_|comment_)|comment\.)/.test(event.type))) {
            if (activeSync.surface === 'document-detail' &&
                (!pageDocument || event.aggregateId === pageDocument.id || event.type === 'trash.restored' && pageDocument.deletedAt)) {
              await refreshOpenResourceDocument(activeSync, pageDocument?.id ?? documentSlug, /comment[._]/.test(event.type) && Boolean(pageDocument && !pageDocument.deletedAt));
            }
            return;
          }
          activeSync.requestReset();
          return;
        }
        if (!migratedSyncSignal(event.type, activeSync.surface) && event.type !== 'sync.delta' && !Array.isArray(event.payload?.transactions)) {
          activeSync.requestReset(true);
          return;
        }
        try {
          if (!activeSync.applyFrame(event.payload) || activeSync.needsCatchUp) await activeSync.catchUp();
          setData(current => syncClientFor(current) === activeSync && !activeSync.disposed ? activeSync.adapt(current) : current);
          if (resync && syncScopeMatches(dataRef.current, activeSync)) return activeSync.head;
        } catch (error) {
          if (!(error instanceof SyncResetRequired) && !activeSync.disposed) throw error;
          // Revocation clears the old snapshot before any recovery read is awaited.
          // (A disposed client already counted its reset in the sync client listener.)
          if (!activeSync.disposed) recordSyncReset(viewerId, workspace, activeSync.surface);
          clearNavigationCache(viewerId, workspace);
          initialIssueRef.current = null;
          setInitialIssue(null);
          setData(current => syncClientFor(current) === activeSync ? null : current);
          loadedBootstrapRequestKey.current = '';
          setBootstrapRetry(value => value + 1);
        }
        return;
      }
      // Everything below is an entity patch, an issue patch, a metadata reload, a refetch of just the affected
      // issues, or (only for overflow, an expired cursor and unknown event types) a full resync. See realtime-dispatch.
      const action = classifyRealtimeEvent(event, Boolean(data.issueCollectionPaged));
      const openHistoryId = historyRequests.reader?.id;
      if (event.aggregateId && event.type.startsWith('comment.') && action.kind !== 'patch' &&
          (localIssueRoute && localBaselineCursor !== undefined || !historyIssueId && event.aggregateId === openHistoryId)) {
        window.dispatchEvent(new CustomEvent('flow-issue-history-changed', { detail: event.aggregateId }));
        return;
      }
      if (event.type === 'issue.updated' && openHistoryId && event.aggregateId === openHistoryId && action.kind === 'patch') {
        const foreignEdit = !mixedIssueEdits.has(event) && event.actorId && event.actorId !== viewerId && !event.payload?.removedIssueIds?.length;
        window.dispatchEvent(Object.assign(new CustomEvent('flow-issue-history-changed', { detail: openHistoryId }), { foreignEdit }));
      }
      // Retained lists receive issue rows from the journal, but history still needs the event.
      if (localIssueRoute && localBaselineCursor !== undefined &&
          (action.kind === 'resync' || action.kind === 'refetch' || /^(issue|attachment|comment)\./.test(event.type))) return;
      if (data.issueCollectionPaged || event.payload?.removedIssueIds?.length) {
        const changed = action.kind === 'refetch' ? action.issueIds : action.kind === 'resync' && event.type === 'issue.updated' && event.aggregateId ? [event.aggregateId] : [];
        const issueIds = Array.isArray(event.payload?.removedIssueIds) ? changed.concat(event.payload.removedIssueIds) : changed;
        if (issueIds.length || event.type === 'trash.restored') window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: workspace, issueIds, removedIssueIds: event.payload?.removedIssueIds } satisfies IssueQueryInvalidation }));
      }
      if (action.kind === 'entity') {
        // Documents, projects, initiatives and team renames apply from the viewer's projected payload (realtime-entity-sync).
        await runEntityPlan(action.plan, event, {
          update: apply => setData(current => {
            if (current?.workspace.urlKey !== workspace || current.viewer.id !== viewerId) return current;
            const pending = pendingViewerDrafts.get(current.drafts), next = apply(current);
            if (action.plan.op === 'upsert-project' && event.actorId && event.actorId !== viewerId && !mixedIssueEdits.has(event) && next.issues !== current.issues) linkRemoteIssues(current.issues, next.issues);
            if (pending && action.plan.op === 'remove-user-draft') pending.deleted.add(action.plan.id);
            if (pending && action.plan.op === 'remove-user-drafts') for (const id of action.plan.ids) pending.deleted.add(id);
            if (pending && action.plan.op !== 'fetch-user-drafts' && next.drafts !== current.drafts) pendingViewerDrafts.set(next.drafts, pending);
            return next;
          }),
          snapshot: () => { const current = dataRef.current; return current?.workspace.urlKey === workspace && current.viewer.id === viewerId ? current : undefined; },
          reload: () => reloadWorkspaceMetadata(workspace, realtimeMetadataBootstrap),
          listDrafts: () => listDrafts(workspace),
          listDocumentDrafts,
          listDocumentComments,
          onDocumentComment: documentId => window.dispatchEvent(new CustomEvent(AGENT_TASK_ACTIVITY_EVENT, { detail: documentId })),
        });
        return;
      }
      // LS-0718: entity Map / SSE patch path — merge when payload is self-contained.
      if (canApplyRealtimePatch(event)) {
        setData((current) => {
          if (current?.workspace.urlKey !== workspace || current.viewer.id !== viewerId) return current;
          const result = applyRealtimePatch(current, event);
          return result.handled ? result.data : current;
        });
        return;
      }
      if (isLabelStateRenameEvent(event)) {
        setData(current => current?.workspace.urlKey === workspace && current.viewer.id === viewerId ? applyLabelStateRename(current, event) : current);
        await reloadWorkspaceMetadata(workspace, realtimeMetadataBootstrap);
        return;
      }
      if (action.kind === 'metadata' && metadataOnlyRealtimeEvent(event)) {
        await reloadWorkspaceMetadata(workspace, realtimeMetadataBootstrap);
        const projectId = event.aggregateId;
        if (event.type === 'project.update_created' && projectId) {
          setData(current => current?.workspace.urlKey === workspace && current.viewer.id === viewerId ? archiveProjectUpdateReminders(current, projectId) : current);
        }
        return;
      }
      if (action.kind === 'refetch') {
        const gone = new Set(action.removedIssueIds);
        // Only issues already held need a fresh copy; paged lists reload through the invalidation event.
        const held = new Set((dataRef.current?.issues ?? []).map(issue => issue.id));
        const wanted = action.issueIds.filter(id => !gone.has(id) && held.has(id));
        if (gone.size) setData(current => current?.workspace.urlKey === workspace && current.viewer.id === viewerId ? deriveResourceCounts({ ...current, issues: current.issues.filter(issue => !gone.has(issue.id)) }) : current);
        if (data.issueCollectionPaged && !wanted.length && !gone.size)
          setData(current => current?.workspace.urlKey === workspace && current.viewer.id === viewerId ? { ...current, issueCollectionRevision: (current.issueCollectionRevision ?? 0) + 1 } : current);
        if (wanted.length) {
          const returned = new Set<string>();
          for (let start = 0; start < wanted.length; start += 500) {
            const chunk = wanted.slice(start, start + 500);
            const page = await watchIssues(async removed => {
              const result = await listIssueRecords({ filter: { field: 'id', operator: 'in', values: chunk }, archived: 'all', limit: chunk.length }, undefined, workspace);
              for (const id of removed) returned.add(id);
              return { items: result.items.filter(row => !removed.has(row.id)) };
            });
            page.items.forEach(issue => returned.add(issue.id));
            setData(current => current?.workspace.urlKey === workspace && current.viewer.id === viewerId ? deriveResourceCounts({ ...current, issues: current.issueCollectionPaged ? mergeIssueRecords(current.issues, page.items) : mergeScopedIssues(current, page.items).issues }) : current);
          }
          // Requested but not returned: the viewer can no longer see them.
          const missing = wanted.filter(id => !returned.has(id));
          if (missing.length) setData(current => current?.workspace.urlKey === workspace && current.viewer.id === viewerId ? deriveResourceCounts({ ...current, issues: current.issues.filter(issue => !missing.includes(issue.id)) }) : current);
        }
        return;
      }
      const issue = event.payload?.issue ?? (
        entity && typeof entity === "object" && "identifier" in entity
          ? (entity as Issue)
          : undefined
      );
      if (event.type.startsWith('comment.') && issue) {
        issueContextKey.current = '';
        window.dispatchEvent(new CustomEvent('flow-issue-history-changed', { detail: issue.id }));
        return;
      }
      const checkedIds=data.issues.map(issue=>issue.id);
      const eventFields=event.payload as Record<string,unknown>|undefined;
      const cosmeticTeamChange=(event.type==='team.updated'||event.type==='team.settings_updated') && eventFields && ['name','icon','color','description','timezone','showInitiatives'].some(key=>Object.hasOwn(eventFields,key)) && !['access','private','retired','parentTeamId','membershipRestriction'].some(key=>Object.hasOwn(eventFields,key));
      const checkVisibility=data.issueCollectionPaged && requiresIssueVisibilityCheck(event.type) && !cosmeticTeamChange;
      // Directory events of a paged workspace only change the slim metadata projection.
      const slim = action.kind === 'metadata' && Boolean(data.issueCollectionPaged);
      // A resync started on the directory cannot replace the destination's
      // snapshot while its own authorized document bootstrap is in flight.
      const openedDocument = () => {
        const open = bootstrapDocumentRef.current;
        return open && (route.kind !== 'document' || open.documentSlugId !== route.documentSlugId || open.workspaceSlug !== route.workspaceSlug);
      };
      if(checkVisibility && /resync|member|permission|shared|unshared/.test(event.type))setDetailAccessPending(workspace);
      const settingsBefore = { ...settingsAnswer.current };
      const projectUpdatesBefore = projectUpdatesSnapshot(dataRef.current);
      let next:BootstrapData, visibility:{ids:string[]}|undefined;
      let changeCursor: string | undefined, cacheGeneration: number;
      const load = async () => {
        const generation = navigationCacheGeneration();
        let cursor: string | undefined;
        const [visible, snapshot] = await Promise.all([
          checkVisibility ? fetchVisibleIssueIds(workspace, checkedIds) : undefined,
          slim ? realtimeMetadataBootstrap(workspace) : fetchBootstrap(workspace, bootstrapRefreshProjection({
            routeProjection: bootstrapProjection, loadedRequestKey: loadedBootstrapRequestKey.current, viewerId, workspaceKey: workspace,
          }), undefined, undefined, value => { cursor = value; }),
        ]);
        return [visible, snapshot, cursor, generation] as const;
      };
      try {
        [visibility, next, changeCursor, cacheGeneration] = await load();
        // A permission change cleared the caches meanwhile. Read again. The
        // event queue repeats the event if another change overtakes that read.
        if (sessionViewerRef.current === viewerId && retiredProjectRead(next)) [visibility, next, changeCursor, cacheGeneration] = await load();
        if (openedDocument()) return;
        if (route.kind === 'document') next = await loadOpenResourceDocument(next, () => openDocumentFor(workspace));
        if (sessionViewerRef.current===viewerId && retiredProjectRead(next)) throw new Error('Workspace read was superseded');
      } catch(error) {
        if(checkVisibility && sessionViewerRef.current===viewerId)setDetailAccessPending(workspace);
        throw error;
      }
      if(sessionViewerRef.current!==viewerId || next.viewer.id!==viewerId)return;
      const checked=new Set(checkedIds), visible=visibility ? new Set(visibility.ids):undefined;
      if(checkVisibility)setDetailAccessPending(workspace);
      if (visible && initialIssueRef.current?.key.startsWith(`${workspace}:`) && !visible.has(initialIssueRef.current.issue.id)) {
        initialIssueRef.current=null;
        setInitialIssue(null);
      }
      const payload=event.payload as Record<string,unknown> | undefined;
      const deletedLabelIds = Array.isArray(payload?.labelIds) ? new Set(payload.labelIds as string[]) : undefined;
      const deletedWorkflowState=event.type==='workflow_state.deleted' ? payload : undefined;
      const crossed = personalEdit && answerAtStart !== settingsAnswer.current.user;
      const saved = crossed ? await settledSettings('user', fetchUserSettings) : undefined;
      next = await settleWorkspaceSaves(settingsBefore, next);
      const applies = (current: BootstrapData | null): current is BootstrapData =>
        current?.workspace.urlKey === workspace && current.viewer.id === viewerId && !syncClientFor(current) && !openedDocument() && !retiredProjectRead(next);
      setData(current=>{
        if (!applies(current)) return current;
        const authorized=visible?new Set([...visible,...current.issues.filter(issue=>!checked.has(issue.id)).map(issue=>issue.id)]):undefined;
        let merged=mergeWorkspaceDirectory(current,rebaseBootstrapProjectUpdates(projectUpdatesBefore,current,next),authorized);
        if (crossed) {
          merged = { ...merged, userSettings: { ...merged.userSettings, [viewerId]: saved?.userId === viewerId ? saved : current.userSettings[viewerId] } };
        }
        if(deletedLabelIds)merged.issues=merged.issues.map(issue=>issue.labels.some(label=>deletedLabelIds.has(label.id))?{...issue,labels:issue.labels.filter(label=>!deletedLabelIds.has(label.id))}:issue);
        if(deletedWorkflowState){
          const replacement=next.states.find(state=>state.id===deletedWorkflowState.replacementStateId);
          if(replacement)merged.issues=merged.issues.map(issue=>issue.team.id===deletedWorkflowState.teamId&&issue.state.id===deletedWorkflowState.stateId?{...issue,state:replacement,needsDetailRefresh:!issue.isSummary}:issue);
        }
        if (!merged.sync) writeRecoveredNavigationCache(viewerId, workspace, merged, cacheGeneration);
        return merged;
      });
      if(deletedWorkflowState)window.dispatchEvent(new CustomEvent('flow-issue-query-invalidated',{detail:{workspaceKey:workspace}}));
      const removedIssueIds = visible && checkedIds.filter(id => !visible.has(id));
      if (removedIssueIds?.length) window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: workspace, force: true, removedIssueIds: applies(dataRef.current) ? removedIssueIds : undefined } }));
      if(checkVisibility && selectedIssue && visible?.has(selectedIssue.id)) {
        const refreshed=await fetchIssueRecord(selectedIssue.id,undefined,workspace);
        setData(current=>current?.workspace.urlKey===workspace && current.viewer.id===viewerId?{...current,issues:mergeIssueRecords(current.issues,[refreshed])}:current);
      }
      if(checkVisibility && sessionViewerRef.current===viewerId)setDetailAccessPending(current=>current===workspace?'':current);
      if (resync && applies(dataRef.current)) return changeCursor;
    },
  });
  const directoryConnected = useEffectEvent(() => realtime.connected);
  useEffect(() => {
    // A resumed workspace has already checked the journal. Its stream starts
    // at the confirmed domain cursor and wakes the store for subsequent events.
    if (realtime.connected && localBaselineCursor === undefined) localStoreShadow.schedule(data?.viewer.id, data?.workspace.urlKey);
  }, [data?.viewer.id, data?.workspace.urlKey, localBaselineCursor, localStoreShadow, realtime.connected]);
  useDesktopNotifications(data);
  const connectedSync = useRef<typeof syncClient>(undefined);
  useEffect(() => {
    const disconnected = syncClient && connectedSync.current === syncClient && !realtime.connected;
    connectedSync.current = realtime.connected ? syncClient : undefined;
    // EventSource hides refusals. Check access immediately on a dropped
    // window stream, even when the next connection cannot open.
    if (disconnected && (syncClient.surface === 'projects-page' || syncClient.surface === 'initiatives-page')) {
      void syncClient.catchUp().catch(() => { /* Access errors reset the client. Reconnect retries transport errors. */ });
    }
    if (!syncClient || !realtime.connected) return;
    let active = true;
    let retry: ReturnType<typeof setTimeout> | undefined;
    const reconcile = async (attempt: number) => {
      try { await syncClient.catchUp(() => refreshOpenDocumentBaseline.current(syncClient)); }
      catch {
        if (!active || syncClient.disposed) return;
        if (attempt < 2) retry = setTimeout(() => void reconcile(attempt + 1), 400);
        else syncClient.requestReset(!syncClient.manifest.capabilities.includes('resource-windows'));
      }
    };
    // Cover commits between H0 catch-up and the shared SSE connection becoming ready.
    void reconcile(0);
    return () => { active = false; clearTimeout(retry); };
  }, [syncClient, realtime.connected, refreshOpenDocumentBaseline]);
  const applyIssueReplies = (replies: Issue[], counts = false, fallback?: (row: Issue) => void) => {
    const current = dataRef.current, generation = accessHead.current;
    if (!replies.length || !data || !sameWorkspace(current) || sessionViewerRef.current !== data.viewer.id) return;
    dispatchData({ workspaceId: data.workspace.id, viewerId: data.viewer.id, access, epoch: data.sync?.authzEpoch, replies, counts });
    const epoch = current.sync?.authzEpoch;
    if (!current.issueCollectionPaged || (generation === access && epoch === data.sync?.authzEpoch)) return;
    const held = new Set(current.issues.map(row => row.id));
    const expected = new Map(replies.filter(row => !held.has(row.id)).map(row => [row.id, row]));
    if (!expected.size) return;
    const session = currentWriteSession(currentReadSession());
    const valid = () => !session.aborted && generation === accessHead.current && sameWorkspace(dataRef.current) &&
      sessionViewerRef.current === current.viewer.id && dataRef.current.sync?.authzEpoch === epoch;
    const ids = [...expected.keys()];
    choices.checks.add(expected);
    const done = watchIssues(async removed => {
      const timer = new AbortController(), signal = AbortSignal.any([session, timer.signal]);
      const deadline = abortableDelay(10_000, signal).then(() => { timer.abort(); throw signal.reason; });
      try {
        for (let attempt = 0; attempt < 3 && valid() && !signal.aborted; attempt++) {
          for (const id of removed) expected.delete(id);
          if (!expected.size) return;
          const failure = await refreshIssuesById(current.workspace.urlKey, [...expected.keys()], signal, undefined, { valid, expected, deadline }).catch(error => error);
          for (const id of removed) expected.delete(id);
          if (!expected.size || !valid()) return;
          if (attempt < 2) await waitToRetry(signal, attempt, failure);
        }
      } finally {
        choices.checks.delete(expected);
        timer.abort();
        if (fallback && valid()) for (const row of expected.values()) if (!removed.has(row.id)) fallback(row);
      }
    }).catch(() => undefined);
    return { ids, done };
  };
  const replaceIssue = (issue: Issue) => { applyIssueReplies([issue], true); };
  const updateIssueAttachments = (issueId: string, update: (attachments: Issue['attachments']) => Issue['attachments']) =>
    setData(current => current && current.workspace.id === data?.workspace.id && current.viewer.id === data?.viewer.id
      ? { ...current, issues: current.issues.map(issue => issue.id === issueId ? { ...issue, attachments: update(issue.attachments ?? []) } : issue) }
      : current);
  const applyTeamMembership = (teamId: string, userId: string, member: boolean, role: TeamRole) => {
    const joinedAt = new Date().toISOString();
    setData(current => {
      if (!current || current.workspace.id !== data?.workspace.id || current.viewer.id !== data?.viewer.id) return current;
      const matches = (item: BootstrapData['teamMembers'][number]) => item.teamId === teamId && item.userId === userId;
      const existing = current.teamMembers.find(matches);
      const teamMembers = member
        ? existing ? current.teamMembers.map(item => matches(item) ? { ...item, role } : item)
          : [...current.teamMembers, { teamId, userId, role, joinedAt }]
        : current.teamMembers.filter(item => !matches(item));
      return { ...current, teamMembers };
    });
  };
  const applyRelease = (saved: Release) => setData(current => {
    if (!current || current.workspace.id !== data?.workspace.id || current.viewer.id !== data?.viewer.id) return current;
    const releases = current.releases.some(item => item.id === saved.id)
      ? current.releases.map(item => item.id === saved.id ? saved : item)
      : [saved, ...current.releases];
    return { ...current, releases };
  });
  // The viewer lost access to an open issue: drop it, like a 403/404 issue record read does.
  const dropInaccessibleIssue = (issueId: string) => {
    if (data?.issueCollectionPaged) window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: data.workspace.urlKey, force: true } }));
    setData(current => {
      if (!current || current.workspace.id !== data?.workspace.id || current.viewer.id !== data.viewer.id) return current;
      const comments = { ...current.comments }, activities = { ...current.activities }, issueHistoryCursors = { ...current.issueHistoryCursors };
      delete comments[issueId];
      delete activities[issueId];
      delete issueHistoryCursors[issueId];
      return deriveResourceCounts({ ...current, comments, activities, issueHistoryCursors, issues: current.issues.filter(issue => issue.id !== issueId) });
    });
  };
  const updateIssueComments = (
    issueId: string,
    updater: (comments: Comment[]) => Comment[],
  ) =>
    setData((current) =>
      current
        ? {
            ...current,
            comments: {
              ...current.comments,
              [issueId]: updater(current.comments[issueId] ?? []),
            },
          }
        : current,
    );
  const createCommentOptimistically = async (
    issue: Issue,
    body: string,
    bodyData?: Record<string, unknown>,
    parentId?: string,
    creationKey?: string,
  ) => {
    if (!data) throw new Error("Workspace is not loaded");
    const temporary: Comment = {
      id: `optimistic-${crypto.randomUUID()}`,
      version: 0,
      body,
      bodyData,
      parentId,
      reactions: {},
      createdAt: new Date().toISOString(),
      user: data.viewer,
    };
    updateIssueComments(issue.id, (comments) => [...comments, temporary]);
    const posts = historyRequests.posts.get(issue.id) ?? new Set<Promise<Comment>>();
    const post = createComment(issue.id, body, bodyData, parentId, creationKey);
    historyRequests.posts.set(issue.id, posts);
    posts.add(post);
    try {
      const saved = await post;
      updateIssueComments(issue.id, (comments) =>
        comments.some(comment => comment.id === saved.id)
          ? comments.filter(comment => comment.id !== temporary.id)
          : comments.map(comment => comment.id === temporary.id ? saved : comment),
      );
      return saved;
    } catch (error) {
      updateIssueComments(issue.id, (comments) =>
        comments.filter((comment) => comment.id !== temporary.id),
      );
      toast.error("Could not post comment", {
        description: error instanceof Error ? error.message : undefined,
      });
      throw error;
    } finally {
      posts.delete(post);
      if (!posts.size) historyRequests.posts.delete(issue.id);
    }
  };
  const editCommentOptimistically = async (
    issue: Issue,
    id: string,
    body: string,
    bodyData?: Record<string, unknown>,
  ) => {
    const current = data?.comments[issue.id]?.find(
      (comment) => comment.id === id,
    );
    if (!current) throw new Error("Comment not found");
    updateIssueComments(issue.id, (comments) =>
      comments.map((comment) =>
        comment.id === id
          ? { ...comment, body, bodyData, editedAt: new Date().toISOString() }
          : comment,
      ),
    );
    const finish = historyRequests.beginCommentWrite(issue.id);
    try {
      const saved = await updateComment(
        issue.id,
        id,
        body,
        bodyData,
        current.version,
      );
      updateIssueComments(issue.id, (comments) =>
        comments.map((comment) => (comment.id === id ? saved : comment)),
      );
      return saved;
    } catch (error) {
      const conflict =
        error instanceof ApiError && error.code === "VERSION_CONFLICT"
          ? (error.current as Comment | undefined)
          : undefined;
      updateIssueComments(issue.id, (comments) =>
        comments.map((comment) =>
          comment.id === id ? (conflict ?? current) : comment,
        ),
      );
      toast.error(
        conflict
          ? "Comment changed in another session"
          : "Could not edit comment",
        { description: error instanceof Error ? error.message : undefined },
      );
      throw error;
    } finally { finish(); }
  };
  const resolveCommentOptimistically = async (
    issue: Issue,
    id: string,
    resolved: boolean,
  ) => {
    const current = data?.comments[issue.id]?.find(
      (comment) => comment.id === id,
    );
    if (!current) throw new Error("Comment not found");
    updateIssueComments(issue.id, (comments) =>
      comments.map((comment) =>
        comment.id === id
          ? {
              ...comment,
              resolved,
              threadSummary: resolved ? comment.threadSummary : undefined,
            }
          : comment,
      ),
    );
    const finish = historyRequests.beginCommentWrite(issue.id);
    try {
      const saved = await resolveComment(
        issue.id,
        id,
        resolved,
        current.version,
      );
      updateIssueComments(issue.id, (comments) =>
        comments.map((comment) => (comment.id === id ? saved : comment)),
      );
      return saved;
    } catch (error) {
      const conflict =
        error instanceof ApiError && error.code === "VERSION_CONFLICT"
          ? (error.current as Comment | undefined)
          : undefined;
      updateIssueComments(issue.id, (comments) =>
        comments.map((comment) =>
          comment.id === id ? (conflict ?? current) : comment,
        ),
      );
      toast.error(
        conflict
          ? "Comment changed in another session"
          : resolved
            ? "Could not resolve comment"
            : "Could not re-open comment",
        { description: error instanceof Error ? error.message : undefined },
      );
      throw error;
    } finally { finish(); }
  };
    const deleteCommentOptimistically = async (issue: Issue, id: string) => {
    const comments = data?.comments[issue.id] ?? [];
    const index = comments.findIndex((comment) => comment.id === id);
    const removed = comments[index];
    if (!removed) return;
    updateIssueComments(issue.id, (current) =>
      current.filter((comment) => comment.id !== id && comment.parentId !== id),
    );
    const finish = historyRequests.beginCommentWrite(issue.id);
    try {
      await deleteComment(issue.id, id);
    } catch (error) {
      updateIssueComments(issue.id, (current) => {
        const next = [...current];
        next.splice(Math.min(index, next.length), 0, removed);
        return next;
      });
      toast.error("Could not delete comment", {
        description: error instanceof Error ? error.message : undefined,
      });
      throw error;
    } finally { finish(); }
  };
  const reactToCommentOptimistically = async (
    issue: Issue,
    id: string,
    emoji: string,
  ) => {
    const current = data?.comments[issue.id]?.find(
      (comment) => comment.id === id,
    );
    if (!current || !data) return;
    const users = current.reactions[emoji] ?? [];
    const reactions = {
      ...current.reactions,
      [emoji]: users.includes(data.viewer.id)
        ? users.filter((userId) => userId !== data.viewer.id)
        : [...users, data.viewer.id],
    };
    updateIssueComments(issue.id, (comments) =>
      comments.map((comment) =>
        comment.id === id ? { ...comment, reactions } : comment,
      ),
    );
    const finish = historyRequests.beginCommentWrite(issue.id);
    try {
      const saved = await toggleCommentReaction(issue.id, id, emoji);
      updateIssueComments(issue.id, (comments) =>
        comments.map((comment) => (comment.id === id ? saved : comment)),
      );
    } catch (error) {
      updateIssueComments(issue.id, (comments) =>
        comments.map((comment) => (comment.id === id ? current : comment)),
      );
      toast.error("Could not update reaction", {
        description: error instanceof Error ? error.message : undefined,
      });
      throw error;
    } finally { finish(); }
  };
  const run = async <T,>(work: () => Promise<T>, message: string) => {
    try {
      return await work();
    } catch (error) {
      toast.error(message, {
        description: error instanceof Error ? error.message : undefined,
      });
      throw error;
    }
  };
  const refreshActivity = async (
    issueId: string,
    { includeIssue = true, relatedIssueId }: { includeIssue?: boolean; relatedIssueId?: string } = {},
  ) => {
    if (!data) return;
    const workspaceKey = data.workspace.urlKey;
    const inWorkspace = (current: BootstrapData | null): current is BootstrapData =>
      current?.workspace.id === data.workspace.id && current.viewer.id === data.viewer.id &&
      current.viewer.id === sessionViewerRef.current && syncScopeMatches(current, syncClient);
    if (!inWorkspace(dataRef.current)) return;
    const reader = historyRequests.reader?.id === issueId ? historyRequests.reader : undefined;
    const refresh = historyRequests.begin(issueId);
    const scope = localSliceScope(data);
    const signal = syncClient?.requestSignal(reader?.signal) ?? reader?.signal;
    const recordIds = includeIssue ? [issueId] : [];
    if (relatedIssueId && relatedIssueId !== issueId) recordIds.push(relatedIssueId);
    const historyRead = scope
      ? loadLocalIssueHistory(issueId, scope, signal, undefined, true)
      : fetchIssueHistory(issueId, signal, undefined, workspaceKey);
    const failed = (error: unknown) => {
      if (!signal?.aborted && error instanceof ApiError && [403, 404].includes(error.status)) reader?.lost?.();
      return undefined;
    };
    const [records, history] = await Promise.all([
      Promise.all(recordIds.map(id => fetchIssueRecord(id, signal, workspaceKey).catch(id === issueId ? failed : () => undefined))),
      historyRead.catch(failed),
    ]);
    if (history && !refresh.stale) await historyRequests.waitForPosts(issueId, data, history);
    refresh.done();
    if (signal?.aborted || !inWorkspace(dataRef.current)) return;
    const issues = records.filter((record): record is Issue => Boolean(record));
    setData(current => {
      if (!inWorkspace(current)) return current;
      const next = current.issueCollectionPaged && issues.length
        ? { ...current, issues: mergeIssueRecords(current.issues, issues) }
        : mergeRefreshedIssues(current, issues);
      if (!history || refresh.stale) return next;
      return {
        ...next,
        comments: { ...next.comments, [issueId]: historyComments(data.comments[issueId], current.comments[issueId], history.comments ?? [], data.viewer.id) },
        issueHistoryCursors: { ...next.issueHistoryCursors, [issueId]: { commentsCursor: history.commentsCursor, activitiesCursor: history.activitiesCursor } },
        activities: { ...next.activities, [issueId]: history.activities ?? [] },
      };
    });
    if (!refresh.stale && reader === historyRequests.reader) reader?.finish(Boolean(history));
  };
  const updateSelected = async (input: IssueUpdateInput) => {
    if (!selectedIssue) return;
    await updateIssueById(selectedIssue, input, false);
    if (input.description !== undefined) refreshAfterConfirmedWrite(() => refreshActivity(selectedIssue.id, { includeIssue: false }));
  };
  const removeSelected = async () => {
    if (!data || !selectedIssue) return;
    await run(() => deleteIssue(selectedIssue.id), "Could not delete issue");
    setData((current) =>
      current
        ? deriveResourceCounts({
            ...current,
            issues: current.issues.filter((i) => i.id !== selectedIssue.id),
          })
        : current,
    );
    navigateTo(issueReturnPath(location.state, data.workspace.urlKey, selectedIssue), { replace: true });
  };
  const addComment = async (
    body: string,
    bodyData?: Record<string, unknown>,
    parentId?: string,
    creationKey?: string,
  ) => {
    if (!selectedIssue) return;
    await createCommentOptimistically(selectedIssue, body, bodyData, parentId, creationKey);
  };
  const editComment = async (
    id: string,
    body: string,
    bodyData?: Record<string, unknown>,
  ) => {
    if (!selectedIssue) return;
    await editCommentOptimistically(selectedIssue, id, body, bodyData);
  };
  const removeComment = async (id: string) => {
    if (!selectedIssue) return;
    await deleteCommentOptimistically(selectedIssue, id);
  };
  const reactComment = async (id: string, emoji: string) => {
    if (!selectedIssue) return;
    await reactToCommentOptimistically(selectedIssue, id, emoji);
  };
  const resolveSelectedComment = async (id: string, resolved: boolean) => {
    if (!selectedIssue) return;
    await resolveCommentOptimistically(selectedIssue, id, resolved);
  };
  const reactIssue = async (emoji: string) => {
    if (!selectedIssue) return;
    await reactToIssue(selectedIssue, emoji);
  };
  const addIssue = async (input: CreateIssueInput): Promise<Issue> => {
    if (!data) throw new Error("Workspace is not loaded");
    const source = window.location.pathname;
    const issue = await run(
      () => createIssue({ ...input, teamId: input.teamId || data.teams[0].id }),
      "Could not create issue",
    );
    const path = issuePath(data.workspace.urlKey, issue);
    if (sameWorkspace(dataRef.current)) toastIssueCreated(issue, path, translateTitle);
    startTransition(() => {
      setData((current) =>
        sameWorkspace(current) && !current.issues.some(item => item.id === issue.id)
          ? deriveResourceCounts({
              ...current,
              issues: [issue, ...current.issues],
              activities: { ...current.activities, [issue.id]: [] },
            })
          : current,
      );
      if (sameWorkspace(dataRef.current) && !input.createMore && window.location.pathname === source) navigateTo(path);
    });
    return issue;
  };
  // "Create issue from selection" (a description, document or comment composer) creates the issue in place, like
  // The reference app: no dialog and no navigation, just the reference app's in-place "Issue created" toast with its actions (the editor
  // swaps the selection for a mention of the issue).
  const createIssueInPlace = useRef<(input: InlineIssueInput) => Promise<Issue>>(undefined);
  createIssueInPlace.current = async (input) => {
    const issue = await createIssue(input);
    setData((current) =>
      current
        ? deriveResourceCounts({
            ...current,
            issues: [issue, ...current.issues],
            activities: { ...current.activities, [issue.id]: [] },
          })
        : current,
    );
    if (data && sameWorkspace(dataRef.current)) toastIssueCreatedInPlace(issue, issuePath(data.workspace.urlKey, issue), data, {
      onUpdate: (change) => updateIssueById(issue, change),
      latestData: () => dataRef.current ?? undefined,
    });
    return issue;
  };
  useEffect(() => {
    const listener = (event: Event) => {
      const detail = (event as CustomEvent<InlineIssueRequest>).detail;
      const create = createIssueInPlace.current;
      if (detail && create) detail.result = create(detail.input);
    };
    window.addEventListener(CREATE_ISSUE_INLINE_EVENT, listener);
    return () => window.removeEventListener(CREATE_ISSUE_INLINE_EVENT, listener);
  }, []);
  const uploadSubIssueFiles = (id: string, files: File[], owner: AbortSignal) =>
    uploadCreatedIssueFiles(files, file => uploadAttachment(id, file, { workspace: loadedWorkspaceKey }), owner, translateTitle);
  const addSubIssue = async (input: {
    title: string;
    description: string;
    stateId: string;
    priority: number;
    assigneeId?: string;
    projectId?: string;
    cycleId?: string;
    dueDate?: string;
    labelIds: string[];
    attachments: File[];
  }) => {
    if (!data || !selectedIssue) return;
    const owner = currentWriteSession();
    const { attachments, ...fields } = input;
    const child = await run(() => createIssue({
      ...fields,
      teamId: selectedIssue.team.id,
      parentId: selectedIssue.id,
    }), "Could not create sub-issue");
    if (owner.aborted) return;
    const uploaded = await uploadSubIssueFiles(child.id, attachments, owner);
    if (owner.aborted) return;
    const complete = { ...child, attachments: [...(child.attachments ?? []), ...uploaded] };
    setData((current) =>
      current
        ? deriveResourceCounts({
            ...current,
            issues: [
              complete,
              ...current.issues.map((i) =>
                i.id === selectedIssue.id
                  ? { ...i, subIssueIds: [...i.subIssueIds, child.id] }
                  : i,
              ),
            ],
            activities: { ...current.activities, [child.id]: [] },
          })
        : current,
    );
    refreshAfterConfirmedWrite(() => refreshActivity(selectedIssue.id));
  };
  const addRelation = async (
    type: IssueRelationType,
    relatedIssueId: string,
  ) => {
    if (!selectedIssue) return;
    await run(
      () => createRelation(selectedIssue.id, type, relatedIssueId),
      "Could not add relation",
    );
    refreshAfterConfirmedWrite(() => refreshActivity(selectedIssue.id, { relatedIssueId }));
  };
  const removeRelation = async (relationId: string) => {
    if (!selectedIssue) return;
    const relatedIssueId = selectedIssue.relations?.find(relation => relation.id === relationId)?.relatedIssueId;
    await run(
      () => deleteRelation(selectedIssue.id, relationId),
      "Could not remove relation",
    );
    refreshAfterConfirmedWrite(() => refreshActivity(selectedIssue.id, { relatedIssueId }));
  };
  const addAttachment = async (file: File, options?: AttachmentUploadOptions) => {
    if (!selectedIssue) return;
    const attachment = await run(
      () => uploadAttachment(selectedIssue.id, file, options),
      "Could not upload attachment",
    );
    updateIssueAttachments(selectedIssue.id, attachments => [...attachments.filter(item => item.id !== attachment.id), attachment]);
    refreshAfterConfirmedWrite(() => refreshActivity(selectedIssue.id));
    return attachment;
  };
  const removeAttachment = async (id: string) => {
    if (!selectedIssue) return;
    await run(
      () => deleteAttachment(selectedIssue.id, id),
      "Could not remove attachment",
    );
    updateIssueAttachments(selectedIssue.id, attachments => attachments.filter(item => item.id !== id));
    refreshAfterConfirmedWrite(() => refreshActivity(selectedIssue.id));
  };
  useLayoutEffect(() => {
    const controller = new AbortController();
    choices.session = controller.signal;
    return () => controller.abort();
  }, [choices]);
  useLayoutEffect(() => choices.restore(visibleEdits), [choices, visibleEdits]);
  const writeChoices = (targets: string[], { sortOrder, ...input }: IssueUpdateInput, finish?: (keep: Set<string>) => void) => watchIssues(async removed => {
    const ids = [...new Set(targets)], session = currentWriteSession(AbortSignal.any([currentReadSession(), choices.session]));
    const active = () => !session.aborted && sameWorkspace(dataRef.current) && sessionViewerRef.current === data?.viewer.id;
    if (!data || !active() || !ids.length) throw new Error("Workspace changed");
    const checks: Promise<void>[] = [];
    const subscriberEdit = Boolean(input.addedSubscriberIds || input.removedSubscriberIds || input.clearSubscribers);
    const errorTitle = subscriberEdit ? "Could not update selected issues" : "Could not update selected issue labels";
    if (ids.length > 1000) {
      toast.error(translateTitle(errorTitle));
      throw new Error("batch updates are limited to 1000 issues");
    }
    const mutationId = ids.length === 1 && localRealtimeScope ? crypto.randomUUID() : undefined;
    const { finish: finishChoice, settle, checking } = choices.begin(ids, input, mutationId);
    const pending = new Set(ids), refresh: string[] = [], verify = new Set<string>();
    const saved = (rows: Issue[]) => {
      rows.forEach(row => { noteIssueReply(row, data, choices.checks); confirmedIssueChoices.add(row); });
      const visible = rows.filter(row => !removed.has(row.id));
      if (active()) visible.forEach(row => choices.confirmed.delete(row.id));
      const check = active() && applyIssueReplies(visible, false, row => {
        // Keep only the chip values for a still-visible row. A detail editor needs a fresh record.
        if (!subscriberEdit && checking.has(row.id)) choices.confirmed.set(row.id, { version: row.version, labels: row.labels });
      });
      const done = rows.map(row => row.id).filter(id => pending.delete(id));
      if (!check) return settle(done);
      const waiting = new Set(check.ids);
      if (waiting.size < done.length) settle(done.filter(id => !waiting.has(id)));
      check.ids.forEach(id => checking.add(id));
      checks.push(check.done.then(() => settle(check.ids)));
    };
    let failure: unknown;
    const failed = (keys: string[], error: unknown) => {
      failure = error;
      const unconfirmed = uncertainIssueWrite(error);
      const timeout = error instanceof DOMException && error.name === "TimeoutError";
      if (unconfirmed || timeout) keys.forEach(id => verify.add(id));
      if (unconfirmed || timeout || (error instanceof ApiError && error.status === 404)) refresh.push(...keys);
      settle(keys.filter(id => pending.delete(id)), true);
    };
    const workspace = data.workspace.urlKey;
    const rows = await sendIssueChoices(ids, input, workspace, localRealtimeScope, session, saved, failed, mutationId)
      .catch(error => { failed([...pending], error); return []; });
    if (checks.length) await Promise.all(checks);
    if (pending.size) failed([...pending], new Error("Could not update issue"));
    const keep = finishChoice(), uncertain = verify.size > 0;
    if (!active()) throw new Error("Workspace changed");
    if (!uncertain) finish?.(keep);
    if (failure) {
      const matched = new Set<string>();
      for (const id of verify) if (!choices.snapshot(id)) choices.readbacks.set(id, verify);
      const conflict = failure instanceof ApiError && failure.status === 409 && failure.code === "VERSION_CONFLICT";
      toast.error(translateTitle(uncertain ? "The server could not confirm this change. It may have been saved."
        : conflict ? "Issue changed in another session" : errorTitle));
      if (refresh.length) refreshAfterConfirmedWrite(async () => {
        try {
          await refreshIssuesById(workspace, refresh.filter(id => !removed.has(id)), session, row => {
            if (!verify.has(row.id) || choices.snapshot(row.id)) return;
            const values = subscriberEdit ? row.subscriberIds : row.labels?.map(label => label.id);
            if (!values) return;
            const add = input.addedSubscriberIds ?? input.addedLabelIds, remove = input.removedSubscriberIds ?? input.removedLabelIds;
            const matches = input.clearLabels || input.clearSubscribers ? !values.length :
              (add ?? []).every(id => values.includes(id)) && !remove?.some(id => values.includes(id));
            if (matches) matched.add(row.id);
          });
        } finally {
          for (const id of verify) if (choices.readbacks.get(id) === verify) {
            choices.readbacks.delete(id);
            if (matched.has(id) && !choices.snapshot(id)) keep.delete(id);
          }
          if (uncertain && active()) finish?.(keep);
        }
      });
      if (!rows.length) throw failure;
    }
    if (sortOrder !== undefined) return [await updateIssueById(rows[0], { sortOrder, expectedVersion: rows[0].version })];
    return rows.filter(row => !removed.has(row.id));
  });
  const updateIssueById = (issue: Issue, input: IssueUpdateInput, waitForAcknowledgment = true): Promise<Issue> => watchIssues(async removed => {
    const applyCurrentIssue = (row: Issue) => { if (!removed.has(row.id)) applyIssueReplies([row], true); };
    if (isIssueChoice(input)) return (await writeChoices([issue.id], input))[0];
    // Edits of one issue are sent one after another (see
    // issue-mutation-queue). While a burst of them is pending, each builds on
    // the optimistic issue of the one before, and only the last answer
    // replaces the issue, so an earlier answer cannot undo a later edit on
    // screen.
    const stillInWorkspace = () => {
      const current = dataRef.current;
      return current?.viewer.id === data?.viewer.id && current?.workspace.id === data?.workspace.id && sessionViewerRef.current === data?.viewer.id;
    };
    const latestIssue = () => stillInWorkspace() ? dataRef.current?.issues.find(item => item.id === issue.id) : undefined;
    const stored = latestIssue() ?? data?.issues.find(item => item.id === issue.id) ?? issue;
    const queued = localRealtimeScope && queueDurableIssueEdit(localRealtimeScope, issue.id, { ...input, expectedVersion: input.expectedVersion ?? stored.version });
    if (queued) {
      const reportFailure = (error: unknown) => {
        if (!stillInWorkspace() || removed.has(issue.id)) return;
        const refusal = error instanceof ApiError && (error.status === 403 || error.status === 404);
        const conflict = error instanceof ApiError && error.status === 409;
        if (refusal) dropInaccessibleIssue(issue.id);
        if (conflict && error.current) applyCurrentIssue(error.current as Issue);
        reportIssueUpdateError(error, translateTitle(conflict ? 'Issue changed in another session' : 'Could not update issue'));
      };
      const durable = await queued.catch(error => { reportFailure(error); throw error });
      if (durable) {
        const apply = (updated: Issue) => {
          const latest = latestIssue();
          if (stillInWorkspace() && updated.version >= (latest?.version ?? 0)) applyCurrentIssue(updated);
        };
        const acknowledged = watchIssues(() => durable.acknowledged.then(confirmation => {
          if ('issue' in confirmation) {
            if (data) noteIssueReply(confirmation.issue, data, choices.checks);
            apply(confirmation.issue);
            return confirmation.issue;
          }
          const latest = latestIssue();
          const base = latest && latest.version >= stored.version ? latest : stored;
          const version = confirmation.rebaseVersion;
          // Only advance the local version if the receipt covers the very next revision.
          const updated = base.version >= (version ?? stored.version + 1) ? base : {
            ...applyOptimisticIssue(base, input, data), pendingEstimate: undefined, version: version === base.version + 1 ? version : base.version,
          };
          apply(updated);
          refreshAfterConfirmedWrite(() => watchIssues(async () => {
            if (!stillInWorkspace() || removed.has(issue.id)) return;
            try {
              apply(await fetchIssueRecord(issue.id, undefined, localRealtimeScope.workspaceKey));
            } catch (error) {
              if (stillInWorkspace() && error instanceof ApiError && (error.status === 403 || error.status === 404)) dropInaccessibleIssue(issue.id);
            }
          }, removed));
          return updated;
        }, error => { reportFailure(error); throw error }), removed);
        if (waitForAcknowledgment) return acknowledged;
        // The editor can flush the next change once this one is durable.
        void acknowledged.catch(() => undefined);
        return applyOptimisticIssue(stored, input, data);
      }
      if (!stillInWorkspace()) throw new ApiError('Sync authorization changed', 403);
    }
    const key = issueQueueKey(data?.workspace.urlKey ?? '', issue.id);
    const pending = issueEditBursts.current.get(key);
    const current =
      pending && (pending.latest.version ?? 0) >= (stored.version ?? 0)
        ? pending.latest
        : stored;
    // A move has to return the new identifier before we replace the issue.
    const optimistic = input.teamId === undefined ? applyOptimisticIssue(current, input, data) : current;
    const burst = pending ?? { pending: 0, latest: optimistic, settled: current };
    if (current.version > burst.settled.version) burst.settled = current;
    burst.pending += 1;
    burst.latest = optimistic;
    issueEditBursts.current.set(key, burst);
    const finish = () => {
      burst.pending -= 1;
      if (burst.pending > 0) return false;
      if (issueEditBursts.current.get(key) === burst)
        issueEditBursts.current.delete(key);
      return true;
    };
    if (optimistic !== current) applyCurrentIssue(optimistic);
    try {
      const clearRecovery = data && input.title !== undefined ? titleRecoveryOnSave(titleRecoveryKey(data.viewer.id, data.workspace.id, issue.id), input.title) : undefined;
      const updated = await updateIssue(issue.id, { ...input, expectedVersion: input.expectedVersion ?? current.version }, data?.workspace.urlKey);
      clearRecovery?.();
      if (data) noteIssueReply(updated, data, choices.checks);
      burst.settled = updated;
      if (finish()) applyCurrentIssue(updated);
      return updated;
    } catch (error) {
      const conflict =
        error instanceof ApiError && error.code === "VERSION_CONFLICT"
          ? (error.current as Issue | undefined)
          : undefined;
      if (conflict) {
        // Another session changed the issue: show its state now; edits queued
        // behind this one share the conflict.
        burst.settled = conflict;
        burst.latest = conflict;
      }
      if (finish() || conflict) {
        const { latest, settled } = burst;
        if (conflict || settled.version > latest.version) applyCurrentIssue(settled);
        else if (!removed.has(issue.id)) setData(data => data && deriveResourceCounts({ ...data, issues: data.issues.map(row => {
          if (row.id !== issue.id || row.version > latest.version) return row;
          const undo = (Object.keys(latest) as (keyof Issue)[]).filter(key => row[key] === latest[key] && latest[key] !== settled[key]);
          return { ...row, ...Object.fromEntries(undo.map(key => [key, settled[key]])) };
        }) }));
      }
      if (!(conflict && input.expectedDocumentVersion !== undefined)) {
        reportIssueUpdateError(error,
          conflict
            ? "Issue changed in another session"
            : "Could not update issue",
          { description: error instanceof Error ? error.message : undefined },
        );
      }
      throw error;
    }
  });
  const addSelectedIssueLink = (input: {
    url: string;
    title?: string;
  }) => watchIssues(async removed => {
    if (!selectedIssue) return;
    const attachment = await run(
      () => createIssueLink(selectedIssue.id, input),
      "Could not add link",
    );
    if (!removed.has(selectedIssue.id)) replaceIssue({
      ...selectedIssue,
      attachments: [...selectedIssue.attachments, attachment],
    });
  });
  const addSelectedCustomerRequest = async (input: {
    customerId?: string;
    customerName?: string;
    body: string;
  }) => {
    if (!selectedIssue) return;
    let customer = data?.customers.find((item) => item.id === input.customerId);
    if (!customer && input.customerName) {
      customer = await run(
        () => createCustomer({ name: input.customerName! }),
        "Could not create customer",
      );
    }
    if (!customer) throw new Error("Select or create a customer");
    const request = await run(
      () =>
        createCustomerRequest({
          customerId: customer.id,
          body: input.body,
          source: "manual",
          issueId: selectedIssue.id,
        }),
      "Could not add customer request",
    );
    setData((current) =>
      current
        ? {
            ...current,
            customers: current.customers.some(
              (item) => item.id === customer!.id,
            )
              ? current.customers
              : [customer!, ...current.customers],
            customerRequests: [request, ...current.customerRequests],
          }
        : current,
    );
  };
  const addSelectedDocument = async () => {
    if (!data || !selectedIssue) return;
    const document = await run(
      () =>
        createDocument({
          title: "",
          teamIds: [selectedIssue.team.id],
          issueId: selectedIssue.id,
        }),
      "Could not create document",
    );
    startTransition(() => {
      setData((current) =>
        current?.workspace.id === data.workspace.id && current.viewer.id === data.viewer.id
          ? withCreatedDocument(current, document)
          : current,
      );
      navigateTo(documentPath(data.workspace.urlKey, document));
    });
  };
  const toggleSelectedRelease = async (releaseId: string) => {
    if (!selectedIssue) return;
    const release = data?.releases.find((item) => item.id === releaseId);
    if (!release) throw new Error("Release not found");
    const issueIds = release.issueIds.includes(selectedIssue.id)
      ? release.issueIds.filter((id) => id !== selectedIssue.id)
      : [...release.issueIds, selectedIssue.id];
    const updated = await run(
      () => updateRelease(release.id, { issueIds }),
      "Could not update release",
    );
    setData((current) =>
      current
        ? {
            ...current,
            releases: current.releases.map((item) =>
              item.id === updated.id ? updated : item,
            ),
          }
        : current,
    );
  };
  const createSelectedRelated = async (
    kind: RelatedIssueCreationKind,
    title: string,
  ) => {
    if (!selectedIssue) return;
    const related = await run(
      () =>
        createIssue({
          title,
          description: kind === "copy" ? selectedIssue.description : "",
          descriptionState: kind === "copy" ? selectedIssue.descriptionState : undefined,
          descriptionData: kind === "copy" ? selectedIssue.documentContent?.contentData : undefined,
          estimate: kind === "copy" ? selectedIssue.estimate : undefined,
          cycleId: kind === "copy" ? selectedIssue.cycleId : undefined,
          dueDate: kind === "copy" ? selectedIssue.dueDate : undefined,
          projectMilestoneId: kind === "copy" ? selectedIssue.projectMilestoneId : undefined,
          teamId: selectedIssue.team.id,
          parentId: kind === "sub-issue" ? selectedIssue.id : undefined,
          stateId: selectedIssue.state.id,
          priority: selectedIssue.priority,
          assigneeId: selectedIssue.assignee?.id,
          projectId: selectedIssue.project?.id,
          labelIds: selectedIssue.labels.map((label) => label.id),
        }),
      "Could not create related issue",
    );
    if (kind === "parent") {
      await updateIssueById(selectedIssue, { parentId: related.id });
    } else if (kind !== "sub-issue" && kind !== "copy") {
      const relationType: IssueRelationType =
        kind === "blocked"
          ? "blocks"
          : kind === "blocking"
            ? "blocked_by"
            : "related";
      await run(
        () => createRelation(selectedIssue.id, relationType, related.id),
        "Could not relate issue",
      );
    }
    setData(current => {
      if (current?.workspace.id !== data?.workspace.id || current?.viewer.id !== data?.viewer.id || !current) return current;
      const issues = current.issueCollectionPaged
        ? mergeIssueRecords(current.issues, [related])
        : current.issues.some(issue => issue.id === related.id) ? current.issues : [related, ...current.issues];
      return deriveResourceCounts({ ...current, issues });
    });
    refreshAfterConfirmedWrite(() => refreshActivity(selectedIssue.id, { relatedIssueId: related.id }));
  };
  const convertIssue = async (issue: Issue, kind: IssueConversionKind) => {
    if (!data) return;
    if (kind === "template") {
      const template = await run(
        () =>
          createWorkspaceIssueTemplate({
            name: issue.title,
            description: `Created from ${issue.identifier}`,
            body: issue.description,
            teamId: issue.team.id,
            stateId: issue.state.id,
            priority: issue.priority,
            assigneeId: issue.assignee?.id,
            projectId: issue.project?.id,
            labelIds: issue.labels.map((label) => label.id),
          }),
        "Could not create issue template",
      );
      setData((current) =>
        current
          ? {
              ...current,
              issueTemplates: [template, ...current.issueTemplates],
            }
          : current,
      );
      return;
    }
    const project = await run(
      () =>
        createProject({
          name: issue.title,
          summary: issue.description,
          description: issue.description,
          priority: issue.priority,
          leadId: issue.assignee?.id,
          teamIds: [issue.team.id],
          labelIds: issue.labels.map((label) => label.id),
        }),
      "Could not convert issue to project",
    );
    await run(
      () => deleteIssue(issue.id, { keepSubIssues: true }),
      "Project was created, but the original issue could not be removed",
    );
    setData((current) =>
      current
        ? {
            ...current,
            projects: [project, ...current.projects],
            issues: current.issues.filter(
              (item) => item.id !== issue.id,
            ),
          }
        : current,
    );
    navigateTo(projectPath(data.workspace.urlKey, project), { replace: true });
  };
  const convertSelectedIssue = async (kind: IssueConversionKind) => {
    if (selectedIssue) await convertIssue(selectedIssue, kind);
  };
  const toggleSelectedFavorite = async () => {
    if (!data || !selectedIssue) return;
    await toggleFavoriteFor(data, "issue", selectedIssue.id);
  };
  const remindSelectedIssue = async (remindAt: string) => {
    if (!selectedIssue) return;
    await run(
      () => createIssueReminder(selectedIssue.id, remindAt),
      "Could not set reminder",
    );
    refreshAfterConfirmedWrite(() => refreshActivity(selectedIssue.id));
  };
  const runSelectedIssueLoop = async (prompt: string) => {
    if (!selectedIssue) return;
    await run(
      () => createIssueLoopRun(selectedIssue.id, prompt),
      "Could not run loop",
    );
    refreshAfterConfirmedWrite(() => refreshActivity(selectedIssue.id));
  };
  const restoreSelectedDescription = async (
    description: string,
    descriptionState?: string,
  ) => {
    if (!selectedIssue) return;
    await updateIssueById(selectedIssue, { description, descriptionState });
    refreshAfterConfirmedWrite(() => refreshActivity(selectedIssue.id, { includeIssue: false }));
  };
  const linkSelectedReview = async (reviewId: string) => {
    if (!selectedIssue) return;
    const review = data?.reviews.find((item) => item.id === reviewId);
    if (!review) throw new Error("Pull request not found");
    const issueIds = [...new Set([...review.issueIds, selectedIssue.id])];
    await updateReview(review.id, { issueIds });
    setData((current) =>
      current
        ? {
            ...current,
            reviews: current.reviews.map((item) =>
              item.id === reviewId ? { ...item, issueIds } : item,
            ),
          }
        : current,
    );
    refreshAfterConfirmedWrite(() => refreshActivity(selectedIssue.id));
  };
  const unlinkSelectedReview = async (reviewId: string) => {
    if (!selectedIssue) return;
    const review = data?.reviews.find((item) => item.id === reviewId);
    if (!review) throw new Error("Pull request not found");
    const issueIds = review.issueIds.filter((id) => id !== selectedIssue.id);
    await updateReview(review.id, { issueIds });
    setData((current) =>
      current
        ? {
            ...current,
            reviews: current.reviews.map((item) =>
              item.id === reviewId ? { ...item, issueIds } : item,
            ),
          }
        : current,
    );
    refreshAfterConfirmedWrite(() => refreshActivity(selectedIssue.id));
  };
  const selectedIssueOptionsActions: IssueOptionsActions | undefined =
    selectedIssue
      ? {
          addLink: addSelectedIssueLink,
          addCustomerRequest: addSelectedCustomerRequest,
          addDocument: addSelectedDocument,
          linkReview: linkSelectedReview,
          unlinkReview: unlinkSelectedReview,
          toggleRelease: toggleSelectedRelease,
          createRelated: createSelectedRelated,
          convert: convertSelectedIssue,
          setRecurring: (recurrence, firstDue) =>
            updateIssueById(selectedIssue, {
              recurrence,
              ...(recurrence && firstDue ? { dueDate: firstDue } : {}),
            }).then(() => undefined),
          toggleFavorite: toggleSelectedFavorite,
          remind: remindSelectedIssue,
          runLoop: runSelectedIssueLoop,
          restoreDescription: restoreSelectedDescription,
        }
      : undefined;
  const updateInboxIssue = async (issue: Issue, input: IssueUpdateInput) => {
    await updateIssueById(issue, input);
    refreshAfterConfirmedWrite(() => refreshActivity(issue.id, { includeIssue: false }));
  };
  const deleteInboxIssue = async (issue: Issue) => {
    await run(() => deleteIssue(issue.id), "Could not delete issue");
    setData((current) =>
      current
        ? {
            ...current,
            issues: current.issues.filter((item) => item.id !== issue.id),
          }
        : current,
    );
  };
  const createInboxSubIssue = async (
    issue: Issue,
    input: {
      title: string;
      description: string;
      stateId: string;
      priority: number;
      assigneeId?: string;
      projectId?: string;
      cycleId?: string;
      dueDate?: string;
      labelIds: string[];
      attachments: File[];
    },
  ) => {
    const owner = currentWriteSession();
    const { attachments, ...fields } = input;
    const child = await run(
      () =>
        createIssue({
          ...fields,
          teamId: issue.team.id,
          parentId: issue.id,
        }),
      "Could not create sub-issue",
    );
    if (owner.aborted) return;
    const uploaded = await uploadSubIssueFiles(child.id, attachments, owner);
    if (owner.aborted) return;
    const complete = { ...child, attachments: [...(child.attachments ?? []), ...uploaded] };
    setData((current) =>
      current
        ? {
            ...current,
            issues: [
              complete,
              ...current.issues.map((item) =>
                item.id === issue.id
                  ? { ...item, subIssueIds: [...item.subIssueIds, child.id] }
                  : item,
              ),
            ],
            activities: { ...current.activities, [child.id]: [] },
          }
        : current,
    );
    refreshAfterConfirmedWrite(() => refreshActivity(issue.id));
  };
  const reactToIssue = (issue: Issue, emoji: string) => watchIssues(async removed => {
    const updated = await run(
      () => toggleIssueReaction(issue.id, emoji),
      "Could not update reaction",
    );
    if (!removed.has(updated.id)) replaceIssue(updated);
  });
  const createInboxComment = async (
    issue: Issue,
    body: string,
    bodyData?: Record<string, unknown>,
    parentId?: string,
    creationKey?: string,
  ) => {
    await createCommentOptimistically(issue, body, bodyData, parentId, creationKey);
  };
  const editInboxComment = async (
    issue: Issue,
    id: string,
    body: string,
    bodyData?: Record<string, unknown>,
  ) => {
    await editCommentOptimistically(issue, id, body, bodyData);
  };
  const deleteInboxComment = async (issue: Issue, id: string) => {
    await deleteCommentOptimistically(issue, id);
  };
  const reactToInboxComment = async (
    issue: Issue,
    id: string,
    emoji: string,
  ) => {
    await reactToCommentOptimistically(issue, id, emoji);
  };
  const createInboxRelation = async (
    issue: Issue,
    type: IssueRelationType,
    relatedIssueId: string,
  ) => {
    await run(
      () => createRelation(issue.id, type, relatedIssueId),
      "Could not add relation",
    );
    refreshAfterConfirmedWrite(() => refreshActivity(issue.id, { relatedIssueId }));
  };
  const deleteInboxRelation = async (issue: Issue, relationId: string) => {
    const relatedIssueId = issue.relations?.find(relation => relation.id === relationId)?.relatedIssueId;
    await run(
      () => deleteRelation(issue.id, relationId),
      "Could not remove relation",
    );
    refreshAfterConfirmedWrite(() => refreshActivity(issue.id, { relatedIssueId }));
  };
  const uploadInboxAttachment = async (issue: Issue, file: File, options?: AttachmentUploadOptions) => {
    const attachment = await run(
      () => uploadAttachment(issue.id, file, options),
      "Could not upload attachment",
    );
    updateIssueAttachments(issue.id, attachments => [...attachments.filter(item => item.id !== attachment.id), attachment]);
    refreshAfterConfirmedWrite(() => refreshActivity(issue.id));
    return attachment;
  };
  const deleteInboxAttachment = async (issue: Issue, id: string) => {
    await run(
      () => deleteAttachment(issue.id, id),
      "Could not remove attachment",
    );
    updateIssueAttachments(issue.id, attachments => attachments.filter(item => item.id !== id));
    refreshAfterConfirmedWrite(() => refreshActivity(issue.id));
  };
  const refreshProjectRelations = (id: string) => refreshAfterConfirmedWrite(async () => {
    if (!data || sessionViewerRef.current !== data.viewer.id || dataRef.current?.workspace.id !== data.workspace.id) return;
    const { nodes } = await listProjectRelations(id);
    setData(current => current && current.workspace.id === data?.workspace.id && current.viewer.id === data?.viewer.id
      ? { ...current, projectRelations: mergeProjectRelations(current, id, nodes) }
      : current);
  });
  const addProject = async (input: ProjectCreateInput) => {
    const project = await run(
      () => createProject(input),
      "Could not create project",
    );
    if (data) toastProjectCreated(project, projectPath(data.workspace.urlKey, project), translateTitle);
    startTransition(() => setData((current) => {
      if (!current || current.workspace.id !== data?.workspace.id || current.viewer.id !== data?.viewer.id) return current;
      return withCreatedProject(current, project);
    }));
    if (input.templateId || input.dependencyIds?.length || input.dependencyRelations?.length) {
      refreshProjectRelations(project.id);
    }
    return project;
  };
  const changeProject = async (id: string, input: ProjectMutationInput) => {
    if (!data || sessionViewerRef.current !== data.viewer.id || dataRef.current?.workspace.id !== data.workspace.id ||
        dataRef.current.viewer.id !== data.viewer.id || dataRef.current.workspace.urlKey !== data.workspace.urlKey) {
      throw new DOMException("Project scope changed", "AbortError");
    }
    const edit = beginProjectEdit(data, id, input);
    const project = await run(
      () => updateProject(id, input, edit),
      "Could not update project",
    );
    if (!edit.active(dataRef.current) || sessionViewerRef.current !== data.viewer.id) return project;
    edit.complete(project);
    if (!edit.current(dataRef.current)) return project;
    setData((current) => {
      if (!current || sessionViewerRef.current !== current.viewer.id || !edit.current(current)) return current;
      const previous = current.projects.find(item => item.id === id);
      const next = previous ? edit.merge(previous, updatedProject(previous, project, input)) : project;
      return {
        ...current,
        projects: current.projects.map(item => item.id === id ? next : item),
        issues: syncIssueProjectSummaries(current.issues, next),
      };
    });
    if (input.dependencyIds !== undefined || input.dependencyRelations !== undefined) refreshProjectRelations(id);
    return project;
  };
  const removeProject = async (id: string) => {
    await run(() => deleteProject(id), "Could not delete project");
    setData((snapshot) => {
      const current = snapshot && removeCachedProject(snapshot, id);
      return current
        ? {
            ...current,
            projectUpdates: Object.fromEntries(
              Object.entries(current.projectUpdates ?? {}).filter(
                ([projectId]) => projectId !== id,
              ),
            ),
            issues: current.issues.map((issue) =>
              issue.project?.id === id
                ? { ...issue, project: undefined }
                : issue,
            ),
          }
        : current;
    });
    if (data && selectedProject?.id === id)
      navigateTo(navigationReturnPath(location.state, data.workspace.urlKey, projectsPath(data.workspace.urlKey)), { replace: true });
  };
  const toggleProjectFavorite = async (
    projectId: string,
    favorite: boolean,
  ) => {
    if (!data) return;
    await toggleFavoriteFor(data, "project", projectId, favorite);
  };
  const toggleTeamFavorite = async (teamId: string, favorite: boolean) => {
    if (!data) return;
    await toggleFavoriteFor(data, "team", teamId, favorite);
  };
  const setProjectSubscriptionEvents = async (
    projectId: string,
    events: string[],
  ) => {
    if (!events.length) {
      const response = await run(
        () => removeSubscription("project", projectId),
        "Could not update project notifications",
      );
      setData((state) => state ? withGenericSubscriptionRemoved(state, "project", projectId, response) : state);
      return;
    }
    const updated = await run(
      () => addSubscription("project", projectId, events),
      "Could not update project notifications",
    );
    setData((state) =>
      state
        ? {
            ...state,
            subscriptions: [
              updated,
              ...state.subscriptions.filter((item) => item.id !== updated.id),
            ],
          }
        : state,
    );
  };
  const addProjectReminder = async (projectId: string, remindAt: string) => {
    const notification = await run(
      () => createProjectReminder(projectId, remindAt),
      "Could not create project reminder",
    );
    setData((state) =>
      state
        ? {
            ...state,
            notifications: [
              notification,
              ...state.notifications.filter(
                (item) => item.id !== notification.id,
              ),
            ],
          }
        : state,
    );
    return notification;
  };
  const addInitiative = async (
    input: InitiativeMutationInput & { name: string },
  ) => {
    const initiative = await run(
      () => createInitiative(input),
      "Could not create initiative",
    );
    if (data) toastInitiativeCreated(initiative, initiativePath(data.workspace.urlKey, initiative), translateTitle);
    setData((current) =>
      current
        ? {
            ...current,
            initiatives: [initiative, ...current.initiatives],
            initiativeUpdates: {
              ...current.initiativeUpdates,
              [initiative.id]: [],
            },
            projects: current.projects.map((project) =>
              initiative.projectIds.includes(project.id)
                ? {
                    ...project,
                    initiatives: [
                      ...new Set([
                        ...(project.initiatives ?? []),
                        initiative.id,
                      ]),
                    ],
                  }
                : project,
            ),
          }
        : current,
    );
    return initiative;
  };
  const addInitiativeLabel = async (name: string, groupId?: string): Promise<IssueLabel> => {
    const label = await run(
      () => createWorkspaceLabel({ name, resourceType: "initiative", groupId }),
      "Could not create initiative label",
    );
    setData((current) =>
      current ? { ...current, labels: [...current.labels, label] } : current,
    );
    return label;
  };
  const addProjectLabel = async (name: string, groupId?: string): Promise<IssueLabel> => {
    const label = await run(
      () => createWorkspaceLabel({ name, resourceType: "project", groupId }),
      "Could not create project label",
    );
    setData(current => current ? { ...current, labels: [...current.labels, label] } : current);
    return label;
  };
  const addIssueLabel = async (name: string, groupId?: string): Promise<IssueLabel> => {
    const label = await run(
      () => createWorkspaceLabel({ name, resourceType: "issue", groupId }),
      "Could not create issue label",
    );
    setData(current => current ? { ...current, labels: [...current.labels, label] } : current);
    return label;
  };
  const addInitiativeReminder = async (
    initiativeId: string,
    remindAt: string,
  ) => {
    const notification = await run(
      () => createInitiativeReminder(initiativeId, remindAt),
      "Could not create initiative reminder",
    );
    setData((current) =>
      current
        ? {
            ...current,
            notifications: [
              notification,
              ...current.notifications.filter(
                (item) => item.id !== notification.id,
              ),
            ],
          }
        : current,
    );
    return notification;
  };
  const changeInitiative = async (
    id: string,
    input: InitiativeMutationInput,
  ) => {
    if (data && typeof input.favorite === "boolean") {
      const pending = Object.entries(input).filter(([, value]) => value !== undefined);
      const current = pending.length === 1 ? data.initiatives.find((item) => item.id === id) : undefined;
      if (current) {
        void toggleFavoriteFor(data, "initiative", id, input.favorite);
        return { ...current, favorite: input.favorite };
      }
    }
    const initiative = await run(
      () => updateInitiative(id, input),
      "Could not update initiative",
    );
    setData((current) =>
      current ? withUpdatedInitiative(current, initiative, input) : current,
    );
    return initiative;
  };
  const removeInitiative = async (id: string) => {
    await run(() => deleteInitiative(id), "Could not delete initiative");
    setData((current) =>
      current
        ? {
            ...current,
            initiatives: current.initiatives.filter((item) => item.id !== id).map(item => ({ ...item, parentInitiativeIds: (item.parentInitiativeIds ?? []).filter(parent => parent !== id) })),
            initiativeUpdates: Object.fromEntries(
              Object.entries(current.initiativeUpdates ?? {}).filter(
                ([initiativeId]) => initiativeId !== id,
              ),
            ),
            projects: current.projects.map((project) => ({
              ...project,
              initiatives: (project.initiatives ?? []).filter(
                (item) => item !== id,
              ),
            })),
          }
        : current,
    );
  };
  const addInitiativeUpdate = async (
    id: string,
    input: {
      body: string;
      bodyData?: Record<string, unknown>;
      health?: Project["health"];
    },
  ) => {
    const owner = currentWriteSession();
    const update = await run(
      () => createInitiativeUpdate(id, input),
      "Could not post initiative update",
    );
    if (owner.aborted) return update;
    if (page === "inbox" && dataRef.current?.issueCollectionPaged && !dataRef.current.initiativeUpdates[id]) requestEntityUpdates("initiative", [id], "refresh");
    setData((current) =>
      current
        ? {
            ...current,
            initiativeUpdates: page === "inbox" && current.issueCollectionPaged && !current.initiativeUpdates[id] ? current.initiativeUpdates : {
              ...current.initiativeUpdates,
              [id]: [update, ...(current.initiativeUpdates[id] ?? []).filter(item => item.id !== update.id)],
            },
            initiatives: current.initiatives.map((item) =>
              item.id === id
                ? {
                    ...item,
                    health: update.health,
                    updatedAt: update.createdAt,
                  }
                : item,
            ),
          }
        : current,
    );
    return update;
  };
  const removeInitiativeUpdate = async (id: string, updateId: string) => {
    await run(
      () => deleteInitiativeUpdate(id, updateId),
      "Could not delete initiative update",
    );
    setData((current) => {
      if (!current) return current;
      const remaining = (current.initiativeUpdates[id] ?? []).filter(
        (item) => item.id !== updateId,
      );
      return {
        ...current,
        initiativeUpdates: { ...current.initiativeUpdates, [id]: remaining },
        initiatives: current.initiatives.map((item) =>
          item.id === id
            ? { ...item, health: remaining[0]?.health ?? "noUpdate" }
            : item,
        ),
      };
    });
  };
  const commentOnInitiative = async (id: string, body: string) => {
    const comment = await run(
      () => createInitiativeComment(id, body),
      "Could not post initiative comment",
    );
    setData((current) =>
      current
        ? {
            ...current,
            initiatives: current.initiatives.map((item) =>
              item.id === id
                ? { ...item, comments: [...(item.comments ?? []), comment] }
                : item,
            ),
          }
        : current,
    );
  };
  const editInitiativeComment = async (
    id: string,
    commentId: string,
    body: string,
  ) => {
    const comment = await run(
      () => updateInitiativeComment(id, commentId, body),
      "Could not edit initiative comment",
    );
    setData((current) =>
      current
        ? {
            ...current,
            initiatives: current.initiatives.map((item) =>
              item.id === id
                ? {
                    ...item,
                    comments: (item.comments ?? []).map((existing) =>
                      existing.id === commentId ? comment : existing,
                    ),
                  }
                : item,
            ),
          }
        : current,
    );
    return comment;
  };
  const removeInitiativeComment = async (id: string, commentId: string) => {
    await run(
      () => deleteInitiativeComment(id, commentId),
      "Could not delete initiative comment",
    );
    setData((current) =>
      current
        ? {
            ...current,
            initiatives: current.initiatives.map((item) =>
              item.id === id
                ? {
                    ...item,
                    comments: (item.comments ?? []).filter(
                      (comment) => comment.id !== commentId,
                    ),
                  }
                : item,
            ),
          }
        : current,
    );
  };
  const reactToInitiativeComment = async (
    id: string,
    commentId: string,
    emoji: string,
  ) => {
    const comment = await run(
      () => toggleInitiativeCommentReaction(id, commentId, emoji),
      "Could not update initiative reaction",
    );
    setData((current) =>
      current
        ? {
            ...current,
            initiatives: current.initiatives.map((item) =>
              item.id === id
                ? {
                    ...item,
                    comments: (item.comments ?? []).map((existing) =>
                      existing.id === commentId ? comment : existing,
                    ),
                  }
                : item,
            ),
          }
        : current,
    );
    return comment;
  };
  const addInitiativeResource = async (
    id: string,
    input: {
      type?: "link" | "document";
      title?: string;
      url?: string;
      documentId?: string;
    },
  ) => {
    const resource = await run(
      () => createInitiativeResource(id, input),
      "Could not add initiative resource",
    );
    setData((current) =>
      current
        ? {
            ...current,
            initiatives: current.initiatives.map((item) =>
              item.id === id
                ? { ...item, resources: [...(item.resources ?? []), resource] }
                : item,
            ),
          }
        : current,
    );
    return resource;
  };
  const changeInitiativeResource = async (
    id: string,
    resourceId: string,
    input: { type?: "link" | "document"; title?: string; url?: string },
  ) => {
    const resource = await run(
      () => updateInitiativeResource(id, resourceId, input),
      "Could not update initiative resource",
    );
    setData((current) =>
      current
        ? {
            ...current,
            initiatives: current.initiatives.map((item) =>
              item.id === id
                ? {
                    ...item,
                    resources: (item.resources ?? []).map((existing) =>
                      existing.id === resourceId ? resource : existing,
                    ),
                  }
                : item,
            ),
          }
        : current,
    );
    return resource;
  };
  const removeInitiativeResource = async (id: string, resourceId: string) => {
    await run(
      () => deleteInitiativeResource(id, resourceId),
      "Could not delete initiative resource",
    );
    setData((current) =>
      current
        ? {
            ...current,
            initiatives: current.initiatives.map((item) =>
              item.id === id
                ? {
                    ...item,
                    resources: (item.resources ?? []).filter(
                      (resource) => resource.id !== resourceId,
                    ),
                  }
                : item,
            ),
          }
        : current,
    );
  };
  const changeInitiativeUpdate = async (
    id: string,
    updateId: string,
    input: {
      body?: string;
      bodyData?: Record<string, unknown>;
      health?: Project["health"];
    },
  ) => {
    const update = await run(
      () => updateInitiativeUpdate(id, updateId, input),
      "Could not edit initiative update",
    );
    setData((current) =>
      current
        ? {
            ...current,
            initiativeUpdates: {
              ...current.initiativeUpdates,
              [id]: (current.initiativeUpdates[id] ?? []).map((item) =>
                item.id === updateId ? update : item,
              ),
            },
            initiatives: current.initiatives.map((item) =>
              item.id === id &&
              (current.initiativeUpdates[id] ?? [])[0]?.id === updateId
                ? { ...item, health: update.health }
                : item,
            ),
          }
        : current,
    );
    return update;
  };
  const replaceInitiativeUpdate = (
    initiativeId: string,
    update: InitiativeUpdate,
  ) =>
    setData((current) =>
      current
        ? {
            ...current,
            initiativeUpdates: {
              ...current.initiativeUpdates,
              [initiativeId]: (
                current.initiativeUpdates[initiativeId] ?? []
              ).map((item) => (item.id === update.id ? update : item)),
            },
          }
        : current,
    );
  const commentOnInitiativeUpdate = async (
    initiativeId: string,
    updateId: string,
    body: string,
    bodyData?: Record<string, unknown>,
  ) => {
    const update = await run(
      () => createInitiativeUpdateComment(initiativeId, updateId, body, bodyData),
      "Could not post comment",
    );
    replaceInitiativeUpdate(initiativeId, update);
    return update;
  };
  const reactToInitiativeUpdate = async (
    initiativeId: string,
    updateId: string,
    emoji: string,
  ) => {
    const update = await run(
      () => toggleInitiativeUpdateReaction(initiativeId, updateId, emoji),
      "Could not update reaction",
    );
    replaceInitiativeUpdate(initiativeId, update);
    return update;
  };
  const addInitiativeUpdateAttachment = async (
    initiativeId: string,
    updateId: string,
    file: File,
  ) => {
    const owner = currentWriteSession();
    const update = await run(
      () => uploadInitiativeUpdateAttachment(initiativeId, updateId, file, loadedWorkspaceKey),
      "Could not upload update attachment",
    );
    if (!owner.aborted) replaceInitiativeUpdate(initiativeId, update);
    return update;
  };
  const refreshMissingHistory = (id: string) => {
    const current = dataRef.current;
    if (sameWorkspace(current) && current.issueCollectionPaged && !current.projectUpdates?.[id]) requestEntityUpdates("project", [id], "refresh");
  };
  const addProjectUpdate = async (
    id: string,
    input: {
      body: string;
      bodyData?: Record<string, unknown>;
      health?: Project["health"];
    },
  ) => {
    const owner = currentWriteSession();
    const update = await run(
      () => createProjectUpdate(id, input),
      "Could not post project update",
    );
    if (owner.aborted) return update;
    refreshMissingHistory(id);
    setData((current) =>
      current
        ? {
            ...current,
            projectUpdates: current.issueCollectionPaged && !current.projectUpdates?.[id] ? current.projectUpdates : {
              ...(current.projectUpdates ?? {}),
              [id]: [update, ...(current.projectUpdates?.[id] ?? []).filter(item => item.id !== update.id)],
            },
            projects: current.projects.map((project) =>
              project.id === id
                ? {
                    ...project,
                    health: update.health,
                    updatedAt: update.createdAt,
                  }
                : project,
            ),
          }
        : current,
    );
    return update;
  };
  const changeProjectUpdate = async (
    projectId: string,
    updateId: string,
    input: {
      body?: string;
      bodyData?: Record<string, unknown>;
      health?: Project["health"];
    },
  ) => {
    const update = await run(
      () => updateProjectUpdate(projectId, updateId, input),
      "Could not edit project update",
    );
    refreshMissingHistory(projectId);
    setData((current) =>
      current?.projectUpdates?.[projectId]
        ? {
            ...current,
            projectUpdates: {
              ...(current.projectUpdates ?? {}),
              [projectId]: current.projectUpdates[projectId].map(
                (item) => (item.id === updateId ? update : item),
              ),
            },
            projects: current.projects.map((project) =>
              project.id === projectId &&
              current.projectUpdates?.[projectId]?.[0]?.id === updateId
                ? {
                    ...project,
                    health: update.health,
                    updatedAt: update.editedAt ?? project.updatedAt,
                  }
                : project,
            ),
          }
        : current,
    );
    return update;
  };
  const removeProjectUpdate = async (projectId: string, updateId: string) => {
    await run(
      () => deleteProjectUpdate(projectId, updateId),
      "Could not delete project update",
    );
    refreshMissingHistory(projectId);
    setData((current) => {
      if (!current?.projectUpdates?.[projectId]) return current;
      const remaining = current.projectUpdates[projectId].filter(
        (update) => update.id !== updateId,
      );
      return {
        ...current,
        projectUpdates: {
          ...(current.projectUpdates ?? {}),
          [projectId]: remaining,
        },
        projects: current.projects.map((project) =>
          project.id === projectId
            ? {
                ...project,
                health: remaining[0]?.health ?? "noUpdate",
                updatedAt: remaining[0]?.createdAt ?? project.updatedAt,
              }
            : project,
        ),
      };
    });
  };
  const replaceProjectUpdate = (projectId: string, update: ProjectUpdate) =>
    setData((current) =>
      current?.projectUpdates?.[projectId]
        ? {
            ...current,
            projectUpdates: {
              ...(current.projectUpdates ?? {}),
              [projectId]: current.projectUpdates[projectId].map(
                (item) => (item.id === update.id ? update : item),
              ),
            },
          }
        : current,
    );
  const commentOnProjectUpdate = async (
    projectId: string,
    updateId: string,
    body: string,
    bodyData?: Record<string, unknown>,
  ) => {
    const update = await run(
      () => createProjectUpdateComment(projectId, updateId, body, bodyData),
      "Could not post comment",
    );
    replaceProjectUpdate(projectId, update);
    return update;
  };
  const reactToProjectUpdate = async (
    projectId: string,
    updateId: string,
    emoji: string,
  ) => {
    const update = await run(
      () => toggleProjectUpdateReaction(projectId, updateId, emoji),
      "Could not update reaction",
    );
    replaceProjectUpdate(projectId, update);
    return update;
  };
  const addProjectUpdateAttachment = async (
    projectId: string,
    updateId: string,
    file: File,
  ) => {
    const owner = currentWriteSession();
    const update = await run(
      () => uploadProjectUpdateAttachment(projectId, updateId, file, loadedWorkspaceKey),
      "Could not upload update attachment",
    );
    if (!owner.aborted) replaceProjectUpdate(projectId, update);
    return update;
  };
  const removeProjectUpdateAttachment = async (
    projectId: string,
    updateId: string,
    attachmentId: string,
  ) => {
    const update = await run(
      () => deleteProjectUpdateAttachment(projectId, updateId, attachmentId),
      "Could not delete update attachment",
    );
    replaceProjectUpdate(projectId, update);
    return update;
  };
  const addProjectResource = async (
    projectId: string,
    input: { type?: "link" | "document"; title?: string; url?: string },
  ) => {
    if (input.type === "document" && data) {
      const { workspace, viewer } = data;
      const sourceKey = location.key;
      let dismissed = false;
      const clearDraft = () => setProjectDocumentDraft(current => current === draft ? undefined : current);
      const draft = {
        locationKey: sourceKey, workspaceId: workspace.id, viewerId: viewer.id,
        document: { title: input.title ?? '', teamIds: [], projectIds: [projectId] },
        dismiss: () => { dismissed = true; clearDraft(); },
      };
      setProjectDocumentDraft(draft);
      void DocumentPage.preload().catch(() => undefined);
      try {
        return await createProjectDocument({
          projectId,
          title: input.title,
          workspaceKey: workspace.urlKey,
          untitled: translateTitle("Untitled"),
          create: (document) => run(() => createDocument(document), "Could not create document"),
          commit: (document, path) => startTransition(() => {
            setData(current => current?.workspace.id === workspace.id && current.viewer.id === viewer.id
              ? withCreatedDocument(current, document) : current);
            if (!dismissed && locationKey.current === sourceKey && window.location.pathname === location.pathname && sessionViewerRef.current === viewer.id) navigateTo(path);
            clearDraft();
          }),
        });
      } catch (error) {
        startTransition(clearDraft);
        throw error;
      }
    }
    if (!input.url) throw new Error("A link URL is required");
    const resource = await run(
      () => createProjectResource(projectId, { ...input, url: input.url! }),
      "Could not add project resource",
    );
    setData(current => current ? withCreatedProjectResource(current, resource) : current);
    return resource;
  };
  const changeProjectResource = async (
    projectId: string,
    resourceId: string,
    input: { type?: "link" | "document"; title?: string; url?: string; pinnedTeamIds?: string[] },
  ) => {
    const resource = await run(
      () => updateProjectResource(projectId, resourceId, input),
      "Could not update project resource",
    );
    setData((current) =>
      current
        ? {
            ...current,
            projects: current.projects.map((project) =>
              project.id === projectId
                ? {
                    ...project,
                    resources: (project.resources ?? []).map((item) =>
                      item.id === resourceId ? resource : item,
                    ),
                  }
                : project,
            ),
          }
        : current,
    );
    return resource;
  };
  const removeProjectResource = async (
    projectId: string,
    resourceId: string,
  ) => {
    await run(
      () => deleteProjectResource(projectId, resourceId),
      "Could not delete project resource",
    );
    setData((current) =>
      current
        ? {
            ...current,
            projects: current.projects.map((project) =>
              project.id === projectId
                ? {
                    ...project,
                    resources: (project.resources ?? []).filter(
                      (item) => item.id !== resourceId,
                    ),
                  }
                : project,
            ),
          }
        : current,
    );
  };
  const addProjectMilestone = async (
    projectId: string,
    input: { name: string; description?: string; targetDate?: string },
  ) => {
    const milestone = await run(
      () => createProjectMilestone(projectId, input),
      "Could not add project milestone",
    );
    setData((current) =>
      current
        ? {
            ...current,
            projects: current.projects.map((project) =>
              project.id === projectId
                ? {
                    ...project,
                    milestones: [...(project.milestones ?? []), milestone],
                  }
                : project,
            ),
          }
        : current,
    );
    return milestone;
  };
  const addIssueProject = async (draft: NewProjectDraft) => {
    if (!data) throw new Error("Workspace is not loaded");
    const project = await addProject({
      templateId: draft.templateId,
      color: draft.color,
      description: draft.description,
      icon: draft.icon,
      leadId: draft.leadId,
      memberIds: draft.memberIds,
      labelIds: draft.labelIds,
      dependencyIds: draft.dependencyIds,
      dependencyRelations: draft.dependencyRelations,
      milestones: draft.milestones,
      milestoneDetails: draft.milestoneDetails,
      initiatives: draft.initiativeIds,
      name: draft.name,
      priority: Math.max(
        0,
        ["No priority", "Urgent", "High", "Medium", "Low"].indexOf(
          draft.priority,
        ),
      ),
      startDate: draft.startDate,
      startDateResolution: draft.startDateResolution,
      statusId:
        data.projectStatuses.find((status) => status.name === draft.status)
          ?.id ??
        data.projects.find((project) => project.status.name === draft.status)
          ?.status.id,
      summary: draft.summary,
      targetDate: draft.targetDate,
      targetDateResolution: draft.targetDateResolution,
      teamIds: draft.teamIds,
    });
    return project;
  };
  const changeProjectMilestone = async (
    projectId: string,
    milestoneId: string,
    input: { name?: string; description?: string; targetDate?: string },
  ) => {
    const milestone = await run(
      () => updateProjectMilestone(projectId, milestoneId, input),
      "Could not update project milestone",
    );
    setData((current) =>
      current
        ? {
            ...current,
            projects: current.projects.map((project) =>
              project.id === projectId
                ? {
                    ...project,
                    milestones: (project.milestones ?? []).map((item) =>
                      item.id === milestoneId ? updatedMilestone(item, milestone) : item,
                    ),
                  }
                : project,
            ),
          }
        : current,
    );
    return milestone;
  };
  const removeProjectMilestone = async (
    projectId: string,
    milestoneId: string,
  ) => {
    await run(
      () => deleteProjectMilestone(projectId, milestoneId),
      "Could not delete project milestone",
    );
    setData((current) =>
      current
        ? {
            ...current,
            projects: current.projects.map((project) =>
              project.id === projectId
                ? {
                    ...project,
                    milestones: (project.milestones ?? []).filter(
                      (item) => item.id !== milestoneId,
                    ),
                  }
                : project,
            ),
          }
        : current,
    );
  };
  const reorderMilestones = async (projectId: string, ids: string[]) => {
    const original =
      data?.projects.find((project) => project.id === projectId)?.milestones ??
      [];
    const setOrder = (order: string[]) => {
      const rank = new Map(order.map((id, index) => [id, index]));
      setData((current) =>
        current
          ? {
              ...current,
              projects: current.projects.map((project) => {
                if (project.id !== projectId) return project;
                const milestones = [...(project.milestones ?? [])].sort(
                  (a, b) => (rank.get(a.id) ?? order.length) - (rank.get(b.id) ?? order.length),
                );
                return { ...project, milestones };
              }),
            }
          : current,
      );
    };
    const key = JSON.stringify([data?.viewer.id, data?.workspace.id, projectId]);
    const moves = milestoneMoves.current.get(key) ?? { pending: 0, confirmed: original.map(item => item.id) };
    moves.pending++;
    milestoneMoves.current.set(key, moves);
    setOrder(ids);
    try {
      const milestones = await reorderProjectMilestones(projectId, ids);
      moves.confirmed = milestones.map(item => item.id);
      return milestones;
    } catch (error) {
      toast.error("Could not reorder project milestones", {
        description: error instanceof Error ? error.message : undefined,
      });
      throw error;
    } finally {
      if (--moves.pending === 0) {
        milestoneMoves.current.delete(key);
        setOrder(moves.confirmed);
      }
    }
  };
  const moveProjectMilestone = async (
    projectId: string,
    milestoneId: string,
    targetProjectId: string,
  ) => {
    const source = data?.projects.find((project) => project.id === projectId);
    const milestone = source?.milestones?.find(
      (item) => item.id === milestoneId,
    );
    if (!milestone) throw new Error("Milestone not found");
    await addProjectMilestone(targetProjectId, {
      name: milestone.name,
      description: milestone.description,
      targetDate: milestone.targetDate,
    });
    await removeProjectMilestone(projectId, milestoneId);
  };
  const convertProjectMilestone = async (
    projectId: string,
    milestoneId: string,
  ) => {
    const source = data?.projects.find((project) => project.id === projectId);
    const milestone = source?.milestones?.find(
      (item) => item.id === milestoneId,
    );
    if (!source || !milestone) throw new Error("Milestone not found");
    const created = await addProject({
      name: milestone.name,
      summary: `Converted from milestone in ${source.name}`,
      teamIds: source.teamIds,
      targetDate: milestone.targetDate,
    });
    await removeProjectMilestone(projectId, milestoneId);
    return created;
  };
  const commentOnProject = async (projectId: string, body: string, bodyData?:Record<string,unknown>, parentId?: string) => {
    const comment = await run(
      () => createProjectComment(projectId, body, bodyData, parentId),
      "Could not post project comment",
    );
    setData((current) =>
      current
        ? {
            ...current,
            projects: current.projects.map((project) =>
              project.id === projectId
                ? {
                    ...project,
                    comments: [...(project.comments ?? []), comment],
                  }
                : project,
            ),
          }
        : current,
    );
    return comment;
  };
  const replaceProjectComment = (projectId: string, comment: Comment) =>
    setData((current) =>
      current
        ? {
            ...current,
            projects: current.projects.map((project) =>
              project.id === projectId
                ? {
                    ...project,
                    comments: (project.comments ?? []).map((existing) =>
                      existing.id === comment.id ? comment : existing,
                    ),
                  }
                : project,
            ),
          }
        : current,
    );
  const editProjectComment = async (
    projectId: string,
    commentId: string,
    body: string,
    bodyData?: Record<string, unknown>,
  ) => {
    const comment = await run(
      () => updateProjectComment(projectId, commentId, body, bodyData),
      "Could not edit project comment",
    );
    replaceProjectComment(projectId, comment);
    return comment;
  };
  const removeProjectComment = async (projectId: string, commentId: string) => {
    await run(
      () => deleteProjectComment(projectId, commentId),
      "Could not delete project comment",
    );
    setData((current) =>
      current
        ? {
            ...current,
            projects: current.projects.map((project) =>
              project.id === projectId
                ? {
                    ...project,
                    comments: (project.comments ?? []).filter(
                      (comment) =>
                        comment.id !== commentId &&
                        comment.parentId !== commentId,
                    ),
                  }
                : project,
            ),
          }
        : current,
    );
  };
  const reactToProjectComment = async (
    projectId: string,
    commentId: string,
    emoji: string,
  ) => {
    const comment = await run(
      () => toggleProjectCommentReaction(projectId, commentId, emoji),
      "Could not update project comment reaction",
    );
    replaceProjectComment(projectId, comment);
    return comment;
  };
  const resolveProjectCommentThread = async (
    projectId: string,
    commentId: string,
    resolved: boolean,
  ) => {
    const comment = await run(
      () => resolveProjectComment(projectId, commentId, resolved),
      resolved ? "Could not resolve thread" : "Could not re-open thread",
    );
    replaceProjectComment(projectId, comment);
    return comment;
  };
  const changeProjectCommentThreadSubscription = async (
    projectId: string,
    commentId: string,
    state: ThreadSubscriptionState | null,
  ) => {
    const saved = await run(
      () => setProjectThreadSubscription(projectId, commentId, state),
      "Could not update thread subscription",
    );
    // The server keys records by thread root; replies never carry the menu.
    setData((current) => {
      if (!current) return current;
      const others = (current.threadSubscriptions ?? []).filter(
        (item) =>
          !(
            item.projectId === projectId &&
            item.commentId === commentId &&
            item.userId === current.viewer.id
          ),
      );
      return {
        ...current,
        threadSubscriptions: saved ? [...others, saved] : others,
      };
    });
  };
  const changeProjectDisplayDefault = async (
    display: Record<string, unknown>,
  ) => {
    const saved = await run(
      () => setProjectDisplayDefault(display),
      "Could not save project view default",
    );
    setData((current) =>
      current ? { ...current, projectDisplayDefault: saved } : current,
    );
  };
  const batchUpdate = async (input: IssueUpdateInput) => {
    await updateIssuesFromPage([...selected], input, data?.issues, "Could not update selected issues")
      .then(() => { if (sameWorkspace(dataRef.current)) setSelected(new Set()); }, () => {});
  };
  const batchToggleLabel = (labelId: string) => {
    if (!data) return;
    const rows = data.issues.filter(row => selected.has(row.id));
    const add = rows.length !== selected.size || !rows.every(row => choices.preview(row, data).some(item => item.id === labelId));
    void writeChoices([...selected], labelChoice(labelId, add), keep => setSelected(current => current === selected ? keep : current)).catch(() => {});
  };
  const batchDelete = async () => {
    const { title, description } = issueDeleteConfirmation({ title: `Delete ${selected.size} selected issues?`, issues: data?.issues.filter(issue => selected.has(issue.id)) ?? [], description: issueDeleteDescription() }, translateTitle, data);
    const rows = new Map(data?.issues.map(issue => [issue.id, issue.version]));
    await deleteIssueSelection([...selected].map(id => ({ id, version: rows.get(id) })), (ids, versions) => deleteIssuesFromPage(ids, versions, "Could not delete selected issues"),
      () => confirmAction(title, { description, confirmLabel: "Delete" })).then(result => { if (result !== null && sameWorkspace(dataRef.current)) setSelected(new Set()); }, () => {});
  };
  const updateIssueFromPage = async (id: string, input: IssueUpdateInput, record?: Issue) => {
    if (isIssueChoice(input)) return (await writeChoices([id], input))[0];
    const session = currentWriteSession();
    const issue = record ?? data?.issues.find((item) => item.id === id) ?? (data?.issueCollectionPaged ? await fetchIssueRecord(id, session, data.workspace.urlKey) : undefined);
    session.throwIfAborted();
    if (!issue) throw new Error("Issue not found");
    return updateIssueById(issue, input);
  };
  const changeCycle = async (id: string, input: CycleMutationInput) => {
    if (data && typeof input.favorite === "boolean") {
      const pending = Object.entries(input).filter(([, value]) => value !== undefined);
      const current = pending.length === 1 ? data.cycles.find((item) => item.id === id) : undefined;
      if (current) {
        void toggleFavoriteFor(data, "cycle", id, input.favorite);
        return { ...current, favorite: input.favorite };
      }
    }
    const cycle = await run(
      () => updateCycleRequest(id, input),
      "Could not update cycle",
    );
    setData((current) =>
      current
        ? {
            ...current,
            cycles: current.cycles.map((item) =>
              item.id === id ? cycle : item,
            ),
          }
        : current,
    );
    return cycle;
  };
  // Starting a cycle changes the team's cycles (and the server can roll
  // unfinished issues forward): refresh the metadata, then refetch only the
  // issues of the cycles whose status changed.
  const refreshCycleTransition = async (teamId: string) => {
    if (!data) return;
    const workspaceKey = data.workspace.urlKey;
    const before = new Map((dataRef.current?.cycles ?? []).filter((item) => item.teamId === teamId).map((item) => [item.id, item.status]));
    const next = await reloadWorkspaceMetadata(workspaceKey);
    const changed = next.cycles.filter((item) => item.teamId === teamId && before.get(item.id) !== item.status).map((item) => item.id);
    if (!changed.length) return;
    const cycleIds = new Set(changed);
    await refreshIssueScope(workspaceKey, { filter: { field: "cycle", operator: "in", values: changed }, owns: (issue) => Boolean(issue.cycleId && cycleIds.has(issue.cycleId)) });
  };
  const startCycle = async (cycle: Cycle) => {
    await run(() => startCycleRequest(cycle.id), "Could not start cycle");
    // The cycle has started: refetching the moved issues needs the fresh cycles, so it runs behind the write.
    refreshAfterConfirmedWrite(() => refreshCycleTransition(cycle.teamId));
  };
  const changeCycleSettings = async (
    teamId: string,
    input: CycleSettingsMutationInput,
  ) => {
    const settings = await run(
      () => updateCycleSettings(teamId, input),
      "Could not update cycle settings",
    );
    setData((current) =>
      current
        ? {
            ...current,
            cycleSettings: { ...current.cycleSettings, [teamId]: settings },
          }
        : current,
    );
    return settings;
  };
  const updateIssuesFromPage = (ids: string[], input: IssueUpdateInput, rows: Pick<Issue, "id" | "version">[] = data?.issues ?? [], message = "Could not update issues") => watchIssues(async removed => {
    if (isIssueChoice(input)) return writeChoices(ids, input);
    const selection = new Set(ids);
    const pending = visibleEdits?.some(edit => selection.has(edit.issueId)) || (localRealtimeScope && hasPendingIssueEdit(localRealtimeScope, selection));
    const versions = pending ? undefined : Object.fromEntries(rows.filter(row => selection.has(row.id)).map(row => [row.id, row.version]));
    const issues = await batchUpdateIssues(ids, input, data?.workspace.urlKey, versions).catch(error => {
      if (!sameWorkspace(dataRef.current)) throw error;
      const conflict = error instanceof ApiError && error.status === 409 && error.code === "VERSION_CONFLICT";
      if (conflict && Array.isArray(error.current)) applyIssueReplies(error.current.filter((row: Issue) => !removed.has(row.id)));
      toast.error(translateTitle(conflict ? "Issue changed in another session" : message), {
        description: conflict ? translateTitle("Review the selected issues and try again.") : error instanceof Error ? translateTitle(error.message) : undefined,
      });
      throw error;
    });
    if (data) for (const issue of issues) noteIssueReply(issue, data, choices.checks);
    const visible = issues.filter(row => !removed.has(row.id));
    applyIssueReplies(visible);
    return visible;
  });
  const deleteIssuesFromPage = async (ids: string[], selectedVersions?: Record<string, number>, message = "Could not delete issues") => {
    const workspaceKey = data!.workspace.urlKey, session = currentReadSession();
    const bulk = selectedVersions !== undefined || ids.length > 1;
    const versions = selectedVersions ?? {};
    const drop = (removed: Set<string>) => {
      if (bulk) window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey, removedIssueIds: [...removed] } }));
      setData(current => current && deriveResourceCounts({ ...current, issueCollectionRevision: (current.issueCollectionRevision ?? 0) + 1, issues: current.issues.filter(issue => !removed.has(issue.id)) }));
    };
    if (locationKey.current !== location.key || sessionViewerRef.current !== data!.viewer.id || !sameWorkspace(dataRef.current)) throw new Error("Workspace changed");
    if (!bulk) await run(() => deleteIssue(ids[0]).catch(error => { if (!(error instanceof ApiError && error.status === 404)) throw error; }), message);
    else {
      const invalid = (id: string) => !Number.isSafeInteger(versions[id]) || versions[id] <= 0, missing = ids.filter(invalid);
      if (missing.length) try {
        const gone = new Set<string>();
        await readBulkIssues(missing, workspaceKey, session, issue => { versions[issue.id] = issue.version; }, undefined, id => { gone.add(id); delete versions[id]; });
        if (gone.size) { drop(gone); ids = ids.filter(id => !gone.has(id)); }
        if (ids.some(invalid)) throw new Error("Missing issue version");
      } catch (error) { if (!session.aborted) toast.error(translateTitle("Could not load issue")); throw error; }
      if (session.aborted || locationKey.current !== location.key || !sameWorkspace(dataRef.current)) throw new Error("Workspace changed");
      if (ids.length) await batchDeleteIssues(ids, versions, workspaceKey).catch(async error => {
        if (!sameWorkspace(dataRef.current) || session.aborted) throw error;
        const status = error instanceof ApiError ? error.status : 0, uncertain = status >= 500 || isConnectivityError(error);
        const reason = status === 413 && error instanceof ApiError
          ? error.missingErrorBody || error.message === "Issue deletion is limited to 1000 records" ? deleteLimitMessage : error.message
          : message;
        toast.error(translateTitle(uncertain ? "The server could not confirm this change. It may have been saved." : status === 409 ? "Issue changed in another session" : reason));
        if (uncertain || status === 409 || (status === 404 && error instanceof ApiError && !error.missingErrorBody)) await refreshIssuesById(workspaceKey, status === 409 && error.staleIds?.length ? error.staleIds : ids, session);
        throw error;
      });
    }
    if (ids.length) drop(new Set(ids));
  };
  const addSavedView = async (input: SavedViewMutationInput) => {
    const view = await run(
      () => createSavedView(input),
      "Could not create view",
    );
    setData((current) =>
      current?.workspace.id === data?.workspace.id && current && current.viewer.id === data?.viewer.id &&
        !(current.savedViews ?? []).some(item => item.id === view.id)
        ? { ...current, savedViews: [...(current.savedViews ?? []), view] }
        : current,
    );
    return view;
  };
  const changeSavedView = async (id: string, input: SavedViewMutationInput) => {
    if (data && typeof input.favorite === "boolean") {
      const pending = Object.entries(input).filter(([, value]) => value !== undefined);
      const current = pending.length === 1 ? data.savedViews.find((item) => item.id === id) : undefined;
      if (current) {
        void toggleFavoriteFor(data, "view", id, input.favorite);
        return { ...current, favorite: input.favorite };
      }
    }
    const view = await run(
      () => updateSavedView(id, input),
      "Could not update view",
    );
    setData((current) =>
      current
        ? {
            ...current,
            savedViews: (current.savedViews ?? []).map((item) =>
              item.id === id ? view : item,
            ),
          }
        : current,
    );
    return view;
  };
  const shareView = async (view: SavedView) => {
    if (view.shareToken) {
      await run(
        () => unshareSavedView(view.id),
        "Could not disable view sharing",
      );
      setData((current) =>
        current
          ? {
              ...current,
              savedViews: (current.savedViews ?? []).map((item) =>
                item.id === view.id
                  ? { ...item, shareToken: undefined, sharedAt: undefined }
                  : item,
              ),
            }
          : current,
      );
      return undefined;
    }
    const shared = await run(
      () => shareSavedView(view.id),
      "Could not share view",
    );
    setData((current) =>
      current
        ? {
            ...current,
            savedViews: (current.savedViews ?? []).map((item) =>
              item.id === view.id ? shared.view : item,
            ),
          }
        : current,
    );
    return shared.url;
  };
  useEffect(() => {
    const sync = (event: Event) => {
      const {workspaceKey,settings} = (event as CustomEvent<{workspaceKey:string;settings:UserSettings}>).detail;
      const shown = dataRef.current;
      if (shown?.workspace.urlKey === workspaceKey && shown.viewer.id === settings.userId) settingsAnswer.current.user++;
      const pending = settingsRead.current?.client;
      if (pending && syncScopeMatches(dataRef.current, pending) && pending.manifest.viewerId === settings.userId &&
          pending.manifest.core.workspace.urlKey === workspaceKey) void refreshViewerSettings(pending);
      dispatchData(current => current && current.workspace.urlKey === workspaceKey && current.viewer.id === settings.userId ? {...current,userSettings:{...current.userSettings,[settings.userId]:settings}} : current);
    };
    window.addEventListener('flow:user-settings-updated',sync);
    const syncWorkspace = (event: Event) => {
      type GroupPatch = { field: 'scimRoleGroups' | 'scimTeamGroupMapping'; keys: string[] };
      const { workspaceKey, settings, groups } = (event as CustomEvent<{ workspaceKey: string; settings: BootstrapData['workspaceSettings']; groups?: GroupPatch }>).detail;
      if (dataRef.current?.workspace.urlKey === workspaceKey) settingsAnswer.current.workspace++;
      dispatchData(current => {
        if (current?.workspace.urlKey !== workspaceKey) return current;
        if (!groups) return { ...current, workspaceSettings: settings };
        const { field, keys } = groups, map = { ...current.workspaceSettings[field] };
        for (const key of keys) {
          if (settings[field]?.[key]) map[key] = settings[field][key];
          else delete map[key];
        }
        return { ...current, workspaceSettings: { ...current.workspaceSettings, [field]: map } };
      });
    };
    window.addEventListener('flow:workspace-preferences-updated',syncWorkspace);
    return () => { window.removeEventListener('flow:user-settings-updated',sync); window.removeEventListener('flow:workspace-preferences-updated',syncWorkspace); };
  }, [refreshViewerSettings]);
  useSaveBrowserTimeZone(data?.workspace.urlKey, data?.viewer.id, data ? data.userSettings[data.viewer.id]?.timezone : undefined);
  useAccountLanguage(data ? data.userSettings[data.viewer.id]?.language : undefined);
  const changeCurrentUserSettings = async (input: UserSettings) => {
    const settings = await run(
      () => updateUserSettings(input),
      "Could not update preferences",
    );
    setData((current) =>
      current
        ? {
            ...current,
            userSettings: {
              ...current.userSettings,
              [current.viewer.id]: settings,
            },
          }
        : current,
    );
    return settings;
  };
  const toggleSavedViewFavorite = async (view: SavedView) => {
    if (!data) return;
    await toggleFavoriteFor(data, "view", view.id, undefined, Boolean(view.favorite));
  };
  const setSavedViewSubscriptionEvents = async (
    view: SavedView,
    events: string[],
  ) => {
    const current = data?.subscriptions.find(
      (item) =>
        item.userId === data.viewer.id &&
        item.resourceType === "view" &&
        item.resourceId === view.id,
    );
    if (!events.length) {
      const response = current
        ? await run(
            () => removeSubscription("view", view.id),
            "Could not unsubscribe from view",
          )
        : undefined;
      setData((state) => state ? withGenericSubscriptionRemoved(state, "view", view.id, response) : state);
      return;
    }
    const updated = await run(
      () => addSubscription("view", view.id, events),
      "Could not update view subscription",
    );
    setData((state) =>
      state
        ? {
            ...state,
            subscriptions: [
              updated,
              ...state.subscriptions.filter((item) => item.id !== updated.id),
            ],
          }
        : state,
    );
  };
  const removeSavedViewOnly = async (view: SavedView) => {
    await run(() => deleteSavedView(view.id), "Could not delete view");
    setData((current) =>
      current
        ? {
            ...current,
            savedViews: (current.savedViews ?? []).filter(
              (item) => item.id !== view.id,
            ),
          }
        : current,
    );
  };
  const removeSavedView = async (view: SavedView) => {
    await run(() => deleteSavedView(view.id), "Could not delete view");
    setData((current) =>
      current
        ? {
            ...current,
            savedViews: (current.savedViews ?? []).filter(
              (item) => item.id !== view.id,
            ),
          }
        : current,
    );
    if (!data) return;
    navigateTo(
      view.scope === "team" && view.teamId
        ? teamIssuesPath(
            data.workspace.urlKey,
            data.teams.find((team) => team.id === view.teamId)?.key ??
              data.teams[0].key,
            "all",
          )
        : workspaceIssuesPath(data.workspace.urlKey, "all"),
      { replace: true },
    );
  };
  const removeProjectSavedView = async (view: SavedView) => {
    await run(() => deleteSavedView(view.id), "Could not delete view");
    setData((current) =>
      current
        ? {
            ...current,
            savedViews: (current.savedViews ?? []).filter(
              (item) => item.id !== view.id,
            ),
          }
        : current,
    );
    if (!data) return;
    const team = data.teams.find((item) => item.id === view.teamId);
    navigateTo(
      view.scope === "team" && team
        ? teamProjectsPath(data.workspace.urlKey, team.key)
        : projectsPath(data.workspace.urlKey),
      { replace: true },
    );
  };
  const renderIssuePreview = (issue: Issue, onClose: () => void) => {
    if (!data || data.viewer.id !== detailViewerId) return null;
    // Relations change just the two linked issues: refetch those records.
    const refresh = async (relatedIssueId?: string) => {
      const issues = await Promise.all([issue.id, relatedIssueId].filter((id): id is string => Boolean(id)).map(id => fetchIssueRecord(id, undefined, data?.workspace.urlKey)));
      issues.forEach(replaceIssue);
    };
    const details = (
      <IssuePreview
        key={JSON.stringify([data.viewer.id, data.workspace.id, issue.id])}
        requests={historyRequests}
        enabled={detailAccessPending !== data.workspace.urlKey}
        checkpoint={Boolean(localCheckpointRef.current)}
        issue={issue}
        data={data}
        // A preview sits beside the list it was opened from: that list is its breadcrumb context.
        returnPath={`${location.pathname}${location.search}`}
        workspacePresence={realtime.presence}
        onClose={() => onClose()}
        onNavigateIssue={(issue) => openIssue(issue)}
        onUpdate={async (input) => {
          await updateIssueById(issue, input);
        }}
        onIssueUpdated={replaceIssue}
        onIssueAccessLost={dropInaccessibleIssue}
        onDelete={async () => {
          await run(() => deleteIssue(issue.id), "Could not delete issue");
          setData((current) =>
            current
              ? {
                  ...current,
                  issues: current.issues.filter((item) => item.id !== issue.id),
                }
              : current,
          );
          onClose();
        }}
        onCreateSubIssue={async (input) => {
          const owner = currentWriteSession();
          const { attachments, ...fields } = input;
          const child = await run(
            () =>
              createIssue({
                ...fields,
                teamId: issue.team.id,
                parentId: issue.id,
              }),
            "Could not create sub-issue",
          );
          if (owner.aborted) return;
          const uploaded = await uploadSubIssueFiles(child.id, attachments, owner);
          if (owner.aborted) return;
          const complete = { ...child, attachments: [...(child.attachments ?? []), ...uploaded] };
          setData((current) =>
            current
              ? {
                  ...current,
                  issues: [
                    complete,
                    ...current.issues.map((item) =>
                      item.id === issue.id
                        ? {
                            ...item,
                            subIssueIds: [...item.subIssueIds, child.id],
                          }
                        : item,
                    ),
                  ],
                  activities: { ...current.activities, [child.id]: [] },
                }
              : current,
          );
        }}
        onCreateProject={addIssueProject}
        onCreateProjectMilestone={addProjectMilestone}
        onCreateLabel={addIssueLabel}
        onReactIssue={emoji => reactToIssue(issue, emoji)}
        onComment={async (body, bodyData, parentId, creationKey) => {
          await createCommentOptimistically(issue, body, bodyData, parentId, creationKey);
        }}
        onEditComment={async (id, body, bodyData) => {
          await editCommentOptimistically(issue, id, body, bodyData);
        }}
        onDeleteComment={async (id) => {
          await deleteCommentOptimistically(issue, id);
        }}
        onReactComment={async (id, emoji) => {
          await reactToCommentOptimistically(issue, id, emoji);
        }}
        onResolveComment={async (id, resolved) => {
          await resolveCommentOptimistically(issue, id, resolved);
        }}
        onRelation={async (type, relatedIssueId) => {
          await run(
            () => createRelation(issue.id, type, relatedIssueId),
            "Could not add relation",
          );
          refreshAfterConfirmedWrite(() => refresh(relatedIssueId));
        }}
        onDeleteRelation={async (relationId) => {
          await run(
            () => deleteRelation(issue.id, relationId),
            "Could not remove relation",
          );
          refreshAfterConfirmedWrite(() => refresh(issue.relations?.find((relation) => relation.id === relationId)?.relatedIssueId));
        }}
        onUpload={async (file, options) => {
          const attachment = await run(
            () => uploadAttachment(issue.id, file, options),
            "Could not upload attachment",
          );
          updateIssueAttachments(issue.id, attachments => [...attachments.filter(item => item.id !== attachment.id), attachment]);
          refreshAfterConfirmedWrite(refresh);
          return attachment;
        }}
        onDeleteAttachment={async (id) => {
          await run(
            () => deleteAttachment(issue.id, id),
            "Could not remove attachment",
          );
          updateIssueAttachments(issue.id, attachments => attachments.filter(item => item.id !== id));
          refreshAfterConfirmedWrite(refresh);
        }}
      />
    );
    return <PreviewCycleProgress data={data} issue={issue}>{details}</PreviewCycleProgress>;
  };
  const addWorkspace = async (input: {
    name: string;
    urlKey: string;
    region: string;
  }) => {
    const created = await run(
      // The workspace's Getting started issues are written in the creator's language.
      () => createWorkspace({ ...input, locale }),
      "Could not create workspace",
    );
    applyWorkspaceMembership(created.viewer.id, {
      workspace: created.workspace,
      role: 'Admin',
      joinedAt: created.members.find(item => item.user.id === created.viewer.id)?.joinedAt ?? created.workspace.createdAt ?? '',
      issueCount: created.issues.length,
    });
    setData(created);
    navigateTo(welcomePath(created.workspace.urlKey), {
      replace: true,
      state: { onboardingStep: "profile" },
    });
    refreshAccountAfterWrite(created.viewer.id);
    return created;
  };
  const switchWorkspace = useStableCallback((workspace: Workspace) => {
    if (workspace.id === data?.workspace.id) return;
    void setLastWorkspace(workspace.urlKey).catch(() =>
      toast.error("Could not remember workspace"),
    );
    setData(null);
    navigateTo(`/${encodeURIComponent(workspace.urlKey)}`);
  });
  const changeWorkspace = async (input: WorkspaceMutationInput) => {
    if (!data) return;
    const previousKey = data.workspace.urlKey;
    const updated = await run(
      () => updateWorkspace(previousKey, input),
      "Could not update workspace",
    );
    if (input.name !== undefined && sameWorkspace(dataRef.current)) settingsAnswer.current.name++;
    setData(updated);
    setAccount(current => current?.viewer.id === updated.viewer.id ? {
      ...current,
      workspaces: current.workspaces.map(item => item.workspace.id === updated.workspace.id ? { ...item, workspace: updated.workspace } : item),
      lastWorkspaceKey: current.lastWorkspaceKey === previousKey ? updated.workspace.urlKey : current.lastWorkspaceKey,
    } : current);
    refreshAccountAfterWrite(updated.viewer.id);
    if (updated.workspace.urlKey !== previousKey)
      navigateTo(`/${encodeURIComponent(updated.workspace.urlKey)}`, {
        replace: true,
      });
  };
  const removeWorkspace = async () => {
    if (!data) return;
    const updated = await run(
      () => deleteWorkspace(data.workspace.urlKey),
      "Could not schedule workspace deletion",
    );
    if (!updated) return;
    toast.success("Workspace scheduled for deletion", {
      description: "You can cancel from Settings → Workspace → Danger zone.",
    });
    await refreshBehindWrite(data.workspace.urlKey);
  };
  const addTeam = async (input: {
    name: string;
    key: string;
    color?: string;
    icon?: string;
    private?: boolean;
    parentTeamId?: string;
    copyFromTeamId?: string;
    timezone?: string;
  }) => {
    if (!data) return;
    const workspaceKey = data.workspace.urlKey;
    const team = await run(
      () => createTeam(workspaceKey, input),
      "Could not create team",
    );
    setData((current) => current?.workspace.urlKey === workspaceKey && team?.id && !current.teams.some((item) => item.id === team.id)
      ? { ...current, teams: [...current.teams, team] }
      : current);
    void refreshBehindWrite(workspaceKey);
  };
  const addCustomer = async (
    input: CustomerMutationInput & { name: string },
  ) => {
    const customer = await run(
      () => createCustomer(input),
      "Could not create customer",
    );
    setData((current) =>
      current
        ? { ...current, customers: [...(current.customers ?? []), customer] }
        : current,
    );
  };
  const changeCustomer = async (
    customer: Customer,
    input: CustomerMutationInput,
  ) => {
    const updated = await run(
      () => updateCustomer(customer.id, input),
      "Could not update customer",
    );
    setData((current) =>
      current
        ? {
            ...current,
            customers: (current.customers ?? []).map((item) =>
              item.id === customer.id ? updated : item,
            ),
          }
        : current,
    );
  };
  const removeCustomer = async (customer: Customer) => {
    // The reference app's confirmation: "Delete <customer>", and a warning when its requests go too.
    const hasRequests = (data?.customerRequests ?? []).some((request) => request.customerId === customer.id);
    if (
      !(await confirmAction(`Delete ${customer.name}`, {
        description: `Are you sure you want to delete this customer?${hasRequests ? " This will also delete all associated customer requests." : ""}`,
        confirmLabel: "Delete",
      }))
    )
      return;
    await run(() => deleteCustomer(customer.id), "Could not delete customer");
    setData((current) =>
      current
        ? {
            ...current,
            customers: (current.customers ?? []).filter(
              (item) => item.id !== customer.id,
            ),
            customerRequests: (current.customerRequests ?? []).filter(
              (request) => request.customerId !== customer.id,
            ),
          }
        : current,
    );
  };
  useEffect(() => {
    if (!data) return;
    const workspace = data.workspace.urlKey;
    if (!canCanonicalizeRoute(route, workspace, location, window.location)) return;
    if (route.kind === "root" || route.kind === "workspace-root") {
      const preference = data.userSettings[data.viewer.id]?.homeView;
      const homeView = preference && !preference.includes('(default)') ? preference : data.workspaceSettings.defaultHomeView ?? 'agent';
      navigateTo(
        homeView === "Inbox" || homeView === 'inbox'
          ? inboxPath(workspace)
          : homeView === "My issues" || homeView === 'my-issues'
            ? myIssuesPath(workspace)
            : homeView === 'projects' || homeView === 'Projects' ? projectsPath(workspace) : agentPath(workspace),
        { replace: true },
      );
      return;
    }
    const canonicalize = (to: string, options?: { replace?: boolean; state?: unknown }) => {
      if (!to.includes("?") && !to.includes("#")) navigateTo(to + location.search + location.hash, { ...options, state: location.state });
      else navigateTo(to, options);
    };
    if (route.kind === "settings" && /\/settings(\/billing)?\/?$/.test(location.pathname)) {
      canonicalize(settingsPath(workspace, "preferences"), { replace: true });
      return;
    }
    // The bare personal-settings URL is the profile page.
    if (route.kind === "settings" && /\/settings\/account\/?$/.test(location.pathname)) {
      canonicalize(settingsPath(workspace, "profile"), { replace: true });
      return;
    }
    // There is no workspace-wide Documents list: old links land on a team's Documents tab.
    if (route.kind === "documents") {
      navigateTo(documentsRedirectPath(data), { replace: true });
      return;
    }
    if (
      route.kind === "dashboards" &&
      data.workspaceSettings.featureFlags.dashboards === false
    ) {
      canonicalize(workspaceViewsPath(workspace, "issues"), { replace: true });
      return;
    }
    if (route.kind === "inbox" && location.pathname !== inboxPath(workspace, route.tab))
      canonicalize(inboxPath(workspace, route.tab), { replace: true });
    if (route.kind === "search" && location.pathname !== searchPath(workspace))
      canonicalize(searchPath(workspace), { replace: true });
    if (route.kind === "pulse") {
      // Pulse follows the workspace feature flag; guests never get Pulse.
      if (data.viewerRole === "guest" || !workspaceFeatureEnabled(data.workspaceSettings.featureFlags, "pulse")) {
        canonicalize(inboxPath(workspace), { replace: true });
        return;
      }
      const canonical = route.bare
        ? pulseSidebarPath(workspace, 0)
        : route.viewMode === "new"
        ? pulseNewViewPath(workspace)
        : route.viewId
          ? pulseViewPath(workspace, route.viewId, route.viewMode === "edit" ? "edit" : undefined)
          : pulsePath(workspace, route.view);
      if (location.pathname !== canonical) canonicalize(canonical, { replace: true });
    }
    if (
      route.kind === "my-issues" &&
      location.pathname !== myIssuesPath(workspace, route.view)
    )
      canonicalize(myIssuesPath(workspace, route.view), { replace: true });
    if (
      route.kind === "reviews" &&
      location.pathname !== reviewsPath(workspace, route.view)
    )
      canonicalize(reviewsPath(workspace, route.view), { replace: true });
    if (route.kind === "review" && selectedReview) {
      const canonical = reviewPath(workspace, selectedReview, route.tab);
      if (location.pathname !== canonical)
        canonicalize(canonical, { replace: true });
    }
    if (
      route.kind === "workspace-issues" &&
      location.pathname !== workspaceIssuesPath(workspace, route.view)
    )
      canonicalize(workspaceIssuesPath(workspace, route.view), { replace: true });
    if (
      route.kind === "workspace-members" &&
      location.pathname !== membersPath(workspace)
    )
      canonicalize(membersPath(workspace), { replace: true });
    if (route.kind === "member-profile") {
      const user = memberByProfile(data.users, route.username);
      if (user) {
        // Profiles live at the member's username; links by name or id land there.
        const canonical = memberProfilePath(workspace, memberProfileHandle(user), route.view);
        if (location.pathname !== canonical)
          canonicalize(canonical, { replace: true });
      }
    }
    // Each team remembers the home tab last opened; the bare team URL (`/team/<key>`) reopens it.
    const homeTab = teamHomeTabOf(route);
    if (homeTab && "teamKey" in route && route.teamKey) {
      const teamKey = route.teamKey;
      const team = data.teams.find((item) => item.key.toLowerCase() === teamKey.toLowerCase());
      const bare = location.pathname.replace(/\/+$/, "").toLowerCase() === `${workspaceRootPath(workspace)}/team/${teamKey}`.toLowerCase();
      if (team && bare)
        canonicalize(teamHomeTabPath(workspace, team.key, teamHomeTab(data.viewer.id, team.id), workspaceFeatureEnabled(data.workspaceSettings?.featureFlags, "loops")), { replace: true });
      else if (team) rememberTeamHomeTab(data.viewer.id, team.id, homeTab);
    }
    // The Loops page opens on "My loops".
    if (route.kind === "loops" && !route.view)
      canonicalize(loopsViewPath(workspace, "mine"), { replace: true });
    // Loop pages live at the loop's slug; older id links (`/loop/<id>`, `/loops/<id>`) land there.
    if ((route.kind === "loop" || route.kind === "loop-run" || (route.kind === "loop-editor" && route.loopId)) && route.loopId) {
      const loop = findLoopByRef(data.loops, route.loopId);
      if (loop?.slugId) {
        const canonical = route.kind === "loop" ? loopPath(workspace, loop) : route.kind === "loop-run" ? loopRunPath(workspace, loop, route.runId) : editLoopPath(workspace, loop);
        if (location.pathname !== canonical) canonicalize(canonical, { replace: true });
      }
    }
    if (
      route.kind === "workspace-customers" &&
      location.pathname !== customersPath(workspace)
    )
      canonicalize(customersPath(workspace), { replace: true });
    if (
      route.kind === "workspace-teams" &&
      location.pathname !== teamsPath(workspace)
    )
      canonicalize(teamsPath(workspace), { replace: true });
    if (
      route.kind === "new-team" &&
      location.pathname !== newTeamPath(workspace)
    )
      canonicalize(newTeamPath(workspace), { replace: true });
    if (route.kind === "team-issues") {
      const canonical = teamIssuesPath(workspace, route.teamKey, route.view);
      if (location.pathname !== canonical)
        canonicalize(canonical, { replace: true });
    }
    if (
      route.kind === "team-cycles" &&
      location.pathname !== teamCyclesPath(workspace, route.teamKey)
    )
      canonicalize(teamCyclesPath(workspace, route.teamKey), {
        replace: true,
      });
    if (
      route.kind === "cycle-upcoming" &&
      location.pathname !== upcomingCyclePath(workspace, route.teamKey)
    )
      canonicalize(upcomingCyclePath(workspace, route.teamKey), {
        replace: true,
      });
    if ((route.kind === "workspace-saved-view" || route.kind === "team-saved-view") && !route.editing) {
      const view = data.savedViews.find(item => item.id === route.viewId || item.slugId === route.viewId);
      if (view && (view.projectId || (view.resource && view.resource !== "issues"))) {
        const canonical = savedViewLink(data, view);
        if (location.pathname !== canonical) canonicalize(canonical, { replace: true });
        return;
      }
    }
    if (
      route.kind === "workspace-saved-view" &&
      selectedSavedView &&
      location.pathname !==
        (route.editing
          ? workspaceSavedViewEditPath(
              workspace,
              savedViewPathId(selectedSavedView),
            )
          : workspaceSavedViewPath(
              workspace,
              savedViewPathId(selectedSavedView),
            ))
    )
      canonicalize(
        route.editing
          ? workspaceSavedViewEditPath(
              workspace,
              savedViewPathId(selectedSavedView),
            )
          : workspaceSavedViewPath(
              workspace,
              savedViewPathId(selectedSavedView),
            ),
        { replace: true },
      );
    if (
      route.kind === "team-saved-view" &&
      selectedSavedView &&
      location.pathname !==
        (route.editing
          ? teamSavedViewEditPath(
              workspace,
              route.teamKey,
              savedViewPathId(selectedSavedView),
            )
          : teamSavedViewPath(
              workspace,
              route.teamKey,
              savedViewPathId(selectedSavedView),
            ))
    )
      canonicalize(
        route.editing
          ? teamSavedViewEditPath(
              workspace,
              route.teamKey,
              savedViewPathId(selectedSavedView),
            )
          : teamSavedViewPath(
              workspace,
              route.teamKey,
              savedViewPathId(selectedSavedView),
            ),
        { replace: true },
      );
    if (
      route.kind === "workspace-views" &&
      location.pathname !== workspaceViewsPath(workspace, route.resource)
    )
      canonicalize(workspaceViewsPath(workspace, route.resource), {
        replace: true,
      });
    if (
      route.kind === "workspace-views-new" &&
      location.pathname !== workspaceViewsNewPath(workspace, route.resource)
    )
      canonicalize(workspaceViewsNewPath(workspace, route.resource), {
        replace: true,
      });
    if (
      route.kind === "team-views" &&
      location.pathname !==
        teamViewsPath(workspace, route.teamKey, route.resource)
    )
      canonicalize(teamViewsPath(workspace, route.teamKey, route.resource), {
        replace: true,
      });
    if (
      route.kind === "team-views-new" &&
      location.pathname !==
        teamViewsNewPath(workspace, route.teamKey, route.resource)
    )
      canonicalize(teamViewsNewPath(workspace, route.teamKey, route.resource), {
        replace: true,
      });
    if (
      route.kind === "projects" &&
      location.pathname !== projectsPath(workspace)
    )
      canonicalize(projectsPath(workspace), { replace: true });
    if (
      route.kind === "initiatives" &&
      location.pathname !== initiativesPath(workspace, route.view)
    )
      canonicalize(initiativesPath(workspace, route.view), { replace: true });
    if (
      route.kind === "team-initiatives" &&
      location.pathname !==
        teamInitiativesPath(workspace, route.teamKey, route.view)
    )
      canonicalize(teamInitiativesPath(workspace, route.teamKey, route.view), {
        replace: true,
      });
    if (
      route.kind === "team-projects" &&
      location.pathname !== teamProjectsPath(workspace, route.teamKey)
    )
      canonicalize(teamProjectsPath(workspace, route.teamKey), { replace: true });
    if (
      route.kind === "projects-saved-view" &&
      selectedProjectSavedView &&
      location.pathname !==
        (route.editing
          ? projectsSavedViewEditPath(
              workspace,
              savedViewPathId(selectedProjectSavedView),
            )
          : projectsSavedViewPath(
              workspace,
              savedViewPathId(selectedProjectSavedView),
            ))
    )
      canonicalize(
        route.editing
          ? projectsSavedViewEditPath(
              workspace,
              savedViewPathId(selectedProjectSavedView),
            )
          : projectsSavedViewPath(
              workspace,
              savedViewPathId(selectedProjectSavedView),
            ),
        { replace: true },
      );
    if (
      route.kind === "team-projects-saved-view" &&
      selectedProjectSavedView &&
      location.pathname !==
        (route.editing
          ? teamProjectsSavedViewEditPath(
              workspace,
              route.teamKey,
              savedViewPathId(selectedProjectSavedView),
            )
          : teamProjectsSavedViewPath(
              workspace,
              route.teamKey,
              savedViewPathId(selectedProjectSavedView),
            ))
    )
      canonicalize(
        route.editing
          ? teamProjectsSavedViewEditPath(
              workspace,
              route.teamKey,
              savedViewPathId(selectedProjectSavedView),
            )
          : teamProjectsSavedViewPath(
              workspace,
              route.teamKey,
              savedViewPathId(selectedProjectSavedView),
            ),
        { replace: true },
      );
    if (route.kind === "issue" && selectedIssue) {
      const canonical = issuePath(workspace, selectedIssue);
      if (location.pathname !== canonical)
        canonicalize(`${canonical}${location.search}${location.hash}`, { replace: true, state: location.state });
    }
    if (route.kind === "cycle" && route.cycleId !== "active" && selectedCycle) {
      const canonical = cyclePath(workspace, route.teamKey, selectedCycle);
      if (location.pathname !== canonical)
        canonicalize(canonical, { replace: true });
    }
    if (route.kind === "project" && selectedProject) {
      const canonical = projectPath(workspace, selectedProject, route.tab);
      if (location.pathname !== canonical)
        canonicalize(canonical, { replace: true });
    }
    if (
      route.kind === "project-saved-view" &&
      selectedProject &&
      selectedProjectFacetView
    ) {
      const canonical = route.editing
        ? projectSavedViewEditPath(
            workspace,
            selectedProject.slugId,
            savedViewPathId(selectedProjectFacetView),
          )
        : projectSavedViewPath(
            workspace,
            selectedProject.slugId,
            savedViewPathId(selectedProjectFacetView),
          );
      if (location.pathname !== canonical)
        canonicalize(canonical, { replace: true });
    }
    if (route.kind === "document" && selectedDocument) {
      const canonical = documentPath(workspace, selectedDocument);
      if (location.pathname !== canonical)
        canonicalize(canonical, { replace: true });
    }
    if (route.kind === "customer" && selectedCustomer) {
      const canonical = customerPath(workspace, selectedCustomer);
      if (location.pathname !== canonical)
        canonicalize(canonical, { replace: true });
    }
    if (route.kind === "initiative" && selectedInitiative) {
      const canonical = initiativePath(
        workspace,
        selectedInitiative,
        route.tab,
        route.viewId,
      );
      if (location.pathname !== canonical)
        canonicalize(canonical, { replace: true });
    }
  }, [
    data,
    location,
    navigateTo,
    route,
    selectedCycle,
    selectedInitiative,
    selectedIssue,
    selectedProject,
    selectedDocument,
    selectedCustomer,
    selectedProjectSavedView,
    selectedProjectFacetView,
    selectedSavedView,
    selectedReview,
  ]);
  const latestChoices = useLatestRef(writeChoices);
  const labels = data?.labels, labelGroups = data?.labelGroups;
  const choiceContext = useMemo(() => labels && labelGroups && { store: choices, directory: { labels, labelGroups },
    write: (...args: Parameters<typeof writeChoices>) => latestChoices.current(...args) }, [choices, labels, labelGroups, latestChoices]);
  const creatingFromRoute = (route.kind === "projects" || route.kind === "workspace-customers" || route.kind === "initiatives") &&
    new URLSearchParams(location.search).get("create") === "1";
  const closeRouteCreate = () => {
    if (locationKey.current !== location.key) return;
    const params = new URLSearchParams(location.search);
    if (params.get("create") !== "1") return;
    params.delete("create");
    params.delete("template");
    const search = params.toString();
    navigateTo(
      { pathname: location.pathname, search: search ? `?${search}` : "", hash: location.hash },
      { replace: true, state: location.state },
    );
  };
  const commandIssue = useCallback((context?: MyIssuesCreateContext, expanded = false) => {
    if (!isCreateOpen()) return openCreateIssue(context, { expanded });
    setIssueLayers(layers => [...layers, { context, expanded }]);
  }, [isCreateOpen, openCreateIssue]);
  const settingsIssue = navigationType === "PUSH" && route.kind === "my-issues" ? location.state?.settingsIssueExpanded : undefined;
  useEffect(() => {
    if (typeof settingsIssue === "boolean") commandIssue(undefined, settingsIssue);
  }, [commandIssue, settingsIssue, location.key]);
  const commandCreatePage = (path: string) => {
    if (createOpen) {
      setAboveIssue("page");
      setPageIssueDepth(issueLayers.length);
    }
    navigateTo(path);
  };
  // Keep each draft mounted across route loads. Only the front dialog owns a focus trap.
  const covered = route.kind === "settings" || route.kind === "new-team"
    || (aboveIssue === "page" && issueLayers.length <= pageIssueDepth && (creatingFromRoute || route.kind === "workspace-views-new"))
    || (aboveIssue === "release" && !!releaseComposer) || (aboveIssue === "agent" && !!floatingAgentOpen);
  const issueComposer = (
    <Suspense fallback={null}>
      {createPresent && data && [undefined, ...issueLayers].map((layer, index) => (
        <CreateIssueDialog
          key={index}
          open={createOpen}
          suspended={projectLoadFailed || surfaceLoadFailed || covered || index < issueLayers.length}
          initialExpanded={layer ? layer.expanded : createExpanded}
          initialContext={layer ? layer.context : createContext}
          draftId={layer ? undefined : createDraftId}
          initialTeamId={layer ? undefined : createTeamId}
          initialProjectId={layer ? undefined : createProjectId}
          initialProjectMilestoneId={layer ? undefined : createProjectMilestoneId}
          initialStateId={layer ? undefined : createStateId ?? createStateRef.current}
          initialTemplateId={layer || route.kind === "new-issue" ? undefined : new URLSearchParams(location.search).get("template") ?? undefined}
          onOpenChange={layer ? open => { if (!open) setIssueLayers(layers => layers.filter(item => item !== layer)) } : changeCreateOpen}
          data={data}
          onCreate={addIssue}
          onCreateLabel={addIssueLabel}
          onDraftSaved={() => refreshBehindWrite(data.workspace.urlKey)}
          onDraftDeleted={() => refreshBehindWrite(data.workspace.urlKey)}
          onUploadError={error => toast.error("Could not upload attachment", { description: error instanceof Error ? error.message : undefined })}
          onUpload={async (issueId, file) => {
            const owner = currentWriteSession();
            const attachment = await uploadAttachment(issueId, file, { workspace: data.workspace.urlKey });
            if (owner.aborted) return;
            updateIssueAttachments(issueId, attachments => [...attachments.filter(item => item.id !== attachment.id), attachment]);
            refreshAfterConfirmedWrite(() => watchIssues(async removed => {
              const row = await fetchIssueRecord(issueId, undefined, data.workspace.urlKey);
              if (!removed.has(row.id)) replaceIssue(row);
            }));
          }}
        />
      ))}
    </Suspense>
  );
  const withStore = (node: ReactNode) => (
    <WorkspaceStoreProvider data={data} session={session} account={account}>
      <IssueChoices.Provider value={choiceContext ?? undefined}><ProjectUpdateDates.Provider value={updateDates}>{node}</ProjectUpdateDates.Provider></IssueChoices.Provider>
    </WorkspaceStoreProvider>
  );
  const withWorkspaceFrame = (snapshot: BootstrapData | undefined, children: ReactNode, chat?: ReactNode, commands?: ReactNode) => withStore(
    <PeopleProvider users={snapshot?.users ?? []} viewerId={snapshot?.viewer.id} workspaceName={snapshot?.workspace.name} workspaceKey={snapshot?.workspace.urlKey} presence={snapshot && realtime.connected ? realtime.presence : undefined} members={snapshot?.members} teams={snapshot?.teams} teamMembers={snapshot?.teamMembers} projects={snapshot?.projects} documents={snapshot?.documents} teamSettings={snapshot?.teamSettings}>
      <ActiveTeamProvider><div className="app"><SkipToContent />{children}</div></ActiveTeamProvider>
      {issueComposer}
      {commands}
      <Suspense key="floating-chat" fallback={null}>{chat}</Suspense>
    </PeopleProvider>
  );
  const workspaceMain = (issues: ReactNode, other?: ReactNode) => (
    <Suspense fallback={<main className="main-panel" aria-busy="true"><SkeletonRows /></main>}>
      {issues}
      {other}
    </Suspense>
  );
  const sidebarSnapshot = data ?? issueRefresh?.view;
  const sidebarKey = sidebarSnapshot?.workspace.urlKey;
  const sidebarRole = sidebarSnapshot?.viewerRole;
  const sidebarActions = useMemo(() => sidebarKey === undefined ? undefined : ({
    onReload: (teamId?: string) => refreshMembershipBehindWrite(sidebarKey, teamId),
    onSearch: () => navigateTo(searchPath(sidebarKey)),
    onOpenSettings: (page: "workspace" | "members" = "workspace") => navigateTo(settingsPath(sidebarKey, sidebarRole === "admin" ? page : "preferences")),
    onCreateWorkspace: () => navigateTo(workspaceOnboardingPath()),
  }), [navigateTo, refreshMembershipBehindWrite, sidebarKey, sidebarRole]);
  const workspaceSidebar = (snapshot: BootstrapData, page: ReturnType<typeof pageForRoute>, refreshing = false) => account && sidebarActions && (
    <Sidebar
      localIssues={realtime.localIssues}
      account={account}
      data={snapshot}
      page={page}
      sourcePath={sidebarOriginPath(location.state, location.pathname, snapshot.workspace.urlKey) ?? (page === 'issue-detail' && selectedIssue ? issueReturnPath(location.state, snapshot.workspace.urlKey, selectedIssue) : undefined)}
      open={mobileSidebarOpen}
      onOpenChange={setMobileSidebarOpen}
      {...sidebarActions}
      onReload={refreshing ? undefined : sidebarActions.onReload}
      onCreate={refreshing ? undefined : openCreateIssue}
      onSwitchWorkspace={switchWorkspace}
      onLogout={signOut}
    />
  );
  const workspaceIssuePage = (snapshot: BootstrapData, onOpenIssue?: IssueExplorerPageProps['onOpenIssue']) => {
    if (route.kind !== 'workspace-issues') return null;
    const refreshing = onOpenIssue === undefined;
    const workspaceKey = snapshot.workspace.urlKey;
    const search = new URLSearchParams(location.search);
    return <IssueExplorerPage
      key={`workspace-${workspaceKey}-${route.view}-${location.search}`}
      data={snapshot}
      refreshing={refreshing}
      windowedList={localBaselineCursor !== undefined}
      initialInsightFilters={readInsightDrillFilters(location.search)}
      initialLabelId={search.get('label') ?? undefined}
      initialStatusId={search.get('status') ?? undefined}
      {...issueIdentifierScope(search.get('ids'))}
      scope={{ kind: 'workspace' }}
      view={route.view}
      viewHref={view => workspaceIssuesPath(workspaceKey, view)}
      savedViews={refreshing ? undefined : issueSavedViews.filter(view => view.scope !== 'team')}
      savedViewHref={view => workspaceSavedViewPath(workspaceKey, savedViewPathId(view))}
      onNavigateView={view => navigateTo(workspaceIssuesPath(workspaceKey, view))}
      onNavigateSavedView={view => navigateTo(workspaceSavedViewPath(workspaceKey, savedViewPathId(view)))}
      onCreateSavedView={refreshing ? undefined : addSavedView}
      onUpdateSavedView={refreshing ? undefined : changeSavedView}
      onDeleteSavedView={refreshing ? undefined : removeSavedView}
      onOpenSidebar={() => setMobileSidebarOpen(true)}
      onOpenIssue={onOpenIssue ?? (() => undefined)}
      renderIssuePreview={refreshing ? undefined : renderIssuePreview}
      onCreateIssue={refreshing ? undefined : openCreateIssue}
      onUpdateIssue={updateIssueFromPage}
      onUpdateIssues={updateIssuesFromPage}
      onDeleteIssues={deleteIssuesFromPage}
      onConvertIssue={convertIssue}
    />;
  };
  const teamIssuePage = (snapshot: BootstrapData, onOpenIssue?: IssueExplorerPageProps['onOpenIssue']) => {
    if (route.kind !== 'team-issues' && route.kind !== 'team-board') return null;
    const teamKey = route.teamKey;
    const team = snapshot.teams.find(item => item.key.toLowerCase() === teamKey.toLowerCase());
    const refreshing = onOpenIssue === undefined;
    if (!team && !refreshing) return null;
    const boardRoute = route.kind === 'team-board';
    const workspaceKey = snapshot.workspace.urlKey;
    const preferenceScope = team ? `team:${team.id}` : issueRefresh?.preferenceScope;
    const view = boardRoute ? 'all' : route.view;
    const viewHref: IssueExplorerPageProps['viewHref'] = view => teamIssuesPath(workspaceKey, teamKey, view);
    return <IssueExplorerPage
      key={`${workspaceKey}:${preferenceScope}:${boardRoute ? 'board' : view}`}
      boardRoute={boardRoute}
      data={snapshot}
      refreshing={refreshing}
      preferenceScope={preferenceScope}
      windowedList={localBaselineCursor !== undefined}
      initialStatusId={new URLSearchParams(location.search).get('status') ?? undefined}
      scope={team ? { kind: 'team', team } : { kind: 'workspace' }}
      view={view}
      viewHref={viewHref}
      savedViews={team ? issueSavedViews.filter(view => view.scope === 'team' && view.teamId === team.id) : undefined}
      savedViewHref={view => teamSavedViewPath(workspaceKey, teamKey, savedViewPathId(view))}
      onNavigateView={view => navigateTo(viewHref(view))}
      onNavigateSavedView={refreshing ? undefined : view => navigateTo(savedIssuePathFor(view))}
      onCreateSavedView={refreshing ? undefined : addSavedView}
      onUpdateSavedView={refreshing ? undefined : changeSavedView}
      onDeleteSavedView={refreshing ? undefined : removeSavedView}
      onOpenSidebar={() => setMobileSidebarOpen(true)}
      onOpenIssue={onOpenIssue ?? (() => undefined)}
      renderIssuePreview={refreshing ? undefined : renderIssuePreview}
      onCreateIssue={refreshing ? undefined : openCreateIssue}
      onUpdateIssue={updateIssueFromPage}
      onUpdateIssues={updateIssuesFromPage}
      onDeleteIssues={deleteIssuesFromPage}
      onConvertIssue={convertIssue}
    />;
  };
  const toolbarAgentSession = floatingAgentOpen ? undefined : data?.agentSessions?.find(
    item => item.location === "toolbar" && !closedAgentSessionIds.has(item.id) && !item.loopIds?.length,
  );
  const linkedAgentIssues = useIssuesById(toolbarAgentSession?.issueIds ?? [], data ?? undefined);
  if (authenticationPolicy && !authPath) return withStore(<AuthenticationPolicyPage code={authenticationPolicy}/>);
  if (!authReady) return withStore(startupUnreachable ? <AppConnectionError retry={() => startupRetryRef.current?.()} /> : <AppStartup />);
  if (authErrorPath) return withStore(<AuthErrorPage />);
  if (mobileAuthPath) return withStore(<MobileAuthPage />);
  if (authGoogleCallbackPath)
    return withStore(<AuthGoogleCallbackPage onAuthenticated={handleAuthenticated} />);
  if (authTokenPath)
    return withStore(<AuthTokenPage onAuthenticated={handleAuthenticated} />);
  if (location.pathname.startsWith("/join/"))
    return withStore(
      <Suspense fallback={<AppStartup />}>
        <InviteLinkAccept
          session={session}
          onSignedOut={endSession}
          onJoined={(workspaceKey, membership) => {
            if (membership && session) applyWorkspaceMembership(session.user.id, membership);
            else if (!account?.workspaces.some(item => item.workspace.urlKey === workspaceKey)) {
              // An already-member preview has no membership record. Confirm access before entering it.
              return fetchAccountBootstrap().then(setAccount).then(() => {
                setData(null);
                clearNavigationCache(session?.user.id, workspaceKey);
                navigateTo(myIssuesPath(workspaceKey), { replace: true });
              });
            }
            setData(null);
            clearNavigationCache(session?.user.id, workspaceKey);
            navigateTo(myIssuesPath(workspaceKey), { replace: true });
            if (session) refreshAccountAfterWrite(session.user.id);
          }}
        />
      </Suspense>
    );
  if (!session || authPath)
    return withStore(
      <AuthPage
        session={session}
        onAuthenticated={handleAuthenticated}
        onInvitationAccepted={(membership) => {
          if (!session) return;
          applyWorkspaceMembership(session.user.id, membership);
          setData(null);
          navigateTo(myIssuesPath(membership.workspace.urlKey), { replace: true });
          refreshAccountAfterWrite(session.user.id);
        }}
      />
    );
  if (resolvingKey || (!account && !error)) return withStore(<AppStartup />);
  if (!account)
    return withStore(
      <WorkspaceBootShell sidebarLabel="Loading account navigation">
        {error ? <ErrorState retry={loadAccount} /> : <SkeletonRows count={9} />}
      </WorkspaceBootShell>
    );
  if (oauthPath) return withStore(<OAuthAuthorizePage account={account} />);
  if (connectPath) {
    if (location.pathname === "/connect/figma/callback") return withStore(<CompleteFigmaAuthView />);
    if (location.pathname === "/connect/figma/desktop-redirect") return withStore(<AuthDesktopRedirectFigma />);
    if (location.pathname === "/connect/sentry" || location.pathname === "/connect/sentry/callback") {
      return withStore(<CompleteSentryAuthView />);
    }
    return withStore(<CompleteOAuthView />);
  }
  if (route.kind === "workspace-onboarding" || account.workspaces.length === 0)
    return withStore(
      <Suspense
        fallback={
          <main className="main-panel">
            <SkeletonRows count={7} />
          </main>
        }
      >
        <WorkspaceOnboarding
          account={account}
          onCreate={addWorkspace}
          onBack={() => {
            const workspace =
              account.workspaces.find(
                (item) => item.workspace.urlKey === account.lastWorkspaceKey,
              )?.workspace ?? account.workspaces[0]?.workspace;
            navigateTo(
              workspace ? `/${encodeURIComponent(workspace.urlKey)}` : "/",
            );
          }}
          onLogout={signOut}
        />
      </Suspense>
    );
  if (route.kind === "welcome") {
    const workspace =
      data?.workspace ||
      account.workspaces.find(
        (item) => item.workspace.urlKey === route.workspaceSlug,
      )?.workspace;
    const viewer = data?.viewer || account.viewer;
    if (!workspace) {
      return withStore(
        <WorkspaceBootShell sidebarLabel="Loading welcome">
          {error ? <ErrorState retry={loadAccount} /> : <SkeletonRows count={7} />}
        </WorkspaceBootShell>
      );
    }
    return withStore(
      <Suspense
        fallback={
          <main className="main-panel">
            <SkeletonRows count={7} />
          </main>
        }
      >
        <WelcomeOnboarding
          account={account}
          workspace={workspace}
          viewer={viewer}
          onNavigateState={(step) =>
            navigateTo(welcomePath(workspace.urlKey), {
              replace: false,
              state: { onboardingStep: step },
            })
          }
          onComplete={() =>
            navigateTo(myIssuesPath(workspace.urlKey), { replace: true })
          }
        />
      </Suspense>
    );
  }
  const currentWorkspace = data && data.workspace.urlKey === requestedWorkspaceKey && data.viewer.id === account.viewer.id &&
    data.viewer.id === session.user.id && account.workspaces.some(({ workspace }) => workspace.id === data.workspace.id && workspace.urlKey === requestedWorkspaceKey);
  if (projectLoadFailed || surfaceLoadFailed) {
    const failure = projectLoadFailed
      ? <AppConnectionError title="Unable to load workspace" detail="The API did not return Flow data." retry={retryBootstrap} />
      : <ErrorState retry={retryBootstrap} />;
    return currentWorkspace ? withWorkspaceFrame(data, failure) : withStore(failure);
  }
  // A route that needs another snapshot of the loaded workspace keeps its frame
  // and navigation mounted while that snapshot loads; only another workspace or
  // viewer starts from the startup screen.
  const loadingInPlace = currentWorkspace
    ? withWorkspaceFrame(data, <>
      {workspaceSidebar(data, pageForRoute(route), true)}
      <main className="main-panel" aria-busy="true"><SkeletonRows /></main>
    </>)
    : undefined;
  if (projectRequestKey && !error && loadedBootstrapRequestKey.current !== projectRequestKey) return loadingInPlace ?? withStore(<AppStartup />);
  const reviewsLoading = (
    <main className="flow-framed-workspace reviews-workspace">
      <ReviewsLoading onOpenSidebar={() => setMobileSidebarOpen(true)} />
    </main>
  );
  if ((route.kind === 'reviews' || route.kind === 'review') && !error) {
    const workspace = account.workspaces.find(item => item.workspace.urlKey === requestedWorkspaceKey)?.workspace;
    if (workspace && (data?.workspace.id !== workspace.id || data.viewer.id !== account.viewer.id)) {
      return withStore(<WorkspaceBootShell><ReviewsLoading /></WorkspaceBootShell>);
    }
    if (workspace && data?.sync && data.sync.surface !== syncSurface) {
      return withWorkspaceFrame(data, <>{workspaceSidebar(data, 'reviews', true)}{reviewsLoading}</>);
    }
  }
  if (data?.sync && data.sync.surface !== syncSurface) return loadingInPlace ?? withStore(<AppStartup />);
  if (!data && !error && issuesRoute.current && issueRefresh?.locationKey === location.key && 'workspaceSlug' in route &&
      issueRefresh.view.workspace.urlKey === route.workspaceSlug && issueRefresh.view.viewer.id === session?.user.id &&
      account?.workspaces.some(({ workspace }) => workspace.id === issueRefresh.view.workspace.id)) {
    return withWorkspaceFrame(undefined, <>
      {workspaceSidebar(issueRefresh.view, pageForRoute(route), true)}
      {workspaceMain(workspaceIssuePage(issueRefresh.view), <TeamPagesLayout data={issueRefresh.view} onNavigate={navigateTo}><>
        {teamIssuePage(issueRefresh.view)}
      </></TeamPagesLayout>)}
    </>);
  }
  if (!data && !error && route.kind !== "issue" && (!previewIssue || previewIssue.isSummary)) return withStore(<AppStartup />);
  if (!data && bootstrapError === 'unavailable' && account.workspaces.some(({ workspace }) => workspace.urlKey === requestedWorkspaceKey)) {
    return withStore(<AppConnectionError title="Unable to load workspace" detail="The API did not return Flow data." retry={retryBootstrap} />);
  }
  if (!data)
    return withStore(
      <WorkspaceBootShell>
        {!error && previewIssue && !previewIssue.isSummary ? <Suspense fallback={<LoadingContainer loading label="Loading issue"/>}><IssueLoadingPreview issue={previewIssue} onBack={()=>navigateTo(workspaceIssuesPath(detailWorkspaceKey,'all'))}/></Suspense> : error ? (
          requestedWorkspaceKey ? (
            <OrganizationNotFound
              orgKey={requestedWorkspaceKey}
              onLogout={signOut}
            />
          ) : (
            <ErrorState retry={retryBootstrap} />
          )
        ) : <LoadingContainer loading label="Loading issue"/>}
      </WorkspaceBootShell>
    );
  const rememberResult = (type: SearchResourceType, id: string) => {
    void recordRecentResource(type, id).catch(() => undefined);
  };
  const openSearchResult = (result: SearchResult, views?: ReadonlyMap<string, SavedView>) => {
    if (result.type !== "project") rememberResult(result.type, result.id);
    const target = searchResultLink(data, result, views);
    const originPath = location.pathname + location.search;
    startTransition(() => {
      if (result.type === 'document') {
        const url = new URL(target, window.location.origin);
        const destination = parseAppRoute(url.pathname, url.search);
        if (destination.kind === 'document' && destination.workspaceSlug === data.workspace.urlKey) {
          const known = data.documents.find(document => document.id === result.id);
          setSearchDocument({ slug: destination.documentSlugId, workspaceId: data.workspace.id, viewerId: data.viewer.id, document: {
            id: result.id, title: result.title, icon: result.icon, color: result.color,
            issueId: known?.issueId, teamIds: known?.teamIds ?? [],
            projectIds: known?.projectIds ?? (result.parentType === 'project' && result.parentId ? [result.parentId] : []),
          } });
        }
      }
      navigateTo(target, { state: { returnTo: originPath, originPath } });
    });
  };
  const inSettings = route.kind === "settings" || route.kind === "new-team";
  const createFromMenu = (expanded = false) => {
    // Start the composer only once an editor has allowed the navigation.
    if (inSettings) return navigateTo(myIssuesPath(data.workspace.urlKey), { state: { settingsIssueExpanded: expanded } });
    commandIssue(undefined, expanded);
  };
  const commandDialogs = (
    <>
      <Suspense fallback={null}>
        {commandOpen && (
          <CommandMenu
            open={commandOpen}
            onOpenChange={changeCommandOpen}
            initialPage={commandPage}
            initialCustomerPicker={commandCustomerPicker}
            initialDocumentPicker={commandDocumentPicker}
            initialIssuePicker={commandIssuePicker}
            initialReleasePicker={commandReleasePicker}
            releaseHost={releasesAvailable(data) ? { navigate: navigateTo, createRelease: pipeline => { if (createOpen) setAboveIssue("release"); setReleaseComposer(pipeline); } } : undefined}
            onReleasesChanged={() => refreshBehindWrite(data.workspace.urlKey)}
            documentHost={{ reload: () => refreshBehindWrite(data.workspace.urlKey), navigate: navigateTo }}
            onCreateIssue={() => createFromMenu()}
            onCreateIssueFullscreen={() => createFromMenu(true)}
            onCreateLabel={() =>
              navigateTo(`${settingsPath(data.workspace.urlKey, "issue-labels")}?create=1`)
            }
            onCreateIssueTemplate={() =>
              navigateTo(newIssueTemplatePath(data.workspace.urlKey))
            }
            onCreateProject={() =>
              commandCreatePage(`${projectsPath(data.workspace.urlKey)}?create=1`)
            }
            onCreateProjectTemplate={() =>
              navigateTo(newProjectTemplatePath(data.workspace.urlKey))
            }
            onCreateView={() =>
              commandCreatePage(workspaceViewsNewPath(data.workspace.urlKey, "issues"))
            }
            onCreateInitiative={() =>
              commandCreatePage(`${initiativesPath(data.workspace.urlKey)}?create=1`)
            }
            onSearchWorkspace={() =>
              navigateTo(searchPath(data.workspace.urlKey))
            }
            onNavigateInbox={() => navigateTo(inboxPath(data.workspace.urlKey))}
            onNavigateMyIssues={() =>
              navigateTo(myIssuesPath(data.workspace.urlKey))
            }
            onNavigateProjects={() =>
              navigateTo(projectsPath(data.workspace.urlKey))
            }
            onNavigateRecentlyDeletedProjects={() => {
              const team = data.teams.find(item => !item.archivedAt) ?? data.teams[0]
              if (team) navigateTo(teamArchivePath(data.workspace.urlKey, team.key, "recently-deleted-projects"))
              else navigateTo(projectsPath(data.workspace.urlKey))
            }}
            onNavigateInitiatives={() =>
              navigateTo(initiativesPath(data.workspace.urlKey))
            }
            onNavigateViews={() =>
              navigateTo(workspaceViewsPath(data.workspace.urlKey))
            }
            onNavigateMembers={() =>
              navigateTo(membersPath(data.workspace.urlKey))
            }
            onNavigateSettings={() => navigateTo(settingsPath(data.workspace.urlKey, "preferences"))}
            onReportPerformance={() => {
              const url = new URL('https://github.com/leozhengliu-pixel/flow/issues/new');
              url.searchParams.set('title', translateTitle('Report performance problem'));
              url.searchParams.set('body', `${translateTitle('Browser:')} ${navigator.userAgent}\n\n${translateTitle('Describe the problem:')}\n`);
              window.open(url.toString(), '_blank', 'noopener,noreferrer');
            }}
            onCreateTeam={() => navigateTo(newTeamPath(data.workspace.urlKey))}
            onNavigateCustomers={() =>
              commandCreatePage(`${customersPath(data.workspace.urlKey)}?create=1`)
            }
            onGoToCustomers={data.viewerRole !== "guest" && workspaceFeatureEnabled(data.workspaceSettings.featureFlags, "customer-requests") ? () => navigateTo(customersPath(data.workspace.urlKey)) : undefined}
            onOpenCustomer={(customer) => navigateTo(customerPath(data.workspace.urlKey, customer))}
            onNavigateAgent={() => navigateTo(agentPath(data.workspace.urlKey))}
            onAskAgent={() => { if (route.kind !== "agent") { if (createOpen) setAboveIssue("agent"); setFloatingAgentOpen(true); } }}
            onAskAgentQuery={(question) => {
              if (route.kind === "agent") window.dispatchEvent(new CustomEvent(AGENT_PAGE_ASK_EVENT, { detail: { prompt: question } }));
              else { if (createOpen) setAboveIssue("agent"); setFloatingAgentRequest({ id: Date.now(), prompt: question }); setFloatingAgentOpen(true); }
            }}
            agentSessions={data.agentSessions}
            onOpenAgentSession={(session) => navigateTo(agentPath(data.workspace.urlKey, session.slugId))}
            onNavigateReviews={() => navigateTo(reviewsPath(data.workspace.urlKey))}
            onNavigatePulse={data.viewerRole !== "guest" && workspaceFeatureEnabled(data.workspaceSettings.featureFlags, "pulse") ? () => navigateTo(pulseSidebarPath(data.workspace.urlKey, pulseUnread.state.count)) : undefined}
            pulseToggle={data.viewerRole === "admin" || data.viewerRole === "owner" ? {
              enabled: workspaceFeatureEnabled(data.workspaceSettings.featureFlags, "pulse"),
              run: () => void togglePulseFeature(data.workspace.urlKey, !workspaceFeatureEnabled(data.workspaceSettings.featureFlags, "pulse"), data.workspaceSettings.featureSettings?.pulseWorkspaceSchedule),
            } : undefined}
            onOpenResult={openSearchResult}
            data={data}
            onUpdateIssue={updateIssueFromPage}
            onUpdateIssues={updateIssuesFromPage}
            onDeleteIssues={deleteIssuesFromPage}
            onCreateRelation={async (issueId, type, relatedIssueId) => {
              await run(() => createRelation(issueId, type, relatedIssueId), "Could not add relation");
              refreshAfterConfirmedWrite(() => refreshActivity(issueId, { relatedIssueId }));
            }}
            onCreateIssueWith={commandIssue}
          />
        )}
      </Suspense>
      <Suspense fallback={null}>
        {releaseComposer && (
          <ReleaseEditorDialog
            data={data}
            pipeline={releaseComposer}
            onClose={() => setReleaseComposer(undefined)}
            onSaved={() => { setReleaseComposer(undefined); return refreshBehindWrite(data.workspace.urlKey); }}
            onOpenRelease={(release) => navigateTo(releasePath(data.workspace.urlKey, releaseComposer.slugId, release.slugId))}
          />
        )}
      </Suspense>
    </>
  );
  const floatingChat = (page?: ReturnType<typeof pageForRoute>) => (
    floatingAgentOpen !== undefined && <AgentChatPanel
      data={data}
      onCreateSkill={() => { setFloatingAgentOpen(false); navigateTo(newAgentSkillPath(data.workspace.urlKey)) }}
      // The page's issue rides along; a request from an issue shown elsewhere (a peek, the inbox) brings its own.
      issues={(() => {
        const issue = floatingAgentRequest?.issueId ? floatingAgentIssue : selectedIssue;
        return issue ? [issueToExplorerRow(issue, data.workspace.urlKey, data.issues, data)] : [];
      })()}
      key={`${data.workspace.id}:${data.viewer.id}:${floatingAgentSession ? `session-${floatingAgentSession.id}` : floatingAgentRequest?.id ?? "floating"}`}
      initialSession={floatingAgentSession}
      initialPrompt={floatingAgentRequest?.prompt}
      initialQuote={floatingAgentRequest?.quote}
      initialMentions={floatingAgentRequest?.mentions}
      autoSubmit={Boolean(floatingAgentRequest?.prompt)}
      onAutoSubmit={() => setFloatingAgentRequest(current => current && current === floatingAgentRequest ? { ...current, prompt: undefined } : current)}
      pageContext={
        // Issues ride along through `issues`; projects, initiatives and documents attach as the page entity.
        page === "project-detail" && selectedProject
          ? { type: "project", id: selectedProject.id, label: selectedProject.name }
          : page === "initiative-detail" && selectedInitiative
            ? { type: "initiative", id: selectedInitiative.id, label: selectedInitiative.name }
            : page === "document-detail" && selectedDocument
              ? { type: "document", id: selectedDocument.id, label: selectedDocument.title || "Untitled" }
              : undefined
      }
      open={floatingAgentOpen}
      focusComposer={createOpen && aboveIssue === "agent"}
      onSessionChange={(next) => setClosedAgentSessionIds((current) => new Set(current).add(next.id))}
      onSessionDeleted={removeAgentSession}
      onSessionRestored={restoreAgentSessionInUi}
      onClose={() => { setFloatingAgentOpen(false); setFloatingAgentRequest(undefined); }}
      // Escape hides the chat with its draft, like the Agent button; only the X discards (and asks first).
      onHide={() => setFloatingAgentOpen(false)}
      onOpenFullPage={(session) => { setFloatingAgentOpen(false); navigateTo(agentPath(data.workspace.urlKey, session?.slugId)) }}
    />
  );
  if (inSettings) {
    // Create a new team is a settings page: it renders inside the settings layout with Teams highlighted.
    const settingsRoute: Extract<AppRoute, { kind: "settings" }> = route.kind === "new-team" ? { kind: "settings", workspaceSlug: route.workspaceSlug, page: "teams" } : route;
    const teamsReturn = navigationReturnPath(location.state, data.workspace.urlKey, settingsPath(data.workspace.urlKey, "teams"));
    const teamCreateSearch = new URLSearchParams(location.search);
    return withStore(
      <PeopleProvider users={data.users} viewerId={data.viewer.id} workspaceName={data.workspace.name} workspaceKey={data.workspace.urlKey} members={data.members} teams={data.teams} teamMembers={data.teamMembers} projects={data.projects} documents={data.documents} teamSettings={data.teamSettings}>
      <Suspense
        fallback={
          <WorkspaceBootShell>
            <SkeletonRows count={9} />
          </WorkspaceBootShell>
        }
      >
        <SettingsPage
          data={data}
          snapshotPending={snapshotUnconfirmed}
          page={settingsRoute.page}
          notificationChannel={settingsRoute.notificationChannel}
          onNavigateNotification={channel => navigateTo(`${settingsPath(data.workspace.urlKey,'notifications')}${channel ? `/${channel}` : ''}`)}
          apiKeyMode={settingsRoute.apiKeyMode}
          apiKeyId={settingsRoute.apiKeyId}
          signingKeyMode={settingsRoute.signingKeyMode}
          teamKey={settingsRoute.teamKey}
          teamSection={settingsRoute.teamSection}
          teamSubPath={settingsRoute.teamSubPath}
          releasePipelineMode={settingsRoute.releasePipelineMode}
          apiView={settingsRoute.apiView}
          usageView={settingsRoute.usageView}
          onOpenUsageView={(view) => navigateTo(usageSettingsPath(data.workspace.urlKey, view))}
          workspaceView={settingsRoute.workspaceView}
          accountView={settingsRoute.accountView}
          webhookId={settingsRoute.webhookId}
          releasePipelineSlug={settingsRoute.releasePipelineSlug}
          integrationProvider={settingsRoute.integrationProvider}
          integrationSlug={settingsRoute.integrationSlug}
          jiraSyncMode={settingsRoute.jiraSyncMode}
          jiraProjectId={settingsRoute.jiraProjectId}
          asksIntegrationId={settingsRoute.asksIntegrationId}
          asksEmailIntakeMode={settingsRoute.asksEmailIntakeMode}
          asksEmailIntakeId={settingsRoute.asksEmailIntakeId}
          onOpenAsksSlack={(integrationId) =>
            navigateTo(asksSlackSettingsPath(data.workspace.urlKey, integrationId))
          }
          onOpenAsksEmailIntake={(addressId) =>
            navigateTo(addressId ? `${settingsPath(data.workspace.urlKey, 'asks')}/email-intake/${encodeURIComponent(addressId)}` : newAsksEmailIntakePath(data.workspace.urlKey))
          }
          onOpenCodingTools={() =>
            navigateTo(`${settingsPath(data.workspace.urlKey, 'code-and-reviews')}/coding-tools`)
          }
          onOpenWelcomeMessage={() =>
            navigateTo(`${settingsPath(data.workspace.urlKey, 'workspace')}/welcome-message`)
          }
          identityProviderId={settingsRoute.identityProviderId}
          applicationId={settingsRoute.applicationId}
          applicationMode={settingsRoute.applicationMode}
          issueTemplateMode={settingsRoute.issueTemplateMode}
          issueTemplateId={settingsRoute.issueTemplateId}
          projectTemplateMode={settingsRoute.projectTemplateMode}
          projectTemplateId={settingsRoute.projectTemplateId}
          agentSkillMode={settingsRoute.agentSkillMode}
          agentSkillId={settingsRoute.agentSkillId}
          onBack={() =>
            navigateTo(
              navigationReturnPath(location.state, data.workspace.urlKey, settingsRoute.releasePipelineMode
                ? releasePipelinesPath(data.workspace.urlKey)
                : settingsRoute.agentSkillMode
                  ? agentPath(data.workspace.urlKey)
                  : myIssuesPath(data.workspace.urlKey)),
            )
          }
          onNavigate={(page, teamKey, teamSection, teamSubPath) =>
            navigateTo(
              settingsPath(data.workspace.urlKey, page, teamKey, teamSection, teamSubPath),
            )
          }
          onCreateAPIKey={() =>
            navigateTo(newAPIKeyPath(data.workspace.urlKey))
          }
          onCreateSigningKey={() =>
            navigateTo(newSigningKeyPath(data.workspace.urlKey))
          }
          onOpenAPIKey={(key) =>
            navigateTo(apiKeyPath(data.workspace.urlKey, key.id))
          }
          onEditAPIKey={(key) =>
            navigateTo(apiKeyEditPath(data.workspace.urlKey, key.id))
          }
          onLogout={signOut}
          onNavigateAgent={() => navigateTo(agentPath(data.workspace.urlKey))}
          onOpenAgentHistory={() =>
            navigateTo(`${agentPath(data.workspace.urlKey)}?history=1`)
          }
          onCreateReleasePipeline={() =>
            navigateTo(newReleasePipelinePath(data.workspace.urlKey))
          }
          onOpenReleasePipeline={(pipeline) => startTransition(() => {
            setData(current => current?.workspace.id === data.workspace.id && current.viewer.id === data.viewer.id && !current.releasePipelines.some(item => item.id === pipeline.id)
              ? { ...current, releasePipelines: [pipeline, ...current.releasePipelines] } : current);
            navigateTo(
              releasePipelineSettingsPath(
                data.workspace.urlKey,
                pipeline.slugId || pipeline.id,
              ),
            );
          })}
          onOpenIntegration={(provider) =>
            navigateTo(integrationSettingsPath(data.workspace.urlKey, provider))
          }
          onOpenJiraSyncNew={() =>
            navigateTo(jiraSyncNewPath(data.workspace.urlKey))
          }
          onOpenJiraSyncEdit={(jiraProjectId) =>
            navigateTo(jiraSyncEditPath(data.workspace.urlKey, jiraProjectId))
          }
          onCreateIssueTemplate={(form) =>
            navigateTo(newIssueTemplatePath(data.workspace.urlKey, form))
          }
          onOpenIssueTemplate={(template) =>
            navigateTo(
              issueTemplateEditPath(data.workspace.urlKey, template.id),
            )
          }
          onDuplicateIssueTemplate={(template) =>
            navigateTo(
              `${newIssueTemplatePath(data.workspace.urlKey, template.templateType === "customForm")}?duplicate=${encodeURIComponent(template.id)}`,
            )
          }
          onCreateProjectTemplate={() =>
            navigateTo(newProjectTemplatePath(data.workspace.urlKey))
          }
          onOpenProjectTemplate={(template) =>
            navigateTo(
              projectTemplateEditPath(data.workspace.urlKey, template.id),
            )
          }
          onDuplicateProjectTemplate={(template) =>
            navigateTo(
              `${newProjectTemplatePath(data.workspace.urlKey)}?duplicate=${encodeURIComponent(template.id)}`,
            )
          }
          onCreateTeam={() => navigateTo(newTeamPath(data.workspace.urlKey))}
          teamCreate={route.kind === "new-team" ? {
            parentTeamId: teamCreateSearch.get("parentTeamId") ?? undefined,
            initialName: typeof (location.state as { initialTeamName?: unknown } | null)?.initialTeamName === "string" ? (location.state as { initialTeamName: string }).initialTeamName : undefined,
            onBack: () => navigateTo(teamsReturn),
            onCreate: addTeam,
            onCreated: (key) => navigateTo(teamsReturn.includes("/settings") ? settingsPath(data.workspace.urlKey, "team", key) : teamHomePath(data.workspace.urlKey, key)),
          } : undefined}
          onWorkspaceUpdate={changeWorkspace}
          onWorkspaceDelete={removeWorkspace}
          onSettingsUpdate={updateWorkspaceSettings}
          onReload={async () => {
            // Settings edit metadata; label, state and team copies on loaded
            // issues are re-synced from it. Team settings (workflow states,
            // key, members) can rewrite or reveal that team's issues too.
            // The save is confirmed before this runs: refresh behind it (refreshBehindWrite).
            const team = settingsRoute.teamKey ? data.teams.find((item) => item.key.toLowerCase() === settingsRoute.teamKey!.toLowerCase()) : undefined;
            refreshAfterConfirmedWrite(() => refreshWorkspace(data.workspace.urlKey, team ? teamIssueScope(team.id) : undefined));
          }}
        />
      </Suspense>
      {issueComposer}
      {commandDialogs}
      <Suspense key="floating-chat" fallback={null}>{floatingChat()}</Suspense>
      </PeopleProvider>
    );
  }
  const workspaceValid = routeBelongsToWorkspace(route, data.workspace.urlKey);
  const routeTeamKey = "teamKey" in route ? route.teamKey : undefined;
  // The reference app opens a triage issue at /issue/KEY-n and keeps the triage list beside it: an issue entered
  // from a team's Triage page (its navigation origin) renders inside that page.
  const triageReturnRoute = route.kind === "issue" ? triageOrigin(location.state, data.workspace.urlKey) : undefined;
  const triageIssueTeam = triageReturnRoute
    ? data.teams.find((team) => team.key.toLowerCase() === triageReturnRoute.teamKey.toLowerCase() && data.teamSettings?.[team.id]?.triageEnabled)
    : undefined;
  const teamPagesTeamKey =
    "teamKey" in route && isTeamPagesRoute(route.kind)
      ? route.teamKey
      : triageIssueTeam?.key;
  const triagePageTeam = triageIssueTeam ?? (route.kind === "team-triage" ? data.teams.find((team) => team.key.toLowerCase() === route.teamKey.toLowerCase()) : undefined);
  const teamValid =
    !routeTeamKey ||
    data.teams.some(
      (team) => team.key.toLowerCase() === routeTeamKey.toLowerCase(),
    );
  const routeScopeValid = workspaceValid && teamValid;
  const page = routeScopeValid ? pageForRoute(route) : "not-found";
  const issuePane = page === "issue-detail" ? issueDetailPane({
    selectedIssue,
    previewIssue,
    accessPending: detailAccessPending === data.workspace.urlKey,
    issueContextLoading,
    missingIssueRecord,
    contextReady: issueContextKey.current === `${data.workspace.urlKey}:${recordIdentifier}`,
  }) : undefined;
  const featureFlags = data.workspaceSettings.featureFlags;
  const loopsEnabled = workspaceFeatureEnabled(featureFlags, "loops");
  const customerRequestsEnabled = workspaceFeatureEnabled(
    featureFlags,
    "customer-requests",
  );
  const asksEnabled = workspaceFeatureEnabled(featureFlags, "asks");
  const toolbarAgentIssues = toolbarAgentSession
    ? toolbarAgentSession.issueIds
        .map((id) => linkedAgentIssues.get(id))
        .filter((issue): issue is Issue => Boolean(issue))
        .map((issue) =>
          issueToExplorerRow(issue, data.workspace.urlKey, data.issues, data),
        )
    : [];
  /** Paged inbox: the opened notification's full issue and history. */
  const loadInboxIssueContext = async (issueId: string) => {
    const workspace = data.workspace.urlKey, viewerId = data.viewer.id;
    const context = await fetchIssueRecordContext(issueId);
    setData(current => current?.workspace.id === data.workspace.id && current.workspace.urlKey === workspace && current.viewer.id === viewerId ? {
      ...current,
      issues: mergeIssueRecords(current.issues, [context.issue, ...context.relatedIssues]),
      comments: { ...current.comments, [context.issue.id]: context.comments },
      activities: { ...current.activities, [context.issue.id]: context.activities },
      issueHistoryCursors: { ...current.issueHistoryCursors, [context.issue.id]: { commentsCursor: context.commentsCursor, activitiesCursor: context.activitiesCursor } },
    } : current);
  };
  /** The issue page body (access check, preview, editor, loading, not found); Triage shows it beside its list. */
  const renderIssuePane = (inTriage: boolean) => {
    const IssuePanel = inTriage ? TriageIssuePanel : MainIssuePanel;
    return <>
        {issuePane === "checking-access" && <IssuePanel><LoadingContainer loading label="Checking issue access"/></IssuePanel>}
        {issuePane === "preview" && previewIssue && (
          <Suspense fallback={<IssuePanel><LoadingContainer loading label="Loading issue"/></IssuePanel>}>
            <IssuePanel>
              <IssueLoadingPreview issue={previewIssue} onBack={()=>navigateTo(workspaceIssuesPath(data.workspace.urlKey,'all'))}/>
            </IssuePanel>
          </Suspense>
        )}
        {issuePane === "editor" && selectedIssue && !selectedIssue.isSummary && (
          <IssuePanel>
            <IssueDetails
              key={selectedIssue.id}
              issue={selectedIssue}
              data={data}
              full
              triageView={inTriage}
              {...historyProps}
              returnPath={issueListContextPath(location.state, data.workspace.urlKey)}
              navigationTrail={navigationTrail(location.state, data.workspace.urlKey)}
              breadcrumbsCleared={navigationAncestorJump(location.state)}
              navigationIssueIds={issueSequenceIDs(location.state)}
              navigationCursor={issueNavigationCursor(location.state)}
              workspacePresence={realtime.presence}
              issueOptionsActions={selectedIssueOptionsActions}
              presence={realtime.presence.filter(
                (item) =>
                  item.issueId === selectedIssue.id &&
                  item.clientId !== realtime.clientId,
              )}
              onClose={reason =>
                navigateTo(
                  issueReturnPath(location.state, data.workspace.urlKey, selectedIssue),
                  { replace: reason === "removed" },
                )
              }
              onNavigateRoot={() =>
                navigateTo(issueReturnPath(location.state, data.workspace.urlKey, selectedIssue))
              }
              onNavigateIssue={(issue, options) => openIssue(issue, options?.ids, options?.cursor, options?.sibling, options?.ancestor)}
              titlePending={visibleEdits?.some(edit => edit.issueId === selectedIssue.id && edit.input.title !== undefined)}
              onUpdate={updateSelected}
              onIssueUpdated={replaceIssue}
              onIssueAccessLost={fullAccess.lost}
              onDelete={removeSelected}
              onCreateSubIssue={addSubIssue}
              onCreateProject={addIssueProject}
              onCreateProjectMilestone={addProjectMilestone}
              onCreateLabel={addIssueLabel}
              onReactIssue={reactIssue}
              onComment={addComment}
              onEditComment={editComment}
              onDeleteComment={removeComment}
              onReactComment={reactComment}
              onResolveComment={resolveSelectedComment}
              onRelation={addRelation}
              onDeleteRelation={removeRelation}
              onUpload={addAttachment}
              onDeleteAttachment={removeAttachment}
            />
          </IssuePanel>
        )}
        {routeScopeValid && issuePane === "loading" && <IssuePanel><LoadingContainer loading label="Loading issue"/></IssuePanel>}
        {routeScopeValid && issuePane === "not-found" && (
          <RouteNotFound
            onOpenSidebar={() => setMobileSidebarOpen(true)}
            title="Issue not found"
            description="This issue does not exist or is no longer available."
          />
        )}
    </>;
  };
  const openIssue = (issue: Issue, sequence?: string[], cursor?: IssueNavigationCursor, sibling = false, ancestor = false) => {
    const { id: workspaceId, urlKey: workspaceKey } = data.workspace;
    const viewerId = data.viewer.id;
    const retained = Boolean(localCheckpointRef.current && localSliceScope(data));
    issueVisit.current?.abort();
    issueVisit.current = viewerId === sessionViewerRef.current && (retained || issue.isSummary || issue.needsDetailRefresh)
      ? preloadIssueVisit(issue, { viewerId, workspaceId, workspaceKey }, retained, syncClient, record => noteIssueReply(record, data)) : undefined;
    if (!retained) rememberResult("issue", issue.id);
    // Install the selected summary in the same transition as its route.
    // Updating it first would render the list we are about to leave again.
    startTransition(() => {
      if (data.issueCollectionPaged) setData(current => current?.workspace.id === workspaceId && current.viewer.id === viewerId && syncScopeMatches(current, syncClient)
        ? { ...current, issues: [issue, ...current.issues.filter(item => item.id !== issue.id)].slice(0, 2000) } : current);
      navigateTo(issuePath(workspaceKey, issue), {
        state: sequence || sibling || ancestor ? { issueSequence: sequence?.slice(0, 1000), issueNavigation: cursor, issueSibling: sibling, issueAncestor: ancestor || undefined } : undefined,
      });
    });
  };
  const openProject = (project: Project, tab: "overview" | "issues" = "overview") => startTransition(() => {
    setData(current => current ? { ...current, projects: [project, ...current.projects.filter(item => item.id !== project.id)] } : current);
    navigateTo(projectPath(data.workspace.urlKey, project, tab));
  });
  const openProjectIssues = (project: Project) => openProject(project, "issues");
  const openInitiative = (
    initiative: Initiative,
    tab: import("@/lib/app-routes").InitiativeRouteTab = "overview",
  ) => {
    rememberResult("initiative", initiative.id);
    navigateTo(initiativePath(data.workspace.urlKey, initiative, tab));
  };
  const pendingProjectDocument = projectDocumentDraft?.locationKey === location.key && projectDocumentDraft.workspaceId === data.workspace.id &&
    projectDocumentDraft.viewerId === data.viewer.id && selectedProject && projectDocumentDraft.document.projectIds.includes(selectedProject.id)
    ? projectDocumentDraft : undefined;
  const documentReturnPath = page === 'document-detail' ? navigationReturnPath(location.state, data.workspace.urlKey, '') : '';
  const documentOrigin = page === 'document-detail' ? navigationLabel(documentReturnPath, data) : undefined;
  const documentPlaceholder = (document: DocumentBreadcrumbRecord) => (
    <DocumentPagePlaceholder data={data} document={document} origin={documentOrigin}
      onOpenSidebar={() => setMobileSidebarOpen(true)}
      onBack={() => navigateTo(documentReturnPath || documentsRedirectPath(data))}/>
  );
  const openCycle = (cycle: Cycle) =>
    cycleTeam &&
    navigateTo(cyclePath(data.workspace.urlKey, cycleTeam.key, cycle));
  const projectTeamKey =
    "teamKey" in route &&
    [
      "team-projects",
      "team-projects-new-view",
      "team-projects-saved-view",
    ].includes(route.kind)
      ? route.teamKey
      : undefined;
  const projectTeam = projectTeamKey
    ? data.teams.find(
        (team) => team.key.toLowerCase() === projectTeamKey.toLowerCase(),
      )
    : undefined;
  const scopedProjectSavedViews = projectSavedViews.filter((view) =>
    projectTeam
      ? view.scope === "team" && view.teamId === projectTeam.id
      : view.scope !== "team",
  );
  const isProjectsSavedRoute =
    route.kind === "projects-saved-view" ||
    route.kind === "team-projects-saved-view";
  const isViewsRoute =
    route.kind === "workspace-views" ||
    route.kind === "workspace-views-new" ||
    route.kind === "team-views" ||
    route.kind === "team-views-new";
  const viewsTeam =
    isViewsRoute && "teamKey" in route
      ? data.teams.find(
          (team) => team.key.toLowerCase() === route.teamKey.toLowerCase(),
        )
      : undefined;
  const viewsScope =
    isViewsRoute && viewsTeam
      ? { kind: "team" as const, team: viewsTeam }
      : { kind: "workspace" as const };
  const viewsResource = isViewsRoute ? route.resource : "issues";
  const directoryViews = availableSavedViews.filter(
    (view) =>
      (view.resource ?? "issues") === viewsResource &&
      !view.projectId &&
      (viewsTeam
        ? view.scope === "team" && view.teamId === viewsTeam.id
        : view.scope === "personal" || view.scope === "workspace"),
  );
  const duplicateSavedView = availableSavedViews.find(
    (view) => view.id === new URLSearchParams(location.search).get("duplicate"),
  );
  const savedIssuePathFor = (view: SavedView) => {
    const project = view.projectId
      ? data.projects.find((item) => item.id === view.projectId)
      : undefined;
    return project
      ? projectSavedViewPath(
          data.workspace.urlKey,
          project.slugId,
          savedViewPathId(view),
        )
      : workspaceSavedViewPath(data.workspace.urlKey, savedViewPathId(view));
  };
  const savedProjectPathFor = (view: SavedView) => {
    return projectsSavedViewPath(data.workspace.urlKey, savedViewPathId(view));
  };
  const savedIssueEditPathFor = (view: SavedView) => {
    const project = view.projectId
      ? data.projects.find((item) => item.id === view.projectId)
      : undefined;
    return project
      ? projectSavedViewEditPath(
          data.workspace.urlKey,
          project.slugId,
          savedViewPathId(view),
        )
      : workspaceSavedViewEditPath(
          data.workspace.urlKey,
          savedViewPathId(view),
        );
  };
  const savedProjectEditPathFor = (view: SavedView) => {
    return projectsSavedViewEditPath(
      data.workspace.urlKey,
      savedViewPathId(view),
    );
  };
  const selectedSavedViewTeam =
    selectedSavedView?.scope === "team" && selectedSavedView.teamId
      ? data.teams.find((team) => team.id === selectedSavedView.teamId)
      : undefined;
  const selectedSavedViewScope = selectedSavedViewTeam
    ? { kind: "team" as const, team: selectedSavedViewTeam }
    : { kind: "workspace" as const };
  const selectedSavedViewList = selectedSavedViewTeam
    ? issueSavedViews.filter(
        (view) =>
          view.scope === "team" && view.teamId === selectedSavedViewTeam.id,
      )
    : issueSavedViews.filter((view) => view.scope !== "team");
  return withWorkspaceFrame(data, <>
      {workspaceSidebar(data, page)}
      {error ? (
        <main className="main-panel">
          <ErrorState retry={retryBootstrap} />
        </main>
      ) : workspaceMain(routeScopeValid && workspaceIssuePage(data, openIssue),
        <TeamPagesLayout
          data={data}
          teamKey={teamPagesTeamKey}
          onNavigate={navigateTo}
        ><>
        {page === 'team-issues' && teamIssuePage(data, openIssue)}
        {page === "search" && route.kind === "search" && (
          <WorkspaceSearchPage
            onOpenSidebar={() => setMobileSidebarOpen(true)}
            onOpenResult={openSearchResult}
            getResultHref={(result, views) => searchResultLink(data, result, views)}
            users={data.users}
            fiscalMonthName={data.workspaceSettings.fiscalMonth ?? 'January'}
            teams={data.teams}
          />
        )}
        {page === "team-overview" &&
          (route.kind === "team-overview" ||
            route.kind === "team-documents" ||
            (route.kind === "team-loops" && loopsEnabled) ||
            route.kind === "team-members") && (
            <TeamOverviewPage
              data={data}
              membersPending={loadedProjectListProjection(data.viewer.id, data.workspace.urlKey, loadedBootstrapRequestKey.current)}
              onLoopsReload={changed => reloadLoops(data.workspace.urlKey, data.viewer.id, changed)}
              team={data.teams.find(
                (team) =>
                  team.key.toLowerCase() === route.teamKey.toLowerCase(),
              )!}
              view={
                route.kind === "team-documents"
                  ? "documents"
                  : route.kind === "team-loops"
                    ? "loops"
                    : route.kind === "team-members"
                      ? "members"
                      : "overview"
              }
              onNavigate={navigateTo}
              onOpenSidebar={() => setMobileSidebarOpen(true)}
              onDocumentCreated={(document) => setData(current =>
                current?.workspace.id === data.workspace.id && current.viewer.id === data.viewer.id
                  ? withCreatedDocument(current, document)
                  : current)}
              onReload={() => refreshBehindWrite(data.workspace.urlKey)}
              onMembershipReload={() => refreshMembershipBehindWrite(data.workspace.urlKey, route.teamKey)}
              onTeamSaved={(saved) => setData(current => current?.workspace.id === data.workspace.id && current.viewer.id === data.viewer.id
                ? { ...current, teams: current.teams.map(item => item.id === saved.id ? saved : item) } : current)}
              onTeamSettingsSaved={(saved) => setData(current => current?.workspace.id === data.workspace.id && current.viewer.id === data.viewer.id
                ? { ...current, teamSettings: { ...current.teamSettings, [saved.teamId]: saved } } : current)}
              onMembershipSaved={applyTeamMembership}
            />
          )}
        {(page === "loops" || (page === "team-overview" && route.kind === "team-loops")) && !loopsEnabled && (
          <RouteNotFound
            onOpenSidebar={() => setMobileSidebarOpen(true)}
            title="Loops is unavailable"
            description="This feature is turned off for the workspace."
          />
        )}
        {(
          route.kind === "diary" ||
          route.kind === "meeting" ||
          route.kind === "meetings" ||
          route.kind === "automations" ||
          route.kind === "automation-new" ||
          route.kind === "automation-detail" ||
          route.kind === "automation-runs" ||
          route.kind === "team-triage" ||
          Boolean(triageIssueTeam) ||
          route.kind === "team-updates" ||
          route.kind === "team-update" ||
          route.kind === "team-resources" ||
          route.kind === "team-links" ||
          route.kind === "release-note" ||
          (route.kind === "label" && route.resourceType !== "issue")
        ) && (
          <WorkspaceSecondaryPage
            data={data}
            kind={
              triageIssueTeam
                ? "team-triage"
                : route.kind === "automation-detail"
                ? "automation-detail"
                : route.kind === "automation-runs"
                  ? "automation-runs"
                  : route.kind as WorkspaceSecondaryKind
            }
            meetingId={route.kind === "meeting" ? route.meetingId : undefined}
            team={
              triageIssueTeam ?? ("teamKey" in route && route.teamKey
                ? data.teams.find(
                    (team) =>
                      team.key.toLowerCase() === route.teamKey?.toLowerCase(),
                  )
                : undefined)
            }
            triageSelectedIdentifier={triageIssueTeam && route.kind === "issue" ? route.identifier : undefined}
            triageDetail={triageIssueTeam ? renderIssuePane(true) : undefined}
            onTriageSelect={(issue, { replace, sequence }) => {
              const triageTeam = triagePageTeam;
              if (!triageTeam) return;
              const triagePath = teamTriagePath(data.workspace.urlKey, triageTeam.key);
              if (!issue) {
                navigateTo(triagePath, { replace });
                return;
              }
              if (data.issueCollectionPaged) setData(current => current ? { ...current, issues: mergeIssueRecords(current.issues, [issue]) } : current);
              navigateTo(issuePath(data.workspace.urlKey, issue), { replace, state: { returnTo: triagePath, issueSequence: sequence.slice(0, 1000) } });
            }}
            workflowId={
              route.kind === "automation-detail" ||
              route.kind === "automation-runs"
                ? route.automationId
                : undefined
            }
            workflowRunId={
              route.kind === "automation-runs" ? route.runId : undefined
            }
            editing={route.kind === "automation-detail" ? route.editing : undefined}
            groupId={route.kind === "label" ? route.groupId : undefined}
            resourceId={route.kind === "label" ? route.resourceId : undefined}
            resourceName={route.kind === "label" ? route.resourceName : undefined}
            resourceType={route.kind === "label" ? route.resourceType : undefined}
            releaseNote={
              route.kind === "release-note"
                ? data.releaseNotes.find(
                    (item) => item.id === route.releaseNoteId,
                  )
                : undefined
            }
            onNavigate={navigateTo}
            onReload={async (issue) => {
              // Triage hands back the issue it settled; the other pages
              // (automations, diary, meetings, updates, labels) edit metadata.
              if (issue) replaceIssue(issue);
              else await refreshBehindWrite(data.workspace.urlKey);
            }}
            onCreateIssue={() => {
              const triageTeam = triagePageTeam;
              // "Create triage issue" files the issue in this team's triage status.
              const stateId = triageTeam ? teamWorkflowStateOfType(data, triageTeam.id, "backlog")?.id : undefined;
              openCreateIssue(triageTeam ? { teamId: triageTeam.id, stateId } : undefined);
            }}
          />
        )}
        {page === "analytics" && route.kind === "analytics" && (
          <AnalyticsDashboardPage />
        )}
        {page === "analytics" && route.kind === "dashboards" && (
          <main className="main-panel">
            <DashboardsPage
              dashboardId={route.dashboardId}
              creating={route.creating}
              widgetId={route.widgetId}
              data={data}
              dashboardsHref={
                route.teamKey
                  ? teamDashboardsPath(data.workspace.urlKey, route.teamKey)
                  : dashboardsPath(data.workspace.urlKey)
              }
              resourceHref={(resource) =>
                route.teamKey
                  ? teamViewsPath(data.workspace.urlKey, route.teamKey, resource)
                  : workspaceViewsPath(data.workspace.urlKey, resource)
              }
              onOpenResource={(resource) =>
                navigateTo(
                  route.teamKey
                    ? teamViewsPath(data.workspace.urlKey, route.teamKey, resource)
                    : workspaceViewsPath(data.workspace.urlKey, resource),
                )
              }
              onNavigate={(dashboardId) =>
                navigateTo(
                  dashboardId
                    ? dashboardsPath(data.workspace.urlKey, dashboardId)
                    : route.teamKey
                      ? teamDashboardsPath(data.workspace.urlKey, route.teamKey)
                      : dashboardsPath(data.workspace.urlKey),
                )
              }
              onOpenSidebar={() => setMobileSidebarOpen(true)}
              onOpenCreate={() =>
                navigateTo(
                  route.teamKey
                    ? teamDashboardsNewPath(
                        data.workspace.urlKey,
                        route.teamKey,
                      )
                    : dashboardsNewPath(data.workspace.urlKey),
                )
              }
              onExploreIssues={(filters) =>
                navigateTo(
                  `${workspaceIssuesPath(data.workspace.urlKey, "all")}?insightFilter=${encodeURIComponent(JSON.stringify(filters))}`,
                )
              }
              onOpenWidget={(dashboardId, widgetId) =>
                navigateTo(
                  dashboardWidgetPath(
                    data.workspace.urlKey,
                    dashboardId,
                    widgetId,
                  ),
                )
              }
              teamKey={route.teamKey}
            />
          </main>
        )}
        {page === "agent" && route.kind === "agent" && (
          <AgentPage
            key={`${data.workspace.id}:${data.viewer.id}`}
            chatSlug={route.chatSlug}
            data={data}
            onNavigate={navigateTo}
            onOpenSidebar={() => setMobileSidebarOpen(true)}
            onMessageFeedback={(next, messageId) => setData(current => current?.workspace.id === data.workspace.id && current.viewer.id === data.viewer.id
                ? { ...current, agentSessions: current.agentSessions.map(item => item.id === next.id ? mergeAgentSession(item, next, messageId) : item) }
                : current)}
            onSessionChange={(id, session) =>
              setData(current => current?.workspace.id === data.workspace.id && current.viewer.id === data.viewer.id
                ? withAgentSession(current, id, session && mergeAgentSession(current.agentSessions?.find(item => item.id === id), session))
                : current)
            }
          />
        )}
        {page === "coding-session" && route.kind === "coding-session" && (
          <CodingSessionPage
            data={data}
            sessionId={route.sessionId}
            onNavigate={navigateTo}
            onOpenSidebar={() => setMobileSidebarOpen(true)}
          />
        )}
        {page === "loops" &&
          loopsEnabled &&
          (route.kind === "loops" || route.kind === "loop-editor" || route.kind === "loop" || route.kind === "loop-run") && (
            <LoopsPage
              data={data}
              draftId={route.kind === "loop-editor" ? route.draftId : undefined}
              pendingCreateId={route.kind === "loop-editor" ? route.pendingCreateId : undefined}
              teamKey={route.kind === "loop-editor" ? route.teamKey : undefined}
              loopId={route.kind === "loop-editor" || route.kind === "loop" || route.kind === "loop-run" ? (findLoopByRef(data.loops, route.loopId)?.id ?? route.loopId) : undefined}
              loopsView={route.kind === "loops" ? route.view : undefined}
              runId={route.kind === "loop-run" ? route.runId : undefined}
              mode={route.kind === "loop-editor" ? "edit" : route.kind === "loop" ? "detail" : route.kind === "loop-run" ? "runs" : "list"}
              editing={route.kind === "loop-editor"}
              onOpenSidebar={() => setMobileSidebarOpen(true)}
              onNavigate={path => navigateTo(route.kind === 'loop-editor' && path === loopsPath(data.workspace.urlKey) ? navigationReturnPath(location.state, data.workspace.urlKey, path) : path)}
              onReload={changed => reloadLoops(data.workspace.urlKey, data.viewer.id, changed)}
            />
          )}
        {page === "reviews" &&
          (route.kind === "reviews" || route.kind === "review") &&
          (loadedBootstrapRequestKey.current !== bootstrapRequestKey(data.viewer.id, data.workspace.urlKey) ? reviewsLoading : (
            <Suspense fallback={reviewsLoading}>
              <ReviewsPage
                data={data}
                view={route.kind === "reviews" ? route.view : reviewsOriginView(location.state, data.workspace.urlKey)}
                returnPath={navigationReturnPath(location.state, data.workspace.urlKey, reviewsPath(data.workspace.urlKey))}
                review={route.kind === "review" ? selectedReview ?? undefined : undefined}
                tab={route.kind === "review" ? route.tab : undefined}
                agentSessionId={route.kind === "review" ? new URLSearchParams(location.search).get("agentSessionId") ?? undefined : undefined}
                showAgent={((value) => (value === null ? undefined : value !== "false"))(new URLSearchParams(location.search).get("showAgent"))}
                onNavigate={navigateTo}
                onReload={() => reloadReviews(data.workspace.urlKey)}
                onOpenSidebar={() => setMobileSidebarOpen(true)}
              />
            </Suspense>
          ))}
        {page === "asks" && !asksEnabled && (
          <RouteNotFound
            onOpenSidebar={() => setMobileSidebarOpen(true)}
            title="Asks is unavailable"
            description="This feature is turned off for the workspace."
          />
        )}
        {((page === "drafts" && route.kind === "drafts") ||
          (page === "asks" && asksEnabled && route.kind === "asks") ||
          (page === "releases" &&
            (route.kind === "releases" ||
              route.kind === "release-pipeline" ||
              route.kind === "release"))) && (
          <WorkspaceOperationsPage
            data={data}
            onReleaseSaved={applyRelease}
            view={
              route.kind === "release-pipeline" || route.kind === "release"
                ? "releases"
                : (route.kind as "drafts" | "releases" | "asks")
            }
            pipelineSlug={
              route.kind === "release-pipeline" || route.kind === "release"
                ? route.pipelineSlug
                : undefined
            }
            releaseSlug={
              route.kind === "release" ? route.releaseSlug : undefined
            }
            pipelineTab={
              route.kind === "release-pipeline" ? route.tab : undefined
            }
            releaseTab={route.kind === "release" ? route.tab : undefined}
            onOpenSidebar={() => setMobileSidebarOpen(true)}
            onReload={async (issueIds) => {
              // Approving an ask creates its issue (refetched by id); release,
              // draft and other ask edits only change workspace metadata.
              await refreshBehindWrite(data.workspace.urlKey, () => issueIds?.length ? refreshIssuesById(data.workspace.urlKey, issueIds) : undefined);
            }}
            onNavigate={(path) => navigateTo(path)}
            onResumeDraft={(draft: Draft) => {
              // Keep local drafts addressable so the dialog only restores a
              // draft when the user explicitly chooses it.
              setCreateDraftId(draft.id);
              setCreateTeamId(
                draft.id.startsWith("local:") &&
                  typeof draft.metadata?.teamId === "string"
                  ? draft.metadata.teamId
                  : undefined,
              );
              setCreateOpen(true);
            }}
          />
        )}
        {page === "team-archive" &&
          route.kind === "team-archive" &&
          data.teams.find(
            (team) => team.key.toLowerCase() === route.teamKey.toLowerCase(),
          ) && (
            <TeamArchivePage
              data={data}
              team={data.teams.find(
                (team) =>
                  team.key.toLowerCase() === route.teamKey.toLowerCase(),
              )!}
              tab={route.tab}
              onNavigate={navigateTo}
              onOpenSidebar={() => setMobileSidebarOpen(true)}
              onReload={async (issueIds) => {
                await refreshBehindWrite(data.workspace.urlKey, () => issueIds?.length ? refreshIssuesById(data.workspace.urlKey, issueIds) : undefined);
              }}
            />
          )}
        {page === "document-detail" && pageDocument && (
          <Suspense key={pageDocument.id} fallback={hasCreatedDocumentBody(pageDocument) || openingSearchDocument
            ? documentPlaceholder(pageDocument)
            : <main className="main-panel" aria-busy="true"><LoadingContainer loading label="Loading document"/></main>}>
          <DocumentPage
            data={data}
            deletedEntry={trashedDocument?.entry}
            bodyPending={snapshotUnconfirmed}
            onOpenSidebar={() => setMobileSidebarOpen(true)}
            onNavigate={(path) => navigateTo(path)}
            origin={documentOrigin}
            document={pageDocument}
            openHistoryRequest={new URLSearchParams(location.search).has("history")}
            onHistoryRequestHandled={() => navigateTo({ pathname: location.pathname, search: "" }, { replace: true, state: location.state })}
            onReload={async (saved) => {
              // A write answers with the document: apply it (an autosave never reloads the workspace metadata).
              // Other document actions refetch just this document and its thread (comments are content records
              // the metadata projection omits); a document the viewer can no longer open is dropped.
              const workspaceKey = data.workspace.urlKey, viewerId = data.viewer.id, documentId = pageDocument.id;
              const mine = (current: BootstrapData | null): current is BootstrapData => current?.workspace.urlKey === workspaceKey && current.viewer.id === viewerId && syncScopeMatches(current, syncClient) && syncClient?.get({ kind: 'document', id: documentId })?.completeness !== 'deleted';
              if (saved && trashedDocument) {
                setData(current => mine(current) && current.trash.some(entry => entry.id === trashedDocument.entry.id)
                  ? withCreatedDocument({ ...current, trash: current.trash.filter(entry => entry.id !== trashedDocument.entry.id) }, saved) : current);
                return;
              }
              if (syncClient?.manifest.capabilities.includes('resource-windows')) {
                return refreshOpenResourceDocument(syncClient, documentId, !saved);
              }
              if (saved) {
                setData(current => mine(current) ? upsertDocument(current, saved) : current);
                return;
              }
              if (trashedDocument && syncClient) { syncClient.requestReset(!syncClient.manifest.capabilities.includes('resource-windows')); return; }
              const document = await fetchResourceDocument(workspaceKey, documentId, syncClient?.requestSignal() ?? new AbortController().signal).catch(error => { if (inaccessibleResource(error)) return null; throw error; });
              if (!mine(dataRef.current)) return;
              if (syncClient && (!document || document.deletedAt)) { syncClient.requestReset(Boolean(document?.deletedAt) && !syncClient.manifest.capabilities.includes('resource-windows')); return; }
              const comments = document && !document.deletedAt ? await listDocumentComments(documentId).catch(() => undefined) : undefined;
              setData(current => {
                if (!mine(current)) return current;
                // A deleted document still answers (from "Recently deleted"), with deletedAt.
                const live = document && !document.deletedAt ? document : undefined;
                const next = live ? upsertDocument(current, live) : removeDocument(current, documentId);
                return comments && live ? { ...next, comments: { ...next.comments, [documentId]: comments } } : next;
              });
            }}
            onBack={async () => {
              if (documentReturnPath) { navigateTo(documentReturnPath); return; }
              const origin = window.location.pathname;
              const issue = data.issues.find(item => item.id === pageDocument.issueId) ??
                (data.issueCollectionPaged && pageDocument.issueId ? await fetchIssueRecord(pageDocument.issueId, undefined, data.workspace.urlKey).catch(() => undefined) : undefined);
              if (window.location.pathname !== origin) return;
              const project = data.projects.find((item) =>
                pageDocument.projectIds.includes(item.id),
              );
              const team = data.teams.find((item) =>
                pageDocument.teamIds.includes(item.id),
              );
              navigateTo(
                issue
                  ? issuePath(data.workspace.urlKey, issue)
                  : project
                    ? projectPath(data.workspace.urlKey, project)
                    : team
                      ? teamDocumentsPath(data.workspace.urlKey, team.key)
                      : documentsRedirectPath(data),
              );
            }}
          />
          </Suspense>
        )}
        {page === "document-detail" && !pageDocument && openingSearchDocument && documentPlaceholder(openingSearchDocument)}
        {page === "document-detail" && !pageDocument && !openingSearchDocument && routeDocument === "loading" && (
          <main className="main-panel" aria-busy="true"><LoadingContainer loading label="Loading document"/></main>
        )}
        {page === "document-detail" && !pageDocument && routeDocument === "missing" && (
          <RouteNotFound
            onOpenSidebar={() => setMobileSidebarOpen(true)}
            title="Document not found"
            description="This document does not exist or is no longer available."
          />
        )}
        {page === "customer-detail" &&
          customerRequestsEnabled &&
          selectedCustomer && (
          <CustomerDetailPage
            data={data}
            customer={selectedCustomer}
            onBack={() => navigateTo(navigationReturnPath(location.state, data.workspace.urlKey, customersPath(data.workspace.urlKey)))}
            onReload={async (issueIds) => {
              // Customer data is metadata; requests that created or linked an
              // issue refetch just that issue (its customer count changed).
              await refreshBehindWrite(data.workspace.urlKey, () => issueIds?.length ? refreshIssuesById(data.workspace.urlKey, issueIds) : undefined);
            }}
            onOpenResource={(type, id) => {
              if (type === "issue") {
                const issue = data.issues.find((item) => item.id === id);
                if (issue) navigateTo(issuePath(data.workspace.urlKey, issue));
              } else {
                const project = data.projects.find((item) => item.id === id);
                if (project)
                  navigateTo(projectPath(data.workspace.urlKey, project));
              }
            }}
          />
        )}
        {page === "customer-detail" && customerRequestsEnabled && !selectedCustomer && workspaceValid && (
          <RouteNotFound
            onOpenSidebar={() => setMobileSidebarOpen(true)}
            title="Customer not found"
            description="This customer does not exist or has been deleted."
          />
        )}
        {!workspaceValid && (
          <OrganizationNotFound
            orgKey={requestedWorkspaceKey || data.workspace.urlKey}
            onLogout={signOut}
          />
        )}
        {workspaceValid && !teamValid && (
          <RouteNotFound
            onOpenSidebar={() => setMobileSidebarOpen(true)}
            title="Team not found"
            description="This team does not exist in the current workspace."
          />
        )}
        {(page === "customers" || page === "customer-detail") &&
          !customerRequestsEnabled && (
          <RouteNotFound
            onOpenSidebar={() => setMobileSidebarOpen(true)}
            title="Customers is unavailable"
            description="This feature is turned off for the workspace."
          />
        )}
        {(route.kind === "workspace-members" ||
          (page === "customers" && customerRequestsEnabled) ||
          page === "teams") && (
          <WorkspaceDirectoryPage
            kind={
              route.kind === "workspace-members"
                ? "members"
                : page === "customers"
                  ? "customers"
                  : "teams"
            }
            data={data}
            inviteOnOpen={
              page === "members" &&
              new URLSearchParams(location.search).get("invite") === "1"
            }
            onCloseCreate={closeRouteCreate}
            customerOnOpen={
              page === "customers" &&
              new URLSearchParams(location.search).get("create") === "1"
            }
            onOpenSidebar={() => setMobileSidebarOpen(true)}
            onNavigateTeamMembers={(team) =>
              navigateTo(
                settingsPath(
                  data.workspace.urlKey,
                  "team",
                  team.key,
                  "members",
                ),
              )
            }
            onNavigateMember={(user) =>
              navigateTo(memberProfilePath(data.workspace.urlKey, memberProfileHandle(user)))
            }
            onNavigateTeam={(team) =>
              navigateTo(teamHomePath(data.workspace.urlKey, team.key))
            }
            onNavigateTeamProjects={(team) =>
              navigateTo(teamProjectsPath(data.workspace.urlKey, team.key))
            }
            onNavigateTeamCycles={(team) =>
              navigateTo(teamCyclesPath(data.workspace.urlKey, team.key))
            }
            onNavigateTeamsSettings={() =>
              navigateTo(settingsPath(data.workspace.urlKey, "teams"))
            }
            onNewTeam={() => navigateTo(newTeamPath(data.workspace.urlKey))}
            onCreateCustomer={addCustomer}
            onUpdateCustomer={changeCustomer}
            onDeleteCustomer={removeCustomer}
            onOpenCustomer={(customer) =>
              navigateTo(customerPath(data.workspace.urlKey, customer))
            }
            onReload={(teamId) => refreshMembershipBehindWrite(data.workspace.urlKey, teamId)}
            onTeamJoined={teamId => applyTeamMembership(teamId, data.viewer.id, true, 'member')}
          />
        )}
        {route.kind === "member-profile" &&
          (() => {
            const user = memberByProfile(data.users, route.username);
            return user ? (
              <MemberProfilePage
                data={data}
                user={user}
                view={route.view}
                onNavigate={(view) =>
                  navigateTo(
                    memberProfilePath(data.workspace.urlKey, memberProfileHandle(user), view),
                  )
                }
                onOpenMember={(member) =>
                  navigateTo(memberProfilePath(data.workspace.urlKey, memberProfileHandle(member)))
                }
                onOpenIssue={openIssue}
                onUpdateIssue={updateIssueFromPage}
                onUpdateIssues={updateIssuesFromPage}
                onDeleteIssues={deleteIssuesFromPage}
                onConvertIssue={convertIssue}
                onCreateIssue={(context) => openCreateIssue(context)}
                renderIssuePreview={renderIssuePreview}
                onOpenSidebar={() => setMobileSidebarOpen(true)}
              />
            ) : (
              <RouteNotFound
            onOpenSidebar={() => setMobileSidebarOpen(true)}
                title="Member not found"
                description="This member is not available in the workspace."
              />
            );
          })()}
        {page === "pulse" && route.kind === "pulse" && (
          <PulsePage
            data={data}
            view={route.view}
            viewId={route.viewId}
            viewMode={route.viewMode}
            onNavigate={navigateTo}
            onNavigateView={(view) =>
              navigateTo(pulsePath(data.workspace.urlKey, view))
            }
            onNavigateSavedView={(viewId) =>
              navigateTo(pulseViewPath(data.workspace.urlKey, viewId))
            }
            onOpenSidebar={() => setMobileSidebarOpen(true)}
            onCreateSavedView={addSavedView}
            onUpdateSavedView={changeSavedView}
            onDeleteSavedView={removeSavedViewOnly}
            onUpdateUserSettings={changeCurrentUserSettings}
            onCreateProject={addProjectUpdate}
            onCommentProject={commentOnProjectUpdate}
            onReactProject={reactToProjectUpdate}
            onUploadProjectAttachment={addProjectUpdateAttachment}
            onCreateInitiative={addInitiativeUpdate}
            onCommentInitiative={commentOnInitiativeUpdate}
            onReactInitiative={reactToInitiativeUpdate}
            onUploadInitiativeAttachment={addInitiativeUpdateAttachment}
          />
        )}
        {page === "cycles" && route.kind === "team-cycles" && cycleTeam && (
          <CyclesPage
            data={data}
            cycles={data.cycles.filter(
              (cycle) => cycle.teamId === cycleTeam.id,
            )}
            issues={data.issues}
            settings={
              data.cycleSettings[cycleTeam.id] ?? {
                enabled: false,
                durationWeeks: 2,
                cooldownWeeks: 0,
                upcomingCount: 2,
              }
            }
            team={cycleTeam}
            estimateSettings={resolvedTeamSettings(data.teamSettings, cycleTeam.id)}
            onOpen={openCycle}
            onUpdateCycle={(cycle, input) => changeCycle(cycle.id, input)}
            onStartCycle={startCycle}
            onUpdateSettings={(input) =>
              changeCycleSettings(cycleTeam.id, input)
            }
            onReload={() => refreshBehindWrite(data.workspace.urlKey)}
            onOpenSidebar={() => setMobileSidebarOpen(true)}
          />
        )}
        {page === "cycle-detail" &&
          (route.kind === "cycle" || route.kind === "cycle-upcoming") &&
          selectedCycle &&
          cycleTeam && (
            <CycleDetailPage
              key={selectedCycle.id}
              cycle={selectedCycle}
              team={cycleTeam}
              data={data}
              onBack={() =>
                navigateTo(navigationReturnPath(location.state, data.workspace.urlKey, teamCyclesPath(data.workspace.urlKey, cycleTeam.key)))
              }
              onUpdateCycle={(input) => changeCycle(selectedCycle.id, input)}
              onStartCycle={() => startCycle(selectedCycle)}
              onUpdateIssue={updateIssueById}
              renderIssuePreview={renderIssuePreview}
              onOpenSidebar={() => setMobileSidebarOpen(true)}
              onCreateIssue={(context) => openCreateIssue({ ...context, teamId: cycleTeam.id, cycleId: selectedCycle.id })}
              onReload={() => refreshBehindWrite(data.workspace.urlKey)}
              onNavigate={navigateTo}
            />
          )}
        {page === "initiatives" &&
          (route.kind === "initiatives" ||
            route.kind === "team-initiatives") && (
            <InitiativesPage
              key={route.kind === 'team-initiatives' ? route.teamKey : 'workspace-initiatives'}
              onCloseCreate={closeRouteCreate}
              createOnMount={
                new URLSearchParams(location.search).get("create") === "1"
              }
              initiatives={data.initiatives}
              teamSettings={data.teamSettings}
              teamContext={route.kind === 'team-initiatives' ? data.teams.find(team => team.key.toLowerCase() === route.teamKey.toLowerCase()) : undefined}
              initiativeUpdates={data.initiativeUpdates}
              projects={data.projects}
              projectUpdates={data.projectUpdates}
              teams={data.teams}
              users={data.users}
              labelGroups={data.labelGroups.filter(group => group.resourceType === "initiative")}
              labels={labelsForResource(
                data.labels,
                "initiative",
                data.labelGroups,
              )}
              viewer={data.viewer}
              displayDefault={
                data.settings?.initiativeDisplay as
                  | {
                      grouping?: string;
                      ordering?: string;
                      properties?: string[];
                      showTeamInitiatives?: boolean;
                    }
                  | undefined
              }
              view={route.view}
              onViewChange={(view) =>
                navigateTo(
                  route.kind === "team-initiatives"
                    ? teamInitiativesPath(
                        data.workspace.urlKey,
                        route.teamKey,
                        view,
                      )
                    : initiativesPath(data.workspace.urlKey, view),
                )
              }
              onOpen={openInitiative}
              onCreate={(input) =>
                route.kind === "team-initiatives"
                  ? addInitiative({
                      ...input,
                      leadTeamId:
                        input.leadTeamId ??
                        data.teams.find(
                          (team) =>
                            team.key.toLowerCase() ===
                            route.teamKey.toLowerCase(),
                        )?.id,
                    })
                  : addInitiative(input)
              }
              onCreateLabel={addInitiativeLabel}
              onCreateUpdate={addInitiativeUpdate}
              onUpdate={changeInitiative}
              onDelete={removeInitiative}
              onCreateReminder={addInitiativeReminder}
              onSetDefault={async (initiativeDisplay) => {
                const settings = await updateWorkspaceSettings({
                  ...(data.settings ?? {}),
                  initiativeDisplay,
                });
                setData((current) => current ? { ...current, settings: settings as BootstrapData["settings"] } : current);
              }}
              onOpenSidebar={() => setMobileSidebarOpen(true)}
            />
          )}
        {page === "initiative-detail" &&
          route.kind === "initiative" &&
          selectedInitiative && (
            <InitiativeDetailPage
              targetedUpdateId={route.updateId}
              key={selectedInitiative.id}
              onCreateInitiative={addInitiative}
              onOpenInitiative={openInitiative}
              initiative={selectedInitiative}
              initiatives={data.initiatives}
              data={data}
              onReloadWorkspace={() => refreshBehindWrite(data.workspace.urlKey)}
              documents={data.documents}
              initiativeUpdates={
                data.initiativeUpdates[selectedInitiative.id] ?? []
              }
              drafts={data.drafts}
              projects={data.projects}
              projectStatuses={data.projectStatuses}
              projectTemplates={data.projectTemplates}
              projectUpdates={data.projectUpdates}
              teams={data.teams}
              invitations={data.invitations}
              agentSkills={data.agentSkills}
              users={data.users}
              labels={data.labels}
              labelGroups={data.labelGroups}
              presence={realtime.presence}
              viewer={data.viewer}
              savedViews={availableSavedViews.filter(
                (view) => view.resource === "initiativeProjects",
              )}
              tab={route.tab}
              viewId={route.viewId}
              onBack={() => navigateTo(navigationReturnPath(location.state, data.workspace.urlKey, initiativesPath(data.workspace.urlKey)))}
              onTabChange={(tab) =>
                navigateTo(
                  initiativePath(
                    data.workspace.urlKey,
                    selectedInitiative,
                    tab,
                  ),
                )
              }
              onOpenView={(viewId) =>
                navigateTo(
                  initiativePath(
                    data.workspace.urlKey,
                    selectedInitiative,
                    "view",
                    viewId,
                  ),
                )
              }
              onOpenProject={openProject}
              onCreateProject={addProject}
              onCreateLabel={addInitiativeLabel}
              onUpdateProject={changeProject}
              onCreateProjectUpdate={addProjectUpdate}
              onUpdateProjectUpdate={changeProjectUpdate}
              onDeleteProjectUpdate={removeProjectUpdate}
              onCommentProjectUpdate={commentOnProjectUpdate}
              onReactProjectUpdate={reactToProjectUpdate}
              onUpdate={changeInitiative}
              onDelete={removeInitiative}
              onCreateReminder={addInitiativeReminder}
              onCreateUpdate={addInitiativeUpdate}
              onUpdateInitiativeUpdate={changeInitiativeUpdate}
              onDeleteUpdate={removeInitiativeUpdate}
              onComment={commentOnInitiative}
              onUpdateComment={editInitiativeComment}
              onDeleteComment={removeInitiativeComment}
              onReactComment={reactToInitiativeComment}
              onCreateResource={addInitiativeResource}
              onUpdateResource={changeInitiativeResource}
              onDeleteResource={removeInitiativeResource}
              onCreateSavedView={addSavedView}
              onUpdateSavedView={changeSavedView}
              onDeleteSavedView={removeSavedViewOnly}
              onOpenSidebar={() => setMobileSidebarOpen(true)}
            />
          )}
        {page === "inbox" && (
          <InboxAppPage
            data={data}
            pending={snapshotUnconfirmed}
            activeTab={route.kind === "inbox" && route.tab ? route.tab : "all"}
            onTabChange={(tab) => navigateTo(inboxPath(data.workspace.urlKey, tab === "all" ? undefined : tab))}
            presence={realtime.presence}
            onReload={async () => {
              // Pull request previews edit reviews; everything else in the
              // inbox arrives with the workspace metadata.
              await refreshBehindWrite(data.workspace.urlKey, () => reloadReviews(data.workspace.urlKey));
            }}
            onOpenSidebar={() => setMobileSidebarOpen(true)}
            onOpenSettings={() => navigateTo(settingsPath(data.workspace.urlKey, data.viewerRole === "admin" ? "workspace" : "preferences"))}
            onLoadIssueContext={loadInboxIssueContext}
            onOpenIssue={openIssue}
            onOpenProject={openProject}
            onOpenInitiative={openInitiative}
            onCreateProjectUpdate={addProjectUpdate}
            onCreateInitiativeUpdate={addInitiativeUpdate}
            onNavigate={navigateTo}
            onOpenReview={(review, sessionId) =>
              navigateTo(sessionId ? reviewAgentPath(data.workspace.urlKey, review, sessionId) : reviewPath(data.workspace.urlKey, review))
            }
            onSubscriberChange={async (issue, subscribed) => {
              await updateIssueById(issue, subscriberChoice(data.viewer.id, subscribed));
            }}
            onUpdateIssue={updateInboxIssue}
            onDeleteIssue={deleteInboxIssue}
            onCreateRelation={createInboxRelation}
            onDeleteRelation={deleteInboxRelation}
            onCreateSubIssue={createInboxSubIssue}
            onReactIssue={reactToIssue}
            onCreateComment={createInboxComment}
            onEditComment={editInboxComment}
            onDeleteComment={deleteInboxComment}
            onReactComment={reactToInboxComment}
            onUploadAttachment={uploadInboxAttachment}
            onDeleteAttachment={deleteInboxAttachment}
            onCopyIssueLink={(issue) =>
              navigator.clipboard.writeText(
                `${window.location.origin}${issuePath(data.workspace.urlKey, issue)}`,
              )
            }
          />
        )}
        {page === "my-issues" && route.kind === "my-issues" && (
          <MyIssuesPage
            renderIssuePreview={renderIssuePreview}
            key={route.view}
            data={data}
            windowedList={localBaselineCursor !== undefined}
            initialView={route.view}
            onNavigateView={(_view, href) => navigateTo(href)}
            onOpenSidebar={() => setMobileSidebarOpen(true)}
            onOpenIssue={openIssue}
            onCreateIssue={(context) => openCreateIssue(context)}
            onUpdateIssue={updateIssueFromPage}
            onUpdateIssues={updateIssuesFromPage}
            onDeleteIssues={deleteIssuesFromPage}
            onConvertIssue={convertIssue}
          />
        )}
        {page === "workspace-issues" && route.kind === "label" && route.resourceType === "issue" && (() => {
          // The reference app `label` view: the full issue view scoped to one label.
          const label = route.groupId ? undefined : linkedLabel(data.labels, route.resourceType, route.resourceName, route.resourceId);
          // A label group's "View labeled issues": the same view over every label of the group.
          const group = label || route.resourceId ? undefined : data.labelGroups.find((item) => (route.groupId ? item.id === route.groupId : item.name.toLowerCase() === route.resourceName.toLowerCase()) && (item.resourceType ?? "issue") === "issue" && !item.archivedAt);
          if (group) {
            const memberIds = data.labels.filter((item) => item.groupId === group.id).map((item) => item.id);
            return (
              <IssueExplorerPage
                key={`label-group-${group.id}`}
                data={data}
                scope={{ kind: "workspace" }}
                view="all"
                preferenceScope={`label-group:${group.id}`}
                resourceHeader={{ icon: <LabelGroupIcon size={14} color={group.color} />, title: <span data-i18n-ignore>{group.name}</span> }}
                scopeFilter={(issue) => issue.labels.some((item) => memberIds.includes(item.id))}
                scopeConditions={[{ field: "labels", values: memberIds }]}
                viewHref={(view) => workspaceIssuesPath(data.workspace.urlKey, view)}
                onNavigateView={(view) => navigateTo(workspaceIssuesPath(data.workspace.urlKey, view))}
                onCreateSavedView={addSavedView}
                onNavigateSavedView={(view) => navigateTo(workspaceSavedViewPath(data.workspace.urlKey, savedViewPathId(view)))}
                onOpenSidebar={() => setMobileSidebarOpen(true)}
                onOpenIssue={openIssue}
                renderIssuePreview={renderIssuePreview}
                onCreateIssue={(context) => openCreateIssue(context)}
                onUpdateIssue={updateIssueFromPage}
                onUpdateIssues={updateIssuesFromPage}
                onDeleteIssues={deleteIssuesFromPage}
                onConvertIssue={convertIssue}
              />
            );
          }
          if (!label) return <main className="main-panel"><p className="secondary-empty">Label not found</p></main>;
          return (
            <IssueExplorerPage
              key={`label-${label.id}`}
              data={data}
              scope={{ kind: "workspace" }}
              view="all"
              preferenceScope={`label:${label.id}`}
              resourceHeader={{
                icon: <span aria-hidden="true" className="label-page-toolbar__icon" style={{ background: label.color }} />,
                title: <span data-i18n-ignore>{label.name}</span>,
                actions: <LabelActions data={data} label={label} onLabelUpdated={(updated) => setData((current) => current ? applyLabelUpdate(current, updated) : current)} />,
              }}
              scopeFilter={(issue) => issue.labels.some((item) => item.id === label.id)}
              scopeConditions={[{ field: "labels", values: [label.id] }]}
              viewHref={(view) => workspaceIssuesPath(data.workspace.urlKey, view)}
              onNavigateView={(view) => navigateTo(workspaceIssuesPath(data.workspace.urlKey, view))}
              onCreateSavedView={addSavedView}
              onNavigateSavedView={(view) => navigateTo(workspaceSavedViewPath(data.workspace.urlKey, savedViewPathId(view)))}
              onOpenSidebar={() => setMobileSidebarOpen(true)}
              onOpenIssue={openIssue}
              renderIssuePreview={renderIssuePreview}
              onCreateIssue={(context) => openCreateIssue({ ...context, labelIds: [...new Set([...(context?.labelIds ?? []), label.id])] })}
              onUpdateIssue={updateIssueFromPage}
              onUpdateIssues={updateIssuesFromPage}
              onDeleteIssues={deleteIssuesFromPage}
              onConvertIssue={convertIssue}
            />
          );
        })()}
        {page === "workspace-issues" &&
          route.kind === "workspace-saved-view" &&
          selectedSavedView && (
            <IssueExplorerPage
              key={`${selectedSavedView.id}:${route.editing ? "edit" : "view"}`}
              data={data}
              scope={selectedSavedViewScope}
              view={selectedSavedView.view}
              savedView={selectedSavedView}
              editingView={route.editing}
              viewHref={(view) =>
                selectedSavedViewTeam
                  ? teamIssuesPath(
                      data.workspace.urlKey,
                      selectedSavedViewTeam.key,
                      view,
                    )
                  : workspaceIssuesPath(data.workspace.urlKey, view)
              }
              savedViews={selectedSavedViewList}
              savedViewHref={savedIssuePathFor}
              onNavigateView={(view) =>
                navigateTo(
                  selectedSavedViewTeam
                    ? teamIssuesPath(
                        data.workspace.urlKey,
                        selectedSavedViewTeam.key,
                        view,
                      )
                    : workspaceIssuesPath(data.workspace.urlKey, view),
                )
              }
              onNavigateSavedView={(view) =>
                navigateTo(savedIssuePathFor(view))
              }
              onCreateSavedView={addSavedView}
              onUpdateSavedView={changeSavedView}
              onDeleteSavedView={removeSavedView}
              onToggleSavedViewFavorite={toggleSavedViewFavorite}
              onSetSavedViewSubscriptionEvents={setSavedViewSubscriptionEvents}
              onShareSavedView={shareView}
              onDuplicateSavedView={(view) =>
                navigateTo(
                  `${
                    selectedSavedViewTeam
                      ? teamViewsNewPath(
                          data.workspace.urlKey,
                          selectedSavedViewTeam.key,
                          "issues",
                        )
                      : workspaceViewsNewPath(data.workspace.urlKey, "issues")
                  }?duplicate=${encodeURIComponent(view.id)}`,
                )
              }
              onBeginEditSavedView={() =>
                navigateTo(savedIssueEditPathFor(selectedSavedView))
              }
              onFinishEditSavedView={() =>
                navigateTo(savedIssuePathFor(selectedSavedView))
              }
              onOpenSidebar={() => setMobileSidebarOpen(true)}
              onOpenIssue={openIssue}
              renderIssuePreview={renderIssuePreview}
              onCreateIssue={(context) => {
                openCreateIssue(context);
              }}
              onUpdateIssue={updateIssueFromPage}
              onUpdateIssues={updateIssuesFromPage}
              onDeleteIssues={deleteIssuesFromPage}
              onConvertIssue={convertIssue}
            />
          )}
        {page === "team-issues" &&
          route.kind === "team-saved-view" &&
          selectedSavedView &&
          selectedSavedView.scope === "team" &&
          selectedSavedView.teamId ===
            data.teams.find(
              (team) => team.key.toLowerCase() === route.teamKey.toLowerCase(),
            )!.id && (
            <IssueExplorerPage
              key={`${selectedSavedView.id}:${route.editing ? "edit" : "view"}`}
              data={data}
              scope={{
                kind: "team",
                team: data.teams.find(
                  (team) =>
                    team.key.toLowerCase() === route.teamKey.toLowerCase(),
                )!,
              }}
              view={selectedSavedView.view}
              savedView={selectedSavedView}
              editingView={route.editing}
              viewHref={(view) =>
                teamIssuesPath(data.workspace.urlKey, route.teamKey, view)
              }
              savedViews={issueSavedViews.filter(
                (view) =>
                  view.scope === "team" &&
                  view.teamId === selectedSavedView.teamId,
              )}
              savedViewHref={(view) =>
                teamSavedViewPath(
                  data.workspace.urlKey,
                  route.teamKey,
                  savedViewPathId(view),
                )
              }
              onNavigateView={(view) =>
                navigateTo(
                  teamIssuesPath(data.workspace.urlKey, route.teamKey, view),
                )
              }
              onNavigateSavedView={(view) =>
                navigateTo(savedIssuePathFor(view))
              }
              onCreateSavedView={addSavedView}
              onUpdateSavedView={changeSavedView}
              onDeleteSavedView={removeSavedView}
              onToggleSavedViewFavorite={toggleSavedViewFavorite}
              onSetSavedViewSubscriptionEvents={setSavedViewSubscriptionEvents}
              onShareSavedView={shareView}
              onDuplicateSavedView={(view) =>
                navigateTo(
                  `${teamViewsNewPath(data.workspace.urlKey, route.teamKey, "issues")}?duplicate=${encodeURIComponent(view.id)}`,
                )
              }
              onBeginEditSavedView={() =>
                navigateTo(
                  teamSavedViewEditPath(
                    data.workspace.urlKey,
                    route.teamKey,
                    savedViewPathId(selectedSavedView),
                  ),
                )
              }
              onFinishEditSavedView={() =>
                navigateTo(
                  teamSavedViewPath(
                    data.workspace.urlKey,
                    route.teamKey,
                    savedViewPathId(selectedSavedView),
                  ),
                )
              }
              onOpenSidebar={() => setMobileSidebarOpen(true)}
              onOpenIssue={openIssue}
              renderIssuePreview={renderIssuePreview}
              onCreateIssue={(context) => {
                openCreateIssue(context);
              }}
              onUpdateIssue={updateIssueFromPage}
              onUpdateIssues={updateIssuesFromPage}
              onDeleteIssues={deleteIssuesFromPage}
              onConvertIssue={convertIssue}
            />
          )}
        {page === "views" &&
          (route.kind === "workspace-views" || route.kind === "team-views") && (
            <main className="main-panel">
              <ViewsPage
                data={data}
                resource={viewsResource}
                scope={viewsScope}
                views={directoryViews}
                viewHref={(view) =>
                  (view.resource ?? "issues") === "projects"
                    ? savedProjectPathFor(view)
                    : savedIssuePathFor(view)
                }
                onCreate={() =>
                  navigateTo(
                    viewsTeam
                      ? teamViewsNewPath(
                          data.workspace.urlKey,
                          viewsTeam.key,
                          viewsResource,
                        )
                      : workspaceViewsNewPath(
                          data.workspace.urlKey,
                          viewsResource,
                        ),
                  )
                }
                onDelete={removeSavedViewOnly}
                onDuplicate={(view) =>
                  navigateTo(
                    `${
                      viewsTeam
                        ? teamViewsNewPath(
                            data.workspace.urlKey,
                            viewsTeam.key,
                            viewsResource,
                          )
                        : workspaceViewsNewPath(
                            data.workspace.urlKey,
                            viewsResource,
                          )
                    }?duplicate=${encodeURIComponent(view.id)}`,
                  )
                }
                onEdit={(view) =>
                  navigateTo(
                    (view.resource ?? "issues") === "projects"
                      ? savedProjectEditPathFor(view)
                      : savedIssueEditPathFor(view),
                  )
                }
                onOpen={(view) =>
                  navigateTo(
                    (view.resource ?? "issues") === "projects"
                      ? savedProjectPathFor(view)
                      : savedIssuePathFor(view),
                  )
                }
                onOpenSidebar={() => setMobileSidebarOpen(true)}
                onResourceChange={(resource) =>
                  navigateTo(
                    viewsTeam
                      ? teamViewsPath(
                          data.workspace.urlKey,
                          viewsTeam.key,
                          resource,
                        )
                      : workspaceViewsPath(data.workspace.urlKey, resource),
                  )
                }
                resourceHref={(resource) =>
                  viewsTeam
                    ? teamViewsPath(
                        data.workspace.urlKey,
                        viewsTeam.key,
                        resource,
                      )
                    : workspaceViewsPath(data.workspace.urlKey, resource)
                }
                dashboardsHref={
                  viewsTeam
                    ? teamDashboardsPath(data.workspace.urlKey, viewsTeam.key)
                    : dashboardsPath(data.workspace.urlKey)
                }
                onOpenDashboards={() =>
                  navigateTo(
                    viewsTeam
                      ? teamDashboardsPath(data.workspace.urlKey, viewsTeam.key)
                      : dashboardsPath(data.workspace.urlKey),
                  )
                }
                onUpdate={changeSavedView}
                onToggleFavorite={toggleSavedViewFavorite}
                onToggleScopeFavorite={toggleTeamFavorite}
                onSetSubscriptionEvents={setSavedViewSubscriptionEvents}
                onShare={shareView}
              />
            </main>
          )}
        {page === "views" &&
          (route.kind === "workspace-views-new" ||
            route.kind === "team-views-new") &&
          route.resource === "issues" && (
            <IssueExplorerPage
              key={`${route.kind}:issues-new:${duplicateSavedView?.id ?? "blank"}`}
              data={data}
              scope={viewsScope}
              view="all"
              creatingView
              duplicateFrom={
                duplicateSavedView?.resource !== "projects"
                  ? duplicateSavedView
                  : undefined
              }
              defaultSaveScope={viewsTeam ? "team" : window.matchMedia(DESKTOP_LAYOUT_QUERY).matches ? "workspace" : "personal"}
              viewHref={(view) =>
                viewsTeam
                  ? teamIssuesPath(data.workspace.urlKey, viewsTeam.key, view)
                  : workspaceIssuesPath(data.workspace.urlKey, view)
              }
              savedViews={issueSavedViews.filter((view) =>
                viewsTeam
                  ? view.scope === "team" && view.teamId === viewsTeam.id
                  : view.scope === "personal" || view.scope === "workspace",
              )}
              savedViewHref={savedIssuePathFor}
              onNavigateView={(view) =>
                navigateTo(
                  viewsTeam
                    ? teamIssuesPath(data.workspace.urlKey, viewsTeam.key, view)
                    : workspaceIssuesPath(data.workspace.urlKey, view),
                )
              }
              onNavigateSavedView={(view) =>
                navigateTo(savedIssuePathFor(view))
              }
              onCreateSavedView={addSavedView}
              onUpdateSavedView={changeSavedView}
              onDeleteSavedView={removeSavedView}
              onCancelCreateSavedView={() =>
                navigateTo(
                  viewsTeam
                    ? teamViewsPath(
                        data.workspace.urlKey,
                        viewsTeam.key,
                        "issues",
                      )
                    : workspaceViewsPath(data.workspace.urlKey, "issues"),
                )
              }
              onNewViewResourceChange={(resource) =>
                navigateTo(
                  viewsTeam
                    ? teamViewsNewPath(
                        data.workspace.urlKey,
                        viewsTeam.key,
                        resource,
                      )
                    : workspaceViewsNewPath(data.workspace.urlKey, resource),
                )
              }
              onOpenSidebar={() => setMobileSidebarOpen(true)}
              onOpenIssue={openIssue}
              renderIssuePreview={renderIssuePreview}
              onCreateIssue={(context) => {
                openCreateIssue(context);
              }}
              onUpdateIssue={updateIssueFromPage}
              onUpdateIssues={updateIssuesFromPage}
              onDeleteIssues={deleteIssuesFromPage}
              onConvertIssue={convertIssue}
            />
          )}
        {page === "views" &&
          (route.kind === "workspace-views-new" ||
            route.kind === "team-views-new") &&
          route.resource === "projects" && (
            <main className="main-panel">
              <ProjectsPage
                key={`${route.kind}:projects-new:${duplicateSavedView?.id ?? "blank"}`}
                projects={data.projects}
                projectUpdates={data.projectUpdates}
                projectStatuses={data.projectStatuses}
                projectTemplates={data.projectTemplates}
                initiatives={data.initiatives}
                users={data.users}
                teams={data.teams}
                invitations={data.invitations}
                presence={realtime.presence}
                agentSkills={data.agentSkills}
                labels={data.labels}
                labelGroups={data.labelGroups}
                issues={data.issues}
                customerData={data}
                projectRelations={data.projectRelations}
                workspaceKey={data.workspace.urlKey}
                scopeTeamId={viewsTeam?.id}
                featureFlags={featureFlags}
                teamSettings={data.teamSettings}
                teamParents={data.teamParents}
                viewerId={data.viewer.id}
                viewer={data.viewer}
                favoriteProjectIds={data.favorites
                  .filter(
                    (item) =>
                      item.userId === data.viewer.id &&
                      item.resourceType === "project",
                  )
                  .map((item) => item.resourceId)}
                projectSubscriptions={data.subscriptions.filter(
                  (item) =>
                    item.userId === data.viewer.id &&
                    item.resourceType === "project",
                )}
                onToggleProjectFavorite={toggleProjectFavorite}
                onSetProjectSubscriptionEvents={setProjectSubscriptionEvents}
                onCreateProjectReminder={addProjectReminder}
                creatingView
                duplicateFrom={
                  duplicateSavedView?.resource === "projects"
                    ? duplicateSavedView
                    : undefined
                }
                defaultSaveScope={viewsTeam ? "team" : "personal"}
                savedViews={projectSavedViews.filter((view) =>
                  viewsTeam
                    ? view.scope === "team" && view.teamId === viewsTeam.id
                    : view.scope === "personal" || view.scope === "workspace",
                )}
                projectDisplayDefault={data.projectDisplayDefault}
                projectHref={(project) =>
                  projectPath(data.workspace.urlKey, project)
                }
                onOpenSidebar={() => setMobileSidebarOpen(true)}
                onRetry={retryBootstrap}
                onOpenProject={openProject}
                onOpenProjectIssues={openProjectIssues}
                onCreateProject={addProject}
                onCreateProjectUpdate={addProjectUpdate}
                onUpdateProjectUpdate={changeProjectUpdate}
                onDeleteProjectUpdate={removeProjectUpdate}
                onCommentProjectUpdate={commentOnProjectUpdate}
                onReactProjectUpdate={reactToProjectUpdate}
                onUpdateProject={changeProject}
                onUpdateProjectMilestone={changeProjectMilestone}
                onDeleteProject={removeProject}
                onSetDisplayDefault={changeProjectDisplayDefault}
                onCreateSavedView={addSavedView}
                onUpdateSavedView={changeSavedView}
                onDeleteSavedView={removeProjectSavedView}
                onNavigateAllViews={() =>
                  navigateTo(
                    viewsTeam
                      ? teamViewsPath(
                          data.workspace.urlKey,
                          viewsTeam.key,
                          "projects",
                        )
                      : workspaceViewsPath(data.workspace.urlKey, "projects"),
                  )
                }
                onNavigateNewView={() =>
                  navigateTo(
                    viewsTeam
                      ? teamViewsNewPath(
                          data.workspace.urlKey,
                          viewsTeam.key,
                          "projects",
                        )
                      : workspaceViewsNewPath(
                          data.workspace.urlKey,
                          "projects",
                        ),
                  )
                }
                onNavigateSavedView={(view) =>
                  navigateTo(savedProjectPathFor(view))
                }
                onNewViewResourceChange={(resource) =>
                  navigateTo(
                    viewsTeam
                      ? teamViewsNewPath(
                          data.workspace.urlKey,
                          viewsTeam.key,
                          resource,
                        )
                      : workspaceViewsNewPath(data.workspace.urlKey, resource),
                  )
                }
              />
            </main>
          )}
        {page === "projects" &&
          (!isProjectsSavedRoute || selectedProjectSavedView) && (
            <main className="main-panel">
              <ProjectsPage
                key={`${route.kind}:${selectedProjectSavedView?.id ?? "all"}:${route.kind === "projects-saved-view" || route.kind === "team-projects-saved-view" ? (route.editing ? "edit" : "view") : "base"}`}
                createOnMount={
                  new URLSearchParams(location.search).get("create") === "1"
                }
                initialTemplateId={
                  new URLSearchParams(location.search).get("template") ??
                  undefined
                }
                onCloseCreate={closeRouteCreate}
                projects={data.projects}
                projectUpdates={data.projectUpdates}
                projectStatuses={data.projectStatuses}
                projectTemplates={data.projectTemplates}
                initiatives={data.initiatives}
                users={data.users}
                teams={data.teams}
                invitations={data.invitations}
                presence={realtime.presence}
                agentSkills={data.agentSkills}
                labels={data.labels}
                labelGroups={data.labelGroups}
                issues={data.issues}
                customerData={data}
                projectRelations={data.projectRelations}
                workspaceKey={data.workspace.urlKey}
                scopeTeamId={projectTeam?.id}
                featureFlags={featureFlags}
                teamSettings={data.teamSettings}
                teamParents={data.teamParents}
                viewerId={data.viewer.id}
                viewer={data.viewer}
                favoriteProjectIds={data.favorites
                  .filter(
                    (item) =>
                      item.userId === data.viewer.id &&
                      item.resourceType === "project",
                  )
                  .map((item) => item.resourceId)}
                projectSubscriptions={data.subscriptions.filter(
                  (item) =>
                    item.userId === data.viewer.id &&
                    item.resourceType === "project",
                )}
                onToggleProjectFavorite={toggleProjectFavorite}
                onSetProjectSubscriptionEvents={setProjectSubscriptionEvents}
                onCreateProjectReminder={addProjectReminder}
                creatingView={
                  route.kind === "projects-new-view" ||
                  route.kind === "team-projects-new-view"
                }
                savedView={selectedProjectSavedView ?? undefined}
                savedViewSubscription={
                  selectedProjectSavedView
                    ? data.subscriptions.find(
                        (item) =>
                          item.userId === data.viewer.id &&
                          item.resourceType === "view" &&
                          item.resourceId === selectedProjectSavedView.id,
                      )
                    : undefined
                }
                editingView={
                  (route.kind === "projects-saved-view" ||
                    route.kind === "team-projects-saved-view") &&
                  route.editing
                }
                savedViews={scopedProjectSavedViews}
                projectDisplayDefault={data.projectDisplayDefault}
                projectHref={(project) =>
                  projectPath(data.workspace.urlKey, project)
                }
                onOpenSidebar={() => setMobileSidebarOpen(true)}
                onRetry={retryBootstrap}
                onOpenProject={openProject}
                onOpenProjectIssues={openProjectIssues}
                onCreateProject={addProject}
                onCreateProjectUpdate={addProjectUpdate}
                onUpdateProjectUpdate={changeProjectUpdate}
                onDeleteProjectUpdate={removeProjectUpdate}
                onCommentProjectUpdate={commentOnProjectUpdate}
                onReactProjectUpdate={reactToProjectUpdate}
                onUpdateProject={changeProject}
                onUpdateProjectMilestone={changeProjectMilestone}
                onDeleteProject={removeProject}
                onSetDisplayDefault={changeProjectDisplayDefault}
                onCreateSavedView={addSavedView}
                onUpdateSavedView={changeSavedView}
                onDeleteSavedView={removeProjectSavedView}
                onSetSavedViewSubscriptionEvents={
                  setSavedViewSubscriptionEvents
                }
                onShareSavedView={shareView}
                onDuplicateSavedView={(view) =>
                  navigateTo(
                    `${
                      projectTeamKey
                        ? teamViewsNewPath(
                            data.workspace.urlKey,
                            projectTeamKey,
                            "projects",
                          )
                        : workspaceViewsNewPath(
                            data.workspace.urlKey,
                            "projects",
                          )
                    }?duplicate=${encodeURIComponent(view.id)}`,
                  )
                }
                onBeginEditSavedView={() => {
                  if (selectedProjectSavedView)
                    navigateTo(
                      savedProjectEditPathFor(selectedProjectSavedView),
                    );
                }}
                onFinishEditSavedView={() => {
                  if (selectedProjectSavedView)
                    navigateTo(savedProjectPathFor(selectedProjectSavedView));
                }}
                onNavigateAllViews={() =>
                  navigateTo(
                    projectTeamKey
                      ? teamProjectsPath(data.workspace.urlKey, projectTeamKey)
                      : projectsPath(data.workspace.urlKey),
                  )
                }
                onNavigateNewView={() =>
                  navigateTo(
                    projectTeamKey
                      ? teamProjectsNewViewPath(
                          data.workspace.urlKey,
                          projectTeamKey,
                        )
                      : projectsNewViewPath(data.workspace.urlKey),
                  )
                }
                onNavigateSavedView={(view) =>
                  navigateTo(
                    projectTeamKey
                      ? teamProjectsSavedViewPath(
                          data.workspace.urlKey,
                          projectTeamKey,
                          savedViewPathId(view),
                        )
                      : projectsSavedViewPath(
                          data.workspace.urlKey,
                          savedViewPathId(view),
                        ),
                  )
                }
              />
            </main>
          )}
        {page === "project-detail" && selectedProject && projectOverviewPending && <main className="main-panel" aria-busy="true"/>}
        {page === "project-detail" &&
          (route.kind === "project" ||
            (route.kind === "project-saved-view" &&
              selectedProjectFacetView)) &&
          selectedProject && !projectOverviewPending && (
            <ProjectDetailPage
              targetedUpdateId={route.kind === "project" ? route.updateId : undefined}
              issueData={data}
              documentPreview={pendingProjectDocument && <DocumentPagePlaceholder data={data} document={pendingProjectDocument.document}
                onOpenSidebar={() => setMobileSidebarOpen(true)} onBack={pendingProjectDocument.dismiss} onProjectClick={pendingProjectDocument.dismiss}/>}
              onCreateLabel={addProjectLabel}
              key={`${selectedProject.id}:${selectedProjectFacetView?.id ?? "base"}`}
              project={selectedProject}
              workflowStates={data.states}
              cycles={data.cycles}
              projects={data.projects}
              projectRelations={data.projectRelations}
              initiatives={data.initiatives}
              documents={data.documents}
              integrationConnections={data.integrationConnections}
              projectStatuses={data.projectStatuses}
              projectUpdates={data.projectUpdates?.[selectedProject.id] ?? []}
              drafts={data.drafts}
              issues={data.issues}
              users={data.users}
              teams={data.teams}
              labels={data.labels}
              labelGroups={data.labelGroups}
              viewer={data.viewer}
              activities={data.activities?.[selectedProject.id] ?? []}
              favorite={data.favorites.find(
                (item) =>
                  item.userId === data.viewer.id &&
                  item.resourceType === "project" &&
                  item.resourceId === selectedProject.id,
              )}
              subscription={data.subscriptions.find(
                (item) =>
                  item.userId === data.viewer.id &&
                  item.resourceType === "project" &&
                  item.resourceId === selectedProject.id,
              )}
              tab={route.kind === "project-saved-view" ? "issues" : route.tab}
              savedView={selectedProjectFacetView ?? undefined}
              editingSavedView={
                route.kind === "project-saved-view" && route.editing
              }
              savedViews={data.savedViews}
              onOpenSavedView={(view) =>
                navigateTo(
                  projectSavedViewPath(
                    data.workspace.urlKey,
                    selectedProject.slugId,
                    savedViewPathId(view),
                  ),
                )
              }
              onEditSavedView={(view) =>
                navigateTo(
                  projectSavedViewEditPath(
                    data.workspace.urlKey,
                    selectedProject.slugId,
                    savedViewPathId(view),
                  ),
                )
              }
              onTabChange={(tab) =>
                navigateTo(
                  projectPath(data.workspace.urlKey, selectedProject, tab),
                )
              }
              projectsOriginPath={projectsListOriginPath(location.state, data.workspace.urlKey)}
              onOpenProjects={() =>
                navigateTo(projectsListOriginPath(location.state, data.workspace.urlKey) ?? projectsPath(data.workspace.urlKey))
              }
              onUpdate={changeProject}
              onCreateUpdate={addProjectUpdate}
              onUpdateProjectUpdate={changeProjectUpdate}
              onDeleteUpdate={removeProjectUpdate}
              onCommentProjectUpdate={commentOnProjectUpdate}
              onReactProjectUpdate={reactToProjectUpdate}
              onUploadProjectUpdateAttachment={addProjectUpdateAttachment}
              onDeleteProjectUpdateAttachment={removeProjectUpdateAttachment}
              onCommentProject={commentOnProject}
              onUpdateProjectComment={editProjectComment}
              onDeleteProjectComment={removeProjectComment}
              onReactProjectComment={reactToProjectComment}
              onResolveProjectComment={resolveProjectCommentThread}
              onProjectCommentThreadSubscription={changeProjectCommentThreadSubscription}
              threadSubscriptions={data.threadSubscriptions}
              viewerRole={data.viewerRole}
              onCreateResource={addProjectResource}
              onUpdateResource={changeProjectResource}
              onDeleteResource={removeProjectResource}
              onOpenDocumentHistory={(document) =>
                navigateTo(`${documentPath(data.workspace.urlKey, document)}?history=1`)
              }
              onReloadWorkspace={() => refreshBehindWrite(data.workspace.urlKey)}
              onCreateMilestone={addProjectMilestone}
              onUpdateMilestone={changeProjectMilestone}
              onDeleteMilestone={removeProjectMilestone}
              onMoveMilestone={moveProjectMilestone}
              onConvertMilestone={convertProjectMilestone}
              onReorderMilestones={reorderMilestones}
              onDelete={removeProject}
              onToggleFavorite={toggleProjectFavorite}
              onSetSubscriptionEvents={setProjectSubscriptionEvents}
              onCreateReminder={addProjectReminder}
              onCreateSavedView={addSavedView}
              onUpdateSavedView={changeSavedView}
              onDeleteSavedView={async (view) => {
                await removeSavedViewOnly(view);
                navigateTo(
                  projectPath(data.workspace.urlKey, selectedProject, "issues"),
                  { replace: true },
                );
              }}
              onOpenIssue={openIssue}
              onUpdateIssue={(id, input, record) => record ? updateIssueById(record, input) : updateIssueFromPage(id, input)}
              onDeleteIssues={deleteIssuesFromPage}
              onCreateIssue={(projectId, projectMilestoneId, context) => {
                setCreateProjectId(projectId);
                setCreateProjectMilestoneId(projectMilestoneId);
                openCreateIssue(projectCreateIssueContext(data, projectId, projectMilestoneId, context));
              }}
              onOpenSidebar={() => setMobileSidebarOpen(true)}
            />
          )}
        {page === "issue-detail" && !triageIssueTeam && renderIssuePane(false)}
        {routeScopeValid && page === "not-found" && <RouteNotFound onOpenSidebar={() => setMobileSidebarOpen(true)} />}
        {routeScopeValid && page === "cycle-detail" && !selectedCycle && (
          <RouteNotFound
            onOpenSidebar={() => setMobileSidebarOpen(true)}
            title="Cycle not found"
            description="This cycle does not exist or is no longer available."
          />
        )}
        {routeScopeValid && page === "project-detail" && !selectedProject && (
          <RouteNotFound
            onOpenSidebar={() => setMobileSidebarOpen(true)}
            title="Project not found"
            description="This project does not exist or is no longer available."
          />
        )}
        {routeScopeValid &&
          route.kind === "project-saved-view" &&
          selectedProject &&
          !selectedProjectFacetView && (
            <RouteNotFound
            onOpenSidebar={() => setMobileSidebarOpen(true)}
              title="Project view not found"
              description="This project view does not exist or is no longer available."
            />
          )}
        {routeScopeValid &&
          page === "initiative-detail" &&
          !selectedInitiative && (
            <RouteNotFound
            onOpenSidebar={() => setMobileSidebarOpen(true)}
              title="Initiative not found"
              description="This initiative does not exist or is no longer available."
            />
          )}
        {routeScopeValid &&
          (route.kind === "workspace-saved-view" ||
            route.kind === "team-saved-view") &&
          !selectedSavedView && (
            <RouteNotFound
            onOpenSidebar={() => setMobileSidebarOpen(true)}
              title="View not found"
              description="This saved view does not exist or is no longer available."
            />
          )}
        {routeScopeValid &&
          isProjectsSavedRoute &&
          !selectedProjectSavedView && (
            <RouteNotFound
            onOpenSidebar={() => setMobileSidebarOpen(true)}
              title="Project view not found"
              description="This project view does not exist or is no longer available."
            />
          )}
      </></TeamPagesLayout>)}
      <Suspense fallback={null}>
        {selected.size > 0 && (
          <BulkActionBar
            selected={selected}
            count={selected.size}
            data={data}
            onUpdate={batchUpdate}
            onToggleLabel={batchToggleLabel}
            onDelete={batchDelete}
            onClear={() => setSelected(new Set())}
          />
        )}
      </Suspense>
      {data.resourceDetailsOmitted && (page === 'project-detail' || page === 'document-detail' && !pageDocument && !openingSearchDocument) && <main className="main-panel" aria-busy="true"><div role="status">Loading…</div></main>}
      <Suspense fallback={null}>
      {toolbarAgentSession && (
        <AgentChatPanel
          key={`${data.workspace.id}:${data.viewer.id}`}
          data={data}
          initialSession={toolbarAgentSession}
          issues={toolbarAgentIssues}
          open
          onClose={() =>
            setClosedAgentSessionIds((current) =>
              new Set(current).add(toolbarAgentSession.id),
            )
          }
          onSessionChange={(next, ratedMessageId) =>
            setData((current) =>
              current
                ? {
                    ...current,
                    agentSessions: current.agentSessions.map((item) =>
                      item.id === next.id ? ratedMessageId ? mergeAgentSession(item, next, ratedMessageId) : next : item,
                    ),
                  }
                : current,
            )
          }
          onSessionDeleted={removeAgentSession}
          onSessionRestored={restoreAgentSessionInUi}
          onOpenFullPage={(session) => {
            if (!session) {
              navigateTo(agentPath(data.workspace.urlKey));
              return;
            }
            void updateAgentSessionRequest(session.id, {
              location: "page",
            }).then((next) => {
              setData((current) =>
                current
                  ? {
                      ...current,
                      agentSessions: current.agentSessions.map((item) =>
                        item.id === next.id ? next : item,
                      ),
                    }
                  : current,
              );
              navigateTo(agentPath(data.workspace.urlKey, next.slugId));
            });
          }}
        />
      )}
      </Suspense>
      {agentButtons}
      <AgentChatHistoryPopover
        key={data.workspace.id + "/" + data.viewer.id}
        removed={historyRemoved}
        anchorRef={chatHistoryButtonRef}
        onClose={(options) => {
          setHistoryRemoved(undefined);
          if (options?.restoreFocus) chatHistoryButtonRef.current?.focus();
        }}
        onSelect={(session) => {
          // Like the reference app: the chat opens in the floating chat on the current page; the page does not change.
          setClosedAgentSessionIds((current) => new Set(current).add(session.id));
          setFloatingAgentRequest(undefined);
          setFloatingAgentSession(session);
          setFloatingAgentOpen(true);
        }}
        open={chatHistoryOpen}
        related={
          page === "project-detail" && selectedProject
            ? { type: "project", id: selectedProject.id }
            : page === "initiative-detail" && selectedInitiative
              ? { type: "initiative", id: selectedInitiative.id }
              : page === "document-detail" && selectedDocument
                ? { type: "document", id: selectedDocument.id }
                : selectedIssue
                  ? { type: "issue", id: selectedIssue.id }
                  : undefined
        }
        sessions={data.agentSessions}
        toolbarSessionIds={[toolbarAgentSession?.id, floatingAgentSession?.id].filter((id): id is string => Boolean(id))}
      />
    </>, floatingChat(page), commandDialogs
  );
}

function readInsightDrillFilters(
  search: string,
): NonNullable<Dashboard["filters"]> | undefined {
  try {
    const value = JSON.parse(
      new URLSearchParams(search).get("insightFilter") ?? "null",
    ) as Dashboard["filters"] | null;
    return value && typeof value === "object" ? value : undefined;
  } catch {
    return undefined;
  }
}

function pageForRoute(route: AppRoute): PageId | "not-found" {
  if (route.kind === "inbox") return "inbox";
  if (route.kind === "search") return "search";
  if (
    route.kind === "diary" ||
    route.kind === "meeting" ||
    route.kind === "meetings" ||
    route.kind === "automations" ||
    route.kind === "automation-new" ||
    route.kind === "automation-detail" ||
    route.kind === "automation-runs" ||
    route.kind === "label" ||
    route.kind === "new-issue"
  )
    return "workspace-issues";
  if (route.kind === "pulse") return "pulse";
  if (route.kind === "my-issues") return "my-issues";
  if (route.kind === "reviews" || route.kind === "review") return "reviews";
  // The team board is the team issue view with the board layout (the reference app `/team/:key/board`).
  if (route.kind === "team-issues" || route.kind === "team-board") return "team-issues";
  if (
    route.kind === "team-overview" ||
    route.kind === "team-documents" ||
    route.kind === "team-loops" ||
    route.kind === "team-members" ||
    route.kind === "team-triage" ||
    route.kind === "team-updates" ||
    route.kind === "team-update" ||
    route.kind === "team-resources" ||
    route.kind === "team-links"
  )
    return "team-overview";
  if (route.kind === "team-cycles") return "cycles";
  if (route.kind === "cycle" || route.kind === "cycle-upcoming")
    return "cycle-detail";
  if (route.kind === "workspace-issues") return "workspace-issues";
  if (route.kind === "workspace-members") return "members";
  if (route.kind === "member-profile") return "members";
  if (route.kind === "workspace-customers") return "customers";
  if (route.kind === "customer") return "customer-detail";
  if (route.kind === "documents") return "documents";
  if (route.kind === "analytics") return "analytics";
  if (route.kind === "dashboards") return "analytics";
  if (route.kind === "document") return "document-detail";
  if (route.kind === "drafts") return "drafts";
  if (route.kind === "agent") return "agent";
  if (route.kind === "coding-session") return "coding-session";
  if (route.kind === "loops" || route.kind === "loop-editor" || route.kind === "loop" || route.kind === "loop-run") return "loops";
  if (
    route.kind === "releases" ||
    route.kind === "release-pipeline" ||
    route.kind === "release" ||
    route.kind === "release-note"
  )
    return "releases";
  if (route.kind === "asks") return "asks";
  if (route.kind === "team-archive") return "team-archive";
  if (route.kind === "workspace-teams") return "teams";
  if (route.kind === "team-saved-view") return "team-issues";
  if (route.kind === "workspace-saved-view") return "workspace-issues";
  if (
    route.kind === "workspace-views" ||
    route.kind === "workspace-views-new" ||
    route.kind === "team-views" ||
    route.kind === "team-views-new"
  )
    return "views";
  if (
    route.kind === "projects" ||
    route.kind === "team-projects" ||
    route.kind === "projects-new-view" ||
    route.kind === "projects-saved-view" ||
    route.kind === "team-projects-new-view" ||
    route.kind === "team-projects-saved-view"
  )
    return "projects";
  if (route.kind === "initiatives" || route.kind === "team-initiatives")
    return "initiatives";
  if (route.kind === "initiative") return "initiative-detail";
  if (route.kind === "project" || route.kind === "project-saved-view")
    return "project-detail";
  if (route.kind === "issue") return "issue-detail";
  return "not-found";
}

function MainIssuePanel({ children, ...props }: React.HTMLAttributes<HTMLElement>) {
  return <main className="main-panel issue-panel" {...props}>{children}</main>;
}
/** The issue view inside the Triage page's right pane. */
function TriageIssuePanel({ children, ...props }: React.HTMLAttributes<HTMLElement>) {
  return <div className="flow-triage-issue-panel" {...props}>{children}</div>;
}
/** The team Triage page an issue was opened from, if its navigation origin is one. */
function triageOrigin(state: unknown, workspace: string) {
  const origin = navigationReturnPath(state, workspace, "");
  if (!origin) return undefined;
  const url = new URL(origin, "https://flow.invalid");
  const parsed = parseAppRoute(url.pathname, url.search);
  return parsed.kind === "team-triage" ? parsed : undefined;
}
// Keep the detail element stable when a group read finishes. Only the pickers consume it.
function PreviewCycleProgress({ data, issue, children }: { data: BootstrapData; issue: Issue; children: React.ReactNode }) {
  const progress = usePreviewCycleProgress(data, issue);
  return <CycleProgressContext.Provider value={progress}>{children}</CycleProgressContext.Provider>;
}

type IssueDetailsProps = Omit<React.ComponentProps<typeof DetailPane>, "comments" | "activities" | "onClose"> & { historyUnverified?: boolean; onClose: (reason?: "removed") => void };

function useIssueAccess(data: BootstrapData | null, issueId?: string, onIssueAccessLost?: (id: string) => void) {
  const workspaceKey = data?.workspace.urlKey;
  const access = useRef<AbortController | undefined>(undefined);
  useEffect(() => {
    if (!issueId) return;
    const visit = access.current = new AbortController();
    return () => visit.abort();
  }, [issueId, workspaceKey, data?.viewer.id]);
  const lost = useStableCallback((id = issueId) => {
    if (!issueId || id !== issueId || !access.current || access.current.signal.aborted) return;
    access.current.abort();
    discardLocalIssueHistory(issueId, localSliceScope(data));
    onIssueAccessLost?.(issueId);
    window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey, removedIssueIds: [issueId] } }));
  });
  return { access, lost };
}

function IssuePreview({ requests, enabled, checkpoint, ...props }: IssueDetailsProps & {
  requests: IssueHistoryRequests;
  enabled: boolean;
  checkpoint: boolean;
}) {
  const { data, issue, onIssueUpdated, onIssueAccessLost } = props;
  const { id: issueId, isSummary, needsDetailRefresh } = issue;
  const workspaceKey = data.workspace.urlKey;
  const [ready, setReady] = useState(false);
  const { access, lost } = useIssueAccess(data, issueId, onIssueAccessLost);
  useEffect(() => {
    const release = retainOpenIssueDetail(issueId);
    // Key repeats change the selection faster than a reader can use the detail.
    const timer = setTimeout(() => setReady(true), 120);
    return () => { clearTimeout(timer); release(); };
  }, [issueId]);
  const history = useIssueHistory({ requests, data, issue, enabled: enabled && ready, checkpoint, preview: true, access, onAccessLost: lost });
  const updated = useLatestRef(onIssueUpdated);
  useEffect(() => {
    if (!ready || !enabled || !access.current || !(isSummary || needsDetailRefresh)) return;
    const controller = new AbortController();
    const signal = AbortSignal.any([controller.signal, access.current.signal]);
    void fetchIssueRecord(issueId, signal, workspaceKey).then(loaded => {
      if (!signal.aborted) updated.current?.(loaded);
    }).catch(error => {
      if (!signal.aborted && error instanceof ApiError && [403, 404].includes(error.status)) lost();
    });
    return () => controller.abort();
  }, [access, updated, lost, enabled, ready, isSummary, issueId, needsDetailRefresh, workspaceKey]);
  return <IssueDetails {...props} {...history.props} onIssueAccessLost={lost}/>;
}

function IssueDetails(props: IssueDetailsProps) {
  const { data: snapshot, issue, onNavigateIssue, onIssueUpdated, onIssueAccessLost, historyUnverified, ...detailProps } = props;
  const data: BootstrapData = historyUnverified ? { ...snapshot, comments: {}, activities: {}, issueHistoryCursors: {} } : snapshot;
  const issueId = issue.id;
  const workspaceKey = data.workspace.urlKey;
  const removed = useRef(false);
  const update = useStableCallback((input: IssueUpdateInput) => removed.current ? Promise.reject(new ApiError("Issue removed", 404)) : props.onUpdate(input));
  useEffect(() => {
    const closeRemoved = ({ detail }: CustomEvent<IssueQueryInvalidation>) => {
      if (detail?.workspaceKey !== workspaceKey || (detail.issueId && !detail.eventId) || !detail.removedIssueIds?.includes(issueId)) return;
      removed.current = true;
      props.onClose("removed");
    };
    window.addEventListener(ISSUE_QUERY_INVALIDATED, closeRemoved as EventListener);
    return () => window.removeEventListener(ISSUE_QUERY_INVALIDATED, closeRemoved as EventListener);
  }, [issueId, workspaceKey, props]);
  useEffect(() => {
    const openParent = (event: Event) => {
      if (event.defaultPrevented || !issue.parentId || !onNavigateIssue) return;
      event.preventDefault();
      const parent = data.issues.find(item => item.id === issue.parentId);
      if (parent) onNavigateIssue(parent, { ancestor: true });
      else void fetchIssueRecord(issue.parentId).then(record => onNavigateIssue(record, { ancestor: true })).catch(() => undefined);
    };
    window.addEventListener('flow:open-parent-issue', openParent);
    return () => window.removeEventListener('flow:open-parent-issue', openParent);
  }, [data.issues, issue.parentId, onNavigateIssue]);
  return (
    <DetailPane
      {...detailProps}
      onUpdate={update}
      data={data}
      issue={issue}
      onNavigateIssue={onNavigateIssue}
      onIssueUpdated={onIssueUpdated}
      onIssueAccessLost={onIssueAccessLost}
      comments={data.comments[issueId] || []}
      activities={data.activities[issueId] || []}
    />
  );
}
/** Replaces (or adds) one agent chat in the workspace data; no session removes it. */
function withAgentSession(data: BootstrapData, id: string, session?: AgentSession): BootstrapData {
  const sessions = data.agentSessions ?? [];
  const agentSessions = !session ? sessions.filter(item => item.id !== id)
    : sessions.some(item => item.id === id) ? sessions.map(item => item.id === id ? session : item) : [...sessions, session];
  return { ...data, agentSessions };
}
/** ⌘K "Enable Pulse" / "Disable Pulse" (admins); disabling asks first, like the settings page. */
async function togglePulseFeature(workspaceKey: string, enable: boolean, schedule?: string) {
  if (!enable && !(await confirmAction("Disable Pulse for entire workspace?", { confirmLabel: "Disable", danger: true }))) return;
  try {
    await updateWorkspacePreferences(enable && !schedule ? { featureFlags: { pulse: true }, featureSettings: { pulseWorkspaceSchedule: "daily" } } : { featureFlags: { pulse: enable } }, workspaceKey);
    toast.success(enable ? "Pulse enabled" : "Pulse disabled");
  } catch (error) {
    toast.error(error instanceof Error ? error.message : "Could not update Pulse");
  }
}
function isEditableTarget(target: EventTarget | null) {
  return (
    target instanceof HTMLInputElement ||
    target instanceof HTMLTextAreaElement ||
    (target instanceof HTMLElement && (target.isContentEditable || Boolean(target.closest('select,[contenteditable="true"],[role="textbox"],[role="searchbox"]'))))
  );
}
function hasOpenShortcutScope(ignoreFloatingChat = false) {
  const visible = (element: HTMLElement) => {
    if (ignoreFloatingChat && element.hasAttribute('data-agent-panel')) return false;
    const style = getComputedStyle(element);
    return style.display !== 'none' && style.visibility !== 'hidden' && element.getBoundingClientRect().width > 0;
  };
  if ([...document.querySelectorAll<HTMLElement>('[role="dialog"], [role="menu"][data-state="open"]')].some(visible)) return true;
  return [...document.querySelectorAll<HTMLElement>('[data-radix-popper-content-wrapper]:not(:has(> [role="tooltip"]))')].some(visible);
}
function applyOptimisticIssue(
  issue: Issue,
  input: IssueUpdateInput,
  data: BootstrapData | null,
  updatedAt = new Date().toISOString(),
): Issue {
  const next: Issue = { ...issue, updatedAt };
  if (input.title !== undefined) next.title = input.title;
  if (input.description !== undefined) next.description = input.description;
  if (input.descriptionState !== undefined)
    next.descriptionState = input.descriptionState;
  if (input.teamId !== undefined)
    next.team = data?.teams.find((item) => item.id === input.teamId) ?? next.team;
  if (input.priority !== undefined) {
    next.priority = input.priority;
    next.priorityLabel =
      ["No priority", "Urgent", "High", "Medium", "Low"][input.priority] ??
      "No priority";
  }
  const moved = next.team.id !== issue.team.id;
  if (input.estimate !== undefined || moved) {
    const settings = data
      ? resolvedTeamSettings(data.teamSettings, next.team.id)
      : undefined;
    if (moved && settings?.estimateType === "notUsed") {
      next.pendingEstimate = true;
      next.estimate = undefined;
    } else if (input.estimate !== undefined) {
      next.pendingEstimate = true;
      next.estimate = input.estimate < 0 || (input.estimate === 0 && !settings?.estimateAllowZero) ? undefined : input.estimate;
    }
  }
  if (input.stateId !== undefined)
    next.state =
      data?.states.find((item) => item.id === input.stateId) ?? next.state;
  if (input.assigneeId !== undefined)
    next.assignee = input.assigneeId
      ? data?.users.find((item) => item.id === input.assigneeId)
      : undefined;
  if (input.delegateId !== undefined)
    next.delegate = input.delegateId
      ? data?.users.find((item) => item.id === input.delegateId)
      : undefined;
  if (input.projectId !== undefined) {
    const project = data?.projects.find((item) => item.id === input.projectId);
    next.project = project
      ? {
          id: project.id,
          name: project.name,
          icon: project.icon,
          color: project.color,
        }
      : undefined;
  }
  if (input.projectMilestoneId !== undefined)
    next.projectMilestoneId = input.projectMilestoneId || undefined;
  if (input.cycleId !== undefined) next.cycleId = input.cycleId || undefined;
  if (input.dueDate !== undefined) next.dueDate = input.dueDate || undefined;
  if (input.labelIds !== undefined) {
    const catalog = new Map(
      [...(data ? labelsForResource(data.labels, "issue", data.labelGroups) : []), ...issue.labels].map(
        (item) => [item.id, item],
      ),
    );
    next.labels = (input.labelIds ?? []).flatMap((id) => {
      const label = catalog.get(id);
      return label ? [label] : [];
    });
  }
  if (input.subscriberIds !== undefined)
    next.subscriberIds = input.subscriberIds;
  if (input.parentId !== undefined) next.parentId = input.parentId || undefined;
  if (input.recurrence !== undefined) {
    next.recurrence = input.recurrence || undefined;
    if (!input.recurrence) next.nextOccurrenceAt = undefined;
  }
  if (input.nextOccurrenceAt !== undefined)
    next.nextOccurrenceAt = input.nextOccurrenceAt || undefined;
  if (input.icon !== undefined) next.icon = input.icon.trim() || undefined;
  if (input.snoozedUntil !== undefined)
    next.snoozedUntil = input.snoozedUntil.trim() || undefined;
  if (input.sortOrder !== undefined) next.sortOrder = input.sortOrder;
  if (input.archived !== undefined)
    next.archivedAt = input.archived ? updatedAt : undefined;
  if (input.descriptionData !== undefined || input.contentState !== undefined) {
    next.documentContent = {
      id: issue.documentContent?.id ?? `document_content_${issue.id}`,
      version: (issue.documentContent?.version ?? 0) + 1,
      content: input.description ?? issue.description,
      contentState:
        input.contentState ?? issue.documentContent?.contentState ?? "",
      contentData:
        input.descriptionData ?? issue.documentContent?.contentData ?? {},
      updatedAt: next.updatedAt,
    };
  }
  return next;
}

export default App;

/** The reference app `issueIdentifiers` view: `?ids=ENG-1,ENG-2` narrows the workspace issue view to those issues. */
function issueIdentifierScope(raw: string | null) {
  const identifiers = [...new Set((raw ?? "").split(/[\s,]+/).map((value) => value.trim().toUpperCase()).filter(Boolean))].slice(0, 500);
  if (!identifiers.length) return {};
  const wanted = new Set(identifiers);
  return {
    preferenceScope: "identifiers",
    defaultDisplayOverrides: { showTriageIssues: true },
    resourceHeader: { title: `${identifiers.length} ${identifiers.length === 1 ? "issue" : "issues"}` },
    scopeFilter: (issue: Issue) => wanted.has(issue.identifier.toUpperCase()),
    scopeConditions: [{ field: "identifier", operator: "in", values: identifiers }],
  };
}

/** Local mirror of DELETE /api/subscriptions/{type}/{id}: the server keeps a Pulse subscribe or opt-out. */
function withGenericSubscriptionRemoved(state: BootstrapData, type: string, id: string, response: unknown): BootstrapData {
  const mine = (item: BootstrapData["subscriptions"][number]) => item.userId === state.viewer.id && item.resourceType === type && item.resourceId === id;
  const kept = subscriptionAfterGenericDelete(state.subscriptions.find(mine), response);
  const rest = state.subscriptions.filter((item) => !mine(item));
  return { ...state, subscriptions: kept ? [kept, ...rest] : rest };
}
