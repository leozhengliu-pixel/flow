# Load runs with split projects

These runs measure [project child rows](../../docs/architecture/project-split.md)
in phase 4 or 5. Use dedicated containers and a dedicated run directory, and the
server and driver from the same build. Stop every other program that can use the
database first. Each start copies the seed again.

```sh
scripts/loadrig/loadrig.sh start pg2 --project-split-4
scripts/loadrig/loadrig.sh start mysql2 --project-split-4
scripts/loadrig/loadrig.sh start pg2 --project-split-5
scripts/loadrig/loadrig.sh start mysql2 --project-split-5
```

Without an option the seed stays in phase 0. Phase 4 can hold both forms of a
project and only helps to find a bottleneck. Use phase 5 for a final measurement.

## Preparation

1. The script accepts two-replica PostgreSQL and MySQL only. It copies the seed to
   `flow_run`, puts a marker for this run into the container and checks the
   address, database name, marker, workspace, sample project and open connections
   before it opens a writable pool.
2. The preparation program holds both API ports and the database startup lock. It
   starts from phase 0, backfills in bounded batches and advances one phase at a
   time with the normal checks. For phase 5 it also compacts every parent.
3. It reopens the database and checks the phase, an empty checkpoint, catalog
   coverage and the sample project. The replicas start only if all of that holds.

The log is `run/project-split-<phase>.log`. After a failure keep the run database
for diagnosis. Do not edit the phase or checkpoint by hand; the next start clones
the seed again.

## Reading the results

Each drive writes `reports/<label>.project-split-<phase>.log` with the phase,
catalog state and `projects_catalog` version before and after the run. The
difference includes warm-up. It can be zero for reads. For a `project.update` run
zero means that no write used the shared catalog path.

`TestLoadRigProjectSplit` with `-tags loadtest` in `./internal/store` and
`./cmd/server` covers the target checks, the phase steps and a repeated switch.
