import { createContext, useContext, useState, type ReactNode } from "react";
import { UNSAFE_DataRouterContext } from "react-router-dom";
import { confirmAction } from "@/components/ui/action-dialog-service";
import { useUnsavedNavigation } from "@/hooks/use-unsaved-navigation";
import { useI18n } from "@/i18n/i18n";
import type { DiffCommentTarget } from "./diff-content";

type Draft = { target: DiffCommentTarget; body: { current: string }; busy: boolean };

function useDraftStore() {
  const [drafts, setDrafts] = useState(() => new Map<string, Draft>());
  const { t } = useI18n();
  const confirmDiscard = () => confirmAction(t("Discard changes?"), { confirmLabel: t("Discard"), danger: true });
  return { drafts, setDrafts, confirmDiscard };
}

const DraftContext = createContext<ReturnType<typeof useDraftStore> | null>(null);

// Inbox outlives its notifications, and an embedded review outlives its tabs.
// Only the outermost host owns drafts and registers a navigation blocker.
export function ReviewDraftHost({ children }: { children: ReactNode }) {
  return useContext(DraftContext) ? children : <DraftProvider>{children}</DraftProvider>;
}

function DraftProvider({ children }: { children: ReactNode }) {
  const router = useContext(UNSAFE_DataRouterContext);
  const store = useDraftStore();
  return <DraftContext.Provider value={store}>
    {router && store.drafts.size > 0 && <DraftNavigation/>}
    {children}
  </DraftContext.Provider>;
}

function DraftNavigation() {
  const { drafts, confirmDiscard } = useContext(DraftContext)!;
  useUnsavedNavigation(() => [...drafts.values()].some(draft => draft.body.current), confirmDiscard);
  return null;
}

export function useReviewDraft(reviewId: string) {
  const { drafts, setDrafts, confirmDiscard } = useContext(DraftContext)!;
  const draft = drafts.get(reviewId);
  function replace(next?: Draft) {
    setDrafts(current => {
      // A send can finish after the reviewer starts another comment on the same line.
      if (current.get(reviewId)?.target !== draft?.target) return current;
      const updated = new Map(current);
      if (next) updated.set(reviewId, next);
      else updated.delete(reviewId);
      return updated;
    });
  }
  return { draft, replace, confirmDiscard };
}
