package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestDesktopAckRefreshOutsideLocks(t *testing.T) {
	for _, mode := range []string{"current", "delta", "no-base", "coordinator-race", "continuous-race", "cancel", "callback-stale", "callback-retry"} {
		t.Run(mode, func(t *testing.T) {
			f, issue := scaleIssuePersistenceFixture(t, []domain.Project{{ID: "p21-project", Name: "Desktop refresh"}}, nil)
			ws, viewer := f.data.Workspace.URLKey, f.data.Viewer.ID
			at := time.Date(2026, 11, 15, 2, 3, 4, 567, time.UTC)
			desktopAckWriteSeed(t, f, issue, at, "selected", viewer)
			view := coldIncrementalReloadedView(t, f, ws)
			advance := func() {
				t.Helper()
				if _, err := f.db.ExecContext(t.Context(), "UPDATE workspace_cache_revisions SET revision=revision+1 WHERE workspace_key=? AND kind='metadata'", ws); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "delta" || mode == "no-base" || mode == "cancel" {
				advance()
			}
			if mode == "no-base" || mode == "current" || mode == "cancel" {
				forgetColdPublications(view.metadataResidency, ws)
			}
			locks, calls, scans := 0, 0, 0
			coordinated := false
			view.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, key string, apply func() error) error {
				locks++
				if key != ws {
					t.Fatal("wrong workspace")
				}
				if mode == "continuous-race" || mode == "coordinator-race" && locks == 1 {
					advance()
					if mode == "coordinator-race" {
						forgetColdPublications(view.metadataResidency, ws)
					}
				}
				coordinated = true
				defer func() { coordinated = false }()
				return apply()
			}))

			prior := eventIDs(t, view, ws)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			ctx = ContextWithDesktopNotificationAcknowledgement(ContextWithActor(ctx, ownedActor(f.data.Viewer)))
			owner, err := view.BeginMetadataJSONRead(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer owner.Close()
			ctx, inputs := view.WithMetadataTimestampInputs(owner.Context(ctx))
			var trace WorkspaceReloadTrace
			ctx = WithSQLStatementObserver(WithWorkspaceReloadTrace(ctx, &trace), func(query string) {
				if !strings.Contains(query, "FROM workspace_metadata_records r LEFT JOIN record_versions v") {
					return
				}
				scans++
				if coordinated || !view.writeMu.TryLock() {
					t.Error("directory scan under a write lock")
				} else {
					view.writeMu.Unlock()
				}
				if mode == "cancel" {
					cancel()
				}
			})
			const timestamp = "2026-11-15T03:03:04Z"
			input := desktopAckWriteInput{NotificationIDs: []string{"selected"}}
			err = view.MutateWorkspace(ctx, ws, "notification.desktop_acknowledged", viewer, input, func(data *domain.Bootstrap) error {
				calls++
				if !coordinated || len(data.NotificationDeliveries) != 2 {
					t.Fatal("wrong delivery inputs or missing coordinator")
				}
				if err := view.checkResidentMutationCopy(ctx, ws); err != nil {
					t.Fatal("callback reached a stale source", err)
				}
				now, err := inputs.ParseRFC3339(timestamp)
				if err != nil {
					t.Fatal(err)
				}
				if mode == "callback-stale" {
					return errMutationCopyStale
				}
				if mode == "callback-retry" && calls == 1 {
					return ErrConcurrentWrite
				}
				for i := range data.NotificationDeliveries {
					d := &data.NotificationDeliveries[i]
					d.Status, d.AcknowledgedAt, d.DeliveredAt, d.UpdatedAt = "delivered", &now, &now, now
				}
				return nil
			})
			owner.Close()
			if _, parseErr := inputs.ParseRFC3339(timestamp); !errors.Is(parseErr, ErrMetadataRecordQuery) || view.MetadataWorkUsedForTesting() != 0 {
				t.Fatal("callback parser or allocation outlived output owner", parseErr, view.MetadataWorkUsedForTesting())
			}
			wantCalls, wantLocks, wantEvents := 1, 1, 1
			var wantErr error
			switch mode {
			case "current":
				if scans != 0 {
					t.Fatal("exact source rebuilt")
				}
			case "delta":
				if trace.DeltaAttempts != 1 || trace.FullAttempts != 0 {
					t.Fatalf("expected one increment: %+v", trace)
				}
			case "coordinator-race", "no-base":
				if mode == "coordinator-race" {
					wantLocks++
				}
				if trace.FullAttempts != 1 {
					t.Fatalf("expected one recovery: %+v", trace)
				}
			case "continuous-race":
				wantCalls, wantLocks, wantEvents, wantErr = 0, fullMutationAttempts, 0, ErrConcurrentWrite
			case "cancel":
				wantCalls, wantLocks, wantEvents, wantErr = 0, 0, 0, context.Canceled
			case "callback-stale":
				wantEvents, wantErr = 0, errMutationCopyStale
			case "callback-retry":
				wantCalls, wantLocks = 2, 2
			}
			if (mode == "delta" || mode == "no-base" || mode == "coordinator-race" || mode == "cancel") && scans == 0 {
				t.Fatal("missing recovery scan")
			}
			events := len(eventIDs(t, view, ws)) - len(prior)
			if !errors.Is(err, wantErr) || calls != wantCalls || locks != wantLocks || events != wantEvents {
				t.Fatalf("calls=%d locks=%d events=%d err=%v", calls, locks, events, err)
			}
		})
	}
}
