import { renderHook } from '@testing-library/react'
import { expect, it, vi } from 'vitest'
import { makeBootstrap } from '@/test/fixtures'
import { useRowPickerOptions } from './use-row-picker-options'

it('updates both sets of date shortcuts on the first render after UTC midnight', () => {
  const data = makeBootstrap()
  vi.useFakeTimers()
  try {
    vi.setSystemTime(new Date('2026-12-20T23:59:59Z'))
    const { result, rerender } = renderHook(() => useRowPickerOptions(data, data.issues))
    expect(result.current.pickerOptions.dueDate[1].id).toBe('2026-12-20')
    vi.setSystemTime(new Date('2026-12-21T00:00:01Z'))
    rerender()
    expect(result.current.pickerOptions.dueDate[1].id).toBe('2026-12-21')
    expect(result.current.rowOptions().dueDate[1].id).toBe('2026-12-21')
  } finally { vi.useRealTimers() }
})
