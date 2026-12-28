import { readFileSync } from 'node:fs'
import postcss from 'postcss'
import { it, onTestFinished } from 'vitest'
import { translateToChinese } from '@/i18n/translate'

export function testLocalizedStyle(name: string, check: (t: (source: string) => string) => void | Promise<void>) {
  it.each(['en-US', 'zh-CN'])('localized styles: ' + name + ' in %s', locale => {
    const previous = localStorage.getItem('flow:locale')
    localStorage.setItem('flow:locale', locale)
    onTestFinished(() => {
      if (previous === null) localStorage.removeItem('flow:locale')
      else localStorage.setItem('flow:locale', previous)
    })
    return check(locale === 'zh-CN' ? translateToChinese : source => source)
  })
}

// jsdom doesn't evaluate breakpoints. Load the relevant rules in source order,
// resolving local class names through the same module as the component.
export function loadStyleRules(sheet: string, scope: string, classes?: Record<string, string>) {
  const style = document.createElement('style')
  const css = postcss.parse(readFileSync('src/' + sheet + '.css', 'utf8'))
  css.walkRules(rule => {
    if (!rule.selector.includes(scope)) return
    if (classes) {
      rule.selector = rule.selector.replace(/\.([a-zA-Z][\w-]*)/g, (_, name) => '.' + classes[name])
        .replace(/:global\(([^()]+)\)/g, '$1')
    }
    style.textContent += rule.toString() + '\n'
  })
  document.head.append(style)
  onTestFinished(() => { style.remove() })
}
