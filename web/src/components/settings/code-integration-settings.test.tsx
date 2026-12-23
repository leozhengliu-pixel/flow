import { render, screen } from "@testing-library/react";
import { expect, it, vi } from "vitest";

import { I18nProvider } from "@/i18n/i18n";
import { makeBootstrap } from "@/test/fixtures";
import type { IntegrationConnection } from "@/types/flow";

const api = vi.hoisted(() => ({
  connectIntegration: vi.fn(),
  disconnectIntegrationConnection: vi.fn(),
  retryIntegrationDelivery: vi.fn(),
  testIntegrationConnection: vi.fn(),
  updateIntegrationConnection: vi.fn(),
}));
vi.mock("@/lib/api", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/lib/api")>()),
  ...api,
}));

import { CodeIntegrationSettings } from "./code-integration-settings";

it("distinguishes stored configuration from completed authorization", () => {
  const connection = {id:'connection',provider:'github',name:'Example',status:'configured',config:{organization:'example'},connectedBy:'user',createdAt:'2026-09-10T00:00:00Z',updatedAt:'2026-09-10T00:00:00Z',scopes:[],channels:[],linkbackEnabled:false,deliveryAttempts:0} as IntegrationConnection;
  const view=(item:IntegrationConnection)=><I18nProvider><CodeIntegrationSettings provider="github" data={makeBootstrap({integrationConnections:[item],integrationDeliveries:[]})} onBack={vi.fn()} onReload={vi.fn()}/></I18nProvider>;
  const {rerender}=render(view(connection));
  expect(screen.getByRole('button',{name:'Manage connection'})).toHaveTextContent('Configured');
  rerender(view({...connection,status:'connected'}));
  expect(screen.getByRole('button',{name:'Manage connection'})).toHaveTextContent('Connected');
});

const connection = {
  id: "connection",
  provider: "github",
  name: "Example",
  status: "connected",
  config: { organization: "example", reviewGuides: "true", autoLink: "false" },
  connectedBy: "user",
  createdAt: "2026-09-10T00:00:00Z",
  updatedAt: "2026-09-10T00:00:00Z",
  scopes: [],
  channels: [],
  linkbackEnabled: false,
  deliveryAttempts: 0,
} as IntegrationConnection;

it("renders GitHubSettingsMetadata pull-request and Enterprise Cloud sections (LS-0282)", () => {
  render(
    <I18nProvider>
      <CodeIntegrationSettings
        provider="github"
        data={makeBootstrap({
          integrationConnections: [connection],
          integrationDeliveries: [],
        })}
        onBack={vi.fn()}
        onReload={vi.fn()}
      />
    </I18nProvider>,
  );
  expect(screen.getByRole("heading", { name: "Pull requests" })).toBeInTheDocument();
  expect(screen.getByText("Generate Pull Request guides")).toBeInTheDocument();
  expect(screen.getByText("Automatically link Flow issues")).toBeInTheDocument();
  expect(
    screen.getByRole("heading", { name: "GitHub Enterprise Cloud" }),
  ).toBeInTheDocument();
});

const interrupted = "Delivery was interrupted. Check whether the message arrived before retrying.";
const expired = "Delivery expired after two days.";

it.each([
  ["en-US", "Pending", "Delivering", interrupted, expired],
  ["zh-CN", "等待中", "发送中", "发送中断。重试前请检查消息是否已收到。", "消息已超过两天，已停止发送。"],
])("shows delivery status and recovery messages in %s", (locale, pending, delivering, stopped, stale) => {
  localStorage.setItem("flow:locale", locale);
  const delivery = { connectionId: connection.id, eventType: "issue", resourceId: "issue", attempts: 1,
    createdAt: connection.createdAt, updatedAt: connection.updatedAt };
  const data = makeBootstrap({
    integrationConnections: [connection],
    integrationDeliveries: [
      { ...delivery, id: "1", status: "pending" },
      { ...delivery, id: "2", status: "delivering" },
      { ...delivery, id: "3", status: "failed", lastError: interrupted },
      { ...delivery, id: "4", status: "failed", lastError: expired },
      { ...delivery, id: "5", status: "failed", lastError: "HTTP 502" },
    ],
  });
  render(
    <I18nProvider>
      <CodeIntegrationSettings provider="github" data={data} onBack={vi.fn()} onReload={vi.fn()} />
    </I18nProvider>,
  );
  for (const label of [pending, delivering]) {
    expect.soft(screen.queryByText((text) => text.startsWith(label + " ·"))).toBeInTheDocument();
  }
  for (const text of [stopped, stale, "HTTP 502"]) {
    expect.soft(screen.queryByText(text)).toBeInTheDocument();
  }
});
