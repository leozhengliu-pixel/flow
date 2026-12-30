import { act, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import { I18nProvider } from "@/i18n/i18n";
import { clearSessionCaches } from "@/lib/session-cache-registry";
import { toast } from "@/lib/toast";
import { makeBootstrap, teammate, viewer } from "@/test/fixtures";
import { loadStyleRules } from "@/test/localized-styles";
import type { ImportJob, MigrationJob } from "@/types/flow";
import { ImportExportSettings } from "./advanced-settings";

const running: ImportJob = {
  id: "first", filename: "issues.csv", format: "csv", userId: viewer.id, status: "running",
  headers: [], imported: 0, errors: [], createdAt: "2026-12-01T00:00:00Z", updatedAt: "2026-12-01T00:00:00Z",
};
const done: ImportJob = { ...running, status: "completed", imported: 42, updatedAt: "2026-12-01T00:01:00Z" };
const request = vi.fn<typeof fetch>();
const advance = (ms = 700) => act(async () => { await vi.advanceTimersByTimeAsync(ms); });

beforeEach(() => {
  vi.useFakeTimers();
  vi.stubGlobal("fetch", request.mockReset().mockImplementation(async () => Response.json(running)));
});
afterEach(() => {
  vi.restoreAllMocks();
  clearSessionCaches();
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

function openImports(importJobs = [running], teams = makeBootstrap().teams) {
  const data = makeBootstrap({ importJobs, exportJobs: [], teams });
  const reload = vi.fn(async () => {});
  const page = (jobs: ImportJob[], workspace = data.workspace) => (
    <I18nProvider>
      <ImportExportSettings data={{ ...data, workspace, importJobs: jobs }} onReload={reload} />
    </I18nProvider>
  );
  const view = render(page(importJobs));
  return { ...view, reload, page };
}

function holdRequest() {
  let answer!: (response: Response) => void;
  request.mockReturnValueOnce(new Promise<Response>(resolve => { answer = resolve; }));
  return (job: ImportJob | MigrationJob) => act(async () => { answer(Response.json(job)); });
}

it("keeps one request outstanding for ten ticks, then takes turns after each answer", async () => {
  const answer = holdRequest();
  const other = { ...running, id: "second" };
  request.mockResolvedValueOnce(Response.json({ ...other, progress: 30 }));
  const { reload } = openImports([running, other]);
  await advance(7000);
  expect({ jobs: request.mock.calls.length, reloads: reload.mock.calls.length }).toEqual({ jobs: 1, reloads: 0 });
  await answer({ ...running, progress: 20 });
  await advance(699);
  expect(request).toHaveBeenCalledTimes(1);
  await advance(1);
  expect(request.mock.calls.map(([url]) => url)).toEqual(["/api/imports/first", "/api/imports/second"]);
  expect(screen.getByText("Importing 20%")).toBeVisible();
  expect(screen.getByText("Importing 30%")).toBeVisible();
  expect(reload).not.toHaveBeenCalled();
});

it("shows completion and reloads once even while workspace data still says running", async () => {
  request.mockResolvedValueOnce(Response.json(done));
  const { reload } = openImports();
  await advance();
  expect(screen.queryByText("42 imported")).toBeInTheDocument();
  await advance(10000);
  expect(request).toHaveBeenCalledTimes(1);
  expect(reload).toHaveBeenCalledTimes(1);
});

it("keeps showing progress after a temporary error and retries", async () => {
  request.mockRejectedValueOnce(new TypeError("offline")).mockResolvedValueOnce(Response.json(done));
  const { reload } = openImports();
  await advance();
  expect(screen.getByText("Importing 0%")).toBeVisible();
  expect(reload).not.toHaveBeenCalled();
  await advance();
  expect(request).toHaveBeenCalledTimes(2);
  expect(screen.getByText("42 imported")).toBeVisible();
  expect(reload).toHaveBeenCalledTimes(1);
});

it("keeps newer workspace progress while an older answer arrives and follows the remaining job", async () => {
  const answer = holdRequest();
  const second = { ...running, id: "second" };
  const { rerender, page, reload } = openImports([running, second]);
  await advance();
  rerender(page([{ ...running, updatedAt: "2026-12-01T00:00:30Z", progress: 80 }, second]));
  await answer({ ...running, progress: 10 });
  expect(screen.getByText("Importing 80%")).toBeVisible();
  rerender(page([done, second]));
  request.mockResolvedValueOnce(Response.json({ ...second, progress: 50 }));
  await advance();
  expect(request.mock.calls.map(([url]) => url)).toEqual(["/api/imports/first", "/api/imports/second"]);
  expect(screen.getByText("42 imported")).toBeVisible();
  expect(screen.getByText("Importing 50%")).toBeVisible();
  expect(reload).not.toHaveBeenCalled();
});

it.each(["close", "change workspace", "finish elsewhere"])("drops a pending answer on %s", async action => {
  const answer = holdRequest();
  const { unmount, rerender, page, reload } = openImports();
  await advance();
  if (action === "close") unmount();
  if (action === "change workspace") rerender(page([], { ...makeBootstrap().workspace, id: "two", urlKey: "two" }));
  if (action === "finish elsewhere") rerender(page([done]));
  await answer({ ...running, progress: 50 });
  await advance(7000);
  expect(request).toHaveBeenCalledTimes(1);
  expect(request.mock.calls[0][1]?.signal?.aborted).toBe(true);
  expect(reload).not.toHaveBeenCalled();
  if (action === "finish elsewhere") expect(screen.getByText("42 imported")).toBeVisible();
});

it("shares one five-second workspace refresh for other people's jobs after 404", async () => {
  const other = { ...running, userId: teammate.id };
  request.mockImplementation(async () => Response.json({}, { status: 404 }));
  const { reload, rerender, page } = openImports([other, { ...other, id: "second" }]);
  await advance();
  await advance();
  expect(request).toHaveBeenCalledTimes(2);
  await advance(4299);
  expect(reload).not.toHaveBeenCalled();
  await advance(1);
  expect(reload).toHaveBeenCalledTimes(1);
  await advance(4999);
  expect(reload).toHaveBeenCalledTimes(1);
  await advance(1);
  expect(reload).toHaveBeenCalledTimes(2);
  expect(request).toHaveBeenCalledTimes(2);
  rerender(page([{ ...done, userId: teammate.id }]));
  await advance(10000);
  expect(reload).toHaveBeenCalledTimes(2);
  expect(screen.getByText("42 imported")).toBeVisible();
});

it.each([
  ["en-US", "Importing 25%", "Waiting for mapping", "Edit mapping", "Failed · 0 imported · 1 warning", "Canceled · 0 imported"],
  ["zh-CN", "正在导入 25%", "等待映射", "编辑映射", "失败 · 已导入 0 条 · 1 条警告", "已取消 · 已导入 0 条"],
])("labels import progress and results in %s", (locale, ...labels) => {
  localStorage.setItem("flow:locale", locale);
  try {
    openImports([
      { ...running, progress: 25 },
      { ...running, id: "map", status: "mapping" },
      { ...running, id: "fail", status: "failed", errors: ["one"] },
      { ...running, id: "cancel", status: "cancelled" },
    ]);
    for (const label of labels) expect(screen.queryByText(label), label).toBeInTheDocument();
    const actions = locale === "zh-CN" ? ["继续", "重试"] : ["Resume", "Retry"];
    for (const action of actions) expect(screen.queryAllByRole("button", { name: action })).toHaveLength(2);
  } finally {
    localStorage.removeItem("flow:locale");
  }
});

it.each([
  ["en-US", "Source ID mapping", "1 row · CSV", "1 unmatched value", "Import 1 issue"],
  ["zh-CN", "来源编号映射", "1 行 · CSV", "1 个未匹配值", "导入 1 个事项"],
])("labels import fields and singular counts in %s", async (locale, label, rows, warning, action) => {
  localStorage.setItem("flow:locale", locale);
  try {
    request.mockResolvedValueOnce(Response.json({ ...running, status: "mapping", headers: ["title", "priority"], rows: [{ title: "A", priority: "unknown" }] }));
    const { container } = openImports([]);
    await act(async () => { fireEvent.change(container.querySelector('input[type="file"]')!, { target: { files: [new File([""], "issues.csv")] } }); });
    expect(screen.queryByLabelText(label), label).toBeInTheDocument();
    for (const text of [rows, warning, action]) expect(screen.queryByText(text), text).toBeInTheDocument();
  } finally {
    localStorage.removeItem("flow:locale");
  }
});

it.each([
  ["en-US", "Upload a smaller file.", "Shorten the row and upload it again.", "This import exceeds the transaction limit. Remove duplicates or correct skipped rows. Shorten long fields or split the file."],
  ["zh-CN", "请上传较小的文件。", "请缩短该行内容后重新上传。", "此次导入超过了事务大小限制。请删除重复行或更正被跳过的行，并缩短过长的字段或拆分文件。"],
])("shows safe size guidance after reopening settings in %s", (locale, batch, single, skipped) => {
  localStorage.setItem("flow:locale", locale);
  try {
    const failed: ImportJob = { ...running, status: "failed", error: "This import exceeds the transaction limit. No issues were imported." };
    const jobs = [
      { ...failed, suggestedRows: 20 },
      { ...failed, id: "large", error: "This import exceeds the transaction limit. No issues were imported. Upload a smaller file." },
      { ...failed, id: "warnings", error: "This import exceeds the transaction limit. Remove duplicates or correct skipped rows. Shorten long fields or split the file." },
      { ...failed, id: "single", rowsTotal: 1, error: "This row exceeds the transaction limit. Shorten the row and upload it again." },
      { ...failed, id: "other", error: "private database detail" },
    ];
    openImports(jobs).unmount();
    openImports(jobs);
    expect(screen.queryByText(/20 rows per file|20 行/)).toBeNull();
    expect(screen.getByText(skipped)).toBeVisible();
    expect(screen.getByText(batch, { exact: false })).toBeVisible();
    expect(screen.getByText(single, { exact: false })).toBeVisible();
    expect(screen.queryByText(/private database detail/)).toBeNull();
  } finally {
    localStorage.removeItem("flow:locale");
  }
});

const mappingRefusal = "This change exceeds the configured transaction limit. Nothing was changed. Simplify the column mapping and try again.";
it.each([
  ["en-US", "This change exceeds the configured transaction limit. Nothing was changed. Upload a smaller file.", "This change exceeds the configured transaction limit. Nothing was changed. Upload a smaller file."],
  ["en-US", mappingRefusal, mappingRefusal],
  ["zh-CN", mappingRefusal, "此次写入超过了事务大小限制，未保存任何更改。请简化列映射后重试。"],
])("reports a refused commit once and keeps the mapping open in %s for %s", async (locale, reason, expected) => {
  localStorage.setItem("flow:locale", locale);
  const show = vi.spyOn(toast, "error").mockReturnValue("size");
  try {
    request.mockResolvedValueOnce(Response.json({ ...running, status: "mapping", headers: ["title"], rows: [{ title: "A" }] }))
      .mockResolvedValueOnce(Response.json({ error: reason, code: "INVALID_INPUT" }, { status: 413 }));
    const { container } = openImports([]);
    await act(async () => { fireEvent.change(container.querySelector('input[type="file"]')!, { target: { files: [new File([""], "issues.csv")] } }); });
    const submit = screen.getByRole("button", { name: locale === "zh-CN" ? "导入 1 个事项" : "Import 1 issue" });
    await act(async () => { fireEvent.click(submit); });
    await advance(5000);
    expect(show).toHaveBeenCalledWith(expected);
    expect(submit).toBeVisible();
    expect(request).toHaveBeenCalledTimes(2);
  } finally {
    show.mockRestore();
    localStorage.removeItem("flow:locale");
  }
});

it.each([
  ["en-US", "Retry", 40, "40 rows · CSV", "Import 40 issues", "Row checks are unavailable for saved imports."],
  ["en-US", "Resume", 1, "1 row · CSV", "Import 1 issue", "Row checks are unavailable for saved imports."],
  ["zh-CN", "继续", 40, "40 行 · CSV", "导入 40 个事项", "无法检查已保存的导入文件中的各行。"],
] as const)("uses the saved row count after reload in %s on %s", async (locale, action, rowsTotal, count, submit, hint) => {
  localStorage.setItem("flow:locale", locale);
  try {
    const saved: ImportJob = { ...running, status: "failed", headers: ["title"], mapping: { title: "title" }, rowsTotal };
    openImports([saved]).unmount();
    openImports([saved]);
    request.mockResolvedValueOnce(Response.json({ ...saved, status: "mapping" }));
    await act(async () => { fireEvent.click(screen.getByRole("button", { name: action })); });
    expect(screen.getByText(count)).toBeVisible();
    expect(screen.getByRole("button", { name: submit })).toBeEnabled();
    expect(screen.getByText(hint)).toBeVisible();
    expect(request).toHaveBeenCalledOnce();
  } finally {
    localStorage.removeItem("flow:locale");
  }
});

it("keeps single-row advice off older failures with many input rows", () => {
  const failed: ImportJob = { ...running, status: "failed", rowsTotal: 3500, error: "This row exceeds the transaction limit. Shorten the row and upload it again." };
  openImports([failed]);
  expect(screen.queryByText(/Shorten the row/)).toBeNull();
  expect(screen.getByText(/This import exceeds the transaction limit/)).toBeVisible();
});

const saved: ImportJob = {
  ...running, status: "mapping", headers: ["Title", "Summary", "Notes"],
  rows: [{ Title: "A", Summary: "B", Notes: "Details" }], mapping: { title: "Summary", description: "Notes" },
};

function chooseColumn(field: string, column: string) {
  fireEvent.keyDown(screen.getByLabelText(field + " mapping"), { key: "Enter" });
  fireEvent.click(screen.getByRole("option", { name: column }));
}

const [defaultTeam] = makeBootstrap().teams;
const secondTeam = { ...defaultTeam, id: "team-2", name: "Second team" };

it("lets a waiting CSV filename wrap beside Edit mapping", () => {
  const filename = "customer_requests_2026.csv";
  openImports([{ ...saved, filename }]);
  loadStyleRules("components/settings/advanced-settings", ".advanced-job");
  expect(screen.getByText("Edit mapping")).toBeVisible();
  expect(getComputedStyle(screen.getByText(filename)).overflowWrap).toBe("anywhere");
});

it("shows and queues the saved CSV team even when another team comes first", async () => {
  openImports([{ ...saved, teamId: secondTeam.id }], [defaultTeam, secondTeam]);
  fireEvent.click(screen.getByText("Edit mapping"));
  expect.soft(screen.queryByText(secondTeam.name)).toBeInTheDocument();
  expect(screen.queryByLabelText("Target team")).toBeNull();
  await act(async () => { fireEvent.click(screen.getByText("Import 1 issue")); });
  expect(JSON.parse(String(request.mock.calls[0][1]?.body)).teamId).toBe(secondTeam.id);
});

it("requires a visible replacement for an unavailable CSV team", async () => {
  const job = { ...saved, teamId: "removed" };
  const teams = [defaultTeam, secondTeam];
  const view = openImports([job], teams);
  fireEvent.click(screen.getByText("Edit mapping"));
  expect(screen.getByText("Import 1 issue")).toBeDisabled();
  fireEvent.click(screen.getByText("Import 1 issue"));
  expect(request).not.toHaveBeenCalled();
  const picker = screen.getByLabelText("Target team");
  expect(picker).toHaveTextContent("Select a team");
  loadStyleRules("components/settings/advanced-settings", ".advanced-import-mapping");
  const captionWidth = getComputedStyle(screen.getByText("Target team")).width;
  expect(getComputedStyle(screen.getByText("Select a team")).width).not.toBe(captionWidth);
  fireEvent.keyDown(picker, { key: "Enter" });
  fireEvent.click(screen.getByRole("option", { name: secondTeam.name }));
  expect(picker).toHaveTextContent(secondTeam.name);
  view.unmount();
  openImports([job], teams);
  fireEvent.click(screen.getByText("Edit mapping"));
  expect(screen.getByLabelText("Target team")).toHaveTextContent(secondTeam.name);
  await act(async () => { fireEvent.click(screen.getByText("Import 1 issue")); });
  expect(JSON.parse(String(request.mock.calls[0][1]?.body)).teamId).toBe(secondTeam.id);
});

it("blocks CSV queueing when no teams are available", () => {
  openImports([saved], []);
  fireEvent.click(screen.getByText("Edit mapping"));
  expect(screen.getByText("Import 1 issue")).toBeDisabled();
  expect(screen.getByText("No teams")).toBeVisible();
  expect(request).not.toHaveBeenCalled();
});

it.each([
  [42, undefined, "42 rows · CSV", "Import 42 issues"],
  [1, undefined, "1 row · CSV", "Import 1 issue"],
  [2, saved.rows, "2 rows · CSV", "Import 2 issues"],
] as const)("shows the stored CSV total of %i in the summary and import button", (rowsTotal, rows, summary, action) => {
  const job = { ...saved, rowsTotal, rows };
  openImports([job]);
  fireEvent.click(screen.getByText("Edit mapping"));
  expect.soft(screen.queryByText(summary)).toBeInTheDocument();
  expect(screen.queryByRole("button", { name: action })).toBeEnabled();
});

it("names every missing CSV column by field and blocks queueing until all are corrected", async () => {
  openImports([{ ...saved, mapping: { title: "Old summary", description: "Old notes" } }]);
  fireEvent.click(screen.getByText("Edit mapping"));
  const queue = screen.getByText("Import 1 issue");
  expect(queue).toBeDisabled();
  expect(screen.getByText("Missing column for Title")).toBeVisible();
  expect(screen.getByText("Missing column for Description")).toBeVisible();
  chooseColumn("Title", "Summary");
  expect(screen.queryByText("Missing column for Title")).toBeNull();
  expect(screen.getByText("Missing column for Description")).toBeVisible();
  expect(queue).toBeDisabled();
  fireEvent.click(queue);
  expect(request).not.toHaveBeenCalled();
  chooseColumn("Description", "Do not import");
  expect(screen.queryByText("Missing column for Description")).toBeNull();
  expect(queue).toBeEnabled();
  await act(async () => { fireEvent.click(queue); });
  expect(JSON.parse(String(request.mock.calls[0][1]?.body)).mapping).toEqual({ title: "Summary", description: "" });
});

it("lets a missing CSV column be cleared even for a field outside the current list", () => {
  openImports([{ ...saved, mapping: { ...saved.mapping, custom: "Old column" } }]);
  fireEvent.click(screen.getByText("Edit mapping"));
  expect(screen.getByText("Import 1 issue")).toBeDisabled();
  expect(screen.getByText("Missing column for custom")).toBeVisible();
  chooseColumn("custom", "Do not import");
  expect(screen.getByText("Import 1 issue")).toBeEnabled();
});

it("checks a CSV draft against the headers offered after reopening", () => {
  const view = openImports([saved]);
  fireEvent.click(screen.getByText("Edit mapping"));
  chooseColumn("Title", "Title");
  view.unmount();
  openImports([{ ...saved, headers: ["Summary", "Notes"] }]);
  fireEvent.click(screen.getByText("Edit mapping"));
  expect(screen.getByText("Import 1 issue")).toBeDisabled();
  expect(screen.getByText("Missing column for Title")).toBeVisible();
  chooseColumn("Title", "Summary");
  expect(screen.getByText("Import 1 issue")).toBeEnabled();
});

it("reopens a refused CSV mapping after remount and queues the same job without uploading", async () => {
  const error = vi.spyOn(toast, "error").mockReturnValue("error");
  const view = openImports([saved]);
  fireEvent.click(screen.getByText("Edit mapping"));
  expect(screen.getByLabelText("Title mapping")).toHaveTextContent("Summary");
  chooseColumn("Title", "Title");
  request.mockResolvedValueOnce(Response.json({ error: "Import too large" }, { status: 413 }));
  await act(async () => { fireEvent.click(screen.getByText("Import 1 issue")); });
  expect(error).toHaveBeenCalledWith("Import too large");
  expect(JSON.parse(String(request.mock.calls[0][1]?.body)).mapping).toEqual({ title: "Title", description: "Notes" });
  expect(view.reload).not.toHaveBeenCalled();
  expect(screen.getByLabelText("Title mapping")).toHaveTextContent("Title");
  view.unmount();

  const { reload } = openImports([{ ...saved }]);
  fireEvent.click(screen.getByText("Edit mapping"));
  expect(screen.getByLabelText("Title mapping")).toHaveTextContent("Title");
  chooseColumn("Description", "Do not import");
  await act(async () => { fireEvent.click(screen.getByText("Import 1 issue")); });
  expect(request.mock.calls.map(([url]) => url)).toEqual(["/api/imports/first/commit", "/api/imports/first/commit"]);
  expect(JSON.parse(String(request.mock.calls[1][1]?.body))).toEqual({
    mapping: { title: "Title", description: "" }, teamId: "team-1",
  });
  expect(reload).toHaveBeenCalledOnce();
  expect(screen.queryByText("Edit mapping")).toBeNull();
  expect(screen.queryByLabelText("Title mapping")).toBeNull();
});

it("keeps separate CSV choices for two jobs and the same job ID in another workspace", async () => {
  const upload = { ...saved, id: "upload", mapping: undefined };
  const other = { ...saved, id: "other", filename: "other.csv" };
  const { container, rerender, page } = openImports([other]);
  request.mockResolvedValueOnce(Response.json(upload));
  await act(async () => {
    fireEvent.change(container.querySelector('input[type="file"]')!, { target: { files: [new File([""], upload.filename)] } });
  });
  rerender(page([upload, other]));
  chooseColumn("Title", "Notes");
  fireEvent.click(screen.getByText("Edit mapping"));
  expect(screen.getByLabelText("Title mapping")).toHaveTextContent("Summary");
  chooseColumn("Title", "Title");
  fireEvent.click(screen.getByText("Edit mapping"));
  expect(screen.getByLabelText("Title mapping")).toHaveTextContent("Notes");

  rerender(page([other], { ...makeBootstrap().workspace, id: "two", urlKey: "two" }));
  expect(screen.queryByLabelText("Title mapping")).toBeNull();
  fireEvent.click(screen.getByText("Edit mapping"));
  expect(screen.getByLabelText("Title mapping")).toHaveTextContent("Summary");
  chooseColumn("Title", "Notes");
  rerender(page([other]));
  fireEvent.click(screen.getByText("Edit mapping"));
  expect(screen.getByLabelText("Title mapping")).toHaveTextContent("Title");
  expect(request).toHaveBeenCalledOnce();
});

it("opens an older waiting CSV from its saved mapping when the page has no drafts", () => {
  const recent = Array.from({ length: 5 }, (_, index) => ({ ...done, id: String(index) }));
  const view = openImports([...recent, saved]);
  fireEvent.click(screen.getByText("Edit mapping"));
  chooseColumn("Title", "Title");
  expect(screen.getByLabelText("Title mapping")).toHaveTextContent("Title");
  view.unmount();
  clearSessionCaches();
  openImports([saved]);
  fireEvent.click(screen.getByText("Edit mapping"));
  expect(screen.getByLabelText("Title mapping")).toHaveTextContent("Summary");
});

it.each(["Resume", "Retry", "upload"])("keeps Edit mapping selected after a late CSV %s", async action => {
  const other = { ...saved, id: "other", filename: "other.csv", teamId: defaultTeam.id };
  const { container, reload } = openImports([{ ...saved, status: "failed" }, other], [defaultTeam, secondTeam]);
  const finish = holdRequest();
  if (action === "upload") {
    fireEvent.change(container.querySelector('input[type="file"]')!, { target: { files: [new File([""], "new.csv")] } });
  } else fireEvent.click(screen.getByText(action));
  fireEvent.click(screen.getByText("Edit mapping"));
  chooseColumn("Title", "Title");
  await finish({ ...saved, id: action === "upload" ? "new" : saved.id, teamId: secondTeam.id });
  expect(reload).toHaveBeenCalledOnce();
  expect(screen.getByLabelText("Title mapping")).toHaveTextContent("Title");
  await act(async () => { fireEvent.click(screen.getByText("Import 1 issue")); });
  expect(request.mock.calls[1][0]).toBe("/api/imports/other/commit");
  expect(JSON.parse(String(request.mock.calls[1][1]?.body)).teamId).toBe(defaultTeam.id);
});

it("keeps the latest CSV opening action when replies arrive in reverse order", async () => {
  const { container, reload } = openImports([{ ...saved, status: "failed" }]);
  const resume = holdRequest();
  fireEvent.click(screen.getByText("Resume"));
  const upload = holdRequest();
  fireEvent.change(container.querySelector('input[type="file"]')!, { target: { files: [new File([""], "new.csv")] } });
  await upload({ ...saved, id: "new", mapping: { title: "Notes" } });
  await resume(saved);
  expect(reload).toHaveBeenCalledTimes(2);
  expect(screen.getByLabelText("Title mapping")).toHaveTextContent("Notes");
});

it("keeps the other CSV open when the first job finishes queueing", async () => {
  const other = { ...saved, id: "other", filename: "other.csv", mapping: { title: "Notes" } };
  const { rerender, page } = openImports([saved, other]);
  fireEvent.click(screen.getAllByText("Edit mapping")[0]);
  const finish = holdRequest();
  fireEvent.click(screen.getByText("Import 1 issue"));
  fireEvent.click(screen.getByText("Edit mapping"));
  await finish(running);
  expect(screen.getByLabelText("Title mapping")).toHaveTextContent("Notes");
  rerender(page([running, { ...done, id: other.id }]));
  expect(screen.queryByLabelText("Title mapping")).toBeNull();
  expect(screen.queryByText("Edit mapping")).toBeNull();
});

const first: MigrationJob = {
  ...running, filename: "first.json", source: "flow", target: "flow", targetTeamId: "team-1",
  status: "mapping", phase: "review", progress: 0, counts: {}, mappings: [],
};
const second = { ...first, id: "second", filename: "second.json", targetTeamId: "team-2", createdAt: "2026-12-01T00:01:00Z" };
const third = { ...first, id: "third", filename: "third.json", createdAt: "2026-12-01T00:02:00Z" };

function openMigration(head = first) {
  const data = makeBootstrap({ importJobs: [], exportJobs: [] });
  data.teams.push({ ...data.teams[0], id: "team-2", name: "Second team" });
  const reload = vi.fn(async () => {});
  const page = (migrationJobs: MigrationJob[], workspace = data.workspace) => (
    <I18nProvider>
      <ImportExportSettings data={{ ...data, workspace, migrationJobs }} onReload={reload} />
    </I18nProvider>
  );
  const view = render(page([head]));
  const choose = (job: MigrationJob) => fireEvent.change(view.container.querySelector('.migration-assistant input[type="file"]')!, {
    target: { files: [new File(["{}"], job.filename)] },
  });
  return { ...view, reload, page, choose };
}

it("keeps the chosen migration and team through stale refreshes and accepts a newer job", async () => {
  const { page, rerender, reload, choose } = openMigration();
  const preview = holdRequest();
  choose(second);
  await preview(second);
  rerender(page([{ ...first }]));
  expect(screen.queryByText(second.filename)).toBeVisible();
  expect(reload).toHaveBeenCalledOnce();
  const execute = holdRequest();
  fireEvent.click(screen.getByText("Start migration"));
  expect(request.mock.calls[1][0]).toBe("/api/migrations/second/execute");
  expect(JSON.parse(String(request.mock.calls[1][1]?.body))).toEqual({ target: "flow", targetTeamId: "team-2" });
  rerender(page([second, first]));
  rerender(page([first]));
  expect(screen.queryByText(second.filename)).toBeVisible();
  rerender(page([third, second, first]));
  await execute({ ...second, status: "completed" });
  expect(screen.queryByText(third.filename)).toBeVisible();
  expect(screen.getByLabelText("Target team")).toHaveTextContent("Test team");
});

it("ignores an earlier migration preview that answers last", async () => {
  const { choose, reload } = openMigration();
  const earlier = holdRequest();
  choose(second);
  const later = holdRequest();
  choose(third);
  await later(third);
  await earlier(second);
  expect(screen.queryByText(third.filename)).toBeVisible();
  expect(reload).toHaveBeenCalledOnce();
});

it("leaves a new workspace empty when a migration preview answers for the last workspace", async () => {
  const { choose, page, rerender, reload } = openMigration();
  const preview = holdRequest();
  choose(second);
  rerender(page([], { ...makeBootstrap().workspace, id: "two", urlKey: "two" }));
  await preview(second);
  expect(screen.queryByText("Start migration")).toBeNull();
  expect(reload).not.toHaveBeenCalled();
});

it("executes the chosen migration even when its creation time precedes the displaced head", async () => {
  const { choose, page, rerender, reload } = openMigration(second);
  const skewed = { ...third, targetTeamId: undefined, createdAt: "2026-12-01T00:00:59Z" };
  const preview = holdRequest();
  choose(skewed);
  await preview(skewed);
  rerender(page([skewed, second]));
  rerender(page([second]));
  const execute = holdRequest();
  fireEvent.click(screen.getByText("Start migration"));
  expect(request.mock.calls[1][0]).toBe("/api/migrations/third/execute");
  expect(JSON.parse(String(request.mock.calls[1][1]?.body))).toEqual({ target: "flow", targetTeamId: "team-1" });
  expect(screen.queryByText(third.filename)).toBeVisible();
  expect(reload).toHaveBeenCalledOnce();
  await execute({ ...skewed, status: "completed" });
});

it("accepts an unseen migration head regardless of its creation time", () => {
  const { page, rerender } = openMigration(second);
  rerender(page([first, second]));
  expect(screen.queryByText(first.filename)).toBeVisible();
  rerender(page([second]));
  expect(screen.queryByText(first.filename)).toBeVisible();
});

it.each(["before", "after"])("ignores a superseded migration on refresh %s its response", async order => {
  const { choose, page, rerender } = openMigration();
  const earlier = holdRequest();
  choose(third);
  const later = holdRequest();
  choose(second);
  await later(second);
  rerender(page([second, first]));
  if (order === "after") await earlier(third);
  rerender(page([third, second, first]));
  expect(screen.queryByText(second.filename)).toBeVisible();
  if (order === "before") await earlier(third);
  rerender(page([{ ...third }, second, first]));
  expect(screen.queryByText(second.filename)).toBeVisible();
  expect(screen.getByLabelText("Target team")).toHaveTextContent("Second team");
});
