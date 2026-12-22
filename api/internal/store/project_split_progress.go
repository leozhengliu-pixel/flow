package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"reflect"

	"flow/api/internal/domain"
)

const projectProgressKind = "project_progress"

// A legacy MySQL primary key can fold distinct resource IDs such as A
// and a. Use a lowercase, project-specific singleton ID in every dialect.
// The raw project still participates in exact SQL and payload checks.
func projectProgressRowID(project string) string {
	sum := sha256.Sum256([]byte(project))
	return hex.EncodeToString(sum[:])
}

var errProjectSplitProgress = errors.New("invalid project progress row")

// Content keys include the project. Even 191 escaped bytes fit the journal.
func projectSplitProgressKey(project string) RecordKey {
	pair, _ := json.Marshal([2]string{project, projectProgressRowID(project)})
	return RecordKey{Kind: projectProgressKind, ID: string(pair)}
}

// Unlike the parent JSON, the canonical row distinguishes null from [] and
// stores a false compact flag explicitly. It contains no pagination cursor.
type projectSplitProgressRow struct {
	ID                     string                               `json:"id"`
	ProjectID              string                               `json:"projectId"`
	IssueCountHistory      []domain.ProjectProgressHistoryPoint `json:"issueCountHistory"`
	ScopeHistory           []domain.ProjectProgressHistoryPoint `json:"scopeHistory"`
	CompletedScopeHistory  []domain.ProjectProgressHistoryPoint `json:"completedScopeHistory"`
	InProgressScopeHistory []domain.ProjectProgressHistoryPoint `json:"inProgressScopeHistory"`
	ProgressHistory        []domain.ProjectProgressHistoryPoint `json:"progressHistory"`
	Compact                bool                                 `json:"_flowProgressCompact"`
}

func projectSplitProgressImage(p *domain.Project) projectSplitProgressRow {
	return projectSplitProgressRow{
		ID: projectProgressRowID(p.ID), ProjectID: p.ID,
		IssueCountHistory: p.IssueCountHistory, ScopeHistory: p.ScopeHistory,
		CompletedScopeHistory: p.CompletedScopeHistory, InProgressScopeHistory: p.InProgressScopeHistory,
		ProgressHistory: p.ProgressHistory, Compact: p.ProgressHistoryCompact,
	}
}

func projectSplitProgressFilter(tx *sqlTx, workspace, project string) (string, []any) {
	return projectChildRowFilter(tx.dialect, workspace, projectProgressKind, project, []string{projectProgressRowID(project)})
}

// All index columns not used by progress must be their canonical empty value.
// Length comparisons avoid MySQL treating trailing spaces as equal to "".
func projectSplitProgressColumns(dialect string) string {
	// SQLite LENGTH(TEXT) stops at the first NUL. Use the same byte check
	// for preflight, verification and the serving window.
	columns := "record_version=1"
	for _, column := range []string{"created_at", "owner_id", "parent_id", "status", "next_attempt_at"} {
		columns += " AND " + metadataByteLength(dialect, column) + "=0"
	}
	return columns
}

// Use the caller's read snapshot and allowance. Missing is distinct from
// a project that has been backfilled and has no history.
func (s *SQLiteStore) readProjectSplitProgress(ctx context.Context, tx *sqlTx, owner *ResourceRead, workspace, project string) (*domain.Project, error) {
	return s.readProjectProgressRow(ctx, tx, owner, workspace, project, false)
}

// singleton requires one fixed snapshot through both statements. Do not
// use it for a locking compare or to verify an independent parent image.
func (s *SQLiteStore) readProjectProgressRow(ctx context.Context, tx *sqlTx, owner *ResourceRead, workspace, project string, singleton bool) (*domain.Project, error) {
	if tx.database != s.db || owner == nil || owner.store != s || !validProjectChildID(workspace) || !validProjectChildID(project) {
		return nil, errProjectSplitProgress
	}
	where, args := projectSplitProgressFilter(tx, workspace, project)
	from := " FROM workspace_content_records WHERE " + where
	sizeExpr := metadataByteLength(tx.dialect, "data")
	var size uint64
	var valid int
	columns, probe := projectSplitProgressColumns(tx.dialect), args
	if singleton {
		// The point predicate proves the expected ID. Count the entire
		// resource prefix as well so that a second, different ID fails.
		all, keys := projectChildRowFilter(tx.dialect, workspace, projectProgressKind, project, nil)
		columns += " AND (SELECT COUNT(*) FROM (SELECT 1 FROM workspace_content_records WHERE " + all + " LIMIT 2) AS progress_rows)=1"
		probe = append(keys, args...)
		if tx.dialect == "sqlite" {
			// Binding the old equality probe as []byte rejected TEXT payloads
			// even when SQLite returned the same bytes to the Go decoder.
			columns += " AND typeof(data)='blob'"
		}
	}
	if err := tx.QueryRowContext(ctx, "SELECT "+sizeExpr+",CASE WHEN "+columns+" THEN 1 ELSE 0 END"+from, probe...).Scan(&size, &valid); err != nil {
		return nil, err
	}
	if valid != 1 || size == 0 {
		return nil, errProjectSplitProgress
	}
	scratch := &ResourceRead{store: s}
	defer scratch.Close()
	if err := scratch.reserve(ctx, size*2+4096); err != nil {
		return nil, err
	}
	var raw []byte
	if err := tx.QueryRowContext(ctx, "SELECT data"+from+" AND "+sizeExpr+"=? AND "+projectSplitProgressColumns(tx.dialect), append(args, int64(size))...).Scan(&raw); err != nil {
		return nil, err
	}
	if uint64(len(raw)) != size {
		return nil, errProjectSplitProgress
	}
	return decodeProjectProgressRow(ctx, owner, scratch, project, raw)
}

func decodeProjectProgressRow(ctx context.Context, owner, scratch *ResourceRead, project string, raw []byte) (*domain.Project, error) {
	cost, err := resourceWindowTypedJSONWork(ctx, raw, reflect.TypeFor[projectSplitProgressRow]())
	if err != nil {
		return nil, err
	}
	if err := owner.reserve(ctx, cost+4096); err != nil {
		return nil, err
	}
	var row projectSplitProgressRow
	if err := json.Unmarshal(raw, &row); err != nil {
		return nil, err
	}
	if row.ID != projectProgressRowID(project) || row.ProjectID != project {
		return nil, errProjectSplitProgress
	}
	// Reject partial, duplicate and unknown fields before exposing a result.
	encoded, err := encodeOwnedMetadataValue(ctx, scratch, row)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(raw, encoded) {
		return nil, errProjectSplitProgress
	}
	return &domain.Project{
		ID: project, IssueCountHistory: row.IssueCountHistory, ScopeHistory: row.ScopeHistory,
		CompletedScopeHistory: row.CompletedScopeHistory, InProgressScopeHistory: row.InProgressScopeHistory,
		ProgressHistory: row.ProgressHistory, ProgressHistoryCompact: row.Compact,
	}, nil
}

// Compare the locked before image on the server, without transferring or
// decoding potentially stale data. For verification use the read snapshot.
func (s *SQLiteStore) matchProjectSplitProgress(ctx context.Context, tx *sqlTx, workspace string, expected *domain.Project, lock bool) error {
	owner := &ResourceRead{store: s}
	defer owner.Close()
	raw, err := encodeOwnedMetadataValue(ctx, owner, projectSplitProgressImage(expected))
	if err != nil {
		return err
	}
	if err := owner.reserve(ctx, uint64(len(raw))*2+4096); err != nil {
		return err
	}
	where, args := projectSplitProgressFilter(tx, workspace, expected.ID)
	query := "SELECT CASE WHEN data=? AND " + projectSplitProgressColumns(tx.dialect) + " THEN 1 ELSE 0 END FROM workspace_content_records WHERE " + where
	if lock && tx.dialect != "sqlite" {
		query += " FOR UPDATE"
	}
	var matches int
	if err := tx.QueryRowContext(ctx, query, append([]any{raw}, args...)...).Scan(&matches); err != nil {
		return err
	}
	if matches != 1 {
		return errProjectSplitProgress
	}
	return nil
}

func (s *SQLiteStore) verifyProjectSplitProgress(ctx context.Context, tx *sqlTx, workspace string, expected *domain.Project) error {
	if tx.database != s.db || !validProjectChildID(workspace) || expected == nil || !validProjectChildID(expected.ID) {
		return errProjectSplitProgress
	}
	if err := s.matchProjectSplitProgress(ctx, tx, workspace, expected, false); err != nil {
		return err
	}
	// The unique key proves there is one expected row. Exclude an extra
	// physical row under a different child ID as well.
	where, args := projectChildRowFilter(tx.dialect, workspace, projectProgressKind, expected.ID, nil)
	var count int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM (SELECT 1 FROM workspace_content_records WHERE "+where+" LIMIT 2) AS progress_rows", args...).Scan(&count); err != nil {
		return err
	}
	if count != 1 {
		return errProjectSplitProgress
	}
	return nil
}

// The caller owns the project, phase and authorization fences. Pass complete
// progress from the locked parent before and after its write, never an omitted
// projection. An older embedded-only project may still lack its mirror.
func (s *SQLiteStore) writeProjectSplitProgress(ctx context.Context, tx *sqlTx, workspace string, before, after *domain.Project) error {
	_, err := s.persistProjectSplitProgress(ctx, tx, workspace, before, after, false)
	return err
}

// Called under the same parent lock as ordinary dual writes. Existing rows
// must agree with the parent; an obsolete mirror cannot certify a read flip.
func (s *SQLiteStore) backfillProjectSplitProgress(ctx context.Context, tx *sqlTx, workspace string, expected *domain.Project) (bool, error) {
	return s.persistProjectSplitProgress(ctx, tx, workspace, expected, expected, true)
}

// Value is always serialized. Equal floating-point zeros with opposite
// signs have distinct JSON encodings. The other floats omit zero.
func sameSplitHistory(a, b []domain.ProjectProgressHistoryPoint) bool {
	if (a == nil) != (b == nil) || len(a) != len(b) {
		return false
	}
	if len(a) == 0 || &a[0] == &b[0] {
		return true
	}
	for i := range a {
		if a[i] != b[i] || math.Float64bits(a[i].Value) != math.Float64bits(b[i].Value) {
			return false
		}
	}
	return true
}

func sameSplitProgress(a, b *domain.Project) bool {
	return a.ProgressHistoryCompact == b.ProgressHistoryCompact &&
		sameSplitHistory(a.IssueCountHistory, b.IssueCountHistory) &&
		sameSplitHistory(a.ScopeHistory, b.ScopeHistory) &&
		sameSplitHistory(a.CompletedScopeHistory, b.CompletedScopeHistory) &&
		sameSplitHistory(a.InProgressScopeHistory, b.InProgressScopeHistory) &&
		sameSplitHistory(a.ProgressHistory, b.ProgressHistory)
}

func (s *SQLiteStore) persistProjectSplitProgress(ctx context.Context, tx *sqlTx, workspace string, before, after *domain.Project, backfill bool) (inserted bool, err error) {
	if tx.writeErr != nil {
		return false, tx.writeErr
	}
	defer func() {
		if err != nil {
			tx.failProjectSplit(err)
		}
	}()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	p := after
	if p == nil {
		p = before
	}
	if tx.database != s.db || !validProjectChildID(workspace) || p == nil || !validProjectChildID(p.ID) || before != nil && before.ID != p.ID {
		return false, errProjectSplitProgress
	}
	if !backfill && before != nil && after != nil && sameSplitProgress(before, after) {
		return false, nil
	}
	missing := before == nil
	if before != nil {
		err := s.matchProjectSplitProgress(ctx, tx, workspace, before, true)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			missing = true
		case errors.Is(err, errProjectSplitProgress):
			return false, errors.Join(ErrConcurrentWrite, err)
		case err != nil || backfill:
			return false, err
		}
	}
	w := projectChildWriter{store: s, tx: tx, workspace: workspace, project: p.ID}
	if after == nil {
		if missing {
			return false, nil
		}
		return false, w.remove(ctx, projectProgressKind, []string{projectProgressRowID(p.ID)})
	}
	if !missing {
		// The row matched under FOR UPDATE, including exact MySQL key bytes.
		return false, w.upsert(ctx, projectProgressKind, []int{0}, func(int) any { return projectSplitProgressImage(after) })
	}
	// No locked row. Never let an upsert overwrite a concurrent insert or
	// an adjacent ID under a legacy case-insensitive unique index.
	owner := &ResourceRead{store: s}
	defer owner.Close()
	raw, err := encodeOwnedMetadataValue(ctx, owner, projectSplitProgressImage(after))
	if err != nil {
		return false, err
	}
	if err := owner.reserve(ctx, 4*uint64(len(raw))+4096); err != nil {
		return false, err
	}
	row := contentRecordRow{workspace: workspace, kind: projectProgressKind, resource: after.ID, id: projectProgressRowID(after.ID), raw: raw}
	if _, err := tx.ExecContext(ctx, contentRecordUpsertPrefix+contentRecordTuple, row.args()...); err != nil {
		return false, tx.projectSplitInsertError(err)
	}
	return true, nil
}
