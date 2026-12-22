package store

import (
	"context"
	"reflect"
	"slices"
	"sync/atomic"

	"flow/api/internal/domain"
)

func metadataLogicalPolicyFields() []string {
	return []string{"teams", "teamSettings", "workspaceSettings", "teamParents"}
}

func (s *SQLiteStore) metadataLogicalPolicy(ctx context.Context, source *metadataLogicalSource) (domain.Bootstrap, int, error) {
	return s.metadataLogicalPolicyAdmitted(ctx, source, nil)
}

func (s *SQLiteStore) metadataLogicalPolicyAdmitted(ctx context.Context, source *metadataLogicalSource, reserve func(uint64) error) (domain.Bootstrap, int, error) {
	return s.metadataLogicalPolicyFromBase(ctx, source, nil, reserve)
}

// A retained base can supply lookup fields for projects copied verbatim.
// Always project policy from source. A document index has no equivalent
// origin check for unchanged ordinals and cannot use this shortcut.
func (s *SQLiteStore) metadataLogicalPolicyFromBase(ctx context.Context, source, base *metadataLogicalSource, reserve func(uint64) error) (domain.Bootstrap, int, error) {
	data, cost, err := s.projectLogicalPolicy(ctx, source, reserve)
	if err != nil {
		return domain.Bootstrap{}, 0, err
	}
	// Prepare project lookups with the generation so a first document edit
	// can use them. Sources that cannot be indexed keep the original walk.
	var prior *documentProjectIndex
	if base != nil {
		markBuildPhase(ctx, "delta.project-index")
		projects, _, _ := metadataLogicalField("projects")
		prior = base.fields[projects].documentProjectIndex()
	}
	_, _ = buildDocumentProjectIndex(ctx, source, prior, nil, true)
	if base != nil {
		markBuildPhase(ctx, "delta.document-index")
	}
	documents, _, _ := metadataLogicalField("documents")
	_, _ = buildDocumentPointIndex(ctx, source.fields[documents], nil, nil)
	return data, cost, nil
}

// A point write that replaces the viewer only needs the policy projection.
// Its own writer maintains the selected project's index.
func (s *SQLiteStore) projectLogicalPolicy(ctx context.Context, source *metadataLogicalSource, reserve func(uint64) error) (domain.Bootstrap, int, error) {
	cost := uint64(4096)
	fields := metadataLogicalPolicyFields()
	if err := source.VisitFields(ctx, func(name string, node metadataLogicalNode) error {
		if name == "workspace" || name == "viewer" || name == "viewerRole" || slices.Contains(fields, name) {
			cost += node.cost
		}
		if cost > uint64(s.metadataResidency.metadataWorkspacePolicyLimit()) {
			return ErrMetadataWorkBudget
		}
		return nil
	}); err != nil {
		return domain.Bootstrap{}, 0, err
	}
	if reserve != nil {
		if err := reserve(cost + uint64(reflect.TypeFor[domain.Bootstrap]().Size())*2 + 128); err != nil {
			return domain.Bootstrap{}, 0, err
		}
	}
	data, err := source.Select(ctx, MetadataRecordScope{Fields: fields}, int(cost))
	if err != nil {
		return domain.Bootstrap{}, 0, err
	}
	if reserve != nil {
		if err := reserveMetadataPolicyDirectory(ctx, data, reserve); err != nil {
			return domain.Bootstrap{}, 0, err
		}
	}
	domain.RebuildTeamDirectory(&data)
	return data, int(cost), nil
}

func (s *SQLiteStore) readMetadataLogicalWorkspace(ctx context.Context, tx *sqlTx, workspace string) (domain.Bootstrap, copyStamp, int, *metadataLogicalSource, error) {
	return s.readMetadataLogicalWorkspaceAdmitted(ctx, tx, workspace, nil)
}

var fullBeforeNormalize atomic.Pointer[func()]

func (s *SQLiteStore) readMetadataLogicalWorkspaceAdmitted(ctx context.Context, tx *sqlTx, workspace string, reserve func(uint64) error) (domain.Bootstrap, copyStamp, int, *metadataLogicalSource, error) {
	return s.readLogicalWorkspaceWithFinish(ctx, tx, workspace, reserve, nil)
}

// finishRead belongs only to an optimistic reload that owns its transaction.
// Capture all live evidence while raw is private and before normalization.
func (s *SQLiteStore) readLogicalWorkspaceWithFinish(ctx context.Context, tx *sqlTx, workspace string, reserve func(uint64) error, finishRead func(*metadataLogicalSource) error) (domain.Bootstrap, copyStamp, int, *metadataLogicalSource, error) {
	ctx = s.metadataLogicalScratchContext(ctx, workspace)
	// Preserve journal, manifest and canonical-root validation while the
	// logical producer is installed independently of the policy projection.
	markBuildPhase(ctx, "full.read")
	raw, err := s.readRawMetadataLogicalSourceValidated(ctx, tx, workspace)
	if err != nil {
		return domain.Bootstrap{}, copyStamp{}, 0, nil, err
	}
	defer raw.Release()
	if err := validateMetadataLogicalRootIdentity(ctx, raw); err != nil {
		return domain.Bootstrap{}, copyStamp{}, 0, nil, err
	}
	if finishRead != nil {
		markBuildPhase(ctx, "full.fence")
		if err := finishRead(raw); err != nil {
			return domain.Bootstrap{}, copyStamp{}, 0, nil, err
		}
	}
	normalizeCtx := ctx
	if reserve != nil {
		// The loader's parser lease is not the normalizer's retained base.
		// Let normalization admit its actual base independently.
		normalizeCtx = context.WithValue(ctx, metadataWorkLeaseKey{}, nil)
	}
	// A reload replaces the installed generation: the new one joins its
	// lineage, so the workspace keeps one descriptor charge while older
	// generations (requests' handoffs, the known COLD publication base) live.
	var lineage *metadataLogicalSpoolGroup
	if r := s.metadataResidency; r != nil {
		r.mu.Lock()
		current := r.logical[workspace]
		r.mu.Unlock()
		if current != nil {
			lineage = current.spoolGroup()
		}
	}
	if hook := fullBeforeNormalize.Load(); finishRead != nil && hook != nil {
		(*hook)()
	}
	markBuildPhase(ctx, "full.normalize")
	normalized, err := s.normalizeMetadataLogicalSourceIn(normalizeCtx, raw, lineage)
	if err != nil {
		return domain.Bootstrap{}, copyStamp{}, 0, nil, err
	}
	if finishRead != nil {
		if normalized.Stamp() != raw.Stamp() {
			normalized.Release()
			return domain.Bootstrap{}, copyStamp{}, 0, nil, errResidentReloadRace
		}
		if boundary := raw.projectBoundary.Load(); boundary != nil {
			normalized.pinProjectBoundary(boundary)
		}
	}
	markBuildPhase(ctx, "full.policy")
	data, cost, err := s.metadataLogicalPolicyAdmitted(ctx, normalized, reserve)
	if err != nil {
		normalized.Release()
		return domain.Bootstrap{}, copyStamp{}, 0, nil, err
	}
	return data, normalized.Stamp(), cost, normalized, nil
}
