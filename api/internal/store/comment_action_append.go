package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"

	"flow/api/internal/domain"
)

const actionField = "commentActions"

type actionAppendPlan struct {
	revision sql.NullString
	split    bool
	inline   []domain.CommentAction
	first    int
}

// The catalog indexes issueId, not commentId. Project just the existence
// bit before taking row locks. The journal advances the collection revision
// even on resolution. Check it under the checkpoint lock before commit.
func (plan *actionAppendPlan) read(ctx context.Context, r *discussionWriteInputs) error {
	a := r.small
	text := a.store.jsonText
	var shape, inline sql.NullString
	var exists int
	query := `SELECT (SELECT revision FROM metadata_catalog_collections WHERE workspace_key=? AND field='commentActions'),` +
		text("data", metadataCollectionsKey+".commentActions") + "," + text("data", actionField) +
		`,CASE WHEN EXISTS(SELECT 1 FROM workspace_metadata_records WHERE workspace_key=? AND field='commentActions' AND ` +
		recordJournalIdentitySQL(a.tx.dialect, text("data", "commentId")) + `=?) THEN 1 ELSE 0 END FROM workspace_states WHERE workspace_key=?`
	if err := a.tx.QueryRowContext(ctx, query, a.workspace, a.workspace, r.write.CommentID, a.workspace).Scan(&plan.revision, &shape, &inline, &exists); err != nil {
		return err
	}
	if exists != 0 {
		return ErrNoMutation
	}
	plan.split = shape.String == "array"
	if inline.Valid && inline.String != "" {
		if err := r.owner.reserve(ctx, uint64(len(inline.String))*8+1024); err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(inline.String), &plan.inline); err != nil {
			return err
		}
	}
	if plan.split && len(plan.inline) > 0 || !plan.split && shape.String != "" {
		return ErrMetadataFieldInline
	}
	for _, action := range plan.inline {
		if action.CommentID == r.write.CommentID {
			return ErrNoMutation
		}
	}
	return nil
}

func (plan *actionAppendPlan) prepare(ctx context.Context, r *discussionWriteInputs, p CommentActionProposal) error {
	a := r.small
	if !plan.split {
		// Only a first split or a legacy inline array needs the root. The
		// metadata stamp check also covers a shape change while waiting here.
		var present int
		if err := a.tx.QueryRowContext(ctx, `SELECT 1 FROM workspace_states WHERE workspace_key=?`+a.lock, a.workspace).Scan(&present); err != nil {
			return err
		}
	}
	for _, action := range p.Proposed {
		if err := r.reserveValue(ctx, action); err != nil {
			return err
		}
		if action.Status != "pending" || action.IssueID != p.IssueID || action.CommentID != p.CommentID || action.TargetUserID != r.data.Viewer.ID {
			return ErrBoundedMetadataCoverage
		}
	}
	if len(plan.inline) > 0 {
		return nil
	}
	ctx = context.WithValue(ctx, metadataAppendKindsKey{}, []string{actionField})
	_, orders, err := a.store.prepareMetadataAppends(ctx, a.tx, a.workspace, domain.Bootstrap{}, domain.Bootstrap{CommentActions: p.Proposed}, MetadataRecordScope{})
	if err != nil {
		return err
	}
	plan.first = orders[metadataRecordKey{actionField, p.Proposed[0].ID}]
	return nil
}

// Include proposed references as well as those already on the issue. The
// workflow owner needs its states even for a workspace-level fallback.
func (r *discussionWriteInputs) proposalReferences(ctx context.Context, p CommentActionProposal) (map[string]bool, error) {
	a, data := r.small, r.data
	users, labels := map[string]bool{}, map[string]bool{}
	states := false
	for _, action := range p.Proposed {
		args := action.Arguments
		states = states || args.StateID != nil
		if args.AssigneeID != nil && *args.AssigneeID != "" {
			users[*args.AssigneeID] = true
		}
		if args.LabelIDs != nil {
			for _, id := range *args.LabelIDs {
				labels[id] = true
			}
		}
	}
	if states && slices.Contains(r.inlineReferences, "states") {
		if err := r.inlineActionValue(ctx, "states", &data.States); err != nil {
			return nil, err
		}
	} else if states {
		owner, _ := domain.WorkflowOwner(data.TeamSettings, data.Issues[0].Team.ID)
		if err := r.recordRows(ctx, "field='states' AND COALESCE("+a.store.jsonText("data", "teamId")+",'') IN ('',?)", []any{owner}, func(_, _ string, raw []byte) error { return appendDiscussionRecord(&data.States, raw) }); err != nil {
			return nil, err
		}
	}
	keys := map[string]map[string]bool{"users": users, "labels": labels}
	if err := r.records(ctx, keys, func(field, _ string, raw []byte) error {
		if field == "labels" {
			return appendDiscussionRecord(&data.Labels, raw)
		}
		return appendDiscussionRecord(&data.Users, raw)
	}); err != nil {
		return nil, err
	}
	former := map[string]bool{}
	for id := range users {
		var found int
		err := a.tx.QueryRowContext(ctx, "SELECT 1 FROM ("+formerMembersQuery+") former WHERE user_id=? LIMIT 1", a.base.workspaceID, a.base.workspaceID, id).Scan(&found)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		former[id] = found != 0
	}
	return former, nil
}

func (plan *actionAppendPlan) persist(ctx context.Context, r *discussionWriteInputs) (*metadataLogicalPublication, error) {
	a, added := r.small, r.data.CommentActions
	tx, ws := a.tx, a.workspace
	if len(added) == 0 {
		return nil, ErrNoMutation
	}
	if err := tx.beginRecordJournal(ctx); err != nil {
		return nil, err
	}
	if len(plan.inline) > 0 {
		next := domain.Bootstrap{Workspace: r.data.Workspace, CommentActions: slices.Concat(plan.inline, added)}
		if err := a.store.writeInlineMetadataFields(ctx, tx, ws, next, []string{actionField}); err != nil {
			return nil, err
		}
	} else {
		if !plan.split {
			if err := ensureOAuthMetadataShape(ctx, tx, ws, actionField, "array", a.lock); err != nil {
				return nil, err
			}
		}
		// Compact the surviving subsequence before sorting by physical key.
		var keys []RecordKey
		orders := map[string]int{}
		actions := map[string]domain.CommentAction{}
		for i, action := range added {
			actions[action.ID] = action
			orders[action.ID] = plan.first + i
			keys = append(keys, RecordKey{Kind: actionField, ID: action.ID})
		}
		slices.SortFunc(keys, compareRecordKeys)
		versions, err := tx.reserveAndLockVersions(ws, keys, keys, true)
		if err != nil {
			return nil, err
		}
		tx.deltaInserts = map[metadataRecordKey]bool{}
		defer func() { tx.deltaInserts = nil }()
		for _, key := range keys {
			if v, ok := versions[key]; ok && !v.deleted {
				return nil, ErrConcurrentWrite
			}
			k := metadataRecordKey{key.Kind, key.ID}
			tx.deltaInserts[k] = true
			raw, err := encodeOwnedMetadataValue(ctx, r.owner, actions[key.ID])
			if err != nil {
				return nil, err
			}
			if err := writeMetadataRecordRow(ctx, tx, ws, k, metadataRecord{data: raw, order: orders[key.ID]}, nil); err != nil {
				return nil, err
			}
		}
	}
	source := a.source
	if source.Stamp() != a.base || source.behind.Load() {
		return nil, nil
	}
	// The fenced suffix is already in collection order. Copy the prefix
	// as stored frames without another search for IDs under row locks.
	patch, release, err := issueBatchSlicePatchNode(ctx, a.store, source, actionField, nil, nil, added)
	if err != nil {
		return nil, err
	}
	defer release()
	candidate, err := source.Transform(ctx, func(name string, node metadataLogicalNode) (metadataAggregateNode, bool, error) {
		if name == actionField {
			return patch, true, nil
		}
		return metadataAggregateStoredNode{node}, false, nil
	})
	if err != nil {
		return nil, err
	}
	pub, err := a.store.prepareMetadataLogicalPublication(ctx, tx, ws, candidate, a.base, true, false)
	if err != nil {
		candidate.Release()
		return nil, err
	}
	pub.expected, pub.strictInstall, pub.capture.recordFenced = source, true, true
	return pub, nil
}

func (plan *actionAppendPlan) fence(ctx context.Context, a *smallRecordAttempt) error {
	if len(plan.inline) > 0 || a.tx.dialect == "sqlite" {
		return nil
	}
	expected := plan.revision.String
	if !plan.revision.Valid {
		// An empty collection can lack a checkpoint. Claim the unique key
		// with our token, then verify that this transaction won the insertion.
		if plan.first != 0 {
			return ErrConcurrentWrite
		}
		if a.tx.journalToken == "" {
			return ErrRecordJournalCoverage
		}
		expected = a.tx.journalToken
		if err := a.tx.claimMySQLCatalogCollection(ctx, catalogCollectionKey{a.workspace, actionField}, 2, expected); err != nil {
			return err
		}
	}
	var revision string
	err := a.tx.QueryRowContext(ctx, `SELECT revision FROM metadata_catalog_collections WHERE workspace_key=? AND field='commentActions'`+a.lock, a.workspace).Scan(&revision)
	if errors.Is(err, sql.ErrNoRows) || err == nil && revision != expected {
		return ErrConcurrentWrite
	}
	return err
}
