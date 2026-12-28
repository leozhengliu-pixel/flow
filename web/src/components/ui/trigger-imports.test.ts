import { globSync, readFileSync } from 'node:fs'
import { resolve } from 'node:path'
import ts from 'typescript'
import { expect, it } from 'vitest'
import { triggerImports } from '../../../trigger-imports'

it('routes dropdown and select imports through the shared triggers', () => {
  const adapters = new Map([
    ['@radix-ui/react-dropdown-menu', 'src/components/ui/react-dropdown-menu.ts'],
    ['@radix-ui/react-select', 'src/components/ui/react-select.ts'],
  ])
  const violations: string[] = []
  for (const file of globSync('src/**/*.{ts,tsx,js,jsx,mts,mjs,cts,cjs}')) {
    const text = readFileSync(file, 'utf8')
    if (!text.includes('radix-ui')) continue
    const importer = resolve(file).replaceAll('\\', '/')
    for (const { fileName: source } of ts.preProcessFile(text, true, true).importedFiles) {
      if (!/(^|\/)(radix-ui|@radix-ui\/react-(dropdown-menu|select))([/?#]|$)/.test(source)) continue
      const adapter = adapters.get(source)
      const target = adapter && resolve(adapter).replaceAll('\\', '/')
      if (!target || (importer !== target && triggerImports.resolveId(source, importer) !== target)) {
        violations.push(`${file} imports ${source}`)
      }
    }
  }
  expect(violations).toEqual([])
})

it.each([
  ['@radix-ui/react-select', 'select-control.tsx', 'react-select.ts'],
  ['@radix-ui/react-dropdown-menu', 'dropdown-menu.tsx', 'react-dropdown-menu.ts'],
])('leaves %s to the dependency scanner and redirects normal app imports', (source, control, adapter) => {
  const ui = resolve('src/components/ui').replaceAll('\\', '/')
  const importer = ui + '/' + control
  const target = ui + '/' + adapter
  expect(triggerImports.resolveId(source, importer, { scan: true })).toBeUndefined()
  expect(triggerImports.resolveId(source, target, { scan: true })).toBeUndefined()
  expect(triggerImports.resolveId(source, importer, { scan: false })).toBe(target)
  expect(triggerImports.resolveId(source, target)).toBeUndefined()
})
