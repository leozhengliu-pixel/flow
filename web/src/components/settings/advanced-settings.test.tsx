import { act, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import { I18nProvider } from "@/i18n/i18n";
import { toast } from "@/lib/toast";
import { makeBootstrap, teammate, viewer } from "@/test/fixtures";
import type { ImportJob } from "@/types/flow";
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
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

function openImports(importJobs = [running]) {
  const data = makeBootstrap({ importJobs, exportJobs: [] });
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
  return (job: ImportJob) => act(async () => { answer(Response.json(job)); });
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
  ["en-US", "Importing 25%", "Waiting for mapping", "Failed · 0 imported · 1 warning", "Canceled · 0 imported"],
  ["zh-CN", "正在导入 25%", "等待映射", "失败 · 已导入 0 条 · 1 条警告", "已取消 · 已导入 0 条"],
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
  ["en-US", "Source ID mapping", "1 row · CSV", "1 unmatched value", "Import from 1 row"],
  ["zh-CN", "来源编号映射", "1 行 · CSV", "1 个未匹配值", "从 1 行数据导入"],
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
  ["en-US", "Upload a smaller file.", "Shorten the row or simplify the mapping and try again.", "This import exceeds the transaction limit. Remove duplicates or correct skipped rows. Shorten long fields or split the file."],
  ["zh-CN", "请上传较小的文件。", "请缩短该行内容或简化列映射后重试。", "此次导入超过了事务大小限制。请删除重复行或更正被跳过的行，并缩短过长的字段或拆分文件。"],
])("shows safe size guidance after reopening settings in %s", (locale, batch, single, skipped) => {
  localStorage.setItem("flow:locale", locale);
  try {
    const failed: ImportJob = { ...running, status: "failed", error: "This import exceeds the transaction limit. No issues were imported." };
    const jobs = [
      { ...failed, suggestedRows: 20 },
      { ...failed, id: "large", error: "This import exceeds the transaction limit. No issues were imported. Upload a smaller file." },
      { ...failed, id: "warnings", error: "This import exceeds the transaction limit. Remove duplicates or correct skipped rows. Shorten long fields or split the file." },
      { ...failed, id: "single", rowsTotal: 1, error: "This one-row import exceeds the transaction limit. Shorten the row or simplify the mapping and try again." },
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
    const submit = screen.getByRole("button", { name: locale === "zh-CN" ? "从 1 行数据导入" : "Import from 1 row" });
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
  ["en-US", "Retry", 40, "40 rows · CSV", "Import from 40 rows", "Row checks are unavailable in this preview because the response omitted the rows."],
  ["en-US", "Resume", 1, "1 row · CSV", "Import from 1 row", "Row checks are unavailable in this preview because the response omitted the rows."],
  ["zh-CN", "继续", 40, "40 行 · CSV", "从 40 行数据导入", "由于响应中未包含行数据，此预览无法进行逐行检查。"],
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
