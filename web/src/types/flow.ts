export type UUID = string;

export interface User {
  app?: boolean;
  builtinAgent?: boolean;
  oauthClientId?: string;
  appScopes?: string[];
  appTeamIds?: string[];
	 outOfOfficeUntil?: string;
  id: UUID;
  userId?: string;
  name: string;
  displayName: string;
  /** Workspace-unique handle (the reference app's username), e.g. "bcgroupdev". */
  username?: string;
  jobTitle?: string;
  email: string;
  avatarUrl?: string;
  active: boolean;
  emailVerified: boolean;
  /** The pseudonymous "Deleted user" of a deleted account or of a member whose personal data was erased. */
  deleted?: boolean;
}
export interface Workspace {
  id: UUID;
  name: string;
  urlKey: string;
  icon?: string;
  logoUrl?: string;
  color?: string;
  region?: "us" | "eu" | string;
  createdAt?: string;
  deletionRequestedAt?: string;
}
export type WorkspaceRole = "owner" | "admin" | "member" | "guest" | "app";
export type TeamRole = "owner" | "member";
export interface WorkspaceMembership {
  workspace: Workspace;
  role: "Admin" | "Member" | "Guest";
  joinedAt: string;
  issueCount: number;
}
export interface AccountBootstrap {
  viewer: User;
  workspaces: WorkspaceMembership[];
  lastWorkspaceKey?: string;
  workspaceRegionSelectorEnabled: boolean;
  workspaceDefaultRegion: string;
  /** The deployment's first-class chat platform (FLOW_CHAT_PLATFORM); Slack when absent. */
  chatPlatform?: "slack" | "lark" | "feishu";
}
export interface AuthSession {
  user: User;
  memberships: WorkspaceMembership[];
  expiresAt: string;
}
export interface WorkspaceMember {
  user: User;
  role: WorkspaceRole;
  status: "active" | "suspended" | "departed";
  joinedAt: string;
  lastSeenAt?: string;
  /** "scim" while SCIM provisioning manages the member: role, name, email and status change in the identity provider. */
  managedBy?: "scim";
}
/**
 * What created a team membership. Syncs remove only memberships they added
 * (SCIM: scim; API directory syncs: sync); manual and invitation members and
 * team owners are kept. Memberships from before origins existed are manual.
 */
export type TeamMemberOrigin = "manual" | "invitation" | "api" | "sync" | "scim";
export interface TeamMember {
  teamId: UUID;
  userId: UUID;
  role: TeamRole;
  joinedAt: string;
  managed?: boolean;
  managedSource?: "scim";
  origin?: TeamMemberOrigin;
}
export interface Invitation {
  id: UUID;
  workspaceId: UUID;
  email: string;
  role: WorkspaceRole;
  teamIds: UUID[];
  status: "pending" | "accepted" | "revoked";
  inviterId: UUID;
  expiresAt: string;
  createdAt: string;
  acceptedAt?: string;
  token?: string;
}

export interface WorkspaceInviteLink {
  token: string;
  enabled: boolean;
  createdBy?: string;
  createdAt: string;
  updatedAt: string;
}

export interface InviteLinkPreview {
  token: string;
  workspace: Workspace;
  allowedAuthServices: string[];
  alreadyMember: boolean;
}

export interface OAuthSyncGroupRequest {
  id: string;
  applicationId: string;
  groupName: string;
  teamId?: string;
  status: 'pending' | 'approved' | 'denied' | string;
  requestedBy?: string;
  reviewedBy?: string;
  createdAt: string;
  reviewedAt?: string;
}

export interface SCIMToken {
  id: string;
  workspaceId: string;
  name: string;
  secret?: string;
  createdAt: string;
  lastUsedAt?: string;
  revokedAt?: string;
}

export interface WebhookFailureEvent {
  id: string;
  webhookId: string;
  applicationId?: string;
  executionId: string;
  url: string;
  httpStatus?: number;
  responseOrError: string;
  createdAt: string;
}

export interface InvitationPreview {
  id: UUID;
  email: string;
  role: WorkspaceRole;
  teamIds: UUID[];
  expiresAt: string;
  workspace: Workspace;
}
export interface WorkspaceMutationInput {
  name?: string;
  urlKey?: string;
  icon?: string;
  logoUrl?: string;
  color?: string;
  region?: string;
}
export interface Team {
  id: UUID;
  name: string;
  key: string;
  color: string;
  icon?: string;
  private?: boolean;
  externalSource?: string;
  sourceMetadata?: IssueSourceMetadata;
  retiredAt?: string;
  /** Set while a deleted team is inside its restoration window. */
  archivedAt?: string;
  archivedById?: UUID;
  createdAt?: string;
  updatedAt?: string;
}
/** A deleted team that can still be restored until purgeAt. */
export interface DeletedTeam extends Team {
  archivedAt: string;
  archivedBy?: User;
  purgeAt: string;
  issueCount: number;
}
export interface Customer {
  id: UUID;
  name: string;
  logoUrl?: string;
  ownerId?: UUID;
  status: string;
  tier?: string;
  annualRevenue?: number;
  size?: number;
  domains: string[];
  /** Identifiers of the customer in other systems (CRM, support desk). */
  externalIds?: string[];
  createdAt: string;
  updatedAt: string;
}
export interface CustomerMutationInput {
  name?: string;
  logoUrl?: string;
  ownerId?: string;
  status?: Customer["status"];
  tier?: string;
  annualRevenue?: number;
  size?: number;
  domains?: string[];
}
export type WorkflowStateType =
  "backlog" | "unstarted" | "started" | "completed" | "canceled";
export interface WorkflowState {
  id: UUID;
  teamId?: UUID;
  name: string;
  description?: string;
  color: string;
  type: WorkflowStateType;
  position: number;
  default?: boolean;
  reserved?: boolean;
}
export type LabelResourceType = "issue" | "project" | "initiative";
export interface IssueLabel {
  id: UUID;
  name: string;
  color: string;
  description?: string;
  issueCount?: number;
  scope?: string;
  resourceType?: LabelResourceType;
  groupId?: UUID;
  creatorId?: UUID;
  createdAt?: string;
  lastAppliedAt?: string;
  archivedAt?: string;
  favorite?: boolean;
}
export interface LabelGroup {
  id: UUID;
  name: string;
  color: string;
  description?: string;
  scope?: string;
  resourceType: LabelResourceType;
  /** Group type: several of the group's labels may be applied together (default single-select). */
  multiSelect?: boolean;
  createdAt: string;
  archivedAt?: string;
}
export interface ProjectSummary {
  id: UUID;
  name: string;
  icon?: string;
  color: string;
}
export interface DocumentContent {
  id: UUID;
  version: number;
  content: string;
  contentState: string;
  contentData: Record<string, unknown>;
  updatedAt: string;
}
export interface DocumentRevision {
  _bodyOmitted?: boolean;
  _current?: boolean;
  id: UUID;
  documentId: UUID;
  title: string;
  content: string;
  contentState?: string;
  contentData?: Record<string, unknown>;
  author: User;
  /** The latest edit was made through an application or Flow's agent ("<User> via Flow"). */
  botActor?: ActorBot;
  /** Everyone who edited during the burst this version covers (author is the latest). */
  authorIds?: UUID[];
  /** When the version's editing burst ended (versions are post-update snapshots). */
  createdAt: string;
  /** When the version's editing burst began. Absent on versions saved before bursts. */
  startedAt?: string;
  /** Set while the version's body (content, contentState, contentData) is not loaded; the document history endpoint loads it. */
  _offloaded?: Record<string, { key: string; size: number }>;
}
export interface DocumentPermission {
  id: UUID;
  documentId: UUID;
  subjectType: "user" | "team" | "workspace";
  subjectId: UUID | string;
  role: "owner" | "editor" | "commenter" | "viewer";
  createdAt: string;
  updatedAt: string;
}
export interface FlowDocument {
  searchSnippet?: string;
  matchedTerms?: string[];
  id: UUID;
  slugId: string;
  title: string;
  icon?: string;
  color?: string;
  content: string;
  contentState?: string;
  contentData?: Record<string, unknown>;
  /** The paged workspace data left the body (`content`, `contentState`, `contentData`, `revisions`) out; the document's own read returns it. */
  contentOmitted?: boolean;
  /** The start of the omitted `content`. */
  contentPreview?: string;
  creator: User;
  botActor?: ActorBot;
  projectIds: UUID[];
  teamIds: UUID[];
  issueId?: UUID;
  subscriberIds: UUID[];
  favorite: boolean;
  archivedAt?: string;
  createdAt: string;
  updatedAt: string;
  /** Who last changed the document (any edit path); older documents omit it and the page falls back to the latest version's author. */
  updatedBy?: Pick<User, "id" | "name" | "displayName"> & Partial<User>;
  revisions: DocumentRevision[];
  permissions?: DocumentPermission[];
  /** Increases with every write that changes the document (repeating current values keeps it); send as `expectedVersion` to detect concurrent changes (409). */
  version?: number;
  /** Version of the collaborative base state (`contentState`), guarding update-log compaction. */
  contentVersion?: number;
  /** Parent receipt of the editor's pending snapshot, when there is one. */
  checkpointReceipt?: string;
  /** Earlier slugs of a renamed document; links using them still resolve. */
  previousSlugIds?: string[];
  /** Realtime (Yjs) document the editor joins; defaults to `id`. Changes when a version is restored. */
  collaborationId?: string;
  /** Set only on a document read back from "Recently deleted". */
  deletedAt?: string;
}
export interface DocumentTemplate {
  id: UUID;
  /** Empty for a workspace-wide template. */
  teamId: UUID;
  name: string;
  description?: string;
  title?: string;
  icon?: string;
  /** Hex colour of the icon; empty uses the default template grey. */
  color?: string;
  content?: string;
  contentState?: string;
  contentData?: Record<string, unknown>;
  creator: User;
  createdAt: string;
  updatedAt: string;
}
export interface DocumentContentDraft {
  id: UUID;
  documentId: UUID;
  userId: UUID;
  content: string;
  contentState?: string;
  contentData?: Record<string, unknown>;
  version: number;
  createdAt: string;
  updatedAt: string;
}
export interface IssueSourceMetadata {
  type?: string;
  subType?: string;
  displayName?: string;
  id?: string;
  emailIntakeMetadata?: { trusted?: boolean };
}
export interface Issue {
  /** Present on list records that request the viewer's last activity. */
  myActivityAt?: string;
  isSummary?: boolean;
  // A complete cached document remains visible while a newer list version is fetched.
  needsDetailRefresh?: boolean;
  needsTitleCheck?: boolean;
  pendingEstimate?: boolean;
  id: UUID;
  version: number;
  /** On the response of an issue write: the other issues it changed and the version each now has. */
  affectedIssues?: Array<{ id: UUID; version: number }>;
  identifier: string;
  /** Identifiers the issue had before it moved to other teams; links to them still open it. */
  previousIdentifiers?: string[];
  number: number;
  title: string;
  description: string;
  descriptionState?: string;
  documentContent?: DocumentContent;
  priority: number;
  priorityLabel: string;
  sortOrder: number;
  estimate?: number;
  dueDate?: string;
  slaBreachesAt?: string;
  slaType?: "all" | "onlyBusinessDays";
  createdAt: string;
  updatedAt: string;
  completedAt?: string;
  startedAt?: string;
  triagedAt?: string;
  suggestionsGeneratedAt?: string;
  statusChangedAt?: string;
  autoClosedAt?: string;
  canceledAt?: string;
  archivedAt?: string;
  shareToken?: string;
  sharedAt?: string;
  team: Team;
  state: WorkflowState;
  assignee?: User;
  delegate?: User;
  creator: User;
  botActor?: ActorBot;
  labels: IssueLabel[];
  project?: ProjectSummary;
  projectMilestoneId?: UUID;
  cycleId?: UUID;
  addedToCycle?: "planned" | "during" | "after";
  agentSessionId?: UUID;
  /** Status of the delegated agent's current session, or "merged" once a linked pull request merged (decorated by the server). */
  /** "stale": a pending or active session whose agent has been silent for 30 minutes (derived by the server). */
  agentSessionState?: "pending" | "active" | "awaitingInput" | "complete" | "error" | "canceled" | "merged" | "stale";
  suggestedLabelIds?: UUID[];
  /** Active Triage Intelligence suggestion targets (the reference app "Triage Intelligence" filters). */
  suggestedAssigneeIds?: UUID[];
  suggestedProjectIds?: UUID[];
  suggestedTeamIds?: UUID[];
  suggestedDuplicateIds?: UUID[];
  suggestedRelatedIds?: UUID[];
  externalSource?: string;
  autoClosed?: boolean;
  templateId?: UUID;
  parentId?: UUID;
  /** Preset (daily, weekdays, weekly, biweekly, monthly, yearly) or RRULE subset; see lib/recurrence.
   * A recurring issue is the current instance: its dueDate anchors the schedule. */
  recurrence?: string;
  /** When the next instance is created: 00:01 (team time) on the day after dueDate. */
  nextOccurrenceAt?: string;
  /** Icon (issue-template icon format) shown for recurring issues and copied to each instance. */
  icon?: string;
  /** Number of sub-issues, where the API returns it (recurring issue lists). */
  subIssueCount?: number;
  /** First issue of the recurring series this issue belongs to. */
  recurrenceSeriesId?: UUID;
  /** Occurrence date (YYYY-MM-DD) this issue was generated for. */
  recurrenceOccurrence?: string;
  /** Triage snooze: hidden from the triage queue until this time. */
  snoozedUntil?: string;
  /** Explicit shares (user / team / workspace grants) for private-team issues. */
  permissions?: { subjectType: string; subjectId: string; role?: string }[];
  subscriberIds: UUID[];
  reactions: Record<string, UUID[]>;
  subIssueIds: UUID[];
  relations: IssueRelation[];
  attachments: Attachment[];
}
export type CycleStatus = "upcoming" | "current" | "completed";
export interface Cycle {
  id: UUID;
  number: number;
  name: string;
  description: string;
  teamId: UUID;
  startsAt: string;
  endsAt: string;
  status: CycleStatus;
  /** Planning capacity in the scope's unit: the override when set, else the automatic capacity (computed by the server). */
  capacity: number;
  /** Capacity typed in Edit cycle; absent when automatic. */
  capacityOverride?: number;
  /** The team's velocity (average completed scope of its last three completed cycles) or the per-member default. */
  capacityAutomatic?: number;
  capacitySource?: "override" | "velocity" | "default";
  capacityByMember?: Record<UUID, Record<string, number>>;
  favorite: boolean;
  resources: CycleResource[];
  insight?: Record<string, string>;
  createdAt: string;
  updatedAt: string;
}
export interface CycleResource {
  id: UUID;
  type: "link" | "document";
  title: string;
  url: string;
  documentId?: UUID;
  createdAt: string;
}
export interface CycleSettings {
  enabled: boolean;
  durationWeeks: number;
  cooldownWeeks: number;
  startsOn: number;
  upcomingCount: number;
  capacity: number;
  autoCreate: boolean;
  autoAddActive: boolean;
  autoAddDueDate: boolean;
  autoAddStarted: boolean;
  autoAddCompleted: boolean;
  autoMigrate: boolean;
  favoriteView: boolean;
}
export interface CycleMutationInput {
  name?: string;
  description?: string;
  startsAt?: string;
  endsAt?: string;
  /** With startsAt on an upcoming cycle: keep its length and move every later upcoming cycle by the same days. */
  shiftFollowing?: boolean;
  /** Capacity override; null returns the cycle to the automatic capacity. */
  capacity?: number | null;
  capacityByMember?: Record<UUID, Record<string, number>>;
  favorite?: boolean;
  status?: CycleStatus;
  insight?: Record<string, string>;
}
export type CycleSettingsMutationInput = Partial<CycleSettings>;
export type IssueRelationType =
  | "related"
  | "blocks"
  | "blocked_by"
  | "duplicate"
  | "parent_of"
  | "sub_issue_of";
export interface IssueRelation {
  id: UUID;
  type: IssueRelationType;
  issueId: UUID;
  relatedIssueId: UUID;
}
export interface Attachment {
  id: UUID;
  issueId: UUID;
  title: string;
  url: string;
  contentType: string;
  size: number;
  createdAt: string;
  creator: User;
  provider?: string;
  providerId?: string;
  providerUrl?: string;
  linkbackUrl?: string;
  syncStatus?: string;
  botActor?: ActorBot;
  /** Link attachments: secondary line, icon and key/value metadata (API/integrations). */
  subtitle?: string;
  iconUrl?: string;
  metadata?: Record<string, unknown>;
  updatedAt?: string;
}
export interface CommentThreadSummary {
  content: string;
  evalLogId?: string;
}
export interface Comment {
  id: UUID;
  version: number;
  body: string;
  bodyData?: Record<string, unknown>;
  parentId?: UUID;
  resolved?: boolean;
  threadSummary?: CommentThreadSummary;
  reactions: Record<string, UUID[]>;
  createdAt: string;
  editedAt?: string;
  user: User;
  /** Document inline threads: the editor mark id (`data-comment-id`) anchoring the thread. */
  anchorId?: string;
  /** Document inline threads: the selected text the thread was started on. */
  quotedText?: string;
  botActor?: ActorBot;
}
export interface ActivityEvent {
  id: UUID;
  type: string;
  createdAt: string;
  actor: User;
  metadata: Record<string, string>;
  botActor?: ActorBot;
}
export interface Notification {
  id: UUID;
  recipientId: UUID;
  type: string;
  sourceType: string;
  sourceId: UUID;
  issueId?: UUID;
  projectId?: UUID;
  reviewId?: UUID;
  commentId?: UUID;
  activityId?: UUID;
  actor: User;
  category: NotificationCategory;
  groupKey: string;
  occurrenceCount: number;
  latestActorIds: UUID[];
  readAt?: string;
  favoritedAt?: string;
  archivedAt?: string;
  deletedAt?: string;
  snoozedUntil?: string;
  favorite: boolean;
  /** Pulse summaries ("Daily Pulse" / "Weekly Pulse") carry their own title and text. */
  title?: string;
  text?: string;
  /** Pulse summary payload: the update ids it covers and the schedule that produced it. */
  payload?: PulseSummaryPayload;
  createdAt: string;
  updatedAt: string;
}
export interface PulseSummaryPayload {
  updateIds?: string[];
  schedule?: "daily" | "weekly" | string;
  windowStart?: string;
  windowEnd?: string;
  updates?: { id: string; kind: "project" | "initiative" | string; sourceId: string; source?: string; createdAt?: string }[];
  total?: number;
  /** Document notifications: the document's current slug, an excerpt, the quoted selection and a reaction emoji. */
  documentSlugId?: string;
  excerpt?: string;
  quotedText?: string;
  emoji?: string;
  /** agentReply notifications: the kind of reply (response, elicitation = waiting for input, error). */
  agentActivity?: "response" | "elicitation" | "error" | string;
  /** agentReply notifications of a coding session: the session and the review of the pull request it opened. */
  codingSessionId?: string;
  reviewId?: string;
  [key: string]: unknown;
}
export type NotificationCategory =
  | "assignments"
  | "statusChanges"
  | "comments"
  | "mentions"
  | "reactions"
  | "subscriptions"
  | "documents"
  | "updates"
  | "reminders"
  | "loops"
  | "integrations"
  | "customerRequests"
  | "triage"
  | "pulse";
export interface NotificationChannelPreferences {
  enabled: boolean;
  categories: Record<NotificationCategory, boolean>;
}
export interface NotificationPreferences {
  userId: UUID;
  inbox: NotificationChannelPreferences;
  email: NotificationChannelPreferences;
  desktop: NotificationChannelPreferences;
  /** Personal notifications as direct messages from the Lark or Feishu app bot to the linked account. Off when absent. */
  chat?: NotificationChannelPreferences;
  emailFormat: "immediate" | "digest";
  delayLowPriority: boolean;
  immediateUrgent: boolean;
  soundEnabled: boolean;
  desktopPermission?: NotificationPermission | string;
  updatedAt: string;
}
export interface NotificationDelivery {
  id: UUID;
  notificationId: UUID;
  recipientId: UUID;
  channel: "email" | "desktop" | "push" | "chat";
  status: "pending" | "digest" | "pending-disabled" | "delivered" | "failed";
  attempts: number;
  nextAttemptAt?: string;
  deliveredAt?: string;
  acknowledgedAt?: string;
  error?: string;
  createdAt: string;
  updatedAt: string;
}
export interface PushSubscription {
  id: UUID;
  userId: UUID;
  endpoint: string;
  p256dh: string;
  auth: string;
  userAgent?: string;
  enabled: boolean;
  createdAt: string;
  updatedAt: string;
}
export interface TriageResponsibility {
  id: UUID;
  teamId: UUID;
  name: string;
  mode: "individual" | "roundRobin";
  userIds: UUID[];
  cursor: number;
  enabled: boolean;
  createdAt: string;
  updatedAt: string;
}
export interface TriageRoutingRule {
  id: UUID;
  teamId: UUID;
  name: string;
  position: number;
  enabled: boolean;
  conditions: Record<string, string>;
  responsibilityId: UUID;
  priority?: number;
  labelIds: UUID[];
  createdAt: string;
  updatedAt: string;
}
export interface TriageAssignment {
  id: UUID;
  issueId: UUID;
  ruleId?: UUID;
  responsibilityId: UUID;
  assigneeId?: UUID;
  createdAt: string;
}
export interface WorkflowAction {
  type:
    | "notify"
    | "assignIssue"
    | "setIssuePriority"
    | "addIssueLabel"
    | "createIssue";
  config: Record<string, string>;
}
export interface WorkflowDefinition {
  id: UUID;
  name: string;
  description?: string;
  teamId?: UUID;
  trigger: "manual" | "schedule" | "issueCreated";
  schedule?: string;
  conditions: Record<string, string>;
  actions: WorkflowAction[];
  enabled: boolean;
  maxAttempts: number;
  nextRunAt?: string;
  lastRunAt?: string;
  lastRunStatus?: string;
  consecutiveErrors: number;
  creatorId: UUID;
  ownerId?: UUID;
  trustedSourceKeys?: string[];
  createdAt: string;
  updatedAt: string;
}
export interface WorkflowRun {
  id: UUID;
  workflowId: UUID;
  trigger: string;
  resourceType?: string;
  resourceId?: UUID;
  status: "running" | "succeeded" | "failed";
  attempt: number;
  error?: string;
  output: Record<string, string>;
  scheduledAt: string;
  startedAt: string;
  completedAt?: string;
  nextRetryAt?: string;
}
export interface EmailIntakeAlias {
  address: string;
  expiresAt: string;
}
export interface EmailIntakeAddress {
  id: UUID;
  teamId: UUID;
  localPart: string;
  domain: string;
  address: string;
  verificationToken?: string;
  verificationState: "pending" | "verified";
  verifiedAt?: string;
  aliases: EmailIntakeAlias[];
  enabled: boolean;
  /** "asks" for Asks email intake, "team" for a team's issue email. */
  type?: "asks" | "team";
  /** Generated on Flow's intake domain; receives mail without DNS. */
  system?: boolean;
  templateId?: string;
  senderName?: string;
  /** The customer's own address that forwards into this intake address. */
  forwardingEmailAddress?: string;
  forwardingDomainVerifiedAt?: string;
  customerRequestsEnabled?: boolean;
  /** Present on API responses (not bootstrap): records for the custom sending domain. */
  dnsRecords?: EmailIntakeDnsRecord[];
  outboundFromEmail?: string;
  createdAt: string;
  updatedAt: string;
}
export interface EmailIntakeDnsRecord {
  type: string;
  name: string;
  content: string;
  isVerified: boolean;
}
export interface EmailIntakeMessage {
  id: UUID;
  addressId: UUID;
  messageId: string;
  from: string;
  subject: string;
  issueId?: UUID;
  status: string;
  error?: string;
  receivedAt: string;
  processedAt?: string;
}
export interface NotificationList {
  notifications: Notification[];
  unreadCount?: number;
  /** Paging (GET /api/notifications?limit=&cursor=). */
  nextCursor?: string;
  hasMore?: boolean;
}
export interface NotificationMutationInput {
  read?: boolean;
  favorite?: boolean;
  archived?: boolean;
  deleted?: boolean;
  snoozedUntil?: string | null;
}
export interface Project {
  id: UUID;
  name: string;
  /** URL slug, `<name-slug>-<12 hex>`: the hex suffix is stable, so links survive renames. */
  slugId: string;
  /** Earlier slugs (before a rename, or the legacy name-only slug); links using them still resolve. */
  previousSlugIds?: string[];
  summary: string;
  description: string;
  /** The paged workspace data left `description` and `descriptionRevisions` out; the project's own read returns them. */
  descriptionOmitted?: boolean;
  /** The start of the omitted description, sent only when `summary` is empty. */
  descriptionPreview?: string;
  icon?: string;
  color: string;
  priority: number;
  position?: number;
  priorityLabel: string;
  progress: number;
  health: "onTrack" | "atRisk" | "offTrack" | "noUpdate";
  status: { id: UUID; name: string; color: string; type: string };
  lead?: User;
  /** Absent on projects created before the creator was recorded. */
  creatorId?: UUID;
  creator?: User;
  /** Created through an application or by Flow's agent on behalf of the creator. */
  botActor?: ActorBot;
  memberIds: UUID[];
  labelIds: UUID[];
  teamIds: UUID[];
  dependencyIds: UUID[];
  initiatives: string[];
  customers: string[];
  resources: ProjectResource[];
  milestones: ProjectMilestone[];
  comments: Comment[];
  descriptionRevisions: ProjectDescriptionRevision[];
  updateCadence: "none" | "weekly" | "biweekly" | "monthly";
  updateSchedule?: ProjectUpdateSchedule;
  startDate?: string;
  startDateResolution?: "halfYear" | "month" | "quarter" | "year";
  targetDate?: string;
  targetDateResolution?: "halfYear" | "month" | "quarter" | "year";
  slackChannelId?: string;
  slackChannelName?: string;
  archivedAt?: string;
  issueCount: number;
  createdAt: string;
  updatedAt: string;
}
export interface ProjectProgressHistory {
  issueCountHistory: ProjectProgressHistoryPoint[];
  scopeHistory: ProjectProgressHistoryPoint[];
  completedScopeHistory: ProjectProgressHistoryPoint[];
  inProgressScopeHistory: ProjectProgressHistoryPoint[];
  progressHistory: ProjectProgressHistoryPoint[];
  before?: string;
}
export interface ProjectProgressHistoryPoint {
  date: string;
  value: number;
  backlogEstimate?: number;
  unstartedEstimate?: number;
  startedEstimate?: number;
  completedEstimate?: number;
  scopeEstimate?: number;
  scopeCount?: number;
  completedIssueCount?: number;
  startedIssueCount?: number;
  completedEstimateToday?: number;
  completedIssueCountToday?: number;
  addedEstimateToday?: number;
  addedIssueCountToday?: number;
}
export interface ProjectRelation {
  id: UUID;
  projectId: UUID;
  relatedProjectId: UUID;
  type: "related" | "blocks" | "blocked_by" | "dependency";
  projectMilestoneId?: UUID;
  relatedProjectMilestoneId?: UUID;
  createdAt: string;
  updatedAt: string;
}
export type ProjectDependencyRelationType = "blocked_by" | "blocks";
export interface ProjectDependencyRelationInput {
  projectId: UUID;
  type: ProjectDependencyRelationType;
}
export interface ProjectDescriptionRevision {
  id: UUID;
  projectId: UUID;
  description: string;
  author: User;
  createdAt: string;
}
export interface ProjectResource {
  id: UUID;
  projectId: UUID;
  type: "link" | "document";
  title: string;
  url: string;
  pinnedTeamIds: UUID[];
  creatorId?: UUID;
  createdAt: string;
}
export interface ProjectMilestone {
  id: UUID;
  projectId: UUID;
  name: string;
  description: string;
  targetDate?: string;
  /** Earlier descriptions, newest first. */
  descriptionRevisions?: ProjectDescriptionRevision[];
  createdAt: string;
  updatedAt: string;
}
export type ProjectStatus = Project["status"] & {
  description?: string;
  position?: number;
};
export interface ProjectUpdate {
  id: UUID;
  projectId: UUID;
  body: string;
  bodyData?: Record<string, unknown>;
  health: Project["health"];
  createdAt: string;
  editedAt?: string;
  user: User;
  comments: Comment[];
  reactions: Record<string, UUID[]>;
  attachments: Attachment[];
  dueAt?: string;
  missing?: boolean;
  /** Changes since the previous update, recorded when this one was posted. */
  diff?: PulseDiff;
}
export interface CustomerRequest {
  id: UUID;
  customerId: UUID;
  body: string;
  source: string;
  sourceUrl?: string;
  creator: User;
  issueId?: UUID;
  projectId?: UUID;
  attachments: Attachment[];
  priority?: number;
  archivedAt?: string;
  createdAt: string;
  updatedAt: string;
}
export interface ReleaseResource {
  id: UUID;
  type: "link" | "document";
  title: string;
  url?: string;
  documentId?: UUID;
  /** Markdown of a document attached by CI (no workspace document). */
  content?: string;
  /** Integration that owns a synced link ("gitlab"); empty for links added by hand. */
  source?: string;
  createdAt: string;
}
export interface Release {
  id: UUID;
  slugId: string;
  name: string;
  version: string;
  description: string;
  status: "planned" | "inProgress" | "released" | "canceled";
  pipelineId?: UUID;
  stage?: string;
  commitSha?: string;
  releaseNotes?: string;
  position: number;
  startDate?: string;
  targetDate?: string;
  projectIds: UUID[];
  issueIds: UUID[];
  issueCount?: number;
  completedCount?: number;
  startedCount?: number;
  subscriberIds: UUID[];
  resources: ReleaseResource[];
  creator: User;
  startedAt?: string;
  releasedAt?: string;
  stageFrozenAt?: string;
  archivedAt?: string;
  createdAt: string;
  updatedAt: string;
}
export interface AskApproval {
  id: UUID;
  askId: UUID;
  approver: User;
  decision: "approved" | "rejected";
  note?: string;
  decidedAt?: string;
}
export interface Ask {
  id: UUID;
  title: string;
  body: string;
  source: string;
  requester: User;
  teamId?: UUID;
  templateId?: UUID;
  status: "pending" | "approved" | "rejected";
  issueId?: UUID;
  approvals: AskApproval[];
  createdAt: string;
  updatedAt: string;
}
export type LoopTriggerType = "schedule" | "issue" | "project" | "initiative" | "release" | "team" | "cycle";
export type LoopCodeAccess = "disabled" | "read" | "readWrite";
export type LoopEditPolicy = "all" | "teamOwners" | "owner";
export interface Loop {
  id: UUID;
  /** URL slug, `<name-slug>-<12 hex>`: the suffix is stable, the prefix follows the name. Loop links use it. */
  slugId?: string;
  /** May be empty while the loop is a draft. */
  name: string;
  /** One-line summary generated by the model when the loop is published or its instructions change. */
  description?: string;
  /** Drafts are loops that were never created ("Create loop"); older loops come back as published. */
  status?: "draft" | "published";
  templateId?: string;
  /** "Ask Flow to build the loop for you" request the draft started from. */
  sourcePrompt?: string;
  icon?: string;
  color?: string;
  level: "workspace" | "team";
  teamId?: UUID;
  triggerType: LoopTriggerType;
  triggerConfig?: Record<string, unknown>;
  instructions: string;
  /** Rich editor document for `instructions` (entity chips, lists); `instructions` stays the markdown the model reads. */
  instructionsData?: Record<string, unknown>;
  connectorIds: UUID[];
  teamAccess: "allPublic" | "selected";
  allowChangesOutsideTrigger: boolean;
  allowExternalSync: boolean;
  webSearch?: boolean;
  codeAccess?: LoopCodeAccess;
  enabled: boolean;
  ownerId?: UUID;
  /** "Who can edit": everyone who can see the loop (default), the team's owners, or only the loop owner. Workspace admins always can. */
  editPolicy?: LoopEditPolicy;
  trustedSourceKeys?: string[];
  creator: User;
  lastRunAt?: string;
  nextRunAt?: string;
  /** Runs started in the last 30 days. */
  runCount30d?: number;
  /** What a run must produce: statusUpdate, issue, comment, document or change; ["none"] for nothing; unset infers from the instructions. */
  expectedOutputs?: string[];
  /** What the loop's runs produce, read from the instructions by the model or set by a person. */
  outputContract?: LoopOutputContract;
  suggestedOutputContract?: LoopOutputContract;
  createdAt: string;
  updatedAt: string;
  publishedAt?: string;
  /** Files attached to the "Ask Flow to build the loop" prompt. */
  attachments?: LoopAttachment[];
  /** Current published version number (absent for drafts). */
  version?: number;
  versionId?: string;
}
export type LoopOutputKind = "document" | "issue" | "comment" | "statusUpdate" | "change";
export type LoopOutputOperation = "create" | "update" | "append" | "write" | "read" | "forbidden";
/** One output of a loop's output contract: the kind, what the run does with it, where, how many, and the instruction text it was read from. */
export interface LoopContractOutput {
  kind: LoopOutputKind;
  operation: LoopOutputOperation;
  required: boolean;
  target: {
    /** matching: issues in a set the instructions describe (`match`). */
    mode?: "new" | "existing" | "triggering" | "matching" | "any";
    /** A new document's or issue's title with {date}, {week}, {month}, {year}, {team}, {project} and the run's placeholders. */
    titleTemplate?: string;
    /** The title template's placeholders the run fills, with what fills them. */
    placeholders?: LoopContractPlaceholder[];
    /** An existing document's title and id. */
    title?: string;
    documentId?: string;
    /** The instructions refer to an existing document without naming it; runs write to none until one is picked. */
    ambiguous?: boolean;
    team?: string;
    teamId?: UUID;
    /** The project or initiative a comment or status update is on, or a new issue is in. */
    project?: string;
    projectId?: UUID;
    initiative?: string;
    initiativeId?: UUID;
    /** The set of issues a matching target covers. */
    match?: string;
    description?: string;
    /** The title template for a run's period (on a run's contract). */
    renderedTitle?: string;
  };
  cardinality?: "onePerRun" | "perItem" | "any";
  conditions?: string[];
  group?: string;
  evidence?: string;
  reasoning?: string;
}
/** A title placeholder the run fills ("{topic}"), and what it is filled from. */
export interface LoopContractPlaceholder {
  name: string;
  source?: string;
}
export interface LoopOutputContract {
  /** model: read from the instructions; person: set in the editor; fallback: could not be read (report only). */
  source: "model" | "person" | "fallback";
  instructionsHash?: string;
  readOnly: boolean;
  readOnlyEvidence?: string;
  outputs: LoopContractOutput[];
  always?: boolean;
  alwaysEvidence?: string;
  skipConditions?: { condition: string; evidence?: string }[];
  model?: string;
  extractedAt?: string;
  error?: string;
  /** Why a fallback contract was used; absent on fallbacks saved before the class existed. */
  fallbackReason?: { class: string; explanation?: string };
  updatedBy?: UUID;
  /** The name or instructions changed since it was read or set. */
  stale?: boolean;
}
export interface LoopAttachment {
  id: UUID;
  name: string;
  contentType: string;
  size: number;
  url: string;
  createdAt: string;
}
export type LoopVersionChange =
  | "published"
  | "restored"
  | "name"
  | "trigger"
  | "instructions"
  | "connectors"
  | "teamAccess"
  | "allowChangesOutsideTrigger"
  | "allowExternalSync"
  | "webSearch"
  | "codeAccess"
  | "level";
/** Snapshot recorded each time a loop is published or its definition changes. */
export interface LoopVersion {
  id: string;
  loopId: UUID;
  version: number;
  publishedAt: string;
  publishedBy?: User;
  changeSummary: LoopVersionChange[];
  restoredFromVersion?: number;
  current: boolean;
  definition: Pick<
    Loop,
    | "name"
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
  > & { description?: string };
}
export type SpendLimitReset = "daily" | "weekly" | "monthly";
/** Limits in USD (0 or absent = no limit) with their reset frequency; the schedule says when each period rolls over. */
export interface SpendLimitSettings {
  workspaceLimit?: number;
  workspaceReset?: SpendLimitReset;
  userLimit?: number;
  userReset?: SpendLimitReset;
  loopLimit?: number;
  loopReset?: SpendLimitReset;
  /** Hour of day (0-23) the daily period resets. */
  dailyResetHour?: number;
  /** Weekday (0 Sunday – 6 Saturday) the weekly period resets. */
  weeklyResetDay?: number;
  /** Day of month (1-28) the monthly period resets. */
  monthlyResetDay?: number;
  /** Per-member overrides keyed by user id (USD, 0 = no limit). */
  userOverrides?: Record<string, number>;
  /** Per-loop overrides keyed by loop id. */
  loopOverrides?: Record<string, number>;
}
/** Workspace Loops configuration (`GET /api/loop-config`, admins: `/api/workspace/loop-settings`). */
export interface LoopConfig {
  webSearchAvailable: boolean;
  webSearchProvider: "tavily" | "brave" | "searxng" | "";
  /** Whether Flow Agent has web access (on unless an admin turned it off). */
  agentWebSearch: boolean;
  /** Without a search provider, the model provider's hosted web search answers searches. */
  agentNativeWebSearch?: boolean;
  codeAccessAvailable: boolean;
  externalLoopTriggers: boolean;
  trustedSourcesMode: "none" | "allowlist";
  trustedSourcesAllowlist: string[];
  trustedSourceOptions: { key: string; label: string; kind: "integration" | "appUser" }[];
}
/** Starting point offered by the "Create a new loop" hub. */
export interface LoopTemplate {
  id: string;
  name: string;
  description: string;
  icon: string;
  color: string;
  triggerLabel: string;
  triggerIcon: string;
  actionLabel: string;
  actionIcon: string;
  /** Triage templates must belong to a team. */
  requiresTeam: boolean;
  levelHint?: string;
  triggerType: LoopTriggerType;
  triggerConfig: Record<string, unknown>;
  instructions: string;
  codeAccess?: LoopCodeAccess;
  /** What the loop builder asks before publishing. */
  questions?: { question: string; options: string[] }[];
}
/** One execution of a loop by the agent runtime. */
/** completed: did what it was asked; needs_review: ended without the output its instructions call for (or reported unfinished work). */
export type LoopRunStatus = "running" | "completed" | "needs_review" | "failed" | "cancelled" | "interrupted";
/** Why a run did not complete. */
export type LoopRunFailureReason =
  | "cancelled"
  | "interrupted"
  | "timeout"
  | "provider_timeout"
  | "provider_error"
  | "empty_response"
  | "output_truncated"
  | "reasoning_only"
  | "stream_error"
  | "tool_error"
  | "budget_exhausted"
  | "no_output"
  | "incomplete"
  | "needs_target"
  | "unavailable"
  | "error";
export interface LoopRun {
  id: UUID;
  loopId: UUID;
  status: LoopRunStatus;
  trigger: "manual" | "schedule" | "event";
  /** English label kept for older clients: "Manual run", "Scheduled run", "Triggered by DEV-14 status → Triage"… */
  triggerLabel?: string;
  /** Why an event fired the run: created, updated, comment, customerRequest, triage, status, statusChanged, priority, assignee, agent, project, team, label, update, started or completed. */
  triggerReason?: string;
  /** The changed property's new value (status, priority, assignee… name); empty when it was cleared. */
  triggerValue?: string;
  eventType?: string;
  entityType?: "issue" | "project" | "initiative" | "release" | "team" | "cycle";
  entityId?: UUID;
  entityIdentifier?: string;
  actorId?: UUID;
  output?: string;
  steps?: { order: number; title: string; message?: string; at: string }[];
  toolCalls?: {
    order?: number;
    id?: string;
    name: string;
    label?: string;
    /** A connector tool call's connector (display name) and its own tool name; `name` is only an opaque id. */
    connector?: string;
    remoteTool?: string;
    args?: string;
    status: "running" | "completed" | "error" | "blocked";
    error?: string;
    startedAt?: string;
    finishedAt?: string;
  }[];
  error?: string;
  startedAt: string;
  finishedAt?: string;
  /** Published version the run used. */
  versionId?: string;
  version?: number;
  /** Server notices, e.g. web search enabled without a provider. */
  notices?: string[];
  feedback?: { userId: UUID; rating: "up" | "down"; comment?: string; at: string }[];
  viewerRating?: "up" | "down" | null;
  viewerComment?: string;
  feedbackCounts?: { up: number; down: number };
  /** Follow-up messages from the run page and the agent's answers. */
  replies?: LoopRunReply[];
  failureReason?: LoopRunFailureReason;
  /** The agent's structured final report (finish_run). */
  summary?: { status: "done" | "incomplete" | "nothing_to_do" | "skipped"; summary: string; done?: string[]; notDone?: string[]; skipReason?: string };
  /** Outputs the run was checked for, and the successful changes it made by kind. */
  expectedOutputs?: string[];
  produced?: Record<string, number>;
  /** The output contract the run worked to, resolved for the run (titles rendered, teams found). */
  outputContract?: LoopOutputContract;
  retries?: number;
  cancelledBy?: UUID;
  heartbeatAt?: string;
}
/** A file attached to an agent message: text files as text, images as a data URL, anything else by name only. */
export interface AgentFileAttachment {
  name: string;
  contentType: string;
  size: number;
  content?: string;
}
/** A file sent with an agent chat message; `url` is set when its content was saved (images and text files). */
export interface AgentMessageAttachment {
  name: string;
  contentType: string;
  size: number;
  url?: string;
}
export interface LoopRunReply {
  id: string;
  userId: UUID;
  body: string;
  /** The replier's skills applied to the answer. */
  skillIds?: string[];
  /** Files attached to the reply (their contents went to the agent, only these details are kept). */
  attachments?: { name: string; contentType: string; size: number }[];
  status: "running" | "completed" | "failed" | "cancelled" | "interrupted";
  failureReason?: LoopRunFailureReason;
  output?: string;
  steps?: LoopRun["steps"];
  toolCalls?: LoopRun["toolCalls"];
  error?: string;
  createdAt: string;
  finishedAt?: string;
}
export interface TemplateMilestone {
  id: UUID;
  name: string;
  description?: string;
}
/** An issue a project template creates; milestoneId names one of the template's milestones, parentId another template issue. */
export interface ProjectTemplateIssue {
  id: UUID;
  title: string;
  description?: string;
  teamId?: UUID;
  /** Workflow status the created issue starts in; the team's default when unset. */
  stateId?: UUID;
  priority: number;
  assigneeId?: UUID;
  labelIds: UUID[];
  milestoneId?: UUID;
  parentId?: UUID;
  /** Points copied onto the created issue when its team uses estimates and the value is on the team's scale. */
  estimate?: number;
}
export interface ProjectTemplate {
  id: UUID;
  name: string;
  projectName?: string;
  templateDescription?: string;
  description?: string;
  summary?: string;
  icon?: string;
  color?: string;
  statusId?: UUID;
  priority: number;
  teamIds: UUID[];
  labelIds: UUID[];
  leadId?: UUID;
  memberIds?: UUID[];
  dependencyIds?: UUID[];
  initiativeIds?: UUID[];
  issueIds?: UUID[];
  milestones?: TemplateMilestone[];
  /** Issues created in every project made from the template. */
  issues?: ProjectTemplateIssue[];
  /** Preset "blocked by" / "blocking" relations to existing projects. */
  dependencyRelations?: Array<{ projectId: UUID; type: "blocked_by" | "blocks" }>;
  visibility?: "workspace" | "teams";
  visibilityTeamId?: UUID;
  creator: User;
  createdAt: string;
  updatedAt: string;
}
export type TemplateFormFieldType =
  | "text"
  | "longText"
  | "dropdown"
  | "checkboxes"
  | "date"
  | "upload"
  | "instructions"
  | "title"
  | "labelGroup"
  | "priority"
  | "dueDate";
export interface TemplateFormField {
  id: UUID;
  label: string;
  description?: string;
  type: TemplateFormFieldType;
  required: boolean;
  options?: string[];
}
export interface TemplateSubIssue {
  id: UUID;
  title: string;
  description?: string;
  teamId?: UUID;
  priority: number;
  assigneeId?: UUID;
  labelIds: UUID[];
}
export interface UserSettings {
  userId: UUID;
  language: string;
  homeView: string;
  displayNames: string;
  firstDay: string;
  emoticons: boolean;
  sendComments: string;
  fontSize: string;
  pointerCursor: boolean;
  underlineLinks: boolean;
  disableAnimatedImages?: boolean;
  interfaceTheme: string;
  lightTheme: string;
  darkTheme: string;
  desktopLinks: boolean;
  autoAssign: boolean;
  assignStarted: boolean;
  reviewAutoAssign: boolean;
  branchFormat: string;
  personalSettingsVersion?: number;
  codeReviewsEnabled?: boolean;
  autoConvertDrafts?: boolean;
  mergeStrategy?: string;
  codeTheme?: string;
  codeFont?: string;
  reviewCommentsFilter?: string;
  reviewRequests?: boolean;
  githubTeamReviewRequests?: boolean;
  checksMergeQueue?: boolean;
  requireSignedCommits?: boolean;
  gitAttachmentFormat?: string;
  gitBranchMoveStarted?: boolean;
  codingToolMoveStarted?: boolean;
  /** Coding tools listed in an issue's "Work on issue" menu. */
  enabledCodingTools?: string[];
  customDeepLinkUrlTemplate?: string;
  codingPromptTemplate?: string;
  changelogUpdates?: boolean;
  changelogNewsletter?: boolean;
  marketingUpdates?: boolean;
  inviteAcceptedUpdates?: boolean;
  privacyUpdates?: boolean;
  dpaUpdates?: boolean;
  agentEnabled: boolean;
  agentInstructions: string;
  suggestedActionsOnComments?: boolean;
  pulseSchedule?: "default" | "daily" | "weekly" | "never";
  /** LS-0767 — first-run Pulse welcome banner dismissed. */
  pulseWelcomeDismissed?: boolean;
  /** LS-0270 / LS-0731 — persisted Pulse feed last-seen cursor (ISO). */
  feedLastSeenTime?: string;
  /** IANA time zone used to deliver Pulse summaries in the user's morning. */
  timezone?: string;
  jobTitle?: string;
  username?: string;
  updatedAt: string;
}
export interface FeatureOption {
  id: UUID;
  name: string;
  color?: string;
}
export interface FeatureSettings {
  initiativeUpdateSchedule: string;
  initiativeUpdateFrequencyWeeks?: number;
  initiativeUpdateWeekday?: number;
  initiativeUpdateHour?: number;
  customerDefaultTeamId?: UUID;
  customerRevenueFormat: string;
  customerRevenueCurrency: string;
  customerManualEdits: boolean;
  customerStatuses: FeatureOption[];
  customerTiers: FeatureOption[];
  customerExcludedDomains: string[];
  customerGenericDomains: string[];
  pulseWorkspaceSchedule: string;
  asksEmailAddresses: string[];
  /** Slack channel → team/template mappings for Asks (LS-0070). */
  asksSlackChannels: AsksSlackChannelMapping[];
  triageIntelligence: TriageIntelligenceSettings;
  /** LS-0110 repository access policy for Code Intelligence. */
  repositoryAccess?: {
    extendAccessToAllMembers: boolean;
    allowAutomationAccess: boolean;
    scope: "all" | "selected";
    allowedRepositories: string[];
  };
  /** Workspace-wide instructions for how Flow Agent writes initiative / project updates. */
  initiativeUpdateGuidance?: string;
  projectUpdateGuidance?: string;
}

export interface AsksSlackChannelMapping {
  channel: string;
  teamId: UUID;
  templateId?: UUID;
  enabled: boolean;
}

export type TriageIntelligenceAction = "suggest" | "auto" | "hide";
export interface TriageIntelligenceSettings {
  assigneeAction: TriageIntelligenceAction;
  projectAction: TriageIntelligenceAction;
  labelAction: TriageIntelligenceAction;
  teamAction: TriageIntelligenceAction;
  duplicateAction: TriageIntelligenceAction;
  relatedAction: TriageIntelligenceAction;
  workspaceGuidance?: string;
  /** Overrides of the row's action for one specific user, project, label or team. */
  valueRules?: TriageValueRule[];
}
export type TriageValueRuleKind = "assignee" | "project" | "label" | "team";
export interface TriageValueRule {
  kind: TriageValueRuleKind;
  /** The user, project, label or team id. */
  value: string;
  action: TriageIntelligenceAction;
}
export interface CodingAgentEnvironment {
  id: string;
  name: string;
  repository: string;
  setupCommand?: string;
  archived?: boolean;
}

export interface CodingAgentSettings {
  commitSigningEnabled?: boolean;
  /** Default coding harness: auto | claude | codex */
  harness?: "auto" | "claude" | "codex";
  /** Preferred model id for coding sessions */
  model?: string;
  environments?: CodingAgentEnvironment[];
}

export interface TeamAgentConnector {
  id: string;
  name: string;
  url: string;
  enabled: boolean;
}

export type AuthServiceId = "google" | "email" | "passkey" | "saml" | "appUser";

export interface WorkspaceSettings {
  fiscalMonth: string;
  welcomeMessage?: string;
  welcomeMessageEnabled?: boolean;
  welcomeMessageTitle?: string;
  welcomeMessageEditedById?: string;
  welcomeMessageEditedAt?: string;
  defaultHomeView?: string;
  guestsAllowed: boolean;
  requireTwoFactor: boolean;
  sessionDurationDays: number;
  allowedDomains: string[];
  invitePermission: string;
  teamCreatePermission: string;
  labelPermission: string;
  templatePermission: string;
  apiKeyPermission: string;
  featureFlags: Record<string, boolean>;
  featureSettings: FeatureSettings;
  codingAgentSettings?: CodingAgentSettings;
  updatedAt: string;
  inviteLinksEnabled?: boolean;
  googleAuthEnabled?: boolean;
  emailAuthEnabled?: boolean;
  allowedAuthServices?: AuthServiceId[];
  disableAdminBypass?: boolean;
  initiativePermission?: string;
  loopPermission?: string;
  importPermission?: string;
  /** AI spend limits (Settings › Usage & limits › Spend limits). */
  spendLimits?: SpendLimitSettings;
  pinnedViewPermission?: string;
  agentGuidancePermission?: string;
  agentInstructions?: string;
  /** Who last changed the agent guidance and when ("Last edit by …" under the field). */
  agentInstructionsEditedById?: string;
  agentInstructionsEditedAt?: string;
  preventGuestAgents?: boolean;
  /** Older opt-in flag, kept in step with the effective setting; agentWebAccess decides web access now. */
  agentWebSearch?: boolean;
  /** Flow Agent's web access as an admin set it; absent when never set (web access is on). */
  agentWebAccess?: boolean;
  /** Mirrors !agentWebAccess for older clients. */
  agentWebSearchDisabled?: boolean;
  externalLoopTriggers?: boolean;
  /** Flow Agent's MCP connectors as an admin set them; absent when never set (connectors are on). */
  mcpConnectors?: boolean;
  /** Mirrors the effective setting for older clients (ignores HIPAA mode). */
  mcpConnectorsEnabled?: boolean;
  reviewThirdPartyApplications?: boolean;
  allowedMcpConnectors?: "all" | "approved";
  restrictFileUploads?: boolean;
  allowedFileExtensions?: string[];
  reduceSupportPersonalInfo?: boolean;
  hipaaCompliance?: boolean;
  scimEnabled?: boolean;
  scimRoleClaim?: string;
  scimRoleMapping?: Record<string, string>;
  scimRoleGroups?: Record<string, string>;
  scimTeamGroupMapping?: Record<string, string>;
  scimDefaultRole?: string;
  /** What a SCIM deprovision does: suspend the member (default) or remove them from the workspace. */
  scimDeprovisionAction?: "suspend" | "remove";
  /** none | allowlist */
  trustedSourcesMode?: "none" | "allowlist";
  trustedSourcesAllowlist?: string[];
}
export interface ReleasePipeline {
  id: UUID;
  slugId: string;
  name: string;
  teamIds: UUID[];
  type: "scheduled" | "continuous";
  production: boolean;
  stages: string[];
  stageStatuses: Record<string, Release["status"]>;
  /** Custom hex colors for started stages, keyed by stage name. */
  stageColors?: Record<string, string>;
  /** Started stages that syncs won't automatically add issues to. */
  frozenStages?: string[];
  position: number;
  pathFilters: string[];
  releaseNotesTemplate?: string;
  autoGenerateReleaseNotes: boolean;
  moveOpenIssuesToNextRelease?: boolean;
  accessKeyPrefix?: string;
  accessKeyCreatedAt?: string;
  /** When CI last authenticated with the current key. */
  accessKeyLastUsedAt?: string;
  /** A future time means the key is expiring; the key stops working then. */
  accessKeyRevokedAt?: string;
  createdAt: string;
  updatedAt: string;
}
export interface ReleasePipelineAccessKey {
  pipelineId: UUID;
  prefix: string;
  secret: string;
  createdAt: string;
  /** Set when the replaced key keeps working for a grace period. */
  previousKeyExpiresAt?: string;
}
export interface CustomEmoji {
  id: UUID;
  name: string;
  imageUrl: string;
  creator: User;
  archivedAt?: string;
  createdAt: string;
  updatedAt: string;
}
export interface APIKey {
  id: UUID;
  name: string;
  prefix: string;
  creatorId: UUID;
  subjectUserId?: UUID;
  issuedByUserId?: UUID;
  actor?: 'user' | 'app';
  grantType?: string;
  // `null` is the persisted full-access representation; an explicit empty
  // array is a deny-all policy and must remain distinguishable in the UI.
  scopes: string[] | null;
  teamIds: UUID[];
  teamRestriction?: "all" | "selected";
  createdAt: string;
  lastUsedAt?: string;
  revokedAt?: string;
  expiresAt?: string;
  oauthClientId?: string;
  authorizationId?: string;
}
export interface Passkey {
  id: UUID;
  userId: UUID;
  name: string;
  createdAt: string;
  lastUsedAt?: string;
}
export interface CommitSigningKey {
  name: string;
  fingerprint: string;
  type: "ssh" | "pgp";
  addedAt: string;
  /** The key was uploaded before Flow stored private keys for coding-session
   * signing: sessions cannot sign with it until it is uploaded again. */
  needsReupload?: boolean;
}
export interface OAuthApplication {
  id: UUID;
  name: string;
  description?: string;
  logoUrl?: string;
  clientId: string;
  clientSecret?: string;
  redirectUris: string[];
  scopes: string[];
  supportsClientCredentials?: boolean;
  publicEnabled?: boolean;
  developerName?: string;
  developerUrl?: string;
  /** The reference app's "GitHub username": GitHub activity of this account belongs to the app user (actor=app). */
  githubUsername?: string;
  webhookEnabled?: boolean;
  webhookUrl?: string;
  webhookResourceTypes?: string[];
  webhookSecretPrefix?: string;
  creatorId: UUID;
  createdAt: string;
  updatedAt: string;
}
/**
 * OAuth app manifest (plus Flow's `oauth.scopes`, `agent` and `github` extensions, and the
 * write-only `webhook.secret` the settings form generates).
 */
export interface OAuthAppManifest {
  $schema?: string;
  schemaVersion?: string;
  distribution?: "private" | "public";
  display?: { description?: string; iconUrl?: string };
  developer?: { name?: string };
  oauth?: {
    client_name?: string;
    client_uri?: string;
    redirect_uris?: string[];
    grant_types?: string[];
    scopes?: string[];
  };
  webhook?: { enabled?: boolean; url?: string; resourceTypes?: string[]; secret?: string };
  agent?: { assignable?: boolean; mentionable?: boolean };
  github?: { username?: string };
}
export interface OAuthAppManifestIssue {
  path: string;
  message: string;
}
export interface OAuthAppManifestValidation {
  valid: boolean;
  issues: OAuthAppManifestIssue[];
  application?: Partial<OAuthApplication>;
}
/** The bot application a record was created through ("<User> via <App>"). */
export interface ActorBot {
  id?: string;
  type: string;
  name?: string;
  avatarUrl?: string;
  userDisplayName?: string;
  userAvatarUrl?: string;
  /** Flow's agent (`type: "agent"`): the person it acted for ("Flow … on behalf of <User>"). */
  onBehalfOfId?: string;
  onBehalfOfName?: string;
}
export interface OAuthAuthorization {
  id: UUID;
  /** "app" for an app-user installation; absent or "user" for a member's own authorization. */
  actor?: string;
  clientId: string;
  clientName: string;
  userId: UUID;
  scopes: string[];
  createdAt: string;
  lastUsedAt?: string;
  revokedAt?: string;
}
export interface IntegrationConnection {
  id: UUID;
  provider: string;
  name: string;
  status: string;
  config?: Record<string, string>;
  scopes: string[];
  channels: string[];
  linkbackEnabled: boolean;
  deliveryAttempts: number;
  connectedBy: UUID;
  createdAt: string;
  updatedAt: string;
  lastWebhookAt?: string;
  lastTestAt?: string;
  lastTestStatus?: "ready" | "error";
  lastDeliveryAt?: string;
  lastError?: string;
  oauthStartedAt?: string;
  oauthCompletedAt?: string;
  /** OAuth tokens are stored (encrypted, server-side only). */
  oauthAuthorized?: boolean;
}
export interface JiraLink {
  id: UUID;
  jiraProjectId: string;
  jiraProjectKey?: string;
  jiraProjectName?: string;
  teamId: UUID;
  syncDirection: "bidirectional" | "unidirectional" | "legacyUnidirectional" | string;
  statusMap?: Record<string, string>;
  createdAt: string;
  updatedAt: string;
}
export interface IdentityProvider {
  id: UUID;
  workspaceId: UUID;
  type: "oidc" | "saml";
  name: string;
  issuer: string;
  clientId?: string;
  clientSecretEnv?: string;
  scopes: string[];
  domains: string[];
  enabled: boolean;
  enforced: boolean;
  discoveryStatus: string;
  lastVerifiedAt?: string;
  createdAt: string;
  updatedAt: string;
}
export interface AuthIdentity {
  id: UUID;
  userId: UUID;
  provider: string;
  issuer: string;
  subject: string;
  username?: string;
  createdAt: string;
  lastLoginAt: string;
}
export interface IntegrationDelivery {
  id: UUID;
  connectionId: UUID;
  eventType: string;
  resourceId: string;
  channel?: string;
  status: string;
  attempts: number;
  nextAttemptAt?: string;
  lastError?: string;
  createdAt: string;
  updatedAt: string;
  previousValues?: unknown;
}
export interface GitAutomationState {
  id: UUID;
  teamId: UUID;
  repository: string;
  event: string;
  workflowStateId: UUID;
  syncComments: boolean;
  syncLabels: boolean;
  syncAssignees: boolean;
  enabled: boolean;
  createdAt: string;
  updatedAt: string;
}
export interface TargetBranch {
  id: UUID;
  teamId: UUID;
  repository: string;
  branch: string;
  default: boolean;
  automationStates?: Record<string,string>;
  createdAt: string;
  updatedAt: string;
}
export interface ReviewCheck {
  id: UUID;
  name: string;
  status: "pending" | "running" | "passed" | "failed" | "skipped";
  url?: string;
}
export interface ReviewFile {
  path: string;
  status: "added" | "modified" | "deleted" | "renamed";
  additions: number;
  deletions: number;
  patch: string;
  /** Old path of a renamed or moved file. */
  previousPath?: string;
  /** The code host sent no patch (binary or too large to diff). */
  patchUnavailable?: boolean;
}
/** Diff side of a code comment: LEFT is the old file (removed lines), RIGHT the new file. */
export type ReviewCommentSide = "LEFT" | "RIGHT";
/** The code host object a review event mirrors. */
export interface ReviewEventRemote {
  provider: string;
  kind: "review_comment" | "issue_comment" | "review" | "note";
  id: string;
  threadId?: string;
  url?: string;
}
/** A local change the code host has not confirmed yet. */
export interface ReviewEventSync {
  state: "pending" | "failed";
  op: "create" | "resolve" | "unresolve";
  error?: string;
  attemptedAt: string;
  /** The member whose change this is (a resolve can be someone other than the comment's author); retries post as them. */
  actorId?: UUID;
}
export interface ReviewEvent {
  id: UUID;
  type: string;
  body?: string;
  /** Thread root this comment replies to. */
  parentId?: UUID;
  path?: string;
  line?: number;
  /** Diff side of a code comment (RIGHT when absent). */
  side?: ReviewCommentSide;
  /** Start of a multi-line comment ending at `line`. */
  startLine?: number;
  startSide?: ReviewCommentSide;
  /** The commented code changed since; `line` is where it was. */
  outdated?: boolean;
  commitId?: string;
  diffHunk?: string;
  resolved?: boolean;
  actor: User;
  createdAt: string;
  updatedAt?: string;
  remote?: ReviewEventRemote;
  sync?: ReviewEventSync;
  /** Set on Flow-originated actions that were posted to the code host. */
  postedAs?: { provider: "github" | "gitlab"; login: string; via: "member" | "workspace" };
}
/** A preview environment deployed from a pull request's head branch. */
export interface DeployPreview {
  id: UUID;
  provider: string;
  environment: string;
  url: string;
  logUrl?: string;
  state: "pending" | "building" | "ready" | "failed" | "inactive";
  commitSha?: string;
  createdAt: string;
  updatedAt: string;
}
/** A repository or request whose code host call failed, and when it is retried. */
export interface ReviewImportFailure {
  target: string;
  /** Kind of failure (rate_limited, upstream_error, auth_failed, repository_not_found, …); translate it, fall back to message. */
  code?: string;
  /** Values for the translated text (status, provider). */
  params?: Record<string, string>;
  /** English diagnostic text from the server. */
  message: string;
  failures?: number;
  backoffUntil?: string;
}
/** One import of open pull/merge requests from the approved repositories ("Sync now" or scheduled). */
export interface ReviewImportResult {
  trigger?: "manual" | "schedule";
  repositories: number;
  scanned?: number;
  imported: number;
  updated: number;
  closed: number;
  skippedUnchanged?: number;
  synced?: number;
  failed?: number;
  /** Repositories and requests skipped while backing off after a failure. */
  backedOff?: number;
  writes?: number;
  /** A per-run limit stopped the run; the next run continues where it stopped. */
  partial?: boolean;
  /** Repositories or requests that could not be read. */
  errors: string[];
  failures?: ReviewImportFailure[];
  /** The run stopped early for a code host's rate limit. */
  rateLimitedUntil?: string;
  startedAt: string;
  finishedAt: string;
}
/** An approved repository (GitLab project) of the pull/merge request import. */
export interface ReviewImportRepository {
  provider: "github" | "gitlab";
  repository: string;
}
/** GET /api/reviews/import. */
export interface ReviewImportStatus {
  /** The server allows imports (FLOW_REVIEW_IMPORT=on). */
  available: boolean;
  /** The workspace turned the import on. */
  enabled: boolean;
  active: boolean;
  /** Seconds between background runs. */
  interval: number;
  repositories: ReviewImportRepository[];
  limits: {
    repositoriesPerRun: number;
    requestsPerRepository: number;
    requestsPerRun: number;
    writesPerRun: number;
    writeDelaySeconds: number;
    maxRepositories: number;
  };
  running: boolean;
  last?: ReviewImportResult;
  nextRunAt?: string;
  rateLimitedUntil?: string;
  backoffs: ReviewImportFailure[];
  updatedAt?: string;
}

export interface CodeReview {
  id: UUID;
  slugId: string;
  provider: "github" | "gitlab";
  externalId: string;
  number: number;
  title: string;
  description: string;
  status: "open" | "inReview" | "approved" | "merged" | "closed";
  repositoryOwner: string;
  repositoryName: string;
  url: string;
  author: User;
  reviewerIds: UUID[];
  teamReviewers: string[];
  issueIds: UUID[];
  issueLinkTypes?: Record<UUID, "resolves" | "contributes" | "related">;
  baseBranch: string;
  reactions?: Record<string, string[]>;
  commentAttachments?: Attachment[];
  headBranch: string;
  branchState: "upToDate" | "behind" | "conflicted";
  additions: number;
  deletions: number;
  commitCount: number;
  checks: ReviewCheck[];
  files: ReviewFile[];
  events: ReviewEvent[];
  previews?: DeployPreview[];
  headSha?: string;
  baseSha?: string;
  startSha?: string;
  /** Last full sync of files and comments from the code host. */
  syncedAt?: string;
  /** Why the last sync failed. */
  syncError?: string;
  favorite: boolean;
  draft: boolean;
  quickToReview: boolean;
  createdAt: string;
  updatedAt: string;
  mergedAt?: string;
  closedAt?: string;
}
export interface Webhook {
  id: UUID;
  name: string;
  url: string;
  applicationId?: string;
  resourceTypes: string[];
  teamIds: UUID[];
  enabled: boolean;
  creatorId: UUID;
  /** Public prefix of the signing secret (never the full secret). */
  secretPrefix?: string;
  secretRevokedAt?: string;
  /** The workspace audit log stream; managed from the audit log page. */
  auditLog?: boolean;
  failingSince?: string;
  disabledReason?: string;
  disabledAt?: string;
  /** Delivery envelope: 2 (current) or 1 (legacy webhooks created before signing). */
  payloadVersion?: number;
  /** active, rotationRequired (legacy hashed secret) or revoked. */
  signingStatus?: "active" | "rotationRequired" | "revoked";
  signingEnabled?: boolean;
  /** "application" for a webhook an installed OAuth application manages. */
  managedBy?: string;
  applicationClientId?: string;
  createdAt: string;
  updatedAt: string;
}

export interface WebhookDeliveryAttempt {
  attempt: number;
  at: string;
  responseStatus?: number;
  durationMs: number;
  error?: string;
  succeeded: boolean;
}

export type WebhookDeliveryStatus =
  | "pending"
  | "delivering"
  | "retrying"
  | "succeeded"
  | "failed"
  | "canceled";

/** One delivery of an event to a webhook endpoint (Settings › API › Webhooks › delivery log). */
export interface WebhookDelivery {
  id: string;
  webhookId: string;
  kind: "event" | "test" | "lifecycle";
  eventId: string;
  eventType: string;
  action: string;
  url: string;
  /** Request body without webhookTimestamp; only on the detail endpoint. */
  payload?: unknown;
  status: WebhookDeliveryStatus;
  attempt: number;
  maxAttempts: number;
  nextAttemptAt?: string;
  responseStatus?: number;
  responseBody?: string;
  error?: string;
  durationMs: number;
  attempts: WebhookDeliveryAttempt[];
  redeliveryOf?: string;
  createdAt: string;
  updatedAt: string;
  completedAt?: string;
}

export interface WebhookDeliveryPage {
  items: WebhookDelivery[];
  hasMore: boolean;
  nextCursor?: string;
}

/** An OAuth application's developer-side webhook (created in every installing workspace). */
export interface ApplicationWebhookSettings {
  applicationId: string;
  clientId: string;
  enabled: boolean;
  url: string;
  resourceTypes: string[];
  secretPrefix?: string;
  signingEnabled: boolean;
  /** The signing secret, returned once after it is created or rotated. */
  secret?: string;
  installations: number;
}

/** Create/rotate responses may include the raw secret once (LS-0711). */
export type WebhookSecretPayload = Webhook & { secret?: string };

export interface AccountSessionInfo {
  id: string;
  current: boolean;
  name?: string;
  operatingSystem?: string;
  browserType?: string;
  location?: string;
  ip?: string;
  countryCodes?: string[];
  createdAt: string;
  lastSeenAt: string;
  expiresAt: string;
}
export interface SLARule {
  id: UUID;
  name: string;
  teamIds: UUID[];
  filters: Record<string, unknown>;
  /** What a match does: add an SLA or take it away. Rules saved before actions existed have none and add one. */
  action?: "add" | "remove";
  targetMinutes: number;
  pauseStatuses: string[];
  businessHours: boolean;
  enabled: boolean;
  createdAt: string;
  updatedAt: string;
}
export interface IssueSLA {
  id: UUID;
  issueId: UUID;
  ruleId: UUID;
  startedAt: string;
  dueAt: string;
  pausedAt?: string;
  pausedMinutes: number;
  breachedAt?: string;
  completedAt?: string;
  remainingMinutes: number;
  status: "active" | "paused" | "breached" | "completed" | "removed";
}
export type IssueListSLA = IssueSLA | (Pick<IssueSLA, "issueId" | "ruleId" | "breachedAt"> & (
  { status: "active"; dueAt: string } | { status: "paused"; remainingMinutes: number } | { status: "completed" } | { status: "breached" }
));
export interface SLAEvent {
  id: UUID;
  issueId: UUID;
  slaId: UUID;
  type: string;
  createdAt: string;
}
export interface Draft {
  id: UUID;
  userId: UUID;
  type: string;
  resourceId?: UUID;
  title: string;
  body: string;
  contentData?: Record<string, unknown>;
  metadata?: Record<string, unknown>;
  /** The key the composer that made this draft sends with every save, so a retried create returns this draft. */
  clientKey?: string;
  createdAt: string;
  updatedAt: string;
}
export interface Favorite {
  id: UUID;
  userId: UUID;
  resourceType: string;
  resourceId: UUID;
  /** A specific page tab of the resource (e.g. a release pipeline's "changelog"); absent for the root favorite. */
  tab?: string;
  folderId?: UUID;
  position: number;
  createdAt: string;
}
export interface FavoriteFolder {
  id: UUID;
  userId: UUID;
  name: string;
  position: number;
  createdAt: string;
  updatedAt: string;
}
export interface TeamDefaultFavorite {
  id: UUID;
  workspaceKey: string;
  teamId: UUID;
  resourceType: string;
  resourceId: UUID;
  position: number;
  createdAt: string;
  updatedAt: string;
}
export interface Subscription {
  id: UUID;
  userId: UUID;
  resourceType: string;
  resourceId: UUID;
  events?: string[];
  /** Events explicitly unsubscribed from (Pulse opt-out: ["pulse"]). A record with only opt-outs is not a subscription. */
  optOutEvents?: string[];
  createdAt: string;
}
/** A user's explicit choice for one comment thread (root comment and replies). Participants follow threads implicitly. */
export interface ThreadSubscription {
  id: UUID;
  userId: UUID;
  /** Set for issue comment threads. */
  issueId?: UUID;
  /** Set for project comment threads. */
  projectId?: UUID;
  /** Set for initiative comment threads. */
  initiativeId?: UUID;
  commentId: UUID;
  state: ThreadSubscriptionState;
  createdAt: string;
  updatedAt: string;
}
export type ThreadSubscriptionState = "subscribed" | "muted";
export interface AuditLogEntry {
  id: UUID;
  actor: User;
  /** Made through an application or by Flow's agent ("Flow … on behalf of <actor>"). */
  botActor?: ActorBot;
  action: string;
  resourceType: string;
  resourceId: UUID;
  metadata?: Record<string, unknown>;
  createdAt: string;
  /** Who acted: user, api_key, oauth_app, scim, agent or system. */
  actorType?: string;
  /** The user, API key, OAuth client, SCIM token or agent run that acted. */
  actorId?: string;
  /** Client address as the instance keeps it (truncated by default). */
  ip?: string;
  /** Browser and operating system ("Chrome on macOS"). */
  userAgent?: string;
  /** success or failure. */
  result?: string;
  /** Position in the workspace's audit log and its chain hash. */
  seq?: number;
  hash?: string;
}
export interface TrashEntry {
  id: UUID;
  resourceType: string;
  resourceId: UUID;
  title: string;
  /** Soft-deleted resource snapshot (e.g. release.pipelineId for deleted-releases lists). */
  payload?: unknown;
  teamIds?: UUID[];
  deletedBy: User;
  deletedAt: string;
  expiresAt: string;
}
export interface ImportJob {
  id: UUID;
  userId: UUID;
  filename: string;
  format: "csv" | "json";
  status: "mapping" | "running" | "completed" | "failed" | "cancelled";
  headers: string[];
  rows?: Record<string, string>[];
  mapping?: Record<string, string>;
  imported: number;
  errors: string[];
  createdAt: string;
  updatedAt: string;
  progress?: number;
  error?: string;
  rowsTotal?: number;
  suggestedRows?: number;
  retryCount?: number;
  teamId?: UUID;
}
export interface MigrationEntityMapping {
  id: string;
  entityType: string;
  sourceId: string;
  sourceName?: string;
  targetId?: string;
  targetName?: string;
  action: "map" | "create" | "invite" | "skip" | "metadata" | "review";
  status: string;
  error?: string;
  metadata?: Record<string, unknown>;
}
export interface MigrationJob {
  id: string;
  userId: string;
  filename: string;
  source: string;
  target: "flow" | "linear";
  targetTeamId?: string;
  status: "mapping" | "running" | "completed" | "failed" | "rolled_back";
  phase: string;
  progress: number;
  counts: Record<string, number>;
  mappings: MigrationEntityMapping[];
  errors: string[];
  createdAt: string;
  updatedAt: string;
  completedAt?: string;
}
export interface ExportJob {
  id: UUID;
  userId: UUID;
  format: "csv" | "json";
  includePrivate: boolean;
  status: "queued" | "completed" | "failed";
  filename?: string;
  error?: string;
  createdAt: string;
  completedAt?: string;
}
export type InitiativeStatus =
  "proposed" | "planned" | "active" | "completed" | "canceled";
export interface Initiative {
  id: UUID;
  name: string;
  /** URL slug, `<name-slug>-<12 hex>`: the hex suffix is stable, so links survive renames. */
  slugId: string;
  /** Earlier slugs (before a rename, or the legacy name-only slug); links using them still resolve. */
  previousSlugIds?: string[];
  summary: string;
  description: string;
  icon?: string;
  color: string;
  status: InitiativeStatus;
  priority: number;
  position?: number;
  priorityLabel: string;
  health: Project["health"];
  owner?: User;
  creator: User;
  /** Created through an application or by Flow's agent on behalf of the creator. */
  botActor?: ActorBot;
  leadTeamId?: UUID;
  contributingTeamIds: UUID[];
  labelIds: UUID[];
  parentInitiativeIds?: UUID[];
  projectIds: UUID[];
  resources: InitiativeResource[];
  comments: Comment[];
  targetDate?: string;
  targetDateResolution?: "halfYear" | "month" | "quarter" | "year";
  favorite: boolean;
  subscribed: boolean;
  notificationRules: InitiativeNotificationRules;
  updateSchedule: InitiativeUpdateSchedule;
  descriptionHistory: InitiativeDescriptionRevision[];
  createdAt: string;
  updatedAt: string;
}
export interface InitiativeNotificationRules {
  descriptionChanges: boolean;
  newUpdate: boolean;
  allProjectUpdates: boolean;
}
export interface ProjectUpdateSchedule {
  mode: "default" | "custom" | "never";
  frequencyDays: number;
  weekday: number;
  hour: number;
  timezone: string;
}

export interface InitiativeUpdateSchedule {
  cadence: "none" | "weekly" | "biweekly" | "monthly" | "custom" | "never";
  weekday: number;
  timeRange: string;
}
export interface InitiativeDescriptionRevision {
  id: UUID;
  description: string;
  editedAt: string;
  editor: User;
}
export interface InitiativeResource {
  id: UUID;
  initiativeId: UUID;
  type: "link" | "document";
  title: string;
  url: string;
  documentId?: UUID;
  createdAt: string;
}
export interface InitiativeRelation {
  id: UUID;
  initiativeId: UUID;
  relatedInitiativeId: UUID;
  type: "related" | "parent" | "blocks" | "blocked_by";
  sortOrder: number;
  createdAt: string;
  updatedAt: string;
}
export interface CustomerStatus {
  id: UUID;
  name: string;
  color: string;
  description?: string;
  position: number;
  archivedAt?: string;
  createdAt: string;
  updatedAt: string;
}
export interface CustomerTier {
  id: UUID;
  name: string;
  color: string;
  description?: string;
  position: number;
  archivedAt?: string;
  createdAt: string;
  updatedAt: string;
}
export interface ReleaseNote {
  id: UUID;
  releaseId: UUID;
  title: string;
  body: string;
  bodyData?: Record<string, unknown>;
  creator: User;
  publishedAt?: string;
  createdAt: string;
  updatedAt: string;
}
export interface ReleaseHistory {
  id: UUID;
  releaseId: UUID;
  actor: User;
  action: string;
  metadata: Record<string, unknown>;
  createdAt: string;
}
export interface TeamResourceSection {
  id: UUID;
  teamId: UUID;
  name: string;
  position: number;
  createdAt: string;
  updatedAt: string;
}
export interface TeamPinnedResource {
  id: UUID;
  teamId: UUID;
  sectionId?: UUID;
  resourceType: string;
  resourceId: string;
  url?: string;
  title: string;
  position: number;
  createdAt: string;
  updatedAt: string;
}
export interface AgentActivity {
  id: UUID;
  sessionId: UUID;
  issueId?: UUID;
  type: string;
  status: string;
  body?: string;
  metadata?: Record<string, unknown>;
  createdAt: string;
  updatedAt: string;
}
export interface AIConversation {
  id: UUID;
  userId: UUID;
  title: string;
  status: string;
  context?: Record<string, unknown>;
  createdAt: string;
  updatedAt: string;
}
export interface AIPromptProgress {
  id: UUID;
  conversationId: UUID;
  phase: string;
  progress: number;
  message?: string;
  error?: string;
  createdAt: string;
  updatedAt: string;
}
export type IssueSuggestionType =
  | "assignee"
  | "project"
  | "label"
  | "team"
  | "similarIssue"
  | "relatedIssue";
export interface IssueSuggestion {
  id: UUID;
  issueId: UUID;
  type: IssueSuggestionType;
  state: "active" | "accepted" | "dismissed";
  stateChangedAt: string;
  metadata: {
    rank?: number;
    score?: number;
    reasons?: string[];
    [key: string]: unknown;
  };
  suggestedIssueId?: UUID;
  suggestedProjectId?: UUID;
  suggestedUserId?: UUID;
  suggestedLabelId?: UUID;
  suggestedTeamId?: UUID;
  createdAt: string;
  updatedAt: string;
}
export interface IssueSuggestionPreview {
  type: IssueSuggestionType;
  id: UUID;
}
export interface InitiativeUpdate {
  id: UUID;
  initiativeId: UUID;
  body: string;
  bodyData?: Record<string, unknown>;
  health: Project["health"];
  createdAt: string;
  editedAt?: string;
  user: User;
  comments: Comment[];
  reactions: Record<string, UUID[]>;
  attachments: Attachment[];
  /** Changes since the previous update (owner changes arrive in `lead`). */
  diff?: PulseDiff;
}
export interface InitiativeMutationInput {
  parentInitiativeIds?: UUID[];
  name?: string;
  summary?: string;
  description?: string;
  icon?: string;
  color?: string;
  status?: InitiativeStatus;
  priority?: number;
  position?: number;
  health?: Project["health"];
  ownerId?: string;
  leadTeamId?: string;
  contributingTeamIds?: string[];
  labelIds?: string[];
  projectIds?: string[];
  targetDate?: string;
  targetDateResolution?: "halfYear" | "month" | "quarter" | "year" | "";
  favorite?: boolean;
  subscribed?: boolean;
  notificationRules?: InitiativeNotificationRules;
  updateSchedule?: InitiativeUpdateSchedule;
}
export type RecordCompleteness = 'summary' | 'detail' | 'stale' | 'omitted' | 'deleted';
export interface RecordKey { kind: string; id: string }
export interface SyncRecord {
  key: RecordKey;
  version: string;
  value?: Record<string, unknown>;
  completeness: RecordCompleteness;
  detailStale?: boolean;
}
export interface SyncCollection {
  revision: string;
  /** Only an explicit complete declaration describes the entire visible collection. */
  complete?: boolean;
}
export interface SyncManifest {
  schema: 2;
  workspaceId: string;
  viewerId: string;
  authzEpoch: string;
  head: string;
  capabilities: string[];
  core: Partial<BootstrapData> & Pick<BootstrapData, 'workspace' | 'viewer' | 'viewerRole'>;
  collections: Record<string, SyncCollection>;
}
export interface SyncPageRequest {
  kind: string;
  cursor?: string;
  filter?: string;
  order?: string;
  limit?: number;
  maxBytes?: number;
}
export interface SyncRecordBatch { items: SyncRecord[]; authzEpoch: string }
export interface SyncRecordPage extends SyncRecordBatch {
  next: string;
  hasMore: boolean;
  revision: string;
}
export interface SyncTransaction {
  txId: string;
  seq: string;
  upserts: SyncRecord[];
  removals: Array<{ key: RecordKey; version: string }>;
  invalidations: string[];
}
export interface SyncChanges {
  viewerSettingsChanged?: boolean;
  next: string;
  head: string;
  authzEpoch: string;
  transactions: SyncTransaction[];
  hasMore: boolean;
  resyncRequired: boolean;
}
export interface WorkspaceSyncState {
  schema: 2;
  surface?: 'issue-detail' | 'document-detail' | 'document-directory' | 'people-directory' | 'trash-directory' | 'projects-page' | 'initiatives-page';
  authzEpoch: string;
  head: string;
  capabilities: string[];
  collections: Record<string, SyncCollection>;
  /** Client adapter revision; never a replay cursor or a persisted baseline. */
  revision: number;
}

export interface BootstrapData {
  sync?: WorkspaceSyncState;
  resourceDetailsOmitted?: boolean;
  /** Days deleted items stay restorable before they are deleted permanently. */
  trashRetentionDays?: number;
  /** The deployment's first-class chat platform (FLOW_CHAT_PLATFORM); Slack when absent. */
  chatPlatform?: "slack" | "lark" | "feishu";
  /** The largest file one upload stores, in bytes (server.storage.uploadMaxBytes in the config file). */
  uploadMaxBytes?: number;
  issueCollectionPaged?: boolean;
  issueCollectionRevision?: number;
  issueHistoryCursors?: Record<string, { commentsCursor?: string; activitiesCursor?: string }>;
  workspace: Workspace;
  viewer: User;
  users: User[];
  teams: Team[];
  customers: Customer[];
  states: WorkflowState[];
  labels: IssueLabel[];
  issues: Issue[];
  cycles: Cycle[];
  cycleSettings: Record<UUID, CycleSettings>;
  teamSettings: Record<UUID, TeamSettings>;
  teamParents?: Record<UUID, UUID>;
  issueTemplates: IssueTemplate[];
  projectTemplates: ProjectTemplate[];
  documentTemplates: DocumentTemplate[];
  documents: FlowDocument[];
  documentContentDrafts: DocumentContentDraft[];
  customerRequests: CustomerRequest[];
  customerStatuses: CustomerStatus[];
  customerTiers: CustomerTier[];
  releases: Release[];
  releasePipelines: ReleasePipeline[];
  releaseNotes: ReleaseNote[];
  releaseHistory: ReleaseHistory[];
  customEmojis: CustomEmoji[];
  asks: Ask[];
  loops: Loop[];
  slaRules: SLARule[];
  issueSlas: IssueListSLA[];
  issueSlasUnavailable?: boolean;
  slaEvents: SLAEvent[];
  drafts: Draft[];
  favorites: Favorite[];
  favoriteFolders: FavoriteFolder[];
  subscriptions: Subscription[];
  threadSubscriptions?: ThreadSubscription[];
  auditLog: AuditLogEntry[];
  trash: TrashEntry[];
  importJobs: ImportJob[];
  exportJobs: ExportJob[];
  migrationJobs: MigrationJob[];
  projects: Project[];
  projectRelations: ProjectRelation[];
  projectStatuses: ProjectStatus[];
  projectDisplayDefault?: Record<string, unknown>;
  projectUpdates: Record<UUID, ProjectUpdate[]>;
  initiatives: Initiative[];
  initiativeRelations: InitiativeRelation[];
  initiativeUpdates: Record<UUID, InitiativeUpdate[]>;
  comments: Record<UUID, Comment[]>;
  activities: Record<UUID, ActivityEvent[]>;
  savedViews: SavedView[];
  notifications: Notification[];
  inboxUnreadCount?: number;
  reviewCount?: number;
  notificationPreferences: Record<UUID, NotificationPreferences>;
  notificationDeliveries: NotificationDelivery[];
  pushSubscriptions: PushSubscription[];
  triageResponsibilities: TriageResponsibility[];
  triageRoutingRules: TriageRoutingRule[];
  triageAssignments: TriageAssignment[];
  workflowDefinitions: WorkflowDefinition[];
  workflowRuns: WorkflowRun[];
  emailIntakeAddresses: EmailIntakeAddress[];
  emailIntakeMessages: EmailIntakeMessage[];
  teamResourceSections: TeamResourceSection[];
  teamPinnedResources: TeamPinnedResource[];
  agentActivities: AgentActivity[];
  aiConversations: AIConversation[];
  aiPromptProgress: AIPromptProgress[];
  issueSuggestions: IssueSuggestion[];
  settings?: Record<string, unknown>;
  labelGroups: LabelGroup[];
  userSettings: Record<UUID, UserSettings>;
  workspaceSettings: WorkspaceSettings;
  apiKeys: APIKey[];
  oauthApplications: OAuthApplication[];
  oauthAuthorizations: OAuthAuthorization[];
  webhooks: Webhook[];
  integrationConnections: IntegrationConnection[];
  jiraLinks?: JiraLink[];
  identityProviders: IdentityProvider[];
  integrationDeliveries: IntegrationDelivery[];
  gitAutomationStates: GitAutomationState[];
  targetBranches: TargetBranch[];
  reviews: CodeReview[];
  agentSessions: AgentSession[];
  agentSkills: PersonalAgentSkill[];
  members: WorkspaceMember[];
  /**
   * Former members, for admins (Settings › Members › Inactive, "Left workspace"): removed people and the app users of
   * uninstalled or deleted applications. Their status is "departed"; lastSeenAt is when they left.
   */
  departedMembers?: WorkspaceMember[];
  teamMembers: TeamMember[];
  invitations: Invitation[];
  workspaceInviteLink?: WorkspaceInviteLink | null;
  oauthSyncGroupRequests?: OAuthSyncGroupRequest[];
  webhookFailureEvents?: WebhookFailureEvent[];
  viewerRole: WorkspaceRole;
}
export interface TeamAutomationRule {
  id: UUID;
  name: string;
  trigger: string;
  action: string;
  enabled: boolean;
}
export interface TeamAgentSkill {
  id: UUID;
  name: string;
  instructions: string;
  enabled: boolean;
}
export interface TeamSettings {
  teamId: UUID;
  description?: string;
  timezone: string;
  estimateType: "notUsed" | "exponential" | "fibonacci" | "flow" | "tShirt";
  /** Allow 0 as an estimate value. */
  estimateAllowZero?: boolean;
  /** Add the two larger values to the scale. */
  estimateExtended?: boolean;
  /** Count unestimated issues as 1 point instead of 0. */
  estimateCountUnestimated?: boolean;
  defaultStateId: UUID;
  defaultPriority: number;
  issueEmailEnabled: boolean;
  detailedHistory: boolean;
  access: "public" | "private" | "restricted";
  membershipRestriction: "open" | "members" | "owners";
  settingsPermission: "allMembers" | "teamMembers" | "owners";
  labelPermission: "allMembers" | "teamMembers" | "owners";
  templatePermission: "allMembers" | "teamMembers" | "owners";
  agentSkillPermission: "allMembers" | "teamMembers" | "owners";
  loopPermission: "allMembers" | "teamMembers" | "owners";
  memberPermission: "allMembers" | "teamMembers" | "owners";
  pinnedViewPermission?: "allMembers" | "teamMembers" | "owners";
  /** Template preselected when team members create issues for this team. */
  defaultIssueTemplateForMembersId?: string;
  /** Template preselected when people outside the team create issues for it. */
  defaultIssueTemplateForNonMembersId?: string;
  /** Template preselected when creating projects for this team. */
  defaultProjectTemplateId?: string;
  issueSharingEnabled?: boolean;
  issueSharingPermission?: "allMembers" | "teamMembers" | "owners";
  slackChannelId?: string;
  slackChannelName?: string;
  slackNotifications: Record<string, boolean>;
  prAutomations: Record<string, string>;
  autoCloseParents: boolean;
  autoCloseSubIssues: boolean;
  autoCloseStale: boolean;
  staleMonths: number;
  staleStatusId?: UUID;
  autoArchiveMonths: number;
  progressOrder: "first" | "last" | "noAction";
  releaseAutomations: TeamAutomationRule[];
  triageEnabled: boolean;
  /** Team default display options per issue view (all / active / backlog / board). */
  issueViewDefaults?: Record<string, Record<string, unknown>>;
  /** Shared Insights configuration per issue view ("Set default for everyone"; admins and team owners). */
  issueViewInsights?: Record<string, Record<string, unknown>>;
  triageRequirePriority: boolean;
  /** "none" | "notify" | "assign" or the earlier "creator" | "teamOwner" | "responsibility". */
  triageAction: string;
  /** Members the triage responsibility notifies or assigns. */
  triageActionUserIds?: string[];
  triageRules: TeamAutomationRule[];
  agentSkills: TeamAgentSkill[];
  agentConnectors?: TeamAgentConnector[];
  projectUpdatePrompt: string;
  /** Additional guidance for agents working in this team (Team settings › Agents); wins over workspace and parent team guidance. */
  agentGuidance?: string;
  resolvedThreadSummaries: boolean;
  showInitiatives: boolean;
  inheritIssueEstimation: boolean;
  inheritWorkflowStatuses: boolean;
  inheritProjectStatuses: boolean;
  inheritCycles: boolean;
  parentTeamId?: UUID;
}
export interface TeamSettingsMutationInput extends Partial<
  Omit<TeamSettings, "teamId" | "issueViewDefaults" | "issueViewInsights">
> {
  /** null clears a view's team default. */
  issueViewDefaults?: Record<string, Record<string, unknown> | null>;
  /** null clears a view's shared Insights default. */
  issueViewInsights?: Record<string, Record<string, unknown> | null>;
  identifier?: string;
  applyToSubTeams?: boolean;
}
export interface IssueTemplate {
  id: UUID;
  teamId?: UUID;
  scope?: "workspace" | "team";
  visibilityTeamId?: UUID;
  icon?: string;
  color?: string;
  templateType?: "standard" | "customForm";
  formFields?: TemplateFormField[];
  subIssues?: TemplateSubIssue[];
  name: string;
  title?: string;
  description?: string;
  body?: string;
  stateId?: UUID;
  priority: number;
  assigneeId?: UUID;
  projectId?: UUID;
  labelIds: UUID[];
  creator: User;
  createdAt: string;
  updatedAt: string;
}
export type IssueTemplateMutationInput = Partial<
  Pick<
    IssueTemplate,
    | "teamId"
    | "visibilityTeamId"
    | "icon"
    | "color"
    | "templateType"
    | "formFields"
    | "subIssues"
    | "name"
    | "title"
    | "description"
    | "body"
    | "stateId"
    | "priority"
    | "assigneeId"
    | "projectId"
    | "labelIds"
  >
>;
export type SavedViewResource =
  "issues" | "projects" | "initiativeProjects" | "pulse";

export type DashboardWidgetType =
  | "insight"
  | "issue_count"
  | "status_breakdown"
  | "assignee_workload"
  | "cycle_progress"
  | "project_progress"
  | "sla_health"
  | "throughput";
export interface DashboardWidget {
  id: string;
  type: DashboardWidgetType;
  title: string;
  description?: string;
  position: number;
  width: 1 | 2;
  config: DashboardInsightConfig & Record<string, unknown>;
}
export interface DashboardInsightConfig {
  display?: "chart" | "table" | "metric";
  measure?:
    "issue_count" | "estimate" | "cycle_time" | "lead_time" | "sla_breaches";
  aggregation?: "count" | "sum" | "average" | "minimum" | "maximum";
  slice?:
    | "none"
    | "status"
    | "team"
    | "assignee"
    | "label"
    | "project"
    | "cycle"
    | "priority"
    | "created_at"
    | "completed_at";
  segment?: "none" | "status" | "team" | "assignee" | "project" | "priority";
  dateAggregation?: "day" | "week" | "month" | "quarter" | "year";
  teamIds?: string[];
  stateIds?: string[];
  assigneeIds?: string[];
  labelIds?: string[];
  sinceDays?: number;
}
export interface Dashboard {
  id: string;
  name: string;
  description?: string;
  ownerId: string;
  visibility: "workspace" | "team" | "private";
  teamIds: string[];
  filters?: {
    teamIds?: string[];
    stateIds?: string[];
    assigneeIds?: string[];
    labelIds?: string[];
  };
  hideFilters?: boolean;
  widgets: DashboardWidget[];
  subscriberIds: string[];
  shareToken?: string;
  sharedAt?: string;
  createdAt: string;
  updatedAt: string;
}
export interface DashboardWidgetResult {
  widget: DashboardWidget;
  value: unknown;
}
export interface WorkspacePost {
  id: string;
  title?: string;
  body: string;
  creatorId: string;
  teamIds: string[];
  projectId?: string;
  initiativeId?: string;
  subscriberIds: string[];
  createdAt: string;
  updatedAt: string;
  archivedAt?: string;
}
export interface FeedItem {
  id: string;
  type: string;
  actorId: string;
  resourceType: string;
  resourceId: string;
  teamIds: string[];
  title: string;
  body?: string;
  metadata?: Record<string, string>;
  createdAt: string;
}
export interface Meeting {
  id: string;
  title: string;
  description?: string;
  organizerId: string;
  attendeeIds: string[];
  teamIds: string[];
  projectIds: string[];
  issueIds: string[];
  startsAt: string;
  durationMinutes: number;
  url?: string;
  notes?: string;
  transcript?: string;
  subscriberIds: string[];
  createdAt: string;
  updatedAt: string;
}
export interface CursorPage<T> {
  items: T[];
  nextCursor?: string;
  hasMore: boolean;
  total: number;
}
/** A server-backed page of issues. Filters are encoded as a JSON query AST. */
export interface IssueQueryPage extends CursorPage<Issue> {
  viewerActivity?: Record<string, string>
  statusIntervals?: Record<string, { stateId: string; stateType?: string; enteredAt: string; exitedAt?: string }[]>
  /** Nested queries: the matching sub-issues (all levels) of the page's items, in the page's order. */
  descendants?: Issue[]
  descendantsTruncated?: boolean
}
export interface SemanticSearchFacet {
  key: string;
  value: string;
  label: string;
  count: number;
}
export interface SemanticSearchResult extends SearchResult {
  semanticScore: number;
  matchedTerms: string[];
}
export interface SemanticSearchResponse {
  results: SemanticSearchResult[];
  facets: Record<string, SemanticSearchFacet[]>;
  nextCursor: string;
  hasMore: boolean;
  total: number;
}
export interface FilterSuggestion {
  field: string;
  value: string;
  label: string;
  count: number;
}
export interface SavedView {
  id: UUID;
  slugId?: string;
  name: string;
  description: string;
  icon?: string;
  color?: string;
  resource?: SavedViewResource;
  scope: "personal" | "team" | "workspace";
  projectId?: UUID;
  teamId?: UUID;
  ownerId?: UUID;
  favorite?: boolean;
  subscribed?: boolean;
  shareToken?: string;
  sharedAt?: string;
  view: "active" | "backlog" | "all";
  filters: unknown[];
  display: Record<string, unknown>;
  insights?: Record<string, unknown>;
  createdAt: string;
  updatedAt: string;
}
export interface SavedViewMutationInput {
  name?: string;
  description?: string;
  icon?: string;
  color?: string;
  resource?: SavedViewResource;
  scope?: "personal" | "team" | "workspace";
  projectId?: string;
  teamId?: string;
  ownerId?: string;
  favorite?: boolean;
  subscribed?: boolean;
  view?: "active" | "backlog" | "all";
  filters?: unknown[];
  display?: Record<string, unknown>;
  insights?: Record<string, unknown>;
}
export type FilterField =
  "status" | "priority" | "assignee" | "label" | "project";
export interface FilterCondition {
  id: string;
  field: FilterField;
  operator: "is" | "isNot";
  value: string;
}

export interface IssueUpdateInput {
  addedLabelIds?: string[];
  removedLabelIds?: string[];
  clearLabels?: true;
  addedSubscriberIds?: string[];
  removedSubscriberIds?: string[];
  clearSubscribers?: true;
  delegateId?: UUID;
  expectedVersion?: number;
  title?: string;
  description?: string;
  descriptionState?: string;
  descriptionData?: Record<string, unknown>;
  contentState?: string;
  teamId?: string;
  stateId?: string;
  priority?: number;
  estimate?: number;
  assigneeId?: string;
  documentUpdateIds?: string[];
  expectedDocumentVersion?: number;
  projectId?: string;
  projectMilestoneId?: string;
  cycleId?: string;
  dueDate?: string;
  labelIds?: string[];
  subscriberIds?: string[];
  archived?: boolean;
  /** "" stops recurring (dueDate stays). Sent with dueDate as the first due date. */
  recurrence?: string;
  /** Legacy alias of the first due date (YYYY-MM-DD or RFC3339); prefer dueDate. */
  nextOccurrenceAt?: string;
  icon?: string;
  /** RFC3339 time, or "" to clear. */
  snoozedUntil?: string;
  parentId?: string;
  sortOrder?: number;
}

export type SearchResourceType =
  | "issue"
  | "project"
  | "initiative"
  | "document"
  | "member"
  | "customer"
  | "release"
  | "view";
export interface SearchResult {
  url?: string;
  slugId?: string;
  state?: WorkflowState;
  projectStatus?: ProjectStatus;
  statusType?: string;
  statusName?: string;
  createdAt?: string;
  id: UUID;
  type: SearchResourceType;
  title: string;
  subtitle?: string;
  identifier?: string;
  parentId?: UUID;
  parentType?: "project" | "initiative";
  email?: string;
  icon?: string;
  color?: string;
  score: number;
  updatedAt?: string;
}
export interface SearchHistoryEntry {
  query: string;
  useCount: number;
  lastUsedAt: string;
}
export interface AgentChatMessage {
  role: "user" | "assistant";
  content: string;
}
export interface AgentMessage extends AgentChatMessage {
  id: UUID;
  parts?: AgentMessagePart[];
  /** Resources @-mentioned in a user message, in order. */
  mentions?: { type: 'issue' | 'project' | 'document' | 'initiative' | 'user'; id: UUID; label: string }[];
  /** Files sent with a user message. */
  attachments?: AgentMessageAttachment[];
  durationMs?: number;
  /** The owner's rating of an assistant reply (thumbs up / down, with an optional note). */
  feedback?: AgentFeedback;
  /** The question part a user message answered by picking an option (shown on the question, not as a bubble). */
  answerTo?: UUID;
  createdAt: string;
  /** "streaming" while the reply is still being written on the server (its parts so far, waiting approvals included). */
  status?: "streaming";
  /**
   * How a finished assistant reply's run ended (api/cmd/server/agent_reply_outcome.go). Replies saved before
   * outcomes were recorded have none: their error part tells a failed, stopped or interrupted one.
   */
  outcome?: AgentReplyOutcome;
  /** When a streaming reply was last saved. */
  updatedAt?: string;
}
/** How an assistant reply's run ended: saving the reply does not make it a success. */
export interface AgentReplyOutcome {
  status: "completed" | "failed" | "interrupted" | "canceled";
  /** Machine-readable cause, e.g. "provider_error", "output_limit", "user_stop", "worker_lost"; on a completed reply "no_reply_text" (the work ran, no written answer) or "empty_response" (nothing came back; shown as nothing). */
  reason?: string;
}
/** A rating and/or note about agent output (the reference app's "This was helpful" / "Leave feedback…"). */
export interface AgentFeedback {
  rating?: "positive" | "negative";
  comment?: string;
  updatedAt: string;
}
export interface AgentMessagePart {
	 elicitation?: import('@/components/agent/agent-elicitation').ElicitationPrompt;
  id: UUID;
  type:
    | "text"
    | "reasoning"
    | "change"
    | "toolCall"
    | "error"
    | "event"
    | "widget"
    | "elicitation"
    | "context"
    | "step"
    | "question";
  /** Step title from report_progress ("Reviewing project activity"). */
  title?: string;
  text?: string;
  status?: "pending" | "running" | "completed" | "error";
  toolCall?: AgentToolCall;
  /** A choice the agent stopped on (ask_user): `text` is the question; answered by the next message. */
  question?: AgentQuestion;
}
/** The reference app's select elicitation: options shown as pills; `selected` is the picked value, `answer` free text instead. */
export interface AgentQuestion {
  options: { label: string; value: string }[];
  allowFreeText: boolean;
  selected?: string;
  answer?: string;
  /** Set when the question asks to approve actions the agent held back (bulk deletes, an update it wrote). */
  approval?: AgentApproval;
}
/** Tool calls waiting for the user's approval, with what they would change. */
export interface AgentApproval {
  kind: "delete" | "publish" | "connector";
  targets?: AgentApprovalTarget[];
  body?: string;
  health?: string;
  parent?: AgentApprovalTarget;
  decision?: "approved" | "rejected";
}
export interface AgentApprovalTarget {
  kind: string;
  id: string;
  label: string;
  title?: string;
  href?: string;
  subIssues?: number;
  /** Other linked items the delete touches, by kind. */
  affected?: Record<string, number>;
  /** The delete has no trash (customers, loops, views…), so it cannot be undone. */
  permanent?: boolean;
}
export interface AgentToolCall {
  id: UUID;
  name: string;
  /** Server-provided row title ("Updated workflow definition draft", "Created automation"). */
  title?: string;
  /** An external connector tool's connector (display name) and its own tool name; `name` is only an opaque id. */
  connector?: string;
  remoteTool?: string;
  arguments?: Record<string, unknown>;
  result?: unknown;
  status: "pending" | "running" | "completed" | "error";
  error?: string;
  approvalId?: string;
  /** What a successful Flow write did: drives the reply's result card and its Undo / Restore. */
  change?: AgentChange;
}
/** One agent write: the entity it touched and, for an update, the previous and new values of the fields it changed. */
export interface AgentChange {
  action: "created" | "updated" | "deleted";
  entityType: string;
  entityId?: string;
  parentId?: string;
  label?: string;
  /** App path of the entity, so the card links before the client has loaded a new record. */
  url?: string;
  fields?: string[];
  before?: Record<string, unknown>;
  after?: Record<string, unknown>;
  undoable: boolean;
  /** "undone" after Undo (the card then offers Restore). */
  state?: "" | "undone";
  note?: string;
  /** Fields the last Undo / Restore left alone because they changed after the agent's edit. */
  skipped?: string[];
  updatedAt?: string;
}
export interface AgentSession {
  outcomes?: Record<string, string>;
  conflictReasons?: Record<string, string>;
  id: UUID;
  slugId: string;
  userId: UUID;
  title: string;
  favorite: boolean;
  location: "page" | "toolbar";
  issueIds: UUID[];
  /** Loops the conversation is building (loop builder sessions). */
  loopIds?: UUID[];
  /** Projects attached as context (sent by the server; used to label draft cards). */
  projectIds?: UUID[];
  /** Initiatives attached as context (the initiative page a chat opened on, or @-mentions). */
  initiativeIds?: UUID[];
  /** Documents attached as context (the document a chat opened on, or @-mentions). */
  documentIds?: UUID[];
  skillIds: UUID[];
  messages: AgentMessage[];
  /** Notes left about the whole conversation from the chat menu's "Leave feedback…". */
  feedback?: AgentFeedback[];
  createdAt: string;
  updatedAt: string;
  /** When the owner last saw the chat; it is unread while `updatedAt` is later. Missing on chats from before read tracking. */
  lastReadAt?: string;
  /** The chat platform of a conversation started with the workspace's Lark or Feishu bot (a direct message or a group mention). */
  origin?: "lark" | "feishu";
  /** The group's name, for a conversation started by mentioning the bot in a group. */
  originChat?: string;
  /**
   * Set by lists and the bootstrap on a summary sent without its messages: `messages` is empty and is not the
   * conversation, which is read with GET /api/agent/sessions/{id}. A summary never replaces a copy that has them.
   */
  messagesOmitted?: boolean;
  /** Client only: `messages` is an older full copy (a newer summary arrived); the conversation must be read again. */
  needsDetailRefresh?: boolean;
}
export interface PersonalAgentSkill {
  id: UUID;
  userId: UUID;
  name: string;
  instructions: string;
  createdAt: string;
  updatedAt: string;
}
export interface AgentStatus {
  enabled: boolean;
  model: string;
  protocol?:
    "openai-responses" | "anthropic-messages" | "openai-chat-completions";
  toolsEnabled?: boolean;
  writeTools?: boolean;
}
export interface AgentChatResponse {
  message: string;
  model: string;
}
export interface RecentResource {
  resourceType: SearchResourceType;
  resourceId: UUID;
  lastViewedAt: string;
}
export interface SearchResponse {
  results: SearchResult[];
  history: SearchHistoryEntry[];
  recent: RecentResource[];
}
export interface Presence {
  clientId: string;
  user: User;
  issueId?: UUID;
  documentId?: UUID;
  route?: string;
  lastSeenAt: string;
}
export interface RealtimeEvent {
  id: string;
  type: string;
  aggregateId?: UUID;
  actorId?: UUID;
  clientId?: string;
  payload?: {
    presence?: Presence[];
    issue?: Issue;
    changes?: IssueUpdateInput;
    /** Post-mutation snapshot for incremental cache updates. */
    entity?: unknown;
    deleted?: boolean;
    /** Issues the event affects (batch updates, permission changes, an issue deleted with its sub-issues). */
    issueIds?: string[];
    /** Issues the viewer must drop (hidden by a permission change or batch move). */
    removedIssueIds?: string[];
    commentActionsChanged?: boolean;
    /** The server finished updating this project's progress history. */
    progressHistory?: boolean;
    transactions?: SyncTransaction[];
    schema?: number;
    transaction?: unknown;
    next?: string;
    head?: string;
    authzEpoch?: string;
    hasMore?: boolean;
    resyncRequired?: boolean;
    /** Projected issues of a small batch update. */
    issues?: Issue[];
  };
  createdAt: string;
}

/* Pulse feed (contract items 1–6). */
export type PulseFeedView = "following" | "popular" | "all" | "created";
export type PulseReasonType =
  | "author"
  | "mentioned"
  | "initiativeOwner"
  | "initiativeProjectMember"
  | "projectMember"
  | "subscribed"
  | "teamProjectUpdates";
export interface PulseReason {
  type: PulseReasonType;
  sourceIds?: string[];
  /** Contract name; the server sends `sourceNames`. Both are read. */
  names?: string[];
  sourceNames?: string[];
  /** teamProjectUpdates followed through an initiative's project updates subscription. */
  initiativeIds?: string[];
  initiativeNames?: string[];
}
export interface PulseSource {
  id: UUID;
  name: string;
  icon?: string;
  color?: string;
  url: string;
}
/** A diff endpoint value: the server may send a plain string/number or a named record. */
export type PulseDiffValue =
  | string
  | number
  | null
  | { id?: string; name?: string; color?: string; type?: string; value?: string | number; avatarUrl?: string };
export interface PulseDiffChange {
  from?: PulseDiffValue;
  to?: PulseDiffValue;
  fromId?: string;
  toId?: string;
}
export interface PulseDiffMilestone {
  id?: string;
  name: string;
  from?: number;
  to?: number;
  completed?: boolean;
  /** Created since the previous update. */
  added?: boolean;
  targetDate?: string;
}
export interface PulseDiff {
  status?: PulseDiffChange;
  priority?: PulseDiffChange;
  lead?: PulseDiffChange;
  owner?: PulseDiffChange;
  startDate?: PulseDiffChange;
  targetDate?: PulseDiffChange;
  progressSince?: { date: string; from: number; to: number };
  milestones?: PulseDiffMilestone[];
  projects?: { added?: PulseDiffValue[]; removed?: PulseDiffValue[] };
  initiatives?: { added?: PulseDiffValue[]; removed?: PulseDiffValue[] };
}
export type PulseItem =
  | { id: string; kind: "project"; update: ProjectUpdate; source: PulseSource; reasons: PulseReason[]; diff?: PulseDiff; subscribed: boolean; createdAt?: string }
  | { id: string; kind: "initiative"; update: InitiativeUpdate; source: PulseSource; reasons: PulseReason[]; diff?: PulseDiff; subscribed: boolean; createdAt?: string;
      /** Subscribed to every project update of this initiative's projects (when the feed sends it). */
      projectUpdatesSubscribed?: boolean };
export interface PulseFeedPage {
  items: PulseItem[];
  nextCursor?: string;
  unreadCount: number;
  lastSeenAt?: string;
}
export interface PulseUnread {
  count: number;
  latestAt?: string;
}
export type PulseSubscriptionType = "project" | "initiative" | "team";
export interface PulseSummaryItem {
  updateId: UUID;
  sourceId?: UUID;
  sourceName: string;
  health: Project["health"];
  summary: string;
}
export interface PulseSummarySection {
  kind: "project" | "initiative";
  items: PulseSummaryItem[];
}
export interface PulseSummary {
  title: string;
  generatedAt: string;
  sections: PulseSummarySection[];
  text: string;
  ai: boolean;
}
export interface PulseCapabilities {
  aiSummaries: boolean;
  audio: boolean;
}

export type * from "./coding-sessions";
