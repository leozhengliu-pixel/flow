# Finding linked rows for issue deletion

This plan covers the eleven collections in `issueDeleteRows`. Trash is the
destination. Issue parents, children, relations and inbox records already
have separate lookups. The deletion callback decides which links to remove
and what to save for restore.

## Candidate rows

| Collection | Lookup | What the callback needs |
| --- | --- | --- |
| asks | Catalog `issueId` | Full ask for trash |
| customerRequests | Catalog `issueId`, including archived rows | ID and issue ID |
| documents | Catalog `issueId` | ID and issue ID |
| drafts | Catalog `resourceId` | Full draft for the resource check and trash |
| favorites | Catalog `resourceId` | Full favorite, including resource type |
| issueSlas | Catalog `issueId` | Full agreement for trash |
| issueSuggestions | Catalog `issueId` | Full suggestion owned by the issue |
| projectTemplates | SQL membership in `issueIds` | ID and ordered issue IDs |
| releases | SQL membership in `issueIds` | ID and ordered issue IDs |
| slaEvents | Catalog `issueId` | Full event for trash |
| subscriptions | Catalog `resourceId` | Full subscription, including resource type |

Use `issueRowInputs.related` for scalar links. The index on
`metadata_catalog_relations` covers workspace, field, relation, value hash
and record key. Require journal coverage, an array, a complete catalog and
zero omissions. Recheck exact values on each candidate. The customer filter
index excludes archived requests. Suggestions match only their owning issue.

For a split collection with incomplete catalog data, use the helper's
`jsonText` predicate on `workspace_metadata_records`. For arrays, use one
query per collection with the dialect's `searchJSONArrayMember` semantics
and a bound set of family IDs. These queries can scan the collection in SQL.
Count those rows separately from visits to the installed image.

## Preparing and validating the selection

1. Before taking the coordinator or writer locks, open a consistent read
   snapshot. Record the workspace identity, generation, metadata revision,
   coverage and settled journal head. Use the parent index to find potential
   descendants within the existing family limit. Select candidate links once
   for that set. Retain keys and source positions under the request budget.
   The candidate set confers no access.
2. Resolve positions against the same immutable image. SQL collection order
   can have gaps. An installed ID index can supply positions when complete.
   For inline fields or an unavailable index, collect positions in one
   cancellable pass before locking. Preserve duplicate occurrences and order.
   A row naming several family members appears once per source position.
3. Keep the coordinator for writers that can add a link without taking an
   issue lock. Read the current role, credential, policy and family again in
   the transaction. Use only the editable branches selected by `loadRecords`.
   Lock the root when needed, then sorted metadata, issues, permissions,
   content, versions and the authorization epoch in the existing order.
4. Adapt the bounded numbered and pending journal reads in
   `projectCreateOrder.changed`. Include the head and prune floor in the same
   statement. Recheck changed keys in the eleven fields, including new links,
   removals and order changes. Verify the interval again before commit.
   Restart preparation on a new family member, a changed lock set, an
   unverified position, a gap, an invalidation or a changed generation.
   Use the existing retry limit. None of these fields has a collection
   version in `fenceableFields`.
5. Use the same positions for the lock probe and the callback. Project
   callback values from the refreshed display image. Keep the existing
   deletion order, trash, restore, inbox, event and webhook code.

Compare each collection against the original traversal in
`TestIssueLifecycleOutcomes`, including a link to a child, a shared array
row, an unrelated row and a concurrent edit. Count discovery passes, rows,
ordered lock keys and refusals. The target for an unchanged snapshot is
one selection before locking and zero collection walks for discovery under
the locks. Measure image rebuilding separately.
