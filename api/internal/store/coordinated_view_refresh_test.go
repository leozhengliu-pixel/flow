package store

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestCoordinatedViewRefresh(t *testing.T) {
	for _, mode := range []string{"delta-missing", "cancel", "race"} {
		t.Run(mode, func(t *testing.T) {
			peer, _, ws := coldIncrementalFixture(t)
			view, err := peer.BoundedMetadataViewForTesting(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(view.releaseMetadataLogicalSources)
			forgetColdPublications(view.metadataResidency, ws)
			change := func(value string) {
				t.Helper()
				if _, err := peer.db.ExecContext(t.Context(), "UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='apiKeys' AND record_key='ci-key-1'", []byte(`{"id":"ci-key-1","name":"`+value+`","prefix":"flw_1","scopes":["read"],"teamIds":[]}`), ws); err != nil {
					t.Fatal(err)
				}
			}
			before, head, _ := view.residentStamp(ws)
			change("First")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var scans int
			ctx = WithSQLStatementObserver(ctx, func(q string) {
				if strings.Contains(q, "FROM workspace_metadata_records r LEFT JOIN record_versions v") {
					scans++
					if !view.writeMu.TryLock() {
						t.Fatal("recovery held the writer lock")
					}
					view.writeMu.Unlock()
				}
			})
			hook := func() {
				switch mode {
				case "race":
					change("Second")
				case "cancel":
					cancel()
				}
			}
			residentReloadBeforeInstall.Store(&hook)
			defer residentReloadBeforeInstall.Store(nil)
			err = view.refreshCoordinatedSource(ctx, ws)
			residentReloadBeforeInstall.Store(nil)
			if view.metadataResidency.requireCoverage || scans == 0 {
				t.Fatalf("coverage changed or no scan: scans=%d err=%v", scans, err)
			}
			if mode == "delta-missing" {
				if err != nil {
					t.Fatal(err)
				}
				coldIncrementalAssertExact(t, peer, view, ws, "recovered test view")
				return
			}
			if mode == "race" && !errors.Is(err, errResidentReloadRace) || mode == "cancel" && !errors.Is(err, context.Canceled) {
				t.Fatalf("unexpected outcome: %v", err)
			}
			if stamp, applied, _ := view.residentStamp(ws); stamp != before || applied != head {
				t.Fatal("rejected recovery advanced the local source")
			}
		})
	}
}
