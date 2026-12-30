package store

import (
	"context"
	"encoding/json"
	"reflect"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// mutateBoundedLabelDeletion is MutateLabelDeletion for a bounded store: the
// deletion patches the installed source with exactly the records it
// changed in SQL and publishes the committed event to both sinks.
func (s *SQLiteStore) mutateBoundedLabelDeletion(ctx context.Context, workspace, eventType, id string, group bool, mutate func(*domain.Bootstrap) error) error {
	var proof *labelDeletionProof
	prepare := func(ctx context.Context) (cleanup func(), err error) {
		release, err := s.acquireLabelDeletion(ctx, group)
		if err != nil {
			return nil, err
		}
		// Transfer the slot to the attempt only after authorization.
		defer func() {
			if cleanup == nil {
				release()
			}
		}()
		proof, err = s.labelDeletionProof(ctx, workspace)
		if err != nil {
			return nil, labelAuthorizationError(err)
		}
		return release, nil
	}
	return s.preparedSmallRecordAttempts(ctx, workspace, false, s.recordTxOptions(), prepare, nil, func(ctx context.Context, a *smallRecordAttempt) error {
		// Admission can outlive the session and the membership. Recheck both
		// after the queue and keep them stable until the deletion commits.
		if err := proof.lock(ctx, a); err != nil {
			return err
		}
		// The server's own default person without sign-in is no admitted
		// member: nothing to recheck, as before.
		if actor, ok := actorFromContext(ctx); ok && ctx.Value(serverViewerKey{}) != actor.ID {
			if err := a.loadActorRole(ctx, &domain.Bootstrap{}, actor); err != nil {
				return err
			}
		}
		var beforeMetadata func() error
		var holdsMetadata bool
		releaseMetadata := func() {
			if holdsMetadata {
				s.db.labelDeleteMetadata.Release(1)
				holdsMetadata = false
			}
		}
		defer func() {
			if holdsMetadata {
				// On failure, release the SQL locks before the next delete.
				_ = a.tx.Rollback()
				releaseMetadata()
			}
		}()
		if !group && a.tx.dialect != "sqlite" {
			// The label row is already locked. Fence the metadata scan from
			// its own start, after waiting for the preceding label delete.
			beforeMetadata = func() error {
				if err := s.db.labelDeleteMetadata.Acquire(ctx, 1); err != nil {
					return err
				}
				holdsMetadata = true
				stamp, err := readMetadataStamp(ctx, a.tx, a.workspace)
				if err != nil {
					return err
				}
				if stamp.workspaceID != a.base.workspaceID {
					return ErrConcurrentWrite
				}
				if stamp != a.source.Stamp() || a.source.behind.Load() {
					source, err := s.retainMetadataLogicalSource(ctx, a.workspace)
					if err != nil {
						return err
					}
					if source.Stamp().workspaceID != stamp.workspaceID {
						source.Release()
						return ErrConcurrentWrite
					}
					a.owner.source.Release()
					a.owner.source, a.source = source, source
				}
				a.base = stamp
				return nil
			}
		}
		event, changes, job, err := s.labelDeletionWrite(ctx, a.tx, a.workspace, eventType, id, group, mutate, a.owner, beforeMetadata)
		if err != nil {
			return err
		}
		if err := a.owner.reserve(ctx, 4*uint64(len(event.Payload))+256); err != nil {
			return err
		}
		// Hold the epochs in workspace ID order from here through commit.
		if proof != nil {
			for _, v := range proof.versions {
				epoch, err := lockAuthzEpochRow(ctx, a.tx, v.id, authzEpochShared)
				if err != nil {
					return labelAuthorizationError(err)
				}
				if epoch != v.epoch {
					return ErrConcurrentWrite
				}
			}
		}
		if err := insertLabelDeletionEvent(ctx, a.tx, event, a.workspace, a.base.workspaceID, job); err != nil {
			return err
		}
		candidate, err := labelDeletionCandidate(s.withInstalledRecordOrdinals(ctx, a.workspace), a.source, a.base, changes)
		if err != nil {
			return err
		}
		// Once the directory is installed, event numbering and delivery can
		// overlap the next delete's transaction.
		if err := a.commitChecked(ctx, candidate, func() error { return proof.check(ctx, a) }, releaseMetadata); err != nil {
			return err
		}
		s.publishLabelDeletion(ctx, a.workspace, event)
		return nil
	})
}

func (s *SQLiteStore) publishLabelDeletion(ctx context.Context, workspace string, event domain.DomainEvent) {
	s.invalidateHotCache(ctx, workspace, event.Type, event.AggregateID)
	if sink := s.webhook(); sink != nil {
		sink(workspace, event)
	}
	if sink := s.realtime(); sink != nil {
		actor, _ := actorFromContext(ctx)
		sink(workspace, domain.RealtimeEvent{ID: event.ID, Type: event.Type, AggregateID: event.AggregateID, ActorID: actor.ID, ClientID: realtimeClientFromContext(ctx), Payload: event.Payload, CreatedAt: event.CreatedAt})
	}
}

func labelDeletionEvent(eventType, id string, ids []string, base domain.Bootstrap, issueLabels bool) (domain.DomainEvent, error) {
	fields := map[string]any{"labelIds": ids}
	if issueLabels {
		// Authorize realtime removal from issue projections after the
		// directory rows are gone.
		scopes := make(map[string]string, len(ids))
		for _, label := range base.Labels {
			scopes[label.ID] = label.Scope
		}
		scope := scopes[id]
		if len(base.LabelGroups) != 0 {
			scope = base.LabelGroups[0].Scope
		}
		fields["deletedScope"] = scope
		fields["deletedLabelScopes"] = scopes
	}
	payload, err := json.Marshal(fields)
	return domain.DomainEvent{ID: idgen.New("evt_"), Type: eventType, AggregateID: id, Payload: payload, CreatedAt: time.Now().UTC()}, err
}

func insertLabelDeletionEvent(ctx context.Context, tx *sqlTx, event domain.DomainEvent, workspace, workspaceID string, cascade *PostCommitJob) error {
	// Both deletion kinds can update projects. Only a cascade invalidates issues in the journal.
	tx.labelCatalogWorkspace = workspace
	if cascade != nil {
		tx.labelDeletionWorkspace = workspace
		// Stage the cascade after the metadata callbacks. Defer their
		// suggestion prune until the cascade has recorded issue history.
		previous, _ := ctx.Value(postCommitPlanKey{}).(*PostCommitPlan)
		var plan *PostCommitPlan
		ctx, plan = WithPostCommitPlan(ctx, event.Type)
		if previous != nil && previous.event == event.Type {
			for _, job := range previous.jobs {
				if job.Kind == PostCommitPrune && job.Subject == "label" {
					cascade.Subject, cascade.Before = job.Subject, job.Before
					continue
				}
				plan.Add(job)
			}
		}
		// Leave room for other deletes in the same burst to acknowledge.
		cascade.AvailableAt = event.CreatedAt.Add(2 * time.Second)
		plan.Add(*cascade)
	}
	_, err := insertDomainEvent(ctx, tx, domainEventRow{ID: event.ID, Type: event.Type, AggregateID: event.AggregateID,
		Payload: event.Payload, CreatedAt: event.CreatedAt.Format(time.RFC3339Nano), WorkspaceKey: workspace, WorkspaceID: workspaceID})
	return err
}

// A reload fills implicit initiative creators from the viewer, refreshes
// display fields and derives counts. Replacing the normalized record with
// its SQL JSON would erase those values. The locked projection checks that
// only labelIds changed, so an exact base can reuse all the other fields.
// A lagging base still needs the entire changed SQL row and stays uncertified.
func labelDeletionCandidate(ctx context.Context, source *metadataLogicalSource, base copyStamp, changes map[string]map[string]json.RawMessage) (*metadataLogicalSource, error) {
	exact := source.Stamp() == base && !source.behind.Load()
	var patches []metadataLogicalRecordPatch
	var overlays bool
	for _, field := range sortedKeys(changes) {
		for _, key := range sortedKeys(changes[field]) {
			raw := changes[field][key]
			if exact && (field == "projects" || field == "initiatives") {
				// Overlays decode one row at a time outside the patch pages.
				if len(key)+len(raw) > MetadataRecordPageMaxBytes {
					return nil, ErrMetadataPageBudget
				}
				overlays = true
				continue
			}
			if len(raw) == 0 {
				raw = nil
			}
			patches = append(patches, metadataLogicalRecordPatch{key: metadataRecordKey{field, key}, raw: raw})
		}
	}
	// Only the final candidate is published. Each successful page owns its source.
	patched := source
	if err := patched.Retain(); err != nil {
		return nil, err
	}
	err := VisitMetadataBatches(patches, 1, func(batch []metadataLogicalRecordPatch) error {
		next, err := metadataLogicalPatchRecords(ctx, patched, batch)
		if err == nil {
			patched.Release()
			patched = next
		}
		return err
	})
	if err != nil {
		patched.Release()
		return nil, err
	}
	if !overlays {
		return patched, nil
	}
	defer patched.Release()
	result, err := patched.Transform(ctx, func(name string, node metadataLogicalNode) (metadataAggregateNode, bool, error) {
		if (name != "initiatives" && name != "projects") || len(changes[name]) == 0 {
			return metadataAggregateStoredNode{node}, false, nil
		}
		fields, err := labelReferenceFields(ctx, name, node, changes[name])
		if err != nil {
			return nil, false, err
		}
		return portfolioCollection{base: node, fields: fields}, true, nil
	})
	if err != nil {
		return nil, err
	}
	if len(changes["initiatives"]) != 0 {
		// No row was inserted, removed or reordered. Preserve the distinction
		// between an explicit creator and one inherited from the viewer.
		index, _, _ := metadataLogicalField("initiatives")
		if defaults := source.fields[index].initiativeCreatorDefaults(); defaults != nil {
			result.fields[index].rememberInitiativeDefaults(*defaults)
		}
	}
	return result, nil
}

func labelReferenceFields(ctx context.Context, name string, node metadataLogicalNode, changes map[string]json.RawMessage) (map[int]map[string]reflect.Value, error) {
	fields := make(map[int]map[string]reflect.Value, len(changes))
	pending := make(map[string]bool, len(changes))
	ids := sortedKeys(changes)
	for _, key := range ids {
		pending[key] = true
	}
	selected, _ := residentSelectedOrdinals(ctx, name, node, ids)
	err := node.Children(ctx, func(ordinal reflect.Value, row metadataLogicalNode) error {
		i := int(ordinal.Int())
		if len(pending) == 0 || selected != nil && !selected[i] {
			return nil
		}
		id, err := metadataAggregateChild(ctx, metadataAggregateSparse(metadataAggregateStoredNode{row}), "ID")
		if err != nil {
			return err
		}
		for _, key := range ids {
			if !pending[key] {
				continue
			}
			match, err := metadataAggregateStringEqual(ctx, id, key)
			if err != nil {
				return err
			}
			if !match {
				continue
			}
			var next struct {
				ID       string   `json:"id"`
				LabelIDs []string `json:"labelIds"`
			}
			if err := json.Unmarshal(changes[key], &next); err != nil {
				return err
			}
			if next.ID != key || next.LabelIDs == nil {
				return ErrMetadataRecordQuery
			}
			fields[i] = map[string]reflect.Value{"LabelIDs": reflect.ValueOf(next.LabelIDs)}
			delete(pending, key)
			break
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(pending) != 0 {
		// A read-committed scan can include a project or initiative
		// created after the base stamp. Reopen the deletion on its new base.
		return nil, ErrConcurrentWrite
	}
	return fields, nil
}

// A group deletion used to wrap the directory in one iterator per key.
// All of its keys are known before publication. Drop each first occurrence
// in a single pass over the pinned frame, leaving duplicate legacy records
// and the relative order of every remaining record alone.
type labelDirectoryRemoval struct {
	value    metadataLogicalNode
	ids      []string
	ordinals map[int]bool
}

func labelDirectoryRemovals(ctx context.Context, name string, node metadataLogicalNode, changes []metadataLogicalRecordPatch) (labelDirectoryRemoval, bool) {
	ids := make([]string, 0, len(changes))
	unique := make(map[string]bool, len(changes))
	for _, change := range changes {
		key := change.key.key
		if change.raw != nil || len(key) > 191 || unique[key] {
			return labelDirectoryRemoval{}, false
		}
		ids = append(ids, key)
		unique[key] = true
	}
	// This hint is valid only when the exact frame belongs to the resident
	// image. A stale or absent image always falls back to inspecting IDs.
	selected, _ := residentSelectedOrdinals(ctx, name, node, ids)
	return labelDirectoryRemoval{node, ids, selected}, true
}

func (n labelDirectoryRemoval) nodeType() reflect.Type           { return n.value.typ }
func (n labelDirectoryRemoval) logicalBase() metadataLogicalNode { return n.value }
func (n labelDirectoryRemoval) borrowSmallRuns() bool            { return true }
func (n labelDirectoryRemoval) nodeValue(ctx context.Context, limit int) (reflect.Value, error) {
	return metadataAggregateMaterializeChildren(ctx, n, limit)
}

func (n labelDirectoryRemoval) nodeChildren(ctx context.Context, visit func(reflect.Value, metadataAggregateNode) error) error {
	pending := make(map[string]bool, len(n.ids))
	for _, id := range n.ids {
		pending[id] = true
	}
	next := 0
	return n.value.Children(ctx, func(ordinal reflect.Value, row metadataLogicalNode) error {
		child := metadataAggregateStoredNode{row}
		if len(pending) > 0 && (n.ordinals == nil || n.ordinals[int(ordinal.Int())]) {
			id, err := metadataAggregateChild(ctx, metadataAggregateSparse(child), "ID")
			if err != nil {
				return err
			}
			if stored, ok := id.(metadataAggregateStoredNode); ok && !stored.value.generic && stored.value.typ.Kind() == reflect.String {
				// One byte beyond the largest admitted key distinguishes an unrelated
				// legacy ID that merely starts with a requested ID.
				matched := false
				err = stored.value.StringPrefix(ctx, 192, func(raw []byte) error {
					if pending[string(raw)] {
						delete(pending, string(raw))
						matched = true
					}
					return nil
				})
				if err != nil || matched {
					return err
				}
			} else {
				for key := range pending {
					equal, err := metadataAggregateStringEqual(ctx, id, key)
					if err != nil {
						return err
					}
					if equal {
						delete(pending, key)
						return nil
					}
				}
			}
		}
		err := visit(reflect.ValueOf(next), child)
		next++
		return err
	})
}
