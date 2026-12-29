import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, expect, it, vi } from "vitest";
import type { ComponentProps } from "react";

vi.hoisted(() => {
  Object.defineProperty(window, "matchMedia", {
    configurable: true,
    value: () => ({
      matches: false,
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
    }),
  });
});

import { MemoryRouter } from "react-router-dom";
import { I18nProvider } from "@/i18n/i18n";
import { makeBootstrap } from "@/test/fixtures";
import * as api from "@/lib/api";
import { toast } from "@/lib/toast";
import * as chatIntegrationsApi from "@/lib/chat-integrations-api";
import { preloadSettingsPage, SettingsPage } from "./settings-page";

function props(): ComponentProps<typeof SettingsPage> {
  return {
    data: makeBootstrap({
      viewerRole: "admin",
      workspaceSettings: {
        fiscalMonth: "January",
        defaultHomeView: "agent",
        welcomeMessage: "",
      },
      userSettings: { "user-1": { userId: "user-1" } },
    } as never),
    page: "workspace" as const,
    onBack: vi.fn(),
    onNavigate: vi.fn(),
    onCreateReleasePipeline: vi.fn(),
    onOpenReleasePipeline: vi.fn(),
    onOpenIntegration: vi.fn(),
    onCreateIssueTemplate: vi.fn(),
    onOpenIssueTemplate: vi.fn(),
    onDuplicateIssueTemplate: vi.fn(),
    onCreateProjectTemplate: vi.fn(),
    onOpenProjectTemplate: vi.fn(),
    onDuplicateProjectTemplate: vi.fn(),
    onCreateTeam: vi.fn(),
    onWorkspaceUpdate: vi.fn().mockResolvedValue(undefined),
    onWorkspaceDelete: vi.fn().mockResolvedValue(undefined),
    onSettingsUpdate: vi.fn().mockResolvedValue({}),
    onReload: vi.fn().mockResolvedValue(undefined),
  } as ComponentProps<typeof SettingsPage>;
}

beforeEach(() => {
  localStorage.setItem("flow:locale", "zh-CN");
});

it("localizes settings navigation and keeps the active route announced", () => {
  render(
    <I18nProvider>
      <SettingsPage {...props()} />
    </I18nProvider>,
  );

  expect(screen.getByRole("heading", { name: "管理" })).toBeVisible();
  expect(screen.getByRole("button", { name: "工作区" })).toHaveAttribute(
    "aria-current",
    "page",
  );
  expect(screen.getByPlaceholderText("搜索…")).toBeVisible();
});

it('routes MCP connectors to its connector controls and announces the selected entry', async () => {
  localStorage.setItem('flow:locale', 'en-US');
  const input = { ...props(), page: 'mcps' as const };
  render(<I18nProvider><SettingsPage {...input}/></I18nProvider>);
  const nav = screen.getByRole('button', { name: 'MCP connectors' });
  expect(nav).toHaveAttribute('aria-current', 'page');
  await userEvent.click(nav);
  expect(input.onNavigate).toHaveBeenCalledWith('mcps');
  expect(screen.getByRole('heading', { name: 'MCP connectors', level: 1 })).toBeVisible();
  expect(screen.getByRole('checkbox', { name: 'Enable connectors' })).toBeVisible();
  expect(screen.getByRole('combobox', { name: 'Manage connectors' })).toBeVisible();
  expect(screen.queryByRole('heading', { name: 'AI & agents' })).not.toBeInTheDocument();
});

it("draws every settings nav entry with its reference glyph, not lucide icons", () => {
  const { container } = render(
    <I18nProvider>
      <SettingsPage {...props()} />
    </I18nProvider>,
  );

  const glyph = (name: string) => [...container.querySelectorAll(".settings-sidebar nav button")].find((button) => button.textContent?.includes(name))?.querySelector("svg");
  expect(glyph("Agent 个性化")).toHaveAttribute("data-settings-nav-glyph", "agents");
  expect(glyph("AI 与 Agent")).toHaveAttribute("data-settings-nav-glyph", "ai");
  const navGlyphs = [...container.querySelectorAll(".settings-sidebar nav section:not(:last-child) button > svg")];
  expect(navGlyphs.length).toBeGreaterThan(20);
  for (const svg of navGlyphs) {
    expect(svg).toHaveAttribute("data-settings-nav-glyph");
    expect(svg).toHaveAttribute("fill", "currentColor");
    expect(svg).toHaveAttribute("width", "16");
  }
  expect(container.querySelector(".settings-sidebar nav .lucide")).toBeNull();
});

it('does not advertise the retired shortcuts settings page', () => {
  const input = { ...props(), page: 'shortcuts' as const };
  render(<I18nProvider><SettingsPage {...input}/></I18nProvider>);
  expect(screen.getByRole('status')).toHaveTextContent('找不到你要访问的页面');
  expect(screen.queryByRole('button', { name: '快捷键' })).toBeNull();
});

it("filters settings using translated labels", async () => {
  const user = userEvent.setup();
  render(
    <I18nProvider>
      <SettingsPage {...props()} />
    </I18nProvider>,
  );

  const search = screen.getByRole("textbox", { name: "搜索…" });
  await user.type(search, "文档");
  expect(screen.getByRole("button", { name: "文档" })).toBeVisible();
  expect(screen.queryByRole("button", { name: "工作区" })).toBeNull();
});

it("searches page sections and individual settings, then navigates with keyboard", async () => {
  localStorage.setItem("flow:locale", "en");
  const user = userEvent.setup();
  const input = props();
  render(<I18nProvider><SettingsPage {...input}/></I18nProvider>);

  const search = screen.getByRole("textbox", { name: "Search…" });
  await user.type(search, "theme");
  expect(screen.getByRole("button", { name: "Code & reviews" })).toBeVisible();
  expect(screen.getByRole("button", { name: "Code theme" })).toBeVisible();
  expect(screen.getByRole("button", { name: "Interface theme" })).toBeVisible();

  await user.keyboard("{ArrowDown}");
  expect(document.activeElement).toHaveAttribute("data-settings-search-result");
  await user.keyboard("{Enter}");
  expect(input.onNavigate).toHaveBeenCalled();
  expect(search).toHaveValue("theme");
});

it("shows an empty state and clears the query with Escape", async () => {
  localStorage.setItem("flow:locale", "en");
  const user = userEvent.setup();
  render(<I18nProvider><SettingsPage {...props()} /></I18nProvider>);

  const search = screen.getByRole("textbox", { name: "Search…" });
  await user.type(search, "does-not-exist");
  expect(screen.getByText("No matching settings")).toBeVisible();
  await user.keyboard("{Escape}");
  expect(search).toHaveValue("");
});

it("focuses settings search with slash", () => {
  render(<I18nProvider><SettingsPage {...props()} /></I18nProvider>);

  const search = screen.getByRole("textbox", { name: "搜索…" });
  fireEvent.keyDown(window, { key: "/" });
  expect(search).toHaveFocus();
});

it("treats workspace owners as administrators", () => {
  const ownerProps = props();
  ownerProps.data = { ...ownerProps.data, viewerRole: "owner" };

  render(
    <I18nProvider>
      <SettingsPage {...ownerProps} />
    </I18nProvider>,
  );

  expect(screen.queryByText("需要管理员权限")).toBeNull();
  expect(screen.getByRole("heading", { name: "工作区" })).toBeVisible();
});

it('shows Asks settings read-only to regular members with a searchable enable control', async () => {
  localStorage.setItem('flow:locale', 'en-US');
  const input = props();
  input.page = 'asks';
  input.data = { ...input.data, viewerRole: 'member', integrationConnections: [], emailIntakeAddresses: [] };
  // Asks lives in the lazy feature settings chunk; a cold import takes longer than findBy's 1s.
  await preloadSettingsPage('asks');
  render(<I18nProvider><SettingsPage {...input}/></I18nProvider>);
  expect(await screen.findByRole('checkbox', { name: 'Enable Asks' })).toBeDisabled();
  expect(screen.getByRole('button', { name: 'Asks' })).toHaveAttribute('aria-current', 'page');
  const user = userEvent.setup();
  await user.type(screen.getByRole('textbox', { name: "Search…" }), 'Enable Asks');
  await user.click(screen.getByRole('button', { name: 'Enable Asks' }));
  expect(input.onNavigate).toHaveBeenCalledWith('asks');
  await waitFor(() => expect(screen.getByRole('checkbox', { name: 'Enable Asks' }).closest('.feature-row')).toHaveClass('settings-search-target'));
});

it('limits Your teams to memberships and searches joined team identifiers', async () => {
  const user = userEvent.setup();
  const input = props();
  input.data = { ...input.data, teams: Array.from({ length: 1000 }, (_, index) => ({ id: `team-${index}`, key: `T${index}`, name: `Team ${index}`, color: '#777777' })), teamMembers: [{ teamId: 'team-8', userId: input.data.viewer.id, role: 'member', joinedAt: '' }] };
  render(<I18nProvider><SettingsPage {...input}/></I18nProvider>);
  expect(screen.getByRole('button', { name: 'Team 8' })).toBeInTheDocument();
  expect(screen.queryByRole('button', { name: 'Team 999' })).not.toBeInTheDocument();
  expect(document.querySelectorAll('.settings-team-icon')).toHaveLength(1);
  await user.type(screen.getByRole('textbox', { name: '搜索…' }), 'T8');
  await user.click(screen.getByRole('button', { name: 'Team 8' }));
  expect(input.onNavigate).toHaveBeenCalledWith('team', 'T8', undefined);
});

it('marks a team and its sub-team in the drawer, and leaves the entry plain on the team sub-pages', () => {
  const input = props();
  const viewerId = input.data.viewer.id;
  input.data = { ...input.data, teams: [{ id: 'team-p', key: 'PAR', name: 'Parent', color: '#777777' }, { id: 'team-c', key: 'CHD', name: 'Child', color: '#777777' }], teamMembers: [{ teamId: 'team-p', userId: viewerId, role: 'member', joinedAt: '' }, { teamId: 'team-c', userId: viewerId, role: 'member', joinedAt: '' }], teamSettings: { 'team-c': { teamId: 'team-c', parentTeamId: 'team-p' } } } as unknown as typeof input.data;
  const overview = render(<I18nProvider><SettingsPage {...input} page="team" teamKey="PAR" teamSection="overview"/></I18nProvider>);
  const child = screen.getByRole('button', { name: 'Child' });
  expect(child).toHaveAttribute('data-depth', '1');
  expect(screen.getByRole('button', { name: 'Parent' })).toHaveAttribute('data-has-children');
  expect(screen.getByRole('button', { name: 'Parent' })).toHaveAttribute('aria-current', 'page');
  overview.unmount();
  render(<I18nProvider><SettingsPage {...input} page="team" teamKey="PAR" teamSection="general"/></I18nProvider>);
  expect(screen.getByRole('button', { name: 'Parent' })).not.toHaveAttribute('aria-current');
});

it('joins sibling sub-teams in the drawer: one continuing line per earlier sibling, the last ends in its curve; newest sub-team first', () => {
  const input = props();
  const viewerId = input.data.viewer.id;
  const team = (id: string, name: string, createdAt: string) => ({ id, key: id.toUpperCase(), name, color: '#777777', createdAt });
  input.data = { ...input.data, teams: [team('p', 'Parent', '2026-11-01T00:00:00Z'), team('old', 'Old', '2026-11-02T00:00:00Z'), team('mid', 'Mid', '2026-11-03T00:00:00Z'), team('new', 'New', '2026-11-04T00:00:00Z')], teamMembers: ['p', 'old', 'mid', 'new'].map(teamId => ({ teamId, userId: viewerId, role: 'member', joinedAt: '' })), teamSettings: Object.fromEntries(['old', 'mid', 'new'].map(id => [id, { teamId: id, parentTeamId: 'p' }])) } as unknown as typeof input.data;
  render(<I18nProvider><SettingsPage {...input} page="team" teamKey="P" teamSection="overview"/></I18nProvider>);
  const rows = [...document.querySelectorAll<HTMLElement>('.settings-sidebar nav button[data-depth]')];
  expect(rows.map(row => row.textContent)).toEqual(['Parent', 'New', 'Mid', 'Old']);
  const tree = (row: HTMLElement) => [...row.querySelectorAll<HTMLElement>('.settings-nav-team-tree > i')].map(line => line.hasAttribute('data-stub') ? 'stub' : line.hasAttribute('data-continues') ? 'continues' : 'ends');
  expect(tree(rows[0])).toEqual(['stub']);
  expect(tree(rows[1])).toEqual(['continues']);
  expect(tree(rows[2])).toEqual(['continues']);
  expect(tree(rows[3])).toEqual(['ends']);
  // The name and icon stay the row's first two spans: the drawer's locators count them.
  expect([...rows[1].children].map(node => node.tagName)).toEqual(['SPAN', 'SPAN', 'SPAN']);
  expect(rows[1].children[2]).toHaveClass('settings-nav-team-tree');
  expect(rows[1].querySelector('.settings-nav-team-tree > i')).toHaveStyle({ '--x-phone': '-6px' });
});

it('searches team settings and opens the matching section', async () => {
  localStorage.setItem('flow:locale', 'en');
  const user = userEvent.setup();
  const input = props();
  input.data = {
    ...input.data,
    teams: [{ id: 'team-eng', key: 'ENG', name: 'Engineering', color: '#777777' }],
    teamMembers: [{ teamId: 'team-eng', userId: input.data.viewer.id, role: 'member', joinedAt: '' }],
  };
  render(<I18nProvider><SettingsPage {...input}/></I18nProvider>);

  await user.type(screen.getByRole('textbox', { name: "Search…" }), 'cycle duration');
  expect(screen.getByRole('button', { name: 'Engineering' })).toBeVisible();
  await user.click(screen.getByRole('button', { name: 'Cycle duration' }));
  expect(input.onNavigate).toHaveBeenCalledWith('team', 'ENG', 'cycles');
});

function navLabels() {
  return Array.from(document.querySelectorAll('.settings-sidebar nav section, aside nav section'))
    .flatMap(section => Array.from(section.querySelectorAll('button')).map(button => button.textContent?.trim() ?? ''))
}

it('shows members the workspace feature pages and hides administration', () => {
  localStorage.setItem('flow:locale', 'en');
  const input = props();
  input.page = 'preferences';
  input.data = { ...input.data, viewerRole: 'member', workspaceSettings: { ...input.data.workspaceSettings, labelPermission: 'members', templatePermission: 'members', teamCreatePermission: 'members' } };
  render(<I18nProvider><SettingsPage {...input}/></I18nProvider>);
  const labels = navLabels();
  for (const visible of ['Preferences', 'Labels', 'Templates', 'SLAs', 'Statuses', 'Updates', 'AI & agents', 'Loops', 'Initiatives', 'Documents', 'Customer requests', 'Releases', 'Pulse', 'Asks', 'Emojis', 'Integrations', 'Join or create a team'])
    expect(labels).toContain(visible);
  for (const hidden of ['Workspace', 'Members', 'Permissions', 'Security', 'API', 'Applications', 'Billing', 'Usage & limits', 'Import & export'])
    expect(labels).not.toContain(hidden);
});

it('lists Usage & limits without billing or a plan pill for admins', () => {
  localStorage.setItem('flow:locale', 'en');
  const input = props();
  input.page = 'preferences';
  input.data = { ...input.data, viewerRole: 'owner' };
  render(<I18nProvider><SettingsPage {...input}/></I18nProvider>);
  const labels = navLabels();
  const admin = labels.slice(labels.indexOf('Workspace'));
  expect(admin.slice(0, 10)).toEqual(['Workspace', 'Teams', 'Members', 'Permissions', 'Security', 'MCP connectors', 'API', 'Applications', 'Usage & limits', 'Import & export']);
  expect(labels).not.toContain('Billing');
  expect(screen.queryByRole('button', { name: 'Free plan' })).not.toBeInTheDocument();
  expect(screen.getByRole('button', { name: 'Open Help menu' })).toBeInTheDocument();
});

it('shows the workspace Permissions page with its settings for admins', () => {
  localStorage.setItem('flow:locale', 'en');
  const input = props();
  input.page = 'permissions';
  input.data = { ...input.data, viewerRole: 'owner' };
  render(<I18nProvider><SettingsPage {...input}/></I18nProvider>);
  expect(screen.getByRole('heading', { level: 1, name: 'Permissions' })).toBeInTheDocument();
  for (const row of ['New user invitations', 'Team creation', 'Workspace initiatives', 'Manage workspace labels', 'Manage workspace templates', 'Manage pinned views', 'Manage loops', 'Modify agent guidance', 'API key creation', 'Import data'])
    expect(screen.getByText(row)).toBeInTheDocument();
  expect(screen.getByRole('button', { name: 'Permissions' })).toHaveAttribute('aria-current', 'page');
});

it('hides workspace templates from members when only admins manage templates', () => {
  localStorage.setItem('flow:locale', 'en');
  const input = props();
  input.page = 'preferences';
  input.data = { ...input.data, viewerRole: 'member', workspaceSettings: { ...input.data.workspaceSettings, labelPermission: 'admins', templatePermission: 'admins', teamCreatePermission: 'admins' } };
  render(<I18nProvider><SettingsPage {...input}/></I18nProvider>);
  const labels = navLabels();
  expect(labels).toContain('Labels');
  expect(labels).not.toContain('Templates');
  expect(labels).not.toContain('Documents');
  expect(labels).not.toContain('Create a team');
});

it('limits guests to their personal settings', () => {
  localStorage.setItem('flow:locale', 'en');
  const input = props();
  input.page = 'preferences';
  input.data = { ...input.data, viewerRole: 'guest', workspaceSettings: { ...input.data.workspaceSettings, labelPermission: 'members', templatePermission: 'members' } };
  render(<I18nProvider><SettingsPage {...input}/></I18nProvider>);
  const labels = navLabels();
  expect(labels).toEqual(expect.arrayContaining(['Preferences', 'Profile', 'Notifications', 'Security & access', 'Connected accounts']));
  for (const hidden of ['Labels', 'Releases', 'Asks', 'Integrations', 'Members', 'API']) expect(labels).not.toContain(hidden);
});

it('answers administration pages opened by URL with the reference app\'s "Not found" for members', () => {
  localStorage.setItem('flow:locale', 'en');
  const input = props();
  input.page = 'security';
  input.data = { ...input.data, viewerRole: 'member' };
  const { unmount } = render(<I18nProvider><SettingsPage {...input}/></I18nProvider>);
  expect(screen.getByRole('status')).toHaveTextContent('Not found');
  expect(screen.getByRole('status')).toHaveTextContent('We could not find the page you were looking for');
  unmount();
  render(<I18nProvider><SettingsPage {...{ ...input, page: 'api' }}/></I18nProvider>);
  expect(screen.getByRole('status')).toHaveTextContent('Only workspace administrators can manage API settings');
});

it('lists Integrations as its own section, "All integrations" and enabled integrations for admins', async () => {
  localStorage.setItem('flow:locale', 'en');
  const input = props();
  input.page = 'preferences';
  const { unmount } = render(<I18nProvider><SettingsPage {...input}/></I18nProvider>);
  const section = (title: string) => Array.from(document.querySelectorAll('.settings-sidebar nav section')).find(item => item.querySelector('h2')?.textContent === title);
  expect(section('Integrations')?.textContent).toContain('All integrations');
  unmount();
  // Admins also get each enabled integration under "All integrations" (the reference app: All integrations, GitHub).
  const connected = { ...input, page: 'integrations' as const, integrationProvider: 'github' as const, data: { ...input.data, integrationConnections: [
    { id: 'conn-github', provider: 'github', name: 'GitHub', status: 'connected' },
    { id: 'conn-slack', provider: 'slack', name: 'Slack', status: 'error' },
  ] } } as unknown as ReturnType<typeof props>;
  const admin = render(<I18nProvider><SettingsPage {...connected}/></I18nProvider>);
  const items = Array.from(section('Integrations')?.querySelectorAll('button') ?? []);
  expect(items.map(item => item.textContent?.trim())).toEqual(['All integrations', 'GitHub']);
  expect(items[1]).toHaveAttribute('aria-current', 'page');
  await userEvent.setup().click(items[0]);
  expect(input.onNavigate).toHaveBeenCalledWith('integrations');
  admin.unmount();
  render(<I18nProvider><SettingsPage {...{ ...input, data: { ...input.data, viewerRole: 'member' } }}/></I18nProvider>);
  expect(section('Integrations')?.querySelector('button')?.textContent?.trim()).toBe('Integrations');
  expect(section('Features')?.textContent).not.toContain('Integrations');
});

it('keeps Feishu workspace configuration read-only for members without personal account actions', async () => {
  localStorage.setItem('flow:locale', 'en');
  const fetch = vi.spyOn(chatIntegrationsApi, 'fetchChatIntegration').mockResolvedValue({
    connection: { id: 'chat-connection', provider: 'feishu', status: 'connected' } as never,
    identity: null, bindings: [], credentialsConfigured: true, webhookURL: '', canManage: false,
  });
  const input = props();
  input.page = 'integrations';
  input.integrationSlug = 'feishu';
  input.data = { ...input.data, viewerRole: 'member', integrationConnections: [] };
  const view = render(<I18nProvider><SettingsPage {...input}/></I18nProvider>);
  try {
    expect(await screen.findByRole('region', { name: 'Connection' })).toBeInTheDocument();
    expect(document.querySelector('fieldset.settings-read-only-fields')).toBeDisabled();
    expect(screen.queryByRole('button', { name: 'Link account' })).not.toBeInTheDocument();
    expect(screen.queryByRole('textbox', { name: 'App ID' })).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Add group' })).not.toBeInTheDocument();
  } finally {
    view.unmount();
    fetch.mockRestore();
  }
});

it('lets members connect chat identities from Connected accounts without workspace configuration controls', async () => {
  localStorage.setItem('flow:locale', 'en');
  const fetch = vi.spyOn(chatIntegrationsApi, 'fetchChatIntegration').mockResolvedValue({
    connection: { id: 'chat-connection', provider: 'feishu', status: 'connected' } as never,
    identity: null, bindings: [], credentialsConfigured: true, webhookURL: '', canManage: false,
  });
  const input = props();
  input.page = 'connections';
  input.data = { ...input.data, viewerRole: 'member', integrationConnections: [{ id: 'chat-connection', provider: 'feishu', name: 'Feishu', status: 'connected' } as never] };
  const view = render(<MemoryRouter><I18nProvider><SettingsPage {...input}/></I18nProvider></MemoryRouter>);
  try {
    const row = await screen.findByRole('region', { name: 'Feishu account' });
    expect(screen.queryByRole('region', { name: 'Lark account' })).not.toBeInTheDocument();
    expect(await within(row).findByRole('button', { name: 'Connect' })).toBeEnabled();
    expect(screen.queryByRole('textbox', { name: 'App ID' })).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Add group' })).not.toBeInTheDocument();
  } finally {
    view.unmount();
    fetch.mockRestore();
  }
});

it('draws the Projects › Statuses nav item with the reference app\'s hexagon glyph', () => {
  localStorage.setItem('flow:locale', 'en');
  const input = props();
  input.page = 'project-statuses';
  render(<I18nProvider><SettingsPage {...input}/></I18nProvider>);
  const statuses = Array.from(document.querySelectorAll('aside nav button, .settings-sidebar nav button')).find(button => button.textContent?.trim() === 'Statuses');
  const glyph = statuses?.querySelector('svg[data-settings-nav-glyph="projectStatuses"]');
  expect(glyph).not.toBeNull();
  expect(glyph?.getAttribute('viewBox')).toBe('1 1 14 14');
  expect(glyph?.querySelectorAll('path')).toHaveLength(2);
  expect(glyph?.querySelector('path')?.getAttribute('mask')).toMatch(/^url\(#settings-nav-status-/);
});

it('lets admins edit and delete every project status from its menu', async () => {
  localStorage.setItem('flow:locale', 'en');
  const input = props();
  input.page = 'project-statuses';
  render(<I18nProvider><SettingsPage {...input}/></I18nProvider>);
  const rows = await screen.findAllByRole('listitem', {}, { timeout: 5000 });
  const statusRows = rows.filter(row => row.classList.contains('pst-row'));
  expect(statusRows.length).toBe(input.data.projectStatuses.length);
  for (const row of statusRows) expect(row.querySelector('button[aria-label="Open menu"]')).not.toBeNull();
});

it('renders admin-only workspace configuration read-only for members with the reference app wording', async () => {
  localStorage.setItem('flow:locale', 'en');
  const input = props();
  input.page = 'project-statuses';
  input.data = { ...input.data, viewerRole: 'member' };
  render(<I18nProvider><SettingsPage {...input}/></I18nProvider>);
  await screen.findAllByRole('listitem', {}, { timeout: 5000 });
  const fields = document.querySelector('fieldset.settings-read-only-fields') as HTMLFieldSetElement;
  expect(fields).toBeDisabled();
  expect(fields).toHaveAccessibleName('Only admins can edit project statuses');
  // The reference app shows no banner: the reason appears when hovering a disabled control.
  expect(screen.queryByRole('note')).toBeNull();
  const create = fields.querySelector('button') as HTMLButtonElement;
  fireEvent.pointerMove(create, { clientX: 1, clientY: 1 });
  const hint = await screen.findByRole('tooltip');
  expect(hint).toHaveTextContent('Only workspace admins can edit project statuses');
  expect(within(hint).getByRole('link', { name: 'View admins →' })).toHaveAttribute('href', '/workspace/members');
});

it('lets members open release pipeline settings and create a pipeline', async () => {
  localStorage.setItem('flow:locale', 'en');
  const input = props();
  input.page = 'releases';
  input.data = { ...input.data, viewerRole: 'member', trash: [] } as never;
  render(<MemoryRouter><I18nProvider><SettingsPage {...input}/></I18nProvider></MemoryRouter>);
  const create = await screen.findByRole('button', { name: 'New pipeline' });
  expect(create).toBeEnabled();
  await userEvent.setup().click(create);
  expect(input.onCreateReleasePipeline).toHaveBeenCalled();
});

it('shows team settings read-only to team members when only owners manage them', async () => {
  localStorage.setItem('flow:locale', 'en');
  const input = props();
  input.page = 'team';
  input.teamKey = 'ENG';
  input.teamSection = 'cycles';
  input.data = {
    ...input.data,
    viewerRole: 'member',
    teams: [{ id: 'team-eng', key: 'ENG', name: 'Engineering', color: '#777777' }],
    teamMembers: [{ teamId: 'team-eng', userId: input.data.viewer.id, role: 'member', joinedAt: '' }],
    teamSettings: { 'team-eng': { teamId: 'team-eng', settingsPermission: 'owners' } },
    cycleSettings: {},
  } as never;
  render(<I18nProvider><SettingsPage {...input}/></I18nProvider>);
  expect(await screen.findByRole('note', {}, { timeout: 5000 })).toHaveTextContent('Only admins and team owners can modify the team’s cycle settings');
  expect(document.querySelector('fieldset.settings-read-only-fields')).toBeDisabled();
  // The crumb back to the team stays usable above the read-only fields.
  const crumb = document.querySelector('.settings-read-only-crumb .settings-crumb') as HTMLButtonElement;
  expect(crumb).toHaveTextContent('Engineering');
  expect(crumb.closest('fieldset')).toBeNull();
  expect(crumb).toBeEnabled();
});

it('asks non-members for permission before showing team settings', () => {
  localStorage.setItem('flow:locale', 'en');
  const input = props();
  input.page = 'team';
  input.teamKey = 'ENG';
  input.teamSection = 'general';
  input.data = { ...input.data, viewerRole: 'member', teams: [{ id: 'team-eng', key: 'ENG', name: 'Engineering', color: '#777777' }], teamMembers: [], teamSettings: {} } as never;
  render(<I18nProvider><SettingsPage {...input}/></I18nProvider>);
  expect(screen.getByRole('heading', { name: 'You need permission to view this team’s settings.' })).toBeVisible();
});

function memberOfOnlyTeam(input: ReturnType<typeof props>) {
  input.page = 'team';
  input.teamKey = 'ENG';
  input.data = {
    ...input.data,
    viewerRole: 'member',
    teams: [{ id: 'team-eng', key: 'ENG', name: 'Engineering', color: '#777777' }, { id: 'team-ops', key: 'OPS', name: 'Ops', color: '#777777' }],
    teamMembers: [{ teamId: 'team-eng', userId: input.data.viewer.id, role: 'member', joinedAt: '' }],
    teamSettings: { 'team-eng': { teamId: 'team-eng', settingsPermission: 'allMembers', memberPermission: 'allMembers' } },
  } as never;
}

it('sends team members from Access and permissions back to the team overview', async () => {
  localStorage.setItem('flow:locale', 'en');
  const input = props();
  memberOfOnlyTeam(input);
  input.teamSection = 'security';
  render(<I18nProvider><SettingsPage {...input}/></I18nProvider>);
  await waitFor(() => expect(input.onNavigate).toHaveBeenCalledWith('team', 'ENG'));
});

it('disables the team danger zone for members with the reference app\'s reasons', async () => {
  localStorage.setItem('flow:locale', 'en');
  const input = props();
  memberOfOnlyTeam(input);
  input.teamSection = 'overview';
  render(<MemoryRouter><I18nProvider><SettingsPage {...input}/></I18nProvider></MemoryRouter>);
  const leave = await screen.findByRole('button', { name: 'Leave team…' }, { timeout: 5000 });
  expect(leave).toBeDisabled();
  expect(screen.getByRole('button', { name: 'Retire…' })).toBeDisabled();
  expect(screen.getByRole('button', { name: 'Delete…' })).toBeDisabled();
  await userEvent.setup().hover(screen.getByRole('button', { name: 'Delete…' }).parentElement as HTMLElement);
  expect(await screen.findByRole('tooltip')).toHaveTextContent('Only workspace owners, admins, and team owners can delete teams');
});

it('shows the workspace name the server confirms after mounting from cached data', () => {
  localStorage.setItem('flow:locale', 'en');
  const input = props();
  const view = render(<MemoryRouter><I18nProvider><SettingsPage {...input}/></I18nProvider></MemoryRouter>);
  expect(screen.getByRole('textbox', { name: 'Name' })).toHaveValue(input.data.workspace.name);
  view.rerender(<MemoryRouter><I18nProvider><SettingsPage {...input} data={{ ...input.data, workspace: { ...input.data.workspace, name: 'Renamed elsewhere' } }}/></I18nProvider></MemoryRouter>);
  expect(screen.getByRole('textbox', { name: 'Name' })).toHaveValue('Renamed elsewhere');
});

it('mounts an editor again from the record the server confirms', () => {
  localStorage.setItem('flow:locale', 'en');
  const input = props();
  const hook = (name: string) => ({ id: 'hook-1', name, url: 'https://example.test/hook', enabled: true, resourceTypes: ['issues'], teamIds: [], secretPrefix: 'whsec', createdAt: '', updatedAt: '' });
  const page = (name: string, snapshotPending: boolean) => <MemoryRouter><I18nProvider><SettingsPage {...input} page="api" webhookId="hook-1" snapshotPending={snapshotPending} data={{ ...input.data, webhooks: [hook(name)] } as never}/></I18nProvider></MemoryRouter>;
  const view = render(page('Cached hook', true));
  expect(screen.getByRole('textbox', { name: 'Name' })).toHaveValue('Cached hook');
  view.rerender(page('Server hook', false));
  expect(screen.getByRole('textbox', { name: 'Name' })).toHaveValue('Server hook');
});

it.each([
  [true, new Error("Webhook unavailable"), "Webhook unavailable"],
  [false, null, "Could not update webhook"],
] as const)("reports a failed webhook toggle when enabled is %s", async (enabled, failure, message) => {
  localStorage.setItem("flow:locale", "en-US");
  const input = props();
  const hook = { id: "hook-1", name: "Deploy", url: "https://example.test/hook", enabled, resourceTypes: ["issues"], teamIds: [] };
  const update = vi.spyOn(api, "updateWebhook").mockRejectedValueOnce(failure);
  const report = vi.spyOn(toast, "error").mockReturnValue("error");
  try {
    render(<MemoryRouter><I18nProvider><SettingsPage {...input} page="api" data={{ ...input.data, oauthApplications: [], webhooks: [hook] } as never}/></I18nProvider></MemoryRouter>);
    const toggle = screen.getByRole("checkbox", { name: "Deploy enabled" });
    await userEvent.click(toggle);
    expect(update).toHaveBeenCalledWith(hook.id, { enabled: !enabled });
    await waitFor(() => expect(report).toHaveBeenCalledWith(message));
    expect(toggle).toHaveProperty("checked", enabled);
    expect(input.onReload).not.toHaveBeenCalled();
  } finally {
    update.mockRestore();
    report.mockRestore();
  }
});

it('keeps template rows out of settings search and opens the latest edit from the first menu', async () => {
  localStorage.setItem('flow:locale', 'en-US')
  await preloadSettingsPage('issue-templates')
  const user = userEvent.setup()
  const input = props()
  const template = { id: 'one', name: 'Bug report', scope: 'workspace' as const, priority: 0, labelIds: [], creator: input.data.viewer, createdAt: '2026-01-01', updatedAt: '' }
  const page = (item: typeof template, open: typeof input.onOpenIssueTemplate) =>
    <I18nProvider><MemoryRouter><SettingsPage {...input} page="issue-templates" data={{ ...input.data, issueTemplates: [item] }} onOpenIssueTemplate={open}/></MemoryRouter></I18nProvider>
  const dates = vi.spyOn(await import('@/lib/issue-templates'), 'relativeTemplateTime')
  try {
    const view = render(page(template, input.onOpenIssueTemplate))
    await screen.findByText('Bug report')
    expect(dates).toHaveBeenCalled()
    dates.mockClear()
    await user.type(screen.getByPlaceholderText('Search…'), 'templates')
    expect(view.container.querySelectorAll('[data-settings-search-result]').length).toBeGreaterThan(0)
    expect(dates).toHaveBeenCalledTimes(0)
    await user.click(screen.getByLabelText('Clear search'))
    const updated = { ...template, name: 'Regression', icon: 'Bug', color: '#ff8800', body: 'New steps' }
    const open = vi.fn()
    view.rerender(page(updated, open))
    expect(screen.getByText('Regression')).toBeVisible()
    await user.click(screen.getByRole('button', { name: 'Open menu' }))
    await user.click(await screen.findByRole('menuitem', { name: 'Edit' }))
    expect(open).toHaveBeenCalledWith(updated)
  } finally { dates.mockRestore() }
})

it('accepts a routed identifier rename and follows the next team without a second write', async ({ onTestFinished }) => {
  localStorage.setItem('flow:locale', 'en-US')
  const input = props()
  const team = input.data.teams[0]
  const save = vi.spyOn(api, 'updateStructuredTeamSettings').mockResolvedValue({ timezone: 'Etc/UTC', estimateType: 'notUsed' } as never)
  onTestFinished(() => save.mockRestore())
  const page = (key: string) => {
    const data = { ...input.data, teams: [{ ...team, key }], teamMembers: [], teamSettings: {}, emailIntakeAddresses: [] }
    return <MemoryRouter><I18nProvider><SettingsPage {...input} data={data} page="team" teamKey={key} teamSection="general"/></I18nProvider></MemoryRouter>
  }
  const { rerender } = render(page('ABC'))
  const identifier = await screen.findByLabelText('Identifier')
  identifier.focus()
  fireEvent.change(identifier, { target: { value: 'DEF' } })
  identifier.blur()
  await waitFor(() => expect(input.onReload).toHaveBeenCalledOnce())
  rerender(page('DEF'))
  const renamed = screen.getByLabelText('Identifier')
  expect(renamed).toHaveValue('DEF')
  renamed.focus()
  renamed.blur()
  expect(save).toHaveBeenCalledExactlyOnceWith(team.id, { identifier: 'DEF' })
})

it('names the API key creation permission in Chinese', () => {
  const input = props()
  render(<I18nProvider><SettingsPage {...input} page="permissions" data={{ ...input.data, viewerRole: 'owner' }}/></I18nProvider>)
  expect(screen.getByText('创建 API 密钥')).toBeInTheDocument()
})
