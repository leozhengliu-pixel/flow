import { render } from '@testing-library/react'
import { expect, it, vi } from 'vitest'
import { FittedInitials } from './fitted-initials'

it('reads geometry in one batch on mount, resize and font load, even inside a scaled menu', async () => {
  let ready!: () => void
  const fonts = Object.getOwnPropertyDescriptor(document, 'fonts')
  const loaded = new Promise<void>(resolve => { ready = resolve })
  const readReady = vi.fn(() => loaded)
  Object.defineProperty(document, 'fonts', { configurable: true, value: { get ready() { return readReady() } } })
  const callbacks = new Set<() => void>()
  vi.stubGlobal('ResizeObserver', class {
    targets = new Set<Element>()
    constructor(callback: ResizeObserverCallback) {
      callbacks.add(() => callback([...this.targets].map(target => ({ target } as ResizeObserverEntry)), this))
    }
    observe(target: Element) { this.targets.add(target) }
    unobserve(target: Element) { this.targets.delete(target) }
    disconnect() { this.targets.clear() }
  })
  const labels = ['A', 'WW', '中文']
  let width = 10, fontScale = 1, menuScale = 0.8
  const rect = (size: number) => new DOMRect(0, 0, size * menuScale, 10 * menuScale)
  const reads: number[] = []
  const original = Range.prototype.getBoundingClientRect
  Range.prototype.getBoundingClientRect = function () {
    // A geometry read after a transform write may require another layout.
    reads.push(document.querySelectorAll('.initials[style*="scale"]').length)
    return rect([5, 20, 40][labels.indexOf(this.toString())] * fontScale)
  }
  vi.spyOn(Element.prototype, 'getBoundingClientRect').mockImplementation(() => rect(width))
  vi.spyOn(Element.prototype, 'clientWidth', 'get').mockImplementation(() => width)
  vi.spyOn(HTMLElement.prototype, 'offsetWidth', 'get').mockImplementation(() => width)
  vi.spyOn(Element.prototype, 'clientHeight', 'get').mockReturnValue(10)
  vi.spyOn(HTMLElement.prototype, 'offsetHeight', 'get').mockReturnValue(10)
  try {
    const { container, unmount } = render(<>{labels.map(label => <span key={label}>
      <FittedInitials className="initials" wide={label === '中文'}>{label}</FittedInitials>
    </span>)}</>)
    const check = async (expected: string[]) => {
      await Promise.resolve()
      expect(reads.splice(0)).toEqual([0, 0, 0])
      expect(Array.from(container.querySelectorAll<HTMLElement>('.initials'), el => el.style.transform)).toEqual(expected)
    }
    await check(['', 'scale(0.5)', 'scale(0.25)'])
    expect(readReady).toHaveBeenCalledTimes(1)
    width = 20
    menuScale = 0.5
    callbacks.forEach(notify => notify())
    await check(['', '', 'scale(0.5)'])
    fontScale = 2
    ready()
    await Promise.resolve()
    await check(['', 'scale(0.5)', 'scale(0.25)'])
    expect(readReady).toHaveBeenCalledTimes(1)
    unmount()
    callbacks.forEach(notify => notify())
    await Promise.resolve()
    expect(reads).toEqual([])
  } finally {
    if (fonts) Object.defineProperty(document, 'fonts', fonts)
    else Reflect.deleteProperty(document, 'fonts')
    if (original) Range.prototype.getBoundingClientRect = original
    else Reflect.deleteProperty(Range.prototype, 'getBoundingClientRect')
    vi.restoreAllMocks()
    vi.unstubAllGlobals()
  }
})
