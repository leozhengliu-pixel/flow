import { triggerImports } from './trigger-imports.ts'
import { positionMigration } from './position-migration.ts'
import path from 'node:path'
import react from '@vitejs/plugin-react'
import { defineConfig } from 'vitest/config'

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
      reportsDirectory: './coverage/all',
      reporter: ['text-summary', 'json-summary', 'lcov'],
      include: ['src/**/*.{ts,tsx}'],
      exclude: ['src/**/*.d.ts', 'src/**/*.test.{ts,tsx}', 'src/test/**'],
      thresholds: { branches: 6, functions: 5.5, lines: 9.5, statements: 7.4 },
    },
  },
})
