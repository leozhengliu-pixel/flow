import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { useLatestRef } from "@/hooks/use-latest-ref";
import { AlertTriangle, ArrowDown, ArrowUp, Ban, CheckCircle2, ChevronDown, CircleAlert, CircleStop, Info, Link2, MoreHorizontal, Paperclip, Pencil, Play, Search, Settings2, SkipForward, ThumbsDown, ThumbsUp, Unplug, XCircle } from "lucide-react";
import {
  DropdownMenu,
  DropdownMenuCheckboxItem,
  DropdownMenuContent,
  DropdownMenuLabel,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import { DisplayIcon, FilterIcon } from "@/components/ui/view-action-icons";
import { AgentWorkGroup } from "@/components/agent/agent-work-group";
import { AgentAnswerText } from "@/components/agent/agent-answer";
import { AGENT_ATTACHMENT_ACCEPT, agentFileAttachment, attachAgentFiles, pastedAgentFiles } from "@/components/agent/agent-attachments";
import { AgentStopIcon } from "@/components/agent/agent-icons";
import { AgentAddMenu } from "@/components/agent/agent-add-menu";
import { skillIdsInText, skillToken } from "@/components/agent/agent-skill-menu";
import { AttachmentRemoveButton } from "@/components/ui/attachment-remove-button";
import { toast } from "@/lib/toast";
import { cancelLoopRun, getLoopRun, getLoopVersion, listLoopRuns, rateLoopRun, replyToLoopRun, runLoopNow } from "@/lib/api";
import { LOOP_RUN_ACTIVITY_EVENT, type LoopRunActivity } from "@/lib/loop-run-activity";
import { UserAvatar } from "@/components/ui/user-avatar";
import { editLoopPath, loopPath, loopRunPath, loopsPath, newAgentSkillPath } from "@/lib/app-routes";
import { useI18n } from "@/i18n/i18n";
import type { BootstrapData, LoopRun, LoopRunReply, LoopRunStatus, LoopVersion } from "@/types/flow";
import { copyText, loopUrl, runParts, useLoopRecord } from "./loop-data";
import { LoopBreadcrumb } from "./loop-breadcrumb";
import { LoopActionsMenu } from "./loop-actions";
import { usePhoneLayout } from "@/hooks/use-phone-layout";
import { LoopInstructionsEditor } from "./loop-instructions-editor";
import { dayLabel, runDuration } from "./loop-model";
import { describeRunFailure, runEmptyState, runSkipNote, runTriggerText } from "./loop-run-labels";
import { FallbackExplanation, LoopContractSummary } from "./loop-output-contract";
import { CONTRACT_FALLBACK_NOTICE } from "./loop-output-contract-model";
import { AgentErrorDetail, ErrorDetails } from "@/components/agent/agent-error-detail";
import { GridLoader } from '@/components/ui/grid-loader'
import { REASON_LABELS, RUN_STATUSES, STATUS_LABELS } from './loop-run-status'
import { useBackoffRetry } from './loop-poll'

const POLL_MS = 1500;
/** Loop runs never wait for approvals in the transcript. */
const ignoreApproval = () => undefined;

function RunStatusIcon({ status }: { status: LoopRunStatus }) {
  const { t } = useI18n();
  const label = t(STATUS_LABELS[status] ?? "Completed");
  if (status === "running") return <GridLoader variant="agent" label={label} className="loops-run-status is-running" size={14} />;
  if (status === "failed") return <AlertTriangle aria-label={label} className="loops-run-status is-failed" size={14} />;
  if (status === "needs_review") return <CircleAlert aria-label={label} className="loops-run-status is-review" size={14} />;
  if (status === "cancelled") return <Ban aria-label={label} className="loops-run-status is-stopped" size={14} />;
  if (status === "interrupted") return <Unplug aria-label={label} className="loops-run-status is-stopped" size={14} />;
  return <CheckCircle2 aria-label={label} className="loops-run-status is-completed" size={14} />;
}

/** The translated explanation under a failure reason, with the server's raw text under "Details". */
function RunFailureDetail({ run }: { run: LoopRun | LoopRunReply }) {
  const { locale, t } = useI18n();
  const { message, items, detail } = describeRunFailure(run, t, locale);
  return (
    <>
      {message && <p data-i18n-ignore>{message}</p>}
      {items && items.length > 0 && (
        <ul className="loops-run-error-items" data-i18n-ignore>
          {items.map((item, index) => (
            <li key={index}>{item}</li>
          ))}
        </ul>
      )}
      {detail && <ErrorDetails className="loops-run-error-details" detail={detail} />}
    </>
  );
}

/** Where a finished run's (or reply's) answer would be when the agent wrote none. */
function RunEmptyState({ run, hasWork }: { run: { status: string; output?: string; summary?: LoopRun["summary"] }; hasWork: boolean }) {
  const { t } = useI18n();
  const empty = runEmptyState(run, hasWork, t);
  return empty ? <p className="loops-run-empty-reply" data-i18n-ignore>{empty}</p> : null;
}

/** Why a finished run did not simply complete: needs review, failed, cancelled or interrupted. */
function RunOutcome({ data, run }: { data: BootstrapData; run: LoopRun }) {
  const { t } = useI18n();
  const skip = runSkipNote(run, t);
  if (skip)
    return (
      <div className="loops-run-error is-stopped" role="status">
        <SkipForward size={16} />
        <div>
          <strong>{skip.label}</strong>
          {skip.reason && <p data-i18n-ignore>{skip.reason}</p>}
        </div>
      </div>
    );
  if (run.status === "completed" || run.status === "running") return null;
  const reason = run.failureReason ? t(REASON_LABELS[run.failureReason] ?? run.failureReason) : undefined;
  if (run.status === "needs_review")
    return (
      <div className="loops-run-error is-review" role="alert">
        <CircleAlert size={16} />
        <div>
          <strong>{t("Needs review")}</strong>
          {reason && <p className="loops-run-error-reason">{reason}</p>}
          <RunFailureDetail run={run} />
        </div>
      </div>
    );
  if (run.status === "cancelled") {
    const by = run.cancelledBy ? data.users.find((user) => user.id === run.cancelledBy) : undefined;
    return (
      <div className="loops-run-error is-stopped" role="status">
        <Ban size={16} />
        <div>
          <strong>{t("Run cancelled")}</strong>
          {by && <p>{t("Cancelled by {name}").replace("{name}", () => by.displayName || by.name)}</p>}
        </div>
      </div>
    );
  }
  if (run.status === "interrupted")
    return (
      <div className="loops-run-error is-stopped" role="status">
        <Unplug size={16} />
        <div>
          <strong>{t("Run interrupted")}</strong>
          <p>{t("The server stopped while this run was working. Run the loop again to finish the work.")}</p>
        </div>
      </div>
    );
  return (
    <div className="loops-run-error" role="alert">
      <XCircle size={16} />
      <div>
        <strong>{t("Loop couldn't run")}</strong>
        {reason && run.failureReason !== "error" && <p className="loops-run-error-reason">{reason}</p>}
        <RunFailureDetail run={run} />
      </div>
    </div>
  );
}

/** Run history: runs on the left, the selected run's live transcript on the right. */
export function LoopRunPage({
  data,
  loopId,
  runId,
  onOpenSidebar,
  onNavigate,
}: {
  data: BootstrapData;
  loopId: string;
  runId?: string;
  onOpenSidebar: () => void;
  onNavigate: (path: string) => void;
}) {
  const { t } = useI18n();
  const workspace = data.workspace.urlKey;
  const phone = usePhoneLayout();
  const { loop, setLoop, missing } = useLoopRecord(data, loopId);
  const [runs, setRuns] = useState<LoopRun[]>();
  const [selected, setSelected] = useState<LoopRun>();
  const [query, setQuery] = useState("");
  const [statusFilters, setStatusFilters] = useState<LoopRunStatus[]>([]);
  const [cancelling, setCancelling] = useState(false);
  const [triggerFilters, setTriggerFilters] = useState<LoopRun["trigger"][]>([]);
  const [showDuration, setShowDuration] = useState(true);
  const [runBusy, setRunBusy] = useState(false);
  const [instructionsOpen, setInstructionsOpen] = useState(false);
  // Consecutive failed list loads (an API restart answers 502): retried with backoff until one succeeds.
  const [listFailures, setListFailures] = useState(0);

  const loadRuns = useCallback(async () => {
    try {
      const items = await listLoopRuns(loopId);
      setRuns(Array.isArray(items) ? items : []);
      setListFailures(0);
    } catch {
      // Keep the runs already loaded; the list just shows a transient notice.
      setRuns((current) => current ?? []);
      setListFailures((count) => count + 1);
    }
  }, [loopId]);
  useEffect(() => {
    // loadRuns() sets state; start it from a microtask so the effect itself never sets state.
    queueMicrotask(() => { void loadRuns(); });
  }, [loadRuns]);
  const retryRuns = useCallback(() => void loadRuns(), [loadRuns]);
  useBackoffRetry(listFailures, retryRuns);

  const activeId = runId ?? runs?.[0]?.id;
  const runsRef = useLatestRef(runs);
  // Consecutive failed loads of the selected run; a retry re-runs the load below after a backoff.
  const [selectFailures, setSelectFailures] = useState(0);
  const [selectAttempt, setSelectAttempt] = useState(0);
  const retrySelected = useCallback(() => setSelectAttempt((count) => count + 1), []);
  useBackoffRetry(selectFailures, retrySelected);
  const [seenActiveId, setSeenActiveId] = useState(activeId);
  if (seenActiveId !== activeId) {
    setSeenActiveId(activeId);
    if (!activeId) setSelected(undefined);
  }
  useEffect(() => {
    if (!activeId) return;
    let active = true;
    const fromList = runsRef.current?.find((item) => item.id === activeId);
    if (fromList) setSelected((current) => (current?.id === activeId ? current : fromList));
    getLoopRun(loopId, activeId)
      .then((run) => {
        if (!active) return;
        setSelected(run);
        setSelectFailures(0);
      })
      .catch(() => active && setSelectFailures((count) => count + 1));
    return () => {
      active = false;
    };
    // Runs refresh on their own poll; only re-fetch when the selection changes (or a failed load is retried).
  }, [activeId, loopId, runsRef, selectAttempt]);

  // The instructions a run ran are its version's: a run of an older version
  // loads that version's definition (null when it is no longer stored).
  const [versionDefinitions, setVersionDefinitions] = useState<Record<string, LoopVersion["definition"] | null>>({});
  const runVersionId = selected?.versionId && loop && selected.versionId !== loop.versionId ? selected.versionId : undefined;
  useEffect(() => {
    if (!runVersionId || runVersionId in versionDefinitions) return;
    let active = true;
    getLoopVersion(loopId, runVersionId)
      .then((version) => active && setVersionDefinitions((current) => ({ ...current, [runVersionId]: version.definition })))
      .catch(() => active && setVersionDefinitions((current) => ({ ...current, [runVersionId]: null })));
    return () => {
      active = false;
    };
  }, [loopId, runVersionId, versionDefinitions]);
  const runDefinition = runVersionId ? versionDefinitions[runVersionId] : undefined;

  // Poll the selected run and the list while anything is still running (a run, or the agent answering a reply).
  const replying = Boolean(selected?.replies?.some((reply) => reply.status === "running"));
  const running = selected?.status === "running" || replying || Boolean(runs?.some((item) => item.status === "running"));
  const listFailuresRef = useLatestRef(listFailures);
  const refreshSelected = useCallback(() => {
    if (!activeId) return;
    void getLoopRun(loopId, activeId)
      .then((run) => {
        setSelected(run);
        setRuns((current) => current?.map((item) => (item.id === run.id ? run : item)));
      })
      .catch(() => undefined);
  }, [activeId, loopId]);
  useEffect(() => {
    if (!running) return;
    const timer = window.setInterval(() => {
      // While the list is failing, the backoff retry drives the requests instead of this fixed-rate poll.
      if (listFailuresRef.current > 0) return;
      refreshSelected();
      void loadRuns();
    }, POLL_MS);
    return () => window.clearInterval(timer);
  }, [listFailuresRef, loadRuns, refreshSelected, running]);
  // Realtime run signals refresh at once instead of waiting for the next poll.
  useEffect(() => {
    const onActivity = (event: Event) => {
      const detail = (event as CustomEvent<LoopRunActivity>).detail;
      if (detail?.loopId && detail.loopId !== loopId) return;
      if (!detail?.runId || detail.runId === activeId) refreshSelected();
      if (detail?.type !== "loop_run.progress" || !runsRef.current?.some((item) => item.id === detail.runId)) void loadRuns();
    };
    window.addEventListener(LOOP_RUN_ACTIVITY_EVENT, onActivity);
    return () => window.removeEventListener(LOOP_RUN_ACTIVITY_EVENT, onActivity);
  }, [activeId, loadRuns, loopId, refreshSelected, runsRef]);

  const filtered = useMemo(() => {
    const needle = query.trim().toLowerCase();
    return (runs ?? []).filter((run) => {
      if (statusFilters.length && !statusFilters.includes(run.status)) return false;
      if (triggerFilters.length && !triggerFilters.includes(run.trigger)) return false;
      if (needle && !`${runTriggerText(run, t)} ${run.triggerLabel ?? ""} ${run.entityIdentifier ?? ""} ${run.output ?? ""} ${run.error ?? ""}`.toLowerCase().includes(needle)) return false;
      return true;
    });
  }, [query, runs, statusFilters, t, triggerFilters]);

  // The reference app's ↓/↑: the next (older) and previous (newer) run in the visible list.
  const position = filtered.findIndex((run) => run.id === activeId);
  const nextRun = position >= 0 ? filtered[position + 1] : undefined;
  const previousRun = position > 0 ? filtered[position - 1] : undefined;
  const goToRun = useCallback((run: LoopRun | undefined) => run && onNavigate(loopRunPath(workspace, loop ?? loopId, run.id)), [loop, loopId, onNavigate, workspace]);
  useEffect(() => {
    const onKey = (event: KeyboardEvent) => {
      if (event.metaKey || event.ctrlKey || event.altKey) return;
      const target = event.target as HTMLElement | null;
      if (target?.closest("input, textarea, select, [contenteditable='true'], [role='menu'], [role='dialog']")) return;
      const key = event.key.toLowerCase();
      if (key === "j" && nextRun) {
        event.preventDefault();
        goToRun(nextRun);
      } else if (key === "k" && previousRun) {
        event.preventDefault();
        goToRun(previousRun);
      }
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [goToRun, nextRun, previousRun]);

  // A new reply scrolls the conversation to its end, like a chat.
  const scroller = useRef<HTMLDivElement>(null);
  const replyCount = selected?.replies?.length ?? 0;
  useEffect(() => {
    if (!replyCount || !scroller.current) return;
    scroller.current.scrollTop = scroller.current.scrollHeight;
  }, [replyCount]);

  const applyRun = (run: LoopRun) => {
    setSelected((current) => (current?.id === run.id ? run : current));
    setRuns((current) => current?.map((item) => (item.id === run.id ? run : item)));
  };

  if (missing)
    return (
      <main className="main-panel loops-page" aria-label={t("Loop not found")}>
        <div className="loops-not-found">
          <h2>{t("Loop not found")}</h2>
          <button className="loops-primary-button" onClick={() => onNavigate(loopsPath(workspace))}>
            {t("Back to loops")}
          </button>
        </div>
      </main>
    );
  const toggle = <T,>(list: T[], value: T) => (list.includes(value) ? list.filter((item) => item !== value) : [...list, value]);
  const feedback = selected?.viewerRating ?? undefined;
  const rate = async (value: "up" | "down") => {
    if (!selected) return;
    const previous = selected;
    const next = feedback === value ? null : value;
    const apply = applyRun;
    apply({ ...selected, viewerRating: next });
    try {
      apply(await rateLoopRun(loopId, selected.id, next));
    } catch (reason) {
      apply(previous);
      toast.error(reason instanceof Error ? reason.message : t("Could not save feedback"));
    }
  };
  const cancel = async () => {
    if (!selected || cancelling) return;
    setCancelling(true);
    try {
      applyRun(await cancelLoopRun(loopId, selected.id));
    } catch (reason) {
      toast.error(reason instanceof Error ? reason.message : t("Could not cancel the run"));
    } finally {
      setCancelling(false);
    }
  };
  const parts = selected ? runParts(selected) : [];
  const started = selected ? new Date(selected.startedAt) : undefined;
  // "Ran version N" opens the published versions with that version selected.
  const versionsHref = `${loopPath(workspace, loop ?? loopId)}?versions=1${selected?.versionId ? `&version=${encodeURIComponent(selected.versionId)}` : ""}`;
  const runNow = async () => {
    if (!loop || !loop.enabled || runBusy) return;
    setRunBusy(true);
    try {
      const run = await runLoopNow(loop.id);
      onNavigate(loopRunPath(workspace, loop, run.id));
    } catch (error) {
      toast.error(error instanceof Error ? error.message : t("Could not start the loop"));
    } finally {
      setRunBusy(false);
    }
  };
  return (
    <main className="main-panel loops-run-page" aria-label={t("Run history")}>
      <header className="loops-editor-topbar">
        <button className="loops-mobile-menu" aria-label={t("Open sidebar")} data-sidebar-trigger onClick={onOpenSidebar}>
          <Settings2 />
        </button>
        <LoopBreadcrumb data={data} loop={loop} loopId={loopId} onNavigate={onNavigate} actions={!phone && loop ? <LoopActionsMenu
          align="start"
          data={data}
          loop={loop}
          onNavigate={onNavigate}
          onRun={() => void runNow()}
          onChanged={setLoop}
          onDeleted={() => onNavigate(loopsPath(workspace))}
          trigger={<button className="loops-icon-button is-plain" aria-label={t("Loop actions")} type="button"><MoreHorizontal size={16}/></button>}
        /> : undefined} />
        {loop && (
          <div className="loops-topbar-actions">
            <button className="loops-icon-button is-plain" aria-label={t("Copy link")} title={t("Copy link")} onClick={() => void copyText(loopUrl(workspace, loop), t("Link copied"))}>
              <Link2 size={14} />
            </button>
            <div className="loops-run-nav" role="group" aria-label={t("Runs")}>
              <button type="button" aria-label={t("Go to next run")} title={t(nextRun ? "Go to next run" : "No next run")} disabled={!nextRun} onClick={() => goToRun(nextRun)}>
                <ArrowDown size={14} />
              </button>
              <button type="button" aria-label={t("Go to previous run")} title={t(previousRun ? "Go to previous run" : "No previous run")} disabled={!previousRun} onClick={() => goToRun(previousRun)}>
                <ArrowUp size={14} />
              </button>
            </div>
          </div>
        )}
      </header>
      <nav className="loops-run-tabs" aria-label={t("Loop views")}>
        <a
          href={loopPath(workspace, loop ?? loopId)}
          onClick={(event) => {
            if (event.metaKey || event.ctrlKey || event.altKey || event.button !== 0) return;
            event.preventDefault();
            onNavigate(loopPath(workspace, loop ?? loopId));
          }}
        ><span>{t("Overview")}</span></a>
        <a
          href={loopRunPath(workspace, loop ?? loopId)}
          className="is-active"
          aria-current="page"
          onClick={(event) => {
            if (event.metaKey || event.ctrlKey || event.altKey || event.button !== 0) return;
            event.preventDefault();
          }}
        ><span>{t("Run history")}</span></a>
        <span />
        <button className="loops-primary-button loops-run-now" type="button" aria-label={!loop?.enabled ? t("This Loop is disabled") : undefined} disabled={!loop?.enabled || runBusy} onClick={() => void runNow()}>{!phone && <Play size={14} aria-hidden="true" />}{phone && !loop?.enabled ? t("This Loop is disabled") : t("Run now")}</button>
      </nav>
      <div className="loops-run-layout">
        <aside className="loops-run-list" aria-label={t("Runs")}>
          <div className="loops-run-list-toolbar">
            <label className="loops-search">
              <Search size={16} />
              <input aria-label={t("Search runs…")} placeholder={t("Search runs by issue ID or title…")} value={query} onChange={(event) => setQuery(event.target.value)} />
            </label>
            <DropdownMenu>
              <DropdownMenuTrigger className={`loops-icon-button${statusFilters.length || triggerFilters.length ? " is-open" : ""}`} aria-label={t("Filter")}>
                <FilterIcon />
              </DropdownMenuTrigger>
              <DropdownMenuContent align="end" className="loops-menu">
                <DropdownMenuLabel>{t("Status")}</DropdownMenuLabel>
                {RUN_STATUSES.map((item) => (
                  <DropdownMenuCheckboxItem key={item} checked={statusFilters.includes(item)} onSelect={(event) => event.preventDefault()} onCheckedChange={() => setStatusFilters((current) => toggle(current, item))}>
                    {t(STATUS_LABELS[item])}
                  </DropdownMenuCheckboxItem>
                ))}
                <DropdownMenuSeparator />
                <DropdownMenuLabel>{t("Trigger")}</DropdownMenuLabel>
                {(["manual", "schedule", "event"] as const).map((item) => (
                  <DropdownMenuCheckboxItem key={item} checked={triggerFilters.includes(item)} onSelect={(event) => event.preventDefault()} onCheckedChange={() => setTriggerFilters((current) => toggle(current, item))}>
                    {t(item === "manual" ? "Manual run" : item === "schedule" ? "Scheduled run" : "Triggered run")}
                  </DropdownMenuCheckboxItem>
                ))}
              </DropdownMenuContent>
            </DropdownMenu>
            <DropdownMenu>
              <DropdownMenuTrigger className="loops-icon-button" aria-label={t("Display options")}>
                <DisplayIcon />
              </DropdownMenuTrigger>
              <DropdownMenuContent align="end" className="loops-menu">
                <DropdownMenuCheckboxItem checked={showDuration} onSelect={(event) => event.preventDefault()} onCheckedChange={(checked) => setShowDuration(checked === true)}>
                  {t("Duration")}
                </DropdownMenuCheckboxItem>
              </DropdownMenuContent>
            </DropdownMenu>
          </div>
          {runs === undefined ? (
            <div className="loops-run-list-loading" aria-live="polite" aria-label={t("Loading runs…")}>
              <GridLoader variant="agent" size={14} />
              <span>{t("Loading runs…")}</span>
            </div>
          ) : filtered.length === 0 ? (
            <p className="loops-run-list-empty" role={listFailures > 0 ? "status" : undefined}>
              {listFailures > 0 && !runs.length ? t("Could not load loop runs. Retrying…") : t(runs.length ? "No runs match." : "This loop has not run yet.")}
            </p>
          ) : (
            <>
            {listFailures > 0 && (
              <p className="loops-run-list-notice" role="status">
                {t("Connection lost. Retrying…")}
              </p>
            )}
            <ol>
              {filtered.map((run) => (
                <li key={run.id}>
                  <a
                    aria-current={run.id === activeId ? "true" : undefined}
                    className={`loops-run-row${run.id === activeId ? " is-active" : ""}`}
                    href={loopRunPath(workspace, loop ?? loopId, run.id)}
                    onClick={(event) => {
                      if (event.metaKey || event.ctrlKey || event.altKey || event.button !== 0) return;
                      event.preventDefault();
                      onNavigate(loopRunPath(workspace, loop ?? loopId, run.id));
                    }}
                  >
                    <Play className="loops-run-trigger" size={14} aria-hidden="true" />
                    <span className="loops-run-row-label" data-i18n-ignore>
                      {run.triggerReason === "bulk_limit" ? runSkipNote(run, t)?.reason : runTriggerText(run, t)}
                    </span>
                    <RunStatusIcon status={run.status} />
                    {run.status !== "running" && showDuration && <span className="loops-run-row-meta">{runDuration(run.startedAt, run.finishedAt)}</span>}
                    {run.status !== "running" && (
                      <time className="loops-run-row-meta" dateTime={run.startedAt} title={new Date(run.startedAt).toLocaleString()}>
                        {t(dayLabel(run.startedAt))}
                      </time>
                    )}
                  </a>
                </li>
              ))}
            </ol>
            </>
          )}
        </aside>
        <section className="loops-run-detail" aria-label={t("Run")}>
          <div className="loops-run-scroll" ref={scroller}>
          {!selected ? (
            activeId && selectFailures === 0 ? (
              // A run opened straight from "Run now" (or a link) shows it is starting instead of an empty pane.
              <div className="loops-run-initializing" role="status">
                <GridLoader variant="agent" size={14} className="loops-run-status is-running" />
                <span>{t("Initializing run…")}</span>
              </div>
            ) : (
              runs !== undefined && <p className="loops-run-list-empty">{t(runs.length ? "Select a run" : "This loop has not run yet.")}</p>
            )
          ) : (
            <div className="loops-run-body">
              <header className="loops-run-header">
                <h1>
                  {t(dayLabel(selected.startedAt))} {t("at")} {started?.toLocaleTimeString(undefined, { hour: "numeric", minute: "2-digit" })}
                </h1>
                <div className="loops-run-header-actions">
                  {(selected.status === "running" || replying) && (
                    <button className="loops-run-edit is-cancel" type="button" disabled={cancelling} onClick={() => void cancel()}>
                      <CircleStop size={14} />
                      {t(cancelling ? "Cancelling…" : "Cancel run")}
                    </button>
                  )}
                  <button className="loops-run-edit" onClick={() => onNavigate(editLoopPath(workspace, loop ?? loopId))}>
                    <Pencil size={14} />
                    {t("Edit loop")}
                  </button>
                </div>
              </header>
              <p className="loops-run-subtitle">
                <RunStatusIcon status={selected.status} />
                <span data-i18n-ignore>{runTriggerText(selected, t)}</span>
                <span>· {runDuration(selected.startedAt, selected.finishedAt)}</span>
                {selected.version !== undefined && (
                  <a
                    className="loops-run-version"
                    href={versionsHref}
                    title={t("Show published versions")}
                    onClick={(event) => {
                      event.preventDefault();
                      onNavigate(versionsHref);
                    }}
                  >
                    · {t("Ran version {version}").replace("{version}", () => String(selected.version))}
                  </a>
                )}
              </p>
              {(selected.notices ?? []).map((notice) => (
                <p className="loops-run-notice" role="note" key={notice}>
                  <Info size={14} />
                  <span>{t(notice)}</span>
                </p>
              ))}
              {loop && (
                <section className={`loops-run-instructions${instructionsOpen ? "" : " is-collapsed"}`} aria-label={t("Instructions")}>
                  {phone ? <h3>{t("Instructions")}</h3> : <button className="loops-run-instructions-title" type="button" aria-expanded={instructionsOpen} onClick={() => setInstructionsOpen(value => !value)}>{t("Instructions")}<ChevronDown size={14}/></button>}
                  {runDefinition === null && selected.version !== undefined && (
                    <p className="loops-run-notice" role="note">
                      <Info size={14} />
                      <span>{t("Version {version} is no longer stored; these are the current instructions.").replace("{version}", () => String(selected.version))}</span>
                    </p>
                  )}
                  {/* A run of an older version waits for that version's instructions instead of showing the current ones. */}
                  {(!runVersionId || runDefinition !== undefined) && (
                    <div className={`loops-instructions-text${instructionsOpen ? "" : " is-collapsed"}`} data-i18n-ignore>
                      <LoopInstructionsEditor
                        key={runDefinition ? runVersionId : "current"}
                        readOnly
                        ariaLabel={t("Instructions")}
                        data={data}
                        value={runDefinition ? runDefinition.instructions : loop.instructions}
                        valueData={runDefinition ? runDefinition.instructionsData : loop.instructionsData}
                        onNavigate={onNavigate}
                      />
                    </div>
                  )}
                  {phone && <button className="loops-expand-button is-small" type="button" aria-expanded={instructionsOpen} onClick={() => setInstructionsOpen((value) => !value)}>
                    {t(instructionsOpen ? "Collapse" : "Expand")}
                  </button>}
                </section>
              )}
              {selected.outputContract && (
                <section className="loops-run-contract" aria-label={t("Outputs this run worked to")}>
                  <h3>{t("Outputs this run worked to")}</h3>
                  {selected.outputContract.source === "fallback" && (
                    <p className="loops-run-notice" role="note">
                      <Info size={14} />
                      <span>
                        {t(CONTRACT_FALLBACK_NOTICE)}
                        <FallbackExplanation contract={selected.outputContract} />
                      </span>
                    </p>
                  )}
                  <LoopContractSummary contract={selected.outputContract} data={data} showEvidence={false} />
                </section>
              )}
              {parts.length > 0 && (
                <AgentWorkGroup
                  className="loops-run-work"
                  message={{ durationMs: selected.finishedAt ? Math.max(1000, Date.parse(selected.finishedAt) - Date.parse(selected.startedAt)) : undefined }}
                  parts={parts}
                  running={selected.status === "running"}
                  onToolApproval={ignoreApproval}
                />
              )}
              {selected.status === "running" && parts.length === 0 && !selected.output && (
                <p className="loops-run-working" role="status">
                  <span className="loops-run-shimmer">{t("Thinking…")}</span>
                </p>
              )}
              {selected.output && <AgentAnswerText className="loops-run-answer" data={data} markdown={selected.output} />}
              <RunEmptyState run={selected} hasWork={parts.length > 0} />
              <RunOutcome data={data} run={selected} />
              {selected.status !== "running" && (
                <div className="loops-run-feedback" role="group" aria-label={t("Rate this run")}>
                  <button aria-label={t("Good response")} aria-pressed={feedback === "up"} className={feedback === "up" ? "is-active" : undefined} onClick={() => void rate("up")}>
                    <ThumbsUp size={14} />
                  </button>
                  <button aria-label={t("Bad response")} aria-pressed={feedback === "down"} className={feedback === "down" ? "is-active" : undefined} onClick={() => void rate("down")}>
                    <ThumbsDown size={14} />
                  </button>
                </div>
              )}
              {(selected.replies ?? []).map((reply) => (
                <RunReply key={reply.id} data={data} reply={reply} />
              ))}
            </div>
          )}
          </div>
          {selected && <RunReplyComposer key={selected.id} data={data} loopId={loopId} run={selected} busy={selected.status === "running" || replying} stopping={cancelling} onStop={() => void cancel()} onNavigate={onNavigate} onReplied={applyRun} />}
        </section>
      </div>
    </main>
  );
}

/** A reply on the run and the agent's answer to it. */
function RunReply({ data, reply }: { data: BootstrapData; reply: LoopRunReply }) {
  const { t } = useI18n();
  const author = data.users.find((user) => user.id === reply.userId);
  const parts = runParts(reply);
  return (
    <div className="loops-run-reply">
      <div className="loops-run-reply-message">
        <UserAvatar avatarUrl={author?.avatarUrl} className="avatar loops-avatar" name={author ? author.displayName || author.name : t("Unknown user")} userId={author?.id} />
        <p data-i18n-ignore>{reply.body}</p>
      </div>
      {(reply.attachments ?? []).length > 0 && (
        <ul className="loops-run-reply-attachments" aria-label={t("Attachments")}>
          {reply.attachments?.map((file, index) => (
            <li key={`${file.name}-${index}`} data-i18n-ignore>
              <Paperclip size={12} />
              {file.name}
            </li>
          ))}
        </ul>
      )}
      {parts.length > 0 && (
        <AgentWorkGroup
          className="loops-run-work"
          message={{ durationMs: reply.finishedAt ? Math.max(1000, Date.parse(reply.finishedAt) - Date.parse(reply.createdAt)) : undefined }}
          parts={parts}
          running={reply.status === "running"}
          onToolApproval={ignoreApproval}
        />
      )}
      {reply.status === "running" && parts.length === 0 && !reply.output && (
        <p className="loops-run-working" role="status">
          <span className="loops-run-shimmer">{t("Thinking…")}</span>
        </p>
      )}
      {reply.output && <AgentAnswerText className="loops-run-answer" data={data} markdown={reply.output} />}
      <RunEmptyState run={reply} hasWork={parts.length > 0} />
      {reply.status === "failed" && (
        <div className="loops-run-error" role="alert">
          <XCircle size={16} />
          <div>
            <strong>{t("The agent couldn't reply")}</strong>
            <RunFailureDetail run={reply} />
          </div>
        </div>
      )}
      {(reply.status === "cancelled" || reply.status === "interrupted") && (
        <div className="loops-run-error is-stopped" role="status">
          {reply.status === "cancelled" ? <Ban size={16} /> : <Unplug size={16} />}
          <div>
            <strong>{t(reply.status === "cancelled" ? "Reply cancelled" : "Reply interrupted")}</strong>
          </div>
        </div>
      )}
    </div>
  );
}

/** The reference app's "Reply…" composer under the run: continues the run's agent conversation, with skills and attachments like the Agent page. */
function RunReplyComposer({
  data,
  loopId,
  run,
  busy,
  stopping,
  onStop,
  onNavigate,
  onReplied,
}: {
  data: BootstrapData;
  loopId: string;
  run: LoopRun;
  busy: boolean;
  stopping: boolean;
  onStop: () => void;
  onNavigate: (path: string) => void;
  onReplied: (run: LoopRun) => void;
}) {
  const { t } = useI18n();
  const [body, setBody] = useState("");
  const [sending, setSending] = useState(false);
  const [sendError, setSendError] = useState<string>();
  const bodyRef = useRef<HTMLTextAreaElement>(null);
  const [attachments, setAttachments] = useState<File[]>([]);
  const fileInput = useRef<HTMLInputElement>(null);
  const canSend = Boolean(body.trim()) && !busy && !sending;
  const send = async () => {
    if (!canSend) return;
    const message = body.trim();
    const previousBody = body;
    const previousAttachments = attachments;
    // Clear the composer as soon as the request starts. This keeps the reply flow
    // feeling immediate while the run is being updated in the background.
    setBody("");
    setAttachments([]);
    setSending(true);
    setSendError(undefined);
    try {
      const files = await Promise.all(previousAttachments.map(agentFileAttachment));
      onReplied(await replyToLoopRun(loopId, run.id, message, { skillIds: skillIdsInText(message, data.agentSkills), attachments: files }));
    } catch (reason) {
      setBody(previousBody);
      setAttachments(previousAttachments);
      setSendError(reason instanceof Error ? reason.message : t("Could not send reply"));
    } finally {
      setSending(false);
    }
  };
  return (
    <form
      className="loops-run-composer"
      onSubmit={(event) => {
        event.preventDefault();
        void send();
      }}
    >
      {sendError && <div role="alert"><AgentErrorDetail error={sendError} onRetry={canSend ? () => void send() : undefined}/></div>}
      {attachments.length > 0 && (
        <div className="loops-run-composer-attachments">
          {attachments.map((file, index) => (
            <span key={`${file.name}-${file.lastModified}-${index}`}>
              <b data-i18n-ignore>{file.name}</b>
              <AttachmentRemoveButton
                label={`${t("Remove attachment")} ${file.name}`}
                onClick={() => setAttachments((items) => items.filter((_, itemIndex) => itemIndex !== index))}
              />
            </span>
          ))}
        </div>
      )}
      <textarea
        ref={bodyRef}
        aria-label={t("Ask about this run…")}
        placeholder={t(busy ? "The agent is working…" : "Ask about this run…")}
        value={body}
        rows={2}
        onChange={(event) => setBody(event.target.value)}
        onPaste={(event) => {
          const files = pastedAgentFiles(event.clipboardData);
          if (files.length) {
            event.preventDefault();
            void attachAgentFiles(files, t, setAttachments);
          }
        }}
        onKeyDown={(event) => {
          if (event.key === "Enter" && !event.shiftKey && !event.nativeEvent.isComposing) {
            event.preventDefault();
            void send();
          }
        }}
      />
      <div className="loops-run-composer-actions">
        <span />
        <AgentAddMenu
          className="loops-run-attach"
          skills={data.agentSkills}
          onFile={() => fileInput.current?.click()}
          onSkill={(skill) => {
            // The textarea has no chips: the skill goes in as "/Name" at the caret, and the reply runs with it.
            const box = bodyRef.current;
            const at = box?.selectionStart ?? body.length;
            const end = box?.selectionEnd ?? at;
            const before = body.slice(0, at);
            const token = `${before && !/\s$/.test(before) ? " " : ""}${skillToken(skill)} `;
            setBody(before + token + body.slice(end));
            requestAnimationFrame(() => { box?.focus(); box?.setSelectionRange(at + token.length, at + token.length); });
          }}
          onCreateSkill={() => onNavigate(newAgentSkillPath(data.workspace.urlKey))}
        />
        <input
          ref={fileInput}
          accept={AGENT_ATTACHMENT_ACCEPT}
          hidden
          multiple
          type="file"
          onChange={(event) => {
            const files = event.target.files;
            void attachAgentFiles(files, t, setAttachments);
            event.target.value = "";
          }}
        />
        {busy ? (
          // While the run (or a reply) works the send button becomes a stop button, like the Agent page.
          <button type="button" className="loops-run-send" aria-label={t("Stop responding")} title={t("Stop responding")} disabled={stopping} onClick={onStop}>
            <AgentStopIcon size={14} />
          </button>
        ) : (
          <button type="submit" className="loops-run-send" aria-label={t("Send message")} title={t("Send message")} disabled={!canSend}>
            {sending ? <GridLoader variant="agent" size={14} className="loops-run-status is-running" /> : <ArrowUp size={14} />}
          </button>
        )}
      </div>
    </form>
  );
}
