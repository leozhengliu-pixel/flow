import { refreshAfterConfirmedWrite } from '@/lib/confirmed-write'
import { useLatestRef } from '@/hooks/use-latest-ref'
import { useResetOnChange } from "@/hooks/use-reset-on-change";
import { useServerDraft } from "@/hooks/use-server-draft";
import { WelcomeMessageSettingsPage } from "./welcome-message-settings-page";
import { CodingToolsSettingsPage } from "./coding-tools-settings-page";
import {
  Suspense,
  useCallback,
  useContext,
  useEffect,
  useMemo,
  useRef,
  useState,
  type CSSProperties,
  type ReactNode,
} from "react";
import { persistUserSettings } from '@/lib/settings-persistence';
import { UserAvatar } from '@/components/ui/user-avatar';
import { WorkspaceInitials } from '@/components/workspace/workspace-initials';
import { workspaceAvatarColor } from '@/lib/avatar-color';
import { settingsSidebarTeams, settingsTeamGuideOffsets, settingsTeamIndent } from './settings-sidebar-teams';
import { treeGuideLevels } from '@/lib/team-hierarchy';
import { teamJoinRefused } from '@/lib/team-access';
import { TreeCurve } from '@/components/property/property-menu';
import { UploadPolicyDialog } from './upload-policy-dialog';
import { ApplicationPolicySettings, DataPrivacyDialog } from './application-policy-settings';
import { McpSettingsPage } from './mcp-settings-page';
import type { IntegrationProvider, UsageSettingsView } from '@/lib/app-routes';
import { adminHintsApply, hiddenSettingsMessage, isPersonalSettingsPage, isWorkspaceAdmin, roleAllowed, teamReadOnlyNotice, teamSettingsAccess, workspaceReadOnlyNotice, workspaceSettingsAccess } from '@/lib/settings-access';
import { AdminOnlyHint } from './admin-only-hint';
import { EnabledIntegrationNav } from './enabled-integration-nav';
import { useSecuritySetting } from '@/hooks/use-security-setting';
import { securityPermissionLabel, type SecuritySettingKey } from '@/lib/security-setting';
import {
  ArrowLeft,
  ChevronDown,
  ChevronRight,
  Upload,
  MoreHorizontal,
  Plus,
  Search,
  ShieldCheck,
  Trash2,
  UserRound,
  X,
  Lock,
} from "lucide-react";
import { toast } from "@/lib/toast";
import { useI18n } from "@/i18n/i18n";
import { useChatPlatform } from "@/lib/chat-platform";
import { usePhoneLayout } from "@/hooks/use-phone-layout";
import { useDesktopSettings } from '@/hooks/use-desktop-settings';
import { KeyboardShortcutsDialog } from "@/components/layout/keyboard-shortcuts-dialog";

import {
  DropdownMenu,
  DropdownMenuCheckboxItem,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import { Dialog, DialogContent, DialogTitle } from "@/components/ui/dialog";
import { LoadingContainer } from "@/components/ui/loading-caret";
import { ViewGlyph } from "@/components/views/view-icon-picker";
import { ApiError, request } from "@/lib/api-client";
import {
  connectIntegration,
  createIdentityProvider,
  deleteIdentityProvider,
  disconnectIntegration,
  revokeAPIKey,
  inviteMembers,
  removeMember,
  resendInvitation,
  revokeInvitation,
  setTeamMembership,
  suspendMember,
  updateIdentityProvider,
  updateMemberRole,
  updateWebhook,
  updateWorkspacePreferences,
  uploadWorkspaceLogo,
  deleteWorkspaceLogo,
  verifyIdentityProvider,
  disableWorkspaceInviteLink,
  fetchWorkspaceInviteLink,
  rotateWorkspaceInviteLink,
} from "@/lib/api";
import type { NotificationSettingsView, SettingsPageId, TeamSettingsSection } from "@/lib/app-routes";
import { AgentCursorGlyph, AgentHistoryGlyph } from '@/components/ui/agent-glyph'
import { FlowGlyph } from '@/components/ui/menu-glyphs'
import { NotFoundArt } from '@/components/ui/not-found-art'
import { AppLink } from "@/components/ui/app-link";
import { SettingsBackChevronGlyph, SettingsNavGlyph, SettingsSearchGlyph, type SettingsNavGlyphName } from './settings-nav-glyphs'
import {
  apiKeysSettingsPath,
  identityProviderSettingsPath,
  integrationSettingsPath,
  settingsPath,
  teamsPath,
  webhookSettingsPath,
} from "@/lib/app-routes";
import { AgentSkillEditor } from "./agent-skill-page";
import { Link, UNSAFE_NavigationContext, useNavigate } from "react-router-dom";
import type {
  APIKey,
  BootstrapData,
  IdentityProvider,
  IssueTemplate,
  ProjectTemplate,
  ReleasePipeline,
  Team,
  TeamMember,
  TeamSettings,
  UserSettings,
  WorkspaceMutationInput,
  WorkspaceSettings,
} from "@/types/flow";
import { lazyPage } from "@/lib/lazy-page";
import { TeamCreateSettings, type TeamCreateInput } from './team-create-settings';
import {
  SettingsPageTitle as PageTitle,
  SettingsRow as Row,
  SettingsCrumb,
  SettingsGroup as Group,
  SettingsSection as Section,
  SettingsSelect as Select,
  SettingsToggle as Toggle,
} from "./settings-primitives";
import { SettingsReadOnlyCrumbSlot } from "./settings-read-only-context";
import { SettingsSearchResults } from "./settings-search-results";
import { chatPlatformSearchPages, createSettingsSearchIndex, searchTeams, SETTINGS_SEARCH_PAGES } from "./settings-search";

import "./settings.css";
import "./workflow-settings.css";
import "./advanced-settings.css";
import "./settings-parity.css";
import "./mobile-workspace.css";
import './mobile-api.css';
import { ApiDocsLink } from './mobile-api';
function SettingsMobileMenuGlyph() {
  return (
    <svg aria-hidden="true" viewBox="0 0 16 16" width="14" height="14" fill="currentColor">
      <g>
        <path d="M4.25 2C2.45508 2 1 3.45508 1 5.25V10.75C1 12.5449 2.45508 14 4.25 14H11.75C13.5449 14 15 12.5449 15 10.75V5.25C15 3.45508 13.5449 2 11.75 2H4.25ZM2.5 5.5C2.5 4.39543 3.39543 3.5 4.5 3.5H11.5C12.6046 3.5 13.5 4.39543 13.5 5.5V10.5C13.5 11.6046 12.6046 12.5 11.5 12.5H4.5C3.39543 12.5 2.5 11.6046 2.5 10.5V5.5Z" />
        <rect x="4" y="5" width="1.5" height="6" rx="0.75" />
      </g>
    </svg>
  );
}

function SettingsMobileBackGlyph() {
  return (
    <svg aria-hidden="true" viewBox="0 0 11 18" width="11" height="12" fill="currentColor">
      <path d="M3.68293 8.63202L3.30966 8.99195L3.68293 9.35188L10.1643 15.6015C10.6051 16.0265 10.6028 16.7325 10.162 17.1712C9.70399 17.6104 8.96011 17.6096 8.5031 17.1689L0.83567 9.77564C0.388109 9.34408 0.388109 8.65592 0.83567 8.22436L8.5031 0.83107C8.96089 0.389643 9.70653 0.389643 10.1643 0.83107C10.6119 1.26263 10.6119 1.95079 10.1643 2.38235L3.68293 8.63202Z" />
    </svg>
  );
}
import './desktop-settings.css';
import { SettingsDocsLink } from './settings-docs-link';
import { WorkspaceAnnouncements } from './workspace-announcements';
import { WebhookEditPage } from "./webhook-edit-page";
import {
  webhookResourceLabel,
  webhookStateLabel,
} from "@/lib/webhook-resources";
import { WorkspaceTeamsSettings } from "./workspace-teams-settings";
import { applyTheme } from "@/lib/theme";
import { workspaceRegionLabel } from "@/components/workspace/workspace-regions";
import { HelpMenu, SidebarCustomization } from "@/components/layout/sidebar";
import { useSidebarCustomizationState } from "@/components/layout/sidebar-customization-state";
import { agentWebAccessEnabled } from "@/lib/agent-web-access";
import { mcpConnectorsEnabled } from "@/lib/mcp-connectors";
import { InstalledApplicationPage, InstalledApplicationsPage } from "./installed-applications-section";
import { OAuthApplicationsSection } from "./oauth-applications-section";
import { WorkspaceMembersPage } from "./workspace-members-page";

const TeamWorkflowSettings = lazyPage(
  () => import("./team-workflow-settings"),
  "TeamWorkflowSettings",
);
const UsageSettings = lazyPage(
  () => import("./usage-settings"),
  "UsageSettings",
);
const ImportExportSettings = lazyPage(
  () => import("./advanced-settings"),
  "ImportExportSettings",
);
const ProjectUpdateSettings = lazyPage(
  () => import("./issues-projects-settings"),
  "ProjectUpdateSettings",
);
const SLASettings = lazyPage(
  () => import("./sla-settings"),
  "SLASettings",
);
const TemplateSettings = lazyPage(
  () => import("./issues-projects-settings"),
  "TemplateSettings",
);
const DomainLabelsSettings = lazyPage(
  () => import("./domain-settings"),
  "DomainLabelsSettings",
);
const ProjectStatusesSettings = lazyPage(
  () => import("./domain-settings"),
  "ProjectStatusesSettings",
);
const FeatureSettingsPage = lazyPage(
  () => import("./feature-settings"),
  "FeatureSettingsPage",
);
const PersonalSettings = lazyPage(
  () => import("./personal-settings"),
  "PersonalSettings",
);
const PipelineEditorPage = lazyPage(
  () => import("@/components/releases/pipeline-editor-page"),
  "PipelineEditorPage",
);
const CodeIntegrationSettings = lazyPage(
  () => import("./code-integration-settings"),
  "CodeIntegrationSettings",
);
const EnabledIntegrationsSettingsPage = lazyPage(
  () => import("./enabled-integrations-page"),
  "EnabledIntegrationsSettingsPage",
);
const IntegrationSettingsPage = lazyPage(
  () => import("./integration-settings-page"),
  "IntegrationSettingsPage",
);
const JiraSettingsPage = lazyPage(
  () => import("@/components/settings/jira-settings"),
  "JiraSettingsPage",
);
const JiraSyncPage = lazyPage(
  () => import("@/components/settings/jira-sync-page"),
  "JiraSyncPage",
);
const AsksSlackSettingsPage = lazyPage(
  () => import("./asks-settings"),
  "AsksSlackSettingsPage",
);
const AsksEmailIntakeDetailPage = lazyPage(
  () => import("./asks-settings"),
  "AsksEmailIntakeDetailPage",
);
const NewAsksEmailIntakePage = lazyPage(
  () => import("./asks-settings"),
  "NewAsksEmailIntakePage",
);
const IdentityProviderSettingsPage = lazyPage(
  () => import("./identity-provider-settings-page"),
  "IdentityProviderSettingsPage",
);
const ApplicationDetailsPage = lazyPage(
  () => import("./application-pages"),
  "ApplicationDetailsPage",
);
const ApplicationCreatePage = lazyPage(
  () => import("./application-pages"),
  "ApplicationCreatePage",
);
const ApplicationEditPage = lazyPage(
  () => import("./application-pages"),
  "ApplicationEditPage",
);
const AuditLogSettings = lazyPage(
  () => import("./audit-log-settings"),
  "AuditLogSettings",
);
const WorkflowAutomationSettings = lazyPage(
  () => import("./workflow-automation-settings"),
  "WorkflowAutomationSettings",
);

// oxlint-disable-next-line react/only-export-components -- Preloading must share the lazy instances used by SettingsBody.
export async function preloadSettingsPage(page: SettingsPageProps['page'], options: Pick<SettingsPageProps, 'releasePipelineMode' | 'integrationProvider' | 'integrationSlug' | 'jiraSyncMode' | 'agentSkillMode' | 'asksIntegrationId' | 'asksEmailIntakeMode'> = {}) {
  if (options.agentSkillMode) return
  if (['preferences', 'profile', 'notifications', 'code-and-reviews', 'account-security', 'connections', 'agents'].includes(page)) return PersonalSettings.preload()
  if (page === 'issue-labels' || page === 'project-labels' || page === 'initiative-labels') return DomainLabelsSettings.preload()
  if (page === 'project-statuses') return ProjectStatusesSettings.preload()
  if (page === 'issue-templates' || page === 'project-templates') return TemplateSettings.preload()
  if (page === 'sla') return SLASettings.preload()
  if (page === 'project-updates') return ProjectUpdateSettings.preload()
  if (page === 'team') return TeamWorkflowSettings.preload()
  if (page === 'audit-log') return AuditLogSettings.preload()
  if (page === 'import-export') return ImportExportSettings.preload()
  if (page === 'usage') return UsageSettings.preload()
  if (page === 'workflows') return WorkflowAutomationSettings.preload()
  if (page === 'releases' && options.releasePipelineMode) return PipelineEditorPage.preload()
  if (page === 'integrations' && options.integrationSlug === 'enabled') return EnabledIntegrationsSettingsPage.preload()
  if (page === 'integrations' && options.integrationProvider === 'jira') {
    if (options.jiraSyncMode) return JiraSyncPage.preload()
    return JiraSettingsPage.preload()
  }
  if (page === 'integrations' && options.integrationProvider) return CodeIntegrationSettings.preload()
  if (page === 'integrations' && options.integrationSlug) return IntegrationSettingsPage.preload()
  if (page === 'asks' && options.asksEmailIntakeMode) return NewAsksEmailIntakePage.preload()
  if (page === 'asks' && options.asksIntegrationId) return AsksSlackSettingsPage.preload()
  if (['ai', 'ai-agent', 'code-intelligence', 'triage-intelligence', 'ai-summaries', 'ai-updates', 'installed-agents', 'coding-sessions', 'coding-environments', 'initiatives', 'documents', 'customer-requests', 'releases', 'pulse', 'asks', 'emojis', 'integrations'].includes(page)) return FeatureSettingsPage.preload()
}

/** The sidebar entry a settings page highlights: AI & agents covers its sub-pages and the workspace Agents page. */
function settingsNavPage(page: SettingsPageId): SettingsPageId {
  return ["ai-agent", "code-intelligence", "triage-intelligence", "ai-summaries", "ai-updates", "installed-agents", "coding-sessions", "coding-environments"].includes(page) ? "ai" : page;
}

type StoredSettings = {
  values: Record<string, string | boolean>;
  lists: Record<string, SettingListItem[]>;
};
type SettingListItem = {
  id: string;
  name: string;
  description?: string;
  color?: string;
};

type SettingsPageProps = {
  data: BootstrapData;
  page: SettingsPageId;
  notificationChannel?: NotificationSettingsView;
  onNavigateNotification?: (channel?: NotificationSettingsView) => void;
  apiKeyMode?: "new" | "detail" | "edit";
  apiKeyId?: string;
  signingKeyMode?: "new";
  teamKey?: string;
  teamSection?: TeamSettingsSection;
  releasePipelineMode?: "new" | "edit";
  workspaceView?: "welcome-message";
  accountView?: "coding-tools";
  apiView?: "keys";
  usageView?: UsageSettingsView;
  onOpenUsageView?: (view?: UsageSettingsView) => void;
  /** The workspace on screen is a cached snapshot that no bootstrap has confirmed yet. */
  snapshotPending?: boolean;
  webhookId?: string;
  releasePipelineSlug?: string;
  integrationProvider?: IntegrationProvider;
  integrationSlug?: string;
  jiraSyncMode?: "new" | "edit";
  jiraProjectId?: string;
  onOpenJiraSyncNew?: () => void;
  onOpenJiraSyncEdit?: (jiraProjectId: string) => void;
  asksIntegrationId?: string;
  asksEmailIntakeMode?: "new" | "edit";
  asksEmailIntakeId?: string;
  onOpenAsksSlack?: (integrationId: string) => void;
  onOpenAsksEmailIntake?: (addressId?: string) => void;
  onOpenWelcomeMessage?: () => void;
  onOpenCodingTools?: () => void;
  identityProviderId?: string;
  applicationId?: string;
  applicationMode?: "detail" | "edit";
  issueTemplateMode?: "new" | "new-form" | "edit";
  issueTemplateId?: string;
  projectTemplateMode?: "new" | "edit";
  projectTemplateId?: string;
  agentSkillMode?: "new" | "edit";
  agentSkillId?: string;
  onWorkspaceLeft?: () => void;
  onBack: () => void;
  onNavigate: (
    page: SettingsPageId,
    teamKey?: string,
    teamSection?: TeamSettingsSection,
    teamSubPath?: string,
  ) => void;
  teamSubPath?: string;
  onCreateAPIKey?: () => void;
  onCreateSigningKey?: () => void;
  onOpenAPIKey?: (key: APIKey) => void;
  onEditAPIKey?: (key: APIKey) => void;
  onLogout?: () => Promise<void>;
  onNavigateAgent?: () => void;
  onOpenAgentHistory?: () => void;
  onCreateReleasePipeline: () => void;
  onOpenReleasePipeline: (pipeline: ReleasePipeline) => void;
  onOpenIntegration: (provider: IntegrationProvider | string) => void;
  onCreateIssueTemplate: (form: boolean) => void;
  onOpenIssueTemplate: (template: IssueTemplate) => void;
  onDuplicateIssueTemplate: (template: IssueTemplate) => void;
  onCreateProjectTemplate: () => void;
  onOpenProjectTemplate: (template: ProjectTemplate) => void;
  onDuplicateProjectTemplate: (template: ProjectTemplate) => void;
  onCreateTeam: () => void;
  /** Settings › Teams › Create a new team: the form replaces the page body (the sidebar keeps Teams highlighted). */
  teamCreate?: {
    parentTeamId?: string;
    initialName?: string;
    onBack: () => void;
    onCreate: (input: TeamCreateInput) => Promise<void>;
    onCreated: (key: string) => void;
  };
  onWorkspaceUpdate: (input: WorkspaceMutationInput) => Promise<void>;
  onWorkspaceDelete: () => Promise<void>;
  onSettingsUpdate: (
    settings: Record<string, unknown>,
  ) => Promise<Record<string, unknown>>;
  onReload: () => Promise<void>;
};

type NavItem = { id: SettingsPageId; label: string; glyph: SettingsNavGlyphName };
const NAV: { title: string; items: NavItem[] }[] = [
  {
    title: "Personal",
    items: [
      { id: "preferences", label: "Preferences", glyph: "preferences" },
      { id: "profile", label: "Profile", glyph: "profile" },
      { id: "notifications", label: "Notifications", glyph: "notifications" },
      { id: "code-and-reviews", label: "Code & reviews", glyph: "code" },
      { id: "account-security", label: "Security & access", glyph: "accountSecurity" },
      { id: "connections", label: "Connected accounts", glyph: "connections" },
      { id: "agents", label: "Agent personalization", glyph: "agents" },
    ],
  },
  {
    title: "Issues",
    items: [
      { id: "issue-labels", label: "Labels", glyph: "labels" },
      { id: "issue-templates", label: "Templates", glyph: "templates" },
      { id: "sla", label: "SLAs", glyph: "sla" },
    ],
  },
  {
    title: "Projects",
    items: [
      { id: "project-labels", label: "Labels", glyph: "labels" },
      { id: "project-templates", label: "Templates", glyph: "templates" },
      { id: "project-statuses", label: "Statuses", glyph: "projectStatuses" },
      { id: "project-updates", label: "Updates", glyph: "projectUpdates" },
    ],
  },
  {
    title: "Features",
    items: [
      { id: "ai", label: "AI & agents", glyph: "ai" },
      { id: "loops", label: "Loops", glyph: "loops" },
      { id: "initiatives", label: "Initiatives", glyph: "initiatives" },
      { id: "documents", label: "Documents", glyph: "documents" },
      { id: "customer-requests", label: "Customer requests", glyph: "customerRequests" },
      { id: "releases", label: "Releases", glyph: "releases" },
      { id: "pulse", label: "Pulse", glyph: "pulse" },
      { id: "asks", label: "Asks", glyph: "asks" },
      { id: "emojis", label: "Emojis", glyph: "emojis" },
    ],
  },
  {
    // The reference app: its own section. Members see "Integrations"; admins "All
    // integrations" followed by each enabled integration (EnabledIntegrationNav).
    title: "Integrations",
    items: [{ id: "integrations", label: "Integrations", glyph: "integrations" }],
  },
  {
    title: "Administration",
    items: [
      { id: "workspace", label: "Workspace", glyph: "workspace" },
      { id: "teams", label: "Teams", glyph: "teams" },
      { id: "members", label: "Members", glyph: "members" },
      { id: "permissions", label: "Permissions", glyph: "permissions" },
      { id: "security", label: "Security", glyph: "security" },
      { id: "mcps", label: "MCP connectors", glyph: "mcp" },
      { id: "api", label: "API", glyph: "code" },
      { id: "applications", label: "Applications", glyph: "applications" },
      { id: "usage", label: "Usage & limits", glyph: "usage" },
      { id: "import-export", label: "Import & export", glyph: "importExport" },
    ],
  },
];

const DEFAULT_VALUES: StoredSettings["values"] = {
  homeView: "Flow Agent (default)",
  displayNames: "Full name",
  firstDay: "",
  emoticons: true,
  sendComments: "Enter",
  fontSize: "Default",
  pointerCursor: false,
  underlineLinks: false,
  disableAnimatedImages: false,
  interfaceTheme: "System preference",
  lightTheme: "Light",
  darkTheme: "Dark",
  desktopLinks: false,
  autoAssign: false,
  assignStarted: false,
  notificationEmail: true,
  notificationDesktop: true,
  notificationSound: true,
  notificationDigest: "Daily",
  reviewAutoAssign: true,
  branchFormat: "{identifier}-{title}",
  codeReviewsEnabled: true,
  autoConvertDrafts: false,
  mergeStrategy: "Squash and merge",
  codeTheme: "Match interface theme",
  codeFont: "12px, Regular, Default",
  reviewCommentsFilter: "Exclude Bots",
  reviewRequests: true,
  githubTeamReviewRequests: true,
  checksMergeQueue: true,
  requireSignedCommits: false,
  gitAttachmentFormat: "Title",
  gitBranchMoveStarted: true,
  codingToolMoveStarted: true,
  changelogUpdates: true,
  changelogNewsletter: false,
  marketingUpdates: false,
  inviteAcceptedUpdates: true,
  privacyUpdates: true,
  dpaUpdates: false,
  passkeys: false,
  agentEnabled: true,
  agentInstructions: "",
};

export function SettingsPage(props: SettingsPageProps) {
  const { locale, t } = useI18n();
  const phoneLayout = usePhoneLayout();
  const desktop = useDesktopSettings();
  const [query, setQuery] = useState("");
  const [mobileNav, setMobileNav] = useState(false);
  const [shortcutsOpen, setShortcutsOpen] = useState(false);
  const [sidebarCustomizationOpen, setSidebarCustomizationOpen] =
    useState(false);
  const mainRef = useRef<HTMLElement | null>(null);
  const searchInputRef = useRef<HTMLInputElement | null>(null);
  const searchResultsRef = useRef<HTMLDivElement | null>(null);
  const sidebarRef = useRef<HTMLElement | null>(null);
  // Opening a page deep in the nav (direct link, search result) reveals its
  // item (centered), like the reference sidebar; visible items stay put.
  useEffect(() => {
    const nav = sidebarRef.current?.querySelector<HTMLElement>("nav");
    const active = nav?.querySelector<HTMLElement>(".active");
    if (!nav || !active) return;
    const navBox = nav.getBoundingClientRect();
    const box = active.getBoundingClientRect();
    if (box.top < navBox.top + 29 || box.bottom > navBox.bottom - 4) {
      nav.scrollTop += box.top - navBox.top - (navBox.height - box.height) / 2;
    }
  }, [props.page, props.teamKey, props.teamSection]);
  const searchTargetRequestRef = useRef(0);
  const sidebarCustomization = useSidebarCustomizationState(props.data.viewer.id);
  const [settings, setSettings] = useUserStoredSettings(props.data);
  // The reference app: "Team creation" (Settings → Security) defaults to all members.
  const canCreateTeam = roleAllowed(props.data.viewerRole, props.data.workspaceSettings?.teamCreatePermission);
  // The reference app's link under "Your teams" reads "Join or create a team" while there are teams to join (it opens the teams page).
  const canJoinTeam = props.data.viewerRole !== "guest" && (props.data.teams ?? []).some(team => !team.retiredAt && !team.private
    && !(props.data.teamMembers ?? []).some(member => member.teamId === team.id && member.userId === props.data.viewer.id)
    && props.data.teamSettings?.[team.id]?.access !== "private"
    && (!props.data.teamSettings?.[team.id]?.membershipRestriction || props.data.teamSettings?.[team.id]?.membershipRestriction === "open")
    && !teamJoinRefused(props.data, team));
  const joinOrCreateNavigator = useContext(UNSAFE_NavigationContext)?.navigator;
  // Like the reference drawer, a team's entry is current only on its overview; its sub-pages leave the entry plain.
  const teamNavActive = (teamKey: string) => props.page === "team" && (props.teamSection ?? "overview") === "overview" && props.teamKey?.toLowerCase() === teamKey.toLowerCase();
  const allSidebarTeams = useMemo(() => settingsSidebarTeams(props.data, ""), [props.data]);
  const sidebarTeams = allSidebarTeams;
  // Levels whose tree line runs on past a team's row to a later sibling (desktop sidebar tree).
  const sidebarTeamGuides = useMemo(() => treeGuideLevels(sidebarTeams.map(item => item.depth)), [sidebarTeams]);
  const visible = useMemo(
    () => {
      const sections = NAV.map((section) => ({
        ...section,
        items: section.items
          .filter((item) => workspaceSettingsAccess(props.data, item.id) !== "hidden")
          .map((item) => item.id === "integrations" && isWorkspaceAdmin(props.data) ? { ...item, label: "All integrations" } : item),
      })).filter((section) => section.items.length);
      return sections;
    },
    [props.data],
  );
  const accessiblePageIds = useMemo(
    () => new Set(visible.flatMap(section => section.items.map(item => item.id))),
    [visible],
  );
  // Entries about the chat platform name Lark or Feishu when it is the deployment's platform.
  const searchChat = useChatPlatform(props.data);
  const searchChatName = searchChat.name;
  const searchTranslate = useCallback((value: string) => t(value).replaceAll("{name}", () => searchChatName), [t, searchChatName]);
  const searchablePages = useMemo(
    () => chatPlatformSearchPages(SETTINGS_SEARCH_PAGES, searchChat.platform).filter(page => accessiblePageIds.has(page.id)),
    [accessiblePageIds, searchChat.platform],
  );
  const settingsSearchIndex = useMemo(
    () => createSettingsSearchIndex(searchablePages, searchTranslate),
    [searchablePages, searchTranslate],
  );
  const searchResults = useMemo(
    () => settingsSearchIndex.search(query),
    [query, settingsSearchIndex],
  );
  const searchableTeams = useMemo(
    () => allSidebarTeams.map(({ team }) => ({ key: team.key, name: team.name })),
    [allSidebarTeams],
  );
  const teamSearchResults = useMemo(
    () => searchTeams(query, searchableTeams, t, locale),
    [locale, query, searchableTeams, t],
  );
  const searchPageMeta = useMemo(
    () => Object.fromEntries(visible.flatMap(section => section.items.map(item => [
      item.id,
      {
        id: item.id,
        title: item.label,
        section: section.title,
        icon: <SettingsNavGlyph name={item.glyph} size={14}/>,
      },
    ]))),
    [visible],
  );
  const trimmedQuery = query.trim();
  const scrollToSearchTarget = useCallback((targetTitle: string) => {
    const request = ++searchTargetRequestRef.current;
    const scrollToTarget = (attempt = 0) => {
      window.setTimeout(() => {
        if (request !== searchTargetRequestRef.current) return;
        const target = findSettingsSearchTarget(searchTranslate(targetTitle));
        if (target) {
          target.scrollIntoView({ behavior: "smooth", block: "center" });
          target.classList.add("settings-search-target");
          window.setTimeout(() => target.classList.remove("settings-search-target"), 1600);
        } else if (attempt < 12) {
          scrollToTarget(attempt + 1);
        }
      }, attempt ? 80 : 0);
    };
    scrollToTarget();
  }, [searchTranslate]);
  const selectSearchResult = useCallback((result: (typeof searchResults)[number]) => {
    props.onNavigate(result.page);
    if (result.targetTitle) {
      scrollToSearchTarget(result.targetTitle);
    }
  }, [props, scrollToSearchTarget]);
  const selectSearchTeam = useCallback((teamKey: string, section?: TeamSettingsSection, targetTitle?: string) => {
    props.onNavigate("team", teamKey, section);
    if (targetTitle) scrollToSearchTarget(targetTitle);
  }, [props, scrollToSearchTarget]);
  const moveSearchFocus = useCallback((delta: number) => {
    const items = Array.from(searchResultsRef.current?.querySelectorAll<HTMLButtonElement>("[data-settings-search-result]") ?? []);
    if (!items.length) return;
    const active = document.activeElement;
    const index = items.indexOf(active as HTMLButtonElement);
    const next = index < 0
      ? delta > 0 ? 0 : items.length - 1
      : (index + delta + items.length) % items.length;
    items[next]?.focus();
  }, []);
  const setValue = (key: string, value: string | boolean) => {
    if (Object.is(settings.values[key], value)) return;
    setSettings((current) => ({
      ...current,
      values: { ...current.values, [key]: value },
    }));
  };
  // Nested settings routes should always start at the top of their content.
  useEffect(() => {
    const main = mainRef.current;
    if (!main) return;
    if (typeof main.scrollTo === "function") {
      main.scrollTo({ top: 0, left: 0 });
    } else {
      main.scrollTop = 0;
      main.scrollLeft = 0;
    }
  }, [
    props.page,
    props.apiKeyMode,
    props.signingKeyMode,
    props.teamKey,
    props.teamSection,
    props.issueTemplateMode,
    props.issueTemplateId,
    props.projectTemplateMode,
    props.projectTemplateId,
    props.agentSkillMode,
    props.agentSkillId,
    props.releasePipelineMode,
    props.releasePipelineSlug,
    props.integrationProvider,
    props.integrationSlug,
  ]);
  useEffect(() => {
    const focusSearch = (event: globalThis.KeyboardEvent) => {
      if (event.key !== "/" || event.metaKey || event.ctrlKey || event.altKey) return;
      if (isTextEditingTarget(event.target)) return;
      event.preventDefault();
      searchInputRef.current?.focus();
    };
    window.addEventListener("keydown", focusSearch);
    return () => window.removeEventListener("keydown", focusSearch);
  }, []);
  return (
    <>
      <div className="settings-app">
        <aside ref={sidebarRef} className={`settings-sidebar${mobileNav ? " open" : ""}`}>
          {desktop ? <a className="settings-back" href={`/${encodeURIComponent(props.data.workspace.urlKey)}`} onClick={event => { if (!event.metaKey && !event.ctrlKey && !event.shiftKey && !event.altKey) { event.preventDefault(); props.onBack(); } }}><SettingsBackChevronGlyph size={14}/>{t('Back to app')}</a> : <button className="settings-back" onClick={props.onBack}>
            {phoneLayout ? <SettingsBackChevronGlyph size={14} /> : <ArrowLeft size={16} />}
            {t("Back to app")}
          </button>}
          <label className="settings-search">
            <SettingsSearchGlyph size={16} />
            <input
              aria-label={t("Search…")}
              aria-controls="settings-search-results"
              aria-expanded={Boolean(trimmedQuery)}
              placeholder={t("Search…")}
              ref={searchInputRef}
              value={query}
              onChange={(event) => setQuery(event.target.value)}
              onKeyDown={(event) => {
                if (event.key === "ArrowDown" || event.key === "ArrowUp") {
                  event.preventDefault();
                  moveSearchFocus(event.key === "ArrowDown" ? 1 : -1);
                } else if (event.key === "Enter" && document.activeElement !== searchInputRef.current) {
                  event.preventDefault();
                  (document.activeElement as HTMLElement | null)?.click();
                } else if (event.key === "Escape") {
                  event.preventDefault();
                  event.stopPropagation();
                  if (query.length > 0) setQuery("");
                  else searchInputRef.current?.blur();
                }
              }}
            />
            {query && (
              <button aria-label="Clear search" onClick={() => { setQuery(""); searchInputRef.current?.focus(); }}>
                <X size={13} />
              </button>
            )}
          </label>
          <nav
            aria-label="Settings navigation"
            onKeyDown={(event) => {
              if (!trimmedQuery) return;
              if (event.key === "ArrowDown" || event.key === "ArrowUp") {
                event.preventDefault();
                moveSearchFocus(event.key === "ArrowDown" ? 1 : -1);
              } else if (event.key === "Escape") {
                event.preventDefault();
                event.stopPropagation();
                setQuery("");
                searchInputRef.current?.focus();
              }
            }}
            ref={trimmedQuery ? searchResultsRef : undefined}
          >
            {trimmedQuery ? (
              <div id="settings-search-results">
                <SettingsSearchResults
                  onSelectPage={page => props.onNavigate(page)}
                  onSelectResult={selectSearchResult}
                  onSelectTeam={selectSearchTeam}
                  pageMeta={searchPageMeta}
                  query={trimmedQuery}
                  results={searchResults}
                  teamResults={teamSearchResults}
                  format={text => text.replaceAll("{name}", () => searchChatName)}
                />
              </div>
            ) : visible.map((section) => (
              <section key={section.title}>
                <h2><span>{t(section.title)}</span></h2>
                {section.title === "Integrations" && isWorkspaceAdmin(props.data) ? (
                  <EnabledIntegrationNav
                    data={props.data}
                    onIntegrationsPage={props.page === "integrations"}
                    provider={props.integrationProvider}
                    slug={props.integrationSlug}
                    onOpenAll={() => { props.onNavigate("integrations"); setMobileNav(false); }}
                    onOpen={(target) => { props.onOpenIntegration(target); setMobileNav(false); }}
                  />
                ) : section.items.map((item) => (
                  <SettingsNavButton
                    key={item.id}
                    href={desktop ? settingsPath(props.data.workspace.urlKey, item.id) : undefined}
                    item={item}
                    active={settingsNavPage(props.page) === item.id}
                    onClick={() => {
                      props.onNavigate(item.id);
                      setMobileNav(false);
                    }}
                  />
                ))}
              </section>
            ))}
            {!trimmedQuery && props.data.viewerRole !== "guest" && (
              <section>
                <h2><span>{t("Your teams")}</span></h2>
                {sidebarTeams.map(({ team, depth }, index) => (
                    <button
                      key={team.id}
                      data-depth={depth}
                      data-has-children={sidebarTeams[index + 1]?.depth > depth ? "" : undefined}
                      style={{ "--team-depth": Math.min(depth, 6), "--team-inset": `${settingsTeamIndent(depth)}px` } as CSSProperties}
                      aria-current={teamNavActive(team.key) ? 'page' : undefined}
                      className={teamNavActive(team.key) ? "active" : ""}
                      onClick={() => { props.onNavigate("team", team.key); setMobileNav(false); }}
                      onPointerEnter={() => { void TeamWorkflowSettings.preload().catch(() => undefined); }}
                      onFocus={() => { void TeamWorkflowSettings.preload().catch(() => undefined); }}
                    >
                      <span
                        className="settings-team-icon"
                        style={{ color: team.color }}
                      >
                        <ViewGlyph
                          color={team.color}
                          icon={team.icon || "Team"}
                        />
                      </span>
                      <span data-i18n-ignore>{team.name}</span>
                      {/* after the name: the drawer locators count the icon and name spans */}
                      {(depth > 0 || sidebarTeams[index + 1]?.depth > depth) && <span className="settings-nav-team-tree" aria-hidden="true">
                        {sidebarTeamGuides[index].filter(level => level < depth).map(level => <i key={level} data-continues="" style={settingsTeamGuideOffsets(level, depth) as CSSProperties}/>)}
                        {depth > 0 && <i data-continues={sidebarTeamGuides[index].includes(depth) ? "" : undefined} style={settingsTeamGuideOffsets(depth, depth) as CSSProperties}/>}
                        {depth > 0 && <TreeCurve style={settingsTeamGuideOffsets(depth, depth) as CSSProperties}/>}
                        {sidebarTeams[index + 1]?.depth > depth && <i data-stub="" style={settingsTeamGuideOffsets(depth + 1, depth) as CSSProperties}/>}
                      </span>}
                    </button>
                  ))}
                {canCreateTeam && !query.trim() && (
                  <button onClick={canJoinTeam ? () => { joinOrCreateNavigator?.push(teamsPath(props.data.workspace.urlKey)); setMobileNav(false); } : props.onCreateTeam}>
                    <FlowGlyph name="plus" size={14} className="settings-nav-create-glyph" />
                      <span>{t(canJoinTeam ? "Join or create a team" : "Create a team")}</span>
                  </button>
                )}
              </section>
            )}
          </nav>
          <footer className="settings-sidebar-footer">
            <HelpMenu
              onSettings={() => { props.onNavigate("preferences"); setMobileNav(false); }}
              onShortcuts={() => setShortcutsOpen(true)}
            />
          </footer>
        </aside>
        <button
          className={`settings-sidebar-scrim${mobileNav ? " open" : ""}`}
          aria-label={t("Close settings navigation")}
          onClick={() => setMobileNav(false)}
        />
        <main ref={mainRef} className="settings-main" data-settings-page={props.page} data-team-section={props.teamSection}>
          <header className="settings-mobile-header">
            <button
              className="settings-mobile-menu"
              aria-label={t("Settings navigation")}
              onClick={() => setMobileNav(true)}
            >
              <SettingsMobileMenuGlyph />
            </button>
            <button
              type="button"
              className="settings-mobile-settings-link"
              onClick={props.onBack}
            >
              <SettingsMobileBackGlyph />
              <span>{t("Settings")}</span>
            </button>
          </header>
          <div className="settings-mobile-content-gap" aria-hidden="true" />
          <div className="settings-content">
            <Suspense fallback={<SettingsPageFallback />}>
              <SettingsBody
                {...props}
                settings={settings}
                setSettings={setSettings}
                setValue={setValue}
                onCustomizeSidebar={() => setSidebarCustomizationOpen(true)}
              />
            </Suspense>
          </div>
          {props.page !== "team" && adminHintsApply(props.data, props.page) && (
            <AdminOnlyHint
              containerRef={mainRef}
              page={props.page}
              readOnly={settingsBodyAccess(props).kind === "read"}
              workspaceSlug={props.data.workspace.urlKey}
            />
          )}
        </main>
      </div>
      {(props.onNavigateAgent || props.onOpenAgentHistory) && (
        <div className="bottom-agent">
          {props.onNavigateAgent && (
            <button type="button" aria-label="Agent" onClick={props.onNavigateAgent}>
              <AgentCursorGlyph size={14} />
              <span>Agent</span>
            </button>
          )}
          {props.onOpenAgentHistory && (
            <button type="button" aria-label="Chat history" onClick={props.onOpenAgentHistory}>
              <AgentHistoryGlyph size={14} />
            </button>
          )}
        </div>
      )}
      <KeyboardShortcutsDialog open={shortcutsOpen} onOpenChange={setShortcutsOpen} />
      <SidebarCustomization
        open={sidebarCustomizationOpen}
        onOpenChange={setSidebarCustomizationOpen}
        preferences={sidebarCustomization.preferences}
        order={sidebarCustomization.order}
        badgeStyle={sidebarCustomization.badgeStyle}
        onBadgeStyleChange={sidebarCustomization.setBadgeStyle}
        onChange={sidebarCustomization.setPreferences}
        onReorder={sidebarCustomization.reorder}
      />
    </>
  );
}

function findSettingsSearchTarget(title: string) {
  const expected = normalizeSettingsSearchText(title);
  const candidates = Array.from(document.querySelectorAll<HTMLElement>(".settings-row, .settings-section, .feature-row, .feature-section"));
  const labelFor = (candidate: HTMLElement) => {
    const selector = candidate.matches(".feature-row") ? ":scope > div > strong"
      : candidate.matches(".feature-section") ? ":scope > header > h2"
      : candidate.matches(".settings-section") ? ":scope > h3" : ".settings-row-copy > strong";
    return normalizeSettingsSearchText(candidate.querySelector(selector)?.textContent ?? "");
  };
  const exact = candidates.find(candidate => labelFor(candidate) === expected);
  if (exact) return exact;
  return candidates.find(candidate => labelFor(candidate).startsWith(expected)) ?? null;
}

function normalizeSettingsSearchText(value: string) {
  return value
    .replaceAll("…", "")
    .replace(/\s+/g, " ")
    .trim()
    .toLocaleLowerCase();
}

function isTextEditingTarget(target: EventTarget | null) {
  if (!(target instanceof HTMLElement)) return false;
  return target.isContentEditable ||
    target instanceof HTMLInputElement ||
    target instanceof HTMLTextAreaElement ||
    target instanceof HTMLSelectElement;
}

function SettingsPageFallback() {
  const { t } = useI18n();
  return (
    <div className="settings-loading" aria-label={t("Loading settings")}>
      <span />
      <span />
      <span />
    </div>
  );
}

function SettingsNavButton({
  item,
  active,
  onClick,
  href,
}: {
  item: NavItem;
  active: boolean;
  onClick: () => void;
  href?: string;
}) {
  const { t } = useI18n();
  if (href) return <a href={href} aria-current={active ? 'page' : undefined} className={`settings-nav-link${active ? ' active' : ''}`} onPointerEnter={() => { void preloadSettingsPage(item.id).catch(() => undefined); }} onFocus={() => { void preloadSettingsPage(item.id).catch(() => undefined); }} onClick={event => { if (!event.metaKey && !event.ctrlKey && !event.shiftKey && !event.altKey) { event.preventDefault(); onClick(); } }}><SettingsNavGlyph name={item.glyph}/><span>{t(item.label)}</span></a>;
  return (
    <button aria-current={active ? "page" : undefined} className={active ? "active" : ""} onPointerEnter={() => { void preloadSettingsPage(item.id).catch(() => undefined); }} onFocus={() => { void preloadSettingsPage(item.id).catch(() => undefined); }} onClick={onClick}>
      <SettingsNavGlyph name={item.glyph} />
      <span>{t(item.label)}</span>
    </button>
  );
}

function SettingsBody(
  props: SettingsPageProps & {
    settings: StoredSettings;
    setSettings: React.Dispatch<React.SetStateAction<StoredSettings>>;
    setValue: (key: string, value: string | boolean) => void;
    onCustomizeSidebar: () => void;
  },
) {
  const { t } = useI18n();
  const chat = useChatPlatform(props.data);
  if (props.teamCreate) return <TeamCreateSettings data={props.data} {...props.teamCreate} />;
  const access = settingsBodyAccess(props);
  if (access.kind === "hidden" && access.team && props.teamSection === "security" && props.teamKey)
    return <TeamOverviewRedirect teamKey={props.teamKey} onNavigate={props.onNavigate} />;
  if (access.kind === "hidden")
    return access.team ? (
      <div className="settings-empty" role="status">
        <ShieldCheck size={28} />
        <h3>{t("You need permission to view this team’s settings.")}</h3>
      </div>
    ) : (
      // The reference app answers an administration URL a member cannot open with "Not found".
      <div className="settings-shortcuts-not-found" role="status">
        <NotFoundArt />
        <strong>{t("Not found")}</strong>
        <span>{t(hiddenSettingsMessage(props.page))}</span>
      </div>
    );
  // Forms and editors copy the record they edit when they mount. The page painted from a cached workspace snapshot
  // mounts them again once the confirming bootstrap arrives, so none of them keeps the cached copy.
  const body = <SettingsBodyContent key={props.snapshotPending ? "cached" : "confirmed"} {...props} />;
  return access.kind === "read" ? <ReadOnlySettings notice={access.notice} name={chat.name} banner={props.page === "team"}>{body}</ReadOnlySettings> : body;
}

/** The reference app sends members without access to a team section back to the team overview. */
function TeamOverviewRedirect({ teamKey, onNavigate }: { teamKey: string; onNavigate: SettingsPageProps["onNavigate"] }) {
  useEffect(() => {
    onNavigate("team", teamKey);
  }, [onNavigate, teamKey]);
  return null;
}

type DirectTeamSettings = { team: Team; settings: TeamSettings; members: TeamMember[] };

function TeamSettingsRoute({ data, teamKey, teamSection, teamSubPath, onNavigate, onReload }: Pick<SettingsPageProps, "data" | "teamKey" | "teamSection" | "teamSubPath" | "onNavigate" | "onReload">) {
  const { t } = useI18n();
  const listed = data.teams.find(team => team.key.toLowerCase() === teamKey?.toLowerCase());
  const ref = !listed && isWorkspaceAdmin(data) ? teamKey : undefined;
  const workspace = data.workspace.urlKey;
  const [direct, setDirect] = useState<DirectTeamSettings | null>();
  const [reload, setReload] = useState(0);
  useEffect(() => {
    if (!ref) return;
    const controller = new AbortController();
    const options = { headers: { "X-Workspace-Key": workspace }, signal: controller.signal };
    // A team can be absent from the directory and still have addressable settings.
    void request<Team>(`/api/teams/${encodeURIComponent(ref)}`, options).then(async team => {
      const path = `/api/teams/${encodeURIComponent(team.id)}`;
      const [settings, members] = await Promise.all([
        request<TeamSettings>(`${path}/settings`, options),
        request<TeamMember[]>(`${path}/members`, options),
      ]);
      if (!controller.signal.aborted) setDirect({ team, settings, members });
    }).catch(error => {
      if (controller.signal.aborted) return;
      setDirect(null);
      if (!(error instanceof ApiError) || (error.status !== 404 && error.status !== 403)) {
        toast.error(error instanceof Error ? error.message : t("Could not load team settings"));
      }
    });
    return () => controller.abort();
  }, [ref, workspace, reload, t]);
  const point = ref ? direct : undefined;
  const team = listed ?? point?.team;
  if (!team) return ref && point === undefined
    ? <LoadingContainer loading />
    : <div className="settings-empty"><h3>{t("Team not found")}</h3></div>;
  const settingsData = point ? {
    ...data,
    teams: [...data.teams, team],
    teamSettings: { ...data.teamSettings, [team.id]: point.settings },
    teamMembers: [...data.teamMembers, ...point.members],
  } : data;
  return (
    <TeamWorkflowSettings
      data={settingsData}
      team={team}
      section={teamSection ?? "overview"}
      subPath={teamSubPath}
      onNavigate={(section, subPath) => onNavigate("team", team.key, section, subPath)}
      onOpenTeams={() => onNavigate("teams")}
      onReload={async () => {
        await onReload();
        if (point) setReload(value => value + 1);
      }}
    />
  );
}

type SettingsBodyAccess = { kind: "hidden"; team: boolean } | { kind: "read"; notice: string } | { kind: "edit" };

function settingsBodyAccess(props: SettingsPageProps): SettingsBodyAccess {
  const { page, data } = props;
  if (page === "team") {
    const team = data.teams.find((item) => item.key.toLowerCase() === props.teamKey?.toLowerCase());
    // Unknown teams fall through to the "Team not found" state.
    if (!team) return { kind: "edit" };
    const section = props.teamSection ?? "overview";
    const access = teamSettingsAccess(data, team.id, section);
    if (access === "hidden") return { kind: "hidden", team: true };
    // The overview is a navigation hub; it disables owner-only actions itself.
    if (access === "read" && section !== "overview") return { kind: "read", notice: teamReadOnlyNotice(section) };
    return { kind: "edit" };
  }
  const access = workspaceSettingsAccess(data, page);
  if (access === "hidden") return { kind: "hidden", team: false };
  if (access === "read") return { kind: "read", notice: workspaceReadOnlyNotice(page) };
  if (isWorkspaceAdmin(data)) return { kind: "edit" };
  // Members may browse the integrations directory and Asks, but configuring an
  // integration or an Asks intake is an admin operation (the reference app: integrationManagement).
  if (page === "integrations" && (props.integrationProvider || props.integrationSlug) && props.integrationSlug !== "enabled")
    return { kind: "read", notice: "Only workspace admins can configure this" };
  if (page === "asks" && (props.asksIntegrationId || props.asksEmailIntakeMode || props.asksEmailIntakeId))
    return { kind: "read", notice: "You do not have permission to change Asks settings" };
  return { kind: "edit" };
}

/**
 * Read-only settings: every control is disabled. Workspace pages explain it on
 * hover like the reference app (AdminOnlyHint); team pages keep the notice above the fields.
 */
function ReadOnlySettings({ notice, name, banner, children }: { notice: string; name: string; banner: boolean; children: ReactNode }) {
  const { t } = useI18n();
  // Notices name the deployment's chat platform as {name}.
  const text = t(notice).replaceAll("{name}", () => name);
  // A stable element (not state) so Suspense re-attaching refs cannot loop.
  const [crumbSlot] = useState(() => document.createElement("div"));
  return (
    <div className="settings-read-only">
      <div
        className="settings-read-only-crumb"
        ref={(element) => {
          if (element && crumbSlot.parentNode !== element) element.appendChild(crumbSlot);
        }}
      />
      {banner && (
        <p className="settings-read-only-notice" role="note">
          <Lock size={14} aria-hidden />
          <span>{text}</span>
        </p>
      )}
      <fieldset disabled className="settings-read-only-fields" aria-label={text} data-read-only-notice={notice}>
        <SettingsReadOnlyCrumbSlot.Provider value={crumbSlot}>
          {children}
        </SettingsReadOnlyCrumbSlot.Provider>
      </fieldset>
    </div>
  );
}

function SettingsBodyContent(
  props: SettingsPageProps & {
    settings: StoredSettings;
    setSettings: React.Dispatch<React.SetStateAction<StoredSettings>>;
    setValue: (key: string, value: string | boolean) => void;
    onCustomizeSidebar: () => void;
  },
) {
  const { t } = useI18n();
  const { page } = props;
  if (page === 'shortcuts') return <div className="settings-shortcuts-not-found" role="status"><NotFoundArt/><strong>{t('Not found')}</strong><span>{t('We could not find the page you were looking for')}</span></div>;
  if (props.agentSkillMode)
    return (
      <AgentSkillEditor
        data={props.data}
        id={props.agentSkillId}
        mode={props.agentSkillMode}
        onCancel={() => props.onNavigate("agents")}
        onReload={props.onReload}
      />
    );
  if (page === "code-and-reviews" && props.accountView === "coding-tools")
    return (
      <CodingToolsSettingsPage
        data={props.data}
        onBack={() => props.onNavigate("code-and-reviews")}
        onReload={props.onReload}
      />
    );
  if (isPersonalSettingsPage(page))
    return (
      <PersonalSettings
        onWorkspaceLeft={props.onWorkspaceLeft}
        onOpenCodingTools={props.onOpenCodingTools}
        page={page}
        notificationChannel={props.notificationChannel}
        onNavigateNotification={props.onNavigateNotification}
        apiKeyMode={props.apiKeyMode}
        apiKeyId={props.apiKeyId}
        signingKeyMode={props.signingKeyMode}
        data={props.data}
        values={props.settings.values}
        setValue={props.setValue}
        onNavigate={props.onNavigate}
        onCreateAPIKey={props.onCreateAPIKey}
        onCreateSigningKey={props.onCreateSigningKey}
        onOpenAPIKey={props.onOpenAPIKey}
        onEditAPIKey={props.onEditAPIKey}
        onLogout={props.onLogout}
        onReload={props.onReload}
        onBack={props.onBack}
        onCustomizeSidebar={props.onCustomizeSidebar}
      />
    );
  if (page === "issue-labels")
    return (
      <DomainLabelsSettings
        data={props.data}
        resourceType="issue"
        onReload={props.onReload}
      />
    );
  if (page === "project-labels")
    return (
      <DomainLabelsSettings
        data={props.data}
        resourceType="project"
        onReload={props.onReload}
      />
    );
  if (page === "initiative-labels")
    return (
      <DomainLabelsSettings
        data={props.data}
        resourceType="initiative"
        onReload={props.onReload}
      />
    );
  if (page === "project-statuses")
    return (
      <ProjectStatusesSettings data={props.data} onReload={props.onReload} />
    );
  if (page === "issue-templates")
    return (
      <TemplateSettings
        data={props.data}
        type="issue"
        mode={props.issueTemplateMode}
        templateId={props.issueTemplateId}
        onCreateIssue={props.onCreateIssueTemplate}
        onOpenIssue={props.onOpenIssueTemplate}
        onDuplicateIssue={props.onDuplicateIssueTemplate}
        onNavigateList={() => props.onNavigate("issue-templates")}
        onReload={props.onReload}
      />
    );
  if (page === "project-templates")
    return (
      <TemplateSettings
        data={props.data}
        type="project"
        mode={props.projectTemplateMode}
        templateId={props.projectTemplateId}
        onCreateProject={props.onCreateProjectTemplate}
        onOpenProject={props.onOpenProjectTemplate}
        onDuplicateProject={props.onDuplicateProjectTemplate}
        onNavigateList={() => props.onNavigate("project-templates")}
        onReload={props.onReload}
      />
    );
  if (page === "sla")
    return <SLASettings data={props.data} onReload={props.onReload} />;
  if (page === "project-updates")
    return (
      <ProjectUpdateSettings data={props.data} onReload={props.onReload} />
    );
  if (page === "workspace" && props.workspaceView === "welcome-message")
    return (
      <WelcomeMessageSettingsPage
        data={props.data}
        onBack={() => props.onNavigate("workspace")}
        onReload={props.onReload}
      />
    );
  if (page === "workspace") return <WorkspacePage {...props} />;
  if (page === "teams")
    return (
      <WorkspaceTeamsSettings
        data={props.data}
        onCreate={props.onCreateTeam}
        onOpen={(team) => props.onNavigate("team", team.key)}
        onReload={props.onReload}
      />
    );
  if (page === "members")
    return <WorkspaceMembersPage data={props.data} onReload={props.onReload} />;
  if (page === "audit-log") return <AuditLogSettings data={props.data} />;
  // OAuth application developer pages (Settings › API › New / <app> / <app>/edit, as the reference app routes them). The older
  // /settings/applications/<id> links of a developer application still open its page.
  const developerApplication =
    props.applicationId && (page === "api" || (page === "applications" && (props.applicationId === "new" || props.applicationMode === "edit" || props.data.oauthApplications.some((item) => item.id === props.applicationId))))
      ? props.applicationId
      : "";
  if (developerApplication === "new")
    return (
      <ApplicationCreatePage
        data={props.data}
        onReload={props.onReload}
        onBack={() => props.onNavigate("api")}
      />
    );
  if (developerApplication && props.applicationMode === "edit")
    return (
      <ApplicationEditPage
        data={props.data}
        applicationId={developerApplication}
        onReload={props.onReload}
        onBack={() => props.onNavigate("api")}
      />
    );
  if (developerApplication)
    return (
      <ApplicationDetailsPage
        data={props.data}
        applicationId={developerApplication}
        onReload={props.onReload}
        onBack={() => props.onNavigate("api")}
      />
    );
  if (page === "api")
    return (
      <ApiPage
        data={props.data}
        apiView={props.apiView}
        webhookId={props.webhookId}
        onNavigate={props.onNavigate}
        onReload={props.onReload}
      />
    );
  if (page === "applications" && props.applicationId)
    return <InstalledApplicationPage data={props.data} clientId={props.applicationId} onReload={props.onReload} />;
  if (page === "applications")
    return <InstalledApplicationsPage data={props.data} />;
  if (page === "usage")
    return <UsageSettings data={props.data} view={props.usageView} onReload={props.onReload} onOpenView={(view) => props.onOpenUsageView?.(view)} />;
  if (page === "import-export")
    return <ImportExportSettings key={`${props.data.workspace.id}:${props.data.viewer.id}`} data={props.data} onReload={props.onReload} />;
  if (page === "workflows")
    return <WorkflowAutomationSettings data={props.data} />;
  if (page === "releases" && props.releasePipelineMode) {
    const pipeline =
      props.releasePipelineMode === "edit"
        ? props.data.releasePipelines.find(
            (item) => item.slugId === props.releasePipelineSlug,
          )
        : undefined;
    if (props.releasePipelineMode === "edit" && !pipeline)
      return (
        <div className="settings-empty">
          <h3>{t("Release pipeline not found")}</h3>
        </div>
      );
    return (
      <PipelineEditorPage
        data={props.data}
        pipeline={pipeline}
        onCancel={() => props.onNavigate("releases")}
        onSaved={async () => {
          props.onNavigate("releases");
          refreshAfterConfirmedWrite(props.onReload);
        }}
        onCreated={async (created) => {
          props.onOpenReleasePipeline(created);
          refreshAfterConfirmedWrite(props.onReload);
        }}
        onChanged={props.onReload}
      />
    );
  }
  if (page === "integrations" && props.integrationSlug === "enabled")
    return (
      <EnabledIntegrationsSettingsPage
        data={props.data}
        onBack={() => props.onNavigate("integrations")}
        onOpenSlug={(slug) => props.onOpenIntegration(slug)}
        onReload={props.onReload}
      />
    );
  if (page === "integrations" && props.integrationProvider === "jira" && props.jiraSyncMode)
    return (
      <JiraSyncPage
        data={props.data}
        mode={props.jiraSyncMode}
        jiraProjectId={props.jiraProjectId}
        onBack={() => props.onOpenIntegration("jira")}
        onReload={props.onReload}
      />
    );
  if (page === "integrations" && props.integrationProvider === "jira")
    return (
      <JiraSettingsPage
        data={props.data}
        onBack={() => props.onNavigate("integrations")}
        onReload={props.onReload}
        onOpenSyncNew={() => props.onOpenJiraSyncNew?.()}
        onOpenSyncEdit={(jiraProjectId) => props.onOpenJiraSyncEdit?.(jiraProjectId)}
        onOpenConnectedAccounts={() => props.onNavigate("connections")}
      />
    );
  if (page === "integrations" && props.integrationProvider)
    return (
      <CodeIntegrationSettings
        provider={props.integrationProvider as "github" | "gitlab"}
        data={props.data}
        onBack={() => props.onNavigate("integrations")}
        onReload={props.onReload}
        onOpenConnectedAccounts={() => props.onNavigate("connections")}
      />
    );
  if (page === "integrations" && props.integrationSlug)
    return (
      <IntegrationSettingsPage
        slug={props.integrationSlug}
        data={props.data}
        onBack={() => props.onNavigate("integrations")}
        onReload={props.onReload}
      />
    );
  if (page === "asks" && (props.asksEmailIntakeMode === "new" || (props.asksEmailIntakeMode === "edit" && props.asksEmailIntakeId)))
    return (
      <NewAsksEmailIntakePage
        data={props.data}
        addressId={props.asksEmailIntakeMode === "edit" ? props.asksEmailIntakeId : undefined}
        onBack={() => props.onNavigate("asks")}
        onReload={props.onReload}
        onOpenAddress={props.onOpenAsksEmailIntake}
      />
    );
  if (page === "asks" && props.asksEmailIntakeId)
    return (
      <AsksEmailIntakeDetailPage
        data={props.data}
        addressId={props.asksEmailIntakeId}
        onBack={() => props.onNavigate("asks")}
        onReload={props.onReload}
      />
    );
  if (page === "asks" && props.asksIntegrationId)
    return (
      <AsksSlackSettingsPage
        data={props.data}
        integrationId={props.asksIntegrationId}
        onBack={() => props.onNavigate("asks")}
        onReload={props.onReload}
      />
    );
  if (page === "team") return <TeamSettingsRoute key={`${props.data.workspace.urlKey}:${props.teamKey}`} {...props} />;
  if (page === "security" && props.identityProviderId)
    return (
      <IdentityProviderSettingsPage
        data={props.data}
        providerId={props.identityProviderId}
        onReload={props.onReload}
        onBack={() => props.onNavigate("security")}
      />
    );
  if (page === "permissions")
    return <PermissionsPage data={props.data} onReload={props.onReload} />;
  if (page === "security")
    return (
      <>
        <SecurityPage data={props.data} onReload={props.onReload} onNavigate={props.onNavigate} />
      </>
    );
  if (page === "mcps") return <McpSettingsPage data={props.data} onReload={props.onReload}/>;
  if (page === "authentication")
    return (
      <AuthenticationPage data={props.data} onReload={props.onReload} />
    );
  if (
    [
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
      "documents",
      "customer-requests",
      "releases",
      "pulse",
      "asks",
      "emojis",
      "integrations",
    ].includes(page)
  )
    return (
      <FeatureSettingsPage
        page={
          page as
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
            | "documents"
            | "customer-requests"
            | "releases"
            | "pulse"
            | "asks"
            | "emojis"
            | "integrations"
        }
        data={props.data}
        onCreateReleasePipeline={props.onCreateReleasePipeline}
        onOpenReleasePipeline={props.onOpenReleasePipeline}
        onOpenIntegration={props.onOpenIntegration}
        onReload={props.onReload}
        onNavigateSettings={props.onNavigate}
        onOpenAsksSlack={props.onOpenAsksSlack}
        onOpenAsksEmailIntake={props.onOpenAsksEmailIntake}
      />
    );
  return (
    <FeaturePage page={page} data={props.data} onReload={props.onReload} />
  );
}

function ActionButton({
  children,
  onClick,
  danger,
  primary,
  disabled,
}: {
  children: ReactNode;
  onClick?: () => void;
  danger?: boolean;
  primary?: boolean;
  disabled?: boolean;
}) {
  return (
    <button
      disabled={disabled}
      className={`settings-action${danger ? " danger" : ""}${primary ? " primary" : ""}`}
      onClick={onClick}
    >
      {children}
    </button>
  );
}

function WorkspacePage(
  props: SettingsPageProps & {
    settings: StoredSettings;
    setSettings: React.Dispatch<React.SetStateAction<StoredSettings>>;
    setValue: (key: string, value: string | boolean) => void;
  },
) {
  const { t } = useI18n();
  const phone = usePhoneLayout();
  const months = ["January", "February", "March", "April", "May", "June", "July", "August", "September", "October", "November", "December"];
  const [name, setName] = useServerDraft(props.data.workspace.name);
  const [urlKey, setUrlKey] = useServerDraft(props.data.workspace.urlKey);
  const [confirm, setConfirm] = useState(false);
  const save = async (patch: WorkspaceMutationInput) => {
    const changed = Object.fromEntries(
      Object.entries(patch).filter(([key, value]) => {
        const persisted =
          props.data.workspace[key as keyof typeof props.data.workspace];
        return !Object.is(value, persisted);
      }),
    ) as WorkspaceMutationInput;
    if (!Object.keys(changed).length) return;
    await props.onWorkspaceUpdate(changed);
  };
  const savePreferences = async (patch: Partial<WorkspaceSettings>) => {
    const changed = Object.fromEntries(
      Object.entries(patch).filter(
        ([key, value]) =>
          !Object.is(
            value,
            props.data.workspaceSettings[key as keyof WorkspaceSettings],
          ),
      ),
    ) as Partial<WorkspaceSettings>;
    if (!Object.keys(changed).length) return;
    await updateWorkspacePreferences(changed);
    refreshAfterConfirmedWrite(async () => props.onReload());
  };
  return (
    <>
      <PageTitle>Workspace</PageTitle>
      <Section>
        <Row title="Logo" description="Recommended size is 256x256px">
          <WorkspaceLogoControl data={props.data} onReload={props.onReload} />
        </Row>
        <Row title="Name">
          <input
            className="settings-input"
            aria-label="Name"
            value={name}
            onChange={(event) => setName(event.target.value)}
            onBlur={() => void save({ name })}
          />
        </Row>
        <Row title="URL">
          <div className="workspace-url-control">
          <div className="settings-url">
            <span data-i18n-ignore>flow.app/</span>
            <input
              aria-label="URL"
              value={urlKey}
              onChange={(event) => setUrlKey(slug(event.target.value))}
              onBlur={() => void save({ urlKey })}
            />
          </div>
          {phone && <button className="workspace-url-edit" type="button" aria-label={t("Edit URL")} onClick={(event) => event.currentTarget.parentElement?.querySelector('input')?.focus()}><WorkspaceEditGlyph /></button>}
          </div>
        </Row>
      </Section>
      <Section title="Time & region">
        <Row
          title="First month of the fiscal year"
          description="Used when grouping projects and issues quarterly, half-yearly, and yearly"
        >
          <Select
            label="First month of the fiscal year"
            value={props.data.workspaceSettings.fiscalMonth}
            options={months}
            onChange={(value) => void savePreferences({ fiscalMonth: value })}
          />
        </Row>
        <Row
          title="Region"
          description={<>{t('Set when a workspace is created and cannot be changed.')} {phone ? <a className="workspace-region-docs" href="https://github.com/leozhengliu-pixel/flow/blob/main/docs/configuration.md#workspace-region-and-data-residency" target="_blank" rel="noreferrer">{t('Read more')} ↗</a> : <SettingsDocsLink file="configuration.md#workspace-region-and-data-residency" label="Read more"/>}</>}
        >
          <span className="settings-static">
            {workspaceRegionLabel(props.data.workspace.region)}
          </span>
        </Row>
      </Section>
      <Section title="Member onboarding">
        <Row
          title="Welcome message"
          description={phone ? undefined : "Configure a message that new users will receive when they join the workspace"}
          className="personal-row-link"
          role="button"
          tabIndex={0}
          onClick={() => props.onOpenWelcomeMessage?.()}
          onKeyDown={(event) => {
            if (event.key === "Enter") props.onOpenWelcomeMessage?.();
          }}
        >
          <span className="personal-row-link-meta">
            {props.data.workspaceSettings.welcomeMessageEnabled ? "Enabled" : "Disabled"}
            <ChevronRight size={14} />
          </span>
        </Row>
        <WorkspaceAnnouncements data={props.data} onReload={props.onReload}/>
        <Row title="Default home view">
          <Select
            label="Default home view"
            value={props.data.workspaceSettings.defaultHomeView ?? "agent"}
            options={[
              { value: "agent", label: "Flow Agent" },
              { value: "inbox", label: "Inbox" },
              { value: "my-issues", label: "My issues" },
              { value: "projects", label: "Projects" },
            ]}
            onChange={(value) =>
              void savePreferences({ defaultHomeView: value })
            }
          />
        </Row>
      </Section>
      <Section title="Danger zone">
        {props.data.workspace.deletionRequestedAt ? (
          <Row
            danger
            title="Workspace scheduled for deletion"
            description={`Deletion requested ${new Date(props.data.workspace.deletionRequestedAt).toLocaleString()}. Cancel to keep this workspace.`}
          >
            <ActionButton
              onClick={() => {
                void (async () => {
                  const { cancelOrganizationDeletion } = await import(
                    "@/lib/organization-settings-helper"
                  );
                  const updated = await cancelOrganizationDeletion(
                    props.data.workspace.urlKey,
                  );
                  if (updated) refreshAfterConfirmedWrite(async () => props.onReload());
                })();
              }}
            >
              Cancel deletion
            </ActionButton>
          </Row>
        ) : (
          <Row
            danger
            title="Delete workspace"
            description="Schedule workspace to be permanently deleted"
          >
            <ActionButton danger onClick={() => setConfirm(true)}>
              Delete workspace
            </ActionButton>
          </Row>
        )}
      </Section>
      <ConfirmDialog
        open={confirm}
        title="Schedule workspace deletion?"
        description={`This schedules ${props.data.workspace.name} for permanent deletion. You can cancel from the Danger zone until deletion completes.`}
        confirm="Schedule deletion"
        onCancel={() => setConfirm(false)}
        onConfirm={async () => {
          setConfirm(false);
          await props.onWorkspaceDelete();
        }}
      />
    </>
  );
}

function WorkspaceEditGlyph() {
  return <svg aria-hidden="true" viewBox="0 0 16 16" width="16" height="16" fill="currentColor">
    <path d="M10.1805 3.34195L4.14166 9.416C5.32948 9.77021 6.29238 10.6629 6.74008 11.8184L12.6877 5.8425C11.6642 5.22123 10.8043 4.36352 10.1805 3.34195Z" />
    <path d="M13.7391 4.71631C14.1575 4.02948 14.0727 3.11738 13.4846 2.5219C12.8908 1.92072 11.9784 1.83892 11.298 2.27649C11.8547 3.31132 12.7037 4.15999 13.7391 4.71631Z" />
    <path d="M3.03104 10.7502C4.30296 10.7658 5.36645 11.7423 5.49783 13.0114C4.83268 13.426 3.40197 13.7922 2.53114 13.9886C2.2001 14.0632 1.92026 13.7602 2.02075 13.4373C2.25326 12.6902 2.64592 11.5136 3.03104 10.7502Z" />
  </svg>;
}

function WorkspaceLogoControl({
  data,
  onReload,
}: {
  data: BootstrapData;
  onReload: () => Promise<void>;
}) {
  const { t } = useI18n();
  const phone = usePhoneLayout();
  const inputRef = useRef<HTMLInputElement>(null);
  const [busy, setBusy] = useState(false);
  const upload = async (file?: File) => {
    if (!file || busy) return;
    setBusy(true);
    try {
      await uploadWorkspaceLogo(data.workspace.urlKey, file);
      refreshAfterConfirmedWrite(onReload);
    } catch (error) {
      toast.error(
        error instanceof Error
          ? error.message
          : t("Could not upload workspace logo"),
      );
    } finally {
      setBusy(false);
      if (inputRef.current) inputRef.current.value = "";
    }
  };
  const remove = async () => {
    if (!data.workspace.logoUrl || busy) return;
    setBusy(true);
    try {
      await deleteWorkspaceLogo(data.workspace.urlKey);
      refreshAfterConfirmedWrite(onReload);
    } catch (error) {
      toast.error(
        error instanceof Error
          ? error.message
          : t("Could not remove workspace logo"),
      );
    } finally {
      setBusy(false);
    }
  };
  return (
    <div className="workspace-logo-control" style={{ '--workspace-logo-color': workspaceAvatarColor(data.workspace) } as CSSProperties}>
      <button
        aria-busy={busy}
        aria-label={t("Logo")}
        disabled={busy}
        onClick={() => inputRef.current?.click()}
        type="button"
      >
        {data.workspace.logoUrl ? (
          <img alt={t("Workspace logo")} src={data.workspace.logoUrl} />
        ) : (
          <WorkspaceInitials className="workspace-logo-initials" name={data.workspace.name} icon={data.workspace.icon} />
        )}
        {phone ? <WorkspaceEditGlyph /> : <Upload />}
      </button>
      <input
        ref={inputRef}
        aria-label={t("Logo")}
        hidden
        accept="image/png,.png,image/jpeg,.jpeg,image/webp,.webp,image/svg+xml,.svg"
        type="file"
        onChange={(event) => void upload(event.target.files?.[0])}
      />
      {data.workspace.logoUrl && (
        <button
          className="workspace-logo-remove"
          aria-label={t("Remove logo")}
          disabled={busy}
          onClick={() => void remove()}
          type="button"
        >
          <Trash2 />
        </button>
      )}
    </div>
  );
}
function ConfirmDialog({
  open,
  title,
  description,
  confirm,
  onCancel,
  onConfirm,
}: {
  open: boolean;
  title: string;
  description: string;
  confirm: string;
  onCancel: () => void;
  onConfirm: () => void;
}) {
  return (
    <Dialog open={open} onOpenChange={(value) => !value && onCancel()}>
      <DialogContent className="settings-confirm">
        <DialogTitle>{title}</DialogTitle>
        <p>{description}</p>
        <footer>
          <ActionButton onClick={onCancel}>Cancel</ActionButton>
          <ActionButton danger onClick={onConfirm}>
            {confirm}
          </ActionButton>
        </footer>
      </DialogContent>
    </Dialog>
  );
}

function download(filename: string, content: string, type: string) {
  const url = URL.createObjectURL(new Blob([content], { type }));
  const anchor = document.createElement("a");
  anchor.href = url;
  anchor.download = filename;
  anchor.click();
  URL.revokeObjectURL(url);
}

export function MembersPage({
  data,
  onReload,
}: {
  data: BootstrapData;
  onReload: () => Promise<void>;
}) {
  const { t } = useI18n();
  const [query, setQuery] = useState("");
  const [status, setStatus] = useState("All");
  const [inviteOpen, setInviteOpen] = useState(false);
  const [emails, setEmails] = useState("");
  const [role, setRole] = useState<"admin" | "member" | "guest">("member");
  const [teamIds, setTeamIds] = useState<string[]>(
    data.teams[0] ? [data.teams[0].id] : [],
  );
  const [busy, setBusy] = useState(false);
  const members = data.members.filter(
    (member) =>
      (status === "All" || member.status === status.toLowerCase()) &&
      `${member.user.displayName} ${member.user.email}`
        .toLowerCase()
        .includes(query.toLowerCase()),
  );
  const pending = data.invitations.filter(
    (invitation) =>
      invitation.status === "pending" &&
      (status === "All" || status === "Invited") &&
      invitation.email.toLowerCase().includes(query.toLowerCase()),
  );
  const change = async (action: () => Promise<unknown>, success: string) => {
    setBusy(true);
    try {
      await action();
      refreshAfterConfirmedWrite(onReload);
      toast.success(success);
    } catch (error) {
      toast.error(
        error instanceof Error ? error.message : "Could not update member",
      );
    } finally {
      setBusy(false);
    }
  };
  const exportCsv = () =>
    download(
      "members.csv",
      [
        "Name,Email,Status,Role",
        ...data.members.map(
          (member) =>
            `${member.user.displayName},${member.user.email},${member.status},${member.role}`,
        ),
      ].join("\n"),
      "text/csv",
    );
  const send = () =>
    change(async () => {
      const parsed = emails
        .split(/[\s,;]+/)
        .map((value) => value.trim())
        .filter(Boolean);
      if (!parsed.length) throw new Error("Enter at least one email address");
      if (role === "guest" && !teamIds.length)
        throw new Error("Guests must be assigned to a team");
      const invitations = await inviteMembers(data.workspace.urlKey, {
        emails: parsed,
        role,
        teamIds,
      });
      const token = invitations.find((item) => item.token)?.token;
      if (token)
        await navigator.clipboard?.writeText(
          `${location.origin}/invite/${token}`,
        );
      setInviteOpen(false);
      setEmails("");
    }, "Invitation sent");
  return (
    <>
      <PageTitle
        action={
          <div className="settings-header-actions">
            <ActionButton onClick={exportCsv}>Export CSV</ActionButton>
            <ActionButton primary onClick={() => setInviteOpen(true)}>
              Invite
            </ActionButton>
          </div>
        }
      >
        Members
      </PageTitle>
      <div className="settings-members-toolbar">
        <label>
          <Search size={14} />
          <input
            aria-label="Search by name or email"
            placeholder="Search by name or email"
            value={query}
            onChange={(event) => setQuery(event.target.value)}
          />
        </label>
        <Select
          label="Member status"
          value={status}
          options={["All", "Active", "Invited", "Suspended"]}
          onChange={setStatus}
        />
      </div>
      <div className="settings-member-groups">
        {members.length > 0 && (
          <section>
            <h3>
              {status === "Suspended" ? "Suspended" : "Active"}
              <span>{members.length}</span>
            </h3>
            <div className="settings-members-table">
              <header>
                <span>Name</span>
                <span>Email</span>
                <span>Role</span>
                <span>Teams</span>
                <span>Joined</span>
                <span />
              </header>
              {members.map((member) => {
                const memberships = data.teamMembers.filter(
                  (item) => item.userId === member.user.id,
                );
                return (
                  <div key={member.user.id}>
                    <span>
                      <UserAvatar className="settings-member-avatar" name={member.user.displayName} avatarUrl={member.user.avatarUrl} userId={member.user.id} />
                      <i>
                        <strong>{member.user.displayName}</strong>
                        {member.user.id === data.viewer.id && (
                          <small>You</small>
                        )}
                      </i>
                    </span>
                    <span>{member.user.email}</span>
                    <span>
                      <Select
                        label={`Role for ${member.user.displayName}`}
                        value={title(member.role)}
                        options={["Admin", "Member", "Guest"]}
                        onChange={(value) =>
                          void change(
                            () =>
                              updateMemberRole(
                                data.workspace.urlKey,
                                member.user.id,
                                value.toLowerCase() as
                                  "admin" | "member" | "guest",
                              ),
                            "Role updated",
                          )
                        }
                      />
                    </span>
                    <span>
                      <DropdownMenu>
                        <DropdownMenuTrigger asChild>
                          <button className="settings-member-teams">
                            {memberships.length
                              ? `${memberships.length} team${memberships.length === 1 ? "" : "s"}`
                              : "No teams"}
                            <ChevronDown size={12} />
                          </button>
                        </DropdownMenuTrigger>
                        <DropdownMenuContent
                          align="end"
                          className="settings-team-membership-menu"
                        >
                          {data.teams.map((team) => {
                            const membership = memberships.find(
                              (item) => item.teamId === team.id,
                            );
                            return (
                              <DropdownMenuCheckboxItem
                                data-i18n-ignore
                                key={team.id}
                                checked={Boolean(membership)}
                                onCheckedChange={(checked) =>
                                  void change(
                                    () =>
                                      setTeamMembership(
                                        data.workspace.urlKey,
                                        team.id,
                                        member.user.id,
                                        Boolean(checked),
                                        membership?.role ?? "member",
                                      ),
                                    "Team access updated",
                                  )
                                }
                              >
                                <ViewGlyph color={team.color} icon={team.icon || "Team"} />
                                {team.name}
                              </DropdownMenuCheckboxItem>
                            );
                          })}
                        </DropdownMenuContent>
                      </DropdownMenu>
                    </span>
                    <span>{formatDate(member.joinedAt)}</span>
                    <span>
                      <DropdownMenu>
                        <DropdownMenuTrigger asChild>
                          <button
                            className="settings-member-more"
                            aria-label={`Actions for ${member.user.displayName}`}
                          >
                            <MoreHorizontal size={15} />
                          </button>
                        </DropdownMenuTrigger>
                        <DropdownMenuContent align="end">
                          <DropdownMenuItem
                            disabled={member.user.id === data.viewer.id}
                            onSelect={() =>
                              void change(
                                () =>
                                  suspendMember(
                                    data.workspace.urlKey,
                                    member.user.id,
                                  ),
                                "Member suspended",
                              )
                            }
                          >
                            Suspend member
                          </DropdownMenuItem>
                          <DropdownMenuSeparator />
                          <DropdownMenuItem
                            className="danger-item"
                            disabled={member.user.id === data.viewer.id}
                            onSelect={() =>
                              void change(
                                () =>
                                  removeMember(
                                    data.workspace.urlKey,
                                    member.user.id,
                                  ),
                                "Member removed",
                              )
                            }
                          >
                            Remove from workspace
                          </DropdownMenuItem>
                        </DropdownMenuContent>
                      </DropdownMenu>
                    </span>
                  </div>
                );
              })}
            </div>
          </section>
        )}
        {pending.length > 0 && (
          <section>
            <h3>
              Invited<span>{pending.length}</span>
            </h3>
            <div className="settings-members-table pending">
              <header>
                <span>Email</span>
                <span>Role</span>
                <span>Teams</span>
                <span>Invited</span>
                <span />
              </header>
              {pending.map((invitation) => (
                <div key={invitation.id}>
                  <span>{invitation.email}</span>
                  <span>{title(invitation.role)}</span>
                  <span>
                    {invitation.teamIds.length} team
                    {invitation.teamIds.length === 1 ? "" : "s"}
                  </span>
                  <span>{formatDate(invitation.createdAt)}</span>
                  <span>
                    <DropdownMenu>
                      <DropdownMenuTrigger asChild>
                        <button className="settings-member-more">
                          <MoreHorizontal size={15} />
                        </button>
                      </DropdownMenuTrigger>
                      <DropdownMenuContent align="end">
                        <DropdownMenuItem
                          disabled={!isWorkspaceAdmin(data) && ["admin", "owner"].includes(invitation.role)}
                          onSelect={() =>
                            void change(
                              () =>
                                resendInvitation(
                                  data.workspace.urlKey,
                                  invitation.id,
                                ),
                              "Invitation resent",
                            )
                          }
                        >
                          Resend invite
                        </DropdownMenuItem>
                        <DropdownMenuItem
                          className="danger-item"
                          onSelect={() =>
                            void change(
                              () =>
                                revokeInvitation(
                                  data.workspace.urlKey,
                                  invitation.id,
                                ),
                              "Invitation revoked",
                            )
                          }
                        >
                          Revoke invite
                        </DropdownMenuItem>
                      </DropdownMenuContent>
                    </DropdownMenu>
                  </span>
                </div>
              ))}
            </div>
          </section>
        )}
        {!members.length && !pending.length && (
          <div className="settings-empty compact">
            <UserRound size={24} />
            <h3>No members found</h3>
            <p>Try another name, email, or member status.</p>
          </div>
        )}
      </div>
      <Dialog open={inviteOpen} onOpenChange={setInviteOpen}>
        <DialogContent className="settings-invite-dialog">
          <DialogTitle>Invite to your workspace</DialogTitle>
          <p>{t("Invite teammates to")} <span data-i18n-ignore>{data.workspace.name}</span>.</p>
          <label>
            Email addresses
            <textarea
              autoFocus
              data-i18n-ignore
              placeholder="name@company.com"
              value={emails}
              onChange={(event) => setEmails(event.target.value)}
            />
            <small>Separate multiple emails with commas or spaces.</small>
          </label>
          <div className="settings-invite-options">
            <label>
              Role
              <Select
                label="Invitation role"
                value={title(role)}
                options={isWorkspaceAdmin(data) ? ["Member", "Admin", "Guest"] : ["Member", "Guest"]}
                onChange={(value) =>
                  setRole(value.toLowerCase() as "admin" | "member" | "guest")
                }
              />
            </label>
            <label>
              Teams
              <DropdownMenu>
                <DropdownMenuTrigger asChild>
                  <button className="settings-select">
                    {teamIds.length
                      ? `${teamIds.length} selected`
                      : "Select teams"}
                    <ChevronDown size={13} />
                  </button>
                </DropdownMenuTrigger>
                <DropdownMenuContent align="end">
                  {data.teams.map((team) => (
                    <DropdownMenuCheckboxItem
                      data-i18n-ignore
                      key={team.id}
                      checked={teamIds.includes(team.id)}
                      onCheckedChange={(checked) =>
                        setTeamIds((current) =>
                          checked
                            ? [...new Set([...current, team.id])]
                            : current.filter((id) => id !== team.id),
                        )
                      }
                    >
                      <ViewGlyph color={team.color} icon={team.icon || "Team"} />
                      {team.name}
                    </DropdownMenuCheckboxItem>
                  ))}
                </DropdownMenuContent>
              </DropdownMenu>
            </label>
          </div>
          <footer>
            <ActionButton onClick={() => setInviteOpen(false)}>
              Cancel
            </ActionButton>
            <ActionButton primary disabled={busy} onClick={send}>
              Send invites
            </ActionButton>
          </footer>
        </DialogContent>
      </Dialog>
    </>
  );
}

function PermissionsPage({ data, onReload }: { data: BootstrapData; onReload: () => Promise<void> }) {
  const [settings, setSettings] = useState(data.workspaceSettings);
  useResetOnChange([data.workspaceSettings], () => setSettings(data.workspaceSettings));
  const save = async (next: WorkspaceSettings) => {
    setSettings(next);
    try {
      await updateWorkspacePreferences(next);
      refreshAfterConfirmedWrite(onReload);
      toast.success("Permissions saved");
    } catch (error) {
      setSettings(data.workspaceSettings);
      toast.error(error instanceof Error ? error.message : "Could not save permissions");
    }
  };
  const permission = (title: string, settingKey: SecuritySettingKey, description: string) => (
    <PermissionRow title={title} description={description} settingKey={settingKey} settings={settings} save={save} />
  );
  return (
    <>
      <PageTitle>Permissions</PageTitle>
      <Section title="Members and teams" description="Control who can manage admins, invite members, and create teams">
        {permission("New user invitations", "invitePermission", "Who can invite new members to the workspace")}
        {permission("Team creation", "teamCreatePermission", "Who can create new teams")}
      </Section>
      <Section title="Workspace management" description="Control who can manage initiatives, labels, templates, views, loops, and agent guidance">
        {permission("Workspace initiatives", "initiativePermission", "Who can create workspace level initiatives")}
        {permission("Manage workspace labels", "labelPermission", "Who can create, update, and delete workspace labels")}
        {permission("Manage workspace templates", "templatePermission", "Who can manage workspace templates")}
        {permission("Manage pinned views", "pinnedViewPermission", "Who can pin views to workspace pages and edit, reorder, or remove them")}
        {permission("Manage loops", "loopPermission", "Who can create, update, and delete workspace loops")}
        {permission("Modify agent guidance", "agentGuidancePermission", "Who can modify workspace-level agent guidance prompts")}
      </Section>
      <Section title="API and integrations" description="Control who can create API keys and import data">
        {permission("API key creation", "apiKeyPermission", "Who can create API keys to interact with the Flow API on their behalf")}
        {permission("Import data", "importPermission", "Who can import data from other services")}
      </Section>
    </>
  );
}
function SecurityPage({
  data,
  onReload,
  onNavigate,
}: {
  data: BootstrapData;
  onReload: () => Promise<void>;
  onNavigate: (page: SettingsPageId, teamKey?: string, teamSection?: TeamSettingsSection) => void;
}) {
  const { t } = useI18n();
  const desktop = useDesktopSettings();
  const [settings, setSettings] = useState(data.workspaceSettings);
  const [uploadPolicyOpen, setUploadPolicyOpen] = useState(false);
  const [privacyDialog, setPrivacyDialog] = useState<"support" | "health" | null>(null);
  useResetOnChange([data.workspaceSettings], () => setSettings(data.workspaceSettings));
  const save = async (next: WorkspaceSettings) => {
    setSettings(next);
    try {
      await updateWorkspacePreferences(next);
      refreshAfterConfirmedWrite(onReload);
      toast.success("Security policy saved");
    } catch (error) {
      setSettings(data.workspaceSettings);
      toast.error(
        error instanceof Error ? error.message : "Could not save policy",
      );
    }
  };
  const toggle = (
    title: string,
    key: keyof WorkspaceSettings,
    description?: string,
  ) => (
    <Row title={title} description={description}>
      <Toggle
        label={title}
        checked={Boolean(settings[key])}
        onChange={(value) => void save({ ...settings, [key]: value })}
      />
    </Row>
  );
  const services = settings.allowedAuthServices?.length
    ? settings.allowedAuthServices
    : [
        ...(settings.googleAuthEnabled !== false ? (["google"] as const) : []),
        ...(settings.emailAuthEnabled !== false ? (["email"] as const) : []),
      ];
  const toggleService = (service: "google" | "email", enabled: boolean) => {
    const next = enabled
      ? Array.from(new Set([...services, service]))
      : services.filter((item) => item !== service && !(service === "email" && item === "passkey"));
    void save({
      ...settings,
      allowedAuthServices: next as WorkspaceSettings["allowedAuthServices"],
      googleAuthEnabled: next.includes("google"),
      emailAuthEnabled: next.includes("email") || next.includes("passkey"),
    });
  };
  const identityProviders = data.identityProviders?.length ?? 0;
  const authenticationPolicy = <>
    {toggle("Disable authentication bypass for admins", "disableAdminBypass", "When enabled, admins are restricted to the enabled authentication methods")}
    {toggle("Require two-factor authentication", "requireTwoFactor", "Require a second factor for all members")}
  </>;
  return (
    <>
      <PageTitle>Security</PageTitle>
      <Section grouped title="Workspace access">
        <Group title="Invite links" description="A uniquely generated invite link allows anyone with the link to join your workspace">
          {toggle("Enable invite links", "inviteLinksEnabled")}
          <WorkspaceInviteLinkRow data={data} enabled={Boolean(settings.inviteLinksEnabled)} />
        </Group>
        <Group title="Workspace login and restrictions" description={<>{t('Anyone with an email address at these domains is allowed to sign up for this workspace.')} <SettingsDocsLink file="auth-oidc-trust.md"/></>}>
          <ApprovedDomainRows
            domains={settings.allowedDomains ?? []}
            onChange={(allowedDomains) => void save({ ...settings, allowedDomains })}
          />
        </Group>
        <Group title="Authentication methods" description="Admins and guests can always authenticate via Google and email/passkeys—even when disabled for members">
          <Row title="Google authentication" description="When enabled, this is available to all workspace members and guests">
            <Toggle label="Google authentication" checked={services.includes("google")} onChange={(value) => toggleService("google", value)} />
          </Row>
          <Row title="Email & passkey authentication" description="When enabled, this is available to all workspace members and guests">
            <Toggle label="Email & passkey authentication" checked={services.includes("email") || services.includes("passkey")} onChange={(value) => toggleService("email", value)} />
          </Row>
          <Row title="SAML & SCIM" description={identityProviders ? `${identityProviders} identity provider${identityProviders === 1 ? "" : "s"} configured` : "Manage logins via an identity provider’s SSO"}>
            <ActionButton onClick={() => onNavigate("authentication")}>Configure</ActionButton>
          </Row>
          {!desktop && authenticationPolicy}
          <Row title="Session duration" description="How long members stay signed in before re-authenticating">
            <Select
              label="Session duration"
              value={`${settings.sessionDurationDays} days`}
              options={["7 days", "30 days", "90 days"]}
              onChange={(value) => void save({ ...settings, sessionDurationDays: Number(value.split(" ")[0]) })}
            />
          </Row>
          {toggle("Allow guest accounts", "guestsAllowed", "Guest invitations are rejected when this is disabled")}
        </Group>
      </Section>
      <Section grouped title="Workspace management">
        <Group title="File uploads" description="Restrict the file types users are allowed to upload. Images and videos remain allowed.">
          <Row title="Restrict file uploads" description={settings.restrictFileUploads ? `${settings.allowedFileExtensions?.length ?? 0} allowed file types` : undefined}>
            <ActionButton onClick={() => setUploadPolicyOpen(true)}>Configure</ActionButton>
          </Row>
        </Group>
        <Group title="Audit log" description="Review security-relevant events across the workspace">
          <Row title="Audit log">
            <ActionButton onClick={() => onNavigate("audit-log")}>Open</ActionButton>
          </Row>
        </Group>
        {desktop && <Group title="Authentication methods">{authenticationPolicy}</Group>}
      </Section>
      <Section title="Integrations & applications">
        {toggle("Review third-party applications", "reviewThirdPartyApplications", "Control which applications can be installed to your workspace")}
        <Row title="Reduce personal information from support integrations" description="Personal information from support integrations won’t be stored">
          <ActionButton onClick={() => setPrivacyDialog("support")}>Configure</ActionButton>
        </Row>
        {toggle("Prevent guests from interacting with agents in the workspace", "preventGuestAgents", "Restrict agent invocation to full workspace members only")}
      </Section>
      <ApplicationPolicySettings admin={data.viewerRole === "admin" || data.viewerRole === "owner"} />
      <Section grouped title="AI & agents">
        <Group title="Web search" description="Let Flow Agent use current public information">
          {/* Web access is on unless an admin turns it off (like the reference app's "Enable web access"). */}
          <Row title="Enable Flow Agent web search" description="Allow Flow Agent to search the public web for current information and cite sources">
            <Toggle
              label="Enable Flow Agent web search"
              checked={agentWebAccessEnabled(settings)}
              onChange={(value) => void save({ ...settings, agentWebAccess: value, agentWebSearch: value, agentWebSearchDisabled: !value })}
            />
          </Row>
        </Group>
        <Group title="Trusted external sources">
          <Row title="External sources" description="Manage allowed sources in Loops settings">
            <ActionButton onClick={() => onNavigate("loops")}>Open Loops settings</ActionButton>
          </Row>
        </Group>
        <Group title="MCP connectors">
          <Row title="Enable Flow Agent MCP connectors" description="Allow Flow Agent to use MCP connectors">
            <Toggle
              label="Enable Flow Agent MCP connectors"
              checked={mcpConnectorsEnabled(settings)}
              disabled={Boolean(settings.hipaaCompliance)}
              onChange={(value) => void save({ ...settings, mcpConnectors: value })}
            />
          </Row>
          <Row title="Active MCP connections" description="Review MCP connections from all workspace members">
            <ActionButton onClick={() => onNavigate("applications")}>Review</ActionButton>
          </Row>
          <Row title="Allowed MCP connectors" description="Choose which MCP connectors Flow Agent can use">
            <Select
              label="Allowed MCP connectors"
              value={(settings.allowedMcpConnectors ?? "all") === "all" ? "All connectors" : "Approved connectors"}
              options={["All connectors", "Approved connectors"]}
              onChange={(value) => void save({ ...settings, allowedMcpConnectors: value === "All connectors" ? "all" : "approved" })}
            />
          </Row>
        </Group>
      </Section>
      <Section title="Compliance">
        <Row title="HIPAA compliance" description="Enable privacy and security measures to ensure that Protected Health Information is handled appropriately">
          <ActionButton onClick={() => setPrivacyDialog("health")}>Configure</ActionButton>
        </Row>
      </Section>
      {uploadPolicyOpen && <UploadPolicyDialog settings={settings} onSave={async (patch) => { await updateWorkspacePreferences(patch); refreshAfterConfirmedWrite(onReload); }} onClose={() => setUploadPolicyOpen(false)} />}
      {privacyDialog && <DataPrivacyDialog kind={privacyDialog} settings={settings} onSave={async (patch) => { await updateWorkspacePreferences(patch); refreshAfterConfirmedWrite(onReload); }} onClose={() => setPrivacyDialog(null)} />}
    </>
  );
}
function ApprovedDomainRows({
  domains,
  onChange,
}: {
  domains: string[];
  onChange: (domains: string[]) => void;
}) {
  const [adding, setAdding] = useState(false);
  const [draft, setDraft] = useState("");
  const commit = () => {
    const domain = draft.trim().toLowerCase().replace(/^@/, "");
    setAdding(false);
    setDraft("");
    if (domain && !domains.includes(domain)) onChange([...domains, domain]);
  };
  return (
    <>
      {domains.length === 0 && !adding && (
        <Row title="No approved email domains" className="settings-row--empty">
          <ActionButton onClick={() => setAdding(true)}><Plus size={14} />Add domain</ActionButton>
        </Row>
      )}
      {domains.map((domain) => (
        <Row key={domain} title={domain}>
          <ActionButton onClick={() => onChange(domains.filter((item) => item !== domain))}>Remove</ActionButton>
        </Row>
      ))}
      {adding ? (
        <Row title="New domain">
          <input
            autoFocus
            className="settings-input"
            aria-label="Domain"
            placeholder="example.com"
            value={draft}
            onChange={(event) => setDraft(event.target.value)}
            onKeyDown={(event) => {
              if (event.key === "Enter") commit();
              if (event.key === "Escape") { setAdding(false); setDraft(""); }
            }}
            onBlur={commit}
          />
        </Row>
      ) : domains.length > 0 && (
        <Row title="Add another domain">
          <ActionButton onClick={() => setAdding(true)}><Plus size={14} />Add domain</ActionButton>
        </Row>
      )}
    </>
  );
}
function PermissionRow({
  title,
  description,
  settingKey,
  settings,
  save,
}: {
  title: string;
  description?: string;
  settingKey: SecuritySettingKey;
  settings: WorkspaceSettings;
  save: (next: WorkspaceSettings) => Promise<void>;
}) {
  const security = useSecuritySetting(settingKey, settings, save);
  return (
    <>
      <Row title={title} description={description}>
        <Select
          label={title}
          value={security.value}
          options={security.options.map((option) => ({
            value: option.value,
            label: option.label,
          }))}
          onChange={security.onValueChange}
        />
      </Row>
      {settingKey === "apiKeyPermission" && (
        <ConfirmDialog
          open={security.confirmOpen}
          title={security.confirmTitle}
          description={security.confirmDescription}
          confirm="Confirm"
          onCancel={security.cancelRestrict}
          onConfirm={() => void security.confirmRestrict()}
        />
      )}
    </>
  );
}
function ApiPage({
  data,
  apiView,
  webhookId,
  onNavigate,
  onReload,
}: {
  data: BootstrapData;
  apiView?: "keys";
  webhookId?: string;
  onNavigate: (page: SettingsPageId) => void;
  onReload: () => Promise<void>;
}) {
  const { t } = useI18n();
  const navigate = useNavigate();
  const [settings, setSettings] = useState(data.workspaceSettings);
  useResetOnChange([data.workspaceSettings], () => setSettings(data.workspaceSettings))
  const admin = data.viewerRole === "admin" || data.viewerRole === "owner";
  const apiPath = settingsPath(data.workspace.urlKey, "api");
  const phone = usePhoneLayout();
  const desktop = useDesktopSettings();
  const issuedKeys = (data.apiKeys ?? []).filter((item) => !item.revokedAt && !item.oauthClientId);
  if (webhookId) {
    const webhook = webhookId === "new" ? null : data.webhooks.find((item) => item.id === webhookId);
    if (webhook === undefined)
      return (
        <div className="settings-empty">
          <h3>Webhook not found</h3>
          <ActionButton onClick={() => navigate(apiPath)}>Back to API</ActionButton>
        </div>
      );
    return (
      <WebhookEditPage
        data={data}
        webhook={webhook}
        onClose={() => navigate(apiPath)}
        onSaved={onReload}
      />
    );
  }
  if (apiView === "keys")
    return <IssuedApiKeysPage data={data} onBack={() => navigate(apiPath)} onReload={onReload} />;
  const save = async (next: WorkspaceSettings) => {
    setSettings(next);
    try {
      await updateWorkspacePreferences(next);
      refreshAfterConfirmedWrite(onReload);
    } catch (error) {
      setSettings(data.workspaceSettings);
      toast.error(error instanceof Error ? error.message : "Could not save policy");
    }
  };
  return (
    <>
      <PageTitle description={<>{t('Flow’s API provides a programmable interface to your data. Use it to build public or private apps, workflows, and integrations for Flow.')} {(phone || desktop) && <><a className="api-community-link" href="https://github.com/leozhengliu-pixel/flow/issues" target="_blank" rel="noreferrer">{t('Join our developer community')}</a> {t('for help and questions.')} </>}<ApiDocsLink file="api.md"/></>}>
        API
      </PageTitle>
      <OAuthApplicationsSection data={data} />
      <Section className="api-webhooks-section" title="Webhooks" description={<>{t('Webhooks allow you to receive HTTP requests when an entity is created, updated, or deleted.')} <ApiDocsLink file="webhooks.md"/></>}>
        {data.webhooks.map((item) => (
          <Row
            key={item.id}
            title={item.name}
            description={[
              webhookStateLabel(item),
              item.url,
              item.resourceTypes.map(webhookResourceLabel).join(", ") ||
                "all resources",
            ]
              .filter(Boolean)
              .join(" · ")}
          >
            <div className="settings-inline-actions">
              <Toggle
                label={`${item.name} enabled`}
                checked={item.enabled}
                onChange={(value) =>
                  void updateWebhook(item.id, { enabled: value })
                    .then(() => refreshAfterConfirmedWrite(onReload))
                    .catch((error) => toast.error(error instanceof Error && error.message ? error.message : t("Could not update webhook")))
                }
              />
              <ActionButton onClick={() => navigate(webhookSettingsPath(data.workspace.urlKey, item.id))}>
                Configure
              </ActionButton>
            </div>
          </Row>
        ))}
        <Row title={data.webhooks.length ? "" : "No webhooks"} description={phone ? "" : undefined} className="settings-row--action">
          <ActionButton onClick={() => navigate(webhookSettingsPath(data.workspace.urlKey, "new"))}>
            {phone ? <FlowGlyph name="plus" size={16} /> : <Plus size={14} />}
            {phone ? t('New') : t('New webhook')}
          </ActionButton>
        </Row>
      </Section>
      <Section
        className="api-keys-section"
        title="API keys"
        description={
          <>
            Control whether workspace members can create personal API keys. View your own keys in{" "}
            {desktop ? <Link className="settings-inline-link" to={settingsPath(data.workspace.urlKey, 'account-security')}>{t('Security & access')}</Link> : <button type="button" className="settings-inline-link" onClick={() => onNavigate("account-security")}>
              Security &amp; access
            </button>}{" "}
            settings.
          </>
        }
      >
        {admin ? (
          <PermissionRow
            title="API key creation"
            description="Choose which members can create personal API keys"
            settingKey="apiKeyPermission"
            settings={settings}
            save={save}
          />
        ) : (
          <Row title="API key creation" description="Choose which members can create personal API keys">
            <span className="settings-static">{securityPermissionLabel(settings.apiKeyPermission)}</span>
          </Row>
        )}
        <Row
          title="Issued keys"
          description={admin ? "View and manage API keys created by workspace members" : "API keys you created"}
          className="personal-row-link"
          role="button"
          tabIndex={0}
          onClick={() => navigate(apiKeysSettingsPath(data.workspace.urlKey))}
          onKeyDown={(event) => {
            if (event.key === "Enter") navigate(apiKeysSettingsPath(data.workspace.urlKey));
          }}
        >
          <span className="personal-row-link-meta">
            {issuedKeys.length ? `${issuedKeys.length} ${issuedKeys.length === 1 ? "key" : "keys"}` : "No API keys"}
          </span>
        </Row>
      </Section>
    </>
  );
}
function IssuedApiKeysPage({
  data,
  onBack,
  onReload,
}: {
  data: BootstrapData;
  onBack: () => void;
  onReload: () => Promise<void>;
}) {
  const admin = data.viewerRole === "admin" || data.viewerRole === "owner";
  const keys = (data.apiKeys ?? []).filter((item) => !item.revokedAt && !item.oauthClientId);
  const creator = (id: string) => data.users.find((user) => user.id === id)?.displayName ?? "Unknown";
  return (
    <>
      <SettingsCrumb onClick={onBack}>API</SettingsCrumb>
      <PageTitle description={admin ? "API keys created by members of this workspace." : "API keys you created in this workspace."}>
        Issued keys
      </PageTitle>
      <Section>
        {keys.map((item) => (
          <Row
            key={item.id}
            title={<span data-i18n-ignore>{item.name}</span>}
            description={`${creator(item.creatorId)} · ${item.prefix}… · ${item.scopes == null ? "Full access" : item.scopes.length ? item.scopes.join(", ") : "No permissions"} · ${item.lastUsedAt ? `last used ${formatDate(item.lastUsedAt)}` : "never used"}`}
          >
            {(admin || item.creatorId === data.viewer.id) && (
              <ActionButton
                danger
                onClick={() =>
                  void revokeAPIKey(item.id)
                    .then(() => refreshAfterConfirmedWrite(onReload))
                    .catch((error) => toast.error(error instanceof Error ? error.message : "Could not revoke key"))
                }
              >
                Revoke
              </ActionButton>
            )}
          </Row>
        ))}
        {!keys.length && <Row title="No API keys" />}
      </Section>
    </>
  );
}
const FEATURE_COPY: Partial<
  Record<
    SettingsPageId,
    { title: string; description: string; rows: [string, string][] }
  >
> = {
  sla: {
    title: "SLAs",
    description: "Set response and resolution targets for issues.",
    rows: [
      ["Enable SLAs", "Track service level agreements across issue views"],
      ["Show SLA countdown", "Display remaining time on issue rows"],
    ],
  },
  "project-updates": {
    title: "Project updates",
    description: "Configure reminders and health update cadence.",
    rows: [
      ["Update reminders", "Remind project leads to post updates"],
      [
        "Missed update notifications",
        "Notify members when an update is overdue",
      ],
    ],
  },
  ai: {
    title: "AI & agents",
    description: "Configure AI features and agents for your workspace.",
    rows: [
      ["Enable AI features", "Allow members to use Flow AI"],
      ["Agent sessions", "Allow agents to work on assigned issues"],
    ],
  },
  initiatives: {
    title: "Initiatives",
    description: "Organize projects into workspace initiatives.",
    rows: [["Enable initiatives", "Show initiatives in the workspace sidebar"]],
  },
  documents: {
    title: "Documents",
    description: "Create collaborative documents inside projects.",
    rows: [["Enable documents", "Allow workspace members to create documents"]],
  },
  "customer-requests": {
    title: "Customer requests",
    description: "Connect customer feedback to product work.",
    rows: [
      [
        "Enable customer requests",
        "Track customer needs on issues and projects",
      ],
    ],
  },
  releases: {
    title: "Releases",
    description: "Coordinate product releases across teams.",
    rows: [["Enable releases", "Show releases in project planning"]],
  },
  pulse: {
    title: "Pulse",
    description: "Pulse centralizes all your project and initiative updates into a single feed. Members can choose to receive summary notifications daily or weekly.",
    rows: [
      ["Enable Pulse", "Workspace-wide feed of updates with optional summary notifications"],
      ["Default workspace schedule", "Applies to all members who haven’t set their own preference"],
      ["Your personal schedule", "Only applies to you, overriding the workspace default"],
    ],
  },
  asks: {
    title: "Asks",
    description: "Turn requests from connected tools into Flow issues.",
    rows: [["Enable Asks", "Allow members to create issues through Asks"]],
  },
  emojis: {
    title: "Emojis",
    description: "Manage custom emoji available in your workspace.",
    rows: [["Custom emoji", "Allow members to add workspace emoji"]],
  },
};
function FeaturePage({
  page,
  data,
  onReload,
}: {
  page: SettingsPageId;
  data: BootstrapData;
  onReload: () => Promise<void>;
}) {
  const copy = FEATURE_COPY[page] ?? {
    title: page,
    description: "Workspace feature settings.",
    rows: [
      ["Enable feature", "Make this feature available to workspace members"],
    ] as [string, string][],
  };
  if (page === "integrations")
    return <IntegrationsSettings data={data} onReload={onReload} />;
  const enabled = data.workspaceSettings.featureFlags[page] ?? false;
  const save = async (value: boolean) => {
    try {
      await updateWorkspacePreferences({
        ...data.workspaceSettings,
        featureFlags: { ...data.workspaceSettings.featureFlags, [page]: value },
      });
      refreshAfterConfirmedWrite(onReload);
    } catch (error) {
      toast.error(
        error instanceof Error ? error.message : "Could not update feature",
      );
    }
  };
  return (
    <>
      <PageTitle description={copy.description}>{copy.title}</PageTitle>
      <Section>
        <Row title={`Enable ${copy.title}`} description={copy.rows[0]?.[1]}>
          <Toggle
            label={`Enable ${copy.title}`}
            checked={enabled}
            onChange={(value) => void save(value)}
          />
        </Row>
      </Section>
    </>
  );
}
function IntegrationsSettings({
  data,
  onReload,
}: {
  data: BootstrapData;
  onReload: () => Promise<void>;
}) {
  const { t } = useI18n();
  const chat = useChatPlatform(data);
  const update = async (provider: string, configured: boolean) => {
    try {
      if (configured) await disconnectIntegration(provider);
      else
        await connectIntegration(provider, {
          name: title(provider),
          config: { mode: "workspace-reference" },
        });
      refreshAfterConfirmedWrite(onReload);
    } catch (error) {
      toast.error(
        error instanceof Error ? error.message : "Could not update integration",
      );
    }
  };
  return (
    <>
      <PageTitle description="Configure provider records, enterprise sign-in, scopes, channels, and delivery lifecycle.">
        Integrations
      </PageTitle>
      <Section>
        {chat.provider && <Row
          key={chat.provider}
          title={chat.name}
          description={chat.format(t("Create and update issues from {name} groups"))}
        >
          {/* Lark and Feishu are configured on their own integration page. */}
          <AppLink className="settings-action" href={integrationSettingsPath(data.workspace.urlKey, chat.provider)}>{t("Open settings")}</AppLink>
        </Row>}
        {[
          ["github", "Link pull requests and commits to issues"],
          ...(chat.provider ? [] : [["slack", "Create and update issues from Slack"]]),
          ["figma", "Preview design links in issues"],
        ].map(([provider, description]) => {
          const item = data.integrationConnections.find(
            (connection) => connection.provider === provider,
          );
          return (
            <Row
              key={provider}
              title={title(provider)}
              description={`${description}. ${item ? "Configuration stored" : "Provider credentials not configured"}`}
            >
              <ActionButton
                danger={Boolean(item)}
                onClick={() => void update(provider, Boolean(item))}
              >
                {item ? "Remove configuration" : "Configure reference"}
              </ActionButton>
            </Row>
          );
        })}
      </Section>
    </>
  );
}
function AuthenticationPage({
  data,
  onReload,
}: {
  data: BootstrapData;
  onReload: () => Promise<void>;
}) {
  const [settings, setSettings] = useState(data.workspaceSettings);
  useResetOnChange([data.workspaceSettings], () => setSettings(data.workspaceSettings))
  const save = async (next: WorkspaceSettings) => {
    setSettings(next);
    try {
      await updateWorkspacePreferences(next);
      refreshAfterConfirmedWrite(onReload);
      toast.success("Authentication settings saved");
    } catch (error) {
      setSettings(data.workspaceSettings);
      toast.error(error instanceof Error ? error.message : "Could not save authentication settings");
    }
  };
  const services = settings.allowedAuthServices?.length
    ? settings.allowedAuthServices
    : [
        ...(settings.googleAuthEnabled !== false ? (["google"] as const) : []),
        ...(settings.emailAuthEnabled !== false ? (["email"] as const) : []),
      ];
  const toggleService = (service: "google" | "email" | "passkey" | "saml" | "appUser", enabled: boolean) => {
    const next = enabled
      ? Array.from(new Set([...services, service]))
      : services.filter((item) => item !== service);
    void save({
      ...settings,
      allowedAuthServices: next as WorkspaceSettings["allowedAuthServices"],
      googleAuthEnabled: next.includes("google"),
      emailAuthEnabled: next.includes("email") || next.includes("passkey"),
    });
  };
  return (
    <>
      <PageTitle description="Configure enterprise SSO and which login methods members can use.">
        Authentication
      </PageTitle>
      <EnterpriseIdentityProviders data={data} onReload={onReload} />
      <Section title="Other domains">
        <p className="settings-section-note">
          Control how all other email domains (those not approved by an identity provider above) can authenticate.
        </p>
        <Row title="Google authentication" description="Currently available to all members and guests">
          <Toggle
            label="Google authentication"
            checked={services.includes("google")}
            onChange={(value) => toggleService("google", value)}
          />
        </Row>
        <Row title="Email & passkey authentication" description="Currently available to all members and guests">
          <Toggle
            label="Email & passkey authentication"
            checked={services.includes("email") || services.includes("passkey")}
            onChange={(value) => toggleService("email", value)}
          />
        </Row>
        <Row title="SAML authentication" description="Allow SAML/SSO for domains without a dedicated identity provider row">
          <Toggle
            label="SAML authentication"
            checked={services.includes("saml")}
            onChange={(value) => toggleService("saml", value)}
          />
        </Row>
        <Row title="App users" description="Allow application / agent accounts to authenticate">
          <Toggle
            label="App users"
            checked={services.includes("appUser")}
            onChange={(value) => toggleService("appUser", value)}
          />
        </Row>
      </Section>
    </>
  );
}
function WorkspaceInviteLinkRow({
  data,
  enabled,
}: {
  data: BootstrapData;
  enabled: boolean;
}) {
  const [link, setLink] = useState<string>("");
  const [busy, setBusy] = useState(false);
  useResetOnChange([enabled], () => { if (!enabled) setLink(""); });
  useEffect(() => {
    if (!enabled) return;
    void fetchWorkspaceInviteLink(data.workspace.urlKey)
      .then(async (result) => {
        if ("token" in result && result.enabled) {
          setLink(`${window.location.origin}/join/${result.token}`);
          return;
        }
        const rotated = await rotateWorkspaceInviteLink(data.workspace.urlKey);
        setLink(`${window.location.origin}/join/${rotated.token}`);
      })
      .catch(() => setLink(""));
  }, [data.workspace.urlKey, enabled]);
  if (!enabled) return null;
  return (
    <Row
      title="Workspace invite link"
      description={
        link || "Generate a shareable join link for this workspace."
      }
    >
      <div className="settings-inline-actions">
        <ActionButton
          disabled={!link || busy}
          onClick={() => {
            if (!link) return;
            void navigator.clipboard.writeText(link);
            toast.success("Invite link copied");
          }}
        >
          Copy link
        </ActionButton>
        <ActionButton
          disabled={busy}
          onClick={() => {
            setBusy(true);
            void rotateWorkspaceInviteLink(data.workspace.urlKey)
              .then((rotated) => {
                setLink(`${window.location.origin}/join/${rotated.token}`);
                toast.success("Invite link rotated");
              })
              .catch((error) =>
                toast.error(
                  error instanceof Error
                    ? error.message
                    : "Could not rotate invite link",
                ),
              )
              .finally(() => setBusy(false));
          }}
        >
          Rotate
        </ActionButton>
        <ActionButton
          danger
          disabled={busy}
          onClick={() => {
            setBusy(true);
            void disableWorkspaceInviteLink(data.workspace.urlKey)
              .then(() => {
                setLink("");
                toast.success("Invite link disabled");
              })
              .catch((error) =>
                toast.error(
                  error instanceof Error
                    ? error.message
                    : "Could not disable invite link",
                ),
              )
              .finally(() => setBusy(false));
          }}
        >
          Disable
        </ActionButton>
      </div>
    </Row>
  );
}

function EnterpriseIdentityProviders({
  data,
  onReload,
}: {
  data: BootstrapData;
  onReload: () => Promise<void>;
}) {
  const navigate = useNavigate();
  const [editing, setEditing] = useState<IdentityProvider | null | undefined>(
      undefined,
    ),
    [busy, setBusy] = useState("");
  const mutate = async (
    id: string,
    action: () => Promise<unknown>,
    message: string,
  ) => {
    setBusy(id);
    try {
      await action();
      refreshAfterConfirmedWrite(onReload);
      toast.success(message);
    } catch (error) {
      toast.error(
        error instanceof Error
          ? error.message
          : "Identity provider operation failed",
      );
    } finally {
      setBusy("");
    }
  };
  return (
    <Section title="Identity providers">
      {data.identityProviders.map((item) => (
        <Row
          key={item.id}
          title={item.name}
          description={`${item.type.toUpperCase()} · ${item.domains.join(", ") || "No discovery domains"} · ${item.discoveryStatus}`}
        >
          <div className="settings-inline-actions">
            <Toggle
              label={`${item.name} enabled`}
              checked={item.enabled}
              onChange={(enabled) =>
                void mutate(
                  item.id,
                  () => updateIdentityProvider(item.id, { enabled }),
                  "Identity provider updated",
                )
              }
            />
            <ActionButton
              disabled={busy === item.id}
              onClick={() =>
                void mutate(
                  item.id,
                  () => verifyIdentityProvider(item.id),
                  "Provider verified",
                )
              }
            >
              Verify
            </ActionButton>
            <ActionButton
              onClick={() =>
                navigate(
                  identityProviderSettingsPath(
                    data.workspace.urlKey,
                    item.id,
                  ),
                )
              }
            >
              Open
            </ActionButton>
            <ActionButton onClick={() => setEditing(item)}>
              Configure
            </ActionButton>
            <ActionButton
              danger
              onClick={() =>
                void mutate(
                  item.id,
                  () => deleteIdentityProvider(item.id),
                  "Provider removed",
                )
              }
            >
              Remove
            </ActionButton>
          </div>
        </Row>
      ))}
      {!data.identityProviders.length && (
        <div className="settings-empty compact">
          <ShieldCheck size={24} />
          <h3>No identity providers</h3>
          <p>Configure OIDC or SAML for domain-based enterprise sign-in.</p>
        </div>
      )}
      <div className="settings-section-action">
        <ActionButton onClick={() => setEditing(null)}>
          <Plus size={14} />
          Add identity provider
        </ActionButton>
      </div>
      {editing !== undefined && (
        <IdentityProviderEditor
          provider={editing}
          onClose={() => setEditing(undefined)}
          onSaved={onReload}
        />
      )}
    </Section>
  );
}
function IdentityProviderEditor({
  provider,
  onClose,
  onSaved,
}: {
  provider: IdentityProvider | null;
  onClose: () => void;
  onSaved: () => Promise<void>;
}) {
  const [type, setType] = useState<"oidc" | "saml">(provider?.type ?? "oidc"),
    [name, setName] = useState(provider?.name ?? ""),
    [issuer, setIssuer] = useState(provider?.issuer ?? ""),
    [clientId, setClientId] = useState(provider?.clientId ?? ""),
    [secretEnv, setSecretEnv] = useState(provider?.clientSecretEnv ?? ""),
    [domains, setDomains] = useState((provider?.domains ?? []).join(", ")),
    [enabled, setEnabled] = useState(provider?.enabled ?? true),
    [enforced, setEnforced] = useState(provider?.enforced ?? false),
    [busy, setBusy] = useState(false);
  const submit = async () => {
    setBusy(true);
    const input = {
      type,
      name,
      issuer,
      clientId,
      clientSecretEnv: secretEnv,
      domains: domains
        .split(",")
        .map((v) => v.trim())
        .filter(Boolean),
      scopes: type === "oidc" ? ["openid", "profile", "email"] : [],
      enabled,
      enforced,
    };
    try {
      if (provider) await updateIdentityProvider(provider.id, input);
      else await createIdentityProvider(input);
      onClose();
      refreshAfterConfirmedWrite(onSaved);
      toast.success("Identity provider saved");
    } catch (error) {
      toast.error(
        error instanceof Error
          ? error.message
          : "Could not save identity provider",
      );
    } finally {
      setBusy(false);
    }
  };
  return (
    <Dialog open onOpenChange={(open) => !open && onClose()}>
      <DialogContent className="settings-confirm settings-identity-provider-dialog">
        <DialogTitle>
          {provider ? "Configure identity provider" : "Add identity provider"}
        </DialogTitle>
        <label>
          Protocol
          <Select
            label="Identity protocol"
            value={type.toUpperCase()}
            options={["OIDC", "SAML"]}
            onChange={(value) =>
              setType(value.toLowerCase() as "oidc" | "saml")
            }
          />
        </label>
        <label>
          Name
          <input
            className="settings-input"
            value={name}
            onChange={(e) => setName(e.target.value)}
          />
        </label>
        <label>
          {type === "oidc" ? "Issuer URL" : "Metadata URL"}
          <input
            className="settings-input"
            value={issuer}
            onChange={(e) => setIssuer(e.target.value)}
          />
        </label>
        {type === "oidc" && (
          <>
            <label>
              Client ID
              <input
                className="settings-input"
                value={clientId}
                onChange={(e) => setClientId(e.target.value)}
              />
            </label>
            <label>
              Client secret environment variable
              <input
                className="settings-input"
                value={secretEnv}
                onChange={(e) => setSecretEnv(e.target.value)}
                placeholder="FLOW_IDP_CLIENT_SECRET"
              />
            </label>
          </>
        )}
        <label>
          Discovery domains
          <input
            className="settings-input"
            data-i18n-ignore
            value={domains}
            onChange={(e) => setDomains(e.target.value)}
            placeholder="example.com"
          />
        </label>
        <div className="settings-identity-provider-toggles">
          <Row title="Enabled">
            <Toggle
              label="Identity provider enabled"
              checked={enabled}
              onChange={setEnabled}
            />
          </Row>
          <Row title="Require this provider">
            <Toggle
              label="Require this provider"
              checked={enforced}
              onChange={setEnforced}
            />
          </Row>
        </div>
        <footer>
          <ActionButton onClick={onClose}>Cancel</ActionButton>
          <ActionButton
            primary
            disabled={
              busy ||
              !name.trim() ||
              !issuer.trim() ||
              (type === "oidc" && !clientId.trim())
            }
            onClick={() => void submit()}
          >
            Save
          </ActionButton>
        </footer>
      </DialogContent>
    </Dialog>
  );
}

function storedUserValues(source?: UserSettings): StoredSettings["values"] {
  const values = Object.fromEntries(
    Object.entries(source ?? {}).filter(
      ([key]) =>
        !["userId", "updatedAt", "personalSettingsVersion"].includes(key),
    ),
  );
  return { ...DEFAULT_VALUES, ...values } as StoredSettings["values"];
}
function sameStoredValues(
  left: StoredSettings["values"],
  right: StoredSettings["values"],
) {
  const keys = Object.keys(left);
  return (
    keys.length === Object.keys(right).length &&
    keys.every((key) => Object.is(left[key], right[key]))
  );
}
function useUserStoredSettings(data: BootstrapData) {
  const source = data.userSettings[data.viewer.id];
  const pending = useRef(0);
  const [state, setStateInternal] = useState<StoredSettings>(() => ({
    values: storedUserValues(source),
    lists: {},
  }));
  const stateRef = useLatestRef(state);
  const setState = useCallback<
    React.Dispatch<React.SetStateAction<StoredSettings>>
  >((update) => {
    const before = stateRef.current;
    const next = typeof update === 'function' ? update(before) : update;
    const patch = Object.fromEntries(Object.entries(next.values).filter(([key,value]) => !Object.is(value,before.values[key])));
    stateRef.current = next;
    setStateInternal(next);
    if (!Object.keys(patch).length) return;
    pending.current++;
    void persistUserSettings(data.workspace.urlKey,data.viewer.id,patch as Partial<UserSettings>).catch(() => {
      setStateInternal(current => ({...current,values:{...current.values,...Object.fromEntries(Object.entries(patch).filter(([key,value]) => Object.is(current.values[key],value)).map(([key]) => [key,before.values[key]]))}}));
      toast.error('Could not save settings');
    }).finally(() => { pending.current--; });
  }, [data.workspace.urlKey,data.viewer.id,stateRef]);
  useEffect(() => {
    const next = data.userSettings[data.viewer.id];
    if (next)
      setStateInternal((current) => {
        if (pending.current) return current;
        const values = storedUserValues(next);
        return sameStoredValues(current.values, values)
          ? current
          : { ...current, values };
      });
  }, [data.userSettings, data.viewer.id]);
  useEffect(() => {
    const root = document.documentElement;
    applyTheme(state.values);
    root.style.fontSize =
      state.values.fontSize === "Small"
        ? "14px"
        : state.values.fontSize === "Large"
          ? "18px"
          : "";
    root.classList.toggle(
      "settings-pointer-cursor",
      Boolean(state.values.pointerCursor),
    );
    root.classList.toggle(
      "settings-underline-links",
      Boolean(state.values.underlineLinks),
    );
    root.classList.toggle(
      "settings-reduce-animated-media",
      Boolean(state.values.disableAnimatedImages),
    );
  }, [state.values]);
  return [state, setState] as const;
}

function title(value: string) {
  return value ? value[0].toUpperCase() + value.slice(1) : value;
}
function formatDate(value: string) {
  return new Intl.DateTimeFormat(document.documentElement.lang || "en-US", {
    month: "short",
    day: "numeric",
  }).format(new Date(value));
}
function slug(value: string) {
  return value
    .toLowerCase()
    .replace(/[^a-z0-9-]+/g, "-")
    .replace(/^-+|-+$/g, "")
    .slice(0, 32);
}
