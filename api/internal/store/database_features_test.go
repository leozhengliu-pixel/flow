package store

import "testing"

func TestServingStartupRequiresMetadataReadiness(t *testing.T) {
	// An old deployment may still pass this setting to the new binary.
	t.Setenv("FLOW_BOUNDED_METADATA", "off")
	repo, err := OpenDatabaseContext(t.Context(), preparationDatabase(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	var report BoundedMetadataPreparation
	if err := repo.boundedMetadataReadiness(t.Context(), &report); err != nil || !report.Ready {
		t.Fatalf("startup metadata readiness = %+v, %v", report, err)
	}
	if !repo.BoundedMetadataEnabled() || !repo.RecordJournalReady() || repo.WorkspaceMetadataDecodes() != 0 {
		t.Fatal("serving startup admitted an unprepared or decoded workspace image")
	}
}
