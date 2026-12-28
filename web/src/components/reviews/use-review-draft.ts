import { createContext, useContext, useState } from "react";
import { confirmAction } from "@/components/ui/action-dialog-service";
import { useI18n } from "@/i18n/i18n";
import type { DiffCommentTarget } from "./diff-content";

export function createDraft(target: DiffCommentTarget) {
  const body = { current: "" };
  let selection: [number, number, HTMLTextAreaElement["selectionDirection"]] | undefined;
  let focused = false;
  const inputRef = (input: HTMLTextAreaElement | null) => {
    if (!input) return;
    if (!selection) input.focus();
    else if (focused && document.activeElement === document.body) input.focus({ preventScroll: true });
    if (selection) input.setSelectionRange(...selection);
    return () => {
      selection = [input.selectionStart, input.selectionEnd, input.selectionDirection];
      focused = document.activeElement === input;
    };
  };
  return { target, body, busy: false, inputRef, setBody: (value: string) => { body.current = value; } };
}

type Draft = ReturnType<typeof createDraft>;

export function useDraftStore() {
  const [drafts, setDrafts] = useState(() => new Map<string, Draft>());
  const { t } = useI18n();
  const confirmDiscard = () => confirmAction(t("Discard changes?"), { confirmLabel: t("Discard"), danger: true });
  return { drafts, setDrafts, confirmDiscard };
}

export const DraftContext = createContext<ReturnType<typeof useDraftStore> | null>(null);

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
