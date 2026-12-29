import { refreshAfterConfirmedWrite } from '@/lib/confirmed-write'
import { endsSession, registerSessionCacheClearer } from "@/lib/session-cache-registry";
import { useLatestRef } from "@/hooks/use-latest-ref";
import {
  Check,
  ChevronRight,
  Clock3,
  Download,
  FileSpreadsheet,
  GitCompareArrows,
  RotateCcw,
  Upload,
  UserRoundPlus,
  XCircle,
} from "lucide-react";
import { useEffect, useEffectEvent, useMemo, useRef, useState } from "react";
import { toast } from "@/lib/toast";

import {
  cancelImport,
  commitImport,
  createExport,
  executeMigration,
  exportDownloadUrl,
  getImport,
  inviteMigrationUsers,
  migrationBundleDownloadUrl,
  migrationManifestDownloadUrl,
  previewImport,
  resumeImport,
  previewMigration,
  retryImport,
  rollbackMigration,
  scanLinearMigrationTarget,
  updateMigrationMappings,
} from "@/lib/api";
import type {
  BootstrapData,
  ImportJob,
  MigrationEntityMapping,
  MigrationJob,
} from "@/types/flow";
import { useI18n } from "@/i18n/i18n";
import { IntegrationBrandIcon } from "./integration-brand-icon";
import { SettingsSelect } from "./settings-primitives";

/** Import sources: each tool's CSV export maps through the same column mapper. */
const IMPORT_SOURCES = [
  { id: "asana", name: "Asana", icon: <AsanaMark /> },
  { id: "shortcut", name: "Shortcut", icon: <ShortcutMark /> },
  { id: "github", name: "GitHub", icon: <IntegrationBrandIcon provider="github" size={16} /> },
  { id: "jira", name: "Jira", icon: <IntegrationBrandIcon provider="jira" size={16} /> },
  { id: "file", name: "CSV or JSON", icon: <FileSpreadsheet size={16} /> },
] as const;

function AsanaMark() {
  return (
    <svg width="16" height="16" viewBox="0 0 16 16" aria-hidden="true" fill="currentColor">
      <circle cx="8" cy="4.6" r="2.9" />
      <circle cx="3.6" cy="11" r="2.9" />
      <circle cx="12.4" cy="11" r="2.9" />
    </svg>
  );
}

function ShortcutMark() {
  return (
    <svg width="16" height="16" viewBox="0 0 16 16" aria-hidden="true" fill="none" stroke="currentColor" strokeWidth="1.5">
      <rect x="2" y="2" width="12" height="12" rx="3" />
      <path d="M5 11 11 5M7 5h4v4" />
    </svg>
  );
}

export { SLASettings } from "./sla-settings";
export {
  ProjectUpdateSettings,
  TemplateEditor,
  TemplateSettings,
} from "./issues-projects-settings";

type MappingDraft = { mapping: Record<string, string>; replacementTeamId?: string };
const mappingDrafts = new Map<string, MappingDraft>();
registerSessionCacheClearer((_, workspace) => {
  if (endsSession(workspace)) mappingDrafts.clear();
});

type ImportExportProps = {
  data: BootstrapData;
  onReload: () => Promise<void>;
};

export function ImportExportSettings(props: ImportExportProps) {
  return <ImportExportPanel key={`${props.data.workspace.id}:${props.data.viewer.id}`} {...props} />;
}

function ImportExportPanel({ data, onReload }: ImportExportProps) {
  const { t } = useI18n();
  const draftKey = (id: string) => JSON.stringify([data.workspace.id, data.viewer.id, id]);
  const [selected, setJob] = useState<ImportJob>();
  const [draft, setDraft] = useState<MappingDraft>({ mapping: {} });
  const { mapping, replacementTeamId } = draft;
  const setMapping = (mapping: Record<string, string>) => setDraft({ mapping });
  const [uploading, setUploading] = useState(false);
  const [exporting, setExporting] = useState(false);
  const [includePrivate, setIncludePrivate] = useState(false);
  const admin = data.viewerRole === "admin" || data.viewerRole === "owner";
  const inputRef = useRef<HTMLInputElement>(null);
  const [answers, setAnswers] = useState<Record<string, ImportJob>>({});
  const importJobs = useMemo(
    () => data.importJobs
      .map(item => selected?.id === item.id && selected.updatedAt >= item.updatedAt ? selected : item)
      .map(item => answers[item.id]?.updatedAt >= item.updatedAt ? answers[item.id] : item),
    [data.importJobs, selected, answers],
  );
  const job = selected && (importJobs.find(item => item.id === selected.id) ?? selected);
  const rowCount = job?.rowsTotal ?? job?.rows?.length;
  const missingFields = Object.keys(mapping).filter(field => mapping[field] && !job?.headers.includes(mapping[field]));
  const withMissingFields = (fields: string[][]) => fields.concat(
    missingFields.filter(field => !fields.some(([key]) => key === field)).map(field => [field, field]),
  );
  const teamId = replacementTeamId || job?.teamId || "";
  const team = teamId ? data.teams.find(item => item.id === teamId) : data.teams[0];
  const updateDraft = (next: MappingDraft) => {
    if (job) mappingDrafts.set(draftKey(job.id), next);
    setDraft(next);
  };
  const warnings = useMemo(
    () => (job ? importMappingWarnings(job, mapping, data, t) : []),
    [data, job, mapping, t],
  );
  const queuedExports = data.exportJobs.some(
    (item) => item.status === "queued",
  );
  const running = importJobs.filter(
    (item) => item.status === "running",
  );
  const current = useEffectEvent(() => ({ running, onReload }));
  const activeImports = running.map(item => item.id).join(",");
  useEffect(() => {
    if (!queuedExports) return;
    const timer = window.setTimeout(() => refreshAfterConfirmedWrite(onReload), 700);
    return () => window.clearTimeout(timer);
  }, [data.exportJobs, onReload, queuedExports]);
  useEffect(() => {
    if (!activeImports) return;
    const controller = new AbortController(), jobs = activeImports.split(",");
    let reloadAt = Infinity, timer = window.setTimeout(poll, 700);
    async function poll() {
      const id = jobs.shift();
      const answer = id ? await getImport(id, controller.signal).catch(error => error?.status === 404 ? null : undefined) : undefined;
      if (controller.signal.aborted) return;
      if (answer === null) reloadAt = Math.min(reloadAt, Date.now() + 5000);
      else if (id) jobs.push(id);
      const fresh = answer && current().running.some(item => item.id === answer.id && answer.updatedAt >= item.updatedAt);
      if (fresh) setAnswers(old => ({ ...old, [answer.id]: answer }));
      if (fresh && answer.status !== "running") return refreshAfterConfirmedWrite(current().onReload);
      if (Date.now() >= reloadAt) {
        await Promise.resolve().then(current().onReload).catch(() => undefined);
        reloadAt = Date.now() + 5000;
      }
      if (!controller.signal.aborted) timer = window.setTimeout(poll, jobs.length ? 700 : reloadAt - Date.now());
    }
    return () => { controller.abort(); window.clearTimeout(timer); };
  }, [activeImports, data.workspace.id, data.viewer.id]);
  const opening = useRef(0);
  const editMapping = (value: ImportJob) => {
    opening.current++;
    setJob(value);
    const saved = mappingDrafts.get(draftKey(value.id));
    if (saved) return setDraft(saved);
    if (value.mapping && Object.keys(value.mapping).length) {
      setMapping(value.mapping);
    } else {
      const find = (...names: string[]) =>
        value.headers.find((header) => names.includes(header.toLowerCase())) ??
        "";
      setMapping({
        sourceId: find("id", "identifier", "issue id", "task id", "issue key", "number"),
        title: find("title", "name", "summary"),
        description: find("description", "body", "details", "notes"),
        priority: find("priority"),
        status: find("status", "state", "section/column"),
        estimate: find("estimate", "points"),
        assignee: find("assignee", "assignee email", "owner", "owners", "assignees"),
        labels: find("labels", "label", "tags"),
        project: find("project", "project name", "projects", "epic", "milestone"),
        dueDate: find("due date", "due_date", "duedate"),
        createdAt: find("created", "created at", "created_at"),
        updatedAt: find("updated", "updated at", "updated_at", "last modified"),
        startedAt: find("started", "started at", "started_at"),
        triagedAt: find("triaged", "triaged at", "triaged_at"),
        completedAt: find("completed", "completed at", "completed_at", "resolved", "closed_at"),
        canceledAt: find(
          "canceled",
          "cancelled",
          "canceled at",
          "cancelled at",
        ),
        archivedAt: find("archived", "archived at", "archived_at"),
        parentId: find("parent issue", "parent", "parent id", "parent task"),
      });
    }
  };
  const finishMapping = (value: ImportJob) => {
    mappingDrafts.delete(draftKey(value.id));
    setAnswers(old => ({ ...old, [value.id]: value }));
    setJob(old => old?.id === value.id ? undefined : old);
    refreshAfterConfirmedWrite(onReload);
  };
  const reopen = async (request: Promise<ImportJob>) => {
    const order = ++opening.current;
    const value = await request;
    if (order === opening.current) {
      setJob(value);
      setMapping(value.mapping ?? {});
    }
    refreshAfterConfirmedWrite(onReload);
  };
  const pick = async (file?: File) => {
    if (!file) return;
    const order = ++opening.current;
    setUploading(true);
    try {
      const value = await previewImport(file);
      if (order === opening.current) editMapping(value);
      refreshAfterConfirmedWrite(onReload);
    } catch (error) {
      toast.error(
        error instanceof Error ? t(error.message) : t("Could not parse import"),
      );
    } finally {
      setUploading(false);
    }
  };
  const startExport = async (format: "json" | "csv") => {
    setExporting(true);
    try {
      await createExport(format, admin && includePrivate);
      refreshAfterConfirmedWrite(onReload);
    } finally {
      setExporting(false);
    }
  };
  return (
    <>
      <header className="settings-page-header">
        <div>
          <h1>{t("Import & export")}</h1>
        </div>
      </header>
      <section className="settings-section">
        <h3>{t("Import assistant")}</h3>
        <p className="settings-section-description">
          {t("If you use another service to track issues, this tool will create a copy of them in Flow.")}
        </p>
        <div className="settings-card">
          {IMPORT_SOURCES.map((source) => (
            <button
              key={source.id}
              className="settings-link-row"
              type="button"
              disabled={uploading}
              onClick={() => inputRef.current?.click()}
            >
              <span className="settings-link-row-icon">{source.icon}</span>
              <strong data-i18n-ignore={source.id !== "file" || undefined}>
                {source.id === "file" ? t(uploading ? "Parsing…" : source.name) : source.name}
              </strong>
              <ChevronRight size={14} />
            </button>
          ))}
          <input
            ref={inputRef}
            hidden
            type="file"
            accept=".csv,.json,text/csv,application/json"
            onChange={(e) => {
              void pick(e.target.files?.[0]);
              e.target.value = "";
            }}
          />
          {job && job.status === "mapping" && (
            <div className="advanced-import-mapping">
              <div>
                <strong>{job.filename}</strong>
                <small>
                  {rowCount != null && t(`${rowCount} ${rowCount === 1 ? "row" : "rows"}`) + " · "}{job.format.toUpperCase()}
                </small>
              </div>
              {withMissingFields(
                [
                  ["sourceId", t("Source ID")],
                  ["title", t("Title")],
                  ["description", t("Description")],
                  ["priority", t("Priority")],
                  ["status", t("Status")],
                  ["estimate", t("Estimate")],
                  ["assignee", t("Assignee")],
                  ["labels", t("Labels")],
                  ["project", t("Project")],
                  ["dueDate", t("Due date")],
                  ["createdAt", t("Created date")],
                  ["updatedAt", t("Updated date")],
                  ["startedAt", t("Started date")],
                  ["triagedAt", t("Triaged date")],
                  ["completedAt", t("Completed date")],
                  ["canceledAt", t("Canceled date")],
                  ["archivedAt", t("Archived date")],
                  ["parentId", t("Parent issue")],
                ]
              ).map(([field, label]) => (
                <label key={field}>
                  <span>
                    {missingFields.includes(field)
                      ? <strong role="alert">{t("Missing column for {field}").replace("{field}", () => label)}</strong>
                      : label}
                    {field === "title" && " *"}
                  </span>
                  <SettingsSelect
                    label={t("{field} mapping").replace("{field}", () => label)}
                    value={mapping[field] ?? ""}
                    onChange={(value) => updateDraft({ ...draft, mapping: { ...mapping, [field]: value } })}
                    options={[
                      { value: "", label: t("Do not import") },
                      ...job.headers.map((header) => ({
                        value: header,
                        label: header,
                        entityName: true,
                      })),
                    ]}
                  />
                </label>
              ))}
              {!job.rows && <small className="advanced-import-warnings">{t("Row checks are unavailable for saved imports.")}</small>}
              {warnings.length > 0 && (
                <div className="advanced-import-warnings" role="status">
                  <strong>{t(warnings.length === 1 ? "{count} unmatched value" : "{count} unmatched values").replace("{count}", () => String(warnings.length))}</strong>
                  {warnings.slice(0, 8).map((value) => (
                    <span key={value}>{value}</span>
                  ))}
                  {warnings.length > 8 && (
                    <small>{t(`and ${warnings.length - 8} more`)}</small>
                  )}
                </div>
              )}
              {!data.teams.length ? <small>{t("No teams")}</small> : team && !replacementTeamId ? (
                <small>{t("Target team")} · <span data-i18n-ignore>{team.name}</span></small>
              ) : (
                <label>
                  <span>{t("Target team")}</span>
                  <SettingsSelect label={t("Target team")} value={teamId} placeholder={t("Select a team")}
                    onChange={(id) => updateDraft({ ...draft, replacementTeamId: id })}
                    options={data.teams.map(item => ({ value: item.id, label: item.name, entityName: true }))}
                  />
                </label>
              )}
              <button
                className="settings-action primary"
                disabled={!mapping.title || !team || missingFields.length > 0}
                onClick={() =>
                  team && void commitImport(job.id, mapping, team.id)
                    .then(finishMapping).catch(error => toast.error(t(error.message)))
                }
              >{t(rowCount == null ? "Import issues" : `Import ${rowCount} ${rowCount === 1 ? "issue" : "issues"}`)}</button>
            </div>
          )}
          {importJobs.filter((item, index) => index < 5 || item.status === "mapping").map((item) => (
            <div className="advanced-job" key={item.id}>
              {item.status === "completed" ? (
                <Check size={14} />
              ) : item.status === "failed" ? (
                <XCircle size={14} />
              ) : (
                <Clock3 size={14} />
              )}
              <span>
                <strong>{item.filename}</strong>
                <small>
                  {item.status === "failed" && `${t("Failed")} · `}
                  {item.status === "cancelled" && `${t("Canceled")} · `}
                  {item.status === "running"
                    ? t("Importing {progress}%").replace("{progress}", () => String(item.progress ?? 0))
                    : item.status === "mapping"
                      ? t("Waiting for mapping")
                      : t(`${item.imported} imported${item.errors.length ? ` · ${item.errors.length} ${item.errors.length === 1 ? "warning" : "warnings"}` : ""}`)}
                </small>
                {item.status === "failed" && item.error && importSizeMessages.has(item.error) && (
                  <small>{t(item.error === singleRowError && (item.rowsTotal ?? item.rows?.length) !== 1
                    ? "This import exceeds the transaction limit. No issues were imported."
                    : item.error)}</small>
                )}
              </span>
              {item.status === "mapping" && item.userId === data.viewer.id && job?.id !== item.id && (
                <button className="settings-action" onClick={() => editMapping(item)}>
                  {t("Edit mapping")}
                </button>
              )}
              {(item.status === "running" || item.status === "mapping") && (
                <button
                  className="settings-action"
                  onClick={() => void cancelImport(item.id).then(finishMapping).catch(error => toast.error(t(error.message)))}
                >
                  <XCircle size={14} />
                  {t("Cancel")}
                </button>
              )}
              {(item.status === "failed" || item.status === "cancelled") && (
                <>
                  <button
                    className="settings-action"
                    onClick={() => void reopen(resumeImport(item.id)).catch(error => toast.error(t(error.message)))}
                  >
                    <RotateCcw size={14} />
                    {t("Resume")}
                  </button>
                  <button
                    className="settings-action"
                    onClick={() => void reopen(retryImport(item.id)).catch(error => toast.error(t(error.message)))}
                  >
                    <RotateCcw size={14} />
                    {t("Retry")}
                  </button>
                </>
              )}
            </div>
          ))}
        </div>
      </section>
      <MigrationAssistant key={data.workspace.id} data={data} onReload={onReload} />
      <section className="settings-section">
        <h3>Export</h3>
        <p className="settings-section-description">
          You can export your issue data in CSV or JSON format. Exports run in the background and appear below when ready to download.
        </p>
        <div className="settings-card">
          <div className="settings-row">
            <div className="settings-row-copy">
              <strong>Issue data</strong>
            </div>
            <div className="settings-control">
              <SettingsSelect
                label="Export format"
                value="Export…"
                options={["Export…", "CSV", "JSON"]}
                onChange={(value) => {
                  if (value === "CSV" || value === "JSON") void startExport(value === "CSV" ? "csv" : "json");
                }}
              />
            </div>
          </div>
          {admin && (
            <div className="settings-row">
              <div className="settings-row-copy">
                <strong>Include private teams</strong>
              </div>
              <div className="settings-control">
                <SettingsSelect
                  label="Include private teams"
                  value={includePrivate ? "All" : "None"}
                  options={["None", "All"]}
                  onChange={(value) => setIncludePrivate(value === "All")}
                />
              </div>
            </div>
          )}
          {exporting && <div className="advanced-job"><Clock3 size={14} /><span><strong>Starting export…</strong></span></div>}
          {data.exportJobs.slice(0, 5).map((item) => (
            <div className="advanced-job" key={item.id}>
              {item.status === "completed" ? (
                <Check size={14} />
              ) : (
                <Clock3 size={14} />
              )}
              <span>
                <strong>
                  {item.filename ??
                    `Preparing ${item.format.toUpperCase()} export`}
                </strong>
                <small>
                  {item.status === "queued"
                    ? "Queued in background"
                    : new Date(item.createdAt).toLocaleString()}
                </small>
              </span>
              {item.status === "completed" && (
                <a
                  className="settings-action"
                  href={exportDownloadUrl(item.id)}
                  download
                >
                  <Download size={14} />
                  Download
                </a>
              )}
            </div>
          ))}
        </div>
      </section>
    </>
  );
}

const singleRowError = "This row exceeds the transaction limit. Shorten the row and upload it again.";
const importSizeMessages = new Set([
  "This import exceeds the transaction limit. No issues were imported.",
  "This import exceeds the transaction limit. No issues were imported. Upload a smaller file.",
  "This import exceeds the transaction limit. Remove duplicates or correct skipped rows. Shorten long fields or split the file.",
  singleRowError,
  "These linked issues exceed the transaction limit. Upload a smaller, self-contained file.",
]);

function MigrationAssistant({
  data,
  onReload,
}: {
  data: BootstrapData;
  onReload: () => Promise<void>;
}) {
  const { t } = useI18n();
  const [job, selectJob] = useState<MigrationJob | undefined>(
    data.migrationJobs?.[0],
  );
  const [target, setTarget] = useState<"flow" | "linear">(
    data.migrationJobs?.[0]?.target ?? "flow",
  );
  const [targetTeamId, setTargetTeamId] = useState(
    data.migrationJobs?.[0]?.targetTeamId ?? data.teams[0]?.id ?? "",
  );
  const [apiToken, setApiToken] = useState("");
  const [busy, setBusy] = useState(false);
  const inputRef = useRef<HTMLInputElement>(null);
  const jobRef = useLatestRef(job);
  const preview = useRef(0);
  useEffect(() => () => { preview.current++; }, []);
  const setJob = (next: MigrationJob) => selectJob(held => held?.id === next.id ? next : held);
  const select = (value: MigrationJob) => {
    selectJob(value);
    setTarget(value.target);
    setTargetTeamId(value.targetTeamId ?? data.teams[0]?.id ?? "");
    setApiToken("");
  };
  const latestJob = data.migrationJobs?.[0];
  // A refresh can name a superseded upload before its preview response tells us the ID.
  const [pending, setPending] = useState(0);
  const [seen, setSeen] = useState(() => new Set(data.migrationJobs?.map(item => item.id)));
  if (!pending && latestJob && !seen.has(latestJob.id)) {
    setSeen(new Set([...seen, ...data.migrationJobs.map(item => item.id)]));
    select(latestJob);
  }
  const upload = async (file?: File) => {
    if (!file) return;
    const choice = ++preview.current;
    setPending(count => count + 1);
    setBusy(true);
    try {
      const value = await previewMigration(file);
      setSeen(ids => new Set(ids).add(value.id));
      if (choice !== preview.current) return;
      select(value);
      refreshAfterConfirmedWrite(onReload);
    } catch (error) {
      if (choice !== preview.current) return;
      toast.error(
        error instanceof Error
          ? t(error.message)
          : t("Could not read migration bundle"),
      );
    } finally {
      setPending(count => count - 1);
      if (choice === preview.current) setBusy(false);
    }
  };
  const patchMapping = async (
    mapping: MigrationEntityMapping,
    input: Partial<MigrationEntityMapping>,
  ) => {
    if (!job) return;
    const updated = await updateMigrationMappings(job.id, {
      mappings: [
        {
          entityType: mapping.entityType,
          sourceId: mapping.sourceId,
          ...input,
        },
      ],
      target,
      targetTeamId,
    });
    setJob(updated);
  };
  const changeTarget = async (value: "flow" | "linear") => {
    setTarget(value);
    if (job)
      setJob(
        await updateMigrationMappings(job.id, {
          mappings: [],
          target: value,
          targetTeamId,
        }),
      );
  };
  const execute = async () => {
    if (!job) return;
    setBusy(true);
    try {
      const updated = await executeMigration(job.id, {
        target,
        targetTeamId,
        apiToken: target === "linear" ? apiToken : undefined,
      });
      if (jobRef.current?.id !== job.id) return;
      setJob(updated);
      setApiToken("");
      refreshAfterConfirmedWrite(onReload);
    } catch (error) {
      toast.error(t(error instanceof Error ? error.message : "Migration failed"));
      refreshAfterConfirmedWrite(onReload);
    } finally {
      setBusy(false);
    }
  };
  const unresolved =
    job?.mappings.filter((item) => item.action === "review").length ?? 0;
  const pendingInvites =
    target === "flow"
      ? (job?.mappings.filter(
          (item) => item.action === "invite" && item.status !== "invited",
        ).length ?? 0)
      : 0;
  return (
    <section className="settings-section">
      <h3>Workspace migration</h3>
      <div className="settings-card migration-assistant">
        <div className="settings-row">
          <div>
            <strong>Migration bundle</strong>
            <span>
              Map users and planning entities, then restore issues, comments,
              relations, attachments, subscribers, releases, customers, and SLA
              metadata in dependency order.
            </span>
          </div>
          <div className="settings-control">
            <a
              className="settings-action"
              href={migrationBundleDownloadUrl(data.workspace.urlKey)}
              download
            >
              <Download size={14} />
              Export bundle
            </a>
            <button
              className="settings-action"
              disabled={busy}
              onClick={() => inputRef.current?.click()}
            >
              <Upload size={14} />
              Import bundle
            </button>
            <input
              ref={inputRef}
              hidden
              type="file"
              accept=".json,application/json"
              onChange={(event) => void upload(event.target.files?.[0])}
            />
          </div>
        </div>
        {job && (
          <>
            <div className="migration-assistant__summary">
              <span>
                <GitCompareArrows /> {job.filename}
              </span>
              {Object.entries(job.counts)
                .filter(([, count]) => count > 0)
                .map(([kind, count]) => (
                  <b key={kind}>
                    {kind} {count}
                  </b>
                ))}
            </div>
            <div className="migration-assistant__target">
              <label>
                Target
                <SettingsSelect
                  label="Target"
                  value={target}
                  onChange={(value) =>
                    void changeTarget(value as "flow" | "linear")
                  }
                  options={[
                    { value: "flow", label: "This Flow workspace" },
                    { value: "linear", label: "Linear workspace" },
                  ]}
                />
              </label>
              {target === "flow" && (
                <label>
                  Target team
                  <SettingsSelect
                    label="Target team"
                    value={targetTeamId}
                    onChange={setTargetTeamId}
                    options={data.teams.map((team) => ({
                      value: team.id,
                      label: team.name,
                      entityName: true,
                    }))}
                  />
                </label>
              )}
              {target === "linear" && (
                <label>
                  Linear team ID
                  <input
                    data-i18n-ignore
                    value={targetTeamId}
                    onChange={(event) => setTargetTeamId(event.target.value)}
                    placeholder="Linear team UUID or key"
                  />
                </label>
              )}
              {target === "linear" && (
                <label>
                  Temporary Linear API key
                  <input
                    data-i18n-ignore
                    type="password"
                    autoComplete="off"
                    value={apiToken}
                    onChange={(event) => setApiToken(event.target.value)}
                    placeholder="lin_api_…"
                  />
                </label>
              )}
              {target === "linear" && (
                <button
                  className="settings-action"
                  disabled={!apiToken || !targetTeamId || busy}
                  onClick={() =>
                    void scanLinearMigrationTarget(job.id, {
                      apiToken,
                      targetTeamId,
                    }).then(setJob)
                  }
                >
                  Scan Linear mappings
                </button>
              )}
            </div>
            <div className="migration-assistant__mappings">
              {job.mappings
                .filter((item) =>
                  ["user", "team", "project"].includes(item.entityType),
                )
                .map((mapping) => (
                  <div key={`${mapping.entityType}:${mapping.sourceId}`}>
                    <span>
                      <em>{mapping.entityType}</em>
                      <strong>{mapping.sourceName || mapping.sourceId}</strong>
                      {mapping.targetName && (
                        <small>→ {mapping.targetName}</small>
                      )}
                    </span>
                    <SettingsSelect
                      label={`${mapping.sourceName || mapping.sourceId} mapping action`}
                      value={mapping.action}
                      onChange={(value) =>
                        void patchMapping(mapping, {
                          action: value as MigrationEntityMapping["action"],
                        })
                      }
                      options={[
                        { value: "review", label: "Needs mapping" },
                        { value: "map", label: "Map existing" },
                        ...(mapping.entityType === "user"
                          ? [{ value: "invite", label: "Invite user" }]
                          : [{ value: "create", label: "Create" }]),
                        { value: "skip", label: "Skip" },
                        { value: "metadata", label: "Metadata only" },
                      ]}
                    />
                    {target === "flow" && mapping.action === "map" && (
                      <SettingsSelect
                        label={`Select target for ${mapping.sourceName || mapping.sourceId}`}
                        value={mapping.targetId ?? ""}
                        onChange={(value) => {
                          const options =
                            mapping.entityType === "user"
                              ? data.users
                              : mapping.entityType === "project"
                                ? data.projects
                                : data.teams;
                          const selected = options.find(
                            (item) => item.id === value,
                          );
                          void patchMapping(mapping, {
                            targetId: value,
                            targetName:
                              "displayName" in (selected ?? {})
                                ? (selected as { displayName: string })
                                    .displayName
                                : (selected as { name?: string } | undefined)
                                    ?.name,
                          });
                        }}
                        options={[
                          { value: "", label: "Select target…" },
                          ...(mapping.entityType === "user"
                            ? data.users
                            : mapping.entityType === "project"
                              ? data.projects
                              : data.teams
                          ).map((item) => ({
                            value: item.id,
                            label:
                              "displayName" in item
                                ? item.displayName
                                : item.name,
                            entityName: true,
                          })),
                        ]}
                      />
                    )}
                  </div>
                ))}
            </div>
            <footer className="migration-assistant__footer">
              <span>
                {job.status} · {job.phase} · {job.progress}%
                {unresolved ? ` · ${unresolved} mappings unresolved` : ""}
              </span>
              {job.status === "completed" && (
                <a
                  className="settings-action"
                  href={migrationManifestDownloadUrl(
                    job.id,
                    data.workspace.urlKey,
                  )}
                  download
                >
                  Manifest
                </a>
              )}
              {job.mappings.some(
                (item) => item.action === "invite" && item.status !== "invited",
              ) &&
                target === "flow" && (
                  <button
                    className="settings-action"
                    onClick={() =>
                      void inviteMigrationUsers(job.id).then(setJob).catch(error => toast.error(error instanceof Error ? error.message : "Migration failed"))
                    }
                  >
                    <UserRoundPlus size={14} />
                    Send invitations
                  </button>
                )}
              {job.status === "completed" && (
                <button
                  className="settings-action danger"
                  disabled={target === "linear" && !apiToken}
                  onClick={() =>
                    void rollbackMigration(
                      job.id,
                      target === "linear" ? apiToken : undefined,
                    ).then((value) => {
                      setJob(value);
                      refreshAfterConfirmedWrite(onReload);
                    })
                  }
                >
                  Rollback
                </button>
              )}
              <button
                className="settings-action primary"
                disabled={
                  busy ||
                  unresolved > 0 ||
                  pendingInvites > 0 ||
                  !targetTeamId ||
                  (target === "linear" && !apiToken)
                }
                onClick={() => void execute()}
              >
                {busy ? "Migrating…" : "Start migration"}
              </button>
            </footer>
            {job.errors.length > 0 && (
              <div className="advanced-import-warnings">
                <strong>{job.errors.length} migration warnings</strong>
                {job.errors.slice(0, 10).map((error, index) => (
                  <span key={`${index}:${error}`}>{error}</span>
                ))}
              </div>
            )}
          </>
        )}
      </div>
    </section>
  );
}

function importMappingWarnings(
  job: ImportJob,
  mapping: Record<string, string>,
  data: BootstrapData,
  t: (source: string) => string,
) {
  const warnings = new Set<string>();
  const rows = job.rows ?? [];
  const values = (field: string) => [
    ...new Set(
      rows
        .map((row) => row[mapping[field]]?.trim())
        .filter(Boolean) as string[],
    ),
  ];
  const known = (
    value: string,
    options: {
      id: string;
      name?: string;
      email?: string;
      displayName?: string;
      slugId?: string;
    }[],
  ) =>
    options.some(
      (item) =>
        item.id === value ||
        [item.name, item.email, item.displayName, item.slugId].some(
          (label) => label?.toLowerCase() === value.toLowerCase(),
        ),
    );
  for (const value of values("priority"))
    if (!/^(0|1|2|3|4|none|no priority|urgent|high|medium|low)$/i.test(value))
      warnings.add(`${t("Priority")}: ${value}`);
  for (const value of values("status"))
    if (!known(value, data.states)) warnings.add(`${t("Status")}: ${value}`);
  for (const value of values("assignee"))
    if (!known(value, data.users)) warnings.add(`${t("Assignee")}: ${value}`);
  for (const value of values("project"))
    if (!known(value, data.projects)) warnings.add(`${t("Project")}: ${value}`);
  for (const source of values("labels"))
    for (const value of source
      .split(/[,;]/)
      .map((part) => part.trim())
      .filter(Boolean))
      if (!known(value, data.labels)) warnings.add(`${t("Label")}: ${value}`);
  for (const value of values("dueDate"))
    if (
      !/^\d{4}-\d{2}-\d{2}$/.test(value) ||
      Number.isNaN(Date.parse(`${value}T00:00:00Z`))
    )
      warnings.add(`${t("Due date")}: ${value}`);
  return [...warnings];
}
