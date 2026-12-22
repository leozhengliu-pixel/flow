# Summary patches on a compact parent

The project record version covers its physical header and all child edits.
The fixed-width serial changes on full replacements. Progress and other
child-only writers also have to update the parent in their transaction.
A compatible deployment is required before enabling these phases.

Keep the existing two transactions. Read the phase and project in the
pinned read, after authorizing the actor. Reject compact data without a
prepared pool, a compact phase or an unambiguous physical key. Use the
unchanged physical bytes for summary offsets. For the callback and the
event, restore the children from the same snapshot. In particular an
omitted progress field cannot be inferred from an array count. Both installed and lagging writers use SQL for the callback preimage.
Re-validate the original phase under the existing shared lock
before applying a compact patch, even when the project version has not
advanced. A phase 3 callback racing entry to 4 must still fail.

The compare is analogous to Kubernetes GuaranteedUpdate. A stable ID is
insufficient across a rewrite. Reuse the already required record version
and generation and the existing bounded retry. Never retry after commit.
A project with zero or a thousand comments needs the same patch SQL and
the same number of bound bytes at equal summary and timestamp lengths.
Callback and event materialization may still scale with project size.
Measure those separately. Test both an installed and a lagging generation,
a missing child, a phase change and SQL postimage bytes.
