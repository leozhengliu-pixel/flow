# List page inventory

The limits below count rows in a response page. Paths are relative to
`/api/` unless shown with a leading slash. A dash means the web app supplies
no explicit size, including routes it does not call. The SDK, MCP and worker
sections below give their sizes separately. No HTTP route uses `pageSize`.
Keep filters and ordering fixed and use the returned continuation even on
short pages. See [configuration](configuration.md#list-page-sizes) for the
two larger pages.

## Public connections

Use `first` with `after` or `last` with `before`. The default is 50. Follow
`pageInfo.endCursor` when `hasNextPage` or `pageInfo.startCursor` when
`hasPreviousPage`. In connection mode `limit` and `cursor` alias the forward
parameters. On routes with a legacy form, use `connection=1` to select a
connection with just those aliases. Requests above the input maximum return 400.

| GET paths | Accepted size | Old → new page | Web request |
| --- | --- | --- | --- |
| `teams`, `workflow-states`, `issue-labels`, `cycles`, `project-milestones`, `initiatives` | 1–250 | 250 → 100 | — |
| `users` | 1–250 | 250 → 100 | People picker 50 |
| `comments`, `attachments`, `customers`, `customer-requests` | 1–250 | 250 → 100 | — |
| `projects`, `releases`, `webhooks` | 1–250 | 250 → 100 | Legacy lists below |
| `documents` | 1–250 | 250 → 100 | Picker 20 |
| `workspace/audit-log` | 1–250 | 250 → 100 | Settings now follows 100 at a time through the newest 1,000 |
| `issue-records` | 1–100 | 100 → 100 | Uses the legacy form below |

## Other page contracts

For a `cursor` parameter use the response's next cursor. “Header” means
`X-Next-Cursor`. Strict size checks and existing smaller defaults for invalid
sizes still apply.

| GET paths | Size and continuation | Old → new page | Web request |
| --- | --- | --- | --- |
| `issue-records` | `limit`, `cursor` | 500 → 500 for browser sessions, 100 otherwise | List 100, scoped reads and Insights fallback 500, ID batches up to 500, pickers 50 or 250, mentions 8 or 50, search 50, customer details 5 or 10, settings 30, releases 100 |
| `issues` | `limit`, `cursor` | 100 → 100 | Client uses issue records |
| `issue-records/search-ids` | `limit`, `truncated` flag only | 20,000 → 100, default 5,000 → 100 | — |
| `issue-records/{id}/related` | Fixed, `cursor` from header | 500 → 100 | Follows header within existing set of up to 500 IDs |
| `issue-records/{id}/history`, `issue-records/{id}/context` | Fixed per stream, `commentsCursor`, `activitiesCursor` | 100 → 100 each | Follows history cursors |
| `issue-records/{id}/similar` | `limit`, ranked results | 20 → 20 | 5 |
| `release-ci/releases` | `limit`, recent results | 50 → 50 | — |
| `projects` | `limit`, `cursor` | 100 → 100 | 1, 50, 100 |
| `projects/{id}/progress-history` | `limit` 1–256, `before` | 256 → 100 per series | Follows dates until complete |
| `projects/{id}/history`, `initiatives/{id}/history`, `documents/{id}/history` including summary | `limit`, `cursor` | 200 → 100 | Asks for 200 and follows through 200 |
| `projects/{id}/relations`, `initiatives/{id}/relations`, `documents/{id}/drafts` | `limit`, `cursor` | 200 → 100 | Default 50 |
| `releases/{id}/notes`, `releases/{id}/history`, `agent/activities`, `ai/conversations` | `limit`, `cursor` | 200 → 100 | — |
| `notifications` | `limit`, `cursor` | 500 → 100 | Badge or linked item 1, inbox and pending 50, refresh up to 500 per request, full read up to 10,000 rows |
| `events` | `limit`, `cursor` from header | 500 → 500 | — |
| `realtime/changes`, `sync/changes` | `limit`, `since` or `after` respectively | 500 → 100, default 200 → 100 | Sync 100 |
| `sync/changes?surface=local-store`, `sync/records` including local store and window modes | `limit`, change or record cursor | 100 → 100 | Up to 100 |
| `resource-windows/members`, `resource-windows/trash` | `limit`, `cursor` | 100 → 100 | 50 |
| `projects/{id}/updates?window=1`, `initiatives/{id}/updates?window=1` | `limit`, `cursor` | 100 → 100 | 20 |
| `drafts` | Fixed, `cursor` from header | 1,000 → 100, also 4 MiB | Follows header |
| `agent/sessions?cursor=` | Fixed, `cursor` | 200 → 100 | Follows to end |
| `workspace/audit-log` array | Fixed, use connection to continue | 1,000 → 100 | Switched to connection |
| `loops/{id}/runs/{runId}/events` | Fixed, `after` last sequence | 1,000 → 100 | — |
| `webhooks/{id}/deliveries` | `limit`, `cursor` | 100 → 100 | — |
| `reviews` | `limit`, `cursor` from header | 100 → 100 | Follows header |
| `coding/repositories`, `coding/environments/{id}/snapshots` | `limit`, repositories also take `cursor` | 100 → 100 | — |
| `search`, `search/semantic` | `limit`, semantic search also takes `cursor` | 100 → 100 | Search 12 or 50, semantic 40 |
| `dashboards`, `posts`, `feed`, `meetings` | `limit`, `cursor` | 100 → 100 | Default 30 |
| `pulse/feed` | `limit`, `cursor` | 100 → 100 | 30 |
| `workflows`, `workflow-runs`, `imports`, `exports`, `migrations` | `limit`, `cursor` from header | 100 → 100 | Default 50 |
| `agent-tasks`, `agent-tasks/{id}` activities, `coding/sessions` | Fixed, activities use `after` | 100 → 100 | — |
| `loops/{id}/runs`, `webhooks/{id}/failures`, `integrations/{provider}/chat/chats` | Fixed, chat uses `cursor` | 50 → 50 | — |
| `/internal/coding-runtime/inbox` | Fixed, `after` last sequence | 200 → 100 | Runner advances on each item |
| `/internal/agent-runtime/runs/{id}/elicitations` | Fixed, `after` version | 20 → 20 | Agent worker watches by version |
| `/scim/v2/{workspace}/Users`, `Groups` and POST searches at `Users/.search`, `Groups/.search`, `.search` | `count`, `startIndex` | 1,000 → 100, zero requests totals only | — |

The size applies to top-level rows. Nested descendants, inline detail fields,
aggregate counts, file exports, bootstrap and live streams have separate
contracts. Existing arrays with no paging parameters keep their response
shape, including documents, releases, webhooks, updates without window mode
and agent sessions without a cursor. The ID search has no cursor. The
repository's performance script asks for 50 IDs.

## SDK, tools and worker

The TypeScript SDK connection helper defaults to 50. Callers can supply a
size up to 250, or 100 for issue connections. Forward and backward helpers
use page information, including iteration through all pages. The webhook
delivery helper defaults to 50. Raw operations pass caller parameters through.
The worker uses tools for list reads. It supplies no further HTTP page sizes.

At `/mcp` and `/mcp/readonly`, paged tools use `limit`, `cursor` and
`nextCursor` unless noted. These tools read in process. The last column
records explicit worker requests.

| Tools | Default | Old → new page | Worker |
| --- | ---: | --- | --- |
| `list_teams`, `list_users`, `list_issue_labels`, `list_project_labels`, `list_initiative_labels` | 50 | 250 → 100 | — |
| `list_issues`, `list_projects`, `list_initiatives`, `list_documents`, `list_views`, `list_customers` | 50 | 250 → 100 | Cleanup 50, issue checks 50, long task instructions now request 100 and follow the cursor in place of 250 |
| `list_comments` | 50 | 250 → 100, issue and document comments already 100 | — |
| `list_release_pipelines`, `list_releases`, `list_release_notes`, `list_diffs`, `list_agent_skills`, `list_project_activity`, `list_templates`, `get_status_updates` | 50 | 250 → 100 | — |
| `get_agent_session` messages | 100 | 250 → 100 | — |
| `list_issue_history`, `list_notifications` | 50 | 100 → 100 | — |
| `list_agent_sessions` | Fixed task list | 100 → 100 | — |
| `list_document_history`, `search_issues` | 20 | 50 → 50 | — |
| `search_documents` | 10 | 25 → 25 | — |

`list_cycles`, `list_issue_statuses` and `list_milestones` have no page-size
parameter.

`search_documentation` accepts a page number, defaults to page 1 and returns
up to four built-in topics with `hasMore=false`.

## Lists without a page-size parameter

These additional list handlers have no caller-selected page size or page
continuation. Old and new pagination limits are both inapplicable. Web,
SDK, tool and worker callers pass no size for these forms. Provider-specific
paths below use placeholders.

| Area | GET paths relative to `/api/` |
| --- | --- |
| Account | `account/code-host-accounts`, `account/connections`, `account/data-exports`, `account/identities`, `account/passkeys`, `account/sessions` |
| Access | `api-keys`, `application-installations`, `application-policies`, `identity-providers`, `scim/tokens`, `oauth/authorized-applications`, `oauth-applications`, `oauth-applications/{id}/failures`, `oauth-applications/{id}/installs`, `oauth-applications/{id}/sync-groups` |
| Workspace | `workspace/agent-feedback`, `workspace/audit-log/types`, `workspaces/{workspaceKey}/deleted-teams`, `realtime/presence`, `notification-deliveries`, `push-subscriptions`, `customer-taxonomy` |
| Team | Under `teams/{id}/` the paths are `default-favorites`, `email-intake-addresses`, `labels`, `members`, `recurring-issues`, `resources`, `states`, `templates`, `triage-responsibilities`, `triage-rules` |
| Issues | `labels`, `issue-templates`, `issue-records/groups`, and `comment-actions`, `permissions`, `suggestions` under both `issues/{id}/` and `issue-records/{id}/` |
| Projects and documents | `project-templates`, `projects/{id}/updates`, `initiatives/{id}/updates`, `documents`, `document-templates`, `documents/{id}/comments`, `documents/{id}/permissions`, `documents/{id}/subscribers` |
| Automation | `agent/sessions`, `agent/skills`, `coding/environments`, `coding/models`, `coding/sessions/{id}/artifacts`, `loop-templates`, `loops`, `loops/{id}/versions`, `releases`, `release-pipelines`, `webhooks` |
| Integrations | `integrations`, `integrations/{provider}/available-installations`, `integrations/{provider}/chat/initiatives/{initiativeId}/bindings`, `integrations/{provider}/chat/projects/{projectId}/groups`, `{provider}/links`, `{provider}/remote/projects`, `{provider}/remote/projects/{projectId}/statuses` |
