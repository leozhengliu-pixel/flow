import { randomBytes } from 'node:crypto'
import { defineConfig, devices, type PlaywrightTestConfig } from '@playwright/test'

export const desktopPerformanceSpecs = [
  '**/desktop-timeline-performance.spec.ts',
  '**/desktop-document-first-paint.spec.ts',
  '**/desktop-journey-feedback.spec.ts',
  '**/desktop-issue-navigation-feedback.spec.ts',
]
const standaloneSpecs = ['**/security/**', '**/local-store/**', '**/telemetry/**', '**/auth-creates/**', ...desktopPerformanceSpecs]
// A second copy of the suite on the same machine moves every port by this much.
const offset = Number(process.env.FLOW_E2E_PORT_OFFSET ?? 0)
const ports = { web: 4173 + offset, api: 4180 + offset, provider: 4190 + offset }
if (offset) {
  // Specs that address the servers directly read these.
  process.env.FLOW_MOBILE_BASE_URL ??= `http://127.0.0.1:${ports.web}`
  for (const name of ['FLOW_E2E_API_URL', 'FLOW_MOBILE_API', 'FLOW_MOBILE_API_URL']) process.env[name] ??= `http://127.0.0.1:${ports.api}`
}
const browserMode = process.env.FLOW_E2E_WEB_MODE === 'preview' ? 'preview' : 'dev'

export function browserWebServers(
  ports: { web: number; api: number; provider: number },
  mode: 'dev' | 'preview',
): PlaywrightTestConfig['webServer'] {
  const reuseExistingServer = mode === 'dev' && !process.env.CI
  const apiAddress = `127.0.0.1:${ports.api}`
  const providerURL = `http://127.0.0.1:${ports.provider}`
  const databasePath = mode === 'preview' ? '/tmp/flow-e2e-performance.db' : '/tmp/flow-e2e.db'
  return [
    {
      command: 'node e2e/agent-provider.mjs',
      env: { FLOW_AGENT_PROVIDER_PORT: String(ports.provider) },
      url: `${providerURL}/health`,
      timeout: 30_000,
      reuseExistingServer,
    },
    {
      command: "sh -c 'rm -f \"$FLOW_E2E_DATABASE_PATH\" && cd ../api && FLOW_DATABASE_PATH=\"$FLOW_E2E_DATABASE_PATH\" ${FLOW_E2E_API_BIN:-go run ./cmd/server} >> \"${FLOW_E2E_API_LOG:-/dev/stderr}\" 2>&1'",
      env: {
        FLOW_CONFIG_FILE: '',
        FLOW_E2E_DATABASE_PATH: process.env.FLOW_E2E_DATABASE_PATH ?? databasePath,
        FLOW_AUTH_DISABLED: 'true',
        FLOW_HTTP_ADDR: apiAddress,
        // The scratch server needs its own key to issue sync and directory cursors.
        FLOW_CONNECTOR_SECRET_KEY: randomBytes(32).toString('base64'),
        FLOW_AGENT_ENABLED: 'true',
        FLOW_AGENT_PROTOCOL: 'openai-responses',
        FLOW_AGENT_BASE_URL: providerURL,
        FLOW_AGENT_MODEL: 'e2e-model',
        FLOW_AGENT_TOOLS_ENABLED: 'true',
        FLOW_AGENT_WRITE_TOOLS: 'true',
      },
      url: `http://${apiAddress}/api/health`,
      timeout: 120_000,
      reuseExistingServer,
    },
    {
      command: `npm run ${mode} -- --host 127.0.0.1 --port ${ports.web} --strictPort`,
      env: { VITE_API_PROXY_TARGET: `http://${apiAddress}` },
      url: `http://127.0.0.1:${ports.web}`,
      timeout: 120_000,
      reuseExistingServer,
    },
  ]
}

export default defineConfig({
  testDir: './e2e',
  testIgnore: standaloneSpecs,
  // Two copies share a machine's processors in CI. The limit only catches a test that hangs.
  timeout: Number(process.env.FLOW_E2E_TEST_TIMEOUT ?? 30_000),
  // The regular suite uses Vite's dev server so source-only E2E fixtures stay
  // available. The performance suite opts into the production preview.
  expect: { timeout: process.env.CI ? 10_000 : 5_000 },
  fullyParallel: false,
  workers: 1,
  retries: process.env.CI ? 2 : 0,
  reporter: process.env.CI ? [['list'], ['github'], ['html', { open: 'never' }]] : 'list',
  reportSlowTests: { max: 10, threshold: 0 },
  use: {
    baseURL: `http://127.0.0.1:${ports.web}`,
    trace: 'retain-on-failure',
    screenshot: 'only-on-failure',
  },
  projects: [
    // Phone specs select their own viewports/touch settings, including their
    // desktop-width regressions. Running them in both projects repeats them.
    { name: 'chromium', testIgnore: [...standaloneSpecs, '**/mobile-*.spec.ts'], use: { ...devices['Desktop Chrome'], ...(process.env.CI ? {} : { channel: 'chrome' }) } },
    // These files already skip phones (or explicitly force desktop settings).
    // Exclude them before sharding so skipped tests do not skew shard sizes.
    { name: 'mobile-chromium', testIgnore: [...standaloneSpecs, '**/desktop-*.spec.ts', '**/keyboard-shortcuts.spec.ts', '**/loops-output-contract.spec.ts'], use: { ...devices['Pixel 7'], ...(process.env.CI ? {} : { channel: 'chrome' }) } },
  ],
  webServer: browserWebServers(ports, browserMode),
})
