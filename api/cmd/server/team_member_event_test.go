package main

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"

	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestMemberEventHTTP(t *testing.T) {
	repo, err := store.OpenDatabaseContext(t.Context(), platformDatabaseFixtureScaleDatabaseConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	if !repo.BoundedMetadataEnabled() || !repo.RecordJournalReady() {
		t.Fatal("requires production metadata and journal")
	}
	f := resourceAccessScaleFixture(t, repo)
	workspace, team := f.data.Workspace, f.data.Teams[0]
	_, person := resourceAccessScaleJoin(t, f, "Event Member", idgen.New("audit-event-")+"@example.test", "member", team.ID)
	var locked atomic.Int32
	repo.SetWorkspaceCoordinator(integrationOwnershipCoordinator(func(context.Context, string, func() error) error {
		locked.Add(1)
		return errors.New("unexpected workspace lock")
	}))
	defer repo.SetWorkspaceCoordinator(nil)
	url := f.host.URL + "/api/workspaces/" + workspace.URLKey + "/teams/" + team.ID + "/members/" + person.ID
	input := map[string]any{"member": true, "role": "owner"}
	authRequest[any](t, f.admin, http.MethodPut, url, input, "", http.StatusNoContent)
	authRequest[any](t, f.admin, http.MethodPut, url, input, "", http.StatusNoContent)
	entries, err := repo.ListAuditEntries(t.Context(), workspace.ID, store.AuditQuery{})
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, entry := range entries {
		if entry.ResourceType == "team_member" && entry.ResourceID == person.ID && entry.Metadata["roleAfter"] == "owner" {
			requireAudit(t, entry, "role_changed", map[string]any{"teamId": team.ID, "teamKey": team.Key, "roleBefore": "member", "source": "manual"})
			if entry.Actor.ID != f.data.Viewer.ID {
				t.Fatal("wrong member audit actor")
			}
			n++
		}
	}
	if n != 1 || locked.Load() != 0 {
		t.Fatalf("role audits=%d workspace locks=%d", n, locked.Load())
	}
}
