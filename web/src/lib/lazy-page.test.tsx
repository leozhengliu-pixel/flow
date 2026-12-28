import { Component, Suspense, type PropsWithChildren } from 'react'
import { act, fireEvent, render, screen } from '@testing-library/react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { lazyPage } from './lazy-page'

const missingChunk = new TypeError('Failed to fetch dynamically imported module: /assets/detail-pane.js')

class LoadBoundary extends Component<PropsWithChildren, { failed: boolean }> {
  state = { failed: false }
  static getDerivedStateFromError() { return { failed: true } }
  render() { return this.state.failed ? 'Page failed to load' : this.props.children }
}

afterEach(() => {
  vi.unstubAllGlobals()
  sessionStorage.clear()
})

describe('lazyPage preloading', () => {
  it('lets only the last opening handle Escape, even after a callback changes', () => {
    const Overlay = (_props: { close: () => void }) => null
    const Page = lazyPage(() => new Promise<{ Overlay: typeof Overlay }>(() => {}), 'Overlay',
      { emptyWhileLoading: true, loadingEscape: ({ close }) => close })
    const first = vi.fn(), second = vi.fn(), underlying = vi.fn()
    const view = render(<Page close={first}/>)
    view.rerender(<><Page close={first}/><Page close={second}/></>)
    document.addEventListener('keydown', underlying, { once: true })
    try {
      fireEvent.keyDown(document.body, { key: 'Escape' })
      expect(second).toHaveBeenCalledOnce()
      expect(first).not.toHaveBeenCalled()
      expect(underlying).not.toHaveBeenCalled()
      view.rerender(<><Page close={() => first()}/><Page close={second}/></>)
      fireEvent.keyDown(document.body, { key: 'Escape' })
      expect(second).toHaveBeenCalledTimes(2)
    } finally { document.removeEventListener('keydown', underlying) }
  })

  it('leaves Escape with a menu opened above a pending overlay', () => {
    const Overlay = () => null
    const close = vi.fn()
    const Page = lazyPage(() => new Promise<{ Overlay: typeof Overlay }>(() => {}), 'Overlay',
      { emptyWhileLoading: true, loadingEscape: () => close })
    render(<Page/>)
    render(<div role="menu" data-state="open"><button>Action</button></div>)
    fireEvent.keyDown(screen.getByText('Action'), { key: 'Escape' })
    expect(close).not.toHaveBeenCalled()
  })

  it.each(['unmounted', 'closed'])('ignores a late chunk failure when the overlay is %s', async state => {
    const reload = vi.fn()
    vi.stubGlobal('location', { ...window.location, reload })
    const Overlay = (_props: { open: boolean }) => null
    let fail!: () => void
    const pending = new Promise<{ Overlay: typeof Overlay }>((_, reject) => { fail = () => reject(missingChunk) })
    const Page = lazyPage(() => pending, 'Overlay', { emptyWhileLoading: true, loadingEscape: ({ open }) => open ? vi.fn() : undefined })
    const show = (open: boolean) => <LoadBoundary><Page open={open}/></LoadBoundary>
    const view = render(show(true), { onCaughtError: () => {} })
    if (state === 'unmounted') view.unmount()
    else view.rerender(show(false))
    await act(async () => { fail(); await pending.catch(() => {}) })
    expect(reload).not.toHaveBeenCalled()
    expect(screen.queryByText('Page failed to load')).toBeNull()
  })

  it('opens an on-demand overlay with one import and no suspense fallback renders', async () => {
    const Overlay = vi.fn(({ title }: { title: string }) => <h1>{title}</h1>)
    let finish!: () => void
    const pending = new Promise<void>(resolve => { finish = resolve })
    const load = vi.fn(async () => { await pending; return { Overlay } })
    const Fallback = vi.fn(() => null)
    const Page = lazyPage(load, 'Overlay', { emptyWhileLoading: true })
    const show = (title: string) => <Suspense fallback={<Fallback/>}><Page title={title}/></Suspense>
    expect(load).not.toHaveBeenCalled()
    const view = render(show('First'))
    expect(load).toHaveBeenCalledTimes(1)
    expect(Overlay).not.toHaveBeenCalled()
    view.rerender(show('Current'))
    await act(async () => { finish(); await Page.preload() })
    expect(screen.getByRole('heading', { name: 'Current' })).toBeInTheDocument()
    view.rerender(null)
    view.rerender(show('Again'))
    expect(screen.getByRole('heading', { name: 'Again' })).toBeInTheDocument()
    expect(Fallback).toHaveBeenCalledTimes(0)
    expect(load).toHaveBeenCalledTimes(1)
    expect(Overlay).toHaveBeenCalledTimes(2)
  })

  it('keeps a dismissed overlay closed when its shared import finishes', async () => {
    const Overlay = vi.fn(() => <h1>Commands</h1>)
    const load = vi.fn(async () => ({ Overlay }))
    const Page = lazyPage(load, 'Overlay', { emptyWhileLoading: true })
    const view = render(<Page/>)
    view.unmount()
    await act(() => Page.preload())
    expect(Overlay).not.toHaveBeenCalled()
    render(<Page/>)
    expect(screen.getByRole('heading', { name: 'Commands' })).toBeInTheDocument()
    expect(load).toHaveBeenCalledTimes(1)
  })

  it('recovers a stale overlay import only when opening it', async () => {
    const reload = vi.fn()
    vi.stubGlobal('location', { ...window.location, reload })
    const load = vi.fn<() => Promise<{ Overlay: () => React.ReactElement }>>().mockRejectedValue(missingChunk)
    const Page = lazyPage(load, 'Overlay', { emptyWhileLoading: true })
    await expect(Page.preload()).rejects.toBe(missingChunk)
    expect(reload).not.toHaveBeenCalled()
    render(<LoadBoundary><Page/></LoadBoundary>, { onCaughtError: () => {} })
    expect(await screen.findByText('Page failed to load')).toBeInTheDocument()
    expect(load).toHaveBeenCalledTimes(2)
    expect(reload).toHaveBeenCalledTimes(1)
  })

  it('retries a failed opening when the error boundary remounts the overlay', async () => {
    const reload = vi.fn()
    vi.stubGlobal('location', { ...window.location, reload })
    const load = vi.fn(async () => ({ Overlay: () => <h1>Commands</h1> })).mockRejectedValueOnce(new Error('Offline'))
    const Page = lazyPage(load, 'Overlay', { emptyWhileLoading: true })
    const view = render(<LoadBoundary key="first"><Page/></LoadBoundary>, { onCaughtError: () => {} })
    expect(await screen.findByText('Page failed to load')).toBeInTheDocument()
    expect(load).toHaveBeenCalledTimes(1)
    view.rerender(<LoadBoundary key="retry"><Page/></LoadBoundary>)
    expect(await screen.findByRole('heading', { name: 'Commands' })).toBeInTheDocument()
    expect(load).toHaveBeenCalledTimes(2)
    expect(reload).not.toHaveBeenCalled()
  })

  it('routes Escape only to the current opening until the overlay takes over', async () => {
    const Overlay = vi.fn(({ close }: { close: () => void }) => <button onClick={close}>Close</button>)
    let finish!: () => void
    const pending = new Promise<void>(resolve => { finish = resolve })
    const load = vi.fn(async () => { await pending; return { Overlay } })
    const Page = lazyPage(load, 'Overlay', { emptyWhileLoading: true, loadingEscape: ({ close }) => close })
    const first = vi.fn(), current = vi.fn()
    const view = render(<Page close={first}/>)
    view.rerender(<Page close={current}/>)
    fireEvent.keyDown(window, { key: 'Escape', isComposing: true })
    expect(current).not.toHaveBeenCalled()
    expect(fireEvent.keyDown(window, { key: 'Escape' })).toBe(false)
    expect(first).not.toHaveBeenCalled()
    expect(current).toHaveBeenCalledTimes(1)
    view.rerender(null)
    fireEvent.keyDown(window, { key: 'Escape' })
    view.rerender(<Page close={current}/>)
    await act(async () => { finish(); await Page.preload() })
    expect(Overlay).toHaveBeenCalledTimes(1)
    expect(load).toHaveBeenCalledTimes(1)
    fireEvent.keyDown(window, { key: 'Escape' })
    expect(current).toHaveBeenCalledTimes(1)
  })

  it('shares one request across preloads and rendering', async () => {
    const loader = vi.fn(async () => ({ Page: ({ title }: { title: string }) => <h1>{title}</h1> }))
    const Page = lazyPage(loader, 'Page')
    await Promise.all([Page.preload(), Page.preload()])
    render(<Suspense fallback="Loading"><Page title="Detail"/></Suspense>)
    expect(await screen.findByRole('heading', { name: 'Detail' })).toBeInTheDocument()
    expect(loader).toHaveBeenCalledTimes(1)
  })

  it('mounts an already preloaded local store page without suspending', async () => {
    const loader = vi.fn(async () => ({ Page: () => <h1>Issue list</h1> }))
    const Page = lazyPage(loader, 'Page', { mountPreloaded: true })
    await Page.preload()
    render(<Suspense fallback="Loading"><Page/></Suspense>)
    expect(screen.getByRole('heading', { name: 'Issue list' })).toBeInTheDocument()
    expect(loader).toHaveBeenCalledTimes(1)
  })

  it('retries a failed speculative import on render without reloading the document', async () => {
    const reload = vi.fn()
    vi.stubGlobal('location', { ...window.location, reload })
    const loader = vi.fn<() => Promise<{ Page: () => React.ReactElement }>>().mockRejectedValueOnce(missingChunk).mockResolvedValue({ Page: () => <h1>Recovered</h1> })
    const Page = lazyPage(loader, 'Page')
    await expect(Page.preload()).rejects.toBe(missingChunk)
    render(<Suspense fallback="Loading"><Page/></Suspense>)
    expect(await screen.findByRole('heading', { name: 'Recovered' })).toBeInTheDocument()
    expect(loader).toHaveBeenCalledTimes(2)
    expect(reload).not.toHaveBeenCalled()
  })

  it('recovers when the import shared with a render fails', async () => {
    const reload = vi.fn()
    vi.stubGlobal('location', { ...window.location, reload })
    let rejectImport!: (error: Error) => void
    const pending = new Promise<{ Page: () => React.ReactElement }>((_resolve, reject) => { rejectImport = reject })
    const loader = vi.fn(() => pending)
    const Page = lazyPage(loader, 'Page', { mountPreloaded: true })
    const preloaded = expect(Page.preload()).rejects.toBe(missingChunk)
    render(<LoadBoundary><Suspense fallback="Loading"><Page/></Suspense></LoadBoundary>, { onCaughtError: () => {} })
    rejectImport(missingChunk)
    await preloaded
    expect(await screen.findByText('Page failed to load')).toBeInTheDocument()
    expect(loader).toHaveBeenCalledTimes(1)
    expect(reload).toHaveBeenCalledTimes(1)
  })
})

it('keeps Escape with the newer opening when an earlier import finishes first', async () => {
  const older = vi.fn(), newer = vi.fn()
  const Dialog = () => <div role="dialog">First</div>
  let finish!: () => void
  const pending = new Promise<void>(resolve => { finish = resolve })
  const First = lazyPage(async () => { await pending; return { Dialog } }, 'Dialog',
    { emptyWhileLoading: true, loadingEscape: () => older })
  const Second = lazyPage(() => new Promise<{ Dialog: typeof Dialog }>(() => {}), 'Dialog',
    { emptyWhileLoading: true, loadingEscape: () => newer })
  const view = render(<First/>, { reactStrictMode: true })
  view.rerender(<><First/><Second/></>)
  await act(async () => { finish(); await First.preload() })
  fireEvent.keyDown(screen.getByRole('dialog'), { key: 'Escape' })
  expect(older).not.toHaveBeenCalled()
  expect(newer).toHaveBeenCalledOnce()
})

it('leaves Escape with the pending overlay when a background listbox is refreshed', () => {
  const close = vi.fn()
  const Overlay = () => null
  const Page = lazyPage(() => new Promise<{ Overlay: typeof Overlay }>(() => {}), 'Overlay',
    { emptyWhileLoading: true, loadingEscape: () => close })
  const page = (key: number) => <>
    <div key={key} role="listbox" aria-label="Results"><div role="option">Result</div></div>
    <Page/>
  </>
  const view = render(page(1))
  view.rerender(page(2))
  fireEvent.keyDown(document.body, { key: 'Escape' })
  expect(close).toHaveBeenCalledOnce()
})
