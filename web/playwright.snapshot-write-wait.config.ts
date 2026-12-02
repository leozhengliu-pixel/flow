import { defineConfig, devices } from '@playwright/test'

// Scratch API and Vite for the held-write (cached workspace confirmation) spec. It keeps its own database and
// ports so it never races another agent on the shared E2E servers.
export default defineConfig({
  testDir: './e2e',
  testMatch: '**/desktop-snapshot-write-wait.spec.ts',
  timeout: 60_000,
  fullyParallel: false,
  workers: 1,
  retries: 0,
  reporter: 'list',
  use: {
    baseURL: 'http://127.0.0.1:4177',
    trace: 'retain-on-failure',
    screenshot: 'only-on-failure',
  },
  projects: [
    { name: 'chromium', use: { ...devices['Desktop Chrome'] } },
  ],
  webServer: [
    {
      command: "sh -c 'mkdir -p /tmp/flow-snapshot-write-wait && rm -f /tmp/flow-snapshot-write-wait/flow.db /tmp/flow-snapshot-write-wait/flow.db-shm /tmp/flow-snapshot-write-wait/flow.db-wal && cd ../api && FLOW_AUTH_DISABLED=true FLOW_DATABASE_PATH=/tmp/flow-snapshot-write-wait/flow.db FLOW_HTTP_ADDR=127.0.0.1:4183 GOMAXPROCS=2 ${FLOW_E2E_API_BIN:-go run ./cmd/server} >> /tmp/flow-snapshot-write-wait/api.log 2>&1'",
      url: 'http://127.0.0.1:4183/api/health',
      timeout: 180_000,
      reuseExistingServer: false,
    },
    {
      command: 'VITE_API_PROXY_TARGET=http://127.0.0.1:4183 npm run dev -- --host 127.0.0.1 --port 4177 --strictPort',
      url: 'http://127.0.0.1:4177',
      timeout: 120_000,
      reuseExistingServer: false,
    },
  ],
})
