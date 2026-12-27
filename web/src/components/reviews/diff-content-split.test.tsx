import { fireEvent, render } from "@testing-library/react";
import { describe, expect, it } from "vitest";

import { I18nProvider } from "@/i18n/i18n";
import type { DiffLine } from "@/lib/diff-computer";

import { DiffContentRows } from "./diff-content";

const line = (kind: DiffLine["kind"], oldNumber: number | undefined, newNumber: number | undefined, content: string): DiffLine => ({ kind, oldNumber, newNumber, content }) as DiffLine;
const lines = [line("context", 1, 1, "const a = 1;"), line("remove", 2, undefined, "const long = 'x'.repeat(400);"), line("add", undefined, 2, "const long = 'y'.repeat(400);")];
const rows = [{ left: lines[0], right: lines[0] }, { left: lines[1], right: lines[2] }];

describe("split diff", () => {
  it("scrolls each side on its own while the line numbers stay outside the scrollers", () => {
    const { container } = render(
      <I18nProvider>
        <DiffContentRows path="a.ts" mode="split" lines={lines} splitRows={rows} />
      </I18nProvider>,
    );
    const scrollers = container.querySelectorAll<HTMLElement>(".review-diff-split-code");
    expect([...scrollers].map((node) => node.dataset.side)).toEqual(["old", "new"]);
    expect(container.querySelectorAll(".review-diff-split > .review-diff-part.is-gutter")).toHaveLength(4);
    for (const scroller of scrollers) expect(scroller.querySelector(".review-diff-number")).toBeNull();
    expect(scrollers[0].querySelectorAll("code")).toHaveLength(2);
  });

  it("keeps the same side of every run of rows at one scroll position", () => {
    const { container } = render(
      <I18nProvider>
        <DiffContentRows path="a.ts" mode="split" lines={lines} splitRows={rows} renderAfterLine={(number, side) => (number === 1 && side === "RIGHT" ? <p>thread</p> : null)} />
      </I18nProvider>,
    );
    const old = container.querySelectorAll<HTMLElement>('.review-diff-split-code[data-side="old"]');
    expect(old).toHaveLength(2);
    old[0].scrollLeft = 40;
    fireEvent.scroll(old[0]);
    expect(old[1].scrollLeft).toBe(40);
  });
});

it("reserves space for split runs on either side of a thread and synchronizes only matching columns", () => {
  const { container } = render(
    <I18nProvider>
      <DiffContentRows layoutBlocks path="a.ts" mode="split" lines={lines} splitRows={rows} renderAfterLine={(n, side) => n === 1 && side === "LEFT" ? <p>thread</p> : null} />
    </I18nProvider>,
  );
  const runs = container.querySelectorAll<HTMLElement>(".review-diff-split");
  const right = [...runs].map(run => run.querySelector<HTMLElement>('.review-diff-split-code[data-side="new"]')!);
  right[1].scrollLeft = 84;
  fireEvent.scroll(right[1]);
  expect(right[0].scrollLeft).toBe(84);
  expect(runs[0].querySelector('.review-diff-split-code[data-side="old"]')!.scrollLeft).toBe(0);
  expect([...runs].map(run => run.style.containIntrinsicBlockSize)).toEqual(["1lh", "1lh"]);
  expect(container.querySelector(".review-diff-block p")).toBeNull();
});

it("keeps every line searchable across unified blocks and sizes the last block by its actual row count", () => {
  const source = Array.from({ length: 301 }, (_, i) => line("add", undefined, i + 1, `text ${i}`));
  const { container } = render(
    <I18nProvider><DiffContentRows layoutBlocks path="a.txt" mode="unified" lines={source} splitRows={[]} /></I18nProvider>,
  );
  expect([...container.querySelectorAll("code")].map(node => node.textContent)).toEqual(source.map(row => row.content));
  const blocks = container.querySelectorAll<HTMLElement>(".review-diff-block");
  expect(blocks.length).toBeGreaterThan(1);
  for (const block of blocks) {
    expect(block.style.containIntrinsicBlockSize).toBe(`${block.querySelectorAll("code").length}lh`);
  }
});
