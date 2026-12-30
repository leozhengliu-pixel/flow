import { captureWriteScope, currentWriteSession } from '@/lib/api-client';
import { firstById } from '@/lib/first-by-id';
import * as Dialog from "@radix-ui/react-dialog";
import * as Popover from "@radix-ui/react-popover";
import { toggleFavoriteFor } from '@/lib/favorites';
import { teamHierarchy } from '@/lib/team-hierarchy';
import { refreshAfterConfirmedWrite } from '@/lib/confirmed-write';
import { TeamIcon } from '@/components/issue/issue-icons';
import { memberProfileHandle, memberProfilePath, newTeamPath } from '@/lib/app-routes';
import * as DropdownMenu from "@radix-ui/react-dropdown-menu";
import {
  ArrowDown,
  ArrowUp,
  ArrowUpRight,
  Check,
  FileText,
  Link2,
  Plus,
  Pin,
  Pencil,
  Search,
  Trash2,
} from "lucide-react";
import {
  Fragment,
  startTransition,
  Suspense,
  useCallback,
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
  type CSSProperties,
  type KeyboardEvent as ReactKeyboardEvent,
  type ReactNode,
} from "react";
import { toast } from "@/lib/toast";
import { useLatestRef } from '@/hooks/use-latest-ref';
import { confirmAction } from '@/components/ui/action-dialog-service';
import { isLastTeamOwner, LAST_TEAM_OWNER_LEAVE_WARNING, teamLeaveDisabledReason } from '@/lib/team-access';
import { LoadingContainer } from '@/components/ui/loading-caret';
import { TeamSettingsIcon, TeamArchiveIcon as ArchiveIcon } from '@/components/layout/team-menu-icons';
import { isToday, isYesterday, isThisWeek, isSameWeek, subWeeks, isThisMonth, isSameMonth, subMonths, format } from 'date-fns';

import {
  createDocument,
  fetchTeamResources,
  setTeamMembership,
  updateStructuredTeamSettings,
  updateTeam,
} from "@/lib/api";
import {
  applyTeamResourcesChange,
  createSection,
  deleteSection,
  onTeamResourcesChange,
  pinResource,
  unpinResource,
  updateResource,
  updateSection,
  type TeamResourceState,
} from "@/lib/team-resource-sync";
import {
  documentPath,
  settingsPath,
  teamDocumentsPath,
  teamHomePath,
  teamTriagePath,
  teamInitiativesPath,
  teamIssuesPath,
  teamProjectsPath,
  teamCyclesPath,
  teamLoopsPath,
  teamMembersPath,
  teamViewsPath,
} from "@/lib/app-routes";
import { VirtualColumnList } from "@/components/ui/virtual-column-list";
import { DirectoryDisplayMenu } from "@/components/workspace-directory/directory-menus";
import { personUsername } from "@/lib/people";
import { UserAvatar } from "@/components/ui/user-avatar";
import { ProjectIcon, SlackIcon } from "@/components/issue/issue-icons";
import { TriageIcon } from "@/components/layout/sidebar";
import { ViewGlyph, ViewIconPicker } from "@/components/views/view-icon-picker";
import { DocumentGlyph } from "@/components/documents/document-icon";
import { TabsOverflowIcon } from "@/components/my-issues/my-issues-icons";
import { usePhoneLayout } from "@/hooks/use-phone-layout";
import { documentDisplayTitle, type DocumentActionContext } from "@/components/documents/document-actions";
import { DocumentRowMenu } from "@/components/documents/document-menu";
import { DocumentPagePlaceholder } from '@/components/documents/document-page-placeholder';
import { IssueActionGlyph } from "@/components/issue/issue-action-glyphs";
import { FlowGlyph } from "@/components/ui/menu-glyphs";
import { FlowContextMenuPortal, FlowContextMenuRoot, FlowContextMenuTrigger, FlowMenuContent, FlowMenuItem } from "@/components/ui/row-context-menu";
import { DocumentPage, LoopsDirectory } from "@/lib/route-pages";
import { workspaceFeatureEnabled } from "@/components/layout/sidebar-customization-state";
import { canManageTeamSettings, viewerOwnsTeam } from "@/lib/settings-permissions";
import { useI18n } from "@/i18n/i18n";
import { useCurrentTime } from "@/hooks/use-current-time";
import type {
  BootstrapData,
  FlowDocument,
  Team,
  TeamRole,
  TeamSettings,
  TeamPinnedResource,
  TeamResourceSection,
} from "@/types/flow";

import { resourceDisplayTitle, resourceLinkName } from "@/components/project-detail/project-resource-link-name";
import "./team-overview-page.css";
import { TeamDocuments } from './team-documents';
import { IntegrationBrandIcon } from '@/components/settings/integration-brand-icon';
import { chatTeamNotificationsCopy, useChatPlatform } from '@/lib/chat-platform';

type View = "overview" | "documents" | "loops" | "members";

export function TeamOverviewPage({
  data,
  membersPending = false,
  team,
  view,
  onNavigate,
  onOpenSidebar,
  onReload,
  onDocumentCreated,
  onMembershipReload,
  onTeamSaved,
  onTeamSettingsSaved,
  onMembershipSaved,
  onLoopsReload,
}: {
  data: BootstrapData;
  /** True while the workspace is still upgrading from a partial bootstrap projection (e.g. project-list) that omits the full member roster. */
  membersPending?: boolean;
  team: Team;
  view: View;
  onNavigate: (path: string) => void;
  onOpenSidebar: () => void;
  /** Refreshes workspace metadata after a team, document or settings edit. */
  onReload: () => Promise<void>;
  onDocumentCreated?: (document: FlowDocument) => void;
  /** Refreshes after a membership change, which can change the team's visible issues (defaults to onReload). */
  onMembershipReload?: () => Promise<void>;
  onTeamSaved?: (team: Team) => void;
  onTeamSettingsSaved?: (settings: TeamSettings) => void;
  onMembershipSaved?: (teamId: string, userId: string, member: boolean, role: TeamRole) => void;
  /** Refreshes only the workspace's loops after a loop change (defaults to onReload). */
  onLoopsReload?: (changed?: import("@/types/flow").Loop) => Promise<void>;
}) {
  const {t}=useI18n();
  const chat = useChatPlatform(data);
  const loopsEnabled = workspaceFeatureEnabled(
    data.workspaceSettings?.featureFlags,
    "loops",
  );
  const canManageMembers = canManageTeamSettings(data, team.id, "members");
  const hierarchy = useMemo(() => teamHierarchy(data.teams, data.teamSettings), [data.teams, data.teamSettings]);
  const parentTeam = hierarchy.byId.get(data.teamSettings[team.id]?.parentTeamId ?? '');
  const childTeams = (hierarchy.children.get(team.id) ?? []).filter(item => !item.retiredAt);
  const [resourceState, setResourceState] = useState<TeamResourceState>({ resources: [], sections: [] });
  const { resources, sections } = resourceState;
  const [loading, setLoading] = useState(true);
  const creatingDocument = useRef<{ stayOnTeam: boolean } | null>(null);
  const [pendingDocument, setPendingDocument] = useState<{ source: string; teamIds: string[]; projectIds: string[]; title: string; showPreview: boolean }>();
  const documentPreview = pendingDocument?.showPreview && pendingDocument.source === window.location.pathname && pendingDocument.teamIds.includes(team.id) ? pendingDocument : undefined;
  const [resourceOpen, setResourceOpen] = useState(false);
  const [resourceSectionId, setResourceSectionId] = useState('');
  const [editingLink, setEditingLink] = useState<TeamPinnedResource>();
  const [collapsedSections, setCollapsedSections] = useState<Set<string>>(() => {
    try { return new Set(JSON.parse(localStorage.getItem(`flow:team:${team.id}:collapsed-sections`) ?? '[]')); } catch { return new Set(); }
  });
  const toggleSection = (id: string, all = false) => setCollapsedSections(current => {
    const next = all ? new Set(current.size ? [] : sections.map(section => section.id)) : new Set(current);
    if (!all) { if (next.has(id)) next.delete(id); else next.add(id); }
    try { localStorage.setItem(`flow:team:${team.id}:collapsed-sections`, JSON.stringify([...next])); } catch { /* Storage is optional. */ }
    return next;
  });
  const [sectionOpen, setSectionOpen] = useState(false);
  const [membersOpen, setMembersOpen] = useState(false);
  const lastSectionHash = useRef('');
  useEffect(() => {
    const reveal = () => {
      const target = sections.find(section => location.hash === `#section-${section.id}`);
      if (!target || lastSectionHash.current === location.hash) return;
      lastSectionHash.current = location.hash;
      setCollapsedSections(current => { const next = new Set(current); next.delete(target.id); return next; });
      requestAnimationFrame(() => document.getElementById(`section-${target.id}`)?.scrollIntoView({ block: 'start' }));
    };
    reveal(); window.addEventListener('hashchange', reveal);
    return () => window.removeEventListener('hashchange', reveal);
  }, [sections]);
  const favorite = data.favorites.some(
    (item) =>
      item.resourceType === "team" &&
      item.resourceId === team.id &&
      item.userId === data.viewer.id,
  );
  const workspaceKey = data.workspace.urlKey;
  const resourceScope = useLatestRef({ workspaceKey, teamId: team.id });
  const load = useCallback(async (signal?: AbortSignal) => {
    const applies = () => !signal?.aborted && resourceScope.current.workspaceKey === workspaceKey && resourceScope.current.teamId === team.id;
    try {
      const result = await fetchTeamResources(workspaceKey, team.id, signal);
      if (applies()) setResourceState({ resources: result.resources, sections: result.sections });
    } finally {
      if (applies()) setLoading(false);
    }
  }, [resourceScope, team.id, workspaceKey]);
  // Another team starts from an empty, loading resource list and its own stored collapsed sections.
  const [resourcesTeamId, setResourcesTeamId] = useState(team.id);
  if (resourcesTeamId !== team.id) {
    setResourcesTeamId(team.id);
    setLoading(true);
    setResourceState({ resources: [], sections: [] });
    try { setCollapsedSections(new Set(JSON.parse(localStorage.getItem(`flow:team:${team.id}:collapsed-sections`) ?? '[]'))); } catch { setCollapsedSections(new Set()); }
  }
  useEffect(() => {
    const controller = new AbortController();
    void load(controller.signal).catch(() => undefined);
    return () => controller.abort();
  }, [load]);
  // Pins, moves and section edits apply here at once, before their request finishes.
  useEffect(() => onTeamResourcesChange(change => {
    if (change.teamId === team.id) setResourceState(current => applyTeamResourcesChange(current, change));
  }), [team.id]);
  const teamUsers = useMemo(() => firstById(data.users), [data.users]);
  const teamMembers = data.teamMembers
    .filter((item) => item.teamId === team.id)
    .map((item) => teamUsers.get(item.userId))
    .filter(Boolean);
  const documents = data.documents.filter(
    (document) =>
      document.teamIds.includes(team.id) ||
      document.projectIds.some((id) =>
        data.projects
          .find((project) => project.id === id)
          ?.teamIds.includes(team.id),
      ),
  );
  const grouped = useMemo(
    () =>
      [
        {
          id: "",
          name: "Team resources",
          position: -1,
          createdAt: "",
          updatedAt: "",
          teamId: team.id,
        },
        ...[...sections].sort((a, b) => a.position - b.position),
      ].map((section) => ({
        section,
        items: resources.filter(
          (item) => (item.sectionId ?? "") === section.id,
        ).sort((a, b) => a.position - b.position),
      })),
    [resources, sections, team.id],
  );
  // Pinned resources and sections come from the team resources endpoint.
  const reloadResources = load;
  useEffect(() => {
    if (view === 'documents') void DocumentPage.preload().catch(() => undefined);
  }, [view]);
  const newDocument = async (projectId?: string, sectionId?: string) => {
    if (creatingDocument.current) return;
    const isCurrent = captureWriteScope();
    const creation = { stayOnTeam: false };
    creatingDocument.current = creation;
    const source = window.location.pathname;
    const draft = { title: '', teamIds: [team.id], projectIds: projectId ? [projectId] : [] };
    setPendingDocument({ ...draft, source, showPreview: true });
    void DocumentPage.preload().catch(() => undefined);
    const notice = toast.loading(t('Creating document…'));
    try {
      // New documents start untitled; lists show "Untitled" and the page a placeholder.
      const document = await createDocument({ title: '', teamIds: draft.teamIds, ...(projectId ? { projectIds: draft.projectIds } : {}) });
      if (!isCurrent()) { setPendingDocument(undefined); return; }
      if (sectionId !== undefined) {
        void pinResource(team.id, resources, {
          sectionId,
          resourceType: 'document',
          resourceId: document.id,
          title: document.title || t('Untitled'),
        }).catch((error: unknown) => toast.error(error instanceof Error ? error.message : t('Could not update resource')));
      }
      startTransition(() => {
        onDocumentCreated?.(document);
        if (!creation.stayOnTeam && window.location.pathname === source) onNavigate(documentPath(data.workspace.urlKey, document));
        setPendingDocument(undefined);
      });
      if (!onDocumentCreated) refreshAfterConfirmedWrite(onReload);
    } catch (error) {
      setPendingDocument(undefined);
      toast.error(
        error instanceof Error ? error.message : t('Could not create document'),
      );
    } finally {
      toast.dismiss(notice);
      creatingDocument.current = null;
    }
  };
  const leaveDocumentPreview = () => {
    if (creatingDocument.current) creatingDocument.current.stayOnTeam = true;
    setPendingDocument(current => current && { ...current, showPreview: false });
  };
  const newPinnedDocument = (sectionId = '') => newDocument(undefined, sectionId);
  const saveTeamVisual = async (visual: { icon: string; color: string }) => {
    const saved = await updateTeam(data.workspace.urlKey, team.id, visual);
    onTeamSaved?.(saved);
    refreshAfterConfirmedWrite(onReload);
  };
  const saveTeamName = async (name: string) => {
    const value = name.trim();
    if (value && value !== team.name) {
      const saved = await updateTeam(data.workspace.urlKey, team.id, { name: value });
      onTeamSaved?.(saved);
      refreshAfterConfirmedWrite(onReload);
    }
  };
  const saveTeamDescription = async (description: string) => {
    const saved = await updateStructuredTeamSettings(team.id, {
      description: description.trim(),
    });
    onTeamSettingsSaved?.(saved);
    refreshAfterConfirmedWrite(onReload);
  };
  const phone = usePhoneLayout();
  const teamTabsRef = useRef<HTMLElement>(null);
  const teamTabsMeasureRef = useRef<HTMLDivElement>(null);
  const [teamTabsMenuOpen, setTeamTabsMenuOpen] = useState(false);
  const [teamTabsVisibleCount, setTeamTabsVisibleCount] = useState(4);
  const teamTabItems = useMemo(() => {
    const items: { id: View; label: string; path: string }[] = [
      { id: "overview", label: t("Overview"), path: teamHomePath(data.workspace.urlKey, team.key) },
      { id: "documents", label: t("Documents"), path: teamDocumentsPath(data.workspace.urlKey, team.key) },
    ];
    if (loopsEnabled) items.push({ id: "loops", label: t("Loops"), path: teamLoopsPath(data.workspace.urlKey, team.key) });
    items.push({ id: "members", label: t("Members"), path: teamMembersPath(data.workspace.urlKey, team.key) });
    return items;
  }, [data.workspace.urlKey, team.key, loopsEnabled, t]);
  const activeTeamTabIndex = Math.max(0, teamTabItems.findIndex(tab => tab.id === view));
  useLayoutEffect(() => {
    if (!phone) {
      teamTabsRef.current?.style.removeProperty("max-width");
      return;
    }
    const nav = teamTabsRef.current, measure = teamTabsMeasureRef.current;
    if (!nav || !measure) return;
    const band = nav.parentElement!;
    const toolbar = band.parentElement?.querySelector<HTMLElement>(".team-documents-toolbar, .team-members-toolbar");
    const compute = () => {
      const bandRect = band.getBoundingClientRect();
      const bandStyle = getComputedStyle(band);
      const left = bandRect.left + parseFloat(bandStyle.paddingLeft);
      const right = bandRect.right - parseFloat(bandStyle.paddingRight);
      const toolLeft = toolbar ? Math.min(right, ...[...toolbar.children].map(element => element.getBoundingClientRect().left)) : right;
      const available = toolLeft - left - (toolLeft < right ? parseFloat(bandStyle.gap) : 0);
      nav.style.maxWidth = `${Math.max(0, available)}px`;
      const widths = [...measure.querySelectorAll<HTMLElement>("[data-team-tab-measure]")].map(element => element.getBoundingClientRect().width);
      if (!widths.length) return;
      const activePill = measure.querySelector<HTMLElement>("[data-team-tab-measure-active]");
      const activePillWidth = activePill?.getBoundingClientRect().width ?? (widths[activeTeamTabIndex] ?? 0) + 35;
      const gap = 8;
      if (widths.reduce((sum, width) => sum + width, 0) + gap * (widths.length - 1) <= available + 0.5) {
        setTeamTabsVisibleCount(widths.length);
        return;
      }
      let count = 0, used = 0;
      for (let index = 0; index < teamTabItems.length; index++) {
        const next = used + (count ? gap : 0) + widths[index];
        const remaining = teamTabItems.length - (index + 1);
        if (remaining === 0) {
          if (next <= available + 0.5) { count = index + 1; used = next; }
          break;
        }
        const countPillWidth = measure.querySelector<HTMLElement>(`[data-team-tab-measure-count="${remaining}"]`)?.getBoundingClientRect().width ?? 0;
        // Keep room for the active-tab replacement, even while the count trigger
        // is narrower, so a resize never hides the selected destination.
        const pill = Math.max(countPillWidth, activePillWidth);
        if (next + gap + pill <= available + 0.5) { count = index + 1; used = next; } else break;
      }
      setTeamTabsVisibleCount(count);
    };
    compute();
    if (typeof ResizeObserver === "undefined") return;
    const observer = new ResizeObserver(compute);
    observer.observe(nav);
    observer.observe(measure);
    observer.observe(band);
    if (toolbar) observer.observe(toolbar);
    return () => observer.disconnect();
  }, [phone, activeTeamTabIndex, teamTabItems, view]);
  const teamTabsOverflow = phone && teamTabsVisibleCount < teamTabItems.length;
  const shownTeamTabs = phone ? teamTabItems.slice(0, teamTabsVisibleCount) : teamTabItems;
  const hiddenTeamTabs = phone ? teamTabItems.slice(teamTabsVisibleCount) : [];
  const activeTeamTabHidden = teamTabsOverflow && activeTeamTabIndex >= teamTabsVisibleCount;
  const activeTeamTab = teamTabItems[activeTeamTabIndex];
  const menuTeamTabs = hiddenTeamTabs;
  const teamTabLink = (tab: { id: View; label: string; path: string }, trigger = false, label?: string) => (
    <a
      aria-current={view === tab.id ? "page" : undefined}
      aria-haspopup={trigger ? "menu" : undefined}
      aria-expanded={trigger ? teamTabsMenuOpen : undefined}
      aria-label={label}
      data-team-tab-active={trigger ? "true" : undefined}
      href={tab.path}
      onClick={(event) => {
        event.preventDefault();
        if (trigger) setTeamTabsMenuOpen(open => !open);
        else onNavigate(tab.path);
      }}
    >
      <span className="team-home-tab-label">{tab.label}</span>
      {trigger && teamTabsOverflow && <TabsOverflowIcon aria-hidden="true" className="team-home-tab-caret" />}
    </a>
  );
  const teamTabsMenu = (items: { id: View; label: string; path: string }[]) => (
    <Popover.Portal>
      <Popover.Content
        className="team-home-tabs-menu"
        data-flow-motion="floating"
        side="bottom"
        align="start"
        sideOffset={4}
        collisionPadding={8}
        role="menu"
        aria-label={t("Team views")}
      >
        <div className="team-home-tabs-menu-inner">
          {items.map(tab => (
            <button
              key={tab.id}
              type="button"
              role="menuitem"
              data-team-tab-menu-item
              data-active={view === tab.id ? "true" : undefined}
              className="team-home-tabs-menu-item"
              onClick={() => { setTeamTabsMenuOpen(false); onNavigate(tab.path); }}
            >
              <span>{tab.label}</span>
            </button>
          ))}
        </div>
      </Popover.Content>
    </Popover.Portal>
  );
  const hiddenAfterActive = hiddenTeamTabs.filter(tab => tab.id !== activeTeamTab.id).length;
  const activeOverflowLabel = hiddenAfterActive
    ? t("{name} & {count} more").replace("{name}", () => activeTeamTab.label).replace("{count}", () => String(hiddenAfterActive))
    : activeTeamTab.label;
  const teamTabs = (
    <div className="team-home-band">
      <nav ref={teamTabsRef} className="team-home-tabs" aria-label={t("Team views")}>
        {shownTeamTabs.map(tab => (
          <Fragment key={tab.id}>{teamTabLink(tab)}</Fragment>
        ))}
        {teamTabsOverflow && activeTeamTabHidden && (
          <Popover.Root open={teamTabsMenuOpen} onOpenChange={setTeamTabsMenuOpen}>
            <Popover.Trigger asChild>{teamTabLink(activeTeamTab, true, activeOverflowLabel)}</Popover.Trigger>
            {teamTabsMenu(menuTeamTabs)}
          </Popover.Root>
        )}
        {teamTabsOverflow && !activeTeamTabHidden && (
          <Popover.Root open={teamTabsMenuOpen} onOpenChange={setTeamTabsMenuOpen}>
            <Popover.Trigger asChild>
              <button type="button" className="team-home-tabs-overflow-pill">
                <span>{t("{count} more").replace("{count}", () => String(hiddenTeamTabs.length))}</span>
                <TabsOverflowIcon aria-hidden="true" className="team-home-tab-caret" />
              </button>
            </Popover.Trigger>
            {teamTabsMenu(menuTeamTabs)}
          </Popover.Root>
        )}
        {phone && <div ref={teamTabsMeasureRef} className="team-home-tabs-measure" aria-hidden="true">
          {teamTabItems.map(tab => <span key={tab.id} data-team-tab-measure className="team-home-tabs-measure-pill">{tab.label}</span>)}
          {teamTabItems.map((_, index) => <span key={index} data-team-tab-measure-count={index + 1} className="team-home-tabs-overflow-pill"><span>{t("{count} more").replace("{count}", () => String(index + 1))}</span><TabsOverflowIcon className="team-home-tab-caret" /></span>)}
          <span data-team-tab-measure-active className="team-home-tabs-measure-pill is-active"><span>{activeTeamTab.label}</span><TabsOverflowIcon className="team-home-tab-caret" /></span>
        </div>}
      </nav>
    </div>
  );
  return (<>
    {documentPreview && <DocumentPagePlaceholder data={data} document={documentPreview} onOpenSidebar={onOpenSidebar} onBack={leaveDocumentPreview} onDocumentsClick={leaveDocumentPreview}/>}
    <main className="main-panel team-home-page" style={documentPreview ? { display: 'none' } : undefined}>
      <header className={`team-home-topbar${view === "documents" ? " is-documents" : ""}`}>
        <div className="team-home-topbar-row">
        <button
          className="team-home-mobile"
          aria-label="Open sidebar"
          data-sidebar-trigger onClick={onOpenSidebar}
        >
          <svg aria-hidden="true" fill="currentColor" focusable="false" height={14} viewBox="0 0 16 16" width={14}>
            <path fillRule="evenodd" clipRule="evenodd" d="M4.25 2C2.45508 2 1 3.45508 1 5.25V10.75C1 12.5449 2.45508 14 4.25 14H11.75C13.5449 14 15 12.5449 15 10.75V5.25C15 3.45508 13.5449 2 11.75 2H4.25ZM2.5 5.5C2.5 4.39543 3.39543 3.5 4.5 3.5H11.5C12.6046 3.5 13.5 4.39543 13.5 5.5V10.5C13.5 11.6046 12.6046 12.5 11.5 12.5H4.5C3.39543 12.5 2.5 11.6046 2.5 10.5V5.5Z"/>
            <rect height="6" rx="0.75" width="1.5" x="4" y="5"/>
          </svg>
        </button>
        <div className="team-home-title-row">
        <ViewGlyph
          className="team-home-top-icon"
          color={team.color}
          icon={team.icon || "Team"}
        />
        <h2 data-i18n-ignore>{team.name}</h2>
        </div>
        <div className="team-home-top-actions">
          <button
            aria-label={favorite ? "Remove from favorites" : "Add to favorites"}
            aria-checked={favorite}
            role="switch"
            onClick={() => void toggleFavoriteFor(data, "team", team.id, undefined, favorite)}
          >
            <FavoriteIcon filled={favorite} />
          </button>
          <DropdownMenu.Root>
            <DropdownMenu.Trigger asChild>
              <button aria-label="Team actions">
                <TeamMoreIcon />
              </button>
            </DropdownMenu.Trigger>
            <DropdownMenu.Portal>
              <DropdownMenu.Content data-flow-motion="floating"
                align="start"
                className="team-home-menu"
                sideOffset={4}
              >
                <DropdownMenu.Item asChild>
                  <a
                    href={settingsPath(data.workspace.urlKey, "team", team.key)}
                    onClick={(event) => {
                      event.preventDefault();
                      onNavigate(
                        settingsPath(data.workspace.urlKey, "team", team.key),
                      );
                    }}
                  >
                    <TeamSettingsIcon />
                    {t("Team settings")}
                  </a>
                </DropdownMenu.Item>
                <DropdownMenu.Item
                  onSelect={() =>
                    onNavigate(
                      `/${encodeURIComponent(data.workspace.urlKey)}/team/${encodeURIComponent(team.key)}/archive/issues`,
                    )
                  }
                >
                  <ArchiveIcon />
                  {t("Open archive")}
                </DropdownMenu.Item>
              </DropdownMenu.Content>
            </DropdownMenu.Portal>
          </DropdownMenu.Root>
        </div>
        <button
          className="team-home-copy-url"
          aria-label="Copy team URL"
          onClick={() =>
            void navigator.clipboard.writeText(
              `${location.origin}${teamHomePath(data.workspace.urlKey, team.key)}`,
            )
          }
        >
          <CopyLinkIcon />
        </button>
        </div>
      </header>
      {teamTabs}
      {view === "overview" ? (
        <div className="team-home-scroll">
          <div className="team-home-overview-main">
            <section className="team-home-intro">
              <ViewIconPicker
                surface="page"
                ariaLabel={t("Choose team icon")}
                color={team.color}
                icon={team.icon || "Team"}
                onChange={(visual) => void saveTeamVisual(visual)}
                prependTeam
                triggerClassName="team-home-large-glyph"
              />
              <h2
                data-i18n-ignore
                contentEditable
                suppressContentEditableWarning
                role="textbox"
                aria-label="Team name"
                onBlur={(event) => {
                  const title = event.currentTarget;
                  title.scrollLeft = 0;
                  void saveTeamName(title.textContent ?? "");
                }}
              >
                {team.name}
              </h2>
              <p
                data-placeholder={t("Add a description…")}
                contentEditable
                suppressContentEditableWarning
                role="textbox"
                aria-label="Team description"
                onBlur={(event) =>
                  void saveTeamDescription(
                    event.currentTarget.textContent ?? "",
                  )
                }
              >
                {data.teamSettings[team.id]?.description ?? ""}
              </p>
            </section>
            <section className="team-resources">
              <header>
                <h2>{t("Team resources")}</h2>
                <span />
                <ResourceCommandMenu
                  documents={documents}
                  onLink={() => { setResourceSectionId(''); setResourceOpen(true); }}
                  onNew={() => void newPinnedDocument()}
                  resources={resources}
                  team={team}
                />
                <button
                  aria-label={t("Add section")}
                  className="team-resource-command"
                  title={t("Add section")}
                  onClick={() => setSectionOpen(true)}
                >
                  <AddSectionIcon />
                </button>
              </header>
              {loading ? (
                <p className="team-resource-empty">{t("Loading…")}</p>
              ) : resources.length === 0 && sections.length === 0 ? (
                <p className="team-resource-empty">
                  {t("Add documents and links. Organize by creating sections.")}
                </p>
              ) : (
                grouped.map(
                  ({ section, items }) =>
                    (section.id || items.length > 0) && (
                      <ResourceSection
                        documents={documents.filter(document => !document.archivedAt)}
                        resources={resources}
                        collapsed={collapsedSections.has(section.id)}
                        onToggle={all => toggleSection(section.id, all)}
                        onNew={() => void newPinnedDocument(section.id)}
                        onLink={() => { setResourceSectionId(section.id); setResourceOpen(true); }}
                        data={data}
                        items={items}
                        key={section.id || "unsectioned"}
                        onEditLink={item => setEditingLink(item)}
                        onNavigate={onNavigate}
                        onReload={reloadResources}
                        onReloadWorkspace={onReload}
                        sections={sections}
                        section={section.id ? section : undefined}
                        team={team}
                      />
                    ),
                )
              )}
              {sectionOpen && (
                <NewSectionRow
                  onCancel={() => setSectionOpen(false)}
                  onSave={async (name) => {
                    await createSection(team.id, name);
                    setSectionOpen(false);
                  }}
                />
              )}
            </section>
          </div>
          <aside className="team-home-rail">
            <section className="team-home-members">
              <span>{t("Members")}</span>
              <div className="team-home-member-row">
                <a
                  aria-label={teamMembers
                    .map((user) => user!.displayName)
                    .join(" ")}
                  href={teamMembersPath(data.workspace.urlKey, team.key)}
                  onClick={(event) => {
                    event.preventDefault();
                    onNavigate(teamMembersPath(data.workspace.urlKey, team.key));
                  }}
                >
                  <span className="team-home-avatar-stack">
                    {teamMembers.slice(0, 8).map((user) => (
                      <UserAvatar
                        avatarUrl={user!.avatarUrl}
                        userId={user!.id}
                        key={user!.id}
                        name={user!.displayName}
                      />
                    ))}
                  </span>
                  <ChevronHomeIcon />
                </a>
                {canManageMembers && <button
                  aria-label={t("Add members")}
                  className="team-home-add-members"
                  title={t("Add members")}
                  onClick={() => setMembersOpen(true)}
                >
                  <PlusIcon />
                </button>}
              </div>
            </section>
            <section className="team-home-shortcuts">
              <span>{t("Go to")}</span>
              <div>
                <a
                  href={settingsPath(
                    data.workspace.urlKey,
                    "team",
                    team.key,
                    "notifications",
                  )}
                  onClick={(event) => {
                    event.preventDefault();
                    onNavigate(
                      settingsPath(
                        data.workspace.urlKey,
                        "team",
                        team.key,
                        "notifications",
                      ),
                    );
                  }}
                >
                  {chat.provider ? <IntegrationBrandIcon provider={chat.provider} size={16} /> : <SlackIcon />}
                  {chat.format(t(chatTeamNotificationsCopy(chat.platform).connect))}
                  <ChevronHomeIcon />
                </a>
                <TeamShortcut
                  href={settingsPath(data.workspace.urlKey, "team", team.key)}
                  icon={<TeamSettingsIcon />}
                  label={t("Team settings")}
                  onNavigate={onNavigate}
                />
                {data.teamSettings[team.id]?.triageEnabled && <TeamShortcut
                  href={teamTriagePath(data.workspace.urlKey, team.key)}
                  icon={<TriageIcon />}
                  label={t("Triage")}
                  onNavigate={onNavigate}
                />}
                <TeamShortcut
                  href={teamIssuesPath(data.workspace.urlKey, team.key)}
                  icon={<IssuesHomeIcon />}
                  label={t("Issues")}
                  onNavigate={onNavigate}
                />
                {data.cycleSettings?.[team.id]?.enabled && (<TeamShortcut
                  href={teamCyclesPath(data.workspace.urlKey, team.key)}
                  icon={<TeamCycleIcon />}
                  label={t("Cycles")}
                  onNavigate={onNavigate}
                />)}
                <TeamShortcut
                  href={teamInitiativesPath(data.workspace.urlKey, team.key)}
                  icon={<InitiativeHomeIcon />}
                  label={t("Initiatives")}
                  onNavigate={onNavigate}
                />
                <TeamShortcut
                  href={teamProjectsPath(data.workspace.urlKey, team.key)}
                  icon={<ProjectIcon />}
                  label={t("Projects")}
                  onNavigate={onNavigate}
                />
                <TeamShortcut
                  href={teamViewsPath(data.workspace.urlKey, team.key)}
                  icon={<ViewGlyph color="currentColor" icon="CustomView" />}
                  label={t("Views")}
                  onNavigate={onNavigate}
                />
              </div>
            </section>
            {parentTeam && <section className="team-home-hierarchy"><span>{t('Parent team')}</span><a data-i18n-ignore-attributes title={hierarchy.path(parentTeam.id)} href={teamHomePath(data.workspace.urlKey, parentTeam.key)} onClick={event => {event.preventDefault(); onNavigate(teamHomePath(data.workspace.urlKey, parentTeam.key));}}><TeamIcon team={parentTeam} size={18}/><span data-i18n-ignore>{parentTeam.name}</span></a></section>}
            <section className="team-home-hierarchy"><span>{t('Sub-teams')}</span>
              {childTeams.map(child => <a className="team-home-subteam" key={child.id} href={teamHomePath(data.workspace.urlKey, child.key)} onClick={event => {event.preventDefault(); onNavigate(teamHomePath(data.workspace.urlKey, child.key));}}><TeamIcon team={child} size={18}/><span data-i18n-ignore>{child.name}</span></a>)}
              {(data.viewerRole === 'admin' || data.viewerRole === 'owner') && !hierarchy.parentError('', team.id) && <button type="button" onClick={() => onNavigate(`${newTeamPath(data.workspace.urlKey)}?parentTeamId=${encodeURIComponent(team.id)}`)}><Plus size={16}/>{t('Create sub-team')}</button>}
            </section>
          </aside>
        </div>
      ) : view === "documents" ? (
        <TeamDocuments
          key={team.id}
          creating={Boolean(pendingDocument)}
          data={data}
          documents={documents}
          onNavigate={onNavigate}
          onNew={() => void newDocument()}
          onNewInGroup={(projectId) => void newDocument(projectId)}
          onReload={onReload}
          onReloadResources={load}
          resources={resources}
          team={team}
        />
      ) : view === "loops" ? (
        loopsEnabled ? (
          <Suspense fallback={<LoadingContainer loading />}>
            <LoopsDirectory
              data={data}
              embedded
              onNavigate={onNavigate}
              onOpenSidebar={onOpenSidebar}
              onReload={onLoopsReload ?? onReload}
              teamId={team.id}
            />
          </Suspense>
        ) : (
          <div className="state-fill">
            <strong>{t("Loops is unavailable")}</strong>
            <span>{t("This feature is turned off for the workspace.")}</span>
          </div>
        )
      ) : (
        <TeamMembersDirectory
          data={data}
          membersPending={membersPending}
          onAdd={() => setMembersOpen(true)}
          onNavigate={onNavigate}
          onReload={onMembershipReload ?? onReload}
          onMembershipSaved={(userId, member, role) => onMembershipSaved?.(team.id, userId, member, role)}
          team={team}
        />
      )}
      {(resourceOpen || editingLink) && (
        <AddLinkDialog
          sectionId={resourceSectionId}
          link={editingLink}
          resources={resources}
          team={team}
          onClose={() => { setResourceOpen(false); setEditingLink(undefined); }}
        />
      )}
      {membersOpen && (
        <AddMembersDialog
          data={data}
          team={team}
          onClose={() => setMembersOpen(false)}
          onMembersSaved={(ids, role) => ids.forEach(id => onMembershipSaved?.(team.id, id, true, role))}
          onReconcile={onMembershipReload ?? onReload}
        />
      )}
    </main>
    </>
  );
}

function TeamShortcut({
  href,
  icon,
  label,
  onNavigate,
}: {
  href: string;
  icon: ReactNode;
  label: string;
  onNavigate: (path: string) => void;
}) {
  return (
    <a
      href={href}
      onClick={(event) => {
        event.preventDefault();
        onNavigate(href);
      }}
    >
      {icon}
      <span>{label}</span>
      <ChevronHomeIcon />
    </a>
  );
}

function SvgIcon({
  children,
  className,
  size = 16,
}: {
  children: ReactNode;
  className?: string;
  size?: number;
}) {
  return (
    <svg
      aria-hidden="true"
      className={className}
      fill="currentColor"
      focusable="false"
      height={size}
      viewBox="0 0 16 16"
      width={size}
    >
      {children}
    </svg>
  );
}

function FavoriteIcon({ filled = false }: { filled?: boolean }) {
  return (
    <SvgIcon size={14}>
      <path
        fill={filled ? "currentColor" : undefined}
        d="M10.5193 4.98997L9.46118 2.01693C9.34483 1.70806 9.1452 1.45362 8.88451 1.27433C8.62466 1.09562 8.31641 1 8.00081 1C7.68521 1 7.37696 1.09562 7.11712 1.27433C6.85642 1.45362 6.65679 1.70806 6.54528 2.00374L5.48248 4.98997L2.55536 4.98997C2.23765 4.98973 1.92683 5.08675 1.66556 5.26809C1.40342 5.45004 1.20379 5.70812 1.09414 6.00737C0.984248 6.30728 0.970192 6.63372 1.05394 6.94194C1.13753 7.2496 1.31442 7.52386 1.56019 7.7275L4.08545 9.80411L3.02371 12.9604C2.91854 13.2733 2.91647 13.6112 3.01776 13.9252C3.11884 14.2385 3.3175 14.5113 3.58464 14.7044C3.85102 14.8969 4.17178 15.0003 4.50071 14.9996C4.82872 14.9993 5.14907 14.8951 5.41483 14.702L8.00053 12.8223L10.5851 14.7014C10.8496 14.8944 11.17 14.9991 11.4991 15C11.8281 15.0009 12.1491 14.8978 12.4157 14.7054C12.6831 14.5124 12.882 14.2394 12.9833 13.926C13.0848 13.6113 13.0827 13.2731 12.9773 12.9602L11.9156 9.80207L14.444 7.72408C14.695 7.51166 14.8686 7.23684 14.9493 6.92968C15.0168 6.67352 15.0167 6.40505 14.9504 6.15011L14.9022 5.99753C14.791 5.70157 14.5918 5.44667 14.3314 5.26673C14.0718 5.08736 13.7637 4.9909 13.4479 4.98998L10.5193 4.98997ZM13.4986 6.54821C13.4962 6.55733 13.491 6.56562 13.4832 6.57224L10.7049 8.85551C10.546 8.98629 10.4307 9.16168 10.3739 9.35896C10.3168 9.55714 10.3214 9.76807 10.3875 9.96371L11.5556 13.4385C11.5586 13.4474 11.5587 13.4565 11.5559 13.4652C11.553 13.4741 11.5467 13.4827 11.5378 13.4891C11.5281 13.4961 11.5159 13.5 11.503 13.5C11.4902 13.5 11.4779 13.496 11.4683 13.4889L8.60012 11.4036C8.42554 11.2769 8.21577 11.2088 8.00055 11.2088C7.78531 11.2088 7.5755 11.2769 7.40134 11.4034L4.53289 13.4886C4.52321 13.4957 4.511 13.4996 4.49835 13.4996C4.48523 13.4997 4.47312 13.4958 4.46329 13.4887C4.45442 13.4822 4.44826 13.4738 4.4453 13.4646C4.44255 13.4561 4.4426 13.4471 4.44547 13.4386L5.61393 9.96499C5.67961 9.76981 5.68428 9.5592 5.62728 9.3612C5.57043 9.16375 5.45499 8.98835 5.29643 8.85789L2.51507 6.57069C2.50925 6.56586 2.50387 6.55753 2.50146 6.54865C2.49919 6.54032 2.49957 6.53163 2.50257 6.52343C2.50583 6.51453 2.5121 6.50643 2.52085 6.50035C2.53046 6.49368 2.54238 6.48996 2.55479 6.48997H5.8221C6.03248 6.4897 6.23685 6.42501 6.40824 6.30453C6.58053 6.18341 6.71109 6.01179 6.78158 5.81318L7.9609 2.49821C7.97668 2.50367 7.98851 2.5 8.00081 2.5C8.01311 2.5 8.02494 2.50367 8.03451 2.51025C8.04324 2.51625 8.04952 2.52427 8.05284 2.53307L9.22029 5.81379C9.29053 6.01192 9.42137 6.18383 9.59407 6.30503C9.76589 6.4256 9.97082 6.49011 10.1806 6.48997H13.4457C13.4563 6.49001 13.4686 6.49385 13.4786 6.50077C13.4962 6.5114 13.5007 6.54022 13.4986 6.54821Z"
      />
    </SvgIcon>
  );
}

function TeamMoreIcon() {
  return (
    <SvgIcon size={14}>
      <path d="M3 6.5a1.5 1.5 0 1 1 0 3 1.5 1.5 0 0 1 0-3Zm5 0a1.5 1.5 0 1 1 0 3 1.5 1.5 0 0 1 0-3Zm5 0a1.5 1.5 0 1 1 0 3 1.5 1.5 0 0 1 0-3Z" />
    </SvgIcon>
  );
}

function ResourceChevronIcon() {
  return <SvgIcon size={16}><path d="M7.00194 10.6239C6.66861 10.8183 6.25 10.5779 6.25 10.192V5.80802C6.25 5.42212 6.66861 5.18169 7.00194 5.37613L10.7596 7.56811C11.0904 7.76105 11.0904 8.23895 10.7596 8.43189L7.00194 10.6239Z"/></SvgIcon>;
}

function CopyLinkIcon() {
  return (
    <SvgIcon size={14}>
      <path d="M9.30558 10.206C9.57224 10.4726 9.59447 10.8912 9.37225 11.1831L6.84751 13.7175C5.58692 14.9781 3.54311 14.9781 2.28252 13.7175C1.02193 12.4569 1.02193 10.4131 2.28252 9.15251L4.74059 6.69443C5.0315 6.40353 5.50315 6.40353 5.79405 6.69443C6.08496 6.98534 6.08496 7.45699 5.79405 7.74789L3.33598 10.206C2.6572 10.8847 2.6572 11.9853 3.33598 12.664C4.01476 13.3428 5.11527 13.3428 5.79405 12.664L8.25212 10.206C8.54303 9.91506 9.01468 9.91506 9.30558 10.206ZM9.82982 6.17019C10.1207 6.46109 10.1207 6.93274 9.82982 7.22365L7.34921 9.70427C7.0583 9.99518 6.58665 9.99518 6.29575 9.70427C6.00484 9.41337 6.00484 8.94172 6.29575 8.65081L8.77637 6.17019C9.06727 5.87928 9.53892 5.87928 9.82982 6.17019ZM13.7175 2.2825C14.9781 3.54309 14.9781 5.5869 13.7175 6.84749L11.2594 9.30557C10.9685 9.59647 10.4969 9.59647 10.206 9.30557C9.91506 9.01466 9.91506 8.54301 10.206 8.25211L12.664 5.79403C13.3428 5.11525 13.3428 4.01474 12.664 3.33596C11.9853 2.65718 10.8847 2.65718 10.206 3.33596L7.74791 5.79403C7.457 6.08494 6.98535 6.08494 6.69445 5.79403C6.40354 5.50313 6.40354 5.03148 6.69445 4.74057L9.15252 2.2825C10.4131 1.02191 12.4569 1.02191 13.7175 2.2825Z" />
    </SvgIcon>
  );
}

function PlusIcon() {
  return (
    <SvgIcon>
      <path d="M8.75 4C8.75 3.58579 8.41421 3.25 8 3.25C7.58579 3.25 7.25 3.58579 7.25 4V7.25H4C3.58579 7.25 3.25 7.58579 3.25 8C3.25 8.41421 3.58579 8.75 4 8.75H7.25V12C7.25 12.4142 7.58579 12.75 8 12.75C8.41421 12.75 8.75 12.4142 8.75 12V8.75H12C12.4142 8.75 12.75 8.41421 12.75 8C12.75 7.58579 12.4142 7.25 12 7.25H8.75V4Z" />
    </SvgIcon>
  );
}

function AddSectionIcon() {
  return (
    <SvgIcon>
      <path fillRule="evenodd" clipRule="evenodd" d="M8 6.75C8.41421 6.75 8.75 7.08579 8.75 7.5V8.74512L9.99902 8.74414C10.4132 8.7436 10.7494 9.07899 10.75 9.49316C10.7505 9.90732 10.4151 10.2435 10.001 10.2441L8.75 10.2451V11.5C8.75 11.9142 8.41421 12.25 8 12.25C7.58579 12.25 7.25 11.9142 7.25 11.5V10.248L6.00098 10.25C5.58682 10.2505 5.25061 9.91515 5.25 9.50098C5.24946 9.08682 5.58485 8.75061 5.99902 8.75L7.25 8.74805V7.5C7.25 7.08579 7.58579 6.75 8 6.75Z" />
      <path fillRule="evenodd" clipRule="evenodd" d="M12.75 4C13.9926 4 15 5.00736 15 6.25V12.75C15 13.9926 13.9926 15 12.75 15H3.25C2.00736 15 1 13.9926 1 12.75V6.25C1 5.00736 2.00736 4 3.25 4H12.75ZM3.25 5.5C2.83579 5.5 2.5 5.83579 2.5 6.25V12.75C2.5 13.1642 2.83579 13.5 3.25 13.5H12.75C13.1642 13.5 13.5 13.1642 13.5 12.75V6.25C13.5 5.83579 13.1642 5.5 12.75 5.5H3.25Z" />
      <path fillRule="evenodd" clipRule="evenodd" d="M12.25 1C12.6642 1 13 1.33579 13 1.75C13 2.16421 12.6642 2.5 12.25 2.5H3.75C3.33579 2.5 3 2.16421 3 1.75C3 1.33579 3.33579 1 3.75 1H12.25Z" />
    </SvgIcon>
  );
}

function IssuesHomeIcon() {
  return (
    <SvgIcon>
      <path fillRule="evenodd" clipRule="evenodd" d="M13.25 5.25C14.2165 5.25 15 6.0335 15 7V11.75C15 13.5449 13.5449 15 11.75 15H6.75C5.7835 15 5 14.2165 5 13.25C5 12.8358 5.33579 12.5 5.75 12.5C6.16421 12.5 6.5 12.8358 6.5 13.25C6.5 13.3881 6.61193 13.5 6.75 13.5H11.75C12.7165 13.5 13.5 12.7165 13.5 11.75V7C13.5 6.86193 13.3881 6.75 13.25 6.75C12.8358 6.75 12.5 6.41421 12.5 6C12.5 5.58579 12.8358 5.25 13.25 5.25Z" />
      <path fillRule="evenodd" clipRule="evenodd" d="M8.1543 1.00391C9.73945 1.08421 11 2.39489 11 4V8L10.9961 8.1543C10.9184 9.68834 9.68834 10.9184 8.1543 10.9961L8 11H4L3.8457 10.9961C2.31166 10.9184 1.08163 9.68834 1.00391 8.1543L1 8V4C1 2.39489 2.26055 1.08421 3.8457 1.00391L4 1H8L8.1543 1.00391ZM4 2.5C3.17157 2.5 2.5 3.17157 2.5 4V8C2.5 8.82843 3.17157 9.5 4 9.5H8C8.82843 9.5 9.5 8.82843 9.5 8V4C9.5 3.17157 8.82843 2.5 8 2.5H4Z" />
    </SvgIcon>
  );
}

function TeamCycleIcon() {
  return (
    <SvgIcon>
      <path d="M8 1C8.41421 1 8.75 1.33579 8.75 1.75C8.75 2.16421 8.41421 2.5 8 2.5C4.96243 2.5 2.5 4.96243 2.5 8C2.5 11.0376 4.96243 13.5 8 13.5C11.0376 13.5 13.5 11.0376 13.5 8C13.5 6.23619 12.6701 4.66687 11.377 3.65918C11.0503 3.40457 10.9925 2.93313 11.2471 2.60645C11.5017 2.27972 11.9731 2.22098 12.2998 2.47559C13.9418 3.75527 15 5.75433 15 8C15 11.866 11.866 15 8 15C4.13401 15 1 11.866 1 8C1 4.13401 4.13401 1 8 1Z" />
      <path d="M6.85547 6.1123C7.07646 5.97571 7.35255 5.96305 7.58496 6.0791L10.085 7.3291C10.3391 7.45614 10.5 7.71579 10.5 8C10.5 8.28421 10.3391 8.54386 10.085 8.6709L7.58496 9.9209C7.35255 10.0369 7.07646 10.0243 6.85547 9.8877C6.63458 9.75099 6.5 9.50981 6.5 9.25V6.75C6.5 6.49019 6.63458 6.24901 6.85547 6.1123Z" />
    </SvgIcon>
  );
}

function InitiativeHomeIcon() {
  return (
    <SvgIcon>
      <path fillRule="evenodd" clipRule="evenodd" d="M7.4145 8.3381C7.68162 7.8873 8.31838 7.8873 8.5855 8.3381L11.896 13.925C12.2589 14.5374 11.6035 15.2506 10.9879 14.9132L8.10753 13.3343C8.04032 13.2975 7.95967 13.2975 7.89247 13.3343L5.0121 14.9132C4.39652 15.2506 3.74112 14.5374 4.10401 13.925L7.4145 8.3381Z" />
      <path fillRule="evenodd" clipRule="evenodd" d="M13.5 8C13.5 4.96243 11.0376 2.5 8 2.5C4.96243 2.5 2.5 4.96243 2.5 8C2.5 8.96927 2.75037 9.87822 3.18945 10.668L3.38867 10.999C3.60231 11.4033 3.4953 11.825 3.16992 12.0371C2.84468 12.249 2.41642 12.1766 2.17773 11.8809C1.43197 10.782 1 9.44952 1 8C1 4.13401 4.13401 1 8 1C11.866 1 15 4.13401 15 8C15 9.40749 14.5834 10.7198 13.8672 11.8184C13.5836 12.1766 13.1553 12.249 12.8301 12.0371C12.4831 11.8109 12.3851 11.346 12.6113 10.999L12.8105 10.668C13.2496 9.87822 13.5 8.96927 13.5 8Z" />
    </SvgIcon>
  );
}

function ChevronHomeIcon() {
  return (
    <SvgIcon size={14}>
      <path d="M5.46967 11.4697C5.17678 11.7626 5.17678 12.2374 5.46967 12.5303C5.76256 12.8232 6.23744 12.8232 6.53033 12.5303L10.5303 8.53033C10.8207 8.23999 10.8236 7.77014 10.5368 7.47624L6.63419 3.47624C6.34492 3.17976 5.87009 3.17391 5.57361 3.46318C5.27713 3.75244 5.27128 4.22728 5.56054 4.52376L8.94583 7.99351L5.46967 11.4697Z" />
    </SvgIcon>
  );
}

function NewDocumentIcon() {
  return (
    <SvgIcon>
      <path d="M8.21191 0.782654C8.78407 0.839556 9.32228 1.09224 9.73242 1.50238L13.2676 5.03754C13.728 5.49799 13.9888 6.11977 13.998 6.76996H8.75C7.7835 6.76996 7 5.98646 7 5.01996V2.26996H4.5C3.94771 2.26996 3.5 2.71767 3.5 3.26996V12.27C3.5 12.8222 3.94772 13.27 4.5 13.27H6.25C6.66421 13.27 7 13.6057 7 14.02C7 14.4342 6.66421 14.77 6.25 14.77H4.5C3.11929 14.77 2 13.6507 2 12.27V3.26996C2 1.88925 3.11929 0.769958 4.5 0.769958H7.96484L8.21191 0.782654ZM8.5 5.01996C8.5 5.15803 8.61193 5.26996 8.75 5.26996H11.3789L8.67188 2.56293C8.61953 2.51058 8.56157 2.46525 8.5 2.42621V5.01996Z" />
      <path fillRule="evenodd" clipRule="evenodd" d="M11.5 7.76996C11.9142 7.76996 12.25 8.10575 12.25 8.51996V10.52H14.25C14.6642 10.52 15 10.8558 15 11.27C15 11.6842 14.6642 12.02 14.25 12.02H12.25V14.02C12.25 14.4342 11.9142 14.77 11.5 14.77C11.0858 14.77 10.75 14.4342 10.75 14.02V12.02H8.75C8.33579 12.02 8 11.6842 8 11.27C8 10.8558 8.33579 10.52 8.75 10.52H10.75V8.51996C10.75 8.10575 11.0858 7.76996 11.5 7.76996Z" />
    </SvgIcon>
  );
}

function PageIcon() {
  return (
    <SvgIcon>
      <use href="#Page" />
    </SvgIcon>
  );
}

function NewLinkIcon() {
  return (
    <SvgIcon>
      <path fillRule="evenodd" clipRule="evenodd" d="M11.5001 7.99998C11.9143 7.99998 12.2501 8.33577 12.2501 8.74998V10.75H14.2501C14.6643 10.75 15.0001 11.0858 15.0001 11.5C15.0001 11.9142 14.6643 12.25 14.2501 12.25H12.2501V14.25C12.2501 14.6642 11.9143 15 11.5001 15C11.0859 15 10.7501 14.6642 10.7501 14.25V12.25H8.7501C8.33589 12.25 8.0001 11.9142 8.0001 11.5C8.0001 11.0858 8.33589 10.75 8.7501 10.75H10.7501V8.74998C10.7501 8.33577 11.0859 7.99998 11.5001 7.99998Z" />
      <path fillRule="evenodd" clipRule="evenodd" d="M4.44444 6.44432C4.73727 6.15149 5.21208 6.15162 5.50499 6.44432C5.79788 6.73721 5.79788 7.21197 5.50499 7.50486L3.00499 10.0049C2.33146 10.6784 2.33158 11.7707 3.00499 12.4443C3.67859 13.1179 4.77083 13.1179 5.44444 12.4443L5.69444 12.1943C5.98727 11.9015 6.46208 11.9016 6.75499 12.1943C7.04788 12.4872 7.04788 12.962 6.75499 13.2549L6.50499 13.5049C5.24559 14.7642 3.20383 14.7643 1.94444 13.5049C0.685249 12.2455 0.685125 10.2036 1.94444 8.94432L4.44444 6.44432Z" />
      <path fillRule="evenodd" clipRule="evenodd" d="M8.94444 1.94432C10.2038 0.685084 12.2456 0.685045 13.505 1.94432C14.7643 3.20367 14.7642 5.24546 13.505 6.50486L13.255 6.75486C12.9621 7.04776 12.4873 7.04776 12.1944 6.75486C11.9016 6.46197 11.9016 5.98719 12.1944 5.69432L12.4444 5.44432C13.1179 4.7707 13.118 3.67843 12.4444 3.00486C11.7709 2.33138 10.6786 2.33142 10.005 3.00486L7.50499 5.50486C7.21209 5.79776 6.73733 5.79776 6.44444 5.50486C6.15162 5.21197 6.15157 4.73719 6.44444 4.44432L8.94444 1.94432Z" />
    </SvgIcon>
  );
}

function CloseIcon() {
  return (
    <SvgIcon size={14}>
      <path d="M3.46967 3.46967C3.76256 3.17678 4.23744 3.17678 4.53033 3.46967L8 6.93934L11.4697 3.46967C11.7626 3.17678 12.2374 3.17678 12.5303 3.46967C12.8232 3.76256 12.8232 4.23744 12.5303 4.53033L9.06066 8L12.5303 11.4697C12.8232 11.7626 12.8232 12.2374 12.5303 12.5303C12.2374 12.8232 11.7626 12.8232 11.4697 12.5303L8 9.06066L4.53033 12.5303C4.23744 12.8232 3.76256 12.8232 3.46967 12.5303C3.17678 12.2374 3.17678 11.7626 3.46967 11.4697L6.93934 8L3.46967 4.53033C3.17678 4.23744 3.17678 3.76256 3.46967 3.46967Z" />
    </SvgIcon>
  );
}

function SelectChevronIcon() {
  return (
    <SvgIcon size={10}>
      <path d="M3.46967 5.46967C3.76256 5.17678 4.23744 5.17678 4.53033 5.46967L8 8.93934L11.4697 5.46967C11.7626 5.17678 12.2374 5.17678 12.5303 5.46967C12.8232 5.76256 12.8232 6.23744 12.5303 6.53033L8.53033 10.5303C8.23744 10.8232 7.76256 10.8232 7.46967 10.5303L3.46967 6.53033C3.17678 6.23744 3.17678 5.76256 3.46967 5.46967Z" />
    </SvgIcon>
  );
}

function ResourceSection({
  documents, resources, collapsed, onToggle, onNew, onLink, onEditLink,
  data,
  items,
  onNavigate,
  onReload,
  onReloadWorkspace,
  sections,
  section,
  team,
}: {
  documents: FlowDocument[];
  resources: TeamPinnedResource[];
  collapsed: boolean;
  onToggle: (all: boolean) => void;
  onNew: () => void;
  onLink: () => void;
  onEditLink: (item: TeamPinnedResource) => void;
  data: BootstrapData;
  items: TeamPinnedResource[];
  onNavigate: (path: string) => void;
  /** Refetches this team's resources (after a document action that can unpin, such as Delete). */
  onReload: () => Promise<void>;
  /** Refreshes workspace metadata (documents) after a document action. */
  onReloadWorkspace: () => Promise<void>;
  sections: TeamResourceSection[];
  section?: TeamResourceSection;
  team: Team;
}) {
  const [editing, setEditing] = useState(false),
    [name, setName] = useState(section?.name ?? "");
  const [menuOpen, setMenuOpen] = useState(false);
  const { t } = useI18n();
  // Pinned state comes from the team resources endpoint, which can be fresher than the bootstrap data.
  const actionData = useMemo<BootstrapData>(() => ({
    ...data,
    teamPinnedResources: [...(data.teamPinnedResources ?? []).filter(item => item.teamId !== team.id), ...resources.map(item => ({ ...item, teamId: team.id }))],
  }), [data, resources, team.id]);
  const documentCtx = useMemo<DocumentActionContext>(() => ({
    data: actionData,
    reload: async () => { await Promise.all([onReloadWorkspace(), onReload()]); },
    navigate: onNavigate,
    t,
  }), [actionData, onNavigate, onReload, onReloadWorkspace, t]);
  const saving = useRef(false), cancelled = useRef(false);
  const beginRename = () => { cancelled.current = false; setName(section?.name ?? ''); setEditing(true); };
  const save = async () => {
    if (!section || saving.current || cancelled.current) return;
    if (!name.trim() || name.trim() === section.name) { setEditing(false); return; }
    saving.current = true;
    setEditing(false);
    try { await updateSection(team.id, section, { name: name.trim() }); }
    catch (error) { toast.error(error instanceof Error ? error.message : t('Could not rename section')); }
    finally { saving.current = false; }
  };
  const remove = async () => {
    if (!section) return;
    if (items.length && !await confirmAction(`Delete "${section.name}"?`, { description: t('Resources in this section will stay pinned to the page.'), confirmLabel: t('Delete section'), danger: true })) return;
    try { await deleteSection(team.id, section, resources); }
    catch (error) { toast.error(error instanceof Error ? error.message : t('Could not delete section')); }
  };
  const fail = (fallback: string) => (error: unknown) => toast.error(error instanceof Error ? error.message : t(fallback));
  return (
    <div className={`team-resource-section${section ? ' is-named' : ''}`} id={section ? `section-${section.id}` : undefined}
      onDragOver={event => { if (event.dataTransfer.types.some(type => type === 'application/x-flow-team-resource' || type === 'application/x-flow-team-section')) { event.preventDefault(); event.dataTransfer.dropEffect = 'move'; } }}
      onDrop={event => {
        const resourceId = event.dataTransfer.getData('application/x-flow-team-resource');
        const sectionId = event.dataTransfer.getData('application/x-flow-team-section');
        const dragged = resourceId ? resources.find(resource => resource.id === resourceId) : undefined;
        if (dragged) {
          event.preventDefault(); event.stopPropagation();
          void updateResource(team.id, dragged, { sectionId: section?.id ?? '', position: Math.max(-1, ...items.map(item => item.position)) + 1 }).catch(fail('Could not move resource'));
        } else if (section && sectionId !== section.id && sections.some(item => item.id === sectionId)) {
          event.preventDefault(); event.stopPropagation();
          const ordered = sections.filter(item => item.id !== sectionId).sort((a, b) => a.position - b.position);
          const after = event.clientY > event.currentTarget.getBoundingClientRect().top + event.currentTarget.clientHeight / 2;
          const index = ordered.findIndex(item => item.id === section.id) + (after ? 1 : 0);
          const before = ordered[index - 1]?.position, next = ordered[index]?.position;
          const position = before === undefined ? (next ?? 0) - 1 : next === undefined ? before + 1 : (before + next) / 2;
          const moved = sections.find(item => item.id === sectionId)!;
          void updateSection(team.id, moved, { position }).catch(fail('Could not move section'));
        }
      }}>
      {section && (
        <header draggable={!editing} onDragStart={event => { event.dataTransfer.setData('application/x-flow-team-section', section.id); event.dataTransfer.effectAllowed = 'move'; }} onContextMenu={event => { event.preventDefault(); setMenuOpen(true); }}>
          {editing ? (
            <input
              autoFocus
              aria-label={t('Rename section')}
              value={name}
              onChange={(event) => setName(event.target.value)}
              onKeyDown={(event) => {
                if (event.nativeEvent.isComposing) return;
                if (event.key === "Enter") { event.preventDefault(); void save(); }
                if (event.key === "Escape") { cancelled.current = true; setEditing(false); }
              }}
              onBlur={() => void save()}
            />
          ) : (
            <span className="team-resource-section-name" data-i18n-ignore onDoubleClick={beginRename}>{section.name}</span>
          )}
          <button className="team-resource-collapse" aria-label={t(collapsed ? 'Expand section' : 'Collapse section')} aria-expanded={!collapsed} onClick={event => onToggle(event.altKey)}><ResourceChevronIcon/></button>
          <span className="team-resource-section-rule"/>
          <DropdownMenu.Root open={menuOpen} onOpenChange={setMenuOpen}>
            <DropdownMenu.Trigger asChild>
              <button aria-label={`Open menu ${section.name}`}>
                <TeamMoreIcon />
              </button>
            </DropdownMenu.Trigger>
            <DropdownMenu.Portal>
              <DropdownMenu.Content data-flow-motion="floating" className="team-home-menu team-section-menu" align="end" sideOffset={4} onCloseAutoFocus={event => event.preventDefault()}>
                <ResourceCommandMenu nested documents={documents} resources={resources} sectionId={section.id} team={team} onNew={onNew} onLink={onLink}/>
                <DropdownMenu.Item onSelect={() => { void navigator.clipboard.writeText(`${location.origin}/${data.workspace.urlKey}/team/${team.key}/overview#section-${section.id}`).then(() => toast.success(t('Link copied'))).catch(() => toast.error(t('Could not copy link'))); }}><CopyLinkIcon/><span>{t('Copy link')}</span></DropdownMenu.Item>
                <DropdownMenu.Item onSelect={() => { setMenuOpen(false); setTimeout(beginRename, 100); }}>
                  <Pencil/><span>{t('Rename…')}</span>
                </DropdownMenu.Item>
                <DropdownMenu.Separator />
                <DropdownMenu.Item
                  className="danger"
                  onSelect={() => void remove()}
                >
                  <Trash2 />
                  <span>{t(items.length ? 'Delete…' : 'Delete')}</span>
                </DropdownMenu.Item>
              </DropdownMenu.Content>
            </DropdownMenu.Portal>
          </DropdownMenu.Root>
        </header>
      )}
      <AnimatedCollapse open={!collapsed}>
      {section && !items.length && <ResourceCommandMenu documents={documents} resources={resources} sectionId={section.id} team={team} onNew={onNew} onLink={onLink} empty/>}
      {items.length > 0 && <div className="team-resource-rows">
        {items.map(item => <ResourceRow key={item.id} ctx={documentCtx} data={data} item={item} onEditLink={onEditLink} onNavigate={onNavigate} team={team}/>)}
      </div>}
      </AnimatedCollapse>
    </div>
  );
}

/**
 * A pinned document or link: a 40px link row (hover fill, no inline menu).
 * Right-click opens the document menu, or Copy link · Unpin · Edit · Delete
 * for links.
 */
function ResourceRow({ ctx, data, item, onEditLink, onNavigate, team }: {
  ctx: DocumentActionContext;
  data: BootstrapData;
  item: TeamPinnedResource;
  onEditLink: (item: TeamPinnedResource) => void;
  onNavigate: (path: string) => void;
  team: Team;
}) {
  const { t } = useI18n();
  const document = item.resourceType === "document" ? data.documents.find(value => value.id === item.resourceId) : undefined;
  // Documents show their live title (a renamed or untitled document never keeps a stale pinned title).
  const title = item.resourceType === "document"
    ? (document ? documentDisplayTitle(document, t) : resourceDisplayTitle({ type: item.resourceType, title: item.title, url: item.url ?? '' }) || t("Untitled"))
    : resourceDisplayTitle({ type: item.resourceType, title: item.title, url: item.url ?? '' });
  const href = document ? documentPath(data.workspace.urlKey, document) : item.url || undefined;
  const external = !document && Boolean(item.url);
  const projectLink = item.resourceType === 'link' && item.id.startsWith('project-link:');
  const unpin = () => void unpinResource(team.id, item)
    .then(() => toast.success(t('Unpinned from team overview')))
    .catch((error: unknown) => toast.error(error instanceof Error ? error.message : t('Could not remove resource')));
  const row = (
    <a
      className="team-resource-row"
      data-flow-menu-row
      draggable={!projectLink}
      href={href}
      rel={external ? "noreferrer" : undefined}
      target={external ? "_blank" : undefined}
      onDragStart={projectLink ? undefined : event => { event.stopPropagation(); event.dataTransfer.setData('application/x-flow-team-resource', item.id); event.dataTransfer.effectAllowed = 'move'; }}
      onClick={event => {
        if (!document || event.button !== 0 || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
        event.preventDefault();
        onNavigate(href!);
      }}
    >
      <span className="team-resource-icon" data-kind={document ? 'document' : item.resourceType}>{document ? <DocumentGlyph document={document} /> : item.resourceType === "document" ? <FileText /> : <Link2 />}</span>
      <span className="team-resource-title" data-i18n-ignore>{title}</span>
      {external && <ArrowUpRight aria-hidden="true" className="team-resource-external" />}
    </a>
  );
  if (document) return <DocumentRowMenu ctx={ctx} document={document} team={team} variant="overview">{row}</DocumentRowMenu>;
  return (
    <FlowContextMenuRoot>
      <FlowContextMenuTrigger asChild>{row}</FlowContextMenuTrigger>
      <FlowContextMenuPortal>
        <FlowMenuContent label={t('Link actions')}>
          {item.url && <FlowMenuItem icon={<IssueActionGlyph label="Copy URL" fallback={null}/>} label="Copy link" onSelect={() => void navigator.clipboard.writeText(item.url!).then(() => toast.success(t('Link copied'))).catch(() => toast.error(t('Could not copy link')))}/>}
          {!projectLink && <>
            <FlowMenuItem icon={<IssueActionGlyph label="Pin to team" fallback={null}/>} label="Unpin" onSelect={unpin}/>
            {item.resourceType === "link" && <FlowMenuItem icon={<IssueActionGlyph label="Rename…" fallback={null}/>} label="Edit" onSelect={() => { setTimeout(() => onEditLink(item), 0); }}/>}
            <FlowMenuItem icon={<FlowGlyph name="delete"/>} label="Delete" onSelect={unpin}/>
          </>}
        </FlowMenuContent>
      </FlowContextMenuPortal>
    </FlowContextMenuRoot>
  );
}

function ResourceCommandMenu({
  documents, onLink, onNew, resources, team, sectionId, nested = false, empty = false,
}: {
  documents: FlowDocument[];
  onLink: () => void;
  onNew: () => void;
  resources: TeamPinnedResource[];
  team: Team;
  sectionId?: string;
  nested?: boolean;
  empty?: boolean;
}) {
  const { t } = useI18n();
  const now = useCurrentTime();
  const [query, setQuery] = useState('');
  const visible = [...new Map(documents.filter(document => !document.archivedAt && document.title.toLocaleLowerCase().includes(query.trim().toLocaleLowerCase())).map(document => [document.id, document])).values()].sort((a, b) => b.createdAt.localeCompare(a.createdAt));
  const groups = new Map<string, FlowDocument[]>();
  for (const document of visible) {
    const date = new Date(document.createdAt);
    const label = !Number.isFinite(date.getTime()) ? 'Earlier' : isToday(date) ? 'Today' : isYesterday(date) ? 'Yesterday' : isThisWeek(date) ? 'This week' : isSameWeek(date, subWeeks(now, 1)) ? 'Last week' : isThisMonth(date) ? 'This month' : isSameMonth(date, subMonths(now, 1)) ? 'Last month' : format(date, 'MMMM yyyy');
    const group = groups.get(label) ?? []; group.push(document); groups.set(label, group);
  }
  const pinned = (document: FlowDocument) => resources.find(item => item.resourceType === 'document' && item.resourceId === document.id);
  const selected = (document: FlowDocument) => { const item = pinned(document); return Boolean(item && (!sectionId || item.sectionId === sectionId)); };
  // The checkbox and the row update at once; the request saves in the background.
  const toggle = (document: FlowDocument) => {
    const item = pinned(document);
    const write = item && selected(document) ? unpinResource(team.id, item)
      : item ? updateResource(team.id, item, { sectionId: sectionId ?? '' })
        : pinResource(team.id, resources, { resourceType: 'document', resourceId: document.id, title: document.title || t('Untitled'), sectionId: sectionId ?? '' });
    write.catch((error: unknown) => toast.error(error instanceof Error ? error.message : t('Could not update resource')));
  };
  const content = <>
    <DropdownMenu.Item onSelect={onNew}><NewDocumentIcon/><span>{t('New document')}</span></DropdownMenu.Item>
    <DropdownMenu.Sub onOpenChange={open => { if (!open) setQuery(''); }}>
      <DropdownMenu.SubTrigger><PageIcon/><span>{t('Existing documents')}</span><ResourceChevronIcon/></DropdownMenu.SubTrigger>
      <DropdownMenu.Portal>
        <DropdownMenu.SubContent data-flow-motion="floating" collisionPadding={8} alignOffset={-6} className="team-resource-command-menu team-resource-existing-menu" sideOffset={-2}>
          <label className="team-resource-existing-search"><input aria-label={t('Search documents…')} autoFocus placeholder={t('Search documents…')} value={query} onChange={event => setQuery(event.target.value)} onKeyDown={event => { if (event.key.length === 1) event.stopPropagation(); }}/><Search/></label>
          <div className="team-resource-existing-list">
            {[...groups].map(([label, items]) => <DropdownMenu.Group key={label}>
              <DropdownMenu.Label className="team-resource-date-group">{t(label)}</DropdownMenu.Label>
              {items.map(document => <DropdownMenu.CheckboxItem checked={selected(document)} key={document.id} onSelect={event => { event.preventDefault(); toggle(document); }}>
                <span className="team-resource-checkbox">{selected(document) && <Check/>}</span><DocumentGlyph document={document}/><span data-i18n-ignore>{documentDisplayTitle(document, t)}</span>
              </DropdownMenu.CheckboxItem>)}
            </DropdownMenu.Group>)}
            {!visible.length && <p>{t('No matching documents')}</p>}
          </div>
        </DropdownMenu.SubContent>
      </DropdownMenu.Portal>
    </DropdownMenu.Sub>
    <DropdownMenu.Separator/>
    <DropdownMenu.Item onSelect={onLink}><NewLinkIcon/><span>{t('New link…')}</span></DropdownMenu.Item>
  </>;
  if (nested) return <DropdownMenu.Sub>
    <DropdownMenu.SubTrigger><Pin/><span>{t('Add resources')}</span><ResourceChevronIcon/></DropdownMenu.SubTrigger>
    <DropdownMenu.Portal><DropdownMenu.SubContent data-flow-motion="floating" collisionPadding={8} className="team-resource-command-menu" sideOffset={-2} alignOffset={-6}>{content}</DropdownMenu.SubContent></DropdownMenu.Portal>
  </DropdownMenu.Sub>;
  return <DropdownMenu.Root onOpenChange={open => { if (!open) setQuery(''); }}>
    <DropdownMenu.Trigger asChild><button aria-label={t('Add resources')} className={empty ? 'team-resource-empty-add' : 'team-resource-command'} title={t('Add resources')}><PlusIcon/>{empty && <span>{t('Add resources')}</span>}</button></DropdownMenu.Trigger>
    <DropdownMenu.Portal><DropdownMenu.Content data-flow-motion="floating" align={empty ? 'start' : 'end'} className="team-resource-command-menu" sideOffset={4}>{content}</DropdownMenu.Content></DropdownMenu.Portal>
  </DropdownMenu.Root>;
}

/** Adds a link to the team's resources, or edits `link`. Closes at once; the row saves in the background. */
function AddLinkDialog({
  team,
  link,
  resources,
  sectionId = '',
  onClose,
}: {
  team: Team;
  link?: TeamPinnedResource;
  resources: TeamPinnedResource[];
  sectionId?: string;
  onClose: () => void;
}) {
  const { t } = useI18n();
  const [url, setUrl] = useState(link?.url ?? "");
  const [title, setTitle] = useState(link && link.title !== resourceLinkName(link.url ?? '') ? link.title : "");
  const save = () => {
    const normalized = url.trim();
    if (!/^https?:\/\//i.test(normalized)) {
      toast.error(t("Enter a valid URL"));
      return;
    }
    const name = title.trim() || resourceLinkName(normalized);
    const write = link
      ? updateResource(team.id, link, { url: normalized, title: name })
      : pinResource(team.id, resources, { sectionId, resourceType: "link", title: name, url: normalized });
    write.catch((error: unknown) => toast.error(error instanceof Error ? error.message : t("Could not add resource")));
    onClose();
  };
  return (
    <Dialog.Root open onOpenChange={(open) => !open && onClose()}>
      <Dialog.Portal>
        <Dialog.Overlay data-flow-motion="backdrop" className="team-home-overlay" />
        <Dialog.Content data-flow-motion="dialog"
          aria-describedby={undefined}
          className="team-link-dialog"
        >
          <Dialog.Title>
            <CopyLinkIcon />
            {t(link ? "Edit link" : "Add link to team")}
          </Dialog.Title>
          <label>
            <span>URL</span>
            <input
              autoFocus
              aria-label="URL"
              placeholder="https://…"
              type="url"
              value={url}
              onChange={(event) => setUrl(event.target.value)}
            />
          </label>
          <label>
            <span>
              {t("Title")} <small>({t("optional")})</small>
            </span>
            <input
              aria-label={`${t("Title")} (${t("optional")})`}
              value={title}
              onChange={(event) => setTitle(event.target.value)}
            />
          </label>
          <footer>
            <button onClick={onClose}>{t("Cancel")}</button>
            <button
              className="primary"
              onClick={save}
            >
              {t(link ? "Save" : "Add link")}
            </button>
          </footer>
        </Dialog.Content>
      </Dialog.Portal>
    </Dialog.Root>
  );
}

function NewSectionRow({
  onCancel,
  onSave,
}: {
  onCancel: () => void;
  onSave: (name: string) => Promise<void>;
}) {
  const { t } = useI18n();
  const [name, setName] = useState("");
  const [saving, setSaving] = useState(false);
  const cancelled = useRef(false), pending = useRef(false);
  const save = async () => {
    if (pending.current || cancelled.current) return;
    if (!name.trim()) { onCancel(); return; }
    pending.current = true;
    setSaving(true);
    try {
      await onSave(name.trim());
    } catch (error) {
      pending.current = false;
      setSaving(false);
      toast.error(
        error instanceof Error ? error.message : t("Could not add section"),
      );
    }
  };
  return (
    <div className="team-new-section-row">
      <input
        autoFocus
        aria-label={t("Section name")}
        disabled={saving}
        maxLength={80}
        placeholder={t("Section name")}
        value={name}
        onBlur={() => void save()}
        onChange={(event) => setName(event.target.value)}
        onKeyDown={(event) => {
          if (event.nativeEvent.isComposing) return;
          if (event.key === "Enter") { event.preventDefault(); void save(); }
          if (event.key === "Escape") { cancelled.current = true; onCancel(); }
        }}
      />
      <span aria-hidden="true"><ResourceChevronIcon/></span>
      <i />
    </div>
  );
}

function AddMembersDialog({
  data,
  team,
  onClose,
  onMembersSaved,
  onReconcile,
}: {
  data: BootstrapData;
  team: Team;
  onClose: () => void;
  onMembersSaved: (ids: string[], role: TeamRole) => void;
  onReconcile: () => Promise<void>;
}) {
  const { t } = useI18n();
  const [query, setQuery] = useState("");
  const [selected, setSelected] = useState<string[]>([]);
  const [role, setRole] = useState<"owner" | "member">("member");
  const [saving, setSaving] = useState(false);
  const canAssignOwner = viewerOwnsTeam(data, team.id);
  const workspaceMemberById = useMemo(() => new Map((data.members ?? []).map(member => [member.user.id, member])), [data.members]);
  const memberIds = new Set(
    data.teamMembers
      .filter((membership) => membership.teamId === team.id)
      .map((membership) => membership.userId),
  );
  const candidates = data.users.filter(
    (user) => {
      if (memberIds.has(user.id)) return false;
      const value = query.trim().toLocaleLowerCase();
      const workspaceMember = workspaceMemberById.get(user.id);
      if (!workspaceMember || workspaceMember.status !== "active") return false;
      return !value || [user.displayName, user.name, user.userId, user.email, user.id].some(field => field?.toLocaleLowerCase().includes(value));
    },
  );
  const save = async () => {
    if (!selected.length || saving) return;
    setSaving(true);
    const session = currentWriteSession();
    const saved: string[] = [];
    const failed: string[] = [];
    let firstError: unknown;
    for (let offset = 0; offset < selected.length; offset += 5) {
      const batch = selected.slice(offset, offset + 5);
      const results = await Promise.allSettled(batch.map(userId => setTeamMembership(data.workspace.urlKey, team.id, userId, true, role)));
      if (session.aborted) { setSaving(false); return; }
      results.forEach((result, index) => {
        if (result.status === 'fulfilled') saved.push(batch[index]);
        else { failed.push(batch[index]); firstError ??= result.reason; }
      });
    }
    if (saved.length) {
      onMembersSaved(saved, role);
      refreshAfterConfirmedWrite(onReconcile);
    }
    if (!failed.length) { onClose(); return; }
    setSelected(failed);
    setSaving(false);
    toast.error(firstError instanceof Error ? firstError.message : t("Could not add members"));
  };
  return (
    <Dialog.Root open onOpenChange={(open) => !open && onClose()}>
      <Dialog.Portal>
        <Dialog.Overlay data-flow-motion="backdrop" className="team-home-overlay" />
        <Dialog.Content data-flow-motion="dialog"
          aria-describedby={undefined}
          className="team-members-dialog"
        >
          <Dialog.Title>
            {t("Add members to")} <span data-i18n-ignore>{team.name}</span>
          </Dialog.Title>
          <Dialog.Close
            aria-label={t("Close modal dialog")}
            className="team-members-close"
          >
            <CloseIcon />
          </Dialog.Close>
          <DropdownMenu.Root onOpenChange={(open) => !open && setQuery("")}>
            <DropdownMenu.Trigger asChild>
              <button
                aria-label={t("Select members")}
                className="team-members-select"
              >
                <span>
                  {selected.length
                    ? t(`${selected.length} selected members`)
                    : t("Select members…")}
                </span>
                <SelectChevronIcon />
              </button>
            </DropdownMenu.Trigger>
            <DropdownMenu.Portal>
              <DropdownMenu.Content data-flow-motion="floating"
                align="start"
                className="team-members-picker"
                sideOffset={4}
              >
                <label>
                  <input
                    aria-label={t("Search members…")}
                    autoFocus
                    placeholder={t("Search members…")}
                    value={query}
                    onChange={(event) => setQuery(event.target.value)}
                    onKeyDown={(event) => event.stopPropagation()}
                  />
                  <Search />
                </label>
                <div>
                  {candidates.map((user) => {
                    const checked = selected.includes(user.id);
                    return (
                      <DropdownMenu.CheckboxItem
                        aria-label={user.displayName}
                        checked={checked}
                        key={user.id}
                        onSelect={(event) => {
                          event.preventDefault();
                          setSelected((current) =>
                            checked
                              ? current.filter((id) => id !== user.id)
                              : [...current, user.id],
                          );
                        }}
                      >
                        <span className="team-resource-checkbox">
                          {checked && <Check />}
                        </span>
                        <UserAvatar
                          avatarUrl={user.avatarUrl}
                          userId={user.id}
                          name={user.displayName}
                        />
                        <span className="team-members-candidate-copy"><strong data-i18n-ignore>{user.displayName}</strong><small data-i18n-ignore>{personUsername(user)}{user.email ? ` · ${user.email}` : ""}</small></span>
                        <small className="team-members-candidate-role">{t(workspaceMemberById.get(user.id)?.role === "admin" ? "Workspace admin" : "Member")}</small>
                      </DropdownMenu.CheckboxItem>
                    );
                  })}
                  {!candidates.length && <p>{t("No members available")}</p>}
                </div>
              </DropdownMenu.Content>
            </DropdownMenu.Portal>
          </DropdownMenu.Root>
          {canAssignOwner && <div aria-label={t("Team role")} className="team-members-role-choice" role="group">
            <span>{t("Team role")}</span>
            <div><button aria-pressed={role === "member"} onClick={() => setRole("member")} type="button">{t("Team member")}</button><button aria-pressed={role === "owner"} onClick={() => setRole("owner")} type="button">{t("Team owner")}</button></div>
          </div>}
          <footer>
            <button onClick={onClose}>{t("Cancel")}</button>
            <button
              className="primary"
              disabled={!selected.length || saving}
              onClick={() => void save()}
            >
              {t("Add members")}
            </button>
          </footer>
        </Dialog.Content>
      </Dialog.Portal>
    </Dialog.Root>
  );
}

type TeamMemberVisibility = { owners: boolean; members: boolean; guests: boolean; applications: boolean; invited: boolean };
type TeamMemberColumn = "email" | "role" | "subteams";
type TeamMemberOrdering = "name" | "email" | "role";
type TeamMemberDirectoryEntry = {
  membership: BootstrapData["teamMembers"][number];
  user: BootstrapData["users"][number];
  workspaceMember?: BootstrapData["members"][number];
  invitation?: BootstrapData["invitations"][number];
};

/**
 * The project-list bootstrap projection clears `members` and trims `teamMembers`
 * to only the viewer for sidebar navigation. A full workspace bootstrap always
 * includes at least the viewer in `members`.
 */
function isPartialMemberRoster(data: BootstrapData): boolean {
  return Boolean(data.viewer?.id) &&
    (data.members?.length ?? 0) === 0 &&
    data.teamMembers.every((membership) => membership.userId === data.viewer.id);
}

function TeamMembersDirectory({
  data,
  membersPending = false,
  onAdd,
  onNavigate,
  onReload,
  onMembershipSaved,
  team,
}: {
  data: BootstrapData;
  membersPending?: boolean;
  onAdd: () => void;
  onNavigate: (path: string) => void;
  onReload: () => Promise<void>;
  onMembershipSaved?: (userId: string, member: boolean, role: TeamRole) => void;
  team: Team;
}) {
  const { t } = useI18n();
  const partialRoster = isPartialMemberRoster(data);
  const refreshScope = `${data.workspace.urlKey}:${data.viewer.id}`;
  const onReloadRef = useRef(onReload);
  useLayoutEffect(() => {
    onReloadRef.current = onReload;
  }, [onReload]);
  const attemptedRefreshScope = useRef("");
  const [refreshState, setRefreshState] = useState<{ scope: string; status: "loading" | "settled" }>({ scope: "", status: "settled" });
  useEffect(() => {
    if (!partialRoster || membersPending) {
      if (!partialRoster && attemptedRefreshScope.current === refreshScope) {
        attemptedRefreshScope.current = "";
      }
      return;
    }
    if (attemptedRefreshScope.current === refreshScope) return;
    attemptedRefreshScope.current = refreshScope;
    let cancelled = false;
    setRefreshState({ scope: refreshScope, status: "loading" });
    void Promise.resolve(onReloadRef.current())
      .catch(() => undefined)
      .finally(() => {
        if (cancelled) return;
        setRefreshState((current) =>
          current.scope === refreshScope ? { scope: refreshScope, status: "settled" } : current,
        );
      });
    return () => {
      cancelled = true;
    };
  }, [membersPending, partialRoster, refreshScope]);
  const rosterLoading = Boolean(membersPending) || (partialRoster && !(refreshState.scope === refreshScope && refreshState.status === "settled"));
  const initialDisplay = useMemo(() => readTeamMemberDirectoryState(team.id), [team.id]);
  const [ordering, setOrdering] = useState<TeamMemberOrdering>(initialDisplay.ordering);
  const [descending, setDescending] = useState(initialDisplay.descending);
  const [columns, setColumns] = useState<Set<TeamMemberColumn>>(() => initialDisplay.columns);
  const [visibility, setVisibility] = useState<TeamMemberVisibility>(initialDisplay.visibility);
  const [busyUserId, setBusyUserId] = useState("");
  const directoryRef = useRef<HTMLElement>(null);
  const canManage = canManageTeamSettings(data, team.id, "members");
  const canChangeOwners = viewerOwnsTeam(data, team.id);
  const hierarchy = useMemo(() => teamHierarchy(data.teams, data.teamSettings, data.teamParents), [data.teamParents, data.teamSettings, data.teams]);
  const descendantIds = useMemo(() => new Set([...hierarchy.subtree(team.id)].filter(id => id !== team.id)), [hierarchy, team.id]);
  const hasSubteams = descendantIds.size > 0;
  const userById = useMemo(() => new Map(data.users.map(user => [user.id, user])), [data.users]);
  const workspaceMemberById = useMemo(() => new Map((data.members ?? []).map(member => [member.user.id, member])), [data.members]);
  const subteamCountByUser = useMemo(() => {
    const teamsByUser = new Map<string, Set<string>>();
    data.teamMembers.forEach(member => { if (descendantIds.has(member.teamId)) { const teams = teamsByUser.get(member.userId) ?? new Set<string>(); teams.add(member.teamId); teamsByUser.set(member.userId, teams); } });
    return new Map([...teamsByUser].map(([userId, teams]) => [userId, teams.size]));
  }, [data.teamMembers, descendantIds]);
  const allMembers = data.teamMembers
    .filter((membership) => membership.teamId === team.id)
    .flatMap<TeamMemberDirectoryEntry>((membership) => {
      const user = userById.get(membership.userId);
      const workspaceMember = workspaceMemberById.get(membership.userId);
      return user ? [{ membership, user, workspaceMember }] : [];
    });
  const invitedMembers: TeamMemberDirectoryEntry[] = (data.invitations ?? []).filter(invitation => visibility.invited && invitation.status === "pending" && invitation.teamIds.includes(team.id)).map(invitation => {
    const user = { id: `invited:${invitation.id}`, name: invitation.email, displayName: invitation.email, email: invitation.email, active: false, emailVerified: false };
    return { invitation, membership: { teamId: team.id, userId: user.id, role: "member", joinedAt: invitation.createdAt }, user, workspaceMember: { user, role: invitation.role, status: "suspended", joinedAt: invitation.createdAt } };
  });
  const members = [...allMembers.filter(entry => {
      const workspaceRole = entry.workspaceMember?.role;
      if (entry.user.app || workspaceRole === "app") return visibility.applications;
      if (entry.membership.role === "owner" || workspaceRole === "owner" || workspaceRole === "admin") return visibility.owners;
      return workspaceRole === "guest" ? visibility.guests : visibility.members;
    }), ...invitedMembers]
    .sort((left, right) => {
      const leftValue = ordering === "name" ? left.user.displayName : ordering === "email" ? left.user.email : String(teamMemberRoleRank(left));
      const rightValue = ordering === "name" ? right.user.displayName : ordering === "email" ? right.user.email : String(teamMemberRoleRank(right));
      const result = leftValue.localeCompare(rightValue, undefined, { numeric: true, sensitivity: "base" }) || left.user.displayName.localeCompare(right.user.displayName, undefined, { sensitivity: "base" });
      return descending ? -result : result;
    });
  const ownerCount = data.teamMembers.filter((membership) => membership.teamId === team.id && membership.role === "owner").length;
  const leaveReason = teamLeaveDisabledReason(data, team);
  const gridStyle = { gridTemplateColumns: `minmax(260px,1fr) ${columns.has("email") ? "minmax(190px,220px) " : ""}${columns.has("role") ? "150px " : ""}${hasSubteams && columns.has("subteams") ? "82px " : ""}28px` } as CSSProperties;
  useEffect(() => persistTeamMemberDirectoryState(team.id, { ordering, descending, columns, visibility }), [columns, descending, ordering, team.id, visibility]);
  const changeOrder = (next: typeof ordering) => {
    if (next === ordering) setDescending((value) => !value);
    else { setOrdering(next); setDescending(false); }
  };
  const changeMembership = async (userId: string, member: boolean, role: "owner" | "member" = "member") => {
    setBusyUserId(userId);
    try {
      await setTeamMembership(data.workspace.urlKey, team.id, userId, member, role);
      onMembershipSaved?.(userId, member, role);
      refreshAfterConfirmedWrite(onReload);
      toast.success(member ? t("Team role updated") : t(userId === data.viewer.id ? "You left the team" : "Member removed"));
    } catch (error) {
      toast.error(error instanceof Error ? error.message : t("Could not update team membership"));
    } finally {
      setBusyUserId("");
    }
  };
  const removeMember = async (entry: (typeof members)[number]) => {
    const self = entry.user.id === data.viewer.id;
    if (entry.membership.managed === true) return;
    const confirmed = await confirmAction(self ? t("Leave this team?") : t(`Remove ${entry.user.displayName} from this team?`), {
      description: self && isLastTeamOwner(data, team.id) ? t(LAST_TEAM_OWNER_LEAVE_WARNING) : undefined,
      confirmLabel: self ? t("Leave team") : t("Remove member"),
      danger: true,
    });
    if (confirmed) await changeMembership(entry.user.id, false, entry.membership.role);
  };
  useEffect(() => {
    const scroller = directoryRef.current?.querySelector<HTMLElement>(".team-members-scroll");
    if (scroller) scroller.tabIndex = 0;
  }, [members.length]);
  const keyboardScroll = (event: ReactKeyboardEvent<HTMLElement>) => {
    const scroller = directoryRef.current?.querySelector<HTMLElement>(".team-members-scroll");
    if (!scroller || !["PageDown", "PageUp", "Home", "End"].includes(event.key)) return;
    if ((event.target as HTMLElement).closest("[role=menu],button,input,a,select")) return;
    event.preventDefault();
    if (event.key === "Home") scroller.scrollTop = 0;
    else if (event.key === "End") scroller.scrollTop = scroller.scrollHeight;
    else scroller.scrollBy({ top: (event.key === "PageDown" ? 1 : -1) * scroller.clientHeight * .9, behavior: "smooth" });
  };
  const sortHeader = (column: TeamMemberOrdering, label: string) => <button aria-label={ordering === column ? `Order by ${label}, sorted ${descending ? "descending" : "ascending"}` : `Order by ${label}`} aria-sort={ordering === column ? (descending ? "descending" : "ascending") : undefined} onClick={() => changeOrder(column)} type="button">{t(label)}{ordering === column && (descending ? <ArrowUp aria-hidden="true" data-direction="descending"/> : <ArrowDown aria-hidden="true" data-direction="ascending"/>)}</button>;
  const header = <header className="team-members-header" style={gridStyle}>
    {sortHeader("name", "Name")}
    {columns.has("email") && sortHeader("email", "Email")}
    {columns.has("role") && sortHeader("role", "Role")}
    {hasSubteams && columns.has("subteams") && <span>{t("Sub-teams")}</span>}
    <span/>
  </header>;
  return <section className="team-members-directory" onKeyDownCapture={keyboardScroll} ref={directoryRef}>
    <div className="team-members-toolbar">
      {canManage && !rosterLoading && <button className="team-members-add" onClick={onAdd}><PlusIcon/>{t("Add a member")}</button>}
      <TeamMembersDisplayMenu columns={columns} descending={descending} hasSubteams={hasSubteams} onColumn={(column) => setColumns((current) => { const next = new Set(current); if (next.has(column)) next.delete(column); else next.add(column); return next; })} onDirection={() => setDescending((value) => !value)} onOrdering={setOrdering} onVisibility={(key) => setVisibility(current => ({ ...current, [key]: !current[key] }))} ordering={ordering} visibility={visibility}/>
    </div>
    {rosterLoading ? <LoadingContainer className="team-members-empty" label={t("Loading team members")} loading/> : members.length ? <VirtualColumnList ariaLabel={t("Team members")} className="team-members-columns" computeItemKey={(_index, entry) => entry.user.id} data={members} header={header} increaseViewportBy={{ top: 96, bottom: 288 }} scrollerClassName="team-members-list team-members-scroll" virtualize={members.length > 60} itemContent={(index, value) => {
        const profile = memberProfilePath(data.workspace.urlKey, memberProfileHandle(value.user));
        const invited = Boolean(value.invitation);
        const managed = value.membership.managed === true;
        const lastOwner = value.membership.role === "owner" && ownerCount === 1;
        const self = value.user.id === data.viewer.id;
        const menuVisible = !invited && (canManage || self);
        const managedReason = managed ? t(value.membership.managedSource === "scim" ? "Managed by SCIM" : "Managed by your identity provider") : undefined;
        const blockedReason = managedReason ?? (lastOwner ? t("A team needs at least one owner") : undefined);
        const role = teamMemberRoleBadge(value);
        return <div aria-busy={busyUserId === value.user.id || undefined} className={`team-member-row${invited ? " is-invited" : ""}`} role="listitem" style={gridStyle}>
          {invited ? <span className="team-members-person">
            <UserAvatar avatarUrl={value.user.avatarUrl} userId={value.user.id} name={value.user.displayName}/>
            <span><strong data-i18n-ignore>{value.user.displayName}</strong></span>
          </span> : <a className="team-members-person" href={profile} onClick={event => { event.preventDefault(); onNavigate(profile) }}>
            <UserAvatar avatarUrl={value.user.avatarUrl} userId={value.user.id} name={value.user.displayName}/>
            <span><strong data-i18n-ignore>{value.user.displayName || value.user.name}</strong><small data-i18n-ignore>{personUsername(value.user)}</small></span>
          </a>}
          {columns.has("email") && <span className="team-members-email" data-i18n-ignore>{value.user.email}</span>}
          {columns.has("role") && <span className="team-members-role" title={managedReason}>{role.badge ? <span className="team-members-role-badge">{t(role.label)}</span> : t(role.label)}</span>}
          {hasSubteams && columns.has("subteams") && <span className="team-member-subteams">{subteamCountByUser.get(value.user.id) || "—"}</span>}
          {menuVisible ? <DropdownMenu.Root>
            <DropdownMenu.Trigger asChild><button aria-label={t("Open menu")} onClick={event => { event.preventDefault(); event.stopPropagation() }}><TeamMoreIcon/></button></DropdownMenu.Trigger>
            <DropdownMenu.Portal><DropdownMenu.Content data-flow-motion="floating" align="end" className="team-home-menu" sideOffset={4}>
              {self ? <DropdownMenu.Item className="danger" disabled={Boolean(managedReason || leaveReason) || busyUserId === value.user.id} title={managedReason ?? (leaveReason ? t(leaveReason) : undefined)} onSelect={() => void removeMember(value)}>{t("Leave team…")}</DropdownMenu.Item> : <>
                {canChangeOwners && <><DropdownMenu.Item disabled={managed || busyUserId === value.user.id || lastOwner} title={blockedReason} onSelect={() => void changeMembership(value.user.id, true, value.membership.role === "owner" ? "member" : "owner")}>{t(value.membership.role === "owner" ? "Remove team owner" : "Make team owner")}</DropdownMenu.Item><DropdownMenu.Separator/></>}
                <DropdownMenu.Item className="danger" disabled={Boolean(blockedReason) || busyUserId === value.user.id} title={blockedReason} onSelect={() => void removeMember(value)}>{t("Remove from team…")}</DropdownMenu.Item>
              </>}
            </DropdownMenu.Content></DropdownMenu.Portal>
          </DropdownMenu.Root>
          : <span/>}
        </div>;
      }}/> : <>{header}<div className="team-members-empty">{t("No team members")}</div></>}
  </section>;
}

function TeamMembersDisplayMenu({ columns, descending, hasSubteams, onColumn, onDirection, onOrdering, onVisibility, ordering, visibility }: { columns: Set<TeamMemberColumn>; descending: boolean; hasSubteams: boolean; onColumn: (column: TeamMemberColumn) => void; onDirection: () => void; onOrdering: (ordering: TeamMemberOrdering) => void; onVisibility: (key: keyof TeamMemberVisibility) => void; ordering: TeamMemberOrdering; visibility: TeamMemberVisibility }) {
  const { t } = useI18n();
  const visibilityLabels: Record<keyof TeamMemberVisibility, string> = { owners: t("Show owners and admins"), members: t("Show members"), guests: t("Show guests"), applications: t("Show applications"), invited: t("Show invited") };
  return <DirectoryDisplayMenu<TeamMemberColumn, TeamMemberOrdering>
    className="is-compact team-members-display-menu"
    descending={descending}
    onDirection={onDirection}
    onOrdering={onOrdering}
    onProperty={onColumn}
    ordering={ordering}
    orderingOptions={[{ id: "name", label: t("Name") }, { id: "email", label: t("Email") }, { id: "role", label: t("Role") }]}
    properties={columns}
    propertyOptions={[{ id: "email", label: t("Email") }, { id: "role", label: t("Role") }, ...(hasSubteams ? [{ id: "subteams" as const, label: t("Sub-teams") }] : [])]}
    toggles={(Object.keys(visibilityLabels) as (keyof TeamMemberVisibility)[]).map(key => ({ id: key, label: visibilityLabels[key], checked: visibility[key], onToggle: () => onVisibility(key) }))}
    triggerClassName="team-members-display"
  />;
}

function readTeamMemberDirectoryState(teamId: string) {
  const fallback = { ordering: "name" as TeamMemberOrdering, descending: false, columns: new Set<TeamMemberColumn>(["email", "role", "subteams"]), visibility: { owners: true, members: true, guests: true, applications: true, invited: true } };
  try {
    const saved = JSON.parse(localStorage.getItem(`flow:team:${teamId}:member-directory`) ?? "null") as { ordering?: TeamMemberOrdering; descending?: boolean; columns?: TeamMemberColumn[]; visibility?: Partial<TeamMemberVisibility> } | null;
    if (!saved) return fallback;
    return { ordering: ["name", "email", "role"].includes(saved.ordering ?? "") ? saved.ordering! : fallback.ordering, descending: saved.descending === true, columns: new Set((saved.columns ?? [...fallback.columns]).filter(value => ["email", "role", "subteams"].includes(value))), visibility: { ...fallback.visibility, ...saved.visibility } };
  } catch { return fallback; }
}
function persistTeamMemberDirectoryState(teamId: string, value: ReturnType<typeof readTeamMemberDirectoryState>) {
  try { localStorage.setItem(`flow:team:${teamId}:member-directory`, JSON.stringify({ ...value, columns: [...value.columns] })); } catch { /* Storage is optional. */ }
}

/** The reference app's single role cell: workspace owner/admin and team owner are badges; the rest is plain text. */
function teamMemberRoleBadge(entry: TeamMemberDirectoryEntry): { label: string; badge: boolean } {
  const workspaceRole = entry.workspaceMember?.role;
  if (entry.invitation) return { label: "Invited", badge: true };
  if (entry.user.app || workspaceRole === "app") return { label: "Application", badge: false };
  if (workspaceRole === "owner") return { label: "Workspace owner", badge: true };
  if (workspaceRole === "admin") return { label: "Workspace admin", badge: true };
  if (entry.membership.role === "owner") return { label: "Team owner", badge: true };
  if (workspaceRole === "guest") return { label: "Guest", badge: false };
  return { label: "Member", badge: false };
}

function teamMemberRoleRank(entry: TeamMemberDirectoryEntry) {
  return ["Workspace owner", "Workspace admin", "Team owner", "Member", "Guest", "Application", "Invited"].indexOf(teamMemberRoleBadge(entry).label);
}

import { AnimatedCollapse } from '@/components/ui/motion';
