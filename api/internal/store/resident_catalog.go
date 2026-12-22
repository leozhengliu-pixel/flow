package store

import (
	"context"
	"maps"
	"reflect"

	"flow/api/internal/domain"
)

// A catalog is a single admission snapshot. A changed entry invalidates
// the entire attempt, even when it has the same key or metadata revision.
type residentCatalogBase struct {
	releases   uint64
	selected   string
	viewer     domain.User
	identities map[string]string
	logical    map[string]*metadataLogicalSource
	behind     map[string]bool
	stamps     map[string]copyStamp
	applied    map[string]int64
	policy     map[string]int
}

// A previously larger map may retain its old allocation. Size this copy
// from the live entry count used for admission.
func catalogEntries[V any](entries map[string]V) map[string]V {
	out := make(map[string]V, len(entries))
	maps.Copy(out, entries)
	return out
}

// Count under mu and residency.mu. Repeat after reserving space in
// case a writer increased the number of entries between the two reads.
func (s *SQLiteStore) catalogBaseSizeLocked() int {
	r := s.metadataResidency
	return max(len(s.workspaces), len(r.logical), len(r.stamps), len(r.applied), len(r.policy))
}

func (s *SQLiteStore) captureCatalogBase(ctx context.Context) (*residentCatalogBase, func(), error) {
	r := s.metadataResidency
	s.mu.RLock()
	r.mu.Lock()
	n := s.catalogBaseSizeLocked()
	r.mu.Unlock()
	s.mu.RUnlock()

	// Only headers and references, no bodies or retained spool leases.
	if n > (metadataWorkBytes()-4096)/2048 {
		return nil, nil, ErrMetadataWorkBudget
	}
	_, release, err := s.tryAdmitAdditionalMetadataWork(ctx, 4096+2048*n)
	if err != nil {
		return nil, nil, err
	}
	s.mu.RLock()
	r.mu.Lock()
	if s.catalogBaseSizeLocked() > n {
		r.mu.Unlock()
		s.mu.RUnlock()
		release()
		return nil, nil, errResidentReloadRace
	}
	defer s.mu.RUnlock()
	defer r.mu.Unlock()
	b := &residentCatalogBase{
		releases:   s.writeMu.releases.Load(),
		selected:   s.lastWorkspaceKey,
		viewer:     s.viewer,
		identities: make(map[string]string, len(s.workspaces)),
		logical:    catalogEntries(r.logical),
		behind:     make(map[string]bool, len(r.logical)),
		stamps:     catalogEntries(r.stamps),
		applied:    catalogEntries(r.applied),
		policy:     catalogEntries(r.policy),
	}
	for key, data := range s.workspaces {
		b.identities[key] = data.Workspace.ID
	}
	for key, source := range r.logical {
		if source != nil {
			b.behind[key] = source.behind.Load()
		}
	}
	return b, release, nil
}

// The caller holds writeMu, mu and metadataResidency.mu through the swap.
// Even a writer holding writeMu before the sample must record its release
// before this attempt takes writeMu. A writer that commits
// outside writeMu and installs later can still do so, as with a locked scan.
// Check the actual installed set too, including installs independent of writeMu.
func (b *residentCatalogBase) unchanged(s *SQLiteStore) bool {
	r := s.metadataResidency
	if s.writeMu.releases.Load() != b.releases || s.lastWorkspaceKey != b.selected ||
		!reflect.DeepEqual(s.viewer, b.viewer) || len(s.workspaces) != len(b.identities) ||
		!maps.Equal(r.logical, b.logical) || !maps.Equal(r.stamps, b.stamps) ||
		!maps.Equal(r.applied, b.applied) || !maps.Equal(r.policy, b.policy) {
		return false
	}
	for key, data := range s.workspaces {
		if id, ok := b.identities[key]; !ok || id != data.Workspace.ID {
			return false
		}
	}
	for key, source := range r.logical {
		if source != nil && b.behind[key] != source.behind.Load() {
			return false
		}
	}
	return true
}

// Only remove entries retired by a successful catalog swap. The caller
// holds residency.mu, and releases every displaced reference off lock.
func retireCatalogPublications(r *metadataResidency, old map[string]*metadataLogicalSource, displaced []*metadataLogicalSource) []*metadataLogicalSource {
	coldPublishKnownMu.Lock()
	defer coldPublishKnownMu.Unlock()
	for workspace := range old {
		key := coldLabelCacheKey{r, workspace}
		known, ok := coldPublishKnownStates[key]
		if !ok {
			continue
		}
		if stamp, ok := r.stamps[workspace]; ok && stamp.workspaceID == known.source.Stamp().workspaceID {
			continue
		}
		delete(coldPublishKnownStates, key)
		displaced = append(displaced, known.source)
	}
	return displaced
}
