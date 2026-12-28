package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"slices"
	"sync/atomic"
	"time"

	"flow/api/internal/domain"
)

// Keep values from the preflight, never the request's mutable ID pointers.
// All other shapes (templates, parent, assignee, etc.) keep their own writer.
type issueCreateProjectTarget struct {
	title, project, state string
}

func projectIssueCreate(input domain.IssueCreateInput) (issueCreateProjectTarget, bool) {
	if input.TeamID == "" || input.Title == "" || input.ProjectID == nil || *input.ProjectID == "" ||
		input.StateID == nil || *input.StateID == "" || !reflect.DeepEqual(input, domain.IssueCreateInput{
		Title: input.Title, TeamID: input.TeamID, ProjectID: input.ProjectID, StateID: input.StateID,
	}) {
		return issueCreateProjectTarget{}, false
	}
	return issueCreateProjectTarget{input.Title, *input.ProjectID, *input.StateID}, true
}

func (b issueCreateSession) matches(input domain.IssueCreateInput) bool {
	if input.TeamID != b.team {
		return false
	}
	if b.target.project == "" {
		return simpleIssueCreate(input)
	}
	target, ok := projectIssueCreate(input)
	return ok && target == b.target
}

// The caller has a complete team directory, selected project and workflow
// from the exact transaction base, plus live SQL memberships. The project
// may be shared with a different team the actor can also read.
func (b issueCreateSession) verifyProject(data *domain.Bootstrap, scope bootstrapTeamScope) error {
	policy := resourceAccessPolicy{teams: scope}
	// visitProjectIDs preserves duplicates. A visible duplicate cannot
	// authorize another row bearing the same ID.
	if len(data.Projects) != 1 || data.Projects[0].ID != b.target.project || !policy.projectVisible(data.Projects[0]) {
		return ErrAuthForbidden
	}
	// Match workflowStateTeam: use shared states only if the workflow's
	// owner has no team-specific states. The input selector preserves both
	// the inheritance chain and the appropriate fallback.
	owner, ok := domain.WorkflowOwner(data.TeamSettings, b.team)
	if ok {
		if !slices.ContainsFunc(data.States, func(s domain.WorkflowState) bool { return s.TeamID == owner }) {
			owner = ""
		}
		for _, state := range data.States {
			if state.ID == b.target.state && state.TeamID == owner {
				return nil
			}
		}
	}
	return invalidValue("invalid input: unknown state")
}

// Project visibility and team membership advance the workspace authorization
// epoch. Workflow ownership and states can change without advancing it. Sample
// their counters *before* the metadata stamp, then lock and compare at commit.
// A change on either side of the stamp invalidates the attempt.
func (b issueCreateSession) workflowVersions(ctx context.Context) (map[string]int64, error) {
	versions, err := b.readWorkflowVersions(ctx, b.store.db, "")
	if err != nil || len(versions) == 2 {
		return versions, err
	}
	// Old workspaces may lack a counter. A reservation in the issue
	// transaction would itself hold a field lock while acquiring the
	// epoch. Finish this idempotent repair before starting that transaction.
	if err := b.seedWorkflowVersions(ctx, versions); err != nil {
		return nil, err
	}
	versions, err = b.readWorkflowVersions(ctx, b.store.db, "")
	if err == nil && len(versions) != 2 {
		return nil, ErrConcurrentWrite
	}
	return versions, err
}

func (b issueCreateSession) seedWorkflowVersions(ctx context.Context, versions map[string]int64) error {
	// This independent counter repair commits no part of the issue.
	// Keep the request's admission and deadline but give it a private mark.
	ctx = context.WithValue(ctx, toolWriteOutcomeKey{}, new(atomic.Bool))
	tx, err := b.store.db.BeginTx(ctx, b.store.recordTxOptions())
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var expires string
	err = tx.QueryRowContext(ctx, `SELECT s.expires_at FROM workspace_states w
		JOIN workspace_memberships m ON m.workspace_id=w.workspace_id AND m.status='active'
		JOIN auth_users u ON u.id=m.user_id AND u.active=1 AND u.deleted_at IS NULL
		JOIN auth_sessions s ON s.user_id=u.id
		WHERE w.workspace_key=? AND w.workspace_id=? AND u.id=? AND s.token_hash=?`+issueCreateIdentityLock(tx),
		b.workspace, b.workspaceID, b.actor, tokenHash(b.session.token)).Scan(&expires)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrAuthForbidden
	}
	if err != nil {
		return workflowLockError(tx, err)
	}
	if expiry, err := time.Parse(time.RFC3339Nano, expires); err != nil || !expiry.After(time.Now()) {
		return ErrAuthForbidden
	}
	for _, field := range []string{"states", "teamSettings"} {
		if _, found := versions[field]; !found {
			if _, err := tx.ExecContext(ctx, "INSERT INTO metadata_field_versions(workspace_key,field,version) VALUES(?,?,0) ON CONFLICT(workspace_key,field) DO NOTHING", b.workspace, field); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

func (b issueCreateSession) readWorkflowVersions(ctx context.Context, reader metadataReader, lock string) (map[string]int64, error) {
	order := "field"
	if tx, ok := reader.(*sqlTx); ok {
		order = rowLockOrder(tx.dialect, order)
	}
	rows, err := reader.QueryContext(ctx, `SELECT field,version FROM metadata_field_versions
		WHERE workspace_key=? AND field IN ('states','teamSettings') ORDER BY `+order+lock, b.workspace)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	versions := make(map[string]int64, 2)
	for rows.Next() {
		var field string
		var version int64
		if err := rows.Scan(&field, &version); err != nil {
			return nil, err
		}
		versions[field] = version
	}
	return versions, rows.Err()
}

// Full rollover checks existing targets exclusively and owns the periods it appends.
// A replacement can flush many batches. Each transaction attempt starts with an empty set.
func lockReplacedIssueCycle(ctx context.Context, tx *sqlTx, workspace string, before, after *string, checked map[string]bool, owner *ResourceRead) error {
	if id := optionalString(after); tx.dialect != "sqlite" && id != "" && id != optionalString(before) && !checked[id] &&
		!slices.ContainsFunc(tx.rolloverAdded, func(c domain.Cycle) bool { return c.ID == id }) {
		if owner != nil {
			if err := owner.reserve(ctx, uint64(len(id))+128); err != nil {
				return err
			}
		}
		if err := lockWorkflowTarget(ctx, tx, workspace, "cycles", id); err != nil {
			return err
		}
		checked[id] = true
	}
	return nil
}

// Explicit targets were checked before the callback. Use NOWAIT for
// automatic assignments because the issue rows can already be locked.
func lockCallbackCycles(ctx context.Context, tx *sqlTx, workspace string, explicit *string, before map[string]domain.Issue, after []domain.Issue) error {
	if tx.dialect == "sqlite" {
		return nil
	}
	held := map[string]bool{optionalString(explicit): true}
	for i := range after {
		id := optionalString(after[i].CycleID)
		if id == "" || held[id] || id == optionalString(before[after[i].ID].CycleID) {
			continue
		}
		if err := lockWorkflowTarget(ctx, tx, workspace, "cycles", id); err != nil {
			return err
		}
		held[id] = true
	}
	return nil
}

// Check the selected state or cycle without waiting on a writer that may
// itself need our authorization epoch.
func lockWorkflowTarget(ctx context.Context, tx *sqlTx, workspace, field, id string) error {
	lock := fenceLock(tx, tx.rolloverAdded != nil)
	if lock != "" {
		lock += " NOWAIT"
	}
	var raw []byte
	var key string
	err := tx.QueryRowContext(ctx, "SELECT record_key,data FROM workspace_metadata_records WHERE workspace_key=? AND field='"+field+"' AND record_key=?"+lock, workspace, id).Scan(&key, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		if inline, err := metadataFieldStoredInline(ctx, tx, tx.dialect, workspace, field); err != nil || inline {
			return err
		}
		if field == "cycles" {
			return &metadataConflictError{keys: []metadataRecordKey{{field, id}}}
		}
		return errFieldVersionConflict
	}
	if err != nil {
		return workflowLockError(tx, err)
	}
	var actual struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &actual); err != nil {
		return err
	}
	if key != id || id == "" || actual.ID != id {
		return errFieldVersionConflict
	}
	return nil
}

func workflowLockError(tx *sqlTx, err error) error {
	if tx.dialect != "sqlite" && !tx.commitStarted {
		switch DatabaseErrorCode(err) {
		case "mysql_3572", "postgres_55P03":
			return ErrConcurrentWrite
		}
	}
	return err
}

// A settings trigger can already own the field counter and be waiting
// for our authorization epoch. Never wait on either counter here.
func (b issueCreateSession) lockWorkflow(ctx context.Context, tx *sqlTx, expected map[string]int64) error {
	if err := lockWorkflowTarget(ctx, tx, b.workspace, "states", b.target.state); err != nil {
		return err
	}
	lock := fenceLock(tx, false)
	if lock != "" {
		lock += " NOWAIT"
	}
	actual, err := b.readWorkflowVersions(ctx, tx, lock)
	if err != nil {
		return workflowLockError(tx, err)
	}
	if len(actual) != 2 || !maps.Equal(actual, expected) {
		return errFieldVersionConflict
	}
	return nil
}

// Split projects only need the shape probe. For inline progress,
// take both identity locks before taking the workspace root.
func (b issueCreateSession) lockInlineProject(ctx context.Context, tx *sqlTx) error {
	var split bool
	err := tx.QueryRowContext(ctx, "SELECT "+journalNoInlineArraySQL(tx.dialect, "data", "projects")+" FROM workspace_states WHERE workspace_key=?", b.workspace).Scan(&split)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrAuthForbidden
	}
	if err != nil || split {
		return err
	}
	var id string
	err = tx.QueryRowContext(ctx, "SELECT id FROM auth_users WHERE id=? FOR SHARE", b.actor).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrAuthForbidden
	}
	if err != nil {
		return err
	}
	if err := lockDocumentEditorSession(ctx, tx, b.session.token, b.actor); errors.Is(err, ErrAuthExpired) {
		return ErrAuthForbidden
	} else if err != nil {
		return err
	}
	return b.store.lockIssueMetadataTargets(ctx, tx, b.workspace, nil)
}
