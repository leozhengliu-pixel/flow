package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"flow/api/internal/domain"

	"flow/api/internal/store"
)

func TestOpenIssueDescriptionFollowsArchiveAndRestore(t *testing.T) {
	for _, path := range []string{"/api/issues/", "/api/issue-records/"} {
		t.Run(path, func(t *testing.T) {
			server, _ := newSingleAuthServerWithStore(t)
			fixture := newIssueAccessFixture(t, server.URL, server.URL, issueAccessSetup{role: "member", inTeam: true})
			for _, archived := range []bool{true, false} {
				authRequest[domain.Issue](t, fixture.admin, http.MethodPatch, server.URL+path+fixture.issue.ID, map[string]any{"archived": archived}, "test-workspace", http.StatusOK)
				notice := expectSocketNoticeWithin(t, fixture.socket, "document.access", fixture.documentID, 3*time.Second)
				if notice["readOnly"] != archived {
					t.Fatalf("archived=%v: access notice=%v", archived, notice)
				}
			}
		})
	}
}

func TestArchivedIssueContentRequiresSeparateRestoration(t *testing.T) {
	for _, path := range []string{"/api/issues", "/api/issue-records"} {
		t.Run(path, func(t *testing.T) {
			repo, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer repo.Close()
			s := &server{store: repo, authDisabled: true, uploadPath: t.TempDir()}
			handler := newHandler(s)
			defer s.stopDeliveryScheduler(context.Background())
			issue := requestJSON[domain.Issue](t, handler, http.MethodPost, path, map[string]any{"title": "Archive boundary", "description": "Original description"}, http.StatusCreated)
			archived := requestJSON[domain.Issue](t, handler, http.MethodPatch, path+"/"+issue.ID, map[string]any{"archived": true}, http.StatusOK)
			for _, input := range []map[string]any{
				{"title": "Changed"},
				{"description": "Changed"},
				{"priority": 1},
				{"archived": false, "title": "Changed"},
				{"archived": false, "priority": 1},
			} {
				requestJSON[any](t, handler, http.MethodPatch, path+"/"+issue.ID, input, http.StatusBadRequest)
			}
			other := requestJSON[domain.Issue](t, handler, http.MethodPost, path, map[string]any{"title": "Active batch sibling"}, http.StatusCreated)
			requestJSON[any](t, handler, http.MethodPost, path+"/batch", map[string]any{"issueIds": []string{other.ID, issue.ID}, "update": map[string]any{"priority": 1}}, http.StatusBadRequest)
			unchanged := requestJSON[domain.Issue](t, handler, http.MethodGet, "/api/issue-records/"+other.ID, nil, http.StatusOK)
			if unchanged.Priority != other.Priority || unchanged.Version != other.Version {
				t.Fatal("rejected batch partially changed an active sibling")
			}
			saved := requestJSON[domain.Issue](t, handler, http.MethodGet, "/api/issue-records/"+issue.ID, nil, http.StatusOK)
			if saved.Title != issue.Title || saved.Description != issue.Description || saved.Priority != issue.Priority || saved.Version != archived.Version || saved.ArchivedAt == nil {
				t.Fatalf("rejected edit changed the archive: %+v", saved)
			}
			request := httptest.NewRequest(http.MethodGet, "/api/issues/"+issue.ID+"?workspace=test-workspace", nil)
			request, finish := beginRequestResourceReads(request)
			defer finish()
			if _, visible, editable, err := s.socketIssue(request, issue.ID); err != nil || !visible || editable {
				t.Fatalf("archived description socket: visible=%v editable=%v err=%v", visible, editable, err)
			}
			restored := requestJSON[domain.Issue](t, handler, http.MethodPatch, path+"/"+issue.ID, map[string]any{"archived": false, "expectedVersion": saved.Version}, http.StatusOK)
			if restored.ArchivedAt != nil {
				t.Fatal("restore left the issue archived")
			}
			requestJSON[domain.Issue](t, handler, http.MethodPatch, path+"/"+issue.ID, map[string]any{"title": "Editable again", "description": "Restored description", "priority": 1}, http.StatusOK)
			if _, _, editable, err := s.socketIssue(request, issue.ID); err != nil || !editable {
				t.Fatalf("restored description socket: editable=%v err=%v", editable, err)
			}
		})
	}
}

func TestInheritedEstimateWritesAndArchive(t *testing.T) {
	f := projectTemplateFixtureForStore(t, selectedFixtureStore(t))
	parent := "/api/teams/" + f.teamA.ID + "/settings"
	requestJSON[domain.TeamSettings](t, f.handler, http.MethodPatch, "/api/teams/"+f.teamB.ID+"/settings", map[string]any{"parentTeamId": f.teamA.ID, "estimateAllowZero": false}, http.StatusOK)
	requestJSON[domain.TeamSettings](t, f.handler, http.MethodPatch, parent, map[string]any{"estimateType": "fibonacci", "estimateAllowZero": true}, http.StatusOK)
	for _, path := range []string{"/api/issue-records", "/api/issues"} {
		t.Run(path, func(t *testing.T) {
			create := func(estimate any) domain.Issue {
				return requestJSON[domain.Issue](t, f.handler, http.MethodPost, path, map[string]any{"teamId": f.teamB.ID, "title": "Estimate", "estimate": estimate}, http.StatusCreated)
			}
			if got := create(0).Estimate; got == nil || *got != 0 {
				t.Error("create lost zero")
			}
			issue := create(nil)
			patch := func(input map[string]any) domain.Issue {
				return requestJSON[domain.Issue](t, f.handler, http.MethodPatch, path+"/"+issue.ID, input, http.StatusOK)
			}
			zero := map[string]any{"estimate": 0}
			clear := map[string]any{"estimate": -1}
			if got := patch(zero); got.Estimate == nil || *got.Estimate != 0 || patch(zero).Version != got.Version {
				t.Error("zero must change an empty estimate exactly once")
			}
			if patch(clear).Estimate != nil {
				t.Error("zero was not cleared")
			}
			batch := map[string]any{"issueIds": []string{issue.ID}, "update": zero}
			saved := requestJSON[[]domain.Issue](t, f.handler, http.MethodPost, path+"/batch", batch, http.StatusOK)
			if len(saved) != 1 || saved[0].Estimate == nil || *saved[0].Estimate != 0 {
				t.Fatal("batch lost zero")
			}
			requestJSON[domain.TeamSettings](t, f.handler, http.MethodPatch, parent, map[string]any{"estimateAllowZero": false}, http.StatusOK)
			repeated := patch(zero)
			if repeated.Estimate == nil || *repeated.Estimate != 0 || repeated.Version != saved[0].Version || !repeated.UpdatedAt.Equal(saved[0].UpdatedAt) {
				t.Error("repeating a stored zero after a scale change must leave it unchanged")
			}
			requestJSON[domain.TeamSettings](t, f.handler, http.MethodPatch, parent, map[string]any{"estimateAllowZero": true}, http.StatusOK)
			archived := patch(map[string]any{"archived": true})
			if patch(zero).Version != archived.Version {
				t.Error("repeated zero changed archive")
			}
			requestJSON[any](t, f.handler, http.MethodPatch, path+"/"+issue.ID, clear, http.StatusBadRequest)
			requestJSON[any](t, f.handler, http.MethodPatch, path+"/"+issue.ID, map[string]any{"archived": false, "estimate": 0}, http.StatusBadRequest)
			requestJSON[domain.TeamSettings](t, f.handler, http.MethodPatch, parent, map[string]any{"estimateAllowZero": false}, http.StatusOK)
			if got := patch(zero); got.Estimate == nil || *got.Estimate != 0 || got.Version != archived.Version || !got.UpdatedAt.Equal(archived.UpdatedAt) {
				t.Error("repeating a stored zero changed the archived issue")
			}
			if got := requestJSON[[]domain.Issue](t, f.handler, http.MethodPost, path+"/batch", batch, http.StatusOK); len(got) != 1 || got[0].Estimate == nil || *got[0].Estimate != 0 || got[0].Version != archived.Version {
				t.Error("batch repeat changed the archived issue")
			}
			requestJSON[any](t, f.handler, http.MethodPatch, path+"/"+issue.ID, clear, http.StatusBadRequest)
			requestJSON[domain.TeamSettings](t, f.handler, http.MethodPatch, parent, map[string]any{"estimateAllowZero": true}, http.StatusOK)
			issue = create(nil)
			archived = patch(map[string]any{"archived": true})
			requestJSON[any](t, f.handler, http.MethodPatch, path+"/"+issue.ID, zero, http.StatusBadRequest)
			batch["issueIds"] = []string{issue.ID}
			requestJSON[any](t, f.handler, http.MethodPost, path+"/batch", batch, http.StatusBadRequest)
			if got := patch(clear); got.Estimate != nil || got.Version != archived.Version {
				t.Error("archive changed")
			}
			requestJSON[domain.TeamSettings](t, f.handler, http.MethodPatch, parent, map[string]any{"estimateAllowZero": false}, http.StatusOK)
			if got := patch(zero); got.Estimate != nil || got.Version != archived.Version {
				t.Error("clearing an empty estimate changed archive")
			}
			requestJSON[domain.TeamSettings](t, f.handler, http.MethodPatch, parent, map[string]any{"estimateAllowZero": true}, http.StatusOK)
		})
	}
}

func TestZeroEstimateNoopUsesInheritedOption(t *testing.T) {
	issue := domain.Issue{Team: domain.Team{ID: "child"}}
	input := domain.IssueUpdateInput{Estimate: new(0.0)}
	for _, allowed := range []bool{true, false} {
		settings := map[string]domain.TeamSettings{
			"parent": {EstimateAllowZero: allowed},
			"child":  {EstimateAllowZero: !allowed, InheritIssueEstimation: true, ParentTeamID: "parent"},
		}
		issue.Estimate = nil
		if issueUpdateIsNoopWithSettings(settings, issue, input) == allowed {
			t.Errorf("empty estimate, zero allowed %v", allowed)
		}
		issue.Estimate = new(0.0)
		if !issueUpdateIsNoopWithSettings(settings, issue, input) {
			t.Errorf("saved zero, zero allowed %v", allowed)
		}
	}
}

func TestBulkClearImportedNegativeEstimate(t *testing.T) {
	f := projectTemplateFixtureForStore(t, selectedFixtureStore(t))
	issue := requestJSON[domain.Issue](t, f.handler, http.MethodPost, "/api/issue-records", map[string]any{"title": "Imported estimate", "teamId": f.teamA.ID}, http.StatusCreated)
	issue.Estimate = new(-1.0)
	issue.Version++
	if err := f.store.ImportIssues(t.Context(), f.bootstrap.Workspace.URLKey, []domain.Issue{issue}); err != nil {
		t.Fatal(err)
	}
	read := func() domain.Issue {
		t.Helper()
		got, err := f.store.IssueRecord(t.Context(), f.bootstrap.Workspace.URLKey, issue.ID)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	before := read()
	if before.Estimate == nil || *before.Estimate != -1 {
		t.Fatal("expected the imported -1")
	}
	clear := map[string]any{"issueIds": []string{issue.ID}, "update": map[string]any{"estimate": -1}}
	for range 2 {
		requestJSON[[]domain.Issue](t, f.handler, http.MethodPost, "/api/issue-records/batch", clear, http.StatusOK)
		if got := read(); got.Estimate != nil || got.Version != before.Version+1 {
			t.Fatalf("estimate=%v version=%d, expected empty at %d", got.Estimate, got.Version, before.Version+1)
		}
	}
}

func TestEmptyToZeroRecordsInheritedHistoryWeight(t *testing.T) {
	for _, count := range []bool{true, false} {
		data := domain.Bootstrap{TeamSettings: map[string]domain.TeamSettings{
			"child":  {InheritIssueEstimation: true, ParentTeamID: "parent", EstimateCountUnestimated: new(!count)},
			"parent": {EstimateType: "flow", EstimateAllowZero: true, EstimateCountUnestimated: &count},
		}}
		issue := domain.Issue{ID: "test", Team: domain.Team{ID: "child"}}
		changes, err := applyUpdate(&data, &issue, domain.IssueUpdateInput{Estimate: new(0.0)})
		if err != nil {
			t.Fatal(err)
		}
		want := "0"
		if count {
			want = "1"
		}
		if before, ok := changes["estimateBefore"]; !ok || before != "" || changes["estimate"] != "0" || changes["estimateBeforePoints"] != want {
			t.Errorf("count %v: got %v", count, changes)
		}
	}
}
