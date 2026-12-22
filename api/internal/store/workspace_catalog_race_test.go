package store

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// Creating or deleting one workspace depends on that workspace's rows alone.
// Writers of other workspaces must not refuse it, nor may this server's copy
// of the catalog, which other servers' creations and deletions leave behind.
func TestWorkspaceCatalogIgnoresOtherWriters(t *testing.T) {
	f, view, busy := coldIncrementalFixture(t)
	peer := coldIncrementalReloadedView(t, f, busy)
	coordinator := scaleColdWriteCoordinator(func(_ context.Context, _ string, apply func() error) error { return apply() })
	var published []string
	view.SetRealtimeSink(func(key string, event domain.RealtimeEvent) {
		if event.Type == "workspace.created" || event.Type == "workspace.deleted" {
			published = append(published, event.Type+" "+key+" "+event.AggregateID)
		}
	})
	for _, repo := range []*SQLiteStore{view, peer} {
		repo.SetWorkspaceCoordinator(coordinator)
	}
	actor := ContextWithActor(t.Context(), f.data.Viewer)
	// Another writer on this server finishes during every scan of the catalog.
	ctx := WithSQLStatementObserver(actor, func(query string) {
		if strings.Contains(query, "COUNT(*) FROM workspace_states") && view.writeMu.TryLock() {
			view.writeMu.Unlock()
		}
	})
	key := func(name string) string { return idgen.New(name + "-") }
	served := func(repo *SQLiteStore, workspace domain.Workspace) {
		t.Helper()
		if stored, ok := repo.storedWorkspace(workspace.URLKey); !ok || stored.Workspace.ID != workspace.ID || !repo.InstalledWorkspaceForTesting(workspace.URLKey) {
			t.Fatalf("%s serves %q (found=%v), want %q", workspace.URLKey, stored.Workspace.ID, ok, workspace.ID)
		}
	}

	own, err := view.CreateWorkspace(ctx, "Own", key("own"), "us")
	if err != nil {
		t.Fatalf("create during other writes: %v", err)
	}
	served(view, own.Workspace)

	// This server has not installed the peer's workspace.
	remote, err := peer.CreateWorkspace(actor, "Remote", key("remote"), "us")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := view.CreateWorkspace(ctx, "Duplicate", remote.Workspace.URLKey, "us"); !errors.Is(err, ErrWorkspaceKeyTaken) {
		t.Fatalf("a key another server gave away: %v", err)
	}
	if err := view.DeleteWorkspace(ctx, remote.Workspace.URLKey); err != nil {
		t.Fatalf("delete a workspace not installed here: %v", err)
	}
	if _, err := view.WorkspaceIDForKey(t.Context(), remote.Workspace.URLKey); !errors.Is(err, ErrAuthForbidden) {
		t.Fatalf("deleted workspace is still stored: %v", err)
	}
	if err := view.DeleteWorkspace(ctx, remote.Workspace.URLKey); err == nil {
		t.Fatal("deleted the same workspace twice")
	}

	// The peer still holds the copy of the workspace deleted above.
	served(peer, remote.Workspace)
	again, err := peer.CreateWorkspace(actor, "Again", remote.Workspace.URLKey, "us")
	if err != nil || again.Workspace.ID == remote.Workspace.ID {
		t.Fatalf("reuse of a deleted workspace's key: id=%q err=%v", again.Workspace.ID, err)
	}
	served(peer, again.Workspace)

	if err := peer.DeleteWorkspace(actor, again.Workspace.URLKey); err != nil {
		t.Fatal(err)
	}

	if err := view.DeleteWorkspace(ctx, own.Workspace.URLKey); err != nil {
		t.Fatalf("delete during other writes: %v", err)
	}
	if _, ok := view.storedWorkspace(own.Workspace.URLKey); ok || view.InstalledWorkspaceForTesting(own.Workspace.URLKey) {
		t.Fatal("deleted workspace is still served")
	}
	want := []string{
		"workspace.created " + own.Workspace.URLKey + " " + own.Workspace.ID,
		"workspace.deleted " + remote.Workspace.URLKey + " " + remote.Workspace.ID,
		"workspace.deleted " + own.Workspace.URLKey + " " + own.Workspace.ID,
	}
	if !slices.Equal(published, want) {
		t.Fatalf("published %q, want %q", published, want)
	}
}

// A writer of the workspace locks its memberships before the workspace. The
// deletion does too, so either waits for the other and none is a victim.
func TestWorkspaceDeletionWaitsForWriters(t *testing.T) {
	for _, mode := range []string{"rows", "membership", "deletion-first"} {
		t.Run(mode, func(t *testing.T) {
			f, view, busy := coldIncrementalFixture(t)
			if f.dialect == "sqlite" {
				t.Skip("one transaction writes at a time")
			}
			peer := coldIncrementalReloadedView(t, f, busy)
			ctx := ContextWithActor(t.Context(), f.data.Viewer)
			created, err := view.CreateWorkspace(ctx, "Busy", idgen.New("busy-"), "us")
			if err != nil {
				t.Fatal(err)
			}
			workspace, teamID := created.Workspace, created.Teams[0].ID
			held, release := make(chan struct{}), make(chan struct{})
			deleted, written, finished := make(chan error, 1), make(chan error, 1), make(chan struct{})
			remove := func(ctx context.Context) {
				deleted <- peer.DeleteWorkspace(ctx, workspace.URLKey)
				close(finished)
			}
			var hold sync.Once
			wait := func() { hold.Do(func() { close(held); <-release }) }
			switch mode {
			case "rows":
				tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				if err := lockRows(ctx, tx, "SELECT user_id FROM workspace_memberships WHERE workspace_id=? FOR UPDATE", workspace.ID); err != nil {
					t.Fatal(err)
				}
				go remove(ctx)
				if !awaitRowLockWait(t, f.SQLiteStore, finished) {
					t.Fatal("the deletion did not wait for the member")
				}
				err = lockRows(ctx, tx, "SELECT workspace_id FROM workspace_states WHERE workspace_key=? FOR UPDATE", workspace.URLKey)
				if err == nil {
					err = tx.Commit()
				} else {
					_ = tx.Rollback()
				}
				written <- err
			case "membership":
				go func() {
					_, err := view.ChangeTeamMembership(WithTeamMembershipWriteHookForTesting(ctx, wait), TeamMembershipChangeRequest{WorkspaceID: workspace.ID, TeamID: teamID, UserID: f.data.Viewer.ID, Member: true, Role: "owner", Origin: domain.TeamMemberOriginAPI, SetOrigin: true})
					written <- err
				}()
				select {
				case <-held:
				case err := <-written:
					t.Fatalf("the membership change was not held: %v", err)
				}
				go remove(ctx)
				if !awaitRowLockWait(t, f.SQLiteStore, finished) {
					t.Fatal("the deletion did not wait for the membership")
				}
				close(release)
			case "deletion-first":
				go remove(WithSQLStatementObserver(ctx, func(query string) {
					if strings.Contains(query, "DELETE FROM workspace_states") {
						wait()
					}
				}))
				select {
				case <-held:
				case err := <-deleted:
					t.Fatalf("the deletion was not held: %v", err)
				}
				done := make(chan struct{})
				go func() {
					written <- view.CreateTeamRecords(ctx, workspace.URLKey, nil, TeamCreateWrite{TeamID: "team-late"}, func(data *domain.Bootstrap) error {
						data.Teams = append(data.Teams, domain.Team{ID: "team-late", Name: "Late", Key: "LATE"})
						return nil
					})
					close(done)
				}()
				awaitRowLockWait(t, f.SQLiteStore, done)
				close(release)
			}
			if err := <-deleted; err != nil {
				t.Fatalf("deletion: %v", err)
			}
			if err := <-written; err != nil && (mode != "deletion-first" || !errors.Is(err, ErrWorkspaceNotFound)) {
				t.Fatalf("writer: %v", err)
			}
			for _, table := range []string{"workspace_states", "workspace_memberships", "team_memberships"} {
				var rows int
				if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table+" WHERE workspace_id=?", workspace.ID).Scan(&rows); err != nil || rows != 0 {
					t.Fatalf("%s keeps %d rows: %v", table, rows, err)
				}
			}
		})
	}
}
