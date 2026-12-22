# Switching a workspace to journal indexing

## Preconditions and publication proof

The deployment owner holds **all** serving, background and maintenance
writers to this database offline across backfill, certification, activation
or retirement. Keep the deployment stopped after interruption. Reopen all
pools with compatible binaries before serving. Old binaries must be kept
out even after a restart. A local mutex cannot satisfy this contract.
Retirement needs the same exclusion through repair and re-enrollment.

Let C be the certificate tuple (immutable workspace ID, key, generation,
rules, sequence, fence). An ordinary certificate allows synchronous writes.
A later insert could create a document with no source version. Therefore
activation must recheck the whole baseline, absence of inline search
fields, continuous capture and equality to the current head without pending
commits, under the hold. Install conditional canonical triggers first.
MySQL DDL can commit independently. A crash before the CAS leaves only
conditional synchronous triggers for this workspace. Repeat installation
under the hold. A committed CAS changes only the fence to an async-prefixed
nonce. Detect it before startup index repair and reject incompatible rules.
Keep the prefix when advancing, change the nonce on every publication.
At rename move the binding and rotate the fence in the move transaction,
before metadata triggers see the new key. A stale page cannot publish
even if the key returns to its original owner. A failed CAS rolls all
projected rows back. Purge owns checkpoint deletion by immutable ID.

For every later canonical commit the journal records the changed keys,
or leaves evidence that incremental consumption is unsafe. Versioned
reads test canonical freshness and current permissions independently of
queue progress. Never mix legacy writes with async copies after a gap.
Pruning, a missing sequence, unnumbered work, a change of generation,
coverage repair, a coarse invalidation or a failed projection cannot
advance past unproven work. Drain pending work or stop and retire, rebuild
and reactivate. This bounds staleness only when processing keeps up and
the retained journal covers lag. The queue does not guarantee availability
after pruning. See search_journal_consumer.md for the publication proof.

The existing controller follows the Kubernetes
[workqueue](https://github.com/kubernetes/kubernetes/blob/master/staging/src/k8s.io/client-go/util/workqueue/queue.go#L229-L303)
principle of preserving work during processing. As in
[GuaranteedUpdate](https://github.com/kubernetes/kubernetes/blob/v1.31.0/staging/src/k8s.io/apiserver/pkg/storage/etcd3/store.go#L480-L505),
publish against the exact observed revision, abandon a losing attempt and
re-read on the next round. Foreground code takes no checkpoint write lock.
Expect zero additional per-write SQL before the first switch, then one
indexed read per touched search workspace per transaction and an indexed
predicate per metadata trigger. Check these costs and actual lag under load.

## Empty-event counterexamples

A workspace invalidation with zero keys may represent a payload above the
size limit, a repair, a legacy producer, or a side-table event. The first
three cannot be acknowledged. Preserve the workspace invalidation for
ordinary consumers. Only mark eventOnly for a workspace with an event
and no dirty input. The Go producer checks all batches before encoding,
including oversize and repair flags. The SQLite point path always contains
a record. Its generic fallback sees the full dirty union (the guard admits
at most 16 inputs, otherwise Go handles the commit) and tests absence of
dirty rows for this workspace before discarding any deltas. Events on A
cannot excuse dirty keys on B. The search reader accepts the marker only
with no records and exactly one workspace invalidation, after coverage,
sequence and identity checks. Legacy readers decode CommittedChange with
json.Unmarshal and still see the original invalidation.
