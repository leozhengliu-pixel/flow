package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// A display correction must only be delivered for a successful write. An
// authenticated but rejected attempt, and a successful HTTP no-op, have not
// installed the account-only rename in the workspace.
func TestProjectSummaryDisplayCommitBoundary(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			ws, actor := f.data.Workspace.URLKey, f.data.Viewer
			team := f.data.Teams[0].ID
			reader := scaleKey(t, f, []string{"read"}, []string{team})
			p := authRequest[domain.Project](t, f.admin, http.MethodPost, f.host.URL+"/api/projects", map[string]any{
				"name": "D3 response", "teamIds": []string{team}, "leadId": actor.ID, "summary": "original",
			}, ws, http.StatusCreated)
			if !repo.SmallRecordWritesEnabled() || !repo.RecordJournalReady() {
				t.Fatal("missing record coverage")
			}
			endpoint := f.host.URL + "/api/projects/" + p.ID
			if res := resourceAccessScaleRead(t, f, nil, reader, http.MethodGet, "/api/projects/"+p.ID, ws); res.Code != http.StatusOK {
				t.Fatalf("read fixture status=%d", res.Code)
			}
			keys := []store.RecordKey{{Kind: "users", ID: actor.ID}, {Kind: "projects", ID: p.ID}}
			read := func() (domain.User, domain.Project) {
				t.Helper()
				batch, err := repo.ReadCanonicalRecords(t.Context(), ws, keys, "detail")
				if err != nil || len(batch.Items) != 2 {
					t.Fatalf("canonical rows: %v", err)
				}
				var u domain.User
				var item domain.Project
				if json.Unmarshal(batch.Items[0].Data, &u) != nil || json.Unmarshal(batch.Items[1].Data, &item) != nil || u.ID != actor.ID || item.ID != p.ID {
					t.Fatal("invalid canonical fixture")
				}
				return u, item
			}
			before, prior := read()
			if prior.Lead == nil || prior.Creator == nil || prior.Lead.ID != actor.ID || prior.Creator.ID != actor.ID || prior.Summary != "original" || before.DisplayName != actor.DisplayName {
				t.Fatal("fixture must contain the signed-in lead and creator")
			}
			next, err := repo.UpdateProfile(t.Context(), actor.ID, "D3 new profile", actor.Name, actor.AvatarURL)
			if err != nil {
				t.Fatal(err)
			}
			// Include both a cookie and a read-only credential. A bearer request
			// must not be promoted to the ambient session's authorization.
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPatch, endpoint, bytes.NewBufferString("{\"summary\":\"denied\"}"))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+reader)
			req.Header.Set("X-Workspace-Key", ws)
			req.Header.Set("Content-Type", "application/json")
			res, err := f.admin.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			// apiKeyForRequest rejects the missing write scope during authentication.
			if res.StatusCode != http.StatusUnauthorized {
				t.Fatalf("read-only key status=%d", res.StatusCode)
			}
			patch := func(summary string) domain.Project {
				t.Helper()
				return authRequest[domain.Project](t, f.admin, http.MethodPatch, endpoint, map[string]any{"summary": summary}, ws, http.StatusOK)
			}
			assertName := func(got domain.Project, want string) {
				t.Helper()
				if got.ID != p.ID || got.Lead == nil || got.Creator == nil || got.Lead.ID != actor.ID || got.Creator.ID != actor.ID || got.Lead.DisplayName != want || got.Creator.DisplayName != want {
					t.Error("response references do not match the committed actor")
				}
			}
			noop := patch("original")
			assertName(noop, before.DisplayName)
			u, item := read()
			if u.DisplayName != before.DisplayName || item.Summary != "original" || !item.UpdatedAt.Equal(prior.UpdatedAt) {
				t.Fatal("rejection or no-op changed a canonical record")
			}
			got := patch("changed")
			u, item = read()
			if u.DisplayName != next.DisplayName || item.Summary != "changed" || got.Summary != item.Summary {
				t.Fatal("summary and directory were not both committed")
			}
			assertName(got, u.DisplayName)
		})
	}
}

// The first successful callback can lose its transaction. A retry that
// discovers an unchanged row must return only that attempt's prior value.
func TestProjectSummaryDisplayRetryNoop(t *testing.T) {
	summary := "saved"
	const id = "d3-retry"
	_, plan := store.WithPostCommitPlan(context.Background(), "project.updated")
	var output domain.Project
	edit := projectEditWithSuggestionPrune(t.Context(), plan, id, domain.ProjectMutationInput{Summary: &summary}, nil, &output)
	attempt := func(name, text string) domain.Bootstrap {
		actor := domain.User{ID: "d3-owner", Active: true, DisplayName: name}
		return domain.Bootstrap{Viewer: actor, Users: []domain.User{actor}, Projects: []domain.Project{{ID: id, Name: "project", Summary: text, Lead: &actor, Creator: &actor, CreatorID: actor.ID}}}
	}
	lost := attempt("first", "old")
	if err := edit(&lost); err != nil {
		t.Fatal(err)
	}
	current := attempt("retry", summary)
	if err := edit(&current); !errors.Is(err, store.ErrNoMutation) {
		t.Fatalf("retry err=%v", err)
	}
	if output.Lead == nil || output.Creator == nil || output.Lead.DisplayName != "retry" || output.Creator.DisplayName != "retry" {
		t.Fatal("uncommitted display escaped retry")
	}
}
