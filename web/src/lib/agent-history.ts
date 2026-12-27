import { listAgentSessions } from "./api";

export async function* agentHistoryPages(cursor = "", seen = new Set<string>()) {
  do {
    seen.add(cursor);
    const page = await listAgentSessions(cursor);
    const { items, nextCursor } = Array.isArray(page) ? { items: page, nextCursor: "" } : page;
    if (nextCursor && seen.has(nextCursor)) throw new Error("Repeated chat history cursor");
    yield { items, nextCursor };
    cursor = nextCursor;
  } while (cursor);
}
