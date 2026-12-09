package store

import (
	"context"
	"testing"

	"flow/api/internal/domain"
)

func TestColdPreferencesPreserveNextIssueNumber(t *testing.T) {
	for _, mode := range []string{"warm", "sql-reloaded"} {
		t.Run(mode, func(t *testing.T) {
			disk, descriptors, spools := metadataLogicalDiskUsed.Load(), metadataLogicalDescriptorsUsed.Load(), recordSpoolBytes.Load()
			t.Cleanup(func() {
				if metadataLogicalDiskUsed.Load() != disk || metadataLogicalDescriptorsUsed.Load() != descriptors || recordSpoolBytes.Load() != spools {
					t.Error("cold preferences retained source storage after fixture cleanup")
				}
			})
			f, view, workspace := scaleColdPreferenceFixture(t)
			if mode == "sql-reloaded" {
				if err := f.ReloadWorkspace(t.Context(), workspace); err != nil {
					t.Fatal(err)
				}
				if err := view.RefreshInstalledMetadataViewForTesting(t.Context(), f.SQLiteStore, workspace); err != nil {
					t.Fatal(err)
				}
			}
			// The runtime counter is omitted from SQL JSON.
			installed := scaleColdTeamNative(t, view, workspace)
			installed.NextIssueNumber = 777
			scaleInstallNativeSource(t, view, workspace, installed)
			test := scaleColdPreferenceCases(f.data.Viewer.ID)[0]
			ctx := withMutationAggregateID(ContextWithActor(t.Context(), f.data.Viewer), test.aggregate)
			calls := 0
			if err := view.withColdMutation(ctx, workspace, test.event, test.payload, func(data *domain.Bootstrap) (string, error) {
				calls++
				if data.NextIssueNumber != 777 {
					t.Errorf("callback counter = %d, want 777", data.NextIssueNumber)
				}
				test.change(data)
				return test.aggregate, nil
			}); err != nil {
				t.Fatal("cold preferences dispatch", err)
			}
			if calls != 1 {
				t.Fatalf("preferences callback calls = %d, want 1", calls)
			}
			if err := view.withColdMetadataRead(ctx, func(_ context.Context, facade *SQLiteStore) error {
				got, found := facade.storedWorkspace(workspace)
				if !found || got.NextIssueNumber != 777 {
					t.Error("cold publication lost installed counter", found, got.NextIssueNumber)
				}
				if got.UserSettings[test.aggregate].Language != "zh" {
					t.Error("cold publication lost the committed language")
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			var language string
			if err := f.db.QueryRowContext(ctx, `SELECT `+f.jsonText("data", "language")+` FROM workspace_metadata_records WHERE workspace_key=? AND field='userSettings' AND record_key=?`, workspace, test.aggregate).Scan(&language); err != nil || language != "zh" {
				t.Fatalf("persisted user language = %q, err=%v", language, err)
			}
			if view.MetadataWorkUsedForTesting() != 0 || len(view.metadataResidency.coldSlot) != 0 {
				t.Fatal("cold preferences retained work or slot")
			}
			if !view.writeMu.TryLock() {
				t.Fatal("cold preferences retained shared write lock")
			}
			view.writeMu.Unlock()
		})
	}
}
