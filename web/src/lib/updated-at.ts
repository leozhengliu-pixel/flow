// Server timestamps can differ within the same millisecond.
export function isOlderTimestamp(current?: string, updatedAt?: string) {
  if (!current || !updatedAt) return false
  const delta = Date.parse(updatedAt) - Date.parse(current)
  const fraction = (time: string) => (time.match(/\.(\d+)/)?.[1] ?? '').padEnd(9, '0')
  return delta === 0 ? fraction(updatedAt) > fraction(current) : delta > 0
}
