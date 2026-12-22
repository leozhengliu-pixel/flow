package store

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"time"

	"flow/api/internal/domain"
)

// errTeamCreateLayout leaves a creation to the writer that holds the
// workspace: a written field is stored inline and has no versions to compare.
var errTeamCreateLayout = errors.New("team creation requires the workspace writer")

// teamCreateReadFields are the callback's inputs outside development.
var teamCreateReadFields = []string{"workspace", "viewer", "teams", "teamSettings", "cycleSettings", "states", "teamMembers"}

// teamCreateFence binds a creation to the snapshot its inputs came from.
// Its transaction checks only what the callback used, so commits of other
// servers neither delay nor refuse it unless they changed one of those.
type teamCreateFence struct {
	attempt *smallRecordAttempt
	exact   bool
	actor   domain.Bootstrap
	// memberships are the ones the callback got (teamCreateInputs). It decides
	// on the actor's when checkMemberships is set.
	memberships      []domain.TeamMember
	checkMemberships bool
	generation       string
	root             int64
	fields           coldPublishState
	cycleKeys        []RecordKey
	cycles           map[RecordKey]lockedRecordVersion
}

// tryCreateTeam runs write on one snapshot without the workspace lock.
func (s *SQLiteStore) tryCreateTeam(ctx context.Context, workspace string, request TeamCreateWrite, write func(context.Context, *metadataLogicalSource, *teamCreateInputs, map[string]bool, *teamCreateFence) error) (bool, error) {
	if request.Development || !s.metadataResidency.requireCoverage || !s.RecordJournalReady() || s.writeMu.shared != nil {
		return false, nil
	}
	if actor, ok := actorFromContext(ctx); !ok || actor.ID == "" {
		return false, nil
	}
	if credential, ok := ctx.Value(projectResourceCredentialKey{}).(projectResourceCredential); ok && (&resourceAccessPolicy{key: &credential.key}).selected() {
		return false, nil
	}
	err := s.smallRecordAttempts(trackMetadataWorkDemand(ctx), workspace, false, metadataReadOptions(s.dialect), func(ctx context.Context, a *smallRecordAttempt) error {
		f, inputs, complete, err := a.prepareTeamCreate(ctx, request)
		if err != nil {
			return err
		}
		defer inputs.close()
		// Hold no snapshot during the callback.
		if err := a.tx.Rollback(); err != nil {
			return err
		}
		return write(ctx, a.source, inputs, complete, f)
	})
	if errors.Is(err, errTeamCreateLayout) || errors.Is(err, ErrRecordJournalCoverage) || errors.Is(err, ErrBoundedMetadataCoverage) {
		return false, nil
	}
	return true, err
}

func (a *smallRecordAttempt) teamCreateReader(ctx context.Context) context.Context {
	return context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: a.store.db, workspace: a.workspace, reader: a.tx})
}

func (a *smallRecordAttempt) prepareTeamCreate(ctx context.Context, request TeamCreateWrite) (_ *teamCreateFence, inputs *teamCreateInputs, complete map[string]bool, err error) {
	if a.source.Stamp().workspaceID != a.base.workspaceID {
		return nil, nil, nil, ErrResourceAccessChanged
	}
	defer func() {
		if err != nil && inputs != nil {
			inputs.close()
		}
	}()
	inline, err := a.store.inlineMetadataFields(ctx, a.tx, a.workspace, teamCreateWrittenFields...)
	if err != nil {
		return nil, nil, nil, err
	}
	if len(inline) > 0 {
		return nil, nil, nil, errTeamCreateLayout
	}
	f := &teamCreateFence{attempt: a, exact: a.source.Stamp() == a.base && !a.source.behind.Load(), cycles: map[RecordKey]lockedRecordVersion{}}
	f.fields.stamp = a.base
	if err = (&projectResourceFence{}).authorize(ctx, a, &f.actor); err != nil {
		return nil, nil, nil, err
	}
	// Below a parent team, a member needs a role in that hierarchy.
	f.checkMemberships = !isWorkspaceAdminRole(f.actor.ViewerRole) && slices.ContainsFunc(request.SourceTeamIDs, func(id string) bool { return id != "" })
	if f.generation, f.root, err = a.journalRoot(ctx); err != nil {
		return nil, nil, nil, err
	}
	if err = f.fields.readFieldVersions(ctx, a.tx, a.workspace); err != nil {
		return nil, nil, nil, err
	}
	source := a.source
	if !f.exact {
		// This server can be behind and stay behind: read the inputs, not
		// the workspace, and leave its installed image to the peer refresh.
		read := &ResourceRead{store: a.store}
		defer read.Close()
		parser := context.WithValue(ctx, authorizationSnapshotKey{}, authorizationSnapshotScope{})
		if err = read.recoverDirectorySourceAlone(parser, a.tx, a.workspace, a.base, teamCreateReadFields, true); err != nil {
			return nil, nil, nil, err
		}
		source = read.source
	}
	inputs, complete, err = a.store.loadTeamCreateInputs(a.teamCreateReader(ctx), a.tx, source, a.workspace, request)
	if err != nil {
		return nil, nil, nil, err
	}
	f.memberships = inputs.memberships
	// An empty list is compared whole when the callback's copy is written.
	f.checkMemberships = f.checkMemberships && !inputs.teamMembersEmpty
	// Settings that appear after the snapshot count as well.
	for _, id := range request.SourceTeamIDs {
		if id != "" {
			f.cycleKeys = append(f.cycleKeys, RecordKey{Kind: "cycleSettings", ID: id})
		}
	}
	if len(f.cycleKeys) > 0 {
		where, args := recordFencePredicate(a.workspace, f.cycleKeys, a.tx.dialect == "sqlite")
		if f.cycles, err = a.recordVersionsAt(ctx, where, args); err != nil {
			return nil, nil, nil, err
		}
	}
	return f, inputs, complete, nil
}

func (a *smallRecordAttempt) recordVersionsAt(ctx context.Context, where string, args []any) (map[RecordKey]lockedRecordVersion, error) {
	rows, err := a.tx.QueryContext(ctx, "SELECT field,record_key,version,deleted FROM record_versions WHERE "+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	versions := map[RecordKey]lockedRecordVersion{}
	for rows.Next() {
		var key RecordKey
		var version int64
		var deleted int
		if err := rows.Scan(&key.Kind, &key.ID, &version, &deleted); err != nil {
			return nil, err
		}
		versions[key] = lockedRecordVersion{version, deleted != 0}
	}
	return versions, rows.Err()
}

func (a *smallRecordAttempt) journalRoot(ctx context.Context) (generation string, root int64, err error) {
	err = a.tx.QueryRowContext(ctx, `SELECT m.generation,v.version FROM record_journal_mode m CROSS JOIN record_versions v
		WHERE m.id=1 AND m.enabled=1 AND m.capturing=1 AND v.workspace_key=? AND v.field='@core'
		AND v.record_key='root' AND v.deleted=0`, a.workspace).Scan(&generation, &root)
	if errors.Is(err, sql.ErrNoRows) || err == nil && generation == "" {
		err = ErrRecordJournalCoverage
	}
	return generation, root, err
}

// begin opens the write transaction and checks the snapshot in it: the root,
// records and fields it was read from, then the authorization epoch, which the
// new team moves and which is therefore held exclusively. Every change of a
// session, role, membership or grant moves the epoch too: one that committed
// before is visible to the reads that follow, a later one waits for this commit.
//
// This protection depends on that: the reads of the credential, the role and
// the team memberships below take no locks. If one of those changes stops
// moving the workspace's epoch, begin has to lock its rows instead, before the
// workspace's.
func (f *teamCreateFence) begin(ctx context.Context, written []string, rootWritten bool) (*sqlTx, error) {
	a := f.attempt
	tx, err := a.store.db.BeginTx(ctx, a.store.recordTxOptions())
	if err != nil {
		return nil, err
	}
	a.tx = tx
	err = tx.measureWriteLock(ctx, func() error {
		if tx.dialect != "postgres" {
			if err := tx.beginRecordJournal(ctx); err != nil {
				return err
			}
		}
		var generation string
		err := tx.QueryRowContext(ctx, `SELECT generation FROM record_journal_mode WHERE id=1 AND enabled=1 AND capturing=1`+a.shareLock).Scan(&generation)
		if errors.Is(err, sql.ErrNoRows) || err == nil && generation != f.generation {
			return ErrRecordJournalCoverage
		}
		if err != nil {
			return err
		}
		if rootWritten {
			// Only the member list replaces a part of the root.
			var id string
			if err := tx.QueryRowContext(ctx, `SELECT workspace_id FROM workspace_states WHERE workspace_key=?`+a.lock, a.workspace).Scan(&id); err != nil {
				return err
			}
		}
		root := RecordKey{Kind: "@core", ID: "root"}
		versions, err := tx.lockRecordVersions(a.workspace, []RecordKey{root}, rootWritten)
		if err != nil {
			return err
		}
		current, ok := versions[root]
		if !ok || current.deleted {
			return ErrRecordJournalCoverage
		}
		if rootWritten && current.version != f.root {
			return ErrConcurrentWrite
		}
		if len(f.cycleKeys) > 0 {
			actual, err := tx.lockRecordVersions(a.workspace, f.cycleKeys, false)
			if err != nil {
				return err
			}
			if !maps.Equal(actual, f.cycles) {
				return ErrConcurrentWrite
			}
		}
		// Sorted: every creation locks the counters in the same order.
		fields := append([]string{"states", "teamSettings", "teams"}, written...)
		slices.Sort(fields)
		for _, field := range slices.Compact(fields) {
			if !slices.Contains(fenceableFields, field) {
				continue
			}
			writing := ""
			if slices.Contains(written, field) {
				writing = field
			}
			if err := lockFieldVersions(tx, a.workspace, []string{field}, f.fields.fieldVersions, writing); err != nil {
				return err
			}
		}
		if err := lockAuthzEpochRow(ctx, tx, a.base.workspaceID, authzEpochExclusive); err != nil {
			return err
		}
		live, auth := domain.Bootstrap{}, projectResourceFence{}
		if err := auth.authorize(ctx, a, &live); err != nil {
			return err
		}
		if err := auth.lockRegistration(ctx, a); err != nil {
			return err
		}
		if live.ViewerRole != f.actor.ViewerRole {
			return ErrConcurrentWrite
		}
		// A removal from a team does not move the root's version.
		members := f.memberships
		if rootWritten {
			members, err = a.store.ListTeamMembers(a.teamCreateReader(ctx), a.base.workspaceID)
		} else if f.checkMemberships {
			members, err = a.store.ListTeamMembersForUser(a.teamCreateReader(ctx), a.base.workspaceID, live.Viewer.ID)
		}
		if err != nil {
			return err
		}
		if !slices.EqualFunc(members, f.memberships, sameTeamMember) {
			return ErrConcurrentWrite
		}
		return nil
	})
	if err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	return tx, nil
}

// publication installs the candidate after the commit only over the image it
// was forked from, under a short write lock. It never reloads.
func (f *teamCreateFence) publication(ctx context.Context, tx *sqlTx, candidate *metadataLogicalSource) (*legacyResidentPublication, error) {
	a := f.attempt
	if err := validateMetadataLogicalRootIdentity(ctx, candidate); err != nil {
		return nil, err
	}
	prepared, err := a.store.prepareLegacyPolicyPublication(ctx, tx, a.workspace, candidate, a.base, f.exact, false)
	if err != nil {
		return nil, err
	}
	base := prepared.publication
	base.capture.recordFenced, base.expected, base.summaryInstall = true, a.source, true
	base.policy = &fencedViewerPolicy{data: prepared.policy, cost: prepared.cost}
	return prepared, nil
}

// sameTeamMember compares the times as instants: two reads of one stored time
// can differ in their location.
func sameTeamMember(a, b domain.TeamMember) bool {
	joined := a.JoinedAt.Equal(b.JoinedAt)
	a.JoinedAt, b.JoinedAt = time.Time{}, time.Time{}
	return joined && a == b
}
