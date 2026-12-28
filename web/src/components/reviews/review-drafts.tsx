import { useContext, type ReactNode } from "react";
import { UNSAFE_DataRouterContext, type BlockerFunction } from "react-router-dom";
import { useUnsavedNavigation } from "@/hooks/use-unsaved-navigation";
import { parseAppRoute } from "@/lib/app-routes";
import { DraftContext, useDraftStore } from "./use-review-draft";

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

const leavesDraftHost: BlockerFunction = ({ currentLocation, nextLocation }) => {
  if (currentLocation.pathname === nextLocation.pathname) return false;
  const from = parseAppRoute(currentLocation.pathname);
  const to = parseAppRoute(nextLocation.pathname);
  return from.kind !== "inbox" || to.kind !== "inbox" || from.workspaceSlug !== to.workspaceSlug;
};

function DraftNavigation() {
  const { drafts, confirmDiscard } = useContext(DraftContext)!;
  useUnsavedNavigation(() => [...drafts.values()].some(draft => draft.body.current), confirmDiscard, leavesDraftHost);
  return null;
}
