import path from 'node:path'
const src = path.resolve(import.meta.dirname, 'src').replaceAll('\\', '/') + '/'
// Route app imports through the shared triggers. Each adapter imports the original package.
export const triggerImports = {
  name: 'flow-trigger-imports',
  enforce: 'pre' as const,
  resolveId(source: string, importer?: string, options?: { scan?: boolean; isEntry?: boolean }) {
    if (options?.scan) return
    if (source !== '@radix-ui/react-dropdown-menu' && source !== '@radix-ui/react-select') return
    const adapter = src + 'components/ui/' + source.slice('@radix-ui/'.length) + '.ts'
    if (importer?.startsWith(src) && importer.split('?')[0] !== adapter) return adapter
  },
}
