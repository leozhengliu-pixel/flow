import type { AgentSession } from "@/types/flow";
import { listAgentSessions } from "./api";

// Stop at the first matching page or when the caller closes. Only accepted pages advance the retry cursor.
export async function readAgentHistory(accept: (items: AgentSession[]) => boolean, progress = { cursor: "", seen: new Set<string>() }, pause?: () => boolean, signal?: AbortSignal) {
  do {
    const page = await (signal ? listAgentSessions(progress.cursor, signal) : listAgentSessions(progress.cursor));
    const { items, nextCursor } = Array.isArray(page) ? { items: page, nextCursor: "" } : page;
    if (nextCursor && (nextCursor === progress.cursor || progress.seen.has(nextCursor))) throw new Error("Repeated chat history cursor");
    if (!accept(items)) return items;
    progress.seen.add(progress.cursor);
    progress.cursor = nextCursor;
  } while (progress.cursor && !pause?.());
  return [];
}
