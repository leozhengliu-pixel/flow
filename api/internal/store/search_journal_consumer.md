# Search projection commit protocol

A checkpoint is a certificate for a **complete baseline** and a contiguous
prefix of one journal. The baseline installer owns enrollment. An empty
table means synchronous indexing only. Never infer a baseline from the
current journal head, a missing checkpoint, or the mere absence of edits.

## Invariant

Let C = (workspace ID, URL key, generation, projection rules, sequence,
fence). Assume the baseline installer publishes C atomically with verified
coverage and a fresh, never reused fence. For each searchable key changed
in sequences at most C.sequence, its projected row represents the latest
such change or a later canonical version in the same generation. A source
tombstone represents absence. Current authorization remains a read-time
requirement. A queued unnumbered edit is outside this prefix.

1. Read the checkpoint before taking a repeatable snapshot. Rescue stalled
   numbering outside the transaction so a single connection suffices.
2. In the snapshot, validate identity, generation, coverage and continuity
   through the chosen page. Only coalesce keys within this prefix. For each
   key read its version and canonical data together. Applying the current
   version dominates the coalesced version, including delete then recreate.
3. Recheck the workspace binding and journal activation using shared row
   locks at publication. SQLite serializes the write or rejects a stale
   snapshot. Compare all of C with the durable row and change sequence and
   fence in the same transaction as index mutations and cache revisions.
   Commit only when exactly one row matched. No workspace mutex or journal
   head write is needed.
4. A successful commit extends the invariant by induction. A losing replica
   publishes nothing. After an uncertain commit, reread durable state and
   replay only if it still requires the page. Lock conflicts and cancellation
   abandon the transaction, never a subset of the page.

## Counterexamples and rollout

* A URL key alone can be reused by a different workspace. Checking only a
  sequence also admits an obsolete worker after rebaselining at that same
  sequence. A fresh fence prevents this ABA case.
* A separate checkpoint commit can skip an index update after a crash.
  Updating the index without its cache revision can hide a successful repair.
* A later sequence can describe an older deletion. Replaying its payload
  directly can erase a recreated record. An unnumbered marker or a pruned
  prefix cannot be acknowledged as a complete catch-up.
* A synchronous row with a NULL stamp can belong to an older writer. Do not
  treat it as an owned projection. Keep synchronous writes in place until
  baseline verification, all-writer compatibility, failure recovery and
  end-to-end visibility measurements permit cutover. Rebuild requests must
  never fast-forward a checkpoint.

The compare-and-retry pattern follows Kubernetes
[GuaranteedUpdate](https://github.com/kubernetes/kubernetes/blob/master/staging/src/k8s.io/apiserver/pkg/storage/etcd3/store.go#L405-L527).
Here a SQL transaction supplies the atomic compare and writes. Every retry
must reacquire source data. Fair rotation between workspaces prevents a
poisoned page from monopolizing a replica.

## Certifying an imported baseline

`DatabaseMaintenance.CertifySearchJournalBaseline` is an explicit,
single-workspace operation for **already versioned** imports. It runs
outside serving startup. It uses one repeatable snapshot to select a
covered, fully numbered head and walk the canonical keys, in primary key
order and bounded pages. For each source, the normal consumer must find
a live, same-version, same-generation, byte-identical projection without
writing anything. A separate count for each projection table must agree.

The canonical primary keys are unique. An exact match for every key is an
injection into the corresponding projection table. Equal cardinalities
therefore exclude extras, including unrecognized metadata kinds. Counting
alone misses a missing row paired with an orphan. A version-only check
misses corrupt text carrying the current version. Certification fails on
both. Only a fresh INSERT can publish a certificate, so this operation
cannot overwrite existing progress or skip a gap in an active stream.
The normal shared publication fences protect this INSERT. Changes committed
after the snapshot belong to subsequent pages, including events numbered
later. Certification does not assert that all future writers are compatible.

The scan keeps one transaction open over all keys. Run it as maintenance
with a caller deadline. It bounds client memory and does not rewrite the
corpus. An interruption rolls back the certificate and the next invocation
starts over. A large import needs an independent backfill with a durable
restart position and a retained journal tail.

There is no automatic migration of legacy writers. A full deployment must
first stage versioned copies and retain changes from a known start point,
drain older writers, replay through a verified head, and certify before
switching all foreground paths together. Include direct and staged writes,
deletions, triggers, startup repair, rename and resync paths. Exercise
rollback, queue recovery and cross-replica visibility before retiring sync.
A legacy INSERT after certification may create an unowned NULL copy. The
consumer must defer that page without moving its checkpoint.

## Idle load and sampling

The initial poller performed four round trips per second on every replica
even when no workspace had a certificate. Filtering for pending work
before LIMIT could also inspect the entire quiet population in one query.
Read at most 32 ordered certificate rows at a time, release the connection,
then attempt at most one page per eligible workspace. An empty installation
polls once a second. A quiet enrolled installation still polls every 250 ms.
Thus an empty replica falls from 14,400 to 3,600 polls per hour, before
accounting for query time. The first post-enrollment wake can take one
second. These are scheduling bounds, not a visibility latency measurement.

As with the Kubernetes [workqueue](https://github.com/kubernetes/kubernetes/blob/master/staging/src/k8s.io/client-go/util/workqueue/queue.go#L229-L303),
an edit arriving during processing stays eligible. Here the evidence is a
database head or pending marker. There is no separate retry goroutine.
An error, cancellation or a lost race does not acknowledge a page.

Subtracting two independently fetched watermarks can produce negative lag
or compare unrelated generations. A single statement samples one enrolled
workspace, checks its binding, configuration and coverage markers, and
uses the existing journal (workspace_id,seq) index. A pending unnumbered
change can exist when the numeric difference is zero. The next numbered
entry's creation timestamp is not necessarily the oldest change or the
commit time. This sample describes queue position only. It cannot attest to
search correctness, the integrity of the unseen tail, or an end-to-end SLO.
