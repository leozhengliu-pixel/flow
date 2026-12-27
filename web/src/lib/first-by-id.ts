export function firstById<T extends { id: string }>(items: readonly T[]) {
  const result = new Map<string, T>()
  for (const item of items) if (!result.has(item.id)) result.set(item.id, item)
  return result
}
