import { act } from '@testing-library/react'
import { onTestFinished, vi } from 'vitest'

/** Control only animation frames so keyboard and pointer events still use real timers. */
export function controlAnimationFrames() {
  vi.useFakeTimers({ toFake: ['requestAnimationFrame', 'cancelAnimationFrame'] })
  onTestFinished(() => { vi.useRealTimers() })
  return () => act(() => { vi.advanceTimersToNextFrame() })
}
