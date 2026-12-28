import path from 'node:path'
const src = path.resolve(import.meta.dirname, 'src').replaceAll('\\', '/') + '/'
// Route app imports through the shared triggers. Each adapter imports the original package.
export const triggerImports = {
  name: 'flow-trigger-imports',
  enforce: 'pre' as const,
  config: () => ({ optimizeDeps: { exclude: ['@radix-ui/react-select'] }, test: { server: { deps: { inline: ['@radix-ui/react-select'] } } } }),
  transform(code: string, id: string) {
    if (!id.endsWith('/@radix-ui/react-select/dist/index.mjs')) return
    const patched = code.replace(/if \(pointerEvent\) \{(?=\s+context\.triggerPointerDownPosRef\.current = \{)/, 'if (!pointerEvent) context.triggerPointerDownPosRef.current = null; else {')
    if (patched === code) throw new Error('Review select press cleanup on keyboard open')
    return patched
  },
  resolveId(source: string, importer?: string) {
    if (source !== '@radix-ui/react-dropdown-menu' && source !== '@radix-ui/react-select') return
    const adapter = src + 'components/ui/' + source.slice('@radix-ui/'.length) + '.ts'
    if (importer?.startsWith(src) && importer.split('?')[0] !== adapter) return adapter
  },
}
