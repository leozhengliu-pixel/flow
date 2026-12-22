package store

import (
	"context"
	"reflect"
	"sync/atomic"

	"flow/api/internal/domain"
)

// A proof belongs to exactly one immutable team directory, never to a
// request, credential or principal. The heap slot keeps EventPolicySource
// copyable. A shallow copy cannot inherit the proof's source identity.
type liveTeamSlot struct {
	owner *EventPolicySource
	last  atomic.Pointer[liveTeamProof]
}

type liveTeamProof struct {
	revision int64
	epoch    string
}

// Never cached on the source. Check coverage at the original decision
// point, after work admission on a directory miss.
type liveAccessRead struct {
	tx        *sqlTx
	workspace string
	gaps      int
}

func (p *liveAccessRead) check() error {
	if p.gaps != 0 {
		return ErrRecordJournalCoverage
	}
	return nil
}

// Only called inside ResolveAccess's own live, repeatable read. A source's
// supplied version is not evidence of the SQL contents. Only an earlier
// exact comparison with the independently read SQL directory can certify it.
func (s *SQLiteStore) liveTeamDirectory(ctx context.Context, source *EventPolicySource, workspace string, stamp copyStamp, epoch string, proof *liveAccessRead) (domain.Bootstrap, error) {
	if proof != nil {
		snapshot, ok := ctx.Value(workspaceReadKey{}).(workspaceRead)
		if !ok || snapshot.database != s.db || snapshot.workspace != workspace ||
			snapshot.reader != proof.tx || proof.workspace != workspace || epoch == "" {
			return domain.Bootstrap{}, ErrResourceAccessChanged
		}
	}
	read := func() (domain.Bootstrap, error) {
		if proof != nil {
			return s.readResidentPolicy(ctx, workspace, stamp.workspaceID, proof)
		}
		return s.resourcePolicyRecords(ctx, workspace, stamp.workspaceID)
	}
	if source == nil || source.live == nil || source.live.owner != source || source.store != s || source.workspace != workspace ||
		source.version.WorkspaceID != stamp.workspaceID || stamp.revision < source.version.Metadata ||
		stamp.revision < 0 || epoch == "" || len(epoch) > 128 ||
		!s.BoundedMetadataEnabled() || !s.metadataResidency.requireCoverage ||
		!s.RecordJournalReady() || s.db.appCapture.Load() {
		return read()
	}
	if p := source.live.last.Load(); p != nil && p.revision == stamp.revision && p.epoch == epoch {
		// Coverage can be withdrawn even if neither revision nor epoch moved.
		if proof != nil {
			if err := proof.check(); err != nil {
				return domain.Bootstrap{}, err
			}
		} else if err := s.checkAuthorizationJournal(ctx, s.db, workspace); err != nil {
			return domain.Bootstrap{}, err
		}
		return domain.Bootstrap{Workspace: source.metadata.Workspace, Teams: source.metadata.Teams, TeamSettings: source.metadata.TeamSettings}, nil
	}
	data, err := read()
	if err == nil && data.Workspace == source.metadata.Workspace &&
		reflect.DeepEqual(data.Teams, source.metadata.Teams) &&
		reflect.DeepEqual(data.TeamSettings, source.metadata.TeamSettings) {
		// A concurrent replacement can cause a miss, but cannot certify a
		// different snapshot. Do not publish equivalence through defaults.
		source.live.last.Store(&liveTeamProof{stamp.revision, epoch})
	}
	return data, err
}
