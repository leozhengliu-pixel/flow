import { Component, Suspense, type PropsWithChildren } from 'react'
import { render, screen } from '@testing-library/react'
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
