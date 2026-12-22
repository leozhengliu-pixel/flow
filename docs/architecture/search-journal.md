# Search projection from the record journal

Search copies are written in the same transaction as the record they describe.
The record journal can take over that work for one workspace at a time. The
switch is off: nothing in a normal server build turns it on, and an empty
`search_journal_checkpoints` table means synchronous indexing.

## Checkpoint

A checkpoint certifies a complete baseline and a contiguous prefix of one
journal. It binds the workspace ID, URL key, journal generation, projection
rules, sequence and a fence that is never reused. The worker

1. reads the checkpoint, then opens a repeatable snapshot;
2. checks identity, generation, coverage and continuity through the page, and
   reads the version and data of each changed key together;
3. compares the whole checkpoint again in the transaction that writes the
   search rows and cache revisions, and commits only if exactly one row matched.

A worker that loses the comparison publishes nothing. After an uncertain commit
it rereads the stored state. A pruned prefix, a missing sequence, an unnumbered
change, a new generation or a coarse invalidation stops the page. The checkpoint
never moves past work that was not proven.

Permissions and record versions are checked when a search is answered. They do
not depend on how far the worker has come.

## Building and certifying a baseline

`BackfillSearchJournal` rewrites search copies in bounded pages and returns a
cursor. Store the cursor only after a successful return. A cursor is not a
certificate. `CertifySearchJournalBaseline` then compares every canonical record
with its search copy in one snapshot and inserts the checkpoint. It fails on a
missing, extra or different copy, and it cannot overwrite an existing checkpoint.

To rebuild an enrolled workspace, read `SearchJournalBackfillFence`, retire that
exact fence with `RetireSearchJournal`, and start from an empty cursor.

## Switching

The operator keeps every server, background worker and maintenance process that
can write to the database stopped during backfill, certification, activation and
retirement, also after an interruption. A process-local lock is not enough. Older
binaries must stay out afterwards, because they write search copies without a
version.

`ActivateSearchJournal` installs the conditional triggers, checks the baseline
again and changes the fence. If it stops between those steps, run it again under
the same conditions.
