# Progress writes during project compaction

## Argument and counterexamples

The parent lock serializes every change to one project's physical state.
Each child writer must also change that parent and hold the phase shared
until commit. The deployed minimum version must enforce this invariant.
The marker's history mask describes field presence. It cannot serve as a
version. Two histories with the same number of samples can differ by one
scope count. Replacing their singleton without changing the marker leaves
the project version unchanged and a reader reusing the old parent may miss
the update. Advance the fixed-width serial even for a same-length change,
refuse overflow, and keep the real record version as the concurrency token.

As in [Kubernetes GuaranteedUpdate](https://github.com/kubernetes/kubernetes/blob/v1.31.0/staging/src/k8s.io/apiserver/pkg/storage/etcd3/store.go#L480-L505),
compare the storage version observed at preparation before using a patch.
Here one key is insufficient. The outbox worker also rechecks the root,
journal generation, project coverage generation, phase and exact previous
progress row. For a compact parent, ignoring the singleton would let a job
that clears a formerly nonempty history incorrectly consume its job as a
no-op. Read the singleton and mask in the original snapshot even if the
rebuild eventually changes nothing. A lost phase row or a legacy parent
behind the phase 4 cursor cannot authorize a write.

The worker keeps the existing ordering of claim, coverage, parent and
version. The phase lock and singleton checks precede publication. SQLite
serializes writers. On MySQL an older consistent read can differ from a
locking read, so the synchronous stream and maintenance paths must validate
their snapshot against the locked version or current singleton before use.
All paths update both records in the same transaction. Parent capture
advances the metadata watermark. Failure rolls back both records, coverage
and any job retirement. No branch starts a new transaction or retries under
a lock. Keep the phase switch disabled until other writers are ready.

## Costs and falsification

An outbox edit patches only the marker in the parent and writes the new
progress row. It does not read comments or revisions. A phase 4 embedded
parent keeps the existing dual write. Stream rebase requires an expanded
preimage for its existing logical three-way merge. Maintenance uses the
same bounded rewrite policy for packed and weekly samples. Validate equal
sample counts with different totals, unchanged parent length, stale pages,
missing progress, same-transaction rollback, phase mismatch, and a full
history compaction and unpack round trip.
