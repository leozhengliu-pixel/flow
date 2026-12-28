import { useMemo, useState } from 'react'
import { sameJsonValue } from '@/lib/same-json-value'

// Workspace refreshes can replace entire collections with equivalent JSON records.
export function sameProjectRow(a: object, b: object) {
  const keys = Object.keys(a)
  return keys.length === Object.keys(b).length && keys.every(key => key === 'project'
    ? sameJsonValue(Reflect.get(a, key), Reflect.get(b, key)) : Reflect.get(a, key) === Reflect.get(b, key))
}

// Compare shared choices once per refresh, outside the row loop.
export function useRowInput<T>(value: T) {
  const [previous, setPrevious] = useState(value)
  const same = useMemo(() => sameJsonValue(previous, value), [previous, value])
  if (!same) setPrevious(value)
  return same ? previous : value
}
