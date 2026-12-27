import { isWorkspaceLabel, labelResourceType } from "./labels";
import { findBySlugRef } from "./resource-slug";
import type {
  BootstrapData,
  CodeReview,
  Cycle,
  Initiative,
  Issue,
  IssueLabel,
  Loop,
  Project,
  SavedView,
  User,
} from "@/types/flow";

export type MyIssuesRouteView =
  "assigned" | "created" | "subscribed" | "activity" | "shared";
export type ProjectRouteTab = "overview" | "activity" | "issues" | "requests" | "new";
export type TeamIssuesRouteView = "active" | "backlog" | "all";
export type ViewsResource = "issues" | "projects";
export type InitiativesRouteView = "active" | "planned" | "all";
export type InitiativeRouteTab =
  "overview" | "activity" | "projects" | "new" | "view";
export type ReleasePipelineTab = "releases" | "changelog" | "archive" | "deleted";
export type ReleaseRouteTab = "issues" | "release-notes";
export type PulseRouteView = "following" | "popular" | "all";
export type ReviewRouteTab = "overview" | "review" | "changes";
/** The workspace Loops page's views: the viewer's loops, or every loop. */
export type LoopsRouteView = "mine" | "all";
const LOOPS_VIEW_SEGMENTS = new Map<string, LoopsRouteView>([["my-loops", "mine"], ["all", "all"]]);
export type InboxRouteTab = "priority" | "other";
export type WorkspaceSecondaryRouteKind =
  | "diary"
  | "meeting"
  | "meetings"
  | "automations"
  | "automation-new"
  | "automation-detail"
  | "automation-runs"
  | "team-board"
  | "team-triage"
  | "team-updates"
  | "team-update"
  | "team-resources"
  | "team-links"
  | "release-note"
  | "label";
export type TeamArchiveTab =
  | "issues"
  | "projects"
  | "cycles"
  | "recently-deleted"
  | "recently-deleted-projects"
  | "recently-deleted-initiatives"
  | "recently-deleted-documents"
  | "recently-deleted-releases";
/** Sub-pages of account notification settings. */
export type NotificationSettingsView = "desktop" | "mobile" | "email" | "slack" | "chat" | "priority-filter";
export type SettingsPageId =
  | "preferences"
  | "shortcuts"
  | "profile"
  | "notifications"
  | "code-and-reviews"
  | "account-security"
  | "connections"
  | "agents"
  | "issue-labels"
  | "issue-templates"
  | "sla"
  | "project-labels"
  | "project-templates"
  | "project-statuses"
  | "project-updates"
  | "ai"
  | "ai-agent"
  | "code-intelligence"
  | "triage-intelligence"
  | "ai-summaries"
  | "ai-updates"
  | "installed-agents"
  | "loops"
  | "coding-sessions"
  | "coding-environments"
  | "initiatives"
  | "initiative-labels"
  | "documents"
  | "customer-requests"
  | "releases"
  | "pulse"
  | "asks"
  | "emojis"
  | "integrations"
  | "workspace"
  | "teams"
  | "members"
  | "permissions"
  | "security"
  | "mcps"
  | "authentication"
  | "audit-log"
  | "api"
  | "applications"
  | "usage"
  | "import-export"
  | "workflows"
  | "team";
/** Sub-pages of Settings › Usage & limits, as the reference app routes them. */
export type UsageSettingsView = "analytics" | "spend-limits" | "user-limits" | "loop-limits";
export type TeamSettingsSection =
  | "overview"
  | "general"
  | "hierarchy"
  | "estimates"
  | "security"
  | "members"
  | "notifications"
  | "issue-labels"
  | "project-labels"
  | "templates"
  | "recurring-issues"
  | "statuses"
  | "project-statuses"
  | "workflow"
  | "triage"
  | "cycles"
  | "agents"
  | "agent-connectors"
  | "agent-skills"
  | "default-favorites"
  | "ai-updates"
  | "ai-summaries";

export type AppRoute =
  | { kind: "root" }
  | { kind: "workspace-onboarding" }
  | { kind: "workspace-root"; workspaceSlug: string }
  | { kind: "inbox"; workspaceSlug: string; tab?: InboxRouteTab }
  | { kind: "search"; workspaceSlug: string }
  /** Prefilled create-issue link: `/:ws/new?…` or `/:ws/team/:KEY/new?…`. */
  | { kind: "new-issue"; workspaceSlug: string; teamKey?: string }
  | { kind: "diary"; workspaceSlug: string }
  | { kind: "welcome"; workspaceSlug: string }
  | { kind: "meetings"; workspaceSlug: string }
  | { kind: "meeting"; workspaceSlug: string; meetingId: string }
  | { kind: "automations"; workspaceSlug: string }
  | { kind: "automation-new"; workspaceSlug: string }
  | {
      kind: "automation-detail";
      workspaceSlug: string;
      automationId: string;
      editing?: boolean;
    }
  | {
      kind: "automation-runs";
      workspaceSlug: string;
      automationId: string;
      runId?: string;
    }
  | {
      kind: "pulse";
      workspaceSlug: string;
      view: PulseRouteView;
      viewId?: string;
      /** /pulse/view/new creates a custom feed; /pulse/view/:id/edit edits one. */
      viewMode?: "new" | "edit";
      /** Bare /pulse: redirects to the last used tab (the reference app's feedLastTab). */
      bare?: true;
    }
  | { kind: "my-issues"; workspaceSlug: string; view: MyIssuesRouteView }
  | { kind: "reviews"; workspaceSlug: string; view: "for-you" | "created" }
  | {
      kind: "review";
      workspaceSlug: string;
      reviewSlug: string;
      tab: ReviewRouteTab;
    }
  | {
      kind: "workspace-issues";
      workspaceSlug: string;
      view: TeamIssuesRouteView;
    }
  | {
      kind: "team-issues";
      workspaceSlug: string;
      teamKey: string;
      view: TeamIssuesRouteView;
    }
  | { kind: "team-overview"; workspaceSlug: string; teamKey: string }
  | { kind: "team-board"; workspaceSlug: string; teamKey: string }
  | { kind: "team-triage"; workspaceSlug: string; teamKey: string }
  | { kind: "team-updates"; workspaceSlug: string; teamKey: string }
  | {
      kind: "team-update";
      workspaceSlug: string;
      teamKey: string;
      updateId: string;
    }
  | { kind: "team-resources"; workspaceSlug: string; teamKey: string }
  | { kind: "team-links"; workspaceSlug: string; teamKey: string }
  | { kind: "team-documents"; workspaceSlug: string; teamKey: string }
  | { kind: "team-loops"; workspaceSlug: string; teamKey: string }
  | { kind: "team-members"; workspaceSlug: string; teamKey: string }
  | { kind: "team-cycles"; workspaceSlug: string; teamKey: string }
  | {
      kind: "team-initiatives";
      workspaceSlug: string;
      teamKey: string;
      view: InitiativesRouteView;
    }
  | { kind: "cycle-upcoming"; workspaceSlug: string; teamKey: string }
  | { kind: "cycle"; workspaceSlug: string; teamKey: string; cycleId: string }
  | {
      kind: "workspace-saved-view";
      workspaceSlug: string;
      viewId: string;
      editing?: boolean;
    }
  | {
      kind: "team-saved-view";
      workspaceSlug: string;
      teamKey: string;
      viewId: string;
      editing?: boolean;
    }
  | { kind: "workspace-views"; workspaceSlug: string; resource: ViewsResource }
  | {
      kind: "workspace-views-new";
      workspaceSlug: string;
      resource: ViewsResource;
    }
  | { kind: "workspace-members"; workspaceSlug: string }
  | {
      kind: "member-profile";
      workspaceSlug: string;
      username: string;
      view: "assigned" | "created";
    }
  | { kind: "workspace-customers"; workspaceSlug: string }
  | { kind: "customer"; workspaceSlug: string; customerSlugId: string }
  | { kind: "documents"; workspaceSlug: string }
  | { kind: "analytics"; workspaceSlug: string }
  | {
      kind: "dashboards";
      workspaceSlug: string;
      dashboardId?: string;
      widgetId?: string;
      creating?: boolean;
      teamKey?: string;
    }
  | { kind: "document"; workspaceSlug: string; documentSlugId: string }
  | { kind: "release-note"; workspaceSlug: string; releaseNoteId: string }
  | {
      kind: "label";
      workspaceSlug: string;
      resourceName: string;
      resourceId?: string;
      groupId?: string;
      resourceType: "issue" | "project" | "initiative";
    }
  | { kind: "drafts"; workspaceSlug: string }
  | { kind: "agent"; workspaceSlug: string; chatSlug?: string }
  /** A coding session's page (the reference app's `/diff/<id>`): its code changes and the agent panel. */
  | { kind: "coding-session"; workspaceSlug: string; sessionId: string }
  | { kind: "releases"; workspaceSlug: string }
  | {
      kind: "release-pipeline";
      workspaceSlug: string;
      pipelineSlug: string;
      tab: ReleasePipelineTab;
    }
  | {
      kind: "release";
      workspaceSlug: string;
      pipelineSlug: string;
      releaseSlug: string;
      tab: ReleaseRouteTab;
    }
  | { kind: "asks"; workspaceSlug: string }
  /** `view` is unset on the bare `/loops`, which the app sends to "My loops". */
  | { kind: "loops"; workspaceSlug: string; view?: LoopsRouteView }
  | {
      kind: "loop-editor";
      workspaceSlug: string;
      loopId?: string;
      draftId?: string;
      pendingCreateId?: string;
      /** Set for `/team/<key>/loops/new`: a new loop created from a team's Loops tab. */
      teamKey?: string;
    }
  | { kind: "loop"; workspaceSlug: string; loopId: string }
  | { kind: "loop-run"; workspaceSlug: string; loopId: string; runId?: string }
  | {
      kind: "team-archive";
      workspaceSlug: string;
      teamKey: string;
      tab: TeamArchiveTab;
    }
  | { kind: "workspace-teams"; workspaceSlug: string }
  | { kind: "new-team"; workspaceSlug: string }
  | {
      kind: "settings";
      workspaceSlug: string;
      page: SettingsPageId;
      notificationChannel?: NotificationSettingsView;
      /** Nested personal-security flows (for example API-key creation/detail). */
      apiKeyMode?: "new" | "detail" | "edit";
      /** Dedicated commit-signing-key upload flow. */
      signingKeyMode?: "new";
      apiKeyId?: string;
      teamKey?: string;
      teamSection?: TeamSettingsSection;
      issueTemplateMode?: "new" | "new-form" | "edit";
      issueTemplateId?: string;
      projectTemplateMode?: "new" | "edit";
      projectTemplateId?: string;
      agentSkillMode?: "new" | "edit";
      agentSkillId?: string;
      releasePipelineMode?: "new" | "edit";
      releasePipelineSlug?: string;
      integrationProvider?: IntegrationProvider;
      /** Catalog slug or "enabled" for /settings/integrations/:slug (LS-0338 / LS-0248). */
      integrationSlug?: string;
      /** Jira sync wizard (`/settings/integrations/jira/sync/new|:id/edit`). */
      jiraSyncMode?: "new" | "edit";
      jiraProjectId?: string;
      /** Asks Slack deep settings (`/settings/asks/:integrationId`). */
      asksIntegrationId?: string;
      /** Asks email intake wizard (`/settings/asks/email-intake/new`). */
      asksEmailIntakeMode?: "new" | "edit";
      asksEmailIntakeId?: string;
      identityProviderId?: string;
      applicationId?: string;
      applicationMode?: "detail" | "edit";
      /** Team sub-page, e.g. `templates/issue/new`. */
      teamSubPath?: string;
      /** `/settings/workspace/welcome-message`. */
      workspaceView?: "welcome-message";
      /** Nested personal settings view, e.g. coding tools under Code & reviews. */
      accountView?: "coding-tools";
      /** `/settings/api/keys`: every API key issued in the workspace. */
      apiView?: "keys";
      /** `/settings/usage/analytics|spend-limits[/users|/loops]`. */
      usageView?: UsageSettingsView;
      /** `/settings/api/webhooks/:id` ("new" for a new webhook). */
      webhookId?: string;
    }
  | {
      kind: "team-views";
      workspaceSlug: string;
      teamKey: string;
      resource: ViewsResource;
    }
  | {
      kind: "team-views-new";
      workspaceSlug: string;
      teamKey: string;
      resource: ViewsResource;
    }
  | { kind: "projects"; workspaceSlug: string }
  | { kind: "initiatives"; workspaceSlug: string; view: InitiativesRouteView }
  | {
      kind: "initiative";
      workspaceSlug: string;
      initiativeSlugId: string;
      tab: InitiativeRouteTab;
      updateId?: string;
      viewId?: string;
    }
  | { kind: "team-projects"; workspaceSlug: string; teamKey: string }
  | { kind: "projects-new-view"; workspaceSlug: string }
  | {
      kind: "projects-saved-view";
      workspaceSlug: string;
      viewId: string;
      editing?: boolean;
    }
  | { kind: "team-projects-new-view"; workspaceSlug: string; teamKey: string }
  | {
      kind: "team-projects-saved-view";
      workspaceSlug: string;
      teamKey: string;
      viewId: string;
      editing?: boolean;
    }
  | {
      kind: "project";
      workspaceSlug: string;
      projectSlugId: string;
      tab: ProjectRouteTab;
      updateId?: string;
    }
  | {
      kind: "project-saved-view";
      workspaceSlug: string;
      projectSlugId: string;
      viewId: string;
      editing?: boolean;
    }
  | {
      kind: "issue";
      workspaceSlug: string;
      identifier: string;
      titleSlug?: string;
    }
  | { kind: "not-found"; workspaceSlug?: string };

const MY_ISSUES_VIEWS = new Set<MyIssuesRouteView>([
  "assigned",
  "created",
  "subscribed",
  "activity",
  "shared",
]);
const PROJECT_TABS = new Set<ProjectRouteTab>([
  "overview",
  "activity",
  "issues",
  "requests",
]);
const TEAM_ISSUES_VIEWS = new Set<TeamIssuesRouteView>([
  "active",
  "backlog",
  "all",
]);
const VIEWS_RESOURCES = new Set<ViewsResource>(["issues", "projects"]);
const INITIATIVE_TABS = new Set<InitiativeRouteTab>([
  "overview",
  "activity",
  "projects",
]);
const TEAM_ARCHIVE_TABS = new Set<TeamArchiveTab>([
  "issues",
  "projects",
  "cycles",
  "recently-deleted",
  "recently-deleted-projects",
  "recently-deleted-initiatives",
  "recently-deleted-documents",
  "recently-deleted-releases",
]);

/** `/settings/ai/<segment>` → the page it shows. */
const AI_SUBPAGE_SEGMENTS: Record<string, SettingsPageId> = {
  agent: "ai-agent",
  "code-intelligence": "code-intelligence",
  triage: "triage-intelligence",
  summaries: "ai-summaries",
  updates: "ai-updates",
};
const AI_SUBPAGE_PATHS: Partial<Record<SettingsPageId, string>> = {
  "ai-agent": "ai/agent",
  "code-intelligence": "ai/code-intelligence",
  "triage-intelligence": "ai/triage",
  "ai-summaries": "ai/summaries",
  "ai-updates": "ai/updates",
  "installed-agents": "agents",
};

/**
 * Settings URLs that the reference app uses for pages Flow keeps elsewhere.
 * Returns the canonical settings segments, or undefined when no alias applies.
 */
function settingsAlias(rest: string[]): string[] | undefined {
  const [first, second, third] = rest;
  if (first === "billing" && rest.length === 1) return ["account", "preferences"];
  // The bare settings URL lands on the personal preferences, as in the reference app.
  if (rest.length === 0) return ["account", "preferences"];
  // The bare personal-settings URL lands on the profile, as in the reference app.
  if (first === "account" && rest.length === 1) return ["account", "profile"];
  // coding sessions (track F): `environments` (legacy page, redirects) and `environments/:id|new` (editor).
  if (first === "ai" && second === "coding-sessions")
    return third === "environments" && rest.length <= 4 ? ["coding-environments"] : rest.length === 2 ? ["coding-sessions"] : undefined;
  // Settings › AI & agents sub-pages and the workspace Agents page.
  if (first === "ai" && rest.length === 2 && second && Object.hasOwn(AI_SUBPAGE_SEGMENTS, second))
    return [AI_SUBPAGE_SEGMENTS[second]];
  if (first === "agents" && rest.length === 1) return ["installed-agents"];
  if (first === "skill" && second && second !== "new" && third === "edit" && rest.length === 3)
    return ["skill", second];
  if (first === "labels" && rest.length === 1) return ["issue-labels"];
  if (first === "teams" && second && third === "labels" && rest.length === 3)
    return ["teams", second, "issue-labels"];
  return undefined;
}

/** Routes whose workspace bootstrap is the project-list projection. */
export function isProjectListRoute(route: AppRoute) {
  return route.kind === 'projects'
    || route.kind === 'team-projects'
    || route.kind === 'projects-new-view'
    || route.kind === 'projects-saved-view'
    || route.kind === 'team-projects-new-view'
    || route.kind === 'team-projects-saved-view'
}

export function parseAppRoute(pathname: string, search = "", hash = "", data?: BootstrapData): AppRoute {
  return withUpdateFragment(parsePath(pathname, search), hash, data);
}

export function withUpdateFragment(route: AppRoute, hash: string, data?: BootstrapData | null): AppRoute {
  if (!hash || (route.kind !== "project" && route.kind !== "initiative") ||
      (route.tab !== "overview" && route.tab !== "activity")) return route;
  const prefix = route.kind + "_update_";
  const updateId = hash.startsWith("#update-") ? safeDecode(hash.slice(8)) : hash.startsWith("#" + prefix) ? hash.slice(1) : "";
  if (!updateId) return route;
  const generated = updateId.startsWith(prefix) && /^\d{19}(?:_[0-9a-hjkmnp-tv-z]{10})?$/.test(updateId.slice(prefix.length));
  if (!generated) {
    if (!data || data.workspace.urlKey !== route.workspaceSlug) return route;
    const updates = route.kind === "project"
      ? data.projectUpdates[findBySlugRef(data.projects, route.projectSlugId)?.id ?? ""]
      : data.initiativeUpdates[findBySlugRef(data.initiatives, route.initiativeSlugId)?.id ?? ""];
    if (!updates?.some(item => item.id === updateId)) return route;
  }
  return { ...route, tab: "activity", updateId };
}

function parsePath(pathname: string, search: string): AppRoute {
  const segments = pathname
    .split("/")
    .filter(Boolean)
    // A malformed percent escape should resolve to a not-found route rather
    // than throwing during the initial render and leaving the shell blank.
    .map((segment) => safeDecode(segment));
  if (!segments.length) return { kind: "root" };
  if (segments.length === 1 && segments[0] === "join")
    return { kind: "workspace-onboarding" };
  const [workspaceSlug, section, third, fourth, fifth, sixth] = segments;
  if (!section) return { kind: "workspace-root", workspaceSlug };
  if (section === "settings") {
    const alias = settingsAlias(segments.slice(2));
    if (alias)
      return parseAppRoute(
        `/${[workspaceSlug, "settings", ...alias].map(encode).join("/")}`,
        search,
      );
  }
  if (section === "settings" && third === "account" && fourth === "code-and-reviews" && fifth === "coding-tools" && segments.length === 5)
    return { kind: "settings", workspaceSlug, page: "code-and-reviews", accountView: "coding-tools" };
  if (section === "settings" && third === "workspace" && fourth === "welcome-message" && segments.length === 4)
    return { kind: "settings", workspaceSlug, page: "workspace", workspaceView: "welcome-message" };
  if (section === "settings" && third === "usage" && fourth === "analytics" && segments.length === 4)
    return { kind: "settings", workspaceSlug, page: "usage", usageView: "analytics" };
  if (section === "settings" && third === "usage" && fourth === "spend-limits" && segments.length === 4)
    return { kind: "settings", workspaceSlug, page: "usage", usageView: "spend-limits" };
  if (section === "settings" && third === "usage" && fourth === "spend-limits" && (fifth === "users" || fifth === "loops") && segments.length === 5)
    return { kind: "settings", workspaceSlug, page: "usage", usageView: fifth === "users" ? "user-limits" : "loop-limits" };
  if (section === "settings" && third === "api" && fourth === "keys" && segments.length === 4)
    return { kind: "settings", workspaceSlug, page: "api", apiView: "keys" };
  if (
    section === "settings" &&
    third === "api" &&
    fourth === "webhooks" &&
    fifth &&
    (segments.length === 5 || (segments.length === 6 && sixth === "edit" && fifth !== "new"))
  )
    return { kind: "settings", workspaceSlug, page: "api", webhookId: fifth };
  // The reference app: OAuth application developer pages live under Settings › API: /settings/api/applications/new,
  // /settings/api/applications/<id> and /settings/api/applications/<id>/edit.
  if (section === "settings" && third === "api" && fourth === "applications" && fifth === "new" && segments.length === 5)
    return { kind: "settings", workspaceSlug, page: "api", applicationId: "new", applicationMode: "edit" };
  if (section === "settings" && third === "api" && fourth === "applications" && fifth && (segments.length === 5 || (segments.length === 6 && sixth === "edit")))
    return { kind: "settings", workspaceSlug, page: "api", applicationId: fifth, applicationMode: segments.length === 6 ? "edit" : "detail" };
  if (section === "new" && segments.length === 2)
    return { kind: "new-issue", workspaceSlug };
  if (section === "team" && third && fourth === "new" && segments.length === 4)
    return { kind: "new-issue", workspaceSlug, teamKey: third };
  if (section === "inbox" && segments.length === 2)
    return { kind: "inbox", workspaceSlug };
  if (section === "inbox" && (third === "priority" || third === "other") && segments.length === 3)
    return { kind: "inbox", workspaceSlug, tab: third };
  if (section === "search" && segments.length === 2)
    return { kind: "search", workspaceSlug };
  if (section === "diary" && segments.length === 2)
    return { kind: "diary", workspaceSlug };
  if (section === "welcome" && segments.length === 2)
    return { kind: "welcome", workspaceSlug };
  if (section === "meetings" && segments.length === 2)
    return { kind: "meetings", workspaceSlug };
  if (section === "meeting" && third && segments.length === 3)
    return { kind: "meeting", workspaceSlug, meetingId: third };
  if (section === "automations" && segments.length === 2)
    return { kind: "automations", workspaceSlug };
  if (section === "automations" && third === "new" && segments.length === 3)
    return { kind: "automation-new", workspaceSlug };
  if (section === "automation" && third && fourth === "edit" && segments.length === 4)
    return { kind: "automation-detail", workspaceSlug, automationId: third, editing: true };
  if (section === "automation" && third && fourth === "runs" && segments.length === 4)
    return { kind: "automation-runs", workspaceSlug, automationId: third };
  if (section === "automation" && third && fourth === "run" && fifth && segments.length === 5)
    return { kind: "automation-runs", workspaceSlug, automationId: third, runId: fifth };
  if (section === "automation" && third && segments.length === 3)
    return { kind: "automation-detail", workspaceSlug, automationId: third };
  if (section === "pulse" && !third)
    return { kind: "pulse", workspaceSlug, view: "following", bare: true };
  if (
    section === "pulse" &&
    (third === "following" || third === "popular" || third === "all") &&
    segments.length === 3
  )
    return { kind: "pulse", workspaceSlug, view: third };
  if (section === "pulse" && third === "view" && fourth === "new" && segments.length === 4)
    return { kind: "pulse", workspaceSlug, view: "all", viewMode: "new" };
  if (
    section === "pulse" &&
    third === "view" &&
    fourth &&
    segments.length === 4
  )
    return { kind: "pulse", workspaceSlug, view: "all", viewId: fourth };
  if (section === "pulse" && third === "view" && fourth && segments[4] === "edit" && segments.length === 5)
    return { kind: "pulse", workspaceSlug, view: "all", viewId: fourth, viewMode: "edit" };
  if (section === "my-issues" && !third)
    return { kind: "my-issues", workspaceSlug, view: "assigned" };
  if (
    section === "my-issues" &&
    MY_ISSUES_VIEWS.has(third as MyIssuesRouteView) &&
    segments.length === 3
  )
    return {
      kind: "my-issues",
      workspaceSlug,
      view: third as MyIssuesRouteView,
    };
  if (section === "reviews" && segments.length === 2)
    return { kind: "reviews", workspaceSlug, view: "for-you" };
  if (section === "reviews" && third === "created" && segments.length === 3)
    return { kind: "reviews", workspaceSlug, view: "created" };
  if (section === "review" && third && segments.length === 3)
    return {
      kind: "review",
      workspaceSlug,
      reviewSlug: third,
      tab: "overview",
    };
  if (
    section === "review" &&
    third &&
    (fourth === "review" || fourth === "changes") &&
    segments.length === 4
  )
    return { kind: "review", workspaceSlug, reviewSlug: third, tab: fourth };
  if (section === "issues" && !third)
    return { kind: "workspace-issues", workspaceSlug, view: "all" };
  if (
    section === "issues" &&
    TEAM_ISSUES_VIEWS.has(third as TeamIssuesRouteView) &&
    segments.length === 3
  )
    return {
      kind: "workspace-issues",
      workspaceSlug,
      view: third as TeamIssuesRouteView,
    };
  if (section === "members" && segments.length === 2)
    return { kind: "workspace-members", workspaceSlug };
  if (
    section === "profiles" &&
    third &&
    (segments.length === 3 || (fourth === "created" && segments.length === 4))
  )
    return {
      kind: "member-profile",
      workspaceSlug,
      username: third,
      view: fourth === "created" ? "created" : "assigned",
    };
  if (section === "customers" && segments.length === 2)
    return { kind: "workspace-customers", workspaceSlug };
  if (section === "customer" && third && segments.length === 3)
    return { kind: "customer", workspaceSlug, customerSlugId: third };
  if (section === "documents" && segments.length === 2)
    return { kind: "documents", workspaceSlug };
  if (section === "analytics" && segments.length === 2)
    return { kind: "analytics", workspaceSlug };
  if (section === "dashboards" && segments.length === 2)
    return { kind: "dashboards", workspaceSlug };
  if (section === "dashboards" && third === "new" && segments.length === 3)
    return { kind: "dashboards", workspaceSlug, creating: true };
  if (
    section === "dashboard" &&
    third &&
    fourth === "widget" &&
    fifth &&
    segments.length === 5
  )
    return {
      kind: "dashboards",
      workspaceSlug,
      dashboardId: third,
      widgetId: fifth,
    };
  if (section === "dashboard" && third && segments.length === 3)
    return { kind: "dashboards", workspaceSlug, dashboardId: third };
  if (
    section === "team" &&
    third &&
    fourth === "dashboards" &&
    fifth === "new" &&
    segments.length === 5
  )
    return {
      kind: "dashboards",
      workspaceSlug,
      teamKey: third,
      creating: true,
    };
  if (
    section === "team" &&
    third &&
    fourth === "dashboards" &&
    segments.length === 4
  )
    return { kind: "dashboards", workspaceSlug, teamKey: third };
  if (section === "document" && third && segments.length === 3)
    return { kind: "document", workspaceSlug, documentSlugId: third };
  if (section === "release-note" && third && segments.length === 3)
    return { kind: "release-note", workspaceSlug, releaseNoteId: third };
  // Dot segments need a prefix to survive browser path normalization.
  const dotLabel = third === "name" && (fourth === "~." || fourth === "~..");
  if ((section === "issue-label" || section === "project-label" || section === "initiative-label") && third &&
      (segments.length === 3 || (segments.length === 4 && (dotLabel || ((third === "id" || third === "group") && fourth)))))
    return {
      kind: "label",
      workspaceSlug,
      resourceName: dotLabel ? fourth.slice(1) : third,
      ...(fourth && !dotLabel ? third === "group" ? { groupId: fourth } : { resourceId: fourth } : {}),
      resourceType: section === "issue-label" ? "issue" : section === "project-label" ? "project" : "initiative",
    };
  if (section === "drafts" && segments.length === 2)
    return { kind: "drafts", workspaceSlug };
  if (section === "agent" && segments.length <= 3)
    return { kind: "agent", workspaceSlug, chatSlug: third };
  if (section === "diff" && third && segments.length === 3)
    return { kind: "coding-session", workspaceSlug, sessionId: third };
  if (section === "release-pipelines" && segments.length === 2)
    return { kind: "releases", workspaceSlug };
  if (
    section === "pipeline" &&
    third &&
    (fourth === "releases" || fourth === "changelog") &&
    segments.length === 4
  )
    return {
      kind: "release-pipeline",
      workspaceSlug,
      pipelineSlug: third,
      tab: fourth,
    };
  if (
    section === "pipeline" &&
    third &&
    fourth === "releases" &&
    fifth === "archived" &&
    segments.length === 5
  )
    return {
      kind: "release-pipeline",
      workspaceSlug,
      pipelineSlug: third,
      tab: "archive",
    };
  if (
    section === "pipeline" &&
    third &&
    fourth === "releases" &&
    fifth === "deleted" &&
    segments.length === 5
  )
    return {
      kind: "release-pipeline",
      workspaceSlug,
      pipelineSlug: third,
      tab: "deleted",
    };
  if (
    section === "pipeline" &&
    third &&
    fourth === "release" &&
    fifth &&
    (sixth === "issues" || sixth === "release-notes") &&
    segments.length === 6
  )
    return {
      kind: "release",
      workspaceSlug,
      pipelineSlug: third,
      releaseSlug: fifth,
      tab: sixth,
    };
  if (section === "asks" && segments.length === 2)
    return { kind: "asks", workspaceSlug };
  // `/loops` opens "My loops" (`/loops/my-loops`); `/loops/all` lists every loop.
  if (section === "loops" && !third && segments.length === 2)
    return { kind: "loops", workspaceSlug };
  const loopsView = section === "loops" && third ? LOOPS_VIEW_SEGMENTS.get(third) : undefined;
  if (loopsView && segments.length === 3)
    return { kind: "loops", workspaceSlug, view: loopsView };
  if (section === "loops" && third === "new" && segments.length === 3) {
    const params = new URLSearchParams(search);
    const draftId = params.get("draftId") || undefined;
    const pendingCreateId = params.get("pendingCreate") || undefined;
    return draftId
      ? { kind: "loop-editor", workspaceSlug, draftId }
      : pendingCreateId
        ? { kind: "loop-editor", workspaceSlug, pendingCreateId }
      : { kind: "loop-editor", workspaceSlug };
  }
  // Legacy `/loops/<id>` links open the loop page.
  if (section === "loops" && third && segments.length === 3)
    return { kind: "loop", workspaceSlug, loopId: third };
  if (section === "loop" && third && segments.length === 3)
    return { kind: "loop", workspaceSlug, loopId: third };
  if (section === "loop" && third && fourth === "edit" && segments.length === 4)
    return { kind: "loop-editor", workspaceSlug, loopId: third };
  if (section === "loop" && third && fourth === "runs" && segments.length === 4)
    return { kind: "loop-run", workspaceSlug, loopId: third };
  if (section === "loop" && third && fourth === "run" && fifth && segments.length === 5)
    return { kind: "loop-run", workspaceSlug, loopId: third, runId: fifth };
  if (section === "teams" && segments.length === 2)
    return { kind: "workspace-teams", workspaceSlug };
  if (section === "settings" && third === "new-team" && segments.length === 3)
    return { kind: "new-team", workspaceSlug };
  if (
    section === "settings" &&
    third === "account" &&
    fourth === "security" &&
    fifth === "commit-signing-key" &&
    segments.length === 5
  )
    return {
      kind: "settings",
      workspaceSlug,
      page: "account-security",
      signingKeyMode: "new",
    };
  if (
    section === "settings" &&
    third === "account" &&
    fourth === "security" &&
    fifth === "api-keys" &&
    sixth &&
    segments[6] === "edit" &&
    segments.length === 7
  )
    return {
      kind: "settings",
      workspaceSlug,
      page: "account-security",
      apiKeyMode: "edit",
      apiKeyId: sixth,
    };
  if (
    section === "settings" &&
    third === "account" &&
    fourth === "security" &&
    fifth === "api-keys" &&
    sixth &&
    sixth !== "new" &&
    segments.length === 6
  )
    return {
      kind: "settings",
      workspaceSlug,
      page: "account-security",
      apiKeyMode: "detail",
      apiKeyId: sixth,
    };
  if (
    section === "settings" &&
    third === "account" &&
    fourth === "security" &&
    fifth === "api-keys" &&
    sixth === "new" &&
    segments.length === 6
  )
    return {
      kind: "settings",
      workspaceSlug,
      page: "account-security",
      apiKeyMode: "new",
    };
  if (
    section === "settings" &&
    third === "account" &&
    fourth === "security" &&
    segments.length === 4
  )
    return { kind: "settings", workspaceSlug, page: "account-security" };
  if (section === 'settings' && third === 'account' && fourth === 'notifications' && ['desktop','mobile','email','slack','chat','priority-filter'].includes(fifth) && segments.length === 5)
    return {kind:'settings',workspaceSlug,page:'notifications',notificationChannel:fifth as NotificationSettingsView};
  if (
    section === "settings" &&
    third === "account" &&
    fourth &&
    ACCOUNT_SETTINGS.has(fourth as SettingsPageId) &&
    segments.length === 4
  )
    return { kind: "settings", workspaceSlug, page: fourth as SettingsPageId };
  if (
    section === "settings" &&
    third === "skill" &&
    fourth === "new" &&
    segments.length === 4
  )
    return {
      kind: "settings",
      workspaceSlug,
      page: "agents",
      agentSkillMode: "new",
    };
  if (
    section === "settings" &&
    third === "skill" &&
    fourth &&
    segments.length === 4
  )
    return {
      kind: "settings",
      workspaceSlug,
      page: "agents",
      agentSkillMode: "edit",
      agentSkillId: fourth,
    };
  if (
    section === "settings" &&
    third === "templates" &&
    fourth === "issue" &&
    fifth === "new" &&
    !sixth &&
    segments.length === 5
  )
    return {
      kind: "settings",
      workspaceSlug,
      page: "issue-templates",
      issueTemplateMode: "new",
    };
  if (
    section === "settings" &&
    third === "templates" &&
    fourth === "issue" &&
    fifth === "new" &&
    sixth === "form" &&
    segments.length === 6
  )
    return {
      kind: "settings",
      workspaceSlug,
      page: "issue-templates",
      issueTemplateMode: "new-form",
    };
  if (
    section === "settings" &&
    third === "templates" &&
    fourth === "issue" &&
    fifth &&
    sixth === "edit" &&
    segments.length === 6
  )
    return {
      kind: "settings",
      workspaceSlug,
      page: "issue-templates",
      issueTemplateMode: "edit",
      issueTemplateId: fifth,
    };
  if (
    section === "settings" &&
    third === "templates" &&
    fourth === "project" &&
    fifth === "new" &&
    !sixth &&
    segments.length === 5
  )
    return {
      kind: "settings",
      workspaceSlug,
      page: "project-templates",
      projectTemplateMode: "new",
    };
  if (
    section === "settings" &&
    third === "templates" &&
    fourth === "project" &&
    fifth &&
    sixth === "edit" &&
    segments.length === 6
  )
    return {
      kind: "settings",
      workspaceSlug,
      page: "project-templates",
      projectTemplateMode: "edit",
      projectTemplateId: fifth,
    };
  if (
    section === "settings" &&
    third === "releases" &&
    fourth === "pipelines" &&
    fifth === "new" &&
    segments.length === 5
  )
    return {
      kind: "settings",
      workspaceSlug,
      page: "releases",
      releasePipelineMode: "new",
    };
  if (
    section === "settings" &&
    third === "releases" &&
    fourth === "pipelines" &&
    fifth &&
    segments.length === 5
  )
    return {
      kind: "settings",
      workspaceSlug,
      page: "releases",
      releasePipelineMode: "edit",
      releasePipelineSlug: fifth,
    };
  if (
    section === "settings" &&
    third === "integrations" &&
    fourth === "jira" &&
    fifth === "sync" &&
    sixth === "new" &&
    segments.length === 6
  )
    return {
      kind: "settings",
      workspaceSlug,
      page: "integrations",
      integrationProvider: "jira",
      integrationSlug: "jira",
      jiraSyncMode: "new",
    };
  if (
    section === "settings" &&
    third === "integrations" &&
    fourth === "jira" &&
    fifth === "sync" &&
    sixth &&
    segments[6] === "edit" &&
    segments.length === 7
  )
    return {
      kind: "settings",
      workspaceSlug,
      page: "integrations",
      integrationProvider: "jira",
      integrationSlug: "jira",
      jiraSyncMode: "edit",
      jiraProjectId: sixth,
    };
  if (
    section === "settings" &&
    third === "integrations" &&
    fourth === "enabled" &&
    segments.length === 4
  )
    return {
      kind: "settings",
      workspaceSlug,
      page: "integrations",
      integrationSlug: "enabled",
    };
  if (
    section === "settings" &&
    third === "integrations" &&
    fourth &&
    segments.length === 4
  ) {
    const slug = fourth;
    const provider = INTEGRATION_PROVIDERS.includes(slug as IntegrationProvider)
      ? (slug as IntegrationProvider)
      : undefined;
    return {
      kind: "settings",
      workspaceSlug,
      page: "integrations",
      integrationSlug: slug,
      integrationProvider: provider,
    };
  }
  if (
    section === "settings" &&
    third === "teams" &&
    fourth &&
    fifth === "ai" &&
    (sixth === "updates" || sixth === "summaries") &&
    segments.length === 6
  )
    return {
      kind: "settings",
      workspaceSlug,
      page: "team",
      teamKey: fourth,
      teamSection: `ai-${sixth}` as TeamSettingsSection,
    };
  if (section === "settings" && third === "teams" && fourth && ["retire", "set-parent", "change-parent", "remove-parent"].includes(fifth) && segments.length === 5)
    return { kind: "settings", workspaceSlug, page: "team", teamKey: fourth, teamSection: "overview", teamSubPath: fifth };
  if (section === "settings" && third === "teams" && fourth && fifth === "triage" && sixth === "memories" && segments.length === 6)
    return { kind: "settings", workspaceSlug, page: "team", teamKey: fourth, teamSection: "triage" };
  if (
    section === "settings" &&
    third === "teams" &&
    fourth &&
    (fifth === "templates" || fifth === "recurring-issues") &&
    segments.length > 5 &&
    segments.length <= 8
  )
    return {
      kind: "settings",
      workspaceSlug,
      page: "team",
      teamKey: fourth,
      teamSection: fifth,
      teamSubPath: segments.slice(5).join("/"),
    };
  if (
    section === "settings" &&
    third === "teams" &&
    fourth &&
    (!fifth || TEAM_SETTINGS_SECTIONS.has(fifth as TeamSettingsSection)) &&
    segments.length <= 5
  )
    return {
      kind: "settings",
      workspaceSlug,
      page: "team",
      teamKey: fourth,
      teamSection: (fifth as TeamSettingsSection) || "overview",
    };
  if (
    section === "settings" &&
    third === "asks" &&
    fourth === "email-intake" &&
    fifth === "new" &&
    segments.length === 5
  )
    return {
      kind: "settings",
      workspaceSlug,
      page: "asks",
      asksEmailIntakeMode: "new",
    };
  if (section === "settings" && third === "asks" && fourth === "email-intake" && fifth && fifth !== "new" && (segments.length === 5 || (segments.length === 6 && segments[5] === "edit")))
    return { kind: "settings", workspaceSlug, page: "asks", asksEmailIntakeId: fifth, ...(segments[5] === "edit" ? { asksEmailIntakeMode: "edit" as const } : {}) };
  // Web forms are not supported; their links land on the Asks page.
  if (section === "settings" && third === "asks" && fourth === "web-forms")
    return { kind: "settings", workspaceSlug, page: "asks" };
  if (
    section === "settings" &&
    third === "asks" &&
    fourth &&
    fourth !== "email-intake" &&
    segments.length === 4
  )
    return {
      kind: "settings",
      workspaceSlug,
      page: "asks",
      asksIntegrationId: fourth,
    };
  if (
    section === "settings" &&
    third === "identity-providers" &&
    fourth &&
    segments.length === 4
  )
    return {
      kind: "settings",
      workspaceSlug,
      page: "security",
      identityProviderId: fourth,
    };
  if (
    section === "settings" &&
    third === "applications" &&
    fourth &&
    fifth === "edit" &&
    segments.length === 5
  )
    return {
      kind: "settings",
      workspaceSlug,
      page: "applications",
      applicationId: fourth,
      applicationMode: "edit",
    };
  if (
    section === "settings" &&
    third === "applications" &&
    fourth &&
    segments.length === 4
  )
    return {
      kind: "settings",
      workspaceSlug,
      page: "applications",
      applicationId: fourth,
      applicationMode: "detail",
    };
  if (
    section === "settings" &&
    third &&
    SETTINGS_PAGES.has(third as SettingsPageId) &&
    segments.length === 3
  )
    return { kind: "settings", workspaceSlug, page: third as SettingsPageId };
  if (
    section === "views" &&
    VIEWS_RESOURCES.has(third as ViewsResource) &&
    fourth === "new" &&
    segments.length === 4
  )
    return {
      kind: "workspace-views-new",
      workspaceSlug,
      resource: third as ViewsResource,
    };
  if (
    section === "views" &&
    VIEWS_RESOURCES.has(third as ViewsResource) &&
    segments.length === 3
  )
    return {
      kind: "workspace-views",
      workspaceSlug,
      resource: third as ViewsResource,
    };
  // Bare /views opens the issue views directory (canonicalized to /views/issues).
  if (section === "views" && segments.length === 2)
    return { kind: "workspace-views", workspaceSlug, resource: "issues" };
  if (section === "view" && third && fourth === "edit" && segments.length === 4)
    return {
      kind: "workspace-saved-view",
      workspaceSlug,
      viewId: third,
      editing: true,
    };
  if (section === "view" && third && segments.length === 3)
    return { kind: "workspace-saved-view", workspaceSlug, viewId: third };
  if (
    section === "team" &&
    third &&
    fourth === "board" &&
    segments.length === 4
  )
    return { kind: "team-board", workspaceSlug, teamKey: third };
  if (
    section === "team" &&
    third &&
    fourth === "triage" &&
    segments.length === 4
  )
    return { kind: "team-triage", workspaceSlug, teamKey: third };
  if (
    section === "team" &&
    third &&
    fourth === "updates" &&
    segments.length === 4
  )
    return { kind: "team-updates", workspaceSlug, teamKey: third };
  if (
    section === "team" &&
    third &&
    fourth === "update" &&
    fifth &&
    segments.length === 5
  )
    return { kind: "team-update", workspaceSlug, teamKey: third, updateId: fifth };
  if (
    section === "team" &&
    third &&
    fourth === "resources" &&
    segments.length === 4
  )
    return { kind: "team-resources", workspaceSlug, teamKey: third };
  if (
    section === "team" &&
    third &&
    fourth === "links" &&
    segments.length === 4
  )
    return { kind: "team-links", workspaceSlug, teamKey: third };
  if (
    section === "team" &&
    third &&
    fourth === "views" &&
    VIEWS_RESOURCES.has(fifth as ViewsResource) &&
    sixth === "new" &&
    segments.length === 6
  )
    return {
      kind: "team-views-new",
      workspaceSlug,
      teamKey: third,
      resource: fifth as ViewsResource,
    };
  if (
    section === "team" &&
    third &&
    fourth === "views" &&
    VIEWS_RESOURCES.has(fifth as ViewsResource) &&
    segments.length === 5
  )
    return {
      kind: "team-views",
      workspaceSlug,
      teamKey: third,
      resource: fifth as ViewsResource,
    };
  if (section === "team" && third && fourth === "views" && segments.length === 4)
    return { kind: "team-views", workspaceSlug, teamKey: third, resource: "issues" };
  if (
    section === "team" &&
    third &&
    fourth === "view" &&
    fifth &&
    sixth === "edit" &&
    segments.length === 6
  )
    return {
      kind: "team-saved-view",
      workspaceSlug,
      teamKey: third,
      viewId: fifth,
      editing: true,
    };
  if (
    section === "team" &&
    third &&
    fourth === "view" &&
    fifth &&
    segments.length === 5
  )
    return {
      kind: "team-saved-view",
      workspaceSlug,
      teamKey: third,
      viewId: fifth,
    };
  if (
    section === "team" &&
    third &&
    fourth === "cycles" &&
    segments.length === 4
  )
    return { kind: "team-cycles", workspaceSlug, teamKey: third };
  if (
    section === "team" &&
    third &&
    fourth === "initiatives" &&
    (!fifth || fifth === "active") &&
    segments.length <= 5
  )
    return {
      kind: "team-initiatives",
      workspaceSlug,
      teamKey: third,
      view: "active",
    };
  if (
    section === "team" &&
    third &&
    fourth === "initiatives" &&
    (fifth === "planned" || fifth === "all") &&
    segments.length === 5
  )
    return {
      kind: "team-initiatives",
      workspaceSlug,
      teamKey: third,
      view: fifth,
    };
  if (
    section === "team" &&
    third &&
    fourth === "archive" &&
    segments.length === 4
  )
    return {
      kind: "team-archive",
      workspaceSlug,
      teamKey: third,
      tab: "issues",
    };
  if (
    section === "team" &&
    third &&
    fourth === "archive" &&
    TEAM_ARCHIVE_TABS.has(fifth as TeamArchiveTab) &&
    segments.length === 5
  )
    return {
      kind: "team-archive",
      workspaceSlug,
      teamKey: third,
      tab: fifth as TeamArchiveTab,
    };
  if (
    section === "team" &&
    third &&
    fourth === "cycle" &&
    fifth === "upcoming" &&
    segments.length === 5
  )
    return { kind: "cycle-upcoming", workspaceSlug, teamKey: third };
  if (
    section === "team" &&
    third &&
    fourth === "cycle" &&
    fifth &&
    segments.length === 5
  )
    return { kind: "cycle", workspaceSlug, teamKey: third, cycleId: fifth };
  if (
    section === "team" &&
    third &&
    fourth === "overview" &&
    segments.length === 4
  )
    return { kind: "team-overview", workspaceSlug, teamKey: third };
  if (
    section === "team" &&
    third &&
    fourth === "documents" &&
    segments.length === 4
  )
    return { kind: "team-documents", workspaceSlug, teamKey: third };
  if (
    section === "team" &&
    third &&
    fourth === "loops" &&
    segments.length === 4
  )
    return { kind: "team-loops", workspaceSlug, teamKey: third };
  if (
    section === "team" &&
    third &&
    fourth === "loops" &&
    fifth === "new" &&
    segments.length === 5
  ) {
    const params = new URLSearchParams(search);
    const draftId = params.get("draftId") || undefined;
    const pendingCreateId = params.get("pendingCreate") || undefined;
    return draftId
      ? { kind: "loop-editor", workspaceSlug, teamKey: third, draftId }
      : pendingCreateId
        ? { kind: "loop-editor", workspaceSlug, teamKey: third, pendingCreateId }
        : { kind: "loop-editor", workspaceSlug, teamKey: third };
  }
  if (
    section === "team" &&
    third &&
    fourth === "members" &&
    segments.length === 4
  )
    return { kind: "team-members", workspaceSlug, teamKey: third };
  if (section === "team" && third && !fourth)
    return { kind: "team-overview", workspaceSlug, teamKey: third };
  if (
    section === "team" &&
    third &&
    TEAM_ISSUES_VIEWS.has(fourth as TeamIssuesRouteView) &&
    segments.length === 4
  )
    return {
      kind: "team-issues",
      workspaceSlug,
      teamKey: third,
      view: fourth as TeamIssuesRouteView,
    };
  if (
    section === "team" &&
    third &&
    fourth === "projects" &&
    fifth === "view" &&
    sixth === "new" &&
    segments.length === 6
  )
    return { kind: "team-projects-new-view", workspaceSlug, teamKey: third };
  if (
    section === "team" &&
    third &&
    fourth === "projects" &&
    fifth === "view" &&
    sixth &&
    segments[6] === "edit" &&
    segments.length === 7
  )
    return {
      kind: "team-projects-saved-view",
      workspaceSlug,
      teamKey: third,
      viewId: sixth,
      editing: true,
    };
  if (
    section === "team" &&
    third &&
    fourth === "projects" &&
    fifth === "view" &&
    sixth &&
    segments.length === 6
  )
    return {
      kind: "team-projects-saved-view",
      workspaceSlug,
      teamKey: third,
      viewId: sixth,
    };
  if (
    section === "team" &&
    third &&
    fourth === "projects" &&
    (!fifth || fifth === "all") &&
    segments.length <= 5
  )
    return { kind: "team-projects", workspaceSlug, teamKey: third };
  if (section === "initiatives" && !third)
    return { kind: "initiatives", workspaceSlug, view: "all" };
  if (
    section === "initiatives" &&
    (third === "active" || third === "planned") &&
    segments.length === 3
  )
    return { kind: "initiatives", workspaceSlug, view: third };
  if (section === "initiative" && third && !fourth)
    return {
      kind: "initiative",
      workspaceSlug,
      initiativeSlugId: third,
      tab: "overview",
    };
  if (section === "initiative" && third && fourth === "updates")
    return {
      kind: "initiative",
      workspaceSlug,
      initiativeSlugId: third,
      tab: "activity",
    };
  if (
    section === "initiative" &&
    third &&
    fourth === "view" &&
    fifth === "new" &&
    segments.length === 5
  )
    return {
      kind: "initiative",
      workspaceSlug,
      initiativeSlugId: third,
      tab: "new",
    };
  if (
    section === "initiative" &&
    third &&
    fourth === "view" &&
    fifth &&
    segments.length === 5
  )
    return {
      kind: "initiative",
      workspaceSlug,
      initiativeSlugId: third,
      tab: "view",
      viewId: fifth,
    };
  if (
    section === "initiative" &&
    third &&
    INITIATIVE_TABS.has(fourth as InitiativeRouteTab) &&
    segments.length === 4
  )
    return {
      kind: "initiative",
      workspaceSlug,
      initiativeSlugId: third,
      tab: fourth as InitiativeRouteTab,
    };
  if (
    section === "projects" &&
    third === "view" &&
    fourth === "new" &&
    segments.length === 4
  )
    return { kind: "projects-new-view", workspaceSlug };
  if (
    section === "projects" &&
    third === "view" &&
    fourth &&
    fifth === "edit" &&
    segments.length === 5
  )
    return {
      kind: "projects-saved-view",
      workspaceSlug,
      viewId: fourth,
      editing: true,
    };
  if (
    section === "projects" &&
    third === "view" &&
    fourth &&
    segments.length === 4
  )
    return { kind: "projects-saved-view", workspaceSlug, viewId: fourth };
  if (
    section === "projects" &&
    (!third || third === "all") &&
    segments.length <= 3
  )
    return { kind: "projects", workspaceSlug };
  if (section === "project" && third && !fourth)
    return {
      kind: "project",
      workspaceSlug,
      projectSlugId: third,
      tab: "overview",
    };
  if (
    section === "project" &&
    third &&
    fourth === "updates" &&
    segments.length === 4
  )
    return {
      kind: "project",
      workspaceSlug,
      projectSlugId: third,
      tab: "activity",
    };
  if (
    section === "project" &&
    third &&
    fourth === "view" &&
    fifth === "new" &&
    segments.length === 5
  )
    return { kind: "project", workspaceSlug, projectSlugId: third, tab: "new" };
  if (
    section === "project" &&
    third &&
    fourth === "view" &&
    fifth &&
    sixth === "edit" &&
    segments.length === 6
  )
    return {
      kind: "project-saved-view",
      workspaceSlug,
      projectSlugId: third,
      viewId: fifth,
      editing: true,
    };
  if (
    section === "project" &&
    third &&
    fourth === "view" &&
    fifth &&
    segments.length === 5
  )
    return {
      kind: "project-saved-view",
      workspaceSlug,
      projectSlugId: third,
      viewId: fifth,
    };
  if (
    section === "project" &&
    third &&
    PROJECT_TABS.has(fourth as ProjectRouteTab) &&
    segments.length === 4
  )
    return {
      kind: "project",
      workspaceSlug,
      projectSlugId: third,
      tab: fourth as ProjectRouteTab,
    };
  if (section === "issue" && third && segments.length <= 4)
    return {
      kind: "issue",
      workspaceSlug,
      identifier: third.toUpperCase(),
      titleSlug: fourth,
    };
  return { kind: "not-found", workspaceSlug };
}

export function workspaceRootPath(workspaceSlug: string) {
  return `/${encode(workspaceSlug)}`;
}
/** The prefilled create-issue entry point (see lib/prefilled-issue-url). */
export function newIssuePath(workspaceSlug: string, teamKey?: string) {
  return teamKey
    ? `${workspaceRootPath(workspaceSlug)}/team/${encode(teamKey)}/new`
    : `${workspaceRootPath(workspaceSlug)}/new`;
}
export function workspaceOnboardingPath() {
  return "/join";
}
export function inboxPath(workspaceSlug: string, tab?: InboxRouteTab) {
  return `${workspaceRootPath(workspaceSlug)}/inbox${tab ? `/${tab}` : ""}`;
}
export function searchPath(workspaceSlug: string) {
  return `${workspaceRootPath(workspaceSlug)}/search`;
}
export function diaryPath(workspaceSlug: string) {
  return `${workspaceRootPath(workspaceSlug)}/diary`;
}
export function welcomePath(workspaceSlug: string) {
  return `${workspaceRootPath(workspaceSlug)}/welcome`;
}
export function meetingsPath(workspaceSlug: string) {
  return `${workspaceRootPath(workspaceSlug)}/meetings`;
}
export function meetingPath(workspaceSlug: string, meetingId: string) {
  return `${workspaceRootPath(workspaceSlug)}/meeting/${encode(meetingId)}`;
}
export function automationsPath(workspaceSlug: string) {
  return `${workspaceRootPath(workspaceSlug)}/automations`;
}
export function automationNewPath(workspaceSlug: string) {
  return `${automationsPath(workspaceSlug)}/new`;
}
export function automationPath(
  workspaceSlug: string,
  automationId: string,
  editing = false,
) {
  return `${workspaceRootPath(workspaceSlug)}/automation/${encode(automationId)}${editing ? "/edit" : ""}`;
}
export function automationRunsPath(
  workspaceSlug: string,
  automationId: string,
  runId?: string,
) {
  const root = automationPath(workspaceSlug, automationId);
  return runId
    ? `${root}/run/${encode(runId)}`
    : `${root}/runs`;
}
export function teamBoardPath(workspaceSlug: string, teamKey: string) {
  return `${workspaceRootPath(workspaceSlug)}/team/${encode(teamKey)}/board`;
}
export function teamTriagePath(workspaceSlug: string, teamKey: string) {
  return `${workspaceRootPath(workspaceSlug)}/team/${encode(teamKey)}/triage`;
}
export function teamUpdatesPath(workspaceSlug: string, teamKey: string) {
  return `${workspaceRootPath(workspaceSlug)}/team/${encode(teamKey)}/updates`;
}
export function teamUpdatePath(
  workspaceSlug: string,
  teamKey: string,
  updateId: string,
) {
  return `${workspaceRootPath(workspaceSlug)}/team/${encode(teamKey)}/update/${encode(updateId)}`;
}
export function teamResourcesPath(workspaceSlug: string, teamKey: string) {
  return `${workspaceRootPath(workspaceSlug)}/team/${encode(teamKey)}/resources`;
}
export function teamLinksPath(workspaceSlug: string, teamKey: string) {
  return `${workspaceRootPath(workspaceSlug)}/team/${encode(teamKey)}/links`;
}
/** Bare /pulse: the app sends it to the last used tab. */
export function pulseRootPath(workspaceSlug: string) {
  return `${workspaceRootPath(workspaceSlug)}/pulse`;
}
export function pulsePath(
  workspaceSlug: string,
  view: PulseRouteView = "following",
) {
  return `${workspaceRootPath(workspaceSlug)}/pulse/${view}`;
}
export function pulseViewPath(workspaceSlug: string, viewId: string, mode?: "edit") {
  return `${workspaceRootPath(workspaceSlug)}/pulse/view/${encode(viewId)}${mode === "edit" ? "/edit" : ""}`;
}
export function pulseNewViewPath(workspaceSlug: string) {
  return `${workspaceRootPath(workspaceSlug)}/pulse/view/new`;
}
export function myIssuesPath(
  workspaceSlug: string,
  view: MyIssuesRouteView = "assigned",
) {
  return `${workspaceRootPath(workspaceSlug)}/my-issues/${view}`;
}
export function reviewsPath(
  workspaceSlug: string,
  view: "for-you" | "created" = "for-you",
) {
  return `${workspaceRootPath(workspaceSlug)}/reviews${view === "created" ? "/created" : ""}`;
}
export function reviewPath(
  workspaceSlug: string,
  review: Pick<CodeReview, "slugId">,
  tab: ReviewRouteTab = "overview",
) {
  return `${workspaceRootPath(workspaceSlug)}/review/${encode(review.slugId)}${tab === "overview" ? "" : `/${tab}`}`;
}
/** A coding session opened on its pull request's review page, with the agent panel beside the Diff (or another tab). */
export function reviewAgentPath(
  workspaceSlug: string,
  review: Pick<CodeReview, "slugId">,
  sessionId: string,
  options: { tab?: ReviewRouteTab; showAgent?: boolean } = {},
) {
  return `${reviewPath(workspaceSlug, review, options.tab ?? "changes")}?showAgent=${options.showAgent === false ? "false" : "true"}&agentSessionId=${encodeURIComponent(sessionId)}`;
}
export function workspaceIssuesPath(
  workspaceSlug: string,
  view: TeamIssuesRouteView = "all",
) {
  return `${workspaceRootPath(workspaceSlug)}/issues/${view}`;
}
export function membersPath(workspaceSlug: string) {
  return `${workspaceRootPath(workspaceSlug)}/members`;
}
/** The handle a member's profile URL uses: their workspace username (`/profiles/jane.doe`), else their name. */
export function memberProfileHandle(user: Pick<User, "username" | "name">) {
  return user.username || user.name;
}
export function memberByProfile(users: User[], handle: string) {
  return users.find(user => user.username === handle)
    ?? users.find(user => user.id === handle)
    ?? users.find(user => user.name === handle);
}
export function memberProfilePath(
  workspaceSlug: string,
  username: string,
  view: "assigned" | "created" = "assigned",
) {
  return `${workspaceRootPath(workspaceSlug)}/profiles/${encodeURIComponent(username)}${view === "created" ? "/created" : ""}`;
}
export function customersPath(workspaceSlug: string) {
  return `${workspaceRootPath(workspaceSlug)}/customers`;
}
export function documentsPath(workspaceSlug: string) {
  return `${workspaceRootPath(workspaceSlug)}/documents`;
}
export function analyticsPath(workspaceSlug: string) {
  return `${workspaceRootPath(workspaceSlug)}/analytics`;
}
export function dashboardsPath(workspaceSlug: string, dashboardId?: string) {
  return `${workspaceRootPath(workspaceSlug)}/${dashboardId ? `dashboard/${encodeURIComponent(dashboardId)}` : "dashboards"}`;
}
export function dashboardWidgetPath(
  workspaceSlug: string,
  dashboardId: string,
  widgetId = "new",
) {
  return `${workspaceRootPath(workspaceSlug)}/dashboard/${encodeURIComponent(dashboardId)}/widget/${encodeURIComponent(widgetId)}`;
}
export function dashboardsNewPath(workspaceSlug: string) {
  return `${workspaceRootPath(workspaceSlug)}/dashboards/new`;
}
export function teamDashboardsPath(workspaceSlug: string, teamKey: string) {
  return `${workspaceRootPath(workspaceSlug)}/team/${encode(teamKey)}/dashboards`;
}
export function teamDashboardsNewPath(workspaceSlug: string, teamKey: string) {
  return `${teamDashboardsPath(workspaceSlug, teamKey)}/new`;
}
export function customerPath(
  workspaceSlug: string,
  customer: { id: string; name: string },
) {
  return `${workspaceRootPath(workspaceSlug)}/customer/${slug(customer.name)}-${customer.id.slice(-12)}`;
}
export function releaseNotePath(workspaceSlug: string, releaseNoteId: string) {
  return `${workspaceRootPath(workspaceSlug)}/release-note/${encode(releaseNoteId)}`;
}
export function labelGroupPath(workspaceSlug: string, resourceType: "issue" | "project" | "initiative", groupId: string) {
  return `${workspaceRootPath(workspaceSlug)}/${resourceType}-label/group/${encode(groupId)}`;
}
export function labelPath(
  workspaceSlug: string,
  resourceType: "issue" | "project" | "initiative",
  resourceName: string,
  label?: Pick<IssueLabel, "id">,
  labels: IssueLabel[] | ReadonlyMap<string, number> = [],
) {
  const ref = label && (Array.isArray(labels)
    ? labels.some(item => item.id !== label.id && labelResourceType(item) === resourceType && item.name === resourceName)
    : (labels.get(resourceName) ?? 0) > 1)
    ? "id/" + encode(label.id) : resourceName === "." || resourceName === ".." ? "name/~" + resourceName : encode(resourceName);
  return `${workspaceRootPath(workspaceSlug)}/${resourceType}-label/${ref}`;
}
export function documentPath(
  workspaceSlug: string,
  document: { slugId: string },
) {
  return `${workspaceRootPath(workspaceSlug)}/document/${encode(document.slugId)}`;
}
export function draftsPath(workspaceSlug: string) {
  return `${workspaceRootPath(workspaceSlug)}/drafts`;
}
export function agentPath(workspaceSlug: string, chatSlug?: string) {
  return `${workspaceRootPath(workspaceSlug)}/agent${chatSlug ? `/${encodeURIComponent(chatSlug)}` : ""}`;
}
/** A coding session's page; `showAgent=false` keeps the agent panel hidden. */
export function codingSessionPath(workspaceSlug: string, sessionId: string, options: { showAgent?: boolean } = {}) {
  return `${workspaceRootPath(workspaceSlug)}/diff/${encodeURIComponent(sessionId)}${options.showAgent === false ? "?showAgent=false" : ""}`;
}
export function newAgentSkillPath(workspaceSlug: string) {
  return `${workspaceRootPath(workspaceSlug)}/settings/skill/new`;
}
export function agentSkillPath(workspaceSlug: string, skillId: string) {
  return `${workspaceRootPath(workspaceSlug)}/settings/skill/${encodeURIComponent(skillId)}`;
}
export function releasePipelinesPath(workspaceSlug: string) {
  return `${workspaceRootPath(workspaceSlug)}/release-pipelines`;
}
export function newReleasePipelinePath(workspaceSlug: string) {
  return `${workspaceRootPath(workspaceSlug)}/settings/releases/pipelines/new`;
}
export function releasePipelinePath(
  workspaceSlug: string,
  pipelineSlug: string,
  tab: ReleasePipelineTab = "releases",
) {
  const leaf =
    tab === "archive"
      ? "releases/archived"
      : tab === "deleted"
        ? "releases/deleted"
        : tab;
  return `${workspaceRootPath(workspaceSlug)}/pipeline/${encode(pipelineSlug)}/${leaf}`;
}
export function releasePath(
  workspaceSlug: string,
  pipelineSlug: string,
  releaseSlug: string,
  tab: ReleaseRouteTab = "issues",
) {
  return `${workspaceRootPath(workspaceSlug)}/pipeline/${encode(pipelineSlug)}/release/${encode(releaseSlug)}/${tab}`;
}
export function releasePipelineSettingsPath(
  workspaceSlug: string,
  pipelineSlug: string,
) {
  return `${workspaceRootPath(workspaceSlug)}/settings/releases/pipelines/${encode(pipelineSlug)}`;
}
export function asksPath(workspaceSlug: string) {
  return `${workspaceRootPath(workspaceSlug)}/asks`;
}
export function loopsPath(workspaceSlug: string) {
  return `${workspaceRootPath(workspaceSlug)}/loops`;
}
/** The new-loop editor; with a team key it is that team's (`/team/<key>/loops/new`). */
export function newLoopPath(workspaceSlug: string, teamKey?: string) {
  return teamKey ? `${teamLoopsPath(workspaceSlug, teamKey)}/new` : `${loopsPath(workspaceSlug)}/new`;
}
/** The workspace Loops page's "My loops" (`/loops/my-loops`) or "All" (`/loops/all`) view. */
export function loopsViewPath(workspaceSlug: string, view: LoopsRouteView) {
  return `${loopsPath(workspaceSlug)}/${view === "all" ? "all" : "my-loops"}`;
}
/** A loop, or a loop reference from a URL (its slug, or an id from an older link). */
export type LoopRef = string | Pick<Loop, "id" | "slugId">;
/** Loop pages read `/loop/<name-slug>-<12 hex>`; a loop without a slug yet falls back to its id. */
export function loopPath(workspaceSlug: string, loop: LoopRef) {
  const ref = typeof loop === "string" ? loop : loop.slugId || loop.id;
  return `${workspaceRootPath(workspaceSlug)}/loop/${encode(ref)}`;
}
export function editLoopPath(workspaceSlug: string, loop: LoopRef) {
  return `${loopPath(workspaceSlug, loop)}/edit`;
}
/** Run history page; without `runId` it opens the latest run. */
export function loopRunPath(workspaceSlug: string, loop: LoopRef, runId?: string) {
  return runId ? `${loopPath(workspaceSlug, loop)}/run/${encode(runId)}` : `${loopPath(workspaceSlug, loop)}/runs`;
}
export function teamArchivePath(
  workspaceSlug: string,
  teamKey: string,
  tab?: TeamArchiveTab,
) {
  return `${workspaceRootPath(workspaceSlug)}/team/${encode(teamKey)}/archive${tab ? `/${tab}` : ""}`;
}
export function teamsPath(workspaceSlug: string) {
  return `${workspaceRootPath(workspaceSlug)}/teams`;
}
export function newTeamPath(workspaceSlug: string) {
  return `${workspaceRootPath(workspaceSlug)}/settings/new-team`;
}
const ACCOUNT_SETTINGS = new Set<SettingsPageId>([
  "preferences",
  "shortcuts",
  "profile",
  "notifications",
  "code-and-reviews",
  "account-security",
  "connections",
  "agents",
]);
const SETTINGS_PAGES = new Set<SettingsPageId>([
  "mcps",
  "issue-labels",
  "issue-templates",
  "sla",
  "project-labels",
  "project-templates",
  "project-statuses",
  "project-updates",
  "ai",
  "ai-agent",
  "code-intelligence",
  "triage-intelligence",
  "ai-summaries",
  "ai-updates",
  "installed-agents",
  "loops",
  "coding-sessions",
  "coding-environments",
  "initiatives",
  "initiative-labels",
  "documents",
  "customer-requests",
  "releases",
  "pulse",
  "asks",
  "emojis",
  "integrations",
  "workspace",
  "teams",
  "members",
  "permissions",
  "security",
  "authentication",
  "audit-log",
  "api",
  "applications",
  "usage",
  "import-export",
  "workflows",
]);
const TEAM_SETTINGS_SECTIONS = new Set<TeamSettingsSection>([
  "overview",
  "general",
  "hierarchy",
  "estimates",
  "security",
  "members",
  "notifications",
  "issue-labels",
  "project-labels",
  "templates",
  "recurring-issues",
  "statuses",
  "project-statuses",
  "workflow",
  "triage",
  "cycles",
  "agents",
  "agent-connectors",
  "agent-skills",
  "default-favorites",
]);
// coding sessions (track F): environment editor under Settings › AI & agents › Coding sessions.
export function codingEnvironmentPath(workspaceSlug: string, environmentId: string | "new") {
  return `${settingsPath(workspaceSlug, "coding-sessions")}/environments/${encode(environmentId)}`;
}
/** The environment id ("new" for the create form) of a coding environment editor URL. */
export function codingEnvironmentIdFromPath(pathname: string): string | undefined {
  const match = /\/settings\/ai\/coding-sessions\/environments\/([^/]+)\/?$/.exec(pathname);
  return match ? safeDecode(match[1]) : undefined;
}
export function apiKeysSettingsPath(workspaceSlug: string) {
  return `${settingsPath(workspaceSlug, "api")}/keys`;
}
export function webhookSettingsPath(workspaceSlug: string, webhookId: string) {
  return `${settingsPath(workspaceSlug, "api")}/webhooks/${encode(webhookId)}`;
}
export function settingsPath(
  workspaceSlug: string,
  page: SettingsPageId,
  teamKey?: string,
  teamSection?: TeamSettingsSection,
  /** Sub-page within a team section, e.g. "issue/new" under templates. */
  teamSubPath?: string,
) {
  const root = `${workspaceRootPath(workspaceSlug)}/settings`;
  const aiSubPath = AI_SUBPAGE_PATHS[page];
  if (aiSubPath) return `${root}/${aiSubPath}`;
  if (page === "coding-sessions") return `${root}/ai/coding-sessions`;
  if (page === "coding-environments") return `${root}/ai/coding-sessions/environments`;
  if (page === "team" && teamKey) {
    if (!teamSection || teamSection === "overview")
      return `${root}/teams/${encode(teamKey)}${teamSubPath ? `/${encode(teamSubPath)}` : ""}`;
    if (teamSection === "ai-updates")
      return `${root}/teams/${encode(teamKey)}/ai/updates`;
    if (teamSection === "ai-summaries")
      return `${root}/teams/${encode(teamKey)}/ai/summaries`;
    const sub = teamSubPath ? `/${teamSubPath.split("/").map(encode).join("/")}` : "";
    return `${root}/teams/${encode(teamKey)}/${teamSection}${sub}`;
  }
  if (page === "account-security") return `${root}/account/security`;
  return ACCOUNT_SETTINGS.has(page)
    ? `${root}/account/${page}`
    : `${root}/${page}`;
}
/** A Usage & limits sub-page (usage explorer, spend limits and their per-user / per-loop overrides). */
export function usageSettingsPath(workspaceSlug: string, view?: UsageSettingsView) {
  const root = settingsPath(workspaceSlug, "usage");
  if (view === "analytics") return `${root}/analytics`;
  if (view === "spend-limits") return `${root}/spend-limits`;
  if (view === "user-limits") return `${root}/spend-limits/users`;
  if (view === "loop-limits") return `${root}/spend-limits/loops`;
  return root;
}
/** Route for the dedicated personal API-key creation flow. */
export function newAPIKeyPath(workspaceSlug: string) {
  return `${workspaceRootPath(workspaceSlug)}/settings/account/security/api-keys/new`;
}
/** Route for the dedicated personal commit-signing-key upload flow. */
export function newSigningKeyPath(workspaceSlug: string) {
  return `${workspaceRootPath(workspaceSlug)}/settings/account/security/commit-signing-key`;
}
export function apiKeyPath(workspaceSlug: string, apiKeyId: string) {
  return `${workspaceRootPath(workspaceSlug)}/settings/account/security/api-keys/${encode(apiKeyId)}`;
}
export function apiKeyEditPath(workspaceSlug: string, apiKeyId: string) {
  return `${apiKeyPath(workspaceSlug, apiKeyId)}/edit`;
}
export function newIssueTemplatePath(workspaceSlug: string, form = false) {
  return `${workspaceRootPath(workspaceSlug)}/settings/templates/issue/new${form ? "/form" : ""}`;
}
export function issueTemplateEditPath(
  workspaceSlug: string,
  templateId: string,
) {
  return `${workspaceRootPath(workspaceSlug)}/settings/templates/issue/${encode(templateId)}/edit`;
}
export function newProjectTemplatePath(workspaceSlug: string) {
  return `${workspaceRootPath(workspaceSlug)}/settings/templates/project/new`;
}
export function projectTemplateEditPath(
  workspaceSlug: string,
  templateId: string,
) {
  return `${workspaceRootPath(workspaceSlug)}/settings/templates/project/${encode(templateId)}/edit`;
}

export function identityProviderSettingsPath(
  workspaceSlug: string,
  providerId: string,
) {
  return `${workspaceRootPath(workspaceSlug)}/settings/identity-providers/${encode(providerId)}`;
}

/** An OAuth application's developer page (Settings › API › OAuth applications), as the reference app routes it. */
export function applicationSettingsPath(
  workspaceSlug: string,
  applicationId: string,
) {
  return `${workspaceRootPath(workspaceSlug)}/settings/api/applications/${encode(applicationId)}`;
}

/** An application authorized in or installed into the workspace (Settings › Applications › <app>), keyed by client ID. */
export function installedApplicationPath(workspaceSlug: string, clientId: string) {
  return `${workspaceRootPath(workspaceSlug)}/settings/applications/${encode(clientId)}`;
}

/** Full-page "New OAuth application" form; `search` pre-fills it from manifest URL params. */
export function applicationNewPath(workspaceSlug: string, search = "") {
  return `${applicationSettingsPath(workspaceSlug, "new")}${search ? (search.startsWith("?") ? search : `?${search}`) : ""}`;
}

export function applicationEditPath(
  workspaceSlug: string,
  applicationId: string,
) {
  return `${applicationSettingsPath(workspaceSlug, applicationId)}/edit`;
}

export function integrationSettingsPath(
  workspaceSlug: string,
  providerOrSlug: IntegrationProvider | string,
) {
  return `${workspaceRootPath(workspaceSlug)}/settings/integrations/${encode(providerOrSlug)}`;
}
export function enabledIntegrationsSettingsPath(workspaceSlug: string) {
  return `${workspaceRootPath(workspaceSlug)}/settings/integrations/enabled`;
}
export function jiraSyncNewPath(workspaceSlug: string) {
  return `${integrationSettingsPath(workspaceSlug, "jira")}/sync/new`;
}
export function jiraSyncEditPath(workspaceSlug: string, jiraProjectId: string) {
  return `${integrationSettingsPath(workspaceSlug, "jira")}/sync/${encode(jiraProjectId)}/edit`;
}
export function asksSlackSettingsPath(
  workspaceSlug: string,
  integrationId: string,
) {
  return `${workspaceRootPath(workspaceSlug)}/settings/asks/${encode(integrationId)}`;
}
export function newAsksEmailIntakePath(workspaceSlug: string) {
  return `${workspaceRootPath(workspaceSlug)}/settings/asks/email-intake/new`;
}
export function workspaceSavedViewPath(workspaceSlug: string, viewId: string) {
  return `${workspaceRootPath(workspaceSlug)}/view/${encode(viewId)}`;
}
export function savedViewPathId(view: Pick<SavedView, "id" | "slugId">) {
  return view.slugId || view.id;
}
export function workspaceSavedViewEditPath(
  workspaceSlug: string,
  viewId: string,
) {
  return `${workspaceSavedViewPath(workspaceSlug, viewId)}/edit`;
}
export function teamIssuesPath(
  workspaceSlug: string,
  teamKey: string,
  view: TeamIssuesRouteView = "all",
) {
  return `${workspaceRootPath(workspaceSlug)}/team/${encode(teamKey)}/${view}`;
}
export function teamHomePath(workspaceSlug: string, teamKey: string) {
  return `${workspaceRootPath(workspaceSlug)}/team/${encode(teamKey)}/overview`;
}
export function teamDocumentsPath(workspaceSlug: string, teamKey: string) {
  return `${workspaceRootPath(workspaceSlug)}/team/${encode(teamKey)}/documents`;
}
export function teamLoopsPath(workspaceSlug: string, teamKey: string) {
  return `${workspaceRootPath(workspaceSlug)}/team/${encode(teamKey)}/loops`;
}
export function teamMembersPath(workspaceSlug: string, teamKey: string) {
  return `${workspaceRootPath(workspaceSlug)}/team/${encode(teamKey)}/members`;
}
export function teamCyclesPath(workspaceSlug: string, teamKey: string) {
  return `${workspaceRootPath(workspaceSlug)}/team/${encode(teamKey)}/cycles`;
}
export function currentCyclePath(workspaceSlug: string, teamKey: string) {
  return `${workspaceRootPath(workspaceSlug)}/team/${encode(teamKey)}/cycle/active`;
}
export function upcomingCyclePath(workspaceSlug: string, teamKey: string) {
  return `${workspaceRootPath(workspaceSlug)}/team/${encode(teamKey)}/cycle/upcoming`;
}
export function cyclePath(
  workspaceSlug: string,
  teamKey: string,
  cycle: Pick<Cycle, "number">,
) {
  return `${workspaceRootPath(workspaceSlug)}/team/${encode(teamKey)}/cycle/${cycle.number}`;
}
export function teamSavedViewPath(
  workspaceSlug: string,
  teamKey: string,
  viewId: string,
) {
  return `${workspaceRootPath(workspaceSlug)}/team/${encode(teamKey)}/view/${encode(viewId)}`;
}
export function teamSavedViewEditPath(
  workspaceSlug: string,
  teamKey: string,
  viewId: string,
) {
  return `${teamSavedViewPath(workspaceSlug, teamKey, viewId)}/edit`;
}
export function workspaceViewsPath(
  workspaceSlug: string,
  resource: ViewsResource = "issues",
) {
  return `${workspaceRootPath(workspaceSlug)}/views/${resource}`;
}
export function workspaceViewsNewPath(
  workspaceSlug: string,
  resource: ViewsResource = "issues",
) {
  return `${workspaceViewsPath(workspaceSlug, resource)}/new`;
}
export function teamViewsPath(
  workspaceSlug: string,
  teamKey: string,
  resource: ViewsResource = "issues",
) {
  return `${workspaceRootPath(workspaceSlug)}/team/${encode(teamKey)}/views/${resource}`;
}
export function teamViewsNewPath(
  workspaceSlug: string,
  teamKey: string,
  resource: ViewsResource = "issues",
) {
  return `${teamViewsPath(workspaceSlug, teamKey, resource)}/new`;
}
export function projectsPath(workspaceSlug: string) {
  return `${workspaceRootPath(workspaceSlug)}/projects/all`;
}
export function initiativesPath(
  workspaceSlug: string,
  view: InitiativesRouteView = "active",
) {
  return `${workspaceRootPath(workspaceSlug)}/initiatives${view === "all" ? "" : `/${view}`}`;
}
export function teamInitiativesPath(
  workspaceSlug: string,
  teamKey: string,
  view: InitiativesRouteView = "active",
) {
  return `${workspaceRootPath(workspaceSlug)}/team/${encode(teamKey)}/initiatives/${view}`;
}
export function initiativePath(
  workspaceSlug: string,
  initiative: Pick<Initiative, "slugId">,
  tab: InitiativeRouteTab = "overview",
  viewId?: string,
) {
  return `${workspaceRootPath(workspaceSlug)}/initiative/${encode(initiative.slugId)}/${tab === "new" ? "view/new" : tab === "view" && viewId ? `view/${encode(viewId)}` : tab}`;
}
export function teamProjectsPath(workspaceSlug: string, teamKey: string) {
  return `${workspaceRootPath(workspaceSlug)}/team/${encode(teamKey)}/projects/all`;
}
export function projectsNewViewPath(workspaceSlug: string) {
  return `${workspaceRootPath(workspaceSlug)}/projects/view/new`;
}
export function projectsSavedViewPath(workspaceSlug: string, viewId: string) {
  return `${workspaceRootPath(workspaceSlug)}/projects/view/${encode(viewId)}`;
}
export function projectsSavedViewEditPath(
  workspaceSlug: string,
  viewId: string,
) {
  return `${projectsSavedViewPath(workspaceSlug, viewId)}/edit`;
}
export function teamProjectsNewViewPath(
  workspaceSlug: string,
  teamKey: string,
) {
  return `${workspaceRootPath(workspaceSlug)}/team/${encode(teamKey)}/projects/view/new`;
}
export function teamProjectsSavedViewPath(
  workspaceSlug: string,
  teamKey: string,
  viewId: string,
) {
  return `${workspaceRootPath(workspaceSlug)}/team/${encode(teamKey)}/projects/view/${encode(viewId)}`;
}
export function teamProjectsSavedViewEditPath(
  workspaceSlug: string,
  teamKey: string,
  viewId: string,
) {
  return `${teamProjectsSavedViewPath(workspaceSlug, teamKey, viewId)}/edit`;
}
export function issuePath(
  workspaceSlug: string,
  issue: Pick<Issue, "identifier" | "title">,
) {
  return `${workspaceRootPath(workspaceSlug)}/issue/${encode(issue.identifier)}/${encode(slug(issue.title))}`;
}
export function projectPath(
  workspaceSlug: string,
  project: Pick<Project, "slugId">,
  tab: ProjectRouteTab = "overview",
) {
  return `${workspaceRootPath(workspaceSlug)}/project/${encode(project.slugId)}/${tab === "new" ? "view/new" : tab}`;
}
export function projectSavedViewPath(
  workspaceSlug: string,
  projectSlugId: string,
  viewId: string,
) {
  return `${workspaceRootPath(workspaceSlug)}/project/${encode(projectSlugId)}/view/${encode(viewId)}`;
}
export function projectSavedViewEditPath(
  workspaceSlug: string,
  projectSlugId: string,
  viewId: string,
) {
  return `${projectSavedViewPath(workspaceSlug, projectSlugId, viewId)}/edit`;
}

export function routeBelongsToWorkspace(
  route: AppRoute,
  workspaceSlug: string,
) {
  return (
    route.kind === "root" ||
    route.kind === "workspace-onboarding" ||
    route.workspaceSlug === workspaceSlug
  );
}

type RouteAddress = Pick<URL, "pathname" | "search" | "hash">;

export function canCanonicalizeRoute(
  route: AppRoute,
  workspaceSlug: string,
  rendered: RouteAddress,
  browser: RouteAddress,
) {
  // A workspace switch can render the new route before its bootstrap replaces the old snapshot.
  if (!routeBelongsToWorkspace(route, workspaceSlug)) return false;
  // History can advance before React commits the new location.
  const matches = (address: RouteAddress) =>
    address.pathname === browser.pathname && address.search === browser.search && address.hash === browser.hash;
  if (matches(rendered)) return true;

  // Use browser encoding without decoding existing escapes or literal percent signs.
  const url = new URL("https://flow.invalid");
  url.pathname = rendered.pathname;
  url.search = rendered.search;
  url.hash = rendered.hash;
  return matches(url);
}

function encode(value: string) {
  return encodeURIComponent(value);
}
function safeDecode(value: string) {
  try {
    return decodeURIComponent(value);
  } catch {
    return value;
  }
}
function slug(value: string) {
  return (
    value
      .normalize("NFKC")
      .toLowerCase()
      .replace(/[^\p{L}\p{N}]+/gu, "-")
      .replace(/^-+|-+$/g, "")
      .slice(0, 80)
      .replace(/[\uD800-\uDBFF]$/, "") || "issue"
  );
}
export type IntegrationProvider = 'github'|'gitlab'|'jira';
const INTEGRATION_PROVIDERS:IntegrationProvider[]=['github','gitlab','jira'];

export function linkedLabel(labels: IssueLabel[], type: string, name: string, id?: string) {
  if (id) return labels.find(item => item.id === id && labelResourceType(item) === type);
  let found: IssueLabel | undefined;
  const folded = name.toLowerCase();
  for (const item of labels) {
    if (labelResourceType(item) !== type || item.name.toLowerCase() !== folded) continue;
    if (item.name === name && isWorkspaceLabel(item)) return item;
    if (!found || (found.name !== name && (item.name === name || isWorkspaceLabel(item)))) found = item;
  }
  return found;
}
