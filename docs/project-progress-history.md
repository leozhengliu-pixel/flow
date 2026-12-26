# Project progress history

The workspace bootstrap omits progress histories. The project overview reads
its history through the [project progress API](api.md#single-records).
Restoring a deleted project rebuilds its history from the issues and activities
that are relinked during restore.

## Retention

Compact records keep the full progress series. The API derives issue count,
scope, completed scope, and in-progress scope from each stored sample.

The recent window starts two calendar years before the latest sample, in UTC.
The API returns every date and value on the original weekly grid in that window,
including the original last sample. For the 54 calendar month buckets immediately
before the cutoff, it returns the last weekly sample in each nonempty bucket.
The cutoff month contributes only weeks before the cutoff. The first original
sample anchors the weekly grid and provides a starting value for older projects.
Consecutive equal samples are stored once, with a final sample retained to mark
the end of coverage. The API restores the retained dates before the chart draws
the series. A compact project has at most 162 stored samples.

## Rollout

[Upgrade all servers and workers](bounded-metadata-activation.md#upgrade-from-an-earlier-version).
To opt in, set `server.projects.compactProgressHistory` in YAML or
`projects.compactProgressHistory` in Helm to `true` on all writers.
The default is off. Existing weekly histories
and compact histories can coexist. The background worker converts one record
at a time with a 250 ms pause, and resumes from committed compact markers.
The `project progress compaction` log reports examined, converted, and deferred
records. The worker retries deferred rows on later passes. Legacy inline
collections remain readable and are compacted when a progress write updates them.

## Rollback

For a flag rollback, disable the setting on every process. The current release
continues reading and updating previously compacted projects.

Before going back to an older release, pause incoming writes and check for
outstanding project progress updates while this release's workers still run.

```sql
SELECT COUNT(*) FROM post_commit_jobs WHERE kind = 'project_progress';
```

Wait for zero to bring the current charts up to date. These jobs run on the
API servers. Releases without project progress jobs leave them pending.
Stop every new server and worker before starting an older one. Follow the
[rollback procedure](bounded-metadata-activation.md#roll-back) to restore
the matching database and files.

If the target release predates compact histories and the database needs
conversion, use the current release's binary with compaction disabled
while all servers and workers are stopped.

```sh
flow-api project-progress unpack --config /etc/flow/config.yaml
flow-api project-progress check --config /etc/flow/config.yaml
```

Wait for both commands to exit successfully before starting an older binary.
`check` exits `1` when compact records remain and `2` when it cannot complete.
`unpack` restores all five weekly arrays. It fills discarded weeks from the
preceding retained sample. Restore a pre-compaction backup to recover the
original values at those dates. A record that exceeds the maintenance work
limit is deferred, so a failed unpack requires resolving the reported error
before downgrading. Prefer a database backup before changing the setting.
