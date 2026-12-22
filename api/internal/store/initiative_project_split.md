# Reciprocal initiative links on split projects

The SQL patch changes a single top-level member of existing projects. As in
[Kubernetes GuaranteedUpdate](https://github.com/kubernetes/kubernetes/blob/v1.31.0/staging/src/k8s.io/apiserver/pkg/storage/etcd3/store.go#L480-L505),
the validated version must still identify the value used to prepare the edit.
Here a version alone can survive a phase change, and a workspace revision
alone can survive a backfill checkpoint.

* Let B be the exact project source and G the journal generation used to
  compute the old and new links. The stable workspace ID and generation
  must match. Hold the shared phase lock through commit. A compactor
  already holding the exclusive phase makes this attempt fail immediately.
  A later compactor cannot advance while the link write is in flight.
* In phases 4 and 5 require an armed reader and a verified B from recovery
  or incremental validation for this phase. Compare live parent versions
  under the ordered parent and version locks. A competing archive, same-size
  edit or compaction changes the version. Verify the settled journal boundary
  again under those locks. Every deployed child writer must update its parent
  and share the phase. A writer that committed earlier is covered by the
  checks, and one arriving later needs the same parent lock.
* Detect the marker at the root, never by substring. In the mixed phase
  an embedded row is legal only ahead of the locked checkpoint. Without
  the phase row a compact parent must never be treated as a legacy project.
  The existing SQL shape check proves that the original member occurs
  exactly once. Replacing that member preserves the header serial, all
  child counts, every child row and all unrelated parent bytes. Ambiguous
  shapes and stale versions use the ordinary merge with its own checks.
* Publication happens in a new transaction. A version increase of two
  can mean either overlapping capture modes or a link edit followed by
  a peer archiving that project. Reusing the old object in the latter case
  would lose the archive and derive incorrect label counts. Keep the exact
  one-step test for the receipt. On a mismatch the ordinary publication
  path examines current SQL state. Compact publication separately verifies
  the child journal and expands the changed project.

The fast path reads one additional shared phase per transaction and one
settled-boundary check for compact workspaces. Its data transfer is still
bounded by the changed keys and arrays, independently of the comment count.
This does not bound callback, search, catalog or publication work.
