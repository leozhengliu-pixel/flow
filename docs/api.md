# Flow REST API

This page is the reference for integrating with Flow over HTTP: authentication,
pagination, filtering, errors, rate limits, files, attachments, customers, the
audit log, prefilled issue links, versioning and the MCP server. Application
registration, OAuth installation and agents are covered in
[developers.md](developers.md).

The machine-readable contract is [`openapi.json`](openapi.json) (OpenAPI 3.1).
Operations tagged with a resource (identity, teams, issues, files, …) carry
request and response schemas reflected from the server's Go types, so clients
can be generated with any OpenAPI generator. Remaining routes are listed as an
inventory and may change without notice. Regenerate the file after changing
routes or contract types:

```bash
node scripts/generate-openapi.mjs          # writes docs/openapi.json
node scripts/generate-openapi.mjs --check  # CI: fails when stale
```

## Inbox pages

The internal `GET /api/notifications` route includes `unreadCount` by default.
It counts unread notifications across Inbox pages. The first page always
includes the field, even when the count is zero. Browser requests for a specific
`id` or `pendingDesktop=true` skip the calculation and return zero when the
field is present.

For Load more, pass the previous page’s nonempty `nextCursor` as `cursor` and
set `skipUnreadCount=true` to omit the count. The same notifications, order,
`hasMore` and `nextCursor` apply. Keep the current badge on Load more, even if
an older server returns a count. Leave the option out on refresh.

## Insights count charts

For `aggregate=insightCountsV1`, the internal groups route requires
`groupBy=none`, `slice` and `segment`. Supply each query parameter at most once.
Pass multiple IDs in a single comma-separated value.

```http
GET /api/issue-records/groups?aggregate=insightCountsV1&groupBy=none&slice=status&segment=priority
```

Use `status`, `statusType` or `priority` for the slice and `priority` or
`none` for the segment. The same workspace, viewer, team restrictions,
`teamId`, `includeSubTeams`, `projectId`, `stateId`, `q` and `filter` apply
as on issue pages. Use `archived=false` (default) or `archived=all`. The optional booleans
`hideEmptySlice` and `hideEmptySegment` exclude priority zero on that axis.

A complete `InsightCountsV1` answer carries `kind`, `complete`, `slice`,
`segment`, `issueCount`, positive `rows` and `segments` (key and count),
`cells` (row, segment and count), and contributing `states` (id, name,
type and color). Both status slices use raw state IDs for workflow merging.
Priority keys are strings from `0` through `4`. The unsegmented key is
`all`. Missing cells count as zero. Read ordinary issue pages for drill-down,
for a release scope, or on `{"kind":"insightCountsV1","complete":false,"fallback":"pages"}`.
A fallback has no figures. Access errors end the read.

## Authentication

| Credential | Header | Rate-limit bucket |
| --- | --- | --- |
| Personal API key (`flow_api_…`, Settings › API) | `Authorization: Bearer <key>` | per user (all of a user's keys share it) |
| OAuth access token (`flow_oauth_…`) | `Authorization: Bearer <token>` | per user (or app user) and application |
| Browser session | cookie + `X-Workspace-Key: <workspace>` | exempt by default |

API keys and OAuth tokens belong to one workspace and select it automatically.
A bearer token that is invalid is rejected; Flow never falls back to a browser
cookie on the same request.

Scopes: `read`, `write`, `admin`, `create_issues` (`issues:create`),
`create_comments` (`comments:create`) and the application scopes
`customer:read|write`, `initiative:read|write`, `release:read|create`,
`releaseStage:update`, `app:assignable`, `app:mentionable`. Team-restricted
keys and application team access intersect the owner's access with the selected
teams for records, referenced IDs and counts. A selected policy with no teams
grants no team content; an unrestricted key keeps the owner's access. App
scopes also apply to references. These rules apply to REST, bootstrap and MCP.
Releases follow the teams of their pipeline. Changing or deleting a pipeline of
several teams, or its access key, needs a key with all of them.
Restricted keys see webhook subscriptions only when all their selected teams
are within the key's teams; delivery snapshots and previous values are projected
again when read through a key. Outbound webhook delivery uses the subscription's
own authorization.

```bash
curl --fail-with-body "$FLOW_BASE_URL/api/viewer" -H "Authorization: Bearer $FLOW_TOKEN"
```

`GET /api/viewer` returns the user, workspace, role, `actor` (`user` or `app`),
`authentication` (`session`, `apiKey`, `oauth`), scopes, team restriction and,
for OAuth tokens, the application. `GET /api/organization` returns the
workspace with user and team counts.

## Lists and pagination

Lists are Relay-style connections:

```json
{ "nodes": [ … ], "pageInfo": { "hasNextPage": true, "hasPreviousPage": false, "startCursor": "…", "endCursor": "…" } }
```

| Parameter | Meaning |
| --- | --- |
| `first` (alias `limit`) | Requested rows forward, 1-250, default 50 |
| `after` (alias `cursor`) | Continue after `pageInfo.endCursor` |
| `last` / `before` | Page backward from `pageInfo.startCursor` |
| `orderBy` | `createdAt` (default) or `updatedAt`; newest first |
| `includeArchived` | Include archived resources (default `false`) |
| `filter` | Filter object, see below |

Connection pages return at most 100 nodes. The server accepts `first` and
`last` up to 250 for compatibility, except issue connections which accept
up to 100. Larger inputs return 400. Use `hasNextPage` or `hasPreviousPage`
even when the response contains fewer rows than requested. To read backward,
start with `last` and pass each `startCursor` as `before` while `hasPreviousPage`
is true. The [SDK example](sdk.md#pagination) uses `fetchPrevious()`.

Treat cursors as opaque. Keep the same filters and ordering between pages.
New records can appear as you page. If a record’s sort key or membership in
the result changes, it can move across the cursor. When rows share a
timestamp and ID, new cursors distinguish their positions in source order.
Older cursors without a position still exclude the whole tie.

The [list inventory](list-pages.md) also covers routes outside the public
connection contract. Browser sessions can read 200 rows of project, initiative
or document history and 500 notifications per request. API keys and OAuth
tokens receive up to 100 on these routes. Pass `nextCursor` as `cursor`.

For all authorized callers, related issues use the first 500 related IDs.
Loop event arrays contain up to 1,000 rows with no continuation flag. To
continue, pass the last `seq` as `after`. Issue ID search accepts `limit` from
1 to 20,000 and otherwise uses 5,000. It reports `truncated` without a cursor.
Domain events retain their 500-row maximum and `X-Next-Cursor` header.

| Endpoint | Nodes | Extra parameters |
| --- | --- | --- |
| `GET /api/teams` | Team | |
| `GET /api/users` | User | `includeDisabled` |
| `GET /api/workflow-states` | WorkflowState | `teamId` |
| `GET /api/issue-labels` | IssueLabel | `teamId`, `resourceType` (`issue`, `project`, `all`) |
| `GET /api/cycles` | Cycle | `teamId` |
| `GET /api/projects` ¹ | Project | `teamId` |
| `GET /api/project-milestones` | ProjectMilestone | `projectId` |
| `GET /api/initiatives` | Initiative | |
| `GET /api/documents` ¹ | Document | `teamId`, `creatorId`, `icon`, `q`, `query` |
| `GET /api/comments` | Comment | exactly one of `issueId`, `documentId`, `projectId`, `initiativeId` |
| `GET /api/attachments` | Attachment | `issueId` and/or `url` |
| `GET /api/customers` | Customer | |
| `GET /api/customer-requests` | CustomerRequest (need) | `customerId`, `issueId`, `projectId` |
| `GET /api/releases` ¹ | Release | `pipelineId` |
| `GET /api/webhooks` ¹ | Webhook (admins) | |
| `GET /api/workspace/audit-log` ¹ | AuditLogEntry (admins) | see [Audit log](#audit-log) |

¹ Older list routes keep their original response (an array, or the project
directory page) unless a pagination argument (`first`, `last`, `after`,
`before` or `orderBy`) or `connection=1` is present. The OpenAPI document
describes both shapes (`oneOf`, and `x-flow-response-shapes` for generators).

Document pages and the array form match `creatorId` and `icon` exactly after
trimming the supplied value, and ignore blanks. In pages, `q` matches a
case-insensitive substring of the title. In the array it searches title and
content. Use `query` for indexed keyword search across titles and content in
pages. To page with `limit` and `cursor`, also set `connection=1`. Keep the same
filters, including the order of team IDs and the exact `filter` JSON. If you
get `400 INVALID_INPUT` for a filter mismatch, restart without the cursor.

The array accepts one `teamId`, `archived` (`false`, `true` or `all`), `q`,
`creatorId` and `icon`. With `creatorId`, set `includeMissingCreator=true` to
also return visible documents with no creator ID. For example,
`GET /api/documents?archived=false&creatorId=u1&icon=Diary&includeMissingCreator=true`
returns active Diary entries by `u1` and those with no creator ID.

With a team-restricted key, both forms of `GET /api/releases` list and count
only issues the key can read. Labels embedded in issues omit `issueCount`.
Use `GET /api/issue-labels` for counts. When creating or editing an initiative,
`projectIds` keeps the first occurrence of each ID in the supplied order.

`GET /api/issue-records` returns a connection (default 50, maximum 100)
with `first`/`after`, `last`/`before`, `orderBy`
(`createdAt` default, `updatedAt`, `priority`, `title`, `sortOrder`),
or `connection=1`.
Use `orderDirection=asc` or `desc` to change direction. This parameter alone
does not select a connection. Use `last` without `before` for the final page.
Add `includeTotal=true` for `totalCount`.

Otherwise the response is `{items, hasMore, nextCursor, total}`. Page forward
with `limit` (default 100) and `cursor`. Browser sessions can receive up to
500 issues per page. API keys and OAuth tokens receive at most 100.
The default order is
`sort=sortOrder&direction=asc`. Without `includeTotal=true`, `total` is -1.
With `nested=true`, the page size applies to top-level items. Up to 1,000 matching
sub-issues appear separately in `descendants`. Check `descendantsTruncated` for
additional matches.

Both forms accept `archived=false` (default), `true` (only archived) or `all`.
On connections, `includeArchived=true` selects `all` if you omit `archived`.
`filter` takes the filter tree used by saved views (`IssueFilter` in the
OpenAPI document). For issue lists and group counts, pass a comma-separated
list of release IDs or slugs in `releaseId`. If the set of issues in a selected
release changes, the next page can return HTTP 400. Restart at the first page.

`GET /api/issue-records/{id}` accepts an ID or an identifier such as `ENG-123`. For `creator` or `creatorId`,
`is`, `isNot`, `in` and `notIn` compare the creator ID. The empty and
nonempty checks also use the ID, even when a display name remains.

### Single records

`GET /api/teams/{id}` (id or key), `/api/users/{id}` (id or `me`),
`/api/workflow-states/{id}`, `/api/issue-labels/{id}`, `/api/cycles/{id}`,
`/api/projects/{id}` (id or `slugId`), `/api/initiatives/{id}` (id or
`slugId`) and `/api/customers/{id}` return one record with the visibility of
the matching list (a record you cannot see is a `NOT_FOUND`). Archived records
are returned.

`GET /api/projects/{id}/progress-history` takes the canonical project ID and
uses project visibility and the credential's team grant. For a project spanning
teams outside a selected-team API key's grant, all five series are empty.
The optional `from` and `to` parameters are inclusive UTC dates (`YYYY-MM-DD`).
The server accepts `limit` from 1 to 256 and returns at most 100 samples
per series (default 100), newest page first with samples in ascending date order. When `before`
is returned, pass it back with the same date range to fetch the preceding page.

Workspace bootstrap responses omit `issueCountHistory`, `scopeHistory`,
`completedScopeHistory`, `inProgressScopeHistory`, and `progressHistory`.
Project detail keeps the five deprecated properties as empty arrays for one
release. Use the history endpoint for the populated series.

Comments on issues and documents are read from an index and are ordered by
`createdAt` only; they do not accept `filter`.

Prefer webhooks over polling. When you must poll, order by `updatedAt` and
stop at the first node you have already seen.

### Record ids

Treat every id as an opaque string: compare it for equality, store it whole
(up to 191 bytes) and pass it back unchanged. Do not parse it, match it
against a pattern such as `prefix_\d+$` or derive a time from it.

Ids Flow generates today look like `<prefix><19 digits>_<10 characters>`, for
example `evt_1793112233445566778_k3j9x0abcd` or
`notification_webhook_disabled_<webhook id>_1793112233445566778_k3j9x0abcd`:
the digits are a zero-padded creation time in nanoseconds and the characters
are random lowercase base32, so ids created at the same instant on different
servers stay distinct. The generated part uses only digits, lowercase
letters and `_`, so it is safe in URLs. Ids of one kind created by Flow sort by creation time as plain
strings, after ids in the older `<prefix><digits>` shape; records keep the
id they were created with, so both shapes appear in one workspace. Ids that
are a sequence (`issue_42`) or derived from another record or a schedule
(one notification per project update due time) keep their shape. To order
records, sort by `createdAt` rather than by id. Issue identifiers such as
`ENG-123` are not ids and keep their `KEY-number` shape.

## Filtering

Issue filter trees accept `{"field":"team","operator":"in","values":["team-id","other-team-id"]}`.
`teamId` is an alias. Use `is`, `isNot`, `in` (any of), or `notIn` (none of), with
nonempty team IDs. A parent team matches only its own issues; its sub-teams must
be selected explicitly. Team predicates compose with `and`, `or`, and `not` and
never broaden the caller's team access. The TypeScript SDK's `IssueFilter` uses
the same shape. MCP `list_issues`, `count_issues`, and `search_issues` accept this
tree in `filter`, combined with their other arguments using AND.

The web search endpoints `/api/search` and `/api/search/semantic` accept the same
JSON tree in the `filter` query parameter. For non-issue search results, Team
matches the teams of projects, documents, and team views; unrelated resource
types do not match either positive or negative Team predicates.

`filter` is a JSON object. Conditions in one
object must all match; `and`/`or` take arrays of filters.

```bash
curl -G "$FLOW_BASE_URL/api/projects" -H "Authorization: Bearer $FLOW_TOKEN" \
  --data-urlencode 'first=20' \
  --data-urlencode 'filter={"status":{"type":{"eq":"started"}},"updatedAt":{"gt":"-P2W"},"or":[{"lead":{"email":{"eq":"ada@example.com"}}},{"teams":{"key":{"eq":"ENG"}}}]}'
```

| Comparators | Applies to |
| --- | --- |
| `eq`, `neq`, `in`, `nin`, `null` | every field |
| `lt`, `lte`, `gt`, `gte` | numbers, dates |
| `eqIgnoreCase`, `neqIgnoreCase`, `startsWith`, `startsWithIgnoreCase`, `notStartsWith`, `endsWith`, `notEndsWith`, `contains`, `notContains`, `containsIgnoreCase`, `notContainsIgnoreCase` | strings |

Relations (`team`, `lead`, `owner`, `customer`, `project`, …) are objects:
filter on their fields (`{"team":{"key":{"eq":"ENG"}}}`); a comparator applied
to the relation itself compares its id. List fields (`teams`, `labels`,
`domains`, `externalIds`, …) match when any element matches; `every` and
`some` make that explicit. Dates accept RFC 3339 timestamps, `YYYY-MM-DD` and
ISO 8601 durations relative to now (`-P2W` two weeks ago, `P1D` tomorrow).
Each endpoint's filterable fields are listed in the OpenAPI `filter`
parameter; an unknown field or comparator is an `INVALID_INPUT` error.

## Errors

Before routing, Flow returns HTTP 400 with `type` set to `INVALID_INPUT` and
`code` set to `invalid_path` for a rejected [request path](configuration.md#request-paths).
This JSON response also applies to OAuth, SCIM and MCP paths. The path check
ignores query parameters.

Encode each path parameter once, or pass the original value to the SDK.
For example, send the directory ID `staff%de` as `staff%25de`. Routing and
authorization use `staff%de`. Flow checks up to five decoding passes and
requires no remaining `%HH` escapes after the fifth, where `HH` is two hex
digits. Each pass checks for dot segments, backslashes, controls, quotes and
semicolons. Only the first pass allows the documented punctuation exceptions
or an escaped slash.

REST errors under `/api/` and `/uploads/` share these string fields.
Some responses include additional data, such as the current record.

```json
{ "error": "issue not found", "code": "NOT_FOUND", "type": "NOT_FOUND", "requestId": "5f0c…" }
```

| `type` | HTTP | Meaning |
| --- | --- | --- |
| `INVALID_INPUT` | 400, 405, 413, 415, 422 | Malformed or invalid request |
| `INVALID_INPUT` | 408 | The client canceled a lookup or an interactive write before commit |
| `AUTHENTICATION_ERROR` | 401 | Missing, invalid or expired credentials |
| `FORBIDDEN` | 403 | Not allowed for this user, key or scope |
| `FEATURE_NOT_ACCESSIBLE` | 403 | The workspace has the feature turned off |
| `NOT_FOUND` | 404, 410 | Missing or not visible to the caller |
| `CONFLICT` | 409, 412 | Concurrent change or uniqueness conflict |
| `RATELIMITED` | 429 | A rate-limit budget is exhausted |
| `INTERNAL_ERROR` | 500 | Server error; retry with backoff |
| `UNAVAILABLE` | 502, 503, 504 | Check the write outcome before retrying |

Switch on `type`. `code` equals `type` unless the endpoint reports something
more specific (for example `VERSION_CONFLICT` with the current resource in
`current`, `mfa_required`, or `write_unconfirmed`). `requestId` matches the `X-Request-ID` header;
include it when reporting a problem. OAuth endpoints (`/oauth/*`) keep RFC 6749
errors (`error`, `error_description`) and MCP keeps JSON-RPC errors.

When your client cancels a lookup, including on timeout, Flow can return
HTTP 408 with `Request canceled`. This applies to requests such as listing
loops and resolving a loop slug. Both `type` and `code` are `INVALID_INPUT`.
You can retry the lookup.

For interactive writes, including issue deletions and team membership
changes, Flow returns the same 408 response only when it confirms that
cancellation occurred before commit. You can then retry the change. Reuse
the original `Idempotency-Key` for a keyed POST. If the connection closed
before you received a response, check the resource first because the
change may have committed.

If another write conflicts with yours, HTTP 409 means you should check the
current record before editing again. If Flow is temporarily unable to check
access or save a change, it can return HTTP 503 with `Retry-After`. Wait that
many seconds before retrying. HTTP 503 with `code: "write_unconfirmed"` and
no `Retry-After` means the change may have committed. Read the resource before
repeating the change.

`POST /api/teams/{id}/states/reorder` returns `409 VERSION_CONFLICT` with the
current ordered statuses in `current` when the submitted IDs are out of date.
A status or team settings change that exceeds the transaction limit returns
`413 INVALID_INPUT` and saves nothing.

On create routes that accept `Idempotency-Key`, use a unique key of up to
160 bytes for each submission. Reuse it for retries of that same request.
A 503 with `Retry-After` can also mean the original create is still running
or Flow temporarily cannot check access to its saved result. Wait and retry
with the same key. A 403 means the result is no longer accessible.

## Updates that change nothing

A `PATCH` (or `PUT`) whose values all equal the resource's current values is
accepted and writes nothing: the response is `200` with the resource as it is,
its `version` and `updatedAt` stay the same, and no history entry, domain
event, realtime update, webhook delivery or notification is produced. Retrying
a write or syncing the same state again is therefore safe. This holds for every
stored resource, among them issues, documents, comments, projects and their
milestones, resources, relations and updates, initiatives, labels, teams and
team settings, workflow and project statuses, cycles (settings and capacity),
views, customers (including `PUT /api/customers` on a match), customer
requests, releases, release pipelines and release notes, templates, webhooks,
OAuth applications (except [signing secret creation](#oauth-applications)), API keys, SLA rules,
favorites, subscriptions, notifications and notification preferences, account
and workspace settings, members and team memberships, and link attachments.
Setting a state that is already set (favoriting a favorite, muting a muted
thread, archiving an archived release or post, publishing a published release
note) keeps the original date.

A few writes are actions rather than edits and always run: file uploads,
connecting an integration or a chat application (each runs the provider's
credential check), reinstalling an application (which issues a new webhook
secret), saving a connector's encrypted headers, and editing an agent chat
message (which runs the reply again). SCIM provisioning writes no events and
audits only attributes that changed.

Optimistic locking is checked first. For issues, a stale `expectedVersion`
is accepted only when stored change history proves none of the patched fields
changed since that version. A child write that auto-closes a parent therefore
does not block a stale priority or title edit on the parent. Editing a field
that changed (even if changed back) returns `409 VERSION_CONFLICT` with
the current issue. A future version or insufficient history gives the same response.
Without `expectedVersion`, the given fields apply to the current issue.
Other versioned resources still refuse every stale version, even when values
match. The collaborative description's `expectedDocumentVersion` remains strict.

For [bulk issue edits](domain-model.md#6-implemented-issue-aggregate), send up
to 1,000 IDs. To check versions, include one positive integer per distinct ID
in `expectedVersions`. Missing or extra IDs and versions below one return HTTP
400. The same field history rules apply to each issue.

On `409 VERSION_CONFLICT`, nothing in that request was saved. `staleIds` lists
only the conflicting IDs in request order. `current` is an array of the
corresponding issues in the same order. Review those rows before retrying.
If you lose read access, you can get `403` instead of conflict details.
Other requests may have succeeded. Each committed batch has its own
[loop trigger limit](verification/loops-api-contract.md#bulk-issue-edits).

After a bulk edit commits, Flow queues enabled status notifications for team
channels. Group chats are excluded.
Up to 10 messages per channel go out individually. Above 10, the channel receives one summary with
the number of distinct issues, their new status when shared, and links to the first three issues.
The summary follows the request’s `Accept-Language` header and defaults to English.
Only changed, selected issues count. Messages use the status and title from the edit. Before posting,
the sender omits issues that are missing, in the trash, or now on a different team. A retry keeps
the original choice of individual messages or a summary. Channel messages and
loop starts share a 2 MiB snapshot limit. A larger snapshot, a full queue or a
server restart can prevent delivery even though the edit was saved.

## Editing issue labels

Send `{"addedLabelIds":["bug"],"removedLabelIds":["question"]}` to
`PATCH /api/issues/{id}`. Either array can be omitted. The internal route
`POST /api/issues/batch` applies one edit to every selected issue, for example
`{"issueIds":["a","b"],"update":{"addedLabelIds":["bug"]}}`.

The server applies the edit to each issue under lock. Independent additions
survive concurrent edits. Adding a label in a single-choice group replaces
its sibling. Opposite choices and competing siblings follow commit order.
You can name only labels visible in your directory, and unrelated hidden labels
stay attached until you send `{"clearLabels":true}` or a complete `labelIds`
replacement, both of which also remove omitted hidden labels.

- Use only label choices and optional version checks. Do not mix them with
  `labelIds`, other changes, or per-issue lists. Clear excludes both arrays.
  Nulls, blank IDs, repeats across or within arrays, and two additions to
  one single-choice group return 400.
- You need edit access to every issue. An archived issue accepts a valid
  choice only if its labels stay unchanged. Restore it in a separate request
  before changing labels. Named labels must exist and belong to the
  workspace, the issue's team or an ancestor team. Archived
  labels and labels in archived groups can be removed and otherwise stay
  attached. They cannot be added.
- Omit versions to apply choices in commit order. To check the `labelIds`
  field history, use `expectedVersion` in the edit or a complete top-level
  `expectedVersions` map for a batch. One invalid target or conflict aborts
  the batch. Repeating a choice that leaves the same set preserves order
  and version and creates no history, notifications or event. When the browser
  replays a saved mutation ID, the server checks its receipt before applying
  the edit, while a fresh choice can reverse a newer edit. Refresh after an
  uncertain outcome.
- Each changed PATCH emits one `issue.updated` with resolved `labelIds` in
  v1 and the updated issue in v2. Activity includes displaced siblings.
  Normal subscriber, cycle and SLA rules apply. Label loops match additions.
  A batch skips a loop once if more than 25 issues match. A batch produces
  no per-issue webhook deliveries. Only v1 supports the aggregate event.

An enabled non-audit workspace or application webhook for issues (including
all resources), or connected chat for cards or previews, requires one PATCH
per issue. A valid batch then returns `409 SEPARATE_EDITS_REQUIRED` without
saving anything. Writers without a receiver check also require separate
edits. A failed check returns 503. Only retry as individual edits on the
specific separate-edits response. Individual requests can succeed separately
and can start more loop runs. Label-only webhooks do not require this fallback.

## Editing issue subscribers

Use `PATCH /api/issues/{id}` with
`{"addedSubscriberIds":["u1"],"removedSubscriberIds":["u2"]}` to change
individual subscriptions. Either array can be omitted. To clear every
subscriber, including people added since you opened the issue, send
`{"clearSubscribers":true}`. Sending `subscriberIds` still replaces the list.

Use only subscriber choices and optional version checks. Clear excludes both
arrays. IDs must be known, nonblank and distinct across both arrays. A former
member may stay or be removed, but cannot be newly subscribed. The same
permissions and notification rules apply as for a replacement.
An archived issue accepts a valid choice only if its subscribers stay unchanged.

Each change applies to the locked issue. Existing subscribers keep their
order and new subscribers follow in request order. Opposite choices follow
commit order. An unchanged list preserves the version and creates no history,
event or notification. A changed PATCH reports the resulting `subscriberIds`
in the issue event. An optional `expectedVersion` checks that field’s history.

For the internal batch route, send one choice for all selected issues, such as
`{"issueIds":["a","b"],"update":{"addedSubscriberIds":["u1"]}}`.
The version, atomicity, separate-edit and replay rules for labels apply.
On older servers the browser retries an unsupported choice with the same
fields. It never turns the choice into a replacement.

## Deleting a selection

The web app sends one request to the internal route
`POST /api/issue-records/batch/delete` (also `POST /api/issues/batch/delete`).
The app sends `issueIds` and one positive integer in `expectedVersions` for
each distinct ID, even when only one issue is selected. The route also accepts
requests without `expectedVersions`. An empty selection, missing or extra
version keys, or a version below one returns 400.

Each supplied version must match exactly, even if only an unrelated field
changed. A mismatch returns `409 VERSION_CONFLICT` with `staleIds` in request
order and no `current` array. A missing or hidden issue returns 404. If edit
access changes before the write, the server can return 403. None of these
responses move any issues.

A parent and its selected descendants move to trash together. Set
`keepSubIssues` to true to detach surviving children. Success returns 204.
The server returns 413 if the deletion exceeds the 1,000-record scope or
transaction size limit. It never splits the selection into smaller writes.

## People who left the workspace

People removed from or suspended in the workspace keep their place on the
records that name them (assignee, subscribers, project lead and members,
history), so those stay readable. A write cannot add them again: naming one
as a new assignee, delegate, subscriber, project lead or member, initiative
owner, triage owner or template assignee is refused with `400` and
`This person is no longer a member of the workspace`. A write that keeps such
a reference as it is (for example a `PATCH` that sends the current
`subscriberIds`) goes through. They get no new notifications, triage rotations
pass over them, and a template whose default assignee left creates issues
unassigned. Membership is read from the workspace's memberships at write
time, so a resumed member can be assigned again at once.

Mentions follow the same rule. A mention of a former member stays in the text
it was written in (comments, documents, descriptions and updates render it as
before, and an edit that keeps it saves), but rich text (`bodyData`,
`contentData` or `descriptionData`) that adds a mention node of one is refused
with `400` and `This person is no longer a member of the workspace and can't
be mentioned`. A plain-text `@name` is kept as text; Markdown written through
MCP does not turn a former member's name into a mention.

The rule also inspects server-decoded Yjs state and websocket updates, even
without `contentData` or `descriptionData`. Posts accept `bodyData`; meetings
accept `descriptionData` and `notesData`, with the same rule on create and
edit. Existing mentions stay; plain-text `@name` is not a mention. Chat
integration replies retain former-member mention labels as plain text rather
than rejecting the reply.

Suspending, removing or resuming a member sends a realtime
`workspace_member.suspended`, `workspace_member.removed` or
`workspace_member.resumed` event (`aggregateId` and `payload.userId` are the
member, `payload.status` is `suspended`, `removed` or `active`), including when
SCIM provisioning makes the change, so open sessions update their people
pickers without a reload. These are also persisted domain events exposed by
the change log and `users` webhooks, and member actions have audit entries.
Development mode sends the same realtime status payload as authenticated mode.

### Deleted users

A person whose account was deleted, or whose personal data a workspace admin
erased, stays on what they authored as the pseudonymous **Deleted user**: the
same `id`, `displayName` `"Deleted user"`, a `deleted-user-…` `name`, an empty
`email`, no `avatarUrl` and `"deleted": true`. They count as former members
(the rules above apply). For new erasures, only workspace admins and owners
receive the member ID in the realtime erasure and accompanying removal
events. Other members receive anonymous refresh signals, including on replay.
Guests still receive membership events only about themselves.

Names written in documents and comments stay in the text. People with access,
including those using shared links or API clients, can still read those names
until someone edits them out. Names can remain in saved history, copies and
downloaded exports. See [Privacy and data subject rights](privacy.md#erasure).

## Import size

Issue import previews accept CSV or JSON files up to 20 MiB and multipart
requests up to 21 MiB. Migration previews accept bundles up to 128 MiB.
A smaller file can still exceed the transaction limit.

The import and migration preview routes, `POST /api/imports/{id}/commit` and local
migration execution return `413 INVALID_INPUT` for a confirmed size refusal.
That request saved no changes. Flow tries to release the preview’s create key
for reuse. If the save outcome is unknown, the key can remain pending. A refused
commit leaves the previous job intact. Try a smaller file or change the mapping.
Keep linked records together in a smaller, self-contained migration bundle.

A `202` queues the import. Check `GET /api/imports/{id}` or `GET /api/imports` for
the result. A confirmed transaction size refusal imports no issues. Flow records
`status: failed` and an `error` if a separate write to the same running attempt
succeeds.

`rowsTotal` counts all input rows, including skipped rows. It can appear without
`rows` and is omitted when zero. New failures omit `suggestedRows`. Older
estimates cannot guarantee that a smaller file will fit.
Correct skipped rows or remove duplicates before retrying. If you split
independent rows across files, repeat the CSV header. Each file commits separately.

## Workspace migrations

When you POST to `/api/migrations/{id}/invite-users`, `…/execute` or `…/rollback`,
check `errors` on `207`. Keep the returned `mappings` if Flow cannot confirm the save.
Check invitations and destination records before repeating any changes.

## Personal data

These routes need a signed-in session (`/api/account` refuses API keys and
OAuth tokens); see [Privacy and data subject rights](privacy.md) for what they
export and erase.

- `POST /api/account/data-exports` queues a "Download your data" export
  (`202`, a `PersonalDataExport` with `id` and `status`). At most 3 per 24 hours
  and one at a time; over the limit `429` with `Retry-After`.
- `GET /api/account/data-exports` lists your exports, newest first; a
  `completed` one carries `downloadUrl` and `expiresAt` (7 days).
- `GET /api/account/data-exports/{id}/download` streams the zip of JSON files
  to its owner only (`404` for anyone else). On `409`, check the export status.
  Wait if preparing. Request another export if it failed or you get `410`.
- `DELETE /api/account` with `{"confirmation": "<your email>"}` deletes your
  account (`204`). `409` with `code` `LAST_ADMIN` and the `workspaces` lists
  the workspaces you are the only owner or admin of.
- `POST /api/workspaces/{workspaceKey}/members/{userId}/erase` with
  `{"confirmation": "<member's email>"}` (workspace admins, or an `admin`-scoped
  key) erases a current or former member: `{"userId", "scope"}` where `scope`
  is `account` when the account belonged to this workspace only (it is
  deleted) and `workspace` otherwise (only this workspace's data). An account
  erased from a workspace cannot join it again (`409`).

### Private issue drafts

The web app stores custom form answers in the optional `metadata.formValues`
object on `POST /api/drafts` and `PATCH /api/drafts/{id}`. Keys are field IDs
from `metadata.templateId`'s form. Values are strings or, for checkboxes,
arrays of selected strings. When saving the same issue template, omitting
`formValues` keeps the previous answers. Send `"formValues": null` to clear
them. The existing 2 MiB request limit includes metadata.
`GET /api/drafts` returns a page of the owner's drafts. Pass the
`X-Next-Cursor` response header as `cursor` until the header is absent.
A page holds up to 100 drafts and 4 MiB. A single draft above 4 MiB
stops the list with HTTP 400.
The owner's personal export includes saved form answers. Reload older browser
tabs before editing or submitting a draft. Older editors cannot show saved
answers or include them in a new issue.

### Agent chat history

The web app starts with `GET /api/agent/sessions?cursor=` and follows
`nextCursor` until it is empty. Each page contains up to 100 active chats
for the viewer, most recently updated first. If an item has
`messagesOmitted: true`, fetch `GET /api/agent/sessions/{id}` to read it.
Omitting the `cursor` parameter returns an array of all active chats in
stored order. See the [history response](verification/loops-api-contract.md#agent-loop-builder).

## Rate limits

List GETs have a separate [fixed window](configuration.md#list-read-limits).
Each page costs one point plus its effective requested size. By default
Flow signals at 1,700,000 points per ten minutes and keeps serving lists.
Administrators can enable list 429 responses above 4,200,000 points per
session or credential, or per address for anonymous reads.

On a list 429, keep loaded rows and retry the same cursor after at least
`Retry-After` seconds. The browser adds a random delay of up to five seconds
when retrying a limited read. The TypeScript SDK exposes these fields on
the rate limit information. SDK retries are off by default.

| Header on a list 429 | SDK field | Meaning |
| --- | --- | --- |
| `X-RateLimit-List-Limit` | `listLimit` | Points per window |
| `X-RateLimit-List-Remaining` | `listRemaining` | Zero |
| `X-RateLimit-List-Reset` | `listResetAt` | Window end in UTC epoch milliseconds, converted to a Date by the SDK |

Hourly budgets refill continuously at the hourly limit divided by one hour.

| Credential | Requests / hour | Complexity points / hour | Bucket |
| --- | --- | --- | --- |
| API key | 2,500 | 3,000,000 | user |
| OAuth token | 5,000 | 2,000,000 | user (or app user) per application |
| Unauthenticated (OAuth, MCP, upload links, signed-file links) | 600 | 100,000 | client IP, separate budget for each of the four groups |
| Failed API credentials (401) | 600 | — | client IP |
| Browser session | unlimited | unlimited | user |

Most requests cost 1 point. Reads add the requested page size, up to 250.
Without a size, issue queries and lists that always return connections add 50.
Search, semantic search and issue batch writes cost 100 points each.
`/api/bootstrap`, `/api/issue-records/bootstrap` and export downloads cost
5,000 points each. The default per-request maximum is 10,000. Exceeding it
returns 400 without `Retry-After`. Separate hourly limits also apply to
`fileUpload` (POST /api/files, 1,000/h), `attachmentFromUrl` (250/h) and
`exportCreate` (30/h).

Headers reflect the budgets checked. If the request budget runs out, Flow
returns 429 before checking complexity or endpoint limits.

| Header | Value |
| --- | --- |
| `X-RateLimit-Requests-Limit` / `-Remaining` / `-Reset` | request budget; reset is when the bucket is full again, in UTC epoch milliseconds |
| `X-Complexity` | points this request cost |
| `X-RateLimit-Complexity-Limit` / `-Remaining` / `-Reset` | complexity budget |
| `X-RateLimit-Endpoint-Name` / `-Requests-Limit` / `-Remaining` / `-Reset` | endpoint budget, where one applies |

An exhausted hourly budget returns HTTP 429 with `Retry-After` (seconds) and
`{"type":"RATELIMITED"}`. Back off until then, reduce page sizes, and prefer
webhooks to polling.

An internal read retry counts once with the original request for the same
caller and API key. A new request from the client counts separately.

Buckets live in process memory on a single instance and in Redis when
`FLOW_REDIS_MODE` is enabled, so limits hold across API instances. Operators
can change the budgets (see [configuration](configuration.md#api-rate-limits)).

## Files

Uploading is a three-step flow: prepare, PUT the bytes, then use
the asset URL.

```bash
# 1. Prepare (write scope). size must be exact; at most the upload limit
#    (server.storage.uploadMaxBytes in the config file, 100 MiB by default).
curl -s "$FLOW_BASE_URL/api/files" -H "Authorization: Bearer $FLOW_TOKEN" \
  -H 'Content-Type: application/json' \
  --data '{"filename":"screenshot.png","contentType":"image/png","size":48213}'
# -> {"uploadUrl":".../api/files/uploads/upload_…","assetUrl":".../uploads/asset_….png",
#     "headers":[{"key":"Content-Type","value":"image/png"}],"expiresAt":"…"}

# 2. Upload within 15 minutes, sending the listed headers. No Authorization:
#    the token in uploadUrl is the credential. One successful PUT per token.
curl -X PUT --data-binary @screenshot.png -H 'Content-Type: image/png' "$UPLOAD_URL"

# 3. Reference assetUrl in Markdown (issue descriptions, comments, documents)
#    or attach it to an issue (see Attachments).
```

Preparation counts unexpired pending and in-progress uploads. Each user can
have 32 per workspace. Their combined size across all users in a workspace
can reach 256 MiB or four times the upload limit, whichever is larger
(400 MiB by default). If a request would exceed either limit, `POST /api/files`
returns 429 without `Retry-After`. Finish an upload or wait for one to expire.

Pending uploads are stored in the database, so the prepare call, the PUT and
later downloads may reach different API instances. Workspace upload policies
(restricted file types) are enforced on the PUT; a size mismatch returns 400
and the upload can be retried with the same URL. A concurrent PUT with the
same token returns 409. If Flow cannot confirm that the upload finished,
it keeps the file and returns 503 with `write_unconfirmed`. Check the asset
before uploading again.

### Downloads and signed URLs

Files are private. `GET /uploads/{name}` requires the same credentials as any
API call (session or `Authorization` header). Uploaded assets are readable by
the uploader and the workspace's members (not guests); attachment files follow
the visibility of the issue, document or update they belong to.

Images that represent a record are served by their record's audience:

- A workspace logo (`POST /api/workspaces/{workspaceKey}/logo`) is readable by
  the workspace's active members, guests included, while it is the
  workspace's logo. Another workspace's user gets `404`; an anonymous request
  `401`. Invitation and invite-link previews, which people see before they
  join (often before they sign in), return the logo as a signed URL valid for
  15 minutes instead. `logoUrl` on `PATCH /api/workspaces/{workspaceKey}`
  accepts only a logo the workspace uploaded (or an external URL).
- An OAuth application icon follows the rules in [OAuth](oauth.md).

Both are served inline with the type validated at upload, `nosniff`, a
`default-src 'none'; sandbox` Content-Security-Policy and
`Cross-Origin-Resource-Policy: same-origin`. Icons and logos uploaded before
Flow recorded their owners get one at startup from the application or
workspace using them; an icon no application uses stays ownerless and is not
served.

For clients that cannot send headers (an `<img>` tag, a chat unfurl), request
short-lived signed URLs, valid for 1 second to 7 days:

- `GET /api/files/sign?url=<file URL>&url=…&expiresIn=3600` returns
  `{"files":[{"url":"…","signedUrl":"…","expiresAt":"…"}]}` for files you can read.
  Pass 1 to 100 `url` parameters. The default lifetime is 3,600 seconds.
- Or send `X-Flow-File-Urls-Expire-In: <seconds>` (alias
  `Public-File-Urls-Expire-In`) on any API request: every `/uploads/…` URL in
  the JSON response, including Markdown, is replaced by a signed URL. Only
  files you can read are signed; any other `/uploads/…` URL in the response
  stays as written.

Signed URLs (`/api/files/signed/{name}?expires=…&signature=…`) work without
credentials until they expire; treat them as secrets. A link names who it was
signed for and is checked again when it is used: it stops working once the
file's record is deleted, the signer loses access to it, or the signer's API
key is revoked. They are HMAC-signed
with `FLOW_FILE_URL_SIGNING_KEY`, or with a random key that Flow stores in the
database on first use.

## Attachments

Link attachments connect an issue to an external resource:

```bash
curl "$FLOW_BASE_URL/api/issues/ENG-123/link-attachments" -H "Authorization: Bearer $FLOW_TOKEN" \
  -H 'Content-Type: application/json' \
  --data '{"url":"https://support.example.com/tickets/42","title":"Ticket 42","subtitle":"Open · Priority high","iconUrl":"https://support.example.com/icon.png","metadata":{"status":"open","priority":"high"}}'
```

The URL is the attachment's identity on its issue: sending the same URL again
updates the title, subtitle, icon and metadata (HTTP 200) instead of creating a
duplicate (HTTP 201), so integrations can re-sync safely. Omitted fields are
left unchanged. Metadata is a JSON object of at most 16 KB. Attachments
created with an OAuth application token default to the application's logo as
icon.

| Operation | Route |
| --- | --- |
| Create or update by URL | `POST /api/issues/{id}/link-attachments` |
| Update by id | `PATCH /api/issues/{id}/attachments/{attachmentId}` |
| Delete | `DELETE /api/issues/{id}/attachments/{attachmentId}` |
| Get | `GET /api/attachments/{id}` |
| List an issue's attachments | `GET /api/attachments?issueId=ENG-123` |
| Find attachments by URL (`attachmentsForURL`) | `GET /api/attachments?url=https://…` |
| Upload a file attachment | `POST /api/issues/{id}/attachments` (multipart `file`) |

The MCP tool `save_attachment` performs the same create-or-update.

## Customers

Customers carry `domains` and `externalIds` (identifiers in your CRM or support
desk; each is unique in the workspace). `PUT /api/customers` upserts: it
matches an existing customer by `id`, then by `externalId`/`externalIds`, then
by domain, merges the domains and external ids you send and updates the other
fields; when nothing matches it creates the customer (`name` required, 201).

```bash
curl -X PUT "$FLOW_BASE_URL/api/customers" -H "Authorization: Bearer $FLOW_TOKEN" \
  -H 'Content-Type: application/json' \
  --data '{"externalId":"crm-1042","name":"Acme","domains":["acme.com"],"tier":"Enterprise","size":250}'
```

Send `targetCustomerId` to `POST /api/customers/{id}/merge`. You can combine up to 50 distinct
domains and 50 distinct external IDs. Exceeding either limit returns `400` without a merge.
If you restore a deleted request from the source customer, it belongs to the target.

Customer requests are created with
`POST /api/customer-requests`. Select the customer with `customerId` or
`customerExternalId`; `attachmentUrl` adds a link attachment to the request's
issue (`issueId`) and becomes the request's `sourceUrl`. Update with
`PATCH /api/customer-requests/{id}`. Application tokens need `customer:read` /
`customer:write`.

## Team members

Every team membership has an `origin`: `manual` (added by a person in Flow;
memberships from before origins existed read as manual), `invitation`, `api`
(an API key or OAuth application that named no origin), `sync` (a directory or
HR sync that said so) or `scim` (a SCIM group mapped to the team).
`GET /api/teams/{id}/members` lists them. `PUT /api/teams/{id}/members/{userId}`
adds a member or changes their role; send `"origin":"sync"` from a sync.

`DELETE /api/teams/{id}/members/{userId}` removes a member. With
`origin=sync` it removes only a membership with that origin (`409
TEAM_MEMBER_ORIGIN_MISMATCH` with the actual `origin` otherwise) and never an
owner (`409 TEAM_OWNER_PROTECTED`). `dryRun=true` writes nothing and returns
`{dryRun, removed, kept}`, where `kept` says why a member would stay. Nobody
can remove themselves from their last active team (`409 LAST_ACTIVE_TEAM`,
"You should be a member of at least one active team"), by this endpoint or by
leaving the team in Flow; an admin may still remove someone else.

The last owner can leave their team if they belong to another active team.
Flow warns before they confirm. Workspace admins can manage an ownerless team
and appoint an owner. Removing another person who is the last owner, demoting the last
owner, and removing SCIM-managed members are still blocked.

Private teams disappear from team directories and bootstrap responses when the
viewer leaves, including for workspace admins. Workspace admins can open a
team's settings URL directly or use its ID or key with the team endpoints.

Whoever joins a team or is added to one also becomes a member of its parent
teams. Each parent team that gains the person is checked like the team itself:
to join, it must be open to joining; to add someone else, the caller must be
allowed to add people to it; and an API key limited to teams must include it.
Otherwise the request answers 403 and changes nothing. Changing the role of
someone who is in the team already is not refused for that; they stay outside
such a parent team. Workspace admins may add people to every team. When an
agent acts for a person, that person's rights decide, and the agent must work in
each parent team that gains a member.

Setting `parentTeamId` needs an owner of the new parent team or of a team above
it, or a workspace admin, as creating a sub-team does. The members of the moved
team, or the creator of a new one, become members of the parent team and of the
teams above it, so each of these teams that gains a member is checked in the
same way.

`POST /api/teams/{id}/members/sync` makes a team match a directory list
(`members`: user ids or emails). It adds missing users with `origin` (default
`sync`) and removes unlisted members only when their origin is in
`removeOrigins` (default: the sync's origin). Owners and SCIM-managed members
are always kept, and manual members unless `removeOrigins` lists `manual`.
People the caller may not add to a parent team are listed under `skipped` with
the reason `not_allowed`; the others are added.
Run it with `"dryRun":true` first:

```bash
curl -X POST "$FLOW_BASE_URL/api/teams/$TEAM_ID/members/sync" -H "Authorization: Bearer $FLOW_TOKEN" \
  -H 'Content-Type: application/json' \
  --data '{"members":["ada@example.com","grace@example.com"],"dryRun":true}'
```

Every add, removal, role change and origin change (from team settings, the
API, MCP and the agent, invitations, workspace member removal and SCIM) is an
audit log entry with resource type `team_member` and the affected user as
`resourceId`; its metadata holds the team, the user, `roleBefore`/`roleAfter`,
`origin`, `source` (`manual`, `api`, `agent`, `sync`, `invitation`, `scim`) and
the API key or SCIM connection that made it.
`GET /api/workspace/audit-log?resourceType=team_member&resourceId=<userId>`
answers "who removed this person, when, and how".

SCIM provisioning writes its own entries with `source` `scim`: resource type
`workspace_member` (`provisioned`, `updated` with `changedFields`,
`suspended`, `restored`, `deprovisioned`, `removed`, `role_changed` with
`roleBefore`/`roleAfter`) and `scim_group` (`created`, `linked`, `updated`,
`deleted`, `members_changed` with the added and removed user ids).

A SCIM `POST /Users` whose email belongs to an account that already exists and
is not a member of the workspace does not enrol it: the IdP gets `201` with the
user resource (`id` is the account id, `active` is `false`), the account gets a
workspace invitation by email, and it becomes a member, with the role the
directory sent, only when its owner accepts while signed in. Until then SCIM
writes change neither the account (name, email, active) nor its settings, and
the account does not count as a member for enterprise sign-in linking.

Workspace members provisioned by an active SCIM connection have
`managedBy: "scim"`; changing their role, name or email
(`PATCH /api/workspaces/{workspaceKey}/members/{userId}`), suspending,
resuming or removing them answers 403 with code `SCIM_MANAGED` until SCIM is
turned off or every SCIM token is revoked (see the SCIM section of the
configuration guide).

## Audit log

`GET /api/workspace/audit-log` (workspace admins or the `admin` scope) accepts
`type` (`resourceType.action`, e.g. `customer.created`, or just the action),
`actorId` (the user, or the API key, OAuth client or SCIM token that acted),
`actorEmail`, `resourceType`, `resourceId`, `ip`, `since` and `until`
(RFC 3339, `YYYY-MM-DD` or durations such as `-P7D`), plus a `filter` object
over `id`, `type`, `action`, `resourceType`, `resourceId`, `actor`,
`actorType`, `ip`, `result` and `createdAt`. Without pagination arguments it
returns up to 1,000 of the newest matching entries as an array without a
cursor. Start with `first` for a connection of up to 100 entries per page.
Use `format=csv` without pagination to download matching entries. Paging,
CSV and the `type`/`actorEmail`/`filter` parameters read at most the newest
50,000 entries that match the other parameters; use `since`/`until` to reach
older ones. `GET /api/workspace/audit-log/types` lists the entry types present
with their counts.

Every entry has `id`, `actor`, `botActor` (when made through an application or
the agent), `action`, `resourceType`, `resourceId`, `metadata` and `createdAt`,
and now also:

| Field | Meaning |
| --- | --- |
| `actorType` | `user` (a browser session), `api_key`, `oauth_app`, `scim`, `agent` (a write by the Flow Agent for `actor`) or `system` |
| `actorId` | The credential that acted: the user, API key, OAuth client, SCIM token or agent session/run id |
| `ip` | Client address. By default the last IPv4 octet is zeroed and IPv6 keeps its /48 (`FLOW_AUDIT_LOG_IP`) |
| `userAgent` | The browser and operating system it reported ("Chrome on macOS"), not the raw header |
| `result` | `success`, `failure` for a refused attempt, or `unconfirmed` when Flow cannot confirm a deletion in an agent batch. In that case `metadata.status` is also `unconfirmed`. Check the item before retrying. |
| `seq`, `hash` | The entry's number in the workspace's log and its chain hash |

Retention removes the oldest entries after `FLOW_AUDIT_LOG_RETENTION_DAYS`
(180 days by default). [Personal data erasure](operations.md#audit-log)
rewrites personal details and records the affected entries. Administrators
can check the retained chain with `GET /api/workspace/audit-log/verify`.

```json
{"valid": true, "entries": 1824, "firstSeq": 1, "lastSeq": 1824, "prunedThrough": 0, "headHash": "9f2c…"}
```

`valid: false` comes with `brokenAt` (the first entry number that does not
verify) and `problem`. Stream entries to your SIEM with the audit log stream
(Settings › Security) to keep a copy outside Flow; each delivery carries the
entry's `seq` and `hash`.

Besides workspace changes the log records account and credential events:

| Entry (`resourceType.action`) | When |
| --- | --- |
| `account.signed_in`, `account.sign_in_failed` | A sign-in (`metadata.method`: `password`, `email_code`, `google`, `oidc`, `saml`, `enterprise_sso`) and a refused one (`metadata.reason`) |
| `account.signed_out`, `account.session_revoked`, `account.sessions_revoked` | Sign-out and revoking one or all other sessions |
| `account.password_changed`, `account.password_reset` | A password change (a wrong current password is a `failure`) or reset |
| `account.passkey_added`, `account.passkey_removed`, `account.mfa_verification` | Second-factor enrolment, removal and each verification |
| `api_key.created`, `api_key.secret_rotated`, `api_key.revoked` | Personal API keys (name and display prefix, never the secret) |
| `workspace_member.role_changed` | An admin changing a member's role (`roleBefore`, `roleAfter`) |
| `oauth_authorization.authorized`, `oauth_authorization.revoked` | A member granting or revoking a third-party OAuth application |
| `export.downloaded`, `migration_bundle.downloaded` | Downloading a workspace export or migration bundle |
| `agent_session.tool_write`, `agent_task.tool_write`, `agent_run.tool_write` | Each write the Flow Agent makes with Flow's tools or a connector tool that may write (`metadata.tool`, `target`, `status`) |

Account events are written to every workspace the account is an active member
of, so each workspace's admins see their members' sign-ins. A sign-in attempt
for an email no account has, or for an account that belongs to no workspace,
goes to the instance-level log, which operators read with
`server audit-verify` and the database (see the operations guide). Entries
never keep passwords, tokens, secrets or message bodies: such keys are dropped
from `metadata` before an entry is stored.

## OAuth applications

Workspace admins, or API keys with the `admin` scope, manage the workspace's
OAuth applications (tag `oauth-applications` in `docs/openapi.json`; the
manifest format and consent flow are in [oauth.md](oauth.md)):

| Route | |
| --- | --- |
| `GET /api/oauth-applications`, `GET /api/oauth-applications/{id}` | The applications, without client secrets. |
| `POST /api/oauth-applications`, `PATCH`/`DELETE /api/oauth-applications/{id}` | Create (returns the client secret once), update, delete. |
| `POST /api/oauth-applications/manifest`, `PUT /api/oauth-applications/{id}/manifest`, `GET /api/oauth-applications/{id}/manifest`, `POST /api/oauth-applications/manifest/validate` | Manage an application as a manifest. |
| `GET /api/oauth-applications/{id}/installs` | Members' authorizations and the app installation. |
| `GET /api/oauth-applications/{id}/failures` | Webhook delivery failures. |
| `GET`/`PUT /api/oauth-applications/{id}/webhook`, `POST …/webhook/rotate-secret`, `GET …/webhook/secret` | The application webhook and its signing secret. |
| `GET …/client-secret`, `POST …/rotate-secret`, `GET`/`POST …/developer-token` | Credentials (below). |

Check for `Warning: 199 Flow` even on success. Repeating a PUT can create a missing signing secret.

- Webhook PUT (`200`) can return `secret` even if `installations` is unknown.
  On a warning, repeat the PUT to confirm signing or the installation count.
- Manifest POST (`201`) returns `clientSecret`. Save any `webhookSecret` from POST or PUT (`200`).
  On a warning, PUT the full manifest to the returned app ID to confirm signing.
  Omitted optional blocks are cleared. Invalid manifests return `400` with `issues`.

```bash
curl --fail-with-body "$FLOW_BASE_URL/api/oauth-applications/$APP_ID/client-secret" \
  -H "Authorization: Bearer $FLOW_ADMIN_KEY"
```

**Credentials with API keys.** Reading or rotating the client secret, reading
or creating developer tokens and reading or rotating the webhook signing
secret work with a personal API key only when the key has the `admin` scope
(or full access), is not restricted to selected teams and belongs to a
workspace admin. OAuth tokens, read-only keys, keys of members and
team-restricted keys get `403`. Secrets are returned only in the response
body with `Cache-Control: no-store`. Every such call made with an API key
writes an audit entry (resource type `oauth_application`, actions
`client_secret_read`, `client_secret_rotated`, `client_secret_issued`,
`developer_token_read`, `developer_token_created`, `webhook_secret_read`,
`webhook_secret_rotated`, `webhook_secret_issued`) naming the key's owner, the
key (`apiKeyId`, `apiKeyName`) and the application, never the secret. Treat an
admin key like the secrets it can read: keep it in a secret manager, give it a
short expiry and revoke it when it is no longer needed.

## Prefilled issue links

Open the issue composer with fields already set:

```
$FLOW_BASE_URL/<workspace>/new?title=Crash+on+launch&description=Steps…&priority=high&labels=bug,ios&assignee=me
$FLOW_BASE_URL/<workspace>/team/ENG/new?status=Todo&cycle=36&project=Mobile+app&template=<template id>
```

| Parameter | Values |
| --- | --- |
| `title`, `description` | text (`+` is a space) |
| `team` | team key, id or name (the `/team/<KEY>/` path wins) |
| `status` | workflow state id or name in the team |
| `priority` | `urgent`, `high`, `medium`, `low`, `none` or 0-4 |
| `assignee` | `me`, user id, username, name or email |
| `estimate` | a point value of the team's scale |
| `cycle` | id, number or name |
| `label` / `labels` | comma-separated names or ids |
| `project`, `projectMilestone` | id or name |
| `template` | issue template id or name |
| `parent`, `dueDate` | issue id or identifier; `YYYY-MM-DD` |

Unknown values are ignored. In an issue, the command menu action **Copy
prefilled create issue URL** builds such a link from the issue's properties.

## Versioning and deprecations

The REST API is unversioned. Changes are additive: new endpoints, new optional
fields and new enum values can appear at any time, so ignore unknown fields.
Removals and incompatible changes are announced in `CHANGELOG.md`; affected
operations are marked `deprecated: true` in `openapi.json` and keep working for
at least six months. `info.version` in the OpenAPI document is the Flow release
that produced it.

## MCP server

Flow serves the Model Context Protocol (Streamable HTTP) at
`$FLOW_BASE_URL/mcp`, and a read-only variant at `$FLOW_BASE_URL/mcp/readonly`.
Clients that support OAuth discover Flow's authorization server
(`/.well-known/oauth-protected-resource`) and register themselves; others can
send an API key or OAuth access token as a bearer token. Tokens with only the
`read` scope see read tools.

The read/write inventory contains 98 tools, including `list_comment_actions`
(read; `issueId`) and `resolve_comment_action` (write; `issueId`, `id`, and
`status`: `accepted` or `dismissed`). Both enforce issue permissions and personal
suggestion settings; resolution applies an accepted proposal at most once.
See [suggested actions on comments](comment-actions.md) for lifecycle details.

To start a thread with `save_comment`, send `body` and one target, such as `documentId`,
`initiativeId` or `statusUpdateId` for a project or initiative update. To reply, send
`body` and `parentId`. To edit, send `body` and `id`. Any target must match the thread.

Check `isError` in each tool result, even on HTTP 200. Delete tools that take
`id` also accept `ids` for a batch of up to 50 items. A partial success returns
the confirmed count in `deleted`, receipts in `items` and failures in `errors`
with `id` and `error`. If nothing is confirmed, the tool returns an error.
Check unconfirmed items before retrying. For `delete_issue`, a requested
sub-issue deleted with its parent counts once.

For `delete_document`, a title starting with `document_` must be unique and
must not match a live or deleted document ID. Use the deleted document ID
for `restore_document` if a live document matches its slug or title.

| Client | Setup |
| --- | --- |
| Claude Code | `claude mcp add --transport http flow $FLOW_BASE_URL/mcp` (add `--header "Authorization: Bearer $FLOW_API_KEY"` to skip OAuth) |
| Claude (desktop / web) | Settings › Connectors › Add custom connector › `$FLOW_BASE_URL/mcp` |
| Cursor | `~/.cursor/mcp.json`: `{"mcpServers":{"flow":{"url":"$FLOW_BASE_URL/mcp"}}}` |
| VS Code | `.vscode/mcp.json`: `{"servers":{"flow":{"type":"http","url":"$FLOW_BASE_URL/mcp"}}}` |
| Windsurf | `~/.codeium/windsurf/mcp_config.json`: `{"mcpServers":{"flow":{"serverUrl":"$FLOW_BASE_URL/mcp"}}}` |
| Codex CLI | `~/.codex/config.toml`: `[mcp_servers.flow]` with `url = "$FLOW_BASE_URL/mcp"` |
| Zed | `settings.json`: `"context_servers": {"flow": {"url": "$FLOW_BASE_URL/mcp"}}` |
| Clients without HTTP transport | `npx mcp-remote $FLOW_BASE_URL/mcp` as a stdio command |

Troubleshooting: an OAuth sign-in that keeps failing is usually a stale client
registration; remove the server from the client and add it again. One
connection works in one workspace (the one you approve during sign-in, or the
API key's workspace); add the server again under another name for a second
workspace. MCP calls count against the same rate limits as REST calls. Files
are uploaded with `prepare_attachment_upload` (a durable upload URL, see
[Files](#files)) and `create_attachment_from_upload`; link attachments with
`save_attachment`.

### Attaching files to issues and documents over MCP

The attachment tools (`prepare_attachment_upload`,
`create_attachment_from_upload`, `create_attachment`, `save_attachment`) take
exactly one target: `issue` or `document`. A document must be one you can edit
(the same rule as uploading in the editor, including the access a document
inherits from a private team).

1. `prepare_attachment_upload` returns `uploadUrl` (send the bytes there with
   one `PUT` and the returned `headers`, within 15 minutes; no `Authorization`)
   and `assetUrl`, the file's stable URL. `url` is the same file as a path
   (`/uploads/asset_….png`), the form the editor stores.
2. `create_attachment_from_upload` with the same target and `assetUrl` (the
   `uploadUrl` is accepted too) attaches the file and returns its `id`, `url`,
   `assetUrl`, `markdown` and `inserted`.
3. `insert` decides the body: `"append"` adds an image, video or file card at
   the end, `"none"` only records the attachment. Issues default to
   `"append"` (as before); documents default to `"none"`, so you place the
   returned `markdown` yourself with `save_document`: `![title](url)` for
   images, `[title](url)` for other files. In a document, a line holding only
   an image shows it inline.

The asset URL serves nothing until the attachment is created, and afterwards
only to people who can see the issue or document. Images, PDF, audio and video
open in place; every other type downloads. `delete_attachment` removes an
issue's or a document's attachment, and the file with it.
