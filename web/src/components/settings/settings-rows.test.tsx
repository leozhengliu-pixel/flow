import { act, render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { VirtuosoMockContext } from "react-virtuoso";
import { expect, it, vi } from "vitest";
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
