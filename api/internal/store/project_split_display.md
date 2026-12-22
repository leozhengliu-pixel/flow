# Project display references in compact parents

## What this check proves

Only the private phase 3 to 4 scan exercises this codec. The current v1
parent encoder, readers, deployment API and other phases stay unchanged.
No v2 parent is written. A mismatch blocks that scan and leaves the old
record readable. It never triggers a repair or chooses the viewer.

For the same project spool P and the same workspace directory snapshot D,
keep the following inputs.

* A lead pointer is present exactly when its ID is present.
* Creator presence and the stored creator ID have four possible combinations.
  If both exist their IDs must agree. If only the pointer exists the ID is
  for lookup only. An ID alone does not create a pointer.
* Each present pointer must be reconstructible from the matching workspace
  user. Compare the entire original role JSON against the encoded directory
  object before accepting the transformation. Object order and escaping
  can differ. Extra keys, duplicate keys, stale displays, absent users,
  noncanonical empty references and unpaired surrogates fail this check.
  Ordinary project fields including bot attribution are left untouched.

The two presence bits are the high bits of the v2 marker's progress byte.
The remaining six bits, counters, null flags and serial have their v1
meanings. The spelling stays 47 bytes long. Decoding splits the presence
bits before validating the original marker. For each of the four cases the
original scalar and pointer presence are recovered by construction. Equality
of each referenced user in D with its original JSON finishes the proof.
A workspace-erased user must resolve to the same pseudonym. A deleted
account elsewhere, missing member or empty ID must never cause a global
account lookup. The scan also rejects old personally identifying data
beside an already erased directory entry.

The old parent spans remain in the original immutable spool and only the
two referenced IDs are queried. Inline users follow the existing last
occurrence rule. The same read transaction covers both records, and the
scan does not return a reusable proof. A rename from Alice to Carol can
leave the parent version and all lengths unchanged. A future writer must
revalidate directory and project versions under the commit fence, even
after a rename back to Alice. The scan alone cannot protect later writes.

## Upstream comparison

The Kubernetes [typed conversion](https://github.com/kubernetes/apimachinery/blob/v0.34.0/pkg/runtime/converter.go#L486-L554)
and [reverse conversion](https://github.com/kubernetes/apimachinery/blob/v0.34.0/pkg/runtime/converter.go#L759-L810)
match known fields. A typed round trip cannot establish that an unknown
member survives. Here the proof compares the original role JSON directly.
The [revision check on update](https://github.com/kubernetes/kubernetes/blob/v1.31.0/staging/src/k8s.io/apiserver/pkg/storage/etcd3/store.go#L480-L505)
is useful for rechecking a preimage. A single project revision does not
cover either the directory or a concurrent erasure.

## Before enabling writes

1. Teach all readers to accept both versions before any replica can write
   v2. Split the shared header copier into physical and logical projections.
   Keep physical spans for summary, association, archive, progress, and
   scrub patches. Count the actual v2 header including encoded IDs against
   both batch and allocation bounds. Preserve the bits on serial updates.
2. Resolve the typed references in the same snapshot for cold recovery,
   incremental replay, detail, resource events, document rebase, and
   previous values. Fill directory and catalog predicates before filtering,
   support both project assignee paths in search, and resolve page users
   before selected-team and application redaction. Keep independent owned
   role copies. Do not alias the directory or expand redacted output.
3. Ensure membership changes, departures and erasures preserve workspace
   references. Fence user directory changes through commit and installation.
   Show how stale historical references can be migrated without changing
   event payloads, privacy or missing-user behavior before relaxing the
   check. Confirm both catalog and raw pages on mixed-version datasets,
   measure rename fanout and run the complete deployment scan again.
