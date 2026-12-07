package main

import (
	"context"
	"errors"
	"net/http"

	"flow/api/internal/store"
)

func (s *server) queryWindowMetadataScaleMetadata(w http.ResponseWriter, r *http.Request, manifest bool) (store.ScaleSnapshot, bool) {
	projectsManifest := manifest && r.URL.Query().Get("surface") == "projects-page"
	if !acquireProjection(r) {
		if !writeProjectionRefusal(w, r) && errors.Is(r.Context().Err(), context.DeadlineExceeded) {
			writeSyncError(w, context.DeadlineExceeded)
		}
		return store.ScaleSnapshot{}, false
	}
	var snapshot store.ScaleSnapshot
	var err error
	if projectsManifest {
		snapshot, err = s.store.ReadProjectsManifestSnapshot(r.Context(), workspaceKey(r), authUser(r).ID, s.authDisabled)
	} else {
		snapshot, err = s.store.ReadScaleSnapshot(r.Context(), workspaceKey(r), authUser(r).ID, s.authDisabled)
	}
	if err != nil {
		if projectsManifest && errors.Is(err, store.ErrScaleSnapshotLimit) {
			s.writeSyncFallbackManifest(w, r, "snapshot_ceiling")
		} else if errors.Is(err, store.ErrRecordJournalCoverage) {
			if manifest {
				s.writeSyncFallbackManifest(w, r, "journal_coverage")
			} else {
				writeSyncWindowUnavailable(w, "journal_coverage")
			}
		} else {
			writeSyncError(w, err)
		}
		return snapshot, false
	}
	if !s.authDisabled {
		filterBootstrapForAPIKey(&snapshot.Data, r)
		if err := s.filterPreferenceIssueTeams(r, &snapshot.Data); err != nil {
			writeSyncError(w, err)
			return snapshot, false
		}
	}
	return snapshot, true
}
