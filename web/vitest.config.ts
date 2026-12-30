import { triggerImports } from './trigger-imports.ts'
import { positionMigration } from './position-migration.ts'
import path from 'node:path'
import react from '@vitejs/plugin-react'
import { defineConfig } from 'vitest/config'

// Each list shares one set of limits over all its files.
const critical = [
  'src/lib/group-options.ts',
  'src/lib/labels.ts',
  'src/lib/project-status-color.ts',
  'src/lib/resource-counts.ts',
  'src/components/cycles/cycle-model.ts',
  'src/components/pulse/pulse-model.ts',
  'src/components/projects-page/projects-filter-model.ts',
  'src/components/ui/action-dialog-service.ts',
  'src/components/ui/action-dialogs.tsx',
]
const workflows = [
  'src/components/agent/agent-page.tsx',
  'src/components/agent/agent-chat-panel.tsx',
  'src/components/agent/agent-stream-state.ts',
  'src/components/issue-explorer/issue-explorer-model.ts',
  'src/components/project-detail/project-overview.tsx',
  'src/components/project-detail/project-detail-helpers.ts',
  'src/components/project-detail/project-issue-display.ts',
  'src/components/inbox/inbox-controller.ts',
  'src/components/inbox/inbox-filter-types.ts',
  'src/components/inbox/inbox-list-state.tsx',
  'src/components/settings/settings-primitives.tsx',
  'src/components/settings/personal-settings.tsx',
  'src/components/property/use-property-command.ts',
  'src/components/issue/issue-subscriber-picker.tsx',
  'src/components/issue/editor/use-issue-autosave.ts',
  'src/lib/api-client.ts',
  'src/lib/agent-stream.ts',
  'src/lib/issue-collaboration.ts',
]
const oneOf = (files: string[]) => `{${files.join(',')}}`

export default defineConfig({
  plugins: [triggerImports, positionMigration(), react()],
  resolve: { alias: { '@': path.resolve(import.meta.dirname, './src') } },
  test: {
    server: { deps: { inline: [/@tiptap\/(y-tiptap|extension-collaboration)/] } },
    environment: 'jsdom',
    exclude: ['e2e/**', 'node_modules/**', 'dist/**'],
    setupFiles: ['./src/test/setup.ts'],
    testTimeout: 15_000,
    hookTimeout: 15_000,
    coverage: {
      provider: 'v8',
      reportsDirectory: './coverage',
      reporter: ['text-summary', 'json-summary', 'lcov'],
      include: ['src/**/*.{ts,tsx}'],
      exclude: ['src/**/*.d.ts', 'src/**/*.test.{ts,tsx}', 'src/test/**'],
      // One shard covers a part of the source; the merged run checks the limits.
      thresholds: process.env.FLOW_COVERAGE_SHARD ? undefined : {
        branches: 6, functions: 5.5, lines: 9.5, statements: 7.4,
        [oneOf(critical)]: { branches: 80, functions: 80, lines: 80, statements: 80 },
        [oneOf(workflows)]: { branches: 40, functions: 50, lines: 70, statements: 60 },
      },
    },
  },
})
