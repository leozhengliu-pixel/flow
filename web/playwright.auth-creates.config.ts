import { defineConfig, devices } from '@playwright/test'

// Creates (documents, Team resources documents and links) with authentication ENABLED against the real API: real
// sign-up, email verification, invitations and sessions, a non-owner member, a public and a private team, and the
// production rollout flags. The regular suite runs with FLOW_AUTH_DISABLED=true and cannot cover this.
// The scaled fixture also exercises authenticated writes while browser bootstrap GETs are held or return 503.
// Run: npm run test:e2e:auth-creates (FLOW_E2E_API_BIN reuses a built API; FLOW_DATABASE_DRIVER/FLOW_DATABASE_URL
// point it at MySQL or PostgreSQL instead of the scratch SQLite file).
const apiPort = 4193
const webPort = 4194
const api = `http://127.0.0.1:${apiPort}`
const scratch = process.env.FLOW_AUTH_CREATES_DIR ?? '/tmp/flow-auth-creates'

export default defineConfig({
  testDir: './e2e/auth-creates',
  testMatch: '**/*.spec.ts',
  outputDir: 'test-results-auth-creates',
  timeout: 180_000,
  expect: { timeout: process.env.CI ? 15_000 : 10_000 },
  fullyParallel: false,
  workers: 1,
  retries: 0,
  reporter: process.env.CI ? [['list'], ['github']] : 'list',
  use: {
    baseURL: `http://127.0.0.1:${webPort}`,
    actionTimeout: 15_000,
    trace: 'retain-on-failure',
    screenshot: 'only-on-failure',
  },
  projects: [{ name: 'chromium', use: { ...devices['Desktop Chrome'] } }],
  webServer: [
    {
      command: `sh -c 'mkdir -p "$FLOW_AUTH_CREATES_DIR/uploads" && rm -f "$FLOW_AUTH_CREATES_DIR"/flow.db* && cd ../api && FLOW_DATABASE_PATH="$FLOW_AUTH_CREATES_DIR/flow.db" FLOW_STORAGE_LOCAL_PATH="$FLOW_AUTH_CREATES_DIR/uploads" \${FLOW_E2E_API_BIN:-go run ./cmd/server} >> "\${FLOW_E2E_API_LOG:-$FLOW_AUTH_CREATES_DIR/api.log}" 2>&1'`,
      env: {
        FLOW_AUTH_CREATES_DIR: scratch,
        FLOW_HTTP_ADDR: `127.0.0.1:${apiPort}`,
        FLOW_APP_URL: `http://127.0.0.1:${webPort}`,
        FLOW_AUTH_DISABLED: 'false',
        // Sign-up and invitation tokens come back in the responses instead of by email (local test host only).
        FLOW_DEV_AUTH_TOKENS: 'true',
        FLOW_WORKSPACE_TUTORIAL: 'off',
        FLOW_SYNC_V2: 'on',
        FLOW_RECORD_JOURNAL: 'on',
        FLOW_RECORD_HYDRATION: 'on',
        FLOW_INDEXED_READS: 'on',
        FLOW_SYNC_MANIFEST: 'on',
        FLOW_BOUNDED_METADATA: 'on',
        FLOW_METADATA_CATALOG: 'on',
        FLOW_LOCAL_STORE: 'on',
      },
      url: `${api}/api/health`,
      timeout: 180_000,
      reuseExistingServer: false,
    },
    {
      command: `npm run dev -- --host 127.0.0.1 --port ${webPort} --strictPort`,
      // The production web build for large workspaces: paged issues and the bounded browser cache.
      env: { VITE_API_PROXY_TARGET: api, VITE_PAGED_ISSUES: 'true', VITE_BOUNDED_BROWSER_CACHE: 'true' },
      url: `http://127.0.0.1:${webPort}`,
      timeout: 120_000,
      reuseExistingServer: false,
    },
  ],
})
