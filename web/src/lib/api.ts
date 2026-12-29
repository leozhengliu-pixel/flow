import { readHistory } from "./history-page";
import { localDay } from '@/lib/calendar-day'
import { endIssueDraftSession, issueDraftPrefix } from './composer-drafts'
import { keepTitleRecovery } from './issue-title-recovery'
import { trackUserSettingsWrite } from './user-settings-overrides';
import { clearNavigationCache } from "./navigation-cache";
import { toast } from "@/lib/toast";
import { confirmAction } from "@/components/ui/action-dialog-service";
import { translateToChinese } from "@/i18n/translate";
import { beginSessionFlush, endsSession, hasRetainedEdits, needsViewerCheck, registerSessionCacheClearer } from "@/lib/session-cache-registry";
import { captureLocalStoreBootstrap } from '@/lib/local-store-bootstrap'
import { beginProjectRead, type beginProjectEdit } from './project-journal'
import { confirmAuthSession, markSignedOut } from './api-startup'
import { announceSessionChange, clearLocalStores, localViewer, onLocalStoreSessionEnd, requireLogoutViewerCheck, verifyViewer } from '@/lib/local-store-db'
import { createSerialSave, enqueueDocumentWrite } from '@/lib/serial-save'
import type {
  ThreadSubscription,
  ThreadSubscriptionState,
  AccountSessionInfo,
  AgentMessageAttachment,
  APIKey,
  Ask,
  Attachment,
  AuthSession,
  BootstrapData,
  DocumentRevision,
  CodeReview,
  ReviewImportResult,
  ReviewImportRepository,
  ReviewImportStatus,
  CommitSigningKey,
  Comment,
  Customer,
  CustomerMutationInput,
  CustomerRequest,
  CustomEmoji,
  Cycle,
  CycleMutationInput,
  CycleSettings,
  CycleSettingsMutationInput,
  Draft,
  ExportJob,
  Favorite,
  ImportJob,
  Initiative,
  InitiativeMutationInput,
  InitiativeResource,
  InitiativeUpdate,
  IntegrationConnection,
  JiraLink,
  Invitation,
  InvitationPreview,
  SCIMToken,
  ReviewCommentSide,
  WebhookFailureEvent,
  WebhookDelivery,
  WebhookDeliveryPage,
  ApplicationWebhookSettings,
  OAuthSyncGroupRequest,
  WorkspaceInviteLink,
  InviteLinkPreview,
  Issue,
  IssueQueryPage,
  IssueLabel,
  IssueRelation,
  IssueRelationType,
  IssueSuggestion,
  IssueSuggestionPreview,
  IssueTemplate,
  IssueTemplateMutationInput,
  IssueUpdateInput,
  FlowDocument,
  LabelGroup,
  Loop,
  LoopAttachment,
  LoopConfig,
  LoopOutputContract,
  LoopRun,
  LoopTemplate,
  LoopVersion,
  MigrationEntityMapping,
  MigrationJob,
  Notification,
  NotificationDelivery,
  NotificationList,
  NotificationMutationInput,
  NotificationPreferences,
  OAuthApplication,
  OAuthAppManifest,
  OAuthAppManifestIssue,
  OAuthAppManifestValidation,
  OAuthAuthorization,
  Passkey,
  Presence,
  Project,
  ProjectMilestone,
  ProjectResource,
  ProjectStatus,
  ProjectTemplate,
  ProjectUpdate,
  Release,
  ReleasePipeline,
  ReleasePipelineAccessKey,
  SavedView,
  SavedViewMutationInput,
  SearchResourceType,
  SearchResponse,
  SLARule,
  Subscription,
  Team,
  DeletedTeam,
  TeamDefaultFavorite,
  TeamRole,
  TeamSettings,
  TeamSettingsMutationInput,
  User,
  UserSettings,
  Webhook,
  WorkflowState,
  Workspace,
  WorkspaceMember,
  WorkspaceMembership,
  WorkspaceMutationInput,
  WorkspaceRole,
  WorkspaceSettings,
} from "@/types/flow";
import type { ApplicationInstallation } from "@/lib/application-agents";
import { rememberTrashRetention } from "@/lib/trash-retention";
import { rememberUploadLimit } from "@/lib/upload-limit";
import { rememberChatPlatform } from "@/lib/chat-platform-cache";
import { markSuspendedMembersInactive } from "@/lib/people";
import { decodeBase64Url, encodeBase64Url } from "@/lib/webauthn";
import { apiFetch, ApiError as PulseApiError, currentWorkspaceKey, currentWriteSession, jsonRequest, request, requestRetryingBusy } from "@/lib/api-client";
import { queueIssuesWrite, queueIssueUpdate, queueIssueWrite } from "@/lib/issue-mutation-queue";
import { modelChanges, modelManifest, modelRecordBatch, modelRecordPage, wireRecordKind, type SyncWireRecord } from '@/lib/sync-wire';

export { ApiError, realtimeClientId } from "@/lib/api-client";
import type {
  ProjectCreateInput,
  ProjectMutationInput,
} from "@/components/projects-page/projects-page";
import type { DocumentTemplate } from "@/types/flow";
import type {
  CursorPage,
  Dashboard,
  DashboardWidget,
  DocumentPermission,
  DashboardWidgetResult,
  FeedItem,
  FilterSuggestion,
  Meeting,
  SemanticSearchResponse,
  WorkspacePost,
} from "@/types/flow";
import type {
  AuthIdentity,
  GitAutomationState,
  IdentityProvider,
  IntegrationDelivery,
  TargetBranch,
} from "@/types/flow";
import type {
  EmailIntakeAddress,
  PushSubscription,
  TriageResponsibility,
  TriageRoutingRule,
  WorkflowAction,
  WorkflowDefinition,
  WorkflowRun,
} from "@/types/flow";

export { fetchAccountBootstrap, fetchAuthSession } from './api-startup';
export function setLastWorkspace(workspaceKey: string): Promise<void> {
  return request(
    "/api/account/last-workspace",
    jsonRequest("PUT", { workspaceKey }),
  );
}
export type AuthProviderConfig = {
  email: boolean;
  /** The deployment's default language (defaults.user.language of the server's config file), when configured. */
  defaultLanguage?: "en-US" | "zh-CN";
  providers: Array<{
    id: "google" | "oidc" | "saml";
    name: string;
    startUrl: string;
  }>;
};
export function fetchAuthProviders(): Promise<AuthProviderConfig> {
  return request("/api/auth/providers");
}
export function registerAccount(input: {
  invitationToken?: string;
  name: string;
  email: string;
  password: string;
}): Promise<{
  user: AuthSession["user"];
  verificationRequired: boolean;
  verificationToken?: string;
}> {
  return request("/api/auth/register", jsonRequest("POST", input));
}
export function verifyEmail(token: string): Promise<{ verified: boolean }> {
  return request("/api/auth/verify-email", jsonRequest("POST", { token }));
}
export function resendVerification(
  email: string,
  invitationToken?: string,
): Promise<{ sent: boolean; verificationToken?: string }> {
  return request(
    "/api/auth/resend-verification",
    jsonRequest("POST", { email, invitationToken }),
  );
}
export function loginAccount(
  email: string,
  password: string,
): Promise<AuthSession> {
  return confirmAuthSession(request<AuthSession>("/api/auth/login", jsonRequest("POST", { email, password })));
}
let logoutTitles: Map<string, string> | undefined;
export function recordTitleDuringLogout(key: string, title: string) {
  logoutTitles?.set(key, title);
}
let pendingLogout: Promise<void | false> | undefined;
let logoutRetry: AbortController | undefined;
registerSessionCacheClearer((_, workspace) => { if (endsSession(workspace)) logoutRetry?.abort(); });
export function logoutAccount(onConfirmed?: () => void) {
  if (pendingLogout) return pendingLogout;
  const retry = logoutRetry = new AbortController();
  const cancel = () => retry.abort();
  const stop = onLocalStoreSessionEnd(cancel, undefined, cancel);
  async function attempt(): Promise<void | false> {
    try { return await logoutOnce(onConfirmed); }
    catch (error) {
      if (!(error instanceof PulseApiError && error.code === "logout_timeout")) throw error;
      // The write hold has ended. A retry must flush any new edits too.
      const t = document.documentElement.dataset.locale === "zh-CN" ? translateToChinese : (text: string) => text;
      const again = await confirmAction(t("Logging out took too long"), {
        signal: retry.signal, confirmLabel: t("Try again"), cancelLabel: t("Cancel"),
      });
      return again && !retry.signal.aborted ? attempt() : false;
    }
  }
  return pendingLogout = attempt().finally(() => { stop(); logoutRetry = pendingLogout = undefined; });
}
async function logoutOnce(onConfirmed?: () => void): Promise<void | false> {
  const viewerId = localViewer; // Unknown: clear every issue draft and coding queue.
  let ended = false;
  let asking = false;
  // A viewer notice cancels sign-out immediately. Waiting edits still
  // belong to the current session until the viewer check confirms a change.
  const notice = new AbortController();
  const session = currentWriteSession(notice.signal);
  const stop = onLocalStoreSessionEnd(() => { if (asking) notice.abort(); else ended = true; }, undefined, () => notice.abort());
  let flush: ReturnType<typeof beginSessionFlush> | undefined;
  try {
    const t = document.documentElement.dataset.locale === "zh-CN" ? translateToChinese : (text: string) => text;
    if (!verifyViewer && localViewer && needsViewerCheck()) requireLogoutViewerCheck(localViewer, session);
    const checking = verifyViewer?.();
    if (checking) await checking;
    if (session.aborted) return false;
    if (verifyViewer || (!localViewer && needsViewerCheck())) { toast.error(t("Could not log out")); return false; }
    flush = beginSessionFlush();
    const saved = await flush.saved;
    if (session.aborted) return ended && !notice.signal.aborted ? undefined : false;
    asking = true;
    if (!saved && !ended && !(await confirmAction(t(hasRetainedEdits() ? "Log out?" : "Discard changes?"), {
      signal: session,
      description: t("Could not save your changes"),
      confirmLabel: t("Log out"),
      cancelLabel: t("Cancel"),
    }))) return false;
    if (session.aborted) return false;
    logoutTitles = new Map();
    await request("/api/auth/logout", { method: "POST" }).catch(error => {
      if (!(error instanceof PulseApiError && error.status === 401)) throw error;
    });
    if (session.aborted) return false;
    for (const [key, title] of logoutTitles) keepTitleRecovery(key, title);
    endIssueDraftSession();
    markSignedOut();
    onConfirmed?.();
    announceSessionChange();
    // The page's confirmation callback may have already cleared this session.
    if (!session.aborted) clearNavigationCache();
  } finally {
    logoutTitles = undefined;
    stop();
    flush?.release();
  }
  try {
    await clearLocalStores('session-ended');
    const { ClientStorage } = await import("@/lib/client-storage");
    ClientStorage.clearAllNonAuthData(viewerId, viewerId && issueDraftPrefix(viewerId));
  } catch {
    // The server confirmed sign-out. The page must finish leaving even if local cleanup failed.
  }
}
export function forgotPassword(
  email: string,
): Promise<{ sent: boolean; resetToken?: string }> {
  return request("/api/auth/forgot-password", jsonRequest("POST", { email }));
}
export function resetPassword(
  token: string,
  password: string,
): Promise<{ reset: boolean }> {
  return request(
    "/api/auth/reset-password",
    jsonRequest("POST", { token, password }),
  );
}

export function tokenAuthLogin(input: {
  email: string
  authToken: string
  service?: string
  inviteLink?: string
  forceReauth?: boolean
}): Promise<AuthSession> {
  return confirmAuthSession(request<AuthSession>('/api/auth/token-login', jsonRequest('POST', input)))
}

export function requestMagicLink(email: string): Promise<{ sent: boolean; loginToken?: string }> {
  return request('/api/auth/magic-link', jsonRequest('POST', { email }))
}
export function fetchInvitationPreview(
  token: string,
): Promise<InvitationPreview> {
  return request(`/api/invitations/preview/${encodeURIComponent(token)}`);
}
export function acceptInvitation(
  token: string,
): Promise<import("@/types/flow").WorkspaceMembership> {
  return request("/api/invitations/accept", jsonRequest("POST", { token }));
}

export function fetchInviteLinkPreview(token: string): Promise<InviteLinkPreview> {
  return request(`/api/invite-links/preview/${encodeURIComponent(token)}`);
}

export function joinOrganization(token: string): Promise<WorkspaceMembership> {
  return request("/api/invite-links/join", jsonRequest("POST", { token }));
}

export function fetchWorkspaceInviteLink(
  workspaceKey: string,
): Promise<WorkspaceInviteLink | { enabled: false }> {
  return request(`/api/workspaces/${encodeURIComponent(workspaceKey)}/invite-link`);
}

export function rotateWorkspaceInviteLink(
  workspaceKey: string,
): Promise<WorkspaceInviteLink> {
  return request(
    `/api/workspaces/${encodeURIComponent(workspaceKey)}/invite-link`,
    jsonRequest("POST", {}),
  );
}

export function disableWorkspaceInviteLink(workspaceKey: string): Promise<void> {
  return request(`/api/workspaces/${encodeURIComponent(workspaceKey)}/invite-link`, {
    method: "DELETE",
  });
}

export function listSCIMTokens(): Promise<SCIMToken[]> {
  return request("/api/scim/tokens");
}

export function createSCIMToken(input: { name: string }): Promise<SCIMToken> {
  return request("/api/scim/tokens", jsonRequest("POST", input));
}

export function revokeSCIMToken(id: string): Promise<void> {
  return request(`/api/scim/tokens/${encodeURIComponent(id)}`, { method: "DELETE" });
}

export function rotateSCIMToken(id: string): Promise<SCIMToken> {
  return request(`/api/scim/tokens/${encodeURIComponent(id)}/rotate`, {
    method: "POST",
  });
}

export function fetchOAuthApplicationFailures(
  id: string,
): Promise<WebhookFailureEvent[]> {
  return request(`/api/oauth-applications/${encodeURIComponent(id)}/failures`);
}

export function fetchOAuthSyncGroupRequests(
  id: string,
): Promise<OAuthSyncGroupRequest[]> {
  return request(`/api/oauth-applications/${encodeURIComponent(id)}/sync-groups`);
}

export function decideOAuthSyncGroupRequest(
  applicationId: string,
  requestId: string,
  input: { status: "approved" | "denied"; teamId?: string },
): Promise<OAuthSyncGroupRequest> {
  return request(
    `/api/oauth-applications/${encodeURIComponent(applicationId)}/sync-groups/${encodeURIComponent(requestId)}`,
    jsonRequest("POST", input),
  );
}
export function inviteMembers(
  workspaceKey: string,
  input: { emails: string[]; role: WorkspaceRole; teamIds: string[] },
): Promise<Invitation[]> {
  return request(
    `/api/workspaces/${encodeURIComponent(workspaceKey)}/invitations`,
    jsonRequest("POST", input),
  );
}
export function revokeInvitation(
  workspaceKey: string,
  invitationId: string,
): Promise<void> {
  return request(
    `/api/workspaces/${encodeURIComponent(workspaceKey)}/invitations/${encodeURIComponent(invitationId)}`,
    { method: "DELETE" },
  );
}
export function resendInvitation(
  workspaceKey: string,
  invitationId: string,
): Promise<Invitation> {
  return request(
    `/api/workspaces/${encodeURIComponent(workspaceKey)}/invitations/${encodeURIComponent(invitationId)}/resend`,
    { method: "POST" },
  );
}
export function updateMemberRole(
  workspaceKey: string,
  userId: string,
  role: WorkspaceRole,
): Promise<WorkspaceMember> {
  return request(
    `/api/workspaces/${encodeURIComponent(workspaceKey)}/members/${encodeURIComponent(userId)}`,
    jsonRequest("PATCH", { role }),
  );
}
export function updateMemberIdentity(
  workspaceKey: string,
  userId: string,
  input: { displayName?: string; username?: string; email?: string },
): Promise<WorkspaceMember> {
  return request(
    `/api/workspaces/${encodeURIComponent(workspaceKey)}/members/${encodeURIComponent(userId)}`,
    jsonRequest("PATCH", input),
  );
}
export function suspendMember(
  workspaceKey: string,
  userId: string,
): Promise<void> {
  return request(
    `/api/workspaces/${encodeURIComponent(workspaceKey)}/members/${encodeURIComponent(userId)}/suspend`,
    { method: "POST" },
  );
}
export function resumeMember(
  workspaceKey: string,
  userId: string,
): Promise<void> {
  return request(
    `/api/workspaces/${encodeURIComponent(workspaceKey)}/members/${encodeURIComponent(userId)}/resume`,
    { method: "POST" },
  );
}
export function removeMember(
  workspaceKey: string,
  userId: string,
): Promise<void> {
  return request(
    `/api/workspaces/${encodeURIComponent(workspaceKey)}/members/${encodeURIComponent(userId)}`,
    { method: "DELETE" },
  );
}
export function setTeamMembership(
  workspaceKey: string,
  teamId: string,
  userId: string,
  member: boolean,
  role: TeamRole = "member",
): Promise<void> {
  return request(
    `/api/workspaces/${encodeURIComponent(workspaceKey)}/teams/${encodeURIComponent(teamId)}/members/${encodeURIComponent(userId)}`,
    jsonRequest("PUT", { member, role }),
  );
}
export type BootstrapProjection = 'project-list' | 'issue-detail'

export function fetchSyncManifest(workspaceKey: string, signal?: AbortSignal, quiet?: boolean, surface?: 'projects-page' | 'initiatives-page'): Promise<import('@/types/flow').SyncManifest> {
  const url = `/api/sync/manifest${surface ? `?surface=${surface}` : ''}`
  const init = { headers: { 'X-Workspace-Key': workspaceKey }, signal, quiet }
  // Projects can load its authorized directory without this optional manifest.
  const pending = surface === 'projects-page'
    ? requestRetryingBusy<import('@/types/flow').SyncManifest>(url, init, 1)
    : request<import('@/types/flow').SyncManifest>(url, init)
  return pending.then(modelManifest)
}

export function fetchSyncRecords(workspaceKey: string, query: import('@/types/flow').SyncPageRequest, signal?: AbortSignal): Promise<import('@/types/flow').SyncRecordPage> {
  const params = new URLSearchParams({ kind: wireRecordKind(query.kind), limit: String(Math.max(1, Math.min(100, query.limit ?? 100))), maxBytes: String(Math.max(1, Math.min(256 * 1024, query.maxBytes ?? 256 * 1024))) })
  if (query.cursor) params.set('cursor', query.cursor)
  if (query.filter) params.set('filter', query.filter)
  if (query.order) params.set('order', query.order)
  return request<Omit<import('@/types/flow').SyncRecordPage, 'items'> & { items: SyncWireRecord[] }>(`/api/sync/records?${params}`, { headers: { 'X-Workspace-Key': workspaceKey }, signal }).then(modelRecordPage)
}

export function fetchSyncBatch(workspaceKey: string, keys: import('@/types/flow').RecordKey[], projection: 'summary' | 'detail', signal?: AbortSignal): Promise<import('@/types/flow').SyncRecordBatch> {
  if (keys.length > 50) return Promise.reject(new Error('Record batch exceeds 50 keys'))
  const init = jsonRequest('POST', { keys: keys.map(key => ({ ...key, kind: wireRecordKind(key.kind) })), projection })
  if (new TextEncoder().encode(String(init.body)).byteLength > 256 * 1024) return Promise.reject(new Error('Record batch exceeds byte budget'))
  return request<Omit<import('@/types/flow').SyncRecordBatch, 'items'> & { items: SyncWireRecord[] }>('/api/sync/batch', { ...init, headers: { 'X-Workspace-Key': workspaceKey, 'Content-Type': 'application/json' }, signal }).then(batch => modelRecordBatch(batch, projection))
}

export function fetchSyncChanges(workspaceKey: string, after: string, signal?: AbortSignal, surface?: 'projects-page' | 'initiatives-page'): Promise<import('@/types/flow').SyncChanges> {
  const params = new URLSearchParams({ after, limit: '100', maxBytes: String(256 * 1024) })
  if (surface) params.set('surface', surface)
  return request<import('@/types/flow').SyncChanges>(`/api/sync/changes?${params}`, { headers: { 'X-Workspace-Key': workspaceKey }, signal }).then(modelChanges)
}

export function fetchBootstrap(workspaceKey?: string, projection?: BootstrapProjection, signal?: AbortSignal, quiet?: boolean, onChangeCursor?: (cursor: string) => void): Promise<BootstrapData> {
  const headers: Record<string, string> = {}
  if (workspaceKey) headers['X-Workspace-Key'] = workspaceKey
  if (projection) headers['X-Flow-Projection'] = projection
  // The server bounds concurrent metadata loads and answers a crowd with 503 + Retry-After.
  const shadow = captureLocalStoreBootstrap(headers, projection)
  const read = workspaceKey ? beginProjectRead(workspaceKey, projection ? undefined : headers) : undefined
  // Fetch the viewer's current snapshot without queuing behind an HTTP cache fill.
  return requestRetryingBusy<BootstrapData>('/api/issue-records/bootstrap', {
    headers, signal, quiet, cache: 'no-store',
    onResponse(response) {
      shadow?.observe(response)
      read?.observe(response)
      const cursor = response.ok && response.headers?.get('X-Flow-Change-Cursor')
      if (cursor && /^\d+$/.test(cursor)) onChangeCursor?.(cursor)
    },
  }).then(normalizeBootstrapData).then(rememberTrashRetention).then(rememberUploadLimit).then(rememberChatPlatform)
    .then(data => shadow?.record(data) ?? data)
    .then(data => signal?.aborted ? data : read?.record(data) ?? data)
}
export type IssueQueryInput = {
  q?: string;
  includeSubTeams?: boolean;
  teamId?: string | string[];
  stateId?: string | string[];
  projectId?: string | string[];
  releaseId?: string;
  archived?: "true" | "false" | "all";
  filter?: Record<string, unknown>;
  cursor?: string;
  limit?: number;
  sort?: "priority" | "createdAt" | "updatedAt" | "title" | "sortOrder" | "customerCount" | "customerRevenue" | "customerImportantCount";
  direction?: "asc" | "desc";
  groupBy?: string;
  groupValue?: string;
  /** One group of several status IDs (a status that several team workflows share), instead of `groupValue`. */
  groupValues?: string[];
  /** `groupBy: 'cases'`: each row is in the group of the first case whose filter it matches (the Focus buckets). */
  groupCases?: { value: string; filter: Record<string, unknown> }[];
  /** `groupBy: 'labelGroup'`: the label group whose labels the issues group by. */
  labelGroupId?: string;
  includeTotal?: boolean;
  includeStatusHistory?: boolean;
  includeViewerActivity?: boolean;
  /** Nested sub-issues: sub-issues whose parent matches come with the parent's page (`descendants`), not as rows of their own. */
  nested?: boolean;
};

export function listIssueRecords(filters: IssueQueryInput = {}, signal?: AbortSignal, workspaceKey?: string): Promise<IssueQueryPage> {
  const params = new URLSearchParams()
  params.set('projection', 'list')
  for (const [key, value] of Object.entries(filters)) {
    if (value === undefined) continue
    params.set(key, key === 'filter' || key === 'groupCases' ? JSON.stringify(value) : Array.isArray(value) ? value.join(',') : String(value))
  }
  const workspace = workspaceKey || currentWorkspaceKey()
  const read = () => request<IssueQueryPage>(`/api/issue-records?${params}`, { signal, ...(workspace ? { headers: { 'X-Workspace-Key': workspace } } : {}) })
  const page = read()
  // Pickers and ID refreshes consume one window. Pagers pass cursor even on their first read and cache each page separately.
  const target = Math.min(filters.limit ?? 0, 500)
  if (target > 100 && !('cursor' in filters) && !filters.includeStatusHistory && !filters.includeViewerActivity && !filters.nested) {
    return page.then(async result => {
      const seen = new Set<string>()
      while (result.hasMore && result.items.length < target) {
        const cursor = result.nextCursor
        if (!cursor || seen.has(cursor)) throw new Error('Invalid issue cursor')
        seen.add(cursor)
        params.set('cursor', cursor)
        params.set('limit', String(target - result.items.length))
        const more = await read()
        result.items.push(...more.items)
        result.nextCursor = more.nextCursor
        result.hasMore = more.hasMore
      }
      return result
    })
  }
  if (!filters.includeViewerActivity) return page
  return page.then(result => {
    const decorate = (issue: Issue) => ({ ...issue, myActivityAt: result.viewerActivity?.[issue.id] })
    return { ...result, items: result.items.map(decorate), descendants: result.descendants?.map(decorate) }
  })
}

/** The reference app's per-project customers (requests on the project and its issues), sent with each page. */
export type ProjectCustomerSummary = { customers: Array<{ id: string; important?: boolean }>; unknownCustomer?: boolean }
export type ProjectQueryPage = { items: Project[]; nextCursor?: string; hasMore: boolean; total: number; customerSummaries?: Record<string, ProjectCustomerSummary>; customers?: Customer[] }
export type ProjectQueryInput = { q?: string; teamId?: string | string[]; archived?: 'true' | 'false' | 'all'; filter?: Array<{ field: string; operator: string; values: string[] }>; cursor?: string; limit?: number; includeTotal?: boolean }

export function listProjectRecords(filters: ProjectQueryInput = {}, signal?: AbortSignal, workspaceKey?: string): Promise<ProjectQueryPage> {
  const params = new URLSearchParams()
  for (const [key, value] of Object.entries(filters)) {
    if (value === undefined) continue
    params.set(key, key === 'filter' ? JSON.stringify(value) : Array.isArray(value) ? value.join(',') : String(value))
  }
  return request(`/api/projects${params.size ? `?${params}` : ''}`, { signal, ...(workspaceKey ? { headers: { 'X-Workspace-Key': workspaceKey } } : {}) })
}

/** `aggregate: 'estimatePoints'` adds each group's estimate point total (left out for a group without issues of a team that uses estimates). */
export type IssueRecordGroupsInput = IssueQueryInput & { aggregate?: 'estimatePoints' }
export type IssueRecordGroup = { value: string; count: number; estimatePoints?: number }

export function listIssueRecordGroups(filters: IssueRecordGroupsInput, signal?: AbortSignal, workspaceKey?: string): Promise<{ groups: IssueRecordGroup[] }> {
  return readIssueGroups(filters, signal, workspaceKey)
}

export type InsightCounts = {
  kind: 'insightCountsV1'; complete: true; slice: 'status' | 'statusType' | 'priority'; segment: 'none' | 'priority'; issueCount: number
  states: Pick<BootstrapData['states'][number], 'id' | 'name' | 'type' | 'color'>[]
  rows: { key: string; count: number }[]; segments: { key: string; count: number }[]
  cells: { row: string; segment: string; count: number }[]
}

export function listInsightCounts(scope: IssueQueryInput, axes: Pick<InsightCounts, 'slice' | 'segment'> & { hideEmptySlice?: boolean; hideEmptySegment?: boolean }, signal: AbortSignal, workspace: string) {
  return readIssueGroups<InsightCounts | { kind: 'insightCountsV1'; complete: false; fallback: 'pages' }>({ ...scope, ...axes, aggregate: 'insightCountsV1', groupBy: 'none' }, signal, workspace)
}

function readIssueGroups<T>(filters: Record<string, unknown>, signal?: AbortSignal, workspaceKey?: string): Promise<T> {
  const params = new URLSearchParams()
  for (const [key, value] of Object.entries(filters)) {
    if (value === undefined || key === 'cursor' || key === 'groupValue' || key === 'groupValues') continue
    params.set(key, key === 'filter' || key === 'groupCases' ? JSON.stringify(value) : Array.isArray(value) ? value.join(',') : String(value))
  }
  return request(`/api/issue-records/groups?${params}`, { signal, ...(workspaceKey ? { headers: { 'X-Workspace-Key': workspaceKey } } : {}) })
}

export function fetchIssueRecord(id: string, signal?: AbortSignal, workspaceKey?: string): Promise<Issue> {
  return request(`/api/issue-records/${encodeURIComponent(id)}`, { signal, ...(workspaceKey ? {headers:{'X-Workspace-Key':workspaceKey}} : {}) })
}

export type IssueHistoryPage = {comments: Comment[]; activities: BootstrapData['activities'][string]; commentsCursor?: string; activitiesCursor?: string}
export function fetchIssueHistory(id: string, signal?: AbortSignal, cursors?: { commentsCursor?: string; activitiesCursor?: string }, workspaceKey?: string): Promise<IssueHistoryPage> {
  const query = cursors ? `?${new URLSearchParams({ commentsCursor: cursors.commentsCursor || '-', activitiesCursor: cursors.activitiesCursor || '-' })}` : ''
  return request(`/api/issue-records/${encodeURIComponent(id)}/history${query}`, {
    signal, ...(workspaceKey ? { headers: { 'X-Workspace-Key': workspaceKey } } : {}),
  })
}
export function fetchIssueRelated(id: string, signal?: AbortSignal): Promise<Issue[]> {
  return readArrayPages<Issue>(`/api/issue-records/${encodeURIComponent(id)}/related`, currentWorkspaceKey(), signal)
}
export type SimilarIssueMatch = { issue: Issue; score: number; possibleDuplicate: boolean; matchedTerms: string[] }
/** Server-ranked similar issues (TF-IDF over title and description, synonym-aware, workspace-wide). */
export function fetchSimilarIssues(id: string, signal?: AbortSignal, workspaceKey?: string): Promise<{ results: SimilarIssueMatch[] }> {
  return request(`/api/issue-records/${encodeURIComponent(id)}/similar?limit=5`, { signal, ...(workspaceKey ? { headers: { 'X-Workspace-Key': workspaceKey } } : {}) })
}
export function fetchVisibleIssueIds(workspaceKey: string, ids: string[], signal?: AbortSignal): Promise<{ids:string[]}> {
  return request('/api/issue-records/visibility', {...jsonRequest('POST',{ids}),signal,headers:{'Content-Type':'application/json','X-Workspace-Key':workspaceKey}})
}

export type IssueRecordTotals = { total: number; started: number; completed: number }
export type IssueRecordSummary = IssueRecordTotals & { milestones: Record<string, IssueRecordTotals>; assignees: Record<string, IssueRecordTotals>; labels: Record<string, IssueRecordTotals> }
export function fetchProjectIssueSummary(projectId: string, signal?: AbortSignal): Promise<IssueRecordSummary> {
  return request(`/api/issue-records/project-summary?projectId=${encodeURIComponent(projectId)}`, { signal })
}

export { updateIssue as updateIssueRecord }
const withWorkspace = (workspace: string, init: RequestInit) =>
  ({ ...init, headers: { ...init.headers, "X-Workspace-Key": workspace } });
const workspaceRequest = (workspace = currentWorkspaceKey()) => <T>(url: string, init: RequestInit) =>
  request<T>(url, withWorkspace(workspace, init));

export function fetchIssueRecordContext(id: string, signal?: AbortSignal, cursors?: { commentsCursor?: string; activitiesCursor?: string }): Promise<{ issue: Issue; relatedIssues: Issue[]; comments: Comment[]; activities: BootstrapData['activities'][string]; commentsCursor?: string; activitiesCursor?: string }> {
  const query = cursors ? `?${new URLSearchParams({ commentsCursor: cursors.commentsCursor || '-', activitiesCursor: cursors.activitiesCursor || '-' })}` : ''
  return request(`/api/issue-records/${encodeURIComponent(id)}/context${query}`, { signal })
}
export function listIssues(filters: IssueQueryInput = {}): Promise<IssueQueryPage> {
  const query = new URLSearchParams();
  if (filters.q) query.set("q", filters.q);
  for (const key of ["teamId", "stateId", "projectId"] as const) {
    const value = filters[key];
    if (Array.isArray(value) && value.length) query.set(key, value.join(","));
    else if (typeof value === "string" && value) query.set(key, value);
  }
  if (filters.archived) query.set("archived", filters.archived);
  if (filters.filter) query.set("filter", JSON.stringify(filters.filter));
  if (filters.cursor) query.set("cursor", filters.cursor);
  if (filters.limit) query.set("limit", String(filters.limit));
  if (filters.sort) query.set("sort", filters.sort);
  if (filters.direction) query.set("direction", filters.direction);
  return request<IssueQueryPage>(`/api/issues${query.size ? `?${query}` : ""}`);
}
export function createWorkspace(
  // locale: the creator's interface language, used for the workspace's Getting started issues.
  input: WorkspaceMutationInput & { name: string; urlKey: string; locale?: string },
): Promise<BootstrapData> {
  return request<BootstrapData>("/api/workspaces", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(input),
  }).then(normalizeBootstrapData);
}
export function updateWorkspace(
  workspaceKey: string,
  input: WorkspaceMutationInput,
): Promise<BootstrapData> {
  return request<BootstrapData>(`/api/workspaces/${encodeURIComponent(workspaceKey)}`, {
    method: "PATCH",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(input),
  }).then(normalizeBootstrapData);
}
export function uploadWorkspaceLogo(
  workspaceKey: string,
  file: File,
): Promise<BootstrapData> {
  const body = new FormData();
  body.append("file", file);
  return request(`/api/workspaces/${encodeURIComponent(workspaceKey)}/logo`, {
    method: "POST",
    body,
  });
}
export function deleteWorkspaceLogo(
  workspaceKey: string,
): Promise<BootstrapData> {
  return request(`/api/workspaces/${encodeURIComponent(workspaceKey)}/logo`, {
    method: "DELETE",
  });
}
export function deleteWorkspace(workspaceKey: string): Promise<Workspace> {
  return request(`/api/workspaces/${encodeURIComponent(workspaceKey)}`, {
    method: "DELETE",
  });
}
export function cancelWorkspaceDeletion(workspaceKey: string): Promise<Workspace> {
  return request(
    `/api/workspaces/${encodeURIComponent(workspaceKey)}/cancel-deletion`,
    { method: "POST" },
  );
}
export type WorkspaceAccessStatus = {
  exists: boolean;
  hasMembership: boolean;
  authRestricted?: boolean;
  reason: "ok" | "not_found" | "no_access" | "auth_restricted";
  allowedAuthServices: string[];
  allowedAuthLabels: string[];
  workspace?: { name: string; urlKey: string; deletionRequestedAt?: string };
};
export function fetchWorkspaceAccessStatus(
  workspaceKey: string,
): Promise<WorkspaceAccessStatus> {
  return request(
    `/api/workspaces/${encodeURIComponent(workspaceKey)}/access-status`,
  );
}
export function updateWorkspaceSettings(
  settings: Record<string, unknown>,
): Promise<Record<string, unknown>> {
  return request("/api/workspace/settings", {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(settings),
  });
}
export function fetchUserSettings(
  workspaceKey?: string,
  signal?: AbortSignal,
): Promise<UserSettings> {
  return request(
    "/api/account/settings",
    workspaceKey ? { headers: { "X-Workspace-Key": workspaceKey }, signal } : undefined,
  );
}
export type UserSettingsPatch = Partial<UserSettings> & { expectedInterfaceTheme?: string };
export async function updateUserSettings(input: UserSettingsPatch, workspaceKey = decodeURIComponent(location.pathname.split('/').filter(Boolean)[0] ?? '')): Promise<UserSettings> {
  const init = jsonRequest("PATCH", input);
  const headers = new Headers(init.headers);
  if (workspaceKey) headers.set('X-Workspace-Key', workspaceKey);
  // Protect explicit edits during refreshes. A conditional sync can return
  // a newer account choice, which must apply without a local override.
  const write = input.expectedInterfaceTheme === undefined ? trackUserSettingsWrite(workspaceKey, input) : undefined;
  let settings: UserSettings;
  try {
    settings = await request<UserSettings>("/api/account/settings", {...init,headers});
  } catch (error) {
    write?.failed();
    throw error;
  }
  write?.succeeded();
  window.dispatchEvent(new CustomEvent('flow:user-settings-updated', {detail:{workspaceKey,settings}}));
  return settings;
}
export function updateAccountProfile(input: {
  displayName: string;
  username: string;
  avatarUrl?: string;
  jobTitle?: string;
}): Promise<User> {
  return request("/api/account/profile", jsonRequest("PATCH", input));
}
export function fetchAccountSessions(): Promise<AccountSessionInfo[]> {
  return request("/api/account/sessions");
}
export function revokeOtherAccountSessions(): Promise<void> {
  return request("/api/account/sessions/others", { method: "DELETE" });
}
export function revokeAccountSession(id: string): Promise<void> {
  return request(`/api/account/sessions/${encodeURIComponent(id)}`, {
    method: "DELETE",
  });
}
/** A "Download your data" request: a zip of the account's own data, downloadable by its owner until it expires. */
export interface PersonalDataExport {
  id: string;
  status: "queued" | "running" | "completed" | "failed" | "expired";
  size?: number;
  error?: string;
  createdAt: string;
  completedAt?: string;
  expiresAt?: string;
  downloadUrl?: string;
}
export function fetchPersonalDataExports(): Promise<PersonalDataExport[]> {
  return request("/api/account/data-exports");
}
export function requestPersonalDataExport(): Promise<PersonalDataExport> {
  return request("/api/account/data-exports", { method: "POST" });
}
/** Deletes the signed-in account; confirmation is the account's email address. */
export function deleteAccount(confirmation: string): Promise<void> {
  return request("/api/account", jsonRequest("DELETE", { confirmation }));
}
/** A workspace admin erases a member's personal data; confirmation is the member's email address. */
export function eraseMemberPersonalData(
  workspaceKey: string,
  userId: string,
  confirmation: string,
): Promise<{ userId: string; scope: "workspace" | "account" }> {
  return request(
    `/api/workspaces/${encodeURIComponent(workspaceKey)}/members/${encodeURIComponent(userId)}/erase`,
    jsonRequest("POST", { confirmation }),
  );
}
export function fetchAccountIdentities(): Promise<AuthIdentity[]> {
  return request("/api/account/identities");
}
export function unlinkAccountIdentity(id: string): Promise<void> {
  return request(`/api/account/identities/${encodeURIComponent(id)}`, {
    method: "DELETE",
  });
}
export function discoverWorkspaceSSO(email: string): Promise<
  Array<{
    id: string;
    name: string;
    type: string;
    workspace: string;
    startUrl: string;
  }>
> {
  return request(`/api/auth/discovery?email=${encodeURIComponent(email)}`);
}
export function changeAccountPassword(
  currentPassword: string,
  newPassword: string,
): Promise<{ changed: boolean }> {
  return request(
    "/api/account/change-password",
    jsonRequest("POST", { currentPassword, newPassword }),
  );
}
export async function updateWorkspacePreferences(
  input: Omit<Partial<WorkspaceSettings>, 'featureSettings'> & { featureSettings?: Partial<WorkspaceSettings['featureSettings']> },
  workspaceKey = decodeURIComponent(location.pathname.split('/').filter(Boolean)[0] ?? ''),
): Promise<WorkspaceSettings> {
  const init = jsonRequest('PATCH', input);
  const headers = new Headers(init.headers);
  if (workspaceKey) headers.set('X-Workspace-Key', workspaceKey);
  const settings = await request<WorkspaceSettings>('/api/workspace/preferences', { ...init, headers });
  const [field, other] = Object.keys(input);
  const groups = !other && (field === 'scimTeamGroupMapping' || field === 'scimRoleGroups') ? { field, keys: Object.keys(input[field] ?? {}) } : undefined;
  window.dispatchEvent(new CustomEvent('flow:workspace-preferences-updated', { detail: { workspaceKey, settings, groups } }));
  return settings;
}
export function fetchWorkspacePreferences(workspaceKey: string): Promise<WorkspaceSettings> {
  return request('/api/workspace/preferences', { headers: { 'X-Workspace-Key': workspaceKey } });
}
/** Sends the workspace welcome message to the current user's inbox. */
export function testWelcomeMessage(): Promise<{ sent: boolean }> {
  return request("/api/workspace/welcome-message/test", { method: "POST" });
}
export function updateWorkspaceAgentGuidance(instructions:string):Promise<{instructions:string}> {return request('/api/workspace/agent-guidance',jsonRequest('PATCH',{instructions}));}
export function createWorkspaceLabel(input: {
  name: string;
  description?: string;
  color?: string;
  resourceType: IssueLabel["resourceType"];
  groupId?: string;
}): Promise<IssueLabel> {
  return request("/api/labels", jsonRequest("POST", input));
}
export function updateWorkspaceLabel(
  id: string,
  input: Partial<
    Pick<
      IssueLabel,
      "name" | "description" | "color" | "groupId" | "archivedAt"
    >
  >,
): Promise<IssueLabel> {
  return request(`/api/labels/${id}`, jsonRequest("PATCH", input));
}
export function deleteWorkspaceLabel(id: string): Promise<void> {
  return request(`/api/labels/${id}`, { method: "DELETE" });
}
export function createLabelGroup(input: {
  name: string;
  color?: string;
  description?: string;
  resourceType: "issue" | "project" | "initiative";
  /** Team ID for a team-owned group; omit for a workspace group. */
  scope?: string;
}): Promise<LabelGroup> {
  return request("/api/label-groups", jsonRequest("POST", input));
}
export function updateLabelGroup(
  id: string,
  input: Partial<
    Pick<LabelGroup, "name" | "color" | "description" | "archivedAt" | "multiSelect">
  >,
): Promise<LabelGroup> {
  return request(`/api/label-groups/${id}`, jsonRequest("PATCH", input));
}
export function deleteLabelGroup(id: string): Promise<void> {
  return request(`/api/label-groups/${id}`, { method: "DELETE" });
}
/** Deletes a team-owned label group (and its labels) from that team's label settings. */
export function deleteTeamLabelGroup(teamId: string, id: string): Promise<void> {
  return request(`/api/teams/${teamId}/label-groups/${id}`, { method: "DELETE" });
}
export function createProjectStatus(input: {
  name: string;
  description?: string;
  color?: string;
  type?: string;
}): Promise<ProjectStatus> {
  return request("/api/project-statuses", jsonRequest("POST", input));
}
export function updateProjectStatus(
  id: string,
  input: Partial<
    Pick<ProjectStatus, "name" | "description" | "color" | "type">
  >,
): Promise<ProjectStatus> {
  return request(`/api/project-statuses/${id}`, jsonRequest("PATCH", input));
}
export function deleteProjectStatus(id: string): Promise<void> {
  return request(`/api/project-statuses/${id}`, { method: "DELETE" });
}
export function reorderProjectStatuses(
  ids: string[],
): Promise<ProjectStatus[]> {
  return request("/api/project-statuses/reorder", jsonRequest("POST", { ids }));
}
export function createWorkspaceIssueTemplate(
  input: IssueTemplateMutationInput & { name: string },
): Promise<IssueTemplate> {
  return request("/api/issue-templates", jsonRequest("POST", input));
}
export function updateWorkspaceIssueTemplate(
  id: string,
  input: IssueTemplateMutationInput,
): Promise<IssueTemplate> {
  return request(`/api/issue-templates/${id}`, jsonRequest("PATCH", input));
}
export function deleteWorkspaceIssueTemplate(id: string): Promise<void> {
  return request(`/api/issue-templates/${id}`, { method: "DELETE" });
}
// Older persisted keys encode unrestricted permissions/team access as JSON
// null.  Keep the UI collection total and array-shaped while retaining the
// server-side nil semantics when a key is created or edited.
function normalizeAPIKey(key: APIKey): APIKey {
  return {
    ...key,
    // Keep null (full access) distinct from [] (explicit deny-all). The
    // security settings editor relies on this distinction when a key is
    // reopened or saved without changing its policy.
    scopes: key.scopes === null
      ? null
      : Array.isArray(key.scopes)
        ? key.scopes
        : null,
    teamIds: Array.isArray(key.teamIds) ? key.teamIds : [],
    teamRestriction: key.teamRestriction || "all",
  };
}

function normalizeBootstrapData(data: BootstrapData): BootstrapData {
  return {
    ...data,
    users: Array.isArray(data.users) ? markSuspendedMembersInactive(data.users, data.members) : data.users,
    apiKeys: Array.isArray(data.apiKeys)
      ? data.apiKeys.map(normalizeAPIKey)
      : [],
  };
}

export function fetchAPIKeys(): Promise<APIKey[]> {
  return request<APIKey[]>("/api/api-keys").then((keys) => keys.map(normalizeAPIKey));
}
export function createAPIKey(input: {
  name: string;
  scopes?: string[] | null;
  teamIds: string[];
  teamRestriction?: "all" | "selected";
  expiresAt?: string;
}): Promise<{ key: APIKey; secret: string }> {
  return request<{ key: APIKey; secret: string }>(
    "/api/api-keys",
    jsonRequest("POST", input),
  ).then((result) => ({ ...result, key: normalizeAPIKey(result.key) }));
}
export function updateAPIKey(
  id: string,
  input: {
    name?: string;
    scopes?: string[] | null;
    teamIds?: string[] | null;
    teamRestriction?: "all" | "selected" | null;
    expiresAt?: string | null;
  },
): Promise<APIKey> {
  return request<APIKey>(
    `/api/api-keys/${encodeURIComponent(id)}`,
    jsonRequest("PATCH", input),
  ).then(normalizeAPIKey);
}
export function revokeAPIKey(id: string): Promise<void> {
  return request(`/api/api-keys/${encodeURIComponent(id)}`, { method: "DELETE" });
}
export function rotateAPIKey(id: string): Promise<{ key: APIKey; secret: string }> {
  return request<{ key: APIKey; secret: string }>(`/api/api-keys/${encodeURIComponent(id)}/rotate-secret`, {
    method: "POST",
  }).then((result) => ({ ...result, key: normalizeAPIKey(result.key) }));
}
export function fetchPasskeys(): Promise<Passkey[]> {
  return request("/api/account/passkeys");
}
/**
 * Verifies the account's second factor with a registered passkey: the server
 * stamps this session as freshly verified. Used for the workspace prompt and
 * when a factor change asks for a recent verification.
 */
export async function verifyMfaWithPasskey(canceledMessage = "Verification was canceled"): Promise<void> {
  const start = await request<{
    challengeId: string;
    options: { publicKey: PublicKeyCredentialRequestOptions & { challenge: string; allowCredentials?: { id: string; type: "public-key" }[] } };
  }>("/api/account/mfa/start", { method: "POST" });
  const source = start.options.publicKey;
  const credential = (await navigator.credentials.get({
    publicKey: {
      ...source,
      challenge: decodeBase64Url(String(source.challenge)),
      allowCredentials: source.allowCredentials?.map((item) => ({ ...item, id: decodeBase64Url(String(item.id)) })),
    },
  })) as PublicKeyCredential | null;
  if (!credential) throw new Error(canceledMessage);
  const response = credential.response as AuthenticatorAssertionResponse;
  await request(
    "/api/account/mfa/finish",
    jsonRequest("POST", {
      challengeId: start.challengeId,
      credential: {
        id: credential.id,
        type: credential.type,
        rawId: encodeBase64Url(credential.rawId),
        response: {
          clientDataJSON: encodeBase64Url(response.clientDataJSON),
          authenticatorData: encodeBase64Url(response.authenticatorData),
          signature: encodeBase64Url(response.signature),
          userHandle: response.userHandle ? encodeBase64Url(response.userHandle) : null,
        },
      },
    }),
  );
}
/** Changing a registered factor needs a recent verification: ask for it once, then retry. */
async function withMfaReauth<T>(run: () => Promise<T>): Promise<T> {
  try {
    return await run();
  } catch (error) {
    if (error instanceof PulseApiError && error.code === "mfa_reauth_required") {
      await verifyMfaWithPasskey();
      return run();
    }
    throw error;
  }
}
export function beginPasskeyRegistration(): Promise<{
  registrationId: string;
  options: unknown;
}> {
  return withMfaReauth(() => request("/api/account/passkeys/register/start", { method: "POST" }));
}
export function finishPasskeyRegistration(input: {
  registrationId: string;
  name?: string;
  credential: unknown;
}): Promise<Passkey> {
  return withMfaReauth(() =>
    request("/api/account/passkeys/register/finish", jsonRequest("POST", input)),
  );
}
export function updatePasskey(id: string, name: string): Promise<Passkey> {
  return request(`/api/account/passkeys/${id}`, jsonRequest("PATCH", { name }));
}
export function deletePasskey(id: string): Promise<void> {
  return withMfaReauth(() => request(`/api/account/passkeys/${id}`, { method: "DELETE" }));
}
export function fetchCommitSigningKey(): Promise<CommitSigningKey | null> {
  return request("/api/account/signing-key");
}
export function addCommitSigningKey(input: {
  name: string;
  privateKey: string;
}): Promise<CommitSigningKey> {
  return request("/api/account/signing-key", jsonRequest("POST", input));
}
export function removeCommitSigningKey(): Promise<void> {
  return request("/api/account/signing-key", { method: "DELETE" });
}
export function fetchOAuthApplications(): Promise<OAuthApplication[]> {
  return request("/api/oauth-applications");
}
export type OAuthApplicationInput = {
  name: string;
  description?: string;
  logoUrl?: string;
  redirectUris: string[];
  scopes: string[];
  supportsClientCredentials?: boolean;
  publicEnabled?: boolean;
  developerName?: string;
  developerUrl?: string;
  webhookEnabled?: boolean;
  webhookUrl?: string;
  webhookResourceTypes?: string[];
};
export function createOAuthApplication(input: OAuthApplicationInput): Promise<OAuthApplication> {
  return request("/api/oauth-applications", jsonRequest("POST", input));
}
export function updateOAuthApplication(
  id: string,
  input: Partial<OAuthApplicationInput>,
): Promise<OAuthApplication> {
  return request(`/api/oauth-applications/${id}`, jsonRequest("PATCH", input));
}
/** A manifest save the server rejected, with the per-field issues from the 400 body. */
export class OAuthManifestError extends Error {
  issues: OAuthAppManifestIssue[];
  constructor(message: string, issues: OAuthAppManifestIssue[]) {
    super(message);
    this.name = "OAuthManifestError";
    this.issues = issues;
  }
}
async function manifestRequest<T>(url: string, init: RequestInit): Promise<T> {
  const response = await apiFetch(url, init);
  if (!response.ok) {
    const payload = await response.json().catch(() => null);
    const issues: OAuthAppManifestIssue[] = Array.isArray(payload?.issues) ? payload.issues : [];
    throw new OAuthManifestError(
      payload?.error_description || payload?.error || `Request failed: ${response.status}`,
      issues,
    );
  }
  return response.json();
}
export function validateOAuthAppManifest(manifest: OAuthAppManifest): Promise<OAuthAppManifestValidation> {
  return request("/api/oauth-applications/manifest/validate", jsonRequest("POST", manifest));
}
/** A manifest save; webhookSecret is the webhook signing secret, returned once when the webhook is first enabled. */
export type OAuthManifestSaveResult = OAuthApplication & { webhookSecret?: string };
export function createOAuthApplicationFromManifest(manifest: OAuthAppManifest): Promise<OAuthManifestSaveResult> {
  return manifestRequest("/api/oauth-applications/manifest", jsonRequest("POST", manifest));
}
export function updateOAuthApplicationFromManifest(id: string, manifest: OAuthAppManifest): Promise<OAuthManifestSaveResult> {
  return manifestRequest(`/api/oauth-applications/${encodeURIComponent(id)}/manifest`, jsonRequest("PUT", manifest));
}
export function exportOAuthApplicationManifest(id: string): Promise<OAuthAppManifest> {
  return request(`/api/oauth-applications/${encodeURIComponent(id)}/manifest`);
}
export interface OAuthApplicationInstalls {
  authorizations: OAuthAuthorization[];
  installations: ApplicationInstallation[];
}
export function fetchOAuthApplicationInstalls(id: string): Promise<OAuthApplicationInstalls> {
  return request(`/api/oauth-applications/${encodeURIComponent(id)}/installs`);
}
export interface Viewer {
  user: Pick<User, "id" | "name" | "displayName" | "email" | "avatarUrl" | "app">;
  workspace: { id: string; name: string; urlKey: string };
  role: string;
  authentication: "session" | "apiKey" | "oauth";
  actor: "user" | "app";
  application?: { clientId: string; name: string; iconUrl?: string };
  scopes?: string[];
  tokenExpiresAt?: string;
  appUserId?: string;
  teamIds?: string[];
  grantType?: string;
}
export function fetchViewer(): Promise<Viewer> {
  return request("/api/viewer");
}
export function deleteOAuthApplication(id: string): Promise<void> {
  return request(`/api/oauth-applications/${id}`, { method: "DELETE" });
}
/** A developer token; `existing` marks the app user's active token copied again (the reference app allows one at a time). */
export type ApplicationToken = { access_token: string; token_type: 'Bearer'; expires_in: number; scope: string; actor: 'user' | 'app'; subject_user_id?: string; app_user_id?: string; existing?: boolean }
/** The reference app's "Create & copy token": `user` gets a read/write token (scopes omitted); `app` the chosen scopes. */
export function createApplicationDeveloperToken(id: string, actor: 'user' | 'app', scopes?: string[]): Promise<ApplicationToken> {
  return request(`/api/oauth-applications/${encodeURIComponent(id)}/developer-token`, jsonRequest('POST', scopes ? { actor, scopes } : { actor }))
}
/** The app user's active developer token, or undefined when there is none (choose scopes to create one). */
export async function fetchApplicationDeveloperToken(id: string): Promise<ApplicationToken | undefined> {
  try {
    return await request<ApplicationToken>(`/api/oauth-applications/${encodeURIComponent(id)}/developer-token`)
  } catch (error) {
    if (error instanceof PulseApiError && error.status === 404) return undefined
    throw error
  }
}
/** The application's webhook signing secret (edit form and the Webhooks section's copy button). */
export function fetchApplicationWebhookSecret(id: string): Promise<{ secret: string }> {
  return request(`/api/oauth-applications/${encodeURIComponent(id)}/webhook/secret`)
}
export function rotateOAuthApplicationSecret(id: string): Promise<{ clientSecret: string }> {
  return request(`/api/oauth-applications/${encodeURIComponent(id)}/rotate-secret`, { method: 'POST' })
}
/** The application's current client secret, for the (masked) Client secret row's copy button. */
export function fetchOAuthApplicationClientSecret(id: string): Promise<{ clientSecret: string }> {
  return request(`/api/oauth-applications/${encodeURIComponent(id)}/client-secret`)
}
/** Uploads an application icon picked on the create/edit page; the URL goes in the manifest's display.iconUrl. */
export function uploadOAuthApplicationIcon(file: File): Promise<{ url: string }> {
  const body = new FormData()
  body.append('file', file)
  return request('/api/oauth-applications/icon', { method: 'POST', body })
}
/** An application with access to the workspace (Settings › Applications) and its members' active authorizations. */
export interface AuthorizedApplication {
  clientId: string;
  name: string;
  description?: string;
  logoUrl?: string;
  developerName?: string;
  developerUrl?: string;
  authorizations: OAuthAuthorization[];
  /** The application has a webhook: listed as "Receive realtime updates about your workspace". */
  realtime?: boolean;
  /** The client's registered redirect URIs: recognise well-known clients (Claude, Cursor, …) for their logo. */
  redirectUris?: string[];
  /** "mcp" for the one entry that folds every MCP client (Claude, Cursor, …) members authorized. */
  kind?: 'mcp';
  /** The "mcp" entry's folded MCP client IDs. */
  clientIds?: string[];
  /** The "mcp" entry per authorizing member: first authorization and last use across their MCP clients. */
  members?: AuthorizedApplicationMember[];
  /** The "mcp" entry's granted scopes (the union across its authorizations), each marked when used recently. */
  permissions?: AuthorizedApplicationPermission[];
}
export interface AuthorizedApplicationMember { userId: string; authorizedAt: string; lastUsedAt?: string; scopes: string[] }
export interface AuthorizedApplicationPermission { scope: string; activelyUsed: boolean }
export function fetchAuthorizedApplications(signal?: AbortSignal): Promise<AuthorizedApplication[]> {
  return request('/api/oauth/authorized-applications', { signal })
}
export interface OAuthAuthorizationRequest {
  actor?: 'user' | 'app';
  client: {
    client_id: string;
    client_name: string;
    client_uri?: string;
    logo_uri?: string;
    /** "none" = public/MCP client, "client_secret_basic" = registered application. */
    token_endpoint_auth_method?: string;
  };
  /** OAuth `prompt` parameter echoed back by the server. */
  prompt?: string;
  /** Workspace the user already approved this client for; empty when consent is needed. */
  previouslyAuthorizedWorkspaceKey?: string;
  /** The application has a webhook: the consent screen lists "Receive realtime updates about your workspace". */
  realtime?: boolean;
  redirectUri: string;
  scopes: string[];
  scopeLabels: string[];
  workspaces: WorkspaceMembership[];
  viewer: User;
}
export function fetchOAuthAuthorizationRequest(
  query: string,
  signal?: AbortSignal,
): Promise<OAuthAuthorizationRequest> {
  return request(
    `/api/oauth/authorization-request?${query.replace(/^\?/, "")}`,
    {signal},
  );
}
export function decideOAuthAuthorization(input: {
  actor?: string;
  teamIds?: string[];
  allPublicTeams?: boolean;
  noTeamAccess?: boolean;
  clientId: string;
  redirectUri: string;
  responseType: string;
  scope: string;
  state: string;
  codeChallenge: string;
  codeChallengeMethod: string;
  resource?: string;
  workspaceKey: string;
  approve: boolean;
}): Promise<{ redirect: string }> {
  return request(
    "/api/oauth/authorization-request",
    jsonRequest("POST", input),
  );
}
export function revokeOAuthAuthorization(id: string): Promise<void> {
  return request(`/api/oauth/authorizations/${id}`, { method: "DELETE" });
}
/** Revokes MCP access: every MCP client's authorizations and tokens (an admin's: every member's; otherwise the viewer's own). */
export function revokeMCPAccess(): Promise<{ revoked: number }> {
  return request("/api/oauth/authorized-applications/mcp", { method: "DELETE" });
}
export function fetchIntegrations(): Promise<IntegrationConnection[]> {
  return request("/api/integrations");
}
export function fetchIdentityProviders(): Promise<IdentityProvider[]> {
  return request("/api/identity-providers");
}
export function createIdentityProvider(
  input: Omit<
    IdentityProvider,
    | "id"
    | "workspaceId"
    | "createdAt"
    | "updatedAt"
    | "discoveryStatus"
    | "lastVerifiedAt"
  >,
): Promise<IdentityProvider> {
  return request("/api/identity-providers", jsonRequest("POST", input));
}
export function updateIdentityProvider(
  id: string,
  input: Partial<IdentityProvider>,
): Promise<IdentityProvider> {
  return request(`/api/identity-providers/${id}`, jsonRequest("PATCH", input));
}
export function deleteIdentityProvider(id: string): Promise<void> {
  return request(`/api/identity-providers/${id}`, { method: "DELETE" });
}
export function verifyIdentityProvider(id: string): Promise<IdentityProvider> {
  return request(`/api/identity-providers/${id}/verify`, { method: "POST" });
}
export function retryIntegrationDelivery(
  id: string,
): Promise<IntegrationDelivery> {
  return request(`/api/integration-deliveries/${id}/retry`, { method: "POST" });
}
export function createIntegrationDelivery(input: {
  connectionId: string;
  eventType: string;
  resourceId?: string;
  channel?: string;
  payload: unknown;
  previousValues?: unknown;
}): Promise<IntegrationDelivery> {
  return request("/api/integration-deliveries", jsonRequest("POST", input));
}
export function upsertGitAutomation(
  input: Partial<GitAutomationState> &
    Pick<
      GitAutomationState,
      "teamId" | "repository" | "event" | "workflowStateId"
    >,
): Promise<GitAutomationState> {
  return request(
    input.id ? `/api/git-automations/${input.id}` : "/api/git-automations",
    jsonRequest(input.id ? "PUT" : "POST", input),
  );
}
export function deleteGitAutomation(id: string): Promise<void> {
  return request(`/api/git-automations/${id}`, { method: "DELETE" });
}
export function upsertTargetBranch(
  input: Partial<TargetBranch> &
    Pick<TargetBranch, "teamId" | "repository" | "branch">,
): Promise<TargetBranch> {
  return request(
    input.id ? `/api/target-branches/${input.id}` : "/api/target-branches",
    jsonRequest(input.id ? "PUT" : "POST", input),
  );
}
export function deleteTargetBranch(id: string): Promise<void> {
  return request(`/api/target-branches/${id}`, { method: "DELETE" });
}
export function findAttachmentsByURL(url: string): Promise<Attachment[]> {
  return request(`/api/attachments/by-url?url=${encodeURIComponent(url)}`);
}
export function connectIntegration(
  provider: string,
  input: { name?: string; config?: Record<string, string> },
): Promise<IntegrationConnection> {
  return request(`/api/integrations/${provider}`, jsonRequest("PUT", input));
}
/** Connection returned by a GitLab token connect; the webhook secret is only ever returned here. */
export type GitLabConnectResult = IntegrationConnection & {
  webhookSecret?: string;
  webhookPath?: string;
};
export function connectGitLab(input: {
  name?: string;
  token: string;
  url?: string;
}): Promise<GitLabConnectResult> {
  return request(
    "/api/integrations/gitlab",
    jsonRequest("PUT", {
      name: input.name ?? "GitLab",
      config: { apiToken: input.token, host: input.url ?? "" },
    }),
  );
}
export function updateGitLabToken(
  id: string,
  token: string,
): Promise<IntegrationConnection> {
  return request(
    `/api/integrations/gitlab/${encodeURIComponent(id)}/token`,
    jsonRequest("POST", { token }),
  );
}
export function rotateGitLabToken(id: string): Promise<IntegrationConnection> {
  return request(
    `/api/integrations/gitlab/${encodeURIComponent(id)}/token/rotate`,
    { method: "POST" },
  );
}
export function setGitLabTokenRotation(
  id: string,
  enabled: boolean,
): Promise<IntegrationConnection> {
  return request(
    `/api/integrations/gitlab/${encodeURIComponent(id)}/token/rotation`,
    jsonRequest("PUT", { enabled }),
  );
}
export function startIntegrationOAuth(provider: string, workspace?: string): Promise<{
  provider: string;
  connectionId: string;
  state: string;
  authorizationURL: string;
}> {
  return workspaceRequest(workspace)(
    `/api/integrations/${provider}/oauth/start`,
    jsonRequest("POST", {}),
  );
}
export async function authorizeIntegration(provider: string, input: { name?: string; config?: Record<string,string> }, configured = false): Promise<void> {
  const workspace = currentWorkspaceKey();
  if (!configured) await connectIntegration(provider, input);
  const authorization = await startIntegrationOAuth(provider, workspace);
  window.location.assign(authorization.authorizationURL);
}
export function disconnectIntegration(provider: string): Promise<void> {
  return request(`/api/integrations/${provider}`, { method: "DELETE" });
}

export type JiraRemoteProject = { id: string; key: string; name: string };
export type JiraRemoteStatus = { id: string; name: string; category?: string };

export function fetchJiraLinks(): Promise<JiraLink[]> {
  return request("/api/jira/links");
}
export function createJiraLink(input: {
  jiraProjectId: string;
  jiraProjectKey?: string;
  jiraProjectName?: string;
  teamId: string;
  syncDirection?: string;
  statusMap?: Record<string, string>;
}): Promise<JiraLink> {
  return request("/api/jira/links", jsonRequest("POST", input));
}
export function updateJiraLink(
  id: string,
  input: { syncDirection?: string; statusMap?: Record<string, string> },
): Promise<JiraLink> {
  return request(`/api/jira/links/${id}`, jsonRequest("PATCH", input));
}
export function deleteJiraLink(id: string): Promise<void> {
  return request(`/api/jira/links/${id}`, { method: "DELETE" });
}
export function fetchJiraRemoteProjects(): Promise<{
  projects: JiraRemoteProject[];
  error?: string;
  status?: string;
}> {
  return request("/api/jira/remote/projects");
}
export function fetchJiraRemoteStatuses(projectId: string): Promise<{
  statuses: JiraRemoteStatus[];
  error?: string;
  status?: string;
  projectId?: string;
}> {
  return request(`/api/jira/remote/projects/${encodeURIComponent(projectId)}/statuses`);
}
export function updateIntegrationConnection(
  provider: string,
  id: string,
  input: { name?: string; status?: string; config?: Record<string, string> },
): Promise<IntegrationConnection> {
  return request(
    `/api/integrations/${provider}/${id}`,
    jsonRequest("PATCH", input),
  );
}
export function testIntegrationConnection(
  provider: "github" | "gitlab",
  id?: string,
  input?: { token?: string; host?: string },
): Promise<{
  provider: string;
  connectionId?: string;
  status: string;
  username?: string;
  testedAt: string;
}> {
  const suffix = id ? `/${encodeURIComponent(id)}` : "";
  return request(
    `/api/integrations/${provider}${suffix}/test`,
    jsonRequest("POST", input ?? {}),
  );
}
export function disconnectIntegrationConnection(
  provider: string,
  id: string,
): Promise<void> {
  return request(`/api/integrations/${provider}/${id}`, { method: "DELETE" });
}
export async function listReviews(workspaceKey = currentWorkspaceKey()): Promise<CodeReview[]> {
  return readArrayPages<CodeReview>("/api/reviews", workspaceKey);
}

async function readArrayPages<T>(url: string, workspaceKey: string, signal?: AbortSignal): Promise<T[]> {
  const items: T[] = [];
  const seen = new Set<string>();
  const headers = workspaceKey ? { "X-Workspace-Key": workspaceKey } : undefined;
  let cursor: string | null = null;
  do {
    const path: string = cursor ? `${url}?cursor=${encodeURIComponent(cursor)}` : url;
    const page = await request<T[]>(path, {
      headers, signal,
      onResponse: response => { cursor = response.headers?.get("X-Next-Cursor") ?? null; },
    });
    if (cursor && seen.has(cursor)) throw new Error("Repeated page cursor");
    if (cursor) seen.add(cursor);
    items.push(...page);
  } while (cursor);
  return items;
}
export function getReview(id: string): Promise<CodeReview> {
  return request(`/api/reviews/${id}`);
}
export function updateReview(
  id: string,
  input: Partial<
    Pick<
      CodeReview,
      | "title"
      | "status"
      | "reviewerIds"
      | "issueIds"
      | "issueLinkTypes"
      | "favorite"
      | "draft"
      | "branchState"
    >
  > & {mergeMethod?:'merge'|'squash'|'rebase'},
): Promise<CodeReview> {
  return request(`/api/reviews/${id}`, jsonRequest("PATCH", input));
}
export function submitReview(
  id: string,
  input: { decision: "approve" | "comment" | "requestChanges"; body: string },
): Promise<CodeReview> {
  return request(`/api/reviews/${id}/submit`, jsonRequest("POST", input));
}
export function commentOnReview(
  id: string,
  body: string,
  location?: { path: string; line: number; side?: ReviewCommentSide; startLine?: number; startSide?: ReviewCommentSide } | { parentId: string },
): Promise<CodeReview> {
  return request(
    `/api/reviews/${id}/comments`,
    jsonRequest("POST", { body, ...location }),
  );
}
export function toggleReviewReaction(id: string, emoji: string): Promise<CodeReview> {
  return request(`/api/reviews/${id}/reactions`, jsonRequest("POST", { emoji }));
}
export function uploadReviewCommentAttachment(id: string, file: File): Promise<Attachment> {
  const body = new FormData();
  body.append("file", file);
  return request(`/api/reviews/${id}/comment-attachments`, { method: "POST", body });
}
/** Resolves or reopens the comment thread containing `commentId`. */
export function resolveReviewThread(id: string, commentId: string, resolved: boolean): Promise<CodeReview> {
  return request(
    `/api/reviews/${id}/comments/${encodeURIComponent(commentId)}`,
    jsonRequest("PATCH", { resolved }),
  );
}
/**
 * Syncs files and comments from the code host and retries local changes that
 * did not reach it. Without `force`, a review synced in the last 30 seconds is
 * returned as is.
 */
export function syncReview(id: string, force = true): Promise<CodeReview> {
  return request(`/api/reviews/${encodeURIComponent(id)}/sync`, jsonRequest("POST", { force }));
}
/**
 * Imports the open pull and merge requests of the approved repositories
 * (new ones become reviews; closed and merged ones are updated). Admins only,
 * and only when the import is turned on for the workspace.
 */
export function importReviews(): Promise<ReviewImportResult> {
  return request("/api/reviews/import", jsonRequest("POST", {}));
}
/** The pull/merge request import's setting, approved repositories and last run. */
export function fetchReviewImport(): Promise<ReviewImportStatus> {
  return request("/api/reviews/import");
}
/** Turns the import on or off and replaces the approved repositories (admins). */
export function updateReviewImport(input: { enabled?: boolean; repositories?: ReviewImportRepository[] }): Promise<ReviewImportStatus> {
  return request("/api/reviews/import", jsonRequest("PATCH", input));
}
export function fetchWebhooks(): Promise<Webhook[]> {
  return request("/api/webhooks");
}
export function createWebhook(
  input: Pick<
    Webhook,
    "name" | "url" | "resourceTypes" | "teamIds" | "enabled"
  > & { applicationId?: string },
): Promise<Webhook & { secret?: string }> {
  return request("/api/webhooks", jsonRequest("POST", input));
}
export function updateWebhook(
  id: string,
  input: Partial<
    Pick<
      Webhook,
      | "name"
      | "url"
      | "resourceTypes"
      | "teamIds"
      | "enabled"
      | "applicationId"
      | "payloadVersion"
    >
  >,
): Promise<Webhook> {
  return request(`/api/webhooks/${id}`, jsonRequest("PATCH", input));
}
export function deleteWebhook(id: string): Promise<void> {
  return request(`/api/webhooks/${id}`, { method: "DELETE" });
}
export function fetchWebhookFailures(
  id: string,
): Promise<WebhookFailureEvent[]> {
  return request(`/api/webhooks/${id}/failures`);
}

/** LS-0711 — rotate signing secret; raw secret returned once. */
export function rotateWebhookSecret(
  id: string,
): Promise<Webhook & { secret: string }> {
  return request(`/api/webhooks/${id}/rotate-secret`, { method: "POST" });
}

/** LS-0711 — revoke signing secret. */
export function revokeWebhookSecret(id: string): Promise<void> {
  return request(`/api/webhooks/${id}/revoke-secret`, { method: "POST" });
}

/** Delivery log of a webhook, newest first. */
export function fetchWebhookDeliveries(
  id: string,
  options: { cursor?: string; status?: string; limit?: number } = {},
): Promise<WebhookDeliveryPage> {
  const params = new URLSearchParams();
  if (options.cursor) params.set("cursor", options.cursor);
  if (options.status) params.set("status", options.status);
  if (options.limit) params.set("limit", String(options.limit));
  const query = params.toString();
  return request(
    `/api/webhooks/${encodeURIComponent(id)}/deliveries${query ? `?${query}` : ""}`,
  );
}
export function fetchWebhookDelivery(
  id: string,
  deliveryId: string,
): Promise<WebhookDelivery> {
  return request(
    `/api/webhooks/${encodeURIComponent(id)}/deliveries/${encodeURIComponent(deliveryId)}`,
  );
}
/** Sends the delivery's payload again (new id, timestamp and signature). */
export function redeliverWebhookDelivery(
  id: string,
  deliveryId: string,
): Promise<WebhookDelivery> {
  return request(
    `/api/webhooks/${encodeURIComponent(id)}/deliveries/${encodeURIComponent(deliveryId)}/redeliver`,
    { method: "POST" },
  );
}
/** Sends a WebhookTest event and returns the attempt. */
export function sendWebhookTestEvent(id: string): Promise<WebhookDelivery> {
  return request(`/api/webhooks/${encodeURIComponent(id)}/test`, {
    method: "POST",
  });
}
export function fetchApplicationWebhook(
  applicationId: string,
): Promise<ApplicationWebhookSettings> {
  return request(
    `/api/oauth-applications/${encodeURIComponent(applicationId)}/webhook`,
  );
}
export async function updateApplicationWebhook(
  applicationId: string,
  input: { enabled?: boolean; url?: string; resourceTypes?: string[] },
): Promise<ApplicationWebhookSettings & { unconfirmed?: boolean }> {
  let unconfirmed = false;
  const settings = await request<ApplicationWebhookSettings>(
    `/api/oauth-applications/${encodeURIComponent(applicationId)}/webhook`,
    {
      ...jsonRequest("PUT", input),
      onResponse(response) {
        unconfirmed = Boolean(response.headers.get("Warning")?.includes("199 Flow"));
      },
    },
  );
  return unconfirmed ? { ...settings, unconfirmed } : settings;
}
export function rotateApplicationWebhookSecret(
  applicationId: string,
): Promise<ApplicationWebhookSettings> {
  return request(
    `/api/oauth-applications/${encodeURIComponent(applicationId)}/webhook/rotate-secret`,
    { method: "POST" },
  );
}
export function createTeam(
  workspaceKey: string,
  input: {
    name: string;
    key: string;
    color?: string;
    icon?: string;
    private?: boolean;
    parentTeamId?: string;
    copyFromTeamId?: string;
    timezone?: string;
  },
): Promise<Team> {
  return request(`/api/workspaces/${encodeURIComponent(workspaceKey)}/teams`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(input),
  });
}
export function updateTeam(
  workspaceKey: string,
  teamId: string,
  input: Partial<Pick<Team, "name" | "key" | "color" | "icon" | "private">> & {
    retired?: boolean;
    subTeamAction?: "retire" | "detach";
  },
): Promise<Team> {
  return request(
    `/api/workspaces/${encodeURIComponent(workspaceKey)}/teams/${teamId}`,
    {
      method: "PATCH",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(input),
    },
  );
}
export function deleteTeam(
  workspaceKey: string,
  teamId: string,
): Promise<void> {
  return request(
    `/api/workspaces/${encodeURIComponent(workspaceKey)}/teams/${teamId}`,
    { method: "DELETE" },
  );
}
export interface AuditLogStreamStatus {
  webhook: Webhook | null;
  failures: WebhookFailureEvent[];
}
export function getAuditLogStream(): Promise<AuditLogStreamStatus> {
  return request("/api/workspace/audit-log-stream");
}
export function createAuditLogStream(input: { url: string; secret: string }): Promise<Webhook & { secret: string }> {
  return request("/api/workspace/audit-log-stream", jsonRequest("POST", input));
}
export function updateAuditLogStream(input: { enabled?: boolean; url?: string }): Promise<Webhook> {
  return request("/api/workspace/audit-log-stream", jsonRequest("PATCH", input));
}
export function deleteAuditLogStream(): Promise<void> {
  return request("/api/workspace/audit-log-stream", { method: "DELETE" });
}
export function listDeletedTeams(workspaceKey: string): Promise<DeletedTeam[]> {
  return request(`/api/workspaces/${encodeURIComponent(workspaceKey)}/deleted-teams`);
}
export function restoreDeletedTeam(workspaceKey: string, teamId: string): Promise<Team> {
  return request(
    `/api/workspaces/${encodeURIComponent(workspaceKey)}/deleted-teams/${encodeURIComponent(teamId)}/restore`,
    { method: "POST" },
  );
}
export function createCustomer(
  input: CustomerMutationInput & { name: string },
): Promise<Customer> {
  return request("/api/customers", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(input),
  });
}
export function updateCustomer(
  id: string,
  input: CustomerMutationInput,
): Promise<Customer> {
  return request(`/api/customers/${id}`, {
    method: "PATCH",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(input),
  });
}
export function deleteCustomer(id: string): Promise<void> {
  return request(`/api/customers/${id}`, { method: "DELETE" });
}
export function createCustomerRequest(input: {
  /** Omitted (with no customerName) for an "Unknown customer" request. */
  customerId?: string;
  /** Creates a customer with this name for the request in the same write. */
  customerName?: string;
  body?: string;
  source?: string;
  sourceUrl?: string;
  issueId?: string;
  projectId?: string;
  priority?: number;
}, workspace?: string): Promise<CustomerRequest> {
  return workspaceRequest(workspace)("/api/customer-requests", jsonRequest("POST", input));
}
export function updateCustomerRequest(
  id: string,
  input: Partial<
    Pick<
      CustomerRequest,
      "body" | "source" | "sourceUrl" | "issueId" | "projectId" | "priority" | "customerId"
    >
  > & { customerName?: string },
): Promise<CustomerRequest> {
  return request(`/api/customer-requests/${id}`, jsonRequest("PATCH", input));
}
/** Merges `sourceId` into `targetId`: requests move over, domains combine, the source is deleted. */
export function mergeCustomer(sourceId: string, targetId: string): Promise<Customer> {
  return request(`/api/customers/${sourceId}/merge`, jsonRequest("POST", { targetCustomerId: targetId }));
}
export function deleteCustomerRequest(id: string): Promise<void> {
  return request(`/api/customer-requests/${id}`, { method: "DELETE" });
}
export function uploadCustomerRequestAttachment(
  id: string,
  file: File,
  workspace?: string,
): Promise<Attachment> {
  const body = new FormData();
  body.append("file", file);
  return workspaceRequest(workspace)(`/api/customer-requests/${id}/attachments`, {
    method: "POST",
    body,
  });
}
export function deleteCustomerRequestAttachment(
  id: string,
  attachmentId: string,
): Promise<void> {
  return request(`/api/customer-requests/${id}/attachments/${attachmentId}`, {
    method: "DELETE",
  });
}
export function createDocument(
  input: Partial<
    Pick<
      FlowDocument,
      | "title"
      | "icon"
      | "color"
      | "content"
      | "contentState"
      | "contentData"
      | "projectIds"
      | "teamIds"
      | "issueId"
      | "subscriberIds"
      | "favorite"
    >
  > & { templateId?: string },
  workspace?: string,
  creationKey?: string,
): Promise<FlowDocument> {
  return workspaceRequest(workspace)("/api/documents", creationKey ? { ...jsonRequest("POST", input), headers: { "Content-Type": "application/json", "Idempotency-Key": creationKey } } : jsonRequest("POST", input));
}
export function listDocuments(
  filters: {
    q?: string;
    teamId?: string;
    creatorId?: string;
    icon?: string;
    includeMissingCreator?: boolean;
    archived?: "true" | "false" | "all";
  } = {},
): Promise<FlowDocument[]> {
  const query = new URLSearchParams();
  if (filters.q) query.set("q", filters.q);
  if (filters.teamId) query.set("teamId", filters.teamId);
  if (filters.creatorId) query.set("creatorId", filters.creatorId);
  if (filters.icon) query.set("icon", filters.icon);
  if (filters.includeMissingCreator) query.set("includeMissingCreator", "true");
  if (filters.archived) query.set("archived", filters.archived);
  return request(`/api/documents${query.size ? `?${query}` : ""}`);
}
/** One page of a document search: matching active documents, most recently updated first. */
export type DocumentSearchPage = { nodes: FlowDocument[]; pageInfo: { hasNextPage: boolean; endCursor?: string | null } };
/**
 * Documents by indexed title and content through the paginated connection, optionally in one team:
 * pickers search the whole workspace instead of the documents the client has loaded.
 */
export function searchDocuments(
  options: { q?: string; teamId?: string; after?: string; first?: number } = {},
  signal?: AbortSignal,
  workspaceKey?: string,
): Promise<DocumentSearchPage> {
  const query = new URLSearchParams({ first: String(options.first ?? 20), orderBy: "updatedAt" });
  if (options.after) query.set("after", options.after);
  if (options.teamId) query.set("teamId", options.teamId);
  const q = options.q?.trim();
  if (q) query.set("query", q);
  return request(`/api/documents?${query}`, { signal, headers: workspaceKey ? { "X-Workspace-Key": workspaceKey } : undefined });
}
export function listDocumentPermissions(
  documentId: string,
): Promise<DocumentPermission[]> {
  return request(`/api/documents/${documentId}/permissions`);
}
export function replaceDocumentPermissions(
  documentId: string,
  permissions: Array<
    Pick<DocumentPermission, "subjectType" | "subjectId" | "role">
  >,
): Promise<DocumentPermission[]> {
  return request(
    `/api/documents/${documentId}/permissions`,
    jsonRequest("PUT", { permissions }),
  );
}
export function updateDocumentPermission(
  documentId: string,
  permissionId: string,
  input: Partial<Pick<DocumentPermission, "subjectType" | "subjectId" | "role">>,
): Promise<DocumentPermission> {
  return request(
    `/api/documents/${documentId}/permissions/${permissionId}`,
    jsonRequest("PATCH", input),
  );
}
export function deleteDocumentPermission(
  documentId: string,
  permissionId: string,
): Promise<void> {
  return request(`/api/documents/${documentId}/permissions/${permissionId}`, {
    method: "DELETE",
  });
}
type DocumentTemplateMutation = Partial<
  Pick<
    DocumentTemplate,
    | "teamId"
    | "name"
    | "description"
    | "title"
    | "icon"
    | "color"
    | "content"
    | "contentState"
    | "contentData"
  >
>;
/** `teamId: ""` creates a workspace-wide template. */
export function createDocumentTemplate(
  input: DocumentTemplateMutation & { teamId: string; name: string },
  workspace?: string,
): Promise<DocumentTemplate> {
  return workspaceRequest(workspace)("/api/document-templates", jsonRequest("POST", input));
}
export function updateDocumentTemplate(
  id: string,
  input: DocumentTemplateMutation,
): Promise<DocumentTemplate> {
  return request(`/api/document-templates/${id}`, jsonRequest("PATCH", input));
}
export function deleteDocumentTemplate(id: string): Promise<void> {
  return request(`/api/document-templates/${id}`, { method: "DELETE" });
}
export function updateDocument(
  id: string,
  input: Partial<
    Pick<
      FlowDocument,
      | "title"
      | "icon"
      | "color"
      | "content"
      | "contentState"
      | "contentData"
      | "projectIds"
      | "teamIds"
      | "issueId"
      | "subscriberIds"
      | "favorite"
    >
  > & {
    archived?: boolean;
    /** Rejects the write with 409 (body `current`) when the document changed since this version. */
    expectedVersion?: number;
    /** Compaction guard: `contentState` is only stored when this matches the document's `contentVersion`. */
    expectedContentVersion?: number;
    /** Collaboration update ids the `contentState` includes; the server prunes them from the update log. */
    documentUpdateIds?: string[];
  },
  workspace = currentWorkspaceKey(),
): Promise<FlowDocument> {
  return enqueueDocumentWrite(id, () => workspaceRequest(workspace)(`/api/documents/${id}?history=summary`, jsonRequest("PATCH", input)));
}
/** One document by id, slug or an earlier slug; a deleted document comes back with `deletedAt`. */
export function getDocument(id: string, signal?: AbortSignal, workspaceKey?: string): Promise<FlowDocument> {
  return request(`/api/documents/${encodeURIComponent(id)}`, { signal, ...(workspaceKey ? { headers: { 'X-Workspace-Key': workspaceKey } } : {}) });
}
/** Restores a deleted document from "Recently deleted". */
export function restoreDeletedDocument(id: string): Promise<FlowDocument> {
  return request(`/api/documents/${encodeURIComponent(id)}/restore`, { method: "POST" });
}
export function listDocumentSubscribers(id: string): Promise<User[]> {
  return request(`/api/documents/${encodeURIComponent(id)}/subscribers`);
}
/** Subscribes members (the viewer or others) to a document; returns the subscriber list. */
export function addDocumentSubscribers(id: string, userIds: string[]): Promise<User[]> {
  return request(`/api/documents/${encodeURIComponent(id)}/subscribers`, jsonRequest("POST", { userIds }));
}
export function removeDocumentSubscriber(id: string, userId: string): Promise<User[]> {
  return request(`/api/documents/${encodeURIComponent(id)}/subscribers/${encodeURIComponent(userId)}`, { method: "DELETE" });
}
/** "Unsubscribe from thread" (`muted`), "Subscribe to thread" (`subscribed`), or back to the default (`null`). */
export function setDocumentThreadSubscription(documentId: string, commentId: string, state: "subscribed" | "muted" | null): Promise<unknown> {
  const path = `/api/documents/${encodeURIComponent(documentId)}/comments/${encodeURIComponent(commentId)}/subscription`;
  return state ? request(path, jsonRequest("PUT", { state })) : request(path, { method: "DELETE" });
}
export function deleteDocument(id: string, workspace?: string): Promise<void> {
  return workspaceRequest(workspace)(`/api/documents/${id}`, { method: "DELETE" });
}
/** A document's versions with their bodies (newest first; documents keep at most 100). */
export function fetchDocumentRevisions(id: string, signal?: AbortSignal): Promise<DocumentRevision[]> {
  return readHistory<DocumentRevision>(`/api/documents/${encodeURIComponent(id)}/history?limit=200`, signal).then(page => page.nodes ?? []);
}
export function restoreDocumentRevision(
  id: string,
  revisionId: string,
): Promise<FlowDocument> {
  return request(`/api/documents/${id}/restore/${revisionId}`, {
    method: "POST",
  });
}
export function listDocumentComments(id: string): Promise<Comment[]> {
  return request(`/api/documents/${encodeURIComponent(id)}/comments`);
}
/** Uploads a file pasted, dropped or picked into a document body; the returned URL is what the editor stores. */
export function uploadDocumentAttachment(documentId: string, file: File): Promise<Attachment> {
  const body = new FormData();
  body.append("file", file);
  return request(`/api/documents/${documentId}/attachments`, { method: "POST", body });
}
export function createDocumentComment(
  id: string,
  input: Pick<Comment, "body" | "bodyData" | "parentId" | "anchorId" | "quotedText">,
): Promise<Comment> {
  return request(`/api/documents/${id}/comments`, jsonRequest("POST", input));
}
export function updateDocumentComment(
  documentId: string,
  commentId: string,
  input: Pick<Comment, "body" | "bodyData"> & { expectedVersion?: number },
): Promise<Comment> {
  return request(
    `/api/documents/${documentId}/comments/${commentId}`,
    jsonRequest("PATCH", input),
  );
}
export function deleteDocumentComment(
  documentId: string,
  commentId: string,
): Promise<void> {
  return request(`/api/documents/${documentId}/comments/${commentId}`, {
    method: "DELETE",
  });
}
export function toggleDocumentCommentReaction(
  documentId: string,
  commentId: string,
  emoji: string,
): Promise<Comment> {
  return request(
    `/api/documents/${documentId}/comments/${commentId}/reactions`,
    jsonRequest("POST", { emoji }),
  );
}
type ReleaseMutation = Partial<
  Pick<
    Release,
    | "name"
    | "version"
    | "description"
    | "status"
    | "pipelineId"
    | "stage"
    | "commitSha"
    | "releaseNotes"
    | "targetDate"
    | "projectIds"
    | "issueIds"
    | "subscriberIds"
    | "resources"
  >
>;
export function createRelease(
  input: ReleaseMutation & { name: string },
): Promise<Release> {
  return request("/api/releases", jsonRequest("POST", input));
}
export function listReleases(
  filters: {
    pipelineId?: string;
    status?: Release["status"];
    archived?: boolean | "all";
  } = {},
): Promise<Release[]> {
  const query = new URLSearchParams();
  if (filters.pipelineId) query.set("pipelineId", filters.pipelineId);
  if (filters.status) query.set("status", filters.status);
  if (filters.archived !== undefined)
    query.set("archived", String(filters.archived));
  return request(`/api/releases${query.size ? `?${query}` : ""}`);
}
export function getRelease(id: string): Promise<Release> {
  return request(`/api/releases/${id}`);
}
export function updateRelease(
  id: string,
  input: ReleaseMutation & { archived?: boolean; stageFrozen?: boolean },
  workspace?: string,
): Promise<Release> {
  return workspaceRequest(workspace)(`/api/releases/${id}`, jsonRequest("PATCH", input));
}
export function deleteRelease(id: string): Promise<void> {
  return request(`/api/releases/${id}`, { method: "DELETE" });
}
export function reorderReleases(
  pipelineId: string,
  ids: string[],
  archived = false,
): Promise<Release[]> {
  return request(
    "/api/releases/reorder",
    jsonRequest("POST", { pipelineId, ids, archived }),
  );
}
export type ReleasePipelineMutation = Partial<
  Pick<
    ReleasePipeline,
    | "name"
    | "teamIds"
    | "type"
    | "production"
    | "stages"
    | "stageStatuses"
    | "stageColors"
    | "frozenStages"
    | "pathFilters"
    | "releaseNotesTemplate"
    | "autoGenerateReleaseNotes"
    | "moveOpenIssuesToNextRelease"
  >
> & {
  /** Maps current stage names to new names so releases follow a renamed stage. */
  stageRenames?: Record<string, string>;
};
export function listReleasePipelines(): Promise<ReleasePipeline[]> {
  return request("/api/release-pipelines");
}
export function getReleasePipeline(id: string): Promise<ReleasePipeline> {
  return request(`/api/release-pipelines/${id}`);
}
export function createReleasePipeline(
  input: ReleasePipelineMutation & { name: string },
  workspace?: string,
): Promise<ReleasePipeline> {
  return workspaceRequest(workspace)("/api/release-pipelines", jsonRequest("POST", input));
}
export function updateReleasePipeline(
  id: string,
  input: ReleasePipelineMutation,
  workspace?: string,
): Promise<ReleasePipeline> {
  return workspaceRequest(workspace)(`/api/release-pipelines/${id}`, jsonRequest("PATCH", input));
}
export function deleteReleasePipeline(id: string): Promise<void> {
  return request(`/api/release-pipelines/${id}`, { method: "DELETE" });
}
export function reorderReleasePipelines(
  ids: string[],
): Promise<ReleasePipeline[]> {
  return request(
    "/api/release-pipelines/reorder",
    jsonRequest("POST", { ids }),
  );
}
/** Creates or rotates the pipeline key; a rotated key keeps working for an hour unless revokeImmediately. */
export function rotateReleasePipelineAccessKey(
  id: string,
  options: { revokeImmediately?: boolean } = {},
): Promise<ReleasePipelineAccessKey> {
  return request(
    `/api/release-pipelines/${id}/access-key`,
    jsonRequest("POST", { revokeImmediately: Boolean(options.revokeImmediately) }),
  );
}
/** Revokes the pipeline key after an hour, or at once when immediate. */
export function revokeReleasePipelineAccessKey(
  id: string,
  immediate = false,
): Promise<ReleasePipeline> {
  return request(
    `/api/release-pipelines/${id}/access-key${immediate ? "?immediate=true" : ""}`,
    { method: "DELETE" },
  );
}
export function createCustomEmoji(input: {
  name: string;
  imageUrl: string;
}): Promise<CustomEmoji> {
  return request("/api/custom-emojis", jsonRequest("POST", input));
}
export function updateCustomEmoji(
  id: string,
  input: { name?: string; imageUrl?: string; archived?: boolean },
): Promise<CustomEmoji> {
  return request(`/api/custom-emojis/${id}`, jsonRequest("PATCH", input));
}
export function createAsk(input: {
  title: string;
  body?: string;
  source?: string;
  teamId?: string;
  templateId?: string;
  issueId?: string;
}): Promise<Ask> {
  return request("/api/asks", jsonRequest("POST", input));
}
export function updateAsk(
  id: string,
  input: Partial<
    Pick<Ask, "title" | "body" | "source" | "teamId" | "templateId" | "issueId">
  >,
): Promise<Ask> {
  return request(`/api/asks/${id}`, jsonRequest("PATCH", input));
}
export function decideAsk(
  id: string,
  decision: "approved" | "rejected",
  note?: string,
): Promise<Ask> {
  return request(
    `/api/asks/${id}/decision`,
    jsonRequest("POST", { decision, note }),
  );
}
export function deleteAsk(id: string): Promise<void> {
  return request(`/api/asks/${id}`, { method: "DELETE" });
}
type ProjectTemplateMutation = Partial<
  Pick<
    ProjectTemplate,
    | "name"
    | "projectName"
    | "templateDescription"
    | "description"
    | "summary"
    | "icon"
    | "color"
    | "statusId"
    | "priority"
    | "teamIds"
    | "labelIds"
    | "leadId"
    | "memberIds"
    | "dependencyIds"
    | "initiativeIds"
    | "issueIds"
    | "milestones"
    | "issues"
    | "dependencyRelations"
    | "visibility"
    | "visibilityTeamId"
  >
>;
export function createProjectTemplate(
  input: { name: string } & ProjectTemplateMutation,
): Promise<ProjectTemplate> {
  return request("/api/project-templates", jsonRequest("POST", input));
}
export function updateProjectTemplate(
  id: string,
  input: ProjectTemplateMutation,
): Promise<ProjectTemplate> {
  return request(`/api/project-templates/${id}`, jsonRequest("PATCH", input));
}
export function deleteProjectTemplate(id: string): Promise<void> {
  return request(`/api/project-templates/${id}`, { method: "DELETE" });
}
export function createSLARule(
  input: { name: string } & Partial<
    Pick<
      SLARule,
      | "teamIds"
      | "filters"
      | "action"
      | "targetMinutes"
      | "pauseStatuses"
      | "businessHours"
      | "enabled"
    >
  >,
): Promise<SLARule> {
  return request("/api/sla-rules", jsonRequest("POST", input));
}
export function updateSLARule(
  id: string,
  input: Partial<
    Pick<
      SLARule,
      | "name"
      | "teamIds"
      | "filters"
      | "action"
      | "targetMinutes"
      | "pauseStatuses"
      | "businessHours"
      | "enabled"
    >
  >,
): Promise<SLARule> {
  return request(`/api/sla-rules/${id}`, jsonRequest("PATCH", input));
}
/** Saves the rule order; rules are evaluated top to bottom. `ids` lists every rule. */
export function reorderSLARules(ids: string[]): Promise<SLARule[]> {
  return request("/api/sla-rules/reorder", jsonRequest("POST", { ids }));
}
export function deleteSLARule(id: string): Promise<void> {
  return request(`/api/sla-rules/${id}`, { method: "DELETE" });
}
export function updateSLASettings(input: {
  enabled?: boolean;
  /** Business week used by business-hour SLAs. */
  workWeek?: "monFri" | "sunThu";
}): Promise<{ enabled: boolean; workWeek: "monFri" | "sunThu" }> {
  return request("/api/sla-settings", jsonRequest("PUT", input));
}
export function updateProjectUpdateSettings(
  input: Record<string, unknown>,
): Promise<Record<string, unknown>> {
  return request("/api/project-update-settings", jsonRequest("PUT", input));
}
export function createDraft({ creationKey = crypto.randomUUID(), ...input }: {
  creationKey?: string;
  type?: string;
  resourceId?: string;
  title?: string;
  body?: string;
  contentData?: Record<string, unknown>;
  metadata?: Record<string, unknown>;
  /** Makes the create idempotent: the server returns (and updates) the viewer's draft of the same type and resource with this key. */
  clientKey?: string;
}, workspace?: string, keepalive?: boolean): Promise<Draft> {
  const init = jsonRequest("POST", input);
  return workspaceRequest(workspace)("/api/drafts", { ...init, keepalive, headers: { ...init.headers, "Idempotency-Key": creationKey } });
}
export function updateDraft(
  id: string,
  input: Partial<Omit<Draft, "id" | "userId" | "createdAt" | "updatedAt">>,
  workspace?: string,
  keepalive?: boolean,
): Promise<Draft> {
  return workspaceRequest(workspace)(`/api/drafts/${id}`, { ...jsonRequest("PATCH", input), keepalive });
}
export function deleteDraft(id: string, workspace?: string, updatedAt?: string, keepalive?: boolean): Promise<void> {
  const query = updatedAt === undefined ? "" : "?updatedAt=" + encodeURIComponent(updatedAt);
  return workspaceRequest(workspace)(`/api/drafts/${id}${query}`, { method: "DELETE", keepalive });
}
export function deleteAllDrafts(revisions: Record<string, string>): Promise<void> {
  return request("/api/drafts", jsonRequest("DELETE", { revisions }));
}
export async function listDrafts(workspaceKey?: string, signal?: AbortSignal, onPartial: (error: unknown) => void = error => { throw error }): Promise<Draft[]> {
  const drafts: Draft[] = [];
  const headers = workspaceKey ? { "X-Workspace-Key": workspaceKey } : undefined;
  const seen = new Set<string>();
  let cursor: string | null = null;
  do {
    const path: string = cursor ? `/api/drafts?cursor=${encodeURIComponent(cursor)}` : "/api/drafts";
    const page = await request<Draft[]>(path, {
      headers, signal,
      onResponse: response => { cursor = response.headers?.get("X-Next-Cursor") ?? null; },
    }).catch(error => {
      if (!drafts.length || signal?.aborted) throw error;
      onPartial(error);
      return null;
    });
    if (!page) break;
    if (cursor && seen.has(cursor)) throw new Error("Repeated draft cursor");
    if (cursor) seen.add(cursor);
    drafts.push(...page);
  } while (cursor);
  return drafts;
}
function favoriteURL(type: string, id: string, tab?: string) {
  return `/api/favorites/${type}/${id}${tab ? `?tab=${encodeURIComponent(tab)}` : ""}`;
}
export function addFavorite(type: string, id: string, tab?: string, workspace?: string): Promise<Favorite> {
  return workspaceRequest(workspace)(favoriteURL(type, id, tab), { method: "PUT" });
}
export function fetchTeamDefaultFavorites(teamId: string): Promise<{ items: TeamDefaultFavorite[] }> {
  return request(`/api/teams/${encodeURIComponent(teamId)}/default-favorites`)
}
export function replaceTeamDefaultFavorites(teamId: string, items: Array<Pick<TeamDefaultFavorite, 'resourceType' | 'resourceId'>>): Promise<{ items: TeamDefaultFavorite[] }> {
  return request(`/api/teams/${encodeURIComponent(teamId)}/default-favorites`, jsonRequest('PUT', {
    items: items.map(({ resourceType, resourceId }) => ({ resourceType, resourceId })),
  }))
}
export function removeFavorite(type: string, id: string, tab?: string, workspace?: string): Promise<void> {
  return workspaceRequest(workspace)(favoriteURL(type, id, tab), { method: "DELETE" });
}
export function updateFavorite(
  type: string,
  id: string,
  input: { folderId?: string; position?: number },
  tab?: string,
): Promise<Favorite> {
  return request(favoriteURL(type, id, tab), jsonRequest("PATCH", input));
}
export function createFavoriteFolder(
  name: string,
): Promise<import("@/types/flow").FavoriteFolder> {
  return request("/api/favorite-folders", jsonRequest("POST", { name }));
}
export function updateFavoriteFolder(
  id: string,
  input: { name?: string; position?: number },
): Promise<import("@/types/flow").FavoriteFolder> {
  return request(
    `/api/favorite-folders/${encodeURIComponent(id)}`,
    jsonRequest("PATCH", input),
  );
}
export function deleteFavoriteFolder(id: string): Promise<void> {
  return request(`/api/favorite-folders/${encodeURIComponent(id)}`, {
    method: "DELETE",
  });
}
export function addSubscription(
  type: string,
  id: string,
  events?: string[],
): Promise<Subscription> {
  return request(`/api/subscriptions/${type}/${id}`, {
    method: "PUT",
    body: events ? JSON.stringify({ events }) : undefined,
  });
}
/** Resolves to the record the server kept (its Pulse part / opt-out), when it returns one. */
export function removeSubscription(type: string, id: string): Promise<Subscription | undefined> {
  return request(`/api/subscriptions/${type}/${id}`, { method: "DELETE" });
}
export function restoreTrashEntry<T = unknown>(id: string): Promise<T> {
  return request(`/api/trash/${id}/restore`, { method: "POST" });
}
export function previewImport(file: File): Promise<ImportJob> {
  const body = new FormData();
  body.append("file", file);
  return request("/api/imports/preview", { method: "POST", body });
}
export function commitImport(
  id: string,
  mapping: Record<string, string>,
  teamId: string,
): Promise<ImportJob> {
  return request(
    `/api/imports/${id}/commit`,
    jsonRequest("POST", { mapping, teamId }),
  );
}
export function listImports(): Promise<ImportJob[]> {
  return request("/api/imports");
}
export function getImport(id: string, signal?: AbortSignal): Promise<ImportJob> {
  return request(`/api/imports/${id}`, { signal });
}
export function cancelImport(id: string): Promise<ImportJob> {
  return request(`/api/imports/${id}/cancel`, { method: "POST" });
}
export function retryImport(id: string): Promise<ImportJob> {
  return request(`/api/imports/${id}/retry`, { method: "POST" });
}
export function resumeImport(id: string): Promise<ImportJob> {
  return request(`/api/imports/${id}/resume`, { method: "POST" });
}
export function createExport(
  format: "json" | "csv",
  includePrivate: boolean,
): Promise<ExportJob> {
  return request(
    "/api/exports",
    jsonRequest("POST", { format, includePrivate }),
  );
}
export function listExports(): Promise<ExportJob[]> {
  return request("/api/exports");
}
export function getExport(id: string): Promise<ExportJob> {
  return request(`/api/exports/${id}`);
}
export function retryExport(id: string): Promise<ExportJob> {
  return request(`/api/exports/${id}/retry`, { method: "POST" });
}
export function getAnalyticsOverview(
  since?: string,
): Promise<Record<string, unknown>> {
  return request(
    `/api/analytics/overview${since ? `?since=${encodeURIComponent(since)}` : ""}`,
  );
}
export function exportDownloadUrl(id: string) {
  return `/api/exports/${encodeURIComponent(id)}/download?workspace=${encodeURIComponent(currentWorkspaceKey())}`;
}
export function previewMigration(file: File): Promise<MigrationJob> {
  const body = new FormData();
  body.append("file", file);
  return request("/api/migrations/preview", { method: "POST", body });
}
export function updateMigrationMappings(
  id: string,
  input: {
    mappings: Partial<MigrationEntityMapping>[];
    target?: "flow" | "linear";
    targetTeamId?: string;
  },
): Promise<MigrationJob> {
  return request(`/api/migrations/${id}/mappings`, jsonRequest("PATCH", input));
}
export function inviteMigrationUsers(id: string): Promise<MigrationJob> {
  return request(`/api/migrations/${id}/invite-users`, { method: "POST" });
}
export function scanLinearMigrationTarget(
  id: string,
  input: { apiToken: string; targetTeamId: string },
): Promise<MigrationJob> {
  return request(
    `/api/migrations/${id}/linear/scan`,
    jsonRequest("POST", input),
  );
}
export function executeMigration(
  id: string,
  input: {
    target: "flow" | "linear";
    targetTeamId?: string;
    apiToken?: string;
  },
): Promise<MigrationJob> {
  return request(`/api/migrations/${id}/execute`, jsonRequest("POST", input));
}
export function rollbackMigration(
  id: string,
  apiToken?: string,
): Promise<MigrationJob> {
  return request(
    `/api/migrations/${id}/rollback`,
    jsonRequest("POST", { apiToken }),
  );
}
export function migrationBundleDownloadUrl(workspaceKey: string) {
  return `/api/migrations/bundle?workspace=${encodeURIComponent(workspaceKey)}`;
}
export function migrationManifestDownloadUrl(id: string, workspaceKey: string) {
  return `/api/migrations/${id}/manifest?workspace=${encodeURIComponent(workspaceKey)}`;
}
type PageResult<T> = { nodes: T[]; nextCursor: string; total: number };
export function listProjectRelations(
  id: string,
): Promise<PageResult<import("@/types/flow").ProjectRelation>> {
  return request(`/api/projects/${id}/relations`);
}
export function listProjectHistory(
  id: string,
): Promise<PageResult<import("@/types/flow").AuditLogEntry>> {
  return readHistory<import("@/types/flow").AuditLogEntry>(`/api/projects/${encodeURIComponent(id)}/history?limit=200`);
}
export function createProjectRelation(
  id: string,
  input: Partial<import("@/types/flow").ProjectRelation>,
): Promise<import("@/types/flow").ProjectRelation> {
  return request(`/api/projects/${id}/relations`, jsonRequest("POST", input));
}
export function deleteProjectRelation(
  id: string,
  relationId: string,
): Promise<void> {
  return request(`/api/projects/${id}/relations/${relationId}`, {
    method: "DELETE",
  });
}
export function listInitiativeHistory(
  id: string,
): Promise<PageResult<import("@/types/flow").AuditLogEntry>> {
  return readHistory<import("@/types/flow").AuditLogEntry>(`/api/initiatives/${encodeURIComponent(id)}/history?limit=200`);
}
export function listInitiativeRelations(
  id: string,
): Promise<PageResult<import("@/types/flow").InitiativeRelation>> {
  return request(`/api/initiatives/${id}/relations`);
}
export function createInitiativeRelation(
  id: string,
  input: Partial<import("@/types/flow").InitiativeRelation>,
): Promise<import("@/types/flow").InitiativeRelation> {
  return request(
    `/api/initiatives/${id}/relations`,
    jsonRequest("POST", input),
  );
}
export function deleteInitiativeRelation(
  id: string,
  relationId: string,
): Promise<void> {
  return request(`/api/initiatives/${id}/relations/${relationId}`, {
    method: "DELETE",
  });
}
export function listDocumentDrafts(
  id: string,
): Promise<PageResult<import("@/types/flow").DocumentContentDraft>> {
  return request(`/api/documents/${id}/drafts`);
}
export function saveDocumentDraft(
  id: string,
  input: Partial<import("@/types/flow").DocumentContentDraft>,
): Promise<import("@/types/flow").DocumentContentDraft> {
  return request(`/api/documents/${id}/drafts`, jsonRequest("POST", input));
}
export function publishDocumentDraft(
  id: string,
  draftId: string,
): Promise<FlowDocument> {
  return request(`/api/documents/${id}/drafts/${draftId}/publish`, {
    method: "POST",
  });
}
export function deleteDocumentDraft(
  id: string,
  draftId: string,
): Promise<void> {
  return request(`/api/documents/${id}/drafts/${draftId}`, {
    method: "DELETE",
  });
}
export function fetchCustomerTaxonomy(): Promise<{
  statuses: import("@/types/flow").CustomerStatus[];
  tiers: import("@/types/flow").CustomerTier[];
}> {
  return request("/api/customer-taxonomy");
}
export function createCustomerStatus(input: {
  name: string;
  color: string;
}): Promise<import("@/types/flow").CustomerStatus> {
  return request("/api/customer-statuses", jsonRequest("POST", input));
}
export function updateCustomerStatus(
  id: string,
  input: Record<string, unknown>,
): Promise<import("@/types/flow").CustomerStatus> {
  return request(`/api/customer-statuses/${id}`, jsonRequest("PATCH", input));
}
export function deleteCustomerStatus(id: string): Promise<void> {
  return request(`/api/customer-statuses/${id}`, { method: "DELETE" });
}
export function createCustomerTier(input: {
  name: string;
  color: string;
}): Promise<import("@/types/flow").CustomerTier> {
  return request("/api/customer-tiers", jsonRequest("POST", input));
}
export function updateCustomerTier(
  id: string,
  input: Record<string, unknown>,
): Promise<import("@/types/flow").CustomerTier> {
  return request(`/api/customer-tiers/${id}`, jsonRequest("PATCH", input));
}
export function deleteCustomerTier(id: string): Promise<void> {
  return request(`/api/customer-tiers/${id}`, { method: "DELETE" });
}
export function archiveCustomerNeed(
  id: string,
  archived = true,
): Promise<CustomerRequest> {
  return request(`/api/customer-requests/${id}/archive`, {
    method: archived ? "POST" : "DELETE",
  });
}
export function listReleaseNotes(
  id: string,
): Promise<PageResult<import("@/types/flow").ReleaseNote>> {
  return request(`/api/releases/${id}/notes`);
}
export function createReleaseNote(
  id: string,
  input: Partial<import("@/types/flow").ReleaseNote>,
  workspace?: string,
  creationKey: string = crypto.randomUUID(),
): Promise<import("@/types/flow").ReleaseNote> {
  const init = jsonRequest("POST", input);
  return workspaceRequest(workspace)(`/api/releases/${id}/notes`, { ...init, headers: { ...init.headers, "Idempotency-Key": creationKey } });
}
export function updateReleaseNote(
  id: string,
  noteId: string,
  input: Record<string, unknown>,
  workspace?: string,
): Promise<import("@/types/flow").ReleaseNote> {
  return workspaceRequest(workspace)(
    `/api/releases/${id}/notes/${noteId}`,
    jsonRequest("PATCH", input),
  );
}
export function fetchTeamResources(workspaceKey: string, id: string, signal?: AbortSignal): Promise<{
  sections: import("@/types/flow").TeamResourceSection[];
  resources: import("@/types/flow").TeamPinnedResource[];
}> {
  return request(`/api/teams/${encodeURIComponent(id)}/resources`, { signal, headers: { 'X-Workspace-Key': workspaceKey } });
}
export function createTeamResourceSection(
  id: string,
  name: string,
): Promise<import("@/types/flow").TeamResourceSection> {
  return request(
    `/api/teams/${id}/resource-sections`,
    jsonRequest("POST", { name }),
  );
}
export function updateTeamResourceSection(
  id: string,
  sectionId: string,
  input: { name?: string; position?: number },
): Promise<import("@/types/flow").TeamResourceSection> {
  return request(
    `/api/teams/${id}/resource-sections/${sectionId}`,
    jsonRequest("PATCH", input),
  );
}
export function deleteTeamResourceSection(
  id: string,
  sectionId: string,
): Promise<void> {
  return request(`/api/teams/${id}/resource-sections/${sectionId}`, {
    method: "DELETE",
  });
}
export function pinTeamResource(
  id: string,
  input: Partial<import("@/types/flow").TeamPinnedResource>,
): Promise<import("@/types/flow").TeamPinnedResource> {
  return request(`/api/teams/${id}/resources`, jsonRequest("POST", input));
}
export function updateTeamResource(
  id: string,
  resourceId: string,
  input: { title?: string; sectionId?: string; position?: number },
  workspace?: string,
): Promise<import("@/types/flow").TeamPinnedResource> {
  return workspaceRequest(workspace)(
    `/api/teams/${id}/resources/${resourceId}`,
    jsonRequest("PATCH", input),
  );
}
export function deleteTeamResource(
  id: string,
  resourceId: string,
  workspace?: string,
): Promise<void> {
  return workspaceRequest(workspace)(`/api/teams/${id}/resources/${resourceId}`, {
    method: "DELETE",
  });
}
export function listAgentActivities(
  sessionId?: string,
): Promise<PageResult<import("@/types/flow").AgentActivity>> {
  return request(
    `/api/agent/activities${sessionId ? `?sessionId=${encodeURIComponent(sessionId)}` : ""}`,
  );
}
export function createAgentActivity(
  input: Partial<import("@/types/flow").AgentActivity>,
): Promise<import("@/types/flow").AgentActivity> {
  return request("/api/agent/activities", jsonRequest("POST", input));
}
export function listAIConversations(): Promise<
  PageResult<import("@/types/flow").AIConversation>
> {
  return request("/api/ai/conversations");
}
export function createAIConversation(
  input: Partial<import("@/types/flow").AIConversation>,
): Promise<import("@/types/flow").AIConversation> {
  return request("/api/ai/conversations", jsonRequest("POST", input));
}
export function createAIPromptProgress(
  input: Partial<import("@/types/flow").AIPromptProgress>,
): Promise<import("@/types/flow").AIPromptProgress> {
  return request("/api/ai/prompt-progress", jsonRequest("POST", input));
}
export type SearchOptions = {
  limit?: number;
  teamId?: string;
  stateId?: string;
  statusType?: string;
  assigneeId?: string;
  creatorId?: string;
  createdAfter?: string;
  createdBefore?: string;
  updatedAfter?: string;
  updatedBefore?: string;
  includeArchived?: boolean;
  sort?: 'relevance' | 'createdAt' | 'updatedAt' | 'title';
  filter?: Record<string, unknown>;
  cursor?: string;
};

function searchParams(query: string, types: string[], options: SearchOptions) {
  const params = new URLSearchParams({ q: query });
  for (const [key, value] of Object.entries(options)) {
    if (value !== undefined) params.set(key, key === 'filter' ? JSON.stringify(value) : String(value));
  }
  if (types.length) params.set('types', types.join(','));
  return params;
}

export function searchWorkspace(
  query: string,
  types: SearchResourceType[] = [],
  options: number | SearchOptions = 40,
  signal?: AbortSignal,
): Promise<SearchResponse> {
  const params = searchParams(query, types, typeof options === 'number' ? { limit: options } : options);
  return request(`/api/search?${params}`, { signal });
}
export function fetchAgentStatus(): Promise<
  import("@/types/flow").AgentStatus
> {
  return request("/api/agent/status");
}
export function sendAgentMessage(input: {
  message: string;
  issueIds: string[];
  history: import("@/types/flow").AgentChatMessage[];
}): Promise<import("@/types/flow").AgentChatResponse> {
  return request("/api/agent/chat", jsonRequest("POST", input));
}
type AgentHistory = import("@/types/flow").AgentSession[];
export function listAgentSessions(cursor = "", signal?: AbortSignal): Promise<AgentHistory | { items: AgentHistory; nextCursor: string }> {
  return request(`/api/agent/sessions?cursor=${encodeURIComponent(cursor)}`, { signal });
}
export function getAgentSession(
  id: string,
): Promise<import("@/types/flow").AgentSession> {
  return request(`/api/agent/sessions/${encodeURIComponent(id)}`);
}
/** Records that the viewer has seen the chat up to its latest change (the reference app's unread dot clears). */
export function markAgentSessionRead(id: string): Promise<import("@/types/flow").AgentSession> {
  return request(`/api/agent/sessions/${encodeURIComponent(id)}/read`, { method: "POST" });
}
/** Rates an assistant reply: `rating: ""` removes the rating (and its note). Returns the updated chat. */
export function updateAgentMessageFeedback(id: string, messageId: string, input: { rating?: "positive" | "negative" | ""; comment?: string }): Promise<import("@/types/flow").AgentSession> {
  return request(`/api/agent/sessions/${encodeURIComponent(id)}/messages/${encodeURIComponent(messageId)}/feedback`, jsonRequest("PUT", input));
}
/** Leaves a note about the whole chat (its menu's "Leave feedback…"). */
/** Reverts the Flow writes an agent reply made (all of them, or the given tool-call parts: one result card). */
export function undoAgentMessageChanges(id: string, messageId: string, partIds?: string[]): Promise<import("@/types/flow").AgentSession> {
  return request(`/api/agent/sessions/${encodeURIComponent(id)}/messages/${encodeURIComponent(messageId)}/undo`, jsonRequest("POST", { partIds }));
}

/** Re-applies agent writes that were undone. */
export function restoreAgentMessageChanges(id: string, messageId: string, partIds?: string[]): Promise<import("@/types/flow").AgentSession> {
  return request(`/api/agent/sessions/${encodeURIComponent(id)}/messages/${encodeURIComponent(messageId)}/restore`, jsonRequest("POST", { partIds }));
}

export function createAgentSessionFeedback(id: string, comment: string): Promise<import("@/types/flow").AgentSession> {
  return request(`/api/agent/sessions/${encodeURIComponent(id)}/feedback`, jsonRequest("POST", { comment }));
}
/** Stops the reply running for a chat (it keeps running on the server when the page goes away). */
export function stopAgentSession(id: string, messageId?: string): Promise<void> {
  return request(`/api/agent/sessions/${encodeURIComponent(id)}/stop${messageId ? "?messageId=" + encodeURIComponent(messageId) : ""}`, { method: "POST" });
}
export function createAgentSession(input: {
  message: string;
  issueIds?: string[];
  projectIds?: string[];
  documentIds?: string[];
  initiativeIds?: string[];
  skillIds?: string[];
  location?: "page" | "toolbar";
}): Promise<import("@/types/flow").AgentSession> {
  return request("/api/agent/sessions", jsonRequest("POST", input));
}
export function createAgentSessionMessage(
  id: string,
  message: string,
): Promise<import("@/types/flow").AgentSession> {
  return request(
    `/api/agent/sessions/${encodeURIComponent(id)}/messages`,
    jsonRequest("POST", { message }),
  );
}
export function updateAgentSessionMessage(
  id: string,
  messageId: string,
  message: string,
): Promise<import("@/types/flow").AgentSession> {
  return request(
    `/api/agent/sessions/${encodeURIComponent(id)}/messages/${encodeURIComponent(messageId)}`,
    jsonRequest("PATCH", { message }),
  );
}
export function updateAgentSession(
  id: string,
  input: { title?: string; favorite?: boolean; location?: "page" | "toolbar" },
): Promise<import("@/types/flow").AgentSession> {
  return request(
    `/api/agent/sessions/${encodeURIComponent(id)}`,
    jsonRequest("PATCH", input),
  );
}
export function deleteAgentSession(id: string): Promise<void> {
  return request(`/api/agent/sessions/${encodeURIComponent(id)}`, {
    method: "DELETE",
  });
}
/** Undoes a delete: the chat comes back with its messages and files while the server still keeps it. */
export function restoreAgentSession(id: string): Promise<import("@/types/flow").AgentSession> {
  return request(`/api/agent/sessions/${encodeURIComponent(id)}/restore`, jsonRequest("POST", {}));
}
export function resolveAgentApproval(
  sessionId: string,
  approvalId: string,
  decision: "approve" | "reject",
): Promise<{ approvalId: string; decision: "approved" | "rejected" }> {
  return request(
    `/api/agent/sessions/${encodeURIComponent(sessionId)}/approvals/${encodeURIComponent(approvalId)}`,
    jsonRequest("POST", { decision }),
  );
}
export function listAgentSkills(): Promise<
  import("@/types/flow").PersonalAgentSkill[]
> {
  return request("/api/agent/skills");
}
export function createAgentSkill(input: {
  name: string;
  instructions: string;
}): Promise<import("@/types/flow").PersonalAgentSkill> {
  return request("/api/agent/skills", jsonRequest("POST", input));
}
export function updateAgentSkill(
  id: string,
  input: { name: string; instructions: string },
): Promise<import("@/types/flow").PersonalAgentSkill> {
  return request(
    `/api/agent/skills/${encodeURIComponent(id)}`,
    jsonRequest("PATCH", input),
  );
}
export function deleteAgentSkill(id: string): Promise<void> {
  return request(`/api/agent/skills/${encodeURIComponent(id)}`, {
    method: "DELETE",
  });
}
export function clearSearchHistory(): Promise<void> {
  return request("/api/search/history", { method: "DELETE" });
}
const recentVisits = new Map<string, { session: AbortSignal; save: ReturnType<typeof createSerialSave>; pending: Promise<void> }>();
export function recordRecentResource(
  type: SearchResourceType,
  id: string,
): Promise<void> {
  const workspace = currentWorkspaceKey();
  const key = JSON.stringify([workspace, type, id]);
  const session = currentWriteSession();
  const current = recentVisits.get(key);
  const save = current?.session === session ? current.save : createSerialSave();
  const pending = save(() => workspaceRequest(workspace)<void>("/api/recent", jsonRequest("POST", { type, id })));
  recentVisits.set(key, { session, save, pending });
  return pending.finally(() => {
    if (recentVisits.get(key)?.pending === pending) recentVisits.delete(key);
  });
}
export function updatePresence(
  clientId: string,
  issueId: string | undefined,
  route: string,
  active = true,
): Promise<Presence[] | undefined> {
  return request(
    '/api/realtime/presence?issues=paged',
    { ...jsonRequest("POST", { clientId, issueId, route, active }), headers: { "Content-Type": "application/json", "X-Flow-Presence": "minimal" } },
  );
}
export function updateDocumentPresence(
  clientId: string,
  documentId: string,
  route: string,
  active = true,
): Promise<Presence[] | undefined> {
  return request(
    "/api/realtime/presence",
    { ...jsonRequest("POST", { clientId, documentId, route, active }), headers: { "Content-Type": "application/json", "X-Flow-Presence": "minimal" } },
  );
}

export async function createIssue(input: {
  title: string;
  description: string;
  descriptionState?: string;
  descriptionData?: Record<string, unknown>;
  contentState?: string;
  teamId: string;
  parentId?: string;
  stateId?: string;
  priority?: number;
  estimate?: number;
  assigneeId?: string;
  projectId?: string;
  projectMilestoneId?: string;
  cycleId?: string;
  dueDate?: string;
  labelIds?: string[];
  templateId?: string;
  recurrence?: string;
  nextOccurrenceAt?: string;
  icon?: string;
}): Promise<Issue> {
  return request('/api/issue-records', {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(input),
  });
}

export type RecurringSubIssueInput = {
  title: string;
  description?: string;
  priority?: number;
  assigneeId?: string;
  labelIds?: string[];
};
export type RecurringIssueCreateInput = {
  title: string;
  description: string;
  descriptionState?: string;
  stateId?: string;
  priority?: number;
  assigneeId?: string;
  projectId?: string;
  labelIds?: string[];
  icon?: string;
  /** First due date, YYYY-MM-DD. */
  dueDate: string;
  recurrence: string;
  subIssues?: RecurringSubIssueInput[];
};
/** Issues of the team that currently own a schedule, sorted by next due date (index-served, paged-safe). */
export function listRecurringIssues(teamId: string, signal?: AbortSignal): Promise<{ issues: Issue[] }> {
  return request(`/api/teams/${encodeURIComponent(teamId)}/recurring-issues`, { signal });
}
/** Creates the first instance (and its sub-issues) of a recurring issue in one mutation. */
export function createRecurringIssue(teamId: string, input: RecurringIssueCreateInput): Promise<{ issue: Issue; subIssues: Issue[] }> {
  return request(`/api/teams/${encodeURIComponent(teamId)}/recurring-issues`, jsonRequest("POST", input));
}

export function updateIssue(
  issueId: string,
  input: IssueUpdateInput,
  workspaceKey = currentWorkspaceKey(),
): Promise<Issue> {
  const path = `/api/issue-records/${encodeURIComponent(issueId)}`;
  // Writes of one issue run in order, each sending the version the one
  // before it returned (see issue-mutation-queue).
  return queueIssueUpdate(issueId, path, input, body => workspaceRequest(workspaceKey)(path, jsonRequest("PATCH", body)), workspaceKey);
}
export function shareIssue(issueId: string): Promise<{ issue: Issue; token: string; url: string }> {
  return request(`/api/issues/${issueId}/share`, jsonRequest("POST", {}));
}
export function unshareIssue(issueId: string): Promise<void> {
  return request(`/api/issues/${issueId}/share`, { method: "DELETE" });
}
export function setIssueReleases(
  issueId: string,
  releaseIds: string[],
): Promise<Release[]> {
  return request(
    `/api/issues/${issueId}/releases`,
    jsonRequest("PUT", { releaseIds }),
  );
}
export function updateCycle(
  id: string,
  input: CycleMutationInput,
): Promise<Cycle> {
  return request(`/api/cycles/${id}`, {
    method: "PATCH",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(input),
  });
}
export type CycleCapacity = {
  cycleId: string;
  capacity: number;
  capacityOverride?: number | null;
  capacityAutomatic: number;
  capacitySource: "override" | "velocity" | "default";
  weekdays: string[];
  members: Array<{ user: User; capacity: Record<string, number> }>;
};
export function getCycleCapacity(id: string): Promise<CycleCapacity> {
  return request(`/api/cycles/${id}/capacity`);
}
export type CycleGraphTotals = {
  scope: number;
  started: number;
  completed: number;
  scopePoints: number;
  startedPoints: number;
  completedPoints: number;
};
/** One cycle day; values are the state at the end of the day in the team timezone. */
export type CycleGraphDay = CycleGraphTotals & { date: string; future?: boolean };
export type CycleGraphBreakdownRow = CycleGraphTotals & { id: string };
export type CycleGraphData = {
  truncated?: boolean;
  cycleId: string;
  timezone: string;
  startDate: string;
  endDate: string;
  /** Set while the cycle is in progress. */
  today?: string;
  /** Whether the team uses estimates, so a points view is meaningful. */
  estimates: boolean;
  days: CycleGraphDay[];
  summary: CycleGraphTotals & { added: number; removed: number; addedPoints: number; removedPoints: number };
  breakdown: { assignees: CycleGraphBreakdownRow[]; labels: CycleGraphBreakdownRow[]; projects: CycleGraphBreakdownRow[] };
};
export function getCycleGraph(id: string): Promise<CycleGraphData> {
  return request(`/api/cycles/${id}/graph`);
}
export function updateCycleCapacity(
  id: string,
  /** capacity: the override; null returns to the automatic capacity. */
  input: { capacity?: number | null; capacityByMember?: Record<string, Record<string, number>> },
): Promise<Cycle> {
  return request(`/api/cycles/${id}/capacity`, jsonRequest("PUT", input));
}
export function startCycle(id: string): Promise<Cycle> {
  return request(`/api/cycles/${id}/start`, { method: "POST" });
}
export function createCycleResource(
  id: string,
  input: {
    type: "link" | "document";
    title?: string;
    url?: string;
    documentId?: string;
  },
): Promise<import("@/types/flow").CycleResource> {
  return request(`/api/cycles/${id}/resources`, jsonRequest("POST", input));
}
export function deleteCycleResource(
  id: string,
  resourceId: string,
): Promise<void> {
  return request(`/api/cycles/${id}/resources/${resourceId}`, {
    method: "DELETE",
  });
}
export function getCycleCalendarFeed(id: string): Promise<{ url: string }> {
  return request(`/api/cycles/${id}/calendar-token`, { method: "POST" });
}
/** Permanently deletes a team's cycle history; cycles must be disabled. */
export function deleteTeamCycles(teamId: string): Promise<{ deleted: boolean }> {
  return request(`/api/teams/${teamId}/cycles`, { method: "DELETE" });
}
export function updateCycleSettings(
  teamId: string,
  input: CycleSettingsMutationInput,
): Promise<CycleSettings> {
  return request(`/api/teams/${teamId}/cycle-settings`, {
    method: "PATCH",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(input),
  });
}

/** Deletes (trashes) an issue with its sub-issues; `keepSubIssues` (converting to a project) detaches them instead. */
export function deleteIssue(issueId: string, options: { keepSubIssues?: boolean } = {}): Promise<void> {
  const workspaceKey = typeof window === 'undefined' ? '' : decodeURIComponent(window.location.pathname.split('/').filter(Boolean)[0] ?? '');
  return request<void>(`/api/issues/${issueId}${options.keepSubIssues ? '?subIssues=keep' : ''}`, { method: "DELETE" }).then(()=>{
    window.dispatchEvent(new CustomEvent('flow-issue-query-invalidated',{detail:{workspaceKey,issueId,removedIssueIds:[issueId]}}));
  });
}
export function toggleIssueReaction(
  issueId: string,
  emoji: string,
): Promise<Issue> {
  const send = workspaceRequest();
  return queueIssueWrite(issueId, () => send(`/api/issues/${issueId}/reactions`, jsonRequest("POST", { emoji })));
}
export function createIssueLink(
  issueId: string,
  input: { url: string; title?: string },
): Promise<Attachment> {
  return request(`/api/issues/${issueId}/links`, jsonRequest("POST", input));
}
export function updateIssueLinkAttachment(
  issueId: string,
  attachmentId: string,
  input: { url?: string; title?: string },
): Promise<Attachment> {
  return request(`/api/issues/${issueId}/attachments/${attachmentId}`, jsonRequest("PATCH", input));
}
export function createIssueReminder(
  issueId: string,
  remindAt: string,
): Promise<Notification> {
  return request(
    `/api/issues/${issueId}/reminders`,
    jsonRequest("POST", { remindAt }),
  );
}
export function createIssueLoopRun(
  issueId: string,
  prompt?: string,
): Promise<Ask> {
  return request(
    `/api/issues/${issueId}/loop-runs`,
    jsonRequest("POST", { prompt }),
  );
}
export type LoopMutation = Partial<
  Pick<
    Loop,
    | "name"
    | "description"
    | "status"
    | "icon"
    | "color"
    | "level"
    | "teamId"
    | "triggerType"
    | "triggerConfig"
    | "instructions"
    | "instructionsData"
    | "connectorIds"
    | "teamAccess"
    | "allowChangesOutsideTrigger"
    | "allowExternalSync"
    | "webSearch"
    | "codeAccess"
    | "enabled"
    | "ownerId"
    | "trustedSourceKeys"
    | "editPolicy"
  >
> & {
  /** A person's outputs (authoritative); null returns to the outputs read from the instructions. */
  outputContract?: LoopOutputContract | null;
};
/** Reads the loop's output contract now (or again, with force) and returns the loop. */
export function analyzeLoopOutputs(id: string, force = false): Promise<Loop> {
  return request(`/api/loops/${encodeURIComponent(id)}/output-contract`, jsonRequest("POST", { force }));
}
export function listLoops(workspaceKey?: string): Promise<Loop[]> {
  return request("/api/loops", workspaceKey ? { headers: { "X-Workspace-Key": workspaceKey } } : undefined);
}
export function getLoop(id: string): Promise<Loop> {
  return request(`/api/loops/${encodeURIComponent(id)}`);
}
/** Creates a draft loop; `templateId` / `prompt` seed it for the loop-builder agent. */
export function createLoop(
  input: LoopMutation & { level: Loop["level"]; templateId?: string; prompt?: string; attachmentIds?: string[] },
  workspace?: string,
): Promise<Loop> {
  return workspaceRequest(workspace)("/api/loops", jsonRequest("POST", input));
}
export function updateLoop(id: string, input: LoopMutation, workspace?: string, signal?: AbortSignal): Promise<Loop> {
  return workspaceRequest(workspace)(
    `/api/loops/${encodeURIComponent(id)}`,
    { ...jsonRequest("PATCH", input), signal },
  );
}
export function duplicateLoop(id: string): Promise<Loop> {
  return request(`/api/loops/${encodeURIComponent(id)}/duplicate`, { method: "POST" });
}
export function listLoopTemplates(): Promise<LoopTemplate[]> {
  return request("/api/loop-templates");
}
export function listLoopRuns(id: string): Promise<LoopRun[]> {
  return request(`/api/loops/${encodeURIComponent(id)}/runs`);
}
export function getLoopRun(id: string, runId: string): Promise<LoopRun> {
  return request(`/api/loops/${encodeURIComponent(id)}/runs/${encodeURIComponent(runId)}`);
}
/** Starts a run; event loops need the entity to run on (`entityId` may be an identifier like DEV-14). */
export function runLoopNow(id: string, target?: { entityType: string; entityId: string }): Promise<LoopRun> {
  return request(`/api/loops/${encodeURIComponent(id)}/runs`, target ? jsonRequest("POST", target) : { method: "POST" });
}
export function listLoopVersions(id: string): Promise<LoopVersion[]> {
  return request(`/api/loops/${encodeURIComponent(id)}/versions`);
}
export function getLoopVersion(id: string, versionId: string): Promise<LoopVersion> {
  return request(`/api/loops/${encodeURIComponent(id)}/versions/${encodeURIComponent(versionId)}`);
}
/** Applies a version's definition; the server records it as a new version. */
export function restoreLoopVersion(id: string, versionId: string): Promise<Loop> {
  return request(`/api/loops/${encodeURIComponent(id)}/versions/${encodeURIComponent(versionId)}/restore`, { method: "POST" });
}
/** 👍 / 👎 on a run; `null` removes the viewer's rating. */
/** Stops a running run (or the agent's answer to a reply), including the model request in flight. */
export function cancelLoopRun(id: string, runId: string): Promise<LoopRun> {
  return request(`/api/loops/${encodeURIComponent(id)}/runs/${encodeURIComponent(runId)}/cancel`, { method: "POST" });
}
export function rateLoopRun(id: string, runId: string, rating: "up" | "down" | null, comment?: string): Promise<LoopRun> {
  return request(
    `/api/loops/${encodeURIComponent(id)}/runs/${encodeURIComponent(runId)}/feedback`,
    jsonRequest("POST", comment === undefined ? { rating } : { rating, comment }),
  );
}
/** Replies on a finished run; the loop's agent answers in the background (poll the run). */
export function replyToLoopRun(
  id: string,
  runId: string,
  body: string,
  options: { skillIds?: string[]; attachments?: import("@/types/flow").AgentFileAttachment[] } = {},
): Promise<LoopRun> {
  const payload: Record<string, unknown> = { body };
  if (options.skillIds?.length) payload.skillIds = options.skillIds;
  if (options.attachments?.length) payload.attachments = options.attachments;
  return request(`/api/loops/${encodeURIComponent(id)}/runs/${encodeURIComponent(runId)}/replies`, jsonRequest("POST", payload));
}
/** The workspace audit log (admins), for refreshing the audit log page without a bootstrap reload. */
export async function listAuditLog(): Promise<import("@/types/flow").AuditLogEntry[]> {
  const entries: import("@/types/flow").AuditLogEntry[] = [];
  const headers = { "X-Workspace-Key": currentWorkspaceKey() };
  const query = new URLSearchParams({ first: "100" });
  const seen = new Set<string>();
  do {
    const { nodes, pageInfo } = await request<{ nodes: typeof entries; pageInfo: { hasNextPage: boolean; endCursor?: string } }>(`/api/workspace/audit-log?${query}`, { headers });
    entries.push(...nodes);
    if (!pageInfo.hasNextPage) break;
    const cursor = pageInfo.endCursor;
    if (!cursor || seen.has(cursor)) throw new Error("Invalid audit cursor");
    seen.add(cursor);
    query.set("after", cursor);
  } while (entries.length < 1000);
  return entries;
}
/** Uploads a file for the "Ask Flow to build the loop" prompt (sent as `attachmentIds` on create). */
export function uploadLoopAttachment(file: File): Promise<LoopAttachment> {
  const body = new FormData();
  body.append("file", file);
  return request("/api/loops/attachments", { method: "POST", body });
}
/** Uploads a file pasted or attached in the Agent composer; the message then carries it as a Markdown image, video or file line. */
export function uploadAgentFile(file: File, workspace?: string): Promise<AgentMessageAttachment & { url: string }> {
  const body = new FormData();
  body.append("file", file);
  return workspaceRequest(workspace)("/api/agent/uploads", { method: "POST", body });
}
export function getLoopConfig(): Promise<LoopConfig> {
  return request("/api/loop-config");
}
export function getLoopSettings(): Promise<LoopConfig> {
  return request("/api/workspace/loop-settings");
}
export function updateLoopSettings(
  input: Partial<Pick<LoopConfig, "externalLoopTriggers" | "trustedSourcesMode" | "trustedSourcesAllowlist" | "agentWebSearch">>,
): Promise<LoopConfig> {
  return request("/api/workspace/loop-settings", jsonRequest("PATCH", input));
}
export function deleteLoop(id: string, workspace?: string, expectedStatus?: "draft"): Promise<void> {
  return workspaceRequest(workspace)(`/api/loops/${encodeURIComponent(id)}${expectedStatus ? "?expectedStatus=draft" : ""}`, { method: "DELETE" });
}

export const batchDeleteIssues = (issueIds: string[], expectedVersions: Record<string, number>, workspace: string) =>
  requestRetryingBusy<void>("/api/issues/batch/delete", { ...withWorkspace(workspace, jsonRequest("POST", { issueIds, expectedVersions })),
    onResponse: response => { if (response.ok && response.status !== 204) throw new Error("Could not delete issues"); } }, 1);
export function batchUpdateIssues(
  issueIds: string[],
  update: IssueUpdateInput,
  workspace?: string,
  versions?: Record<string, number>,
): Promise<Issue[]> {
  const send = workspaceRequest(workspace);
  if (issueIds.length > 1000) return Promise.reject(new PulseApiError("batch updates are limited to 1000 issues", 400));
  return queueIssuesWrite(issueIds, update, expectedVersions => send("/api/issues/batch", jsonRequest("POST", { issueIds, update, expectedVersions })), workspace, versions);
}

export async function createComment(
  issueId: string,
  body: string,
  bodyData?: Record<string, unknown>,
  parentId?: string,
  creationKey?: string,
): Promise<Comment> {
  return request(`/api/issues/${issueId}/comments`, {
    method: "POST",
    headers: { "Content-Type": "application/json", ...(creationKey && { "Idempotency-Key": creationKey }) },
    body: JSON.stringify({ body, bodyData, parentId }),
  });
}

export function updateComment(
  issueId: string,
  commentId: string,
  body: string,
  bodyData?: Record<string, unknown>,
  expectedVersion?: number,
): Promise<Comment> {
  return request(`/api/issues/${issueId}/comments/${commentId}`, {
    method: "PATCH",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ body, bodyData, expectedVersion }),
  });
}
export function resolveComment(
  issueId: string,
  commentId: string,
  resolved: boolean,
  expectedVersion?: number,
  threadSummary?: { content: string; evalLogId?: string },
): Promise<Comment> {
  return request(`/api/issues/${issueId}/comments/${commentId}`, {
    method: "PATCH",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ resolved, expectedVersion, threadSummary }),
  });
}
export function resolveDocumentComment(
  documentId: string,
  commentId: string,
  resolved: boolean,
  expectedVersion?: number,
  threadSummary?: { content: string; evalLogId?: string },
): Promise<Comment> {
  return request(`/api/documents/${documentId}/comments/${commentId}`, {
    method: "PATCH",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ resolved, expectedVersion, threadSummary }),
  });
}
export function deleteComment(
  issueId: string,
  commentId: string,
): Promise<void> {
  return request(`/api/issues/${issueId}/comments/${commentId}`, {
    method: "DELETE",
  });
}
/** Subscribe to or mute one comment thread; `null` clears the explicit choice. */
export function setThreadSubscription(
  issueId: string,
  commentId: string,
  state: ThreadSubscriptionState | null,
): Promise<ThreadSubscription | void> {
  const path = `/api/issues/${issueId}/comments/${commentId}/subscription`;
  if (!state) return request(path, { method: "DELETE" });
  return request(path, {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ state }),
  });
}
export function toggleCommentReaction(
  issueId: string,
  commentId: string,
  emoji: string,
): Promise<Comment> {
  return request(`/api/issues/${issueId}/comments/${commentId}/reactions`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ emoji }),
  });
}

export function createRelation(
  issueId: string,
  type: IssueRelationType,
  relatedIssueId: string,
  workspace?: string,
): Promise<IssueRelation> {
  return workspaceRequest(workspace)(`/api/issues/${issueId}/relations`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ type, relatedIssueId }),
  });
}

export function deleteRelation(
  issueId: string,
  relationId: string,
): Promise<void> {
  return request(`/api/issues/${issueId}/relations/${relationId}`, {
    method: "DELETE",
  });
}

/** An attachment upload: `embed: false` keeps it out of the description; `onProgress` receives the share sent (0 to 1). */
export type AttachmentUploadOptions = { workspace?: string; embed?: boolean; onProgress?: (fraction: number) => void };
export function uploadAttachment(
  issueId: string,
  file: File,
  options?: AttachmentUploadOptions,
): Promise<Attachment> {
  const body = new FormData();
  body.append("file", file);
  if (options?.embed === false) {
    body.append("embed", "0");
  }
  return request(`/api/issues/${issueId}/attachments`, {
    method: "POST",
    headers: { "X-Workspace-Key": options?.workspace ?? currentWorkspaceKey() },
    body,
    onUploadProgress: options?.onProgress,
  });
}
export function uploadAttachmentFromURL(
  issueId: string,
  url: string,
  options?: { title?: string; embed?: boolean },
): Promise<Attachment> {
  return request(
    `/api/issues/${issueId}/attachments/from-url`,
    jsonRequest("POST", {
      url,
      title: options?.title,
      embed: options?.embed,
    }),
  );
}

export function deleteAttachment(
  issueId: string,
  attachmentId: string,
): Promise<void> {
  return request(`/api/issues/${issueId}/attachments/${attachmentId}`, {
    method: "DELETE",
  });
}
export function fetchInboxNotifications(query = "", signal?: AbortSignal, workspaceKey?: string): Promise<NotificationList> {
  return request(`/api/notifications${query}`, { signal, ...(workspaceKey ? { headers: { 'X-Workspace-Key': workspaceKey } } : {}) });
}
export function updateInboxNotification(
  notificationId: string,
  input: NotificationMutationInput,
): Promise<Notification> {
  return request(`/api/notifications/${notificationId}`, {
    method: "PATCH",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(input),
  });
}
export function batchNotifications(
  action:
    | "delete"
    | "deleteAll"
    | "deleteRead"
    | "deleteReadCompleted"
    | "markRead"
    | "markAllRead"
    | "markUnread"
    | "archive"
    | "archiveAll"
    | "unarchive"
    | "snooze"
    | "snoozeAll"
    | "unsnooze",
  ids?: string[],
  snoozedUntil?: string,
): Promise<{ updated: number }> {
  return request(
    "/api/notifications/batch",
    jsonRequest("POST", { action, ids, snoozedUntil }),
  );
}
export function listPushSubscriptions(): Promise<PushSubscription[]> {
  return request("/api/push-subscriptions");
}
export function createPushSubscription(input: {
  endpoint: string;
  p256dh: string;
  auth: string;
}): Promise<PushSubscription> {
  return request("/api/push-subscriptions", jsonRequest("POST", input));
}
export function deletePushSubscription(id: string): Promise<void> {
  return request(`/api/push-subscriptions/${id}`, { method: "DELETE" });
}
export function listTriageResponsibilities(
  teamId: string,
): Promise<TriageResponsibility[]> {
  return request(`/api/teams/${teamId}/triage-responsibilities`);
}
export function createTriageResponsibility(
  teamId: string,
  input: {
    name: string;
    mode: "individual" | "roundRobin";
    userIds: string[];
    enabled?: boolean;
  },
): Promise<TriageResponsibility> {
  return request(
    `/api/teams/${teamId}/triage-responsibilities`,
    jsonRequest("POST", input),
  );
}
export function updateTriageResponsibility(
  teamId: string,
  id: string,
  input: {
    name: string;
    mode: "individual" | "roundRobin";
    userIds: string[];
    enabled?: boolean;
  },
): Promise<TriageResponsibility> {
  return request(
    `/api/teams/${teamId}/triage-responsibilities/${id}`,
    jsonRequest("PATCH", input),
  );
}
export function deleteTriageResponsibility(
  teamId: string,
  id: string,
): Promise<void> {
  return request(`/api/teams/${teamId}/triage-responsibilities/${id}`, {
    method: "DELETE",
  });
}
export function listTriageRules(teamId: string): Promise<TriageRoutingRule[]> {
  return request(`/api/teams/${teamId}/triage-rules`);
}
export function createTriageRule(
  teamId: string,
  input: {
    name: string;
    position?: number;
    enabled?: boolean;
    conditions: Record<string, string>;
    responsibilityId: string;
    priority?: number;
    labelIds: string[];
  },
): Promise<TriageRoutingRule> {
  return request(
    `/api/teams/${teamId}/triage-rules`,
    jsonRequest("POST", input),
  );
}
export function updateTriageRule(
  teamId: string,
  id: string,
  input: {
    name: string;
    position?: number;
    enabled?: boolean;
    conditions: Record<string, string>;
    responsibilityId: string;
    priority?: number;
    labelIds: string[];
  },
): Promise<TriageRoutingRule> {
  return request(
    `/api/teams/${teamId}/triage-rules/${id}`,
    jsonRequest("PATCH", input),
  );
}
export function deleteTriageRule(teamId: string, id: string): Promise<void> {
  return request(`/api/teams/${teamId}/triage-rules/${id}`, {
    method: "DELETE",
  });
}
export function fetchIssueSuggestionPreview(
  text: string,
  teamId: string,
  signal?: AbortSignal,
): Promise<{ suggestions: IssueSuggestionPreview[] }> {
  const params = new URLSearchParams({ text, teamId });
  return request(`/api/issue-suggestions?${params}`, { signal });
}
export function fetchIssueSuggestions(
  issueId: string,
  signal?: AbortSignal,
): Promise<{
  issueId: string;
  suggestionsGeneratedAt?: string;
  suggestions: IssueSuggestion[];
  /** A generation is queued or running (first run, replacing heuristic suggestions, or after an edit). */
  pending?: boolean;
  failed?: boolean;
  source?: "ai" | "heuristic";
  thinking?: string;
}> {
  return request(`/api/issue-records/${issueId}/suggestions`, { signal });
}
export function refreshIssueSuggestions(
  issueId: string,
): Promise<{ issueId: string; pending: true } | IssueSuggestion[]> {
  return request(
    `/api/issue-records/${issueId}/suggestions/refresh`,
    jsonRequest("POST", {}),
  );
}
export function acceptIssueSuggestion(
  issueId: string,
  suggestionId: string,
): Promise<IssueSuggestion> {
  return request(
    `/api/issue-records/${issueId}/suggestions/${suggestionId}/accept`,
    jsonRequest("POST", {}),
  );
}
export function dismissIssueSuggestion(
  issueId: string,
  suggestionId: string,
): Promise<IssueSuggestion> {
  return request(
    `/api/issue-records/${issueId}/suggestions/${suggestionId}/dismiss`,
    jsonRequest("POST", {}),
  );
}
export function listEmailIntakeAddresses(
  teamId: string,
): Promise<EmailIntakeAddress[]> {
  return request(`/api/teams/${teamId}/email-intake-addresses`);
}
export function createEmailIntakeAddress(
  teamId: string,
  input: EmailIntakeAddressCreateInput,
): Promise<{
  address: EmailIntakeAddress;
  inboundToken: string;
  dnsRecord: { type: string; name: string; value: string };
}> {
  return request(
    `/api/teams/${teamId}/email-intake-addresses`,
    jsonRequest("POST", input),
  );
}
/** Omitting localPart and domain generates an address on Flow's intake domain. */
export type EmailIntakeAddressCreateInput = {
  localPart?: string;
  domain?: string;
  type?: "asks" | "team";
  templateId?: string;
  senderName?: string;
  forwardingEmailAddress?: string;
  customerRequestsEnabled?: boolean;
};
export type EmailIntakeAddressUpdateInput = {
  teamId?: string;
  templateId?: string;
  senderName?: string;
  forwardingEmailAddress?: string;
  customerRequestsEnabled?: boolean;
  enabled?: boolean;
};
export function updateEmailIntakeAddress(
  teamId: string,
  id: string,
  input: EmailIntakeAddressUpdateInput,
): Promise<EmailIntakeAddress> {
  return request(
    `/api/teams/${teamId}/email-intake-addresses/${id}`,
    jsonRequest("PATCH", input),
  );
}
export function verifyEmailIntakeAddress(
  teamId: string,
  id: string,
  txtValue?: string,
): Promise<EmailIntakeAddress> {
  return request(
    `/api/teams/${teamId}/email-intake-addresses/${id}/verify`,
    jsonRequest("POST", { txtValue: txtValue ?? "" }),
  );
}
export function rotateEmailIntakeAddress(
  teamId: string,
  id: string,
): Promise<{ address: EmailIntakeAddress; inboundToken: string }> {
  return request(`/api/teams/${teamId}/email-intake-addresses/${id}/rotate`, {
    method: "POST",
  });
}
export function deleteEmailIntakeAddress(
  teamId: string,
  id: string,
): Promise<void> {
  return request(`/api/teams/${teamId}/email-intake-addresses/${id}`, {
    method: "DELETE",
  });
}
export type WorkflowDefinitionInput = {
  name: string;
  description?: string;
  teamId?: string;
  trigger: "manual" | "schedule" | "issueCreated";
  schedule?: string;
  conditions?: Record<string, string>;
  actions: WorkflowAction[];
  enabled?: boolean;
  maxAttempts?: number;
  ownerId?: string;
  trustedSourceKeys?: string[];
};
export function listWorkflowDefinitions(): Promise<WorkflowDefinition[]> {
  return request("/api/workflows");
}
export function createWorkflowDefinition(
  input: WorkflowDefinitionInput,
): Promise<WorkflowDefinition> {
  return request("/api/workflows", jsonRequest("POST", input));
}
export function updateWorkflowDefinition(
  id: string,
  input: WorkflowDefinitionInput,
): Promise<WorkflowDefinition> {
  return request(`/api/workflows/${id}`, jsonRequest("PATCH", input));
}
export function deleteWorkflowDefinition(id: string): Promise<void> {
  return request(`/api/workflows/${id}`, { method: "DELETE" });
}
export function runWorkflowDefinition(id: string): Promise<WorkflowRun> {
  return request(`/api/workflows/${id}/run`, { method: "POST" });
}
export function listWorkflowRuns(workflowId?: string): Promise<WorkflowRun[]> {
  return request(
    `/api/workflow-runs${workflowId ? `?workflowId=${encodeURIComponent(workflowId)}` : ""}`,
  );
}
export function retryWorkflowRun(id: string): Promise<WorkflowRun> {
  return request(`/api/workflow-runs/${id}/retry`, { method: "POST" });
}
export function fetchNotificationPreferences(): Promise<NotificationPreferences> {
  return request("/api/notification-preferences");
}
export function updateNotificationPreferences(
  input: NotificationPreferences,
): Promise<NotificationPreferences> {
  return request("/api/notification-preferences", jsonRequest("PATCH", input));
}
export function fetchNotificationDeliveries(): Promise<NotificationDelivery[]> {
  return request("/api/notification-deliveries");
}
export function acknowledgeDesktopNotifications(
  notificationIds: string[],
  workspaceKey?: string,
): Promise<void> {
  return request(
    "/api/desktop-notifications/ack",
    { ...jsonRequest("POST", { notificationIds }), headers: { 'Content-Type': 'application/json', ...(workspaceKey ? { 'X-Workspace-Key': workspaceKey } : {}) } },
  );
}
export function retryNotificationDelivery(
  id: string,
): Promise<NotificationDelivery> {
  return request(`/api/notification-deliveries/${id}/retry`, {
    method: "POST",
  });
}
export function fetchWorkflowStates(teamId: string): Promise<WorkflowState[]> {
  return request(`/api/teams/${teamId}/states`);
}
export function createWorkflowState(
  teamId: string,
  input: Partial<WorkflowState> & Pick<WorkflowState, "name" | "type">,
): Promise<WorkflowState> {
  return request(`/api/teams/${teamId}/states`, jsonRequest("POST", input));
}
export function updateWorkflowState(
  teamId: string,
  stateId: string,
  input: Partial<WorkflowState> & { replacementStateId?: string },
): Promise<WorkflowState> {
  return request(
    `/api/teams/${teamId}/states/${stateId}`,
    jsonRequest("PATCH", input),
  );
}
export function deleteWorkflowState(
  teamId: string,
  stateId: string,
  replacementStateId?: string,
): Promise<void> {
  return request(`/api/teams/${teamId}/states/${stateId}`, {
    method: "DELETE",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ replacementStateId }),
  });
}
export const reorderWorkflowStates = (teamId: string, stateIds: string[], workspace: string) => workspaceRequest(workspace)<WorkflowState[]>(
    `/api/teams/${teamId}/states/reorder`,
    jsonRequest("POST", { stateIds }),
  );
export function fetchTeamSettings(teamId: string): Promise<TeamSettings> {
  return request(`/api/teams/${teamId}/settings`);
}
export function updateStructuredTeamSettings(
  teamId: string,
  input: TeamSettingsMutationInput,
): Promise<TeamSettings> {
  return request(`/api/teams/${teamId}/settings`, jsonRequest("PATCH", input));
}
export function fetchIssueTemplates(teamId: string): Promise<IssueTemplate[]> {
  return request(`/api/teams/${teamId}/templates`);
}
export function createIssueTemplate(
  teamId: string,
  input: IssueTemplateMutationInput & { name: string },
): Promise<IssueTemplate> {
  return request(`/api/teams/${teamId}/templates`, jsonRequest("POST", input));
}
export function updateIssueTemplate(
  teamId: string,
  templateId: string,
  input: IssueTemplateMutationInput,
): Promise<IssueTemplate> {
  return request(
    `/api/teams/${teamId}/templates/${templateId}`,
    jsonRequest("PATCH", input),
  );
}
export function deleteIssueTemplate(
  teamId: string,
  templateId: string,
): Promise<void> {
  return request(`/api/teams/${teamId}/templates/${templateId}`, {
    method: "DELETE",
  });
}
export function fetchTeamLabels(teamId: string): Promise<IssueLabel[]> {
  return request(`/api/teams/${teamId}/labels`);
}
export function createTeamLabel(
  teamId: string,
  input: Pick<IssueLabel, "name" | "color"> & {
    description?: string;
    resourceType?: "issue" | "project";
    groupId?: string;
  },
): Promise<IssueLabel> {
  return request(`/api/teams/${teamId}/labels`, jsonRequest("POST", input));
}
export function updateTeamLabel(
  teamId: string,
  labelId: string,
  input: Partial<
    Pick<IssueLabel, "name" | "description" | "color" | "archivedAt">
  >,
): Promise<IssueLabel> {
  return request(
    `/api/teams/${teamId}/labels/${labelId}`,
    jsonRequest("PATCH", input),
  );
}
export function deleteTeamLabel(
  teamId: string,
  labelId: string,
): Promise<void> {
  return request(`/api/teams/${teamId}/labels/${labelId}`, {
    method: "DELETE",
  });
}
/** The reference app's "Merge labels…": re-points everything carrying `fromLabelIds` to the target and deletes them. */
export function mergeLabels(
  toLabelId: string,
  fromLabelIds: string[],
): Promise<IssueLabel> {
  return request("/api/labels/merge", jsonRequest("POST", { toLabelId, fromLabelIds }));
}

/** Moves a workspace label group and its labels to each team that uses them; returns the teams' copies of the group. */
export function moveWorkspaceLabelGroupToTeams(groupId: string): Promise<LabelGroup[]> {
  return request(`/api/label-groups/${groupId}/move-to-teams`, jsonRequest("POST", {}));
}

export function moveWorkspaceLabelToTeams(
  labelId: string,
): Promise<IssueLabel[]> {
  return request(
    `/api/labels/${labelId}/move-to-teams`,
    jsonRequest("POST", {}),
  );
}
export function createProject(input: ProjectCreateInput): Promise<Project> {
  return request("/api/projects", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(input),
  });
}
export function updateProject(
  projectId: string,
  input: ProjectMutationInput,
  edit?: ReturnType<typeof beginProjectEdit>,
): Promise<Project> {
  return request(`/api/projects/${projectId}`, {
    method: "PATCH",
    headers: { "Content-Type": "application/json", ...edit?.headers },
    onResponse: edit?.observe,
    body: JSON.stringify(input),
  });
}
export function deleteProject(projectId: string): Promise<void> {
  return request(`/api/projects/${projectId}`, { method: "DELETE" });
}
export function createProjectReminder(
  projectId: string,
  remindAt: string,
): Promise<Notification> {
  return request(
    `/api/projects/${projectId}/reminders`,
    jsonRequest("POST", { remindAt }),
  );
}
export function createDocumentReminder(
  documentId: string,
  remindAt: string,
): Promise<Notification> {
  return request(
    `/api/documents/${documentId}/reminders`,
    jsonRequest("POST", { remindAt }),
  );
}
export function createProjectResource(
  projectId: string,
  input: { type?: "link" | "document"; title?: string; url: string },
): Promise<ProjectResource> {
  return request(`/api/projects/${projectId}/resources`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(input),
  });
}
export function updateProjectResource(
  projectId: string,
  resourceId: string,
  input: {
    type?: "link" | "document";
    title?: string;
    url?: string;
    pinnedTeamIds?: string[];
  },
): Promise<ProjectResource> {
  return request(`/api/projects/${projectId}/resources/${resourceId}`, {
    method: "PATCH",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(input),
  });
}
export function deleteProjectResource(
  projectId: string,
  resourceId: string,
): Promise<void> {
  return request(`/api/projects/${projectId}/resources/${resourceId}`, {
    method: "DELETE",
  });
}
export function createProjectMilestone(
  projectId: string,
  input: { name: string; description?: string; targetDate?: string },
): Promise<ProjectMilestone> {
  return request(`/api/projects/${projectId}/milestones`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(input),
  });
}
export function reorderProjectMilestones(
  projectId: string,
  ids: string[],
): Promise<ProjectMilestone[]> {
  const workspace = currentWorkspaceKey(), key = JSON.stringify(["milestones", workspace, projectId]);
  return enqueueDocumentWrite(key, () => workspaceRequest(workspace)<ProjectMilestone[]>(`/api/projects/${projectId}/milestones/reorder`, jsonRequest("POST", { ids })));
}
export function updateProjectMilestone(
  projectId: string,
  milestoneId: string,
  input: { name?: string; description?: string; targetDate?: string },
): Promise<ProjectMilestone> {
  return request(`/api/projects/${projectId}/milestones/${milestoneId}`, {
    method: "PATCH",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(input),
  });
}
export function deleteProjectMilestone(
  projectId: string,
  milestoneId: string,
): Promise<void> {
  return request(`/api/projects/${projectId}/milestones/${milestoneId}`, {
    method: "DELETE",
  });
}
export function createProjectComment(
  projectId: string,
  body: string,
  bodyData?:Record<string,unknown>,
  parentId?: string,
): Promise<Comment> {
  return request(`/api/projects/${projectId}/comments`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ body, bodyData, parentId }),
  });
}
export function updateProjectComment(
  projectId: string,
  commentId: string,
  body: string,
  bodyData?: Record<string, unknown>,
): Promise<Comment> {
  return request(`/api/projects/${projectId}/comments/${commentId}`, {
    method: "PATCH",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ body, bodyData }),
  });
}
export function deleteProjectComment(
  projectId: string,
  commentId: string,
): Promise<void> {
  return request(`/api/projects/${projectId}/comments/${commentId}`, {
    method: "DELETE",
  });
}
export function toggleProjectCommentReaction(
  projectId: string,
  commentId: string,
  emoji: string,
): Promise<Comment> {
  return request(`/api/projects/${projectId}/comments/${commentId}/reactions`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ emoji }),
  });
}
/** Resolve or re-open a project comment thread (resolving a reply resolves its root). */
export function resolveProjectComment(
  projectId: string,
  commentId: string,
  resolved: boolean,
): Promise<Comment> {
  return request(`/api/projects/${projectId}/comments/${commentId}`, {
    method: "PATCH",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ resolved }),
  });
}
/** Subscribe to or mute one project comment thread; `null` clears the explicit choice. */
export function setProjectThreadSubscription(
  projectId: string,
  commentId: string,
  state: ThreadSubscriptionState | null,
): Promise<ThreadSubscription | void> {
  const path = `/api/projects/${projectId}/comments/${commentId}/subscription`;
  if (!state) return request(path, { method: "DELETE" });
  return request(path, {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ state }),
  });
}
export function createProjectUpdate(
  projectId: string,
  input: {
    body: string;
    bodyData?: Record<string, unknown>;
    health?: Project["health"];
  },
): Promise<ProjectUpdate> {
  return request(`/api/projects/${projectId}/updates`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(input),
  });
}
export function updateProjectUpdate(
  projectId: string,
  updateId: string,
  input: {
    body?: string;
    bodyData?: Record<string, unknown>;
    health?: Project["health"];
  },
): Promise<ProjectUpdate> {
  return request(`/api/projects/${projectId}/updates/${updateId}`, {
    method: "PATCH",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(input),
  });
}
export function deleteProjectUpdate(
  projectId: string,
  updateId: string,
): Promise<void> {
  return request(`/api/projects/${projectId}/updates/${updateId}`, {
    method: "DELETE",
  });
}
export function createProjectUpdateComment(
  projectId: string,
  updateId: string,
  body: string,
  bodyData?: Record<string, unknown>,
  parentId?: string,
): Promise<ProjectUpdate> {
  return request(`/api/projects/${projectId}/updates/${updateId}/comments`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ body, bodyData, parentId }),
  });
}
export function toggleProjectUpdateReaction(
  projectId: string,
  updateId: string,
  emoji: string,
): Promise<ProjectUpdate> {
  return request(`/api/projects/${projectId}/updates/${updateId}/reactions`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ emoji }),
  });
}
export function uploadProjectUpdateAttachment(
  projectId: string,
  updateId: string,
  file: File,
  workspace?: string,
): Promise<ProjectUpdate> {
  const body = new FormData();
  body.append("file", file);
  return workspaceRequest(workspace)(`/api/projects/${projectId}/updates/${updateId}/attachments`, {
    method: "POST",
    body,
  });
}
/** Uploads media inserted inline into a project comment or update body. */
export function uploadProjectCommentAttachment(
  projectId: string,
  file: File,
): Promise<Attachment> {
  const body = new FormData();
  body.append("file", file);
  return request(`/api/projects/${projectId}/comment-attachments`, {
    method: "POST",
    body,
  });
}
/** Uploads media inserted inline into an initiative update comment. */
export function uploadInitiativeCommentAttachment(
  initiativeId: string,
  file: File,
): Promise<Attachment> {
  const body = new FormData();
  body.append("file", file);
  return request(`/api/initiatives/${initiativeId}/comment-attachments`, {
    method: "POST",
    body,
  });
}
export function deleteProjectUpdateAttachment(
  projectId: string,
  updateId: string,
  attachmentId: string,
): Promise<ProjectUpdate> {
  return request(
    `/api/projects/${projectId}/updates/${updateId}/attachments/${attachmentId}`,
    { method: "DELETE" },
  );
}
export function setProjectDisplayDefault(
  display: Record<string, unknown>,
): Promise<Record<string, unknown>> {
  return request("/api/workspace/project-display-default", {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ display }),
  });
}
export function createInitiative(
  input: InitiativeMutationInput & { name: string },
): Promise<Initiative> {
  return request("/api/initiatives", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(input),
  });
}
export function updateInitiative(
  id: string,
  input: InitiativeMutationInput,
): Promise<Initiative> {
  return request(`/api/initiatives/${id}`, {
    method: "PATCH",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(input),
  });
}
export function deleteInitiative(id: string): Promise<void> {
  return request(`/api/initiatives/${id}`, { method: "DELETE" });
}
export function createInitiativeReminder(
  id: string,
  remindAt: string,
): Promise<Notification> {
  return request(
    `/api/initiatives/${id}/reminders`,
    jsonRequest("POST", { remindAt }),
  );
}
export function createInitiativeResource(
  id: string,
  input: {
    type?: "link" | "document";
    title?: string;
    url?: string;
    documentId?: string;
  },
  workspace?: string,
): Promise<InitiativeResource> {
  return workspaceRequest(workspace)(`/api/initiatives/${id}/resources`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(input),
  });
}
export function updateInitiativeResource(
  id: string,
  resourceId: string,
  input: {
    type?: "link" | "document";
    title?: string;
    url?: string;
    documentId?: string;
  },
): Promise<InitiativeResource> {
  return request(`/api/initiatives/${id}/resources/${resourceId}`, {
    method: "PATCH",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(input),
  });
}
export function deleteInitiativeResource(
  id: string,
  resourceId: string,
  workspace?: string,
): Promise<void> {
  return workspaceRequest(workspace)(`/api/initiatives/${id}/resources/${resourceId}`, {
    method: "DELETE",
  });
}
export function createInitiativeComment(
  id: string,
  body: string,
): Promise<Comment> {
  return request(`/api/initiatives/${id}/comments`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ body }),
  });
}
export function updateInitiativeComment(
  id: string,
  commentId: string,
  body: string,
): Promise<Comment> {
  return request(`/api/initiatives/${id}/comments/${commentId}`, {
    method: "PATCH",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ body }),
  });
}
export function deleteInitiativeComment(
  id: string,
  commentId: string,
): Promise<void> {
  return request(`/api/initiatives/${id}/comments/${commentId}`, {
    method: "DELETE",
  });
}
export function toggleInitiativeCommentReaction(
  id: string,
  commentId: string,
  emoji: string,
): Promise<Comment> {
  return request(`/api/initiatives/${id}/comments/${commentId}/reactions`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ emoji }),
  });
}

/** A project or initiative: their comment threads (page-level and inline on the description) share one API shape. */
export type CommentThreadEntity = { kind: "project" | "initiative"; id: string };
const commentThreadPath = (entity: CommentThreadEntity, commentId?: string) =>
  `/api/${entity.kind === "project" ? "projects" : "initiatives"}/${encodeURIComponent(entity.id)}/comments${commentId ? `/${encodeURIComponent(commentId)}` : ""}`;
/** Starts a thread (an inline one carries `anchorId` and `quotedText`) or replies to one (`parentId`). */
export function createEntityComment(
  entity: CommentThreadEntity,
  input: Pick<Comment, "body" | "bodyData" | "parentId" | "anchorId" | "quotedText">,
): Promise<Comment> {
  return request(commentThreadPath(entity), jsonRequest("POST", input));
}
export function updateEntityComment(
  entity: CommentThreadEntity,
  commentId: string,
  input: Pick<Comment, "body" | "bodyData"> & { expectedVersion?: number },
): Promise<Comment> {
  return request(commentThreadPath(entity, commentId), jsonRequest("PATCH", input));
}
export function resolveEntityComment(
  entity: CommentThreadEntity,
  commentId: string,
  resolved: boolean,
  expectedVersion?: number,
): Promise<Comment> {
  return request(commentThreadPath(entity, commentId), jsonRequest("PATCH", { resolved, expectedVersion }));
}
export function deleteEntityComment(entity: CommentThreadEntity, commentId: string): Promise<void> {
  return request(commentThreadPath(entity, commentId), { method: "DELETE" });
}
export function toggleEntityCommentReaction(entity: CommentThreadEntity, commentId: string, emoji: string): Promise<Comment> {
  return request(`${commentThreadPath(entity, commentId)}/reactions`, jsonRequest("POST", { emoji }));
}
export function setEntityThreadSubscription(
  entity: CommentThreadEntity,
  commentId: string,
  state: ThreadSubscriptionState | null,
): Promise<ThreadSubscription | void> {
  const path = `${commentThreadPath(entity, commentId)}/subscription`;
  if (!state) return request(path, { method: "DELETE" });
  return request(path, jsonRequest("PUT", { state }));
}
export function createInitiativeUpdate(
  id: string,
  input: {
    body: string;
    bodyData?: Record<string, unknown>;
    health?: Project["health"];
  },
): Promise<InitiativeUpdate> {
  return request(`/api/initiatives/${id}/updates`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(input),
  });
}
export function updateInitiativeUpdate(
  id: string,
  updateId: string,
  input: {
    body?: string;
    bodyData?: Record<string, unknown>;
    health?: Project["health"];
  },
): Promise<InitiativeUpdate> {
  return request(`/api/initiatives/${id}/updates/${updateId}`, {
    method: "PATCH",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(input),
  });
}
export function deleteInitiativeUpdate(
  id: string,
  updateId: string,
): Promise<void> {
  return request(`/api/initiatives/${id}/updates/${updateId}`, {
    method: "DELETE",
  });
}
export function createInitiativeUpdateComment(
  id: string,
  updateId: string,
  body: string,
  bodyData?: Record<string, unknown>,
  parentId?: string,
): Promise<InitiativeUpdate> {
  return request(`/api/initiatives/${id}/updates/${updateId}/comments`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ body, bodyData, parentId }),
  });
}
export function toggleInitiativeUpdateReaction(
  id: string,
  updateId: string,
  emoji: string,
): Promise<InitiativeUpdate> {
  return request(`/api/initiatives/${id}/updates/${updateId}/reactions`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ emoji }),
  });
}
export function uploadInitiativeUpdateAttachment(
  id: string,
  updateId: string,
  file: File,
  workspace?: string,
): Promise<InitiativeUpdate> {
  const body = new FormData();
  body.append("file", file);
  return workspaceRequest(workspace)(`/api/initiatives/${id}/updates/${updateId}/attachments`, {
    method: "POST",
    body,
  });
}
export function deleteInitiativeUpdateAttachment(
  id: string,
  updateId: string,
  attachmentId: string,
): Promise<InitiativeUpdate> {
  return request(
    `/api/initiatives/${id}/updates/${updateId}/attachments/${attachmentId}`,
    { method: "DELETE" },
  );
}
export function createSavedView(
  input: SavedViewMutationInput,
): Promise<SavedView> {
  return request("/api/views", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(input),
  });
}
export function updateSavedView(
  viewId: string,
  input: SavedViewMutationInput,
): Promise<SavedView> {
  return request(`/api/views/${viewId}`, {
    method: "PATCH",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(input),
  });
}
export function shareSavedView(
  viewId: string,
): Promise<{ view: SavedView; token: string; url: string }> {
  return request(`/api/views/${viewId}/share`, jsonRequest("POST", {}));
}
export function unshareSavedView(viewId: string): Promise<void> {
  return request(`/api/views/${viewId}/share`, { method: "DELETE" });
}
export function deleteSavedView(viewId: string): Promise<void> {
  return request(`/api/views/${viewId}`, { method: "DELETE" });
}

export function fetchDashboards(cursor = ""): Promise<CursorPage<Dashboard>> {
  // An empty workspace serializes `items` as null.
  return request<CursorPage<Dashboard>>(
    `/api/dashboards${cursor ? `?cursor=${encodeURIComponent(cursor)}` : ""}`,
  ).then((page) => ({ ...page, items: page.items ?? [] }));
}
export function createDashboard(
  input: Pick<Dashboard, "name" | "visibility"> &
    Partial<
      Pick<
        Dashboard,
        "description" | "teamIds" | "filters" | "hideFilters" | "widgets"
      >
    >,
): Promise<Dashboard> {
  return request("/api/dashboards", jsonRequest("POST", input));
}
export function updateDashboard(
  id: string,
  input: Partial<
    Pick<
      Dashboard,
      | "name"
      | "description"
      | "ownerId"
      | "visibility"
      | "teamIds"
      | "filters"
      | "hideFilters"
      | "widgets"
    >
  >,
): Promise<Dashboard> {
  return request(`/api/dashboards/${id}`, jsonRequest("PATCH", input));
}
export function deleteDashboard(id: string): Promise<void> {
  return request(`/api/dashboards/${id}`, { method: "DELETE" });
}
export function fetchDashboardResults(
  id: string,
): Promise<{ dashboard: Dashboard; results: DashboardWidgetResult[] }> {
  return request(`/api/dashboards/${id}/results`);
}
export function previewDashboardWidget(
  id: string,
  widget: DashboardWidget,
): Promise<DashboardWidgetResult> {
  return request(`/api/dashboards/${id}/preview`, jsonRequest("POST", widget));
}
export function subscribeDashboard(
  id: string,
  subscribed: boolean,
): Promise<Dashboard> {
  return request(`/api/dashboards/${id}/subscription`, {
    method: subscribed ? "PUT" : "DELETE",
  });
}
export function shareDashboard(
  id: string,
  shared: boolean,
): Promise<Dashboard> {
  return request(`/api/dashboards/${id}/share`, {
    method: shared ? "POST" : "DELETE",
  });
}
export function dashboardExportURL(id: string): string {
  return `/api/dashboards/${encodeURIComponent(id)}/export?workspace=${encodeURIComponent(currentWorkspaceKey())}`;
}
export function fetchPosts(cursor = ""): Promise<CursorPage<WorkspacePost>> {
  return request(
    `/api/posts${cursor ? `?cursor=${encodeURIComponent(cursor)}` : ""}`,
  );
}
export function createPost(
  input: Pick<WorkspacePost, "body"> &
    Partial<
      Pick<
        WorkspacePost,
        "title" | "teamIds" | "projectId" | "initiativeId" | "subscriberIds"
      >
    >,
): Promise<WorkspacePost> {
  return request("/api/posts", jsonRequest("POST", input));
}
export function updatePost(
  id: string,
  input: Partial<
    Pick<
      WorkspacePost,
      | "title"
      | "body"
      | "teamIds"
      | "projectId"
      | "initiativeId"
      | "subscriberIds"
    >
  > & { archived?: boolean },
): Promise<WorkspacePost> {
  return request(`/api/posts/${id}`, jsonRequest("PATCH", input));
}
export function deletePost(id: string): Promise<void> {
  return request(`/api/posts/${id}`, { method: "DELETE" });
}
export function fetchFeed(cursor = ""): Promise<CursorPage<FeedItem>> {
  return request(
    `/api/feed${cursor ? `?cursor=${encodeURIComponent(cursor)}` : ""}`,
  );
}
export function fetchMeetings(cursor = ""): Promise<CursorPage<Meeting>> {
  return request(
    `/api/meetings${cursor ? `?cursor=${encodeURIComponent(cursor)}` : ""}`,
  );
}
export function createMeeting(
  input: Pick<Meeting, "title" | "startsAt" | "durationMinutes"> &
    Partial<
      Pick<
        Meeting,
        | "description"
        | "attendeeIds"
        | "teamIds"
        | "projectIds"
        | "issueIds"
        | "url"
        | "notes"
        | "transcript"
        | "subscriberIds"
      >
    >,
): Promise<Meeting> {
  return request("/api/meetings", jsonRequest("POST", input));
}
export function updateMeeting(
  id: string,
  input: Partial<
    Omit<Meeting, "id" | "organizerId" | "createdAt" | "updatedAt">
  >,
): Promise<Meeting> {
  return request(`/api/meetings/${id}`, jsonRequest("PATCH", input));
}
export function deleteMeeting(id: string): Promise<void> {
  return request(`/api/meetings/${id}`, { method: "DELETE" });
}
export type AIFilterVocabulary = Record<string, { id: string; label: string }[]>
/** LLM filter parsing via the Flow Agent; 503 when no Agent is configured. */
export function aiIssueFilter(query: string, fields: AIFilterVocabulary, signal?: AbortSignal): Promise<{ filters: { field: string; option: { id: string; label: string } }[] }> {
  return request("/api/ai/issue-filter", { ...jsonRequest("POST", { query, fields, today: localDay() }), signal });
}
export function semanticSearch(
  query: string,
  types: string[] = [],
  options: SearchOptions = {},
  signal?: AbortSignal,
): Promise<SemanticSearchResponse> {
  const params = searchParams(query, types, options);
  return request(`/api/search/semantic?${params}`, { signal });
}
export function fetchFilterSuggestions(
  field = "",
  query = "",
): Promise<FilterSuggestion[]> {
  const params = new URLSearchParams();
  if (field) params.set("field", field);
  if (query) params.set("q", query);
  return request(`/api/search/filter-suggestions?${params}`);
}

/* Pulse (contract items 1–6). */
export type PulseFeedQuery = {
  view: import("@/types/flow").PulseFeedView;
  viewId?: string;
  q?: string;
  filter?: unknown;
  cursor?: string;
  limit?: number;
};
export function fetchPulseFeed(
  query: PulseFeedQuery,
  signal?: AbortSignal,
): Promise<import("@/types/flow").PulseFeedPage> {
  const params = new URLSearchParams({ view: query.view });
  if (query.viewId) params.set("viewId", query.viewId);
  if (query.q?.trim()) params.set("q", query.q.trim());
  if (query.filter) params.set("filter", JSON.stringify(query.filter));
  if (query.cursor) params.set("cursor", query.cursor);
  if (query.limit) params.set("limit", String(query.limit));
  return request(`/api/pulse/feed?${params.toString()}`, { signal });
}
export function fetchPulseUnread(signal?: AbortSignal): Promise<import("@/types/flow").PulseUnread> {
  return request("/api/pulse/unread", { signal });
}
/** Moves the viewer's Pulse last-seen cursor forward; the server never moves it back. */
export function markPulseSeen(at: string, options?: { keepalive?: boolean }): Promise<unknown> {
  return request("/api/pulse/seen", { ...jsonRequest("POST", { at }), keepalive: options?.keepalive });
}
export function setPulseSubscription(
  type: import("@/types/flow").PulseSubscriptionType,
  id: string,
  subscribed: boolean,
): Promise<{ subscribed: boolean }> {
  return request(`/api/pulse/subscriptions/${type}/${encodeURIComponent(id)}`, {
    method: subscribed ? "PUT" : "DELETE",
  });
}
/** "Subscribe to initiative's project updates": every project update of the initiative's projects. */
export function setInitiativeProjectUpdatesSubscription(
  initiativeId: string,
  subscribed: boolean,
): Promise<{ subscribed: boolean }> {
  return request(`/api/pulse/subscriptions/initiative/${encodeURIComponent(initiativeId)}/project-updates`, {
    method: subscribed ? "PUT" : "DELETE",
  });
}
export function fetchInitiativeProjectUpdatesSubscription(initiativeId: string, signal?: AbortSignal): Promise<{ subscribed: boolean }> {
  return request(`/api/pulse/subscriptions/initiative/${encodeURIComponent(initiativeId)}/project-updates`, { signal });
}
export function fetchPulseSummary(
  notificationId: string,
  signal?: AbortSignal,
): Promise<import("@/types/flow").PulseSummary> {
  return request(`/api/pulse/summaries/${encodeURIComponent(notificationId)}`, { signal });
}
export function reportPulseSummary(notificationId: string, reason: string, updateId?: string): Promise<unknown> {
  return request(
    `/api/pulse/summaries/${encodeURIComponent(notificationId)}/report`,
    jsonRequest("POST", updateId ? { reason, updateId } : { reason }),
  );
}
/** Fetches the summary's spoken audio (audio/mpeg). 404 when TTS is disabled. */
export async function fetchPulseSummaryAudio(notificationId: string, signal?: AbortSignal): Promise<Blob> {
  const response = await apiFetch(`/api/pulse/summaries/${encodeURIComponent(notificationId)}/audio`, { signal });
  if (!response.ok) throw new PulseApiError(`Request failed: ${response.status}`, response.status);
  return response.blob();
}
export function fetchPulseCapabilities(signal?: AbortSignal): Promise<import("@/types/flow").PulseCapabilities> {
  return request("/api/pulse/capabilities", { signal });
}
/** One project's updates, newest first, with comments and reactions (paged workspaces). */
export function listProjectUpdates(projectId: string, signal?: AbortSignal, workspaceKey?: string): Promise<ProjectUpdate[]> {
  return request(`/api/projects/${encodeURIComponent(projectId)}/updates`, { signal, ...(workspaceKey ? { headers: { 'X-Workspace-Key': workspaceKey } } : {}) });
}

export function fetchProjectProgressHistory(workspaceKey: string, projectId: string, from: string, before: string | undefined, signal: AbortSignal): Promise<import('@/types/flow').ProjectProgressHistory> {
  const query = new URLSearchParams({ from });
  if (before) query.set('before', before);
  return request(`/api/projects/${encodeURIComponent(projectId)}/progress-history?${query}`, { signal, headers: { 'X-Workspace-Key': workspaceKey } });
}
/** One initiative's updates, newest first, with comments and reactions (paged workspaces). */
export function listInitiativeUpdates(initiativeId: string, signal?: AbortSignal, workspaceKey?: string): Promise<InitiativeUpdate[]> {
  return request(`/api/initiatives/${encodeURIComponent(initiativeId)}/updates`, { signal, ...(workspaceKey ? { headers: { 'X-Workspace-Key': workspaceKey } } : {}) });
}
/** The diff the server would record if an update were posted now. */
export function fetchUpdateDiffPreview(
  kind: "project" | "initiative",
  id: string,
  signal?: AbortSignal,
): Promise<{ diff?: import("@/types/flow").PulseDiff; snapshot?: unknown }> {
  return request(`/api/${kind === "project" ? "projects" : "initiatives"}/${encodeURIComponent(id)}/updates/diff-preview`, { signal });
}

export * from "./coding-sessions-api";
