package store

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"time"

	"flow/api/internal/domain"
)

type issueMetadataFieldPlan struct {
	name   string
	inline bool
}

func (s *SQLiteStore) admitIssueMetadataRows(ctx context.Context, tx *sqlTx, workspace, field string, ids []string, inputs *issueHotInputs, orders map[RecordKey]int) error {
	lock := ""
	if s.dialect != "sqlite" {
		lock = " FOR UPDATE"
	}
	length := "OCTET_LENGTH(data)"
	if s.dialect == "sqlite" {
		length = "LENGTH(CAST(data AS BLOB))"
	}
	clause, args := bindList("record_key", ids)
	rows, err := tx.QueryContext(ctx, `SELECT record_key,collection_order,`+length+` FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND `+clause+` ORDER BY `+rowLockOrder(tx.dialect, "record_key")+lock, append([]any{workspace, field}, args...)...)
	if err != nil {
		return err
	}
	for rows.Next() {
		var key string
		var order int
		var size int64
		if err := rows.Scan(&key, &order, &size); err != nil {
			rows.Close()
			return err
		}
		if size < 0 || uint64(size) > (uint64(metadataWorkBytes())-2048)/8 {
			rows.Close()
			return ErrMetadataWorkBudget
		}
		if err := inputs.reserve(ctx, uint64(size)*8+2048); err != nil {
			rows.Close()
			return err
		}
		orders[RecordKey{field, key}] = order
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	stored, err := lockMetadataRecords(ctx, tx, workspace, field, ids)
	if err != nil {
		return err
	}
	for key, raw := range stored {
		var record struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(raw, &record); err != nil {
			return err
		}
		if record.ID != key {
			return fmt.Errorf("%w: %s requires native ordinal/physical-key rebinding", ErrBoundedMetadataCoverage, field)
		}
	}
	return nil
}

func (s *SQLiteStore) issueMetadataWebhookNeeded(ctx context.Context, workspace string) (bool, error) {
	ctx, release, err := s.tryAdmitAdditionalMetadataWork(ctx, 64<<10)
	if err != nil {
		return false, err
	}
	defer release()
	source, err := s.retainMetadataLogicalSource(metadataLogicalUnpinnedContext(ctx), workspace)
	if err != nil {
		return false, err
	}
	defer source.Release()
	return s.logicalWebhookNeeded(ctx, source, workspace)
}

func (s *SQLiteStore) planIssueMetadataFields(ctx context.Context, tx *sqlTx, workspace string, keys []RecordKey) ([]issueMetadataFieldPlan, error) {
	ctx, release, err := s.tryAdmitAdditionalMetadataWork(ctx, 2<<20)
	if err != nil {
		return nil, err
	}
	defer release()
	var names []string
	for _, key := range keys {
		if !slices.Contains(names, key.Kind) {
			names = append(names, key.Kind)
		}
	}
	slices.Sort(names)
	read, err := s.metadataCollectionsInSnapshot(ctx, tx, workspace, true, summaryRootLimit, names...)
	if err != nil {
		return nil, err
	}
	defer read.Close()
	if err := read.scanRoot(nil); err != nil {
		return nil, err
	}
	var plans []issueMetadataFieldPlan
	for _, name := range names {
		field := read.collections[name]
		switch field.manifest {
		case "":
			plans = append(plans, issueMetadataFieldPlan{name: name, inline: true})
		case "array":
			// A nonempty inline prefix combined with canonical append rows
			// needs the complete mixed-shape field writer.
			hasInline := false
			err := read.scanRoot(func(found string, part metadataCollectionRange, null bool) error {
				if found != name || null {
					return nil
				}
				return read.scanner(part).array(func(metadataCollectionRange) error {
					hasInline = true
					return nil
				}, 0)
			})
			if err != nil {
				return nil, err
			}
			if hasInline {
				return nil, fmt.Errorf("%w: mixed inline/canonical %s", ErrBoundedMetadataCoverage, name)
			}
			plans = append(plans, issueMetadataFieldPlan{name: name})
		default:
			return nil, fmt.Errorf("%w: unsupported %s shape", ErrBoundedMetadataCoverage, name)
		}
	}
	return plans, nil
}

// Native selected inputs remain owned and writeMu stays held through commit.
// Callback metadata edits are discarded except the two derived document scope
// fields. The single legacy rebase runs before progress and either persistence
// branch receives that modified base.
func (s *SQLiteStore) persistSelectedIssueMetadata(ctx context.Context, tx *sqlTx, workspace string, selected domain.Bootstrap, before, after []domain.Issue, documents []domain.Document, inputs *issueHotInputs) (*metadataLogicalPublication, error) {
	next := selected
	scoped := false
	if documents != nil {
		next.Documents, scoped = documentScopes(selected.Documents, documents)
	}
	projects, err := inputs.progressProjects(ctx, before, after, selected.TeamSettings, nil)
	if err != nil {
		return nil, err
	}
	// A split project is reconciled from committed issue rows. The
	// document scope still changes synchronously with the issue.
	queued, err := s.deferIssueProgress(ctx, tx, workspace, projects, before, after)
	if err != nil {
		return nil, err
	}
	if queued {
		projects = nil
	}
	if !scoped && len(projects) == 0 {
		return nil, nil
	}
	selected.Projects = nil
	if len(projects) != 0 {
		if err := inputs.source.Retain(); err != nil {
			return nil, err
		}
		histories := &issueHotInputs{store: s, source: inputs.source}
		defer histories.close()
		keys, err := histories.keys(ctx, projects...)
		if err != nil {
			return nil, err
		}
		if err := histories.selectSliceByID(ctx, "projects", keys); err != nil {
			return nil, err
		}
		selected.Projects = histories.data.Projects
	}
	nativeBefore, base := selected, selected
	keys := make([]RecordKey, 0, len(projects)+len(next.Documents))
	for _, id := range projects {
		keys = append(keys, RecordKey{Kind: "projects", ID: id})
	}
	if scoped {
		for index, document := range next.Documents {
			key := RecordKey{Kind: "documents", ID: document.ID}
			if !reflect.DeepEqual(document, base.Documents[index]) && !slices.Contains(keys, key) {
				keys = append(keys, key)
			}
		}
	}
	plans, err := s.planIssueMetadataFields(ctx, tx, workspace, keys)
	if err != nil {
		return nil, err
	}
	baseStamp, err := readMetadataStamp(ctx, tx, workspace)
	if err != nil {
		return nil, err
	}
	work := &issueProgressWork{inputs: inputs}
	ctx = context.WithValue(ctx, issueProgressWorkKey{}, work)
	// The admission pages lock the physical rows through persistence.
	// Only an exact key match supplies an order for the rebased change.
	orders := make(map[RecordKey]int)
	var splitKeys []RecordKey
	inline := false
	for _, plan := range plans {
		var ids []string
		for _, key := range keys {
			if key.Kind == plan.name {
				ids = append(ids, key.ID)
				if !plan.inline {
					splitKeys = append(splitKeys, key)
				}
			}
		}
		inline = inline || plan.inline
		slices.Sort(ids)
		// The legacy rebase reads canonical rows even for an inline field.
		// Reserve a peer-enlarged preimage before the driver copies it.
		for start := 0; start < len(ids); start += 500 {
			if err := s.admitIssueMetadataRows(ctx, tx, workspace, plan.name, ids[start:min(start+500, len(ids))], inputs, orders); err != nil {
				return nil, err
			}
		}
	}
	next.Projects = slices.Clone(base.Projects)
	if err := s.rebaseIssueMetadata(ctx, tx, workspace, &base, &next, before, after); err != nil {
		return nil, err
	}
	rebased := !reflect.DeepEqual(nativeBefore.Projects, base.Projects) || !reflect.DeepEqual(nativeBefore.Documents, base.Documents)
	if _, err := refreshIssueProjectProgress(ctx, tx, workspace, &next, before, after, time.Now().UTC()); err != nil {
		return nil, err
	}
	changes, err := selectedIssueMetadataChanges(base, next, splitKeys)
	if err != nil {
		return nil, err
	}
	for i, change := range changes {
		changes[i].order, changes[i].orderKnown = orders[RecordKey{change.field, change.key}]
	}
	// rebaseIssueMetadata already locked and merged these rows. Repeating
	// rebase here would apply first-occurrence removal twice to inline data.
	if err := writeMetadataRecordUpserts(ctx, tx, workspace, changes); err != nil {
		return nil, err
	}
	exact := inputs.source.Stamp().revision >= 0 && inputs.source.Stamp() == baseStamp
	if !inline && !rebased {
		return s.prepareMetadataLogicalDeltaPublication(ctx, tx, workspace, inputs.source,
			nativeBefore, next, MetadataRecordScope{Write: keys}, changes, nil, baseStamp, exact, false)
	}
	candidate, err := selectedIssueMetadataPostimage(ctx, inputs.source, nativeBefore, next, keys)
	if err != nil {
		return nil, err
	}
	defer func() {
		if candidate != nil {
			candidate.Release()
		}
	}()
	if inline {
		rebasedBefore, err := selectedIssueMetadataPostimage(ctx, inputs.source, nativeBefore, base, keys)
		if err != nil {
			return nil, err
		}
		defer rebasedBefore.Release()
		for _, plan := range plans {
			if !plan.inline {
				continue
			}
			index, _, _ := metadataLogicalField(plan.name)
			adjusted, err := s.persistMetadataLogicalInlinePostimage(ctx, tx, workspace, plan.name,
				candidate, rebasedBefore.fields[index], candidate.fields[index])
			if err != nil {
				if adjusted != nil {
					adjusted.Release()
				}
				return nil, err
			}
			candidate.Release()
			candidate = adjusted
		}
	}
	publication, err := s.prepareMetadataLogicalPublication(ctx, tx, workspace, candidate, baseStamp, exact, false)
	if err == nil {
		candidate = nil
	}
	return publication, err
}

// Split project progress goes to the outbox. Inline progress and attached
// documents can still be written by the issue transaction itself.
func (s *SQLiteStore) lockIssueMetadataTargets(ctx context.Context, tx *sqlTx, workspace string, moving []string) error {
	if tx.dialect == "sqlite" {
		return nil
	}
	return lockRows(ctx, tx, "SELECT workspace_id"+issueMetadataTargetLock(tx.dialect, len(moving) > 0), workspace)
}

func issueMetadataTargetLock(dialect string, moving bool) string {
	inline := "NOT (" + journalNoInlineArraySQL(dialect, "data", "projects") + ")"
	if moving {
		inline += " OR NOT (" + journalNoInlineDocumentsSQL(dialect, "data") + ")"
	}
	// Read the shape without locking. Only a nonempty inline collection
	// supplies a key to the locking lookup. In particular, MySQL can lock
	// a unique key before evaluating a condition on its JSON payload.
	key := "(SELECT workspace_key FROM workspace_states WHERE workspace_key=? AND (" + inline + ") LIMIT 1)"
	return " FROM workspace_states WHERE workspace_key=" + key + " FOR UPDATE"
}

// Leave unknown IDs to the callback, including creation-key replays.
func (s *SQLiteStore) issueReferenceInstalled(ctx context.Context, workspace string, key RecordKey) (bool, error) {
	if !s.BoundedMetadataEnabled() {
		s.mu.RLock()
		data, _, err := s.storedWorkspaceForReadLocked(ctx, workspace)
		s.mu.RUnlock()
		field, _ := metadataFieldByName(key.Kind)
		_, present := newMetadataCollection(field, reflect.ValueOf(data).Field(field.index)).record(key.ID)
		return present, err
	}
	source, err := s.retainMetadataLogicalSource(metadataLogicalUnpinnedContext(ctx), workspace)
	if err != nil {
		return false, err
	}
	read := &ResourceRead{store: s, source: source}
	defer read.Close()
	found := false
	err = read.visitNativeID(ctx, key.Kind, key.ID, func(int, metadataLogicalNode) error {
		found = true
		return ErrMetadataIterationDone
	})
	return found, err
}

func (s *SQLiteStore) issueReferenceLocks(workspace string, cycle, project, state *string) func(context.Context, *sqlTx, []string, bool) error {
	return s.planIssueReferences(workspace, cycle, project, state, nil, nil, nil)
}

func (s *SQLiteStore) planIssueReferences(workspace string, cycle, project, state *string, labels *[]string, create map[RecordKey]bool, documents *[]RecordKey) func(context.Context, *sqlTx, []string, bool) error {
	return func(ctx context.Context, tx *sqlTx, moving []string, root bool) error {
		if tx.dialect == "sqlite" {
			return nil
		}
		if root || len(moving) > 0 || optionalString(project) != "" {
			if err := s.lockIssueMetadataTargets(ctx, tx, workspace, moving); err != nil {
				return err
			}
		}
		var stale []metadataRecordKey
		for _, key := range []RecordKey{{"cycles", optionalString(cycle)}, {"projects", optionalString(project)}, {"states", optionalString(state)}} {
			if key.Kind == "projects" {
				if err := s.lockIssueDocuments(ctx, tx, workspace, moving, documents); err != nil {
					return err
				}
				// Explicit labels follow documents and precede projects. The
				// index writer still checks newly added references for tombstones.
				if labels != nil {
					keys := make([]RecordKey, 0, len(*labels))
					for _, id := range *labels {
						ref := RecordKey{"labels", id}
						if issueKeyUsable(ref) {
							keys = append(keys, ref)
						}
					}
					if _, err := lockReferencedRecords(ctx, tx, workspace, keys); err != nil {
						return err
					}
				}
			}
			if len(create) > 0 && (key.Kind == "projects" || key.Kind == "states") {
				// Without a project between them, take labels and states together.
				var keys []RecordKey
				for ref := range create {
					beforeProject := ref.Kind == "labels" || optionalString(project) == ""
					if beforeProject == (key.Kind == "projects") && issueKeyUsable(ref) {
						keys = append(keys, ref)
					}
				}
				if key.Kind == "projects" && key.ID != "" {
					// Keep the existing label lock ahead of the project.
					present, err := lockRecordRows(ctx, tx, workspace, keys, false)
					if err != nil {
						return err
					}
					maps.Copy(create, present)
				} else if err := lockCreateReferences(ctx, tx, workspace, keys, create); err != nil {
					return err
				}
			}
			if !issueKeyUsable(key) {
				continue
			}
			// Synchronous progress needs the project for update from the start.
			update := key.Kind == "projects" && (!s.BoundedMetadataEnabled() || !s.RecordJournalReady())
			present, err := lockRecordRows(ctx, tx, workspace, []RecordKey{key}, update)
			if err != nil {
				return err
			}
			if present[key] && key.Kind == "projects" {
				tx.issueProjectTarget = key.ID
			}
			if present[key] {
				continue
			}
			inline, err := metadataFieldStoredInline(ctx, tx, tx.dialect, workspace, key.Kind)
			if err != nil {
				return err
			}
			if !inline {
				if known, err := s.issueReferenceInstalled(ctx, workspace, key); err != nil {
					return err
				} else if known {
					stale = append(stale, metadataRecordKey{key.Kind, key.ID})
				}
			}
		}
		if len(stale) > 0 {
			return &metadataConflictError{keys: stale}
		}
		return nil
	}
}

func (s *SQLiteStore) lockIssueDocuments(ctx context.Context, tx *sqlTx, workspace string, moving []string, planned *[]RecordKey) error {
	if len(moving) == 0 {
		return nil
	}
	rows := issueRowInputs{issueHotInputs: issueHotInputs{store: s}, tx: tx, workspace: workspace}
	documents, err := rows.related(ctx, "documents", "issueId", moving)
	if err != nil {
		return err
	}
	if planned != nil {
		*planned = documents
	}
	_, err = lockRecordRows(ctx, tx, workspace, documents, true)
	return err
}

// The issue lock now holds attachment membership steady. A changed set
// needs a new lock pass, starting with the documents again.
func (s *SQLiteStore) checkIssueDocuments(ctx context.Context, tx *sqlTx, workspace string, moving []string, planned []RecordKey) error {
	rows := issueRowInputs{issueHotInputs: issueHotInputs{store: s}, tx: tx, workspace: workspace}
	current, err := rows.related(ctx, "documents", "issueId", moving)
	if err != nil {
		return err
	}
	slices.SortFunc(planned, compareRecordKeys)
	slices.SortFunc(current, compareRecordKeys)
	if !slices.Equal(slices.Compact(planned), slices.Compact(current)) {
		return ErrConcurrentWrite
	}
	return nil
}
