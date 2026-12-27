import { renderHook } from '@testing-library/react'
import { expect, it, vi } from 'vitest'
import { makeBootstrap } from '@/test/fixtures'
import { useRowPickerOptions } from './use-row-picker-options'

it.each(['UTC', 'local'])('updates both sets of date shortcuts on the first render after %s midnight', zone => {
  const data = makeBootstrap()
  vi.useFakeTimers()
  try {
    if (zone === 'UTC') {
      vi.spyOn(Date.prototype, 'getFullYear').mockImplementation(Date.prototype.getUTCFullYear)
      vi.spyOn(Date.prototype, 'getMonth').mockImplementation(Date.prototype.getUTCMonth)
      vi.spyOn(Date.prototype, 'getDate').mockImplementation(Date.prototype.getUTCDate)
    }
    const suffix = zone === 'UTC' ? 'Z' : ''
    vi.setSystemTime(new Date('2026-12-20T23:59:59' + suffix))
    const { result, rerender } = renderHook(() => useRowPickerOptions(data, data.issues))
    expect(result.current.pickerOptions.dueDate[1].id).toBe('2026-12-20')
    vi.setSystemTime(new Date('2026-12-21T00:00:01' + suffix))
    rerender()
    expect(result.current.pickerOptions.dueDate[1].id).toBe('2026-12-21')
    expect(result.current.rowOptions().dueDate[1].id).toBe('2026-12-21')
  } finally { vi.restoreAllMocks(); vi.useRealTimers() }
})
