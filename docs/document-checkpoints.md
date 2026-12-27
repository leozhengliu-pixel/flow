# Document checkpoints

When `server.documents.checkpoints` is unset, Flow enables checkpoints on MySQL and PostgreSQL and leaves them off on SQLite. Set an explicit `true` or `false` in YAML or in Helm's `documents.checkpoints` to override the database default. Acceptance requires writer rollout confirmation, bounded metadata, and the record journal. The incremental fold uses the existing search text cap (`server.database.searchIndexMaxChars`, default 20,000).

For standalone documents with at least 262,144 UTF-16 code units of Markdown and an installed Yjs state, the editor tries a Markdown splice, a rich JSON splice, and a Yjs V1 update. It sends one save at a time and coalesces edits made in flight. In-app navigation flushes the queue. The editor also stores unsaved Yjs updates in IndexedDB, scoped to the viewer and collaboration generation, including with checkpoints off. It caps each backup at 8 MiB and 4,096 updates, reports a failed backup, and warns on unload while edits are pending. Oversized or unsupported patches, former-member mention checks, and clients using the original API use full saves.

The checkpoint route checks permissions, installed versions, the parent receipt, and `server.documents.requestBodyMaxBytes`. It verifies the Markdown and rich JSON changes against the Yjs update. A transaction appends the checkpoint and its collaboration update under the document lock and rechecks the authorization epoch. The server sends `202` after commit. Sequences hold up to 64 patches or 1 MiB, with a 64 KiB limit per patch. A durable content version rejects a full save based on an older checkpoint with `409`, even if the save supplies only `expectedContentVersion`.

For `PATCH /api/documents/{id}/checkpoint`, refresh the base on 409 and
send a full snapshot on 422. On 503 with `Retry-After`, wait that many
seconds before retrying. A 503 with `write_unconfirmed` omits the header.
The checkpoint may have committed. Check the document before resending.

The worker folds sequences after 15 seconds idle or 90 seconds of activity. It streams the verified projections into content-addressed chunks shared by the current body and historical revisions. A converted inline document pays a one-time chunking cost. The fold installs the body, updates the search index, publishes the document change, and consumes the receipt in one transaction. History windows use acknowledgement time. The first edit keeps a baseline, and each new acknowledgement window keeps its own restore point. Failed background folds retry after 30 seconds while other documents drain. `flow.document.checkpoint.stuck_documents` counts deferred documents.

The editor reads the authorized snapshot and can join collaboration with that installed version. The join includes acknowledged updates in the log. The web client uses indexed document reads when the server advertises resource windows and canonical reads otherwise. Large editors mount from Yjs state and defer offscreen paragraph layout on desktop. Canonical REST, SDK and MCP point reads fold the selected document. Full responses can stream revision bodies individually. HTTP text searches that include documents fold pending checkpoints within the existing 15-second search deadline. They return an error if reconciliation fails. Export, legacy sync and MCP document list and search can serve a consistent installed snapshot after the two-second reconciliation budget, including when a document is deferred. Replay, validation and snapshot caches share the metadata work budget.

## Rollout and rollback

Fresh databases start with rollout confirmation. Existing databases keep their confirmation. An unconfirmed database waits for confirmation before accepting new checkpoints, even with an explicit `true`. Replicas continue to take full saves. Migrations 37 and 38 install the checkpoint log and retry deadline. Migration 39 records rollout confirmation and whether migration 38 was already installed. These migrations leave existing document rows intact.

The release that installed migration 38 understands packed document bodies. On a database that already had migration 38, SQLite keeps packing large full saves with checkpoints off. MySQL and PostgreSQL installations that already set `checkpoints: true` retain full-save packing while checkpoint acceptance pauses if they keep that setting. Ordinary full-save packing waits for confirmation on MySQL and PostgreSQL with the setting unset, on upgrades from earlier schemas, and after `documents unpack`.

Follow [Upgrade from an earlier version](bounded-metadata-activation.md#upgrade-from-an-earlier-version) on all three databases.

Roll out this release to every writer sharing the database, including background jobs and any replica that can start later. Apply the desired checkpoint setting consistently across writers and keep bounded metadata and journal capture enabled for checkpoint recovery. Once all older writers have stopped, check `SELECT confirmed FROM document_checkpoint_rollout WHERE id=1`. If it returns `0`, run the following command once against that database.

```sh
flow-api documents confirm-rollout --config /etc/flow/config.yaml
```

In Helm deployments, run `/app/flow-api documents confirm-rollout` in an upgraded pod. It uses the pod's database settings and loads `FLOW_CONFIG_FILE` when present.

The command records the operator's confirmation under the startup lock. Older binaries lack a writer registration protocol, so verifying the deployment is part of this step. Upgraded replicas with checkpoints requested have recovery ready before serving and pick up the confirmation while running. A SQLite server with checkpoints off picks up the confirmation on restart if its large full-save packing was waiting for confirmation.

SQLite appends and folds use full synchronous mode. PostgreSQL requires `fsync` and synchronous commits. MySQL requires InnoDB commit-time flushing and binlog synchronization when enabled. Configure replication and promotion to retain acknowledged transactions. Continue sizing the work, request and transaction budgets for full writes and restores.

For a flag rollback, set `server.documents.checkpoints: false` or `documents.checkpoints: false` on every writer. Keep bounded metadata and the journal enabled until `SELECT COUNT(*) FROM document_checkpoints` returns zero. A drained, disabled server stops its worker and checkpoint commit probes. It can still read packed documents and warns at startup about pending receipts or packed records. With bounded metadata, journal coverage and a search text cap, large full saves on SQLite can still pack records if the database upgraded from migration 38 or has rollout confirmation.

### Downgrade the Binary

Check the [release rollback procedure](bounded-metadata-activation.md#roll-back) before choosing a document conversion. This release requires restoring the matching backup on SQLite, MySQL and PostgreSQL. The document commands alone cannot downgrade the database.

A release that predates packed bodies can return HTTP 200 with only the search prefix and missing rich JSON and Yjs state. Disabling checkpoints and draining the log leaves the packed records in place. For document storage, there are two options.

1. Stop Flow and restore a database backup made before the first acknowledged checkpoint or packed document write, along with any associated object storage backup. The restored database contains edits through the backup time. If the backup includes migration 39, run `documents unpack` with the current binary and acceptance disabled to reset the rollout marker before starting the old release.
2. Where the target release supports an in-place downgrade, disable checkpoint acceptance on every writer and drain the acknowledged receipts with the current release. Stop all Flow replicas and writers, and take a backup. Run the following commands with the current binary and the same database configuration. Start the previous release after both commands exit `0`.

   ```sh
   flow-api documents unpack --config /etc/flow/config.yaml
   flow-api documents check --config /etc/flow/config.yaml
   ```

`check` reports `pendingCheckpoints`, `packedRecords`, and `convertedRecords` as JSON. Exit `1` means receipts or packed records remain. `unpack` requires the setting to resolve to `false` and leaves pending receipts for the current release to drain. Unpack reports progress on stderr and commits one record at a time. Successful unpack resets the rollout marker so a later upgrade waits for confirmation before accepting checkpoints or packing full saves. Rerun the same command after an interruption. An exit of `2` reports an error. The startup lock serializes the converter with startup and other conversions. Stop running writers before conversion because their startup lock has already been released.

Unpack streams Markdown, rich JSON and Yjs into legacy inline records, including documents in the trash. It replaces packed revision references in documents and retained event preimages with legacy gzip bodies in the database. It preserves the current-revision alias and leaves existing legacy bodies in place. SQL assembles one legacy row at a time. Allow room for database staging and WAL or binlog growth. If the command reaches the transaction write budget, increase `server.database.maxTransactionBytes` for the maintenance run. On MySQL, `max_allowed_packet` must exceed the largest reconstructed inline row. Raise it as needed and reconnect before rerunning.

On PostgreSQL, run unpack as the owner of `workspace_metadata_records`. Each document rewrite preserves the installed search index and temporarily pauses only the search trigger inside the same transaction. Journal capture stays active.

The previous-binary tests use fresh scratch databases. Build `flow-api` from this branch and `58d7d29af` into scratch paths. From `api/`, run `go test ./cmd/server -run '^(TestScaleDocumentCheckpointMixedVersionRollout|TestScaleDocumentUnpackPreviousBinary)$' -count=1` with `DOCUMENT_UNPACK_CURRENT_BINARY` and `DOCUMENT_UNPACK_PREVIOUS_BINARY` set to the absolute binary paths. Set `FLOW_TEST_DATABASE_DRIVER` and `FLOW_TEST_DATABASE_URL` to use a disposable MySQL or PostgreSQL server. The tests use temporary SQLite files by default. The mixed-version test checks full saves with both binaries live, refusal to acknowledge a checkpoint during the rollout, and live acceptance once the old writer has stopped and the rollout is confirmed.

## Measurements

Build the comparison binaries with the same Go toolchain and database settings. Install web dependencies for Yjs and put Node 24 on `PATH`. Each command uses fresh SQLite databases and stops its server and removes its scratch database before moving on.

```sh
~/.flow-local/heavy.sh env node --experimental-transform-types scripts/bench-document-perf.mjs /tmp/codex-doc-perf/before before /tmp/codex-doc-perf
~/.flow-local/heavy.sh env DOCUMENT_PERF_CHECKPOINTS=false node --experimental-transform-types scripts/bench-document-perf.mjs /tmp/codex-doc-perf/candidate after /tmp/codex-doc-perf
~/.flow-local/heavy.sh env DOCUMENT_PERF_CHECK_CRASH=true DOCUMENT_PERF_PHASES=true node --experimental-transform-types scripts/bench-document-perf.mjs /tmp/codex-doc-perf/candidate after /tmp/codex-doc-perf
~/.flow-local/heavy.sh env DOCUMENT_PERF_CHECK_CRASH=true DOCUMENT_PERF_PHASES=true DOCUMENT_PERF_TWO_DOCUMENTS=true node --experimental-transform-types scripts/bench-document-perf.mjs /tmp/codex-doc-perf/candidate after /tmp/codex-doc-perf 43278 5 24000000
```

Use `DOCUMENT_PERF_EXISTING_DOCUMENT=true` to create the fixture with checkpoints off and enable acceptance after restart. The benchmark defaults to five one-character edits, a 3 GiB metadata work budget, a 1 GiB transaction budget and a 128 MiB document request limit. It prints request and server latencies, CPU time, sampled RSS, SQLite WAL growth and reader timings as JSONL. It reports a nonzero exit if a save is refused.

These are local SQLite comparison runs. Save rows have five successful edits except where marked. First canonical read is a summary GET after the edits. The enabled 3 MB and 24 MB rows restart the API before that read, so the timing includes recovery and fold. Fold RSS is the increase and peak during that read. Run peak includes fixture creation, writes and all reads. Save WAL includes page overhead. Fold WAL is the total for the five-receipt fold.

| Markdown | Mode | Save p50 / p95, ms | CPU ms/edit | First canonical read, ms | Fold added / peak RSS, MiB | Run peak RSS, MiB | Save WAL/edit | Fold WAL |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 50 KB | Main | 44.8 / 47.1 | 48 | 3.8 | No fold | 117.6 | 462 KB | 0 |
| 50 KB | Off | 46.2 / 47.6 | 48 | 2.3 | No fold | 121.0 | 367 KB | 0 |
| 50 KB | On | 44.9 / 45.4 | 46 | 2.0 | No fold | 119.0 | 367 KB | 0 |
| 3 MB | Main | 2,066 / 2,126 | 1,906 | 63.1 | No fold | 914.4 | 12.26 MB | 0 |
| 3 MB | Off | 2,017 / 2,092 | 1,888 | 21.7 | No fold | 918.5 | 12.26 MB | 0 |
| 3 MB | On | 5.6 / 9.2 | 8 | 90.1 | 20.2 / 113.8 | 436.5 | 23.1 KB | 647 KB |
| 24 MB | Main | 13,020, then 503 | 12,680 | 594.3 | No fold | 4,260.4 | 161.50 MB | 0 |
| 24 MB | Off | 12,650, then 503 | 12,140 | 250.7 | No fold | 3,974.3 | 161.50 MB | 0 |
| 24 MB | On | 33.8 / 59.0 | 40 | 587.0 | 87.6 / 271.9 | 2,646.5 | 23.1 KB | 878 KB |

The 24 MB inline conversion took 883.7 ms for the first canonical read. Its fold added 55.4 MiB of RSS, peaked at 334.5 MiB and wrote 1.69 MB of WAL. Its load, replay, state projection, rich decode and install phases took 0.5, 41.5, 32.6, 0 and 676 ms.

With two concurrent 24 MB documents and five pending receipts each, the previous checkpoint build took 18.38 and 32.78 s at 4,753 MiB peak RSS. The chunked build took 0.57 and 1.67 s with a shared peak of 334 MiB and 1.11 MB combined fold WAL. On the slower request, load, replay, state projection, rich decode and install went from 1.5, 177.7, 32.1, 8.4 and 32,469 ms to 5.0, 7.8, 35.2, 0 and 1,499 ms. These tests killed and restarted the API after acknowledgement. Live replica promotion and power-loss recovery remain unverified.

Single read samples below compare main, off and on respectively, in milliseconds. Full-history reads regress on the checkpoint-enabled fixtures. The 24 MB issue fixture reaches the existing issue-create request cap.

| Markdown | Cold editor GET | Collaboration join | Full REST GET | Search | Preview | SDK GET | MCP GET | Issue GET |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 50 KB | 3.2 / 2.4 / 3.0 | 2.4 / 2.3 / 2.1 | 2.0 / 2.5 / 2.0 | 2.0 / 1.4 / 1.9 | 1.3 / 1.2 / 1.7 | 2.7 / 3.0 / 2.8 | 5.4 / 4.4 / 6.3 | 0.8 / 0.7 / 0.8 |
| 3 MB | 58 / 19 / 21 | 35 / 37 / 1.5 | 55 / 53 / 96 | 32 / 12 / 14 | 8.1 / 8.6 / 3.3 | 64 / 64 / 104 | 158 / 158 / 260 | 18 / 16 / 18 |
| 24 MB | 458 / 122 / 154 | Frame cap / frame cap / 3.3 | 530 / 540 / 685 | 227 / 90 / 88 | 58 / 57 / 3.4 | 593 / 592 / 752 | 1,515 / 1,747 / 2,039 | HTTP 413 |

For browser open, run `web/e2e/document-autosave.spec.ts` with `DOCUMENT_PERF_BROWSER_OPEN_ONLY=true` and `DOCUMENT_PERF_BROWSER_BYTES` set to the fixture size. Use production web builds and fresh scratch databases. Open measures navigation to the visible, editable first paragraph. Join measures navigation to the last collaboration sync frame. The main and enabled desktop Chromium figures are paired medians of three runs. The disabled figures come from a separate run per size.

| Browser fixture bytes | Open main / off / on, ms | Join main / off / on, ms |
| --- | ---: | ---: |
| 53,272 | 354 / 278 / 365 | 306 / 239 / 300 |
| 3,119,032 | 1,234 / 326 / 440 | 1,309 / 306 / 419 |
| 24,949,798 | 6,565 / 979 / 922 | No main sync frame within 5 s of open / 843 / 897 |

The 24 MB editor opened 7.1 times faster in the paired production runs. Autosave browser tests also cover in-flight coalescing, failed local backup, reload and navigation with checkpoints on and off.
