# List page inventory

The limits below count rows in a response page. Paths are relative to
`/api/` unless shown with a leading slash. A dash means the web app supplies
no explicit size, including routes it does not call. The SDK, MCP and worker
sections below give their sizes separately. No HTTP route uses `pageSize`.
Keep filters and ordering fixed and use the returned continuation even on
short pages. See [configuration](configuration.md#list-page-sizes) for the
exceptions and their reasons.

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
| `workspace/audit-log` | 1–250 | 250 → 100 | Settings uses the array below |
| `issue-records` | 1–100 | 100 → 100 | Uses the legacy form below |

## Other page contracts

For a `cursor` parameter use the response's next cursor. “Header” means
`X-Next-Cursor`. Strict size checks and existing smaller defaults for invalid
sizes still apply.

| GET paths | Size and continuation | Old → new page | Web request |
| --- | --- | --- | --- |
| `issue-records` | `limit`, `cursor` | 500 → 500 for browser sessions, 100 otherwise | List 100, scoped reads and Insights fallback 500, ID batches up to 500, pickers 50 or 250, mentions 8 or 50, search 50, customer details 5 or 10, settings 30, releases 100 |
| `issues` | `limit`, `cursor` | 100 → 100 | Client uses issue records |
| `issue-records/search-ids` | `limit`, `truncated` flag only | 20,000 → 20,000 for everyone, default 5,000 | — |
| `issue-records/{id}/related` | Array without a cursor | 500 → 500 related IDs for everyone | One request |
| `issue-records/{id}/history`, `issue-records/{id}/context` | `commentsCursor`, `activitiesCursor` | 100 → 100 each for comments and activities | Follows history cursors |
| `issue-records/{id}/similar` | `limit`, ranked results | 20 → 20 | 5 |
| `release-ci/releases` | `limit`, recent results | 50 → 50 | — |
| `projects` | `limit`, `cursor` | 100 → 100 | 1, 50, 100 |
| `projects/{id}/progress-history` | `limit` 1–256, `before` | 256 → 100 per series | Follows dates until complete |
| `projects/{id}/history`, `initiatives/{id}/history`, `documents/{id}/history` including summary | `limit`, `cursor` | 200 → 200 for browser sessions, 100 otherwise | One request for 200 |
| `projects/{id}/relations`, `initiatives/{id}/relations`, `documents/{id}/drafts` | `limit`, `cursor` | 200 → 100 | Default 50 |
| `releases/{id}/notes`, `releases/{id}/history`, `agent/activities`, `ai/conversations` | `limit`, `cursor` | 200 → 100 | — |
| `notifications` | `limit`, `cursor` | 500 → 500 for browser sessions, 100 otherwise | Badge or linked item 1, Inbox and pending 50, refresh up to 500 per request, cached workspace refresh up to 20 requests |
| `events` | `limit`, `cursor` from header | 500 → 500 | — |
| `realtime/changes`, `sync/changes` | `limit`, `since` or `after` respectively | 500 → 100, default 200 → 100 | Sync 100 |
| `sync/changes?surface=local-store`, `sync/records` including local store and window modes | `limit`, change or record cursor | 100 → 100 | Up to 100 |
| `resource-windows/members`, `resource-windows/trash` | `limit`, `cursor` | 100 → 100 | 50 |
| `projects/{id}/updates?window=1`, `initiatives/{id}/updates?window=1` | `limit`, `cursor` | 100 → 100 | 20 |
| `drafts` | Fixed, `cursor` from header | 1,000 → 100, also 4 MiB | Follows header |
| `agent/sessions?cursor=` | Fixed, `cursor` | 200 → 100 | Follows to end |
| `workspace/audit-log` array | Fixed, no cursor | 1,000 → 1,000 for everyone | One Settings request, newest first |
| `loops/{id}/runs/{runId}/events` | Fixed, `after` last sequence, no continuation flag | 1,000 → 1,000 for everyone | — |
| `webhooks/{id}/deliveries` | `limit`, `cursor` | 100 → 100 | — |
| `reviews` | `limit`, `cursor` from header | 100 → 100 | Follows header |
| `coding/repositories`, `coding/environments/{id}/snapshots` | `limit`, repositories also take `cursor` | 100 → 100 | — |
| `search`, `search/semantic` | `limit`, semantic search also takes `cursor` | 100 → 100 | Search 12, 40 or 50, semantic 40 |
| `dashboards`, `posts`, `feed`, `meetings` | `limit`, `cursor` | 100 → 100 | Default 30 |
| `pulse/feed` | `limit`, `cursor` | 100 → 100 | 30 |
| `workflows`, `workflow-runs`, `imports`, `exports`, `migrations` | `limit`, `cursor` from header | 100 → 100 | Default 50 |
| `agent-tasks`, `agent-tasks/{id}` activities, `coding/sessions` | Fixed, activities use `after` | 100 → 100 | — |
| `loops/{id}/runs`, `integrations/{provider}/chat/chats` | Fixed, chat uses `cursor` | 50 → 50 | — |
| `/internal/coding-runtime/inbox` | Fixed, `after` last sequence | 200 → 100 | Runner advances on each item |
| `/internal/agent-runtime/runs/{id}/elicitations` | Fixed, `after` version | 20 → 20 | Agent worker watches by version |
| `/scim/v2/{workspace}/Users`, `Groups` and POST searches at `Users/.search`, `Groups/.search`, `.search` | `count`, `startIndex` | 1,000 → 100, zero requests totals only | — |

The size applies to top-level rows. Nested descendants, inline detail fields,
aggregate counts, file exports, bootstrap and live streams have separate
contracts. Existing arrays with no paging parameters keep their response
shape, including documents, releases, webhooks, updates without window mode
and agent sessions without a cursor.

**Exception.** `webhooks/{id}/failures` can return more than 100 entries
without a cursor. It lists failed attempts from up to 50 deliveries plus
older failures. The counter charges 50 rows (51 points).

ID search uses 5,000 for missing limits and values outside 1–20,000.
The list counter uses this same size rule. A truncated response has no second
page. A trash request with a nonempty `resourceId` reads a single entry and
costs no list points.

For each issue, `/related` takes the first 500 IDs before visibility checks.
`/context` can also return up to 500 related issues from up to 1,000 IDs.

For audit paging, start with the connection. It scans up to 50,000 entries
and orders timestamp ties by descending ID. The Settings array uses descending insertion sequence.
For loop events, continue with `after` set to the last `seq` until the array is empty.

Without recipient state, the Inbox refreshes up to 500 rows in the main
list. With recipient state it follows cursors to refill the loaded window
in requests of up to 500 rows. Either way, it can fetch and append one
more linked notification by ID.

## SDK, tools and worker

The TypeScript SDK connection helper defaults to 50. Callers can supply a
size up to 250, or 100 for issue connections. Iteration, `pages()` and `all()`
follow only later pages. Starting at the last page, fetch earlier pages explicitly.

```ts
const teams = await client.teams({ last: 250 })
while (teams.pageInfo.hasPreviousPage) await teams.fetchPrevious()
// teams.nodes now contains the accumulated pages in server order.
```

The webhook delivery helper defaults to 50. Raw operations pass caller
parameters through.
The worker uses tools for list reads. It supplies no further HTTP page sizes.

At `/mcp` and `/mcp/readonly`, paged tools use `limit`, `cursor` and
`nextCursor` unless noted. These tools read in process. The last column
records explicit worker requests. The 20 tools marked 250 → 100 still
accept `limit` from 1 to 250. They return up to 100 results and supply
`nextCursor` for continuation. `list_projects` accepts only 1–50.

New label cursors resume from the last returned label's position and ID, counting
archived labels when locating the position. If the anchor no longer matches,
start again without a cursor. Older numeric cursors count active labels.

| Tools | Default | Old → new page | Worker |
| --- | ---: | --- | --- |
| `list_teams`, `list_users`, `list_issue_labels`, `list_project_labels`, `list_initiative_labels` | 50 | 250 → 100 | — |
| `list_projects` | 50 | 50 → 50 | — |
| `list_issues`, `list_initiatives`, `list_documents`, `list_views`, `list_customers` | 50 | 250 → 100 | Cleanup 50, issue checks 50, long task instructions now request 100 and follow the cursor in place of 250 |
| `list_comments` | 50 | 250 → 100 for other parents, issue and document comments already 100 | — |
| `list_release_pipelines`, `list_releases`, `list_release_notes`, `list_diffs`, `list_agent_skills`, `list_project_activity`, `list_templates`, `get_status_updates` | 50 | 250 → 100 | — |
| `get_agent_session` messages | 100 | 250 → 100 | — |
| `list_issue_history`, `list_notifications` | 50 | 100 → 100 | — |
| `list_agent_sessions` | Fixed task list | 100 → 100 | — |
| `list_document_history` | 20 | 50 → 50 | — |

`search_issues` (default 20, maximum 50) and `search_documents` (default 10,
maximum 25) take `limit` and return ranked matches and a total. Neither
accepts `cursor` or returns `nextCursor`.

`list_cycles`, `list_issue_statuses` and `list_milestones` have no page-size
parameter.

`search_documentation` accepts a page number, defaults to page 1 and returns
up to four built-in topics with `hasMore=false`.

## Lists without a page-size parameter

These additional list handlers have no caller-selected page size or page
continuation. Old and new pagination limits are both inapplicable. Web,
SDK, tool and worker callers pass no size for these forms. Provider-specific
paths below use placeholders.

GET requests to `auth/providers`, `oauth/installation-teams`,
`issue-suggestions`, `search/filter-suggestions`, `/scim/v2/{workspace}/Schemas`
and `/scim/v2/{workspace}/ResourceTypes` cost 101 points each.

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
