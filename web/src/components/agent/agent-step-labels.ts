/**
 * Tool step labels in agent work groups (Agent page, embedded agent threads, loop runs), translated with t().
 * Chat tool calls are labelled from the tool name; loop run tool calls carry the server's English label
 * (loopToolLabel in api/cmd/server/loop_runtime.go), translated here by exact entry or by its verb template.
 * Chinese copy lives in i18n/translations-agent-steps.ts.
 */
import type { AgentMessage, AgentToolCall } from "@/types/flow"
import phaseTemplates from "./agent-phase-titles.json"
// The Flow tools that change data, as the server classifies them (kept current by TestAgentWriteToolNamesFixtureCurrent).
import writeToolNames from "./agent-write-tool-names.json"

type Translate = (source: string) => string

/** Chat labels by tool name: [running, done]. */
export const CHAT_TOOL_LABELS: Record<string, [string, string]> = {
  list_issues: ["Looking at issues…", "Looked at issues"], list_projects: ["Looking at projects…", "Looked at projects"],
  list_initiatives: ["Looking at initiatives…", "Looked at initiatives"], list_documents: ["Looking at documents…", "Looked at documents"],
  search_documentation: ["Searching documentation…", "Searched documentation"], search_documents: ["Searching documents…", "Searched documents"],
  save_issue: ["Creating issue…", "Created issue"],
  save_project: ["Creating project…", "Created project"], save_initiative: ["Creating initiative…", "Created initiative"],
  save_comment: ["Adding comment…", "Added comment"],
  start_coding_session: ["Starting coding session…", "Started coding session"],
  get_issue: ["Looking at issue…", "Looked at issue"], list_issue_history: ["Looking at issue activity…", "Looked at issue activity"],
  list_project_activity: ["Looking at project activity…", "Looked at project activity"], get_status_updates: ["Looking at project updates…", "Looked at project updates"],
  search_issues: ["Searching issues…", "Searched issues"], list_notifications: ["Reviewing inbox…", "Reviewed inbox"],
  count_issues: ["Counting issues…", "Counted issues"],
  list_users: ["Looking at users…", "Looked at users"], list_views: ["Looking at views…", "Looked at views"],
  list_templates: ["Looking at templates…", "Looked at templates"], list_customers: ["Looking at customers…", "Looked at customers"],
  save_status_update: ["Creating project update…", "Created project update"], save_draft: ["Creating draft…", "Created draft"],
  save_team: ["Creating team…", "Created team"],
  save_label: ["Saving label…", "Saved label"], delete_label: ["Deleting label…", "Deleted label"],
  save_view: ["Saving view…", "Saved view"], delete_issue: ["Deleting issue…", "Deleted issue"],
  triage_issue: ["Triaging issue…", "Triaged issue"], save_reaction: ["Reacting…", "Reacted"],
  save_subscription: ["Updating subscription…", "Updated subscription"], save_document: ["Saving document…", "Saved document"],
  delete_document: ["Deleting document…", "Deleted document"], restore_document: ["Restoring document…", "Restored document"],
  list_document_history: ["Looking at document history…", "Looked at document history"],
  restore_document_version: ["Restoring document version…", "Restored document version"],
  list_agent_sessions: ["Looking at agent sessions…", "Looked at agent sessions"], get_agent_session: ["Looking at agent session…", "Looked at agent session"],
  archive_agent_session: ["Archiving agent session…", "Archived agent session"],
  get_document_permissions: ["Looking at document access…", "Looked at document access"],
  save_document_permissions: ["Updating document access…", "Updated document access"],
  save_template: ["Saving template…", "Saved template"], update_notification: ["Updating inbox…", "Updated inbox"],
  save_agent_skill: ["Saving skill…", "Saved skill"], save_loop: ["Saving loop…", "Saved loop"],
  delete_agent_skill: ["Deleting skill…", "Deleted skill"], save_customer: ["Creating customer…", "Created customer"],
  save_customer_request: ["Logging customer request…", "Logged customer request"], save_cycle: ["Updating cycle…", "Updated cycle"],
  report_progress: ["Reporting progress…", "Reported progress"],
  read_file: ["Reading file…", "Read file"], transcribe_media: ["Transcribing media…", "Transcribed media"],
  attach_session_file_to_document: ["Adding attachment…", "Added attachment"],
  web_search: ["Searching the web…", "Searched the web"], fetch_url: ["Reading web page…", "Read web page"],
}

/** Chat labels of save tools called with an id (an update instead of a create). */
export const CHAT_TOOL_UPDATE_LABELS: Record<string, [string, string]> = {
  save_issue: ["Updating issue…", "Updated issue"], save_project: ["Updating project…", "Updated project"],
  save_initiative: ["Updating initiative…", "Updated initiative"], save_comment: ["Updating comment…", "Updated comment"],
  save_team: ["Updating team…", "Updated team"], save_customer: ["Updating customer…", "Updated customer"],
  save_customer_request: ["Updating customer request…", "Updated customer request"],
}

/** Chat labels of other tools by verb: [running, done] templates; {subject} is the rest of the tool name. */
export const CHAT_TOOL_VERBS: Record<string, [string, string]> = {
  list: ["Looking at {subject}…", "Looked at {subject}"], get: ["Looking at {subject}…", "Looked at {subject}"],
  search: ["Searching {subject}…", "Searched {subject}"], extract: ["Extracting {subject}…", "Extracted {subject}"],
  save: ["Updating {subject}…", "Updated {subject}"], update: ["Updating {subject}…", "Updated {subject}"],
  create: ["Creating {subject}…", "Created {subject}"], delete: ["Deleting {subject}…", "Deleted {subject}"],
  prepare: ["Preparing {subject}…", "Prepared {subject}"], merge: ["Merging {subject}…", "Merged {subject}"],
  submit: ["Submitting {subject}…", "Submitted {subject}"], resolve: ["Resolving {subject}…", "Resolved {subject}"],
}

/** Any other tool (connectors, future tools): its humanized name. */
export const CHAT_TOOL_FALLBACK: [string, string] = ["Running {subject}…", "Ran {subject}"]

/**
 * Verb templates of the server's loop run labels ("Listed release notes", "Used github search"); mirrors
 * loopToolVerbTemplates, loopExternalToolTemplate and loopOtherToolTemplate in api/cmd/server/loop_runtime.go.
 */
export const LOOP_TOOL_TEMPLATES = [
  "Read {subject}", "Listed {subject}", "Searched {subject}", "Saved {subject}", "Deleted {subject}", "Created {subject}",
  "Updated {subject}", "Extracted {subject}", "Prepared {subject}", "Merged {subject}", "Submitted {subject}", "Resolved {subject}",
  "Used {subject}", "Ran {subject}",
]

/** Chat labels of an external connector tool: [running, done]; {tool} is its own name, {connector} the connector. */
export const CHAT_CONNECTOR_TOOL_LABELS: [string, string] = ["Running {tool} in {connector}…", "Ran {tool} in {connector}"]

/** The connector a tool call belongs to and the tool's own name (external connector tools only; their `name` is an opaque id). */
export type ConnectorToolRef = Pick<AgentToolCall, "connector" | "remoteTool">

/** Loop run log label of a connector tool: "Used search_code in Code search"; mirrors loopConnectorToolTemplate in loop_runtime.go. */
export const LOOP_CONNECTOR_TOOL_TEMPLATE = "Used {tool} in {connector}"

/** What a connector tool whose name is not known is called (mirrors loopUnknownConnectorTool); its own name is only a hash. */
export const UNKNOWN_CONNECTOR_TOOL = "a connector tool"

/** The opaque name the server gives a connector tool: external_ and 32 hex digits. */
const CONNECTOR_HASH_NAME = /^external_[0-9a-f]{32}$/

/**
 * Labels of a write call that failed, by the verb of its done label: what did not happen ("Couldn't update issue").
 * {subject} is the rest of the done label. A failed write is never labelled as done.
 */
export const CHAT_TOOL_FAILED_VERBS: Record<string, string> = {
  Created: "Couldn't create {subject}", Updated: "Couldn't update {subject}", Deleted: "Couldn't delete {subject}",
  Saved: "Couldn't save {subject}", Added: "Couldn't add {subject}", Archived: "Couldn't archive {subject}",
  Restored: "Couldn't restore {subject}", Triaged: "Couldn't triage {subject}", Started: "Couldn't start {subject}",
  Merged: "Couldn't merge {subject}", Prepared: "Couldn't prepare {subject}", Submitted: "Couldn't submit {subject}",
  Resolved: "Couldn't resolve {subject}", Logged: "Couldn't log {subject}", Ran: "Couldn't run {subject}",
}

/** The failed label of a write without a subject ("Reacted"). */
export const CHAT_TOOL_FAILED_BARE: Record<string, string> = { Reacted: "Couldn't react" }

const WRITE_TOOLS = new Set<string>(writeToolNames)

/** Whether a chat tool call is a Flow tool that changes data (create, save, update, delete, comment…). */
export function isAgentWriteTool(call: Pick<AgentToolCall, "name" | "remoteTool">) {
  return !call.remoteTool && WRITE_TOOLS.has(call.name.replace(/^mcp__flow\./, ""))
}

/** A Flow write tool call that failed: what it did not do, translated ("Couldn't update issue"); its target shows beside it. */
export function toolFailedLabel(name: string, t: Translate, args?: Record<string, unknown>) {
  const done = toolStatusLabel(name, false, source => source, args)
  if (CHAT_TOOL_FAILED_BARE[done]) return t(CHAT_TOOL_FAILED_BARE[done])
  const [, verb = "", subject = ""] = /^(\S+) (.+)$/.exec(done) ?? []
  const template = CHAT_TOOL_FAILED_VERBS[verb]
  return template ? fillSubject(template, subject, t) : fillSubject(CHAT_TOOL_FAILED_VERBS.Ran, name.replace(/^mcp__flow\./, "").replaceAll("_", " "), t)
}

/** A running or finished chat tool call's label, translated. */
export function toolStatusLabel(name: string, running: boolean, t: Translate, args?: Record<string, unknown>, argumentsPending = false, connector?: ConnectorToolRef) {
  if (connector?.remoteTool) return connectorToolLabel(connector, running, t)
  const tool = name.replace(/^mcp__flow\./, "")
  // A connector tool saved without its names (an older chat or run) is not shown as its hash.
  if (CONNECTOR_HASH_NAME.test(tool)) return fillSubject(CHAT_TOOL_FALLBACK[running ? 0 : 1], UNKNOWN_CONNECTOR_TOOL, t)
  const updating = typeof args?.id === "string" && args.id !== ""
  const [verb, ...words] = tool.split("_")
  // A save_* call is a create or an update depending on its id; while its arguments still stream in it is neither yet.
  if (verb === "save" && words.length && running && argumentsPending && !hasArguments(args)) return fillSubject("Saving {subject}…", words.join(" "), t)
  if (verb === "save" && words.length && updating && !CHAT_TOOL_UPDATE_LABELS[tool]) return fillSubject(CHAT_TOOL_VERBS.update[running ? 0 : 1], words.join(" "), t)
  const fixed = (updating ? CHAT_TOOL_UPDATE_LABELS[tool] : undefined) ?? CHAT_TOOL_LABELS[tool]
  if (fixed) return t(fixed[running ? 0 : 1])
  const templates = words.length ? CHAT_TOOL_VERBS[verb] : undefined
  if (templates) return fillSubject(templates[running ? 0 : 1], words.join(" "), t)
  return fillSubject(CHAT_TOOL_FALLBACK[running ? 0 : 1], tool.replaceAll("_", " ") || "tool", t)
}

/** "Running search_code in Code search…": a connector tool by its own name; without the connector, "Running search_code…". */
function connectorToolLabel(ref: ConnectorToolRef, running: boolean, t: Translate) {
  const tool = ref.remoteTool ?? ""
  if (!ref.connector) return fillSubject(CHAT_TOOL_FALLBACK[running ? 0 : 1], tool, t)
  const template = CHAT_CONNECTOR_TOOL_LABELS[running ? 0 : 1]
  const translated = t(template)
  const text = translated.replace("{tool}", () => tool).replace("{connector}", () => ref.connector!)
  return translated === template ? text : spaceMixedScripts(text)
}

function hasArguments(args?: Record<string, unknown>) {
  return Boolean(args && typeof args === "object" && Object.keys(args).length)
}

/**
 * A server-written tool label (loop run steps, the loop builder's save_loop title), translated. A connector call
 * that names its tool is labelled from the names, so the connector's name is never split as a "subject".
 */
export function translateToolTitle(title: string, t: Translate, connector?: ConnectorToolRef) {
  if (connector?.remoteTool) return loopConnectorLabel(connector, t)
  // Runs stored before connector calls were named: "Used <hash>".
  if (/^Used [0-9a-f]{32}$/.test(title)) return fillSubject("Used {subject}", UNKNOWN_CONNECTOR_TOOL, t)
  const exact = t(title)
  if (exact !== title) return exact
  for (const template of LOOP_TOOL_TEMPLATES) {
    const prefix = template.replace("{subject}", "")
    if (title.startsWith(prefix) && title.length > prefix.length) return fillSubject(template, title.slice(prefix.length), t)
  }
  return title
}

/** "Used search_code in Code search" in the run log; without the connector, "Used search_code". */
function loopConnectorLabel(ref: ConnectorToolRef, t: Translate) {
  const tool = ref.remoteTool ?? ""
  if (!ref.connector) return fillSubject("Used {subject}", tool, t)
  const translated = t(LOOP_CONNECTOR_TOOL_TEMPLATE)
  const text = translated.replace("{tool}", () => tool).replace("{connector}", () => ref.connector!)
  return translated === LOOP_CONNECTOR_TOOL_TEMPLATE ? text : spaceMixedScripts(text)
}

/** Fills {subject} with its translation; a translated (Chinese) template gets spaces around a Latin subject. */
export function fillSubject(template: string, subject: string, t: Translate) {
  const translated = t(template)
  const text = translated.replace("{subject}", () => subjectNoun(subject, t))
  return translated === template ? text : spaceMixedScripts(text)
}

/**
 * A tool subject's translation, kept under its own "subject:" key: shared nouns such as "issues" already translate
 * as counted words ("个事项") elsewhere. Unknown subjects (connector tools) stay as written.
 */
export function subjectNoun(subject: string, t: Translate) {
  const key = `${SUBJECT_KEY}${subject}`
  const translated = t(key)
  return translated === key ? subject : translated
}

/** Translation key prefix of tool subjects ("subject:release notes"). */
export const SUBJECT_KEY = "subject:"

function spaceMixedScripts(text: string) {
  return text
    .replace(/([㐀-鿿])([A-Za-z0-9])/g, "$1 $2")
    .replace(/([A-Za-z0-9])([㐀-鿿])/g, "$1 $2")
}

/**
 * Phase title templates the server writes above a turn's tool rows ("Looking up DEV-16, DEV-24"); mirrors
 * agentPhaseTemplates in api/cmd/server/agent_chat_steps.go. Longest first, so "Updating priority of {subject}"
 * wins over "Updating {subject}".
 */
export const PHASE_TITLE_TEMPLATES: string[] = [...phaseTemplates].sort((a, b) => b.length - a.length)

/**
 * A step title, translated when the server wrote it from a phase template. Its subject is a list ("DEV-16, DEV-24",
 * "\"导出\", \"export\"") whose nouns translate one by one; model-written titles (older chats) stay as written.
 */
export function translatePhaseTitle(title: string, t: Translate) {
  for (const template of PHASE_TITLE_TEMPLATES) {
    const [prefix, suffix = ""] = template.split("{subject}")
    if (title.length <= prefix.length + suffix.length || !title.startsWith(prefix) || !title.endsWith(suffix)) continue
    const translated = t(template)
    if (translated === template) return title
    const items = title.slice(prefix.length, title.length - suffix.length).split(/, (?=(?:[^"]*"[^"]*")*[^"]*$)/)
    return spaceMixedScripts(translated.replace("{subject}", () => items.map(item => subjectNoun(item, t)).join("、")))
  }
  return title
}

/**
 * The live header: the phase whose tools are running ("Looking up DEV-16, DEV-24…"), else the running
 * tool ("Looking at issue…"), else "Thinking…" while the model works out its next step.
 */
export function workingLabel(parts: NonNullable<AgentMessage["parts"]>, t: Translate) {
  const isRunning = (call?: AgentToolCall) => call?.status === "running" || call?.status === "pending";
  const tool = parts.findLastIndex(part => isRunning(part.toolCall));
  if (tool < 0) {
    // A step reported with nothing after it yet (loops' report_progress) is the current phase.
    const last = parts.at(-1);
    return last?.type === "step" && last.title ? `${translatePhaseTitle(last.title, t).replace(/…$/, "")}…` : t("Thinking…");
  }
  const step = parts.findLastIndex((part, index) => index < tool && part.type === "step" && Boolean(part.title));
  const between = step >= 0 && parts.slice(step + 1, tool).every(part => part.type === "toolCall");
  if (between) return `${translatePhaseTitle(parts[step].title!, t).replace(/…$/, "")}…`;
  const call = parts[tool].toolCall!;
  return toolStatusLabel(call.name, true, t, call.arguments, call.status === "running", call);
}

/**
 * A provider reasoning summary ("Figuring out query filters — I need to…"), as opposed to narration the model wrote
 * for the user between tool calls (saved as `…_narration_N`).
 */
export function isProviderReasoning(part: NonNullable<AgentMessage["parts"]>[number]) {
  return part.type === "reasoning" && !part.id.includes("_narration_");
}

/**
 * The attachment a read_file call names. The server puts a file reference in the message (a name, or the saved file's
 * url or id); resolve it against the session's attachments and fall back to the last path segment.
 */
export function readFileName(file: unknown, attachments: readonly { name: string; url?: string; id?: string }[] = []) {
  if (typeof file !== "string" || !file.trim()) return ""
  const ref = file.trim()
  const hit = attachments.find(item => item.name === ref || item.url === ref || item.id === ref || (item.url && ref.endsWith(item.url)))
  if (hit) return hit.name
  if (!/[/?#]/.test(ref)) return ref
  const last = ref.split(/[?#]/)[0].split("/").filter(Boolean).at(-1) ?? ref
  try { return decodeURIComponent(last) } catch { return last }
}
