import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

const mediaState = { matches: true, listeners: new Set<(event: MediaQueryListEvent) => void>() }

vi.stubGlobal('matchMedia', (query: string) => ({
  matches: query.includes('dark') ? mediaState.matches : !mediaState.matches,
  media: query,
  addEventListener: (_: string, listener: (event: MediaQueryListEvent) => void) => {
    mediaState.listeners.add(listener)
  },
  removeEventListener: (_: string, listener: (event: MediaQueryListEvent) => void) => {
    mediaState.listeners.delete(listener)
  },
  addListener: () => undefined,
  removeListener: () => undefined,
  dispatchEvent: () => false,
  onchange: null,
}))

describe('theme persistence', () => {
  beforeEach(() => {
    localStorage.clear()
    document.documentElement.removeAttribute('data-theme')
    document.documentElement.removeAttribute('data-theme-preference')
    document.documentElement.style.colorScheme = ''
    mediaState.matches = true
    vi.resetModules()
  })

  afterEach(() => {
    localStorage.clear()
  })

  it.each(['Light', 'Dark'])('leaves matching %s root styles untouched on account refresh', async interfaceTheme => {
    const { applyAccountTheme } = await import('./theme')
    const root = document.documentElement
    applyAccountTheme({ interfaceTheme })
    const observer = new MutationObserver(() => {})
    observer.observe(root, { attributes: true })
    applyAccountTheme({ interfaceTheme })
    const changes = observer.takeRecords()
    observer.disconnect()
    expect.soft(changes.map(record => record.attributeName)).toEqual([])
    const panel = root.style.getPropertyValue('--bg-panel')
    applyAccountTheme({ interfaceTheme: interfaceTheme === 'Light' ? 'Dark' : 'Light' })
    expect(root.style.getPropertyValue('--bg-panel')).not.toBe(panel)
  })

  it('initializeTheme reads flow.theme before account settings arrive', async () => {
    localStorage.setItem('flow.theme', JSON.stringify({ interfaceTheme: 'dark' }))
    const { initializeTheme, getResolvedTheme } = await import('./theme')
    initializeTheme()
    expect(getResolvedTheme()).toBe('dark')
    expect(document.documentElement.dataset.theme).toBe('dark')
  })

  it('uses the standard light theme only during print and restores dark screen colors', async () => {
    const stored = JSON.stringify({ interfaceTheme: 'Dark', lightTheme: 'Light', darkTheme: 'Dark' })
    localStorage.setItem('flow.theme', stored)
    const { initializeTheme, getResolvedTheme } = await import('./theme')
    initializeTheme()
    const root = document.documentElement
    const screenText = root.style.getPropertyValue('--theme-text-primary')
    expect(getResolvedTheme()).toBe('dark')
    window.dispatchEvent(new Event('beforeprint'))
    expect(getResolvedTheme()).toBe('light')
    expect(root.dataset.themeVariant).toBe('light')
    expect(root.style.getPropertyValue('--theme-text-primary')).toBe('')
    expect(localStorage.getItem('flow.theme')).toBe(stored)
    window.dispatchEvent(new Event('afterprint'))
    expect(getResolvedTheme()).toBe('dark')
    expect(root.style.getPropertyValue('--theme-text-primary')).toBe(screenText)
    expect(localStorage.getItem('flow.theme')).toBe(stored)
  })

  it('keeps paper light across system changes and restores the screen on focus without afterprint', async () => {
    localStorage.setItem('flow.theme', JSON.stringify({ interfaceTheme: 'Follow system', darkTheme: 'Dark high contrast' }))
    const { initializeTheme } = await import('./theme')
    mediaState.listeners.clear()
    initializeTheme()
    const root = document.documentElement
    window.dispatchEvent(new Event('beforeprint'))
    for (const listener of mediaState.listeners) listener({ matches: true } as MediaQueryListEvent)
    expect.soft(root.dataset.themeVariant).toBe('light')
    window.dispatchEvent(new Event('beforeprint'))
    window.dispatchEvent(new Event('focus'))
    expect(root.dataset.themeVariant).toBe('dark-high-contrast')
  })

  it('applyAccountTheme keeps cached Dark when account still says System preference', async () => {
    localStorage.setItem('flow.theme', JSON.stringify({ interfaceTheme: 'Dark' }))
    const { initializeTheme, applyAccountTheme, readThemeSettings, themeNeedsAccountSync } = await import('./theme')
    initializeTheme()
    const applied = applyAccountTheme({
      interfaceTheme: 'System preference',
      lightTheme: 'Light',
      darkTheme: 'Dark',
    })
    expect(applied.interfaceTheme).toBe('Dark')
    expect(document.documentElement.dataset.theme).toBe('dark')
    expect(JSON.parse(localStorage.getItem('flow.theme') || '{}').interfaceTheme).toBe('Dark')
    expect(themeNeedsAccountSync({ interfaceTheme: 'System preference' }, applied)).toBe(true)
    expect(readThemeSettings().interfaceTheme).toBe('Dark')
  })

  it('applyAccountTheme lets explicit account Light override the cache', async () => {
    localStorage.setItem('flow.theme', JSON.stringify({ interfaceTheme: 'Dark' }))
    const { initializeTheme, applyAccountTheme } = await import('./theme')
    initializeTheme()
    applyAccountTheme({ interfaceTheme: 'Light' })
    expect(document.documentElement.dataset.theme).toBe('light')
    expect(JSON.parse(localStorage.getItem('flow.theme') || '{}').interfaceTheme).toBe('Light')
  })

  it('applyTheme from Preferences is authoritative including System preference', async () => {
    localStorage.setItem('flow.theme', JSON.stringify({ interfaceTheme: 'Dark' }))
    const { initializeTheme, applyTheme } = await import('./theme')
    initializeTheme()
    applyTheme({ interfaceTheme: 'System preference' })
    expect(JSON.parse(localStorage.getItem('flow.theme') || '{}').interfaceTheme).toBe('System preference')
    expect(document.documentElement.dataset.theme).toBe('dark') // OS prefers dark in this suite
  })

  it('reconcileThemeSettings documents API vs cache precedence', async () => {
    const { reconcileThemeSettings } = await import('./theme')
    expect(
      reconcileThemeSettings(
        { interfaceTheme: 'System preference' },
        { interfaceTheme: 'light' },
      ).interfaceTheme,
    ).toBe('Light')
    expect(
      reconcileThemeSettings(
        { interfaceTheme: 'Dark' },
        { interfaceTheme: 'Light' },
      ).interfaceTheme,
    ).toBe('Dark')
  })
})

describe('theme generation wiring', () => {
  it('applyTheme writes generated CSS vars and high-contrast variant', async () => {
    const { initializeTheme, applyTheme } = await import('./theme')
    initializeTheme()
    applyTheme({
      interfaceTheme: 'Dark',
      darkTheme: 'Dark high contrast',
      lightTheme: 'Light',
    })
    expect(document.documentElement.dataset.theme).toBe('dark')
    expect(document.documentElement.dataset.themeVariant).toBe('dark-high-contrast')
    expect(document.documentElement.style.getPropertyValue('--bg-panel')).toMatch(/lch\(8%/)
  })

  it('applyTheme light high contrast sets variant and panel token', async () => {
    const { initializeTheme, applyTheme } = await import('./theme')
    initializeTheme()
    applyTheme({
      interfaceTheme: 'Light',
      lightTheme: 'Light high contrast',
      darkTheme: 'Dark',
    })
    expect(document.documentElement.dataset.theme).toBe('light')
    expect(document.documentElement.dataset.themeVariant).toBe('light-high-contrast')
    expect(document.documentElement.style.getPropertyValue('--bg-panel')).toMatch(/lch\(98/)
  })

  it('the standard light theme keeps the static primary text colour while dark and high contrast use the palette', async () => {
    const { initializeTheme, applyTheme } = await import('./theme')
    initializeTheme()
    const root = document.documentElement
    applyTheme({ interfaceTheme: 'Light', lightTheme: 'Light', darkTheme: 'Dark' })
    expect(root.style.getPropertyValue('--theme-text-primary')).toBe('')
    // The title colour stays available as --bright for list titles.
    expect(root.style.getPropertyValue('--bright')).toMatch(/lch\(9\.794/)
    applyTheme({ interfaceTheme: 'Light', lightTheme: 'Light high contrast', darkTheme: 'Dark' })
    expect(root.style.getPropertyValue('--theme-text-primary')).not.toBe('')
    applyTheme({ interfaceTheme: 'Dark', lightTheme: 'Light', darkTheme: 'Dark' })
    expect(root.style.getPropertyValue('--theme-text-primary')).not.toBe('')
  })

  it('the sidebar label colours in sidebar.css are the palette sidebar-theme labels', async () => {
    const { lightThemeRefresh } = await import('./theme/theme-generate')
    const { readFileSync } = await import('node:fs')
    const css = readFileSync(`${process.cwd()}/src/styles/tokens.css`, 'utf8')
    const scope = css
    const sidebar = (lightThemeRefresh() as any).sidebarTheme().color
    const numbers = (value: string) => (value.match(/-?[\d.]+/g) ?? []).slice(0, 3).map(Number)
    for (const [property, key] of [['--sidebar-label-title', 'labelTitle'], ['--sidebar-label-muted', 'labelMuted'], ['--sidebar-label-faint', 'labelFaint']] as const) {
      const declared = scope.match(new RegExp(`${property}:(lch\\([^)]*\\))`))?.[1]
      expect(declared, property).toBeDefined()
      expect(numbers(declared!), property).toEqual(numbers(sidebar[key]))
    }
  })
})
