package store

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestScaleMigrateResidentPolicyReaders(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace := f.data.Workspace.URLKey
	const private, child = "p21-migrate-private", "p21-migrate-child"
	seed := f.data.Teams[0]
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), workspace, "scale_p21.policy_fixture", "", nil, func(data *domain.Bootstrap) error {
		data.Teams = append(data.Teams, domain.Team{ID: private, Key: "Private", Name: "Private", Private: true}, domain.Team{ID: child, Key: "Child", Name: "Child"})
		data.TeamSettings[private] = domain.TeamSettings{TeamID: private, Access: "private", AgentGuidance: "private guidance"}
		data.TeamSettings[child] = domain.TeamSettings{TeamID: child, ParentTeamID: private, Access: "public", AgentGuidance: "child guidance"}
		data.WorkspaceSettings.FiscalMonth = "April"
		data.Projects = append(data.Projects, domain.Project{ID: "p21-migrate-unrelated", Description: strings.Repeat("unrelated body ", 20000)})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	probe := scaleResidentProbe(f.SQLiteStore)
	t.Cleanup(probe.releaseMetadataLogicalSources)
	if err := probe.ReloadWorkspace(t.Context(), workspace); err != nil {
		t.Fatal(err)
	}
	probe.lastWorkspaceKey = workspace
	const missing = "p21-migrate-missing"
	for _, repo := range []*SQLiteStore{f.SQLiteStore, probe} {
		for _, key := range []string{workspace, ""} {
			settings, ok := repo.WorkspaceSettingsMetadata(key)
			if !ok || settings.Workspace.ID != f.data.Workspace.ID || settings.WorkspaceSettings.FiscalMonth != "April" {
				t.Fatal("workspace settings lost the seeded identity or fiscal month")
			}
			policy, ok := repo.IssueAccessMetadata(t.Context(), key)
			if !ok || policy.Workspace.URLKey != workspace || len(policy.Teams) != 3 || policy.Teams[0].ID != seed.ID ||
				policy.Teams[1].ID != private || !policy.Teams[1].Private || policy.Teams[2].ID != child || len(policy.Projects) != 0 {
				t.Fatal("issue policy lost the seeded team order or retained unrelated records")
			}
			for _, want := range []struct{ id, parent, access, guidance string }{
				{private, "", "private", "private guidance"}, {child, private, "public", "child guidance"},
			} {
				for _, got := range []domain.TeamSettings{policy.TeamSettings[want.id], teamSettingsForPolicyTest(t, repo, key, want.id)} {
					if got.TeamID != want.id || got.ParentTeamID != want.parent || got.Access != want.access || got.AgentGuidance != want.guidance {
						t.Fatalf("team policy differs for %s", want.id)
					}
				}
			}
			for ref, want := range map[string]string{"": "", seed.ID: seed.ID, seed.Key: seed.ID, "private": private, "PRIVATE": private, "child": child, private: private, missing: missing} {
				if repo.ResolveTeamID(key, ref) != want {
					t.Fatalf("team reference %q did not resolve to %q", ref, want)
				}
			}
		}
		_, settingsFound := repo.WorkspaceSettingsMetadata(missing)
		_, policyFound := repo.IssueAccessMetadata(t.Context(), missing)
		_, teamFound := repo.TeamSettingsFor(workspace, missing)
		if settingsFound || policyFound || teamFound || repo.HasWorkspace(missing) || !repo.HasWorkspace(workspace) || repo.MustWorkspaceID(missing) != "" {
			t.Fatal("missing workspace or team resolved")
		}
		for _, key := range []string{workspace, " " + workspace + " ", ""} {
			if repo.MustWorkspaceID(key) != f.data.Workspace.ID {
				t.Fatal("SCIM workspace identity changed")
			}
		}
	}
	before, _ := probe.IssueAccessMetadata(t.Context(), workspace)
	before.Teams[0].Name = "caller mutation"
	settings, _ := probe.WorkspaceSettingsMetadata(workspace)
	settings.Workspace.Name = "caller mutation"
	after, _ := probe.IssueAccessMetadata(t.Context(), workspace)
	if after.Teams[0].Name == "caller mutation" || after.Workspace.Name == "caller mutation" {
		t.Fatal("policy readers returned mutable resident storage")
	}
	if probe.WorkspaceMetadataDecodes() != 0 || probe.metadataResidency.work.used != 0 {
		t.Fatal("policy readers decoded full metadata or leaked admission")
	}
}

func teamSettingsForPolicyTest(t *testing.T, repo *SQLiteStore, workspace, team string) domain.TeamSettings {
	t.Helper()
	settings, ok := repo.TeamSettingsFor(workspace, team)
	if !ok {
		t.Fatalf("team %s has no settings", team)
	}
	return settings
}

func TestScaleMigratePolicyPermissionDifferential(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace, workspaceID := f.data.Workspace.URLKey, f.data.Workspace.ID
	public, private, child := "p21-migrate-public", "p21-migrate-private", "p21-migrate-child"
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), workspace, "scale_p21.policy_matrix", "", nil, func(data *domain.Bootstrap) error {
		data.Teams = append(data.Teams, domain.Team{ID: public, Key: "Public"}, domain.Team{ID: private, Key: "Private", Private: true}, domain.Team{ID: child, Key: "Child"})
		data.TeamSettings[public] = domain.TeamSettings{TeamID: public, Access: "public"}
		data.TeamSettings[private] = domain.TeamSettings{TeamID: private, Access: "private"}
		data.TeamSettings[child] = domain.TeamSettings{TeamID: child, ParentTeamID: private, Access: "public"}
		data.Projects = append(data.Projects,
			domain.Project{ID: "p21-migrate-shared", SlugID: "p21-migrate-new", PreviousSlugIDs: []string{"p21-migrate-old"}, Name: "Shared", TeamIDs: []string{public, private}, DependencyIDs: []string{"p21-migrate-hidden"}, IssueCount: 97, Creator: &f.data.Viewer},
			domain.Project{ID: "p21-migrate-hidden", Name: "Private", TeamIDs: []string{private}},
			domain.Project{ID: "p21-migrate-inherited", Name: "Child", TeamIDs: []string{child}})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	identity := func(role string, teams []string) domain.User {
		t.Helper()
		user, token, err := f.Register(t.Context(), "P21 policy "+role, idgen.New("scale-p21-migrate-")+"@example.test", "p21-migrate-password")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := f.ErasePersonFromWorkspace(context.Background(), workspace, user.ID); err != nil {
				t.Errorf("clean up owned membership: %v", err)
			}
			if err := f.EraseAccount(context.Background(), user.ID); err != nil {
				t.Errorf("clean up owned account: %v", err)
			}
		})
		if err := f.VerifyEmail(t.Context(), token); err != nil {
			t.Fatal(err)
		}
		invitation, err := f.Invite(t.Context(), workspaceID, f.data.Viewer.ID, user.Email, role, teams)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.AcceptInvitation(t.Context(), invitation.Token, user.ID); err != nil {
			t.Fatal(err)
		}
		return user
	}
	admin := identity("admin", []string{private})
	member := identity("member", []string{public})
	guest := identity("guest", []string{public})
	inherited := identity("member", []string{private})
	probe := scaleResidentProbe(f.SQLiteStore)
	t.Cleanup(probe.releaseMetadataLogicalSources)
	if err := probe.ReloadWorkspace(t.Context(), workspace); err != nil {
		t.Fatal(err)
	}
	var queued [2]AccessContext
	owned := [2]*SQLiteStore{f.SQLiteStore, probe}
	for _, principal := range []struct {
		name        string
		user        domain.User
		privateRead bool
	}{
		{"admin", admin, true}, {"admin-outside-private", f.data.Viewer, false},
		{"member-private-outsider", member, false}, {"guest-explicit-team-grant", guest, false}, {"sub-team-inheritance", inherited, true},
	} {
		for _, credential := range []struct {
			name string
			key  *domain.APIKey
		}{
			{"session", nil},
			{"unrestricted", &domain.APIKey{ID: "p21-migrate-key", Scopes: []string{"read"}, TeamRestriction: "all"}},
			{"selected-empty", &domain.APIKey{ID: "p21-migrate-key", Scopes: []string{"read"}, TeamRestriction: "selected", TeamIDs: []string{}}},
			{"selected-set", &domain.APIKey{ID: "p21-migrate-key", Scopes: []string{"read"}, TeamRestriction: "selected", TeamIDs: []string{public}}},
		} {
			t.Run(principal.name+"/"+credential.name, func(t *testing.T) {
				before, err := f.ResolveAccess(t.Context(), workspace, principal.user.ID, credential.key)
				if err != nil {
					t.Fatal(err)
				}
				after, err := probe.ResolveAccess(t.Context(), workspace, principal.user.ID, credential.key)
				if err != nil {
					t.Fatal(err)
				}
				if before.CredentialScope != after.CredentialScope || before.AuthzEpoch != after.AuthzEpoch || !reflect.DeepEqual(before.policy.teams, after.policy.teams) {
					t.Fatal("policy authority or credential team projection changed")
				}
				if err := f.SetLastWorkspace(t.Context(), principal.user.ID, workspace); err != nil {
					t.Fatal(err)
				}
				if err := probe.SetLastWorkspace(t.Context(), principal.user.ID, workspace); err != nil {
					t.Fatal(err)
				}
				for _, key := range []string{" " + workspace + " ", "p21-migrate-missing"} {
					if !errors.Is(f.SetLastWorkspace(t.Context(), principal.user.ID, key), ErrAuthForbidden) || !errors.Is(probe.SetLastWorkspace(t.Context(), principal.user.ID, key), ErrAuthForbidden) {
						t.Fatal("workspace selection changed missing or whitespace-key authorization")
					}
				}
				privateRead := principal.privateRead && (credential.name == "session" || credential.name == "unrestricted")
				for index, access := range [2]AccessContext{before, after} {
					repo := owned[index]
					for _, target := range []struct {
						ref, id string
						allowed bool
					}{
						{"p21-migrate-shared", "p21-migrate-shared", credential.name != "selected-empty"},
						{"p21-migrate-old", "p21-migrate-shared", credential.name != "selected-empty"},
						{"p21-migrate-hidden", "p21-migrate-hidden", privateRead},
						{"p21-migrate-inherited", "p21-migrate-inherited", privateRead},
					} {
						read, err := repo.BeginResourceRead(t.Context(), access, "projects", target.ref)
						if err != nil {
							t.Fatal(err)
						}
						allowed := read.Allowed
						ids := len(read.Data.Projects)
						var project domain.Project
						if ids == 1 {
							project = read.Data.Projects[0]
						}
						if allowed != target.allowed || (!allowed && ids != 0) || (allowed && (ids != 1 || project.ID != target.id || project.IssueCount != 0)) {
							read.Close()
							t.Fatalf("project %s: allowed=%t records=%d id=%s count=%d", target.ref, allowed, ids, project.ID, project.IssueCount)
						}
						if allowed && target.id == "p21-migrate-shared" {
							wantTeams, wantDeps := []string{public}, []string(nil)
							if privateRead {
								wantTeams, wantDeps = append(wantTeams, private), []string{"p21-migrate-hidden"}
							}
							if !slices.Equal(project.TeamIDs, wantTeams) || !slices.Equal(project.DependencyIDs, wantDeps) ||
								project.Creator == nil || project.Creator.ID != f.data.Viewer.ID {
								read.Close()
								t.Fatalf("project %s has incorrect team, dependency or actor projection", target.ref)
							}
						}
						read.Close()
					}
					forged := access
					forged.WorkspaceID = "p21-migrate-other-workspace"
					if read, err := repo.BeginResourceRead(t.Context(), forged, "projects", "p21-migrate-shared"); !errors.Is(err, ErrAuthForbidden) {
						read.Close()
						t.Fatalf("cross-workspace binding accepted: %v", err)
					}
					if principal.user.ID == inherited.ID && credential.key == nil {
						queued[index] = access
					}
				}
			})
		}
	}
	if err := f.SetTeamMembership(t.Context(), workspaceID, private, inherited.ID, "member", false); err != nil {
		t.Fatal(err)
	}
	for _, phase := range []string{"queued", "replay"} {
		t.Run(phase, func(t *testing.T) {
			for i, repo := range owned {
				if !errors.Is(repo.ValidateAccess(t.Context(), queued[i]), ErrAuthForbidden) {
					t.Fatal("revoked policy survived a queued or replayed batch")
				}
			}
		})
	}
	if probe.WorkspaceMetadataDecodes() != 0 || probe.metadataResidency.work.used != 0 {
		t.Fatal("policy differential decoded full metadata or leaked admission")
	}
}

func TestScaleMigrateInventoryCount(t *testing.T) {
	inventory, err := metadataConsumerReviews()
	if err != nil {
		t.Fatal(err)
	}
	if len(metadataFullWorkspaceConsumers())+len(scaleMigrateReviewedConsumers()) != len(inventory.Consumers) {
		t.Fatal("consumer partition differs from registered total")
	}
}
