/**
 * PullRequestHeader — the pull request page chrome: breadcrumb row (issue ›
 * state icon, title, diff stat, favorite, actions) with the repository pill,
 * copy-link and full-window controls, then the Overview / Guide / Diff tab
 * pills with the primary review actions on the right.
 */
import type { ReactNode } from "react";
import { Expand, FileDiff, Link2, PanelLeft, Shrink, Star } from "lucide-react";
import { SidebarLeftIcon } from "@/components/ui/view-action-icons";
import { usePhoneLayout } from "@/hooks/use-phone-layout";

import { useI18n } from "@/i18n/i18n";
import { issuePath, reviewPath, reviewsPath, type ReviewRouteTab } from "@/lib/app-routes";
import { resolveCodeReviewAccess } from "@/lib/code-access";
import { toast } from "@/lib/toast";
import type { BootstrapData, CodeReview, Issue } from "@/types/flow";

import { reviewDocsOnly, reviewHeaderStat } from "./pull-request-review-model";
import { CodeHostIcon } from "./review-provider";
import { reviewProviderIdentifier } from "./review-provider-model";
import { ReviewPhoneStateIcon } from "./review-row-icons";
import { ReviewStateIcon, ReviewTitle } from "./review-state-icon";
import { StatusIcon } from "@/components/issue/issue-icons";

const REVIEW_TABS: { id: ReviewRouteTab; label: string }[] = [
  { id: "overview", label: "Overview" },
  { id: "review", label: "Guide" },
  { id: "changes", label: "Diff" },
];

export function PullRequestHeader({
  data,
  review,
  pageUrl,
  issues,
  tab,
  fullWindow,
  onToggleFull,
  onNavigate,
  onMutate,
  onOpenPicker,
  onOpenSidebar,
  returnPath,
  menu,
  actions,
  tabSearch = "",
  tabActions,
}: {
  data: BootstrapData;
  review: CodeReview;
  pageUrl: string;
  issues: Issue[];
  tab: ReviewRouteTab;
  fullWindow: boolean;
  onToggleFull: (value: boolean) => void;
  onNavigate: (path: string) => void;
  onMutate: (input: { favorite?: boolean }) => Promise<void>;
  onOpenPicker: (value: "reviewers" | "issues") => void;
  onOpenSidebar?: () => void;
  returnPath?: string;
  /** The "Pull request actions" menu trigger. */
  menu?: ReactNode;
  /** Primary review actions shown at the right of the tab row. */
  actions?: ReactNode;
  /** Kept on the tab links (`?showAgent=true&agentSessionId=…`), so the agent panel stays open across tabs. */
  tabSearch?: string;
  /** Controls at the end of the tabs row (the agent panel toggle). */
  tabActions?: ReactNode;
}) {
  const { t } = useI18n();
  const phone = usePhoneLayout();
  const access = resolveCodeReviewAccess(data);
  const workspace = data.workspace.urlKey;
  const stat = reviewHeaderStat(review);
  const go = (path: string) => (event: React.MouseEvent) => {
    event.preventDefault();
    onNavigate(path);
  };
  const copyUrl = async () => {
    try {
      await navigator.clipboard.writeText(pageUrl);
      toast.success(t("Copied URL to clipboard"));
    } catch {
      toast.error(t("Could not copy to clipboard"));
    }
  };

  return (
    <>
      <header className="review-detail-top" data-code-access={access.reason}>
        <button
          className="review-ghost-button review-menu-button"
          aria-label={t("Menu")}
          data-sidebar-trigger
          onClick={() => (fullWindow ? onToggleFull(false) : onOpenSidebar ? onOpenSidebar() : onNavigate(returnPath ?? reviewsPath(workspace)))}
          type="button"
        >
          {phone ? <SidebarLeftIcon /> : <PanelLeft />}
        </button>
        <nav className="review-breadcrumb" aria-label={t("Breadcrumb")}>
          {issues[0] ? (
            <a className="review-breadcrumb-issue" href={issuePath(workspace, issues[0])} onClick={go(issuePath(workspace, issues[0]))}>
              <span className="review-breadcrumb-issue-icon" aria-hidden="true">
                <StatusIcon state={issues[0].state} size={14} />
              </span>
              <span className="review-breadcrumb-issue-label" data-i18n-ignore>
                {issues[0].identifier}
              </span>
            </a>
          ) : (
            <button className="review-breadcrumb-issue" type="button" onClick={() => onOpenPicker("issues")}>
              {t("No issue")}
            </button>
          )}
          <span className="review-breadcrumb-separator" aria-hidden="true">
            ›
          </span>
          <ReviewStateIcon review={review} className="review-breadcrumb-state review-breadcrumb-state--desktop" />
          <ReviewPhoneStateIcon review={review} className="review-breadcrumb-state review-breadcrumb-state--phone" />
          <a className="review-breadcrumb-title" href={reviewPath(workspace, review)} onClick={go(reviewPath(workspace, review))}>
            <h2 data-i18n-ignore>
              <ReviewTitle title={review.title} />
            </h2>
          </a>
          <button
            className="review-diff-stat"
            type="button"
            aria-label={t("View diff")}
            onClick={() => onNavigate(reviewPath(workspace, review, "changes"))}
          >
            {reviewDocsOnly(review) ? (
              <span className="review-diff-docs">{t("Docs only")}</span>
            ) : (
              <>
                <span className="review-diff-added">+{stat.additions}</span>
                {(stat.deletions > 0 || review.deletions > 0) && <span className="review-diff-removed">-{stat.deletions}</span>}
                <FileDiff />
              </>
            )}
          </button>
          <button
            className="review-ghost-button review-favorite-button"
            aria-label={t(review.favorite ? "Remove from favorites" : "Add to favorites")}
            aria-pressed={review.favorite}
            onClick={() => void onMutate({ favorite: !review.favorite })}
            type="button"
          >
            <Star fill={review.favorite ? "currentColor" : "none"} />
          </button>
          <a className="review-phone-pr-number" href={review.url} target="_blank" rel="noreferrer" aria-label={`${review.repositoryName} #${review.number}, ${t("pull request actions")}`}>
            <span data-i18n-ignore>#{review.number}</span>
          </a>
          {menu}
        </nav>
        <div className="review-detail-top-actions">
          <a className="review-repository-pill" href={review.url} target="_blank" rel="noreferrer" data-i18n-ignore>
            <CodeHostIcon provider={review.provider} />
            <span>
              {review.repositoryName}
              {reviewProviderIdentifier(review)}
            </span>
          </a>
          <button className="review-ghost-button" aria-label={t("Copy URL")} onClick={() => void copyUrl()} type="button">
            <Link2 />
          </button>
          <button
            className="review-ghost-button"
            aria-label={t(fullWindow ? "Exit full window" : "Review diff in full window")}
            aria-pressed={fullWindow}
            title={t(fullWindow ? "Exit full window" : "Review diff in full window")}
            onClick={() => onToggleFull(!fullWindow)}
            type="button"
          >
            {fullWindow ? <Shrink /> : <Expand />}
          </button>
        </div>
      </header>
      <div className="review-detail-tabs">
        <nav aria-label={t("Pull request sections")}>
          {(phone ? [REVIEW_TABS[0], REVIEW_TABS[2], REVIEW_TABS[1]] : REVIEW_TABS).map((item) => (
            <a
              className={tab === item.id ? "active" : ""}
              aria-current={tab === item.id ? "page" : undefined}
              title={`${t(item.id === "overview" ? "View overview" : item.id === "review" ? "View guide" : "View diff")}  ${REVIEW_TABS.indexOf(item) + 1}`}
              key={item.id}
              data-review-tab={item.id}
              href={reviewPath(workspace, review, item.id) + tabSearch}
              onClick={go(reviewPath(workspace, review, item.id) + tabSearch)}
            >
              <span className="review-tab-label">{t(item.label)}</span>
            </a>
          ))}
        </nav>
        <div className="review-detail-tab-actions">
          {actions}
          {tabActions}
        </div>
      </div>
    </>
  );
}
