import { afterEach, describe, expect, it, vi } from "vitest";

import {
  BackgroundReviewProcessor,
  diffStoreKey,
} from "./background-review-processor";
import { DiffComputer } from "./diff-computer";
import type { CodeReview, ReviewFile, User } from "@/types/flow";

const actor: User = {
  id: "user-1",
  name: "Ada",
  email: "ada@flow.dev",
  displayName: "Ada",
  avatarUrl: "",
  active: true,
  emailVerified: true,
};

function makeFile(path: string, patch: string): ReviewFile {
  return { path, status: "modified", additions: 1, deletions: 1, patch };
}

function makeReview(files: ReviewFile[]): CodeReview {
  return {
    id: "review-1",
    slugId: "review-one",
    provider: "github",
    externalId: "1",
    number: 1,
    title: "Diff engine",
    description: "",
    status: "open",
    repositoryOwner: "flow",
    repositoryName: "flow",
    url: "https://example.com",
    author: actor,
    reviewerIds: [],
    teamReviewers: [],
    issueIds: [],
    baseBranch: "main",
    headBranch: "feature",
    branchState: "upToDate",
    additions: 1,
    deletions: 1,
    commitCount: 1,
    checks: [],
    files,
    events: [],
    favorite: false,
    draft: false,
    quickToReview: false,
    createdAt: "2026-09-20T00:00:00.000Z",
    updatedAt: "2026-09-20T00:00:00.000Z",
  };
}

afterEach(() => {
  BackgroundReviewProcessor.resetForTests();
});

describe("BackgroundReviewProcessor (LS-0097)", () => {
  it("requires initialize before getInstance", () => {
    expect(() => BackgroundReviewProcessor.getInstance()).toThrow(/initialized/);
  });

  it("prefetches multi-file basic diffs into the store", async () => {
    const computer = new DiffComputer();
    const processor = BackgroundReviewProcessor.initialize({
      computer,
      concurrency: 2,
      preferStructural: false,
    });
    const review = makeReview([
      makeFile(
        "a.ts",
        "@@ -1,1 +1,1 @@\n-old\n+new\n",
      ),
      makeFile(
        "b.ts",
        "@@ -1,1 +1,2 @@\n context\n+added\n",
      ),
    ]);

    let notifies = 0;
    const stop = processor.subscribe(() => {
      notifies += 1;
    });

    processor.engage(review.id);
    await processor.prefetchReview(review, { variants: ["basic"] }).promise;
    stop();

    expect(processor.areAllDiffsReady(review, "basic")).toBe(true);
    const a = processor.getComputedDiff(review.id, "a.ts", "basic");
    const b = processor.getComputedDiff(review.id, "b.ts", "basic");
    expect(a?.state).toBe("ready");
    expect(a?.additions).toBe(1);
    expect(b?.state).toBe("ready");
    expect(b?.lines.some((line) => line.kind === "add")).toBe(true);
    expect(notifies).toBeGreaterThan(0);
    expect(diffStoreKey({ reviewId: review.id, path: "a.ts", variant: "basic" })).toContain(
      "review-1",
    );
  });

  it("computes structural variant when contentResolver supplies both sides", async () => {
    const processor = BackgroundReviewProcessor.initialize({
      computer: new DiffComputer(),
      preferStructural: true,
      contentResolver: async ({ side }) => (side === "original" ? "one\ntwo\n" : "one\nthree\n"),
    });
    const review = makeReview([makeFile("c.ts", "@@ -1,2 +1,2 @@\n one\n-two\n+three\n")]);
    await processor.ensureFileProcessed(review, review.files[0], "structural");
    const structural = processor.getComputedDiff(review.id, "c.ts", "structural");
    expect(structural?.state).toBe("ready");
    expect(structural?.variant).toBe("structural");
    expect(structural?.lines.map((l) => l.kind)).toContain("remove");
    expect(structural?.lines.map((l) => l.kind)).toContain("add");
  });

  it("still computes every file when a prefetch is cancelled and re-requested (remounted view)", async () => {
    const processor = BackgroundReviewProcessor.initialize({ computer: new DiffComputer(), concurrency: 1, preferStructural: false });
    const review = makeReview([
      makeFile("a.ts", "@@ -1,1 +1,1 @@\n-old\n+new\n"),
      makeFile("b.ts", "@@ -1,1 +1,2 @@\n context\n+added\n"),
      makeFile("c.ts", "@@ -1,1 +1,1 @@\n-x\n+y\n"),
    ]);
    // First mount: starts a.ts and queues the rest, then unmounts immediately.
    processor.prefetchReview(review, { priority: "high", variants: ["basic"] }).cancel();
    // Remount: the same review is requested again.
    await processor.prefetchReview(review, { priority: "high", variants: ["basic"] }).promise;
    await new Promise((resolve) => setTimeout(resolve, 0));
    for (const path of ["a.ts", "b.ts", "c.ts"]) {
      expect(processor.getComputedDiff(review.id, path, "basic")?.state).toBe("ready");
    }
    expect(processor.areAllDiffsReady(review, "basic")).toBe(true);
  });
});

it("shares unchanged patches and refreshes a ready diff for a same-length edit after the first hunk", async () => {
  const computer = new DiffComputer();
  const runs = vi.spyOn(computer, "computeFileDiff");
  const processor = BackgroundReviewProcessor.initialize({ computer });
  const file = makeFile("a.ts", "@@ -1 +1 @@\n " + "context".repeat(12) + "\n@@ -2 +2 @@\n-old\n+new");
  const review = makeReview([file]);
  await Promise.all([file, { ...file }].map(item => processor.ensureFileProcessed(review, item)));
  await processor.ensureFileProcessed(review, { ...file });
  expect(runs).toHaveBeenCalledTimes(1);
  const edited = makeReview([{ ...file, patch: file.patch!.replace("+2", "+8") }]);
  expect(processor.areAllDiffsReady(edited)).toBe(false);
  const next = await processor.ensureFileProcessed(edited, edited.files[0]);
  expect(next.commentableLines.modified).toEqual([1, 8]);
  await processor.prefetchReview(edited, { variants: ["basic"] }).promise;
  expect(runs).toHaveBeenCalledTimes(2);
});

it("keeps the new patch when a prior structural diff finishes last", async () => {
  let release!: () => void;
  const held = new Promise<void>(resolve => { release = resolve; });
  const old = makeReview([makeFile("a.ts", "@@ -2 +2 @@\n-old\n+new")]);
  const next = makeReview([makeFile("a.ts", "@@ -8 +8 @@\n-old\n+new")]);
  const processor = BackgroundReviewProcessor.initialize({
    computer: new DiffComputer(),
    contentResolver: async ({ review }) => { if (review === old) await held; return undefined; },
  });
  const first = processor.prefetchReview(old, { variants: ["structural"] });
  const second = processor.prefetchReview(next, { variants: ["structural"] });
  const ready = () => processor.getComputedDiff(next.id, "a.ts", "structural")?.commentableLines.modified;
  try {
    await vi.waitFor(() => expect(ready()).toEqual([8]));
  } finally {
    release();
    await Promise.all([first.promise, second.promise]);
  }
  expect(ready()).toEqual([8]);
  expect(processor.getReviewDiffs(next.id)).toHaveLength(1);
});
