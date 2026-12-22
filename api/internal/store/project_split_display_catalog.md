# Project identities on mixed pages

The observable predicate for an assignee is the nested lead ID. For a
validated v2 row we can substitute its scalar lead ID, including absence.
For a catalog row we store only the corresponding ID object. This gives
the same predicate for each member of the ordered input, so induction on
the number of rows scanned gives the same matches, offset, total and next
cursor. The substitution has to precede milestone narrowing and SQL LIMIT.
A counterexample is a page of size one with the matching compact row
before an unrelated legacy row. Restoring the first lead after filtering
can lose that row or make it match an empty-lead filter.

Creator pointer and scalar existence are independent. A pointer-only
creator contributes a lookup ID and no public scalar. A scalar alone
contributes no lookup. The private catalog flag distinguishes ID objects
from old, possibly incomplete embedded identities. Legacy missing users
keep their embedded values. Missing v2 users have no equivalent fallback,
so resolution fails. An erased user must be the workspace pseudonym.

Use the same read transaction for selected rows and their directory. A
rename or erasure can leave project bytes and revision unchanged. Checking
only that revision around two independent reads could combine two states.
The Kubernetes [preimage check](https://github.com/kubernetes/kubernetes/blob/v1.31.0/staging/src/k8s.io/apiserver/pkg/storage/etcd3/store.go#L480-L505)
illustrates why the checked state must cover all dependencies. Here a
single snapshot covers both inputs. The final access check remains live.

Authorize before resolving roles. Group pointers by ID, load the bounded
set once per page and copy into independent destinations. Therefore a
lead and creator referring to the same user can be redacted independently.
Resolving again after projection could restore private fields. Search
only needs the ID and never stores newly resolved displays in its cache.
Physical fingerprints still cover the original parent bytes alone.
