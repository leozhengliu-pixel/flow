import { useMemo, useState } from 'react'

// Workspace refreshes can replace entire collections with equivalent JSON records.
function sameRowData(a: unknown, b: unknown): boolean {
  if (a === b) return true
  if (!a || !b || typeof a !== 'object' || typeof b !== 'object') return false
  if (Array.isArray(a)) return Array.isArray(b) && a.length === b.length && a.every((item, i) => sameRowData(item, b[i]))
  if (Array.isArray(b) || Object.getPrototypeOf(a) !== Object.getPrototypeOf(b)) return false
  const keys = Object.keys(a)
  return keys.length === Object.keys(b).length && keys.every(key => Object.hasOwn(b, key) && sameRowData(Reflect.get(a, key), Reflect.get(b, key)))
}

export function sameProjectRow(a: object, b: object) {
  const keys = Object.keys(a)
  return keys.length === Object.keys(b).length && keys.every(key => key === 'project'
    ? sameRowData(Reflect.get(a, key), Reflect.get(b, key)) : Reflect.get(a, key) === Reflect.get(b, key))
}

// Compare shared choices once per refresh, outside the row loop.
export function useRowInput<T>(value: T) {
  const [previous, setPrevious] = useState(value)
  const same = useMemo(() => sameRowData(previous, value), [previous, value])
  if (!same) setPrevious(value)
  return same ? previous : value
}
