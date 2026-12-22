# Project child rows

A project record embeds its comments, milestones, updates and progress history.
The split stores those children in their own rows. It is off: every workspace
stays in phase 0 and a normal server build has no code path, setting or command
that advances the phase.

| Phase | Writes | Reads |
|---|---|---|
| 0 embedded | parent only | parent |
| 1 dual write | parent and child rows | parent |
| 2 backfill | parent and child rows, older projects copied in batches | parent |
| 3 read rows | parent and child rows | child rows |
| 4 compact | child rows, parents rewritten in batches | child rows, embedded parents still accepted |
| 5 complete | child rows | child rows |

The phase and the batch checkpoint are stored in `project_split_state`. A phase
only moves forward by one and a checkpoint only moves forward. There is no way
back.

## Rules for writers

- Lock the phase row in shared mode before writing a project and keep it to the
  end of the transaction. Choose the representation from that row, not from a
  cached phase.
- Every child write also updates its parent, so the parent's record version
  covers the whole project.
- Detect a compact parent by its marker at the root. A compact parent without a
  phase row is an error, not an older project.

## Conditions for advancing

A caller supplies a `ProjectSplitDeployment`. It promises that no older server,
worker or maintenance process can run against the database, now or after a
restart. Raise the minimum allowed version permanently before each step: an
older server in phase 1 or later would write parents without child rows, and in
phases 4 and 5 it would read parents without children.

Phases 2 to 3, 3 to 4 and 4 to 5 first compare all parents and child rows,
including rows without a parent, in one snapshot. Continuous writes can delay
that step. If a commit result is unknown, read the stored phase again before
the next call.
