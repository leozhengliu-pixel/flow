package store

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// Keep the reader's installed directory unchanged across a committed privacy
// change. Both the live credential and the request snapshot must lose access.
func TestScaleAppCredentialLivePolicyDuringPeerLag(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	config.MaxOpenConns = 1
	f := openJournalScaleDatabase(t, config)
	workspace := f.data.Workspace.URLKey
	parent, child, explicit := idgen.New("parent-"), idgen.New("child-"), f.data.Teams[0].ID
	cold := WithMetadataFields(WithColdWork(t.Context(), "application team policy fixture"), "teams", "teamSettings")
	if err := f.MutateWorkspace(cold, workspace, "test.app_policy_seed", "", nil, func(data *domain.Bootstrap) error {
		data.Teams = append(data.Teams, domain.Team{ID: parent, Key: "APPARENT", Name: "Parent"}, domain.Team{ID: child, Key: "APCHILD", Name: "Child"})
		data.Teams[0].Private = true
		if data.TeamSettings == nil {
			data.TeamSettings = make(map[string]domain.TeamSettings)
		}
		data.TeamSettings[child] = domain.TeamSettings{TeamID: child, ParentTeamID: parent}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	app, err := f.InstallApplication(ContextWithActor(t.Context(), f.data.Viewer), workspace, domain.ApplicationInstallation{
		Name: "Public team reader", ClientID: idgen.New("app-policy-"), Active: true, InstalledBy: f.data.Viewer.ID,
		AllPublicTeams: true, TeamIDs: []string{explicit}, Scopes: []string{"read"},
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		output, err := f.BeginMetadataJSONRead(ctx)
		if err != nil {
			t.Error(err)
			return
		}
		defer output.Close()
		ctx = output.Context(ctx)
		if err := f.ErasePersonFromWorkspace(ctx, workspace, app.UserID); err != nil {
			t.Error(err)
		}
		if err := f.EraseAccount(ctx, app.UserID); err != nil {
			t.Error(err)
		}
	})
	view, err := f.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer view.releaseMetadataLogicalSources()
	key := domain.APIKey{CreatorID: app.UserID, OAuthClientID: app.ClientID, SecretHash: "fixture", Scopes: []string{"read"}, TeamRestriction: "application"}
	check := func(public bool) {
		t.Helper()
		ctx, cancel := context.WithTimeout(scaleResourceOutputContext(t), 15*time.Second)
		defer cancel()
		grants := func(label string, teams []string) {
			t.Helper()
			if slices.Contains(teams, parent) != public || slices.Contains(teams, child) != public || !slices.Contains(teams, explicit) {
				t.Errorf("%s: public=%t, parent=%t child=%t explicit=%t", label, public, slices.Contains(teams, parent), slices.Contains(teams, child), slices.Contains(teams, explicit))
			}
		}
		result, err := view.checkLiveKeyRecord(ctx, APIKeyAuthentication{Key: key}, workspace, key.SecretHash, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		grants("key", result.Key.TeamIDs)
		grants("actor", result.User.AppTeamIDs)
		_, unpinned, err := view.IssueQueryAccess(ctx, workspace, app.UserID)
		if err != nil {
			t.Fatal(err)
		}
		grants("live issues", unpinned.VisibleTeamIDs)
		read, err := view.BeginIssueReadSnapshot(ctx, workspace)
		if err != nil {
			t.Fatal(err)
		}
		defer read.Close()
		_, access, err := view.IssueQueryAccess(read.Context(), workspace, app.UserID)
		if err != nil {
			t.Fatal(err)
		}
		grants("issues", access.VisibleTeamIDs)
		if _, err := read.End(); err != nil {
			t.Fatal(err)
		}
		if err := read.Validate(); err != nil {
			t.Fatal(err)
		}
	}
	check(true)
	if err := f.MutateWorkspace(cold, workspace, "test.app_policy_private", "", nil, func(data *domain.Bootstrap) error {
		for i := range data.Teams {
			if data.Teams[i].ID == parent {
				data.Teams[i].Private = true
				return nil
			}
		}
		t.Fatal("missing parent")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	check(false)
}

// A replica discovers new registrations through its installed directories or a pending refresh.
// Every matching registration limits scopes even when the last one is wider.
func TestScaleAppCredentialLivePolicyRegistry(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	config.MaxOpenConns = 1
	f := openJournalScaleDatabase(t, config)
	workspace := f.data.Workspace.URLKey
	peer, err := OpenDatabaseContext(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	peer.SetWorkspaceCoordinator(retryCoordinator{})
	// The canonical JSON encoder escapes '&', so the inline client cannot
	// be found by searching only for its decoded bytes.
	client := idgen.New("flow_client_snapshot-&")
	lookup := scaleApplicationAccessRow(t, f, workspace, string(mustMarshalScaleApplication(t, domain.ApplicationInstallation{
		UserID: "app_test", ClientID: client, WorkspaceKey: workspace, Active: true, AllPublicTeams: true, Scopes: []string{"read", "write"},
	})))
	view, err := f.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer view.releaseMetadataLogicalSources()
	registry, err := f.CreateWorkspace(ContextWithActor(t.Context(), f.data.Viewer), "Application registry", idgen.New("registry-"), "us")
	if err != nil {
		t.Fatal(err)
	}
	deleted := false
	t.Cleanup(func() {
		if deleted {
			return
		}
		if err := f.DeleteWorkspace(context.Background(), registry.Workspace.URLKey); err != nil {
			t.Error(err)
		}
	})
	write := func(inline bool, first []string) {
		t.Helper()
		second := "second"
		if inline {
			second = "first"
		}
		if err := f.MutateWorkspace(WithMetadataFields(WithColdWork(t.Context(), "application registry fixture"), "oauthApplications"), registry.Workspace.URLKey, "test.app_registry", "", nil, func(data *domain.Bootstrap) error {
			data.OAuthApplications = []domain.OAuthApplication{
				{ID: "first", Name: "first", ClientID: client, Scopes: first},
				{ID: second, Name: "second", ClientID: client, Scopes: []string{"read", "write"}},
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	check := func(view *SQLiteStore, active bool, scopes ...string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		before := view.MetadataWorkUsedForTesting()
		read := func(ctx context.Context) {
			t.Helper()
			app, err := view.BeginApplicationAccessRead(ctx, lookup, "user")
			if err != nil {
				t.Fatal(err)
			}
			defer app.Close()
			if app.User.Active != active || active && (app.User.Name != "second" || !slices.Equal(app.User.AppScopes, scopes)) {
				t.Errorf("unexpected registry intersection: active=%t scopes=%v", app.User.Active, app.User.AppScopes)
			}
		}
		read(WithLiveApplicationPolicy(ctx))
		snapshot, err := view.BeginIssueReadSnapshot(ctx, workspace)
		if err != nil {
			t.Fatal(err)
		}
		defer snapshot.Close()
		read(snapshot.Context())
		snapshot.Close()
		if after := view.MetadataWorkUsedForTesting(); after != before {
			t.Errorf("work leaked: %d -> %d", before, after)
		}
	}
	key := registry.Workspace.URLKey
	lag, err := f.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace, key)
	if err != nil {
		t.Fatal(err)
	}
	defer lag.releaseMetadataLogicalSources()
	write(false, []string{"read", "write"})
	check(view, false) // Unknown workspace.
	check(lag, false)  // Installed before the addition, with no announcement.
	source := lag.metadataResidency.logical[key]
	if source == nil || source.behind.Load() {
		t.Fatal("expected an installed directory before the announcement")
	}
	lag.MarkSubscriptionGap()
	check(lag, true, "read", "write")
	lag.metadataResidency.unpublished.Delete(key)
	source.behind.Store(true)
	check(lag, true, "read", "write")
	source.behind.Store(false)
	lag.metadataResidency.mu.Lock()
	lag.metadataResidency.markUnpublishedLocked(key, unpublishedWrite{open: true})
	lag.metadataResidency.mu.Unlock()
	check(lag, true, "read", "write")

	if err := peer.ReloadWorkspace(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	check(peer, true, "read", "write")
	installed, err := peer.retainMetadataLogicalSource(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	defer installed.Release()
	write(false, []string{"read"})
	check(peer, true, "read")
	write(true, nil) // Duplicate IDs force inline storage with an escaped client.
	check(view, false)
	view.workspaces[key] = domain.Bootstrap{Workspace: registry.Workspace}
	check(view, true) // Known, with no installed source.
	check(lag, true)
	check(peer, true)
	if err := f.MutateWorkspace(WithMetadataFields(WithColdWork(t.Context(), "remove registrations"), "oauthApplications"), key, "test.remove_registry", "", nil, func(data *domain.Bootstrap) error {
		data.OAuthApplications = nil
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	check(peer, false)
	write(false, []string{"read"})
	check(peer, true, "read")
	if err := f.DeleteWorkspace(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	deleted = true
	check(peer, false)
	got, err := peer.retainMetadataLogicalSource(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	defer got.Release()
	if _, marked := peer.metadataResidency.unpublished.Load(key); got != installed || got.behind.Load() || marked {
		t.Fatal("serving replica did not keep its original registration source")
	}
	// Home participates even when its installed directory predates the addition.
	if err := f.MutateWorkspace(WithMetadataFields(WithColdWork(t.Context(), "home registration"), "oauthApplications"), workspace, "test.home_registry", "", nil, func(data *domain.Bootstrap) error {
		data.OAuthApplications = []domain.OAuthApplication{{ID: "home", Name: "second", ClientID: client, Scopes: []string{"read"}}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	check(view, true, "read")
}

// Under READ COMMITTED, an unrelated workspace collected by snapshotRegistry
// can be deleted before registryAt reads it. App-keyed project resource writes
// must retry instead of propagating sql.ErrNoRows as an internal error.
func TestScaleAppCredentialDeletedRegistryWorkspaceRetries(t *testing.T) {
	f, _, workspace := coldIncrementalFixture(t)
	if f.dialect == "sqlite" {
		t.Skip("SQLite transactions use a fixed snapshot")
	}
	const projectID = "ci-project-05"
	teamID := f.data.Teams[0].ID
	if err := f.MutateWorkspace(WithMetadataFields(WithColdWork(t.Context(), "assign project team"), "projects"), workspace, "test.project_team", projectID, nil, func(data *domain.Bootstrap) error {
		for i := range data.Projects {
			if data.Projects[i].ID == projectID {
				data.Projects[i].TeamIDs = []string{teamID}
				return nil
			}
		}
		t.Fatal("missing fixture project")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	app, err := f.InstallApplication(ContextWithActor(t.Context(), f.data.Viewer), workspace, domain.ApplicationInstallation{
		Name: "Project resource app", ClientID: idgen.New("app-res-"), Active: true, InstalledBy: f.data.Viewer.ID,
		AllPublicTeams: true, TeamIDs: []string{teamID}, Scopes: []string{"read", "write"},
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		output, err := f.BeginMetadataJSONRead(ctx)
		if err != nil {
			t.Error(err)
			return
		}
		defer output.Close()
		ctx = output.Context(ctx)
		if err := f.ErasePersonFromWorkspace(ctx, workspace, app.UserID); err != nil {
			t.Error(err)
		}
		if err := f.EraseAccount(ctx, app.UserID); err != nil {
			t.Error(err)
		}
	})
	storedKey := domain.APIKey{
		ID: idgen.New("key-"), CreatorID: app.UserID, Actor: "app",
		OAuthClientID: app.ClientID, SecretHash: "fixture-hash",
		Scopes: []string{"read", "write"}, TeamRestriction: "application",
	}
	tx := beginFenceTx(t, f.SQLiteStore)
	journalScalePut(t, tx, workspace, "apiKeys", storedKey.ID, storedKey)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	other, err := f.CreateWorkspace(ContextWithActor(t.Context(), f.data.Viewer), "Deleted registry workspace", idgen.New("deleted-reg-"), "us")
	if err != nil {
		t.Fatal(err)
	}
	otherKey := other.Workspace.URLKey
	deleted := false
	t.Cleanup(func() {
		if !deleted {
			if err := f.DeleteWorkspace(context.Background(), otherKey); err != nil {
				t.Error(err)
			}
		}
	})
	if err := f.MutateWorkspace(WithMetadataFields(WithColdWork(t.Context(), "seed unrelated oauth app"), "oauthApplications"), otherKey, "test.unrelated_oauth", "", nil, func(data *domain.Bootstrap) error {
		data.OAuthApplications = []domain.OAuthApplication{{ID: "unrelated", Name: "Unrelated", ClientID: idgen.New("other-client-"), Scopes: []string{"read"}}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view, err := f.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(view.releaseMetadataLogicalSources)
	view.metadataResidency.requireCoverage = true
	if err := view.ReloadWorkspace(t.Context(), workspace); err != nil {
		t.Fatal(err)
	}
	// A known workspace still awaiting its source needs the live split check.
	view.workspaces[otherKey] = domain.Bootstrap{Workspace: other.Workspace}
	approved := func(*domain.Bootstrap, string, []string) bool { return true }
	live, err := view.APIKeyAuthenticationByID(scaleResourceOutputContext(t), workspace, storedKey.ID, approved)
	if err != nil {
		t.Fatal(err)
	}
	ctx := ContextWithActor(scaleResourceOutputContext(t), live.User)
	ctx = WithProjectResourceCredential(ctx, live.Key, approved)
	ctx = WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
		if deleted || !strings.Contains(q, "SELECT LENGTH(data) FROM workspace_states") || len(args) == 0 || args[0] != otherKey {
			return
		}
		deleted = true
		if err := f.DeleteWorkspace(t.Context(), otherKey); err != nil {
			t.Errorf("delete unrelated workspace: %v", err)
		}
	})
	if err := pointProjectAdd(ctx, view, workspace, projectID, "after-delete", nil); err != nil {
		t.Fatalf("app-keyed project resource write failed after unrelated workspace deletion: %v", err)
	}
	if !deleted {
		t.Fatal("unrelated workspace deletion hook did not fire")
	}
	requirePointResources(t, documentPointStoredProject(t, f, projectID), "after-delete")
}

func TestApplicationRegistryRename(t *testing.T) {
	testApplicationRegistryChange(t, false)
}

func TestApplicationRegistryRecreation(t *testing.T) {
	testApplicationRegistryChange(t, true)
}

// Keep SQL before the change on the writer and memory before it on the peer.
// The same registration limits one installation and is the sole grant for another.
func testApplicationRegistryChange(t *testing.T, recreate bool) {
	t.Helper()
	config := journalScaleDatabaseConfig(t)
	f := openJournalScaleDatabase(t, config)
	f.SetWorkspaceCoordinator(retryCoordinator{})
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	home := f.data.Workspace.URLKey
	registry, err := f.CreateWorkspace(ContextWithActor(ctx, f.data.Viewer), "Registry", idgen.New("aaa-registry-"), "us")
	if err != nil {
		t.Fatal(err)
	}
	old := registry.Workspace.URLKey
	key := old
	t.Cleanup(func() {
		if key == "" {
			return
		}
		if err := f.DeleteWorkspace(context.Background(), key); err != nil {
			t.Error(err)
		}
	})
	shared, only := idgen.New("flow_client_shared-"), idgen.New("flow_client_only-")
	seed := func(key string, apps ...domain.OAuthApplication) {
		t.Helper()
		cold := WithMetadataFields(WithColdWork(ctx, "registration change fixture"), "oauthApplications")
		if err := f.MutateWorkspace(cold, key, "test.registry_rename", "", nil, func(data *domain.Bootstrap) error {
			data.OAuthApplications = apps
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	seed(home, domain.OAuthApplication{ID: "wide", Name: "Home", ClientID: shared, Scopes: []string{"read", "write"}})
	register := func(name string) {
		t.Helper()
		seed(old, domain.OAuthApplication{ID: "narrow", Name: name, ClientID: shared, Scopes: []string{"read"}},
			domain.OAuthApplication{ID: "only", Name: name, ClientID: only, Scopes: []string{"read"}})
	}
	register("Registry")
	peer, err := OpenDatabaseContext(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	peer.SetWorkspaceCoordinator(retryCoordinator{})
	if err := peer.ReloadWorkspace(ctx, old); err != nil {
		t.Fatal(err)
	}
	install := func(client, workspace string) string {
		return scaleApplicationAccessRow(t, f, home, string(mustMarshalScaleApplication(t, domain.ApplicationInstallation{
			UserID: "app_registry", ClientID: client, WorkspaceKey: workspace, Active: true, AllPublicTeams: true, Scopes: []string{"read", "write"},
		})))
	}
	wide, sole := install(shared, home), install(only, home)
	if f.dialect == "postgres" {
		bad := install(shared, home+"\x00")
		app, err := f.BeginApplicationAccessRead(WithLiveApplicationPolicy(ctx), bad, "user")
		if app != nil {
			app.Close()
		}
		if !errors.Is(err, ErrAuthForbidden) {
			t.Fatalf("invalid home key: %v", err)
		}
	}
	before, err := f.BeginIssueReadSnapshot(ctx, home)
	if err != nil {
		t.Fatal(err)
	}
	defer before.Close()
	wantQueries := 1
	peerWide, peerSole := "Registry", "Registry"
	if recreate {
		if err := f.DeleteWorkspace(ctx, old); err != nil {
			t.Fatal(err)
		}
		key = ""
		next, err := f.CreateWorkspace(ContextWithActor(ctx, f.data.Viewer), "Replacement", old, "us")
		if err != nil {
			t.Fatal(err)
		}
		key = next.Workspace.URLKey
		if key != old || next.Workspace.ID == registry.Workspace.ID {
			t.Fatal("expected a new identity under the same key")
		}
		register("Replacement")
		if f.MustWorkspaceID(key) != next.Workspace.ID || peer.MustWorkspaceID(key) != registry.Workspace.ID {
			t.Fatal("expected only the writer to know the replacement")
		}
		wantQueries = 2
		peerWide, peerSole = "Home", "Replacement"
	} else {
		// The old key sorts before home and the new key after it.
		next := registry.Workspace
		next.URLKey = idgen.New("zzz-registry-")
		if _, err := f.UpdateWorkspace(ctx, old, next); err != nil {
			t.Fatal(err)
		}
		key = next.URLKey
		if f.HasWorkspace(old) || !f.HasWorkspace(key) || !peer.HasWorkspace(old) || peer.HasWorkspace(key) {
			t.Fatal("expected the new key only on the writer and the old key only on the peer")
		}
	}
	if stamp, err := readMetadataStamp(ctx, before.tx, old); err != nil || stamp.workspaceID != registry.Workspace.ID {
		t.Fatalf("expected the original workspace in the pinned snapshot: %v", err)
	}
	check := func(t *testing.T, ctx context.Context, s *SQLiteStore, lookup, name string) {
		t.Helper()
		queries := 0
		ctx = WithSQLStatementObserver(ctx, func(q string) {
			if strings.Contains(q, registryPlanMatch) {
				queries++
			}
		})
		app, err := s.BeginApplicationAccessRead(ctx, lookup, "user")
		if err != nil {
			t.Fatal(err)
		}
		defer app.Close()
		if !app.User.Active || app.User.Name != name || !slices.Equal(app.User.AppScopes, []string{"read"}) {
			t.Errorf("expected active read-only %s, got active=%t name=%s scopes=%v", name, app.User.Active, app.User.Name, app.User.AppScopes)
		}
		if queries != wantQueries {
			t.Errorf("registry statements = %d, want %d", queries, wantQueries)
		}
	}
	t.Run("pinned", func(t *testing.T) {
		check(t, before.Context(), f.SQLiteStore, wide, "Home")
		check(t, before.Context(), f.SQLiteStore, sole, "Registry")
	})
	t.Run("marked", func(t *testing.T) {
		peer.markUnpublished(old)
		defer peer.metadataResidency.unpublished.Delete(old)
		check(t, WithLiveApplicationPolicy(ctx), peer, wide, peerWide)
		check(t, WithLiveApplicationPolicy(ctx), peer, sole, peerSole)
	})
	t.Run("peer", func(t *testing.T) {
		check(t, WithLiveApplicationPolicy(ctx), peer, wide, peerWide)
		check(t, WithLiveApplicationPolicy(ctx), peer, sole, peerSole)
	})
}
