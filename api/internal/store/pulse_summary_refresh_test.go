package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func pulseRefreshFixture(t *testing.T) (scaleFixture, *SQLiteStore, string, []PulseSummaryCandidate) {
	t.Helper()
	f, _, ws := coldIncrementalFixture(t)
	candidates := scalePulseSummaryCandidates(idgen.New("pulse-refresh-"), 2, true)
	ctx := WithColdWork(t.Context(), "Pulse refresh fixture")
	if err := f.MutateWorkspace(ctx, ws, "pulse.summary_scheduled", "", nil, func(data *domain.Bootstrap) error {
		data.WorkspaceSettings.FeatureFlags["pulse"] = true
		data.WorkspaceSettings.FeatureSettings.PulseWorkspaceSchedule = "daily"
		data.Settings["pulseDeliveryCursors"] = map[string]time.Time{"previous": candidates[0].End.Add(-24 * time.Hour)}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return f, coldIncrementalReloadedView(t, f, ws), ws, candidates
}

func TestPulseSummaryRefresh(t *testing.T) {
	for _, tc := range []struct {
		name          string
		race, missing bool
	}{
		{"before", false, false},
		{"after-preflight", true, false},
		{"missing-base", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, view, ws, candidates := pulseRefreshFixture(t)
			peer := coldIncrementalReloadedView(t, f, ws)
			var trace WorkspaceReloadTrace
			var coordinated bool
			var locks, scans, lockedScans, prepares, published int
			events := func() int {
				t.Helper()
				var count int
				if err := f.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='pulse.summary_scheduled'", f.data.Workspace.ID).Scan(&count); err != nil {
					t.Fatal(err)
				}
				return count
			}
			before := events()
			advance := func() {
				t.Helper()
				if err := peer.CommitPulseSummaries(t.Context(), ws, candidates[:1], scalePulseSummaryPrepare); err != nil {
					t.Fatal(err)
				}
			}
			if tc.missing {
				forgetColdPublications(view.metadataResidency, ws)
			}
			if !tc.race {
				advance()
			}
			view.coordinator = scaleColdWriteCoordinator(func(_ context.Context, _ string, apply func() error) error {
				locks++
				if tc.race && locks == 1 {
					advance()
				}
				coordinated = true
				defer func() { coordinated = false }()
				return apply()
			})
			view.SetWebhookSink(func(workspace string, event domain.DomainEvent) {
				published++
				if coordinated || workspace != ws || event.Type != "pulse.summary_scheduled" {
					t.Error("unexpected publication")
				}
			})
			ctx := WithWorkspaceReloadTrace(t.Context(), &trace)
			ctx = WithSQLStatementObserver(ctx, func(query string) {
				if !strings.Contains(query, "FROM workspace_metadata_records r LEFT JOIN record_versions v") {
					return
				}
				scans++
				if coordinated || !view.writeMu.TryLock() {
					lockedScans++
					return
				}
				view.writeMu.Unlock()
			})
			err := view.CommitPulseSummaries(ctx, ws, candidates, func(in PulseSummaryDispatchInput) (PulseSummaryDispatch, error) {
				prepares++
				if in.Notification.RecipientID != candidates[1].UserID {
					t.Error("scheduled recipient already advanced by peer")
				}
				return scalePulseSummaryPrepare(in)
			})
			if err != nil {
				t.Fatal(err)
			}
			wantLocks := 1
			if tc.race {
				wantLocks++
			}
			if locks != wantLocks || scans != 1 || lockedScans != 0 || trace.LockedReload != 0 ||
				tc.missing && trace.FullAttempts != 1 || !tc.missing && (trace.DeltaAttempts != 1 || trace.FullAttempts != 0) {
				t.Errorf("locks=%d scans=%d locked=%d trace=%+v", locks, scans, lockedScans, trace)
			}
			if n := events() - before; prepares != 1 || published != 1 || n != 2 {
				t.Fatalf("prepares=%d published=%d events=%d", prepares, published, n)
			}
			raw := scalePulseSummaryCursor(t, f.SQLiteStore, ws)
			var cursors map[string]time.Time
			if err := json.Unmarshal(raw, &cursors); err != nil || len(cursors) != 3 || !cursors["previous"].Equal(candidates[0].End.Add(-24*time.Hour)) {
				t.Fatal("lost retained cursor", err)
			}
			for _, c := range candidates {
				var n int
				if err := f.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM workspace_content_records WHERE workspace_key=? AND kind='notification' AND id=?", ws, c.Notification.ID).Scan(&n); err != nil || n != 1 || !cursors[c.UserID].Equal(c.End) {
					t.Fatal("missing cursor or notification", n, err)
				}
			}
			read, found, err := view.BeginPulseScheduleRead(t.Context(), ws)
			if err != nil || !found {
				t.Fatal("read schedule", err)
			}
			defer read.Close()
			if err := read.LoadSchedule(t.Context()); err != nil {
				t.Fatal(err)
			}
			got, err := json.Marshal(read.Snapshot.Settings["pulseDeliveryCursors"])
			if err != nil || !bytes.Equal(got, raw) {
				t.Fatal("installed cursor differs from SQL", err)
			}
		})
	}
}

func TestPulseSummaryRefreshRefusal(t *testing.T) {
	for _, name := range []string{"cancel-before-install", "disabled-after-preflight", "continuous-race"} {
		t.Run(name, func(t *testing.T) {
			f, view, ws, candidates := pulseRefreshFixture(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			raw := scalePulseSummaryCursor(t, f.SQLiteStore, ws)
			initial := view.metadataResidency.logical[ws]
			var locks, prepares, published int
			view.SetWebhookSink(func(string, domain.DomainEvent) { published++ })
			if name == "cancel-before-install" {
				writerPeerChange(t, f, ws, 1)
				hook := func() { cancel() }
				previous := residentReloadBeforeInstall.Swap(&hook)
				defer residentReloadBeforeInstall.Store(previous)
			}
			view.coordinator = scaleColdWriteCoordinator(func(_ context.Context, _ string, apply func() error) error {
				locks++
				if name == "disabled-after-preflight" && locks == 1 {
					if err := f.MutateWorkspace(WithColdWork(t.Context(), "disable Pulse"), ws, "workspace.updated", "", nil, func(data *domain.Bootstrap) error {
						data.WorkspaceSettings.FeatureFlags["pulse"] = false
						return nil
					}); err != nil {
						t.Fatal(err)
					}
				} else if name == "continuous-race" {
					writerPeerChange(t, f, ws, locks)
				}
				return apply()
			})
			err := view.CommitPulseSummaries(ctx, ws, candidates, func(in PulseSummaryDispatchInput) (PulseSummaryDispatch, error) {
				prepares++
				return scalePulseSummaryPrepare(in)
			})
			switch name {
			case "cancel-before-install":
				if !errors.Is(err, context.Canceled) || locks != 0 || view.metadataResidency.logical[ws] != initial {
					t.Fatalf("cancellation: locks=%d err=%v", locks, err)
				}
			case "disabled-after-preflight":
				if err != nil || locks != 2 {
					t.Fatalf("disabled: locks=%d err=%v", locks, err)
				}
			case "continuous-race":
				if !errors.Is(err, ErrConcurrentWrite) || locks != fullMutationAttempts {
					t.Fatalf("retry limit: locks=%d err=%v", locks, err)
				}
			}
			if prepares != 0 || published != 0 || view.metadataResidency.work.used != 0 || !bytes.Equal(raw, scalePulseSummaryCursor(t, f.SQLiteStore, ws)) {
				t.Fatalf("unexpected side effect prepares=%d published=%d work=%d", prepares, published, view.metadataResidency.work.used)
			}
		})
	}
}
