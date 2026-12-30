import { clearSessionCaches } from "@/lib/session-cache-registry";
import { InboxAppPage } from "@/components/inbox/inbox-app-page";
import { DiffView } from "./diff-view";
import { useLayoutEffect, useState } from "react";
import { createMemoryRouter, RouterProvider } from "react-router-dom";
import { onTestFinished } from "vitest";
import * as dialogs from "@/components/ui/action-dialog-service";
import { EmbeddedReview } from "./embedded-review";
import { useRouteNavigation } from "@/hooks/use-route-navigation"
import { Editor } from "@tiptap/core";
import { editorViewport } from "@/test/editor-viewport";
import { ReviewThread } from "./review-thread";
import { targetCommentHash } from "@/lib/review-comment-navigation"
import { parseAppRoute, reviewPath } from "@/lib/app-routes"
import { act, fireEvent, render as renderUI, screen, waitFor } from "@testing-library/react";
import { BrowserRouter, Link, MemoryRouter, useLocation } from 'react-router-dom';
import type { ReactNode } from 'react';
import userEvent from "@testing-library/user-event";
import { VirtuosoMockContext } from "react-virtuoso";
import { beforeEach, expect, it, vi } from "vitest";

import { BackgroundReviewProcessor } from "@/lib/background-review-processor";

import { I18nProvider } from "@/i18n/i18n";
import { makeBootstrap, viewer, teammate } from "@/test/fixtures";
import type { CodeReview } from "@/types/flow";

const api = vi.hoisted(() => ({
  commentOnReview: vi.fn(),
  importReviews: vi.fn(),
  syncReview: vi.fn(),
  resolveReviewThread: vi.fn(),
  submitReview: vi.fn(),
  updateReview: vi.fn(),
  updateUserSettings: vi.fn(),
  toggleReviewReaction: vi.fn(),
  uploadReviewCommentAttachment: vi.fn(),
}));
vi.mock("@/lib/api", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/lib/api")>()),
  ...api,
}));

import { ReviewsPage } from "./reviews-page";
const render = (ui: ReactNode) => renderUI(<MemoryRouter>{ui}</MemoryRouter>);
beforeEach(() => {
  localStorage.clear();
  BackgroundReviewProcessor.resetForTests();
  api.updateUserSettings.mockReset().mockResolvedValue({});
});

it('offers the desktop onboarding actions and keeps both code hosts available', async () => {
  const user = userEvent.setup();
  const onNavigate = vi.fn();
  render(<I18nProvider><ReviewsPage data={makeBootstrap({ reviews: [], integrationConnections: [] })} view="for-you" onNavigate={onNavigate} onReload={vi.fn().mockResolvedValue(undefined)}/></I18nProvider>);
  await user.click(screen.getByRole('button', { name: 'Get started' }));
  expect(onNavigate).toHaveBeenCalledWith('/workspace/settings/integrations/github');
  expect(screen.getByRole('button', { name: 'Connect personal GitHub account' })).toBeVisible();
  expect(screen.getByRole('button', { name: 'Connect GitLab' })).toBeVisible();
  for (const title of ['Guided reviews', 'Review inbox', 'GitHub sync', 'Iterate']) expect(screen.getByRole('heading', { name: title })).toBeVisible();
  expect(screen.getByRole('link', { name: 'Learn more' })).toHaveAttribute('href', 'https://github.com/leozhengliu-pixel/flow/blob/main/docs/code-scanning-review.md');
  expect(screen.getByRole('img', { name: 'Review preview' })).toBeVisible();
  await user.click(screen.getByRole('button', { name: 'Connect personal GitHub account' }));
  expect(onNavigate).toHaveBeenLastCalledWith('/workspace/settings/integrations/github');
  await user.click(screen.getByRole('button', { name: 'Connect GitLab' }));
  expect(onNavigate).toHaveBeenLastCalledWith('/workspace/settings/integrations/gitlab');
});

it('persists review opt-out and returns to Agent', async () => {
  const user = userEvent.setup();
  const onNavigate = vi.fn(), onReload = vi.fn().mockResolvedValue(undefined);
  render(<I18nProvider><ReviewsPage data={makeBootstrap({ reviews: [], integrationConnections: [] })} view="for-you" onNavigate={onNavigate} onReload={onReload}/></I18nProvider>);
  await user.click(screen.getByRole('button', { name: "I don't do code review" }));
  await waitFor(() => expect(api.updateUserSettings).toHaveBeenCalledWith({ codeReviewsEnabled: false }));
  expect(onReload).toHaveBeenCalled();
  expect(onNavigate).toHaveBeenCalledWith('/workspace/agent');
});

const review: CodeReview = {
  id: "review-1",
  slugId: "review-one",
  provider: "github",
  externalId: "github-1",
  number: 33,
  title: "Improve release workflow",
  description: "Align the release workflow and add coverage.",
  status: "open",
  repositoryOwner: "flow",
  repositoryName: "flow",
  url: "https://github.com/flow/flow/pull/33",
  author: teammate,
  reviewerIds: [viewer.id],
  teamReviewers: [],
  issueIds: [],
  baseBranch: "main",
  headBranch: "feature/release",
  branchState: "upToDate",
  additions: 1,
  deletions: 1,
  commitCount: 1,
  checks: [],
  files: [],
  events: [
    {
      id: "opened",
      type: "opened",
      actor: teammate,
      createdAt: "2026-09-01T00:00:00.000Z",
    },
    {
      id: "requested",
      type: "review_requested",
      body: viewer.displayName,
      actor: teammate,
      createdAt: "2026-09-01T00:01:00.000Z",
    },
  ],
  favorite: false,
  draft: false,
  quickToReview: false,
  createdAt: "2026-09-01T00:00:00.000Z",
  updatedAt: "2026-09-01T00:01:00.000Z",
};

it("renders provider review activity and submits the compact comment composer", async () => {
  const user = userEvent.setup();
  api.commentOnReview.mockResolvedValue(review);
  render(
    <I18nProvider>
      <ReviewsPage
        data={makeBootstrap({
          viewer,
          users: [viewer, teammate],
          reviews: [review],
          userSettings: {},
          integrationConnections: [
            { id: "github", provider: "github" },
          ] as never[],
        })}
        view="for-you"
        review={review}
        onNavigate={vi.fn()}
        onReload={vi.fn().mockResolvedValue(undefined)}
        onOpenSidebar={vi.fn()}
      />
    </I18nProvider>,
  );

  expect(screen.getByText(/Opened by/)).toBeVisible();
  expect(screen.getByText(/with 1 commit/)).toBeVisible();
  expect(screen.getByText(/requested review from/)).toBeVisible();
  expect(screen.getByRole("complementary", { name: "Review details" })).toBeVisible();
  expect(screen.getByRole("button", { name: "Copy URL" })).toBeVisible();
  expect(
    screen.getByRole("button", { name: "Review diff in full window" }),
  ).toBeVisible();

  const comment = screen.getByRole("textbox", { name: "Comment" });
  await user.type(comment, "Looks good");
  await user.click(screen.getByRole("button", { name: "Submit comment" }));
  expect(api.commentOnReview).toHaveBeenCalledWith(review.id, "Looks good");
});

it("switches the review detail into the full-window two-column layout", async () => {
  const user = userEvent.setup();
  render(
    <I18nProvider>
      <ReviewsPage
        data={makeBootstrap({
          viewer,
          users: [viewer, teammate],
          reviews: [review],
          userSettings: {},
          integrationConnections: [
            { id: "github", provider: "github" },
          ] as never[],
        })}
        view="for-you"
        review={review}
        onNavigate={vi.fn()}
        onReload={vi.fn().mockResolvedValue(undefined)}
        onOpenSidebar={vi.fn()}
      />
    </I18nProvider>,
  );
  await user.click(
    screen.getByRole("button", { name: "Review diff in full window" }),
  );
  expect(
    document
      .querySelector(".reviews-workspace")
      ?.classList.contains("is-full-window"),
  ).toBe(true);
  expect(
    screen.getByRole("button", { name: "Exit full window" }),
  ).toHaveAttribute("aria-pressed", "true");
  expect(
    screen.getByRole("complementary", { name: "Review details" }),
  ).toBeVisible();
});

it("uses merge-request identifiers and actions for GitLab reviews", async () => {
  const gitlabReview: CodeReview = {
    ...review,
    id: "review-gitlab",
    slugId: "review-gitlab",
    provider: "gitlab",
    externalId: "44001",
    number: 27,
    repositoryOwner: "acme",
    repositoryName: "platform/api",
    url: "https://gitlab.example.com/acme/platform/api/-/merge_requests/27",
  };
  render(
    <I18nProvider>
      <ReviewsPage
        data={makeBootstrap({
          viewer,
          users: [viewer, teammate],
          reviews: [gitlabReview],
          userSettings: {},
          integrationConnections: [
            { id: "gitlab", provider: "gitlab" },
          ] as never[],
        })}
        view="for-you"
        review={gitlabReview}
        onNavigate={vi.fn()}
        onReload={vi.fn().mockResolvedValue(undefined)}
        onOpenSidebar={vi.fn()}
      />
    </I18nProvider>,
  );

  expect(screen.getByRole("heading", { level: 2, name: "Improve release workflow" })).toBeVisible();
  expect(screen.getByText("platform/api!27")).toBeVisible();
  expect(screen.getByRole("button", { name: "merge request actions" })).toBeVisible();
});

it("renders split and unified diff rows and posts an inline comment", async () => {
  const user = userEvent.setup();
  api.commentOnReview.mockResolvedValue(review);
  const reviewWithDiff: CodeReview = {
    ...review,
    files: [
      {
        path: "src/index.ts",
        status: "modified",
        additions: 1,
        deletions: 1,
        patch: "@@ -1,2 +1,2 @@\n const value = 1;\n-const answer = value;\n+const answer = value + 1;",
      },
    ],
  };
  render(
    <I18nProvider>
      <ReviewsPage
        data={makeBootstrap({
          viewer,
          users: [viewer, teammate],
          reviews: [reviewWithDiff],
          userSettings: {},
          integrationConnections: [{ id: "github", provider: "github" }] as never[],
        })}
        view="for-you"
        review={reviewWithDiff}
        tab="changes"
        onNavigate={vi.fn()}
        onReload={vi.fn().mockResolvedValue(undefined)}
        onOpenSidebar={vi.fn()}
      />
    </I18nProvider>,
  );

  // Unified is the default layout; Split lives in the diff display options.
  await user.click(screen.getByRole("button", { name: "Display options" }));
  expect(screen.getByRole("button", { name: "Unified" })).toHaveAttribute("aria-pressed", "true");
  // Beside the review list there is no room for two columns: Split is disabled and the diff stays unified.
  expect(screen.getByRole("button", { name: "Split" })).toHaveAttribute("aria-disabled", "true");
  await user.click(screen.getByRole("button", { name: "Split" }));
  expect(screen.getByRole("button", { name: "Split" })).toHaveAttribute("aria-pressed", "false");
  expect(screen.getByRole("button", { name: "Unified" })).toHaveAttribute("aria-pressed", "true");
  await waitFor(() =>
    expect(
      screen.getByText(
        (_text, element) =>
          element?.tagName === "CODE" &&
          element.textContent === "const answer = value + 1;",
      ),
    ).toBeVisible(),
  );
  await user.click(screen.getByRole("button", { name: "Unified" }));
  expect(screen.getByRole("button", { name: "Unified" })).toHaveAttribute(
    "aria-pressed",
    "true",
  );
  await user.click(screen.getAllByRole("button", { name: /Comment on line/ })[0]);
  await user.type(screen.getByRole("textbox", { name: "Inline comment" }), "Please add a test");
  await user.click(screen.getByRole("button", { name: "Comment" }));
  await waitFor(() =>
    expect(api.commentOnReview).toHaveBeenCalledWith(review.id, "Please add a test", {
      path: "src/index.ts",
      line: 1,
      side: "RIGHT",
    }),
  );
});

it("reports quick-approve failures and unlocks the action", async () => {
  const user = userEvent.setup();
  api.submitReview.mockRejectedValueOnce(new Error("provider unavailable"));
  render(
    <I18nProvider>
      <ReviewsPage
        data={makeBootstrap({
          viewer,
          users: [viewer, teammate],
          reviews: [review],
          userSettings: {},
          integrationConnections: [{ id: "github", provider: "github" }] as never[],
        })}
        view="for-you"
        review={review}
        onNavigate={vi.fn()}
        onReload={vi.fn().mockResolvedValue(undefined)}
        onOpenSidebar={vi.fn()}
      />
    </I18nProvider>,
  );

  await user.click(screen.getByRole("button", { name: "pull request actions" }));
  await user.click(await screen.findByRole("menuitem", { name: /Quick approve/ }));
  await waitFor(() => expect(api.submitReview).toHaveBeenCalledWith(review.id, { decision: "approve", body: "" }));
  await user.click(screen.getByRole("button", { name: "pull request actions" }));
  expect(await screen.findByRole("menuitem", { name: /Quick approve/ })).not.toHaveAttribute("data-disabled");
});

it("keeps a review comment available when posting fails", async () => {
  const user = userEvent.setup();
  api.commentOnReview.mockRejectedValueOnce(new Error("network unavailable"));
  render(
    <I18nProvider>
      <ReviewsPage
        data={makeBootstrap({
          viewer,
          users: [viewer, teammate],
          reviews: [review],
          userSettings: {},
          integrationConnections: [{ id: "github", provider: "github" }] as never[],
        })}
        view="for-you"
        review={review}
        onNavigate={vi.fn()}
        onReload={vi.fn().mockResolvedValue(undefined)}
        onOpenSidebar={vi.fn()}
      />
    </I18nProvider>,
  );

  const comment = screen.getByRole("textbox", { name: "Comment" });
  await user.type(comment, "Please check the migration");
  await user.click(screen.getByRole("button", { name: "Submit comment" }));
  await waitFor(() => expect(api.commentOnReview).toHaveBeenCalledWith(review.id, "Please check the migration"));
  expect(comment).toHaveValue("Please check the migration");
});

function renderReviewList(reviews: CodeReview[], view: 'for-you' | 'created' = 'for-you') {
  return render(<I18nProvider><ReviewsPage data={makeBootstrap({ viewer, users: [viewer, teammate], reviews, teamMembers: [], userSettings: {}, integrationConnections: [{ id: 'github', provider: 'github' }] as never[] })} view={view} onNavigate={vi.fn()} onReload={vi.fn().mockResolvedValue(undefined)} onOpenSidebar={vi.fn()}/></I18nProvider>);
}

it('keeps the incoming badge stable when the selected view changes', () => {
  const own = { ...review, author: viewer, reviewerIds: [] };
  const { unmount } = renderReviewList([own], 'created');
  expect(document.querySelector('.reviews-tabs a:first-child .reviews-tab-count')).toBeNull();
  unmount();
  renderReviewList([own], 'for-you');
  expect(document.querySelector('.reviews-tabs a:first-child .reviews-tab-count')).toBeNull();
});

it('windows a large Reviews list and keeps group disclosure and row links working', async () => {
  const user = userEvent.setup();
  const onNavigate = vi.fn();
  const reviews = Array.from({ length: 120 }, (_, index) => ({
    ...review, id: `review-${String(index).padStart(3, '0')}`, slugId: `test-pr-${index}`, title: `Fixture review ${index}: Update parser`,
  }));
  const data = makeBootstrap({ viewer, users: [viewer, teammate], reviews, userSettings: {}, integrationConnections: [] });
  const { container } = render(<I18nProvider><VirtuosoMockContext.Provider value={{ viewportHeight: 400, itemHeight: 40 }}>
    <ReviewsPage data={data} view="for-you" onNavigate={onNavigate} onReload={vi.fn()} />
  </VirtuosoMockContext.Provider></I18nProvider>);

  const group = screen.getByRole('button', { name: /Needs your review/ });
  const rows = () => container.querySelectorAll('.review-list-row');
  expect(rows().length).toBeGreaterThan(0);
  expect(rows().length).toBeLessThan(reviews.length);
  await user.click(group);
  expect(group).toHaveFocus();
  expect(group).toHaveAttribute('aria-expanded', 'false');
  expect(rows()).toHaveLength(0);
  await user.click(screen.getByRole('button', { name: /Needs your review/ }));
  const row = screen.getByRole('link', { name: /^Fixture review 0: Update parser/ });
  const href = row.getAttribute('href');
  expect(href).toContain('/review/test-pr-0');
  await user.click(row);
  expect(onNavigate).toHaveBeenCalledWith(href);
});

it('imports open pull and merge requests from the list with Sync now', async () => {
  const user = userEvent.setup();
  const onReload = vi.fn().mockResolvedValue(undefined);
  api.importReviews.mockResolvedValue({ repositories: 2, imported: 3, updated: 1, closed: 0, errors: [], startedAt: '2026-10-20T00:00:00Z', finishedAt: '2026-10-20T00:00:01Z' });
  render(<I18nProvider><ReviewsPage data={makeBootstrap({ viewer, viewerRole: 'admin', users: [viewer, teammate], reviews: [review], teamMembers: [], userSettings: {}, integrationConnections: [{ id: 'gitlab', provider: 'gitlab' }] as never[] })} view="for-you" onNavigate={vi.fn()} onReload={onReload} onOpenSidebar={vi.fn()}/></I18nProvider>);
  await user.click(screen.getByRole('button', { name: 'Sync now' }));
  await waitFor(() => expect(onReload).toHaveBeenCalled());
  expect(api.importReviews).toHaveBeenCalledTimes(1);
  expect(screen.getByRole('button', { name: 'Sync now' })).not.toBeDisabled();
});

it('offers Sync now only to workspace admins', () => {
  render(<I18nProvider><ReviewsPage data={makeBootstrap({ viewer, viewerRole: 'member', users: [viewer, teammate], reviews: [review], teamMembers: [], userSettings: {}, integrationConnections: [{ id: 'gitlab', provider: 'gitlab' }] as never[] })} view="for-you" onNavigate={vi.fn()} onReload={vi.fn()} onOpenSidebar={vi.fn()}/></I18nProvider>);
  expect(screen.queryByRole('button', { name: 'Sync now' })).toBeNull();
});

it('opens filter submenus on hover, supports multiple statuses, and clears actual list filters', async () => {
  const user = userEvent.setup({ skipHover: true });
  renderReviewList([review, { ...review, id: 'approved', title: 'Approved change', status: 'approved' }, { ...review, id: 'draft', title: 'Draft change', draft: true }]);
  await user.click(screen.getByRole('button', { name: 'Add filter' }));
  await user.hover(screen.getByRole('menuitem', { name: 'Status' }));
  await user.click(await screen.findByRole('menuitemcheckbox', { name: /^Open/ }));
  await user.click(screen.getByRole('menuitemcheckbox', { name: /^Approved/ }));
  await user.keyboard('{Escape}{Escape}');
  expect(document.querySelectorAll('.review-list-row')).toHaveLength(2);
  expect(screen.queryByText('Draft change')).not.toBeInTheDocument();
  await user.click(screen.getByRole('button', { name: 'Clear all filters' }));
  expect(document.querySelectorAll('.review-list-row')).toHaveLength(3);
});

it('applies display properties, grouping, closed range, and resets view defaults', async () => {
  const user = userEvent.setup();
  renderReviewList([review, { ...review, id: 'draft', title: 'Draft change', draft: true }]);
  expect(document.querySelector('.review-list-row__metadata')).not.toBeInTheDocument();
  await user.click(screen.getByRole('button', { name: 'Display options' }));
  await user.click(screen.getByRole('button', { name: 'ID' }));
  expect(document.querySelector('.review-list-row__metadata')).toHaveTextContent('#33');
  await user.click(screen.getByRole('checkbox', { name: 'Show drafts' }));
  expect(document.querySelectorAll('.review-list-row')).toHaveLength(1);
  await user.click(screen.getByRole('combobox', { name: 'Grouping' }));
  await user.click(screen.getByRole('option', { name: 'No grouping' }));
  expect(document.querySelector('.review-group-heading')).not.toBeInTheDocument();
  expect(screen.getByRole('combobox', { name: 'Ordering' })).toHaveTextContent('Opened');
  await user.click(screen.getByRole('combobox', { name: 'Closed reviews' }));
  expect(screen.getByRole('option', { name: 'None' })).toBeInTheDocument();
  await user.click(screen.getByRole('option', { name: 'None' }));
  await user.click(screen.getByRole('button', { name: 'Reset to view default' }));
  expect(document.querySelectorAll('.review-list-row')).toHaveLength(2);
  expect(screen.getByRole('combobox', { name: 'Grouping' })).toHaveTextContent('Focus');
  expect(document.querySelector('.review-list-row__metadata')).not.toBeInTheDocument();
});

it('uses Created view defaults and still offers Focus without GitHub team review controls', async () => {
  const user = userEvent.setup();
  renderReviewList([{ ...review, author: viewer }], 'created');
  await user.click(screen.getByRole('button', { name: 'Display options' }));
  expect(screen.queryByRole('checkbox', { name: 'Show GitHub team reviews' })).not.toBeInTheDocument();
  expect(screen.getByRole('combobox', { name: 'Closed reviews' })).toHaveTextContent('Past week');
  expect(screen.getByRole('combobox', { name: 'Grouping' })).toHaveTextContent('Status');
  await user.click(screen.getByRole('combobox', { name: 'Grouping' }));
  expect(screen.getByRole('option', { name: 'Focus' })).toBeInTheDocument();
});

it('opens linked issue actions and removes only the selected issue', async () => {
  const user = userEvent.setup();
  const issue = makeBootstrap({ viewer }).issues[0];
  const media = window.matchMedia;
  const resizeObserver = globalThis.ResizeObserver;
  vi.stubGlobal('matchMedia', (query: string) => ({ matches: query === '(max-width: 767px)', media: query, onchange: null, addEventListener: vi.fn(), removeEventListener: vi.fn(), addListener: vi.fn(), removeListener: vi.fn(), dispatchEvent: vi.fn() }));
  vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} });
  api.updateReview.mockResolvedValue({ ...review, issueIds: [] });
  try {
    renderDetail({ ...review, issueIds: [issue.id] });
    await user.click(screen.getByRole('button', { name: 'Issue actions' }));
    expect(screen.getByRole('option', { name: 'Change link type' })).toBeVisible();
    await user.click(screen.getByRole('option', { name: 'Unlink issue from pull request' }));
    await waitFor(() => expect(api.updateReview).toHaveBeenCalledWith(review.id, { issueIds: [] }));
  } finally {
    vi.stubGlobal('matchMedia', media);
    vi.stubGlobal('ResizeObserver', resizeObserver);
  }
});

it('adds a persisted review reaction without touching the comment draft', async () => {
  const media = window.matchMedia, resizeObserver = globalThis.ResizeObserver;
  vi.stubGlobal('matchMedia', (query: string) => ({ matches: query === '(max-width: 767px)', media: query, onchange: null, addEventListener: vi.fn(), removeEventListener: vi.fn() }));
  vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} });
  api.toggleReviewReaction.mockResolvedValue({ ...review, reactions: { '👍': [viewer.id] } });
  try {
    renderDetail(review);
    const user = userEvent.setup();
    await user.click(screen.getByRole('button', { name: 'Add reaction' }));
    await user.click(screen.getAllByRole('button', { name: 'thumbs up +1 like' })[0]);
    await waitFor(() => expect(api.toggleReviewReaction).toHaveBeenCalledWith(review.id, '👍'));
    expect(screen.getByRole('textbox', { name: 'Comment' })).toHaveValue('');
    expect(screen.getByRole('button', { name: 'Submit comment' })).toBeDisabled();
  } finally {
    vi.stubGlobal('matchMedia', media);
    vi.stubGlobal('ResizeObserver', resizeObserver);
  }
});

it.each(['sign-out', 'workspace change', 'same workspace'])('checks review attachment uploads after %s', async change => {
  const path = window.location.href;
  onTestFinished(() => window.history.replaceState(null, '', path));
  const { container } = renderDetail(review);
  const files = ['first', 'second'].map(name => new File([name], name));
  api.uploadReviewCommentAttachment.mockReset().mockResolvedValue({ url: '/second' }).mockImplementationOnce(async () => {
    if (change === 'sign-out') clearSessionCaches(viewer.id);
    if (change === 'workspace change') window.history.replaceState(null, '', '/other/reviews');
    return { url: '/first' };
  });
  await act(async () => { fireEvent.change(container.querySelector('input[type=file]')!, { target: { files } }); });
  expect(api.uploadReviewCommentAttachment).toHaveBeenCalledTimes(change === 'same workspace' ? 2 : 1);
});

function renderDetail(item: CodeReview, tab: "overview" | "changes" = "overview") {
  return render(<I18nProvider><ReviewsPage data={makeBootstrap({ viewer, users: [viewer, teammate], reviews: [item], userSettings: {}, integrationConnections: [{ id: 'github', provider: 'github' }] as never[] })} view="for-you" review={item} tab={tab} onNavigate={vi.fn()} onReload={vi.fn().mockResolvedValue(undefined)} onOpenSidebar={vi.fn()}/></I18nProvider>);
}

it('groups For you by focus with provider labels, collapses completed work and shows compact ages', async () => {
  const user = userEvent.setup();
  const now = Date.now();
  renderReviewList([
    { ...review, id: 'mine', title: 'Add `mod(a, b)` helper', author: viewer, reviewerIds: [], createdAt: new Date(now - 16 * 3_600_000).toISOString() },
    { ...review, id: 'done', title: 'Old change', author: viewer, status: 'closed', closedAt: new Date(now - 3_600_000).toISOString() },
  ]);
  expect(screen.getByRole('button', { name: /Ready to merge/ })).toHaveAttribute('aria-expanded', 'true');
  expect(document.querySelector('.review-title-code')).toHaveTextContent('mod(a, b)');
  expect(screen.getByText('16h')).toBeVisible();
  const completed = screen.getByRole('button', { name: /Completed/ });
  expect(completed).toHaveAttribute('aria-expanded', 'false');
  expect(completed).toHaveTextContent('1');
  expect(screen.queryByText('Old change')).not.toBeInTheDocument();
  await user.click(completed);
  expect(screen.getByText('Old change')).toBeVisible();
});

it('submits a review from the popover and requires a summary to request changes', async () => {
  const user = userEvent.setup();
  api.submitReview.mockResolvedValue(review);
  renderDetail(review);
  await user.click(screen.getByRole('button', { name: 'Submit review' }));
  expect(screen.getByRole('button', { name: /Request changes/ })).toBeDisabled();
  await user.type(screen.getByRole('textbox', { name: 'Review summary' }), 'Looks right');
  await user.click(screen.getByRole('button', { name: /Approve/ }));
  await waitFor(() => expect(api.submitReview).toHaveBeenCalledWith(review.id, { decision: 'approve', body: 'Looks right' }));
});

it('opens the submit review popover with the R then S sequence', async () => {
  const user = userEvent.setup();
  renderDetail(review);
  await user.keyboard('rs');
  expect(await screen.findByRole('textbox', { name: 'Review summary' })).toBeVisible();
});

it('shows author actions instead of review submission on a draft the viewer opened', () => {
  renderDetail({ ...review, author: viewer, reviewerIds: [], draft: true });
  expect(screen.getByRole('button', { name: 'Ready for review' })).toBeVisible();
  expect(screen.queryByRole('button', { name: 'Submit review' })).not.toBeInTheDocument();
});

it('opens only nearby review comment editors and preserves the pending reply', async () => {
  const show = editorViewport();
  const mounts = vi.spyOn(Editor.prototype, 'mount');
  const [root, ...replies] = Array.from({ length: 20 }, (_, i) => ({
    id: String(i), type: 'commented' as const, body: `**Comment ${i}**`, actor: teammate, createdAt: '2026-09-01T01:00:00Z',
  }));
  try {
    render(<I18nProvider><ReviewThread review={review} thread={{ root, replies, resolved: false }} viewer={viewer} onReload={vi.fn()}/></I18nProvider>);
    const first = document.querySelector('[data-review-comment-id="0"]')!;
    const last = document.querySelector('[data-review-comment-id="19"]')!;
    expect(mounts).not.toHaveBeenCalled();
    show([first]);
    expect(mounts).toHaveBeenCalledTimes(1);
    expect(last.querySelector('[data-mention-body] p strong')).toHaveTextContent('Comment 19');
    const reply = screen.getByRole('textbox', { name: 'Reply' });
    await userEvent.setup().type(reply, 'unsent');
    show([last]);
    show([first]);
    expect(mounts).toHaveBeenCalledTimes(2);
    expect(reply).toHaveFocus();
    expect(reply).toHaveValue('unsent');
  } finally {
    mounts.mockRestore();
    vi.unstubAllGlobals();
  }
});

it('renders inline threads with suggestions, replies to the thread and resolves it', async () => {
  const user = userEvent.setup();
  api.commentOnReview.mockResolvedValue(review);
  api.resolveReviewThread.mockResolvedValue(review);
  const withThread: CodeReview = {
    ...review,
    files: [{ path: 'src/index.ts', status: 'modified', additions: 1, deletions: 1, patch: '@@ -1,2 +1,2 @@\n const value = 1;\n-const answer = value;\n+const answer = value + 1;' }],
    events: [
      ...review.events,
      { id: 'c1', type: 'commented', body: 'Prefer a constant\n\n```suggestion\nconst answer = 2;\n```', path: 'src/index.ts', line: 2, actor: teammate, createdAt: '2026-09-01T01:00:00.000Z' },
      { id: 'c2', type: 'commented', body: 'Will do', parentId: 'c1', path: 'src/index.ts', line: 2, actor: viewer, createdAt: '2026-09-01T02:00:00.000Z' },
    ],
  };
  renderDetail(withThread, 'changes');
  expect(await screen.findByText('Suggested change')).toBeVisible();
  expect(screen.getByText((_text, element) => element?.classList.contains('review-code') === true && element.textContent === 'const answer = 2;')).toBeVisible();
  expect(screen.getByText('Will do')).toBeVisible();
  await user.type(screen.getByRole('textbox', { name: 'Reply' }), 'Done');
  await user.click(screen.getByRole('button', { name: 'Submit reply' }));
  await waitFor(() => expect(api.commentOnReview).toHaveBeenCalledWith(review.id, 'Done', { parentId: 'c1' }));
  await user.click(screen.getByRole('button', { name: 'Resolve thread' }));
  await waitFor(() => expect(api.resolveReviewThread).toHaveBeenCalledWith(review.id, 'c1', true));
});

it('shows conversation comments and reviews as cards with replies and a resolved-thread summary', async () => {
  const user = userEvent.setup();
  api.commentOnReview.mockResolvedValue(review);
  renderDetail({
    ...review,
    events: [
      ...review.events,
      { id: 'issue-comment', type: 'commented', body: 'Looks good overall', actor: teammate, createdAt: '2026-09-01T01:00:00.000Z' },
      { id: 'summary', type: 'review_commented', body: 'Review notes', actor: teammate, createdAt: '2026-09-01T02:00:00.000Z' },
      { id: 'code-1', type: 'commented', body: 'Inline only', path: 'src/a.ts', line: 3, actor: teammate, createdAt: '2026-09-01T02:00:00.000Z' },
      { id: 'code-2', type: 'commented', body: 'Nit', path: 'src/a.ts', line: 9, resolved: true, actor: teammate, createdAt: '2026-09-01T02:00:00.000Z' },
    ],
  });
  expect(screen.getByText('Looks good overall')).toBeVisible();
  expect(screen.getByText('Reviewed')).toBeVisible();
  expect(screen.getByRole('link', { name: /1 of 2 code comments resolved/ })).toBeVisible();
  expect(screen.queryByText('Inline only')).not.toBeInTheDocument();
  await user.type(screen.getAllByRole('textbox', { name: 'Reply' })[0], 'Thanks{Enter}');
  await waitFor(() => expect(api.commentOnReview).toHaveBeenCalledWith(review.id, 'Thanks', { parentId: 'issue-comment' }));
});

it('describes renamed files without content changes and marks added and deleted files', async () => {
  renderDetail({
    ...review,
    files: [
      { path: 'lib/arithmetic.js', previousPath: 'src/math.js', status: 'renamed', additions: 0, deletions: 0, patch: '' },
      { path: 'lib/new.js', status: 'added', additions: 1, deletions: 0, patch: '@@ -0,0 +1 @@\n+export const a = 1;' },
      { path: 'src/old.test.js', status: 'deleted', additions: 0, deletions: 1, patch: '@@ -1 +0,0 @@\n-old();' },
    ],
  }, 'changes');
  expect(await screen.findByText('File renamed and moved')).toBeVisible();
  expect(document.querySelector('[data-diff-file="lib/new.js"] .review-file-name')).toHaveAttribute('data-file-status', 'added');
  expect(document.querySelector('[data-diff-file="src/old.test.js"] .review-file-name')).toHaveAttribute('data-file-status', 'deleted');
});

it("comments on removed lines, shows left-side threads and retries changes that did not reach GitHub", async () => {
  const user = userEvent.setup();
  const reviewWithThreads: CodeReview = {
    ...review,
    syncedAt: "2026-09-01T00:02:00.000Z",
    files: [
      {
        path: "src/index.ts",
        status: "modified",
        additions: 1,
        deletions: 1,
        patch: "@@ -1,2 +1,2 @@\n const value = 1;\n-const answer = value;\n+const answer = value + 1;",
      },
      { path: "assets/huge.json", status: "modified", additions: 9000, deletions: 3, patch: "", patchUnavailable: true },
    ],
    events: [
      ...review.events,
      {
        id: "left-thread",
        type: "commented",
        body: "Why was this removed?",
        path: "src/index.ts",
        line: 2,
        side: "LEFT",
        actor: teammate,
        createdAt: "2026-09-01T00:03:00.000Z",
        remote: { provider: "github", kind: "review_comment", id: "11" },
        postedAs: { provider: "github", login: "teammate-gh", via: "member" },
      },
      {
        id: "failed-reply",
        type: "commented",
        body: "It moved",
        parentId: "left-thread",
        path: "src/index.ts",
        line: 2,
        side: "LEFT",
        actor: viewer,
        createdAt: "2026-09-01T00:04:00.000Z",
        sync: { state: "failed", op: "create", error: "GitHub denied the change", attemptedAt: "2026-09-01T00:04:00.000Z" },
      },
    ],
  };
  api.syncReview.mockResolvedValue(reviewWithThreads);
  api.commentOnReview.mockResolvedValue(reviewWithThreads);
  render(
    <I18nProvider>
      <ReviewsPage
        data={makeBootstrap({
          viewer,
          users: [viewer, teammate],
          reviews: [reviewWithThreads],
          userSettings: {},
          integrationConnections: [{ id: "github", provider: "github" }] as never[],
        })}
        view="for-you"
        review={reviewWithThreads}
        tab="changes"
        onNavigate={vi.fn()}
        onReload={vi.fn().mockResolvedValue(undefined)}
        onOpenSidebar={vi.fn()}
      />
    </I18nProvider>,
  );
  // Opening the review refreshes it from the code host (not forced).
  await waitFor(() => expect(api.syncReview).toHaveBeenCalledWith(reviewWithThreads.id, false));
  // The left-side thread renders under the removed line, with the failed reply.
  await waitFor(() => expect(screen.getByText("Why was this removed?")).toBeVisible());
  expect(screen.getByText("Not synced to GitHub")).toBeVisible();
  // A written-back comment says which code host identity it was posted as.
  expect(screen.getByText("@teammate-gh")).toBeVisible();
  expect(screen.getByText("This diff is too large to display")).toBeVisible();
  await user.click(screen.getByRole("button", { name: "Retry" }));
  await waitFor(() => expect(api.syncReview).toHaveBeenCalledWith(reviewWithThreads.id, true));

  await user.click(screen.getByRole("button", { name: /Comment on removed line 2/ }));
  await user.type(screen.getByRole("textbox", { name: "Inline comment" }), "Keep this");
  await user.click(screen.getByRole("button", { name: "Comment" }));
  await waitFor(() =>
    expect(api.commentOnReview).toHaveBeenCalledWith(reviewWithThreads.id, "Keep this", { path: "src/index.ts", line: 2, side: "LEFT" }),
  );
});

it('resolves reviewer rows without scanning the directory per choice', async () => {
  const users = [viewer, teammate]
  const data = makeBootstrap({ viewer, users, reviews: [review], userSettings: {}, integrationConnections: [] })
  const scans = vi.spyOn(data.users, 'find')
  render(<I18nProvider><ReviewsPage data={data} view="for-you" review={{ ...review, events: [] }} tab="overview" onNavigate={vi.fn()} onReload={vi.fn()} onOpenSidebar={vi.fn()}/></I18nProvider>)
  scans.mockClear()
  await userEvent.keyboard('{Shift>}R{/Shift}')
  const rows = screen.getAllByRole('option')
  expect(rows.map(row => row.querySelector('strong')?.textContent)).toEqual(users.map(user => user.displayName))
  expect(rows[0]).toHaveAttribute('aria-checked', 'true')
  expect(scans).not.toHaveBeenCalled()
})

it.each(['header', 'comment'])('copies the embedded review from its %s', async source => {
  const user = userEvent.setup()
  const before = location.href
  try {
    history.replaceState(null, '', '/workspace/inbox?notification=n')
    renderDetail({ ...review, events: [...review.events, { id: 'note', type: 'commented', body: 'A note', actor: teammate, createdAt: review.createdAt }] })
    if (source === 'comment') await user.click(screen.getByRole('button', { name: 'Comment actions' }))
    await user.click(screen.getByRole('button', { name: source === 'comment' ? 'Copy link to comment' : 'Copy URL' }))
    const link = new URL(await navigator.clipboard.readText())
    expect(parseAppRoute(link.pathname)).toMatchObject({ kind: 'review', workspaceSlug: 'workspace', reviewSlug: review.slugId, tab: 'overview' })
    expect(link.hash).toBe(source === 'comment' ? '#comment-note' : '')
  } finally { history.replaceState(null, '', before) }
})

it('jumps to the overview comment once per navigation after it arrives', async () => {
  const before = location.href
  const path = reviewPath('workspace', review) + '#comment-note'
  const note = { id: 'note', type: 'commented' as const, body: 'A note', actor: teammate, createdAt: review.createdAt }
  const item = { ...review, events: [note] }
  const data = makeBootstrap({ reviews: [item], users: [viewer, teammate], userSettings: {}, integrationConnections: [] })
  const navigate = vi.fn()
  const page = (current: CodeReview) => <BrowserRouter><I18nProvider>
    <Link to={path}>Go to note</Link>
    <ReviewsPage data={data} view="for-you" review={current} tab="overview" onNavigate={navigate} onReload={vi.fn()}/>
  </I18nProvider></BrowserRouter>
  const scroll = vi.spyOn(Element.prototype, 'scrollIntoView')
  const jumps = () => scroll.mock.contexts.filter(node => node instanceof Element && node.id === 'comment-note').length
  vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] })
  try {
    history.replaceState(null, '', path)
    const { rerender } = renderUI(page({ ...item, events: [] }))
    await act(() => vi.advanceTimersByTimeAsync(60))
    expect(jumps()).toBe(0)
    rerender(page(item))
    await act(() => vi.advanceTimersByTimeAsync(60))
    expect(jumps()).toBe(1)
    rerender(page({ ...item, description: 'Updated elsewhere' }))
    await act(() => vi.advanceTimersByTimeAsync(60))
    expect(jumps()).toBe(1)
    fireEvent.click(screen.getByText('Go to note'))
    await act(() => vi.advanceTimersByTimeAsync(60))
    expect(jumps()).toBe(2)
  } finally {
    vi.useRealTimers()
    scroll.mockRestore()
    history.replaceState(null, '', before)
  }
})

it('returns to the previous page with Back after opening a conversation comment from Changes', async () => {
  const note = { id: 'note', type: 'commented' as const, body: 'A note', actor: teammate, createdAt: review.createdAt }
  const item = { ...review, events: [...review.events, note] }
  const data = makeBootstrap({ reviews: [item], users: [viewer, teammate], userSettings: {}, integrationConnections: [] })
  function Page() {
    const current = useLocation()
    const navigate = useRouteNavigation()
    const route = parseAppRoute(current.pathname)
    if (route.kind !== 'review') return <p>Previous page</p>
    return <ReviewsPage data={data} view="for-you" review={item} tab={route.tab} onNavigate={navigate} onReload={vi.fn()}/>
  }
  const before = location.href
  try {
    history.replaceState(null, '', '/workspace/inbox')
    history.pushState(null, '', reviewPath('workspace', item, 'changes') + '?page=1#' + targetCommentHash(note.id))
    renderUI(<BrowserRouter><I18nProvider><Page/></I18nProvider></BrowserRouter>)
    await screen.findByText(note.body)
    expect(location.search + location.hash).toBe('?page=1#comment-note')
    history.back()
    expect(await screen.findByText('Previous page')).toBeVisible()
  } finally { history.replaceState(null, '', before) }
})

it.each(['resolved', 'reviewed', 'hidden'])('reveals a copied reply once when %s', async state => {
  const user = userEvent.setup()
  const before = location.href
  const path = 'src/index.ts'
  const root = { id: 'c1', type: 'commented' as const, body: 'Change this', path, line: 2, actor: teammate, createdAt: review.createdAt }
  const item: CodeReview = {
    ...review,
    files: [{ path, status: 'modified', additions: 1, deletions: 1, patch: '@@ -1,2 +1,2 @@\n const value = 1;\n-const answer = value;\n+const answer = value + 1;' }],
    events: [root, { ...root, id: 'c2', body: 'Will do', parentId: root.id, actor: viewer }],
  }
  const scroll = vi.spyOn(Element.prototype, 'scrollIntoView')
  try {
    history.replaceState(null, '', reviewPath('workspace', item, 'changes'))
    const first = renderDetail(item, 'changes')
    await screen.findByText('Will do')
    await user.click(screen.getAllByRole('button', { name: 'Comment actions' })[1])
    await user.click(screen.getByRole('button', { name: 'Copy link to comment' }))
    const link = new URL(await navigator.clipboard.readText())
    expect(link.hash).toBe('#comment-c2')
    first.unmount()
    history.replaceState(null, '', link.href)
    if (state !== 'resolved') localStorage.setItem(`flow:review-reviewed:${item.id}`, JSON.stringify([path]))
    if (state === 'hidden') localStorage.setItem('flow:review-diff-preferences', JSON.stringify({ hideReviewed: true }))
    renderDetail({ ...item, events: [{ ...root, resolved: state !== 'reviewed' }, item.events[1]] }, 'changes')
    await waitFor(() => expect(document.getElementById('comment-c2')).toHaveAttribute('data-anchored-active', 'true'))
    expect(screen.getByText('Will do')).toBeVisible()
    if (state !== 'reviewed') {
      const toggle = screen.getByRole('button', { name: /resolved comments/ })
      await user.click(toggle)
      expect(toggle).toHaveAttribute('aria-expanded', 'false')
    }
    const file = screen.getByRole('button', { name: 'Collapse file contents' })
    await user.click(file)
    expect(file).toHaveAttribute('aria-expanded', 'false')
    expect(scroll.mock.contexts.filter(node => node instanceof Element && node.id === 'comment-c2')).toHaveLength(1)
  } finally {
    scroll.mockRestore()
    history.replaceState(null, '', before)
  }
})

const changedFiles = (count: number) => Array.from({ length: count }, (_, i) => ({
  path: `part-${i}.ts`, status: "modified" as const, additions: 1, deletions: 1,
  patch: `@@ -1,2 +1,2 @@\n const id = ${i};\n-const value = 1;\n+const value = 2;`,
}));

it("types twenty characters without redrawing any of a hundred file headers", async ({ onTestFinished }) => {
  const { DiffView } = await import("./diff-view");
  const headers = vi.spyOn(await import("./pull-request-review-model"), "splitReviewPath");
  onTestFinished(() => { headers.mockRestore(); });
  const item = { ...review, id: "typing", files: changedFiles(100) };
  const { container } = renderUI(<I18nProvider><DiffView review={item} onReload={vi.fn()} /></I18nProvider>);
  await waitFor(() => expect(container.querySelectorAll(".review-diff-cell")).toHaveLength(300));
  expect(headers.mock.calls.length).toBeGreaterThanOrEqual(100);
  fireEvent.click(container.querySelector('[aria-label="Comment on line 2"]')!);
  const draft = screen.getByLabelText("Inline comment");
  headers.mockClear();
  for (let i = 1; i <= 20; i++) fireEvent.change(draft, { target: { value: "a".repeat(i) } });
  expect(draft).toHaveValue("a".repeat(20));
  expect(headers.mock.calls.length).toBe(0);
});

it("keeps a draft through file and layout changes, a new suggestion and the first file action", async ({ onTestFinished }) => {
  const { DiffView } = await import("./diff-view");
  const user = userEvent.setup();
  const open = vi.spyOn(window, "open").mockReturnValue(null);
  onTestFinished(() => { open.mockRestore(); });
  const item = { ...review, files: changedFiles(2) };
  const target = { path: item.files[1].path, side: "LEFT" as const, line: 2 };
  const updated: CodeReview = { ...item, url: "/updated", events: [{
    ...target, id: "remote", type: "commented", actor: teammate, createdAt: review.createdAt,
    body: "Another idea\n\n```suggestion\nconst value = 3;\n```",
  }] };
  const view = (current: CodeReview, mode: "split" | "unified") =>
    <MemoryRouter><I18nProvider><DiffView review={current} mode={mode} onReload={vi.fn()} /></I18nProvider></MemoryRouter>;
  const { rerender } = renderUI(view(item, "unified"));
  const start = async () => {
    const buttons = await waitFor(() => {
      const matches = screen.getAllByLabelText("Comment on removed line 2");
      expect(matches).toHaveLength(2);
      return matches;
    });
    await user.click(buttons[1]);
  };
  const draft = () => screen.getByLabelText("Inline comment");
  await start();
  await user.type(draft(), "Keep this");
  await user.click(screen.getByRole("button", { name: /Files\s*2/ }));
  await user.click(screen.getByRole("button", { name: /part-0.ts/ }));
  await user.click(screen.getAllByLabelText("Collapse file contents")[1]);
  expect(screen.queryByLabelText("Inline comment")).toBeNull();
  await user.click(screen.getByLabelText("Expand file contents"));
  expect(draft()).toHaveValue("Keep this");
  rerender(view({ ...item, files: item.files.slice(0, 1), commitCount: 2 }, "split"));
  expect(screen.queryByLabelText("Inline comment")).toBeNull();
  rerender(view(updated, "split"));
  expect(await screen.findByText("Suggested change")).toBeVisible();
  expect(draft()).toHaveValue("Keep this");
  await user.click(screen.getAllByLabelText("File actions")[1]);
  await user.click(screen.getByText("View changes on code host"));
  expect(open).toHaveBeenCalledWith("/updated/files", "_blank", "noopener,noreferrer");
  api.commentOnReview.mockRejectedValueOnce(new Error("Offline")).mockResolvedValue(review);
  fireEvent.keyDown(draft(), { key: "Enter", ctrlKey: true });
  await waitFor(() => expect(screen.getByRole("button", { name: "Comment" })).toBeEnabled());
  expect(draft()).toHaveValue("Keep this");
  fireEvent.keyDown(draft(), { key: "Enter", metaKey: true });
  await waitFor(() => expect(screen.queryByLabelText("Inline comment")).toBeNull());
  expect(api.commentOnReview).toHaveBeenLastCalledWith(review.id, "Keep this", target);
  const reply = screen.getByLabelText("Reply");
  await user.type(reply, "Thanks");
  fireEvent.keyDown(reply, { key: "Enter", ctrlKey: true });
  expect(api.commentOnReview).toHaveBeenLastCalledWith(review.id, "Thanks", { parentId: "remote" });
  await start();
  expect(draft()).toHaveValue("");
  await user.type(draft(), "Discard me");
  await user.click(screen.getByLabelText("Cancel"));
  await start();
  expect(draft()).toHaveValue("");
  await user.type(draft(), "Second");
  await user.click(screen.getByRole("button", { name: "Comment" }));
  expect(api.commentOnReview).toHaveBeenLastCalledWith(review.id, "Second", target);
});

it("keeps a second draft on the same line when the first send finishes", async () => {
  const { DiffView } = await import("./diff-view");
  let finish!: () => void;
  api.commentOnReview.mockReturnValueOnce(new Promise<void>(resolve => { finish = resolve; }));
  const item = { ...review, files: changedFiles(1) };
  const onReload = vi.fn();
  renderUI(<I18nProvider><DiffView review={item} onReload={onReload} /></I18nProvider>);
  const start = await screen.findByLabelText("Comment on line 2");
  const draft = () => screen.getByLabelText("Inline comment");
  fireEvent.click(start);
  fireEvent.change(draft(), { target: { value: "Please check" } });
  fireEvent.keyDown(draft(), { key: "Enter", ctrlKey: true });
  fireEvent.keyDown(draft(), { key: "Escape" });
  fireEvent.click(start);
  fireEvent.change(draft(), { target: { value: "Please check" } });
  await act(async () => finish());
  expect(onReload).toHaveBeenCalledOnce();
  expect(draft()).toHaveValue("Please check");
  expect(screen.getByRole("button", { name: "Comment" })).toBeEnabled();
});

it("asks before leaving with an unsent line comment, even when the file is collapsed", async ({ onTestFinished }) => {
  const { createMemoryRouter, RouterProvider } = await import("react-router-dom");
  const { DiffView } = await import("./diff-view");
  const confirm = vi.spyOn(await import("@/components/ui/action-dialog-service"), "confirmAction").mockResolvedValue(false);
  const item = { ...review, files: changedFiles(1) };
  const router = createMemoryRouter([
    { path: "/", element: <DiffView review={item} onReload={vi.fn()} /> },
    { path: "/away", element: <p>Left review</p> },
  ]);
  onTestFinished(() => { confirm.mockRestore(); router.dispose(); });
  renderUI(<I18nProvider><RouterProvider router={router} /></I18nProvider>);
  const user = userEvent.setup();
  await user.click(await screen.findByLabelText("Comment on line 2"));
  await user.type(screen.getByLabelText("Inline comment"), "Still here");
  await user.click(screen.getByLabelText("Collapse file contents"));
  const unload = new Event("beforeunload", { cancelable: true });
  window.dispatchEvent(unload);
  expect(unload.defaultPrevented).toBe(true);
  await act(() => router.navigate("/away"));
  await waitFor(() => expect(confirm).toHaveBeenCalledOnce());
  await user.click(screen.getByLabelText("Expand file contents"));
  expect(screen.getByLabelText("Inline comment")).toHaveValue("Still here");
  await user.click(screen.getByLabelText("Cancel"));
  await act(() => router.navigate("/away"));
  expect(await screen.findByText("Left review")).toBeVisible();
  expect(confirm).toHaveBeenCalledOnce();
});

it("draws each unified cell once as successive files finish opening", async () => {
  // Each unified cell resolves its comment anchor once per render.
  const model = await import("./pull-request-review-model");
  const anchors = vi.spyOn(model, "diffCommentAnchor");
  try {
    const files = changedFiles(9);
    renderDetail({ ...review, id: "opening", files }, "changes");
    await waitFor(() => expect(document.querySelectorAll(".review-diff-cell")).toHaveLength(27));
    expect(document.querySelector(".review-diff-compute-status")).toBeNull();
    expect(anchors.mock.calls.filter(([, side]) => side === "unified")).toHaveLength(27);
  } finally {
    anchors.mockRestore();
  }
});

it.each(["github", "gitlab"] as const)("keeps the %s line draft and range thread without redrawing unchanged code", async provider => {
  const user = userEvent.setup();
  const code = vi.spyOn(await import("./review-code"), "ReviewCode");
  const files = changedFiles(2);
  const path = files[1].path;
  const item: CodeReview = {
    ...review, provider, id: "range-" + provider, files,
    events: [{ id: "range", type: "commented", body: "Both lines", actor: teammate, createdAt: review.createdAt,
      path, line: 2, side: "RIGHT", startLine: 1, startSide: "RIGHT" }],
  };
  api.commentOnReview.mockResolvedValue(item);
  try {
    renderDetail(item, "changes");
    await screen.findByText("Both lines");
    code.mockClear();
    await user.click(screen.getAllByRole("button", { name: "Comment on line 2" })[1]);
    const draft = screen.getByRole("textbox", { name: "Inline comment" });
    await user.type(draft, "Keep both");
    await user.click(screen.getByRole("button", { name: /Files\s*2/ }));
    await user.click(screen.getByRole("button", { name: /part-1.ts/ }));
    await user.keyboard("wl");
    expect(document.querySelector(".review-changes")).toHaveClass("is-wrapped");
    expect(draft).toHaveValue("Keep both");
    expect(screen.getByText("Both lines")).toBeVisible();
    await user.click(draft);
    await user.keyboard("{Control>}{Enter}{/Control}");
    expect(api.commentOnReview).toHaveBeenCalledWith(item.id, "Keep both", {path, line: 2, side: "RIGHT"});
    expect(code).not.toHaveBeenCalled();
  } finally {
    code.mockRestore();
  }
});

it("keeps staged edits when unchanged split cells are reused", async () => {
  const { DiffView } = await import("./diff-view");
  const code = vi.spyOn(await import("./review-code"), "ReviewCode");
  const item = { ...review, id: "editing", files: changedFiles(2) };
  const onEditLine = vi.fn();
  const view = (dirtyLines: Set<string>) => (
    <I18nProvider><DiffView review={item} onReload={vi.fn()} mode="split" editable dirtyLines={dirtyLines} onEditLine={onEditLine} /></I18nProvider>
  );
  try {
    const { rerender } = renderUI(view(new Set()));
    await waitFor(() => expect(document.querySelector(".review-diff-compute-status")).toBeNull());
    const edit = screen.getAllByLabelText("Edit diff line")[1];
    code.mockClear();
    edit.textContent = "local change";
    fireEvent.blur(edit);
    expect(onEditLine).toHaveBeenCalledWith({ path: item.files[0].path, lineNumber: 2, content: "local change" });
    rerender(view(new Set(["part-0.ts:2:add"])));
    expect(edit).toHaveTextContent("local change");
    expect(edit.parentElement).toHaveClass("is-dirty");
    expect(code).not.toHaveBeenCalled();
  } finally {
    code.mockRestore();
  }
});

it("opens the linked file, then reviews and expands it without drawing its neighbor again", async () => {
  const before = location.href;
  const scroll = vi.spyOn(Element.prototype, "scrollIntoView");
  const code = vi.spyOn(await import("./review-code"), "ReviewCode");
  const user = userEvent.setup();
  try {
    history.replaceState(null, "", "#file=part-1.ts");
    const item = { ...review, id: "linked", files: changedFiles(2) };
    renderDetail(item, "changes");
    await waitFor(() => expect(scroll.mock.contexts).toContain(document.querySelector('[data-diff-file="part-1.ts"]')));
    code.mockClear();
    const viewed = screen.getAllByRole("checkbox", { name: "Reviewed" })[1];
    await user.click(viewed);
    expect(viewed).toBeChecked();
    await user.click(screen.getByRole("button", { name: "Expand file contents" }));
    expect(screen.getAllByRole("button", { name: "Collapse file contents" })).toHaveLength(2);
    expect(code.mock.calls.map(([props]) => props.path)).toEqual(Array(3).fill(item.files[1].path));
  } finally {
    code.mockRestore();
    scroll.mockRestore();
    history.replaceState(null, "", before);
  }
});

it.each(["unified", "split"] as const)("matches the 50-line %s markup and render counts before layout blocks", async mode => {
  const { createHash } = await import("node:crypto");
  const { DiffView } = await import("./diff-view");
  const code = vi.spyOn(await import("./review-code"), "ReviewCode");
  const anchors = vi.spyOn(await import("./pull-request-review-model"), "diffCommentAnchor");
  const patch = ["@@ -1,25 +1,25 @@", ...["-", "+"].flatMap(sign =>
    Array.from({ length: 25 }, (_, i) => sign + "row " + i + (sign === "+" ? " new" : " old")))].join("\n");
  const item = { ...review, id: "small-" + mode, files: [{ ...changedFiles(1)[0], path: "sample.txt", additions: 25, deletions: 25, patch }] };
  try {
    const { container } = renderUI(<I18nProvider><DiffView review={item} onReload={vi.fn()} mode={mode} /></I18nProvider>);
    await waitFor(() => expect(container.querySelectorAll(".review-diff-cell code")).toHaveLength(50));
    // The split renderer also resolves each side's annotation anchor once per row.
    expect(anchors).toHaveBeenCalledTimes(mode === "split" ? 150 : 50);
    expect(code).toHaveBeenCalledTimes(50);
    // Golden markup captured from 217df89bf, including every gutter, button and word mark.
    const html = container.querySelector(".review-diff-table")!.outerHTML;
    const expected = {
      unified: "450ad0e0c407ddf963b8d1e281a57c9952b4cbcfe56ca54178ab7aba1a6c771e",
      split: "8f71eb5563620422a13a9f35703b6e1192d21dace741a6c96eceb16dc13e7c40",
    };
    expect(createHash("sha256").update(html).digest("hex")).toBe(expected[mode]);
  } finally {
    anchors.mockRestore();
    code.mockRestore();
  }
});

// A provider may include only part of a large patch in the review.
function largeReviewFiles(count: number) {
  const files = changedFiles(count);
  files[0].additions += 1000 - 2 * count;
  return files;
}

it.each(["unified", "split"] as const)("keeps %s selection and anchored replies across layout blocks", async mode => {
  const { DiffView } = await import("./diff-view");
  const before = location.href;
  const selection = window.getSelection()!;
  try {
    const files = largeReviewFiles(4);
    const path = files[3].path;
    const item: CodeReview = {
      ...review, id: "distant-" + mode, files,
      events: [{ id: "far", type: "commented", body: "Last file", actor: teammate, createdAt: review.createdAt,
        path, line: 1, side: "RIGHT" }],
    };
    history.replaceState(null, "", "#comment-far");
    renderUI(<MemoryRouter><I18nProvider><DiffView review={item} onReload={vi.fn()} mode={mode} /></I18nProvider></MemoryRouter>);
    await waitFor(() => expect(document.getElementById("comment-far")).toHaveAttribute("data-anchored-active", "true"));
    const tables = document.querySelectorAll(".review-diff-table");
    const table = tables[3];
    expect(table.textContent).toContain("const id = 3;");
    expect(table.querySelector(".review-word-mark")).toBeInTheDocument();
    const reply = screen.getByRole("textbox", { name: "Reply" });
    fireEvent.change(reply, { target: { value: "Unsent reply" } });
    const button = table.querySelector<HTMLButtonElement>('[aria-label="Comment on line 2"]')!;
    button.focus();
    const range = document.createRange();
    range.setStartBefore(tables[0].querySelector("code")!);
    range.setEndAfter(table.querySelectorAll("code")[1]);
    selection.removeAllRanges();
    selection.addRange(range);
    const text = selection.toString();
    expect(text).toContain("const id = 2;");
    fireEvent.scroll(document.querySelector(".review-changes-files")!);
    expect(selection.toString()).toBe(text);
    selection.removeAllRanges();
    expect(button).toHaveFocus();
    fireEvent.click(button);
    expect(screen.getByLabelText("Inline comment")).toHaveFocus();
    expect(reply).toHaveValue("Unsent reply");
    expect(table.querySelector(".review-diff-block .review-diff-annotation")).toBeNull();
    expect(tables[2].querySelector<HTMLElement>(".review-diff-block")?.style.containIntrinsicBlockSize).toBe(mode === "split" ? "2lh" : "3lh");
  } finally {
    selection.removeAllRanges();
    history.replaceState(null, "", before);
  }
});

it.each([999, 1000])("uses file totals of %i changes even when a patch is unavailable", async total => {
  const files: CodeReview["files"] = [
    ...changedFiles(2),
    { path: "omitted.ts", status: "modified", additions: 496, deletions: total - 500, patch: "", patchUnavailable: true },
  ];
  renderDetail({ ...review, id: "threshold-" + total, files, additions: 5000, deletions: 5000 }, "changes");
  await waitFor(() => expect(document.querySelectorAll(".review-diff-table")).toHaveLength(2));
  expect(document.querySelectorAll(".review-diff-block")).toHaveLength(total === 1000 ? 2 : 0);
});

it.each(["unified", "split"] as const)("renders large wrapped and editable %s diffs without blocks", async mode => {
  const { DiffView } = await import("./diff-view");
  const files = largeReviewFiles(2);
  const item = { ...review, id: "natural-" + mode, files };
  for (const wrap of [true, false]) {
    localStorage.setItem("flow:review-diff-preferences", JSON.stringify({ wrap }));
    const { container, unmount } = renderUI(<I18nProvider><DiffView review={item} onReload={vi.fn()} editable={!wrap} mode={mode} /></I18nProvider>);
    await waitFor(() => expect(container.querySelectorAll(".review-diff-table")).toHaveLength(2));
    expect(container.querySelector(wrap ? ".is-wrapped" : ".is-editable")).toBeInTheDocument();
    expect(container.querySelector(".review-diff-block, [style*='contain-intrinsic']")).toBeNull();
    if (mode === "unified") expect(container.querySelectorAll(".review-diff-hunk > .review-diff-row")).toHaveLength(6);
    unmount();
  }
});

it("keeps the anchored thread and reply when wrapping changes and the sidebar jumps between files", async () => {
  const files = largeReviewFiles(12);
  const path = files.at(-1)!.path;
  const item: CodeReview = { ...review, files, id: "anchored-wrap", events: [
    { id: "last", type: "commented", body: "Last change", actor: teammate, createdAt: review.createdAt, path, line: 2 },
  ] };
  const user = userEvent.setup();
  const before = location.href;
  const scroll = vi.spyOn(Element.prototype, "scrollIntoView");
  try {
    history.replaceState(null, "", "#comment-last");
    renderDetail(item, "changes");
    const reply = await screen.findByRole("textbox", { name: "Reply" });
    const comment = document.getElementById("comment-last")!;
    await waitFor(() => expect(comment).toHaveAttribute("data-anchored-active", "true"));
    expect(scroll.mock.contexts).toContain(comment);
    await user.type(reply, "unsent reply");
    await user.click(screen.getByRole("button", { name: /Files\s*12/ }));
    await user.click(screen.getByRole("button", { name: "part-7.ts" }));
    expect(scroll.mock.contexts.at(-1)).toBe(document.querySelector('[data-diff-file="part-7.ts"]'));
    expect(document.querySelectorAll(".review-diff-block")).toHaveLength(11);
    await user.keyboard("wl");
    expect(document.querySelector(".review-diff-block")).toBeNull();
    await user.keyboard("wl");
    expect(document.querySelectorAll(".review-diff-block")).toHaveLength(11);
    expect(screen.getByRole("textbox", { name: "Reply" })).toHaveValue("unsent reply");
    expect(scroll.mock.contexts.filter(node => node === comment)).toHaveLength(1);
  } finally {
    scroll.mockRestore();
    history.replaceState(null, "", before);
  }
});

it('offers existing suspended reviewers for removal only', async () => {
  const user = userEvent.setup()
  const users = [viewer, teammate].map(person => ({ ...person, active: false }))
  const data = makeBootstrap({ users, reviews: [review], userSettings: {}, integrationConnections: [{ id: review.provider, provider: review.provider }] as never[] })
  api.updateReview.mockResolvedValueOnce(review)
  render(<I18nProvider><ReviewsPage data={data} review={review} view="for-you" onNavigate={vi.fn()} onReload={vi.fn().mockResolvedValue(undefined)}/></I18nProvider>)
  await user.keyboard('{Shift>}R{/Shift}')
  await user.click(await screen.findByRole('option', { name: /Viewer/ }))
  expect(screen.queryByRole('option', { name: /Teammate/ })).toBeNull()
  await user.click(screen.getByRole('button', { name: 'Save' }))
  await waitFor(() => expect(api.updateReview).toHaveBeenCalledWith(review.id, { reviewerIds: [] }))
})

it('adds a pending reviewer with a directory id', async () => {
  const user = userEvent.setup()
  const users = [viewer, { ...teammate, active: false }]
  const data = makeBootstrap({ users, members: [], invitations: [{ status: 'pending', email: teammate.email }] as import('@/types/flow').Invitation[], reviews: [review], userSettings: {}, integrationConnections: [{ id: review.provider, provider: review.provider }] as never[] })
  api.updateReview.mockResolvedValueOnce(review)
  render(<I18nProvider><ReviewsPage data={data} review={review} view="for-you" onNavigate={vi.fn()} onReload={vi.fn().mockResolvedValue(undefined)}/></I18nProvider>)
  await user.keyboard('{Shift>}R{/Shift}')
  await screen.findByRole('option', { name: /Viewer/ })
  await user.click(screen.getByRole('option', { name: /Teammate/ }))
  await user.click(screen.getByRole('button', { name: 'Save' }))
  await waitFor(() => expect(api.updateReview).toHaveBeenCalledWith(review.id, { reviewerIds: [...review.reviewerIds, teammate.id] }))
})

function mountDraftPage(element: ReactNode) {
  const router = createMemoryRouter([{ path: "/away", element: <p>away</p> }, { path: "/", element }], { initialEntries: ["/away", "/"] });
  renderUI(<I18nProvider><RouterProvider router={router}/></I18nProvider>);
  onTestFinished(() => router.dispose());
  return router;
}

async function typeDraft() {
  fireEvent.click(await screen.findByLabelText("Comment on line 2"));
  fireEvent.change(screen.getByLabelText("Inline comment"), { target: { value: "Keep this" } });
}

function blocksUnload() {
  const event = new Event("beforeunload", { cancelable: true });
  window.dispatchEvent(event);
  return event.defaultPrevented;
}

it("protects the Inbox draft across review tabs and Back", async () => {
  const ask = vi.spyOn(dialogs, "confirmAction").mockResolvedValueOnce(false).mockResolvedValueOnce(true);
  onTestFinished(() => ask.mockRestore());
  const item = { ...review, files: changedFiles(1) };
  const data = makeBootstrap({ reviews: [item], userSettings: {}, integrationConnections: [] });
  const router = mountDraftPage(<EmbeddedReview data={data} review={item} onNavigate={vi.fn()} onReload={vi.fn()}/>);
  fireEvent.click(screen.getByText("Diff"));
  await typeDraft();
  expect(blocksUnload()).toBe(true);
  for (const tab of ["Overview", "Guide"]) {
    fireEvent.click(screen.getByText(tab));
    expect.soft(blocksUnload()).toBe(true);
    fireEvent.click(screen.getByText("Diff"));
    fireEvent.click(await screen.findByLabelText("Comment on line 2"));
    expect.soft(screen.getByLabelText("Inline comment")).toHaveValue("Keep this");
  }
  expect(ask).not.toHaveBeenCalled();
  fireEvent.click(screen.getByText("Overview"));
  await act(() => router.navigate(-1));
  expect(ask).toHaveBeenCalledOnce();
  expect(blocksUnload()).toBe(true);
  fireEvent.click(screen.getByText("Diff"));
  expect(await screen.findByLabelText("Inline comment")).toHaveValue("Keep this");
  await act(() => router.navigate(-1));
  expect(screen.getByText("away")).toBeVisible();
  expect(blocksUnload()).toBe(false);
});

it("keeps separate drafts while switching Inbox notifications", async () => {
  vi.stubGlobal("ResizeObserver", class { observe() {} unobserve() {} disconnect() {} });
  onTestFinished(() => { vi.unstubAllGlobals(); });
  const ask = vi.spyOn(dialogs, "confirmAction").mockResolvedValue(false);
  onTestFinished(() => ask.mockRestore());
  const reviews = ["First review", "Second review"].map((title, index) => ({
    ...review, title, id: String(index), slugId: String(index), files: changedFiles(1),
  }));
  const data = makeBootstrap({ reviews, integrationConnections: [], userSettings: {}, notifications: reviews.map(item => ({
    id: item.id, reviewId: item.id, type: "codeReview", sourceType: "codeReview", sourceId: item.id, recipientId: viewer.id,
    actor: teammate, category: "mentions", groupKey: item.id, occurrenceCount: 1, latestActorIds: [], favorite: false,
    createdAt: item.createdAt, updatedAt: item.updatedAt, readAt: item.updatedAt,
  })) });
  const noop = vi.fn();
  const router = mountDraftPage(<InboxAppPage data={data} onReload={noop} onOpenIssue={noop} onDeleteRelation={noop}
    onCreateSubIssue={noop} onReactIssue={noop} onCreateComment={noop} onEditComment={noop} onDeleteComment={noop}
    onReactComment={noop} onUploadAttachment={noop} onDeleteAttachment={noop}/>);
  const open = async (title: string) => {
    fireEvent.click(await screen.findByText(title));
    fireEvent.click(await screen.findByText("Diff"));
  };
  await open("First review");
  await typeDraft();
  await open("Second review");
  expect(screen.queryByLabelText("Inline comment")).toBeNull();
  expect(ask).not.toHaveBeenCalled();
  expect(blocksUnload()).toBe(true);
  await act(() => router.navigate(-1));
  expect(ask).toHaveBeenCalledOnce();
  await open("First review");
  expect(await screen.findByLabelText("Inline comment")).toHaveValue("Keep this");
  fireEvent.click(screen.getByLabelText("Cancel"));
  expect(blocksUnload()).toBe(false);
});

it("leaves a recoverable draft if the file vanishes", async () => {
  const ask = vi.spyOn(dialogs, "confirmAction").mockResolvedValue(false);
  onTestFinished(() => ask.mockRestore());
  const item = { ...review, files: changedFiles(1) };
  function Remote() {
    const [current, set] = useState<CodeReview>({ ...item, events: [{
      id: "thread", type: "commented", path: item.files[0].path, line: 2, side: "RIGHT",
      actor: teammate, createdAt: item.createdAt, body: "Another thread",
    }] });
    return <>
      <button onClick={() => set(item)}>remove thread</button>
      <button onClick={() => set({ ...item, files: [] })}>remove file</button>
      <DiffView review={current} onReload={vi.fn()}/>
    </>;
  }
  const user = userEvent.setup();
  const router = mountDraftPage(<Remote/>);
  await typeDraft();
  expect(screen.getByText("Another thread")).toBeVisible();
  fireEvent.click(screen.getByText("remove thread"));
  expect(await screen.findByLabelText("Inline comment")).toHaveValue("Keep this");
  fireEvent.click(screen.getByText("remove file"));
  expect(screen.getByText("No files changed")).toBeVisible();
  expect(blocksUnload()).toBe(true);
  await act(() => router.navigate(-1));
  expect(ask).toHaveBeenCalledOnce();
  expect(screen.getByText("Keep this")).toBeVisible();
  expect(screen.getByText(item.files[0].path)).toBeVisible();
  expect(screen.queryByRole("button", { name: "Comment" })).toBeNull();
  await user.click(screen.getByRole("button", { name: "Copy" }));
  expect(await navigator.clipboard.readText()).toBe("Keep this");
  await user.click(screen.getByRole("button", { name: "Discard" }));
  expect(screen.queryByText("Keep this")).toBeNull();
  expect(blocksUnload()).toBe(false);
});

it("does not prompt to discard when only the same diff query changes", async () => {
  const ask = vi.spyOn(dialogs, "confirmAction").mockResolvedValue(true);
  onTestFinished(() => ask.mockRestore());
  const router = mountDraftPage(<DiffView review={{ ...review, files: changedFiles(1) }} onReload={vi.fn()}/>);
  await typeDraft();
  await act(() => router.navigate("/?showAgent=true"));
  expect(screen.getByLabelText("Inline comment")).toHaveValue("Keep this");
  expect(ask).not.toHaveBeenCalled();
  expect(blocksUnload()).toBe(true);
  await act(() => router.navigate("/away"));
  expect(ask).toHaveBeenCalledOnce();
});

it("keeps the review draft protected across Inbox filters in the same workspace", async () => {
  const ask = vi.spyOn(dialogs, "confirmAction").mockResolvedValue(false);
  const router = createMemoryRouter([
    { path: "/:workspace/inbox/*", element: <DiffView review={{ ...review, files: changedFiles(1) }} onReload={vi.fn()}/> },
  ], { initialEntries: ["/workspace/inbox"] });
  onTestFinished(() => { ask.mockRestore(); router.dispose(); });
  renderUI(<I18nProvider><RouterProvider router={router}/></I18nProvider>);
  await typeDraft();
  await act(() => router.navigate("/workspace/inbox/priority"));
  expect(ask).not.toHaveBeenCalled();
  await act(() => router.navigate("/other/inbox"));
  expect(ask).toHaveBeenCalledOnce();
  expect(screen.getByLabelText("Inline comment")).toHaveValue("Keep this");
});

it.each(["RIGHT", "LEFT"])("keeps a draft for copying when only the opposite side still has line 2 (%s)", async side => {
  const file = changedFiles(1)[0];
  const patch = (side === "RIGHT" ? "@@ -2 +8 @@" : "@@ -8 +2 @@") + "\n-before\n+after";
  function Remote() {
    const [current, set] = useState(file);
    return <>
      <button onClick={() => set({ ...file, patch })}>replace hunk</button>
      <button onClick={() => set(file)}>restore hunk</button>
      <DiffView review={{ ...review, files: [current] }} onReload={vi.fn()}/>
    </>;
  }
  mountDraftPage(<Remote/>);
  fireEvent.click(await screen.findByLabelText(side === "RIGHT" ? "Comment on line 2" : "Comment on removed line 2"));
  fireEvent.change(screen.getByLabelText("Inline comment"), { target: { value: "Keep this" } });
  api.commentOnReview.mockReset().mockResolvedValue(review);
  await act(async () => { fireEvent.click(screen.getByText("replace hunk")); });
  const composer = screen.queryByLabelText("Inline comment");
  if (composer) fireEvent.keyDown(composer, { key: "Enter", ctrlKey: true });
  expect(api.commentOnReview).not.toHaveBeenCalled();
  expect(screen.getByText("File no longer in this diff")).toBeVisible();
  expect(screen.getByText("Keep this")).toBeVisible();
  expect(screen.getByLabelText(side === "RIGHT" ? "Comment on line 8" : "Comment on removed line 8")).toBeVisible();
  expect(blocksUnload()).toBe(true);
  fireEvent.click(screen.getByText("restore hunk"));
  expect(await screen.findByLabelText("Inline comment")).toHaveValue("Keep this");
});

it.each(["computing", "too large", "error", "collapse", "focus elsewhere", "filter", "same patch"])(
  "keeps the inline selection through a diff change (%s)", async mode => {
    const [file, otherFile] = changedFiles(2);
    const item: CodeReview = { ...review, id: mode, events: [{
      id: "other", type: "commented", body: "Another file", path: otherFile.path, line: 8, actor: teammate, createdAt: review.createdAt,
    }] };
    let change!: (next: CodeReview["files"][number]) => void;
    function Host() {
      const [current, set] = useState<CodeReview["files"][number]>(file);
      useLayoutEffect(() => { change = set; }, []);
      return <DiffView review={{ ...item, files: [current, { ...otherFile, patch: "@@ -8 +8 @@\n-before\n+after" }] }} onReload={vi.fn()}/>;
    }
    mountDraftPage(<Host/>);
    await typeDraft();
    const box = () => screen.getByLabelText("Inline comment") as HTMLTextAreaElement;
    const original = box();
    original.focus();
    original.setSelectionRange(2, 5, "backward");
    const checkDraft = () => {
      expect(screen.queryByText("File no longer in this diff")).toBeNull();
      expect(blocksUnload()).toBe(true);
      const input = box();
      expect(input.closest("[data-diff-file]")).toHaveAttribute("data-diff-file", file.path);
      expect(input).toHaveValue("Keep this");
      expect([input.selectionStart, input.selectionEnd, input.selectionDirection]).toEqual([2, 5, "backward"]);
      if (mode !== "focus elsewhere") expect(input).toHaveFocus();
    };
    if (mode === "filter") {
      fireEvent.click(screen.getByRole("button", { name: /^Comments/ }));
      expect(screen.queryByLabelText("Inline comment")).toBeNull();
      expect(screen.queryByText("File no longer in this diff")).toBeNull();
      fireEvent.click(screen.getByRole("button", { name: "All" }));
    } else if (mode === "collapse" || mode === "focus elsewhere") {
      fireEvent.click(screen.getAllByLabelText("Collapse file contents")[0]);
      expect(screen.queryByLabelText("Inline comment")).toBeNull();
      const other = screen.getByLabelText("Display options");
      if (mode === "focus elsewhere") other.focus();
      fireEvent.click(screen.getByLabelText("Expand file contents"));
      if (mode === "focus elsewhere") expect(other).toHaveFocus();
    } else if (mode === "same patch") {
      await act(async () => change({ ...file }));
      expect(box()).toBe(original);
    } else {
      const { DiffComputer } = await import("@/lib/diff-computer");
      const compute = DiffComputer.prototype.computeFileDiff;
      let release!: () => void;
      const hold = new Promise<void>(resolve => { release = resolve; });
      const spy = vi.spyOn(DiffComputer.prototype, "computeFileDiff").mockImplementation(async function* (this: InstanceType<typeof DiffComputer>, ...args) {
        if (mode === "error") throw new Error("unavailable");
        if (mode === "computing") await hold;
        yield* compute.apply(this, args);
      });
      try {
        await act(async () => change(mode === "too large" ? { ...file, patch: "", patchUnavailable: true }
          : { ...file, patch: file.patch.replace("id = 0", "id = 3") }));
        expect(spy).toHaveBeenCalled();
        if (mode === "too large") expect(screen.getByText("This diff is too large to display")).toBeVisible();
        if (mode === "error") expect(screen.getByText("Diff compute failed")).toBeVisible();
        checkDraft();
        api.commentOnReview.mockClear();
        expect(screen.getByRole("button", { name: "Comment" })).toBeDisabled();
        fireEvent.keyDown(box(), { key: "Enter", ctrlKey: true });
        expect(api.commentOnReview).not.toHaveBeenCalled();
      } finally {
        await act(async () => release());
        spy.mockRestore();
      }
      if (mode !== "computing") await act(async () => change(file));
    }
    checkDraft();
    expect(screen.getByRole("button", { name: "Comment" })).toBeEnabled();
  },
);
