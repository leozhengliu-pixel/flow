import { act, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import { I18nProvider } from "@/i18n/i18n";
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
