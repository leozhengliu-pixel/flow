import { useStableCallback } from "@/hooks/use-latest-ref";
import { useResetOnChange } from "@/hooks/use-reset-on-change";
import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";

import { confirmAction } from "@/components/ui/action-dialog-service";
import { useI18n } from "@/i18n/i18n";
import { chatErrorMessage, fetchChatIntegration, fetchChatIntegrationChats, fetchChatProjectGroups } from "@/lib/chat-integrations-api";
import type { BotChat, ChatBinding, ChatIntegrationEvent, ChatIntegrationProvider } from "@/types/chat-integrations";

/** The projects a binding covers (bindings saved before project sets name one projectId); undefined when it covers all. */
export function bindingProjectIds(binding?: Pick<ChatBinding, "projectId" | "projectIds">): string[] | undefined {
  if (binding?.projectIds?.length) return binding.projectIds;
  return binding?.projectId ? [binding.projectId] : undefined;
}

/**
 * The bot's groups, page by page. initiativeId lets that initiative's owner
 * list them (team bindings need team binding permission instead).
 */
export function useBotChats(provider: ChatIntegrationProvider, initiativeId?: string) {
  const { t } = useI18n();
  const [chats, setChats] = useState<BotChat[]>([]);
  const [cursor, setCursor] = useState<string>();
  const [hasMore, setHasMore] = useState(false);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState("");
  const mounted = useRef(true);
  const loadChats = useCallback(async (nextCursor?: string) => {
    setLoading(true);
    setError("");
    try {
      const page = initiativeId ? await fetchChatIntegrationChats(provider, nextCursor, initiativeId) : await fetchChatIntegrationChats(provider, nextCursor);
      if (!mounted.current) return;
      setChats((current) => {
        const unique = new Map((nextCursor ? current : []).map((chat) => [chat.id, chat]));
        for (const chat of page.items) unique.set(chat.id, chat);
        return [...unique.values()];
      });
      setHasMore(page.hasMore);
      setCursor(page.pageToken);
      if (page.hasMore && !page.pageToken) setError(t("The group list could not be continued. Refresh and try again."));
    } catch (cause) {
      if (mounted.current) setError(chatErrorMessage(cause, t, "Could not load groups"));
    } finally { if (mounted.current) setLoading(false); }
  }, [provider, initiativeId, t]);
  useEffect(() => {
    mounted.current = true;
    // load() flips the loading state up front; start it from a microtask so the effect itself never sets state.
    queueMicrotask(() => { if (mounted.current) void loadChats(); });
    return () => { mounted.current = false; };
  }, [loadChats]);
  return { chats, cursor, hasMore, loading, error, loadChats };
}

export const CHAT_BINDING_EVENTS: { value: ChatIntegrationEvent; label: string }[] = [
  { value: "issue.created", label: "Issue created" },
  { value: "issue.status_changed", label: "Status changed" },
  { value: "issue.assignee_changed", label: "Assignee changed" },
  { value: "comment.created", label: "Comment added" },
  { value: "project.update_created", label: "Project update published" },
  { value: "initiative.update_created", label: "Initiative update published" },
];

/** What a team's group shares by default when connected from the team's notifications page. */
export const TEAM_CHAT_DEFAULT_EVENTS: ChatIntegrationEvent[] = ["issue.created", "issue.status_changed", "comment.created", "project.update_created"];

/** Asks before a binding is revoked; shared by the integration, team and project pages. */
export async function confirmRevokeBinding(binding: ChatBinding, t: (source: string) => string) {
  return confirmAction(t("Revoke group binding?"), {
    description: t("{group} stops receiving updates and its group actions stop working. The binding stays listed as revoked.").replace("{group}", () => binding.chatName),
    confirmLabel: t("Revoke"), danger: true,
  });
}

export async function confirmRemoveBinding(binding: ChatBinding, t: (source: string) => string) {
  return confirmAction(t("Remove group binding?"), { description: binding.chatName, confirmLabel: t("Remove"), danger: true });
}

function useChatRead<T>(read: (() => Promise<T>) | undefined, describeError?: (cause: unknown) => string) {
  const [value, setValue] = useState<T | null>(null);
  const [loading, setLoading] = useState(Boolean(read));
  const [error, setError] = useState("");
  const latest = useRef<symbol | null>(null);
  useResetOnChange([read], () => {
    setValue(null);
    setError("");
    setLoading(Boolean(read));
  });
  const reload = useStableCallback(async () => {
    if (!read || latest.current === null) return;
    const request = Symbol();
    latest.current = request;
    // Keep the group editor mounted during a refresh of the same project.
    if (describeError) { setLoading(true); setError(""); }
    try {
      const next = await read();
      if (request === latest.current) setValue(next);
    } catch (cause) {
      if (request !== latest.current) return;
      if (describeError) setError(describeError(cause));
      else setValue(null);
    } finally {
      if (request === latest.current) setLoading(false);
    }
  });
  useLayoutEffect(() => {
    const initial = Symbol();
    latest.current = initial;
    if (read) queueMicrotask(() => { if (initial === latest.current) void reload(); });
    return () => { latest.current = null; };
  }, [read, reload, describeError]);
  return { value, loading, error, setError, reload };
}

/** Loads a chat integration's settings for a page outside the integration settings. */
export function useChatIntegrationSettings(provider: ChatIntegrationProvider | undefined) {
  const { t } = useI18n();
  const read = useMemo(() => provider && (() => fetchChatIntegration(provider)), [provider]);
  const describeError = useCallback((cause: unknown) => chatErrorMessage(cause, t, "Could not load integration"), [t]);
  const { value: settings, ...rest } = useChatRead(read, describeError);
  return { settings, ...rest };
}

/**
 * The groups a project is connected to, as anyone who can see the project sees them, and whether the viewer may change
 * them. The project's chat property and its group dialog read this for every viewer, managers included.
 */
export function useChatProjectGroups(provider: ChatIntegrationProvider | undefined, projectId: string) {
  const read = useMemo(() => provider && (() => fetchChatProjectGroups(provider, projectId)), [provider, projectId]);
  const { value, loading, reload } = useChatRead(read);
  return { groups: value?.groups, canManage: value?.canManage, loading, reload };
}
