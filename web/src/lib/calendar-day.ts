export function localDay(time = Date.now(), offset = 0) {
  const date = new Date(time)
  return new Date(Date.UTC(date.getFullYear(), date.getMonth(), date.getDate() + offset)).toISOString().slice(0, 10)
}
