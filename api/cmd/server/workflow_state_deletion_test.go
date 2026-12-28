package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestWorkflowDeletionRequiresValidReplacementAndPreservesStateRules(t *testing.T) {
	repo, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "workflow-delete.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	handler := newHandler(&server{store: repo, uploadPath: t.TempDir(), authDisabled: true})
	teamID := repo.Bootstrap().Teams[0].ID
	base := "/api/teams/" + teamID + "/states"
	old := requestJSON[domain.WorkflowState](t, handler, http.MethodPost, base, map[string]any{"name": "Disposable", "type": "started"}, http.StatusCreated)
	states := requestJSON[[]domain.WorkflowState](t, handler, http.MethodGet, base, nil, http.StatusOK)
	next := states[slices.IndexFunc(states, func(state domain.WorkflowState) bool { return state.Type == "started" && state.ID != old.ID })]
	path := base + "/" + old.ID
	for _, replacement := range []string{old.ID, "missing", "other-team-state"} {
		response := requestJSON[map[string]string](t, handler, http.MethodDelete, path, map[string]any{"replacementStateId": replacement}, http.StatusBadRequest)
		if response["error"] != "replacementStateId must be another status in this team" {
			t.Fatalf("deletion hid actionable validation error: %v", response)
		}
	}
	issue := requestJSON[domain.Issue](t, handler, http.MethodPost, "/api/issue-records", map[string]any{"title": "Used status deletion", "teamId": teamID, "stateId": old.ID}, http.StatusCreated)
	requestJSON[any](t, handler, http.MethodDelete, path, map[string]any{}, http.StatusBadRequest)
	requestJSON[any](t, handler, http.MethodDelete, path, map[string]any{"replacementStateId": next.ID}, http.StatusNoContent)
	updated := requestJSON[domain.Issue](t, handler, http.MethodGet, "/api/issue-records/"+issue.ID, nil, http.StatusOK)
	if updated.State.ID != next.ID || updated.Version != issue.Version+1 {
		t.Fatalf("replacement not persisted: state=%s version=%d", updated.State.ID, updated.Version)
	}
	requestJSON[any](t, handler, http.MethodDelete, path, map[string]any{"replacementStateId": next.ID}, http.StatusNotFound)
	// The last ordinary state of a type, default, and reserved state cannot be removed.
	for _, state := range states {
		if state.ID == old.ID {
			continue
		}
		requestJSON[any](t, handler, http.MethodDelete, base+"/"+state.ID, map[string]any{"replacementStateId": next.ID}, http.StatusBadRequest)
	}
	empty := requestJSON[domain.WorkflowState](t, handler, http.MethodPost, base, map[string]any{"name": "Unused", "type": "started"}, http.StatusCreated)
	requestJSON[any](t, handler, http.MethodDelete, base+"/"+empty.ID, nil, http.StatusNoContent)
}

func TestWorkflowDeletionDuringParentMove(t *testing.T) {
	f := deletionSeed(t, true, 0, false, nil)
	workspace, parent := f.db.key, f.data.Teams[0].ID
	child := domain.Team{ID: "inherited", Key: "INH", Name: "Inherited"}
	local := domain.WorkflowState{ID: "local-moving", TeamID: child.ID, Name: "Moving", Type: "started"}
	ctx := workspaceFixtureContext(t.Context())
	if err := f.repository.MutateWorkspace(ctx, workspace, "test.workflow", child.ID, nil, func(data *domain.Bootstrap) error {
		settings := teamCascadeSettings(child.ID, "separate")
		settings.InheritWorkflowStatuses = false
		data.TeamSettings[child.ID] = settings
		data.States = append(data.States, local)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	issue := domain.Issue{ID: "child", Team: child, Title: "Child", Identifier: "INH-1", Number: 1, Version: 1,
		State: local, Creator: domain.User{ID: f.data.Viewer.ID}, CreatedAt: now, UpdatedAt: now}
	if err := f.repository.ImportIssues(ctx, workspace, []domain.Issue{issue}); err != nil {
		t.Fatal(err)
	}
	peer := &server{store: openScaleServerTestStore(t, f.db.config), authDisabled: true}
	lock := scaleTeamCreateCoordinator{mu: &sync.Mutex{}}
	peer.store.SetWorkspaceCoordinator(lock)
	defer peer.store.SetWorkspaceCoordinator(nil)
	paused, resume, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	f.repository.SetWorkspaceCoordinator(integrationOwnershipCoordinator(func(ctx context.Context, key string, run func() error) error {
		release()
		return lock.WithWorkspaceLock(ctx, key, run)
	}))
	defer f.repository.SetWorkspaceCoordinator(nil)

	// Pause after refresh at the first membership read. SQLite reads the
	// actor's role before starting the cascade's write transaction.
	pause := sync.OnceFunc(func() {
		close(paused)
		<-resume
	})
	move := store.WithSQLStatementObserver(store.ContextWithActor(ctx, f.data.Viewer), func(query string) {
		if strings.HasPrefix(query, "SELECT DISTINCT user_id FROM team_memberships WHERE ") ||
			strings.HasPrefix(query, "SELECT role,status FROM workspace_memberships WHERE ") {
			pause()
		}
	})
	body := strings.NewReader(`{"parentTeamId":"` + parent + `"}`)
	patch := httptest.NewRequestWithContext(move, http.MethodPatch, "/api/teams/inherited/settings", body)
	patch.Header.Set("X-Workspace-Key", workspace)
	patch.Header.Set("Content-Type", "application/json")
	patch.SetPathValue("id", child.ID)
	moved := httptest.NewRecorder()
	go func() {
		defer close(done)
		peer.updateStructuredTeamSettings(moved, patch)
	}()
	select {
	case <-done:
		t.Fatalf("move finished before pause: %d %s", moved.Code, moved.Body)
	case <-paused:
	}
	r := f.request(t.Context())
	r.SetPathValue("id", parent)
	r.SetPathValue("stateId", "moving")
	deleted := httptest.NewRecorder()
	f.service.deleteWorkflowState(deleted, r)
	release()
	<-done
	if moved.Code != http.StatusOK || deleted.Code != http.StatusNoContent {
		t.Fatalf("move: %d %s, delete: %d %s", moved.Code, moved.Body, deleted.Code, deleted.Body)
	}
	rows := f.db.query(t, `SELECT i.state_id,i.data,m.data FROM issue_records i
		JOIN workspace_metadata_records m ON m.workspace_key=i.workspace_key AND m.field='teamSettings' AND m.record_key=i.team_id
		WHERE i.workspace_key=? AND i.id='child'`, workspace)
	defer rows.Close()
	var indexed string
	var raw, settings []byte
	if !rows.Next() {
		t.Fatal("missing child issue or settings", rows.Err())
	}
	if err := rows.Scan(&indexed, &raw, &settings); err != nil {
		t.Fatal(err)
	}
	var team domain.TeamSettings
	var got domain.Issue
	if err := json.Unmarshal(settings, &team); err != nil || team.ParentTeamID != parent || !team.InheritWorkflowStatuses {
		t.Fatalf("child parent=%s inherited=%t err=%v", team.ParentTeamID, team.InheritWorkflowStatuses, err)
	}
	if err := json.Unmarshal(raw, &got); err != nil || got.State.ID != "finished" || indexed != got.State.ID {
		t.Fatalf("child state=%s index=%s err=%v", got.State.ID, indexed, err)
	}
}

func TestWorkflowDeletionPeerInheritance(t *testing.T) {
	for _, tc := range []struct {
		name, state string
		status      int
	}{
		{"replace", "finished", http.StatusNoContent},
		{"require replacement", "moving", http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := deletionSeed(t, true, 0, false, nil)
			workspace, parent := f.db.key, f.data.Teams[0].ID
			peer := openScaleServerTestStore(t, f.db.config)
			ctx := workspaceFixtureContext(t.Context())
			child := domain.Team{ID: "separate", Key: "SEP"}
			other := domain.Team{ID: "independent", Key: "IND", Name: "Independent"}
			if err := peer.MutateWorkspace(ctx, workspace, "test.inheritance", child.ID, nil, func(data *domain.Bootstrap) error {
				data.TeamSettings[child.ID] = teamCascadeSettings(child.ID, "inherited")
				data.Teams = append(data.Teams, other)
				data.TeamSettings[other.ID] = teamCascadeSettings(other.ID, "")
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			now := time.Now().UTC()
			issue := domain.Issue{ID: "child", Team: child, Title: "Child", Identifier: "SEP-1", Number: 1, Version: 3,
				State:   domain.WorkflowState{ID: "moving", TeamID: parent, Type: "started", Name: "Moving"},
				Creator: domain.User{ID: f.data.Viewer.ID}, CreatedAt: now, UpdatedAt: now}
			control := issue
			control.ID, control.Team, control.Identifier, control.State.TeamID = "other", other, "IND-1", other.ID
			if err := peer.ImportIssues(ctx, workspace, []domain.Issue{issue, control}); err != nil {
				t.Fatal(err)
			}
			if settings, ok := f.repository.TeamSettingsFor(workspace, child.ID); !ok || settings.InheritWorkflowStatuses {
				t.Fatal("expected the deleting store to retain the original settings")
			}
			// Start after admission so it cannot refresh the deleting store.
			if tc.status == http.StatusBadRequest {
				f.body = ""
			}
			r := f.request(t.Context())
			r.SetPathValue("id", parent)
			r.SetPathValue("stateId", "moving")
			w := httptest.NewRecorder()
			f.service.deleteWorkflowState(w, r)
			if w.Code != tc.status {
				t.Fatalf("delete returned %d, want %d", w.Code, tc.status)
			}
			if tc.status == http.StatusBadRequest && decodeErrorBody(t, w)["error"] != "replacementStateId is required for a status in use" {
				t.Fatal("expected the status-in-use refusal")
			}
			rows := f.db.query(t, `SELECT state_id,data FROM issue_records WHERE workspace_key=? AND id IN ('child','other')`, workspace)
			defer rows.Close()
			seen := map[string]bool{}
			for rows.Next() {
				var indexed string
				var raw []byte
				var got domain.Issue
				if err := rows.Scan(&indexed, &raw); err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal(raw, &got); err != nil {
					t.Fatal(err)
				}
				seen[got.ID] = true
				state, version := control.State.ID, control.Version
				if got.ID == issue.ID {
					state = tc.state
					if tc.status == http.StatusNoContent {
						version++
					}
				}
				if got.State.ID != state || indexed != state || got.Version != version {
					t.Errorf("%s: state %s, index %s, version %d, want %s at %d", got.ID, got.State.ID, indexed, got.Version, state, version)
				}
			}
			if rows.Err() != nil || !seen[issue.ID] || !seen[control.ID] {
				t.Fatal("expected both issues", rows.Err())
			}
			after := hotMutationRows(t, f.db)
			retained := false
			for _, row := range after["metadata"] {
				if row[0].String == "states" && row[1].String == "moving" {
					retained = true
				}
			}
			deleted := 0
			for _, row := range after["events"] {
				if row[2].String == "workflow_state.deleted" {
					var payload struct{ AffectedIssueCount int }
					if err := json.Unmarshal([]byte(row[4].String), &payload); err != nil || payload.AffectedIssueCount != 1 {
						t.Fatal("expected one affected issue", err)
					}
					deleted++
				}
			}
			if tc.status == http.StatusBadRequest && (!retained || deleted != 0) || tc.status == http.StatusNoContent && (retained || deleted != 1) {
				t.Fatalf("status retained=%t, deletion events=%d", retained, deleted)
			}
		})
	}
}
