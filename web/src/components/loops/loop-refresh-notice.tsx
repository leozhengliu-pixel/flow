import { useI18n } from "@/i18n/i18n";

export function LoopRefreshNotice({ retry, retrying }: { retry: () => void; retrying: boolean }) {
  const { t } = useI18n();
  return <p className="loops-run-list-notice" role="status">{t("Connection lost. Retrying…")} <button type="button" className="loops-ghost-button is-small" disabled={retrying} onClick={retry}>{t("Retry")}</button></p>;
}
