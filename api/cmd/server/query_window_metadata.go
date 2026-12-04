package main

import (
	"errors"
	"net/http"

	"flow/api/internal/store"
)

func (s *server) queryWindowMetadataScaleMetadata(w http.ResponseWriter, r *http.Request, manifest bool) (store.ScaleSnapshot, bool) {
	if !acquireProjection(r) {
		writeProjectionRefusal(w, r)
		return store.ScaleSnapshot{}, false
	}
	snapshot, err := s.store.ReadScaleSnapshot(r.Context(), workspaceKey(r), authUser(r).ID, s.authDisabled)
	if err != nil {
		if errors.Is(err, store.ErrRecordJournalCoverage) {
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
