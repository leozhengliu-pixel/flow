import { useWindowedRows } from '@/hooks/use-windowed-rows'
import { Children, cloneElement, isValidElement, useState, type HTMLAttributes, type ReactElement, type ReactNode, type SyntheticEvent } from "react";
import { Virtuoso, type ListProps } from "react-virtuoso";

type WindowProps = { indexed?: boolean; items: string[]; height: number; renderRow: (index: number) => ReactNode; fillViewport?: boolean; target?: string; printing?: boolean };

export type WindowedRowsProps<T> = {
  items: T[]; itemKey: (item: T) => string; height: number; children: (item: T, index: number) => ReactNode; fillViewport?: boolean; target?: string;
};

export function WindowedRows<T>({ items, itemKey, height, children, fillViewport, target, indexed, minimum = 81, printing, scrollParent, className, windowClassName }: WindowedRowsProps<T> & {
  indexed?: boolean; minimum?: number; scrollParent: string; printing?: boolean; className?: string; windowClassName?: string;
}) {
  const { windowed, focus } = useWindowedRows(items.length >= minimum);
  return <div className={className} style={{ display: "contents" }} {...focus}>{windowed
    ? <RowWindow indexed={indexed} printing={printing} scrollParent={scrollParent} windowClassName={windowClassName} items={items.map(itemKey)} height={height} renderRow={i => children(items[i], i)} fillViewport={fillViewport} target={target} />
    : items.map(children)}</div>;
}

// Keep the row owning focus or a portalled menu mounted under the same key.
// Include its neighbours and the two ends so Tab can cross the window boundary.
function RowList({ context, children, style, ...props }: ListProps & { context: WindowProps }) {
  const { items, height, renderRow } = context;
  const [anchor, setAnchor] = useState<string>();
  const remember = (event: SyntheticEvent) => {
    const row = (event.target as Element).closest<HTMLElement>("[data-index]");
    if (row) setAnchor(items[Number(row.dataset.index)]);
  };
  const rows = new Map<number, ReactElement<HTMLAttributes<HTMLDivElement>>>();
  Children.forEach(children, child => {
    if (isValidElement<HTMLAttributes<HTMLDivElement> & { "data-index": number }>(child)) rows.set(child.props["data-index"], child);
  });
  const index = anchor ? items.indexOf(anchor) : -1;
  const retained = [0, items.length - 1, index - 1, index, index + 1, context.target ? items.indexOf(context.target) : -1];
  for (const i of context.printing ? items.keys() : retained) {
    const item = items[i];
    if (!item || rows.has(i)) continue;
    rows.set(i, (
      <div data-index={i} key={item} style={{ position: "absolute", top: i * height, width: "100%" }}>
        {renderRow(i)}
      </div>
    ));
  }
  return (
    <div {...props} role={context.indexed ? "list" : undefined} style={{ ...style, position: "relative" }} onFocusCapture={remember} onPointerDownCapture={remember} onContextMenuCapture={remember}>
      {[...rows].sort(([a], [b]) => a - b).map(([i, row]) => context.indexed
        ? cloneElement(row, { role: "listitem", "aria-posinset": i + 1, "aria-setsize": items.length })
        : row)}
    </div>
  );
}

const rowComponents = { List: RowList };

function RowWindow(props: WindowProps & { scrollParent: string; windowClassName?: string }) {
  const [parent, setParent] = useState<HTMLElement | null>(null);
  return (
    <div className={props.windowClassName} style={{ height: props.items.length * props.height }}
      ref={node => { if (node) setParent(node.closest<HTMLElement>(props.scrollParent)); }}>
      {parent && (
        <Virtuoso
          customScrollParent={parent}
          data={props.items}
          context={props}
          components={rowComponents}
          initialItemCount={props.fillViewport ? Math.ceil(window.innerHeight / props.height) : undefined}
          fixedItemHeight={props.height}
          increaseViewportBy={200}
          computeItemKey={(_, key) => key}
          itemContent={props.renderRow}
        />
      )}
    </div>
  );
}
