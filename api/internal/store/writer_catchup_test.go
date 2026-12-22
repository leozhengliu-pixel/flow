package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func writerPeerChange(t *testing.T, peer scaleFixture, workspace string, version int) {
	t.Helper()
	ctx := WithColdWork(t.Context(), "writer peer fixture")
	if err := peer.MutateWorkspace(ctx, workspace, "api_key.updated", "", nil, func(data *domain.Bootstrap) error {
		data.APIKeys[0].Name = fmt.Sprintf("Peer %d", version)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// The cycle writer used to prepare even an incremental reload inside both
// locks. The over-limit path must also recheck a commit made after preflight.
func TestScopedWriterBehindPeerReloadsOffLock(t *testing.T) {
	for _, tc := range []struct {
		name       string
		full, race bool
	}{
		{"scoped", false, false},
		{"full", true, false},
		{"scoped-race", false, true},
		{"full-race", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peer, view, workspace := coldIncrementalFixture(t)
			wantLocks := 1
			if tc.race {
				wantLocks = 2
			} else {
				writerPeerChange(t, peer, workspace, 1)
			}
			var trace WorkspaceReloadTrace
			var coordinated bool
			var locks, scans, lockedScans, callbacks int
			before := residentReloadFulls.Load()
			view.coordinator = scaleColdWriteCoordinator(func(_ context.Context, _ string, apply func() error) error {
				locks++
				if tc.race && locks == 1 {
					writerPeerChange(t, peer, workspace, 1)
				}
				coordinated = true
				defer func() { coordinated = false }()
				return apply()
			})
			ctx := ContextWithCycleScheduleMaintenance(scaleResourceOutputContext(t), time.Now().UTC())
			ctx = WithMutationScope(ctx, MutationScope{Resolve: func(domain.Bootstrap) MutationScope { return MutationScope{} }})
			ctx = WithWorkspaceReloadTrace(ctx, &trace)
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
			write := view.mutateBoundedScopedImage
			if tc.full {
				write = view.mutateBoundedScopedImageFull
			}
			err := write(ctx, workspace, "cycle.updated", nil, cycleScheduleImageProfile{}, func(*domain.Bootstrap) (string, error) {
				callbacks++
				return "", ErrNoMutation
			})
			if err != nil {
				t.Fatal(err)
			}
			if callbacks != 1 || locks != wantLocks || scans != 1 || lockedScans != 0 || trace.DeltaAttempts != 1 ||
				trace.LockedReload != 0 || trace.FullAttempts != 0 || residentReloadFulls.Load() != before {
				t.Fatalf("callbacks=%d locks=%d scans=%d locked=%d full=%d trace=%+v", callbacks, locks, scans, lockedScans, residentReloadFulls.Load()-before, trace)
			}
			coldIncrementalAssertExact(t, peer, view, workspace, "writer after peer")
		})
	}
}

func TestWriterCatchUpRevalidatesBeforeInstall(t *testing.T) {
	peer, view, workspace := coldIncrementalFixture(t)
	writerPeerChange(t, peer, workspace, 1)
	var trace WorkspaceReloadTrace
	ctx := WithWorkspaceReloadTrace(t.Context(), &trace)
	before := residentReloadFulls.Load()
	attempts := 0
	hook := func() {
		attempts++
		writerPeerChange(t, peer, workspace, attempts+1)
	}
	residentReloadBeforeInstall.Store(&hook)
	defer residentReloadBeforeInstall.Store(nil)
	err := view.refreshConflictedLogicalMetadata(ctx, workspace)(errMutationCopyStale)
	if !errors.Is(err, ErrConcurrentWrite) || !errors.Is(err, ErrDatabaseWriteBusy) || attempts != 2 || trace.DeltaRaces != 2 || trace.LockedReload != 0 ||
		trace.FullAttempts != 0 || residentReloadFulls.Load() != before {
		t.Fatalf("err=%v attempts=%d trace=%+v", err, attempts, trace)
	}
	residentReloadBeforeInstall.Store(nil)
	if err := view.RefreshInstalledMetadataSource(ctx, workspace); err != nil {
		t.Fatal(err)
	}
	coldIncrementalAssertExact(t, peer, view, workspace, "after raced writer")
}

func TestWriterCatchUpCancellation(t *testing.T) {
	peer, view, workspace := coldIncrementalFixture(t)
	writerPeerChange(t, peer, workspace, 1)
	stamp, head, _ := view.residentStamp(workspace)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	hook := func() { cancel() }
	residentReloadBeforeInstall.Store(&hook)
	defer residentReloadBeforeInstall.Store(nil)
	if err := view.RefreshInstalledMetadataSource(ctx, workspace); !errors.Is(err, context.Canceled) {
		t.Fatalf("refresh error %v", err)
	}
	if got, applied, ok := view.residentStamp(workspace); !ok || got != stamp || applied != head {
		t.Fatal("canceled preparation replaced the installed source")
	}
}

func TestWriterCatchUpCoverageGap(t *testing.T) {
	peer, view, workspace := coldIncrementalFixture(t)
	writerPeerChange(t, peer, workspace, 1)
	var previous string
	if err := peer.db.QueryRowContext(t.Context(), "SELECT generation FROM record_journal_mode WHERE id=1").Scan(&previous); err != nil {
		t.Fatal(err)
	}
	if _, err := peer.db.ExecContext(t.Context(), "UPDATE record_journal_mode SET generation=? WHERE id=1", "rjg-test-writer-gap"); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := peer.db.ExecContext(t.Context(), "UPDATE record_journal_mode SET generation=? WHERE id=1", previous); err != nil {
			t.Error(err)
		}
	}()
	var trace WorkspaceReloadTrace
	ctx := WithWorkspaceReloadTrace(t.Context(), &trace)
	builds := 0
	hook := func() {
		builds++
		if !view.writeMu.TryLock() {
			t.Fatal("full recovery held the write lock while preparing")
		}
		view.writeMu.Unlock()
	}
	residentReloadBeforeInstall.Store(&hook)
	defer residentReloadBeforeInstall.Store(nil)
	if err := view.RefreshInstalledMetadataSource(ctx, workspace); err != nil {
		t.Fatal(err)
	}
	if builds != 1 || trace.FullAttempts != 1 || trace.LockedReload != 0 {
		t.Fatalf("builds=%d trace=%+v", builds, trace)
	}
	coldIncrementalAssertExact(t, peer, view, workspace, "new journal generation")
}

func TestWriterCatchUpRequiresLogicalSource(t *testing.T) {
	peer, view, workspace := coldIncrementalFixture(t)
	writerPeerChange(t, peer, workspace, 1)
	forgetColdPublications(view.metadataResidency, workspace)
	before := residentReloadFulls.Load()
	if err := view.RefreshInstalledMetadataSource(t.Context(), workspace); !errors.Is(err, ErrConcurrentWrite) {
		t.Fatalf("missing comparison base: %v", err)
	}
	if residentReloadFulls.Load() != before {
		t.Fatal("a missing comparison base is not a journal gap")
	}
	// A peer refresh can recover an absent comparison base independently.
	var trace WorkspaceReloadTrace
	ctx := WithWorkspaceReloadTrace(WithPeerInstall(t.Context()), &trace)
	if err := view.ReloadWorkspace(ctx, workspace); err != nil || trace.FullAttempts != 1 || trace.LockedReload != 0 {
		t.Fatalf("peer recovery: err=%v trace=%+v", err, trace)
	}
	if err := view.RefreshInstalledMetadataSource(t.Context(), workspace); err != nil {
		t.Fatal(err)
	}
	coldIncrementalAssertExact(t, peer, view, workspace, "after independent recovery")
	if err := view.WithdrawInstalledWorkspaceForTesting(workspace); err != nil {
		t.Fatal(err)
	}
	view.metadataResidency.requireCoverage = false
	if err := view.checkResidentMutationCopy(t.Context(), workspace); !errors.Is(err, ErrConcurrentWrite) {
		t.Fatalf("policy-only source: %v", err)
	}
}

func TestSmallRecordWriterBehindPeer(t *testing.T) {
	peer, view, workspace := coldIncrementalFixture(t)
	writerPeerChange(t, peer, workspace, 1)
	want, err := readMetadataStamp(t.Context(), peer.db, workspace)
	if err != nil {
		t.Fatal(err)
	}
	var trace WorkspaceReloadTrace
	calls := 0
	before := residentReloadFulls.Load()
	err = view.smallRecordWrite(WithWorkspaceReloadTrace(t.Context(), &trace), workspace, true, func(_ context.Context, attempt *smallRecordAttempt) error {
		calls++
		if attempt.base != want || attempt.source.Stamp() != want || attempt.source.behind.Load() {
			t.Fatal("callback received an uncertified source")
		}
		return ErrNoMutation
	})
	if err != nil || calls != 1 || trace.DeltaAttempts != 1 || trace.FullAttempts != 0 || trace.LockedReload != 0 || residentReloadFulls.Load() != before {
		t.Fatalf("err=%v callbacks=%d trace=%+v", err, calls, trace)
	}
	coldIncrementalAssertExact(t, peer, view, workspace, "small writer")
}

func TestWriterCatchUpEntryRaces(t *testing.T) {
	for _, route := range []string{"document", "saved-view", "coordinated"} {
		t.Run(route, func(t *testing.T) {
			peer, view, workspace := coldIncrementalFixture(t)
			writerPeerChange(t, peer, workspace, 1)
			var trace WorkspaceReloadTrace
			ctx := WithWorkspaceReloadTrace(scaleResourceOutputContext(t), &trace)
			entered, callbacks, builds := 0, 0, 0
			if route != "saved-view" {
				view.coordinator = scaleColdWriteCoordinator(func(_ context.Context, _ string, apply func() error) error {
					entered++
					return apply()
				})
			}
			hook := func() {
				builds++
				writerPeerChange(t, peer, workspace, builds+1)
			}
			residentReloadBeforeInstall.Store(&hook)
			defer residentReloadBeforeInstall.Store(nil)
			callback := func(*domain.Bootstrap) (string, error) {
				callbacks++
				return "", ErrNoMutation
			}
			var err error
			switch route {
			case "document":
				profile := &documentUpdateImageProfile{request: DocumentUpdateWriteRequest{Ref: "ci-doc-0"}}
				_, err = view.writeResidentDocument(ctx, workspace, "document.updated", nil, profile, callback, false, &residentWriteOutcome{})
			case "saved-view", "coordinated":
				err = view.MutateSavedViewRecords(ctx, workspace, "view.updated", "ci-view-0", nil, nil, callback)
			}
			if !errors.Is(err, ErrConcurrentWrite) || callbacks != 0 || entered != 0 || builds != 2 ||
				trace.DeltaRaces != 2 || trace.LockedReload != 0 || trace.FullAttempts != 0 {
				t.Fatalf("err=%v callbacks=%d locks=%d builds=%d trace=%+v", err, callbacks, entered, builds, trace)
			}
		})
	}
}

func TestWriterCatchUpSelectedViewBase(t *testing.T) {
	peer := journalScaleDatabase(t)
	workspace := peer.data.Workspace.URLKey
	other := selectedExtraWorkspace(t, peer, workspace+"-second").Workspace.URLKey
	view, err := peer.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer view.releaseMetadataLogicalSources()
	if !view.coldPublicationKnown(workspace) || view.coldPublicationKnown(other) {
		t.Fatal("comparison base must belong to the selected workspace")
	}
	forgetColdPublications(peer.metadataResidency, workspace)
	missing, err := peer.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer missing.releaseMetadataLogicalSources()
	if missing.coldPublicationKnown(workspace) || !view.coldPublicationKnown(workspace) {
		t.Fatal("comparison base was fabricated or not retained independently")
	}
	view.releaseMetadataLogicalSources()
	if view.coldPublicationKnown(workspace) {
		t.Fatal("comparison base outlived the selected view")
	}
}

func TestWriterCatchUpFullReleasesRetry(t *testing.T) {
	peer, view, workspace := coldIncrementalFixture(t)
	var previous *domain.Bootstrap
	var callbacks, locks int
	view.coordinator = scaleColdWriteCoordinator(func(_ context.Context, _ string, apply func() error) error {
		locks++
		if previous != nil && previous.Workspace.ID != "" {
			t.Errorf("failed full image still owned at lock %d", locks)
		}
		return apply()
	})
	now := time.Now().UTC()
	ctx := ContextWithCycleScheduleMaintenance(scaleResourceOutputContext(t), now)
	ctx = WithMutationScope(ctx, MutationScope{Resolve: func(domain.Bootstrap) MutationScope { return MutationScope{} }})
	events := func() int {
		var count int
		if err := view.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='cycle.updated'", peer.data.Workspace.ID).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	before := events()
	err := view.mutateBoundedScopedImageFull(ctx, workspace, "cycle.updated", nil, cycleScheduleImageProfile{}, func(data *domain.Bootstrap) (string, error) {
		callbacks++
		if callbacks == 1 {
			previous = data
			writerPeerChange(t, peer, workspace, 1)
		}
		data.Cycles = append(data.Cycles, domain.Cycle{ID: "ci-retry", TeamID: data.Teams[0].ID, Name: "Retry", CreatedAt: now, UpdatedAt: now, Resources: []domain.CycleResource{}})
		return "", nil
	})
	if got := events() - before; err != nil || callbacks != 2 || locks != 2 || got != 1 {
		t.Fatalf("err=%v callbacks=%d locks=%d events=%d", err, callbacks, locks, got)
	}
}
