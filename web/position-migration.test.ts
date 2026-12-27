import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join, resolve } from 'node:path'
import { expect, it, onTestFinished } from 'vitest'
import { positionMigration, rewritePositionMigration } from './position-migration.ts'

const id = resolve('node_modules/@tiptap/y-tiptap/dist/index.js')
const moduleText = readFileSync(id, 'utf8')
const patch = positionMigration()

it.each(['?original', '?v=123', '#fragment', '.cjs', '.cjs?import'])('rejects alternate binding %s', suffix => {
  const path = suffix.startsWith('.') ? id.slice(0, -3) + suffix : id + suffix
  expect(() => patch.load(path)).toThrow(/binding/)
})

it('rejects another entry file and a changed library', () => {
  const root = mkdtempSync(join(tmpdir(), 'binding-'))
  onTestFinished(() => rmSync(root, { recursive: true }))
  const dist = join(root, '@tiptap/y-tiptap/dist')
  mkdirSync(dist, { recursive: true })
  writeFileSync(join(dist, 'index.js'), `${moduleText}\n`)
  expect(() => patch.load(join(dist, 'index.js'))).toThrow('Review position migration')
  expect(() => patch.load(join(dist, 'index.mjs'))).toThrow('Expected the standard ESM binding')
})

it('names the rewrite so that bundled packages of the dev server are renewed', () => {
  expect(patch.name).toMatch(/^flow-position-migration-[0-9a-f]{8}$/)
})

it('discards the upstream source map after rewriting', () => {
  const output = patch.load(id)
  expect(JSON.stringify(output).includes('sourceMappingURL')).toBe(false)
  expect(output).toMatchObject({ map: { mappings: '' } })
})

it.each([
  'const getPositionContent = (fragment, doc)',
  'getPositionContent(binding.type, transaction.before)',
  'const text = getTextCharacters(shared, offset);',
  'const mapPositionMigration =',
  'source.characters.map((character)',
  'const desired = new Map(plan.characters',
  'const characters = syncPositionText(',
  'getTextCharacters(child).forEach((character) => {',
  'connections.forEach((_, start)',
  '//# sourceMappingURL=index.js.map',
])('requires exactly one occurrence of %s', site => {
  expect(() => rewritePositionMigration(moduleText.replace(site, ''))).toThrow(/exactly once/)
  expect(() => rewritePositionMigration(moduleText + site)).toThrow(/exactly once/)
})
