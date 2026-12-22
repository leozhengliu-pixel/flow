package main

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// A current SQL read can see this issue while the installed inputs of a
// point PATCH are still behind. A policy-only snapshot must not certify
// those inputs, even when the caller's grant did not change.
func TestIssuePointPatchSnapshotBoundary(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	writer := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, writer)
	ws, viewer := f.data.Workspace.URLKey, f.data.Viewer.ID
	team := f.data.Teams[0].ID
	api := f.host.URL + "/api"
	project := authRequest[domain.Project](t, f.admin, http.MethodPost, api+"/projects",
		map[string]any{"name": "Independent project", "teamIds": []string{team}}, ws, http.StatusCreated)
	issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, api+"/issue-records",
		map[string]any{"title": "Independent issue", "teamId": team, "priority": 3}, ws, http.StatusCreated)
	peer := openScaleServerTestStore(t, config)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	state := func() store.PeerWorkspaceState {
		t.Helper()
		got, err := peer.WorkspacePeerState(ctx, ws)
		if err != nil || got.WorkspaceID != f.data.Workspace.ID {
			t.Fatalf("unexpected peer identity: %v", err)
		}
		return got
	}
	check := func(behind bool) {
		t.Helper()
		read, err := peer.BeginIssueReadSnapshot(ctx, ws)
		if err != nil {
			t.Fatal(err)
		}
		defer read.Close()
		pinned := read.Context()
		data, access, err := peer.IssueQueryAccess(pinned, ws, viewer)
		if err != nil || data.Viewer.ID != viewer {
			t.Fatalf("missing viewer: %v", err)
		}
		if id, err := peer.AuthorizedIssueRecordID(pinned, store.IssueRecordQuery{Workspace: ws, Access: &access}, issue.ID); err != nil || id != issue.ID {
			t.Fatalf("missing SQL visibility: %v", err)
		}
		req := store.IssueWriteAuthorizationRequest{
			Query: store.IssueRecordQuery{Workspace: ws}, IDs: []string{issue.ID}, PointPolicy: true, PolicyNeutral: true,
		}
		// Even an up-to-date SQL reader cannot lend its policy as an
		// installed write source. Exercise the actual live path separately.
		if pinnedAuth, err := peer.BeginIssueWriteAuthorizationRead(pinned, viewer, nil, req); pinnedAuth != nil || !errors.Is(err, store.ErrPeerSnapshotRequired) {
			if pinnedAuth != nil {
				pinnedAuth.Close()
			}
			t.Fatalf("unexpected pinned authorization: %v", err)
		}
		live, err := read.End()
		if err != nil {
			t.Fatal(err)
		}
		if err := read.Validate(); err != nil {
			t.Fatal(err)
		}
		auth, err := peer.BeginIssueWriteAuthorizationRead(live, viewer, nil, req)
		if auth != nil {
			defer auth.Close()
		}
		if behind {
			if auth != nil || !errors.Is(err, store.ErrResourceAccessChanged) {
				t.Fatalf("unverified installed generation: %v", err)
			}
		} else if err != nil || auth == nil || !auth.HasPointPolicy() || len(auth.Data.Issues) != 1 || auth.Data.Issues[0].ID != issue.ID {
			t.Fatalf("expected the current point policy: %v", err)
		}
		if auth != nil {
			if err := auth.ValidatePointPolicy(ctx); err != nil {
				t.Fatal(err)
			}
		}
	}
	before := state()
	if !before.Current {
		t.Fatal("expected an initially current peer")
	}
	check(false)
	updated := authRequest[domain.Project](t, f.admin, http.MethodPatch, api+"/projects/"+project.ID,
		map[string]string{"summary": "Unrelated edit"}, ws, http.StatusOK)
	lag := state()
	if updated.Summary != "Unrelated edit" || lag.Current || lag.MetadataRevision <= before.MetadataRevision || lag.AuthzEpoch != before.AuthzEpoch {
		t.Fatal("expected metadata lag without an authorization change")
	}
	check(true)
	if state().Current {
		t.Fatal("a private policy read advanced the installed cursor")
	}
	if err := peer.ReloadWorkspace(ctx, ws); err != nil {
		t.Fatal(err)
	}
	check(false)
	got, err := peer.IssueRecord(ctx, ws, issue.ID)
	if err != nil || got.ID != issue.ID || got.Version != issue.Version || got.Priority != issue.Priority {
		t.Fatalf("point policy probes changed the issue: %v", err)
	}
}
