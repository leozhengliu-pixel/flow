import { localDay } from "@/lib/calendar-day";
import { useEffect, useRef } from "react";
import { shortRelativeTime } from "@/components/customer-detail/customer-page-model";
import { markAgentSessionRead } from "@/lib/api";
import type { AgentSession } from "@/types/flow";

/** The reference app's unread dot: something changed (usually a reply) after the owner last looked. Chats from before read tracking count as read. */
export function agentSessionUnread(session: Pick<AgentSession, "updatedAt" | "lastReadAt">) {
  if (!session.lastReadAt) return false;
  return Date.parse(session.updatedAt) > Date.parse(session.lastReadAt);
}

/** The reference app's short history time ("now", "3h", "8d", "1w") through the translation templates ("{count}d"). */
export function formatAgentHistoryTime(value: string, t: (source: string) => string, now = Date.now(), compactWeeks = false) {
  if (!Number.isFinite(Date.parse(value))) return "";
  const age = Math.max(0, now - Date.parse(value));
  const days = Math.round(age / 86_400_000);
  // Phone history compacts the third and fourth weeks, but keeps the near-month "30d" label.
  const short = compactWeeks && age < 30 * 86_400_000 && days >= 21 && days < 30
    ? `${Math.floor(days / 7)}w`
    : shortRelativeTime(value, now);
  const match = /^(\d+)(\D+)$/.exec(short);
  return match ? t(`{count}${match[2]}`).replace("{count}", () => match[1]) : t(short);
}

/** The reference app's chat history groups (Today, Yesterday, Last week, Older), newest chats first within each. */
export function groupAgentHistory(sessions: AgentSession[]) {
  const now = Date.now();
  const today = localDay(now), yesterday = localDay(now, -1), week = localDay(now, -6);
  const groups = new Map<string, AgentSession[]>();
  for (const session of sessions) {
    const time = Date.parse(session.updatedAt), day = Number.isFinite(time) ? localDay(time) : "";
    const label = day >= today ? "Today" : day === yesterday ? "Yesterday" : day >= week ? "Last week" : "Older";
    groups.set(label, [...(groups.get(label) ?? []), session]);
  }
  return ["Today", "Yesterday", "Last week", "Older"]
    .filter(label => groups.has(label))
    .map(label => ({ label, sessions: groups.get(label)! }));
}

/**
 * Marks the chat on screen read once its reply has settled, so the history list and the chat switcher drop
 * its unread dot. Runs again only when the chat changes after it was marked (e.g. the next reply lands).
 */
export function useMarkAgentSessionRead(
  session: AgentSession | undefined,
  paused: boolean,
  onRead: (session: AgentSession, lastReadAt: string) => void,
) {
  const marked = useRef("");
  const onReadRef = useRef(onRead);
  useEffect(() => {
    onReadRef.current = onRead;
  });
  const id = session?.id;
  const stale = Boolean(session && (!session.lastReadAt || agentSessionUnread(session)));
  const key = session ? `${session.id}:${session.updatedAt}` : "";
  useEffect(() => {
    // Optimistic chats (no slug yet) don't exist on the server.
    if (!id || paused || !stale || !session?.slugId || marked.current === key) return;
    marked.current = key;
    void Promise.resolve()
      .then(() => markAgentSessionRead(id))
      .then((next) => {
        if (next?.lastReadAt) onReadRef.current(next, next.lastReadAt);
      })
      .catch(() => {
        // Try again the next time the chat is shown.
        if (marked.current === key) marked.current = "";
      });
    // eslint-disable-next-line react-hooks/exhaustive-deps -- keyed on the chat and its latest change
  }, [id, key, paused, stale]);
}
