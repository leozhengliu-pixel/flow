package store

import (
	"context"
	"strconv"

	"flow/api/internal/domain"
)

// A request snapshot owns both policy and SQL rows. Other workspaceRead
// values include internal transactions with their own source checks.
func requireUnpinnedWorkspace(ctx context.Context) error {
	if issueRecordSQLSnapshot(ctx) {
		return ErrPeerSnapshotRequired
	}
	return nil
}

// Readers use this instead of the context-free writer borrow. Hold mu.RLock
// through the projection so the installed fields cannot change underneath it.
func (s *SQLiteStore) storedWorkspaceForReadLocked(ctx context.Context, workspace string) (domain.Bootstrap, bool, error) {
	if err := requireUnpinnedWorkspace(ctx); err != nil {
		return domain.Bootstrap{}, false, err
	}
	data, found := s.workspaces[workspace]
	return data, found, nil
}

// PeerWorkspaceState is a SQL authority check, including writes that committed
// before their event was sequenced or their Redis notification was published.
type PeerWorkspaceState struct {
	WorkspaceID         string
	Head                int64
	EventHead           int64
	MetadataRevision    int64
	InstalledRevision   int64 // -1 if unknown
	InstalledPolicyHead int64 // -1 if unknown
	Current             bool
	AuthzEpoch          string
	Pending             bool

	epoch      int64
	split      bool // the fields below were read
	phase      int
	generation string
	unproven   bool // the journal has a gap or records without a number
}

// Check only for a bound reader. The snapshot and its contents remain
// private to their owner and cannot certify a live peer or writer refresh.
func workspaceReadPinned(ctx context.Context) bool {
	_, pinned := ctx.Value(workspaceReadKey{}).(workspaceRead)
	return pinned
}

func (s *SQLiteStore) WorkspacePeerState(ctx context.Context, workspace string) (PeerWorkspaceState, error) {
	return s.workspacePeerState(ctx, workspace, false)
}

// InstalledProjectEventsCover checks an already installed copy before
// suppressing a legacy reload. Even an unsplit workspace must prove that
// no journal repair is pending and that the original generation still holds.
func (s *SQLiteStore) InstalledProjectEventsCover(ctx context.Context, workspace string, last int64) bool {
	if last <= 0 || s.metadataResidency == nil || !s.RecordJournalReady() {
		return false
	}
	state, err := s.workspacePeerState(ctx, workspace, true)
	return err == nil && ctx.Err() == nil && state.Current && !state.Pending && state.EventHead >= last
}

// InstalledWorkspaceCurrent requires a complete journal boundary even
// before compaction. A revision match alone cannot rule out a repair.
func (s *SQLiteStore) InstalledWorkspaceCurrent(ctx context.Context, workspace string) bool {
	if s.metadataResidency == nil || !s.RecordJournalReady() {
		return false
	}
	state, err := s.workspacePeerState(ctx, workspace, true)
	return err == nil && ctx.Err() == nil && state.Current && !state.Pending
}

func (s *SQLiteStore) workspacePeerState(ctx context.Context, workspace string, projectEvents bool) (PeerWorkspaceState, error) {
	var result PeerWorkspaceState
	if workspaceReadPinned(ctx) {
		// This context routes SQL through an older read transaction. Its
		// caller must release it before making a new authorization decision.
		return result, ErrPeerSnapshotRequired
	}
	var stamp copyStamp
	var epoch int64
	// Keep the original one-statement probe for pools without split
	// reads. Armed pools also bind the compact phase and journal evidence
	// to this same observation, including a child-only commit at an
	// otherwise unchanged revision.
	const columns = `SELECT w.workspace_id,(SELECT COALESCE(SUM(r.revision),0) FROM workspace_cache_revisions r WHERE r.workspace_key=w.workspace_key AND r.kind=?),COALESCE(j.head,0),COALESCE(e.head,0),COALESCE(a.epoch,0),EXISTS(SELECT 1 FROM domain_event_sequencing q WHERE q.workspace_id=w.workspace_id)`
	const from = ` FROM workspace_states w LEFT JOIN workspace_record_journal_heads j ON j.workspace_id=w.workspace_id LEFT JOIN workspace_event_seq e ON e.workspace_id=w.workspace_id LEFT JOIN workspace_authz_epochs a ON a.workspace_id=w.workspace_id WHERE w.workspace_key=?`
	var phase, gaps int
	var generation string
	var unsettled bool
	var err error
	armed := s.metadataResidency != nil && s.db.projectSplitReads.Load()
	if !armed && !projectEvents {
		err = s.db.QueryRowContext(ctx, columns+from, cacheKindMetadata, workspace).Scan(&stamp.workspaceID, &stamp.revision, &result.Head, &result.EventHead, &epoch, &result.Pending)
	} else {
		coverage, args := recordJournalCoverageSQL(s.db, workspace)
		query := columns + `,
			COALESCE((SELECT phase FROM project_split_state WHERE workspace_id=` + recordJournalIdentity(s.db, "w.workspace_id") + `),0),
			COALESCE((SELECT generation FROM record_journal_mode WHERE id=1 AND capturing=1 AND enabled=1),''),
			(` + coverage + `),
			(j.head IS NULL OR j.pruned<0 OR j.pruned>j.head
			 OR EXISTS(SELECT 1 FROM record_journal WHERE workspace_id=` + recordJournalIdentity(s.db, "w.workspace_id") + ` AND seq IS NULL)
			 OR EXISTS(SELECT 1 FROM record_journal_event_pending WHERE workspace_id=` + recordJournalIdentity(s.db, "w.workspace_id") + `))` + from
		args = append(append([]any{cacheKindMetadata}, args...), workspace)
		err = s.db.QueryRowContext(ctx, query, args...).Scan(&stamp.workspaceID, &stamp.revision, &result.Head, &result.EventHead, &epoch, &result.Pending, &phase, &generation, &gaps, &unsettled)
	}
	if err != nil {
		return result, err
	}
	result.WorkspaceID = stamp.workspaceID
	result.AuthzEpoch = strconv.FormatInt(epoch, 10)
	result.epoch, result.split = epoch, armed || projectEvents
	result.phase, result.generation, result.unproven = phase, generation, unsettled || gaps != 0
	result.MetadataRevision, result.InstalledRevision, result.InstalledPolicyHead = stamp.revision, -1, -1
	copy, ok := s.copyRevisionOf(workspace)
	if ok && copy.workspaceID == stamp.workspaceID {
		result.InstalledRevision = copy.revision
	}
	result.Current = ok && copy.workspaceID == stamp.workspaceID && copy.revision == stamp.revision
	if s.metadataResidency != nil {
		policy, head, known := s.residentStamp(workspace)
		if known && policy.workspaceID == stamp.workspaceID {
			result.InstalledRevision, result.InstalledPolicyHead = policy.revision, head
		}
		result.Current = known && policy == stamp
		if !result.Current {
			// HOT bounded writers can install an exact logical generation
			// without rebuilding the resident policy projection. The
			// logical source is still the installed metadata that bounded
			// readers use, so its exact stamp is sufficient for freshness.
			s.metadataResidency.mu.Lock()
			source := s.metadataResidency.logical[workspace]
			if source != nil && !source.behind.Load() {
				logical := source.Stamp()
				if logical.workspaceID == stamp.workspaceID {
					result.InstalledRevision = max(result.InstalledRevision, logical.revision)
				}
				result.Current = logical == stamp
			}
			s.metadataResidency.mu.Unlock()
		}
	}
	if (armed || projectEvents) && result.Current {
		r := s.metadataResidency
		r.mu.Lock()
		source := r.logical[workspace]
		var boundary *coldPublishState
		if source != nil {
			boundary = source.projectBoundary.Load()
			// Before compaction the original field directory carries
			// the install's journal evidence, without a compact index.
			if projectEvents && phase < projectSplitCompact && boundary == nil {
				boundary = source.fenceState.Load()
			}
		}
		if projectEvents || phase >= projectSplitCompact || boundary != nil {
			result.Current = !unsettled && gaps == 0 && generation != "" && boundary != nil &&
				boundary.projectPhase == phase && boundary.stamp == stamp && boundary.workspace == workspace &&
				boundary.generation == generation && boundary.journal != nil && boundary.journal.head == result.Head &&
				(!projectEvents || boundary.settledProjectJournal(result.Head)) &&
				boundary.journal.epoch == epoch && !source.behind.Load() && source.Stamp() == stamp
		}
		r.mu.Unlock()
	}
	return result, nil
}
