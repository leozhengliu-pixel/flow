import { act, render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { VirtuosoMockContext } from "react-virtuoso";
import { expect, it, vi } from "vitest";
import { readFileSync } from "node:fs";
import { SettingsRows } from "./settings-rows";

it("tabs through every row in either direction with a bounded number of controls", async ({ onTestFinished }) => {
  vi.stubGlobal("ResizeObserver", class { observe() {} unobserve() {} disconnect() {} });
  onTestFinished(() => { vi.unstubAllGlobals(); });
  const user = userEvent.setup({ delay: null });
  const items = Array.from({ length: 85 }, (_, i) => String(i));
  render(<VirtuosoMockContext.Provider value={{ itemHeight: 50, viewportHeight: 300 }}>
    <div className="settings-main">
      <SettingsRows items={items} itemKey={id => id} height={50}>{id => <button key={id}>{id}</button>}</SettingsRows>
    </div>
  </VirtuosoMockContext.Provider>);
  act(() => screen.getByText("0").focus());
  for (const shift of [false, true]) {
    for (const id of (shift ? [...items].reverse() : items).slice(1)) {
      await user.tab({ shift });
      expect(document.activeElement?.textContent).toBe(id);
      expect(document.querySelectorAll("button").length).toBeLessThan(30);
    }
  }
});

it("preserves member group spacing and the last personal key corners", () => {
  const memberStyles = readFileSync(`${import.meta.dirname}/settings-parity.css`, "utf8");
  const keyStyles = readFileSync(`${import.meta.dirname}/personal-settings.css`, "utf8");
  render(<div className="settings-app">
    <style>{memberStyles}</style>
    <style>{keyStyles}</style>
    <main className="settings-main">
      <div className="settings-workspace-members">
        <div className="settings-members-group">Active</div>
        <SettingsRows items={["Viewer"]} itemKey={id => id} height={50}>
          {id => <div className="settings-member-directory-row" key={id}>{id}</div>}
        </SettingsRows>
        <div className="settings-members-group">Invited</div>
      </div>
      <div className="personal-security-api-key-list">
        <SettingsRows items={["Personal"]} itemKey={id => id} height={66}>
          {id => <div className="personal-security-api-key-row" key={id}>{id}</div>}
        </SettingsRows>
      </div>
    </main>
  </div>);
  expect.soft(getComputedStyle(screen.getByText("Viewer")).marginTop).toBe("2px");
  expect.soft(getComputedStyle(screen.getByText("Invited")).marginTop).toBe("2px");
  expect(getComputedStyle(screen.getByText("Personal")).borderRadius).toBe("0 0 10px 10px");
});
