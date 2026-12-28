import { canChoosePerson } from '@/components/projects-page/project-people'
import { firstById } from '@/lib/first-by-id'
import { refreshAfterConfirmedWrite } from '@/lib/confirmed-write'
import { AlertCircle, GitMerge, GitPullRequest, RefreshCw, Search, Zap } from "lucide-react";
import { useEffect, useMemo, useRef, useState } from "react";
import { useLocation } from "react-router-dom";
import { Virtuoso } from "react-virtuoso";
import { toast } from "@/lib/toast";

import { Avatar } from "@/components/issue/issue-row";
import { usePropertyCommand } from "@/components/property/use-property-command";
import { Dialog, DialogContent, DialogTitle } from "@/components/ui/dialog";
import { CheckboxMark } from "@/components/ui/checkbox-mark";
import { useI18n } from "@/i18n/i18n";
import { useIssuesById } from '@/components/issue/use-issues-by-id';
import { useIssueSearch } from '@/components/issue/use-issue-search';
import { usePhoneLayout } from "@/hooks/use-phone-layout";
import { toggleFavoriteFor } from "@/lib/favorites";
import { isWorkspaceAdmin } from "@/lib/settings-access";
import { importReviews, submitReview, syncReview, updateIntegrationConnection, updateReview, updateUserSettings } from "@/lib/api";
import { agentPath, integrationSettingsPath, reviewAgentPath, reviewPath, reviewsPath, type ReviewRouteTab } from "@/lib/app-routes";
import type { BootstrapData, CodeReview } from "@/types/flow";

import "./reviews-page.css";
import { ReviewFilters, ReviewDisplayMenu } from "./review-list-controls";
import {
  compareReviews,
  defaultReviewDisplay,
  groupReviews,
  matchesReviewFilters,
  reviewBaseItems,
  reviewGroupCollapsedByDefault,
  reviewShortAge,
  reviewStatus,
  reviewStatusLabels,
  type ReviewDisplay,
} from "./review-list-model";
import { ReviewsEmptyIllustration } from "./reviews-empty-illustration";
import { ReviewsOnboarding } from "./reviews-onboarding";
import { ReviewsTopbar } from "./reviews-topbar";
import { useReviewListControls } from "./use-review-list-controls";
import { UserAvatar } from "@/components/ui/user-avatar";
import { PersonHover } from "@/components/property/person-info";
import { CodeReviewAccessActions } from "./code-review-access-actions";
import { resolveCodeReviewAccess } from "@/lib/code-access";
import { ReviewDraftHost } from "./review-drafts";
import { DiffView } from "./diff-view";
import { EditableDiffView } from "./editable-diff-view";
import { PullRequestHeader } from "./pull-request-header";
import { PullRequestActionsMenu } from "./pull-request-actions-menu";
import { PullRequestReviewActions } from "./pull-request-review-actions";
import { reviewPrimaryAction, type ReviewDecision } from "./pull-request-review-model";
// coding sessions (track G)
import { ReviewCodingSessionActions } from "@/components/coding-sessions/review-coding-actions";
import { ReviewAgentPanel, ReviewAgentToggle, useReviewCodingSessionId } from "@/components/coding-sessions/review-agent-panel";
import { resolvePreferredMergeMethod, type MergeMethod } from "./pull-request-merge-method";
import { PullRequestReviewShortcutsProvider } from "./pull-request-review-shortcuts-context";
import { useOptionalPullRequestReviewShortcuts } from "./pull-request-review-shortcuts";
import { reviewProviderIdentifier } from "./review-provider-model";
import { ReviewStateIcon, ReviewTitle } from "./review-state-icon";
import { ReviewGroupChevron, ReviewPhoneStateIcon } from "./review-row-icons";
import { ReviewOverview } from "./review-overview";
import { getAnchoredCommentEvent, getAnchoredCommentRedirectPath, scrollToAnchoredComment } from "@/lib/review-comment-navigation";
import { AiBurstGlyph } from "@/components/ui/agent-glyph";

export function ReviewsPage({
  data,
  view,
  review,
  tab = "overview",
  onNavigate,
  onReload,
  onOpenSidebar,
  returnPath,
  agentSessionId,
  showAgent,
  embedded,
}: {
  data: BootstrapData;
  view: "for-you" | "created";
  review?: CodeReview;
  tab?: ReviewRouteTab;
  onNavigate: (path: string, options?: { replace: boolean }) => void;
  onReload: () => Promise<void>;
  onOpenSidebar?: () => void;
  returnPath?: string;
  /** A coding session of this pull request, opened in the agent panel (`?agentSessionId=…`). */
  agentSessionId?: string;
  /** `?showAgent=false` hides the agent panel and `?showAgent=true` shows it; unset follows where the session came from. */
  showAgent?: boolean;
  /**
   * The review hosted inside another page (the inbox detail pane): no list, no sidebar button, and "full window" opens the
   * review page instead. Navigation stays with the host, which receives every path in `onNavigate`.
   */
  embedded?: { onOpenFull: () => void };
}) {
  const { t } = useI18n();
  const [fullWindowState, setFullWindow] = useState(false);
  const fullWindow = embedded ? false : fullWindowState;
  const embeddedRoot = useRef<HTMLDivElement>(null);
  const [busy, setBusy] = useState(false);
  const [picker, setPicker] = useState<"reviewers" | "issues" | null>(null);
  // The coding session behind this pull request: the one the URL names, else the one that opened it (found through
  // the linked issue). A session named in the URL opens its agent panel unless `?showAgent=false`; one found through
  // the pull request keeps the panel closed until "Show agent" (`?showAgent=true`).
  const linkedSessionId = useReviewCodingSessionId(review, data, !agentSessionId);
  const sessionId = agentSessionId ?? linkedSessionId;
  const agentOpen = Boolean(review && sessionId) && (agentSessionId ? showAgent !== false : showAgent === true);
  const mutate = async (input: Parameters<typeof updateReview>[1]) => {
    if (!review) return;
    const pending = Object.entries(input).filter(([, value]) => value !== undefined);
    if (input.favorite !== undefined && pending.length === 1) {
      void toggleFavoriteFor(data, "review", review.id, input.favorite, review.favorite);
      return;
    }
    setBusy(true);
    try {
      await updateReview(review.id, input);
      refreshAfterConfirmedWrite(onReload);
    } catch (error) {
      toast.error(error instanceof Error ? error.message : t("Could not update review"));
    } finally {
      setBusy(false);
    }
  };
  return (
    <PullRequestReviewShortcutsProvider
      scope={embedded ? embeddedRoot : undefined}
      handlers={{
        toggleReviewLayout: () => {
          if (!review) return;
          if (embedded) embedded.onOpenFull();
          else setFullWindow((value) => !value);
        },
      }}
    >
      <main ref={embeddedRoot} data-embedded-review={embedded ? "" : undefined} className={`${embedded ? "reviews-embedded" : "flow-framed-workspace"} reviews-workspace ${review ? "has-detail" : ""} ${fullWindow ? "is-full-window" : ""} ${agentOpen ? "has-agent-panel" : ""}`}>
        {review ? (
          <section className="reviews-detail-pane">
            <ReviewDetail
              returnPath={returnPath}
              data={data}
              review={review}
              tab={tab}
              busy={busy}
              setBusy={setBusy}
              fullWindow={fullWindow}
              onToggleFull={embedded ? () => embedded.onOpenFull() : setFullWindow}
              embedded={Boolean(embedded)}
              onNavigate={onNavigate}
              onMutate={mutate}
              onReload={onReload}
              onOpenPicker={setPicker}
              onOpenSidebar={onOpenSidebar}
              agentSessionId={sessionId}
              agentInURL={Boolean(agentSessionId)}
              agentShown={agentOpen}
            />
          </section>
        ) : (
          <ReviewList data={data} view={view} onNavigate={onNavigate} onReload={onReload} onOpenSidebar={onOpenSidebar} />
        )}
        {review && picker && (
          <PeopleIssuePicker
            type={picker}
            data={data}
            review={review}
            onClose={() => setPicker(null)}
            onSave={async (ids) => {
              await mutate(picker === "reviewers" ? { reviewerIds: ids } : { issueIds: ids });
              setPicker(null);
            }}
          />
        )}
      </main>
    </PullRequestReviewShortcutsProvider>
  );
}

function ReviewList({
  data,
  view,
  onNavigate,
  onReload,
  onOpenSidebar,
}: {
  data: BootstrapData;
  view: "for-you" | "created";
  onNavigate: (path: string) => void;
  onReload: () => Promise<void>;
  onOpenSidebar?: () => void;
}) {
  const { t } = useI18n();
  const phone = usePhoneLayout();
  const onboarding = !phone && !data.reviews.length && !data.integrationConnections.some(item => item.provider === "github" || item.provider === "gitlab") && data.userSettings?.[data.viewer.id]?.codeReviewsEnabled !== false;
  const [optingOut, setOptingOut] = useState(false);
  const optOut = async () => {
    if (optingOut) return;
    setOptingOut(true);
    try {
      await updateUserSettings({ codeReviewsEnabled: false });
      refreshAfterConfirmedWrite(onReload);
      onNavigate(agentPath(data.workspace.urlKey));
    } catch (error) {
      toast.error(error instanceof Error ? error.message : t("Could not update settings"));
    } finally {
      setOptingOut(false);
    }
  };
  const { filters, setFilters, display, setDisplay } = useReviewListControls(data.workspace.id, data.viewer.id, view);
  const [filterHost, setFilterHost] = useState<HTMLDivElement | null>(null);
  const [toggledGroups, setToggledGroups] = useState<Set<string>>(new Set());
  const baseItems = useMemo(() => reviewBaseItems(data, view, display), [data, view, display]);
  const visible = useMemo(() => baseItems.filter((item) => matchesReviewFilters(item, filters)).sort((a, b) => compareReviews(a, b, display)), [baseItems, filters, display]);
  const groups = useMemo(() => groupReviews(visible, display, data.viewer.id), [visible, display, data.viewer.id]);
  const grouped = display.grouping !== "none";
  const sections = useMemo(() => groups.map(group => ({
    ...group,
    collapsed: grouped && reviewGroupCollapsedByDefault(group.id) !== toggledGroups.has(group.id),
  })), [groups, grouped, toggledGroups]);
  const virtual = visible.length > 0 && baseItems.length > 80;
  const entries = useMemo(() => {
    if (!virtual) return undefined;
    const rows: ({ group: (typeof sections)[number]; spaced: boolean; key: string } | { item: CodeReview; key: string })[] = [];
    sections.forEach((section, index) => {
      if (grouped) rows.push({ group: section, spaced: index > 0, key: `group:${section.id}` });
      if (!section.collapsed) {
        for (const item of section.items) rows.push({ item, key: `review:${item.id}` });
      }
    });
    return rows;
  }, [sections, grouped, virtual]);
  const renderGroupHeading = (section: (typeof sections)[number]) => (
    <button
      type="button"
      aria-expanded={!section.collapsed}
      className="review-group-heading"
      title={t("Toggle group")}
      onClick={() => setToggledGroups(current => {
        const next = new Set(current);
        if (next.has(section.id)) next.delete(section.id);
        else next.add(section.id);
        return next;
      })}
    >
      {display.grouping === "author" || display.grouping === "repository" ? <span data-i18n-ignore>{section.label}</span> : <span>{t(section.label)}</span>}
      <small>{section.items.length}</small>
      <i className="review-group-disclosure" aria-hidden="true" />
      <ReviewGroupChevron className="review-group-chevron" />
    </button>
  );
  const renderRow = (item: CodeReview) => {
    const href = reviewPath(data.workspace.urlKey, item);
    return <ReviewRow key={item.id} item={item} display={display} href={href} onOpen={() => onNavigate(href)} />;
  };
  const access = resolveCodeReviewAccess(data);
  // "Sync now": imports the open pull and merge requests of every connected
  // repository, for code hosts whose webhooks do not reach Flow.
  const [syncing, setSyncing] = useState(false);
  const syncNow = async () => {
    setSyncing(true);
    try {
      const result = await importReviews();
      refreshAfterConfirmedWrite(onReload);
      if (result.rateLimitedUntil) toast.error(t("The code host's rate limit is reached; the rest syncs later"));
      else if (result.errors.length) toast.error(`${t("Some repositories could not be synced")}: ${result.errors[0]}`);
      else if (!result.repositories) toast.error(t("No connected repositories to sync"));
      else toast.success(t("Synced: {count} new reviews").replace("{count}", () => String(result.imported)));
    } catch (error) {
      toast.error(error instanceof Error ? error.message : t("Could not sync with the code host"));
    } finally {
      setSyncing(false);
    }
  };
  const tabs = useMemo(() => [
    { id: "for-you" as const, label: "For you", phoneLabel: "To review", path: reviewsPath(data.workspace.urlKey) },
    { id: "created" as const, label: "Created", phoneLabel: "Created", path: reviewsPath(data.workspace.urlKey, "created") },
  ].map((item) => ({
    ...item,
    // The incoming badge counts review requests; the viewer's own pull requests live under Created.
    // Keep the count independent of the selected tab so switching views cannot change its meaning.
    count: reviewBaseItems(data, item.id, defaultReviewDisplay(item.id)).filter((review) => item.id === 'created' || review.author.id !== data.viewer.id).length,
  })), [data]);
  return (
    <section className="reviews-list-pane">
      <div className="reviews-header">
        <ReviewsTopbar onOpenSidebar={onOpenSidebar}>
          {onboarding && <button className="reviews-get-started" type="button" onClick={() => onNavigate(integrationSettingsPath(data.workspace.urlKey, "github"))}>{t("Get started")}</button>}
          <div className="reviews-topbar-actions">
            {onboarding ? <button className="reviews-opt-out" type="button" disabled={optingOut} onClick={() => void optOut()}>{t("I don't do code review")}</button> : <>
            {/* Running the import is for workspace admins; members would only get a refusal. */}
            {isWorkspaceAdmin(data) && <button type="button" className="review-ghost-button" aria-label={t("Sync now")} title={t("Sync now")} disabled={syncing} aria-busy={syncing} onClick={() => void syncNow()}>
              <RefreshCw className={syncing ? "reviews-sync-spinning" : undefined} />
            </button>}
            <ReviewFilters filters={filters} data={data} items={baseItems} onChange={setFilters} filterBarHost={filterHost} />
            <ReviewDisplayMenu display={display} view={view} onChange={setDisplay} />
            </>}
          </div>
        </ReviewsTopbar>
        {!onboarding && <nav className="reviews-tabs" aria-label={t("Reviews")}>
          {tabs.map((item) => (
            <a
              key={item.id}
              className={view === item.id ? "active" : ""}
              aria-current={view === item.id ? "page" : undefined}
              href={item.path}
              onClick={(event) => {
                event.preventDefault();
                onNavigate(item.path);
              }}
            >
              <span className="reviews-tab-label reviews-tab-label--desktop">{t(item.label)}</span>
              <span className="reviews-tab-label reviews-tab-label--phone">{t(item.phoneLabel)}</span>
              {item.count > 0 && <span className="reviews-tab-count">{item.count}</span>}
            </a>
          ))}
        </nav>}
      </div>
      <div className="review-filter-host" ref={setFilterHost} />
      {entries ? (
        <Virtuoso
          className="review-groups review-groups--virtual"
          data={entries}
          initialItemCount={20}
          defaultItemHeight={40}
          increaseViewportBy={160}
          computeItemKey={(_index, row) => row.key}
          itemContent={(_index, row) => "item" in row ? renderRow(row.item) : (
            <div className="review-group-entry" data-spaced={row.spaced || undefined}>{renderGroupHeading(row.group)}</div>
          )}
        />
      ) : visible.length ? (
        <div className="review-groups">
          {sections.map(section => (
            <section key={section.id}>
              {grouped && renderGroupHeading(section)}
              {!section.collapsed && section.items.map(renderRow)}
            </section>
          ))}
        </div>
      ) : onboarding ? (
        <ReviewsOnboarding onConnect={(provider) => onNavigate(integrationSettingsPath(data.workspace.urlKey, provider))} />
      ) : !filters.length && access.reason !== "granted" ? (
        <CodeReviewAccessActions
          data={data}
          variant="empty"
          onAction={(target) => {
            if (target.kind === "grant-code-access") {
              const connection = data.integrationConnections.find((item) => item.provider === "github" && (item.status === "connected" || item.status === "configured"));
              if (!connection) {
                onNavigate(integrationSettingsPath(data.workspace.urlKey, "github"));
                return;
              }
              void updateIntegrationConnection(connection.provider, connection.id, {
                config: { ...(connection.config ?? {}), codeAccess: "true" },
              })
                .then(() => refreshAfterConfirmedWrite(onReload))
                .catch((error: unknown) => toast.error(error instanceof Error ? error.message : t("Could not enable code access")));
              return;
            }
            onNavigate(integrationSettingsPath(data.workspace.urlKey, target.provider));
          }}
        />
      ) : !filters.length && !data.integrationConnections.some((item) => item.provider === "github" || item.provider === "gitlab") ? (
        <ReviewEmpty onConnect={(provider) => onNavigate(integrationSettingsPath(data.workspace.urlKey, provider))} />
      ) : filters.length ? (
        <div className="reviews-filter-empty">
          <strong>{t("No reviews matching the filters")}</strong>
          <button type="button" onClick={() => setFilters([])}>
            {t("Clear filters")}
          </button>
        </div>
      ) : (
        <div className="reviews-selection-empty">
          <div className="reviews-empty-illustration">
            <ReviewsEmptyIllustration />
          </div>
          <span className="reviews-empty-text">{t(view === "created" ? "No open reviews" : "Nothing to review")}</span>
        </div>
      )}
    </section>
  );
}

function ReviewRow({ item, href, onOpen, display }: { item: CodeReview; href: string; onOpen: () => void; display: ReviewDisplay }) {
  const { t } = useI18n();
  const metadata = display.properties.some((id) => ["repository", "id", "status"].includes(id));
  return (
    <a
      className="review-row review-list-row"
      href={href}
      onClick={(event) => {
        if (event.metaKey || event.ctrlKey || event.shiftKey || event.button !== 0) return;
        event.preventDefault();
        onOpen();
      }}
    >
      <span className="review-row-inner">
        <ReviewStateIcon review={item} className="review-row-icon" />
        <ReviewPhoneStateIcon review={item} className="review-row-icon review-row-icon--phone" />
        <span className="review-list-row__content">
          <span className="review-list-row__title" data-i18n-ignore>
            <ReviewTitle title={item.title} />
          </span>
          {metadata && (
            <small className="review-list-row__metadata">
              {display.properties.includes("repository") && <span data-i18n-ignore>{item.repositoryName}</span>}
              {display.properties.includes("id") && <span data-i18n-ignore>{reviewProviderIdentifier(item)}</span>}
              {display.properties.includes("status") && <span>{t(reviewStatusLabels[reviewStatus(item)])}</span>}
            </small>
          )}
        </span>
        {display.properties.includes("quick") && item.quickToReview && <Zap className="review-row-quick" aria-label={t("Quick to review")} />}
        {display.properties.includes("author") && (
          <PersonHover person={item.author}>
            <span>
              <UserAvatar name={item.author.displayName} avatarUrl={item.author.avatarUrl} className="review-filter-avatar" userId={item.author.id} />
            </span>
          </PersonHover>
        )}
        {display.properties.includes("opened") && (
          <time dateTime={item.createdAt} title={new Date(item.createdAt).toLocaleString()}>
            {reviewShortAge(item.createdAt)}
          </time>
        )}
      </span>
    </a>
  );
}

function ReviewEmpty({ onConnect }: { onConnect: (provider: "github" | "gitlab") => void }) {
  const { t } = useI18n();
  return (
    <div className="reviews-empty">
      <GitPullRequest />
      <strong>{t("Connect a code host")}</strong>
      <span>{t("Connect GitHub or GitLab to sync pull and merge requests.")}</span>
      <div>
        <button type="button" onClick={() => onConnect("github")}>
          <GitPullRequest />
          GitHub
        </button>
        <button type="button" onClick={() => onConnect("gitlab")}>
          <GitMerge />
          GitLab
        </button>
      </div>
    </div>
  );
}

function ReviewDetail({
  returnPath,
  data,
  review,
  tab,
  busy,
  setBusy,
  fullWindow,
  onToggleFull,
  onNavigate,
  onMutate,
  onReload,
  onOpenPicker,
  onOpenSidebar,
  agentSessionId,
  agentInURL,
  agentShown,
  embedded,
}: {
  embedded?: boolean;
  returnPath?: string;
  data: BootstrapData;
  review: CodeReview;
  tab: ReviewRouteTab;
  busy: boolean;
  setBusy: (busy: boolean) => void;
  fullWindow: boolean;
  onToggleFull: (value: boolean) => void;
  onNavigate: (path: string, options?: { replace: boolean }) => void;
  onMutate: (input: Parameters<typeof updateReview>[1]) => Promise<void>;
  onReload: () => Promise<void>;
  onOpenPicker: (value: "reviewers" | "issues") => void;
  onOpenSidebar?: () => void;
  agentSessionId?: string;
  /** The session came from the URL (`?agentSessionId=`) rather than from the pull request. */
  agentInURL?: boolean;
  agentShown: boolean;
}) {
  const { t } = useI18n();
  const [mergeMethod, setMergeMethod] = useState<MergeMethod>(() => resolvePreferredMergeMethod(data.userSettings[data.viewer.id]?.mergeStrategy));
  const [editableDiff, setEditableDiff] = useState(false);
  const [submitOpen, setSubmitOpen] = useState(false);
  const issues = [...useIssuesById(review.issueIds, data).values()];
  const reviewers = data.users.filter((user) => review.reviewerIds.includes(user.id));
  const primary = reviewPrimaryAction(review, data.viewer.id);
  const canReview = primary.kind === "submitReview" || primary.kind === "reviewAgain";
  const backPath = returnPath ?? reviewsPath(data.workspace.urlKey);

  const submit = async (decision: ReviewDecision, body: string) => {
    setBusy(true);
    try {
      await submitReview(review.id, { decision, body });
      refreshAfterConfirmedWrite(onReload);
      setSubmitOpen(false);
      return true;
    } catch (error) {
      toast.error(error instanceof Error ? error.message : t("Could not submit review"));
      return false;
    } finally {
      setBusy(false);
    }
  };
  const quickApprove = async () => {
    try {
      await submitReview(review.id, { decision: "approve", body: "" });
      refreshAfterConfirmedWrite(onReload);
    } catch (error) {
      toast.error(error instanceof Error ? error.message : t("Could not submit review"));
    }
  };
  const merge = async (method: MergeMethod) => {
    setMergeMethod(method);
    await onMutate({ status: "merged", mergeMethod: method });
    // The last merge method used becomes the default for the next pull request.
    const mergeStrategy = { squash: "Squash and merge", merge: "Merge commit", rebase: "Rebase and merge" }[method];
    if (data.userSettings[data.viewer.id]?.mergeStrategy !== mergeStrategy) void updateUserSettings({ mergeStrategy }).catch(() => undefined);
  };

  // Files and comments come from the code host: refresh them when the review
  // opens (skipped server-side when synced in the last 30 seconds).
  const hostReview = review.provider === "github" || review.provider === "gitlab";
  const codeHost = review.provider === "gitlab" ? "GitLab" : "GitHub";
  // "Sync with GitHub": a forced sync that also retries unsynced comments.
  const syncWithHost = async () => {
    try {
      const updated = await syncReview(review.id, true);
      refreshAfterConfirmedWrite(onReload);
      if (updated?.syncError) toast.error(updated.syncError);
      else toast.success(t(`Synced with ${codeHost}`));
    } catch (error) {
      toast.error(error instanceof Error ? error.message : t("Could not sync with the code host"));
    }
  };
  const openSync = useRef({ syncedAt: review.syncedAt, onReload });
  useEffect(() => {
    openSync.current = { syncedAt: review.syncedAt, onReload };
  });
  useEffect(() => {
    // Once per opened review.
    if (!hostReview) return;
    let cancelled = false;
    void (async () => {
      try {
        const updated = await syncReview(review.id, false);
        if (!cancelled && updated && updated.syncedAt !== openSync.current.syncedAt) refreshAfterConfirmedWrite(openSync.current.onReload);
      } catch {
        // The review stays as stored; the actions menu can sync again.
      }
    })();
    return () => {
      cancelled = true;
    };
  }, [review.id, hostReview]);

  const shortcuts = useOptionalPullRequestReviewShortcuts();
  // Where "Show agent", "Close chat" and the diff chip lead: a session named in the URL stays in it; one found through
  // the pull request only toggles `?showAgent=true`.
  const agentPath = (sessionId: string, options: { tab?: ReviewRouteTab; showAgent?: boolean }) =>
    agentInURL
      ? reviewAgentPath(data.workspace.urlKey, review, sessionId, options)
      : `${reviewPath(data.workspace.urlKey, review, options.tab ?? "changes")}${options.showAgent === false ? "" : "?showAgent=true"}`;
  useEffect(() => {
    if (!shortcuts) return;
    return shortcuts.register({
      toggleReviewLayout: () => onToggleFull(!fullWindow),
      submitReview: () => canReview && setSubmitOpen(true),
      approve: () => canReview && void quickApprove(),
      openInProvider: () => window.open(review.url, "_blank", "noopener,noreferrer"),
      selectReviewers: () => onOpenPicker("reviewers"),
      toggleFavorite: () => void onMutate({ favorite: !review.favorite }),
      openOverview: () => onNavigate(reviewPath(data.workspace.urlKey, review)),
      openGuide: () => onNavigate(reviewPath(data.workspace.urlKey, review, "review")),
      openDiff: () => onNavigate(reviewPath(data.workspace.urlKey, review, "changes")),
    });
  });
  useEffect(() => {
    const onKeyDown = (event: KeyboardEvent) => {
      // An embedded review leaves Escape to the page that hosts it.
      if (embedded || event.key !== "Escape" || event.defaultPrevented) return;
      const target = event.target as HTMLElement | null;
      if (target?.closest("input,textarea,[contenteditable=true],[role=dialog],[role=menu]")) return;
      if (fullWindow) onToggleFull(false);
      else onNavigate(backPath);
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [embedded, fullWindow, onToggleFull, onNavigate, backPath]);
  const navigationKey = useLocation().key;
  const revealedHash = useRef("");
  useEffect(() => { revealedHash.current = ""; }, [navigationKey, review.id, tab, data.workspace.urlKey]);
  useEffect(() => {
    const hash = typeof window !== "undefined" ? window.location.hash : "";
    if (!hash || hash === revealedHash.current) return;
    const anchored = getAnchoredCommentEvent(review.events, hash);
    if (anchored && tab !== (anchored.path ? "changes" : "overview")) {
      onNavigate(getAnchoredCommentRedirectPath({
        reviewPath: reviewPath(data.workspace.urlKey, review, tab),
        events: review.events,
        targetCommentHash: hash,
        search: window.location.search,
      }), { replace: true });
      return;
    }
    if (anchored?.path) return;
    const timer = window.setTimeout(() => {
      if (scrollToAnchoredComment(hash)) revealedHash.current = hash;
    }, 50);
    return () => window.clearTimeout(timer);
  }, [navigationKey, review.events, review.id, tab, data.workspace.urlKey, onNavigate, review]);

  const tabSearch = agentSessionId && agentInURL ? `?showAgent=${agentShown}&agentSessionId=${encodeURIComponent(agentSessionId)}` : agentShown ? "?showAgent=true" : "";
  const pageUrl = new URL(reviewPath(data.workspace.urlKey, review, tab) + tabSearch, location.origin).href;
  return (
    <>
      <div className="review-detail-chrome">
      <PullRequestHeader
        pageUrl={pageUrl}
        data={data}
        review={review}
        issues={issues}
        tab={tab}
        fullWindow={fullWindow}
        onToggleFull={onToggleFull}
        onNavigate={onNavigate}
        onMutate={onMutate}
        onOpenPicker={onOpenPicker}
        onOpenSidebar={onOpenSidebar}
        returnPath={backPath}
        tabSearch={tabSearch}
        tabActions={
          agentSessionId ? (
            <ReviewAgentToggle
              shown={agentShown}
              onToggle={() => onNavigate(agentPath(agentSessionId, { tab, showAgent: !agentShown }))}
            />
          ) : (
            <ReviewCodingSessionActions review={review} data={data} compact />
          )
        }
        menu={
          <PullRequestActionsMenu
            pageUrl={pageUrl}
            review={review}
            busy={busy}
            canQuickApprove={canReview}
            onMutate={onMutate}
            onOpenPicker={onOpenPicker}
            onQuickApprove={quickApprove}
            onMerge={merge}
            onSync={hostReview ? syncWithHost : undefined}
          />
        }
        actions={
          <>
            {/* coding sessions (track G): "Fix with agent" and quick actions */}
            <ReviewCodingSessionActions review={review} data={data} />
            <PullRequestReviewActions
              review={review}
              viewerId={data.viewer.id}
              busy={busy}
              mergeMethod={mergeMethod}
              submitOpen={submitOpen}
              onSubmitOpenChange={setSubmitOpen}
              onMerge={merge}
              onMutate={onMutate}
              onOpenPicker={onOpenPicker}
              onSubmit={submit}
            />
          </>
        }
      />
      </div>
      <div className={agentShown ? "review-agent-layout" : "review-agent-layout is-agent-hidden"}>
      <div className="review-detail-body review-agent-layout-main">
        {review.syncError && (
          <p className="review-detail-sync-error" role="status">
            <AlertCircle />
            <span>{t(`Could not sync with ${codeHost}`)}</span>
            <span data-i18n-ignore title={review.syncError}>
              {review.syncError}
            </span>
          </p>
        )}
        {tab === "overview" ? (
          <ReviewOverview
            data={data}
            review={review}
            issues={issues}
            reviewers={reviewers}
            busy={busy}
            onMutate={onMutate}
            onNavigate={onNavigate}
            onOpenPicker={onOpenPicker}
            onReload={onReload}
          />
        ) : tab === "review" ? (
          <ReviewGuide review={review} />
        ) : (
          <ReviewDraftHost key={review.id}>
            {editableDiff ? (
              <EditableDiffView review={review} onReload={onReload} onExit={() => setEditableDiff(false)} splitDisabled={!embedded && !fullWindow} />
            ) : (
              <DiffView review={review} onReload={onReload} onEditableChange={setEditableDiff} viewer={data.viewer} splitDisabled={!embedded && !fullWindow} />
            )}
          </ReviewDraftHost>
        )}
      </div>
      {agentSessionId && agentShown && (
        <ReviewAgentPanel
          sessionId={agentSessionId}
          data={data}
          onClose={() => onNavigate(agentPath(agentSessionId, { tab, showAgent: false }))}
          onOpenChanges={() => onNavigate(agentPath(agentSessionId, { tab: "changes" }))}
        />
      )}
      </div>
    </>
  );
}

function PeopleIssuePicker({
  type,
  data,
  review,
  onClose,
  onSave,
}: {
  type: "reviewers" | "issues";
  data: BootstrapData;
  review: CodeReview;
  onClose: () => void;
  onSave: (ids: string[]) => Promise<void>;
}) {
  const { t } = useI18n();
  const initial = type === "reviewers" ? review.reviewerIds : review.issueIds,
    [selected, setSelected] = useState(initial),
    [busy, setBusy] = useState(false);
  const [query, setQuery] = useState('');
  const linked = useIssuesById(type === 'issues' ? selected : [], data);
  const issueOptions = useIssueSearch(query, data.issues, type === 'issues' && Boolean(data.issueCollectionPaged), data.workspace.urlKey);
  const reviewers = useMemo(() => type === "reviewers" ? firstById(data.users) : undefined, [type, data.users]);
  const options =
    type === "reviewers"
      ? data.users.filter(user => canChoosePerson(user, data.invitations, data.members) || selected.includes(user.id)).map((user) => ({
          id: user.id,
          label: user.displayName,
          keywords: `${user.name} ${user.email}`,
        }))
      : [...new Map([...linked.values(), ...issueOptions].map(issue => [issue.id, issue])).values()].map((issue) => ({
          id: issue.id,
          label: `${issue.identifier} ${issue.title}`,
        }));
  const command = usePropertyCommand({
    closeOnSelect: false,
    open: true,
    options,
    selectedIds: selected,
    onOpenChange: (open) => !open && onClose(),
    onSelect: (option) => setSelected((current) => (current.includes(option.id) ? current.filter((id) => id !== option.id) : [...current, option.id])),
  });
  const { inputRef: filterInputRef } = command;
  return (
    <Dialog open onOpenChange={(value) => !value && onClose()}>
      <DialogContent className="review-picker-dialog" onInteractOutside={(event) => event.preventDefault()} onPointerDownOutside={(event) => event.preventDefault()}>
        <DialogTitle>{t(type === "reviewers" ? "Select reviewers" : "Link issues")}</DialogTitle>
        <label>
          <Search />
          <input
            ref={filterInputRef}
            autoFocus
            aria-label={t("Filter…")}
            placeholder={t("Filter…")}
            value={command.query}
            onChange={(event) => { command.onQueryChange(event.target.value); setQuery(event.target.value); }}
            onKeyDown={command.onKeyDown}
          />
        </label>
        <div role="listbox" aria-multiselectable onKeyDown={command.onKeyDown}>
          {command.filteredOptions.map((option) => {
            const checked = command.isSelected(option.id),
              user = reviewers?.get(option.id);
            return (
              <button
                type="button"
                role="option"
                aria-selected={command.activeId === option.id}
                aria-checked={checked}
                key={option.id}
                onPointerMove={() => command.setActiveId(option.id)}
                onFocus={() => command.setActiveId(option.id)}
                onClick={(event) => {
                  event.preventDefault();
                  event.stopPropagation();
                  command.choose(option);
                }}
              >
                <span role="checkbox" aria-checked={checked}>
                  {checked && <CheckboxMark />}
                </span>
                {user ? (
                  <>
                    <Avatar id={user.id} name={user.displayName} />
                    <strong data-i18n-ignore>{user.displayName}</strong>
                  </>
                ) : (
                  <>
                    <GitPullRequest />
                    <strong data-i18n-ignore>{option.label}</strong>
                  </>
                )}
              </button>
            );
          })}
        </div>
        <footer>
          <button type="button" onClick={onClose}>
            {t("Cancel")}
          </button>
          <button
            type="button"
            className="primary"
            disabled={busy}
            onClick={() => {
              setBusy(true);
              void onSave(selected).finally(() => setBusy(false));
            }}
          >
            {t("Save")}
          </button>
        </footer>
      </DialogContent>
    </Dialog>
  );
}

function ReviewGuide({ review }: { review: CodeReview }) {
  const { t } = useI18n();
  return (
    <div className="review-guide">
      <AiBurstGlyph size={16} />
      <h2>{t("Review guide")}</h2>
      <p>{t("Suggested focus areas from the files in this review.")}</p>
      {review.files.map((file, index) => (
        <article key={file.path}>
          <span>{index + 1}</span>
          <div>
            <strong data-i18n-ignore>{file.path}</strong>
            <p>{t(index === 0 ? "Check interaction behavior and keyboard accessibility." : "Confirm regression coverage and failure states.")}</p>
          </div>
        </article>
      ))}
    </div>
  );
}
