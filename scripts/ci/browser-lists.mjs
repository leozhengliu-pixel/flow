// Run from web/. Times are milliseconds per file across both projects, including
// retries, from the four regular browser reports. Playwright applies its own
// project and file exclusions to each list.
import { readdirSync, readFileSync, writeFileSync } from 'node:fs'
import { join } from 'node:path'

const [, , count, directory] = process.argv
const times = JSON.parse(readFileSync(new URL('./browser-times.json', import.meta.url), 'utf8'))
// These have short limits for a click or a page, so they run after both copies
// of the first machine, with nothing else beside them.
const timed = [
  'desktop-acceptance-documents.spec.ts', 'desktop-acceptance-project-activity.spec.ts',
  'mobile-issue-filter-refresh.spec.ts', 'mobile-issue-team-move.spec.ts', 'performance-benchmark.spec.ts',
]
// Both copies of the first machine get less work, because it runs these afterwards.
const alone = timed.reduce((sum, file) => sum + (times[file] ?? 0), 0)
const copies = Array.from({ length: Number(count) }, (_, index) => ({ files: [], ms: index % (count / 2) ? 0 : alone }))
const files = readdirSync('e2e', { recursive: true })
  .filter(file => /\.(spec|test)\.[cm]?[jt]sx?$/i.test(file))
  .sort()
const missing = timed.filter(file => !files.includes(file))
if (missing.length) throw new Error(`Timed browser tests not found: ${missing.join(', ')}`)

// Place the longest files first. Distribute unmeasured paths separately so a
// new spec always runs, even before the next timing refresh.
let next = 0
for (const file of files.filter(file => !timed.includes(file)).sort((a, b) => (times[b] ?? 0) - (times[a] ?? 0))) {
  const copy = Object.hasOwn(times, file)
    ? copies.reduce((best, candidate) => candidate.ms < best.ms ? candidate : best)
    : copies[next++ % copies.length]
  copy.files.push(file)
  copy.ms += times[file] ?? 0
}
for (const [index, copy] of copies.entries()) {
  writeFileSync(join(directory, `copy-${index + 1}.txt`), copy.files.join('\n') + '\n')
}
writeFileSync(join(directory, 'timed.txt'), timed.join('\n') + '\n')
