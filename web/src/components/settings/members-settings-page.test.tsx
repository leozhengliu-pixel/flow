import { VirtuosoMockContext } from "react-virtuoso";
import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, expect, it, vi } from "vitest";
import type { ComponentProps } from "react";
import { MemoryRouter } from "react-router-dom";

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

const api = vi.hoisted(() => ({
  updateMemberIdentity: vi.fn().mockResolvedValue(undefined),
  removeMember: vi.fn().mockResolvedValue(undefined),
  suspendMember: vi.fn().mockResolvedValue(undefined),
  resumeMember: vi.fn().mockResolvedValue(undefined),
  updateMemberRole: vi.fn().mockResolvedValue(undefined),
  setTeamMembership: vi.fn().mockResolvedValue(undefined),
  resendInvitation: vi.fn().mockResolvedValue(undefined),
  revokeInvitation: vi.fn().mockResolvedValue(undefined),
  eraseMemberPersonalData: vi.fn().mockResolvedValue({ userId: "user-2", scope: "workspace" }),
}));
vi.mock("@/lib/api", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/lib/api")>()),
  ...api,
}));
const apps = vi.hoisted(() => ({ uninstallApplication: vi.fn().mockResolvedValue(undefined) }));
vi.mock("@/lib/application-agents", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/lib/application-agents")>()),
  ...apps,
}));

import { I18nProvider, useAccountLanguage } from "@/i18n/i18n";
import { makeBootstrap, teammate, viewer } from "@/test/fixtures";
import type { User, WorkspaceMember } from "@/types/flow";
import { toast } from "@/lib/toast";
import { SettingsPage } from "./settings-page";

const agent = {
  id: "app_0123456789abcdef0123456789abcdef",
  name: "helper-bot",
  displayName: "Helper bot",
  email: "",
  active: true,
  app: true,
  oauthClientId: "client-helper",
} as User;
const guest = {
  id: "user-3",
  name: "guest",
  displayName: "Guest person",
  email: "guest@example.test",
  active: true,
} as User;
const departedApp = {
  id: "app_975ccd3a6df34a109a93521534c74ff7",
  name: "QA OAuth – install flow",
  displayName: "QA OAuth – install flow",
  username: "qaoauthinstallflow",
  email: "975ccd3a-6df3-4a10-9a93-521534c74ff7@oauthapp.localhost",
  active: false,
} as User;

function member(
  user: User,
  role: WorkspaceMember["role"],
  status: WorkspaceMember["status"] = "active",
): WorkspaceMember {
  return { user, role, status, joinedAt: "2026-09-27T18:25:59.000Z" };
}

function props(): ComponentProps<typeof SettingsPage> {
  return {
    data: makeBootstrap({
      viewerRole: "admin",
      users: [viewer, teammate, guest, agent],
      members: [
        member(viewer, "admin"),
        member(teammate, "member"),
        member(guest, "guest", "suspended"),
        member(agent, "app"),
      ],
      departedMembers: [
        { ...member(departedApp, "app", "departed"), lastSeenAt: "2026-10-13T09:00:00.000Z" },
      ],
      teamMembers: [
        { teamId: "team-1", userId: viewer.id, role: "member", joinedAt: "" },
      ],
      invitations: [
        {
          id: "invite-1",
          workspaceId: "workspace-1",
          email: "pending@example.test",
          role: "member",
          teamIds: ["team-1"],
          status: "pending",
          inviterId: viewer.id,
          expiresAt: "2026-10-05T00:00:00.000Z",
          createdAt: "2026-09-28T00:00:00.000Z",
        },
      ],
      oauthApplications: [],
      workspaceSettings: {},
      userSettings: {},
    } as never),
    page: "members" as const,
    onBack: vi.fn(),
    onNavigate: vi.fn(),
    onReload: vi.fn().mockResolvedValue(undefined),
  } as unknown as ComponentProps<typeof SettingsPage>;
}

function renderMembers(input = props()) {
  render(
    <MemoryRouter>
      <I18nProvider>
        <SettingsPage {...input} />
      </I18nProvider>
    </MemoryRouter>,
  );
  return input;
}

function groups() {
  return [...document.querySelectorAll(".settings-members-group")].map(
    (group) => group.textContent,
  );
}

function row(text: string) {
  return screen
    .getAllByText(text)[0]
    .closest(".settings-member-directory-row") as HTMLElement;
}

it("offers the native phone role filter without changing the stored filter semantics", async () => {
  const user = userEvent.setup();
  renderMembers();
  const filter = screen.getByRole("combobox", { name: "Member filter" });
  await user.selectOptions(filter, "Admins");
  expect(groups()).toEqual(["Active1"]);
  expect(filter).toHaveValue("Admins");
  expect(localStorage.getItem("flow:settings-members-filter")).toBe("Admins");
  expect(screen.getByRole("button", { name: "Order by Role" })).toBeVisible();
});

async function menuItems(user: ReturnType<typeof userEvent.setup>, label: string) {
  await user.click(screen.getByRole("button", { name: `Open menu ${label}` }));
  const items = screen.getAllByRole("menuitem").map((item) => item.textContent);
  await user.keyboard("{Escape}");
  return items;
}

beforeEach(() => {
  localStorage.clear();
  localStorage.setItem("flow:locale", "en");
  Object.values(api).forEach((mock) => mock.mockClear());
  apps.uninstallApplication.mockClear();
});

it("groups rows: Active, Invited, Application, Inactive", () => {
  renderMembers();

  expect(groups()).toEqual(["Active2", "Invited1", "Application1", "Inactive2"]);
  expect(
    screen.getByRole("button", { name: "Order by Name, sorted ascending" }),
  ).toBeVisible();
  expect(screen.queryByRole("button", { name: /Order by Teams/ })).toBeNull();

  const viewerRow = row("Viewer");
  expect(within(viewerRow).getByText("Admin").parentElement).toHaveClass("settings-member-role", "is-admin");
  expect(within(viewerRow).getByText("Online")).toBeVisible();
  expect(within(viewerRow).getByRole("link", { name: "Viewer" })).toHaveAttribute(
    "href",
    "/workspace/profiles/viewer",
  );
  // Members get the neutral pill; the app user shows "Application" without an email or a checkbox.
  expect(within(row("Teammate")).getByText("Member").parentElement).toHaveClass("settings-member-role");
  expect(within(row("Teammate")).getByText("Member")).not.toHaveClass("is-admin");
  const appRow = row("Helper bot");
  expect(within(appRow).getByText("Application")).not.toHaveClass("settings-member-role");
  expect(within(appRow).queryByRole("checkbox")).toBeNull();
  expect(within(appRow).queryByText("@")).toBeNull();

  // An invitation shows its email once in the name column and "<Role> (Invited)".
  const invited = row("pending@example.test");
  expect(within(invited).getByText("Member (Invited)")).toBeVisible();
  expect(within(invited).getByText("1 team")).toBeVisible();
  expect(within(invited).queryByRole("checkbox")).toBeNull();

  // Inactive: the suspended guest and the departed app user, faint, "Left workspace" with its generated email.
  const suspended = row("Guest person");
  expect(suspended).toHaveClass("is-inactive");
  expect(within(suspended).getByText("Suspended")).not.toHaveClass("settings-member-role");
  const departed = row("QA OAuth – install flow");
  expect(departed).toHaveClass("is-inactive");
  expect(within(departed).getByText("Left workspace")).toBeVisible();
  expect(within(departed).getByText("qaoauthinstallflow")).toBeVisible();
  expect(within(departed).getByText(departedApp.email)).toBeVisible();
  expect(within(departed).getByText("Oct 13")).toBeVisible();
  expect(within(departed).queryByRole("checkbox")).toBeNull();
  expect(within(departed).queryByRole("button", { name: /Open menu/ })).toBeNull();
  expect(within(departed).queryByRole("link")).toBeNull();
});

it("offers the reference app's filters and its empty state", async () => {
  const user = userEvent.setup();
  renderMembers();

  await user.click(screen.getByRole("button", { name: "Member filter" }));
  const options = screen.getAllByRole("menuitemradio");
  expect(options.map((option) => option.textContent)).toEqual([
    "All",
    "Admins",
    "Members",
    "Guests",
    "Applications",
    "Pending invites",
    "Suspended",
    "Left workspace",
  ]);
  await user.click(screen.getByRole("menuitemradio", { name: "Admins" }));
  expect(groups()).toEqual(["Active1"]);

  await user.click(screen.getByRole("button", { name: "Member filter" }));
  await user.click(screen.getByRole("menuitemradio", { name: "Left workspace" }));
  expect(groups()).toEqual(["Inactive1"]);
  expect(row("QA OAuth – install flow")).toBeTruthy();

  await user.click(screen.getByRole("button", { name: "Member filter" }));
  await user.click(screen.getByRole("menuitemradio", { name: "Applications" }));
  expect(groups()).toEqual(["Application1"]);

  await user.type(screen.getByLabelText("Search by name or email"), "zz");
  expect(screen.getByText("No matching applications")).toBeVisible();
  expect(screen.queryByRole("button", { name: /Order by/ })).toBeNull();
  await user.click(screen.getByRole("button", { name: "Clear filter" }));
  expect(groups()).toEqual(["Active2", "Invited1", "Application1", "Inactive2"]);
  expect(screen.getByRole("button", { name: "Member filter" })).toHaveTextContent("All");
}, 15000);

it("ignores one-character searches", async () => {
  const user = userEvent.setup();
  renderMembers();
  await user.type(screen.getByLabelText("Search by name or email"), "q");
  expect(groups()).toEqual(["Active2", "Invited1", "Application1", "Inactive2"]);
  await user.type(screen.getByLabelText("Search by name or email"), "a");
  expect(groups()).toEqual(["Inactive1"]);
});

it("selects active or suspended people, never both, and clears with Escape", async () => {
  const user = userEvent.setup();
  renderMembers();

  await user.click(screen.getByRole("checkbox", { name: "Select teammate" }));
  expect(row("Teammate")).toHaveClass("is-selected");
  expect(screen.getByRole("toolbar")).toHaveTextContent("1 selected");
  // A suspended user cannot join an active selection.
  expect(within(row("Guest person")).queryByRole("checkbox")).toBeNull();

  await user.keyboard("{Escape}");
  expect(screen.queryByRole("toolbar")).toBeNull();
  await user.click(screen.getByRole("checkbox", { name: "Select guest" }));
  expect(within(row("Teammate")).queryByRole("checkbox")).toBeNull();
  await user.click(screen.getByRole("button", { name: "Clear selected" }));
  expect(screen.queryByRole("toolbar")).toBeNull();
});

it("runs the reference app's bulk actions on the selection after confirmation", async () => {
  const user = userEvent.setup();
  const input = renderMembers();

  await user.click(screen.getByRole("checkbox", { name: "Select teammate" }));
  await user.click(screen.getByRole("button", { name: "Open command menu" }));
  expect(screen.getAllByRole("menuitem").map((item) => item.textContent)).toEqual([
    "Add to teams…",
    "Change roles…",
    "Suspend users…",
  ]);
  await user.click(screen.getByRole("menuitem", { name: "Suspend users…" }));
  const dialog = await screen.findByRole("dialog");
  expect(dialog).toHaveTextContent("Suspend Teammate?");
  await user.click(within(dialog).getByRole("button", { name: "Suspend" }));

  await waitFor(() => expect(api.suspendMember).toHaveBeenCalledWith("workspace", teammate.id));
  expect(input.onReload).toHaveBeenCalled();
});

it("gives each row the actions the reference app offers for its state", async () => {
  const user = userEvent.setup();
  renderMembers();

  // Your own row has no menu.
  expect(screen.queryByRole("button", { name: "Open menu Viewer" })).toBeNull();
  expect(await menuItems(user, "Teammate")).toEqual([
    "Change role…",
    "Update name…",
    "Update username…",
    "Update email…",
    "Suspend user…",
    "Manage teams…",
    "Remove from workspace…",
    "Erase personal data…",
  ]);
  expect(await menuItems(user, "Guest person")).toEqual([
    "Activate user…",
    "Update name…",
    "Update username…",
    "Remove from workspace…",
    "Erase personal data…",
  ]);
  expect(await menuItems(user, "Helper bot")).toEqual(["Manage team access…", "Revoke access…"]);
  expect(await menuItems(user, "pending@example.test")).toEqual(["Resend invite", "Revoke invite"]);
});

it("activates a suspended user and revokes an application's access", async () => {
  const user = userEvent.setup();
  renderMembers();

  await user.click(screen.getByRole("button", { name: "Open menu Guest person" }));
  await user.click(screen.getByRole("menuitem", { name: "Activate user…" }));
  let dialog = await screen.findByRole("dialog");
  expect(dialog).toHaveTextContent("Activate Guest person?");
  await user.click(within(dialog).getByRole("button", { name: "Confirm" }));
  await waitFor(() => expect(api.resumeMember).toHaveBeenCalledWith("workspace", guest.id));

  await user.click(screen.getByRole("button", { name: "Open menu Helper bot" }));
  await user.click(screen.getByRole("menuitem", { name: "Revoke access…" }));
  dialog = await screen.findByRole("dialog");
  expect(dialog).toHaveTextContent("Revoke access for Helper bot?");
  await user.click(within(dialog).getByRole("button", { name: "Confirm" }));
  await waitFor(() =>
    expect(apps.uninstallApplication).toHaveBeenCalledWith("workspace", "installation_0123456789abcdef0123456789abcdef"),
  );
});

it("uses a teammate's latest role and teams on the first menu action after a directory update", async () => {
  const user = userEvent.setup();
  const input = props();
  const page = (data: typeof input.data, onReload = input.onReload) =>
    <MemoryRouter><I18nProvider><SettingsPage {...input} data={data} onReload={onReload} /></I18nProvider></MemoryRouter>;
  const { rerender } = render(page(input.data));
  const person = { ...teammate, displayName: "New name", avatarUrl: "/updated.png" };
  const updated = { ...input.data, members: [member(person, "admin")] };
  rerender(page(updated));
  expect(within(row(person.displayName)).getByText("Admin")).toBeVisible();
  expect(row(person.displayName).querySelector("img")).toHaveAttribute("src", person.avatarUrl);
  const onReload = vi.fn().mockResolvedValue(undefined);
  const link = { teamId: "team-1", userId: teammate.id, role: "member" as const, joinedAt: "" };
  rerender(page({ ...updated, teamMembers: [link] }, onReload));
  expect(within(row(person.displayName)).getByTitle("Test team")).toHaveTextContent("1 team");
  await user.click(screen.getByRole("button", { name: "Open menu New name" }));
  await user.click(screen.getByRole("menuitem", { name: "Manage teams…" }));
  const dialog = await screen.findByRole("dialog");
  const checkbox = within(dialog).getByRole("checkbox");
  expect(checkbox).toBeChecked();
  await user.click(checkbox);
  await user.click(within(dialog).getByRole("button", { name: "Save" }));
  await waitFor(() => expect(onReload).toHaveBeenCalledOnce());
  expect(api.setTeamMembership).toHaveBeenCalledWith("workspace", "team-1", teammate.id, false, "member");
  expect(input.onReload).not.toHaveBeenCalled();
  rerender(page({ ...updated, viewerRole: "member" }));
  expect(screen.queryByRole("button", { name: "Open menu New name" })).toBeNull();
});

it("resends a retained invitation with the latest reload handler", async () => {
  const input = props();
  const user = userEvent.setup();
  const page = (onReload: typeof input.onReload) =>
    <MemoryRouter><I18nProvider><SettingsPage {...input} onReload={onReload} /></I18nProvider></MemoryRouter>;
  const { rerender } = render(page(input.onReload));
  const reload = vi.fn().mockResolvedValue(undefined);
  rerender(page(reload));
  await user.click(screen.getByRole("button", { name: "Open menu pending@example.test" }));
  await user.click(screen.getByRole("menuitem", { name: "Resend invite" }));
  await waitFor(() => expect(reload).toHaveBeenCalledOnce());
  expect(api.resendInvitation).toHaveBeenCalledWith("workspace", "invite-1");
  expect(input.onReload).not.toHaveBeenCalled();
});

it("manages a member's teams from the row menu", async () => {
  const user = userEvent.setup();
  renderMembers();

  await user.click(screen.getByRole("button", { name: "Open menu Teammate" }));
  await user.click(screen.getByRole("menuitem", { name: "Manage teams…" }));
  const dialog = await screen.findByRole("dialog");
  expect(within(dialog).getByText("Manage teams")).toBeVisible();
  const checkbox = within(dialog).getByRole("checkbox");
  expect(checkbox).not.toBeChecked();
  await user.click(checkbox);
  expect(dialog).toHaveTextContent("Teammate has full access to these teams");
  await user.click(within(dialog).getByRole("button", { name: "Save" }));
  await waitFor(() =>
    expect(api.setTeamMembership).toHaveBeenCalledWith("workspace", "team-1", teammate.id, true, "member"),
  );
});

it("locks the role, profile and status of members managed by SCIM", async () => {
  const user = userEvent.setup();
  const input = props();
  const data = input.data as unknown as { members: WorkspaceMember[] };
  data.members = data.members.map((item) => (item.user.id === teammate.id ? { ...item, managedBy: "scim" } : item));
  renderMembers(input);

  const badge = within(row("Teammate")).getByText("Managed by SCIM");
  expect(badge).toHaveAttribute("title", expect.stringContaining("identity provider"));
  expect(within(row("Viewer")).queryByText("Managed by SCIM")).toBeNull();

  await user.click(screen.getByRole("button", { name: "Open menu Teammate" }));
  const menu = await screen.findByRole("menu");
  expect(within(menu).getByRole("note")).toHaveTextContent("Change their role, name, email or status in your identity provider.");
  for (const name of ["Change role…", "Update name…", "Update email…", "Suspend user…", "Remove from workspace…", "Erase personal data…"]) {
    expect(within(menu).getByRole("menuitem", { name })).toHaveAttribute("aria-disabled", "true");
  }
  expect(within(menu).getByRole("menuitem", { name: "Update username…" })).not.toHaveAttribute("aria-disabled");
  expect(within(menu).getByRole("menuitem", { name: "Manage teams…" })).not.toHaveAttribute("aria-disabled");
  await user.click(within(menu).getByRole("menuitem", { name: "Remove from workspace…" }));
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(api.removeMember).not.toHaveBeenCalled();
});

it("removes a member from the workspace", async () => {
  const user = userEvent.setup();
  renderMembers();

  await user.click(screen.getByRole("button", { name: "Open menu Teammate" }));
  await user.click(screen.getByRole("menuitem", { name: "Remove from workspace…" }));
  const dialog = await screen.findByRole("dialog");
  await user.click(within(dialog).getByRole("button", { name: "Remove" }));
  await waitFor(() => expect(api.removeMember).toHaveBeenCalledWith("workspace", teammate.id));
});

it("erases a member's personal data once the admin types their email", async () => {
  const user = userEvent.setup();
  renderMembers();

  await user.click(screen.getByRole("button", { name: "Open menu Teammate" }));
  await user.click(screen.getByRole("menuitem", { name: "Erase personal data…" }));
  const dialog = await screen.findByRole("dialog");
  expect(dialog).toHaveTextContent("Erase personal data of Teammate?");
  expect(dialog).toHaveTextContent("Names written in documents and comments stay");
  expect(dialog).toHaveTextContent(/People with access.*shared links.*API clients.*until someone edits them out/);
  expect(dialog).toHaveTextContent("history, copies or downloaded exports");
  const confirm = within(dialog).getByRole("button", { name: "Erase personal data" });
  expect(confirm).toBeDisabled();
  const field = within(dialog).getByRole("textbox");
  await user.type(field, "someone@example.test");
  expect(confirm).toBeDisabled();
  await user.clear(field);
  await user.type(field, "TEAMMATE@example.test");
  expect(confirm).toBeEnabled();
  await user.click(confirm);
  await waitFor(() => expect(api.eraseMemberPersonalData).toHaveBeenCalledWith("workspace", teammate.id, "TEAMMATE@example.test"));
});

it("explains which names remain before confirming erasure in Chinese", async () => {
  localStorage.setItem("flow:locale", "zh-CN");
  const user = userEvent.setup();
  renderMembers();
  await user.click(await screen.findByRole("button", { name: "打开菜单 Teammate" }));
  await user.click(screen.getByRole("menuitem", { name: "清除个人数据…" }));
  const dialog = await screen.findByRole("dialog");
  expect(dialog).toHaveTextContent(/文档和评论.*姓名.*有权.*共享链接.*API 客户端.*手动.*历史版本.*副本.*导出/);
  expect(within(dialog).getByRole("button", { name: "清除个人数据" })).toBeDisabled();
});

it("reuses the member date formats across rows", () => {
  const formats = vi.spyOn(Intl, "DateTimeFormat");
  try {
    renderMembers();
    const dates = formats.mock.calls.filter(([, options]) => options?.month === "short" && options.day === "numeric");
    expect(dates).toHaveLength(3);
  } finally {
    formats.mockRestore();
  }
});

it("updates member dates when the language or system time zone changes", () => {
  const input = props();
  function Members({ language }: { language: string }) {
    useAccountLanguage(language);
    return <SettingsPage {...input} />;
  }
  const page = (language: string) => <MemoryRouter><I18nProvider><Members language={language} /></I18nProvider></MemoryRouter>;
  const options = new Intl.DateTimeFormat().resolvedOptions();
  const system = vi.spyOn(Intl.DateTimeFormat.prototype, "resolvedOptions");
  try {
    system.mockReturnValue({ ...options, timeZone: "UTC" });
    const view = render(page("en-US"));
    const date = () => row(teammate.displayName).querySelector("time")!;
    expect(date().textContent).toBe("Sep 27");
    view.rerender(page("zh-CN"));
    expect(date().textContent).toBe("9月27日");
    system.mockReturnValue({ ...options, timeZone: "Asia/Tokyo" });
    view.rerender(page("zh-CN"));
    expect(date().textContent).toBe("9月28日");
    const expected = new Intl.DateTimeFormat("zh-CN", {
      month: "short", day: "numeric", hour: "numeric", minute: "2-digit", second: "2-digit", timeZone: "Asia/Tokyo",
    });
    expect(date().title).toContain(expected.format(new Date(date().dateTime)));
  } finally {
    system.mockRestore();
  }
});

it("draws only new members while searching and scrolling through a large group", async ({ onTestFinished }) => {
  vi.stubGlobal("ResizeObserver", class { observe() {} unobserve() {} disconnect() {} });
  const status = vi.spyOn(await import("./workspace-members"), "memberStatusLabel");
  onTestFinished(() => { status.mockRestore(); vi.unstubAllGlobals(); });
  const input = props();
  input.data.members = Array.from({ length: 5000 }, (_, i) =>
    member({ ...teammate, id: String(i), displayName: `Person ${i}` }, "member"),
  );
  render(<MemoryRouter><I18nProvider>
    <VirtuosoMockContext.Provider value={{ itemHeight: 50, viewportHeight: 500 }}>
      <SettingsPage {...input} />
    </VirtuosoMockContext.Provider>
  </I18nProvider></MemoryRouter>);
  expect(status).toHaveBeenCalled();
  status.mockClear();
  const search = screen.getByLabelText("Search by name or email");
  for (const value of ["e", "ex", "exa", "exam"]) fireEvent.change(search, { target: { value } });
  expect(groups()).toContain("Active5000");
  expect.soft(status.mock.calls.length).toBe(0);
  status.mockClear();
  const main = document.querySelector(".settings-main")!;
  for (let i = 1; i <= 20; i++) fireEvent.scroll(main, { target: { scrollTop: i * 500 } });
  expect(document.querySelector('[data-index="200"]')).toBeInTheDocument();
  expect(status.mock.calls.length).toBe(200);
});

it("windows large groups while counting and searching every member", async ({ onTestFinished }) => {
  vi.stubGlobal("ResizeObserver", class { observe() {} unobserve() {} disconnect() {} });
  onTestFinished(() => { vi.unstubAllGlobals(); });
  const input = props();
  input.data.members = Array.from({ length: 200 }, (_, i) =>
    member({ ...teammate, id: String(i), name: `person${i}`, displayName: `Person ${i}` }, "member"),
  );
  render(
    <MemoryRouter>
      <I18nProvider>
        <VirtuosoMockContext.Provider value={{ itemHeight: 50, viewportHeight: 500 }}>
          <SettingsPage {...input} />
        </VirtuosoMockContext.Provider>
      </I18nProvider>
    </MemoryRouter>,
  );
  expect(groups()).toContain("Active200");
  const mounted = () => document.querySelectorAll('[data-member-row="active"]').length;
  expect(mounted()).toBeGreaterThan(0);
  expect(mounted()).toBeLessThan(40);
  const main = document.querySelector<HTMLElement>(".settings-main")!;
  const trigger = document.querySelector<HTMLButtonElement>('[data-index="4"] .settings-member-more')!;
  await userEvent.setup().click(trigger);
  fireEvent.scroll(main, { target: { scrollTop: 5000 } });
  expect(document.querySelector('[data-index="100"]')).toBeInTheDocument();
  expect(document.querySelector('[data-index="2"]')).toBeNull();
  expect(screen.getByRole("menu")).toBeVisible();
  await userEvent.setup().keyboard("{Escape}");
  await waitFor(() => expect(trigger).toHaveFocus());
  expect(document.querySelector('[data-index="5"]')).toBeInTheDocument();
  fireEvent.change(screen.getByLabelText("Search by name or email"), { target: { value: "person199" } });
  expect(groups()).toEqual(["Active1"]);
  expect(mounted()).toBe(1);
  expect(screen.getByText("Person 199")).toBeVisible();
});

it.each([
  ['Suspend users…', 'Suspend', 'managed'],
  ['Change roles…', 'Save', 'suspended'],
  ['Add to teams…', 'Add', 'removed team'],
  ['Add to teams…', 'Add', 'removed member'],
  ['Update name…', 'Save', 'managed'],
  ['Erase personal data…', 'Erase personal data', 'renamed'],
  ['Remove from workspace…', 'Remove', 'owner'],
  ['Manage teams…', 'Save', 'retired team'],
  ['Revoke access…', 'Confirm', 'inactive app'],
  ['Activate user…', 'Confirm', 'active'],
])('rechecks %s on %s after a directory change (%s)', async (action, confirm, scenario) => {
  const user = userEvent.setup()
  const input = props()
  const error = vi.spyOn(toast, 'error').mockReturnValue(0)
  const page = (data: typeof input.data) => <MemoryRouter><I18nProvider><SettingsPage {...input} data={data}/></I18nProvider></MemoryRouter>
  const person = scenario === 'inactive app' ? agent : scenario === 'active' ? guest : teammate
  const before = { ...input.data, members: [...input.data.members, member({ ...teammate, id: 'second', name: 'second', email: 'second@example.test', displayName: 'Second' }, 'member')] }
  const { rerender } = render(page(before))
  try {
    if (['Suspend users…', 'Change roles…', 'Add to teams…'].includes(action)) {
      for (const name of ['teammate', 'second']) await user.click(screen.getByRole('checkbox', { name: 'Select ' + name }))
      await user.click(screen.getByRole('button', { name: 'Open command menu' }))
    } else {
      await user.click(screen.getByRole('button', { name: 'Open menu ' + person.displayName }))
    }
    await user.click(screen.getByRole('menuitem', { name: action }))
    const dialog = within(await screen.findByRole('dialog'))
    if (action.includes('teams')) await user.click(dialog.getByRole('checkbox'))
    if (action === 'Change roles…') await user.click(dialog.getByRole('radio', { name: 'Admin' }))
    if (action === 'Update name…') await user.type(dialog.getByRole('textbox'), ' edited')
    if (action === 'Erase personal data…') await user.type(dialog.getByRole('textbox'), teammate.email)
    const members = before.members.filter(m => scenario !== 'removed member' || m.user.id !== person.id).map((m): WorkspaceMember => {
      if (m.user.id !== person.id) return m
      if (scenario === 'managed') return { ...m, managedBy: 'scim' }
      if (scenario === 'owner') return { ...m, role: 'owner' }
      if (scenario === 'renamed') return { ...m, user: { ...m.user, email: 'new@example.test' } }
      if (scenario === 'active') return { ...m, status: 'active' }
      if (scenario === 'inactive app' || scenario === 'suspended') return { ...m, status: 'suspended' }
      return m
    })
    const teams = scenario === 'removed team' ? [] : scenario === 'retired team' ? [{ ...before.teams[0], retiredAt: '2026-12-28' }] : before.teams
    rerender(page({ ...before, members, teams }))
    await user.click(dialog.getByRole('button', { name: confirm }))
    for (const write of [...Object.values(api), apps.uninstallApplication]) expect(write).not.toHaveBeenCalled()
    expect(error).toHaveBeenCalledWith(expect.stringMatching(/changed/i))
    expect(screen.queryByRole('dialog')).toBeNull()
  } finally { error.mockRestore() }
})
