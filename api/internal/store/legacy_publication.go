package store

import (
	"context"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/telemetry"
)

type legacyResidentPublication struct {
	publication *metadataLogicalPublication
	policy      domain.Bootstrap
	cost        int
	owner       *ResourceRead
}

// Issue creation has already checked journal coverage and validated the root
// while merging its changes. An exact base with unchanged policy frames
// needs no additional SQL policy scan. The commit stamp fences peers.
func (s *SQLiteStore) prepareIssueCreatePublication(ctx context.Context, tx *sqlTx, workspace string, source, candidate *metadataLogicalSource, base copyStamp) (*legacyResidentPublication, error) {
	timing := telemetry.Begin(ctx, telemetry.MetadataPublicationPrepare)
	path := "canonical-policy"
	defer func() { timing.EndKind(path) }()
	exact := source.Stamp() == base && !source.behind.Load()
	if exact && s.metadataResidency.requireCoverage && s.RecordJournalReady() && candidate.Stamp().workspaceID == base.workspaceID {
		for _, name := range append(metadataLogicalPolicyFields(), "workspace", "viewer", "viewerRole") {
			index, _, _ := metadataLogicalField(name)
			if source.fields[index] != candidate.fields[index] {
				return s.prepareLegacyResidentPublication(ctx, tx, workspace, candidate, base, exact, false)
			}
		}
		s.mu.RLock()
		r := s.metadataResidency
		r.mu.Lock()
		policy := s.workspaces[workspace]
		cost, measured := r.policy[workspace]
		current := r.logical[workspace] == source && r.stamps[workspace] == base
		r.mu.Unlock()
		s.mu.RUnlock()
		if current && measured && policy.Workspace.ID == base.workspaceID {
			path = "resident-policy"
			publication, err := s.prepareMetadataLogicalPublication(ctx, tx, workspace, candidate, base, true, false)
			if err != nil {
				return nil, err
			}
			return &legacyResidentPublication{publication: publication, policy: policy, cost: cost}, nil
		}
		// A logical-only write can advance the source independently of the
		// resident projection. Admit a new projection from the exact candidate.
		path = "candidate-policy"
		return s.prepareLegacyPolicyPublication(ctx, tx, workspace, candidate, base, true, false)
	}
	return s.prepareLegacyResidentPublication(ctx, tx, workspace, candidate, base, exact, false)
}

// The caller holds writeMu through preparation, SQL commit and Install.
// Candidate ownership transfers only on success.
func (s *SQLiteStore) prepareLegacyResidentPublication(ctx context.Context, tx *sqlTx, workspace string, candidate *metadataLogicalSource, baseStamp copyStamp, exact, last bool) (*legacyResidentPublication, error) {
	if s == nil || !s.BoundedMetadataEnabled() || tx == nil || tx.database != s.db || tx.dialect != s.dialect || candidate == nil {
		return nil, ErrBoundedMetadataCoverage
	}
	ctx = context.WithValue(ctx, metadataWorkLeaseKey{}, nil)
	if candidate.Stamp().workspaceID == "" || candidate.Stamp().workspaceID != baseStamp.workspaceID {
		return nil, ErrMetadataRecordQuery
	}
	if err := validateMetadataLogicalRootIdentity(ctx, candidate); err != nil {
		return nil, err
	}
	// Keep the existing scoped writer's canonical policy preflight separate
	// from the actual native policy installed after the legacy merge.
	probe := &SQLiteStore{db: s.db, dialect: s.dialect, metadataResidency: newMetadataResidency()}
	probe.metadataResidency.requireCoverage = false
	// The probe is temporary. Its independent cache must not retain another
	// copy of every visited policy page outside the caller's work budget.
	probe.metadataResidency.cacheLimit = 0
	canonical, err := func() (copyStamp, error) {
		scratch := &ResourceRead{store: s}
		defer scratch.Close()
		if err := scratch.reserve(ctx, 2<<20); err != nil {
			return copyStamp{}, err
		}
		_, stamp, _, err := probe.readResidentWorkspacePolicy(ctx, tx, workspace, func(cost uint64) error {
			return scratch.reserve(ctx, cost)
		}, true)
		return stamp, err
	}()
	if err != nil {
		return nil, err
	}
	if canonical.workspaceID != baseStamp.workspaceID {
		return nil, ErrMetadataRecordQuery
	}
	return s.prepareLegacyPolicyPublication(ctx, tx, workspace, candidate, baseStamp, exact, last)
}

func (s *SQLiteStore) prepareLegacyPolicyPublication(ctx context.Context, tx *sqlTx, workspace string, candidate *metadataLogicalSource, baseStamp copyStamp, exact, last bool) (_ *legacyResidentPublication, err error) {
	ctx = context.WithValue(ctx, metadataWorkLeaseKey{}, nil)
	owner := &ResourceRead{store: s}
	defer func() {
		if err != nil {
			owner.Close()
		}
	}()
	policy, cost, err := s.metadataLogicalPolicyAdmitted(ctx, candidate, func(cost uint64) error {
		return owner.reserve(ctx, cost)
	})
	if err != nil {
		return nil, err
	}
	s.metadataResidency.mu.Lock()
	total := cost
	for key, bytes := range s.metadataResidency.policy {
		if key != workspace {
			total += bytes
		}
	}
	limit := s.metadataResidency.policyLimit
	s.metadataResidency.mu.Unlock()
	if total > limit {
		return nil, ErrMetadataWorkBudget
	}
	publication, err := s.prepareMetadataLogicalPublication(ctx, tx, workspace, candidate, baseStamp, exact, last)
	if err != nil {
		return nil, err
	}
	return &legacyResidentPublication{publication: publication, policy: policy, cost: cost, owner: owner}, nil
}

func (p *legacyResidentPublication) Close() {
	if p == nil {
		return
	}
	if p.publication != nil {
		p.publication.Close()
		p.publication = nil
	}
	p.policy = domain.Bootstrap{}
	if p.owner != nil {
		p.owner.Close()
		p.owner = nil
	}
}

func (p *legacyResidentPublication) Install() (err error) {
	defer func() { err = afterCommitError(err) }()
	if p == nil || p.publication == nil || p.publication.candidate == nil {
		return ErrBoundedMetadataCoverage
	}
	base := p.publication
	final, ready := base.capture.result()
	if !ready {
		return ErrBoundedMetadataCoverage
	}
	if base.exact && !base.capture.confirmed && !base.capture.behind && base.store.dialect != "sqlite" {
		// This path still owns writeMu. Decline a saturated pool and
		// bound the race for the last connection as well as the read.
		stats := base.store.db.queryPool(base.ctx, "SELECT "+metadataStampColumns).Stats()
		if stats.MaxOpenConnections > 0 && stats.InUse >= stats.MaxOpenConnections {
			base.exact = false
			base.candidate.behind.Store(true)
		} else {
			ctx, cancel := context.WithTimeout(base.ctx, 100*time.Millisecond)
			base.certifyCommittedStamp(ctx, final)
			cancel()
		}
	}
	if base.staleCommitReload() {
		p.policy = domain.Bootstrap{}
		return nil
	}
	sourceStamp := copyStamp{workspaceID: final.workspaceID, revision: -1}
	if base.exact {
		sourceStamp = final
	}
	if err := base.candidate.setPublicationStamp(sourceStamp, final, base.capture.behind, base.capture.confirmed); err != nil {
		base.store.noteMissedInstall(base.ctx, base.workspace, err)
		p.Close()
		return nil
	}
	if err := base.store.installResidentPolicySource(base.workspace, p.policy, final, 0, p.cost, base.last, base.candidate); err != nil {
		base.store.noteMissedInstall(base.ctx, base.workspace, err)
		p.Close()
		return nil
	}
	base.candidate = nil
	p.policy = domain.Bootstrap{}
	return nil
}
