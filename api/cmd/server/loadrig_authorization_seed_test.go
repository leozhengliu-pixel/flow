//go:build loadtest

package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// TestLoadRigAuthorizationSeed makes a small project workspace. Scale grows
// history, updates and unrelated documents without changing the project count
// or the two documents visible to the private team's three members. The
// driver can use twenty distinct sessions across those same members.
func TestLoadRigAuthorizationSeed(t *testing.T) {
	out := os.Getenv("FLOW_LOADRIG_OUT")
	if os.Getenv("FLOW_LOADRIG_SEED") != "1" || out == "" {
		t.Skip("set FLOW_LOADRIG_SEED=1 and FLOW_LOADRIG_OUT")
	}
	scale := loadRigEnvInt(t, "FLOW_LOADRIG_SCALE", 1)
	if scale < 1 {
		t.Fatal("scale must be positive")
	}
	ctx := t.Context()
	repo, err := store.OpenDatabaseContext(ctx, loadRigDatabaseConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	if !repo.BoundedMetadataEnabled() || !repo.RecordJournalReady() {
		t.Fatal("load seed requires bounded metadata and a ready journal")
	}
	service := &server{store: repo, uploadPath: t.TempDir()}
	service.workflowSchedulerStarted.Store(true)
	service.deliverySchedulerStarted.Store(true)
	service.loopReconcilerStarted.Store(true)
	host := httptest.NewServer(newHandler(service))
	defer host.Close()
	admin := peerAdmin(t, host.URL)
	const workspace = "test-workspace"
	private := authRequest[domain.Team](t, admin, http.MethodPost, host.URL+"/api/workspaces/"+workspace+"/teams",
		map[string]any{"name": "Private projects", "key": "PRIVATE", "private": true}, "", http.StatusCreated)
	other := authRequest[domain.Team](t, admin, http.MethodPost, host.URL+"/api/workspaces/"+workspace+"/teams",
		map[string]any{"name": "Private archive", "key": "ARCHIVE", "private": true}, "", http.StatusCreated)
	data, found := repo.WorkspaceSettingsMetadata(workspace)
	if !found {
		t.Fatal("seed workspace is missing")
	}
	adminID := scaleIdentityFromClient(t, host.URL, admin, "admin", nil)
	fixture := loadRigFixture{Workspace: workspace, WorkspaceID: data.Workspace.ID, Scale: float64(scale),
		Admin: loadRigIdentity{ID: adminID.ID, Token: adminID.Token, Role: "admin", TeamIDs: []string{private.ID, other.ID}},
		Teams: []loadRigTeam{{ID: private.ID, Key: private.Key, Private: true}, {ID: other.ID, Key: other.Key, Private: true}}}
	people, err := repo.SeedScalePrincipals(ctx, workspace, []string{private.ID, private.ID}, 3, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, person := range people {
		fixture.Identities = append(fixture.Identities, loadRigIdentity{ID: person.User.ID, Token: person.Token, Role: person.Role, TeamIDs: person.TeamIDs})
	}
	for i := len(people); i < 20; i++ {
		person := people[i%len(people)]
		_, token, err := repo.Login(ctx, person.User.Email, "test-password")
		if err != nil {
			t.Fatal(err)
		}
		fixture.Identities = append(fixture.Identities, loadRigIdentity{ID: person.User.ID, Token: token, Role: person.Role, TeamIDs: person.TeamIDs})
	}
	issue := authRequest[domain.Issue](t, admin, http.MethodPost, host.URL+"/api/issue-records",
		map[string]any{"title": "Private issue", "teamId": private.ID}, workspace, http.StatusCreated)
	fixture.Issues = []loadRigIssueRef{{ID: issue.ID, Identifier: issue.Identifier, TeamID: private.ID}}
	fixture.IssueCount = len(fixture.Issues)
	now := time.Now().UTC()
	var audit []domain.AuditLogEntry
	if err := repo.MutateWorkspace(workspaceFixtureContext(ctx), workspace, "scale_p21.authorization_seed", "", nil, func(data *domain.Bootstrap) error {
		data.Projects = nil
		data.Documents = nil
		for index := range 60 {
			id := fmt.Sprintf("load-authz-project-%02d", index)
			data.Projects = append(data.Projects, domain.Project{ID: id, Name: id, TeamIDs: []string{private.ID}, Status: data.ProjectStatuses[0], CreatedAt: now, UpdatedAt: now})
			fixture.Projects = append(fixture.Projects, loadRigRef{ID: id, TeamID: private.ID})
			for n := range 2 * scale {
				key := fmt.Sprintf("%s-%04d", id, n)
				at := now.Add(-time.Duration(n) * time.Hour)
				data.ProjectUpdates[id] = append(data.ProjectUpdates[id], domain.ProjectUpdate{ID: key, ProjectID: id, Body: "Project status update", Health: "onTrack", User: data.Viewer, CreatedAt: at})
				audit = append(audit, domain.AuditLogEntry{ID: key, Actor: data.Viewer, Action: "updated", ResourceType: "project", ResourceID: id, CreatedAt: at})
			}
		}
		for index := range 2 * scale {
			id := fmt.Sprintf("load-authz-document-%04d", index)
			team := private.ID
			if index >= 2 {
				team = other.ID
			}
			data.Documents = append(data.Documents, domain.Document{ID: id, Title: id, Content: "Project runbook", TeamIDs: []string{team}, CreatedAt: now, UpdatedAt: now})
			if team == private.ID {
				fixture.Documents = append(fixture.Documents, loadRigRef{ID: id, TeamID: team})
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for batch := range slices.Chunk(audit, 256) {
		if err := repo.AppendAuditEntries(ctx, fixture.WorkspaceID, batch...); err != nil {
			t.Fatal(err)
		}
	}
	if err := loadRigWriteJSON(filepath.Join(out, "fixture.json"), fixture, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Logf("seeded 60 projects, %d updates, %d audit events, %d documents and %d sessions across %d members", len(audit), len(audit), 2*scale, len(fixture.Identities), len(people))
}
