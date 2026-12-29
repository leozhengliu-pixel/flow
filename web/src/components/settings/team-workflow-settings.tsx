import { useLatestRef } from "@/hooks/use-latest-ref";
import { SettingsTeamScope, useSettingsText } from "./use-settings-text";
import { accessReadWindow } from '@/lib/inbox-unread'
import { useBlurDraft, useBlurText } from "@/hooks/use-blur-text";
import { firstById } from '@/lib/first-by-id';
import { abortableDelay, captureWriteScope, currentWriteSession } from '@/lib/api-client'
import { useIssueReadGeneration } from '@/hooks/use-issue-read-generation'
import { readRefused, retryRead } from "@/lib/read-retry";
import { refreshAfterConfirmedWrite } from '@/lib/confirmed-write'
import { useResetOnChange } from "@/hooks/use-reset-on-change";
import { useIssueQueryRefresh } from '@/hooks/use-issue-record-groups';
import { ISSUE_STATUS_COLORS } from '@/lib/status-default-colors'
import {
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
  type ComponentType,
  type CSSProperties,
  type KeyboardEvent,
  type ReactNode,
} from "react";
import { viewerOwnsTeam } from '@/lib/settings-permissions';
import { isLastTeamOwner, LAST_TEAM_OWNER_LEAVE_WARNING, teamLeaveDisabledReason } from '@/lib/team-access';
import { ScopedFlowTooltip } from '@/components/ui/tooltip';
import * as Popover from "@radix-ui/react-popover";
import {
  ArrowUpRight,
  Settings,
  ChevronRight,
  Copy,
  GitBranch,
  MoreHorizontal,
  Plus,
  RefreshCw,
  Trash2,
  CircleCheck,
  Globe,
  Zap,
} from "lucide-react";
import { toast } from "@/lib/toast";
import { markdownPlainText } from "@/lib/markdown-plain-text";
import { RecurringIssuesSettingsPage } from "./recurring-issues-settings";
import { ParentTeamPicker } from '@/components/property/parent-team-picker';
import { RetireTeamForm } from '@/components/team/retire-team-form';
import { DELETE_TEAM_DESCRIPTION } from '@/lib/team-deletion';
import { resolvedTeamSettings, teamHierarchy } from '@/lib/team-hierarchy';
import { teamWorkflowStates } from '@/lib/team-workflow';

import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import {
  ApiError,
  createEmailIntakeAddress,
  createTriageResponsibility,
  createTriageRule,
  createWorkflowState,
  deleteGitAutomation,
  deleteTargetBranch,
  deleteTeam,
  deleteTeamCycles,
  deleteTriageResponsibility,
  deleteTriageRule,
  fetchWorkflowStates,
  listIssueRecordGroups,
  listRecurringIssues,
  reorderWorkflowStates,
  setTeamMembership,
  updateCycleSettings,
  rotateEmailIntakeAddress,
  updateEmailIntakeAddress,
  updateStructuredTeamSettings,
  updateTeam,
  updateWorkflowState,
  upsertGitAutomation,
  upsertTargetBranch,
} from "@/lib/api";
import type {
  BootstrapData,
  CycleSettings,
  DocumentTemplate,
  IssueTemplate,
  ProjectTemplate,
  Team,
  TeamSettings,
  WorkflowState,
  WorkflowStateType,
} from "@/types/flow";
import { newTeamPath, parseAppRoute, settingsPath, teamHomePath, teamLoopsPath, type SettingsPageId, type TeamSettingsSection } from "@/lib/app-routes";
import './desktop-settings.css';
import './team-hub.css';
import './mobile-team-settings.css';
import './team-subpages.css';
import { InheritBanner, InheritIcon, TeamDocsLink, TeamPageLead } from './team-page-copy';
import { TEAM_PAGE_TITLES } from './team-page-titles';
import { useNavigate } from "react-router-dom";
import {
  confirmAllowSubTeamsMembership,
  confirmApplyPermissionToSubTeams,
  getIssueSharingAudience,
  isLessRestrictiveMembership,
  isLessRestrictivePermission,
  type TeamPermissionKey,
} from "@/lib/team-security-confirms";

import { DocumentTemplateEditor, DocumentTemplateRow } from "@/components/documents/document-template-editor";
import { IssueTemplateEditor, TeamIssueTemplateList, TemplateListCard } from "./issue-template-settings";
import { ProjectTemplateListCard, TeamProjectTemplateEditor } from "./project-template-settings";
import { teamOwnedIssueTemplates } from "@/lib/issue-templates";
import {
  SettingsRow,
  SettingsSection,
  SettingsSelect as BaseSettingsSelect,
  SettingsCrumb,
  SettingsToggle,
  TeamSettingsCrumb,
  type SettingsSelectOption,
} from "./settings-primitives";
import { DomainLabelsSettings } from "./domain-settings";
import { ESTIMATE_TYPE_NAMES, estimateScaleDetails } from "@/lib/estimates";

const ESTIMATES_DOCS_URL = "https://flow.app/docs/estimates";
const HIERARCHY_DOCS_URL = "https://flow.app/docs/teams#team-hierarchy";
import { TeamMembersSettings } from "./team-members-settings";
import { confirmAction } from "@/components/ui/action-dialog-service";
import { StatusIcon } from "@/components/issue/issue-icons";
import { DefaultFavoritesSettings } from './team-default-favorites-settings';
import { TeamProjectStatusesSettingsPage } from './team-project-statuses-settings';
import { TriageResponsibilityMembers } from '@/components/triage/triage-responsibility-dialog';
import { WorkflowStateDeleteDialog } from './workflow-state-delete-dialog';
import {
  ViewGlyph,
  ViewIconPicker,
  type ViewVisual,
} from "@/components/views/view-icon-picker";
import { useI18n } from "@/i18n/i18n";
import {
  StatusColorPicker,
  StatusDragHandle,
  StatusMenuIcon,
} from "./issues-projects-settings";

import "./issues-projects-settings.css";
import { AgentSkillsIcon } from '@/components/agent/agent-icons'
import { LabelIcon, MembersIcon } from '@/components/issue/issue-icons'
import { TeamSettingsIcon } from '@/components/layout/team-menu-icons'
import { SettingsNavGlyph } from './settings-nav-glyphs'
import { TeamAccessGlyph, TeamAgentsGlyph, TeamChatGlyph, TeamCyclesGlyph, TeamEstimatesGlyph, TeamStatusesGlyph, TeamSummariesGlyph, TeamTriageGlyph } from './team-overview-glyphs'
import { TeamAgentGuidanceSettings } from './team-agent-guidance'
import { chatTeamNotificationsCopy, useChatPlatform } from '@/lib/chat-platform'
import { ChatTeamNotifications } from './chat-team-notifications'
import { IntegrationBrandIcon } from './integration-brand-icon'

const SECTIONS: {
  id: TeamSettingsSection;
  label: string;
  description: string;
}[] = [
  {
    id: "general",
    label: "General",
    description: "Name, identifier, description, and timezone",
  },
  { id: "hierarchy", label: "Team hierarchy", description: "Reflect your team structure and share workflows & settings" },
  { id: "estimates", label: "Estimates", description: "Estimate issue complexity and plan team capacity" },
  {
    id: "security",
    label: "Access and permissions",
    description:
      "Manage team access and who in the team can take certain actions",
  },
  { id: "members", label: "Members", description: "Manage team members" },
  {
    id: "notifications",
    label: "Slack notifications",
    description: "Broadcast notifications to Slack",
  },
  {
    id: "issue-labels",
    label: "Issue labels",
    description: "Labels available to this team’s issues",
  },
  {
    id: "project-labels",
    label: "Project labels",
    description: "Labels available to this team’s projects",
  },
  {
    id: "default-favorites",
    label: "Default favorites",
    description: "Resources that appear in Favorites for every team member",
  },
  {
    id: "templates",
    label: "Templates",
    description: "Pre-filled templates for issues, documents, and projects",
  },
  {
    id: "recurring-issues",
    label: "Recurring issues",
    description: "Automatically create issues on a schedule",
  },
  {
    id: "statuses",
    label: "Issue statuses",
    description: "Customize the statuses issues go through",
  },
  {
    id: "project-statuses",
    label: "Project statuses",
    description: "Customize the statuses projects go through, or inherit from parent/workspace",
  },
  {
    id: "workflow",
    label: "Workflows & automations",
    description: "Manage issue automations, git workflows and other workflows",
  },
  {
    id: "triage",
    label: "Triage",
    description: "Streamline how you handle requests from outside your team",
  },
  {
    id: "cycles",
    label: "Cycles",
    description: "Focus your team over short, time-boxed windows",
  },
  {
    id: "agents",
    label: "Team agents",
    description: "Add guidance for how agents should operate within this team",
  },
  {
    id: "agent-connectors",
    label: "Agent connectors",
    description: "Add MCP connectors that team members can use with Flow Agent",
  },
  {
    id: "agent-skills",
    label: "Agent skills",
    description: "Agent skills shared with this team",
  },
  {
    id: "ai-updates",
    label: "Project updates",
    description:
      "Automatically generate updates using recent activity and defined rules",
  },
  {
    id: "ai-summaries",
    label: "Resolved thread summaries",
    description: "Automatically generate summaries for resolved threads",
  },
];
/** Page titles where they differ from the overview row label. */
const TEAM_SECTION_TITLES: Partial<Record<TeamSettingsSection, string>> = {
  members: "Team members",
  "issue-labels": "Team issue labels",
  "project-labels": "Team project labels",
  templates: "Team templates",
};

/** Time zones offered in a team's General settings (the saved zone is always offered too). */
const TEAM_TIMEZONES = [
  "Etc/UTC", "Pacific/Honolulu", "America/Anchorage", "America/Los_Angeles", "America/Denver", "America/Chicago", "America/New_York",
  "America/Sao_Paulo", "Atlantic/Azores", "Europe/London", "Europe/Paris", "Europe/Berlin", "Europe/Athens", "Europe/Moscow",
  "Asia/Dubai", "Asia/Kolkata", "Asia/Dhaka", "Asia/Bangkok", "Asia/Shanghai", "Asia/Tokyo", "Australia/Sydney", "Pacific/Auckland",
];
function timezoneOptions(current: string) {
  return current && !TEAM_TIMEZONES.includes(current) ? [current, ...TEAM_TIMEZONES] : TEAM_TIMEZONES;
}
/** "GMT-8:00 – Pacific Time - Los Angeles": UTC offset now, the zone's generic name and its city. */
function timezoneLabel(zone: string) {
  try {
    const now = new Date();
    const part = (timeZoneName: Intl.DateTimeFormatOptions["timeZoneName"]) =>
      new Intl.DateTimeFormat("en-US", { timeZone: zone, timeZoneName }).formatToParts(now).find((item) => item.type === "timeZoneName")?.value ?? "";
    const offset = /GMT([+-])(\d{1,2})(?::(\d{2}))?/.exec(part("longOffset"));
    const gmt = offset ? `GMT${offset[1]}${Number(offset[2])}:${offset[3] ?? "00"}` : "GMT+0:00";
    const city = zone === "Etc/UTC" ? "UTC" : (zone.split("/").pop() ?? zone).replaceAll("_", " ");
    const name = zone === "Etc/UTC" ? "Coordinated Universal Time" : part("longGeneric") || part("long");
    return `${gmt} – ${name} - ${city}`;
  } catch {
    return zone;
  }
}
const STATUS_GROUPS: {
  type: WorkflowStateType;
  label: string;
  reserved?: boolean;
}[] = [
  { type: "backlog", label: "Backlog" },
  { type: "unstarted", label: "Unstarted" },
  { type: "started", label: "Started" },
  { type: "completed", label: "Completed" },
  { type: "canceled", label: "Canceled" },
  { type: "canceled", label: "Duplicate", reserved: true },
];

export function TeamWorkflowSettings({
  data,
  team,
  section,
  onNavigate,
  onOpenTeams,
  onReload,
  subPath,
}: {
  data: BootstrapData;
  team: Team;
  section: TeamSettingsSection;
  onNavigate: (section: TeamSettingsSection, subPath?: string) => void;
  onOpenTeams?: () => void;
  onReload: () => Promise<void>;
  /** Sub-page within the section, e.g. "issue/new" under templates. */
  subPath?: string;
}) {
  const { t } = useI18n();
  const chat = useChatPlatform(data);
  const chatCopy = chatTeamNotificationsCopy(chat.platform);
  const scope = JSON.stringify([data.workspace.id, data.viewer.id, team.id]);
  const latest = useLatestRef({ scope, key: team.key });
  const sameTeam = () => {
    const route = parseAppRoute(location.pathname);
    return latest.current.scope === scope && (!("teamKey" in route) || !route.teamKey || route.teamKey.toLowerCase() === latest.current.key.toLowerCase());
  };
  if (section === "statuses")
    return (
      <StatusesSettings
        key={JSON.stringify([data.workspace.id, data.viewer.id, data.viewerRole, data.sync?.authzEpoch, team.id,
          data.teamSettings?.[team.id]?.inheritWorkflowStatuses ? data.teamSettings[team.id].parentTeamId : null])}
        data={data}
        team={team}
        onBack={() => onNavigate("overview")}
        onReload={onReload}
      />
    );
  if (section === "members")
    return (
      <>
        <TeamSettingsCrumb team={team} onClick={() => onNavigate("overview")} />
        <TeamMembersSettings key={team.id} data={data} team={team} onReload={onReload} />
      </>
    );
  if (section === "issue-labels" || section === "project-labels")
    return (
      <>
        <TeamSettingsCrumb team={team} onClick={() => onNavigate("overview")} />
        <DomainLabelsSettings
          key={`${team.id}:${section}`}
          data={data}
          team={team}
          resourceType={section === "issue-labels" ? "issue" : "project"}
          onReload={onReload}
        />
      </>
    );
  if (section === "templates") {
    const page = teamTemplateEditorPage({ data, team, subPath, onClose: () => onNavigate("templates"), onDuplicate: (next) => onNavigate("templates", next), onReload });
    if (page) return page;
  }
  if (section === "recurring-issues")
    return (
      <RecurringIssuesSettingsPage
        key={team.id}
        data={data}
        team={team}
        subPath={subPath}
        onBack={() => onNavigate("overview")}
        onNavigateSubPath={(next) => onNavigate("recurring-issues", next)}
        onReload={onReload}
      />
    );
  if (section === "project-statuses")
    return (
      <TeamProjectStatusesSettingsPage
        key={team.id}
        data={data}
        team={team}
        onBack={() => onNavigate("overview")}
        onReload={onReload}
      />
    );
  const Content = TEAM_SECTION_COMPONENTS[section];
  return (
    <>
      {section !== "overview" ? (
        <TeamSettingsCrumb team={team} onClick={() => onNavigate("overview")} />
      ) : onOpenTeams && (
        <SettingsCrumb onClick={onOpenTeams}>{t("Teams")}</SettingsCrumb>
      )}
      <header className="settings-page-header team-settings-header">
        <div>
          <h1>
            {section === "overview" ? (
              <span data-i18n-ignore>{team.name}</span>
            ) : section === "notifications" ? (
              chat.format(t(chatCopy.title))
            ) : (
              t(TEAM_PAGE_TITLES[section] ?? TEAM_SECTION_TITLES[section] ?? SECTIONS.find((item) => item.id === section)?.label ?? "")
            )}
          </h1>
          {section === "overview" ? <p>{t(team.private || data.teamSettings?.[team.id]?.access === 'private' ? 'Only accessible to team members' : 'Accessible to all workspace members')}</p> : section === "hierarchy" ? <p>{t("Teams can be nested to reflect your team structure and to share workflows and settings.")} <a className="feature-docs-link" href={HIERARCHY_DOCS_URL} target="_blank" rel="noreferrer">{t("Docs")}<ArrowUpRight size={11} aria-hidden="true" /></a></p> : section === "templates" ? <TeamTemplatesDescription workspaceSlug={data.workspace.urlKey} withSubTeams={activeSubTeams(data, team).length > 0} /> : section === "notifications" ? <p>{chat.format(t(activeSubTeams(data, team).some((item) => !item.private && data.teamSettings?.[item.id]?.access !== "private") ? chatCopy.leadWithSubTeams : chatCopy.lead))}</p> : section === "security" ? <p>{t(data.viewerRole === "owner" ? "All workspace owners and admins are automatically considered team owners" : "All workspace admins are automatically considered team owners")}</p> : <TeamPageLead section={section} t={t} />}
        </div>
        {section === 'overview' && <TeamOverviewShortcut path={teamHomePath(data.workspace.urlKey, team.key)}/>}
      </header>
      {section === "overview" && (
        <TeamOverview
          data={data}
          team={team}
          onNavigate={onNavigate}
          onReload={onReload}
          action={subPath}
          onActionHandled={() => onNavigate("overview")}
          onOpenTeams={onOpenTeams}
        />
      )}
      {section === "agents" && (
        <>
          <TeamAgentsSettings data={data} />
          <TeamAgentGuidanceSettings data={data} team={team} onReload={onReload} />
        </>
      )}
      {section === "agent-connectors" && (
        <TeamAgentConnectorsSettings data={data} team={team} onReload={onReload} />
      )}
      {Content && (
        <SettingsTeamScope.Provider value={sameTeam}>
          <Content
            key={["general", "ai-updates"].includes(section) ? scope : undefined}
            data={data}
            team={team}
            onReload={onReload}
            subPath={subPath}
            onNavigateSubPath={(next) => onNavigate(section, next)}
          />
        </SettingsTeamScope.Provider>
      )}
    </>
  );
}

/** The header's "Team overview" button opens the team's own home page. */
function TeamOverviewShortcut({ path }: { path: string }) {
  const { t } = useI18n();
  const navigate = useNavigate();
  return <button className="team-overview-shortcut" type="button" onClick={() => navigate(path)}>{t('Team overview')}<ChevronRight size={14}/></button>;
}

type TeamSectionComponent =ComponentType<{
  data: BootstrapData;
  team: Team;
  onReload: () => Promise<void>;
  subPath?: string;
  onNavigateSubPath?: (subPath?: string) => void;
}>;
const TEAM_SECTION_COMPONENTS: Partial<
  Record<TeamSettingsSection, TeamSectionComponent>
> = {
  general: GeneralSettings,
  hierarchy: TeamHierarchySettings,
  estimates: TeamEstimatesSettings,
  security: AccessSettings,
  notifications: SlackSettings,
  templates: TemplatesSettings,
  workflow: WorkflowSettings,
  triage: TriageSettings,
  cycles: CyclesSettings,
  "agent-skills": AgentSkillsSettings,
  "default-favorites": DefaultFavoritesSettings,
  "ai-updates": ProjectUpdatePromptSettings,
  "ai-summaries": ResolvedSummariesSettings,
};

function useTeamSettings(
  data: BootstrapData,
  team: Team,
  onReload: () => Promise<void>,
) {
  const { t } = useI18n();
  const [settings, setSettings] = useState(
    data.teamSettings?.[team.id] ?? defaultTeamSettings(team.id, data.states),
  );
  const [persisted, setPersisted] = useState(settings);
  useResetOnChange([data.states, data.teamSettings, team.id], () => {
    const next = data.teamSettings?.[team.id] ?? defaultTeamSettings(team.id, data.states);
    setPersisted(next);
    setSettings(next);
  });
  const save = async (patch: Partial<TeamSettings>) => {
    const changed = Object.fromEntries(
      Object.entries(patch).filter(
        ([key, value]) =>
          JSON.stringify(value) !==
          JSON.stringify(persisted[key as keyof TeamSettings]),
      ),
    ) as Partial<TeamSettings>;
    if (Object.keys(changed).length) await saveText(changed);
  };
  const saveText = async (changed: Partial<TeamSettings>) => {
    const previous = settings;
    setSettings({ ...settings, ...changed });
    try {
      const next = await updateStructuredTeamSettings(team.id, changed);
      setPersisted(next);
      setSettings(next);
      refreshAfterConfirmedWrite(onReload);
    } catch (error) {
      setSettings(previous);
      toast.error(t(message(error)));
      return false;
    }
  };
  return { settings, save, saveText };
}

function TeamOverview({
  data,
  team,
  onNavigate,
  onReload,
  action,
  onActionHandled,
  onOpenTeams,
}: {
  data: BootstrapData;
  team: Team;
  onNavigate: (section: TeamSettingsSection) => void;
  onReload: () => Promise<void>;
  /** Deep-linked action: "retire", "set-parent", "change-parent" or "remove-parent". */
  action?: string;
  onActionHandled: () => void;
  onOpenTeams?: () => void;
}) {
  const { t } = useI18n();
  const estimateTypeNames = useEstimateTypeNames();
  const chat = useChatPlatform(data);
  const { settings, save } = useTeamSettings(data, team, onReload);
  const recurringRefresh = useIssueQueryRefresh(data.workspace.urlKey, Boolean(data.issueCollectionPaged));
  const [generation, readController] = useIssueReadGeneration(data.workspace.urlKey);
  const scope = JSON.stringify([generation, data.viewer.id, data.workspace.id, data.workspace.urlKey, data.sync?.authzEpoch, team.id]);
  const [recurringCount, setRecurringCount] = useState<{ scope: string; count: number }>();
  useEffect(() => {
    if (!data.issueCollectionPaged) return;
    const controller = readController();
    void retryRead(controller.signal, () => listRecurringIssues(team.id, controller.signal)).then(({ issues }) => {
      if (!controller.signal.aborted) setRecurringCount({ scope, count: issues.length });
    }).catch(error => {
      if (!controller.signal.aborted && readRefused(error)) setRecurringCount(undefined);
    });
    return () => controller.abort();
  }, [readController, data.issueCollectionPaged, data.issueCollectionRevision, data.viewer.id, data.workspace.id, recurringRefresh, team.id, scope]);
  // The reference app "dangerousOperations": hierarchy, retire and delete are team-owner only.
  const owner = viewerOwnsTeam(data, team.id);
  // The reference app's reasons on the disabled danger-zone actions.
  const lastActiveTeam = !team.retiredAt && data.teams.filter((item) => !item.retiredAt).length <= 1;
  const leaveReason = teamLeaveDisabledReason(data, team);
  const retireReason = lastActiveTeam
    ? "Can't retire the last active team in the workspace"
    : !owner
      ? "Only workspace owners, admins, and team owners can retire teams"
      : undefined;
  const deleteReason = !owner
    ? "Only workspace owners, admins, and team owners can delete teams"
    : lastActiveTeam
      ? "Can't delete the last active team in the workspace"
      : undefined;
  const retireRequested = Boolean(owner && action === "retire" && !team.retiredAt);
  const [retireOpen, setRetireOpen] = useState(retireRequested);
  useResetOnChange([action, owner, team.retiredAt], () => {
    if (retireRequested) setRetireOpen(true);
  });
  const parentAction = action === "set-parent" || action === "change-parent" ? "pick" : action === "remove-parent" ? "remove" : undefined;
  const descendantCount = Math.max(0, teamHierarchy(data.teams, data.teamSettings).subtree(team.id).size - 1);
  const retire = async () => {
    if (!team.retiredAt) {
      setRetireOpen(true);
      return;
    }
    if (
      !(await confirmAction(`${t("Restore")} ${team.name}?`, {
        confirmLabel: t("Restore team"),
        danger: false,
        description:
          descendantCount > 0
            ? `This team and ${descendantCount} nested sub-team${descendantCount === 1 ? "" : "s"} will be restored together.`
            : undefined,
      }))
    )
      return;
    try {
      await updateTeam(data.workspace.urlKey, team.id, {
        retired: false,
        subTeamAction: "retire",
      });
      refreshAfterConfirmedWrite(onReload);
    } catch (error) {
      toast.error(message(error));
    }
  };
  const remove = async () => {
    if (
      !(await confirmAction(`Delete ${team.name}?`, {
        description: t(DELETE_TEAM_DESCRIPTION),
        confirmLabel: t("Delete team"),
      }))
    )
      return;
    try {
      await deleteTeam(data.workspace.urlKey, team.id);
      toast.success(t("Team deleted"));
      onOpenTeams?.();
      refreshAfterConfirmedWrite(onReload);
    } catch (error) {
      toast.error(message(error));
    }
  };
  const leave = async () => {
    if (
      !(await confirmAction(t("Leave this team?"), {
        description: isLastTeamOwner(data, team.id) ? `${team.name}. ${t(LAST_TEAM_OWNER_LEAVE_WARNING)}` : team.name,
        confirmLabel: t("Leave team"),
      }))
    )
      return;
    try {
      await setTeamMembership(
        data.workspace.urlKey,
        team.id,
        data.viewer.id,
        false,
        "member",
      );
      refreshAfterConfirmedWrite(onReload);
    } catch (error) {
      toast.error(message(error));
    }
  };
  const summary = (id: TeamSettingsSection) => {
    const count = (value: number, singular: string, plural: string) => value
      ? t(value === 1 ? singular : plural).replace('{count}', () => String(value))
      : t('None');
    switch (id) {
      case 'members': { const size = data.teamMembers.filter(item => item.teamId === team.id).length; return count(size, '{count} member', '{count} members'); }
      case 'notifications': return t(Object.values(settings.slackNotifications ?? {}).some(Boolean) ? 'On' : 'Off');
      case 'issue-labels': return count(data.labels.filter(item => item.scope === team.id && !item.archivedAt && (!item.resourceType || item.resourceType === 'issue')).length, '{count} label', '{count} labels');
      case 'project-labels': return count(data.labels.filter(item => item.scope === team.id && !item.archivedAt && item.resourceType === 'project').length, '{count} label', '{count} labels');
      case 'templates': return count(teamOwnedIssueTemplates(data.issueTemplates, new Set([team.id])).length + (data.projectTemplates ?? []).filter(item => item.visibility === 'teams' && projectTemplateTeam(item) === team.id).length + (data.documentTemplates ?? []).filter(item => item.teamId === team.id).length, '{count} template', '{count} templates');
      case 'recurring-issues': {
        const size = data.issueCollectionPaged ? recurringCount?.scope === scope ? recurringCount.count : undefined : data.issues.filter(item => item.team.id === team.id && item.recurrence && !item.archivedAt).length;
        return size === undefined ? '' : count(size, '{count} issue', '{count} issues');
      }
      case 'statuses': return count(teamWorkflowStates(data, team.id).length, '{count} status', '{count} statuses');
      case 'project-statuses': return count(data.projectStatuses.length, '{count} status', '{count} statuses');
      case 'triage': return t(settings.triageEnabled ? 'Enabled' : 'Off');
      case 'cycles': {
        const cycles = data.cycleSettings?.[team.id];
        if (!cycles?.enabled) return t('Off');
        const every = cycles.durationWeeks === 1 ? t('Every week') : t('Every {count} weeks').replace('{count}', () => String(cycles.durationWeeks));
        return cycles.cooldownWeeks ? `${every}, ${t('{count} week cooldown').replace('{count}', () => String(cycles.cooldownWeeks))}` : every;
      }
      case 'estimates': return t(estimateTypeNames[resolvedTeamSettings(data.teamSettings ?? {}, team.id)?.estimateType ?? settings.estimateType] ?? 'Not in use');
      case 'agent-skills': return count((settings.agentSkills ?? []).length, '{count} skill', '{count} skills');
      case 'agent-connectors': return count((settings.agentConnectors ?? []).length, '{count} connector', '{count} connectors');
      default: return undefined;
    }
  };
  const icons: Partial<Record<TeamSettingsSection, ComponentType<{ size?: number }>>> = {
    general: () => <TeamSettingsIcon />,
    security: TeamAccessGlyph,
    members: MembersIcon,
    hierarchy: ({ size }) => <SettingsNavGlyph name="teams" size={size}/>,
    estimates: TeamEstimatesGlyph,
    notifications: TeamChatGlyph,
    'issue-labels': LabelIcon,
    'project-labels': LabelIcon,
    templates: MobileTemplatesIcon,
    'recurring-issues': MobileRecurringIcon,
    statuses: TeamStatusesGlyph,
    'project-statuses': ({ size }) => <SettingsNavGlyph name="projectStatuses" size={size}/>,
    workflow: CircleCheck,
    triage: TeamTriageGlyph,
    cycles: TeamCyclesGlyph,
    agents: TeamAgentsGlyph,
    'agent-skills': AgentSkillsIcon,
    'agent-connectors': Globe,
    'ai-updates': ({ size }) => <SettingsNavGlyph name="projectUpdates" size={size}/>,
    'ai-summaries': TeamSummariesGlyph,
  };
  const hubCopy: Partial<Record<TeamSettingsSection, { label: string; description?: string }>> = {
    'issue-labels': { label: 'Labels' },
    'project-labels': { label: 'Labels' },
    statuses: { label: 'Statuses' },
    'project-statuses': { label: 'Statuses', description: 'Customize the statuses projects go through' },
    templates: { label: 'Templates', description: 'Pre-filled templates for issues, projects, and documents' },
    workflow: { label: 'Automations', description: 'Create issues by email and automate status updates, closing, and archiving' },
    notifications: { label: chat.name, description: 'Manage team notifications and automatically create project channels' },
    'agent-connectors': { label: 'Agent connectors', description: 'MCP connectors shared with this team' },
    'agent-skills': { label: 'Agent skills', description: 'Flow Agent skills shared with this team' },
  };
  const group = (title: string | undefined, ids: (TeamSettingsSection | 'loops')[]) => (
    <TeamSection title={title}>
      <div className="team-overview-list" data-team-overview-group={ids.join("-")}>
        {ids.map((id) => {
          if (id === 'loops') {
            const size = (data.loops ?? []).filter(item => item.teamId === team.id && item.status !== 'draft').length;
            return <div key={id} className="team-overview-row-shell"><a data-team-overview-row={id} href={teamLoopsPath(data.workspace.urlKey, team.key)}><span className="team-overview-icon"><SettingsNavGlyph name="loops" size={16}/></span><span className="team-overview-copy"><strong>Loops</strong><small>{t('Automated agent workflows that run on a schedule or when an issue is updated')}</small></span><span className="team-overview-summary">{size > 0 ? t(size === 1 ? '{count} loop' : '{count} loops').replace('{count}', () => String(size)) : ''}</span><ChevronRight size={15}/></a></div>;
          }
          const item = SECTIONS.find((value) => value.id === id)!;
          const Icon = icons[id] ?? Settings;
          const rowSummary = summary(id);
          const copy = hubCopy[id];
          const content = <>
            <span className="team-overview-icon"><Icon size={16}/></span>
            <span className="team-overview-copy"><strong>{id === 'notifications' ? chat.name : t(copy?.label ?? item.label)}</strong><small>{t(copy?.description ?? item.description)}</small></span>
            {rowSummary !== undefined && <span className="team-overview-summary">{rowSummary}</span>}
            <ChevronRight size={15}/>
          </>;
          const row = <a data-team-overview-row={id} href={settingsPath(data.workspace.urlKey, 'team', team.key, id)} onClick={event => { if (!event.metaKey && !event.ctrlKey && !event.shiftKey && !event.altKey && event.button === 0) { event.preventDefault(); onNavigate(item.id); } }}>{content}</a>;
          return <div key={item.id} className="team-overview-row-shell">{row}</div>;
        })}
      </div>
    </TeamSection>
  );
  return (
    <div className="team-overview-page">
      {group(undefined, owner ? ["general", "members", "security", "hierarchy"] : ["general", "members", "hierarchy"])}
      {group(t("Issues"), ["issue-labels", "statuses", "estimates", "recurring-issues"])}
      {group(t("Projects"), ["project-labels", "project-statuses"])}
      {group(t("Workflows"), ["templates", "triage", "cycles", "workflow", "notifications"])}
      {group(t("AI & agents"), ["agents", "agent-skills", "agent-connectors", "loops", "ai-updates", "ai-summaries"])}
      {parentAction && <TeamSection
        title="Team hierarchy"
        description="Organize teams into a hierarchy of up to five levels."
      >
        <fieldset className="settings-read-only-fields" disabled={!owner}>
          <ParentTeamPicker data={data} teams={data.teams} settings={data.teamSettings} teamId={team.id} value={settings.parentTeamId} action={owner ? parentAction : undefined} onActionHandled={onActionHandled} onChange={value => { void save({parentTeamId: value}) }}/>
        </fieldset>
      </TeamSection>}
      <TeamSection title="Danger zone">
        {/* An admin managing a team they are not in only sees Retire and Delete. */}
        {data.teamMembers.some((item) => item.teamId === team.id && item.userId === data.viewer.id) && (
          <TeamRow
            title="Leave team"
            description="Remove yourself as a member of this team"
          >
            <ScopedFlowTooltip label={leaveReason ? t(leaveReason) : undefined}>
              <span className="settings-action-hint">
                <button
                  type="button"
                  className="settings-action"
                  disabled={Boolean(leaveReason)}
                  onClick={() => void leave()}
                >
                  Leave team…
                </button>
              </span>
            </ScopedFlowTooltip>
          </TeamRow>
        )}
        <TeamRow
          title={team.retiredAt ? "Restore team" : "Retire team"}
          description="Prevent creating and updating issues in this team while preserving all historical data"
        >
          <ScopedFlowTooltip label={retireReason ? t(retireReason) : undefined}>
            <span className="settings-action-hint">
              <button
                type="button"
                className="settings-action"
                disabled={Boolean(retireReason)}
                onClick={() => void retire()}
              >
                {team.retiredAt ? "Restore…" : "Retire…"}
              </button>
            </span>
          </ScopedFlowTooltip>
        </TeamRow>
        <TeamRow
          title="Delete team"
          description="Permanently delete this team and all its data, with a 30-day restoration window"
        >
          <ScopedFlowTooltip label={deleteReason ? t(deleteReason) : undefined}>
            <span className="settings-action-hint">
              <button
                type="button"
                className="settings-action"
                disabled={Boolean(deleteReason)}
                onClick={() => void remove()}
              >
                Delete…
              </button>
            </span>
          </ScopedFlowTooltip>
        </TeamRow>
      </TeamSection>
      <RetireTeamForm
        open={retireOpen}
        onOpenChange={(open) => {
          setRetireOpen(open);
          if (!open && action === "retire") onActionHandled();
        }}
        data={data}
        team={team}
        onReload={onReload}
      />
    </div>
  );
}

function MobileTemplatesIcon({ size = 16 }: { size?: number }) {
  return <svg aria-hidden="true" width={size} height={size} viewBox="0 0 16 16" fill="currentColor"><path d="M11.25 1A3.75 3.75 0 0 1 15 4.75v4.855c0 .466-.186.912-.516 1.24l-3.665 3.646A1.75 1.75 0 0 1 9.585 15H4.75A3.75 3.75 0 0 1 1 11.25v-6.5A3.75 3.75 0 0 1 4.75 1h6.5Zm0 1.5h-6.5A2.25 2.25 0 0 0 2.5 4.75v6.5a2.25 2.25 0 0 0 2.25 2.25h3.249L8 10.75a2.75 2.75 0 0 1 2.582-2.745L10.75 8h2.75V4.75a2.25 2.25 0 0 0-2.25-2.25Zm2.25 7h-2.75c-.69 0-1.25.56-1.25 1.25l-.001 2.75h.086a.25.25 0 0 0 .176-.073l3.665-3.645a.25.25 0 0 0 .074-.177V9.5Z" /></svg>;
}

function MobileRecurringIcon({ size = 16 }: { size?: number }) {
  return <svg aria-hidden="true" width={size} height={size} viewBox="0 0 16 16" fill="currentColor"><path d="M15 5C15 2.79086 13.2091 1 11 1H5C2.79086 1 1 2.79086 1 5V11C1 13.2091 2.79086 15 5 15H6.25C6.66421 15 7 14.6642 7 14.25C7 13.8358 6.66421 13.5 6.25 13.5H5C3.61929 13.5 2.5 12.3807 2.5 11V6H13.5V6.25C13.5 6.66421 13.8358 7 14.25 7C14.6642 7 15 6.66421 15 6.25V5ZM11 7.25C10.5858 7.25 10.25 7.58579 10.25 8C10.25 8.41421 10.5858 8.75 11 8.75C12.2426 8.75 13.25 9.75736 13.25 11H12.6403C12.2622 11 12.0952 11.4761 12.3904 11.7123L13.7501 12.8001C13.8962 12.917 14.1038 12.917 14.2499 12.8001L15.6095 11.7123C15.9048 11.4761 15.7378 11 15.3597 11H14.75C14.75 8.92893 13.071 7.25 11 7.25ZM6.64029 11H7.24998C7.24998 13.0711 8.92891 14.75 11 14.75C11.4142 14.75 11.75 14.4142 11.75 14C11.75 13.5858 11.4142 13.25 11 13.25C9.75734 13.25 8.74998 12.2426 8.74998 11H9.35967C9.73778 11 9.9048 10.5239 9.60955 10.2877L8.24986 9.1999C8.10377 9.08303 7.89619 9.08303 7.7501 9.1999L6.39041 10.2877C6.09516 10.5239 6.26218 11 6.64029 11Z" /></svg>;
}

function TeamNameInput({ value, save }: { value: string; save: (name: string) => Promise<string> }) {
  const name = useBlurText(value, save);
  return <input className="settings-input" aria-label="Name" {...name} />;
}

function TeamDescription({ value, save }: { value: string; save: (description: string) => Promise<string | undefined> }) {
  const { t } = useI18n();
  const [text, setText] = useState<string>();
  const draft = useBlurDraft(value, save, undefined, setText);
  return <textarea
    className="team-description-input"
    aria-label={t("Team description")}
    placeholder={t("e.g. Builds and maintains core platform infrastructure")}
    value={text ?? draft.value}
    onChange={event => draft.onChange(event.target.value)}
    onBlur={draft.onBlur}
  />;
}

function GeneralSettings({
  data,
  team,
  onReload,
  estimatesOnly = false,
}: {
  data: BootstrapData;
  team: Team;
  onReload: () => Promise<void>;
  estimatesOnly?: boolean;
}) {
  const { t } = useI18n();
  const estimateTypeNames = useEstimateTypeNames();
  const initial =
    data.teamSettings?.[team.id] ?? defaultTeamSettings(team.id, data.states);
  const [settings, setSettings] = useState(initial);
  const [icon, setIcon] = useState(team.icon || "Team");
  const [color, setColor] = useState(team.color);
  useResetOnChange(
    [
      data.states,
      data.teamSettings,
      team.color,
      team.icon,
      team.id,
    ],
    () => {
      setSettings(
        data.teamSettings?.[team.id] ?? defaultTeamSettings(team.id, data.states),
      );
      setIcon(team.icon || "Team");
      setColor(team.color);
    },
  );
  const writeSettings = async (changed: Partial<TeamSettings> & { identifier?: string }) => {
    const saved = await updateStructuredTeamSettings(team.id, changed);
    setSettings(saved);
    refreshAfterConfirmedWrite(onReload);
    return saved;
  };
  const save = async (
    patch: Partial<TeamSettings>,
  ) => {
    const persisted = data.teamSettings?.[team.id] ?? initial;
    const changed = Object.fromEntries(
      Object.entries(patch).filter(([key, value]) =>
        JSON.stringify(value) !== JSON.stringify(persisted[key as keyof TeamSettings]),
      ),
    ) as Partial<TeamSettings> & { identifier?: string };
    if (!Object.keys(changed).length) return;
    await writeSettings(changed).catch(error => toast.error(message(error)));
  };
  const reportFailure = (error: unknown): never => {
    toast.error(message(error));
    throw error;
  };
  const identifier = useSettingsText(team.key, team.id, value => writeSettings({ identifier: value }).catch(error => { toast.error(message(error)); return false }));
  const saveVisual = async ({
    icon: nextIcon,
    color: nextColor,
  }: ViewVisual) => {
    if (
      nextIcon === (team.icon || "Team") &&
      nextColor.toLowerCase() === team.color.toLowerCase()
    )
      return;
    setIcon(nextIcon);
    setColor(nextColor);
    try {
      await updateTeam(data.workspace.urlKey, team.id, {
        icon: nextIcon,
        color: nextColor,
      });
      refreshAfterConfirmedWrite(onReload);
    } catch (error) {
      setIcon(team.icon || "Team");
      setColor(team.color);
      toast.error(message(error));
    }
  };
  return (
    <>
      {!estimatesOnly && <>
      <TeamSection>
        <TeamRow title="Name">
          <div className="team-icon-name-control">
            <ViewIconPicker
              color={color}
              icon={icon}
              onChange={(visual) => void saveVisual(visual)}
              prependTeam
              triggerClassName="team-icon-trigger"
            />
            <TeamNameInput value={team.name} save={name => updateTeam(data.workspace.urlKey, team.id, { name })
              .then(saved => { refreshAfterConfirmedWrite(onReload); return saved?.name ?? name; }, reportFailure)} />
          </div>
        </TeamRow>
        <InputRow
          title="Identifier"
          description="Used in issue IDs"
          {...identifier}
          onChange={value => identifier.onChange(value.toUpperCase().replace(/[^A-Z0-9]/g, "").slice(0, 5))}
        />
      </TeamSection>
      <TeamSection
        title="Description"
        description="A short summary shown on the team page"
      >
        <TeamDescription
          value={initial.description ?? ""}
          save={description => writeSettings({ description }).then(saved => saved.description, reportFailure)}
        />
      </TeamSection>
      <TeamSection
        title="Timezone"
        description="Used for team schedules, dates, and cycle start times"
      >
        <SelectRow
          title="Timezone"
          value={settings.timezone}
          options={timezoneOptions(settings.timezone)}
          labels={Object.fromEntries(timezoneOptions(settings.timezone).map((zone) => [zone, timezoneLabel(zone)]))}
          onChange={(value) => save({ timezone: value })}
        />
      </TeamSection>
      <TeamSection title="Team initiatives">
        <ToggleRow
          title="Hide initiatives in the team sidebar"
          checked={settings.showInitiatives === false}
          onChange={(value) => save({ showInitiatives: !value })}
        />
      </TeamSection>
      <TeamSection title="Other">
        <ToggleRow
          title="Enable detailed issue history"
          description="Each change to an issue receives and persists a distinct history entry, creating a more detailed history for auditing purposes."
          checked={settings.detailedHistory}
          onChange={(value) => save({ detailedHistory: value })}
        />
      </TeamSection>
      </>}
      {estimatesOnly && <TeamSection title="Estimates" description={<>{t("Used to estimate issue complexity and plan cycle capacity.")} <a className="feature-docs-link" href={ESTIMATES_DOCS_URL} target="_blank" rel="noreferrer">{t("Docs")}<ArrowUpRight size={11} aria-hidden="true" /></a></>}>
        {(settings.parentTeamId || settings.inheritIssueEstimation) && <ToggleRow
          title="Inherit estimate settings from parent team"
          description="Keep these settings in sync with parent team"
          checked={settings.inheritIssueEstimation}
          onChange={(value) => save({ inheritIssueEstimation: value })}
        />}
        {settings.inheritIssueEstimation ? <TeamRow title="Issue estimation" description="This team is inheriting estimate settings from its parent team."><span className="team-inherited-value">{data.teams.find((item) => item.id === settings.parentTeamId)?.name ?? t(estimateTypeNames[settings.estimateType])}</span></TeamRow> : <SelectRow
          title="Issue estimation"
          value={settings.estimateType}
          options={["notUsed", "exponential", "fibonacci", "flow", "tShirt"]}
          labels={estimateTypeNames}
          hints={Object.fromEntries(
            (["exponential", "fibonacci", "flow", "tShirt"] as const).map((type) => [
              type,
              estimateScaleDetails(type, settings.estimateAllowZero, settings.estimateExtended, t),
            ]),
          )}
          onChange={(value) =>
            save({ estimateType: value as TeamSettings["estimateType"] })
          }
        />}
        {settings.estimateType !== "notUsed" && !settings.inheritIssueEstimation && (
          <div className="team-estimate-options">
            <ToggleRow
              className="team-estimate-option"
              title="Allow zero estimates"
              description="When enabled, issues can be estimated with zero points. This is useful if, for example, you don’t want to count parent issues towards the total estimate."
              checked={Boolean(settings.estimateAllowZero)}
              onChange={(value) => save({ estimateAllowZero: value })}
            />
            <ToggleRow
              className="team-estimate-option"
              title="Extended estimate scale"
              description="When enabled, the estimate scale is extended. This is normally not recommended, as large estimates usually mean that an issue should be broken up into smaller issues."
              checked={Boolean(settings.estimateExtended)}
              onChange={(value) => save({ estimateExtended: value })}
            />
            <ToggleRow
              className="team-estimate-option"
              title="Count unestimated issues"
              description="When enabled, issues without an estimate will count as 1 estimate point. When disabled, they count as 0 estimate points."
              checked={settings.estimateCountUnestimated !== false}
              onChange={(value) => save({ estimateCountUnestimated: value })}
            />
          </div>
        )}
      </TeamSection>}
    </>
  );
}

function useEstimateTypeNames() {
  const { locale } = useI18n();
  return locale === "zh-CN" ? { ...ESTIMATE_TYPE_NAMES, flow: "线性" } : ESTIMATE_TYPE_NAMES;
}

function TeamEstimatesSettings({ data, team, onReload }: { data: BootstrapData; team: Team; onReload: () => Promise<void> }) {
  const { t } = useI18n();
  const estimateTypeNames = useEstimateTypeNames();
  const { settings, save } = useTeamSettings(data, team, onReload);
  const inheritedFromParent = Boolean(settings.inheritIssueEstimation);
  const inheritingSubTeams = activeSubTeams(data, team).filter((item) => data.teamSettings?.[item.id]?.inheritIssueEstimation && data.teamSettings?.[item.id]?.parentTeamId === team.id).length;
  return (
    <>
      <InheritBanner
        count={inheritingSubTeams}
        one="has opted to inherit this team’s estimate settings"
        many="have opted to inherit this team’s estimate settings"
        description={inheritingSubTeams === 1 ? "Any changes will be automatically synced to the inheriting sub-team" : "Any changes will be automatically synced to the inheriting sub-teams"}
        href={settingsPath(data.workspace.urlKey, "teams")}
        t={t}
      />
      <TeamSection>
        {(settings.parentTeamId || settings.inheritIssueEstimation) && <ToggleRow
          title="Inherit estimate settings from parent team"
          description="Keep these settings in sync with parent team"
          checked={settings.inheritIssueEstimation}
          onChange={(value) => save({ inheritIssueEstimation: value })}
        />}
        {inheritedFromParent ? <TeamRow title="Issue estimation" description="This team is inheriting estimate settings from its parent team."><span className="team-inherited-value">{data.teams.find((item) => item.id === settings.parentTeamId)?.name ?? t(estimateTypeNames[settings.estimateType])}</span></TeamRow> : <SelectRow
          title="Issue estimation"
          value={settings.estimateType}
          options={["notUsed", "exponential", "fibonacci", "flow", "tShirt"]}
          labels={estimateTypeNames}
          suffixes={Object.fromEntries(
            (["exponential", "fibonacci", "flow", "tShirt"] as const).map((type) => [
              type,
              estimateScaleDetails(type, settings.estimateAllowZero, settings.estimateExtended, t),
            ]),
          )}
          onChange={(value) =>
            save({ estimateType: value as TeamSettings["estimateType"] })
          }
        />}
        {settings.estimateType !== "notUsed" && !inheritedFromParent && (
          <div className="team-estimate-options">
            <ToggleRow
              className="team-estimate-option"
              title="Allow zero estimates"
              description="When enabled, issues can be estimated with zero points. This is useful if, for example, you don’t want to count parent issues towards the total estimate."
              checked={Boolean(settings.estimateAllowZero)}
              onChange={(value) => save({ estimateAllowZero: value })}
            />
            <ToggleRow
              className="team-estimate-option"
              title="Extended estimate scale"
              description="When enabled, the estimate scale is extended. This is normally not recommended, as large estimates usually mean that an issue should be broken up into smaller issues."
              checked={Boolean(settings.estimateExtended)}
              onChange={(value) => save({ estimateExtended: value })}
            />
            <ToggleRow
              className="team-estimate-option"
              title="Count unestimated issues"
              description="When enabled, issues without an estimate will count as 1 estimate point. When disabled, they count as 0 estimate points."
              checked={settings.estimateCountUnestimated !== false}
              onChange={(value) => save({ estimateCountUnestimated: value })}
            />
          </div>
        )}
      </TeamSection>
    </>
  );
}

function TeamHierarchySettings({ data, team, onReload }: { data: BootstrapData; team: Team; onReload: () => Promise<void> }) {
  const { t } = useI18n();
  const navigate = useNavigate();
  const { settings, save } = useTeamSettings(data, team, onReload);
  const owner = viewerOwnsTeam(data, team.id);
  const subTeams = data.teams.filter((item) => !item.retiredAt && data.teamSettings?.[item.id]?.parentTeamId === team.id);
  return (
    <>
      <SettingsSection className="team-hierarchy-card">
        <TeamRow title="Parent team" description="Settings and workflows will be inherited from the parent team">
          <fieldset className="settings-read-only-fields" disabled={!owner}>
            <ParentTeamPicker selectStyle data={data} teams={data.teams} settings={data.teamSettings} teamId={team.id} value={settings.parentTeamId} onChange={(value) => { void save({ parentTeamId: value }); }} />
          </fieldset>
        </TeamRow>
      </SettingsSection>
      <section className="settings-section team-hierarchy-card team-subteams-card">
        <header>
          <div>
            <h3>{t("Subteams")}</h3>
            <span>{t("Members, issues, and projects from sub-teams are included in parent team views")}</span>
          </div>
          <button type="button" aria-label={t("Create sub-team…")} disabled={!owner} onClick={() => navigate(`${newTeamPath(data.workspace.urlKey)}?parentTeamId=${encodeURIComponent(team.id)}`)}>
            <Plus size={14} aria-hidden="true" />
          </button>
        </header>
        {subTeams.length > 0 && (
          <ul>
            {subTeams.map((sub) => (
              <li key={sub.id}>
                <a href={settingsPath(data.workspace.urlKey, "team", sub.key, "overview")} aria-label={`${sub.name} ${t("settings")}`} onClick={(event) => { if (!event.metaKey && !event.ctrlKey && !event.shiftKey && !event.altKey && event.button === 0) { event.preventDefault(); navigate(settingsPath(data.workspace.urlKey, "team", sub.key)); } }}>
                  <div>
                    <figure style={{ "--team-color": sub.color } as CSSProperties}><span><ViewGlyph color={sub.color} icon={sub.icon || "Team"} /></span></figure>
                    <span data-i18n-ignore>{sub.name}</span>
                    <ChevronRight size={16} aria-hidden="true" />
                  </div>
                </a>
              </li>
            ))}
          </ul>
        )}
      </section>
    </>
  );
}

function EmailIntakeSettings({
  data,
  team,
  settings,
  save,
  onReload,
}: {
  data: BootstrapData;
  team: Team;
  settings: TeamSettings;
  save: (patch: Partial<TeamSettings>) => Promise<void>;
  onReload: () => Promise<void>;
}) {
  const { t } = useI18n();
  const asksEmails = data.workspaceSettings.featureSettings?.asksEmailAddresses ?? [];
  // The reference app keeps one team email address (team.teamEmailIntakeAddresses.first);
  // Asks addresses live under Settings › Asks.
  const candidates = data.emailIntakeAddresses.filter(
    (item) => item.teamId === team.id && item.type !== "asks" && !asksEmails.includes(item.address),
  );
  const address = candidates.find((item) => item.enabled) ?? candidates[0];
  const enabled = Boolean(address?.enabled);
  const [busy, setBusy] = useState(false);
  const run = async (action: () => Promise<unknown>) => {
    setBusy(true);
    try {
      await action();
      refreshAfterConfirmedWrite(onReload);
    } catch (error) {
      toast.error(message(error));
    } finally {
      setBusy(false);
    }
  };
  const toggle = (value: boolean) =>
    void run(async () => {
      const isCurrent = captureWriteScope();
      if (address && (address.system || !value)) await updateEmailIntakeAddress(team.id, address.id, { enabled: value });
      else if (value) await createEmailIntakeAddress(team.id, { type: "team" });
      if (!isCurrent()) return;
      if (settings.issueEmailEnabled !== value) await save({ issueEmailEnabled: value });
    });
  const reset = async () => {
    if (!address) return;
    const subject = `${t("team")} "${team.name}"`;
    const confirmed = await confirmAction(t("Reset the email address?"), {
      description: t("A new email address will be generated for {subject} and the previous address will be permanently disabled.").replace("{subject}", () => subject),
      confirmLabel: t("Reset address"),
      danger: true,
    });
    if (!confirmed) return;
    await run(async () => {
      await rotateEmailIntakeAddress(team.id, address.id);
      toast.success(t("Email address reset"), { description: t("The email address for {subject} has been reset.").replace("{subject}", () => subject) });
    });
  };
  return (
    <TeamSection
      title="Create issues by email"
      description="Use a team-specific email address to create and collaborate on issues via email"
    >
      <TeamRow title="Enable issue creation by email">
        <SettingsToggle
          checked={enabled}
          disabled={busy}
          label={t("Enable issue creation by email")}
          onChange={toggle}
        />
      </TeamRow>
      {enabled && address && (
        <div className="email-intake-row">
          <span className="email-intake-copy-text" data-i18n-ignore>{address.address}</span>
          <button
            type="button"
            className="settings-icon-action"
            aria-label={t("Reset email address")}
            title={t("Reset email address")}
            disabled={busy}
            onClick={() => void reset()}
          >
            <RefreshCw size={14} />
          </button>
          <button
            type="button"
            className="settings-action"
            onClick={() =>
              void navigator.clipboard
                .writeText(address.address)
                .then(() => toast.success(t("Email address successfully copied to clipboard")))
            }
          >
            <Copy size={14} />
            {t("Copy")}
          </button>
        </div>
      )}
    </TeamSection>
  );
}

function AccessSettings({
  data,
  team,
  onReload,
}: {
  data: BootstrapData;
  team: Team;
  onReload: () => Promise<void>;
}) {
  const { settings, save } = useTeamSettings(data, team, onReload);
  const restrictedParent = useMemo(
    () =>
      teamHierarchy(data.teams, data.teamSettings)
        .ancestors.get(team.id)
        ?.some(
          (parent) =>
            parent.private ||
            data.teamSettings?.[parent.id]?.access === "private" ||
            data.teamSettings?.[parent.id]?.access === "restricted",
        ),
    [data.teams, data.teamSettings, team.id],
  );
  const hasActiveSubTeams = useMemo(() => {
    const subtree = teamHierarchy(data.teams, data.teamSettings).subtree(
      team.id,
    );
    return [...subtree].some((id) => {
      if (id === team.id) return false;
      const item = data.teams.find((candidate) => candidate.id === id);
      return Boolean(item && !item.retiredAt);
    });
  }, [data.teams, data.teamSettings, team.id]);
  const permissionLabels = {
    allMembers: "All team members",
    teamMembers: "All team members",
    owners: "Only team owners",
  };
  // "teamMembers" is a legacy alias of "allMembers"; it is shown but not offered.
  const permissionOptions = ["allMembers", "owners"];
  const audience = getIssueSharingAudience();

  const persist = async (
    patch: Partial<TeamSettings> & { applyToSubTeams?: boolean },
  ) => {
    try {
      await updateStructuredTeamSettings(team.id, patch);
      refreshAfterConfirmedWrite(onReload);
    } catch (error) {
      toast.error(message(error));
    }
  };

  const savePermissionFinal = async (key: TeamPermissionKey, value: string) => {
    const previous = settings[key] ?? "allMembers";
    if (hasActiveSubTeams && isLessRestrictivePermission(previous, value)) {
      const choice = await confirmApplyPermissionToSubTeams();
      if (!choice) return;
      await persist({
        [key]: value,
        ...(choice === "applyToSubTeams" ? { applyToSubTeams: true } : {}),
      } as Partial<TeamSettings> & { applyToSubTeams?: boolean });
      return;
    }
    await save({ [key]: value } as Partial<TeamSettings>);
  };

  const saveMembershipFinal = async (
    value: TeamSettings["membershipRestriction"],
  ) => {
    const previous = settings.membershipRestriction;
    if (hasActiveSubTeams && isLessRestrictiveMembership(previous, value)) {
      if (value === "open") {
        const choice = await confirmAllowSubTeamsMembership();
        if (!choice) return;
        await persist({
          membershipRestriction: value,
          ...(choice === "allowSubTeams" ? { applyToSubTeams: true } : {}),
        });
        return;
      }
      const choice = await confirmApplyPermissionToSubTeams();
      if (!choice) return;
      await persist({
        membershipRestriction: value,
        ...(choice === "applyToSubTeams" ? { applyToSubTeams: true } : {}),
      });
      return;
    }
    await save({ membershipRestriction: value });
  };

  return (
    <>
      <TeamSection>
        <SelectRow
          title="Team access"
          description="Control who can access the team and its content"
          value={settings.access}
          options={
            settings.access === "restricted"
              ? ["public", "private", "restricted"]
              : ["public", "private"]
          }
          labels={{
            public: restrictedParent ? "Restricted" : "Public",
            private: "Private",
            restricted: "Restricted",
          }}
          suffixes={{
            public: restrictedParent ? "to parent team" : "to workspace",
            private: "to team members",
            restricted: "to parent team",
          }}
          onChange={(value) =>
            save({ access: value as TeamSettings["access"] })
          }
        />
        <SelectRow
          title="Restrict membership"
          description={
            settings.access === "private"
              ? "Invites are always required to join private teams"
              : "Choose how members can be added to this team"
          }
          value={settings.membershipRestriction}
          options={["open", "members", "owners"]}
          labels={{
            open: "Allow anyone with access to join",
            members: "Require invite to join",
            owners: "Only team owners",
          }}
          onChange={(value) =>
            void saveMembershipFinal(
              value as TeamSettings["membershipRestriction"],
            )
          }
        />
      </TeamSection>
      <TeamSection title="Team permissions" description="Choose who can perform various actions within this team">
        {(
          [
            ["settingsPermission", "Settings management", "Who can manage the team’s settings and workflows"],
            ["labelPermission", "Label management", "Who can create, update, and delete team labels"],
            ["templatePermission", "Template management", "Who can manage team templates and recurring issues"],
            ["pinnedViewPermission", "Pinned view management", "Who can pin views to team pages and edit, reorder, or remove them"],
            ["agentSkillPermission", "Agent skills management", "Who can create, update, and delete shared skills for Flow Agent"],
            ["loopPermission", "Loop management", "Who can create, update, and delete team loops"],
            ["memberPermission", "Member management", "Who can add or remove team members — excludes guests"],
          ] as const
        ).map(([key, label, description]) => (
          <SelectRow
            key={key}
            title={label}
            description={description}
            value={settings[key] || "allMembers"}
            options={permissionOptions}
            labels={permissionLabels}
            onChange={(value) => void savePermissionFinal(key, value)}
          />
        ))}
      </TeamSection>
      <TeamSection
        title="Issue sharing"
        description={`Control whether issues from this team can be shared with ${audience}`}
      >
        <ToggleRow
          title="Issue sharing"
          description={`Allow issues from this team to be shared with ${audience}`}
          checked={Boolean(settings.issueSharingEnabled)}
          onChange={(value) => save({ issueSharingEnabled: value })}
        />
        {settings.issueSharingEnabled && (
          <SelectRow
            title="Who can share issues"
            description={`Control who can share issues with ${audience}`}
            value={settings.issueSharingPermission ?? "allMembers"}
            options={permissionOptions}
            labels={permissionLabels}
            onChange={(value) =>
              save({
                issueSharingPermission:
                  value as TeamSettings["issueSharingPermission"],
              })
            }
          />
        )}
      </TeamSection>
    </>
  );
}

function SlackSettings({
  data,
  team,
  onReload,
}: {
  data: BootstrapData;
  team: Team;
  onReload: () => Promise<void>;
}) {
  const { t } = useI18n();
  const navigate = useNavigate();
  const chat = useChatPlatform(data);
  const { settings, save, saveText } = useTeamSettings(data, team, onReload);
  const slack = data.integrationConnections.find(
    (item) =>
      item.provider.toLowerCase() === "slack" && item.status === "connected",
  );
  const scope = JSON.stringify([data.workspace.id, data.viewer.id, team.id, slack?.id, chat.provider]);
  const channel = useSettingsText(data.teamSettings?.[team.id]?.slackChannelName ?? "", scope, value => saveText({ slackChannelName: value }), true);
  const connected = Boolean(slack && channel.confirmed && channel.value.trim());
  const choices = [
    ["projectUpdates", "New project update is posted"],
    ["issueCreated", "An issue is added to the team"],
    ["issueCompleted", "An issue is marked completed or canceled"],
    ["issueStatusChanged", "An issue changes status"],
    ["commentCreated", "Comments to issues"],
    ["issueTriage", "An issue is added to the triage queue"],
  ] as const;
  // On Lark or Feishu deployments the team's groups take the place of its Slack channel.
  if (chat.provider) return <ChatTeamNotifications provider={chat.provider} data={data} team={team} />;
  return (
    <>
      <TeamSection>
        {slack ? (
          <InputRow
            title="Connect a Slack channel"
            description="Connect a channel to broadcast notifications from this team, for example #engineering"
            {...channel}
          />
        ) : (
          <TeamRow
            title="Connect a Slack channel"
            description="Connect a channel to broadcast notifications from this team"
          >
            <button
              type="button"
              className="settings-action team-connect-link"
              onClick={() => navigate(settingsPath(data.workspace.urlKey, "integrations") + "/slack")}
            >
              {t("Connect")}
              <ArrowUpRight size={16} aria-hidden="true" />
            </button>
          </TeamRow>
        )}
      </TeamSection>
      <>
        <TeamSection title="Notifications" disabled={!connected}>
          {choices.map(([key, label]) => (
            <ToggleRow
              key={key}
              title={label}
              checked={
                key === "issueCompleted"
                  ? Boolean(settings.slackNotifications.issueCompleted || settings.slackNotifications.issueCanceled)
                  : settings.slackNotifications[key] ?? false
              }
              onChange={(value) =>
                connected ? save({
                  slackNotifications: {
                    ...settings.slackNotifications,
                    [key]: value,
                    ...(key === "issueCompleted" ? { issueCanceled: value } : {}),
                  },
                }) : undefined
              }
            />
          ))}
        </TeamSection>
      </>
    </>
  );
}

function WorkflowSettings({
  data,
  team,
  onReload,
}: {
  data: BootstrapData;
  team: Team;
  onReload: () => Promise<void>;
}) {
  const { t } = useI18n();
  const { settings, save } = useTeamSettings(data, team, onReload);
  const navigate = useNavigate();
  const gitConnected =data.integrationConnections.some(
    (item) => (item.provider === "github" || item.provider === "gitlab") && item.status === "connected",
  );
  const states = teamWorkflowStates(data, team.id);
  const stateOptions = ["", ...states.map((item) => item.id)];
  const stateLabels: Record<string, string> = {
    "": "No action",
    ...Object.fromEntries(states.map((item) => [item.id, item.name])),
  };
  const prRows = [
    ["draft", "On draft PR open, move to…"],
    ["opened", "On PR open, move to…"],
    ["reviewActivity", "On PR review request or activity, move to…"],
    ["ready", "On PR ready for merge, move to…"],
    ["merged", "On PR merge, move to…"],
  ] as const;
  const branches = data.targetBranches.filter(
      (item) => item.teamId === team.id,
    ),
    [addingBranch, setAddingBranch] = useState(false),
    [branch, setBranch] = useState(""),
    [regex, setRegex] = useState(false),
    [addingRelease, setAddingRelease] = useState(false),
    [releasePipeline, setReleasePipeline] = useState(""),
    [releaseState, setReleaseState] = useState(
      states.find((item) => item.type === "completed")?.id ?? "",
    );
  const savePR = async (key: string, value: string) => {
    const isCurrent = captureWriteScope();
    await save({ prAutomations: { ...settings.prAutomations, [key]: value } });
    if (!isCurrent()) return;
    const existing = data.gitAutomationStates.find(
      (item) =>
        item.teamId === team.id &&
        item.repository === "*" &&
        item.event === key,
    );
    if (value)
      await upsertGitAutomation({
        id: existing?.id,
        teamId: team.id,
        repository: "*",
        event: key,
        workflowStateId: value,
        syncComments: true,
        syncLabels: true,
        syncAssignees: true,
        enabled: true,
      });
    else if (existing) await deleteGitAutomation(existing.id);
    refreshAfterConfirmedWrite(onReload);
  };
  const addBranch = async () => {
    if (!branch.trim()) return;
    try {
      await upsertTargetBranch({
        teamId: team.id,
        repository: regex ? "regex" : "branch",
        branch: branch.trim(),
        default: branches.length === 0,
      });
      setBranch("");
      setRegex(false);
      setAddingBranch(false);
      refreshAfterConfirmedWrite(onReload);
    } catch (error) {
      toast.error(message(error));
    }
  };
  const addRelease = async () => {
    if (!releaseState) return;
    await save({
      releaseAutomations: [
        ...settings.releaseAutomations,
        {
          id: `release_rule_${Date.now()}`,
          name:
            data.releasePipelines.find((item) => item.id === releasePipeline)
              ?.name ?? "Release automation",
          trigger: releasePipeline,
          action: releaseState,
          enabled: true,
        },
      ],
    });
    setAddingRelease(false);
  };
  return (
    <>
      <EmailIntakeSettings data={data} team={team} settings={settings} save={save} onReload={onReload} />
      {gitConnected ? (
        <>
      <TeamSection title="Pull request automations">
        {prRows.map(([key, label]) => (
          <SelectRow
            key={key}
            title={label}
            value={settings.prAutomations[key] ?? ""}
            options={stateOptions}
            labels={stateLabels}
            entityOptions={states.map((item) => item.id)}
            onChange={(value) => savePR(key, value)}
          />
        ))}
      </TeamSection>
      <TeamSection
        description="Set different rules for target branches, e.g. when a PR is merged into a specified branch."
        title="Branch-specific rules"
        action={
          <button
            className="settings-action"
            disabled={addingBranch}
            onClick={() => setAddingBranch(true)}
          >
            <Plus size={13} />
            Add branch
          </button>
        }
      >
        {branches.map((item) => (
          <div key={item.id}>
          <div className="automation-rule-row">
            <GitBranch size={16} />
            <span>
              <strong data-i18n-ignore>{item.branch}</strong>
              <small>
                {item.repository === "regex"
                  ? "Regular expression"
                  : "Branch pattern"}
                {item.default ? " · Default" : ""}
              </small>
            </span>
            <Menu
              onDelete={() =>
                void deleteTargetBranch(item.id)
                  .then(() => refreshAfterConfirmedWrite(onReload))
                  .catch((error) => toast.error(message(error)))
              }
            />
          </div>
          {prRows.map(([event,label])=><SelectRow key={event} title={label} value={item.automationStates?.[event] ?? '__inherit__'} options={['__inherit__',...stateOptions]} labels={{...stateLabels,__inherit__:'Use team default'}} entityOptions={states.map(state=>state.id)} onChange={async value=>{const automationStates={...item.automationStates};if(value==='__inherit__')delete automationStates[event];else automationStates[event]=value;await upsertTargetBranch({...item,automationStates});refreshAfterConfirmedWrite(onReload)}}/>)}
          </div>
        ))}
        {addingBranch && (
          <form
            className="workflow-rule-create"
            onSubmit={(event) => {
              event.preventDefault();
              void addBranch();
            }}
          >
            <input
              autoFocus
              className="settings-input"
              aria-label="Branch pattern"
              placeholder="branch name"
              value={branch}
              onChange={(event) => setBranch(event.target.value)}
            />
            <label className="workflow-inline-check">
              <input
                type="checkbox"
                checked={regex}
                onChange={(event) => setRegex(event.target.checked)}
              />
              Use regex
            </label>
            <button
              type="button"
              className="settings-action"
              onClick={() => setAddingBranch(false)}
            >
              Cancel
            </button>
            <button
              className="settings-action primary"
              disabled={!branch.trim()}
            >
              Submit
            </button>
          </form>
        )}
      </TeamSection>
        </>
      ) : (
        <TeamSection
          title="Pull request automations"
          description="With Git integrations, you can automate issue workflows when opening or merging a pull request"
        >
          {(["github", "gitlab"] as const).map((provider) => (
            <TeamRow key={provider} icon={<IntegrationBrandIcon provider={provider} size={16} />} title={provider === "github" ? "GitHub" : "GitLab"}>
              <button
                type="button"
                className="settings-action team-connect-link"
                onClick={() => navigate(`${settingsPath(data.workspace.urlKey, "integrations")}/${provider}`)}
              >
                {t("Connect")}
                <ArrowUpRight size={16} aria-hidden="true" />
              </button>
            </TeamRow>
          ))}
        </TeamSection>
      )}
      <TeamSection
        title="Auto-close issues"
        description="Automatically close parent and sub-issues together, or close inactive issues."
      >
        <ToggleRow
          title="Auto-close parent issues"
          description="Automatically close an open parent issue when its last sub-issue is closed"
          checked={settings.autoCloseParents}
          onChange={(value) => save({ autoCloseParents: value })}
        />
        <ToggleRow
          title="Auto-close sub-issues"
          description="Automatically close all sub-issues when their parent issue is closed"
          checked={settings.autoCloseSubIssues}
          onChange={(value) => save({ autoCloseSubIssues: value })}
        />
        <ToggleRow
          title="Auto-close stale issues"
          description="Automatically close issues that haven't been completed, canceled, or updated in…"
          checked={settings.autoCloseStale}
          onChange={(value) => save({ autoCloseStale: value })}
        />
        {settings.autoCloseStale && (
          <div className="team-estimate-options">
            <SelectRow
              className="team-estimate-option team-select-200"
              title="Close after being stale for"
              value={String(settings.staleMonths)}
              options={monthOptions(settings.staleMonths)}
              labels={monthLabels(t)}
              onChange={(value) => save({ staleMonths: Number(value) })}
            />
            <SelectRow
              className="team-estimate-option team-select-200"
              title="When closing stale issues, set status to"
              value={settings.staleStatusId ?? ""}
              options={stateOptions}
              labels={stateLabels}
              entityOptions={states.map((item) => item.id)}
              onChange={(value) => save({ staleStatusId: value })}
            />
          </div>
        )}
      </TeamSection>
      <TeamSection
        title="Auto-archive"
        description={
          <>
            <span className="team-description-block">{t("Automatically archive closed issues (completed, canceled, or duplicate) and completed cycles after the selected period. Changes apply within a day.")}</span>
            <span className="team-description-block">{t("Issues in a project also wait until the project has been completed or canceled for the same period. The project is archived once all of its issues have been archived.")}</span>
          </>
        }
      >
        <SelectRow
          className="team-select-200"
          title="Auto-archive closed items after"
          value={String(settings.autoArchiveMonths)}
          options={monthOptions(settings.autoArchiveMonths)}
          labels={monthLabels(t)}
          onChange={(value) => save({ autoArchiveMonths: Number(value) })}
        />
      </TeamSection>
      <TeamSection
        description="Automatically update linked issues when a release is completed."
        title="Release automations"
        action={
          !addingRelease ? (
            <button
              className="settings-action"
              onClick={() => setAddingRelease(true)}
            >
              <Plus size={13} />
              Add rule
            </button>
          ) : undefined
        }
      >
        {settings.releaseAutomations.map((rule) => (
          <div className="automation-rule-row" key={rule.id}>
            <span>
              <strong data-i18n-ignore>{rule.name}</strong>
              <small>
                On release completion →{" "}
                <span data-i18n-ignore>
                  {stateLabels[rule.action] ?? rule.action}
                </span>
              </small>
            </span>
            <Menu
              onDelete={() =>
                void save({
                  releaseAutomations: settings.releaseAutomations.filter(
                    (item) => item.id !== rule.id,
                  ),
                })
              }
            />
          </div>
        ))}
        {!settings.releaseAutomations.length && !addingRelease && (
          <TeamEmpty
            icon={<GitBranch size={22} />}
            title="No release automations yet"
            description="Add a rule to update linked issues when a release completes."
          />
        )}
        {addingRelease && (
          <form
            className="workflow-rule-create"
            onSubmit={(event) => {
              event.preventDefault();
              void addRelease();
            }}
          >
            <SettingsSelect
              label="Select pipeline"
              value={releasePipeline}
              onChange={setReleasePipeline}
              options={[
                { value: "", label: "All production pipelines" },
                ...data.releasePipelines
                  .filter(
                    (item) => item.production && item.teamIds.includes(team.id),
                  )
                  .map((item) => ({
                    value: item.id,
                    label: item.name,
                    entityName: true,
                  })),
              ]}
            />
            <SettingsSelect
              label="On release completion, move issues to…"
              value={releaseState}
              onChange={setReleaseState}
              options={states.map((item) => ({
                value: item.id,
                label: item.name,
                entityName: true,
              }))}
            />
            <button
              type="button"
              className="settings-action"
              onClick={() => setAddingRelease(false)}
            >
              Cancel
            </button>
            <button
              className="settings-action primary"
              disabled={!releaseState}
            >
              Save
            </button>
          </form>
        )}
      </TeamSection>
    </>
  );
}

/** Month choices of the auto-close and auto-archive selects (the reference offers 1, 3, 6, 9 and 12; a stored value outside them stays selectable). */
function monthOptions(current: number) {
  const base = [1, 3, 6, 9, 12];
  return (base.includes(current) ? base : [...base, current].sort((a, b) => a - b)).map(String);
}
function monthLabels(t: (text: string) => string) {
  return Object.fromEntries(
    [0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 18, 24, 36].map((count) => [
      String(count),
      count === 0 ? t("Never") : t(count === 1 ? "{count} month" : "{count} months").replace("{count}", () => String(count)),
    ]),
  );
}

/** Glyphs of the triage action menu (no action, notify, assign). */
function TriageActionIcon({ kind }: { kind: "none" | "notify" | "assign" }) {
  const common = { width: 16, height: 16, viewBox: "0 0 16 16", fill: "none", stroke: "currentColor", strokeWidth: 1.3, strokeLinecap: "round" as const, strokeLinejoin: "round" as const, "aria-hidden": true };
  if (kind === "notify")
    return (
      <svg {...common}>
        <path d="M3 3.5h6.5M3 3.5v8a1 1 0 0 0 1 1h8a1 1 0 0 0 1-1V8M3 3.5a1 1 0 0 1 1-1h5" />
        <circle cx="12.5" cy="3.5" r="1.5" fill="currentColor" stroke="none" />
      </svg>
    );
  if (kind === "assign")
    return (
      <svg {...common}>
        <circle cx="6" cy="4.8" r="2.3" />
        <path d="M2.5 13.2c.3-2.3 1.6-3.6 3.5-3.6 1 0 1.8.3 2.4.9M9.5 12.8l1.3 1.2 2.7-3" />
      </svg>
    );
  return (
    <svg {...common}>
      <circle cx="8" cy="6" r="2.3" />
      <path d="M3.8 13c.4-2 2-3.2 4.2-3.2s3.8 1.2 4.2 3.2" />
      <path d="M8 1.2v.01M3.2 3v.01M12.8 3v.01" strokeWidth="1.8" />
    </svg>
  );
}

function TriageSettings({
  data,
  team,
  onReload,
}: {
  data: BootstrapData;
  team: Team;
  onReload: () => Promise<void>;
}) {
  const { formatNumber, t } = useI18n();
  const navigate = useNavigate();
  const { settings, save } = useTeamSettings(data, team, onReload);
  const responsibilities = data.triageResponsibilities.filter(
      (item) => item.teamId === team.id,
    ),
    rules = data.triageRoutingRules
      .filter((item) => item.teamId === team.id)
      .sort((a, b) => a.position - b.position);
  const teamUsers = useMemo(() => firstById(data.users), [data.users]);
  const members = data.teamMembers
    .filter((item) => item.teamId === team.id)
    .map((item) => teamUsers.get(item.userId))
    .filter(Boolean) as BootstrapData["users"];
  const [name, setName] = useState(""),
    [userId, setUserId] = useState(""),
    [ruleName, setRuleName] = useState(""),
    [responsibilityId, setResponsibilityId] = useState(""),
    [ruleFormOpen, setRuleFormOpen] = useState(false);
  const addResponsibility = async () => {
    if (!name.trim() || !userId) return;
    try {
      await createTriageResponsibility(team.id, {
        name: name.trim(),
        mode: "individual",
        userIds: [userId],
      });
      setName("");
      refreshAfterConfirmedWrite(onReload);
    } catch (error) {
      toast.error(message(error));
    }
  };
  const addRule = async () => {
    if (!ruleName.trim() || !responsibilityId) return;
    try {
      await createTriageRule(team.id, {
        name: ruleName.trim(),
        conditions: {},
        responsibilityId,
        labelIds: [],
      });
      setRuleName("");
      refreshAfterConfirmedWrite(onReload);
    } catch (error) {
      toast.error(message(error));
    }
  };
  return (
    <>
      <TeamSection>
        <ToggleRow
          title="Enable triage for this team"
          description="Issues added to this team by outside members are sent to the triage inbox first"
          checked={settings.triageEnabled}
          onChange={(value) => save({ triageEnabled: value })}
        />
        <ToggleRow
          title="Require explicit prioritization"
          description="Require that a priority has to be set when moving issues out of triage"
          checked={settings.triageRequirePriority}
          onChange={(value) => save({ triageRequirePriority: value })}
        />
      </TeamSection>
      <TeamSection
        description="Define how incoming issues and requests are handled in triage"
        title="Triage responsibility">
        <SelectRow
          title="Action"
          description="When a new issue is added to triage, take the following action"
          value={settings.triageAction}
          options={["none", "notify", "assign", ...(["creator", "teamOwner", "responsibility"].includes(settings.triageAction) ? [settings.triageAction] : [])]}
          labels={{
            none: "No action",
            notify: "Notify",
            assign: "Assign",
            creator: "Assign to issue creator",
            teamOwner: "Assign to team owner",
            responsibility: "Use responsibility",
          }}
          icons={{
            none: <TriageActionIcon kind="none" />,
            notify: <TriageActionIcon kind="notify" />,
            assign: <TriageActionIcon kind="assign" />,
            creator: <TriageActionIcon kind="assign" />,
            teamOwner: <TriageActionIcon kind="assign" />,
            responsibility: <TriageActionIcon kind="assign" />,
          }}
          onChange={(value) => save({ triageAction: value, ...(value === "notify" || value === "assign" ? {} : { triageActionUserIds: [] }) })}
        />
        {(settings.triageAction === "notify" || settings.triageAction === "assign") && (
          <TeamRow
            title={settings.triageAction === "assign" ? "Assignee" : "Members to notify"}
            description={settings.triageAction === "assign" ? "New triage issues are assigned to this member" : "These members get an inbox notification for each new triage issue"}
          >
            <TriageResponsibilityMembers
              data={data}
              teamId={team.id}
              multiple={settings.triageAction === "notify"}
              value={settings.triageActionUserIds ?? []}
              onChange={(ids) => save({ triageActionUserIds: ids })}
            />
          </TeamRow>
        )}
        {responsibilities.map((item) => (
          <div className="automation-rule-row" key={item.id}>
            <span>
              <strong data-i18n-ignore>{item.name}</strong>
              <small>
                {item.mode === "roundRobin" ? "Round robin" : "Individual"} ·{" "}
                <span data-i18n-ignore>
                  {item.userIds
                    .map(
                      (id) =>
                        teamUsers.get(id)?.displayName,
                    )
                    .filter(Boolean)
                    .join(", ")}
                </span>
              </small>
            </span>
            <Menu
              onDelete={() =>
                void deleteTriageResponsibility(team.id, item.id)
                  .then(() => refreshAfterConfirmedWrite(onReload))
                  .catch((error) => toast.error(message(error)))
              }
            />
          </div>
        ))}
      </TeamSection>
      <TeamSection
        description="Use rules to automatically process and route triage issues"
        title="Triage rules"
      >
        {rules.map((rule) => (
          <div className="automation-rule-row" key={rule.id}>
            <span>
              <strong data-i18n-ignore>{rule.name}</strong>
              <small>
                All incoming issues →{" "}
                <span data-i18n-ignore>
                  {
                    responsibilities.find(
                      (item) => item.id === rule.responsibilityId,
                    )?.name
                  }
                </span>
              </small>
            </span>
            <Menu
              onDelete={() =>
                void deleteTriageRule(team.id, rule.id)
                  .then(() => refreshAfterConfirmedWrite(onReload))
                  .catch((error) => toast.error(message(error)))
              }
            />
          </div>
        ))}
        {!rules.length && (
          <div className="team-empty-row is-strong">
            <span>{t("No triage rules yet")}</span>
            <button type="button" className="team-triage-add-rule" onClick={() => setRuleFormOpen((open) => !open)}>
              {t("Add rule")}
            </button>
          </div>
        )}
        {rules.length > 0 && !ruleFormOpen && (
          <div className="team-empty-row">
            <span />
            <button type="button" className="team-triage-add-rule" onClick={() => setRuleFormOpen(true)}>
              {t("Add rule")}
            </button>
          </div>
        )}
        {ruleFormOpen && (
          <>
            {responsibilities.length > 0 && (
              <form
                className="workflow-rule-create"
                onSubmit={(event) => {
                  event.preventDefault();
                  void addRule();
                }}
              >
                <input
                  id="new-triage-rule"
                  className="settings-input"
                  placeholder="Rule name"
                  value={ruleName}
                  onChange={(event) => setRuleName(event.target.value)}
                />
                <SettingsSelect
                  label="Choose responsibility"
                  value={responsibilityId}
                  onChange={setResponsibilityId}
                  options={[
                    { value: "", label: "Choose responsibility…" },
                    ...responsibilities.map((item) => ({
                      value: item.id,
                      label: item.name,
                      entityName: true,
                    })),
                  ]}
                />
                <button
                  className="settings-action"
                  disabled={!ruleName.trim() || !responsibilityId}
                >
                  {t("Save")}
                </button>
              </form>
            )}
            <form
              className="workflow-rule-create"
              onSubmit={(event) => {
                event.preventDefault();
                void addResponsibility();
              }}
            >
              <input
                className="settings-input"
                placeholder="Responsibility name"
                value={name}
                onChange={(event) => setName(event.target.value)}
              />
              <SettingsSelect
                label="Choose member"
                value={userId}
                onChange={setUserId}
                options={[
                  { value: "", label: "Choose member…" },
                  ...members.map((user) => ({
                    value: user.id,
                    label: user.displayName,
                    entityName: true,
                  })),
                ]}
              />
              <button
                className="settings-action"
                disabled={!name.trim() || !userId}
              >
                <Plus size={13} />
                {t("Add")}
              </button>
            </form>
          </>
        )}
      </TeamSection>
      <TeamSection
        description="Use loops to automatically process triage issues with Flow agent"
        title="Triage loops"
      >
        <div className="team-overview-list">
          <div className="team-overview-row-shell">
            <a
              data-team-triage-loops
              aria-label={t("Loops settings")}
              href={teamLoopsPath(data.workspace.urlKey, team.key)}
              onClick={(event) => {
                if (event.metaKey || event.ctrlKey || event.shiftKey || event.altKey || event.button !== 0) return;
                event.preventDefault();
                navigate(teamLoopsPath(data.workspace.urlKey, team.key));
              }}
            >
              <span className="team-link-row-inner">
                <span className="team-overview-icon"><Zap size={16} /></span>
                <span className="team-overview-copy">
                  <strong>{t("Loops")}</strong>
                  <small>{t("Loops acting on issues in triage for this team")}</small>
                </span>
                <span className="team-overview-summary">
                  {t("{count} loops").replace("{count}", () => formatNumber(data.loops.filter((item) => item.level === "team").length))}
                </span>
                <ChevronRight size={16} />
              </span>
            </a>
          </div>
        </div>
      </TeamSection>
      <TeamSection
        description={<>{t("Flow uses agentic AI to automatically find related issues and duplicates, and infer properties like team, project, labels, and assignee.")} <TeamDocsLink href="https://flow.app/docs/triage-intelligence" label={t("Docs")} /></>}
        title="Triage Intelligence">
        <TeamRow title={data.workspaceSettings.featureFlags["triage-intelligence"] ? "Triage Intelligence is enabled in this workspace" : "Triage Intelligence is not enabled in this workspace"}>
          <AppLink className="team-triage-settings-link" href={settingsPath(data.workspace.urlKey, "ai")}>
            {t("View settings")}
          </AppLink>
        </TeamRow>
      </TeamSection>
    </>
  );
}

function TeamAgentsSettings({ data }: { data: BootstrapData }) {
  const { t } = useI18n();
  const navigate = useNavigate();
  const agents = data.integrationConnections.filter(
    (item) =>
      /agent|copilot|cursor|github/i.test(`${item.provider} ${item.name}`) &&
      item.status === "connected",
  );
  const integrations = settingsPath(data.workspace.urlKey, "integrations");
  return (
    <TeamSection>
      {agents.map((item) => (
        <TeamRow
          key={item.id}
          title={<span data-i18n-ignore>{item.name}</span>}
          description={<span data-i18n-ignore>{item.provider}</span>}
        >
          <span className="settings-static">{t("Connected")}</span>
        </TeamRow>
      ))}
      {!agents.length && (
        <div className="team-empty-row team-browse-row">
          <span>
            {t("Browse {integrations} to enable new agents").split(/(\{integrations\})/).map((part, index) =>
              part === "{integrations}" ? (
                <AppLink key={index} href={integrations} onClick={(event) => { event.preventDefault(); navigate(integrations); }}>{t("integrations")}</AppLink>
              ) : (
                part
              ),
            )}
          </span>
        </div>
      )}
    </TeamSection>
  );
}

function TeamAgentConnectorsSettings({
  data,
  team,
  onReload,
}: {
  data: BootstrapData;
  team: Team;
  onReload: () => Promise<void>;
}) {
  const { t } = useI18n();
  const { settings, save } = useTeamSettings(data, team, onReload);
  const connectors = settings.agentConnectors ?? [];
  const [creating, setCreating] = useState(false);
  const [name, setName] = useState("");
  const [url, setUrl] = useState("");
  const add = async () => {
    if (!name.trim() || !url.trim()) return;
    await save({
      agentConnectors: [
        ...connectors,
        {
          id: `connector_${Date.now()}`,
          name: name.trim(),
          url: url.trim(),
          enabled: true,
        },
      ],
    });
    setName("");
    setUrl("");
    setCreating(false);
  };
  return (
    <TeamSection>
      <div className="team-setting-list">
        {creating && (
          <form
            className="agent-skill-editor"
            onSubmit={(event) => {
              event.preventDefault();
              void add();
            }}
          >
            <input
              autoFocus
              className="settings-input"
              placeholder={t("Connector name")}
              value={name}
              onChange={(event) => setName(event.target.value)}
            />
            <input
              className="settings-input"
              placeholder="https://mcp.example.com"
              value={url}
              onChange={(event) => setUrl(event.target.value)}
            />
            <footer>
              <button
                type="button"
                className="settings-action"
                onClick={() => setCreating(false)}
              >
                {t("Cancel")}
              </button>
              <button
                className="settings-action primary"
                disabled={!name.trim() || !url.trim()}
              >
                {t("Add")}
              </button>
            </footer>
          </form>
        )}
        {connectors.map((connector) => (
          <div className="agent-skill-row" key={connector.id}>
            <div>
              <strong data-i18n-ignore>{connector.name}</strong>
              <small data-i18n-ignore>{connector.url}</small>
            </div>
            <SettingsToggle
              checked={connector.enabled}
              label={connector.name}
              onChange={(value) => {
                void save({
                  agentConnectors: connectors.map((item) =>
                    item.id === connector.id ? { ...item, enabled: value } : item,
                  ),
                });
              }}
            />
            <button
              className="settings-action"
              aria-label={t("Remove connector")}
              onClick={() => {
                void save({
                  agentConnectors: connectors.filter(
                    (item) => item.id !== connector.id,
                  ),
                });
              }}
            >
              <Trash2 size={13} />
            </button>
          </div>
        ))}
        {!creating && (
          <div className="team-empty-row is-primary">
            <span>{connectors.length ? "" : t("No connectors added")}</span>
            <button type="button" className="team-add-link" onClick={() => setCreating(true)}>
              <Plus size={16} aria-hidden="true" />
              {t("Add connector")}
            </button>
          </div>
        )}
      </div>
    </TeamSection>
  );
}

function AgentSkillsSettings({
  data,
  team,
  onReload,
}: {
  data: BootstrapData;
  team: Team;
  onReload: () => Promise<void>;
}) {
  const { t } = useI18n();
  const { settings, save } = useTeamSettings(data, team, onReload);
  const [creating, setCreating] = useState(false);
  const [name, setName] = useState("");
  const [instructions, setInstructions] = useState("");
  const add = async () => {
    if (!name.trim() || !instructions.trim()) return;
    await save({
      agentSkills: [
        ...settings.agentSkills,
        {
          id: `skill_${Date.now()}`,
          name: name.trim(),
          instructions: instructions.trim(),
          enabled: true,
        },
      ],
    });
    setName("");
    setInstructions("");
    setCreating(false);
  };
  return (
    <TeamSection>
      <div className="team-setting-list">
        {creating && (
          <form
            className="agent-skill-editor"
            onSubmit={(event) => {
              event.preventDefault();
              void add();
            }}
          >
            <input
              autoFocus
              className="settings-input"
              placeholder="Skill name"
              value={name}
              onChange={(event) => setName(event.target.value)}
            />
            <textarea
              className="settings-textarea"
              placeholder="Instructions"
              value={instructions}
              onChange={(event) => setInstructions(event.target.value)}
            />
            <footer>
              <button
                type="button"
                className="settings-action"
                onClick={() => setCreating(false)}
              >
                Cancel
              </button>
              <button
                className="settings-action primary"
                disabled={!name.trim() || !instructions.trim()}
              >
                Create
              </button>
            </footer>
          </form>
        )}
        {settings.agentSkills.map((skill) => (
          <div className="agent-skill-row" key={skill.id}>
            <AgentSkillsIcon size={16} />
            <span data-i18n-ignore>
              <strong>{skill.name}</strong>
              <small>{markdownPlainText(skill.instructions)}</small>
            </span>
            <SettingsToggle
              checked={skill.enabled}
              label={t("Enable skill")}
              onChange={(enabled) =>
                save({
                  agentSkills: settings.agentSkills.map((item) =>
                    item.id === skill.id ? { ...item, enabled } : item,
                  ),
                })
              }
            />
            <Menu
              onDelete={() =>
                void save({
                  agentSkills: settings.agentSkills.filter(
                    (item) => item.id !== skill.id,
                  ),
                })
              }
            />
          </div>
        ))}
        {!creating && (
          <div className="team-empty-row is-primary">
            <span>{settings.agentSkills.length ? "" : t("No skills created")}</span>
            <button type="button" className="team-add-icon" aria-label={t("Create skill")} title={t("Create skill")} onClick={() => setCreating(true)}>
              <Plus size={14} aria-hidden="true" />
            </button>
          </div>
        )}
      </div>
    </TeamSection>
  );
}

function ProjectUpdatePromptSettings({
  data,
  team,
  onReload,
}: {
  data: BootstrapData;
  team: Team;
  onReload: () => Promise<void>;
}) {
  const { t } = useI18n();
  const { saveText } = useTeamSettings(data, team, onReload);
  const prompt = useSettingsText(data.teamSettings?.[team.id]?.projectUpdatePrompt ?? "", team.id, value => saveText({ projectUpdatePrompt: value }), true);
  return (
    <TeamSection>
      <textarea
        className="team-prompt-textarea"
        aria-label={t("Project update prompt")}
        placeholder={t("Optional guidance...")}
        value={prompt.value}
        onChange={event => prompt.onChange(event.target.value)}
        onBlur={prompt.onBlur}
      />
    </TeamSection>
  );
}

function ResolvedSummariesSettings({
  data,
  team,
  onReload,
}: {
  data: BootstrapData;
  team: Team;
  onReload: () => Promise<void>;
}) {
  const { settings, save } = useTeamSettings(data, team, onReload);
  return (
    <TeamSection>
      <ToggleRow
        title="Enable thread summaries"
        description="Generate summaries for resolved threads that don't have a resolving reply comment"
        checked={settings.resolvedThreadSummaries}
        onChange={(value) => save({ resolvedThreadSummaries: value })}
      />
    </TeamSection>
  );
}

type TemplateKind = "issue" | "project" | "document";
/** The team a team-visible project template belongs to (older templates only list it among their teams). */
const projectTemplateTeam = (template: ProjectTemplate) => template.visibilityTeamId || template.teamIds[0];
type AnyTemplate = IssueTemplate | ProjectTemplate | DocumentTemplate;
const NO_TEMPLATE = "none";

function TemplatesSettings({
  data,
  team,
  onReload,
  onNavigateSubPath,
}: {
  data: BootstrapData;
  team: Team;
  onReload: () => Promise<void>;
  subPath?: string;
  onNavigateSubPath?: (subPath?: string) => void;
}) {
  const { t } = useI18n();
  const { settings, save } = useTeamSettings(data, team, onReload);
  const scopeIds = new Set([
    team.id,
    ...(teamHierarchy(data.teams, data.teamSettings).ancestors.get(team.id) ?? []).map((item) => item.id),
  ]);
  const templatesByKind: Record<TemplateKind, AnyTemplate[]> = {
    issue: teamOwnedIssueTemplates(data.issueTemplates, scopeIds),
    project: data.projectTemplates.filter((item) => item.visibility === "teams" && scopeIds.has(projectTemplateTeam(item) ?? "")),
    document: data.documentTemplates.filter((item) => scopeIds.has(item.teamId ?? "")),
  };
  // Workspace templates and the ones owned by this team (or its parents) can be the default; the block shows only when there are some.
  const defaultProjectTemplates = data.projectTemplates.filter((item) => item.visibility !== "teams" || scopeIds.has(projectTemplateTeam(item) ?? ""));
  // The URL (templates/{kind}/new | templates/{kind}/{id}/edit) owns the full-page editor
  // (see teamTemplateEditorPage) so it survives reloads and can be linked to.
  const openEditor = (kind: TemplateKind, template: AnyTemplate | null) =>
    onNavigateSubPath?.(template === null ? `${kind}/new` : `${kind}/${template.id}/edit`);
  const sourceTeamOf = (kind: TemplateKind, template: AnyTemplate) =>
    kind === "project"
      ? (projectTemplateTeam(template as ProjectTemplate) !== team.id ? projectTemplateTeam(template as ProjectTemplate) : undefined)
      : (template as IssueTemplate | DocumentTemplate).teamId && (template as IssueTemplate | DocumentTemplate).teamId !== team.id
        ? (template as IssueTemplate | DocumentTemplate).teamId
        : undefined;
  const templateSelect = (
    title: string,
    value: string | undefined,
    options: AnyTemplate[],
    onChange: (id: string) => void,
    noneLabel = "No template",
  ) => (
    <SelectRow
      title={title}
      value={value || NO_TEMPLATE}
      options={[NO_TEMPLATE, ...options.map((item) => item.id)]}
      labels={{ [NO_TEMPLATE]: noneLabel, ...Object.fromEntries(options.map((item) => [item.id, item.name])) }}
      entityOptions={options.map((item) => item.id)}
      onChange={(next) => onChange(next === NO_TEMPLATE ? "" : next)}
    />
  );
  const issueTemplates = templatesByKind.issue as IssueTemplate[];
  const documentTemplates = templatesByKind.document as DocumentTemplate[];
  return (
    <>
      <section className="tpl-section tpl-team-section">
        <h3>{t("Issue templates")}</h3>
        <TeamIssueTemplateList
          data={data}
          teamId={team.id}
          items={issueTemplates}
          onCreate={(form) => onNavigateSubPath?.(form ? "issue/new/form" : "issue/new")}
          onOpen={(template) => openEditor("issue", template)}
          onDeleted={onReload}
        />
      </section>
      {issueTemplates.length > 0 && (
        <TeamSection
          title="Default issue template"
          description="Pre-select a template when creating an issue for this team. Form templates can’t be used as a default for team members."
        >
          {templateSelect(
            "Issues created by team members",
            settings.defaultIssueTemplateForMembersId,
            issueTemplates.filter((item) => item.templateType !== "customForm"),
            (id) => void save({ defaultIssueTemplateForMembersId: id }),
          )}
          {templateSelect(
            "Issues created by non-team members",
            settings.defaultIssueTemplateForNonMembersId,
            issueTemplates,
            (id) => void save({ defaultIssueTemplateForNonMembersId: id }),
          )}
        </TeamSection>
      )}
      <section className="tpl-section tpl-team-section">
        <h3>{t("Project templates")}</h3>
        <ProjectTemplateListCard
          data={data}
          items={templatesByKind.project as ProjectTemplate[]}
          onCreate={() => openEditor("project", null)}
          onOpen={(template) => openEditor("project", template)}
          onDuplicate={(template) => onNavigateSubPath?.(`project/${template.id}/duplicate`)}
          onReload={onReload}
          inheritedFrom={(template) => {
            const source = sourceTeamOf("project", template);
            return source ? (data.teams.find((item) => item.id === source)?.name ?? t("parent team")) : undefined;
          }}
        />
      </section>
      {defaultProjectTemplates.length > 0 && (
        <TeamSection compact title="Default project template" description="Pre-select a template when creating a project for this team">
          {templateSelect(
            "Projects created",
            settings.defaultProjectTemplateId,
            defaultProjectTemplates,
            (id) => void save({ defaultProjectTemplateId: id }),
            "None",
          )}
        </TeamSection>
      )}
      <section className="tpl-section tpl-team-section">
        <h3>{t("Document templates")}</h3>
        <TemplateListCard
          emptyLabel="No document templates"
          createLabel="Create new document template"
          onCreate={() => openEditor("document", null)}
          count={documentTemplates.length}
          countLabel={t(documentTemplates.length === 1 ? "1 document template" : "{count} document templates").replace("{count}", () => String(documentTemplates.length))}
        >
          {documentTemplates.map((template) => {
            const sourceTeamID = sourceTeamOf("document", template);
            return (
              <DocumentTemplateRow
                key={template.id}
                template={template}
                inheritedFrom={sourceTeamID ? (data.teams.find((item) => item.id === sourceTeamID)?.name ?? t("parent team")) : undefined}
                onOpen={() => openEditor("document", template)}
                onChanged={onReload}
              />
            );
          })}
        </TemplateListCard>
      </section>
    </>
  );
}

/** Team templates page description: links to the workspace issue, project and document templates pages, then "Docs ↗". */
function TeamTemplatesDescription({ workspaceSlug, withSubTeams }: { workspaceSlug: string; withSubTeams?: boolean }) {
  const { t } = useI18n();
  const navigate = useNavigate();
  const link = (page: SettingsPageId, label: string) => {
    const href = settingsPath(workspaceSlug, page);
    return <a href={href} onClick={(event) => { event.preventDefault(); navigate(href); }}>{t(label)}</a>;
  };
  return (
    <p className="tpl-team-description">
      {t(withSubTeams ? "Any templates created here will be available when creating issues, projects, and documents within this team and its active sub-teams. To create templates that apply to all teams, do so in the workspace" : "Any templates created here will be available when creating issues, projects, and documents within this team. To create templates that apply to all teams, do so in the workspace")}{" "}
      {t("{issue}, {project}, or {document} templates sections.").split(/(\{issue\}|\{project\}|\{document\})/).map((part, index) =>
        part === "{issue}" ? <span key={index}>{link("issue-templates", "issue")}</span>
          : part === "{project}" ? <span key={index}>{link("project-templates", "project")}</span>
            : part === "{document}" ? <span key={index}>{link("documents", "document")}</span>
              : part)}{" "}
      <a className="tpl-docs-link" href="https://flow.app/docs/issue-templates" target="_blank" rel="noopener noreferrer">{t("Docs")}</a>
    </p>
  );
}

/** Full-page issue/document template editors of team Settings › Templates (`issue/new`, `issue/new/form`, `issue/{id}/edit`, `document/…`). */
function teamTemplateEditorPage({ data, team, subPath, onClose, onDuplicate, onReload }: { data: BootstrapData; team: Team; subPath?: string; onClose: () => void; onDuplicate?: (subPath: string) => void; onReload: () => Promise<void> }) {
  const [kind, id, action] = (subPath ?? "").split("/");
  if (kind === "issue") {
    if (id === "new") return <IssueTemplateEditor key={`new:${action ?? ""}`} data={data} scopeTeamId={team.id} templateType={action === "form" ? "customForm" : "standard"} backLabel="Team templates" onClose={onClose} onReload={onReload} />;
    const template = action === "edit" ? data.issueTemplates.find((item) => item.id === id) : undefined;
    if (template) return <IssueTemplateEditor key={template.id} data={data} template={template} scopeTeamId={template.scope === "workspace" ? undefined : (template.teamId || team.id)} templateType={template.templateType ?? "standard"} backLabel="Team templates" onClose={onClose} onReload={onReload} />;
  }
  if (kind === "project") {
    const projectSource = (templateId: string) => data.projectTemplates.find((item) => item.id === templateId);
    if (id === "new") return <TeamProjectTemplateEditor data={data} teamId={team.id} onClose={onClose} onReload={onReload} />;
    const template = projectSource(id);
    if (template && action === "duplicate") return <TeamProjectTemplateEditor data={data} teamId={team.id} source={template} onClose={onClose} onReload={onReload} />;
    if (template && action === "edit") return <TeamProjectTemplateEditor data={data} teamId={projectTemplateTeam(template) || team.id} template={template} onClose={onClose} onDuplicate={onDuplicate ? () => onDuplicate(`project/${template.id}/duplicate`) : undefined} onReload={onReload} />;
  }
  if (kind === "document") {
    if (id === "new") return <DocumentTemplateEditor data={data} teamId={team.id} template={null} backLabel="Team templates" onClose={onClose} onSaved={onReload} />;
    const template = action === "edit" ? data.documentTemplates.find((item) => item.id === id) : undefined;
    if (template) return <DocumentTemplateEditor key={template.id} data={data} teamId={template.teamId || team.id} template={template} backLabel="Team templates" onClose={onClose} onSaved={onReload} />;
  }
  return null;
}

function StatusesSettings({
  data,
  team,
  onBack,
  onReload,
}: {
  data: BootstrapData;
  team: Team;
  onBack: () => void;
  onReload: () => Promise<void>;
}) {
  const { t } = useI18n();
  const teamSettings = data.teamSettings?.[team.id];
  const inherited = Boolean(teamSettings?.inheritWorkflowStatuses && teamSettings.parentTeamId);
  const inheritingSubTeams = activeSubTeams(data, team).filter((item) => data.teamSettings?.[item.id]?.inheritWorkflowStatuses && data.teamSettings?.[item.id]?.parentTeamId === team.id).length;
  const { settings: orderSettings, save: saveOrder } = useTeamSettings(data, team, onReload);
  const [states, setStates] = useState<WorkflowState[]>(
    teamWorkflowStates(data, team.id),
  );
  const [createType, setCreateType] = useState<WorkflowStateType | null>(null);
  const [editing, setEditing] = useState<string | null>(null);
  const [dragging, setDragging] = useState<string | null>(null);
  const lastReorder = useRef(0);
  const pending = useRef<WorkflowState[][]>([]);
  const [deleteTarget, setDeleting] = useState<WorkflowState | null>(null);
  const deleting = deleteTarget && (states.find(state => state.id === deleteTarget.id ||
    (!deleteTarget.teamId && state.id === `${team.id}_${deleteTarget.id}`)) ?? deleteTarget);
  const [counts, setCounts] = useState<Record<string,number>>({});
  const [loading, setLoading] = useState(!inherited);
  const [loadError, setLoadError] = useState<string>();
  const [loadRetry, setLoadRetry] = useState(0);
  const [edits] = useState(() => accessReadWindow(1000))
  const [readData, setReadData] = useState(data)
  useEffect(() => () => edits.cancel(), [edits])
  useEffect(() => { if (!inherited && data !== readData) edits.changed(() => setReadData(data)) }, [edits, data, inherited, readData])
  useResetOnChange([data, inherited, team.id, loadRetry], () => {
    setLoadError(undefined);
    if (inherited) {
      setStates(teamWorkflowStates(data, team.id));
      setCounts({});
      setLoading(false);
    } else if (loadError) {
      setLoading(true);
    }
  });
  const request = useRef(0)
  const reading = useRef<AbortController | undefined>(undefined)
  useEffect(() => () => { request.current++; reading.current?.abort() }, [])
  const readStatuses = useCallback(async () => {
    const number = ++request.current, generation = lastReorder.current
    const current = () => number === request.current && generation === lastReorder.current && !pending.current.length
    reading.current?.abort()
    const controller = reading.current = new AbortController()
    try {
      const deadline = abortableDelay(30_000, controller.signal).then(() => { throw new Error('Issue read timed out') })
      const load = Promise.all([fetchWorkflowStates(team.id), listIssueRecordGroups({
        teamId: team.id, includeSubTeams: false, groupBy: 'status', archived: 'all',
      }, controller.signal)])
      const [next, usage] = await Promise.race([load, deadline])
      if (!current()) return
      setStates(next)
      setCounts(Object.fromEntries(usage.groups.map(group => [group.value, group.count])))
      setLoadError(undefined)
    } catch (error) {
      if (!current()) return
      if (readRefused(error)) { setStates([]); setCounts({}); setDeleting(null); setEditing(null); setCreateType(null) }
      setLoadError(message(error))
    } finally {
      controller.abort()
      if (current()) setLoading(false)
    }
  }, [team.id])
  useEffect(() => {
    if (!inherited) void readStatuses()
  }, [readData, inherited, readStatuses, loadRetry])
  const reload = async () => {
    if (inherited) {
      setStates(teamWorkflowStates(data, team.id));
      setCounts({});
    } else await readStatuses();
    await onReload();
  };
  const run = async (action: () => Promise<unknown>) => {
    try {
      await action();
      refreshAfterConfirmedWrite(reload);
    } catch (error) {
      toast.error(t(message(error)));
    }
  };
  const reorder = async (next: WorkflowState[]) => {
    setStates(next);
    if (pending.current.push(next) > 1) return;
    const session = currentWriteSession();
    let confirmed = states;
    for (const move of pending.current) {
      if (session.aborted) break;
      try {
        const ids = move.map(item => item.teamId ? item.id : confirmed.find(state => state.id === `${team.id}_${item.id}`)?.id ?? item.id);
        confirmed = await reorderWorkflowStates(team.id, ids, data.workspace.urlKey);
      } catch (error) {
        if (session.aborted) break;
        toast.error(t(message(error)));
        if (error instanceof ApiError && error.status === 409) break;
      }
    }
    pending.current = [];
    if (session.aborted) return;
    lastReorder.current++;
    setStates(confirmed);
    setCounts(current => Object.fromEntries(confirmed.map(({ id }) => [id, current[id] ?? (id.startsWith(`${team.id}_`) ? current[id.slice(team.id.length + 1)] : 0)])));
    refreshAfterConfirmedWrite(reload);
  };
  const move = (state: WorkflowState, delta: number) => {
    const group = states.filter(
      (item) => item.type === state.type && !item.reserved,
    );
    const index = group.findIndex((item) => item.id === state.id),
      target = index + delta;
    if (target < 0 || target >= group.length) return;
    const next = [...states],
      left = next.findIndex((item) => item.id === group[index].id),
      right = next.findIndex((item) => item.id === group[target].id);
    [next[left], next[right]] = [next[right], next[left]];
    reorder(next);
  };
  const drop = (target: WorkflowState) => {
    const source = states.find((item) => item.id === dragging);
    setDragging(null);
    if (
      !source ||
      source.id === target.id ||
      source.type !== target.type ||
      source.reserved ||
      target.reserved
    )
      return;
    const next = states.filter((item) => item.id !== source.id),
      targetIndex = next.findIndex((item) => item.id === target.id);
    next.splice(targetIndex, 0, source);
    reorder(next);
  };
  const busy = createType !== null || editing !== null;
  return (
    <div
      className="ip-settings-page ip-project-statuses-page team-statuses-page"
      data-i18n-ignore
    >
      <TeamSettingsCrumb team={team} onClick={onBack} />
      <header className="settings-page-header team-settings-header">
        <div>
          <h1>{t("Issue statuses")}</h1>
          <p>
            {t(
              "Issue statuses define the workflow that issues go through from start to completion.",
            )}
          </p>
        </div>
      </header>
      <InheritBanner
        count={inheritingSubTeams}
        one="is inheriting this team’s issue statuses"
        many="are inheriting this team’s issue statuses"
        description="Any changes will be automatically applied to all inheriting sub-teams"
        href={settingsPath(data.workspace.urlKey, "teams")}
        t={t}
      />
      {inherited && <div className="team-inherited-setting"><StatusIcon state={states[0]}/><div><strong>{t("Issue statuses are inherited")}</strong><p>{t("Manage statuses from the parent team. Changes are synced automatically.")}</p></div></div>}
      {loading&&<p role="status">{t('Loading issue statuses…')}</p>}
      {loadError&&<div className="workflow-status-load-error" role="alert"><span>{t('Could not load issue statuses')}: {t(loadError)}</span><button type="button" onClick={()=>setLoadRetry(value=>value+1)}>{t('Try again')}</button></div>}
      <section
        className="ip-status-card"
        role="list"
        aria-label={t("Issue statuses")}
      >
        {orderSettings.triageEnabled && (
          <div className="ip-status-section" role="list" key="triage">
            <header>
              <h3>{t("Triage")}</h3>
            </header>
            <div className="ip-status-row issue-state-row" role="button" aria-disabled tabIndex={-1}>
              <span className="issue-status-mark" style={{ "--status-color": "#fc7840" } as React.CSSProperties}>
                <StatusIcon state={{ id: "triage", name: "Triage", color: "#fc7840", type: "backlog", position: 0 } as WorkflowState} size={14} />
              </span>
              <span className="ip-status-copy">
                <strong>{t("Triage")}</strong>
                <small>{t("Issue needs to be triaged")}</small>
              </span>
              <span />
            </div>
          </div>
        )}
        {STATUS_GROUPS.map((group) => {
          const groupStates = states.filter(
              (item) =>
                item.type === group.type &&
                Boolean(item.reserved) === Boolean(group.reserved),
            ),
            canModify = !group.reserved && !inherited;
          return (
            <div className="ip-status-section" role="list" key={group.label}>
              <header>
                <h3>{t(group.label)}</h3>
                {!group.reserved && (
                  <button
                    aria-label={t("Create new workflow state")}
                    disabled={busy || inherited}
                    onClick={() => setCreateType(group.type)}
                  >
                    <Plus />
                  </button>
                )}
              </header>
              {groupStates.map((state) => {
                const usage = loading||loadError ? undefined : counts[state.id]??0;
                return editing && (editing === state.id || state.id === `${team.id}_${editing}`) ? (
                  <IssueStateEditor
                    key={editing}
                    state={state}
                    onCancel={() => setEditing(null)}
                    onSave={async (input) => {
                      await run(() =>
                        updateWorkflowState(team.id, state.id, input),
                      );
                      setEditing(null);
                    }}
                  />
                ) : (
                  <IssueStateRow
                    key={state.id}
                    state={state}
                    usage={usage}
                    canModify={canModify}
                    canDelete={canModify&&groupStates.length>1}
                    canReorder={canModify && usage !== undefined && groupStates.length > 1}
                    dragging={dragging === state.id}
                    workspaceKey={data.workspace.urlKey}
                    teamKey={team.key}
                    onDragStart={() => setDragging(state.id)}
                    onDragEnd={() => setDragging(null)}
                    onDrop={() => drop(state)}
                    onMove={(delta) => move(state, delta)}
                    onEdit={() => setEditing(state.id)}
                    onDelete={() => {
                      if(canModify&&groupStates.length>1)setDeleting(state);
                    }}
                  />
                );
              })}
              {!group.reserved && createType === group.type && (
                <IssueStateEditor
                  type={group.type}
                  onCancel={() => setCreateType(null)}
                  onSave={async (input) => {
                    await run(() => createWorkflowState(team.id, input));
                    setCreateType(null);
                  }}
                />
              )}
            </div>
          );
        })}
      </section>
      <TeamSection
        title="Issue ordering"
        description="Choose where issues appear in manually ordered lists when their status changes. Issues moving to an earlier status go to the top, unless “No action” is selected."
      >
        <SelectRow
          className="team-select-200"
          title="When an issue moves to a later status, place it…"
          value={orderSettings.progressOrder}
          options={["first", "last", "noAction"]}
          labels={{ first: "First", last: "Last", noAction: "No action" }}
          onChange={(value) => saveOrder({ progressOrder: value as TeamSettings["progressOrder"] })}
        />
      </TeamSection>
      {deleting&&<WorkflowStateDeleteDialog key={deleteTarget?.id} teamId={team.id} state={deleting} states={states} usage={loading||loadError?undefined:counts[deleting.id]??0} loading={loading} loadError={loadError} onRetry={()=>setLoadRetry(value=>value+1)} onClose={()=>setDeleting(null)} onDeleted={async () => {
        setStates(current => current.filter(state => state.id !== deleting.id));
        setDeleting(null);
        refreshAfterConfirmedWrite(reload);
      }} onDefaultChanged={async saved => {
        setStates(current => current.map(state => state.id === saved.id ? saved : state.default ? { ...state, default: false } : state));
        refreshAfterConfirmedWrite(reload);
      }}/>}
    </div>
  );
}

function IssueStateEditor({
  type,
  state,
  onCancel,
  onSave,
}: {
  type?: WorkflowStateType;
  state?: WorkflowState;
  onCancel: () => void;
  onSave: (input: {
    name: string;
    description: string;
    color: string;
    type: WorkflowStateType;
    default?: boolean;
  }) => Promise<void>;
}) {
  const { t } = useI18n(),
    stateType = state?.type ?? type ?? "unstarted",
    [makeDefault, setMakeDefault] = useState(false),
    canBeDefault = Boolean(state && !state.default && !state.reserved && (stateType === "backlog" || stateType === "unstarted")),
    [name, setName] = useState(state?.name ?? ""),
    [description, setDescription] = useState(state?.description ?? ""),
    [color, setColor] = useState(
      state?.color ?? ISSUE_STATUS_COLORS[stateType],
    ),
    [saving, setSaving] = useState(false);
  const submit = async () => {
    if (!name.trim()) return;
    setSaving(true);
    try {
      await onSave({
        name: name.trim(),
        description: description.trim(),
        color,
        type: stateType,
        ...(makeDefault ? { default: true } : {}),
      });
    } finally {
      setSaving(false);
    }
  };
  const preview = {
    id: "status-color-preview",
    name: name || "Status",
    color,
    type: stateType,
    position: 0,
  };
  return (
    <form
      className="ip-status-editor"
      onSubmit={(event) => {
        event.preventDefault();
        void submit();
      }}
      onKeyDown={(event) => {
        if (event.key === "Escape") onCancel();
      }}
    >
      <StatusDragHandle />
      <StatusColorPicker
        adjustContrast
        color={color}
        type={stateType}
        preview={<StatusIcon state={preview} size={16} />}
        onChange={setColor}
      />
      <input
        autoFocus
        required
        aria-label={t("Name")}
        placeholder={t("Name")}
        value={name}
        onChange={(event) => setName(event.target.value)}
      />
      <input
        aria-label={t("Description")}
        placeholder={t("Description…")}
        value={description}
        onChange={(event) => setDescription(event.target.value)}
      />
      <footer>
        {canBeDefault && (
          <label className="ip-status-default-check">
            <input type="checkbox" checked={makeDefault} onChange={(event) => setMakeDefault(event.target.checked)} />
            {t("Default for new issues")}
          </label>
        )}
        <button aria-label={t("Cancel")} type="button" onClick={onCancel}>
          {t("Cancel")}
        </button>
        <button
          aria-label={t("Submit")}
          className="primary"
          disabled={saving || !name.trim()}
        >
          {t(state ? "Save" : "Create")}
        </button>
      </footer>
    </form>
  );
}

function IssueStateRow({
  state,
  usage,
  canModify,
  canDelete,
  canReorder,
  dragging,
  workspaceKey,
  teamKey,
  onDragStart,
  onDragEnd,
  onDrop,
  onMove,
  onEdit,
  onDelete,
}: {
  state: WorkflowState;
  usage?: number;
  canModify: boolean;
  canDelete: boolean;
  canReorder: boolean;
  dragging: boolean;
  workspaceKey: string;
  teamKey: string;
  onDragStart: () => void;
  onDragEnd: () => void;
  onDrop: () => void;
  onMove: (delta: number) => void;
  onEdit: () => void;
  onDelete: () => void;
}) {
  const { t } = useI18n(),
    [menuOpen, setMenuOpen] = useState(false);
  const viewHref = `/${encodeURIComponent(workspaceKey)}/team/${encodeURIComponent(teamKey)}/all?status=${encodeURIComponent(state.id)}`;
  const menuKeyDown = (event: KeyboardEvent<HTMLDivElement>) => {
    const items = [
        ...event.currentTarget.querySelectorAll<HTMLButtonElement>(
          "[role=option]:not(:disabled)",
        ),
      ],
      index = items.indexOf(document.activeElement as HTMLButtonElement);
    if (event.key === "ArrowDown" || event.key === "ArrowUp") {
      event.preventDefault();
      items[
        (index + (event.key === "ArrowDown" ? 1 : -1) + items.length) %
          items.length
      ]?.focus();
    }
    if (event.key === "Home") {
      event.preventDefault();
      items[0]?.focus();
    }
    if (event.key === "End") {
      event.preventDefault();
      items.at(-1)?.focus();
    }
  };
  const usageControl =
    usage !== undefined && usage > 0 ? (
      canModify ? (
        <AppLink
          className="ip-status-usage"
          aria-label={t("View issues")}
          href={viewHref}
          onClick={(event) => {
            event.stopPropagation();
          }}
        >
          {usage} {t(usage === 1 ? "issue" : "issues")}
        </AppLink>
      ) : (
        <span className="ip-status-usage is-disabled">
          {usage} {t(usage === 1 ? "issue" : "issues")}
        </span>
      )
    ) : null;
  return (
    <div
      className={`ip-status-row issue-state-row${dragging ? " is-dragging" : ""}`}
      role="button"
      aria-disabled={!canModify}
      aria-roledescription={canReorder?"sortable":undefined}
      tabIndex={canReorder ? 0 : -1}
      draggable={canReorder}
      onDragStart={onDragStart}
      onDragEnd={onDragEnd}
      onDragOver={(event) => {
        if (canReorder) event.preventDefault();
      }}
      onDrop={(event) => {
        event.preventDefault();
        onDrop();
      }}
      onKeyDown={(event) => {
        if (!canReorder || !event.altKey) return;
        if (event.key === "ArrowUp") {
          event.preventDefault();
          onMove(-1);
        }
        if (event.key === "ArrowDown") {
          event.preventDefault();
          onMove(1);
        }
      }}
    >
      {canReorder && <StatusDragHandle />}
      <span
        className="issue-status-mark"
        style={{ "--status-color": state.color } as React.CSSProperties}
      >
        <StatusIcon state={state} size={14} />
      </span>
      <span className="ip-status-copy">
        <strong data-i18n-ignore>
          {state.name}
          {state.default ? (
            <>
              <span className="team-status-dot" aria-hidden="true">·</span>
              <b>{t("Default")}</b>
            </>
          ) : null}
        </strong>
        {usageControl || state.description ? (
          <small>
            {usageControl}
            {usageControl && state.description ? " · " : null}
            {state.description ? (
              <span data-i18n-ignore>{state.description}</span>
            ) : null}
          </small>
        ) : null}
      </span>
      {canModify ? (
        <Popover.Root open={menuOpen} onOpenChange={setMenuOpen}>
          <Popover.Trigger asChild>
            <button className="ip-status-more" aria-label={t("Open menu")}>
              <MoreHorizontal />
            </button>
          </Popover.Trigger>
          <Popover.Portal>
            <Popover.Content data-flow-motion="floating"
              className="ip-status-menu"
              align="end"
              sideOffset={4}
              data-i18n-ignore
              onKeyDown={menuKeyDown}
            >
              <span className="ip-status-menu-filter">
                <input autoFocus aria-label={t("Filter…")} tabIndex={-1} />
              </span>
              <button
                role="option"
                onClick={() => {
                  setMenuOpen(false);
                  onEdit();
                }}
              >
                <StatusMenuIcon name="edit" />
                <span>{t("Edit")}</span>
              </button>
              <button
                role="option"
                disabled={!canDelete}
                title={!canDelete?t("You can't delete the last status of a type."):undefined}
                onClick={() => {
                  setMenuOpen(false);
                  onDelete();
                }}
              >
                <StatusMenuIcon name="delete" />
                <span>{t("Delete")}</span>
              </button>
            </Popover.Content>
          </Popover.Portal>
        </Popover.Root>
      ) : (
        <span />
      )}
    </div>
  );
}

function CyclesSettings({
  data,
  team,
  onReload,
}: {
  data: BootstrapData;
  team: Team;
  onReload: () => Promise<void>;
}) {
  const { t } = useI18n();
  const { settings: teamSettings, save: saveTeamSettings } = useTeamSettings(
    data,
    team,
    onReload,
  );
  const initial = data.cycleSettings[team.id] ?? defaultCycles();
  const inherited = Boolean(teamSettings.inheritCycles && teamSettings.parentTeamId);
  const subTeamCount = activeSubTeams(data, team).length;
  const [settings, setSettings] = useState(initial);
  useResetOnChange([data.cycleSettings, team.id], () =>
    setSettings(data.cycleSettings[team.id] ?? defaultCycles()),
  );
  const save = async (patch: Partial<CycleSettings>) => {
    const optimistic = { ...settings, ...patch };
    setSettings(optimistic);
    try {
      setSettings(await updateCycleSettings(team.id, patch));
      refreshAfterConfirmedWrite(onReload);
    } catch (error) {
      setSettings(settings);
      toast.error(message(error));
    }
  };
  return (
    <>
      {teamSettings.parentTeamId && (
        <TeamSection title="Team hierarchy">
          <ToggleRow
            title="Inherit cycles from parent team"
            description="Keep this team's cycle schedule in sync with its parent team."
            checked={teamSettings.inheritCycles}
            onChange={(value) => void saveTeamSettings({ inheritCycles: value })}
          />
        </TeamSection>
      )}
      {inherited ? (
        <TeamSection>
          <TeamRow title="Cycles inherited from parent team" description="Manage the schedule and cycle settings from the parent team.">
            <span className="team-inherited-value">{data.teams.find((item) => item.id === teamSettings.parentTeamId)?.name}</span>
          </TeamRow>
        </TeamSection>
      ) : <>
      <TeamSection>
        {subTeamCount > 0 ? (
          <TeamRow
            icon={<InheritIcon />}
            title={t(subTeamCount === 1 ? "Enable cycles for this team and its 1 active sub-team" : "Enable cycles for this team and its {count} active sub-teams").replace("{count}", () => String(subTeamCount))}
            description="When enabled, cycles are automatically inherited by all active sub-teams"
          >
            <SettingsToggle checked={settings.enabled} label={t("Enable cycles")} onChange={(value) => void save({ enabled: value })} />
          </TeamRow>
        ) : (
          <ToggleRow
            title="Enable cycles"
            checked={settings.enabled}
            onChange={(value) => save({ enabled: value })}
          />
        )}
        {settings.enabled && (
          <>
            <SelectRow
              title="Cycle duration"
              value={String(settings.durationWeeks)}
              options={["1", "2", "3", "4", "6", "8"]}
              labels={Object.fromEntries(
                ["1", "2", "3", "4", "6", "8"].map((value) => [
                  value,
                  `${value} week${value === "1" ? "" : "s"}`,
                ]),
              )}
              onChange={(value) => save({ durationWeeks: Number(value) })}
            />
            <SelectRow
              title="Cooldown duration"
              value={String(settings.cooldownWeeks)}
              options={["0", "1", "2", "3", "4"]}
              labels={Object.fromEntries(
                ["0", "1", "2", "3", "4"].map((value) => [
                  value,
                  value === "0"
                    ? "No cooldown"
                    : `${value} week${value === "1" ? "" : "s"}`,
                ]),
              )}
              onChange={(value) => save({ cooldownWeeks: Number(value) })}
            />
            <SelectRow
              title="Cycle start"
              description="Future cycles begin on the same day of the week"
              value={String(settings.startsOn)}
              options={["1", "2", "3", "4", "5", "6", "0"]}
              labels={{ "0": "Sunday", "1": "Monday", "2": "Tuesday", "3": "Wednesday", "4": "Thursday", "5": "Friday", "6": "Saturday" }}
              onChange={(value) => save({ startsOn: Number(value) })}
            />
            <SelectRow
              title="Auto-create cycles"
              description="Number of upcoming cycles created in advance"
              value={settings.autoCreate ? String(settings.upcomingCount) : "0"}
              options={["0", "1", "2", "3", "4", "6"]}
              labels={Object.fromEntries(
                ["0", "1", "2", "3", "4", "6"].map((value) => [
                  value,
                  value === "0" ? "Off" : `${value} upcoming cycle${value === "1" ? "" : "s"}`,
                ]),
              )}
              onChange={(value) =>
                save(
                  value === "0"
                    ? { autoCreate: false }
                    : { autoCreate: true, upcomingCount: Number(value) },
                )
              }
            />
          </>
        )}
      </TeamSection>
      <TeamSection
        title="Cycle automation"
        disabled={!settings.enabled}
        description="Capture all work in cycles by auto-adding issues to cycles based on their status type"
      >
        <ToggleRow
          title="Active issues & due date"
          description="Auto-add started, unstarted, and issues with due dates that match the current cycle, or the next if in cooldown"
          checked={settings.autoAddActive && settings.autoAddDueDate}
          onChange={(value) => save({ autoAddActive: value, autoAddDueDate: value })}
        />
        {!(settings.autoAddActive && settings.autoAddDueDate) && (
          <ToggleRow
            title="Started issues"
            description="Auto-add started issues to the current cycle, or the next if in cooldown"
            checked={settings.autoAddStarted}
            onChange={(value) => save({ autoAddStarted: value })}
          />
        )}
        <ToggleRow
          title="Completed issues"
          description="Auto-add completed issues to the current cycle, or the next if in cooldown"
          checked={settings.autoAddCompleted}
          onChange={(value) => save({ autoAddCompleted: value })}
        />
        {settings.enabled && (
          <ToggleRow
            title="Unfinished issues"
            description="Move unfinished issues to the next cycle when a cycle ends"
            checked={settings.autoMigrate}
            onChange={(value) => save({ autoMigrate: value })}
          />
        )}
      </TeamSection>
      {!settings.enabled && data.cycles.some((cycle) => cycle.teamId === team.id) && (
        <TeamSection title="Danger zone">
          <TeamRow
            danger
            title="Delete historical cycle data"
            description="Permanently delete this team’s past cycles. Issues keep their other data."
          >
            <button
              type="button"
              className="settings-action danger"
              onClick={() =>
                void (async () => {
                  if (
                    !(await confirmAction("Permanently delete cycles data?", {
                      confirmLabel: "Delete",
                      description: "All of this team’s cycles will be deleted. This cannot be undone.",
                    }))
                  )
                    return;
                  try {
                    await deleteTeamCycles(team.id);
                    refreshAfterConfirmedWrite(onReload);
                  } catch (error) {
                    toast.error(message(error));
                  }
                })()
              }
            >
              Delete…
            </button>
          </TeamRow>
        </TeamSection>
      )}
      </>}
    </>
  );
}

/** Active (not retired) sub-teams below a team: the reference words some pages for them ("this team and its 1 active sub-team"). */
function activeSubTeams(data: BootstrapData, team: Team) {
  const subtree = teamHierarchy(data.teams, data.teamSettings).subtree(team.id);
  return data.teams.filter((item) => item.id !== team.id && subtree.has(item.id) && !item.retiredAt);
}

function TeamSection({
  title,
  description,
  action,
  disabled,
  compact,
  children,
}: {
  title?: string;
  description?: React.ReactNode;
  action?: React.ReactNode;
  /** Switched off by a setting above it (the reference dims the section: disabled fieldset, small title). */
  disabled?: boolean;
  /** Small title like a disabled section, without dimming it (the default project template block). */
  compact?: boolean;
  children: React.ReactNode;
}) {
  const { t } = useI18n();
  const section = (
    <SettingsSection
      action={action}
      description={
        typeof description === "string" ? t(description) : description
      }
      headerClassName="team-settings-section-title"
      title={title ? t(title) : title}
    >
      {children}
    </SettingsSection>
  );
  return disabled ? (
    <fieldset className="team-section-disabled" disabled>
      {section}
    </fieldset>
  ) : compact ? (
    <div className="team-section-compact">{section}</div>
  ) : (
    section
  );
}
function TeamRow(props: React.ComponentProps<typeof SettingsRow>) {
  const { t } = useI18n();
  return (
    <SettingsRow
      {...props}
      title={typeof props.title === "string" ? t(props.title) : props.title}
      description={
        typeof props.description === "string"
          ? t(props.description)
          : props.description
      }
    />
  );
}
function SettingsSelect({
  entityName,
  label,
  options,
  ...props
}: Omit<React.ComponentProps<typeof BaseSettingsSelect>, "label" | "options"> & {
  label: string;
  options: SettingsSelectOption[];
}) {
  const { t } = useI18n();
  return (
    <BaseSettingsSelect
      {...props}
      entityName={entityName}
      label={t(label)}
      options={options.map((option) => {
        if (typeof option === "string") {
          const isEntity = entityName?.(option) ?? false;
          return {
            value: option,
            label: isEntity ? option : t(option),
            entityName: isEntity,
          };
        }
        return option.entityName
          ? option
          : { ...option, label: t(option.label) };
      })}
    />
  );
}
function InputRow({
  title,
  description,
  value,
  onChange,
  onBlur,
}: {
  title: string;
  description?: string;
  value: string;
  onChange: (value: string) => void;
  onBlur: () => void;
}) {
  const { t } = useI18n();
  return (
    <TeamRow title={title} description={description}>
      <input
        aria-label={t(title)}
        className="settings-input"
        value={value}
        onChange={(event) => onChange(event.target.value)}
        onBlur={onBlur}
      />
    </TeamRow>
  );
}
function SelectRow({
  title,
  description,
  className,
  value,
  options,
  labels = {},
  hints = {},
  suffixes = {},
  icons = {},
  entityOptions = [],
  onChange,
}: {
  title: string;
  description?: string;
  className?: string;
  value: string;
  options: string[];
  labels?: Record<string, string>;
  /** Muted text after an option's label in the menu (e.g. "(1, 2, 3, 5, 8 Points)"). */
  hints?: Record<string, string>;
  /** Muted words after an option's label in the trigger and the menu (the reference's "Public" + "to workspace"). */
  suffixes?: Record<string, string>;
  icons?: Record<string, ReactNode>;
  entityOptions?: string[];
  onChange: (value: string) => void | Promise<void>;
}) {
  const { t } = useI18n();
  return (
    <TeamRow title={title} description={description} className={className}>
      <SettingsSelect
        label={t(title)}
        value={value}
        nativeSuffix={!Object.values(suffixes).some((suffix) => /^[(（]/.test(suffix))}
        onChange={(next) => void onChange(next)}
        options={options.map((option) => ({
          value: option,
          label: entityOptions.includes(option)
            ? labels[option] ?? option
            : t(labels[option] ?? option),
            entityName: entityOptions.includes(option),
            icon: icons[option],
            hint: hints[option] || undefined,
            suffix: suffixes[option] ? t(suffixes[option]) : undefined,
        }))}
      />
    </TeamRow>
  );
}
function ToggleRow({
  title,
  description,
  checked,
  className,
  onChange,
}: {
  title: string;
  description?: string;
  checked: boolean;
  className?: string;
  onChange: (value: boolean) => void | Promise<void>;
}) {
  const { t } = useI18n();
  return (
    <TeamRow title={title} description={description} className={className}>
      <SettingsToggle checked={checked} label={t(title)} onChange={onChange} />
    </TeamRow>
  );
}
function Menu({ onDelete }: { onDelete: () => void }) {
  const { t } = useI18n();
  return (
    <DropdownMenu>
      <DropdownMenuTrigger asChild>
        <button className="settings-icon-action" aria-label={t("More actions")}>
          <MoreHorizontal size={15} />
        </button>
      </DropdownMenuTrigger>
      <DropdownMenuContent align="end">
        <DropdownMenuItem className="danger-item" onSelect={onDelete}>
          <Trash2 size={14} />
          {t("Delete")}
        </DropdownMenuItem>
      </DropdownMenuContent>
    </DropdownMenu>
  );
}
function TeamEmpty({
  icon,
  title,
  description,
}: {
  icon: React.ReactNode;
  title: string;
  description: string;
}) {
  const { t } = useI18n();
  return (
    <div className="settings-empty compact">
      {icon}
      <h3>{t(title)}</h3>
      <p>{t(description)}</p>
    </div>
  );
}
function defaultTeamSettings(
  teamId: string,
  states: WorkflowState[],
): TeamSettings {
  return {
    teamId,
    timezone: "Etc/UTC",
    estimateType: "notUsed",
    defaultStateId:
      states.find((state) => state.default)?.id ?? states[0]?.id ?? "",
    defaultPriority: 0,
    issueEmailEnabled: false,
    detailedHistory: false,
    access: "public",
    membershipRestriction: "open",
    settingsPermission: "allMembers",
    labelPermission: "allMembers",
    templatePermission: "allMembers",
    agentSkillPermission: "allMembers",
    loopPermission: "allMembers",
    memberPermission: "allMembers",
    issueSharingEnabled: false,
    issueSharingPermission: "allMembers",
    slackNotifications: {},
    prAutomations: {},
    autoCloseParents: false,
    autoCloseSubIssues: false,
    autoCloseStale: false,
    staleMonths: 6,
    autoArchiveMonths: 6,
    progressOrder: "first",
    releaseAutomations: [],
    triageEnabled: false,
    triageRequirePriority: false,
    triageAction: "none",
    triageActionUserIds: [],
    triageRules: [],
    agentSkills: [],
    projectUpdatePrompt: "",
    resolvedThreadSummaries: true,
    showInitiatives: false,
    inheritIssueEstimation: false,
    inheritWorkflowStatuses: false,
    inheritProjectStatuses: false,
    inheritCycles: false,
  };
}
function defaultCycles(): CycleSettings {
  return {
    enabled: false,
    durationWeeks: 2,
    cooldownWeeks: 0,
    startsOn: 1,
    upcomingCount: 2,
    capacity: 4,
    autoCreate: true,
    autoAddActive: false,
    autoAddDueDate: false,
    autoAddStarted: false,
    autoAddCompleted: false,
    autoMigrate: true,
    favoriteView: false,
  };
}
function message(error: unknown) {
  return error instanceof Error
    ? error.message
    : "Could not save team settings";
}
import { AppLink } from '@/components/ui/app-link';
