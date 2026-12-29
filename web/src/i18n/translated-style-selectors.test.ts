import { globSync, readFileSync } from 'node:fs'
import postcss from 'postcss'
import { expect, it } from 'vitest'
import { translateToChinese } from './translate'
import { zhCN } from './translations'

// Include representative runtime patterns when checking partial matches.
const translated = Object.entries(zhCN).filter(([key, value]) => key !== value).flat()
for (const label of ['Change Lead. Current value is none', '1 of 3 sub-issues completed']) {
  translated.push(label, translateToChinese(label))
}
const attributes = /\[\s*(?:aria-label|aria-description|aria-roledescription|title|alt|placeholder|data-placeholder)\s*([~|^$*]?)=\s*(?:"([^"]*)"|'([^']*)'|([^\s\]]+))\s*(i|s)?\s*\]/gi

it.each(globSync('**/*.css', { exclude: ['node_modules/**', 'dist/**', 'coverage/**'] }))('keeps translated text out of %s selectors', file => {
  const violations: string[] = []
  postcss.parse(readFileSync(file, 'utf8')).walkRules(rule => {
    // The directory button is literal inside the team's data-i18n-ignore label page.
    if (file === 'src/components/settings/team-subpages.css' &&
      rule.selector === 'html:root .settings-app .settings-main[data-settings-page="team"] .domain-labels-page button[aria-label="Add filter"]') return
    for (const [comparison, operator, double, single, bare, flag] of rule.selector.matchAll(attributes)) {
      const value = double ?? single ?? bare
      const normalize = (text: string) => flag?.toLowerCase() === 'i' ? text.toLowerCase() : text
      const fragment = normalize(value)
      if (translateToChinese(value) !== value || translated.some(key => {
        const label = normalize(key)
        switch (operator) {
          case '^': return label.startsWith(fragment)
          case '$': return label.endsWith(fragment)
          case '*': return label.includes(fragment)
          case '~': return label.split(/\s+/).includes(fragment)
          case '|': return label === fragment || label.startsWith(fragment + '-')
          default: return label === fragment
        }
      })) violations.push(rule.source?.start?.line + ' ' + comparison)
    }
  })
  expect(violations).toEqual([])
})
