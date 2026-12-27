import { readFileSync } from 'node:fs'
import { resolve } from 'node:path'
import { expect, it } from 'vitest'
import { positionMigration, rewritePositionMigration } from './position-migration.ts'

const id = resolve('node_modules/@tiptap/y-tiptap/dist/index.js')
const moduleText = readFileSync(id, 'utf8')
const patch = positionMigration()

it.each(['?original', '?v=123', '#fragment', '.cjs', '.cjs?import'])('rejects alternate binding %s', suffix => {
  const path = suffix.startsWith('.') ? id.slice(0, -3) + suffix : id + suffix
  expect(() => patch.load(path)).toThrow(/binding/)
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
