# Bounded metadata activation

## Upgrade from an earlier version

Plan downtime on all three databases, even if the schema is current.
Use the same stop and start order for each version.

| Starting version | What to expect |
| --- | --- |
| v0.1.0 | Flow decodes all workspaces in memory, applies the [pending migrations](#prerequisites), builds the record journal and catalog, and fills in missing project histories. Leave room above the peak memory use measured in rehearsal. |
| `main` on 26 December 2026 (`dab04ae08`) | No new numbered migrations. The server now checks for [duplicate team IDs](#duplicate-team-ids) before migrations. New sign-ins honor longer workspace sessions. |

If you run **`main` from 26 December**, follow the checklist below and skip
the v0.1.0 migration instructions. If the journal and catalog are current,
go straight from the checks in step 3 to starting one server in step 5.
Keep the backup from step 2. You need it to [go back](#roll-back), even
with the same migration numbers.

1. Check [requirements](#prerequisites) and [settings](#upgrade-settings).
   Rehearse on an [isolated copy](#backup-and-recovery). Ask users to finish
   saves and, if upgrading from the old shared queue, copy any
   [waiting coding messages](#what-users-notice).
2. Pause incoming traffic and scheduled jobs. [Drain the workers and stop every old server](#what-to-stop).
   Back up the database, uploads and offloaded content together. If the
   database or uploads live in storage that is deleted with the container
   or Pod, stop traffic and take the backup before you remove it.
3. On MySQL, check [permissions and triggers](#mysql-without-trigger-authority) before migration.
   From v0.1.0, run the trigger query there and defer `record-journal-capture status`
   until step 6. Newer databases already have the journal table.
4. Startup applies pending migrations and repairs gaps in the journal (change log)
   and catalog (record index). It reuses completed collections.
   If a [renamed workspace](operations.md#repairing-earlier-renames) has offloaded document
   history or agent replies, skip `metadata-prepare`. Let the first server copy the files.
   Otherwise, for an optional [full scan](bounded-metadata.md#preparing-a-database) including completed collections,
   run `/app/flow-api metadata-prepare`. Require exit 0 and `"ready": true`.
5. Start one new server with `/app/flow-api`. For [Helm](operations.md#rolling-updates-and-web-assets), add
   `--set updateStrategy.type=Recreate,replicaCount=1,autoscaling.enabled=false` to `helm upgrade`.
6. Wait for `GET /api/health` to return 200. [Check the database](#verify), sign in,
   edit a workspace and check attachments and older document versions. Keep SQLite at one server.
   For multiple servers, start the rest, check readiness on each and [check updates between them](#check-updates-between-servers).
7. Start only matching workers and jobs. In worker mode, check that an agent reply
   is claimed and completed. Once all writers are upgraded, [confirm document checkpoints](document-checkpoints.md#rollout-and-rollback)
   if the database is still unconfirmed. Run `/app/flow-api documents confirm-rollout`
   once and expect `document checkpoint writer rollout confirmed`. Restore traffic and autoscaling.
8. If a check fails, keep traffic off and old servers stopped. Follow
   [recovery](#backup-and-recovery) or [restore the matching backup](#roll-back).

### What to stop

- Drain every agent queue worker, including sidecars and separate deployments
  (`FLOW_AGENT_RUNTIME=worker`). Send `SIGTERM` and keep the old API reachable
  until workers finish and exit. Old workers can still claim runs. The new
  worker sends `Flow-Run-Attempt` and the new API checks it against the
  current lease. Older workers and servers ignore this check and are not
  refused automatically. Keep them stopped and upgrade both together. The default (`inprocess`) runs
  the agent in the server.
- Stop every API replica, including idle replicas. This also stops their
  schedulers, delivery and database workers. Stop other writers and prevent
  old jobs from restarting. Pre-journal writers can invalidate the catalog
  or miss collection counters.
  With Helm, disable autoscaling, scale to zero and wait for Pods to exit.
  Without `storage.persistence.enabled`, SQLite files and local uploads are deleted
  with the Pod. Back them up first.
  The chart does not manage separate agent workers.

### What users notice

The new page keeps a separate [coding message queue](coding-sessions-operations.md#upgrades)
for each viewer. It cannot send messages from a queue that viewers shared in
the same browser, so copy that waiting text before reloading or signing out.
Per-viewer queues retry temporary failures when the agent is idle. After a
permanent refusal, the message and files wait for you to press **Send**.
The same applies if repeated requests leave the result unconfirmed. Check
the conversation before sending again. Refresh other tabs first because
older pages can send a waiting message automatically.
Reload older tabs before editing issue drafts so they keep saved form answers.

Going back has the same queue limit. The old page cannot send messages
queued by the new one, and signing out on the old page deletes them. Before
going back, copy waiting text and keep the original
files. Afterwards, check both the conversation and the waiting queue. Resend
a message with its files only if it appears in neither place.

Sign in again if a workspace's session limit has expired. Longer limits
(such as 90 days) apply to new sessions. A first sign-in that creates an account through an identity provider
starts with 30 days. Shorter workspace limits still apply. If Flow cannot check
memberships, retry sign-in when the service recovers.
After upgrading, restart any unfinished two-factor confirmation.

## Prerequisites

- When upgrading from v0.1.0 (schema migration 10), allow time for the intervening
  migrations. Flow updates document access and edit metadata, encrypts integration
  tokens [when configured](#upgrade-settings), repairs earlier workspace renames
  and moves audit entries and coding environments into separate tables.
  Migration 54 adds `domain_events.aggregate_field` for new
  events. Existing events stay unchanged. Migration 55 adds `post_commit_jobs.source_seq`
  and creates `project_progress_coverage` to track which changes each chart includes.
  Both table changes can wait for locks and block writes. Next, migration 53
  adds collection counters in `metadata_field_versions`. On MySQL with triggers,
  migration 58 makes account and session changes update workspaces in ID order.
- On PostgreSQL, the first start after v0.1.0 rewrites search data once, resumes
  after an interruption and takes longer with many issues.
- On PostgreSQL, only the index that speeds up searches for projects linking to
  a document is optional. A server start or maintenance command that runs
  migrations can spend up to two minutes on each attempt, including cleanup.
  Flow holds the startup lock during the concurrent build. Other queries can run.
  The rest of startup can take longer. If the account cannot create the index,
  look for `PostgreSQL project link index maintenance incomplete`
  with `using_index=false`. Saves scan projects until a later attempt succeeds.
- For multiple servers (replicas), use one writable MySQL or PostgreSQL database and
  shared Redis coordination. Check subscription delivery and distributed
  locks on every replica. Use one `FLOW_REDIS_PREFIX` per environment and
  share it across all replicas there. SQLite is for single-replica deployments.
  See [Redis coordination](configuration.md#redis-coordination-and-cluster-mode).
- On PostgreSQL, grant the migration role permission to change the
  application schema and create journal triggers and their functions. Every
  start replaces these functions, so use the role that owns them. The optional
  project link index also needs the owner of `workspace_metadata_records`. Install `pg_trgm`
  ahead of startup where the role cannot create it. Keep production
  synchronous commit settings.
- Check the [connection budget](configuration.md#metadata-and-sync) for MySQL
  and PostgreSQL. Each server can use eight connections for account and
  session checks and one for the startup lock beyond the main pool. MySQL
  can use two more per server. Leave room for maintenance.
- Rehearse with the same memory and disk limits, including for `metadata-prepare`.
  [Normal memory targets](bounded-metadata.md#tuning) do not cap the initial
  migration. Give the server writable space in `/tmp` or `TMPDIR`.

### Planning the maintenance window

Time the full upgrade to readiness on a restored copy. Check `journal_ms` and
`catalog_ms` in the startup log and `workspace store opened` for slow stages.
These measurements cover separate steps and cannot predict total downtime.

| Measured step | Size | Elapsed time |
| --- | --- | --- |
| [MySQL migration 16, table copy](operations.md#large-event-and-identity-values-mysql) | About 200 MB | 2 s |
| [Team tree index](operations.md#team-tree-index-on-issues) | 75,000 issues | MySQL 0.2 s, PostgreSQL 0.12 s |
| [SQLite full preparation](bounded-metadata.md#preparing-a-database) | 2,520 small workspaces, 25,200 collections | Journal repair 30 s, catalog scan 44 s |
| [SQLite bounded startup](bounded-metadata.md#tuning) | 2,520 small workspaces | 83 s |

## Upgrade settings

Run commands in the new image with the deployment environment and volumes,
including the SQLite database file. Use `FLOW_CONFIG_FILE` or append `--config`
and the file path. Helm mounts the configuration at `/etc/flow/config.yaml`.
Outside the image, substitute the new binary's path for `/app/flow-api`.
The startup lock makes new servers take turns. It does not stop existing writers.

Review the [YAML and Helm defaults](configuration.md#file-only-settings) and
[remove retired overrides](configuration.md#metadata-and-sync). Move any
`FLOW_METADATA_SOURCE_DISK_BYTES` override to `server.database.metadataSpoolBytes`
(Helm `database.metadataSpoolBytes`).
Keep `FLOW_RECORD_PEER_SYNC` at `off` (the default) during the upgrade.
Switch all servers together if you later use `on` for smaller change messages.
Set the same [`FLOW_CONNECTOR_SECRET_KEY`](configuration.md#secrets-at-rest)
for maintenance and serving before upgrading, and check that it decodes to
exactly 32 bytes. A maintenance command does not refuse a malformed key.
Without a valid key, migration 1025 removes old integration tokens and
affected integrations need reconnecting.

### Backup and recovery

1. Use a consistent database backup. Include files under `FLOW_S3_CONTENT_PREFIX`
   (default `content`) alongside uploads. Keep the matching server and worker
   images, configuration and secrets, including `FLOW_CONNECTOR_SECRET_KEY`
   and any `FLOW_CODING_SECRET_KEY`, in secure storage.
   For SQLite, use the online backup command or stop all writers and checkpoint
   the write-ahead log (WAL) before copying the database file.
2. Rehearse the same steps with separate database, file storage and Redis
   settings. Only the server opens object storage to copy document versions
   and agent replies from earlier workspace names. A maintenance command
   that runs migrations can mark migration 1040 complete without copying them.
3. If startup fails, fix the reported error and restart to resume. Once the
   journal exists, use [the status check](#verify) to identify gaps.
   If MySQL missed direct SQL writes while Flow was recording changes itself,
   stop writers and run
   `/app/flow-api record-journal-capture resync`. This invalidates saved cursors
   and cached permissions. It schedules repair. Run `/app/flow-api metadata-prepare`
   and require exit 0 and `"ready": true` before restarting.
4. To restore a backup in production, stop all replicas and background writers
   first. Restore the database and all matching files. On PostgreSQL, use
   an empty database. [Clear cached data](#caches-after-a-restore), then
   restart one server with the recorded configuration. Verify readiness
   and account for later writes before returning traffic. To return to an
   earlier release, follow the [rollback procedure](#roll-back).

### Caches after a restore

Cached data can be newer than the restored database.

- Before starting any server, give all replicas the same unused
  `FLOW_REDIS_PREFIX` if you use Redis. This starts Flow with an empty
  cache and leaves other applications’ keys alone.
- Before reconnecting, ask users to copy unsent edits and drafts, then close
  all Flow tabs on each device. Clear site data for the Flow origin,
  including IndexedDB, localStorage and cached files. This removes local
  drafts and pending changes. Once the service is back, reopen Flow and
  sign in again.

### Duplicate team IDs

If Flow reports `duplicate team ID`, two or more entries in the stored team
list share an ID. The message gives the workspace key, ID, count and whether
all entries for that ID are byte-for-byte identical. Server startup checks
before migrations. Maintenance commands skip this check. A running server also refuses to load that workspace again.
Flow does not repair the list.

Use a read-only connection and replace `my-workspace` with the reported key.
Keep the results private. SQL tools can change the formatting when displaying JSON.

```sql
-- SQLite
SELECT json_extract(CAST(data AS TEXT), '$.teams')
FROM workspace_states WHERE workspace_key = 'my-workspace';

-- MySQL
SELECT JSON_EXTRACT(CONVERT(data USING utf8mb4), '$.teams')
FROM workspace_states WHERE workspace_key = 'my-workspace';

-- PostgreSQL
SELECT convert_from(data, 'UTF8')::json -> 'teams'
FROM workspace_states WHERE workspace_key = 'my-workspace';
```

For a single workspace from before `workspace_states`, use
`FROM workspace_state WHERE id = 1` instead.

Stop all writers and keep an untouched backup. Make corrections on a restored
copy. Check every reference to the ID, including memberships, permissions,
issues, projects and documents. Keep distinct teams separate. Even identical
entries need review. Verify that each team has its own record and that the
workspace lists `teams` in `_flowCollections`. Test startup and access on the
copy before putting it into service.

### MySQL without trigger authority

Have the database administrator (DBA) check the upgrade account on the Flow
database. Allow `SELECT`, `INSERT`, `UPDATE`, `DELETE`,
`CREATE`, `ALTER`, `DROP`, `INDEX`, `REFERENCES` and `CREATE TEMPORARY TABLES`.

The upgrade from v0.1.0 rebuilds two full-text search indexes once. Each
build reads the whole table (`issue_search_documents` or `metadata_search_documents`)
and blocks writes to it. Allow space for temporary files and logs.
Check `max_allowed_packet` during rehearsal. If the log says `full-text index not rebuilt`,
grant `INDEX` and restart.

Journal triggers (database rules that record changes) need `TRIGGER` and,
if binary logging is on and `log_bin_trust_function_creators=0`, `SUPER`.
With a MySQL account that cannot create triggers, Flow starts without a
capture setting and records changes itself, but refuses to start with `triggers`.
The default (`auto`) remembers this choice, called application capture.
Look for `record journal captures changes in the application` in the log.

Have a DBA select the target database and run this query. A restricted
account may miss triggers.

```sql
SELECT TRIGGER_NAME FROM information_schema.TRIGGERS
WHERE TRIGGER_SCHEMA = DATABASE() AND LEFT(TRIGGER_NAME, 8) = 'flow_rj_';
```

v0.1.0 has no `record_journal_mode` table or journal triggers. Expect no rows.
If you see any, check the database name and whether a later release has already run.

**If Flow will record changes itself**, check for old triggers before startup.

1. From v0.1.0 with no matching triggers, skip removal. On databases with
   a journal, run `/app/flow-api record-journal-capture status`. Skip removal
   only if `status.triggersRecorded` is false and the query returned no rows.
2. To choose application capture explicitly, use this server configuration.
   Use it for maintenance and serving when removing triggers, since a
   privileged account using `auto` may select triggers.

   ```yaml
   server:
     database:
       recordJournalCapture: application
   ```

   With Helm, use `--set database.recordJournalCapture=application`.
   A value in `config.file` takes precedence. With `config.fileConfigMap.name`,
   edit the external file instead of using the flag.
3. If triggers are recorded or still present, keep writers stopped and have a DBA run
   `/app/flow-api record-journal-capture drop-triggers`.
   Use the same database with migration rights and `TRIGGER`. For this
   command only, change `FLOW_DATABASE_URL_FILE` or unset it and supply
   `FLOW_DATABASE_URL` securely. A readable file takes precedence.
   The command runs migrations and clears the installation record even
   if triggers were removed manually. On failure keep writers stopped,
   fix the error and retry.
4. Use the deployment account for [the rest of the upgrade](#upgrade-from-an-earlier-version).
   After migration run the status check and repeat the DBA query. Require
   `"persisted": "application"`, `"triggersRecorded": false` and no matching triggers.

The new writers check collection counters for `teams`, `users`, `states`,
`labels`, `workspaceSettings`, `teamSettings` and `projectStatuses`.
Older application writers do not advance these counters. Document saves,
issue creation and archiving, project edits, OAuth grants and workflow
notifications depend on them.
In application capture mode, write to the database only through Flow. After direct SQL changes, follow
[recovery](#backup-and-recovery) to schedule and complete repair.

MySQL commits each trigger replacement statement separately. If interrupted,
keep writers stopped and retry the interrupted command with the same capture setting.

**Switching capture modes within this release.** Once all replicas and
triggers are on this release, you can switch from triggers to application
capture by applying the YAML above and restarting the
replicas in turn. Leave the current triggers in place until every replica
logs `record journal captures changes in the application`. Then have a DBA
run the drop command above with the same explicit capture setting and
verify its report.

To switch back, change `application` to `triggers` in the example and restart
with an account that can create them. Startup reinstalls the triggers.
Replicas still using application capture without recorded triggers may
cause a resync while the journal repairs affected workspaces.

### Authorization epoch

Migration 45 scopes the workspace authorization epoch to policy changes. It
and webhook public-team routing (44) have separate version numbers so either
recorded use of version 43 can upgrade on startup. On MySQL with trigger
capture and journal migration 33 already applied, startup replaces
trigger definitions in place for migrations 45, 47, 48, 53 and 58. Upgrades
from before 33 disable delivery and schedule a coverage repair. With MySQL
application capture, startup records pending trigger migrations only after
the database records that the triggers have been removed.

| Table | Before policy scoping | After policy scoping |
| --- | --- | --- |
| `workspace_states` | Insert and delete. MySQL and PostgreSQL also captured changes to `data`. SQLite captured changes to `workspace_key`, `workspace_id`, and `data`, with an exception for a new empty split collection. | Insert and delete. Updates to `workspace_key`, `workspace_id`, or the root policy projection below. |
| `workspace_metadata_records` | Insert and delete for `teams`, `teamSettings`, `documents`, `projects`, `initiatives`, `apiKeys`, `oauthApplications`, `oauthAuthorizations`, `users`, `workspaceSettings`, and `settings`. Updates watched `data`, `collection_order`, and `workspace_key`, subject to the exceptions below. | Insert and delete for the policy rows below. Updates to `workspace_key`, `field`, or `record_key` of those rows, or to their listed JSON paths in `data`. |
| `workspace_memberships` | Insert and delete. Triggers compared `role` and `status` on update. MySQL application capture also watched `workspace_id` and `user_id`. | Insert and delete. Update of `workspace_id`, `user_id`, `role`, or `status`. |
| `team_memberships` | Insert and delete. Triggers compared `role` and `origin` on update. MySQL application capture also watched `workspace_id`, `team_id`, and `user_id`. | Insert and delete. Update of `workspace_id`, `team_id`, `user_id`, `role`, or `origin`. |
| `issue_permission_records` | Every insert, update, and delete. | Insert and delete. Update of `workspace_key`, `issue_id`, `subject_type`, `subject_id`, or `role`. |
| `issue_records` | No epoch writer. | Update of `workspace_key`, `id`, `team_id`, `parent_id`, or `creator_id`. These fields bind visibility and inherited grants. |
| `auth_users` | Delete and update of `active` or `deleted_at` for each of the account's workspaces. | Delete and update of `id`, `active`, `deleted_at`, `email`, or `email_verified_at` for each of the account's workspaces. |
| `auth_sessions` | No epoch writer. | Insert and delete. Update of `token_hash`, `user_id`, `created_at`, or `expires_at` for the account's workspaces. |
| `auth_session_security` | No epoch writer. | Insert and delete. Update of `token_hash`, `provider`, `issuer`, or `mfa_verified_at` for the session owner's workspaces. |
| `application_installations` | No epoch writer. | Insert and delete. Update of `id`, `workspace_key`, `client_id`, `user_id`, or the `active`, `scopes`, `teamIds`, `allPublicTeams`, and `allTeams` paths in `data`. |

Before policy scoping, metadata capture excluded `settings.pulseDeliveryCursors`,
`apiKeys` and `oauthAuthorizations` updates limited to `lastUsedAt`, and
`teamSettings` updates limited to `timezone`. On SQLite, small valid JSON
project updates also excluded `summary`, `description`, `descriptionRevisions`,
and `updatedAt`. Small valid JSON document updates excluded `title`, `content`,
`contentState`, `contentData`, `revisions`, `version`, `contentVersion`, and
`updatedAt`, plus `slugId` and `previousSlugIds` when the title changed.
Changing collection order could invalidate SQLite project and document policy.
SQLite retains the credential-only epoch distinction for `apiKeys` and
`oauthAuthorizations` so session policy consumers can recheck their own session.

| `workspace_metadata_records.field` | JSON paths or record keys after policy scoping |
| --- | --- |
| `teams` | `id`, `private`, `archivedAt`, `retiredAt`, `externalSource` |
| `teamSettings` | `teamId`, `access`, `membershipRestriction`, `parentTeamId`, `settingsPermission`, `labelPermission`, `templatePermission`, `agentSkillPermission`, `loopPermission`, `memberPermission`, `pinnedViewPermission`, `issueSharingEnabled`, `issueSharingPermission` |
| `documents` | `id`, `creator.id`, `teamIds`, `inheritedTeamIds`, `issueTeamId`, `issueId`, `projectIds`, `restricted`, `permissions`, `archivedAt`, `deletedAt` |
| `projects` | `id`, `teamIds` |
| `cycles` | `id`, `teamId` |
| `initiatives` | `id`, `leadTeamId`, `contributingTeamIds`, `projectIds` |
| `users` | `id`, `active`, `deleted`, `app`, `appTeamIds`, `appAllPublicTeams`, `appScopes`, `oauthClientId` |
| `apiKeys` | `id`, `secretHash`, `creatorId`, `subjectUserId`, `actor`, `grantType`, `clientSecretHash`, `scopes`, `teamIds`, `teamRestriction`, `revokedAt`, `expiresAt`, `oauthClientId`, `authorizationId`, `refreshFamilyId` |
| `oauthApplications` | `id`, `clientId`, `clientSecret`, `redirectUris`, `scopes`, `supportsClientCredentials`, `credentialsAuthorizedBy`, `publicEnabled`, `creatorId` |
| `oauthAuthorizations` | `id`, `clientId`, `userId`, `actor`, `installerId`, `scopes`, `revokedAt` |
| `identityProviders` | `id`, `type`, `issuer`, `clientId`, `clientSecretEnv`, `scopes`, `domains`, `enabled`, `enforced`, `roleClaim`, `roleMapping`, `defaultRole` |
| `settings` | Value of the `applicationPolicies` record |
| `workspaceSettings` | Values of the `guestsAllowed`, `requireTwoFactor`, `sessionDurationDays`, `allowedDomains`, `allowedAuthServices`, `googleAuthEnabled`, `emailAuthEnabled`, `inviteLinksEnabled`, `invitePermission`, `teamCreatePermission`, `labelPermission`, `templatePermission`, `apiKeyPermission`, `disableAdminBypass`, `initiativePermission`, `loopPermission`, `importPermission`, `pinnedViewPermission`, `agentGuidancePermission`, `preventGuestAgents`, `agentWebAccess`, `mcpConnectors`, `reviewThirdPartyApplications`, `allowedMcpConnectors`, `restrictFileUploads`, `allowedFileExtensions`, `hipaaCompliance`, `trustedSourcesMode`, and `trustedSourcesAllowlist` records |

The root projection covers `workspace.id`, `workspace.urlKey`,
`workspace.deletionRequestedAt`, and the same paths and map keys for legacy
inline policy records. Changes to split markers for those collections can
switch which rows provide policy. SQLite excludes a newly declared empty
split collection. Malformed policy JSON on SQLite and MySQL is compared
as stored bytes. Explicit resync and an unclassifiable MySQL application
capture write can also advance epochs and schedule repair. Re-enabling a
disabled journal assigns a fresh generation.

Record versions and workspace revisions still track content. Directory,
point-policy, and bootstrap delivery check the epoch after selecting policy.
Member and other resource windows use a snapshot revision for pagination
and the epoch for delivery. Document wire summaries and optimistic writes
also check their data revisions. When a reader cannot certify the origin
of its policy, it reloads or requires a matching revision. Sync and realtime
consumers keep their epoch and cursor checks for queued data.

## Verify

Use [`/api/live` for liveness](operations.md#health-and-readiness). It can
return 200 during migrations. The image health check uses it by default. Check
`/api/health` for readiness and use the checks below to verify the data.
Look for `startup metadata preparation` with `ready=true`,
`workspaces_uncovered=0` and `collections_incomplete=0`, followed by the
`bounded metadata memory` log. The readiness endpoint serves HTTP 503 until
startup completes.
Treat `Peer sync disabled`, `peer apply failed`, `Redis event subscriber`,
`bounded metadata coverage is incomplete`, and
`record journal deferred to bounded repair` as investigation signals.
Use structured log counts by message and status. Exclude workspace and
record identifiers, keys and bodies from exported reports.

Run `/app/flow-api record-journal-capture status`. Require `status.enabled`
to be true and `status.uncoveredWorkspaces` to be zero. This inspection leaves
`status.capture` empty. On MySQL, check `status.persisted` for the last
capture mode saved in the database. The counts below miss
pending events and journal entries that have neither a sequence number nor
a job to assign one.

Expect versions 53, 54 and 55 on all three databases, plus 58 on MySQL.
On MySQL, missing 53 or 58 can mean old journal triggers remain. Each
count should be zero.

```sql
SELECT version FROM schema_migrations WHERE version IN (53,54,55,58) ORDER BY version;

SELECT COUNT(*) FROM (
  SELECT r.workspace_key, r.field
  FROM (
    SELECT workspace_key, field FROM workspace_metadata_records
    UNION
    SELECT workspace_key, field FROM metadata_catalog_collections
  ) r
  LEFT JOIN metadata_catalog_collections p
    ON p.workspace_key = r.workspace_key AND p.field = r.field
  WHERE p.field IS NULL OR p.phase <> 2
) incomplete;

SELECT COUNT(*) FROM record_journal_coverage;
SELECT COUNT(*) FROM record_journal_dirty;
```

### Check updates between servers

Use the same account on both servers. Edit a project or document on the first.
Read the new value on the second, then reverse the roles. Check both an authorized reader and a reader outside the resource's
scope. Subscribe to `/api/realtime/events` and check that peer state is visible
when the event arrives. Reconnect and verify catch-up or
`workspace.resync_required` followed by a fresh snapshot. Compare
`/api/sync/changes` pages for the same cursor and viewer across replicas,
including a Pulse change. Keep realtime and journal cursors separate.

### Load checks on isolated copies

Check the SQL counts before and after load.
Run the same workload against fresh copies of one prepared seed for each
flag set. Compare 5xx and transport errors separately, plus p95/p99,
realtime and sync success, and peak and late-window RSS per replica. Watch
`bounded metadata: cold path` (`slotRefusals`, `viewRefusals`, `slotWaiting`)
and `slow workspace mutation`. The COLD summary runs every 60 seconds by
default and uses `FLOW_BOUNDED_METADATA_STATS_INTERVAL` for its period. Track
HTTP 503s by cause and count `workspace.resync_required` events per connection.
Check that enabled workflows, loops, Pulse scheduling and deliveries
advance their expected work without duplicates.
Watch `Delivery scheduler` and `Loop run reconcile` errors. Hold the rollout
for new 5xx, persistent lag, mismatched responses or visibility, catalog
gaps, growing RSS, or stalled background work.

For [load tests](bounded-metadata.md#pre-production-check-the-load-rig), prefix the
`start` command with `EXTRA_ENV="FLOW_RECORD_PEER_SYNC=off"` for the baseline
and `EXTRA_ENV="FLOW_RECORD_PEER_SYNC=on"` for the comparison. Use Redis
and the same memory limits for both.

From the repository root, `bash scripts/ci/go-test-bounded-activation.sh`
runs the activation checks. Leave `FLOW_TEST_DATABASE_DRIVER` and
`FLOW_TEST_DATABASE_URL` unset for SQLite. For a disposable MySQL or
PostgreSQL database, set the driver to `mysql` or `postgres` and supply its URL.

## Roll Back

Drain before changing a fleet-wide setting and verify startup and cursor
recovery on the restarted replica before restoring traffic.

| Setting | Rollback |
| --- | --- |
| `FLOW_RECORD_PEER_SYNC` | Switch every replica to `off` together. Keep the journal and prepared catalog. Reconnect realtime clients and verify that writes reach peers through the legacy reload path. |
| `FLOW_LOCAL_STORE` | Set `off` on every replica to withdraw local-store authority. Open tabs fall back to API reads and erase their retained workspace data and pending outbox. |

Returning to an earlier release on SQLite, MySQL or PostgreSQL requires
the matching pre-upgrade backup. Do not start the old server on the upgraded
database. Without that backup, keep the current release and follow
[recovery](#backup-and-recovery).

Restoring loses every change since the backup, including edits and uploads.
If the new release ran for an hour after the backup, that hour of work is
lost. Save anything you need to reapply and copy
[queued coding messages](#what-users-notice) before restoring.

1. Stop incoming writes and drain agent workers while the new API is still up.
   If the servers are running, let their background workers finish
   [pending project progress jobs](project-progress-history.md#rollback).
   Wait for zero. This updates the current database only. The backup remains unchanged.
2. Stop **every** server and worker of this release before restoring the
   database or starting any older server. With Helm, disable autoscaling,
   scale to zero and wait for all Pods to exit. Use `Recreate` again.
   A manifest rollback alone does not restore data or guarantee this order.
3. Restore the pre-upgrade database, uploads and offloaded content. On PostgreSQL,
   restore into an empty database so newer triggers and functions cannot remain. Check
   [document checkpoints](document-checkpoints.md#rollout-and-rollback) and
   [project progress history](project-progress-history.md#rollback) if the
   target version predates those formats.
4. [Clear cached data](#caches-after-a-restore) in Redis and browsers.
5. Start one server with the matching older binary and configuration.
   Restore its probes too. v0.1.0 has no `/api/live`. Wait for `/api/health`
   to return 200 and check sign-in and files before starting the remaining
   servers and matching older workers. Verify a write before reopening traffic.

## Rehearsal evidence

The activation profile passed on SQLite (385 seconds), MySQL 8.4.13
(876 seconds) and PostgreSQL 17.12 (772 seconds). The flag-on route sweep exercised
891 requests on each and retained the existing trash-window result of 501
on the unbounded path and 200 on the bounded path. The peer activation test
verified that an installed read sees the edit when the peer publishes it.
Legacy realtime fixtures with a fixed SQLite setup keep using SQLite in
the external database runs.

The rig used two replicas, Redis 7.4.12, a 3 GiB metadata budget per
replica, rotating reads, and the fake model. Each run used a fresh seed
from the same 5,000-issue fixture recipe. The MySQL 10-VU baseline came
from the earlier rehearsal. Current flags include bounded metadata and
the prepared catalog with peer sync `off`. Full flags switch peer sync
to `on`. Each 10-VU window ran for 180 seconds and each 100-VU window ran
for 600 seconds.

| Topology | VUs | Flags | Requests | Req/s | HTTP p95/p99 (ms) | HTTP 5xx | Timeouts | Realtime drops or failures / resyncs | RSS peak (end) per replica, MiB |
| --- | ---: | --- | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| mysql2 | 10 | Current | 2,916 | 16.20 | 1,671/3,165 | 17 | 0 | 0/81 | 788/795 (764/537) |
| mysql2 | 10 | Full | 4,049 | 22.50 | 530/1,490 | 22 | 0 | 0/364 | 842/761 (791/595) |
| mysql2 | 100 | Current | 31,771 | 52.97 | 5,520/15,025 | 4,392 | 47 | 2,439/3,564 | 1,661/1,458 (1,303/1,068) |
| mysql2 | 100 | Full | 33,666 | 56.15 | 7,325/17,131 | 4,163 | 40 | 3,144/4,680 | 1,625/1,222 (457/1,061) |
| pg2 | 10 | Current | 2,454 | 13.63 | 2,005/4,663 | 27 | 0 | 0/62 | 726/708 (502/88) |
| pg2 | 10 | Full | 2,515 | 13.97 | 1,891/3,095 | 45 | 0 | 0/431 | 765/692 (180/590) |
| pg2 | 100 | Current | 21,678 | 36.14 | 8,445/15,348 | 5,647 | 12 | 1,801/1,958 | 1,231/1,202 (928/626) |
| pg2 | 100 | Full | 26,543 | 44.25 | 8,965/17,262 | 4,989 | 48 | 1,896/5,197 | 1,282/1,232 (912/1,082) |

Transport errors were zero in all eight runs. The PostgreSQL 100-VU full
run included three HTTP 500s, two from issue comments and one from an
issue edit. All other 5xx responses across the matrix were retryable
503s from workspace freshness, the projection gate, or sync changes.
Full flags increased realtime resyncs in every comparison. At 100 VUs,
full flags yielded p95 realtime lag of 17.9 seconds on MySQL and 26.6
seconds on PostgreSQL, compared with 17.4 and 26.3 seconds on current
flags.

After load, both replicas matched on 18 sampled record reads, two replay
pages and both heads. Each observed a write from the other replica. The
seven new runs also passed the private document visibility check and
verified that both writes were visible when their realtime events arrived.
The catalog, journal coverage and dirty counts stayed at zero in every
run. The first MySQL full-flag Pulse probe expected an upsert. The corrected
probe checks for the `projectUpdates` invalidation and a matching Pulse read.
It passed in five runs and failed in the PostgreSQL 100-VU full run. The
specific failed step remains unresolved.

Workflow runs and webhook attempts advanced throughout the matrix. Each
10-VU run added five completed loops. At 100 VUs, MySQL completed zero
loops with current flags and one with full flags. PostgreSQL completed
three and two respectively. In each 100-VU run, the remaining starts out
of 15 returned 503. The PostgreSQL 100-VU full run logged two delivery
scheduler errors while webhook attempts continued.

The PostgreSQL diagnostic run reproduced a comment POST and an issue PATCH
returning 500 with `metadata process work budget exceeded`. The first
PostgreSQL recheck caught the same refusal on an issue create. Bounded
create, edit and discussion writers now wait for room after releasing
their transaction and write lock. They can repeat admission before the
callback. Sustained contention returns 503 with `Retry-After`.
`TestScaleActivationIssueWriteBudget` checks that a refusal commits
no event and that a retry after the budget frees commits exactly one.

The diagnostic run passed Pulse writes and reads in both directions. The
activation differential now verifies that both replicas return the same
feed item, the corresponding legacy event and the `projectUpdates`
invalidation for that event's journal transaction.

Peer replay uses SQL to fill ordering gaps and advance past silent
credential events. It waits up to two poll intervals for Redis client
correlation. A missing hint after that wait signals recovery. The durable
change feed retains the event and later correlated events can still reach
live streams.
`TestScaleActivationRealtimeReplaysDelayedAndMissingHints` checks order,
deduplication, client correlation and durable replay after a lost hint.
The issue-write, Pulse and realtime differentials passed on SQLite,
MySQL 8.4.13 and PostgreSQL 17.12 in off, current and full profiles.

| Topology | VUs | Flags | Requests | HTTP p95/p99 (ms) | HTTP 500 / all 5xx | Timeouts | Stream failures / resyncs | Peak RSS per replica, MiB |
| --- | ---: | --- | ---: | ---: | ---: | ---: | ---: | ---: |
| mysql2 | 10 | Current | 4,027 | 584/1,393 | 0/36 | 0 | 0/68 | 902/791 |
| mysql2 | 10 | Full | 4,474 | 373/947 | 0/19 | 0 | 0/47 | 836/832 |
| pg2 | 100 | Current | 24,571 | 7,028/14,775 | 0/5,333 | 6 | 1,773/1,946 | 1,229/1,404 |
| pg2 | 100 | Full, before create retry | 28,415 | 9,175/17,986 | 1/4,200 | 93 | 1,823/136 | 1,273/1,304 |
| pg2 | 100 | Full, after create retry | 30,452 | 7,988/15,804 | 0/4,702 | 40 | 1,644/141 | 1,387/1,343 |

Both replicas matched all 18 sampled state reads in each recheck. The
catalog had zero incomplete collections and the journal had zero coverage
gaps and dirty records. The catalog had one completed checkpoint with
summary omissions in each run. Pulse passed in both directions in all five
rechecks. The PostgreSQL probes also matched both legacy events and both
`projectUpdates` invalidations. The original Pulse probe retained only
aggregate counts, so its failing step remains unknown.

The final PostgreSQL run had zero HTTP 500s. Peak replica RSS stayed
below 1.4 GiB per replica. Workflow runs rose from 2 to 10 and webhook
attempts rose from 204 to 7,994. The delivery scheduler logged five errors.
The current-flags run logged 970 `late-sequence` resync causes. Both
full-flags rechecks recorded zero `late-sequence` causes. Subscriber
overflow remained in both modes.

**Hold activation.** On PostgreSQL at 100 VUs, the final full-flags run had
40 request timeouts and 46.2 seconds p95 realtime lag. The current-flags run
had six timeouts and 23.4 seconds p95 realtime lag. The workload also still
hits workspace freshness, projection admission and loop-start 503s.

## Limits

Peer SQL polling runs every 350 ms. Oversized, unsupported or missing
journal pages can require a workspace reload. A bounded replica also
reloads when its installed logical generation is behind the journal page.
The reload can use the existing incremental update path. Redis pub/sub has
no durable history. Lost client correlation can lead to a resync even when the
database state converges. Bounded COLD admission and freshness waits can
still return retryable 503s under load. The memory target controls accounted
work and caches, and measured RSS also includes runtime overhead. The rig
uses MySQL without binlogs and PostgreSQL with `synchronous_commit=off`.
Rehearse with production durability settings to verify throughput and
latency before cutover.
