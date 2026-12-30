// Run from web/. Times are milliseconds per file across both projects, including
// retries, from the four regular browser reports. Playwright applies its own
// project and file exclusions to each list.
import { readdirSync, readFileSync, writeFileSync } from 'node:fs'
import { join } from 'node:path'

const [, , count, directory] = process.argv
const times = JSON.parse(readFileSync(new URL('./browser-times.json', import.meta.url), 'utf8'))
const copies = Array.from({ length: Number(count) }, () => ({ files: [], ms: 0 }))
const files = readdirSync('e2e', { recursive: true })
  .filter(file => /\.(spec|test)\.[cm]?[jt]sx?$/i.test(file))
  .sort()

// Place the longest files first. Distribute unmeasured paths separately so a
// new spec always runs, even before the next timing refresh.
let next = 0
for (const file of files.sort((a, b) => (times[b] ?? 0) - (times[a] ?? 0))) {
  const copy = Object.hasOwn(times, file)
    ? copies.reduce((best, candidate) => candidate.ms < best.ms ? candidate : best)
    : copies[next++ % copies.length]
  copy.files.push(file)
  copy.ms += times[file] ?? 0
}
for (const [index, copy] of copies.entries()) {
  writeFileSync(join(directory, `copy-${index + 1}.txt`), copy.files.join('\n') + '\n')
}
