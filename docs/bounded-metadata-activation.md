# Bounded metadata activation

## Upgrade from an earlier version

1. Plan downtime. Review the [requirements](#prerequisites) and [settings](#upgrade-settings).
   Rehearse on an [isolated copy](#backup-and-recovery) with the same resource limits.
2. Pause traffic. With Helm, disable autoscaling, scale to zero and wait for
   the old Pods to exit. Stop every old server and background writer.
   Back up the database and uploads together.
3. On MySQL, [check how Flow records changes](#mysql-without-trigger-authority).
   If Flow will record them itself, remove old journal triggers (database rules)
   before running preparation or starting a server.
4. The first server applies migrations and repairs gaps in the journal (change log)
   and catalog (record index) automatically. The separate command is optional.
   For a full check before startup or to diagnose a failed repair, run
   `/app/flow-api metadata-prepare` with the new image and [deployment settings](#upgrade-settings).
   It also rescans completed collections. Require exit 0 and `"ready": true`.
5. Start one new server with `/app/flow-api`. With [Helm](operations.md#rolling-updates-and-web-assets),
   set `updateStrategy.type: Recreate`, `replicaCount: 1` and `autoscaling.enabled: false`.
6. Wait for `GET /api/health` to return 200. [Check the database](#verify),
   sign in and edit a workspace. Keep SQLite at one server. For multiple servers,
   start the others and check [Redis](configuration.md#redis-coordination-and-cluster-mode)
   and [updates between servers](#check-updates-between-servers). Then restore traffic and any autoscaling.
7. If a check fails, keep traffic off and the old servers stopped. Read the
   error and follow [recovery](#backup-and-recovery). To return to the old version,
   [restore the matching backup](#roll-back).

## Prerequisites

- When upgrading from v0.1.0 (schema migration 10), allow time for the intervening
  migrations. Migration 54 adds `domain_events.aggregate_field` for new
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
- The bundled MySQL configurations allow the migration role to create the
  journal triggers. On external MySQL 8.4 with binary logging enabled, have
  the database administrator (DBA) verify `TRIGGER` privileges and
  `log_bin_trust_function_creators` before the change. Keep existing text
  sorting and log durability settings. Check `max_allowed_packet`
  against the largest metadata statements in the rehearsal. Allow room for
  database logs and temporary data.
- On PostgreSQL, grant the migration role permission to change the
  application schema and create journal triggers and their functions. Install `pg_trgm`
  ahead of startup where the role cannot create it. Keep production
  synchronous commit settings.
- Check the [connection budget](configuration.md#metadata-and-sync) for MySQL
  and PostgreSQL. Each server can use eight connections for account and
  session checks and one for the startup lock beyond the main pool. MySQL
  can use two more per server. Leave room for maintenance.
- The automatic memory target uses available RAM and honors a lower
  `GOMEMLIMIT`. Provision temporary space for the installed metadata
  sources. The production image provides `/tmp` for the spool. With a
  read-only root filesystem, mount temporary storage writable by the API
  user at `/tmp` or the path set by `TMPDIR`. Rehearse startup on the copy
  with the same memory and disk limits. [Memory tuning](bounded-metadata.md#tuning)

## Upgrade settings

Use the new image with the deployment environment and mounted volumes, including
the SQLite database file. Use `FLOW_CONFIG_FILE` for a mounted configuration or
append `--config config.yaml` with the actual path. Outside the image, replace
`/app/flow-api` with the path to the new binary. Only the
`record-journal-capture status` check below is read-only. The startup lock
makes new servers take turns. It does not stop existing writers.

Remove `FLOW_BOUNDED_METADATA`, `FLOW_RECORD_JOURNAL`, `FLOW_RECORD_HYDRATION`,
`FLOW_METADATA_CATALOG`, `FLOW_SQLITE_SNAPSHOT_POOL`, `FLOW_NARROW_MUTATION_INPUTS`,
`FLOW_NARROW_MUTATION_VERIFY`, `FLOW_SYNC_V2`, `FLOW_SYNC_MANIFEST` and
`FLOW_INDEXED_READS` from the environment, `server.env` and Helm entries,
including `extraEnv` and `extraEnvFrom`.

Set `FLOW_RECORD_PEER_SYNC` to `off` (the default) on all servers together
for the upgrade. Replace any `shadow` values. Switch all servers together
if you later enable `on` to exchange smaller change messages. Keep the same
`FLOW_CONNECTOR_SECRET_KEY` on all servers so they can read saved positions
(cursors) in project and initiative lists. See [metadata and sync](configuration.md#metadata-and-sync).

### Backup and recovery

1. Before upgrading, take a consistent backup of the whole database and the
   corresponding upload storage. Record the binary version, deployment
   configuration and `FLOW_CONNECTOR_SECRET_KEY` used by the backup. Keep secrets in
   your usual secret store. Use a consistent database snapshot or native backup.
   For SQLite, use the online backup command or stop all writers and checkpoint
   the write-ahead log (WAL) before copying the database file.
2. Restore the backup into an isolated database with its own upload and Redis
   configuration. If Flow records MySQL changes itself, follow the
   [trigger removal steps](#mysql-without-trigger-authority) on the copy first.
   If you plan a [full scan](bounded-metadata.md#preparing-a-database), time it now.
   Start the new server on the copy. Check workspace counts, recent writes,
   private resource access and a reconnect from a saved cursor.
3. If startup fails, read the error and run `/app/flow-api record-journal-capture status`.
   Fix the cause and restart to resume unfinished work. For a detailed report,
   run `/app/flow-api metadata-prepare`. If MySQL missed direct SQL writes
   while Flow was recording changes itself, stop writers and run
   `/app/flow-api record-journal-capture resync`. This invalidates saved cursors
   and cached permissions. It schedules repair. Run `/app/flow-api metadata-prepare`
   and require exit 0 and `"ready": true` before restarting.
4. To restore a backup in production, stop all replicas and background writers
   first. Restore the database and uploads together. On PostgreSQL, restore into
   an empty database. Restart one server with the recorded configuration.
   Verify readiness. Account for later writes before returning traffic.
   To return to an earlier release, follow the [rollback procedure](#roll-back).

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

On external MySQL, a database account without the `TRIGGER` grant, or
without `SUPER` while binary logging is on and
`log_bin_trust_function_creators=0` (MySQL error 1419), cannot install the
journal triggers. The default `server.database.recordJournalCapture: auto`
can then choose application capture. This means Flow records changes in the
same transaction as each write. Later automatic starts keep this choice.
Look for `record journal captures changes in the application` in the log.
Even with old triggers still installed, startup can succeed in application
mode without recording migrations 53 and 58.

**First upgrade with MySQL application capture.** Older triggers and the
new application code lock rows in different orders. Remove the older
journal triggers before the first new server starts, including when `auto`
would select application capture. Use the new binary for these steps.

1. Run `/app/flow-api record-journal-capture status`. Even if `status.persisted`
   is `application`, check `status.triggersRecorded`. It records installation
   history. A restricted account may miss triggers. Have a DBA select the
   target database and run this query. Skip step 3 only if the flag is
   false **and** the query returns no rows.

   ```sql
   SELECT TRIGGER_NAME FROM information_schema.TRIGGERS
   WHERE TRIGGER_SCHEMA = DATABASE() AND LEFT(TRIGGER_NAME, 8) = 'flow_rj_';
   ```

2. Keep all writers stopped. Set `server.database.recordJournalCapture: application`
   for both maintenance and serving. A privileged account using `auto`
   can select trigger mode instead. In Helm, use
   `database.recordJournalCapture: application` unless you supply the
   setting in `config.file`, which takes precedence. With `config.fileConfigMap`,
   set it in the external file.
3. If triggers are recorded or still present, have a DBA run
   `/app/flow-api record-journal-capture drop-triggers`.
   For this command only, replace `FLOW_DATABASE_URL_FILE` with the DBA
   file path or unset it and supply `FLOW_DATABASE_URL` through your secret store.
   A readable file takes precedence. Use the same database and an account with
   migration permissions and `TRIGGER` on the affected tables. The command
   runs migrations, selects application capture and removes the triggers
   without starting a server. Require exit 0 and check the report for
   `"persisted": "application"` and `"triggersRecorded": false`.
   Even if a DBA already removed the triggers manually, a recorded
   installation still needs this command with `TRIGGER`. It executes
   `DROP TRIGGER IF EXISTS`, which MySQL refuses without the grant even
   when no trigger remains. If the command fails, keep servers stopped,
   correct the error and rerun it.
4. Switch back to the deployment account. The optional preparation command
   or the first server finishes migrations 53 and 58 without `TRIGGER`.
   Repeat the status check and DBA query before allowing traffic. Require
   `"persisted": "application"`, `"triggersRecorded": false` and no matching triggers.

The new writers check collection counters for `teams`, `users`, `states`,
`labels`, `workspaceSettings`, `teamSettings` and `projectStatuses`.
Older application writers do not advance these counters. Document saves,
issue creation and archiving, project edits, OAuth grants and workflow
notifications depend on them.
In application capture mode, write to the database only through Flow. After direct SQL changes, follow
[recovery](#backup-and-recovery) to schedule and complete repair.

MySQL commits each trigger replacement statement separately. If interrupted,
keep writers stopped and rerun preparation with the same capture setting.
Explicit `server.database.recordJournalCapture: triggers` requires trigger
authority. On permission denial the server exits before serving requests.
Grant the account `TRIGGER` and the required binary logging authority, or
follow the application capture steps above before restarting.

**Switching capture modes within this release.** Once all replicas and
triggers are on this release, you can switch from triggers to application
capture by setting `recordJournalCapture: application` and restarting the
replicas in turn. Leave the current triggers in place until every replica
logs `record journal captures changes in the application`. Then have a DBA
run the drop command above with the same explicit capture setting and
verify its report.

To switch back to triggers, set `recordJournalCapture: triggers` and restart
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
to be true and `status.uncoveredWorkspaces` to be zero. The counts below miss
pending events and journal entries that have neither a sequence number nor
a job to assign one.

After preparation or automatic startup, expect versions 53, 54 and 55 on
all three databases, plus 58 on MySQL. Each count should be zero.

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

For the load rig, start the baseline with
`EXTRA_ENV="FLOW_RECORD_PEER_SYNC=off"` and the candidate with
`EXTRA_ENV="FLOW_RECORD_PEER_SYNC=on"`. Use the same memory setting for both
and real Redis. Both variants require a completed catalog. See
[Load rig options](bounded-metadata.md#pre-production-check-the-load-rig).

For a rehearsal with unprepared data, restore a backup from the release
being upgraded and run `/app/flow-api metadata-prepare` on that copy. The load rig
seeds through required startup. Drop `LOADRIG_UPGRADE_SEED`,
`FLOW_LOADRIG_UPGRADE_SEED`, `FLOW_LOADRIG_SEED_WRITER`, and `FLOW_LOADRIG_FLAG`
from test environments.

Run `bash scripts/ci/go-test-bounded-activation.sh` through the local heavy
command lock. It uses SQLite by default. Set `FLOW_TEST_DATABASE_DRIVER` and
`FLOW_TEST_DATABASE_URL` to a disposable MySQL or PostgreSQL database to
exercise that dialect. The replica activation fixtures seed through the
serving store and then open replicas on the same database to verify
compact peer replay and startup admission.

## Roll Back

Drain before changing a fleet-wide setting and verify startup and cursor
recovery on the restarted replica before restoring traffic.

| Setting | Rollback |
| --- | --- |
| `FLOW_RECORD_PEER_SYNC` | Switch every replica to `off` together. Keep the journal and prepared catalog. Reconnect realtime clients and verify that writes reach peers through the legacy reload path. |
| `FLOW_LOCAL_STORE` | Set `off` on every replica to withdraw local-store authority. Open tabs fall back to API reads and erase their retained workspace data and pending outbox. |

To return to the previous release on SQLite, MySQL or PostgreSQL, use the
pre-upgrade backup. A restore returns data to the time of the backup.
Account for later writes before proceeding.

1. Stop incoming writes. With the current workers still running, check
   [pending project progress jobs](project-progress-history.md#rollback).
   Wait for zero. Older workers leave these jobs pending. Finishing them
   updates the current database only. The backup remains unchanged.
2. Stop **every** server and worker of this release before restoring the
   database or starting any older server. With Helm, disable autoscaling,
   scale to zero and wait for all Pods to exit. Use `Recreate` again.
   A manifest rollback alone does not restore data or guarantee this order.
3. Restore the pre-upgrade database and matching object storage. On PostgreSQL,
   restore into an empty database so newer triggers and functions cannot remain. Check
   [document checkpoints](document-checkpoints.md#rollout-and-rollback) and
   [project progress history](project-progress-history.md#rollback) if the
   target version predates those formats.
4. Start one server with the matching older binary and configuration.
   Wait for `/api/health` to return 200 before starting the others.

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
`TestScaleActivationRealtimeDifferential` checks delivery order,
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
