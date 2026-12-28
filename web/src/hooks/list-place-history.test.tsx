import { act, fireEvent, render } from '@testing-library/react'
import { MemoryRouter, useLocation, useNavigate } from 'react-router-dom'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { useIdentifierColumnWidth } from '@/components/my-issues/identifier-column'
import { clearSessionCaches } from '@/lib/session-cache-registry'

const ids = Array.from({ length: 12 }, (_, i) => String(i))
const created = vi.fn(), disconnected = vi.fn(), reads = vi.fn(), writes = vi.fn()
beforeEach(() => {
  vi.clearAllMocks()
  vi.stubGlobal('MutationObserver', class extends MutationObserver {
    constructor(callback: MutationCallback) { super(callback); created() }
    disconnect() { disconnected(); super.disconnect() }
  })
})
afterEach(() => { vi.useRealTimers(); vi.unstubAllGlobals(); clearSessionCaches() })

function measure(el: HTMLDivElement | null) {
  if (!el) return
  let position = 0
  Object.defineProperties(el, {
    clientHeight: { get() { reads(); return 132 } },
    scrollHeight: { get() { reads(); return el.querySelectorAll('a').length * 44 } },
    scrollTop: {
      get: () => position,
      set(value: number) { writes(); position = Math.max(0, Math.min(value, Math.max(el.scrollHeight, parseInt(body(el).style.minHeight) || 0) - el.clientHeight)) },
    },
  })
  el.getBoundingClientRect = () => { reads(); return new DOMRect(0, 0, 300, el.clientHeight) }
}
const body = (el: HTMLElement) => el.querySelector<HTMLElement>('[data-viewport-type] > div')!
function Pane({ items = ids, loading = false, moved = '', measuring = false }: { items?: string[]; loading?: boolean; moved?: string; measuring?: boolean }) {
  const column = useIdentifierColumnWidth([], undefined, 'all')
  return <section>{column.probe}<div ref={measure} role="list" data-virtuoso-scroller>
    <div data-viewport-type="element"><div>
      {items.map((id, index) => <div key={id} data-known-size={measuring ? 0 : 44} data-index={index} data-item-group-index={id === moved ? 1 : 0} ref={row => {
        if (row) row.getBoundingClientRect = () => {
          reads()
          return new DOMRect(0, index * 44 - row.closest('[role=list]')!.scrollTop, 300, 44)
        }
      }}><a data-issue-row-id={id}/></div>)}
      {loading && <div className="flow-loading-footer"/>}
    </div></div>
  </div></section>
}

function open(key: string, props: React.ComponentProps<typeof Pane> = {}) {
  const view = render(<MemoryRouter initialEntries={[{ key, pathname: '/workspace/list' }]}><Pane {...props}/></MemoryRouter>)
  return { ...view, el: view.container.querySelector<HTMLElement>('[role=list]')! }
}
function save(key = 'list', top = 183) {
  const { el, unmount } = open(key)
  el.scrollTop = top
  unmount()
}

it('constructs no observer and reads no layout to open a new list', () => {
  open('fresh')
  expect({ observers: created.mock.calls.length, layout: reads.mock.calls.length }).toEqual({ observers: 0, layout: 0 })
})

it('retains the 50 most recently visited positions, including a revisited entry', () => {
  for (let i = 0; i < 50; i++) save(String(i))
  save('0', 77)
  save('new')
  const evicted = open('1')
  expect(evicted.el.scrollTop).toBe(0)
  evicted.unmount()
  expect(open('0').el.scrollTop).toBe(77)
})

it('waits for the measured range when a single initial row is present', async () => {
  save()
  disconnected.mockClear()
  const { el, rerender } = open('list', { items: ['0'], measuring: true })
  expect(disconnected).not.toHaveBeenCalled()
  await act(async () => {
    rerender(<MemoryRouter initialEntries={[{ key: 'list', pathname: '/workspace/list' }]}><Pane/></MemoryRouter>)
  })
  expect(el.scrollTop).toBe(183)
  expect(disconnected).toHaveBeenCalledOnce()
})

it('finishes at the new end after the last page stops loading', async () => {
  save()
  disconnected.mockClear()
  const { el } = open('list', { items: ids.slice(0, 5), loading: true })
  expect(el.scrollTop).toBe(88)
  expect(disconnected).not.toHaveBeenCalled()
  await act(async () => { el.querySelector('.flow-loading-footer')!.remove() })
  expect(disconnected).toHaveBeenCalledOnce()
  writes.mockClear()
  await act(async () => { el.append(document.createElement('span')) })
  expect(writes).not.toHaveBeenCalled()
  expect(el.scrollTop).toBe(88)
})

it.each(['timeout', 'scroll', 'keyboard', 'unmount', 'session'])('clears pending height and observation on %s', async reason => {
  vi.useFakeTimers()
  save()
  disconnected.mockClear()
  const { el, unmount } = open('list', { items: [] })
  const list = body(el)
  expect(disconnected).not.toHaveBeenCalled()
  if (reason === 'timeout') vi.advanceTimersByTime(10_000)
  if (reason === 'keyboard') fireEvent.keyDown(el, { key: 'j' })
  if (reason === 'scroll') {
    fireEvent.scroll(el)
    expect(disconnected).not.toHaveBeenCalled()
    fireEvent.scroll(el, { target: { scrollTop: 32 } })
  }
  if (reason === 'unmount') unmount()
  if (reason === 'session') clearSessionCaches()
  expect(list.style.minHeight).toBe('')
  expect(disconnected).toHaveBeenCalledOnce()
})

it.each(['deleted', 'group', 'reordered'])('uses the original offset of the nearest surviving row once when %s', async change => {
  save()
  disconnected.mockClear()
  // Row 4 began at -7, row 5 at +37. Both move when 4 goes away.
  const items = ids.filter(id => id !== '4')
  if (change !== 'deleted') items.splice(7, 0, '4')
  const { el } = open('list', { items, moved: change === 'group' ? '4' : '' })
  const expected = change === 'reordered' ? 315 : 139
  expect(el.scrollTop).toBe(expected)
  await act(async () => { body(el).prepend(body(el).lastChild!) })
  expect(el.scrollTop).toBe(expected)
})

it('forgets a mounted list on sign-out even if it unmounts afterwards', () => {
  const { el, unmount } = open('list')
  el.scrollTop = 183
  clearSessionCaches()
  unmount()
  expect(open('list').el.scrollTop).toBe(0)
})

it('keeps each pane through issue navigation, Back and Forward', () => {
  function Page() {
    const navigate = useNavigate()
    return <>
      {useLocation().pathname.endsWith('/list') && <><Pane/><Pane/></>}
      <button onClick={() => navigate(-1)}>Back</button>
      <button onClick={() => navigate(1)}>Forward</button>
      <button onClick={() => navigate('/workspace/list')}>List</button>
      {[1, 2, 3].map(id => <button key={id} onClick={() => navigate('/workspace/issue/' + id)}>Issue {id}</button>)}
    </>
  }
  const { container, getByText } = render(<MemoryRouter initialEntries={['/workspace/list']}><Page/></MemoryRouter>)
  const lists = () => [...container.querySelectorAll<HTMLElement>('[role=list]')]
  const go = (label: string) => fireEvent.click(getByText(label))
  lists()[0].scrollTop = 95
  lists()[1].scrollTop = 227
  for (const issue of [1, 2, 3, 2]) go('Issue ' + issue)
  go('List')
  expect(lists().map(el => el.scrollTop)).toEqual([0, 0])
  lists()[0].scrollTop = 51
  for (let i = 0; i < 5; i++) go('Back')
  expect(lists().map(el => el.scrollTop)).toEqual([95, 227])
  for (let i = 0; i < 5; i++) go('Forward')
  expect(lists().map(el => el.scrollTop)).toEqual([51, 0])
})
