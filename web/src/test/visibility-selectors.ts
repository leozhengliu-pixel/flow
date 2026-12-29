import { readFileSync } from 'node:fs'

// Check a breakpoint's visibility rules directly. The test DOM does not evaluate media queries.
export function visibilitySelectors(sheet: string, scope: string, display = 'none') {
  const css = readFileSync(`src/components/${sheet}.css`, 'utf8').replace(/\/\*[\s\S]*?\*\//g, '')
  return [...css.matchAll(/([^{}]+)\{([^{}]+)\}/g)]
    .filter(([, selector, declarations]) => selector.includes(scope) && new RegExp(`display:\\s*${display}\\b`).test(declarations))
    .map(([, selector]) => selector.trim()).join(',')
}
