import { WindowedRows, type WindowedRowsProps } from "@/components/ui/windowed-rows";

export function SettingsRows<T>(props: WindowedRowsProps<T>) {
  return <WindowedRows {...props} className="settings-rows" windowClassName="settings-member-window" scrollParent=".settings-main" />;
}
