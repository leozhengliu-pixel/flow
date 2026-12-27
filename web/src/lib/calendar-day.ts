export function localDay(time = Date.now(), offset = 0) {
  const date = new Date(time)
  const day = new Date(Date.UTC(date.getFullYear(), date.getMonth(), date.getDate() + offset))
  return Number.isFinite(day.getTime()) ? day.toISOString().slice(0, 10) : ''
}
