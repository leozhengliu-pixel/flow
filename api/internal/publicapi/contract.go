package publicapi

import (
	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// InboxContinuation is the internal notifications response for a nonempty
// cursor with skipUnreadCount=true. The first page still includes unreadCount.
type InboxContinuation struct {
	Notifications []domain.Notification `json:"notifications"`
	NextCursor    string                `json:"nextCursor,omitempty"`
	HasMore       bool                  `json:"hasMore"`
}

// Param documents one query or path parameter.
type Param struct {
	Name        string
	In          string // "query" (default) or "path"
	Type        string // string (default), integer, boolean
	Description string
	Required    bool
	Enum        []string
	Array       bool
	// Form says which response shape of a route with two (Operation.Legacy)
	// reads the parameter: "legacy", "connection" or both when empty.
	Form string
	// JSON, when set, makes the parameter a JSON document in the query with
	// this schema (used for filters).
	JSON map[string]any
}

// Operation is the typed contract of one route. Request and Response hold a
// zero value of the Go type that the handler decodes and encodes.
type Operation struct {
	Method      string
	Path        string
	Tag         string
	Summary     string
	Description string
	Params      []Param
	Request     any
	// RequestBinary marks a raw file body (PUT uploads).
	RequestBinary bool
	Response      any
	// ResponseBinary marks a file download.
	ResponseBinary bool
	// Status is the success status (200 when zero; 204 when Response is nil).
	Status int
	// AltStatus is a second success status with the same body (200 for an
	// upsert that updated instead of created).
	AltStatus int
	// Connection adds first/after/last/before/orderBy/includeArchived.
	Connection bool
	// Orderings narrows orderBy (default createdAt, updatedAt).
	Orderings []string
	// Filter documents the `filter` object and its fields.
	Filter []string
	// FilterType, when set, types the `filter` parameter as this Go struct
	// (the issue query API's filter tree) instead of a free-form object.
	FilterType any
	// MaxPageSize narrows the largest first/last of a connection (default 250).
	MaxPageSize int
	// Legacy is the response returned without pagination arguments by list
	// routes that predate connections. The connection form is selected by any
	// of first, last, after, before, orderBy or connection=1.
	Legacy any
	// Public operations need no credentials (their own token or signature).
	Public bool
	// Scopes lists the OAuth/API key scopes that grant the operation.
	Scopes []string
}

var (
	readScopes  = []string{"read"}
	writeScopes = []string{"write"}
	adminScopes = []string{"admin"}
)

// oauthCredentialNote describes who may use the OAuth application credential
// routes and how they answer.
const oauthCredentialNote = "Workspace admins signed in, or a personal API key with the admin scope and access to all teams whose owner is a workspace admin (OAuth tokens, read-only, member and team-restricted keys get 403). The secret is only in the response body, sent with Cache-Control: no-store; every use with an API key is written to the audit log (actor, key, application and action, never the secret)."

func connectionOf(tag, path, summary string, node any, filter []string, extra ...Param) Operation {
	return Operation{Method: "GET", Path: path, Tag: tag, Summary: summary, Response: node, Connection: true, Filter: filter, Params: extra, Scopes: readScopes}
}

var teamParam = Param{Name: "teamId", Description: "Only resources of these teams (comma-separated ids)."}

// unchangedWrite describes an update that only repeats current values.
const unchangedWrite = "A request that only repeats the current values changes nothing: it returns 200 with the resource as it is (same version and updatedAt) and records no history, event, webhook or notification."

// unchangedVersionedWrite adds the optimistic-locking rule for versioned resources.
const unchangedVersionedWrite = unchangedWrite + " A stale expectedVersion is still refused with 409, even when the values match."

const issueFieldCAS = "Send expectedVersion to detect a concurrent change to any field in the patch. A stale version is accepted when change history proves those fields have not changed since that version; otherwise the write is refused with 409 and the current issue, even when the requested values match. Future versions and versions without sufficient history are refused. The response carries the current version after applying the patch. Without expectedVersion the given fields are applied to the current issue."

// The answer to an edit leaves lists out rather than calling them empty.
const unreadProjectLists = "The response leaves out teamIds, initiatives and dependencyIds when they cannot be read again after the change was stored; read the project again to get them."
const unreadInitiativeLists = "The response leaves out contributingTeamIds, projectIds and parentInitiativeIds when they cannot be read again after the change was stored; read the initiative again to get them."

// formerMemberMentions describes rich text that mentions people who left.
const formerMemberMentions = "Rich text (bodyData, contentData or descriptionData) that adds a mention of someone removed from or suspended in the workspace is refused with 400 (\"This person is no longer a member of the workspace and can't be mentioned\"); mentions the text already has stay, and a plain-text @name is kept as text."

// formerMembers describes writes that name people who left the workspace.
const formerMembers = "Naming someone who was removed from or suspended in the workspace as a new assignee, delegate, subscriber, lead, member or owner is refused with 400 (\"This person is no longer a member of the workspace\"); such people the resource already names stay as they are, and they get no new notifications. " + formerMemberMentions

// documentBodyLimit describes the request size of document create and update.
const documentBodyLimit = "The body may be as large as the server's document request limit (server.documents.requestBodyMaxBytes; at least 16 MiB, the limit of other JSON requests); a body declared larger is refused with 413 before it is read, and a body over 16 MiB needs Content-Length."

// Operations is the documented public REST surface. Routes not listed here
// still appear in the OpenAPI inventory with the generic error envelope.
var Operations = []Operation{
	{Method: "GET", Path: "/api/viewer", Tag: "identity", Summary: "Current user or application", Description: "Who the credentials belong to: user, workspace, role, actor (user or app), authentication kind, scopes and team restriction. Works for sessions, API keys and OAuth tokens.", Response: Viewer{}, Scopes: readScopes},
	{Method: "GET", Path: "/api/organization", Tag: "identity", Summary: "Current workspace", Response: Organization{}, Scopes: readScopes},

	connectionOf("teams", "/api/teams", "List teams", domain.Team{}, []string{"id", "name", "key", "private", "parent", "createdAt", "updatedAt", "archivedAt"}),
	connectionOf("users", "/api/users", "List users", domain.User{}, []string{"id", "name", "displayName", "username", "email", "active", "app", "admin", "isMe", "createdAt"}, Param{Name: "includeDisabled", Type: "boolean", Description: "Include deactivated users."}),
	withOrderings(connectionOf("workflow-states", "/api/workflow-states", "List workflow states", domain.WorkflowState{}, []string{"id", "name", "type", "position", "team"}, teamParam), "createdAt"),
	withOrderings(connectionOf("labels", "/api/issue-labels", "List issue labels", domain.IssueLabel{}, []string{"id", "name", "color", "team", "parent", "createdAt", "archivedAt"}, teamParam, Param{Name: "resourceType", Enum: []string{"issue", "project", "all"}, Description: "Label kind (default issue)."}), "createdAt"),
	connectionOf("cycles", "/api/cycles", "List cycles", domain.Cycle{}, []string{"id", "name", "number", "status", "team", "startsAt", "endsAt", "isActive", "createdAt", "updatedAt"}, teamParam),
	connectionOf("projects", "/api/project-milestones", "List project milestones", domain.ProjectMilestone{}, []string{"id", "name", "project", "targetDate", "createdAt", "updatedAt"}, Param{Name: "projectId", Description: "Only milestones of these projects (comma-separated ids or slugs)."}),
	{Method: "GET", Path: "/api/initiatives", Tag: "initiatives", Summary: "List initiatives", Response: domain.Initiative{}, Connection: true, Filter: []string{"id", "name", "slugId", "status", "health", "owner", "creator", "targetDate", "projects", "parentInitiatives", "createdAt", "updatedAt"}, Scopes: []string{"read", "initiative:read"}},
	{Method: "GET", Path: "/api/projects", Tag: "projects", Summary: "List projects", Description: "With first/last/after/before/orderBy the response is a connection; without them the project directory page (limit/cursor/filter) is returned for existing clients.", Response: domain.Project{}, Connection: true, Legacy: store.ProjectRecordPage{}, Filter: []string{"id", "name", "slugId", "health", "priority", "status", "lead", "teams", "labels", "members", "initiatives", "startDate", "targetDate", "createdAt", "updatedAt", "archivedAt"}, Params: []Param{teamParam, {Name: "q", Form: "legacy", Description: "Text search over name and summary."}, {Name: "archived", Form: "legacy", Enum: []string{"true", "false", "all"}, Description: "false (default) returns active projects, true only archived ones, all both."}, {Name: "limit", Type: "integer", Form: "legacy", Description: "Page size of the original form (default and maximum as the directory allows)."}, {Name: "cursor", Form: "legacy", Description: "nextCursor of the previous page."}, {Name: "includeTotal", Type: "boolean", Form: "legacy", Description: "Count all matching projects (total)."}, {Name: "filter", JSON: map[string]any{"oneOf": []any{map[string]any{"type": "object", "additionalProperties": true, "description": "Connection form: a filter object."}, map[string]any{"type": "array", "items": map[string]any{"type": "object", "required": []string{"field", "operator", "values"}, "properties": map[string]any{"field": map[string]any{"type": "string", "enum": []string{"status", "priority", "lead", "members", "health", "dates", "milestones", "labels", "teams", "project", "customers"}}, "operator": map[string]any{"type": "string", "enum": []string{"is", "isNot", "gte", "lte", "eq", "neq"}}, "values": map[string]any{"type": "array", "items": map[string]any{"type": "string"}}}}, "description": "Original form: conditions that must all match."}}}, Description: "A filter object in the connection form; an array of {field, operator, values} conditions in the original form. Filterable fields of the connection form: id, name, slugId, health, priority, status, lead, teams, labels, members, initiatives, startDate, targetDate, createdAt, updatedAt, archivedAt."}}, Scopes: readScopes},
	{Method: "GET", Path: "/api/documents", Tag: "documents", Summary: "List documents", Description: "Use connection=1 or first, last, after, before or orderBy for pages. Keep filters unchanged between pages. If a cursor returns 400 for different filters, restart without the cursor. The array form supports q, teamId, archived, creatorId, icon and includeMissingCreator.", Response: domain.Document{}, Connection: true, Legacy: []domain.Document{}, Filter: []string{"id", "title", "slugId", "creator", "teams", "projects", "issue", "createdAt", "updatedAt", "archivedAt"}, Params: []Param{{Name: "teamId", Description: "One team ID for the array or comma-separated team IDs for pages."}, {Name: "query", Description: "Indexed title and content keyword search for connections (up to 500 candidates), with searchSnippet and matchedTerms on each match."}, {Name: "creatorId", Description: "Match the creator ID exactly."}, {Name: "icon", Description: "Match the document icon exactly."}, {Name: "q", Description: "Case-insensitive substring in the title for pages, or in the title and content for the array."}, {Name: "archived", Form: "legacy", Enum: []string{"true", "false", "all"}, Description: "false (default) returns active documents, true only archived ones, all both."}, {Name: "includeMissingCreator", Type: "boolean", Form: "legacy", Description: "With creatorId, also include documents without a creator ID. Defaults to false."}}, Scopes: readScopes},
	{Method: "GET", Path: "/api/releases", Tag: "releases", Summary: "List releases", Description: "Connection with pagination arguments; otherwise the legacy array. Both list and count only issues visible to the caller.", Response: domain.Release{}, Connection: true, Legacy: []domain.Release{}, Filter: []string{"id", "name", "slugId", "status", "pipeline", "createdAt", "updatedAt", "archivedAt"}, Params: []Param{{Name: "pipelineId", Description: "Only releases of these pipelines."}, {Name: "status", Form: "legacy", Description: "Only releases with this status."}}, Scopes: []string{"read", "release:read"}},
	{Method: "GET", Path: "/api/webhooks", Tag: "webhooks", Summary: "List webhooks", Description: "Workspace admins (or the admin scope). Connection with pagination arguments; otherwise the legacy array.", Response: Webhook{}, Connection: true, Legacy: []Webhook{}, Filter: []string{"id", "name", "url", "enabled", "resourceTypes", "teams", "createdAt", "updatedAt"}, Scopes: adminScopes},
	{Method: "GET", Path: "/api/customers", Tag: "customers", Summary: "List customers", Response: domain.Customer{}, Connection: true, Filter: []string{"id", "name", "domains", "externalIds", "status", "tier", "owner", "revenue", "size", "createdAt", "updatedAt"}, Scopes: []string{"read", "customer:read"}},
	{Method: "PUT", Path: "/api/customers", Tag: "customers", Summary: "Upsert a customer", Description: "Matches an existing customer by id, then external id(s), then domain; merges domains and external ids. Creates the customer (201) when nothing matches; name is then required. " + unchangedWrite, Request: CustomerUpsertInput{}, Response: domain.Customer{}, Status: 201, AltStatus: 200, Scopes: []string{"write", "customer:write"}},
	{Method: "POST", Path: "/api/customers", Tag: "customers", Summary: "Create a customer", Request: CustomerInput{}, Response: domain.Customer{}, Status: 201, Scopes: []string{"write", "customer:write"}},
	{Method: "PATCH", Path: "/api/customers/{id}", Tag: "customers", Summary: "Update a customer", Description: unchangedWrite, Request: CustomerInput{}, Response: domain.Customer{}, Scopes: []string{"write", "customer:write"}},
	{Method: "GET", Path: "/api/customer-requests", Tag: "customers", Summary: "List customer requests (needs)", Response: domain.CustomerRequest{}, Connection: true, Filter: []string{"id", "body", "customer", "issue", "project", "priority", "source", "creator", "createdAt", "updatedAt", "archivedAt"}, Params: []Param{{Name: "customerId"}, {Name: "issueId"}, {Name: "projectId"}}, Scopes: []string{"read", "customer:read"}},
	{Method: "POST", Path: "/api/customer-requests", Tag: "customers", Summary: "Create a customer request (need)", Description: "Select the customer with customerId or customerExternalId. attachmentUrl adds a link attachment to the request's issue.", Request: CustomerRequestInput{}, Response: domain.CustomerRequest{}, Status: 201, Scopes: []string{"write", "customer:write"}},
	{Method: "PATCH", Path: "/api/customer-requests/{id}", Tag: "customers", Summary: "Update a customer request", Description: unchangedWrite, Request: CustomerRequestInput{}, Response: domain.CustomerRequest{}, Scopes: []string{"write", "customer:write"}},

	withOrderings(Operation{Method: "GET", Path: "/api/comments", Tag: "comments", Summary: "List comments of one parent", Description: "Provide exactly one of issueId, documentId, projectId or initiativeId. Issue and document comments are ordered by createdAt and do not accept filter.", Response: domain.Comment{}, Connection: true, Filter: []string{"id", "body", "user", "parent", "resolved", "createdAt", "updatedAt"}, Params: []Param{{Name: "issueId", Description: "Issue id or identifier (ENG-123)."}, {Name: "documentId"}, {Name: "projectId"}, {Name: "initiativeId"}}, Scopes: readScopes}),
	{Method: "POST", Path: "/api/issues/{id}/comments", Tag: "comments", Summary: "Create a comment", Description: formerMemberMentions, Request: domain.CommentCreateInput{}, Response: domain.Comment{}, Status: 201, Scopes: []string{"write", "create_comments", "comments:create"}},
	{Method: "GET", Path: "/api/issues/{id}/comment-actions", Tag: "comments", Summary: "List suggested comment actions", Description: "Returns pending and accepted proposals for an issue editor with personal comment suggestions enabled. Dismissed, deleted-comment and no-longer-valid pending actions are omitted. Generation runs asynchronously after human comments, without executing mutations.", Response: []domain.CommentAction{}, Scopes: readScopes},
	{Method: "POST", Path: "/api/issues/{id}/comment-actions/{actionId}", Tag: "comments", Summary: "Resolve a suggested comment action", Description: "An editor with suggestions enabled can accept or dismiss. Acceptance revalidates and applies the proposal atomically with its resolution through normal issue mutation helpers, including activity and notifications. Repeating the same resolution returns the saved result; a competing resolution or stale proposal returns 409. A proposal executes at most once.", Request: domain.CommentActionResolveInput{}, Response: domain.CommentActionResult{}, Scopes: writeScopes},
	{Method: "PATCH", Path: "/api/issues/{id}/comments/{commentId}", Tag: "comments", Summary: "Update a comment", Description: unchangedVersionedWrite + " " + formerMemberMentions, Request: domain.CommentUpdateInput{}, Response: domain.Comment{}, Scopes: writeScopes},

	{Method: "GET", Path: "/api/attachments", Tag: "attachments", Summary: "List attachments by issue or URL", Description: "Provide issueId and/or url.", Response: domain.Attachment{}, Connection: true, Filter: []string{"id", "title", "subtitle", "url", "contentType", "sourceType", "issue", "creator", "createdAt", "updatedAt"}, Params: []Param{{Name: "issueId"}, {Name: "url"}}, Scopes: readScopes},
	{Method: "GET", Path: "/api/attachments/{id}", Tag: "attachments", Summary: "Get an attachment", Response: domain.Attachment{}, Scopes: readScopes},
	{Method: "POST", Path: "/api/issues/{id}/link-attachments", Tag: "attachments", Summary: "Create or update a link attachment", Description: "Idempotent by URL per issue: an existing attachment with the same URL is updated (200) instead of duplicated (201).", Request: LinkAttachmentInput{}, Response: domain.Attachment{}, Status: 201, AltStatus: 200, Scopes: writeScopes},
	{Method: "PATCH", Path: "/api/issues/{id}/attachments/{attachmentId}", Tag: "attachments", Summary: "Update an attachment's title, subtitle, icon or metadata", Description: unchangedWrite, Request: LinkAttachmentInput{}, Response: domain.Attachment{}, Scopes: writeScopes},
	{Method: "DELETE", Path: "/api/issues/{id}/attachments/{attachmentId}", Tag: "attachments", Summary: "Delete an attachment", Scopes: writeScopes},

	{Method: "POST", Path: "/api/files", Tag: "files", Summary: "Prepare a file upload", Description: "Returns uploadUrl (PUT the bytes with the listed headers within 15 minutes) and assetUrl (use it in Markdown or attachments).", Request: FileUploadInput{}, Response: FileUpload{}, Scopes: writeScopes},
	{Method: "PUT", Path: "/api/files/uploads/{token}", Tag: "files", Summary: "Upload file bytes", Description: "The token in the URL is the credential. Size must equal the prepared size; one successful PUT per token.", RequestBinary: true, Public: true},
	{Method: "GET", Path: "/api/files/sign", Tag: "files", Summary: "Sign file URLs", Description: "Short-lived URLs that download without credentials. Alternatively send X-Flow-File-Urls-Expire-In (or Public-File-Urls-Expire-In) on any API request to sign every /uploads/ URL in its response.", Params: []Param{{Name: "url", Required: true, Array: true, Description: "File URL (/uploads/…); repeat up to 100 times."}, {Name: "expiresIn", Type: "integer", Description: "Lifetime in seconds (1-604800, default 3600)."}}, Response: SignedFiles{}, Scopes: readScopes},
	{Method: "GET", Path: "/api/files/signed/{name}", Tag: "files", Summary: "Download through a signed URL", Params: []Param{{Name: "expires", Type: "integer", Required: true}, {Name: "signature", Required: true}}, ResponseBinary: true, Public: true},
	{Method: "GET", Path: "/uploads/{name}", Tag: "files", Summary: "Download a file", Description: "Authenticated with the session or the Authorization header, like any API call.", ResponseBinary: true, Scopes: readScopes},

	{Method: "GET", Path: "/api/workspace/audit-log", Tag: "audit", Summary: "List audit log entries", Description: "Admins. Filters: type (resourceType.action or action), actorId (the user, or the API key, OAuth client or SCIM token that acted), actorEmail, resourceType, resourceId, ip, since, until, or a filter object. Pagination arguments select a connection of up to 100 entries. Otherwise format=csv downloads matching entries as CSV. The plain array returns up to 1,000 of the newest matching entries without a cursor.", Response: domain.AuditLogEntry{}, Connection: true, Legacy: []domain.AuditLogEntry{}, Orderings: []string{"createdAt"}, Filter: []string{"id", "type", "action", "resourceType", "resourceId", "actor", "actorType", "ip", "result", "createdAt"}, Params: []Param{{Name: "type"}, {Name: "actorId"}, {Name: "actorEmail"}, {Name: "resourceType"}, {Name: "resourceId"}, {Name: "ip"}, {Name: "since", Description: "RFC 3339, YYYY-MM-DD or ISO 8601 duration (-P7D)."}, {Name: "until"}, {Name: "format", Description: "csv downloads the entries as a CSV file."}}, Scopes: adminScopes},
	{Method: "GET", Path: "/api/workspace/audit-log/types", Tag: "audit", Summary: "Audit entry types present in the log", Response: []AuditEntryTypeCount{}, Scopes: adminScopes},
	{Method: "GET", Path: "/api/workspace/audit-log/verify", Tag: "audit", Summary: "Verify the audit log hash chain", Description: "Admins. Recomputes the chain that links every retained entry to the one before it; valid is false, with brokenAt and problem, when an entry was changed, removed or inserted.", Response: domain.AuditChainReport{}, Scopes: adminScopes},

	{Method: "GET", Path: "/api/issue-records", Tag: "issues", Summary: "Query issues", Description: "Without connection arguments, the response is {items, hasMore, nextCursor, total}. Page forward with `limit` and `cursor`. The default is 100. Browser sessions can receive up to 500 items per page. Other callers receive at most 100. Passing `first`, `last`, `after`, `before`, `orderBy` or `connection=1` returns a connection. Set the page size with `first` or `last` (1-100, default 50). Use pageInfo.endCursor with `first` and `after` to page forward, or pageInfo.startCursor with `last` and `before` to page backward. `last` alone returns the final page. Connections default to createdAt, newest first. Cursors are bound to the original filter and ordering.", Response: domain.Issue{}, Connection: true, Legacy: store.IssueRecordPage{}, MaxPageSize: MaxIssuePageSize, Orderings: []string{"createdAt", "updatedAt", "priority", "title", "sortOrder"}, FilterType: IssueFilter{}, Params: []Param{
		{Name: "limit", Type: "integer", Description: "Legacy page size (default 100, maximum 100 for credentials or 500 for browser sessions). Alias of first in connection form (1-100)."},
		{Name: "cursor", Description: "Legacy continuation token (nextCursor), or an alias of after in connection form."},
		{Name: "sort", Enum: []string{"sortOrder", "priority", "createdAt", "updatedAt", "title"}, Description: "Legacy ordering (default sortOrder); an alias of orderBy in connection form."},
		{Name: "direction", Enum: []string{"asc", "desc"}, Description: "Sort direction. Default asc, except createdAt and updatedAt in connection form (desc)."},
		{Name: "orderDirection", Enum: []string{"asc", "desc"}, Description: "Alias of direction."},
		{Name: "q", Description: "Text search over title and identifier."}, teamParam,
		{Name: "projectId", Description: "Only issues of these projects (comma-separated ids)."},
		{Name: "releaseId", Description: "Only issues of these releases (comma-separated ids or slugs)."},
		{Name: "stateId", Description: "Only issues in these workflow states (comma-separated ids)."},
		{Name: "archived", Enum: []string{"false", "true", "all"}, Description: "false (default) returns active issues, true only archived ones, all both. includeArchived=true is the same as archived=all."},
		{Name: "includeTotal", Type: "boolean", Description: "Count all matching issues: `total` in the legacy page, `totalCount` in a connection."},
		{Name: "nested", Type: "boolean", Form: "legacy", Description: "Nested sub-issues: an issue whose parent also matches is not an item of its own; each page returns the matching sub-issues (all levels) of its items in `descendants` (at most 1000, `descendantsTruncated` when more match), and `total` counts the top-level items."},
		{Name: "projection", Enum: []string{"list"}, Form: "legacy", Description: "Return issue summaries without issue bodies."},
		{Name: "includeViewerActivity", Type: "boolean", Form: "legacy", Description: "With projection=list, include the requesting viewer's latest activity timestamps for the returned issues."},
	}, Scopes: readScopes},
	{Method: "GET", Path: "/api/issue-records/{id}", Tag: "issues", Summary: "Get an issue by id or identifier", Response: domain.Issue{}, Scopes: readScopes},
	{Method: "POST", Path: "/api/issues", Tag: "issues", Summary: "Create an issue", Description: formerMembers, Request: domain.IssueCreateInput{}, Response: domain.Issue{}, Status: 201, Scopes: []string{"write", "create_issues", "issues:create"}},
	{Method: "PATCH", Path: "/api/issues/{id}", Tag: "issues", Summary: "Update an issue", Description: "The path takes the issue's id, identifier, or an identifier it had before it moved to another team. Fields not listed in the request schema are rejected with 400. teamId moves the issue to another team; the caller needs access to that team (guests cannot move issues). The issue gets the target team's key and a new number (previousIdentifiers keeps the old identifiers, which still resolve), the target team's status of the same name and type (else the first of that type, else its default), leaves its cycle, replaces team-scoped labels by the target team's labels of the same name (dropping the others), and loses its estimate when the target team does not use estimates. Sub-issues stay in their teams. For a label-only edit, send addedLabelIds and/or removedLabelIds, or clearLabels set to true. These apply to the current issue and allow only expectedVersion alongside them. IDs must be distinct across both lists and in scope. Adding a single-choice label replaces its sibling. Clear removes even unseen labels. All three check the labelIds field history. Sending labelIds still replaces the entire set. For subscribers, send addedSubscriberIds and/or removedSubscriberIds with distinct user IDs, or clearSubscribers set to true. Only expectedVersion may accompany these choices. They check subscriberIds history and preserve unrelated subscriptions unless cleared. Sending subscriberIds replaces the entire list. " + issueFieldCAS + " " + unchangedWrite + " " + formerMembers, Request: domain.IssueUpdateInput{}, Response: domain.Issue{}, Scopes: []string{"write", "create_issues", "issues:create"}},
	{Method: "DELETE", Path: "/api/issues/{id}", Tag: "issues", Summary: "Delete an issue", Description: "Moves the issue and editable sub-issues to trash. Use subIssues=keep to detach direct children instead. For a selection, the web app sends issueIds and expectedVersions to the internal POST /api/issue-records/batch/delete route. Each version must match exactly. A mismatch returns 409 with staleIds and leaves the whole selection intact.", Scopes: writeScopes},
	{Method: "POST", Path: "/api/projects", Tag: "projects", Summary: "Create a project", Request: domain.ProjectMutationInput{}, Response: domain.Project{}, Status: 201, Scopes: writeScopes},
	{Method: "PATCH", Path: "/api/projects/{id}", Tag: "projects", Summary: "Update a project", Description: unchangedWrite + " " + formerMembers + " " + unreadProjectLists, Request: domain.ProjectMutationInput{}, Response: domain.Project{}, Scopes: writeScopes},
	{Method: "GET", Path: "/api/documents/{id}", Tag: "documents", Summary: "Get a document", Response: domain.Document{}, Scopes: readScopes},
	{Method: "GET", Path: "/api/documents/{id}/access", Tag: "documents", Summary: "Get a document's access", Description: "Returns the general access level, explicit grants, the viewer's role, and the path to the document.", Response: DocumentAccess{}, Scopes: readScopes},
	{Method: "GET", Path: "/api/document-templates", Tag: "documents", Summary: "List document templates for the picker", Description: "Lists workspace templates and the requested team's templates. Requires access to the team's content.", Params: []Param{{Name: "teamId", Description: "Optional team ID."}}, Response: []DocumentTemplateOption{}, Scopes: readScopes},
	{Method: "POST", Path: "/api/initiatives", Tag: "initiatives", Summary: "Create an initiative", Request: domain.InitiativeMutationInput{}, Response: domain.Initiative{}, Status: 201, Scopes: []string{"write", "initiative:write"}},
	{Method: "PATCH", Path: "/api/initiatives/{id}", Tag: "initiatives", Summary: "Update an initiative", Description: unchangedWrite + " " + formerMembers + " " + unreadInitiativeLists, Request: domain.InitiativeMutationInput{}, Response: domain.Initiative{}, Scopes: []string{"write", "initiative:write"}},

	// Single records. Visibility is that of the matching list; archived
	// records are returned too.
	{Method: "GET", Path: "/api/teams/{id}", Tag: "teams", Summary: "Get a team", Description: "By id or team key (ENG).", Response: domain.Team{}, Scopes: readScopes},
	// Team memberships. Each carries an origin (manual, invitation, api,
	// sync, scim); removals can be limited to an origin and dry-run, so a
	// directory sync only ever removes the members it added. Every change is
	// written to the audit log (resource type team_member).
	{Method: "GET", Path: "/api/teams/{id}/members", Tag: "teams", Summary: "List team members", Description: "The team's memberships with role and origin (manual, invitation, api, sync or scim; memberships from before origins were tracked are manual). By team id or key.", Response: []domain.TeamMember{}, Scopes: readScopes},
	{Method: "PUT", Path: "/api/teams/{id}/members/{userId}", Tag: "teams", Summary: "Add a team member or change their role", Description: "Adds the user (role member or owner) or changes the role of an existing member. origin (manual, api or sync) is stored on the membership; without it, API keys and OAuth applications add members with origin api. Giving an origin for an existing member replaces it (audited as origin_changed). SCIM-managed memberships cannot be changed (409). Repeating the current role and origin changes nothing.", Request: domain.TeamMemberInput{}, Response: domain.TeamMember{}, Scopes: writeScopes},
	{Method: "DELETE", Path: "/api/teams/{id}/members/{userId}", Tag: "teams", Summary: "Remove a team member", Description: "Without origin, the last owner can leave voluntarily. Removing someone else who is the last owner and removing SCIM-managed members are blocked. With origin, removes only a membership with that origin (409 TEAM_MEMBER_ORIGIN_MISMATCH with the actual `origin` otherwise) and never an owner (409 TEAM_OWNER_PROTECTED). Nobody removes themselves from their last active team (409 LAST_ACTIVE_TEAM). dryRun=true writes nothing and returns what would be removed, or in kept why the member would stay.", Params: []Param{{Name: "origin", Description: "Only remove a membership with one of these origins (repeat the parameter or comma-separate them).", Enum: []string{"manual", "invitation", "api", "sync", "scim"}, Array: true}, {Name: "dryRun", Type: "boolean", Description: "Return what would be removed without removing anything."}}, Response: domain.TeamMemberRemoval{}, Scopes: writeScopes},
	{Method: "POST", Path: "/api/teams/{id}/members/sync", Tag: "teams", Summary: "Sync a team's members with a directory", Description: "members lists the user ids or emails that belong on the team. Missing users are added with origin (default sync); members not listed are removed only when their origin is in removeOrigins (default: the sync's origin). Owners and SCIM-managed members are always kept, and manual members are never removed unless removeOrigins lists manual. dryRun writes nothing and returns the same lists.", Request: domain.TeamMemberSyncInput{}, Response: domain.TeamMemberSyncResult{}, Scopes: writeScopes},
	{Method: "GET", Path: "/api/users/{id}", Tag: "users", Summary: "Get a user", Description: "By id, or `me` for the caller.", Response: domain.User{}, Scopes: readScopes},
	{Method: "GET", Path: "/api/workflow-states/{id}", Tag: "workflow-states", Summary: "Get a workflow state", Response: domain.WorkflowState{}, Scopes: readScopes},
	{Method: "GET", Path: "/api/issue-labels/{id}", Tag: "labels", Summary: "Get an issue label", Response: domain.IssueLabel{}, Scopes: readScopes},
	{Method: "GET", Path: "/api/cycles/{id}", Tag: "cycles", Summary: "Get a cycle", Response: domain.Cycle{}, Scopes: readScopes},
	{Method: "GET", Path: "/api/projects/{id}", Tag: "projects", Summary: "Get a project", Description: "By id or slugId, with its milestones, comments and description revisions. Deprecated progress history properties are empty. Read them from the progress history endpoint.", Response: ProjectDetail{}, Scopes: readScopes},
	{Method: "GET", Path: "/api/projects/{id}/progress-history", Tag: "projects", Summary: "Get project progress history", Description: "By project ID. Returns the newest matching samples in ascending date order. Reuse the returned before date to page backwards. A team-restricted credential receives empty series for a project that spans teams outside its grant.", Params: []Param{
		{Name: "from", Description: "First UTC date to include (YYYY-MM-DD)."},
		{Name: "to", Description: "Last UTC date to include (YYYY-MM-DD)."},
		{Name: "before", Description: "UTC date of the exclusive upper bound (YYYY-MM-DD)."},
		{Name: "limit", Type: "integer", Description: "Requested samples per series (1-256). Defaults to 100 and returns at most 100. Follow before for earlier samples."},
	}, Response: domain.ProjectProgressHistory{}, Scopes: readScopes},
	{Method: "GET", Path: "/api/initiatives/{id}", Tag: "initiatives", Summary: "Get an initiative", Description: "By id or slugId.", Response: domain.Initiative{}, Scopes: []string{"read", "initiative:read"}},
	{Method: "GET", Path: "/api/customers/{id}", Tag: "customers", Summary: "Get a customer", Response: domain.Customer{}, Scopes: []string{"read", "customer:read"}},

	// Deletes.
	{Method: "DELETE", Path: "/api/projects/{id}", Tag: "projects", Summary: "Delete a project", Scopes: writeScopes},
	{Method: "DELETE", Path: "/api/initiatives/{id}", Tag: "initiatives", Summary: "Delete an initiative", Scopes: []string{"write", "initiative:write"}},
	{Method: "DELETE", Path: "/api/documents/{id}", Tag: "documents", Summary: "Delete a document", Scopes: writeScopes},
	{Method: "DELETE", Path: "/api/customers/{id}", Tag: "customers", Summary: "Delete a customer", Scopes: []string{"write", "customer:write"}},
	{Method: "DELETE", Path: "/api/issues/{id}/comments/{commentId}", Tag: "comments", Summary: "Delete a comment", Scopes: writeScopes},

	// Documents.
	{Method: "POST", Path: "/api/documents", Tag: "documents", Summary: "Create a document", Description: "Content is Markdown. An actor=app token may name the external author with createAsUser. " + formerMemberMentions + " " + documentBodyLimit, Request: DocumentCreateInput{}, Response: domain.Document{}, Status: 201, Scopes: writeScopes},
	{Method: "PATCH", Path: "/api/documents/{id}", Tag: "documents", Summary: "Update a document", Description: "Send expectedVersion to detect a concurrent change: the write is then refused with 409 and the current document. " + unchangedVersionedWrite + " " + formerMembers + " " + documentBodyLimit, Request: DocumentUpdateInput{}, Response: domain.Document{}, Scopes: writeScopes},
	{Method: "PATCH", Path: "/api/documents/{id}/access", Tag: "documents", Summary: "Change a document's access", Description: "Owners may change general access, add or update direct user and team grants, or do both in one request.", Request: DocumentAccessUpdateInput{}, Response: DocumentAccess{}, Scopes: writeScopes},

	// Project milestones.
	{Method: "POST", Path: "/api/projects/{id}/milestones", Tag: "projects", Summary: "Create a project milestone", Request: domain.ProjectMilestoneMutationInput{}, Response: domain.ProjectMilestone{}, Status: 201, Scopes: writeScopes},
	{Method: "PATCH", Path: "/api/projects/{id}/milestones/{milestoneId}", Tag: "projects", Summary: "Update a project milestone", Description: unchangedWrite, Request: domain.ProjectMilestoneMutationInput{}, Response: domain.ProjectMilestone{}, Scopes: writeScopes},
	{Method: "DELETE", Path: "/api/projects/{id}/milestones/{milestoneId}", Tag: "projects", Summary: "Delete a project milestone", Description: "Issues in the milestone keep their project and lose the milestone.", Scopes: writeScopes},
	{Method: "POST", Path: "/api/projects/{id}/milestones/reorder", Tag: "projects", Summary: "Reorder the milestones of a project", Description: "ids must list every milestone of the project exactly once.", Request: ProjectMilestoneReorderInput{}, Response: []domain.ProjectMilestone{}, Scopes: writeScopes},

	// Project and initiative updates.
	{Method: "GET", Path: "/api/projects/{id}/updates", Tag: "projects", Summary: "List project updates", Description: "Newest first. Not paged.", Response: []domain.ProjectUpdate{}, Scopes: readScopes},
	{Method: "POST", Path: "/api/projects/{id}/updates", Tag: "projects", Summary: "Post a project update", Description: "Posting archives the project's pending update reminders and sets the project health. health defaults to the project's current one.", Request: domain.ProjectUpdateCreateInput{}, Response: domain.ProjectUpdate{}, Status: 201, Scopes: writeScopes},
	{Method: "PATCH", Path: "/api/projects/{id}/updates/{updateId}", Tag: "projects", Summary: "Edit a project update", Description: "The author or a workspace administrator. " + unchangedWrite, Request: domain.ProjectUpdateMutationInput{}, Response: domain.ProjectUpdate{}, Scopes: writeScopes},
	{Method: "DELETE", Path: "/api/projects/{id}/updates/{updateId}", Tag: "projects", Summary: "Delete a project update", Description: "The author or a workspace administrator.", Scopes: writeScopes},
	{Method: "GET", Path: "/api/initiatives/{id}/updates", Tag: "initiatives", Summary: "List initiative updates", Description: "Newest first. Not paged.", Response: []domain.InitiativeUpdate{}, Scopes: []string{"read", "initiative:read"}},
	{Method: "POST", Path: "/api/initiatives/{id}/updates", Tag: "initiatives", Summary: "Post an initiative update", Request: domain.InitiativeUpdateCreateInput{}, Response: domain.InitiativeUpdate{}, Status: 201, Scopes: []string{"write", "initiative:write"}},
	{Method: "PATCH", Path: "/api/initiatives/{id}/updates/{updateId}", Tag: "initiatives", Summary: "Edit an initiative update", Description: "The author or a workspace administrator. Same body as a project update edit; health is onTrack, atRisk or offTrack. " + unchangedWrite, Request: domain.ProjectUpdateMutationInput{}, Response: domain.InitiativeUpdate{}, Scopes: []string{"write", "initiative:write"}},
	{Method: "DELETE", Path: "/api/initiatives/{id}/updates/{updateId}", Tag: "initiatives", Summary: "Delete an initiative update", Description: "The author or a workspace administrator.", Scopes: []string{"write", "initiative:write"}},

	// Webhook management (workspace administrators, or the admin scope).
	{Method: "POST", Path: "/api/webhooks", Tag: "webhooks", Summary: "Create a webhook", Description: "The response carries the signing secret, shown only once.", Request: WebhookCreateInput{}, Response: WebhookWithSecret{}, Status: 201, Scopes: adminScopes},
	{Method: "GET", Path: "/api/webhooks/{id}", Tag: "webhooks", Summary: "Get a webhook", Response: Webhook{}, Scopes: adminScopes},
	{Method: "PATCH", Path: "/api/webhooks/{id}", Tag: "webhooks", Summary: "Update a webhook", Description: "Re-enabling a webhook resets its failure window; disabling it cancels its queued retries. Webhooks managed by an application accept only `enabled`. " + unchangedWrite, Request: WebhookUpdateInput{}, Response: Webhook{}, Scopes: adminScopes},
	{Method: "DELETE", Path: "/api/webhooks/{id}", Tag: "webhooks", Summary: "Delete a webhook", Description: "Not available for application-managed webhooks; uninstall the application instead.", Scopes: adminScopes},
	{Method: "POST", Path: "/api/webhooks/{id}/rotate-secret", Tag: "webhooks", Summary: "Rotate the signing secret", Description: "Takes effect immediately for new attempts. The new secret is returned once.", Response: WebhookWithSecret{}, Scopes: adminScopes},
	{Method: "POST", Path: "/api/webhooks/{id}/revoke-secret", Tag: "webhooks", Summary: "Revoke the signing secret", Description: "Deliveries go out unsigned (Flow-Signature-Status: unsigned) until a new secret is rotated in.", Scopes: adminScopes},
	{Method: "GET", Path: "/api/webhooks/{id}/deliveries", Tag: "webhooks", Summary: "List deliveries", Description: "The delivery log of the last 30 days, newest first, with cursor paging. Requests are stored without their payload here; fetch one delivery for it.", Params: []Param{{Name: "status", Enum: []string{"pending", "delivering", "retrying", "succeeded", "failed", "canceled"}, Description: "failed also lists deliveries that are retrying."}, {Name: "cursor", Description: "nextCursor of the previous page."}, {Name: "limit", Type: "integer", Description: "Page size (1-100, default 50)."}}, Response: store.WebhookDeliveryPage{}, Scopes: adminScopes},
	{Method: "GET", Path: "/api/webhooks/{id}/deliveries/{deliveryId}", Tag: "webhooks", Summary: "Get a delivery", Description: "With the request payload, every attempt and the first 2 KB of the response body.", Response: domain.WebhookDelivery{}, Scopes: adminScopes},
	{Method: "POST", Path: "/api/webhooks/{id}/deliveries/{deliveryId}/redeliver", Tag: "webhooks", Summary: "Redeliver", Description: "Sends the payload again as a new delivery (new id, timestamp and signature) and returns it after its first attempt. 409 while the webhook is disabled.", Response: domain.WebhookDelivery{}, Scopes: adminScopes},
	{Method: "POST", Path: "/api/webhooks/{id}/test", Tag: "webhooks", Summary: "Send a test event", Description: "Delivers a WebhookTest event once and returns the delivery.", Response: domain.WebhookDelivery{}, Scopes: adminScopes},
	{Method: "GET", Path: "/api/webhooks/{id}/failures", Tag: "webhooks", Summary: "List failed attempts", Description: "Compatibility view of the delivery log: failed attempts, newest first.", Response: []domain.WebhookFailureEvent{}, Scopes: adminScopes},
	{Method: "GET", Path: "/api/oauth-applications/{id}/webhook", Tag: "webhooks", Summary: "Get the webhook of an OAuth application", Response: ApplicationWebhookSettings{}, Scopes: adminScopes},
	{Method: "PUT", Path: "/api/oauth-applications/{id}/webhook", Tag: "webhooks", Summary: "Configure the webhook of an OAuth application", Description: "Save your settings. An enabled webhook returns secret when Flow creates it. A 200 with Warning 199 Flow means signing or the installation count is unconfirmed. Keep any secret and repeat the PUT to confirm.", Request: ApplicationWebhookInput{}, Response: ApplicationWebhookSettings{}, Scopes: adminScopes},
	{Method: "POST", Path: "/api/oauth-applications/{id}/webhook/rotate-secret", Tag: "webhooks", Summary: "Rotate the signing secret of an application webhook", Description: "The new secret is returned once (Cache-Control: no-store). With an API key: personal keys with the admin scope and access to all teams, owned by a workspace admin; audited as webhook_secret_rotated.", Response: ApplicationWebhookSettings{}, Scopes: adminScopes},
	{Method: "GET", Path: "/api/oauth-applications/{id}/webhook/secret", Tag: "oauth-applications", Summary: "Read the signing secret of an application webhook", Description: oauthCredentialNote + " Audited as webhook_secret_read. 404 when the application has no signing secret.", Response: ApplicationWebhookSecret{}, Scopes: adminScopes},

	// OAuth applications (workspace administrators, or the admin scope).
	{Method: "GET", Path: "/api/oauth-applications", Tag: "oauth-applications", Summary: "List OAuth applications", Description: "The workspace's own OAuth applications, newest first, without client secrets.", Response: []domain.OAuthApplication{}, Scopes: adminScopes},
	{Method: "POST", Path: "/api/oauth-applications", Tag: "oauth-applications", Summary: "Create an OAuth application", Description: "name is required; scopes default to read. The response carries the client secret (Cache-Control: no-store); creating an application with an API key is audited as client_secret_issued.", Request: OAuthApplicationInput{}, Response: domain.OAuthApplication{}, Status: 201, Scopes: adminScopes},
	{Method: "GET", Path: "/api/oauth-applications/{id}", Tag: "oauth-applications", Summary: "Get an OAuth application", Description: "Without its client secret.", Response: domain.OAuthApplication{}, Scopes: adminScopes},
	{Method: "PATCH", Path: "/api/oauth-applications/{id}", Tag: "oauth-applications", Summary: "Update an OAuth application", Description: "Only the given fields change. Client ID and secret are kept. " + unchangedWrite, Request: OAuthApplicationInput{}, Response: domain.OAuthApplication{}, Scopes: adminScopes},
	{Method: "DELETE", Path: "/api/oauth-applications/{id}", Tag: "oauth-applications", Summary: "Delete an OAuth application", Scopes: adminScopes},
	{Method: "GET", Path: "/api/oauth-applications/{id}/installs", Tag: "oauth-applications", Summary: "List an application's grants in the workspace", Description: "Members' active user authorizations and the actor=app installation (its app user, scopes and team access).", Response: OAuthApplicationInstalls{}, Scopes: adminScopes},
	{Method: "GET", Path: "/api/oauth-applications/{id}/failures", Tag: "oauth-applications", Summary: "List an application's webhook delivery failures", Response: []domain.WebhookFailureEvent{}, Scopes: adminScopes},
	{Method: "GET", Path: "/api/oauth-applications/{id}/manifest", Tag: "oauth-applications", Summary: "Export an application as a manifest", Description: "The OAuth app manifest, with Flow's oauth.scopes, agent and github extensions (see /.well-known/oauth-app-manifest.schema.json). Never includes secrets.", Response: OAuthAppManifest{}, Scopes: adminScopes},
	{Method: "PUT", Path: "/api/oauth-applications/{id}/manifest", Tag: "oauth-applications", Summary: "Replace an application's configuration from a manifest", Description: "Send the full manifest. Omitted optional blocks are cleared. You keep the client ID and secret. When Flow creates a signing secret, you receive webhookSecret. On 200 with Warning 199 Flow, repeat the PUT to confirm signing. Invalid manifests return 400 with issues.", Request: OAuthAppManifest{}, Response: ManifestApplication{}, Scopes: adminScopes},
	{Method: "POST", Path: "/api/oauth-applications/manifest", Tag: "oauth-applications", Summary: "Create an application from a manifest", Description: "Save clientSecret and any webhookSecret from the 201 response (Cache-Control: no-store). With Warning 199 Flow, confirm signing by sending the full manifest by PUT to the returned application ID. Invalid manifests return 400 with issues.", Request: OAuthAppManifest{}, Response: ManifestApplication{}, Status: 201, Scopes: adminScopes},
	{Method: "POST", Path: "/api/oauth-applications/manifest/validate", Tag: "oauth-applications", Summary: "Validate a manifest", Description: "Always 200: valid with a preview of the application, or the issues found.", Request: OAuthAppManifest{}, Response: OAuthAppManifestValidation{}, Scopes: adminScopes},

	// OAuth application credentials. See oauthCredentialNote.
	{Method: "GET", Path: "/api/oauth-applications/{id}/client-secret", Tag: "oauth-applications", Summary: "Read an application's client secret", Description: oauthCredentialNote + " Audited as client_secret_read.", Response: OAuthApplicationClientSecret{}, Scopes: adminScopes},
	{Method: "POST", Path: "/api/oauth-applications/{id}/rotate-secret", Tag: "oauth-applications", Summary: "Rotate an application's client secret", Description: oauthCredentialNote + " The previous secret stops working immediately. Audited as client_secret_rotated.", Response: OAuthApplicationClientSecret{}, Scopes: adminScopes},
	{Method: "GET", Path: "/api/oauth-applications/{id}/developer-token", Tag: "oauth-applications", Summary: "Read the app user's active developer token", Description: oauthCredentialNote + " 404 when the app user has no active developer token. Audited as developer_token_read.", Response: ApplicationToken{}, Scopes: adminScopes},
	{Method: "POST", Path: "/api/oauth-applications/{id}/developer-token", Tag: "oauth-applications", Summary: "Create a developer token", Description: oauthCredentialNote + " actor=app (default) returns the app user's active token (existing: true) or creates one with the given scopes, installing the application for all public teams if needed; actor=user creates a token of the caller through the application. Audited as developer_token_created (or developer_token_read for an existing token).", Request: DeveloperTokenInput{}, Response: ApplicationToken{}, Scopes: adminScopes},
}

func withOrderings(operation Operation, orderings ...string) Operation {
	if len(orderings) > 0 {
		operation.Orderings = orderings
	} else {
		operation.Orderings = []string{"createdAt"}
	}
	return operation
}
