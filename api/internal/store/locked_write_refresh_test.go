package store

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// lockedWrite is an ordinary write that takes the workspace lock.
func lockedWrite(ctx context.Context, view *SQLiteStore, workspace, id string, actor domain.User) error {
	ctx = WithMetadataFields(ContextWithActor(ctx, actor), "auditLog")
	// The cases of a test can share a database, where audit ids are global.
	return view.MutateWorkspaceScoped(ctx, workspace, "team_member.updated", id, nil, MetadataRecordScope{}, func(data *domain.Bootstrap) error {
		data.AuditLog = append([]domain.AuditLogEntry{{ID: "audit-" + workspace + "-" + id, Actor: actor, Action: "added", ResourceType: "team_member", ResourceID: actor.ID, CreatedAt: time.Now().UTC()}}, data.AuditLog...)
		return nil
	})
}

// A server that was behind when it created a project serves it from a copy
// that lacks the other server's change. The next write that takes the
// workspace lock refreshes that copy; it is not refused.
func TestLockedWriteRefreshesStaleCopy(t *testing.T) {
	for _, mode := range []string{"lost-install", "no-base", "lost-install-single", "no-base-single"} {
		t.Run(mode, func(t *testing.T) {
			f, _, ws := summaryCompactFixture(t)
			ctx := t.Context()
			if pass, err := f.runProjectCompactPass(ctx, ws, f.data.Workspace.ID, 64, time.Millisecond); err != nil || !pass.exhausted {
				t.Fatalf("compact projects: %+v %v", pass, err)
			}
			splitDetailCompactPhase(t, f, projectSplitComplete)
			view := coldIncrementalReloadedView(t, f, ws)
			single := strings.HasSuffix(mode, "-single")
			if !single {
				view.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, _ string, apply func() error) error { return apply() }))
			}
			actor := f.data.Viewer
			if err := pointProjectCreate(ContextWithActor(ctx, actor), coldIncrementalReloadedView(t, f, ws), ws, "project-elsewhere", nil); err != nil {
				t.Fatal(err)
			}
			wantDelta, wantFull := 1, 0
			if strings.HasPrefix(mode, "lost-install") {
				known, ok := knownColdPublication(coldLabelCacheKey{view.metadataResidency, ws})
				if !ok {
					t.Fatal("no certified copy")
				}
				known.source.behind.Store(true)
				known.source.Release()
			} else {
				forgetColdPublications(view.metadataResidency, ws)
				wantDelta, wantFull = 0, 1
			}
			if err := pointProjectCreate(ContextWithActor(ctx, actor), view, ws, "project-here", nil); err != nil {
				t.Fatal(err)
			}
			if err := view.checkResidentMutationCopy(ctx, ws); err != errMutationCopyStale {
				t.Fatalf("the copy is not stale: %v", err)
			}
			var trace WorkspaceReloadTrace
			if err := lockedWrite(WithWorkspaceReloadTrace(ctx, &trace), view, ws, "after-project", actor); err != nil {
				t.Fatalf("%v, reloads=%+v", err, trace)
			}
			if single {
				// Without a coordinator the write merges with the stored
				// rows and leaves the copy to the next refresh.
				if trace.DeltaAttempts != 0 || trace.FullAttempts != 0 {
					t.Fatalf("unexpected reloads: %+v", trace)
				}
				if err := view.refreshCoordinatedSource(WithWorkspaceReloadTrace(ctx, &trace), ws); err != nil {
					t.Fatal(err)
				}
				// Its copy does not say which commit it holds, so no delta
				// can prove what is missing.
				wantFull = 1
			}
			if trace.DeltaAttempts != wantDelta || trace.FullAttempts != wantFull {
				t.Fatalf("unexpected reloads: %+v", trace)
			}
			coldIncrementalAssertExact(t, f, view, ws, mode)
		})
	}
}

// Writes that find the same unusable copy share its rebuild.
func TestLockedWritesShareFullRefresh(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	var lock sync.Mutex
	view.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, _ string, apply func() error) error {
		lock.Lock()
		defer lock.Unlock()
		return apply()
	}))
	writerPeerChange(t, f, ws, 1)
	forgetColdPublications(view.metadataResidency, ws)
	before := residentReloadFulls.Load()
	const writes = 20
	errs := make([]error, writes)
	start := make(chan struct{})
	var group sync.WaitGroup
	for i := range writes {
		group.Add(1)
		go func() {
			defer group.Done()
			<-start
			errs[i] = lockedWrite(t.Context(), view, ws, fmt.Sprintf("burst-%d", i), f.data.Viewer)
		}()
	}
	close(start)
	group.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("write %d: %v", i, err)
		}
	}
	if full := residentReloadFulls.Load() - before; full < 1 || full > 2 {
		t.Errorf("%d writes rebuilt the workspace %d times", writes, full)
	}
	budget := view.metadataResidency.work
	if budget.used != 0 || budget.peak > budget.limit {
		t.Errorf("metadata work: used=%d peak=%d limit=%d", budget.used, budget.peak, budget.limit)
	}
	t.Logf("metadata work peak=%d MiB of %d MiB", budget.peak>>20, budget.limit>>20)
	var events int
	if err := f.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='team_member.updated' AND aggregate_id LIKE 'burst-%'", f.data.Workspace.ID).Scan(&events); err != nil || events != writes {
		t.Errorf("committed %d of %d writes: %v", events, writes, err)
	}
	coldIncrementalAssertExact(t, f, view, ws, "burst")
}

// Creating a team and then changing something else is one user's ordinary
// sequence, whatever this server has loaded.
func TestLockedWriteAfterTeamCreate(t *testing.T) {
	for _, mode := range []string{"current", "behind", "no-base", "current-single", "behind-single"} {
		t.Run(mode, func(t *testing.T) {
			f, view, ws := coldIncrementalFixture(t)
			single := mode == "current-single" || mode == "behind-single"
			if !single {
				view.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, _ string, apply func() error) error { return apply() }))
			}
			if mode != "current" && mode != "current-single" {
				writerPeerChange(t, f, ws, 1)
			}
			if mode == "no-base" {
				forgetColdPublications(view.metadataResidency, ws)
			}
			const teamID = "team-then-write"
			ctx := ContextWithActor(t.Context(), f.data.Viewer)
			createTeamForTest(t, ctx, view, ws, teamID, "THENWR")
			served := func(stage string) {
				t.Helper()
				data, ok, err := view.WorkspaceMetadataScoped(ctx, ws, MetadataRecordScope{Read: []RecordKey{{Kind: "teams", ID: teamID}}})
				if err != nil || !ok || !slices.ContainsFunc(data.Teams, func(team domain.Team) bool { return team.ID == teamID }) {
					t.Fatalf("%s: the creator does not get the team: found=%t %v", stage, ok, err)
				}
			}
			served("after creation")
			if err := lockedWrite(ctx, view, ws, teamID, f.data.Viewer); err != nil {
				t.Fatalf("write after creation: %v", err)
			}
			served("after the write")
			if single {
				// Nothing checks the copy before a write without a coordinator.
				if err := view.RefreshInstalledMetadataSource(ctx, ws); err != nil {
					t.Fatal(err)
				}
			}
			coldIncrementalAssertExact(t, f, view, ws, mode)
		})
	}
}

func createTeamForTest(t *testing.T, ctx context.Context, view *SQLiteStore, ws, id, key string) {
	t.Helper()
	if err := view.CreateTeamRecords(ctx, ws, nil, TeamCreateWrite{TeamID: id}, func(data *domain.Bootstrap) error {
		data.Teams = append(data.Teams, domain.Team{ID: id, Name: id, Key: key})
		data.TeamSettings[id] = bulkTeamSettings(id)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// A team that committed without reaching the copy is loaded before the next
// read, also when the copy already missed other servers' changes.
func TestTeamCreateInstallFailureIsUnpublished(t *testing.T) {
	for _, mode := range []string{"current", "behind"} {
		t.Run(mode, func(t *testing.T) {
			f, view, ws := coldIncrementalFixture(t)
			ctx := ContextWithActor(t.Context(), f.data.Viewer)
			if mode == "behind" {
				writerPeerChange(t, f, ws, 1)
				createTeamForTest(t, ctx, view, ws, "team-installed", "INSTLD")
			}
			view.db.commitHooks.Store(&commitHooks{afterCommit: func(tx *sqlTx) {
				// Commit no longer completes the stamp the installation needs.
				delete(tx.metadataCommitStamps, ws)
			}})
			defer view.db.commitHooks.Store(nil)
			createTeamForTest(t, ctx, view, ws, "team-not-installed", "NOTINS")
			view.db.commitHooks.Store(nil)
			assertUnpublishedThenRefreshed(t, f, view, ws)
		})
	}
}
