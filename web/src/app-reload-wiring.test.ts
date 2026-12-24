import { describe, expect, it } from 'vitest'

// App.tsx is too large to render in a unit test, so guard its wiring at the
// source level: page actions (team and membership pages, customers, reviews,
// labels, cycles, settings, asks, archives) must refresh just what they
// changed, never download the whole workspace bootstrap again.
async function appSource() {
  const fs = (await import(/* @vite-ignore */ `node:${'fs'}`)) as { readFileSync: (path: string, encoding: 'utf8') => string }
  const cwd = (globalThis as unknown as { process: { cwd: () => string } }).process.cwd()
  return fs.readFileSync(`${cwd}/src/App.tsx`, 'utf8')
}

describe('App reload wiring', () => {
  it('uses the workspace bootstrap only for boot, retry and realtime resync', async () => {
    const lines = (await appSource()).split('\n')
    const allowed = [/const load = async/, /const fetchRouteBootstrap = useCallback/, /createBootstrapRequest\(requestKey/, /settleBootstrapRequest\(request/, /fetchVisibleIssueIds\(workspace/]
    const offenders = lines.flatMap((line, index) => {
      if (!line.includes('fetchBootstrap(')) return []
      const context = lines.slice(Math.max(0, index - 20), index + 1).join('\n')
      return allowed.some(pattern => pattern.test(context)) ? [] : [`${index + 1}: ${line.trim()}`]
    })
    expect(offenders).toEqual([])
  })

  it('never wires a page onReload to the full bootstrap', async () => {
    const source = await appSource()
    const props = [...source.matchAll(/onReload=\{/g)].map(match => {
      let depth = 0, end = match.index! + 'onReload='.length
      for (; end < source.length; end++) {
        if (source[end] === '{') depth++
        else if (source[end] === '}' && --depth === 0) break
      }
      return source.slice(match.index, end + 1)
    })
    expect(props.length).toBeGreaterThan(10)
    expect(props.filter(prop => /fetchBootstrap|acceptBootstrap|retryBootstrap|\{load\}/.test(prop))).toEqual([])
  })

  it('binds ⌘J to the floating agent chat without shadowing the plain J (triage next) shortcut', async () => {
    const source = await appSource()
    const keys = [...source.matchAll(/e\.key\.toLowerCase\(\) === "j"/g)]
    expect(keys).toHaveLength(1)
    const at = keys[0].index!
    const block = source.slice(source.lastIndexOf('if (', at), at + 200)
    expect(block).toContain('e.metaKey || e.ctrlKey')
    expect(source.slice(at, at + 260)).toContain('setFloatingAgentOpen')
  })

  it('keeps a same-epoch issue list through a failed refresh and drops it only on a refusal', async () => {
    const source = await appSource()
    const start = source.indexOf('settleBootstrapRequest(request, load)')
    expect(start).toBeGreaterThan(-1)
    const recovery = source.slice(source.indexOf('.catch((error) => {', start), source.indexOf('const cancel = () => {', start))
    const refusal = recovery.slice(recovery.indexOf('if (error instanceof ApiError && error.status >= 400 && error.status < 500'), recovery.indexOf('setError(true); return;'))
    // A 4xx refusal still removes the kept rows.
    expect(refusal).toContain('dropInvalidatedBaseline();')
    // Exhausted retries of a failing server keep them loaded and report through the usual error state.
    const exhausted = recovery.slice(recovery.indexOf('const cached = showsUnconfirmed('))
    expect(exhausted).toContain('setError(')
    expect(exhausted).not.toContain('dropInvalidatedBaseline()')
    expect(exhausted).not.toContain('setData(')
    // Retry replaces the kept rows instead of merging them into the new baseline.
    const retry = source.slice(source.indexOf('const retryBootstrap = () => {'), source.indexOf('if (prepared?.current'))
    expect(retry).toContain('setBootstrapRetry(')
    expect(retry).not.toContain('fetchRouteBootstrap(')
    const accept = source.slice(start, source.indexOf('.catch((error) => {', start))
    expect(accept).toContain('let merged=invalidatedBaseline || ')
    expect(accept).toContain('const preview = invalidatedBaseline ? null')
  })

  it('keeps an open document when its baseline refresh meets a transient outage', async () => {
    const source = await appSource()
    const start = source.indexOf('const refreshOpenDocumentBaseline = useLatestRef(')
    expect(start).toBeGreaterThan(-1)
    const body = source.slice(start, source.indexOf('\n  });\n', start))
    const recovery = body.slice(body.indexOf('} catch (error) {'))
    // A failed manifest read must not reload the workspace under the reader.
    const fallback = recovery.indexOf('if (isConnectivityError(error) && !client.disposed) return refreshOpenResourceDocument(client, ref);')
    expect(fallback).toBeGreaterThan(-1)
    expect(recovery.indexOf('client.requestReset()')).toBeGreaterThan(fallback)
  })
})
