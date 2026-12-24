package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"time"
	"unsafe"

	"flow/api/internal/domain"
)

const teamPurgeMaxWork = 64 << 20

// Use the archive time so changing scheduler leaders cannot extend the wait.
const teamPurgePriorityAfter = 5 * time.Minute

// ExpiredTeamPolicyRead owns the ordered due IDs and their work allowance.
// Context carries the selection into sequential processing. Each deletion
// admits its own pages, initially outside the interactive reserve.
type ExpiredTeamPolicyRead struct {
	ctx     context.Context
	ids     []string
	release func()
	once    sync.Once
}

func (r *ExpiredTeamPolicyRead) IDs() []string            { return r.ids }
func (r *ExpiredTeamPolicyRead) Context() context.Context { return r.ctx }
func (r *ExpiredTeamPolicyRead) Close() {
	if r != nil {
		r.once.Do(r.release)
	}
}

// BeginExpiredTeamPolicyRead snapshots IDs and archive times passing the legacy restore
// window predicate. Resident Team array order and exact Go workspace lookup
// semantics are retained; no SQL source or team settings enter this selection.
func (s *SQLiteStore) BeginExpiredTeamPolicyRead(ctx context.Context, workspace string, now time.Time, window time.Duration) (*ExpiredTeamPolicyRead, bool, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		s.mu.RLock()
		if workspace == "" {
			workspace = s.lastWorkspaceKey
		}
		_, found := s.workspaces[workspace]
		cost, _, overdue, err := teamPurgeCost(ctx, s.workspaces[workspace].Teams, now, window)
		s.mu.RUnlock()
		if !found {
			return nil, false, nil
		}
		if err != nil {
			return nil, true, err
		}
		selection := context.WithValue(ctx, teamPurgeKey{}, teamPurgeSelection{priority: overdue})
		var admitted context.Context
		var release func()
		parent, nested := ctx.Value(metadataWorkLeaseKey{}).(*metadataWorkLease)
		if nested && s.metadataResidency != nil && parent.budget == s.metadataResidency.work {
			// The owned result can outlive the incoming lease.
			admitted, release, err = s.tryAdmitAdditionalMetadataWork(selection, cost)
		} else {
			admitted, release, err = s.admitMetadataWork(selection, cost)
		}
		if err != nil {
			return nil, true, err
		}
		s.mu.RLock()
		source, found := s.workspaces[workspace]
		current, currentCount, _, err := teamPurgeCost(admitted, source.Teams, now, window)
		if !found || err != nil || current > cost {
			s.mu.RUnlock()
			release()
			if !found || err != nil {
				return nil, found, err
			}
			continue
		}
		ids := make([]string, 0, currentCount)
		archived := make(map[string]time.Time, currentCount)
		for _, team := range source.Teams {
			if team.ArchivedAt != nil && !now.Before(team.ArchivedAt.Add(window)) {
				id := strings.Clone(team.ID)
				ids = append(ids, id)
				archived[id] = *team.ArchivedAt
			}
		}
		s.mu.RUnlock()
		if err := admitted.Err(); err != nil {
			release()
			return nil, true, err
		}
		admitted = context.WithValue(admitted, teamPurgeKey{}, teamPurgeSelection{archived: archived, cutoff: now.Add(-window)})
		return &ExpiredTeamPolicyRead{ctx: admitted, ids: ids, release: release}, true, nil
	}
}

func teamPurgeCost(ctx context.Context, teams []domain.Team, now time.Time, window time.Duration) (int, int, bool, error) {
	overdue := false
	cost := int64(2<<20) + int64(unsafe.Sizeof(ExpiredTeamPolicyRead{}))
	count := 0
	for _, team := range teams {
		if err := ctx.Err(); err != nil {
			return 0, 0, false, err
		}
		if team.ArchivedAt == nil || now.Before(team.ArchivedAt.Add(window)) {
			continue
		}
		overdue = overdue || now.Sub(team.ArchivedAt.Add(window)) >= teamPurgePriorityAfter
		count++
		cost += int64(len(team.ID)) + int64(unsafe.Sizeof("")) + 128
		if cost > teamPurgeMaxWork {
			return 0, 0, false, ErrMetadataWorkBudget
		}
	}
	return int(cost), count, overdue, nil
}

type teamPurgeKey struct{}
type teamPurgeSelection struct {
	priority bool // Admission of the selection itself. Deletions age independently.
	archived map[string]time.Time
	cutoff   time.Time
}

var ErrTeamArchiveChanged = errors.New("team archive selection changed")

// WithExpiredTeam records the same selection for a single legacy team.
func WithExpiredTeam(ctx context.Context, id string, archived, cutoff time.Time) context.Context {
	return context.WithValue(ctx, teamPurgeKey{}, teamPurgeSelection{archived: map[string]time.Time{id: archived}, cutoff: cutoff})
}

// The root and split metadata rows are held through deletion. SQLite
// rejects a write if another writer has overtaken this snapshot.
func (s *SQLiteStore) checkTeamPurge(ctx context.Context, tx *sqlTx, workspace, id string, inline bool) error {
	selection, ok := ctx.Value(teamPurgeKey{}).(teamPurgeSelection)
	if !ok {
		return nil
	}
	expected, found := selection.archived[id]
	if !found || expected.After(selection.cutoff) {
		return ErrTeamArchiveChanged
	}
	keys, args := bindBootstrapRecordKeys("record_key", []string{id}, tx.dialect == "sqlite")
	from := " FROM workspace_metadata_records WHERE workspace_key=? AND field='teams' AND " + keys
	args = append([]any{workspace}, args...)
	if inline {
		from, args = s.inlineAuthorizationRecords(workspace, "teams", id)
	}
	var raw sql.NullString
	err := tx.QueryRowContext(ctx, "SELECT "+s.jsonText("data", "archivedAt")+from, args...).Scan(&raw)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	current, err := time.Parse(time.RFC3339Nano, raw.String)
	if err != nil || !current.Equal(expected) {
		return ErrTeamArchiveChanged
	}
	return nil
}
