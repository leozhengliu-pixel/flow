# Bounded metadata activation

SQLite, MySQL, and PostgreSQL require bounded metadata, record hydration and
journal capture. Startup repairs journal coverage and completes the metadata
catalog before serving. Rehearse the upgrade and rollback on a restored
copy. Record route status and latency, realtime lag and resyncs, database
pool waits, background work, and RSS per replica. Keep a database backup
from before the upgrade.

## Prerequisites

- Let startup finish catalog migration 25 and the journal migrations.
  Journal identity uses migration 29, coverage uses 33 and collection
  counters use 53.
- Migration 54 adds `domain_events.aggregate_field` to identify the type of
  record a new event refers to, leaving existing events unchanged.
- Migration 55 adds `post_commit_jobs.source_seq` and creates
  `project_progress_coverage` to track which changes each project chart includes.
- On MySQL, migration 58 updates the account and session triggers to process
  affected workspaces in order of workspace ID.
- On PostgreSQL, the first start builds an index of the documents each project
  links to, so that document saves find those projects faster. Startup spends
  at most two minutes on it and tries again at the next start if it could not
  finish. If the migration role cannot create the index, Flow logs a warning
  and document saves use a slower search.
- For multiple replicas, use one writable MySQL or PostgreSQL database and
  shared Redis coordination. Check subscription delivery and distributed
  locks on every replica. Use the same `FLOW_REDIS_PREFIX` for the fleet and
  an environment-specific prefix. SQLite is for single-replica deployments.
  See [Redis coordination](configuration.md#redis-coordination-and-cluster-mode).
- The bundled MySQL configurations allow the migration role to create the
  journal triggers. On external MySQL 8.4 with binary logging enabled, have
  the DBA verify `TRIGGER` privileges and `log_bin_trust_function_creators`
  before the change. Keep the existing
  collation and binlog durability settings. Check `max_allowed_packet`
  against the largest metadata statements in the rehearsal. Allow room for
  redo, binlogs and temporary data.
- On PostgreSQL, grant the migration role the DDL permissions for the
  application schema and journal trigger functions. Install `pg_trgm`
  ahead of startup where the role cannot create it. Keep production
  synchronous commit settings. On either engine, budget connections for
  the sum of `FLOW_DATABASE_MAX_OPEN_CONNS` across replicas plus maintenance
  connections. Test with the production pool settings.
- The automatic memory target uses available RAM and honors a lower
  `GOMEMLIMIT`. Provision temporary space for the installed metadata
  sources. The production image provides `/tmp` for the spool. With a
  read-only root filesystem, mount temporary storage writable by the API
  user at `/tmp` or the path set by `TMPDIR`. Rehearse startup on the copy
  with the same memory and disk limits. [Memory tuning](bounded-metadata.md#tuning)

## Upgrade

For the first upgrade to this release on SQLite, MySQL or PostgreSQL, plan
for downtime. Stop every older server and background writer before running
this release's maintenance commands or starting a new server on that database.
`server record-journal-capture status` only inspects the database and can run
in advance. `server metadata-prepare` applies migrations and can replace
triggers. Rehearse it on an isolated restore, then run it in production only
during the outage, before starting the first new server.

### Backup and recovery

1. Before upgrading, take a consistent backup of the whole database and the
   corresponding upload storage. Record the binary version, deployment
   configuration and cursor-signing key used by the backup. Keep secrets in
   your usual secret store. Use a consistent database snapshot or native backup.
   For SQLite, use the online backup command or stop all writers and checkpoint
   the WAL before copying the database file.
2. Restore the backup into an isolated database with its own upload and Redis
   configuration. For MySQL application capture, follow the
   [trigger removal steps](#mysql-without-trigger-authority) on the copy first.
   Run `server metadata-prepare --config config.yaml` on the copy and require
   `ready: true` and exit 0. Verify the workspace counts,
   recent writes, private resource visibility and a reconnect from a saved cursor.
3. If startup fails, read its error and run `server record-journal-capture
   status --config config.yaml`. Resume an interrupted journal or catalog pass
   with `server metadata-prepare`. If MySQL application capture missed direct
   SQL writes, drain the writers, run `server record-journal-capture resync
   --config config.yaml`, then run `server metadata-prepare --config config.yaml`
   and require `ready: true` before restarting. Resync invalidates existing
   cursors and authorization snapshots.
4. To restore a backup in production, stop all replicas and background writers
   first. Restore the matching database and uploads, restart one server with
   the recorded configuration and verify readiness. Account for writes made
   after the backup before returning traffic. To go back to an earlier
   release, follow the [rollback procedure](#roll-back).

Remove `FLOW_BOUNDED_METADATA`, `FLOW_RECORD_JOURNAL`, `FLOW_RECORD_HYDRATION`,
`FLOW_METADATA_CATALOG`, `FLOW_SQLITE_SNAPSHOT_POOL`, `FLOW_NARROW_MUTATION_INPUTS`,
and `FLOW_NARROW_MUTATION_VERIFY` from process environments, `server.env`, and
Helm environment entries, including custom `extraEnv` and `extraEnvFrom`. Use
`server metadata-prepare` for a readiness report before serving traffic.

Startup uses the database's existing startup lock to serialize journal
installation and catalog preparation across replicas.
Repair and backfill persist checkpoints as they progress. Later starts
reuse completed checkpoints. If preparation or admission fails, startup
exits with an error. The `server metadata-prepare` command reports remaining
gaps and resumes repair.
Run it before starting the fleet, since the command also revisits completed
collections.

After the rehearsal and backup, upgrade the production database as follows.

1. Stop every older server and writer. With Helm, use
   `updateStrategy: {type: Recreate}` for this upgrade, set `replicaCount: 1`
   and disable autoscaling until the first server is ready.
2. For MySQL application capture, complete the
   [trigger removal steps](#mysql-without-trigger-authority) below.
3. Run `server metadata-prepare --config config.yaml` with the new binary
   and the deployment configuration. Require exit 0 and `ready: true`.
   For MySQL application capture, repeat the status check below before
   starting the server.
4. Start one new server. Wait for `/api/health` to return 200 before starting
   the others or restoring the usual replica count and autoscaling. Keep
   SQLite at one server. Later restarts within this release can use the
   usual deployment strategy.

`FLOW_RECORD_PEER_SYNC` defaults to `off` and keeps the existing Redis event
envelopes during the upgrade. Before upgrading, move replicas using
`on` to `off` together and replace any `shadow` values with `off`. Enable
compact peer sync in a separate fleet-wide switch. Stop catalog shadow workers
on older replicas before starting bounded replicas because a shadow revisit
resets completed checkpoints.
Drop `FLOW_SYNC_V2`, `FLOW_SYNC_MANIFEST` and `FLOW_INDEXED_READS` from
deployment environments. Clients use the capabilities advertised for their
workspace and viewer. Keep journal coverage and the same cursor-signing key
on each replica to serve project and initiative windows. `FLOW_LOCAL_STORE`
continues to control authority for the browser issue store. The shared Redis
result tier remains opt-in.

### Duplicate team IDs

If Flow reports `duplicate team ID`, two or more entries in the stored team
list share an ID. The message gives the workspace key, ID, count and whether
all entries for that ID are byte-for-byte identical. Startup stops before
changing any data. A running server also refuses to load that workspace again.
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
journal triggers. With the default `server.database.recordJournalCapture:
auto`, such a start records journal changes in the application instead:
every write to a canonical table records its record versions, deletion
tombstones, authorization epoch changes and event markers in the same
transaction, so a rolled-back write leaves nothing and committed writes are
read in cursor order. Bounded metadata and Sync V2 then run as with
triggers. Explicit application mode skips trigger installation. Startup logs
`record journal captures changes in the application` at info level. The
database remembers the choice, so later automatic starts keep it.

**First upgrade with MySQL application capture.** Older triggers and the
new application code lock rows in different orders. Remove the older
journal triggers before the first new server starts, including when `auto`
would select application capture. Use the new binary for these steps.

1. Run `server record-journal-capture status --config config.yaml` against
   the database you are upgrading. Check `status.triggersRecorded`, even
   when `status.persisted` is already `application`. The flag records
   installation history. If it is false and no journal triggers remain,
   skip step 3. Ask a DBA to check if you are unsure, since a restricted
   account may not see installed triggers.
2. Stop all servers and writers. Set
   `server.database.recordJournalCapture: application` in `config.yaml`
   for both maintenance and serving. A privileged account using `auto`
   can select trigger mode instead. In Helm, use
   `database.recordJournalCapture: application` unless you supply the
   setting in the server configuration file.
3. If triggers are recorded or still present, have a DBA run
   `server record-journal-capture drop-triggers --config config.yaml`.
   For this command only, have the DBA supply `FLOW_DATABASE_URL` through
   the usual secret mechanism. Use the same database and an account with
   migration permissions and `TRIGGER` on the affected tables. The command
   runs migrations, selects application capture and removes the triggers
   without starting a server. Require exit 0 and check the report for
   `"persisted": "application"` and `"triggersRecorded": false`.
   Even if a DBA already removed the triggers manually, a recorded
   installation still needs this command with `TRIGGER`. It executes
   `DROP TRIGGER IF EXISTS`, which MySQL refuses without the grant even
   when no trigger remains. If the command fails, keep servers stopped,
   correct the error and rerun it.
4. Return to the preparation step above. Run `server metadata-prepare`
   with the deployment account to finish pending migrations, including
   53 and 58. The usual migration permissions suffice without `TRIGGER`.
   After preparation, repeat the status command from step 1.
   Verify `"persisted": "application"` and `"triggersRecorded": false`
   before starting the first server.

The new writers check collection counters for `teams`, `users`, `states`,
`labels`, `workspaceSettings`, `teamSettings` and `projectStatuses`.
Older application writers do not advance these counters. Document saves,
issue creation and archiving, project edits, OAuth grants and workflow
notifications depend on them.
Change canonical tables only through Flow. After editing them with SQL
outside the application, run `server record-journal-capture resync` so
every workspace is repaired and clients resynchronize. A write Flow cannot
analyse also schedules that repair automatically, in its own transaction.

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
Treat `Peer sync disabled`, `Peer apply`, `Redis event subscriber`,
`bounded metadata coverage is incomplete`, and
`record journal deferred to bounded repair` as investigation signals.
Use structured log counts by message and status. Exclude workspace and
record identifiers, keys and bodies from exported reports.

Before and after load, check that each SQL count is zero. A bounded replica
also checks catalog rows and record versions when it admits a workspace.

```sql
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

Use the same credentials against both replica addresses. Write a project or
document on the first, read it and its new value on the second, then reverse
the roles. Check both an authorized reader and a reader outside the resource's
scope. Subscribe to `/api/realtime/events` and check that peer state is visible
when the event arrives. Reconnect and verify catch-up or
`workspace.resync_required` followed by a fresh snapshot. Compare
`/api/sync/changes` pages for the same cursor and viewer across replicas,
including a Pulse change. Keep realtime and journal cursors separate.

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
being upgraded and run `server metadata-prepare` on that copy. The load rig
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
   Older workers leave them pending. Draining them updates the current
   database only. The backup remains unchanged.
2. Stop **every** server and worker of this release before restoring the
   database or starting any older server. With Helm, use `Recreate` again.
   A manifest rollback alone does not restore data or guarantee this order.
3. Restore the pre-upgrade database and matching object storage. Check
   [document checkpoints](document-checkpoints.md#rollout-and-rollback) and
   [project progress history](project-progress-history.md#rollback) if the
   target version predates those formats.
4. Start one server with the matching older binary and configuration.
   Wait for `/api/health` to return 200 before starting the others.

An in-place PostgreSQL downgrade is unsupported. The previous release
replaces its own journal triggers but leaves five `flow_rjf_*` triggers and
their functions installed. Three run on inserts, updates and deletes of
`workspace_metadata_records`, and two on inserts and updates of
`workspace_states`. Both sets can then update the same access counters.
Restore the matching backup to recover the previous trigger definitions.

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
