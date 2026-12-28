# Operations

## Health and readiness

Use `GET /api/live` for startup and liveness probes. It returns `200` with
`{"status":"ok"}` once the listener opens. The image's `/app/flow-api healthcheck`
uses it unless `FLOW_HEALTHCHECK_URL` overrides the URL.

Use `GET /api/health` for readiness and load balancers. During startup it
returns `503` with `Retry-After: 3`. If configured Redis is unreachable on the
initial connection after database setup, Flow exits when
`FLOW_REDIS_CONNECT_TIMEOUT` expires (default 15 seconds).
Once the store and routes are ready, the check returns `200` if Redis is
unconfigured or answers a ping within one second. A failed ping gives `503` with `Retry-After: 3`.
Check [subscription delivery](configuration.md#redis-coordination-and-cluster-mode)
separately. The first failed ping logs
`health check degraded: redis coordinator unreachable`. Recovery logs
`health check recovered: redis coordinator reachable`.

If startup fails during database preparation, keep older servers stopped.
Follow [recovery](bounded-metadata-activation.md#backup-and-recovery).
Inspect `journal.incomplete`, `uncovered` and `catalog.skipped` in the
[preparation report](bounded-metadata.md#preparing-a-database).

When upgrading from v0.1.0, move startup and liveness probes to `/api/live`.
Use the HTTP status for readiness. The anonymous endpoint now omits version,
commit, Redis mode and error details. It does not check agent workers.
The startup log names the version, commit, database, storage and Redis mode.
The `startup phase started`, `startup phase finished`, and `startup ready`
log entries show progress. Telemetry exports `flow.startup.ready`,
`flow.startup.ready.duration`, `flow.startup.phase.active`, and
`flow.startup.phase.duration`.

## Handler panics

A panic in a request handler does not take the server down. Flow logs it at
error level as `http handler panic` with `request_id`, `method`, `path`
(without the query string), `panic` (the value, cut to 512 characters) and
`stack`; headers and bodies are never logged. The client gets a `500` with
`{"error":"Internal server error","code":"INTERNAL_ERROR","type":"INTERNAL_ERROR","requestId":"..."}`,
and `requestId` matches the `X-Request-ID` response header, so a user's
report leads to the log line. If the response had already started (an event
stream or a download), the connection is cut instead, and a WebSocket is left
to its handler. Search the logs for `http handler panic` after an incident.

## Internal errors

Every other `500` gets the same generic body: database and driver errors
(table, column and SQL state names) never reach the client. Flow logs the
real error at error level as `internal error response` with `request_id`,
`method` and `path`. SCIM and OAuth answer in their own error formats with
the request id in the message. When an MCP client or an agent's tool call
fails on a database error, the tool result reads "The change could not be
saved because of an internal server error (request id …)" and the log line
is `flow tool internal error` with `request_id` and `tool`. Object-storage
errors (S3 and S3-compatible stores, local upload files) are treated the same
way. Validation, conflict and permission errors (4xx) keep their specific
messages. As a last line, a 4xx whose message or fields read like database,
driver or storage text (SQL states, MySQL `Error 1xxx`, `duplicate key`,
SQLite constraint text, S3 request errors, the configured storage endpoint,
file paths) answers "The request could not be completed (request id …)."
instead, and the original is logged as `client error response carried
backend error text`.

## Security headers

Responses carry the security headers in
[Security response headers](configuration.md#security-response-headers). To
check a deployment, compare a page, an API response and a missing asset:

```bash
curl -sSI https://flow.example.com/ | grep -iE 'content-security|frame|permissions|referrer|nosniff|strict-transport'
curl -sSI https://flow.example.com/api/health | grep -iE 'content-security|frame|nosniff|strict-transport'
curl -sSI https://flow.example.com/assets/missing-00000000.js | grep -iE 'content-security|nosniff'
```

Each header should appear once. Two copies mean the gateway sets it too, so
list it in `FLOW_SECURITY_HEADERS_SKIP`. No `Strict-Transport-Security` behind
a TLS ingress means Flow does not trust the proxy's `X-Forwarded-Proto`. Set
`FLOW_TRUST_PROXY_HEADERS=true` if only the ingress can reach Flow.

If an enforced CSP breaks a page, set `FLOW_SECURITY_CSP=report-only` and
restart. The page works again and the browser console keeps naming the
blocked source. `FLOW_SECURITY_HEADERS=off` removes every header Flow adds.
HSTS is the exception: browsers keep it for its max-age, so serve
`FLOW_SECURITY_HSTS_MAX_AGE=0` over HTTPS before turning it off.

## Proxies in front of Flow

Check what Flow makes of the proxy chain from outside:

```bash
curl -sS https://flow.example.com/.well-known/oauth-authorization-server | grep -o '"issuer":"[^"]*"'
```

The issuer should be the `https` address users open, and after signing in
the browser shows the session cookie as `Secure`. An `http` issuer means `FLOW_APP_URL` does not match the host
users open and the proxy is not trusted: fix `FLOW_APP_URL`, or set
`FLOW_TRUST_PROXY_HEADERS=true` when only the proxy can reach Flow.

If every client shares one rate limit budget (429s for everyone after a few
sign-in attempts), Flow sees the proxy's address as the client: trust the
proxy. If clients get their own budget but it follows an address they can
choose, the chain has more hops than Flow trusts: list the extra proxies (a
CDN or load balancer in front of the ingress) in `FLOW_TRUSTED_PROXIES`.

## Backup boundary

For an upgrade, [stop servers and workers](bounded-metadata-activation.md#what-to-stop)
first. Save SQL and all file storage at the same point in time. Keep matching
images, configuration and encryption keys for recovery.

- SQLite: use `sqlite3 flow.db ".backup backup.db"` or checkpoint the WAL with
  all writers stopped before copying the file.
- PostgreSQL: use `pg_dump --format=custom` and restore with `pg_restore`.
- MySQL: use a transaction-consistent `mysqldump --single-transaction`.
- Local attachments: archive `FLOW_STORAGE_LOCAL_PATH` while writes are paused.
- S3: enable bucket versioning and lifecycle retention in the object store.
  With `FLOW_STORAGE_DRIVER=s3`, document version bodies and long agent
  transcript parts live under `FLOW_S3_CONTENT_PREFIX` (default `content`), so
  the database backup is incomplete without that prefix.

Back up the entire database. Flow stores issues, metadata records and
pending document checkpoints in separate tables outside `workspace_states`
and `domain_events`. Events older than
`FLOW_DOMAIN_EVENT_RETENTION_DAYS` are pruned.

Backups keep deleted data until they expire: a workspace purged after its
deletion grace period (see [Workspace deletion](#workspace-deletion)), an
item purged from Recently deleted and an attachment file that was deleted are
all still in every backup, database dump, S3 object version and volume
snapshot taken before the purge. Set the retention of those backups (and of
S3 noncurrent object versions) so they expire within the time you promise for
deletion, for example 30 to 35 days, and do not restore a purged workspace
from a backup except to recover from a disaster; if you must, purge it again
afterwards. Restoring an older backup brings back workspaces purged since.

## Workspace deletion

Deleting a workspace (Settings → Workspace → Danger zone, or
`DELETE /api/workspaces/{key}`, admins only) schedules it for deletion. The
workspace stays usable and admins can cancel during the grace period
(`FLOW_WORKSPACE_DELETION_GRACE_DAYS`, `retention.workspaceDeletionDays`,
default 30 days): **Cancel deletion** in the Danger zone or
`POST /api/workspaces/{key}/cancel-deletion`. Both endpoints return the
workspace with `deletionRequestedAt` and `deletionScheduledFor` (when the
purge becomes due); `GET /api/workspaces/{key}/access-status` reports both
too.

After the grace period the storage maintenance pass (hourly; with Redis
coordination one replica runs it) purges the workspace permanently:

1. A receipt is recorded in `workspace_deletion_receipts` with status
   `purging`. From then on the deletion can no longer be canceled (the cancel
   endpoint answers 409).
2. The sealed credentials of its integrations and connectors and the files
   its records use are deleted: attachments and assets in the uploads store,
   workspace logos and application icons, coding artifacts, archived sandbox
   logs, snapshot archives and harness state, and cached Pulse audio. A file
   another workspace owns or attaches is left alone. The "Download your
   data" archives of its current and former members are deleted as well
   (they hold the workspace's data; the exports show as expired), again
   after step 3 for any requested in between.
3. The workspace leaves the catalog: its members lose access at once and
   every replica drops its copy.
4. Every row it owns is deleted in batches of 1000, in every table that holds
   workspace data (issues, documents, comments, content and metadata records,
   search documents, agent runs and sessions, coding sessions, chat
   integrations, webhooks and their deliveries and signing secrets, audit
   stream secrets, SCIM data, API keys, OAuth grants issued for it, domain
   events, recently viewed items and search history), together with the
   document versions and agent transcript parts in the content store
   (`FLOW_S3_CONTENT_PREFIX`) and its cache entries in Redis.
5. The receipt is marked `completed` with the time and the number of rows and
   objects deleted per table and kind.

Every step can run again. A purge interrupted by a crash, a restart or an
error stays `purging` and the next pass finishes it; the receipt's
`last_error` names the step that failed. Each start and finish is logged:

```text
Workspace purge started workspace_id=ws_… requested_at=2026-10-01T09:00:00Z request=evt_…
Workspace purged workspace_id=ws_… requested_at=2026-10-01T09:00:00Z request=evt_… rows=48211 objects=312
```

The receipt is the instance's record that a workspace was purged. It holds
the workspace ID and URL key, the ID of the domain event that scheduled the
deletion (`request_ref`), when it was requested, started and completed, and
the counts, and no names, email addresses or content. List it with SQL:

```sql
SELECT workspace_id, workspace_key, request_ref, requested_at, completed_at, status, counts, last_error
FROM workspace_deletion_receipts ORDER BY started_at DESC;
```

Not covered by the purge:

- Backups, database dumps, S3 object versions and volume snapshots taken
  earlier keep the data until they expire (see [Backup boundary](#backup-boundary)).
- Accounts: people keep their Flow account (and their other workspaces).
- The audit log. Its entries (`audit_events`) and chain head
  (`audit_chain_heads`) are the record of what happened in the workspace,
  its deletion included, so the purge keeps them: audit retention
  (`FLOW_AUDIT_LOG_RETENTION_DAYS`, see [Audit log](#audit-log)) deletes a
  purged workspace's entries like any other workspace's once they are older
  than the retention, and `server audit-verify` still checks its chain until
  then. With `FLOW_AUDIT_LOG_RETENTION_DAYS=0` they are kept for good; delete
  them by hand (`DELETE FROM audit_events WHERE workspace_id='ws_…'`, then the
  same for `audit_chain_heads`) if your policy requires it.
- Volume snapshots of coding environments (`volumesnapshot` strategy) live in
  the cluster; snapshot archives in object storage are deleted.
- The agent worker's local session files (`.runtime/sessions`) are keyed by
  session, not by workspace; they stay until the worker's state directory is
  cleared.
- Rows left under an earlier URL key of a renamed workspace that could not be
  attributed to it (see [Renaming a workspace URL](#renaming-a-workspace-url)),
  and domain events written before events carried a workspace ID.

Deleting a trashed item permanently (Recently deleted → Delete permanently,
or when its trash retention ends) also deletes the attachment files of the
purged issue, document, project or customer request that no remaining issue
or trash entry attaches. Deleting a customer does the same for its requests.

## Recently deleted

`GET /api/resource-windows/trash` returns `items`, `revision` and `authzEpoch`.
Titles show up to 2,000 characters. Use `limit` (1–100) and `maxBytes` (8192–262144).
While `hasMore` is true, pass `next` as `cursor`. Reload the manifest and restart on `409`.
An oversized entry can return `404`. On a busy `503`, follow `Retry-After`.
Restoring an issue keeps a child's new parent and a request's new issue or project.
Restoring a project that already exists returns HTTP 409. The current project, its updates and the earlier Trash entry stay unchanged.

## Audit log

The audit log lives in its own append-only tables: `audit_events` (one row per
entry, per workspace, numbered by `seq`) and `audit_chain_heads` (each
workspace's last `seq` and hash, and the last entry retention removed).
For some changes to members, roles, sign-in and app access, Flow writes the
audit entry right after the change, in a separate transaction. Flow logs any failure to write the
entry. Rows are never updated, except that erasing a person rewrites their
personal details (see below). Include both tables in backups and keep backups
at least as long as `FLOW_AUDIT_LOG_RETENTION_DAYS`.

- **Retention.** Entries older than `FLOW_AUDIT_LOG_RETENTION_DAYS` (default
  180 days, the six months China's Cybersecurity Law Art. 21 asks for; `0`
  keeps everything) are deleted by the hourly maintenance pass in batches of
  1,000, oldest first. With Redis coordination one replica runs the pass;
  without it, replicas that prune at the same time take turns on each
  workspace's chain head row, so nothing is deleted twice or out of order.
- **Tamper evidence.** Each row's `hash` is SHA-256 over the previous row's
  hash, every identifying column (ids, `seq`, time, actor type, action,
  resource, result) and `personal_digest`, a SHA-256 commitment over a random
  per-row salt (`personal_salt`) and the personal columns (`actor`, `ip`,
  `user_agent`, `metadata`). `GET /api/workspace/audit-log/verify` checks
  one workspace (admins); `server audit-verify` (same configuration as the
  server, `--config` accepted) checks every workspace and the instance-level
  log and prints one JSON line per chain, exiting `1` when any chain does not
  verify. Someone with write access to the database can still rewrite a whole
  chain, so for evidence that survives a database compromise stream the log to
  a SIEM (Settings › Security › Audit log stream) or export
  `GET /api/workspace/audit-log?format=csv` regularly, and keep the reported
  `headHash` values outside Flow.
- **Erasure.** Deleting an account, or an admin erasing a member's personal
  data, rewrites that person's entries in the affected chains (every chain
  for an account deletion, the workspace's for a workspace erasure): their
  name, email and avatar become the pseudonymous "Deleted user" identity
  (same id), their client address and browser are dropped, and their name
  and email leave the details of entries about them. The row's salt is
  removed and its `personal_digest` kept, so the chain still verifies and the
  digest no longer reveals the old values. Each batch of up to 500 rewritten
  entries appends a `personal_data_redacted` entry (actor `system`, resource
  the person's id, details the rewritten `seq` ranges); verification fails
  on an entry without a salt that no later such entry lists. What an erased
  entry's personal columns say is therefore no longer tamper-evident; its
  ids, action, resource, time and result still are. Entries already
  delivered to an audit log stream are not recalled.
- **Instance-level entries.** Sign-in attempts for an email no account has,
  and account events of accounts in no workspace, are stored with an empty
  `workspace_id`; read them with
  `SELECT * FROM audit_events WHERE workspace_id='' ORDER BY seq`.
- **Client addresses** follow `FLOW_TRUSTED_PROXIES` and are truncated unless
  `FLOW_AUDIT_LOG_IP=full`.
- **Upgrading.** Earlier versions kept the latest 1,000 entries inside each
  workspace document. Data migration 1030 moves them into `audit_events`
  (oldest first, once) and removes them from the document. The maintenance
  pass also moves any remaining entries from earlier releases. Audit log
  streams resume where they stopped.

## Renaming a workspace URL

Changing a workspace's URL (Settings → Workspace → URL, or
`PATCH /api/workspaces/{key}` with `urlKey`) moves everything addressed by the
URL key in one database transaction: rows in every table with a
`workspace_key` column (issues, documents and their content-store index,
search documents, agent runs and sessions, coding sessions and environments,
loops, reviews, chat, webhooks and their secrets, API keys, uploads, caches
and migration checkpoints), JSON values that name the workspace (OAuth grants,
agent tasks, chat payloads), app developer token references, and the sealed
connector credentials of its members, integrations and connectors (sealed
again for their new IDs, so `FLOW_CONNECTOR_SECRET_KEY` must be set; a
credential that cannot be opened stays where it was and is counted in the
log). Rows keyed by the workspace ID (memberships, SCIM, invitations, domain
events) do not change. Objects whose names contain the key, the document
versions and agent transcript parts in the content store and the saved
harness state of coding sessions, are copied to the new name before the
transaction commits and the old copies deleted after it, so a crash in
between leaves an extra copy, never a missing one. A rename is refused (409)
while the workspace's purge is running, and a URL key that still holds rows
(for example of a workspace deleted before deletion purged everything) can be
neither taken by a rename nor by a new workspace. The old URL is not kept as
a redirect: like before, it answers "workspace not found", and links already
sent elsewhere (chat cards, e-mails) keep the old URL. Text people wrote into
issues and documents is not changed.

Each rename is recorded in `workspace_key_renames`. Work that was running
during a rename (an agent run, a coding session) can still write under the
previous key; the storage maintenance pass moves such rows to the current key
for seven days after a rename (and checks every recorded rename once after a
restart). A row the current key already has wins over a late copy of it.

### Repairing earlier renames

Before this, a rename moved only some tables: rows of agent and coding
sessions, loops, search, uploads indexes, API keys and others, and the
offloaded document versions and agent replies, stayed under the old key, so
they were missing from the workspace (offloaded versions and replies showed
as empty) and a purge did not find them. On upgrade, data migration 1040
repairs this:

1. It recovers previous keys from the domain events that named them
   (`workspace.created`, `workspace.updated`, deletion requests) and records
   them in `workspace_key_renames`.
2. It moves the rows under each previous key to the workspace's current key,
   unless another workspace (live or deleted) had that key too: those rows
   cannot be told apart and are left.
3. It copies back every offloaded body a workspace's documents and
   conversations refer to that is stored only under a key no workspace has.
   Bodies are named by document or conversation and a hash of their content,
   so this needs no rename history. For workspaces with a recorded rename,
   the offloaded content sweep (every six hours) does the same before it
   deletes unreferenced bodies.

The migration logs what it did (`repaired data left under previous workspace
keys`). What it cannot repair:

- Renames whose events were pruned (`FLOW_DOMAIN_EVENT_RETENTION_DAYS`, default 90) are unknown.
  Offloaded bodies are still recovered (step 3) if the object storage can be read
  during the migration. A body that cannot be opened is skipped, and the migration
  still completes. Check access to the old keys first, and afterwards check the
  document history and agent replies of renamed workspaces. For the other rows, list the
  keys that hold rows but belong to no workspace, and if you know which
  workspace had one, record it; the next maintenance pass (within an hour)
  moves its rows:

  ```sql
  SELECT DISTINCT workspace_key FROM coding_sessions
  WHERE workspace_key NOT IN (SELECT workspace_key FROM workspace_states);
  -- repeat for agent_runs, loop_run_records, metadata_blobs, ...
  INSERT INTO workspace_key_renames(workspace_id, old_key, new_key, renamed_at)
  VALUES ('<workspace id>', '<previous key>', '<current key>', '<now, RFC 3339>');
  ```

- Offloaded bodies the content sweep already deleted (it deleted bodies under
  a previous key about a day after the rename) are gone; restore them from a
  backup (see [Re-adding a lost document version](#re-adding-a-lost-document-version)).
- Connector credentials sealed under a recovered previous key are moved too
  (step 2 needs `FLOW_CONNECTOR_SECRET_KEY`, as at any other time); for a key
  that could not be recovered, members reconnect the connector.

## Database size

`scripts/db-size-report/` has read-only reports for MySQL, PostgreSQL and
SQLite. Each lists tables by size (on MySQL including the full-text auxiliary
tablespaces of the ngram indexes), workspace metadata by collection, domain
events by type, and content stored outside metadata rows:

```bash
mysql --table -u flow -p flow < scripts/db-size-report/mysql.sql
```

```bash
psql "$FLOW_DATABASE_URL" -f scripts/db-size-report/postgres.sql
```

```bash
sqlite3 -box data/flow.db < scripts/db-size-report/sqlite.sql
```

See [Database growth](configuration.md#database-growth) for the retention and
offload settings.

## Issue group counts on PostgreSQL

Issue lists count their groups (by status, priority, ...) on every open and
refresh. Counts with nested sub-issues read the sub-issues and their parents
from the `issue_records_tree_idx` index without touching the table rows: an
index-only scan. A team's counts by assignee or label, with OR or label
filters, or by Focus cases read `issue_records_team_tree_idx` the same way.
PostgreSQL can skip the table only for pages its visibility
map marks all-visible, and it marks them when it vacuums. Right after a bulk
import or a large migration most pages are unmarked, and a workspace-wide count
reads table pages as well, and with stale statistics the planner can fall back
to a sequential scan of the table. On 75,000 issues the workspace-wide read
took 20 ms once vacuumed, 30 ms with a fifth of the rows on unmarked pages,
and 70 ms as a sequential scan.

- Keep autovacuum on. Since PostgreSQL 13 it also vacuums tables that only
  receive inserts, so the visibility map catches up by itself.
- After a large import (an importer run, a restore, a migration that rewrote
  `issue_records`), vacuum and analyze the issue table once:

  ```sql
  VACUUM (ANALYZE) issue_records;
  ```

  Flow analyzes the issue tables after its own imports (statistics), but it
  does not vacuum.
- On SSD storage, set `random_page_cost` to about `1.1` (the default `4` is
  meant for spinning disks); it makes the planner prefer the index scans these
  counts are built for.

To check, run `EXPLAIN (ANALYZE, BUFFERS)` on a count. The scans on
`issue_records_tree_idx` should be `Index Only Scan` with `Heap Fetches` close
to zero.

## Extended issue count paths

Nested counts by project, creator, cycle and customer join the tree entries
with the existing secondary indexes in memory. Project, subscriber and sparse
attribute filters read matching ids once from their indexes, including OR,
NOT, missing values and numeric estimate comparisons. Full-text search reads
its matching ids first and returns immediately for no hits. Title/identifier
substring filters still need table columns (there is no covering index for
the full title); they scan the query's team/archive scope once, without
decoding issue payloads or rechecking every parent.

No new physical index or schema migration is required. Small project and
assignee results keep their cheaper SQL walk. Unsupported filters, ambiguous
status types and plans exceeding 62 filter bits still use the SQL fallback.

Reproduce the paired comparison on a throwaway MySQL 8.4 database:

```bash
cd api
GOMAXPROCS=2 \
  FLOW_TEST_DATABASE_DRIVER=mysql FLOW_TEST_DATABASE_URL="$SCRATCH_MYSQL_URL" \
  FLOW_NESTED_COUNT_ISSUES=75000 FLOW_NESTED_COUNT_COMPARE=1 \
  go test -p 1 ./internal/store -run '^TestNestedIssueCountTimings$' \
  -v -count=1 -timeout=10m
```

The test generates 75,000 issues with 21,215 sub-issues, varied creators,
cycles, subscribers, estimates and customer requests. It alternates five
uncached samples of the previous SQL count/subtree-walk path and the new
path, checking count parity for each sample. The reported p95 is the maximum
of five samples, not a production latency estimate. Unless
`FLOW_NESTED_COUNT_KEEP=1` is set, the generated workspace is deleted on exit.

On a local MySQL 8.4 container, an earlier paired run measured these
p50 / p95 values in milliseconds (five samples):

| View | Previous SQL path | Index forest |
|---|---:|---:|
| Project groups | 294.9 / 372.2 | 46.0 / 52.9 |
| Creator groups | 359.3 / 363.1 | 59.5 / 67.9 |
| Cycle groups | 361.3 / 367.2 | 46.9 / 49.7 |
| Customer groups | 33572.7 / 34506.2 | 56.1 / 95.8 |
| Project filter | 316.1 / 331.6 | 55.8 / 105.3 |
| Substring filter | 261.9 / 270.5 | 127.8 / 132.5 |
| Broad full-text filter | capped (>5000 ms) | 834.5 / 1010.4 |
| Subscriber filter | 292.2 / 323.0 | 54.3 / 87.4 |
| Estimate filter | 319.5 / 360.5 | 59.0 / 135.8 |

These are development measurements, not service-level targets. Group and
filter rows came from separate paired runs on the same generated shape.
The previous recursive SQL path stalled in `FULLTEXT initialization` for
the broad term. The comparison now limits old MySQL full-text statements
to five seconds on the server (client cancellation alone can leave them
running); its baseline is censored, not a measured p50/p95. The new broad
search path still costs about a second on this fixture. Set
`FLOW_NESTED_COUNT_VIEW=filter` to repeat only the filter comparisons, or
use a substring such as `customer` to select one view.

PostgreSQL numbering now assigns the batch, advances the head and retires
the queue in one statement after acquiring its advisory lock. In
`TestIssueWriteContention`, eight stores with 100 updates each measured
title-write p50 20.4 to 17.9 ms and status-write p50 20.4 to 18.3 ms, with
no errors or deadlocks. This did not recover the entire previously observed
5 ms median increase: the extra durable commit still exists.

## Restore drill

1. Restore SQL, uploads and offloaded content into an isolated environment
   with separate storage and Redis settings.
2. Start the exact Flow version used for the backup, then its matching workers.
3. Confirm `/api/health`, sign-in, workspace bootstrap, attachment download, and
   a create/update round trip.
4. Follow [the upgrade steps](bounded-metadata-activation.md#upgrade-from-an-earlier-version)
   on the copy, starting with shutdown. Time any planned full scan.
5. [Check migration versions and journal coverage](bounded-metadata-activation.md#verify).
   Repeat the health, sign-in, attachment and write checks.
6. Record recovery time and the newest restored timestamp.

Run a restore drill before every production upgrade and at least quarterly.

## Re-adding a lost document version

A document keeps its pre-edit body as its oldest version when it is first
edited. Documents edited before that existed may have lost the body they had
before their first edit. If a copy of that body survives (an export, a backup
file), a workspace admin can add it back to the document's history as a
restorable version. The document's current title, body, version and project,
team and issue links stay as they are. The request needs an admin session or an
API key with the `admin` scope.

```bash
DOC=document_1792043252194518676
# The document's createdAt (or the updatedAt it had before the edit) dates the version.
CREATED_AT=$(curl -fsS -H "Authorization: Bearer $FLOW_ADMIN_KEY" \
  "$FLOW_URL/api/documents/$DOC" | jq -r .createdAt)
jq -n --rawfile content backup.md --arg createdAt "$CREATED_AT" --arg title "Original title" \
  '{title: $title, content: $content, createdAt: $createdAt}' |
curl -fsS -X POST -H "Authorization: Bearer $FLOW_ADMIN_KEY" -H 'Content-Type: application/json' \
  --data @- "$FLOW_URL/api/workspace/documents/$DOC/revisions/import"
```

- `content` is the Markdown body; add `contentData` (the editor's JSON) when
  the backup has it. Without it the editor reads the Markdown when the version
  is restored.
- `title` defaults to the current title. `authorId` defaults to the document's
  creator.
- `createdAt` must be older than the document's current state, so the version
  sorts below the current one.
- The call answers 201 with `imported: true`. Sending the same title, body and
  time again answers 200 with `imported: false` and adds nothing.
- Each import is recorded in the audit log as `document.revision_imported`.

Then check `GET /api/documents/$DOC/history` (or the document's version
history) and restore the version from there if the body should come back.

## Upgrade procedure

Read [Upgrade from an earlier version](bounded-metadata-activation.md#upgrade-from-an-earlier-version)
first. Pin the server and agent worker versions together. Keep both old
images and the matching backup until you no longer need to
[roll back](bounded-metadata-activation.md#roll-back).

Before serving the new web app, upgrade every API replica to support `POST /api/issue-records/batch/delete` so that selected issues can be deleted on any replica.

After changing PostgreSQL `max_stack_depth`, have the database administrator
rebuild the installed `project_resource_gin_v1` index and any numbered variants
on `workspace_metadata_records`.

### Inherited document scope

The first start of a version with this migration (data migration 1006,
"inherited document scope") records, for every document attached to an issue
or project, the teams it inherits from them. Until then a document on a
private team's issue or project stayed readable across the workspace until it
was attached or detached again. Live documents and documents in "Recently
deleted" are covered; grants, the document's own teams, its version and its
update time do not change. Issue teams are read from the issue records 500 at
a time and documents are written 500 per transaction, under the startup lock.
Only the issues documents are attached to are read, so the work grows with
the number of documents, not with the number of issues. The log line
`derived inherited document scope documents=… deleted_documents=…` reports
how many documents changed. The migration only fills in what attaching the
document today would record, so running it again changes nothing.

### Large event and identity values (MySQL)

Schema migration 16 ("large event and identity values") changes three MySQL
columns that were `TEXT` (64 KiB) and can hold more:

| Column | New type | Holds |
| --- | --- | --- |
| `domain_events.previous_values` | `LONGTEXT` | The fields an edit changed, as they were before it (a document's whole pre-edit body) |
| `auth_identities.claims_json` | `LONGTEXT` | Identity provider claims, or a SCIM user's profile |
| `code_host_accounts.scopes` | `MEDIUMTEXT` | The scopes a code host granted |

Before it, editing a document of more than about 64 KiB failed with HTTP 500
(`Error 1406 … Data too long for column 'previous_values'`) in workspaces with
an enabled webhook, an event-triggered loop or a connected Feishu/Lark app,
and nothing was saved. PostgreSQL and SQLite `TEXT` has no such limit and
does not change.

The migration keeps every row. MySQL cannot change a column type in place, so
each table is rebuilt (`ALGORITHM=COPY, LOCK=SHARED`): the table stays
readable, but **writes to it wait until the copy finishes**. Every change in
Flow writes a `domain_events` row. A local test rebuilt
about 200 MB in 2 seconds. Disk speed and table size decide the time on your
server. Check the size first with the [database size report](#database-size).
On a large database:

- Time the copy during the [restore drill](#restore-drill).
- To reduce downtime, change the columns beforehand with an online schema change tool such as
  `gh-ost` or `pt-online-schema-change` (for example
  `ALTER TABLE domain_events MODIFY COLUMN previous_values LONGTEXT NULL`).
  The migration reads each column's type and leaves alone any column that is
  already large enough. It also does nothing on a second run.

Event retention (`FLOW_DOMAIN_EVENT_RETENTION_DAYS`, see
[Database growth](configuration.md#database-growth)) keeps `domain_events`
bounded.

### Wider issue attribute fields (MySQL, PostgreSQL)

Schema migration 17 ("wider issue attribute fields") widens
`issue_attribute_records.field` from `VARCHAR(32)` to `VARCHAR(191)`. The
column names the filterable property each row indexes, and Triage
Intelligence writes one row per suggested label, assignee, project, team or
issue (`suggestedLabel:<label id>`), which is longer than 32 characters.
Before it, generating or refreshing triage suggestions failed with HTTP 500
(`Data too long for column 'field'` on MySQL, `value too long for type
character varying(32)` on PostgreSQL) and the issue's suggestions were not
saved. SQLite does not enforce the width and does not change.

The migration keeps every row, the primary key and the
`issue_attributes_value_idx` index. Both indexes stay under MySQL's
3,072-byte InnoDB key limit in `utf8mb4`. How it locks:

- **MySQL** rebuilds the table (`ALGORITHM=COPY, LOCK=SHARED`): the length
  prefix of a `VARCHAR` over 255 bytes grows from one byte to two, which
  InnoDB cannot change in place. The table stays readable, but **writes to it
  wait until the copy finishes**. Every issue change writes this table, so
  issue edits from servers still running the old version wait too. The table
  holds a few short rows per issue, so it is much smaller than
  `issue_records`. Check its size first with the
  [database size report](#database-size), or widen the column beforehand with
  an online schema change tool (`ALTER TABLE issue_attribute_records MODIFY
  COLUMN field VARCHAR(191) NOT NULL`).
- **PostgreSQL** changes only the catalog (`ALTER COLUMN field TYPE
  VARCHAR(191)`): no rewrite and no index rebuild. It takes an `ACCESS
  EXCLUSIVE` lock for that moment, so it first waits for transactions already
  using the table, and queries on the table wait behind it.

The migration reads the column's width and leaves alone a column that is
already as wide or wider (a fresh install, a second run, or an earlier manual
`ALTER`). Fields longer than 191 characters (a suggestion for an imported
label with a very long id) are stored as a prefix plus a SHA-256 digest, so
they never fail the write and filters on them still match.

### Team tree index on issues

Keep `issue_records_parent_idx` on MySQL. Shared issue queries name it explicitly. Startup creates it if missing.

Servers create the issue indexes they are missing when they start, after the
schema migrations. This version adds `issue_records_team_tree_idx` (team,
archived state, parent, and on MySQL assignee and priority; on PostgreSQL and
SQLite also status). Issue list group counts for a team read it without
touching the table rows. These are counts by assignee or label, filters with
an OR or a label term, and Focus cases. It keeps every row and changes no
column. How it locks:

- **MySQL** builds it online (`CREATE INDEX … ALGORITHM=INPLACE LOCK=NONE`).
  Reads and writes go on during the build. The build needs an exclusive
  metadata lock for a moment at its start and end. It waits for transactions
  already open on `issue_records`, and new statements on the table queue
  behind it while it waits. A local test built it for 75,000 issues in
  0.2 seconds. The index takes about 6.5 MB per 75,000 issues.
- **PostgreSQL** builds it with `CREATE INDEX`, which **blocks writes to
  `issue_records` for the build**. Reads go on. A local test took 0.12 seconds
  for 75,000 issues (9 MB). On a much larger table, create it beforehand
  without blocking writes, and the server then finds it in place:

  ```sql
  CREATE INDEX CONCURRENTLY IF NOT EXISTS issue_records_team_tree_idx
    ON issue_records(workspace_key,team_id,archived,parent_id)
    INCLUDE (id,state_id,state_type,priority,assignee_id);
  ```

  Like `issue_records_tree_idx`, it serves index-only scans once the table
  is vacuumed (see [Issue group counts on PostgreSQL](#issue-group-counts-on-postgresql)).
- **SQLite** builds it inside the startup, which holds the database's write
  lock for the build.

Until the index exists, these counts use the slower SQL count. The index
requires no separate rollback step. Follow the [release rollback procedure](bounded-metadata-activation.md#roll-back).

### Several servers starting at once

Every server runs the migrations when it starts. There is no separate
migration job. Servers that start together on the same database (replicas of
a fresh install or a scale-up) take turns through a database
lock. The first one migrates and the others wait, then find the schema current.
The [Database](configuration.md#database) section describes the lock. A waiting
server logs this:

```text
another server holds the startup lock; waiting lock="database schema" holder="backend pid 433 (flow api-7d9c pid 1) from 10.0.3.17"
acquired startup lock lock="database schema" waited_ms=1758
```

- Flow opens the listener before migrations. While waiting, `/api/live` can
  return 200 while `/api/health` returns 503. The Helm startup probe checks
  `/api/live` and does not limit migration time.
- `FLOW_DATABASE_MIGRATION_LOCK_TIMEOUT` (default 10 minutes) limits the wait
  for the lock. On timeout Flow exits with `timed out waiting for the database startup lock`
  and identifies the holder. A maintenance command or a running server repairing
  the journal can also hold this lock. Identify its work before ending any session.
- A long migration (an index build on a large MySQL database) holds the lock
  for its whole duration. Allow time for it in the maintenance window.
  Startup coordination does not stop servers that are already running.
  Follow the [upgrade procedure](#upgrade-procedure) before starting
  the first new instance.

## Rolling updates and web assets

For the first upgrade to this release and for rollback to the preceding
release, use procedure A below on all three databases. The mixed-version
options apply only to releases that support rolling updates.

For issue label and subscriber edits, update all servers first, then reload
open tabs. Until then, older tabs can still edit labels by sending the full list.
Undo or Restore of an agent’s label change can report “Conflict” if the two
actions run on different versions.

Each build of the web app names its scripts and styles by content hash
(`/assets/index-<hash>.js`). During a rolling update or a rollback, replicas
of two versions serve side by side, and a page from one version asks for files
only that version built. If such a request reaches a replica of the other
version and fails, the page stays on the loading screen, or a route of a page
opened before the deploy fails to load. A replica that does not have a hashed
file looks for it in four layers:

1. **Each image carries earlier releases.** The image build copies the
   assets of the image passed as `PREVIOUS_RELEASE_IMAGE` (that image's own
   release and the releases it carried, `CARRY_RELEASES`, default 2) into
   `/app/web-previous`. The build output's `asset-manifest.json` decides
   which files belong to which release. The server reads them from
   `FLOW_ASSET_PREVIOUS_PATH`. A new replica therefore serves an old page's
   chunks, also after every replica is new. The published images pass the
   previous version tag (tag builds) or the last published `main` image. For
   your own builds, pass the image you are replacing:

   ```bash
   docker build --build-arg PREVIOUS_RELEASE_IMAGE=registry.example.com/flow:1.4.2 -t registry.example.com/flow:1.5.0 .
   ```

2. **Replicas ask each other.** When a file is missing, a replica asks every
   replica behind `FLOW_ASSET_PEERS` (the Helm chart's headless
   `<release>-peers` Service, `assets.peerFallback.enabled`, on by default).
   This works in both directions while versions are mixed, during a rollout
   and during a rollback, without shared storage. Requests between replicas
   carry `X-Flow-Asset-Peer` and are answered from disk only, so they never
   bounce on.
3. **Shared directory (optional).** With `FLOW_ASSET_SHARED_PATH` (Helm
   `assets.shared`, a ReadWriteMany volume), every replica publishes its
   release's assets there at startup and reads missing ones from there. The
   newest `FLOW_ASSET_SHARED_KEEP_RELEASES` releases (default 5) are kept.
   This is the layer that covers a page of a *later* release after a rollback
   finished: an older image cannot carry files that were built after it.
4. **Published origins (optional).** `FLOW_ASSET_FALLBACK_URL` (Helm
   `assets.fallbackUrls`) lists base URLs where releases' assets are
   published, such as an object storage bucket, a CDN, or the Service of a
   blue/green twin. Flow fetches `<url>/assets/<name>`. To publish a release,
   copy `/app/web/assets/` out of the image and upload it without deleting
   older files:

   ```bash
   id=$(docker create registry.example.com/flow:1.5.0)
   docker cp "$id:/app/web/assets" ./assets && docker rm "$id"
   aws s3 sync ./assets s3://flow-web-assets/assets --cache-control "public, max-age=31536000, immutable"
   ```

Files from peers and origins are kept in a 64 MiB memory cache. A file no
layer has is remembered for 10 seconds. A fallback answer carries
`X-Flow-Asset-Source: previous|shared|peer|url`. An answer that is an HTML
page is never used, because an older server, or a misconfigured origin, may
answer a missing file with the app's index page.

What the browser sees:

- `index.html` (any app route) is served with `Cache-Control: no-cache`.
  Hashed files are served with `public, max-age=31536000, immutable`.
- A hashed file that no layer has is a `404` with `Cache-Control: no-store`.
  It is never the app's HTML.
- As a last resort, the page reloads once: when a lazy route chunk fails
  (`vite:preloadError`, or a failed dynamic import), or when an entry script
  or stylesheet fails before the app starts. The reload fetches current HTML.
  A `sessionStorage` guard allows one reload per 30 seconds, so a file that is
  really gone shows an error instead of a reload loop.

What stays uncovered:

- The first rollout *to* a version with this fallback. The old replicas do
  not have it yet, so a new page's files can still fail on them until the
  rollout finishes. The client reload covers that window. To avoid or shorten
  it, see [First rollout to this version](#first-rollout-to-this-version).
- After a rollback finishes, a page of the later release that is still open
  needs layer 3 or 4 to open routes it has not loaded yet. Without them it
  reloads once onto the rolled-back version.
- Peers are found through DNS. A replica that is terminating has already
  left the headless Service, so its files come from the other layers.

To check a compatible rolling update, request a new file from an old Pod
directly, for example `kubectl port-forward pod/<old-pod> 8080` and then
`curl -sI localhost:8080/assets/<new-file>`. The answer should be `200` with
`X-Flow-Asset-Source: peer`.

### First rollout to this version

The first upgrade *to* a release with these fallbacks replaces replicas that
do not have them. The direction from old pages to new replicas is covered:
the new image carries the old release's files (layer 1), as long as it was
built with `PREVIOUS_RELEASE_IMAGE` set to the image you are replacing (the
published images are). An image older than the asset manifest works as
`PREVIOUS_RELEASE_IMAGE`: its `assets/` listing stands in for the manifest.
The other direction is not covered: a page served by a new replica asks for
new files, and an old replica answers them with `404`. The page then reloads
once, which normally lands on a new replica, but it can land on an old one
again. The procedures below cover that first change to asset handling.

For this upgrade, follow the [upgrade checklist](bounded-metadata-activation.md#upgrade-from-an-earlier-version).
[Drain agent workers](bounded-metadata-activation.md#what-to-stop), disable
autoscaling, scale to zero and wait for old Pods to exit before maintenance.
Apply the values in A when ready to start the first new server.
B and C run old and new servers side by side and cannot be used here.

**A. No mixed versions (`Recreate`).** Every old Pod stops before the new
ones start, so no page is ever served by both versions. Flow is unavailable
from the moment the old Pods stop until the first new Pod is ready (start-up
and migrations), and open pages reconnect after that. Pages that were open
keep loading their routes from the new replicas, from the old release's files
in the image. A single replica with SQLite or a ReadWriteOnce volume already
upgrades this way.

```yaml
# first-rollout values: helm upgrade flow ./deploy/helm/flow -f values.yaml -f first-rollout.yaml
updateStrategy:
  type: Recreate
replicaCount: 1
autoscaling:
  enabled: false
```

Wait for `/api/health` to return 200 on the first Pod. Follow the
[verification steps](bounded-metadata-activation.md#verify), then start the
remaining servers and matching workers before restoring traffic.

**B. Every replica at once (`maxSurge: 100%`).** No downtime. All new Pods
start together next to the old ones. The old Pods keep serving until new ones
pass the readiness probe (`/api/health`), and are removed as the new ones
become ready. Since all new Pods start at the same time, versions are mixed
for roughly the spread of their start-up times, instead of one start-up per
replica with the default `maxSurge: 1`. The cluster needs room for twice the
replicas (with autoscaling, twice the current count).

```yaml
updateStrategy:
  type: RollingUpdate
  rollingUpdate:
    maxSurge: 100%
    maxUnavailable: 0
```

**C. A one-replica window.** Use this when there is no room for B. Scale the
old release to one replica first, upgrade, then scale back up, so only one
Pod is replaced while versions are mixed. The first command keeps the chart
and image you run now (`--reuse-values` with your current chart; with an
unpinned `image.tag` the new chart would already change the image):

```bash
helm upgrade flow <current chart> --reuse-values --set replicaCount=1 --set autoscaling.enabled=false
helm upgrade flow ./deploy/helm/flow -f values.yaml --set replicaCount=1 --set autoscaling.enabled=false
helm upgrade flow ./deploy/helm/flow -f values.yaml   # your replica count or autoscaling again
```

Add `--set updateStrategy.type=Recreate` to the second command to avoid the
overlap altogether, at the cost of the one Pod's start-up time.

Once all servers run this release, you can remove the temporary
`updateStrategy` override. To go back across this upgrade, follow the
[rollback procedure](bounded-metadata-activation.md#roll-back).

**Own builds without `PREVIOUS_RELEASE_IMAGE`.** If the new image does not
carry the old release, publish the old release's files before the upgrade so
that new replicas can answer old pages. With `assets.fallbackUrls`, upload the
old image's `/app/web/assets/` as shown under layer 4 (for example from
`registry.example.com/flow:1.4.2`) and set the URL in the upgrade's values.
With `assets.shared`, copy the files into the claim before the upgrade, as
the Flow user (65532), together with a release entry, so that pruning keeps
them:

```bash
id=$(docker create registry.example.com/flow:1.4.2)
docker cp "$id:/app/web/assets" ./old-assets && docker rm "$id"
ls old-assets | jq -R . | jq -sc '{release: "legacy-1-4-2", assets: .}' > legacy-1-4-2.json
kubectl -n flow apply -f - <<'YAML'
apiVersion: v1
kind: Pod
metadata: {name: flow-assets-seed}
spec:
  restartPolicy: Never
  securityContext: {runAsUser: 65532, runAsGroup: 65532, fsGroup: 65532}
  containers:
    - name: seed
      image: busybox:1.36
      command: [sleep, "3600"]
      volumeMounts: [{name: shared, mountPath: /shared}]
  volumes:
    - name: shared
      persistentVolumeClaim: {claimName: flow-web-assets}
YAML
kubectl -n flow wait --for=condition=Ready pod/flow-assets-seed
kubectl -n flow exec flow-assets-seed -- mkdir -p /shared/assets /shared/releases
kubectl -n flow cp ./old-assets/. flow-assets-seed:/shared/assets/
kubectl -n flow cp ./legacy-1-4-2.json flow-assets-seed:/shared/releases/legacy-1-4-2.json
kubectl -n flow delete pod flow-assets-seed
```

Create the ReadWriteMany claim yourself before the upgrade and pass it as
`assets.shared.existingClaim` (`flow-web-assets` here): the claim the chart
creates (`<release>-assets`) only exists once the upgrade runs. Neither
pre-populated layer makes old replicas answer new pages. Use procedure A
for this upgrade.

**Verify through the Service.** Before the upgrade, note an entry file of the
old release; after it, one of the new release. Then request both through the
Service (not `kubectl port-forward`, which picks a single Pod), so the
answers come from every replica:

```bash
entry() { kubectl -n flow run asset-entry --rm -i --quiet --restart=Never --image=curlimages/curl:8.11.1 -- \
  sh -c 'curl -s http://flow:8080/ | grep -o "/assets/index-[A-Za-z0-9_-]*\.js" | head -1'; }
OLD=$(entry)   # before the upgrade
# ... helm upgrade ...
NEW=$(entry)   # after the rollout finished
kubectl -n flow run asset-check --rm -i --quiet --restart=Never --image=curlimages/curl:8.11.1 --env OLD="$OLD" --env NEW="$NEW" -- \
  sh -c 'for i in $(seq 30); do for f in "$OLD" "$NEW"; do
    curl -s -o /dev/null -w "%{http_code} %header{x-flow-asset-source} %{content_type} $f\n" "http://flow:8080$f"; done; done | sort | uniq -c'
```

`flow` is the chart's Service (the release's full name) and `8080` its
`service.port`. Every line should be `200` with a JavaScript content type:
the new file with no source (each replica's own build), the old file with
`previous` (from the image), `shared` or `url`. A `404` for the new file
while the rollout runs means a request reached an old replica; that is the
window A, B and C remove or shorten. A `404` for the old file after the
rollout means the new image carries no old release and no shared directory or
fallback URL has it. During a compatible rolling update, repeat the second
command to check asset delivery while both versions are running.
