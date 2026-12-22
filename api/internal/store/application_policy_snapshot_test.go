package store

import (
	"context"
	"slices"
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

// The registration workspace need not have been installed by this replica.
// Every matching registration limits scopes even when the last one is wider.
func TestScaleAppCredentialLivePolicyRegistry(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	config.MaxOpenConns = 1
	f := openJournalScaleDatabase(t, config)
	workspace := f.data.Workspace.URLKey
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
	t.Cleanup(func() {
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
	check := func(scopes ...string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		before := view.MetadataWorkUsedForTesting()
		snapshot, err := view.BeginIssueReadSnapshot(ctx, workspace)
		if err != nil {
			t.Fatal(err)
		}
		defer snapshot.Close()
		app, err := view.BeginApplicationAccessRead(snapshot.Context(), lookup, "user")
		if err != nil {
			t.Fatal(err)
		}
		if !app.User.Active || app.User.Name != "second" || !slices.Equal(app.User.AppScopes, scopes) {
			t.Errorf("unexpected registry intersection: active=%t scopes=%v", app.User.Active, app.User.AppScopes)
		}
		app.Close()
		snapshot.Close()
		if after := view.MetadataWorkUsedForTesting(); after != before {
			t.Errorf("work leaked: %d -> %d", before, after)
		}
	}
	write(false, []string{"read"})
	check("read")
	write(true, nil)
	check()
}
