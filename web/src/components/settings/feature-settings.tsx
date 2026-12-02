import { refreshAfterConfirmedWrite } from '@/lib/confirmed-write'
import { useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { useResetOnChange } from '@/hooks/use-reset-on-change'
import { canCreateReleasePipeline } from '@/lib/settings-access';
import {
  ArrowUpRight,
  ChevronRight,
  Search,
  Smile,
  Tag,
  type LucideIcon,
} from "lucide-react";
import { toast } from "@/lib/toast";
import { IntegrationBrandIcon } from './integration-brand-icon';
import { DesktopIntegrations } from './desktop-integrations';
import { useDesktopSettings } from '@/hooks/use-desktop-settings';
import {
  integrationDisplayName,
  INTEGRATION_SUBTYPES,
  isInstalledIntegrationConnection,
  primaryIntegrations,
} from '@/lib/integration-catalog';
import {
  DEFAULT_REPOSITORY_ACCESS,
  type RepositoryAccessSettings,
} from '@/lib/code-access';
import { countLabelsByResource } from '@/lib/resource-counts';

import { Dialog, DialogContent, DialogTitle } from "@/components/ui/dialog";
import { useI18n } from "@/i18n/i18n";
import { DocumentTemplateEditor, DocumentTemplateRow } from "@/components/documents/document-template-editor";
import { TemplateListCard } from "./issue-template-settings";
import {
  createCustomEmoji,
  updateCustomEmoji,
  updateWorkspacePreferences, getLoopConfig, updateLoopSettings,
} from "@/lib/api";
import { loopsPath, newReleasePipelinePath, releasePipelinePath, type SettingsPageId, type IntegrationProvider } from "@/lib/app-routes";
import { DeletedPipelineRows, PipelinesEmptyState, PipelineSettingsRows } from "@/components/releases/pipeline-settings-list";
import { RELEASES_DOCS_URL } from "@/components/releases/pipeline-settings-model";
import { persistUserSettings } from "@/lib/settings-persistence";
import { confirmAction } from "@/components/ui/action-dialog-service";
import { useLocation, useNavigate } from "react-router-dom";
import type {
  BootstrapData, CustomEmoji, DocumentTemplate, FeatureSettings,
  ReleasePipeline, WorkspaceSettings,
} from "@/types/flow";

import { keepMentionMenuOpen } from "./mention-field-host";
import "./feature-settings.css";
import { FeatureButton, FeatureCard, FeatureRow, FeatureSection, FeatureSelect, FeatureShell, Toggle } from "./feature-primitives";
import { AiAgentSettings, AiSettingsHub, CodeIntelligenceSettings, InstalledAgentsSettings, ResolvedSummariesSettings, TriageIntelligenceSettings, UpdateGuidanceSettings, type AiPageProps } from "./ai-settings-pages";
import { SlackUpdates } from "./slack-updates";
import { chatPlatformOf, useChatPlatform } from "@/lib/chat-platform";
import { AsksSettingsPage } from "./asks-settings";
import { AgentTrustedSourcesSettings } from "./agent-trusted-sources-settings";
import { CodingSessionsSettings } from "./coding-sessions/coding-sessions-settings";
import { CustomerRequestsSettings } from "./customer-requests-settings";
import { FlowGlyph } from '@/components/ui/menu-glyphs'
import { LoopCodeAccessSection } from './coding-sessions/loop-code-access'
import { withTrashRetention } from '@/lib/trash-retention'

type FeaturePageId = Extract<SettingsPageId, "ai"|"ai-agent"|"code-intelligence"|"triage-intelligence"|"ai-summaries"|"ai-updates"|"installed-agents"|"loops"|"coding-sessions"|"coding-environments"|"initiatives"|"documents"|"customer-requests"|"releases"|"pulse"|"asks"|"emojis"|"integrations">;
type Props = { page: FeaturePageId; data: BootstrapData; onCreateReleasePipeline: () => void; onOpenReleasePipeline: (pipeline:ReleasePipeline) => void; onOpenIntegration:(provider:IntegrationProvider|string)=>void; onReload: () => Promise<void>; onNavigateSettings?: (page: SettingsPageId) => void; onOpenAsksSlack?: (integrationId: string) => void; onOpenAsksEmailIntake?: (addressId?: string) => void };

const DEFAULT_FEATURE_SETTINGS: FeatureSettings = {
  initiativeUpdateSchedule: "none",
  initiativeUpdateFrequencyWeeks: 0,
  initiativeUpdateWeekday: 4,
  initiativeUpdateHour: 14,
  customerRevenueFormat: "annual",
  customerRevenueCurrency: "USD",
  customerManualEdits: true,
  customerStatuses: [
    { id: "active", name: "Active", color: "#5e6ad2" },
    { id: "prospect", name: "Prospect", color: "#4cb782" },
    { id: "churned", name: "Churned", color: "#eb5757" },
    { id: "lost", name: "Lost", color: "#f2994a" },
  ],
  customerTiers: [], customerExcludedDomains: [], customerGenericDomains: [],
  pulseWorkspaceSchedule: "daily", asksEmailAddresses: [], asksSlackChannels: [],
  repositoryAccess: { ...DEFAULT_REPOSITORY_ACCESS },
  triageIntelligence: {
    assigneeAction: "suggest",
    projectAction: "suggest",
    labelAction: "suggest",
    teamAction: "suggest",
    duplicateAction: "suggest",
    relatedAction: "suggest",
  },
};

const INITIATIVE_FREQUENCY_OPTIONS = Array.from({ length: 9 }, (_, frequency) => ({
  value: String(frequency),
  label: frequency === 0 ? "No expectation for updates" : frequency === 1 ? "Every week" : `Every ${frequency} weeks`,
}));
const INITIATIVE_WEEKDAYS = ["Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday", "Sunday"];
const INITIATIVE_HOURS = Array.from({ length: 24 }, (_, hour) => ({ value: String(hour), label: `${String(hour).padStart(2, "0")}:00 - ${String((hour + 1) % 24).padStart(2, "0")}:00` }));

export function FeatureSettingsPage({ page, data, onCreateReleasePipeline, onOpenReleasePipeline, onOpenIntegration, onReload, onNavigateSettings, onOpenAsksSlack, onOpenAsksEmailIntake }: Props) {
  const [busy, setBusy] = useState(false);
  const saving = useRef(false);
  const [savedSettings, setSavedSettings] = useState<{ workspace: string; value: WorkspaceSettings }>();
  const settings = useMemo(() => normalizeSettings(savedSettings?.workspace === data.workspace.urlKey ? savedSettings.value : data.workspaceSettings), [savedSettings, data.workspace.urlKey, data.workspaceSettings]);
  useResetOnChange([data.workspace.urlKey, data.workspaceSettings], () => setSavedSettings(undefined))
  const save = async (next: Parameters<typeof updateWorkspacePreferences>[0]) => {
    if (saving.current || page === 'asks' && !['admin', 'owner'].includes(data.viewerRole)) return;
    saving.current = true;
    setBusy(true);
    const workspace = data.workspace.urlKey;
    const before = settings;
    setSavedSettings({ workspace, value: { ...settings, ...next, featureFlags: { ...settings.featureFlags, ...next.featureFlags }, featureSettings: { ...settings.featureSettings, ...next.featureSettings } } });
    try { const updated = await updateWorkspacePreferences(next, workspace); setSavedSettings({ workspace, value: updated }); }
    catch (error) { setSavedSettings({ workspace, value: before }); toast.error(message(error)); }
    finally { saving.current = false; setBusy(false); }
  };
  const setEnabled = (id: string, value: boolean) => save({ featureFlags: { [id]: value } });
  const setFeature = <K extends keyof FeatureSettings>(key: K, value: FeatureSettings[K]) =>
    save({ featureSettings: { [key]: value } });

  // coding sessions (track F): the settings page, the legacy environments redirect and the environment editor.
  if (page === "coding-sessions" || page === "coding-environments") return <CodingSessionsSettings page={page} data={data} settings={settings} disabled={busy || !['admin','owner'].includes(data.viewerRole)} onToggleEnabled={value => setEnabled("coding-sessions", value)} onNavigateSettings={onNavigateSettings} onOpenIntegration={onOpenIntegration} />;
  if (AI_PAGES[page]) {
    const Page = AI_PAGES[page];
    return <Page data={data} settings={settings} busy={busy || !['admin','owner'].includes(data.viewerRole)} setEnabled={setEnabled} setFeature={setFeature} save={save} onReload={onReload} onOpenIntegration={onOpenIntegration} onNavigateSettings={onNavigateSettings}/>;
  }
  if (page === "loops") return <LoopsFeatureSettings data={data} settings={settings} busy={busy || !['admin','owner'].includes(data.viewerRole)} setEnabled={setEnabled} setFeature={setFeature} onSaveWorkspace={save} onReload={onReload}/>;
  if (page === "initiatives") return <InitiativesFeatureSettings data={data} settings={settings} busy={busy} setEnabled={setEnabled} onScheduleChange={schedule => save({ featureSettings: { initiativeUpdateSchedule: initiativeScheduleValue(schedule.frequency), initiativeUpdateFrequencyWeeks: schedule.frequency, initiativeUpdateWeekday: schedule.weekday, initiativeUpdateHour: schedule.hour } })} onReload={onReload} onNavigateLabels={() => onNavigateSettings?.("initiative-labels")}/>;
  if (page === "documents") return <DocumentsPage data={data} onReload={onReload}/>;
  if (page === "customer-requests") return <CustomerRequestsPage data={data} settings={settings} busy={busy} setEnabled={setEnabled} setFeature={setFeature} onReload={onReload}/>;
  if (page === "releases") return <ReleasesFeatureSettings data={data} onCreate={onCreateReleasePipeline} onOpen={onOpenReleasePipeline} onReload={onReload}/>;
  if (page === "pulse") return <PulseFeatureSettings data={data} settings={settings} rawWorkspaceSchedule={(savedSettings?.workspace === data.workspace.urlKey ? savedSettings.value : data.workspaceSettings).featureSettings?.pulseWorkspaceSchedule} busy={busy} onSave={save}/>;
  if (page === "asks") return <AsksSettingsPage data={data} settings={settings} busy={busy || !['admin', 'owner'].includes(data.viewerRole)} setEnabled={setEnabled} setFeature={setFeature} onReload={onReload} onOpenSlack={onOpenAsksSlack} onOpenEmailIntake={onOpenAsksEmailIntake}/>;
  if (page === "emojis") return <EmojisPage data={data} onReload={onReload}/>;
  return <IntegrationsPage data={data} onOpen={onOpenIntegration} onReload={onReload}/>;
}

/** Settings › AI & agents and its sub-pages. */
const AI_PAGES: Partial<Record<FeaturePageId, (props: AiPageProps) => ReactNode>> = {
  ai: AiSettingsHub,
  "ai-agent": AiAgentSettings,
  "code-intelligence": CodeIntelligenceSettings,
  "triage-intelligence": TriageIntelligenceSettings,
  "ai-summaries": ResolvedSummariesSettings,
  "ai-updates": UpdateGuidanceSettings,
  "installed-agents": InstalledAgentsSettings,
};

function LoopsFeatureSettings({data,settings,busy,setEnabled,setFeature,onSaveWorkspace,onReload}:{data:BootstrapData;settings:WorkspaceSettings;busy:boolean;onReload:()=>Promise<void>;setEnabled:(id:string,value:boolean)=>void;setFeature:<K extends keyof FeatureSettings>(key:K,value:FeatureSettings[K])=>void;onSaveWorkspace:(next:Parameters<typeof updateWorkspacePreferences>[0])=>Promise<void>}) {
  const navigate = useNavigate();
  const enabled = settings.featureFlags.loops ?? true;
  const repositoryAccess: RepositoryAccessSettings = { ...DEFAULT_REPOSITORY_ACCESS, ...(settings.featureSettings.repositoryAccess ?? {}) };
  return <FeatureShell title="Loops" description="Agent workflows that run on a schedule or on changes in your workspace.">
    <FeatureCard>
      <FeatureRow title="Enable Loops"><Toggle checked={enabled} disabled={busy} label="Enable Loops" onChange={value=>setEnabled("loops",value)}/></FeatureRow>
      <FeatureRow title="Loops" description="View all existing loops and create new ones"><FeatureButton disabled={!enabled} onClick={()=>navigate(loopsPath(data.workspace.urlKey))}>View loops</FeatureButton></FeatureRow>
    </FeatureCard>
    {enabled&&<FeatureSection title="Permissions">
      <FeatureCard>
        <FeatureRow title="Code Intelligence" description="Let Loops use Code Intelligence for workspace-connected repos"><Toggle checked={repositoryAccess.allowAutomationAccess} disabled={busy} label="Code Intelligence" onChange={value=>setFeature("repositoryAccess",{...repositoryAccess,allowAutomationAccess:value})}/></FeatureRow>
        <FeatureRow title="Allow external sources to trigger loops" description="Select which external sources can trigger loops"><Toggle checked={settings.externalLoopTriggers===true} disabled={busy} label="Allow external sources to trigger loops" onChange={value=>void onSaveWorkspace({externalLoopTriggers:value})}/></FeatureRow>
      </FeatureCard>
    </FeatureSection>}
    {enabled&&<LoopCodeAccessSection disabled={busy}/>}
    {enabled&&<LoopsWebSearchSettings busy={busy}/>}
    {enabled&&<AgentTrustedSourcesSettings data={data} settings={settings} disabled={busy} onReload={onReload} />}
  </FeatureShell>;
}

/** Web search availability comes from the server's provider; loops opt in per loop, Flow Agent chat per workspace. */
function LoopsWebSearchSettings({busy}:{busy:boolean}) {
  const { t } = useI18n();
  const [config,setConfig]=useState<Awaited<ReturnType<typeof getLoopConfig>>>();
  const [failed,setFailed]=useState(false);
  useEffect(()=>{let active=true;getLoopConfig().then(next=>active&&setConfig(next)).catch(()=>active&&setFailed(true));return()=>{active=false};},[]);
  useEffect(()=>{if(config&&window.location.hash==="#web-search")document.getElementById("web-search")?.scrollIntoView({block:"start"});},[config]);
  const setAgentWebSearch=async(value:boolean)=>{
    if(!config)return;
    const previous=config;
    setConfig({...config,agentWebSearch:value});
    try{setConfig(await updateLoopSettings({agentWebSearch:value}));}
    catch(error){setConfig(previous);toast.error(message(error));}
  };
  if(failed)return null;
  const available=config?.webSearchAvailable===true;
  return <div id="web-search"><FeatureSection title="Web search" description="Loops with Web search turned on can search the web and read pages to gather context.">
    <FeatureCard>
      <FeatureRow title="Web search provider" description={config===undefined?undefined:available?t("Configured ({provider})").replace("{provider}",() => config.webSearchProvider||t("custom")):"Web search isn't configured for this workspace. A server administrator can enable it by setting FLOW_WEB_SEARCH_PROVIDER (tavily, brave or searxng)."}>
        <span className={`feature-status${available?" is-on":""}`}>{t(config===undefined?"Checking…":available?"Available":"Not configured")}</span>
      </FeatureRow>
      <FeatureRow title="Web search in Flow Agent chat" description={config?.agentNativeWebSearch&&!available?"Flow Agent searches with the AI provider's built-in web search and reads pages it links to.":"Let Flow Agent search the web when answering in chat"}><Toggle checked={config?.agentWebSearch===true} disabled={busy||config===undefined} label="Web search in Flow Agent chat" onChange={value=>void setAgentWebSearch(value)}/></FeatureRow>
    </FeatureCard>
  </FeatureSection></div>;
}

function InitiativesFeatureSettings({data,settings,busy,setEnabled,onScheduleChange,onReload,onNavigateLabels}:{data:BootstrapData;settings:WorkspaceSettings;busy:boolean;setEnabled:(id:string,value:boolean)=>void;onScheduleChange:(schedule:{frequency:number;weekday:number;hour:number})=>void;onReload:()=>Promise<void>;onNavigateLabels:()=>void}) {
  const { t } = useI18n();
  const chat = useChatPlatform(data);
  const enabled = settings.featureFlags.initiatives ?? true;
  const canEditSchedule = ["owner", "admin"].includes(data.viewerRole) && !busy;
  const schedule = useMemo(() => ({
    frequency: settings.featureSettings.initiativeUpdateFrequencyWeeks ?? initiativeScheduleFrequency(settings.featureSettings.initiativeUpdateSchedule),
    weekday: settings.featureSettings.initiativeUpdateWeekday ?? 4,
    hour: settings.featureSettings.initiativeUpdateHour ?? 14,
  }), [settings.featureSettings.initiativeUpdateFrequencyWeeks, settings.featureSettings.initiativeUpdateHour, settings.featureSettings.initiativeUpdateSchedule, settings.featureSettings.initiativeUpdateWeekday]);
  const [editingSchedule, setEditingSchedule] = useState(false);
  const [draftSchedule, setDraftSchedule] = useState(schedule);
  useResetOnChange([editingSchedule, schedule], () => {
    if (!editingSchedule) setDraftSchedule(schedule);
  });
  const initiativeLabelCount = useMemo(
    () => countLabelsByResource(data.labels, "initiative"),
    [data.labels],
  );
  const scheduleSummary = initiativeScheduleSummary(draftSchedule, t);
  return <FeatureShell className="feature-initiatives-settings" title="Initiatives" description={<>{t("Initiatives group multiple projects that contribute toward the same strategic effort. Use initiatives to plan and coordinate larger streams of work and monitor their progress at scale.")} <a className="feature-docs-link" href="https://flow.app/docs/initiatives" rel="noreferrer" target="_blank">{t("Docs")}<ArrowUpRight size={11}/></a></>}>
    <FeatureCard><FeatureRow title="Enable Initiatives" description="Visible to all non-guest workspace members"><Toggle checked={enabled} disabled={busy} label="Enable Initiatives" onChange={value=>setEnabled("initiatives",value)}/></FeatureRow></FeatureCard>
    <FeatureSection title="Initiative updates" description={chat.provider
      ? <>{chat.format(t("Short status reports about the progress and health of your initiative. Updates are ideally written regularly by the owner of the initiative. Subscribers receive these updates directly in their inbox, and they are also posted to the {name} groups of the initiative's lead team."))}</>
      : "Short status reports about the progress and health of your initiative. Updates are ideally written regularly by the owner of the initiative. Subscribers receive these updates directly in their inbox. You can also configure a Slack channel where all initiative updates are posted."}>
      <div className={`feature-subsection${enabled ? "" : " is-disabled"}`} aria-disabled={!enabled}>
        <header><h3>{t("Update schedule")}</h3><p>{t("Configure how often updates are expected on initiatives. Initiative owners will receive reminders to post updates.")}</p></header>
        <FeatureCard>
          {editingSchedule ? (
            <div className="initiative-schedule-editor">
              <FeatureSelect label="Update frequency" value={String(draftSchedule.frequency)} options={INITIATIVE_FREQUENCY_OPTIONS} disabled={!canEditSchedule} onChange={value => setDraftSchedule(current => ({ ...current, frequency: Number(value) }))}/>
              {draftSchedule.frequency > 0 && <>
                <span>{t("on")}</span>
                <FeatureSelect label="Update weekday" value={String(draftSchedule.weekday)} options={INITIATIVE_WEEKDAYS.map((label, value) => ({ value: String(value), label }))} disabled={!canEditSchedule} onChange={value => setDraftSchedule(current => ({ ...current, weekday: Number(value) }))}/>
                <span>{t("between")}</span>
                <FeatureSelect label="Update time" value={String(draftSchedule.hour)} options={INITIATIVE_HOURS} disabled={!canEditSchedule} onChange={value => setDraftSchedule(current => ({ ...current, hour: Number(value) }))}/>
              </>}
              <span className="initiative-schedule-actions">
                <FeatureButton onClick={() => { setDraftSchedule(schedule); setEditingSchedule(false) }}>{t("Cancel")}</FeatureButton>
                <FeatureButton primary disabled={!canEditSchedule} onClick={() => { onScheduleChange(draftSchedule); setEditingSchedule(false) }}>{t("Save")}</FeatureButton>
              </span>
            </div>
          ) : (
            <div className="initiative-schedule-summary">
              <span>{t(scheduleSummary)}</span>
              <FeatureButton disabled={!canEditSchedule} onClick={() => { setDraftSchedule(schedule); setEditingSchedule(true) }}>{t("Edit")}</FeatureButton>
            </div>
          )}
        </FeatureCard>
      </div>
      <SlackUpdates
        data={data}
        kind="initiative"
        variant="card"
        disabled={!enabled}
        onReload={onReload}
      />
    </FeatureSection>
    <FeatureSection title="Labels">
      <FeatureCard>
        <button className="feature-navigation-row" disabled={!enabled} onClick={onNavigateLabels} type="button">
          <span className="feature-navigation-icon"><Tag size={17}/></span>
          <span className="feature-navigation-copy"><strong>{t("Initiative labels")}</strong><span>{t("Manage the labels that can be applied to initiatives in your workspace")}</span></span>
          <span className="feature-navigation-detail">{initiativeLabelCount} {t(initiativeLabelCount === 1 ? "label" : "labels")}</span>
          <ChevronRight size={15}/>
        </button>
      </FeatureCard>
    </FeatureSection>
  </FeatureShell>;
}

function DocumentsPage({data,onReload}:{data:BootstrapData;onReload:()=>Promise<void>}) {
  const { t } = useI18n();
  // `undefined` = list, `null` = a new template, a template = editing it. ⌘K's "Create new document template…" opens with ?newTemplate=1.
  const [editing,setEditing]=useState<DocumentTemplate|null|undefined>(()=>new URLSearchParams(window.location.search).has("newTemplate")?null:undefined);
  // Workspace templates apply to every team; team templates are managed in each team's settings.
  const templates=data.documentTemplates.filter(item=>!item.teamId);
  if (editing!==undefined) return <DocumentTemplateEditor data={data} teamId="" template={editing} backLabel="Documents" onClose={()=>setEditing(undefined)} onSaved={onReload}/>;
  return <div className="tpl-page" data-i18n-ignore>
    <header className="tpl-page-header"><h1>{t("Documents")}</h1></header>
    <section className="tpl-section">
      <h3>{t("Templates")}</h3>
      <p className="tpl-section-description">{t("These templates are available when creating documents for any team in the workspace. To create templates that only apply to specific teams, add them as team templates.")}{" "}<a className="tpl-docs-link" href="https://flow.app/docs/documents" target="_blank" rel="noopener noreferrer">{t("Docs")}</a></p>
      <TemplateListCard emptyLabel="No document templates" createLabel="Create new document template" onCreate={()=>setEditing(null)} count={templates.length} countLabel={t(templates.length===1?"1 document template":"{count} document templates").replace("{count}",() => String(templates.length))}>
        {templates.map(item=><DocumentTemplateRow key={item.id} template={item} onOpen={()=>setEditing(item)} onChanged={onReload}/>)}
      </TemplateListCard>
    </section>
  </div>;
}

function CustomerRequestsPage(props:{data:BootstrapData;settings:WorkspaceSettings;busy:boolean;setEnabled:(id:string,value:boolean)=>void;setFeature:<K extends keyof FeatureSettings>(key:K,value:FeatureSettings[K])=>void|Promise<void>;onReload:()=>Promise<void>}) {
  return <CustomerRequestsSettings {...props}/>;
}

/** The reference app's Settings › Releases: search, Active / Recently deleted filter, pipeline rows and the empty state. */
function ReleasesFeatureSettings({data,onCreate,onOpen,onReload}:{data:BootstrapData;onCreate:()=>void;onOpen:(pipeline:ReleasePipeline)=>void;onReload:()=>Promise<void>}) {
  const { locale, t } = useI18n();
  // The reference app labels the filter "Active"; the shared "Active" key means in-progress elsewhere in zh.
  const activeLabel=locale==="zh-CN"?t("Active pipelines"):"Active";
  const navigate = useNavigate();
  const location = useLocation();
  const [query,setQuery]=useState("");
  // Like the reference app, the filter lives in the URL (?display=deleted) so it survives reloads and toasts can link to it.
  const state:'active'|'deleted'=new URLSearchParams(location.search).get("display")==="deleted"?"deleted":"active";
  const setState=(next:'active'|'deleted')=>navigate({pathname:location.pathname,search:next==="deleted"?"?display=deleted":""},{replace:true});
  const needle=query.trim().toLocaleLowerCase();
  const pipelines=(data.releasePipelines??[]).filter(item=>item.name.toLocaleLowerCase().includes(needle));
  const deleted=data.trash.filter(item=>item.resourceType==='release_pipeline'&&item.title.toLocaleLowerCase().includes(needle));
  const docs=<a className="flow-pipelines-docs-link" href={RELEASES_DOCS_URL} target="_blank" rel="noreferrer">{t("Docs")}</a>;
  const description=state==="deleted"?withTrashRetention(t("Deleted pipelines are retained here for {days} days before being permanently deleted along with all their releases."),data):<>{t("Track which issues ship in each release.")} {docs}</>;
  const empty=state==="active"&&!(data.releasePipelines??[]).length;
  return <div className="feature-wide"><FeatureShell className="flow-pipelines-settings" title="Releases" description={description}><div className="feature-toolbar flow-pipelines-toolbar"><label><FlowGlyph name="search" size={16}/><input type="search" aria-label={t("Filter by pipeline name…")} placeholder={t("Filter by pipeline name…")} value={query} onChange={event=>setQuery(event.target.value)}/></label><FeatureSelect label="Pipeline status" value={state} options={[{value:"active",label:activeLabel,translate:false},{value:"deleted",label:"Recently deleted pipelines"}]} onChange={value=>setState(value as 'active'|'deleted')}/><span/>{state==="active"&&<FeatureButton primary disabled={!canCreateReleasePipeline(data)} onClick={onCreate}>New pipeline</FeatureButton>}</div>
    {empty?<PipelinesEmptyState/>:state==="active"?<PipelineSettingsRows data={data} pipelines={pipelines} filtering={Boolean(needle)} onClearFilter={()=>setQuery("")} onOpen={onOpen} onOpenReleases={pipeline=>navigate(releasePipelinePath(data.workspace.urlKey,pipeline.slugId))} onDuplicate={pipeline=>navigate(`${newReleasePipelinePath(data.workspace.urlKey)}?copyFrom=${encodeURIComponent(pipeline.slugId)}`)} onDeleted={onReload} onViewDeleted={()=>setState("deleted")}/>:<DeletedPipelineRows data={data} entries={deleted} filtering={Boolean(needle)} onRestored={onReload}/>}
  </FeatureShell></div>;
}

const PULSE_SCHEDULE_OPTIONS=[{value:"daily",label:"Daily"},{value:"weekly",label:"Weekly"},{value:"never",label:"Never"}];
type PulseSchedule="daily"|"weekly"|"never";
const pulseScheduleValue=(value:string|undefined):PulseSchedule|undefined=>value==="daily"||value==="weekly"||value==="never"?value:undefined;
/** The reference app's Settings > Features > Pulse: workspace switch, workspace default schedule, and the viewer's own schedule. */
function PulseFeatureSettings({data,settings,rawWorkspaceSchedule,busy,onSave}:{data:BootstrapData;settings:WorkspaceSettings;rawWorkspaceSchedule?:string;busy:boolean;onSave:(next:Parameters<typeof updateWorkspacePreferences>[0])=>Promise<void>}) {
  const {t}=useI18n();
  const isAdmin=["admin","owner"].includes(data.viewerRole);
  const enabled=settings.featureFlags.pulse??true;
  const workspaceSchedule=pulseScheduleValue(settings.featureSettings.pulseWorkspaceSchedule)??"daily";
  const stored=data.userSettings?.[data.viewer.id]?.pulseSchedule;
  const [personal,setPersonal]=useState<{workspace:string;value:PulseSchedule}>();
  const personalSchedule=(personal?.workspace===data.workspace.urlKey?personal.value:undefined)??pulseScheduleValue(stored)??workspaceSchedule;
  const description=settings.featureFlags.initiatives===false
    ?"Pulse centralizes all your project updates into a single feed. Members can choose to receive summary notifications daily or weekly."
    :"Pulse centralizes all your project and initiative updates into a single feed. Members can choose to receive summary notifications daily or weekly.";
  const setPulseEnabled=async(value:boolean)=>{
    if(!isAdmin)return;
    if(!value){
      if(!await confirmAction(t("Disable Pulse for entire workspace?"),{confirmLabel:t("Disable"),danger:true}))return;
      await onSave({featureFlags:{pulse:false}});
      return;
    }
    // The reference app: turning Pulse on gives the workspace a Daily summary schedule when none was chosen yet.
    await onSave(pulseScheduleValue(rawWorkspaceSchedule)?{featureFlags:{pulse:true}}:{featureFlags:{pulse:true},featureSettings:{pulseWorkspaceSchedule:"daily"}});
  };
  const setPersonalSchedule=async(value:string)=>{
    const next=pulseScheduleValue(value);
    if(!next)return;
    const workspace=data.workspace.urlKey;
    const before=personal;
    setPersonal({workspace,value:next});
    try{await persistUserSettings(workspace,data.viewer.id,{pulseSchedule:next});}
    catch(error){setPersonal(before);toast.error(error instanceof Error?error.message:t("Could not save Pulse schedule"));}
  };
  return <FeatureShell className="feature-pulse-settings" title="Pulse" description={description}>
    <FeatureCard><FeatureRow title="Enable Pulse" description="Workspace-wide feed of updates with optional summary notifications"><Toggle checked={enabled} disabled={busy||!isAdmin} label="Enable Pulse" onChange={value=>void setPulseEnabled(value)}/></FeatureRow></FeatureCard>
    {data.viewerRole!=="guest"&&<FeatureSection title="Summary notifications" description="Pulse summary notifications can be delivered in the mornings based on a set schedule" disabled={!enabled}><FeatureCard>
      <FeatureRow title="Default workspace schedule" description="Applies to all members who haven’t set their own preference"><FeatureSelect overlay label="Default workspace schedule" value={workspaceSchedule} options={PULSE_SCHEDULE_OPTIONS} disabled={busy||!enabled||!isAdmin} onChange={value=>void onSave({featureSettings:{pulseWorkspaceSchedule:value}})}/></FeatureRow>
      <FeatureRow title="Your personal schedule" description="Only applies to you, overriding the workspace default"><FeatureSelect overlay label="Your personal schedule" value={personalSchedule} options={PULSE_SCHEDULE_OPTIONS} disabled={!enabled} onChange={value=>void setPersonalSchedule(value)}/></FeatureRow>
    </FeatureCard></FeatureSection>}
  </FeatureShell>;
}
function EmojisPage({data,onReload}:{data:BootstrapData;onReload:()=>Promise<void>}) {
  const { t } = useI18n();
  const [query,setQuery]=useState(""); const [showArchived,setShowArchived]=useState(false); const [upload,setUpload]=useState<{name:string;imageUrl:string}|null>(null); const fileRef=useRef<HTMLInputElement>(null);
  const emojis=(data.customEmojis??[]).filter(item=>showArchived?Boolean(item.archivedAt):!item.archivedAt).filter(item=>item.name.includes(query.toLowerCase()));
  const choose=(file?:File)=>{if(!file)return;if(file.size>500_000){toast.error(t("Emoji images must be smaller than 500 KB"));return}const reader=new FileReader();reader.onload=()=>setUpload({name:file.name.replace(/\.[^.]+$/,"").toLowerCase().replace(/[^a-z0-9_-]+/g,"-"),imageUrl:String(reader.result)});reader.readAsDataURL(file)};
  const archive=async(item:CustomEmoji)=>{try{await updateCustomEmoji(item.id,{archived:!item.archivedAt});refreshAfterConfirmedWrite(onReload)}catch(error){toast.error(message(error))}};
  return <div className="feature-wide"><FeatureShell title="Emojis"><div className="feature-toolbar"><label><Search size={15}/><input type="search" aria-label={t("Filter by name")} placeholder={t("Filter by name…")} value={query} onChange={event=>setQuery(event.target.value)}/></label><FeatureSelect label="Emoji state" value={showArchived?"archived":"active"} options={[{value:"active",label:"Active emojis"},{value:"archived",label:"Archived"}]} onChange={value=>setShowArchived(value==="archived")}/><span/><input ref={fileRef} aria-label={t("Emoji image")} className="feature-file" type="file" accept="image/png,image/jpeg,image/gif,image/webp" onChange={event=>choose(event.target.files?.[0])}/><FeatureButton onClick={()=>fileRef.current?.click()}>Upload</FeatureButton></div>{emojis.length?<div className="feature-emoji-grid">{emojis.map(item=><div key={item.id}><img src={item.imageUrl} alt=""/><strong data-i18n-ignore>:{item.name}:</strong><span>{t("by")} <b data-i18n-ignore>{item.creator.displayName}</b></span><FeatureButton aria-label={`${t(item.archivedAt?"Restore":"Archive")}: ${item.name}`} onClick={()=>void archive(item)}>{item.archivedAt?"Restore":"Archive"}</FeatureButton></div>)}</div>:<FeatureEmpty icon={Smile} title={showArchived?"No archived emojis":"No emojis"}/>} {upload&&<EmojiDialog input={upload} onClose={()=>setUpload(null)} onReload={onReload}/>}</FeatureShell></div>;
}

function IntegrationsPage({data,onOpen}:{data:BootstrapData;onOpen:(provider:IntegrationProvider|string)=>void;onReload:()=>Promise<void>}) {
  const desktop = useDesktopSettings();
  const {t, formatDate}=useI18n();
  const [query,setQuery]=useState("");
  const [showAllEssentials, setShowAllEssentials] = useState(false);
  // Only integrations with a working backend are listed; placeholders are not.
  const catalog = primaryIntegrations(chatPlatformOf(data)).filter(item => item.availability === "supported");
  const normalized = query.trim().toLowerCase();
  // Authorized applications are not integrations; Settings › Applications lists them.
  if (desktop) return <DesktopIntegrations data={data} onOpen={onOpen}/>;
  const enabled = data.integrationConnections.filter(isInstalledIntegrationConnection)
    .map(connection => ({ connection, item: catalog.find(item => item.connectProvider === connection.provider) }))
    .filter((value): value is { connection: typeof value.connection; item: NonNullable<typeof value.item> } => Boolean(value.item));
  const essentialItems = [
    ...INTEGRATION_SUBTYPES.filter(item => item.category === "Essentials" && item.slug === "slack-asks"),
    ...["slack", "github"].map(slug => catalog.find(item => item.slug === slug)).filter((item): item is typeof catalog[number] => Boolean(item)),
    ...catalog.filter(item => item.category === "Essentials" && item.slug !== "slack" && item.slug !== "github"),
    ...INTEGRATION_SUBTYPES.filter(item => item.category === "Essentials" && item.slug !== "slack-asks"),
  ];
  const visibleEssentials = normalized
    ? [...catalog, ...INTEGRATION_SUBTYPES].filter(item => `${item.name} ${integrationDisplayName(item, t)} ${t(item.description)}`.toLowerCase().includes(normalized))
    : essentialItems;
  const renderRow = (item: typeof essentialItems[number], connection?: BootstrapData["integrationConnections"][number]) => {
    const provider = item.connectProvider;
    const brandProvider = provider ?? (item.parentSlug ? catalog.find(entry => entry.slug === item.parentSlug)?.connectProvider : undefined);
    const target = provider ?? item.slug;
    const name = integrationDisplayName(item, t);
    const date = connection?.createdAt ? formatDate(connection.createdAt, { month: "short", day: "numeric" }) : "";
    return <li key={`${item.slug}-${connection?.id ?? "catalog"}`} className="mobile-integration-row" data-provider={provider ?? item.slug}>
      <button type="button" onClick={() => onOpen(target)} aria-label={name}>
        <span className="mobile-integration-row-main">
          <span className="mobile-integration-icon" aria-hidden="true">{brandProvider && <IntegrationBrandIcon provider={brandProvider} size={32} />}</span>
          <span className="mobile-integration-row-copy"><span>{name}</span>{connection && <small>{t("Enabled by")} {data.viewer.displayName}{date ? ` ${t("on")} ${date}` : ""}</small>}</span>
        </span>
        <MobileIntegrationChevron />
      </button>
    </li>;
  };
  const renderCard = (items: typeof essentialItems, className: string, limit?: number) => {
    const shown = limit ? items.slice(0, limit) : items;
    const rest = Math.max(0, items.length - shown.length);
    const showConnections = className.includes("enabled");
    return <div className={`mobile-integration-card-list ${className}`}><ul>{shown.map(item => renderRow(item, item.connectProvider && !(className.includes("essentials") && item.slug === "slack") && (showConnections || item.connectProvider === "github" || item.connectProvider === "slack") ? data.integrationConnections.find(connection => connection.provider === item.connectProvider) : undefined))}{rest > 0 && <li className="mobile-integration-more"><button type="button" onClick={() => setShowAllEssentials(true)}><span>{t("View {count} more").replace("{count}", () => String(rest))}</span></button></li>}</ul></div>;
  };
  return <div className="feature-integrations mobile-integrations"><FeatureShell title="Integrations" description="Enhance your Flow experience with a wide variety of add-ons and integrations">
    <div className="feature-integration-toolbar mobile-integrations-search"><div className="feature-integration-search"><FlowGlyph name="search" size={16}/><input aria-label={t("Search integrations")} placeholder={t("Search integrations")} value={query} onChange={event=>setQuery(event.target.value)}/></div></div>
    {!normalized && <section className="mobile-integrations-section mobile-integrations-section-enabled"><h3>{t("Enabled")}</h3>{renderCard(enabled.map(value => value.item), "mobile-integration-card-enabled")}</section>}
    <section className="mobile-integrations-section mobile-integrations-section-essentials"><h3>{t("Essentials")}</h3>{renderCard(visibleEssentials, "mobile-integration-card-essentials", normalized || showAllEssentials ? undefined : 3)}</section>
    {normalized && !visibleEssentials.length && <FeatureEmpty icon={Search} title="No integrations found"/>}
  </FeatureShell></div>;
}

function MobileIntegrationChevron() {
  return <svg className="mobile-integration-chevron" width="16" height="16" viewBox="0 0 16 16" fill="currentColor" aria-hidden="true"><path d="M5.46967 11.4697C5.17678 11.7626 5.17678 12.2374 5.46967 12.5303C5.76256 12.8232 6.23744 12.8232 6.53033 12.5303L10.5303 8.53033C10.8207 8.23999 10.8236 7.77014 10.5368 7.47624L6.63419 3.47624C6.34492 3.17976 5.87009 3.17391 5.57361 3.46318C5.27713 3.75244 5.27128 4.22728 5.56054 4.52376L8.94583 7.99351L5.46967 11.4697Z" /></svg>;
}

function FeatureEmpty({icon:Icon,title,action}:{icon:LucideIcon;title:string;action?:ReactNode}) {const {t}=useI18n();return <div className="feature-empty"><Icon size={24}/><h3>{t(title)}</h3>{action}</div>}
function FeatureDialog({open,onClose,title,children}:{open:boolean;onClose:()=>void;title:string;children:ReactNode}) {const {t}=useI18n();return <Dialog open={open} onOpenChange={value=>!value&&onClose()}><DialogContent className="feature-dialog" onPointerDownOutside={keepMentionMenuOpen} onInteractOutside={keepMentionMenuOpen}><DialogTitle>{t(title)}</DialogTitle>{children}</DialogContent></Dialog>}
function FeatureDialogFooter({children}:{children:ReactNode}) {return <footer className="feature-dialog-footer">{children}</footer>}

function EmojiDialog({input,onClose,onReload}:{input:{name:string;imageUrl:string};onClose:()=>void;onReload:()=>Promise<void>}) {const {t}=useI18n();const [name,setName]=useState(input.name);const [busy,setBusy]=useState(false);const save=async()=>{setBusy(true);try{await createCustomEmoji({name,imageUrl:input.imageUrl});refreshAfterConfirmedWrite(onReload);onClose()}catch(error){toast.error(message(error))}finally{setBusy(false)}};return <FeatureDialog open onClose={onClose} title="Upload emoji"><div className="feature-emoji-preview"><img src={input.imageUrl} alt={t("Preview")}/></div><label>{t("Name")}<input aria-label={t("Name")} autoFocus value={name} onChange={event=>setName(event.target.value)}/></label><FeatureDialogFooter><span/><FeatureButton onClick={onClose}>Cancel</FeatureButton><FeatureButton primary disabled={busy||!name.trim()} onClick={()=>void save()}>Upload</FeatureButton></FeatureDialogFooter></FeatureDialog>}

function normalizeSettings(settings:WorkspaceSettings):WorkspaceSettings {return {...settings,featureFlags:settings.featureFlags??{},featureSettings:{...DEFAULT_FEATURE_SETTINGS,...(settings.featureSettings??{}),triageIntelligence:{...DEFAULT_FEATURE_SETTINGS.triageIntelligence,...(settings.featureSettings?.triageIntelligence??{})},customerStatuses:settings.featureSettings?.customerStatuses?.length?settings.featureSettings.customerStatuses:DEFAULT_FEATURE_SETTINGS.customerStatuses,customerTiers:settings.featureSettings?.customerTiers??[],customerExcludedDomains:settings.featureSettings?.customerExcludedDomains??[],customerGenericDomains:settings.featureSettings?.customerGenericDomains??[],asksEmailAddresses:settings.featureSettings?.asksEmailAddresses??[],asksSlackChannels:settings.featureSettings?.asksSlackChannels??[],repositoryAccess:{...DEFAULT_REPOSITORY_ACCESS,...(settings.featureSettings?.repositoryAccess??{})}}}}
function initiativeScheduleValue(frequency:number){return frequency<=0?"none":frequency===1?"weekly":frequency===2?"biweekly":"monthly"}
function initiativeScheduleFrequency(value:string){return value==="weekly"?1:value==="biweekly"?2:value==="monthly"?4:0}
function initiativeScheduleSummary(schedule:{frequency:number;weekday:number;hour:number},t:(value:string)=>string){
  if(schedule.frequency<=0)return t("No expectation for updates")
  const frequency=schedule.frequency===1?t("Every week"):t("Every {count} weeks").replace("{count}",() => String(schedule.frequency))
  const weekday=t(INITIATIVE_WEEKDAYS[schedule.weekday]??INITIATIVE_WEEKDAYS[4])
  const time=`${String(schedule.hour).padStart(2,"0")}:00 - ${String((schedule.hour+1)%24).padStart(2,"0")}:00`
  return `${frequency} ${t("on")} ${weekday} ${t("between")} ${time}`
}
function message(error:unknown){return error instanceof Error?error.message:"Could not update feature settings"}
