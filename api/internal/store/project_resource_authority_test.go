package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestPointProjectResourceTeamAuthority(t *testing.T) {
	for _, mode := range []string{"role", "team"} {
		t.Run(mode, func(t *testing.T) {
			f, view, workspace := coldIncrementalFixture(t)
			const id = "ci-project-05"
			const team = "resource-public"
			ctx := ContextWithActor(t.Context(), f.data.Viewer)
			tx := beginFenceTx(t, f.SQLiteStore)
			journalScalePut(t, tx, workspace, "teams", team, domain.Team{ID: team, Name: "Public", Key: "PUB"})
			journalScalePut(t, tx, workspace, "teamSettings", team, domain.TeamSettings{TeamID: team, Access: "public"})
			journalScalePut(t, tx, workspace, "projects", id, domain.Project{ID: id, TeamIDs: []string{team}})
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			var callbacks, events int
			view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) { events++ })
			err := pointProjectAdd(ctx, view, workspace, id, "not-visible", func() error {
				callbacks++
				if callbacks != 1 {
					t.Fatal("reran resource callback after losing access")
				}
				tx := beginFenceTx(t, f.SQLiteStore)
				if mode == "role" {
					if _, err := tx.ExecContext(ctx, "UPDATE workspace_memberships SET role='guest' WHERE workspace_id=? AND user_id=?", f.data.Workspace.ID, f.data.Viewer.ID); err != nil {
						return err
					}
				} else {
					journalScalePut(t, tx, workspace, "teamSettings", team, domain.TeamSettings{TeamID: team, Access: "private"})
				}
				return tx.Commit()
			})
			if callbacks != 1 || events != 0 || !errors.Is(err, ErrAuthForbidden) {
				t.Fatalf("callbacks=%d events=%d err=%v", callbacks, events, err)
			}
			requirePointResources(t, documentPointStoredProject(t, f, id))
		})
	}
}

func TestPointProjectResourceRequiresVersion(t *testing.T) {
	f, view, workspace := coldIncrementalFixture(t)
	const id = "ci-project-05"
	predicate, args := recordFencePredicate(workspace, []RecordKey{{"projects", id}}, f.dialect == "sqlite")
	if _, err := f.db.ExecContext(t.Context(), "DELETE FROM record_versions WHERE "+predicate, args...); err != nil {
		t.Fatal(err)
	}
	if err := pointProjectAdd(t.Context(), view, workspace, id, "denied", func() error {
		t.Fatal("unversioned canonical record reached callback")
		return nil
	}); !errors.Is(err, ErrRecordJournalCoverage) {
		t.Fatalf("missing version: %v", err)
	}
	requirePointResources(t, documentPointStoredProject(t, f, id))
}

func TestPointProjectResourceInitialEpoch(t *testing.T) {
	f, view, workspace := coldIncrementalFixture(t)
	const id = "ci-project-05"
	ctx := ContextWithActor(t.Context(), f.data.Viewer)
	if _, err := f.db.ExecContext(ctx, "DELETE FROM workspace_authz_epochs WHERE workspace_id=?", f.data.Workspace.ID); err != nil {
		t.Fatal(err)
	}
	if err := pointProjectAdd(ctx, view, workspace, id, "allowed", nil); err != nil {
		t.Fatal(err)
	}
	var epoch int64
	if err := f.db.QueryRowContext(ctx, "SELECT epoch FROM workspace_authz_epochs WHERE workspace_id=?", f.data.Workspace.ID).Scan(&epoch); err != nil || epoch != 0 {
		t.Fatalf("initial epoch=%d err=%v", epoch, err)
	}
	requirePointResources(t, documentPointStoredProject(t, f, id), "allowed")
}

func TestPointProjectResourceKeyRevoked(t *testing.T) {
	f, _, workspace := coldIncrementalFixture(t)
	const id = "ci-project-05"
	key := domain.APIKey{ID: "resource-key", CreatorID: f.data.Viewer.ID, Actor: "user", SecretHash: "test-hash", Scopes: []string{"write"}}
	tx := beginFenceTx(t, f.SQLiteStore)
	journalScalePut(t, tx, workspace, "apiKeys", key.ID, key)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	view := coldIncrementalReloadedView(t, f, workspace)
	ctx := ContextWithActor(t.Context(), f.data.Viewer)
	ctx = WithProjectResourceCredential(ctx, key, func(*domain.Bootstrap, string, []string) bool { return true })
	var callbacks, events int
	view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) { events++ })
	err := pointProjectAdd(ctx, view, workspace, id, "revoked", func() error {
		callbacks++
		if callbacks != 1 {
			t.Fatal("replayed callback with revoked credential")
		}
		at := time.Now().UTC()
		key.RevokedAt = &at
		tx := beginFenceTx(t, f.SQLiteStore)
		journalScalePut(t, tx, workspace, "apiKeys", key.ID, key)
		return tx.Commit()
	})
	if callbacks != 1 || events != 0 || !errors.Is(err, ErrAuthForbidden) {
		t.Fatalf("callbacks=%d events=%d err=%v", callbacks, events, err)
	}
	requirePointResources(t, documentPointStoredProject(t, f, id))
}

func TestPointProjectResourceSessionRevoked(t *testing.T) {
	f, view, workspace := coldIncrementalFixture(t)
	const id = "ci-project-05"
	_, token, err := f.createSession(t.Context(), f.data.Viewer)
	if err != nil {
		t.Fatal(err)
	}
	ctx := WithProjectResourceSession(ContextWithActor(t.Context(), f.data.Viewer), token, allowProjectFixtureMethod)
	var callbacks, events int
	view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) { events++ })
	err = pointProjectAdd(ctx, view, workspace, id, "revoked", func() error {
		callbacks++
		if callbacks != 1 {
			t.Fatal("replayed callback after logout")
		}
		return f.Logout(t.Context(), token)
	})
	if callbacks != 1 || events != 0 || !errors.Is(err, ErrAuthForbidden) {
		t.Fatalf("callbacks=%d events=%d err=%v", callbacks, events, err)
	}
	requirePointResources(t, documentPointStoredProject(t, f, id))
}

// A grant may be installed in one workspace while the registration lives
// elsewhere. Only the registration's workspace advances its policy epoch.
func pointProjectApplicationFixture(t *testing.T) (context.Context, scaleFixture, *SQLiteStore, string, func() error) {
	t.Helper()
	f, _, workspace := coldIncrementalFixture(t)
	ctx := ContextWithActor(t.Context(), f.data.Viewer)
	other, err := f.CreateWorkspace(ctx, "Resource policy fixture", idgen.New("resource-policy-"), "us")
	if err != nil {
		t.Fatal(err)
	}
	home := other.Workspace.URLKey
	t.Cleanup(func() {
		if err := f.DeleteWorkspace(context.Background(), home); err != nil {
			t.Error(err)
		}
	})
	app := domain.OAuthApplication{ID: idgen.New("app-"), ClientID: idgen.New("flow_client_"), Name: "Project fixture", Scopes: []string{"read", "write"}}
	key := domain.APIKey{ID: "resource-home", CreatorID: f.data.Viewer.ID, Actor: "user", SecretHash: "fixture", Scopes: []string{"write"}, OAuthClientID: app.ClientID, AuthorizationID: "resource-grant"}
	tx := beginFenceTx(t, f.SQLiteStore)
	journalScalePut(t, tx, home, "oauthApplications", app.ID, app)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	tx = beginFenceTx(t, f.SQLiteStore)
	grant := domain.OAuthAuthorization{ID: key.AuthorizationID, ClientID: app.ClientID, UserID: key.CreatorID, Scopes: key.Scopes}
	journalScalePut(t, tx, workspace, "oauthAuthorizations", grant.ID, grant)
	journalScalePut(t, tx, workspace, "apiKeys", key.ID, key)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	view, err := f.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace, home)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(view.releaseMetadataLogicalSources)
	view.metadataResidency.requireCoverage = true
	for _, w := range []string{workspace, home} {
		if err := view.ReloadWorkspace(t.Context(), w); err != nil {
			t.Fatal(err)
		}
	}
	ctx = WithProjectResourceCredential(ctx, key, func(*domain.Bootstrap, string, []string) bool { return true })
	return ctx, f, view, workspace, func() error {
		app.Scopes = []string{"read"}
		tx := beginFenceTx(t, f.SQLiteStore)
		journalScalePut(t, tx, home, "oauthApplications", app.ID, app)
		return tx.Commit()
	}
}
func TestPointProjectResourceApplicationHome(t *testing.T) {
	ctx, f, view, workspace, revoke := pointProjectApplicationFixture(t)
	const project = "ci-project-05"
	if err := pointProjectAdd(ctx, view, workspace, project, "first", nil); err != nil {
		t.Fatal(err)
	}
	var callbacks, events int
	view.SetRealtimeSink(func(_ string, _ domain.RealtimeEvent) { events++ })
	err := pointProjectAdd(ctx, view, workspace, project, "second", func() error {
		callbacks++
		if callbacks != 1 {
			t.Fatal("unexpected second callback")
		}
		return revoke()
	})
	if callbacks != 1 || events != 0 || !errors.Is(err, ErrAuthForbidden) {
		t.Fatalf("callbacks=%d events=%d err=%v", callbacks, events, err)
	}
	requirePointResources(t, documentPointStoredProject(t, f, project), "first")
}
