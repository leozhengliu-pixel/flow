import { linkedLabel } from '@/lib/app-routes'
import { refreshAfterConfirmedWrite } from '@/lib/confirmed-write'
import { useRequestEntityUpdates } from '@/lib/entity-updates'
import { publishTeamResourcesChange } from '@/lib/team-resource-sync'
import { toast } from '@/lib/toast'
import { useEffect, useMemo, useState, type ReactNode } from "react";
import {
  Check,
  ChevronRight,
  ExternalLink,
  FileText,
  Link2,
  MessageSquare,
  Play,
  Plus,
  RefreshCw,
  Settings2,
} from "lucide-react";
import {
  createWorkflowDefinition,
  fetchTeamResources,
  listWorkflowRuns,
  pinTeamResource,
  retryWorkflowRun,
  runWorkflowDefinition,
  updateWorkflowDefinition,
  updateWorkspacePreferences,
} from "@/lib/api";
import { AutomationOwnerSelect } from "@/components/automation/automation-owner-select";
import { AutomationTrustedSourceEditor } from "@/components/automation/automation-trusted-source-editor";
import type {
  BootstrapData,
  Issue,
  ReleaseNote,
  Team,
  TeamPinnedResource,
  TeamResourceSection,
  WorkflowDefinition,
  WorkflowRun,
} from "@/types/flow";
import { UserAvatar } from "@/components/ui/user-avatar";
import { ViewGlyph } from "@/components/views/view-icon-picker";
import { useI18n } from "@/i18n/i18n";
import { MeetingPage } from "@/components/meetings/meeting-page";
import { DiaryPage } from "@/components/diary/diary-page";
import { TriagePage, type TriageSelectOptions } from "@/components/triage";
import { LabelPageToolbar } from "./label-page-toolbar";
import { filterLabelItems } from "./label-page-model";
import { resourceDisplayTitle, resourceLinkName } from "@/components/project-detail/project-resource-link-name";
import "./workspace-secondary-page.css";
import { GridLoader } from '@/components/ui/grid-loader'

export type WorkspaceSecondaryKind =
  | "diary"
  | "meeting"
  | "meetings"
  | "automations"
  | "automation-new"
  | "automation-detail"
  | "automation-runs"
  | "team-board"
  | "team-triage"
  | "team-updates"
  | "team-update"
  | "team-resources"
  | "team-links"
  | "release-note"
  | "label";

type Props = {
  data: BootstrapData;
  kind: WorkspaceSecondaryKind;
  meetingId?: string;
  team?: Team;
  workflowId?: string;
  workflowRunId?: string;
  editing?: boolean;
  groupId?: string;
  resourceId?: string;
  resourceName?: string;
  resourceType?: "issue" | "project" | "initiative";
  releaseNote?: ReleaseNote;
  onNavigate: (path: string) => void;
  /** Metadata refresh; triage passes the issue it just settled. */
  onReload: (issue?: Issue) => Promise<void>;
  onCreateIssue?: () => void;
  /** Triage: the issue selected through the URL, the host's full issue view for it, and selection. */
  triageSelectedIdentifier?: string;
  triageDetail?: ReactNode;
  onTriageSelect?: (issue: Issue | null, options: TriageSelectOptions) => void;
};

export function WorkspaceSecondaryPage(props: Props) {
  const { t } = useI18n();
  const { data, kind, team } = props;
  const title = kind === "diary" ? t("Diary") : kind === "meeting" || kind === "meetings" ? t("Meetings") :
      kind.startsWith("automation") ? t("Automations") : kind === "team-board" ? t("Issues") :
      kind === "team-triage" ? t("Triage") : kind === "team-updates" || kind === "team-update" ? t("Updates") :
        kind === "team-resources" ? t("Resources") : kind === "team-links" ? t("Links") :
          kind === "release-note" ? t("Release note") : t("Labels");

  // LS-0613 — Triage owns IssuesSplitView chrome (no secondary page header).
  if (kind === "team-triage" && team) {
    return (
      <main className="secondary-page flow-triage-host" aria-label={title}>
        <TriagePage data={data} team={team} onReload={props.onReload} onCreateIssue={props.onCreateIssue} onNavigate={props.onNavigate} selectedIdentifier={props.triageSelectedIdentifier} detail={props.triageDetail} onSelectIssue={props.onTriageSelect} />
      </main>
    );
  }

  return (
    <main className="secondary-page" aria-label={title}>
      <header className="secondary-page-header">
        <div className="secondary-breadcrumb">
          {team && <ViewGlyph className="secondary-team-icon" color={team.color} icon={team.icon || "Team"} />}
          <h1>{title}</h1>
          {team && <><ChevronRight aria-hidden size={14} /><span data-i18n-ignore>{team.name}</span></>}
        </div>
        <div className="secondary-header-actions" aria-hidden="true" />
      </header>
      {kind === "diary" && <DiaryPage data={data} onReload={props.onReload} />}
      {(kind === "meeting" || kind === "meetings") && (
        <MeetingPage data={data} meetingId={props.meetingId} onNavigate={props.onNavigate} />
      )}
      {(kind === "automations" || kind === "automation-new" || kind === "automation-detail" || kind === "automation-runs") && (
        <AutomationPage {...props} />
      )}
      {(kind === "team-updates" || kind === "team-update") && team && <TeamUpdates data={data} team={team} single={kind === "team-update"} onNavigate={props.onNavigate} />}
      {(kind === "team-resources" || kind === "team-links") && team && <ResourcesPage key={`${data.workspace.urlKey}:${team.id}`} workspaceKey={data.workspace.urlKey} team={team} linksOnly={kind === "team-links"} />}
      {kind === "release-note" && <ReleaseNotePage data={data} note={props.releaseNote} />}
      {kind === "label" && <LabelPage data={data} labelName={props.resourceName} groupId={props.groupId} resourceId={props.resourceId} resourceType={props.resourceType} onReload={props.onReload} />}
    </main>
  );
}



function AutomationPage({ data, kind, workflowId, workflowRunId, editing, onReload, onNavigate }: Props) {
  const { t, formatDate } = useI18n();
  const [workflows, setWorkflows] = useState<WorkflowDefinition[]>(data.workflowDefinitions ?? []);
  const [runs, setRuns] = useState<WorkflowRun[]>([]);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState("");
  const [name, setName] = useState("");
  const [description, setDescription] = useState("");
  const [ownerId, setOwnerId] = useState(data.viewer.id);
  const [trustedSourceKeys, setTrustedSourceKeys] = useState<string[]>([]);
  const [trustedSourcesMode, setTrustedSourcesMode] = useState(data.workspaceSettings.trustedSourcesMode ?? "none");
  const [trustedSourcesAllowlist, setTrustedSourcesAllowlist] = useState<string[]>(data.workspaceSettings.trustedSourcesAllowlist ?? []);
  const selected = workflowId ? workflows.find(item => item.id === workflowId) : undefined;
  const integrationServices = Array.from(new Set([
    ...(data.integrationConnections ?? []).map(item => item.provider).filter(Boolean),
    "email",
  ]));
  // Re-seed local copies when the incoming data changes (adjusting state while rendering, not in an effect).
  const [seededDefinitions, setSeededDefinitions] = useState(data.workflowDefinitions);
  if (seededDefinitions !== data.workflowDefinitions) {
    setSeededDefinitions(data.workflowDefinitions);
    setWorkflows(data.workflowDefinitions ?? []);
  }
  const [seededSources, setSeededSources] = useState({ mode: data.workspaceSettings.trustedSourcesMode, allowlist: data.workspaceSettings.trustedSourcesAllowlist });
  if (seededSources.mode !== data.workspaceSettings.trustedSourcesMode || seededSources.allowlist !== data.workspaceSettings.trustedSourcesAllowlist) {
    setSeededSources({ mode: data.workspaceSettings.trustedSourcesMode, allowlist: data.workspaceSettings.trustedSourcesAllowlist });
    setTrustedSourcesMode(data.workspaceSettings.trustedSourcesMode ?? "none");
    setTrustedSourcesAllowlist(data.workspaceSettings.trustedSourcesAllowlist ?? []);
  }
  const [seededWorkflow, setSeededWorkflow] = useState<{ selected: WorkflowDefinition | undefined; viewerId: string }>({ selected: undefined, viewerId: data.viewer.id });
  if (seededWorkflow.selected !== selected || seededWorkflow.viewerId !== data.viewer.id) {
    setSeededWorkflow({ selected, viewerId: data.viewer.id });
    if (selected) {
      setName(selected.name);
      setDescription(selected.description ?? "");
      setOwnerId(selected.ownerId || selected.creatorId || data.viewer.id);
      setTrustedSourceKeys(selected.trustedSourceKeys ?? []);
    }
  }
  useEffect(() => { if (kind === "automation-runs" || selected) void listWorkflowRuns(selected?.id).then(setRuns).catch(() => setError(t("Could not load automation runs"))); }, [kind, selected, t]);

  const persistAllowlist = (next: { trustedSourcesMode: "none" | "allowlist"; trustedSourcesAllowlist: string[] }) => {
    setTrustedSourcesMode(next.trustedSourcesMode);
    setTrustedSourcesAllowlist(next.trustedSourcesAllowlist);
    void updateWorkspacePreferences({
      trustedSourcesMode: next.trustedSourcesMode,
      trustedSourcesAllowlist: next.trustedSourcesAllowlist,
    }).catch(cause => setError(cause instanceof Error ? cause.message : t("Could not update trusted sources")));
  };
  const retryRun = async (id: string) => {
    try {
      const run = await retryWorkflowRun(id);
      setRuns(current => [run, ...current.filter(item => item.id !== run.id)]);
      refreshAfterConfirmedWrite(() => listWorkflowRuns(selected?.id ?? workflowId).then(setRuns));
    } catch (cause) {
      setError(cause instanceof Error ? cause.message : t("Could not retry automation"));
    }
  };

  const save = async () => {
    if (!name.trim()) return;
    setSaving(true); setError("");
    try {
      await createWorkflowDefinition({
        name: name.trim(),
        trigger: "manual",
        conditions: {},
        actions: [{ type: "notify", config: { message: "Automation created" } }],
        enabled: true,
        ownerId,
        trustedSourceKeys,
      });
      refreshAfterConfirmedWrite(onReload);
      setName("");
    } catch (cause) {
      setError(cause instanceof Error ? cause.message : t("Could not create automation"));
    } finally {
      setSaving(false);
    }
  };

  if (kind === "automation-new") {
    return (
      <section className="secondary-content">
        <div className="secondary-section-heading">
          <div>
            <h2>{t("New automation")}</h2>
            <p>{t("Run actions when work changes in Flow.")}</p>
          </div>
        </div>
        <label className="secondary-field">
          <span>{t("Name")}</span>
          <input value={name} onChange={event => setName(event.target.value)} placeholder={t("Automation name")} autoFocus />
        </label>
        <div className="secondary-field">
          <AutomationOwnerSelect
            ownerId={ownerId}
            users={data.users}
            viewer={data.viewer}
            viewerRole={data.viewerRole}
            onChangeOwner={setOwnerId}
          />
        </div>
        <AutomationTrustedSourceEditor
          users={data.users}
          integrationServices={integrationServices}
          policySourceKeys={trustedSourceKeys}
          trustedSourcesMode={trustedSourcesMode}
          trustedSourcesAllowlist={trustedSourcesAllowlist}
          onPolicyKeysChange={setTrustedSourceKeys}
          onAllowlistChange={persistAllowlist}
        />
        <div className="secondary-callout">
          <Settings2 size={16} />
          <span>{t("Manual trigger. Add conditions and actions after creating this rule.")}</span>
        </div>
        {error && <div className="secondary-error" role="alert">{error}</div>}
        <div className="secondary-form-actions">
          <button type="button" className="secondary-secondary-button" onClick={() => setName("")}>{t("Cancel")}</button>
          <button type="button" className="secondary-primary-button" disabled={saving || !name.trim()} onClick={() => void save()}>
            {saving ? <GridLoader size={14} /> : <Check size={14} />}
            {t("Create automation")}
          </button>
        </div>
      </section>
    );
  }

  if (kind === "automation-detail" && selected && editing) {
    return (
      <section className="secondary-content">
        <div className="secondary-section-heading">
          <div>
            <h2>{t("Edit automation")}</h2>
            <p>{t("Update the automation name, owner, and trusted sources.")}</p>
          </div>
        </div>
        <label className="secondary-field">
          <span>{t("Name")}</span>
          <input value={name} onChange={event => setName(event.target.value)} />
        </label>
        <label className="secondary-field">
          <span>{t("Description")}</span>
          <input value={description} onChange={event => setDescription(event.target.value)} />
        </label>
        <div className="secondary-field">
          <AutomationOwnerSelect
            ownerId={ownerId}
            creatorId={selected.creatorId}
            users={data.users}
            viewer={data.viewer}
            viewerRole={data.viewerRole}
            onChangeOwner={setOwnerId}
          />
        </div>
        <AutomationTrustedSourceEditor
          users={data.users}
          integrationServices={integrationServices}
          policySourceKeys={trustedSourceKeys}
          trustedSourcesMode={trustedSourcesMode}
          trustedSourcesAllowlist={trustedSourcesAllowlist}
          onPolicyKeysChange={setTrustedSourceKeys}
          onAllowlistChange={persistAllowlist}
        />
        {error && <div className="secondary-error" role="alert">{error}</div>}
        <div className="secondary-form-actions">
          <button
            type="button"
            className="secondary-secondary-button"
            onClick={() => onNavigate(`/${data.workspace.urlKey}/automation/${encodeURIComponent(selected.id)}`)}
          >
            {t("Cancel")}
          </button>
          <button
            type="button"
            className="secondary-primary-button"
            disabled={saving || !name.trim()}
            onClick={() => void (async () => {
              setSaving(true); setError("");
              try {
                await updateWorkflowDefinition(selected.id, {
                  name: name.trim(),
                  description: description.trim(),
                  trigger: selected.trigger,
                  schedule: selected.schedule,
                  conditions: selected.conditions,
                  actions: selected.actions,
                  enabled: selected.enabled,
                  maxAttempts: selected.maxAttempts,
                  ownerId,
                  trustedSourceKeys,
                });
                refreshAfterConfirmedWrite(onReload);
                onNavigate(`/${data.workspace.urlKey}/automation/${encodeURIComponent(selected.id)}`);
              } catch (cause) {
                setError(cause instanceof Error ? cause.message : t("Could not update automation"));
              } finally {
                setSaving(false);
              }
            })()}
          >
            {saving ? <GridLoader size={14} /> : <Check size={14} />}
            {t("Save changes")}
          </button>
        </div>
      </section>
    );
  }

  if (kind === "automation-detail" && selected) {
    return (
      <section className="secondary-content">
        <div className="secondary-section-heading">
          <div>
            <h2>{selected.name}</h2>
            <p>{selected.description || t("Automation details")}</p>
          </div>
          <button
            type="button"
            className="secondary-primary-button"
            onClick={() => void runWorkflowDefinition(selected.id).then(run => {
              setRuns(current => [run, ...current.filter(item => item.id !== run.id)]);
              refreshAfterConfirmedWrite(onReload);
            }).catch(cause => setError(cause instanceof Error ? cause.message : t("Could not start automation")))}
          >
            <Play size={14} />
            {t("Run now")}
          </button>
        </div>
        <div className="secondary-detail-grid">
          <Detail label={t("Trigger")} value={selected.trigger} />
          <Detail label={t("Status")} value={selected.enabled ? t("Enabled") : t("Disabled")} />
          <Detail label={t("Actions")} value={String(selected.actions.length)} />
          <Detail label={t("Last run")} value={selected.lastRunAt ? formatDate(selected.lastRunAt, { dateStyle: "medium" }) : t("Never")} />
        </div>
        <div className="secondary-field" style={{ marginTop: 0, marginBottom: 18 }}>
          <AutomationOwnerSelect
            ownerId={selected.ownerId || selected.creatorId}
            creatorId={selected.creatorId}
            users={data.users}
            viewer={data.viewer}
            viewerRole={data.viewerRole}
            onChangeOwner={(nextOwner) => {
              void updateWorkflowDefinition(selected.id, {
                name: selected.name,
                description: selected.description,
                trigger: selected.trigger,
                schedule: selected.schedule,
                conditions: selected.conditions,
                actions: selected.actions,
                enabled: selected.enabled,
                maxAttempts: selected.maxAttempts,
                ownerId: nextOwner,
                trustedSourceKeys: selected.trustedSourceKeys,
              }).then(() => refreshAfterConfirmedWrite(onReload)).catch(cause => setError(cause instanceof Error ? cause.message : t("Could not update automation")));
            }}
          />
        </div>
        <AutomationTrustedSourceEditor
          users={data.users}
          integrationServices={integrationServices}
          policySourceKeys={selected.trustedSourceKeys}
          trustedSourcesMode={trustedSourcesMode}
          trustedSourcesAllowlist={trustedSourcesAllowlist}
          disabled={false}
          onPolicyKeysChange={(keys) => {
            void updateWorkflowDefinition(selected.id, {
              name: selected.name,
              description: selected.description,
              trigger: selected.trigger,
              schedule: selected.schedule,
              conditions: selected.conditions,
              actions: selected.actions,
              enabled: selected.enabled,
              maxAttempts: selected.maxAttempts,
              ownerId: selected.ownerId || selected.creatorId,
              trustedSourceKeys: keys,
            }).then(() => refreshAfterConfirmedWrite(onReload)).catch(cause => setError(cause instanceof Error ? cause.message : t("Could not update automation")));
          }}
          onAllowlistChange={persistAllowlist}
        />
        {error && <div className="secondary-error" role="alert">{error}</div>}
        <RunsList runs={runs} workflowRunId={workflowRunId} onRetry={id => void retryRun(id)} />
      </section>
    );
  }

  if (kind === "automation-runs") {
    return (
      <section className="secondary-content">
        <div className="secondary-section-heading">
          <div>
            <h2>{t("Automation runs")}</h2>
            <p>{t("Execution history and retry status")}</p>
          </div>
          <button type="button" className="secondary-icon-button" onClick={() => void listWorkflowRuns(workflowId).then(setRuns)} aria-label={t("Refresh")} title={t("Refresh")}>
            <RefreshCw size={15} />
          </button>
        </div>
        <RunsList runs={runs} workflowRunId={workflowRunId} onRetry={id => void retryRun(id)} />
      </section>
    );
  }

  return (
    <section className="secondary-content">
      <div className="secondary-section-heading">
        <div>
          <h2>{t("Automations")}</h2>
          <p>{t("Run durable automations on a schedule or when issues are created.")}</p>
        </div>
      </div>
      <div className="secondary-list">
        {workflows.map(item => (
          <a
            className="secondary-list-row"
            href={`/${data.workspace.urlKey}/automation/${encodeURIComponent(item.id)}`}
            onClick={event => { event.preventDefault(); onNavigate(`/${data.workspace.urlKey}/automation/${encodeURIComponent(item.id)}`); }}
            key={item.id}
          >
            <div className={`secondary-status-dot ${item.enabled ? "is-on" : ""}`} />
            <div className="secondary-row-main">
              <strong>{item.name}</strong>
              <small>{item.trigger} · {item.lastRunStatus || t("Never run")}</small>
            </div>
            <span className="secondary-row-meta">{item.lastRunAt ? formatDate(item.lastRunAt, { dateStyle: "medium" }) : ""}</span>
            <ChevronRight size={15} />
          </a>
        ))}
      </div>
      {!workflows.length && <EmptyState title={t("No automations yet")} body={t("Create an automation to automate repetitive work.")} />}
    </section>
  );
}

function RunsList({ runs, workflowRunId, onRetry }: { runs: WorkflowRun[]; workflowRunId?: string; onRetry: (id: string) => void }) { const { t, formatDate } = useI18n(); return <div className="secondary-list" role="list">{runs.map(run => <article className={`secondary-list-row ${run.id === workflowRunId ? "is-selected" : ""}`} key={run.id}><div className={`secondary-status-dot ${run.status === "succeeded" ? "is-on" : run.status === "failed" ? "is-failed" : ""}`} /><div className="secondary-row-main"><strong>{run.status === "failed" ? t("Failed") : run.status === "succeeded" ? t("Succeeded") : t("Running")}</strong><small>{formatDate(run.startedAt, { dateStyle: "medium", timeStyle: "short" })}</small></div>{run.error && <span className="secondary-row-error">{run.error}</span>}{run.status === "failed" && <button className="secondary-icon-button" type="button" onClick={() => onRetry(run.id)} aria-label={t("Retry")} title={t("Retry")}><RefreshCw size={14} /></button>}</article>)}{!runs.length && <EmptyState title={t("No runs yet")} body={t("Run this automation to see execution history.")} />}</div>; }


function TeamUpdates({ data, team, single, onNavigate: _onNavigate }: { data: BootstrapData; team: Team; single: boolean; onNavigate: (path: string) => void }) { const { t, formatDate } = useI18n(); const projects = data.projects.filter(project => project.teamIds.includes(team.id)); useRequestEntityUpdates('project', projects.map(project => project.id), 'team'); const updates = projects.flatMap(project => (data.projectUpdates[project.id] || []).map(update => ({ update, project }))).sort((a, b) => b.update.createdAt.localeCompare(a.update.createdAt)); const visible = single ? updates.slice(0, 1) : updates; return <section className="secondary-content"><div className="secondary-section-heading"><div><h2>{t("Team updates")}</h2><p>{t("Share progress, decisions, and risks with your team.")}</p></div></div><div className="secondary-list">{visible.map(({ update, project }) => { const author = update.user?.displayName || update.user?.name || t("Unknown"); return <article className="secondary-update-card" key={update.id}><div className="secondary-update-head"><strong data-i18n-ignore>{project.name}</strong><span>{formatDate(update.createdAt, { dateStyle: "medium" })}</span></div><p>{update.body || t("No update text")}</p><div className="secondary-update-foot"><UserAvatar name={author} avatarUrl={update.user?.avatarUrl} userId={update.user?.id} /><span>{author}</span><span className="secondary-health">{update.health}</span><MessageSquare size={13} />{update.comments?.length ?? 0}</div></article>; })}</div>{!visible.length && <EmptyState title={t("No updates yet")} body={t("Project updates for this team will appear here.")} />}</section>; }

function ResourcesPage({ workspaceKey, team, linksOnly }: { workspaceKey: string; team: Team; linksOnly: boolean }) {
  const { t } = useI18n();
  const [resources, setResources] = useState<TeamPinnedResource[]>([]);
  const [sections, setSections] = useState<TeamResourceSection[]>([]);
  const [url, setUrl] = useState("");
  const [loading, setLoading] = useState(true);
  const [saving, setSaving] = useState(false);
  useEffect(() => {
    const controller = new AbortController();
    void fetchTeamResources(workspaceKey, team.id, controller.signal).then(result => {
      if (controller.signal.aborted) return;
      setResources(result.resources);
      setSections(result.sections);
    }).catch(() => undefined).finally(() => { if (!controller.signal.aborted) setLoading(false); });
    return () => controller.abort();
  }, [team.id, workspaceKey]);

  const filtered = linksOnly ? resources.filter(resource => resource.resourceType === "link") : resources;
  const add = async () => {
    const link = url.trim();
    if (!link || loading || saving) return;
    setSaving(true);
    try {
      const saved = await pinTeamResource(team.id, { resourceType: "link", title: resourceLinkName(link), url: link, sectionId: sections[0]?.id });
      setResources(current => [...current.filter(item => item.id !== saved.id), saved]);
      setUrl(current => current === url ? "" : current);
      publishTeamResourcesChange({ teamId: team.id, upsert: [saved] });
    } catch (error) {
      toast.error(error instanceof Error ? error.message : t("Could not add link"));
    } finally { setSaving(false); }
  };

  return <section className="secondary-content">
    <div className="secondary-section-heading"><div><h2>{linksOnly ? t("Team links") : t("Team resources")}</h2><p>{t("Add documents and links. Organize by creating sections.")}</p></div></div>
    <div className="secondary-resource-add">
      <Link2 size={14} />
      <input value={url} onChange={event => setUrl(event.target.value)} onKeyDown={event => { if (event.key === "Enter") void add(); }} placeholder={t("Paste a link…")} />
      <button type="button" className="secondary-primary-button" disabled={loading || saving || !url.trim()} onClick={() => void add()}><Plus size={14} />{t("Add")}</button>
    </div>
    {loading ? <div className="secondary-loading"><GridLoader size={16} />{t("Loading…")}</div> : <div className="secondary-list">
      {filtered.map(resource => <a className="secondary-list-row" href={resource.url || undefined} target={resource.url ? "_blank" : undefined} rel={resource.url ? "noreferrer" : undefined} key={resource.id}>
        <div className="secondary-row-icon">{resource.resourceType === "document" ? <FileText size={16} /> : <Link2 size={16} />}</div>
        <div className="secondary-row-main"><strong>{resourceDisplayTitle({ type: resource.resourceType, title: resource.title, url: resource.url ?? "" })}</strong><small>{resource.resourceType === "document" ? t("Document") : resource.url}</small></div>
        {resource.url && <ExternalLink size={14} />}
      </a>)}
    </div>}
    {!loading && !filtered.length && <EmptyState title={t("No resources yet")} body={t("Pin a document or add a link for your team.")} />}
  </section>;
}

function ReleaseNotePage({ data, note }: { data: BootstrapData; note?: ReleaseNote }) { const { t, formatDate } = useI18n(); const item = note || data.releaseNotes[0]; if (!item) return <section className="secondary-content"><EmptyState title={t("Release note not found")} body={t("This release note is no longer available.")} /></section>; return <article className="secondary-content release-note-content"><div className="release-note-meta">{item.publishedAt ? t("Published") : t("Draft")} · {formatDate(item.updatedAt, { dateStyle: "medium" })}</div><h2>{item.title}</h2><div className="release-note-body">{item.body}</div><div className="release-note-author"><UserAvatar name={item.creator.displayName || item.creator.name} avatarUrl={item.creator.avatarUrl} userId={item.creator.id} /><span>{item.creator.displayName || item.creator.name}</span></div></article>; }

function LabelPage({ data, labelName, groupId, resourceId, resourceType = "issue", onReload }: { data: BootstrapData; labelName?: string; groupId?: string; resourceId?: string; resourceType?: "issue" | "project" | "initiative"; onReload?: () => Promise<void> }) {
  const { t } = useI18n();
  const [search, setSearch] = useState("");
  const [triageOnly, setTriageOnly] = useState(false);
  const single = groupId ? undefined : linkedLabel(data.labels, resourceType, labelName ?? "", resourceId);
  const group = single || resourceId ? undefined : data.labelGroups.find(item => item.resourceType === resourceType && (groupId ? item.id === groupId : item.name.toLowerCase() === labelName?.toLowerCase()));
  const label = single ?? group;
  const ids = useMemo(() => new Set(group ? data.labels.filter(item => item.groupId === group.id).map(item => item.id) : single ? [single.id] : []), [data.labels, group, single]);
  const projects = useMemo(() => {
    if (!ids.size) return [];
    return filterLabelItems(data.projects.filter(project => project.labelIds.some(id => ids.has(id))).map(project => ({ ...project, title: project.name })), { search, triageOnly: false, resourceType });
  }, [data.projects, ids, resourceType, search]);
  const initiatives = useMemo(() => {
    if (!ids.size) return [];
    return filterLabelItems(data.initiatives.filter(initiative => initiative.labelIds.some(id => ids.has(id))).map(initiative => ({ ...initiative, title: initiative.name })), { search, triageOnly: false, resourceType });
  }, [data.initiatives, ids, resourceType, search]);
  if (!label) return <section className="secondary-content"><EmptyState title={t("Label not found")} body={t("This label is no longer available.")} /></section>;
  const rows = resourceType === "project"
    ? projects.map(project => <article className="secondary-list-row" key={project.id}><div className="secondary-row-icon"><FileText size={16} /></div><div className="secondary-row-main"><strong data-i18n-ignore>{project.name}</strong><small>{t("Project")}</small></div></article>)
    : resourceType === "initiative"
      ? initiatives.map(initiative => <article className="secondary-list-row" key={initiative.id}><div className="secondary-row-icon"><FileText size={16} /></div><div className="secondary-row-main"><strong data-i18n-ignore>{initiative.name}</strong><small>{t("Initiative")}</small></div></article>)
      : [];
  return <section className="secondary-content">
    <LabelPageToolbar group={Boolean(group)} data={data} label={label} resourceType={resourceType} search={search} triageOnly={triageOnly} onReload={onReload} onSearchChange={setSearch} onTriageOnlyChange={setTriageOnly} />
    <div className="secondary-list">{rows}</div>
    {!rows.length && <EmptyState title={t("No items with this label")} body={t("Items using this label will appear here.")} />}
  </section>;
}

function Detail({ label, value }: { label: string; value: string }) { return <div className="secondary-detail"><span>{label}</span><strong>{value}</strong></div>; }
function EmptyState({ title, body }: { title: string; body: string }) { return <div className="secondary-empty"><div className="secondary-empty-icon"><FileText size={20} /></div><h3>{title}</h3><p>{body}</p></div>; }
