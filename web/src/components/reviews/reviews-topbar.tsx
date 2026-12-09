import { GitPullRequest } from "lucide-react";
import type { ReactNode } from "react";
import { SkeletonRows } from "@/components/state/state-view";
import { SidebarLeftIcon } from "@/components/ui/view-action-icons";
import { useI18n } from "@/i18n/i18n";
import "./reviews-topbar.css";

export function ReviewsTopbar({ onOpenSidebar, children }: { onOpenSidebar?: () => void; children?: ReactNode }) {
  const { t } = useI18n();
  return (
    <header className="reviews-topbar">
      <div className="reviews-topbar-inner">
        {onOpenSidebar && <button className="reviews-mobile-sidebar" aria-label={t("Open sidebar")} data-sidebar-trigger onClick={onOpenSidebar} type="button">
          <SidebarLeftIcon />
        </button>}
        <GitPullRequest aria-hidden="true" className="reviews-desktop-icon" size={16} />
        <h1>{t("Reviews")}</h1>
        {children}
      </div>
    </header>
  );
}

export function ReviewsLoading({ onOpenSidebar }: { onOpenSidebar?: () => void }) {
  return (
    <section className="reviews-list-pane" aria-busy="true">
      <ReviewsTopbar onOpenSidebar={onOpenSidebar} />
      <SkeletonRows />
    </section>
  );
}
