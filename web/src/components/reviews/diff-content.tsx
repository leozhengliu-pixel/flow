/**
 * DiffContent — line rows, unchanged-line separators, inline threads and the
 * inline code comment composer for one file of DiffView.
 */
import { ArrowUp, ArrowUpToLine, MessageSquarePlus, Minus, X } from "lucide-react";
import { Fragment, memo, type ReactNode, type UIEvent, useMemo, useState } from "react";

import { ReviewCode } from "@/components/reviews/review-code";
import type { DiffHunk, DiffLine } from "@/lib/diff-computer";
import { pairedWordRanges, type TextRange } from "@/lib/word-diff";
import { useI18n } from "@/i18n/i18n";
import type { ReviewCommentSide } from "@/types/flow";

import { diffCommentAnchor } from "./pull-request-review-model";

/** Where a code comment goes: a line number on the old (LEFT) or new (RIGHT) side of the diff. */
export type DiffCommentTarget = { path: string; line: number; side: ReviewCommentSide };

/** Thread anchors shown under a unified row: an unchanged line carries threads of both sides. */
function unifiedAnchors(line: DiffLine): Array<{ line: number; side: ReviewCommentSide }> {
  if (line.kind === "remove") return line.oldNumber ? [{ line: line.oldNumber, side: "LEFT" }] : [];
  const anchors: Array<{ line: number; side: ReviewCommentSide }> = line.newNumber ? [{ line: line.newNumber, side: "RIGHT" }] : [];
  if (line.kind !== "add" && line.oldNumber) anchors.push({ line: line.oldNumber, side: "LEFT" });
  return anchors;
}

export function DiffHunkHeader({ hunk, hidden }: { hunk: DiffHunk; hidden: number }) {
  const { t } = useI18n();
  const context = hunk.header.replace(/^@@[^@]*@@\s?/, "");
  return (
    <div className={`review-diff-hunk-header${context ? "" : " is-bare"}`} role="presentation">
      <span className="review-diff-hunk-gutter">
        <ArrowUpToLine />
      </span>
      <span className="review-diff-hunk-context" data-i18n-ignore>
        {context}
      </span>
      {hidden > 0 && (
        <span className="review-diff-hunk-hidden">
          <ArrowUpToLine />
          {hidden} {t(hidden === 1 ? "unchanged line" : "unchanged lines")}
        </span>
      )}
    </div>
  );
}

export const DiffLineCell = memo(function DiffLineCell({
  line,
  side,
  path,
  onComment,
  editable,
  dirty,
  onEdit,
  marks,
  part,
  gridRow,
}: {
  line?: DiffLine;
  /** Only the line number (with its comment button) or only the code: a split side keeps its gutter fixed while the code scrolls. */
  part?: "gutter" | "code";
  gridRow?: number;
  side: "old" | "new" | "unified";
  /** Changed-word ranges of this line (see pairedWordRanges). */
  marks?: TextRange[];
  path: string;
  onComment?: (value: DiffCommentTarget) => void;
  editable?: boolean;
  dirty?: boolean;
  onEdit?: (value: { path: string; line: DiffLine; content: string }) => void;
}) {
  const { t } = useI18n();
  const lineNumber = side === "old" ? line?.oldNumber : side === "new" ? line?.newNumber : (line?.newNumber ?? line?.oldNumber);
  // Removed lines and the old column comment on the old (LEFT) side of the diff.
  const anchor = diffCommentAnchor(line, side);
  const canEdit = Boolean(editable && line && side !== "old" && line.kind !== "remove");

  return (
    <div
      className={`review-diff-cell is-${line?.kind ?? "empty"}${dirty ? " is-dirty" : ""}${part ? ` review-diff-part is-${part}` : ""}`}
      data-line-old={line?.oldNumber}
      data-line-new={line?.newNumber}
      data-side={part ? side : undefined}
      style={gridRow ? { gridRow, gridColumn: part === "gutter" ? (side === "old" ? 1 : 3) : undefined } : undefined}
    >
      {part === "code" ? null : <span className="review-diff-number">
        {side === "unified" && line?.kind === "remove" ? <Minus className="review-diff-removed-mark" aria-label={`${t("Removed line")} ${line.oldNumber ?? ""}`} /> : (lineNumber ?? "")}
        {anchor && onComment ? (
          <button
            aria-label={`${t(anchor.side === "LEFT" ? "Comment on removed line" : "Comment on line")} ${anchor.line}`}
            className="review-diff-comment-button"
            onClick={() => onComment({ path, ...anchor })}
            type="button"
          >
            <MessageSquarePlus />
          </button>
        ) : null}
      </span>}
      {part === "gutter" ? null : canEdit && line ? (
        <code
          className="review-diff-editable"
          contentEditable
          suppressContentEditableWarning
          spellCheck={false}
          aria-label={t("Edit diff line")}
          onBlur={(event) => {
            const next = event.currentTarget.textContent ?? "";
            if (next !== line.content) onEdit?.({ path, line, content: next });
          }}
          onKeyDown={(event) => {
            if (event.key === "Enter") {
              event.preventDefault();
              (event.currentTarget as HTMLElement).blur();
            }
          }}
        >
          {line.content}
        </code>
      ) : (
        <ReviewCode content={line?.content ?? ""} path={path} marks={marks} />
      )}
    </div>
  );
});

/** Inline code comment composer card shown under the commented line. */
export function DiffInlineComposer({
  line,
  side = "RIGHT",
  inputRef,
  readDraft,
  onBodyChange,
  busy,
  onCancel,
  onSubmit,
}: {
  line: number;
  side?: ReviewCommentSide;
  inputRef: React.RefCallback<HTMLTextAreaElement>;
  readDraft: () => string;
  onBodyChange: (value: string) => void;
  busy: boolean;
  onCancel: () => void;
  onSubmit: (body: string) => void;
}) {
  const { t } = useI18n();
  const [body, setBody] = useState(readDraft);
  return (
    <form
      className="review-inline-comment"
      onSubmit={(event) => {
        event.preventDefault();
        onSubmit(body);
      }}
    >
      <textarea
        ref={inputRef}
        aria-label={t("Inline comment")}
        aria-description={`${t(side === "LEFT" ? "Comment on removed line" : "Comment on line")} ${line}`}
        value={body}
        onChange={(event) => {
          onBodyChange(event.target.value);
          setBody(event.target.value);
        }}
        onKeyDown={(event) => {
          if (event.key === "Escape") onCancel();
          if (event.key === "Enter" && (event.metaKey || event.ctrlKey)) {
            event.preventDefault();
            onSubmit(body);
          }
        }}
        placeholder={t("Leave a code comment...")}
      />
      <button type="button" className="review-ghost-button review-inline-comment-close" aria-label={t("Cancel")} onClick={onCancel}>
        <X />
      </button>
      <footer>
        <button type="submit" className="review-round-button" aria-label={t("Comment")} disabled={busy || !body.trim()}>
          <ArrowUp />
        </button>
      </footer>
    </form>
  );
}

function hiddenBefore(hunks: DiffHunk[], index: number) {
  const hunk = hunks[index];
  if (index === 0) return Math.max(0, hunk.newStart - 1);
  const previous = hunks[index - 1];
  return Math.max(0, hunk.newStart - (previous.newStart + previous.newCount));
}

export const DiffContentRows = memo(function DiffContentRows({
  path,
  mode,
  layoutBlocks = false,
  lines,
  splitRows,
  hunks,
  onComment,
  editable,
  dirtyLines,
  onEdit,
  renderAfterLine,
}: {
  path: string;
  mode: "split" | "unified";
  layoutBlocks?: boolean;
  lines: DiffLine[];
  splitRows: Array<{ left?: DiffLine; right?: DiffLine }>;
  hunks?: DiffHunk[];
  onComment?: (value: DiffCommentTarget) => void;
  editable?: boolean;
  dirtyLines?: Set<string>;
  onEdit?: (value: { path: string; line: DiffLine; content: string }) => void;
  /** Threads and the inline composer, rendered under the row for a line number on one side of the diff. */
  renderAfterLine?: (line: number, side: ReviewCommentSide) => ReactNode;
}) {
  // Changed words inside paired removed/added lines, keyed by line object.
  const wordMarks = useMemo(() => {
    const result = new Map<DiffLine, TextRange[]>();
    const source = hunks?.length ? hunks.flatMap((hunk) => hunk.lines) : lines;
    for (const [index, ranges] of pairedWordRanges(source, (i) => source[i].content)) result.set(source[index], ranges);
    return result;
  }, [hunks, lines]);
  const dirtyKey = (line?: DiffLine) => (line ? `${path}:${line.newNumber ?? line.oldNumber}:${line.kind}` : "");
  const render = (anchors: Array<{ line: number; side: ReviewCommentSide }>) => {
    if (!renderAfterLine) return null;
    const content = anchors.map((anchor) => ({ key: `${anchor.side}:${anchor.line}`, node: renderAfterLine(anchor.line, anchor.side) })).filter((item) => item.node);
    return content.length ? content.map((item) => <Fragment key={item.key}>{item.node}</Fragment>) : null;
  };
  const after = (line?: DiffLine) => {
    const content = line ? render(unifiedAnchors(line)) : null;
    return content ? <div className="review-diff-annotation">{content}</div> : null;
  };
  // Split rows: old-side threads sit under the old column, new-side ones under the new column.
  const afterSplit = (row: { left?: DiffLine; right?: DiffLine }) => {
    const leftAnchor = diffCommentAnchor(row.left, "old");
    const rightAnchor = diffCommentAnchor(row.right, "new");
    const left = leftAnchor ? render([leftAnchor]) : null;
    const right = rightAnchor ? render([rightAnchor]) : null;
    if (!left && !right) return null;
    return (
      <div className="review-diff-annotation is-split">
        <div className="review-diff-annotation-side" data-side="LEFT">
          {left}
        </div>
        <div className="review-diff-annotation-side" data-side="RIGHT">
          {right}
        </div>
      </div>
    );
  };
  // Keep block boundaries stable when a composer opens. Only plain runs have
  // a fixed height. A thread or composer needs the browser's full layout.
  const unifiedRows = (rows: DiffLine[]) => {
    const blocks: ReactNode[] = [];
    const blockSize = 128;
    for (let start = 0; start < rows.length; start += blockSize) {
      let annotated = false;
      const cells = rows.slice(start, start + blockSize).map((line, index) => {
        const annotation = after(line);
        if (annotation) annotated = true;
        return (
          <Fragment key={`${line.oldNumber ?? ""}-${line.newNumber ?? ""}-${index}`}>
            <div className="review-diff-row">
              <DiffLineCell line={line} side="unified" path={path} onComment={onComment} editable={editable} dirty={dirtyLines?.has(dirtyKey(line))} onEdit={onEdit} marks={wordMarks.get(line)} />
            </div>
            {annotation}
          </Fragment>
        );
      });
      if (!layoutBlocks || annotated) {
        blocks.push(...cells);
        continue;
      }
      blocks.push(
        <div key={start} className="review-diff-block" style={{ containIntrinsicBlockSize: `${cells.length}lh` }}>
          {cells}
        </div>,
      );
    }
    return blocks;
  };
  // Split: per run of rows, a grid of fixed gutters and two code columns that each scroll sideways on their own
  // (the rows share the grid's tracks, so a row stays as tall as its taller side). Threads break a run.
  const splitSegment = (rows: Array<{ left?: DiffLine; right?: DiffLine }>, key: string) => (
    <div className={layoutBlocks ? "review-diff-split review-diff-block" : "review-diff-split"} key={key}
      style={layoutBlocks ? { containIntrinsicBlockSize: `${rows.length}lh` } : undefined}>
      {rows.map((row, index) => (
        <Fragment key={`gutter-${index}`}>
          <DiffLineCell part="gutter" line={row.left} side="old" path={path} onComment={onComment} gridRow={index + 1} />
          <DiffLineCell part="gutter" line={row.right} side="new" path={path} onComment={onComment} dirty={dirtyLines?.has(dirtyKey(row.right))} gridRow={index + 1} />
        </Fragment>
      ))}
      {(["old", "new"] as const).map((side) => (
        <div key={side} className="review-diff-split-code" data-side={side} style={{ gridColumn: side === "old" ? 2 : 4, gridRow: `1 / span ${rows.length}` }}>
          {rows.map((row, index) => {
            const line = side === "old" ? row.left : row.right;
            return (
              <DiffLineCell
                key={index}
                part="code"
                line={line}
                side={side}
                path={path}
                editable={side === "new" ? editable : undefined}
                dirty={side === "new" ? dirtyLines?.has(dirtyKey(line)) : undefined}
                onEdit={side === "new" ? onEdit : undefined}
                marks={line ? wordMarks.get(line) : undefined}
                gridRow={index + 1}
              />
            );
          })}
        </div>
      ))}
    </div>
  );
  const splitRowsFor = (rows: Array<{ left?: DiffLine; right?: DiffLine }>) => {
    const output: ReactNode[] = [];
    let run: Array<{ left?: DiffLine; right?: DiffLine }> = [];
    const flush = (key: string) => {
      if (run.length) output.push(splitSegment(run, key));
      run = [];
    };
    rows.forEach((row, index) => {
      run.push(row);
      const annotation = afterSplit(row);
      if (annotation) {
        flush(`rows-${index}`);
        output.push(<Fragment key={`annotation-${index}`}>{annotation}</Fragment>);
      }
    });
    flush("rows-end");
    return output;
  };
  // The code columns of one file scroll together (a thread or hunk header splits the grid into runs).
  const syncScroll = (event: UIEvent<HTMLDivElement>) => {
    const source = event.target as HTMLElement;
    if (!source.classList?.contains("review-diff-split-code")) return;
    for (const other of event.currentTarget.querySelectorAll<HTMLElement>(`.review-diff-split-code[data-side="${source.dataset.side}"]`)) {
      if (other !== source && other.scrollLeft !== source.scrollLeft) other.scrollLeft = source.scrollLeft;
    }
  };
  const pair = (rows: DiffLine[]) => {
    const output: Array<{ left?: DiffLine; right?: DiffLine }> = [];
    let removed: DiffLine[] = [];
    let added: DiffLine[] = [];
    const flush = () => {
      for (let i = 0; i < Math.max(removed.length, added.length); i += 1) output.push({ left: removed[i], right: added[i] });
      removed = [];
      added = [];
    };
    for (const line of rows) {
      if (line.kind === "remove") removed.push(line);
      else if (line.kind === "add") added.push(line);
      else {
        flush();
        output.push({ left: line, right: line });
      }
    }
    flush();
    return output;
  };

  return (
    <div className={`review-diff-table is-${mode}`} onScrollCapture={mode === "split" ? syncScroll : undefined}>
      {hunks?.length
        ? hunks.map((hunk, index) => (
            <div key={`${hunk.header}-${index}`} className="review-diff-hunk">
              {(hiddenBefore(hunks, index) > 0 || hunk.header.replace(/^@@[^@]*@@\s?/, "")) && <DiffHunkHeader hunk={hunk} hidden={hiddenBefore(hunks, index)} />}
              {mode === "split" ? splitRowsFor(pair(hunk.lines)) : unifiedRows(hunk.lines)}
            </div>
          ))
        : mode === "split"
          ? splitRowsFor(splitRows)
          : unifiedRows(lines)}
    </div>
  );
});
