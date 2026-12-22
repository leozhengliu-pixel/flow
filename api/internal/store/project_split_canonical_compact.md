# Compact canonical writes

The existing change trigger compares bytes, order and key. Replacing one
milestone with a different name can keep all three equal, so a parent
containing only child counts is insufficient. The parent version and
catalog would stay stale. An unordered delivery notification cannot repair
this omission.

Keep the original phase share lock and parent update lock through commit.
As in Kubernetes GuaranteedUpdate, validate the observed state against the
current storage version before publishing. Here the compare is inside the
same SQL transaction, with no independent retry. A locking read can see a
newer row than the consistent read on MySQL. Compare the live version under
the lock against the version in the snapshot used for the children. A
mismatch or an absent live version aborts. For new keys, plain INSERT
arbitrates first creation. No other phase is allowed to use an old
embedded-only entry point after the transition.

Each full replacement of a compact parent increments its fixed-width,
unsigned 64-bit serial. A new or converted parent starts at zero. Encode
this in the internal marker, which has not been released. Refuse wrap.
The serial distinguishes adjacent writes and is not the lifetime version.
The journal's record version remains authoritative across delete/recreate.
Rollback restores both the prior serial and the children. This requires
all child writers to hold the parent fence and advance it with each edit.
A serial without that invariant cannot enable incremental reuse.

Use the actual locked preimage, including its child rows, for mentions and
deletion. The logical replacement stays complete for downstream consumers.
Validate child JSON against the canonical types before discarding embedded
fields. Unknown fields, duplicate keys, altered numbers and partial
projections must not be lost. A failed attempt invalidates its transaction.
The full writer pays for child decoding and validation, and can advance
the version on a redundant full replacement. Point edits must keep using
their own patch path. Check a rename with unchanged counts, deletion,
missing state, overflow, rollback and constant physical size. Keep the
phase closed pending the independent point writer and deployment checks.
