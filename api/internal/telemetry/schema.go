// Package telemetry defines the only records Flow sends to OTLP. It does not
// register a global SDK, propagate incoming trace context, or export app logs.
package telemetry

import (
	"encoding/hex"
	"net"
	"regexp"
	"slices"
	"strings"
	"time"

	common "go.opentelemetry.io/proto/otlp/common/v1"
)

const Unmatched = "unmatched"

type Stage uint8

const (
	Authentication Stage = iota
	Authorization
	AuthorizationBody
	MetadataRead
	MetadataSelect
	MetadataHydrate
	MetadataInstall
	Mutation
	MutationLock
	MutationLoad
	MutationApply
	MutationPersist
	MutationCommit
	Commit
	SQL
	SQLBegin
	WorkAdmission
	Realtime
	DocumentSave
	MCP
	External
	Job
	// A bounded directory read: building its visibility policy, choosing the
	// page's candidates, checking the page against live authority and
	// encoding the page.
	DirectoryProjection
	DirectorySelect
	DirectoryAuthority
	DirectoryEncode
	// The issue bootstrap's steps before its response status: waiting for a
	// metadata read slot and its projection budget, building the viewer's
	// metadata, and binding the output. FirstByte is the time from the
	// request's arrival to its status; FirstByteDeadline is recorded when the
	// request reached its first-byte bound, with the step it was in as its kind.
	MetadataReadQueue
	BootstrapRead
	BootstrapPrepare
	FirstByte
	FirstByteDeadline
	// The paged bootstrap's resident image: waiting for its build (kind:
	// built, shared or skipped), the build's decode (kind: the collection
	// with the most decoded bytes) and building the response's metadata
	// after the image decision (kind: resident or bounded).
	BootstrapImageWait
	BootstrapImageDecode
	BootstrapProjection
	// A write's admission: its waits for room in the metadata work budget
	// (kind: admitted, refused or cancelled) and for the store's write lock
	// (kind: interactive, background or normal, the writer's class), and,
	// when it was refused, the refusal (kind: the cause; the slow event names
	// the stage as flow.write.refused_stage).
	WriteWorkWait
	WriteLockWait
	WriteRefused
	// Waiting for the replica's COLD slot (a COLD route's write or legacy
	// projection).
	ColdSlotWait
	// Time a request owns an admitted read slot and projection budget.
	MetadataReadService
	CredentialConnection
	CredentialRow
	CredentialPolicy
	CredentialActivity
	TriageCandidates
	TriageProvider
	TriageWrite
	// Compatibility bootstrap and export download admission and delivery.
	DownloadAdmission
	ResponseBody
	OAuthGrantLookup
	OAuthGrantExchange
	DirectoryConnection
	DirectoryTransaction
	DirectoryRows
	RecentUpsert
	// Keep separate totals and counts for the live reads of a heartbeat.
	PresenceConnection
	PresenceSession
	PresenceUser
	PresenceSessionDuration
	PresenceSessionSecurity
	PresenceWorkspaceRole
	PresenceMembership
	PresenceAccessStamp
	PresenceIssueTeams
	PresenceIssueVisibility
	PresenceAPIKey
	WorkspaceImageDecode
	DocumentAttachmentTransfer
	DocumentWritePolicy
	DocumentWriteSelection
	DocumentTrashCleanup
	SQLWriteLockAcquire
	SQLWriteLockHold
	BootstrapRefresh
	BootstrapDecorate
	BootstrapSnapshotRetry
	BootstrapSnapshotRecover
	BootstrapSnapshotRefresh
	DocumentPolicySnapshotRefresh
	DocumentPolicySnapshotRecover
	CommitJournal
	CommitSQL
	CommitEvents
	ScaleSnapshotPreflight
	ReviewListPolicy
	ReviewListRows
	ReviewListLinkedIssues
	ReviewListFavorites
	AuthenticationSession
	AuthenticationBearer
	WorkspaceFreshness
	WorkspacePeerWait
	ProjectDetailPointPolicy
	ProjectDetailPointRead
	ProjectDetailFallbackAccess
	ProjectDetailAccessCheck
	ResourceCredentialCheck
	IssueCreatePrepare
	ResponseGenerate
	RequestCleanup
	CreateReceiptClaim
	CreateReceiptFinish
	MutationEventPrepare
	MetadataPublicationPrepare
	MetadataPublicationInstall
	MetadataSnapshotClone
	AuthorizationWorkspaceRole
	AuthorizationPrincipal
	AuthorizationProviders
	AuthorizationStamp
	AuthorizationEpoch
	AuthorizationDocumentDefaults
	AuthorizationDocumentOverrides
	AuthorizationProject
	AuthorizationProjectAlias
	AuthorizationTeam
	AuthorizationTeamGrant
	AuthorizationJournal
	AuthorizationMetadataRoot
	AuthorizationMetadataRows
	AuthorizationCatalog
	BootstrapBatchWait
	BootstrapBatchEncode
	// The project list handler's steps, one after another: resolving the
	// viewer's access, reading the page (its issue counts are also timed on
	// their own), its customers, checking the access live, and the response.
	ProjectListAccess
	ProjectListPage
	ProjectListInstalled
	ProjectListDerived
	ProjectListFullReads
	ProjectListIssueCounts
	ProjectListCustomers
	ProjectListAccessCheck
	ProjectListEncode
	MCPProtocol
	MCPSlotWait
	ColdViewWait
	MCPRun
	ProjectDetailEncode
	ProjectWrite
	ProjectPolicy
	stageCount
)

var stageNames = [stageCount]string{
	"authentication", "authorization", "authorization.body", "metadata.read", "metadata.select",
	"metadata.hydrate", "metadata.install", "mutation", "mutation.lock_wait", "mutation.load",
	"mutation.apply", "mutation.persist", "mutation.commit", "db.commit", "db.statement", "db.begin",
	"metadata.work.admission", "realtime.fanout", "document.save", "mcp.tool", "external.call", "background.job",
	"directory.projection", "directory.select", "directory.authority", "directory.encode",
	"metadata.read.queue", "bootstrap.read", "bootstrap.prepare", "response.first_byte", "response.first_byte_deadline",
	"bootstrap.image.wait", "bootstrap.image.decode", "bootstrap.projection",
	"write.work_wait", "write.lock_wait", "write.refused", "cold.slot_wait", "metadata.read.service",
	"credential.connection", "credential.row", "credential.policy", "credential.activity",
	"triage.candidates", "triage.provider", "triage.write",
	"download.admission", "response.body",
	"oauth.grant.lookup", "oauth.grant.exchange",
	"directory.connection_wait", "directory.transaction_begin", "directory.rows_examined",
	"recent.upsert",
	"presence.db.connection", "presence.identity.session", "presence.identity.user",
	"presence.policy.session_duration", "presence.policy.session_security", "presence.policy.workspace_role",
	"presence.policy.membership", "presence.policy.access_stamp", "presence.policy.issue_teams", "presence.policy.issue_visibility",
	"presence.identity.api_key", "workspace.image.decode",
	"document.attachment.transfer", "document.write.policy", "document.write.selection", "document.trash.cleanup",
	"db.write_lock.acquire", "db.write_lock.hold", "bootstrap.refresh", "bootstrap.decorate",
	"bootstrap.snapshot.retry", "bootstrap.snapshot.recover", "bootstrap.snapshot.refresh",
	"document.policy.snapshot.refresh", "document.policy.snapshot.recover",
	"db.commit.journal", "db.commit.sql", "db.commit.events",
	"sync.snapshot.preflight",
	"reviews.list.policy", "reviews.list.rows", "reviews.list.linked_issues", "reviews.list.favorites",
	"authentication.session", "authentication.bearer", "authorization.workspace_freshness", "authorization.workspace_peer_wait",
	"project.detail.point_policy", "project.detail.point_read", "project.detail.fallback_access",
	"project.detail.access_check", "resource.credential_check",
	"issue.create.prepare", "response.generate", "request.cleanup",
	"create_receipt.claim", "create_receipt.finish", "mutation.event.prepare",
	"metadata.publication.prepare", "metadata.publication.install", "metadata.snapshot.clone",
	"authorization.sql.workspace_role", "authorization.sql.principal", "authorization.sql.provider_policy",
	"authorization.sql.stamp", "authorization.sql.epoch", "authorization.sql.document_defaults", "authorization.sql.document_overrides",
	"authorization.sql.project", "authorization.sql.project_alias", "authorization.sql.team", "authorization.sql.team_grant",
	"authorization.sql.journal", "authorization.sql.metadata_root", "authorization.sql.metadata_rows",
	"authorization.sql.catalog",
	"bootstrap.batch.wait", "bootstrap.batch.encode",
	"project.list.access", "project.list.page", "project.list.installed", "project.list.derived", "project.list.fullReads",
	"project.list.issue_counts", "project.list.customers",
	"project.list.access_check", "project.list.encode",
	"mcp.protocol", "mcp.slot_wait", "cold.view_wait", "mcp.run",
	"project.detail.encode", "project.write", "project.policy",
}

func (s Stage) authorizationTable() string {
	switch s {
	case AuthorizationWorkspaceRole, AuthorizationPrincipal:
		return "workspace_memberships"
	case AuthorizationProviders:
		return "workspace_metadata_records"
	case AuthorizationStamp:
		return "workspace_states"
	case AuthorizationEpoch:
		return "workspace_authz_epochs"
	case AuthorizationDocumentDefaults:
		return "team_default_favorites"
	case AuthorizationDocumentOverrides:
		return "team_default_favorite_overrides"
	case AuthorizationProject, AuthorizationTeam, AuthorizationMetadataRows:
		return "workspace_metadata_records"
	case AuthorizationProjectAlias:
		return "metadata_catalog_relations"
	case AuthorizationCatalog:
		return "metadata_catalog_collections"
	case AuthorizationTeamGrant:
		return "team_memberships"
	case AuthorizationJournal:
		return "record_journal_dirty"
	case AuthorizationMetadataRoot:
		return "workspace_states"
	default:
		return ""
	}
}

// writeRefusalCauses are the causes a write.refused stage may name.
var writeRefusalCauses = []string{"work_budget", "write_lock_busy", "projection_gate_busy", "cold_slot_busy", "workspace_lock_busy", "scratch_busy", "database_busy", "access_changed", "deadline", "other"}

// String is the stage's exported name.
func (s Stage) String() string {
	if s >= stageCount {
		return "other"
	}
	return stageNames[s]
}

type WorkKind uint8

const (
	WorkOther WorkKind = iota
	WorkAuth
	WorkRead
	WorkHydrate
	WorkInstall
	WorkWrite
	WorkDocumentBody
	WorkRealtime
	WorkBackground
	WorkKindCount
)

var workNames = [WorkKindCount]string{"other", "authorization", "read", "hydration", "install", "mutation", "document_body", "realtime", "background"}

func (k WorkKind) String() string {
	if k >= WorkKindCount {
		return workNames[0]
	}
	return workNames[k]
}

type WorkHolder struct {
	Kind  WorkKind
	Route string
	Bytes int64
}

var suspicious = regexp.MustCompile(`(?i)(@|https?://|[?#\s]|[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}|(?:bearer|token|secret|password)[=:]|(?:sk-|gh[pousr]_|eyJ)[A-Za-z0-9_-]{12,})`)

func clean(text string) bool { return len(text) <= 180 && !suspicious.MatchString(text) }

// These values are selected from constants, never copies of a request value.
func method(s string) string {
	switch s {
	case "GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS":
		return s
	default:
		return "OTHER"
	}
}

func statusClass(code int) string {
	switch code / 100 {
	case 1:
		return "1xx"
	case 2:
		return "2xx"
	case 3:
		return "3xx"
	case 4:
		return "4xx"
	case 5:
		return "5xx"
	default:
		return "other"
	}
}

var sqlKinds = []string{"SELECT", "INSERT", "UPDATE", "DELETE", "WITH", "PRAGMA", "SET", "SAVEPOINT", "RELEASE", "ROLLBACK", "CREATE", "ALTER", "DROP", "OTHER"}
var sqlTables = []string{
	"workspace_states", "workspace_metadata_records", "workspace_metadata_catalog",
	"workspace_record_journal", "workspace_record_versions", "workspace_record_catalog",
	"workspace_record_journal_changes", "workspace_record_catalog_checkpoints", "workspace_metadata_blobs",
	"issues", "issue_records", "issue_catalog", "issue_comments", "comments", "documents",
	"users", "sessions", "auth_sessions", "auth_users", "workspace_members", "team_members",
	"issue_change_log", "change_log", "workspace_changes", "domain_events", "webhook_deliveries",
	"notifications", "agent_runs", "agent_sessions", "metadata_blobs", "audit_logs",
	"metadata_catalog", "metadata_catalog_collections", "metadata_catalog_relations", "record_journal",
	"record_versions", "issue_search_documents", "issue_permission_records", "issue_collection_counts",
	"issue_attribute_records", "workspace_cache_revisions", "workspace_issues", "workspace_change_log",
	"document_collaboration_updates", "audit_events", "coding_sessions", "api_key_lookup",
}

// sqlIdentity only returns known verbs and schema names. Skip literals and
// comments. CTEs and unrecognized tables keep their kind with no table label.
func sqlIdentity(query string) (string, string) {
	word := func() string {
		i := 0
		for i < len(query) && (query[i] == ' ' || query[i] == '\t' || query[i] == '\r' || query[i] == '\n' || query[i] == ',') {
			i++
		}
		query = query[i:]
		i = 0
		for i < len(query) && i < 80 {
			c := query[i]
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_') {
				break
			}
			i++
		}
		// Bounded lookahead; a single quoted expression or identifier can be
		// skipped when searching for the first FROM.
		if i == 0 && len(query) > 0 {
			c := query[0]
			query = query[1:]
			if c == '\'' || c == '"' || c == '`' {
				if end := strings.IndexByte(query, c); end >= 0 {
					query = query[end+1:]
				} else {
					query = ""
				}
			}
			return ""
		}
		token := query[:i]
		query = query[i:]
		return token
	}
	kind := "OTHER"
	verb := word()
	for _, candidate := range sqlKinds {
		if strings.EqualFold(verb, candidate) {
			kind = candidate
			break
		}
	}
	var table string
	switch kind {
	case "UPDATE":
		table = word()
	case "INSERT", "DELETE", "SELECT":
		needle := "FROM"
		if kind == "INSERT" {
			needle = "INTO"
		}
		for i := 0; i < 48 && query != ""; i++ {
			if strings.HasPrefix(strings.TrimLeft(query, " \t\r\n"), "--") || strings.HasPrefix(strings.TrimLeft(query, " \t\r\n"), "/*") {
				break
			}
			if strings.EqualFold(word(), needle) {
				table = word()
				break
			}
		}
	}
	for _, candidate := range sqlTables {
		if strings.EqualFold(table, candidate) {
			return kind, candidate
		}
	}
	return kind, ""
}

var mutationKinds = []string{
	"issue.created", "issue.updated", "issue.deleted", "issue.restored", "issue.batch_updated",
	"comment.created", "comment.updated", "comment.deleted",
	"document.created", "document.updated", "document.deleted", "document.restored",
	"project.created", "project.updated", "project.deleted", "initiative.created", "initiative.updated",
	"agent_session.created", "agent_session.updated", "agent_run.started", "agent_run.completed",
	"triage.suggestion_created", "triage.suggestions_updated", "workspace.updated",
}

var jobKinds = []string{"webhook", "import", "triage", "recurring", "agent_run", "post_commit"}
var messageKinds = []string{
	"connected", "keepalive", "sync.delta", "workspace.resync_required", "workspace.updated", "workspace.settings_updated",
	"issue.created", "issue.updated", "issue.deleted", "issue.restored", "issue.batch_updated",
	"comment.created", "comment.updated", "comment.deleted", "document.created", "document.updated",
	"document.deleted", "document.restored", "presence.updated", "notification.created", "project.updated", "initiative.updated",
	"binary", "text", "document.join", "document.leave", "document.update", "document.awareness",
	"document.sync", "document.access", "document.revoked", "document.readonly", "document.conflict", "error",
}

func enum(value string, values []string) string {
	if i := slices.Index(values, value); i >= 0 {
		return values[i]
	}
	return "other"
}

var dnsName = regexp.MustCompile(`(?i)^[a-z0-9](?:[a-z0-9.-]{0,148}[a-z0-9])?$`)

func safeHost(host string) string {
	if clean(host) && dnsName.MatchString(host) && net.ParseIP(host) == nil {
		return host
	}
	return ""
}

func (l labels) attrs() []*common.KeyValue {
	var out []*common.KeyValue
	for _, item := range [4][2]string{{"http.route", l.route}, {"flow.method", l.method}, {"flow.status", l.status}, {"flow.kind", l.kind}} {
		if item[1] != "" && clean(item[1]) {
			out = append(out, strAttr(item[0], item[1]))
		}
	}
	return out
}

func strValue(v string) *common.AnyValue {
	return &common.AnyValue{Value: &common.AnyValue_StringValue{StringValue: v}}
}

func strAttr(key, v string) *common.KeyValue {
	return &common.KeyValue{Key: key, Value: strValue(v)}
}

func intAttr(key string, v int64) *common.KeyValue {
	return &common.KeyValue{Key: key, Value: &common.AnyValue{Value: &common.AnyValue_IntValue{IntValue: v}}}
}

func nano(t time.Time) uint64 { return uint64(t.UnixNano()) }
func hexID(v []byte) string   { return hex.EncodeToString(v) }
